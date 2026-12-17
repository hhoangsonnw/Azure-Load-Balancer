use indexmap::IndexMap;
use rayon::prelude::*;
use regex::Regex;
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::OnceLock;

use crate::pb24::EnvPairs;
use crate::pb25::POLICIES;
use crate::pb50::{fmt_val_repr, format_python_g};
use crate::time_util::{parse_iso8601_order, IsoTimestamp};

pub const TESTBED_LIMIT_RATE: i64 = 12400;
pub const FILES: &[&str] = &["checks.json", "env.json", "summary.json"];

pub fn load_reason_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(
            r"^(?:dropped share exceeds 1% \(\d+ dropped, \d+ attempts\)|generator CPU peak \S+% exceeds \d+%)$",
        )
        .unwrap()
    })
}

fn name_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"^(?P<scenario>e\d+)-(?P<rate>\d+)-(?P<policy>.+)-b(?P<block>\d+)$").unwrap()
    })
}

fn blocks_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"^\d+(,\d+)*$").unwrap())
}

#[derive(Clone, Debug)]
pub struct ParsedName {
    pub scenario: String,
    pub rate: i64,
    pub policy: String,
    pub block: i64,
}

pub fn parse_name(prefix: &str, name: &str) -> Option<ParsedName> {
    let rest = name.strip_prefix(&format!("{prefix}-"))?;
    let caps = name_re().captures(rest)?;
    Some(ParsedName {
        scenario: caps["scenario"].to_string(),
        rate: caps["rate"].parse().ok()?,
        policy: caps["policy"].to_string(),
        block: caps["block"].parse().ok()?,
    })
}

pub fn parse_headline(
    values: &[String],
    prefixes: &[String],
) -> Result<BTreeSet<(String, i64)>, String> {
    let mut pairs = BTreeSet::new();
    for value in values {
        let (prefix, blocks) = value.split_once(':').unwrap_or((value.as_str(), ""));
        if !prefixes.iter().any(|p| p == prefix) || !blocks_re().is_match(blocks) {
            return Err(format!(
                "--headline {value:?}: expected PREFIX:B[,B...] with PREFIX among {}",
                prefixes.join(", ")
            ));
        }
        for b in blocks.split(',') {
            let num = b
                .parse::<i64>()
                .map_err(|_| format!("--headline {value:?}: invalid block {b}"))?;
            pairs.insert((prefix.to_string(), num));
        }
    }
    Ok(pairs)
}

pub fn load_json_object(folder: &Path, file: &str, problems: &mut Vec<String>) -> Option<Value> {
    let folder_name = folder.file_name().unwrap().to_string_lossy();
    let path = folder.join(file);
    let bytes = match fs::read(&path) {
        Ok(b) => b,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            problems.push(format!("{folder_name}: {file} is missing"));
            return None;
        }
        Err(e) => {
            problems.push(format!("{folder_name}: {file} cannot be read: {e}"));
            return None;
        }
    };
    let text = match std::str::from_utf8(&bytes) {
        Ok(t) => t,
        Err(e) => {
            problems.push(format!("{folder_name}: {file} cannot be read: {e}"));
            return None;
        }
    };
    match serde_json::from_str::<Value>(text) {
        Ok(v) if v.is_object() => Some(v),
        Ok(_) => {
            problems.push(format!("{folder_name}: {file} is not a JSON object"));
            None
        }
        Err(e) => {
            problems.push(format!("{folder_name}: {file} cannot be read: {e}"));
            None
        }
    }
}

pub fn json_number_f64(v: Option<&Value>) -> Option<f64> {
    match v {
        Some(Value::Number(n)) => n.as_f64(),
        _ => None,
    }
}

#[derive(Clone, Debug)]
pub struct ReportRun {
    pub prefix: String,
    pub name: String,
    pub scenario: String,
    pub rate: String,
    pub rate_int: i64,
    pub policy: String,
    pub block: i64,
    pub checks: Option<Value>,
    pub env: Option<Value>,
    pub summary: Option<Value>,
    pub reasons: Vec<String>,
    pub label: Option<String>,
    pub events_counts: Option<HashMap<String, usize>>,
}

pub fn overloaded(run: &ReportRun) -> bool {
    let Some(checks) = &run.checks else {
        return false;
    };
    let peak = json_number_f64(checks.get("generator_cpu_peak_pct"));
    let limit = json_number_f64(checks.get("generator_cpu_limit_pct"));
    matches!((peak, limit), (Some(p), Some(l)) if p > l)
}

pub fn label(run: &ReportRun, rr: Option<&ReportRun>) -> &'static str {
    if overloaded(run) {
        return "measurement invalid";
    }
    let rr_invalid = rr.is_some_and(|r| {
        r.checks
            .as_ref()
            .and_then(|c| c.get("run_valid"))
            .and_then(|v| v.as_bool())
            != Some(true)
    });
    let rr_overloaded = rr.is_some_and(overloaded);
    let load_only =
        !run.reasons.is_empty() && run.reasons.iter().all(|r| load_reason_re().is_match(r));
    if run.rate_int == TESTBED_LIMIT_RATE && rr_invalid && !rr_overloaded {
        return if load_only {
            "testbed limit"
        } else {
            "measurement invalid"
        };
    }
    if rr.is_none() || rr_invalid {
        return "measurement invalid";
    }
    if run
        .reasons
        .iter()
        .any(|r| r.starts_with("dropped share exceeds 1%"))
    {
        return if load_only {
            "not sustained"
        } else {
            "measurement invalid"
        };
    }
    "other"
}

pub fn extract_reasons(checks: Option<&Value>) -> Vec<String> {
    let Some(raw) = checks.and_then(|c| c.get("invalid_reasons")) else {
        return Vec::new();
    };
    match raw {
        Value::Null => Vec::new(),
        Value::Array(arr) => {
            if arr.is_empty() {
                Vec::new()
            } else {
                arr.iter()
                    .map(|v| match v {
                        Value::String(s) => s.clone(),
                        other => other.to_string(),
                    })
                    .collect()
            }
        }
        Value::String(s) if s.is_empty() => Vec::new(),
        Value::String(s) => vec![s.clone()],
        other => vec![other.to_string()],
    }
}

pub fn collect<F, P>(
    prefix: &str,
    results: &Path,
    plan_fn: F,
    parse_fn: P,
    problems: &mut Vec<String>,
) -> Vec<ReportRun>
where
    F: Fn(&str, &[i64]) -> Vec<(String, EnvPairs)>,
    P: Fn(&str, &str) -> Option<ParsedName>,
{
    let mut folders: Vec<String> = if results.is_dir() {
        fs::read_dir(results)
            .ok()
            .into_iter()
            .flatten()
            .filter_map(|e| e.ok())
            .filter(|e| e.path().is_dir())
            .filter_map(|e| {
                let n = e.file_name().to_string_lossy().into_owned();
                if n.starts_with(&format!("{prefix}-")) {
                    Some(n)
                } else {
                    None
                }
            })
            .collect()
    } else {
        Vec::new()
    };
    folders.sort();

    if folders.is_empty() {
        let suffix = if results.is_dir() {
            String::new()
        } else {
            format!(" ({} does not exist)", results.display())
        };
        problems.push(format!("no run folders for prefix {prefix}{suffix}"));
    }

    let found: IndexMap<String, Option<ParsedName>> = folders
        .iter()
        .map(|name| (name.clone(), parse_fn(prefix, name)))
        .collect();
    for (name, parsed) in &found {
        if parsed.is_none() {
            problems.push(format!("{name}: name does not parse, ignored"));
        }
    }

    let block_set: BTreeSet<i64> = found
        .values()
        .filter_map(|p| p.as_ref().map(|x| x.block))
        .collect();
    let block_vec: Vec<i64> = block_set.into_iter().collect();
    let planned_list = plan_fn(prefix, &block_vec);

    // Pre-identify existing folders to load in parallel
    let to_load: Vec<String> = planned_list
        .iter()
        .filter(|(name, _)| found.contains_key(name))
        .map(|(name, _)| name.clone())
        .collect();

    struct LoadedFiles {
        checks: Option<Value>,
        env: Option<Value>,
        summary: Option<Value>,
        local_problems: Vec<String>,
    }

    let loaded_vec: Vec<(String, LoadedFiles)> = to_load
        .into_par_iter()
        .map(|name| {
            let folder = results.join(&name);
            let mut lp = Vec::new();
            let checks = load_json_object(&folder, "checks.json", &mut lp);
            let env = load_json_object(&folder, "env.json", &mut lp);
            let summary = load_json_object(&folder, "summary.json", &mut lp);
            (
                name,
                LoadedFiles {
                    checks,
                    env,
                    summary,
                    local_problems: lp,
                },
            )
        })
        .collect();
    let mut loaded_map: HashMap<String, LoadedFiles> = loaded_vec.into_iter().collect();

    let mut runs = Vec::with_capacity(planned_list.len());
    for (name, _) in &planned_list {
        let parsed = parse_fn(prefix, name).unwrap();
        let mut run = ReportRun {
            prefix: prefix.to_string(),
            name: name.clone(),
            scenario: parsed.scenario,
            rate: parsed.rate.to_string(),
            rate_int: parsed.rate,
            policy: parsed.policy,
            block: parsed.block,
            checks: None,
            env: None,
            summary: None,
            reasons: Vec::new(),
            label: None,
            events_counts: None,
        };
        if !found.contains_key(name) {
            problems.push(format!("{name}: folder is missing"));
        } else {
            let files = loaded_map.remove(name).unwrap();
            problems.extend(files.local_problems);
            if let Some(c) = &files.checks {
                if !c.get("run_valid").is_some_and(|v| v.is_boolean()) {
                    problems.push(format!(
                        "{name}: checks.json run_valid is not true or false"
                    ));
                }
            }
            run.reasons = extract_reasons(files.checks.as_ref());
            run.checks = files.checks;
            run.env = files.env;
            run.summary = files.summary;
        }
        runs.push(run);
    }

    let planned_names: HashSet<&str> = runs.iter().map(|r| r.name.as_str()).collect();
    for (name, parsed) in &found {
        if parsed.is_some() && !planned_names.contains(name.as_str()) {
            problems.push(format!("{name}: not a run of the plan, ignored"));
        }
    }
    runs
}

pub fn check_order(runs: &[&ReportRun]) -> usize {
    let mut bad = 0usize;
    let mut groups: IndexMap<(&str, i64, &str), Vec<&ReportRun>> = IndexMap::new();
    for &run in runs {
        groups
            .entry((run.prefix.as_str(), run.block, run.rate.as_str()))
            .or_default()
            .push(run);
    }
    for ((prefix, block, rate), group) in groups {
        let mut planned: Vec<&str> = Vec::new();
        let mut started: Vec<(IsoTimestamp, usize, &str)> = Vec::new();
        for run in group {
            let text_val = run.env.as_ref().and_then(|e| e.get("started_at"));
            let parsed = text_val
                .and_then(|v| v.as_str())
                .and_then(|s| parse_iso8601_order(s).ok());
            match parsed {
                Some(ts) => {
                    started.push((ts, planned.len(), run.name.as_str()));
                    planned.push(run.name.as_str());
                }
                None => {
                    if run.env.is_some() {
                        println!(
                            "{prefix} b{block} {rate}: MISMATCH {} started_at {} is not ISO-8601",
                            run.name,
                            fmt_val_repr(text_val)
                        );
                        bad += 1;
                    }
                }
            }
        }
        if started.iter().any(|(t, _, _)| t.aware) && started.iter().any(|(t, _, _)| !t.aware) {
            println!(
                "{prefix} b{block} {rate}: MISMATCH\n  mixed naive and timezone-aware started_at"
            );
            bad += 1;
            continue;
        }
        started.sort_by(|a, b| a.0.unix_ns.cmp(&b.0.unix_ns).then_with(|| a.1.cmp(&b.1)));
        let actual: Vec<&str> = started.iter().map(|(_, _, n)| *n).collect();
        let unique_stamps: HashSet<i128> = started.iter().map(|(ts, _, _)| ts.unix_ns).collect();
        let tied = unique_stamps.len() != started.len();
        if actual == planned && !tied {
            println!("{prefix} b{block} {rate}: OK");
        } else {
            let extra = if tied {
                "\n  two runs have the same started_at"
            } else {
                ""
            };
            println!(
                "{prefix} b{block} {rate}: MISMATCH\n  planned {}\n  actual  {}{extra}",
                planned.join(" "),
                actual.join(" ")
            );
            bad += 1;
        }
    }
    bad
}

pub fn py_repr_val(val: Option<&Value>) -> String {
    match val {
        None | Some(Value::Null) => "None".to_string(),
        Some(Value::Bool(true)) => "True".to_string(),
        Some(Value::Bool(false)) => "False".to_string(),
        Some(Value::Number(n)) => n.to_string(),
        Some(Value::String(s)) => s.clone(),
        Some(other) => other.to_string(),
    }
}

pub fn show_counter(counts: &IndexMap<String, usize>) -> String {
    let mut items: Vec<(&String, &usize)> = counts.iter().collect();
    items.sort_by(|a, b| b.1.cmp(a.1));
    items
        .into_iter()
        .map(|(v, c)| format!("{v} x{c}"))
        .collect::<Vec<_>>()
        .join(", ")
}

pub fn settings(prefix: &str, runs: &[&ReportRun]) {
    type Getter = fn(&Value) -> String;
    let cols: [(&str, Getter); 5] = [
        ("config_hash", |env| py_repr_val(env.get("config_hash"))),
        ("git_commit", |env| py_repr_val(env.get("git_commit"))),
        ("docker (ncpu, mem_total_bytes)", |env| {
            let d = env.get("docker").and_then(|v| v.as_object());
            format!(
                "({}, {})",
                py_repr_val(d.and_then(|m| m.get("ncpu"))),
                py_repr_val(d.and_then(|m| m.get("mem_total_bytes")))
            )
        }),
        ("(vus, rate_per_s)", |env| {
            let l = env.get("load").and_then(|v| v.as_object());
            format!(
                "({}, {})",
                py_repr_val(l.and_then(|m| m.get("vus"))),
                py_repr_val(l.and_then(|m| m.get("rate_per_s")))
            )
        }),
        ("proxy_config", |env| {
            let l = env.get("load").and_then(|v| v.as_object());
            py_repr_val(l.and_then(|m| m.get("proxy_config")))
        }),
    ];
    for (column, getter) in cols {
        let mut found: IndexMap<String, usize> = IndexMap::new();
        for &run in runs {
            if let Some(env) = &run.env {
                *found.entry(getter(env)).or_insert(0) += 1;
            }
        }
        println!(
            "{prefix} {column}: {} distinct: {}",
            found.len(),
            show_counter(&found)
        );
    }
}

pub fn ratio(runs: &[&ReportRun]) -> String {
    let valid = runs
        .iter()
        .filter(|r| {
            r.checks
                .as_ref()
                .and_then(|c| c.get("run_valid"))
                .and_then(|v| v.as_bool())
                == Some(true)
        })
        .count();
    format!("{valid}/{}", runs.len())
}

pub fn report<F>(
    prefixes: &[String],
    headline: &[String],
    plan_fn: F,
    results: &Path,
) -> Result<i32, String>
where
    F: Fn(&str, &[i64]) -> Vec<(String, EnvPairs)>,
{
    if prefixes.iter().collect::<HashSet<_>>().len() != prefixes.len() {
        return Err("a prefix is given twice: its runs would be counted twice".to_string());
    }
    let selection = parse_headline(headline, prefixes)?;
    let mut problems = Vec::new();
    let mut runs = Vec::new();
    for prefix in prefixes {
        runs.extend(collect(
            prefix,
            results,
            &plan_fn,
            parse_name,
            &mut problems,
        ));
    }
    for (prefix, block) in &selection {
        if !runs
            .iter()
            .any(|r| &r.prefix == prefix && r.block == *block)
        {
            problems.push(format!(
                "headline block {block} of prefix {prefix} has no run folders"
            ));
        }
    }

    println!("RECORDS");
    if problems.is_empty() {
        println!("OK: every run has checks.json, env.json and summary.json");
    } else {
        println!("{}", problems.join("\n"));
    }

    println!("\nORDER");
    let env_runs: Vec<&ReportRun> = runs.iter().filter(|r| r.env.is_some()).collect();
    let mismatches = check_order(&env_runs);

    println!("\nSETTINGS");
    for prefix in prefixes {
        let own: Vec<&ReportRun> = runs.iter().filter(|r| &r.prefix == prefix).collect();
        settings(prefix, &own);
    }

    // Build rr index before mutating labels
    let mut rr_indices: HashMap<(String, String, i64, i64), usize> = HashMap::new();
    for (idx, run) in runs.iter().enumerate() {
        if run.checks.is_some() && run.policy == "rr" {
            rr_indices.insert(
                (
                    run.prefix.clone(),
                    run.scenario.clone(),
                    run.rate_int,
                    run.block,
                ),
                idx,
            );
        }
    }
    let mut invalid_indices = Vec::new();
    for idx in 0..runs.len() {
        let is_invalid = runs[idx]
            .checks
            .as_ref()
            .is_some_and(|c| c.get("run_valid").and_then(|v| v.as_bool()) != Some(true));
        if is_invalid {
            let rr = rr_indices
                .get(&(
                    runs[idx].prefix.clone(),
                    runs[idx].scenario.clone(),
                    runs[idx].rate_int,
                    runs[idx].block,
                ))
                .map(|&i| &runs[i]);
            let lbl = label(&runs[idx], rr).to_string();
            runs[idx].label = Some(lbl);
            invalid_indices.push(idx);
        }
    }

    println!("\nLABELS");
    for &idx in &invalid_indices {
        println!(
            "{}: {}",
            runs[idx].name,
            runs[idx].label.as_deref().unwrap()
        );
    }

    println!("\nCOUNTS");
    let counted: Vec<&ReportRun> = runs.iter().filter(|r| r.checks.is_some()).collect();
    let keys: BTreeSet<(&str, &str, i64)> = counted
        .iter()
        .map(|r| (r.prefix.as_str(), r.scenario.as_str(), r.rate_int))
        .collect();
    for (prefix, scenario, rate) in keys {
        let group: Vec<&ReportRun> = counted
            .iter()
            .copied()
            .filter(|r| r.prefix == prefix && r.scenario == scenario && r.rate_int == rate)
            .collect();
        let mut policy_order: Vec<&str> = Vec::new();
        for &r in &group {
            if !policy_order.contains(&r.policy.as_str()) {
                policy_order.push(r.policy.as_str());
            }
        }
        let policies_str = policy_order
            .into_iter()
            .map(|p| {
                let sub: Vec<&ReportRun> =
                    group.iter().copied().filter(|r| r.policy == p).collect();
                format!("{p} {}", ratio(&sub))
            })
            .collect::<Vec<_>>()
            .join(" ");
        let mut label_counts: BTreeMap<&str, usize> = BTreeMap::new();
        for &r in &group {
            if let Some(l) = &r.label {
                *label_counts.entry(l.as_str()).or_insert(0) += 1;
            }
        }
        let labels_str = if label_counts.is_empty() {
            "none".to_string()
        } else {
            label_counts
                .into_iter()
                .map(|(k, v)| format!("{k} {v}"))
                .collect::<Vec<_>>()
                .join(", ")
        };
        println!(
            "{prefix} {scenario} {rate}: {} valid; {policies_str}; labels: {labels_str}",
            ratio(&group)
        );
    }

    if !selection.is_empty() {
        let chosen: Vec<&ReportRun> = counted
            .iter()
            .copied()
            .filter(|r| selection.contains(&(r.prefix.clone(), r.block)))
            .collect();
        let header_parts: Vec<String> = prefixes
            .iter()
            .filter_map(|p| {
                let bs: Vec<String> = selection
                    .iter()
                    .filter(|(sp, _)| sp == p)
                    .map(|(_, b)| b.to_string())
                    .collect();
                if bs.is_empty() {
                    None
                } else {
                    Some(format!("{p}:{}", bs.join(",")))
                }
            })
            .collect();
        println!("\nHEADLINE {}", header_parts.join(" "));
        let rates: BTreeSet<i64> = chosen.iter().map(|r| r.rate_int).collect();
        let per_rate: Vec<String> = rates
            .iter()
            .map(|&rate| {
                let sub: Vec<&ReportRun> = chosen
                    .iter()
                    .copied()
                    .filter(|r| r.rate_int == rate)
                    .collect();
                format!("{rate} {}", ratio(&sub))
            })
            .collect();
        println!("per rate: {}", per_rate.join(" "));
        for rate in rates {
            let at_rate: Vec<&ReportRun> = chosen
                .iter()
                .copied()
                .filter(|r| r.rate_int == rate)
                .collect();
            let pols: Vec<String> = POLICIES
                .iter()
                .filter(|&&p| at_rate.iter().any(|r| r.policy == p))
                .map(|&p| {
                    let sub: Vec<&ReportRun> =
                        at_rate.iter().copied().filter(|r| r.policy == p).collect();
                    format!("{p} {}", ratio(&sub))
                })
                .collect();
            println!("rate {rate}: {}", pols.join(" "));
        }
    }

    println!("\nINVALID");
    for &idx in &invalid_indices {
        let run = &runs[idx];
        let checks = run.checks.as_ref().unwrap();
        let dropped = json_number_f64(checks.get("dropped_share"));
        let peak = json_number_f64(checks.get("generator_cpu_peak_pct"));
        let dropped_s = match dropped {
            Some(d) => format!("{:.2}%", d * 100.0),
            None => "n/a".to_string(),
        };
        let peak_s = match peak {
            Some(p) => format!("{}%", format_python_g(p, 6)),
            None => "n/a".to_string(),
        };
        let reasons_s = if run.reasons.is_empty() {
            "no reasons".to_string()
        } else {
            run.reasons.join("; ")
        };
        println!(
            "{} | {} | dropped {dropped_s} | generator CPU peak {peak_s} | {reasons_s}",
            run.name,
            run.label.as_deref().unwrap()
        );
    }

    Ok(if !problems.is_empty() || mismatches > 0 {
        1
    } else {
        0
    })
}

pub fn main<F>(prefixes: &[String], headline: &[String], plan_fn: F, results: &Path) -> i32
where
    F: Fn(&str, &[i64]) -> Vec<(String, EnvPairs)>,
{
    match report(prefixes, headline, plan_fn, results) {
        Ok(code) => code,
        Err(err) => {
            eprintln!("pb25: {err}");
            1
        }
    }
}
