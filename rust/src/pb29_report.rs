use indexmap::IndexMap;
use rayon::prelude::*;
use regex::Regex;
use serde::Deserialize;
use serde_json::Value;
use std::borrow::Cow;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs::{self, File};
use std::io::{BufRead, BufReader};
use std::path::Path;
use std::sync::OnceLock;

use crate::pb25::BLOCKS;
use crate::pb25_report::{
    check_order, extract_reasons, json_number_f64, load_json_object, py_repr_val, ratio, settings,
    show_counter, ParsedName, ReportRun,
};
use crate::pb26_report::label;
use crate::pb27_report::{class_p95, events, metric, success_rate};
use crate::pb29::{plan, PART_A_VARIANTS, PART_B_VARIANTS};
use crate::pb50::{format_python_g, median_f64};

fn name_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"^(?P<scenario>e0[45]|ac50)-(?P<rate>\d+)-(?P<policy>.+)-b(?P<block>\d+)$")
            .unwrap()
    })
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

#[derive(Deserialize)]
struct FaultClearedLine<'a> {
    #[serde(borrow)]
    event: Cow<'a, str>,
    received: Option<i64>,
    failed: Option<i64>,
}

#[derive(Clone, Debug, Default)]
struct Ac50Faults {
    injected: bool,
    cleared: bool,
    received: Option<i64>,
    failed: Option<i64>,
}

fn trim_trailing_newline(mut b: &[u8]) -> &[u8] {
    if b.last() == Some(&b'\n') {
        b = &b[..b.len() - 1];
    }
    if b.last() == Some(&b'\r') {
        b = &b[..b.len() - 1];
    }
    b
}

fn read_ac50_faults(folder: &Path, folder_name: &str, problems: &mut Vec<String>) -> Ac50Faults {
    let path = folder.join("events.jsonl");
    let mut info = Ac50Faults::default();
    let Ok(file) = File::open(&path) else {
        return info;
    };
    let mut reader = BufReader::with_capacity(64 * 1024, file);
    let mut buf = Vec::new();
    loop {
        buf.clear();
        let Ok(n) = reader.read_until(b'\n', &mut buf) else {
            break;
        };
        if n == 0 {
            break;
        }
        let line_bytes = trim_trailing_newline(&buf);
        let Ok(line) = std::str::from_utf8(line_bytes) else {
            break;
        };
        let Ok(ev) = serde_json::from_str::<FaultClearedLine>(line) else {
            continue;
        };
        match ev.event.as_ref() {
            "fault_injected" => info.injected = true,
            "fault_cleared" => {
                info.cleared = true;
                info.received = ev.received;
                info.failed = ev.failed;
            }
            _ => {}
        }
    }
    if !info.injected {
        problems.push(format!(
            "{folder_name}: events.jsonl has no fault_injected event"
        ));
    }
    if !info.cleared {
        problems.push(format!(
            "{folder_name}: events.jsonl has no fault_cleared event"
        ));
    }
    info
}

fn fmt_opt(v: Option<f64>, decimals: usize, suffix: &str) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => format!("{x:.decimals$}{suffix}"),
    }
}

fn fmt_signed(v: Option<f64>, suffix: &str) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => format!("{x:+.2}{suffix}"),
    }
}

fn fmt_i64_opt(v: Option<i64>) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => x.to_string(),
    }
}

fn median_opt(vals: &[Option<f64>]) -> Option<f64> {
    let present: Vec<f64> = vals.iter().filter_map(|&v| v).collect();
    if present.is_empty() {
        None
    } else {
        Some(median_f64(&present))
    }
}

fn fmt_med_range(vals: &[Option<f64>], decimals: usize, unit: &str) -> String {
    let present: Vec<f64> = vals.iter().filter_map(|&v| v).collect();
    if present.is_empty() {
        return format!("n/a (n 0/{})", vals.len());
    }
    let med = median_f64(&present);
    let min = present
        .iter()
        .copied()
        .min_by(|a, b| a.total_cmp(b))
        .unwrap();
    let max = present
        .iter()
        .copied()
        .max_by(|a, b| a.total_cmp(b))
        .unwrap();
    format!(
        "{med:.decimals$}{unit} ({min:.decimals$} to {max:.decimals$}, n {}/{})",
        present.len(),
        vals.len()
    )
}

fn fallback_pct(run: &ReportRun) -> Option<f64> {
    run.checks
        .as_ref()?
        .get("fallback_rate")
        .and_then(|v| json_number_f64(Some(v)))
        .map(|f| f * 100.0)
}

fn dropped_pct(run: &ReportRun) -> Option<f64> {
    run.checks
        .as_ref()?
        .get("dropped_share")
        .and_then(|v| json_number_f64(Some(v)))
        .map(|d| d * 100.0)
}

fn failed_count(run: &ReportRun) -> Option<f64> {
    let attempts = metric(run, "http_reqs{scenario:measure}", "count")?;
    let successes = metric(run, "measured_successful_requests", "count")?;
    Some((attempts - successes).max(0.0))
}

fn percent_diff(new: Option<f64>, base: Option<f64>) -> Option<f64> {
    match (new, base) {
        (Some(n), Some(b)) if b != 0.0 => Some((n - b) / b * 100.0),
        _ => None,
    }
}

fn print_part_a(runs: &[ReportRun], scen: &str, title: &str) {
    let scen_runs: Vec<&ReportRun> = runs
        .iter()
        .filter(|r| r.scenario == scen && r.checks.is_some())
        .collect();
    if scen_runs.is_empty() {
        return;
    }
    println!("\n{title}");
    for &run in &scen_runs {
        let valid_s = if run.label.is_none() {
            "valid"
        } else {
            "INVALID"
        };
        let drop_s = fmt_opt(dropped_pct(run), 2, "%");
        let p95_s = fmt_opt(metric(run, "measured_success_duration", "p(95)"), 2, "");
        let p99_s = fmt_opt(metric(run, "measured_success_duration", "p(99)"), 2, "");
        let fb_s = fmt_opt(fallback_pct(run), 2, "%");
        let fail_s = match failed_count(run) {
            Some(n) => format!("{n:.0}"),
            None => "n/a".to_string(),
        };
        let cpu = fmt_opt(class_p95(run, "cpu"), 2, "");
        let io = fmt_opt(class_p95(run, "io"), 2, "");
        let light = fmt_opt(class_p95(run, "light"), 2, "");
        println!(
            "{} | {valid_s} | drop {drop_s} | p95 {p95_s} | p99 {p99_s} | fb {fb_s} | err {fail_s} | cpu {cpu} io {io} light {light}",
            run.name
        );
    }

    println!("Medians (valid runs only) & paired P95 diff vs full:");
    let mut index: HashMap<(&str, i64, &str), &ReportRun> = HashMap::new();
    for &r in &scen_runs {
        if r.label.is_none() {
            index.insert((r.prefix.as_str(), r.block, r.policy.as_str()), r);
        }
    }
    for &(variant, _) in PART_A_VARIANTS {
        let all_v: Vec<&ReportRun> = scen_runs
            .iter()
            .copied()
            .filter(|r| r.policy == variant)
            .collect();
        let valid_v: Vec<&ReportRun> = all_v
            .iter()
            .copied()
            .filter(|r| r.label.is_none())
            .collect();
        let p95s: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| metric(r, "measured_success_duration", "p(95)"))
            .collect();
        let p99s: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| metric(r, "measured_success_duration", "p(99)"))
            .collect();
        let fbs: Vec<Option<f64>> = valid_v.iter().map(|r| fallback_pct(r)).collect();
        let errs: Vec<Option<f64>> = valid_v.iter().map(|r| failed_count(r)).collect();

        let pair_diff_str = if variant == "full" {
            "control".to_string()
        } else {
            let mut pct_diffs = Vec::new();
            for &r in &valid_v {
                if let Some(&ctrl) = index.get(&(r.prefix.as_str(), r.block, "full")) {
                    pct_diffs.push(percent_diff(
                        metric(r, "measured_success_duration", "p(95)"),
                        metric(ctrl, "measured_success_duration", "p(95)"),
                    ));
                }
            }
            let n_pairs = pct_diffs.iter().filter(|d| d.is_some()).count();
            format!(
                "P95 vs full {} (n {n_pairs})",
                fmt_signed(median_opt(&pct_diffs), "%")
            )
        };
        println!(
            "  {variant:13} (valid {}/{}): p95 {} | p99 {} | fb {} | err {} | {pair_diff_str}",
            valid_v.len(),
            all_v.len(),
            fmt_med_range(&p95s, 2, " ms"),
            fmt_med_range(&p99s, 2, " ms"),
            fmt_med_range(&fbs, 2, "%"),
            fmt_med_range(&errs, 0, ""),
        );
    }
}

fn print_part_b(runs: &[ReportRun], ac50_info: &HashMap<String, Ac50Faults>) {
    let b_runs: Vec<&ReportRun> = runs
        .iter()
        .filter(|r| r.scenario == "ac50" && r.checks.is_some())
        .collect();
    if b_runs.is_empty() {
        return;
    }
    println!("\nPART B: AC-50 2x2 ERROR AWARENESS x PASSIVE HEALTH");
    for &run in &b_runs {
        let valid_s = if run.label.is_none() {
            "valid"
        } else {
            "INVALID"
        };
        let suc_s = fmt_opt(success_rate(run).map(|s| s * 100.0), 3, "%");
        let err_s = match failed_count(run) {
            Some(n) => format!("{n:.0}"),
            None => "n/a".to_string(),
        };
        let p95_s = fmt_opt(metric(run, "measured_success_duration", "p(95)"), 2, "");
        let fb_s = fmt_opt(fallback_pct(run), 2, "%");
        let info = ac50_info.get(&run.name);
        let ev = run.events_counts.as_ref();
        let ej = ev.and_then(|e| e.get("ejected")).copied().unwrap_or(0);
        let eb = ev
            .and_then(|e| e.get("ejection_blocked"))
            .copied()
            .unwrap_or(0);
        let cl = ev.and_then(|e| e.get("closed")).copied().unwrap_or(0);
        println!(
            "{} | {valid_s} | success {suc_s} | k6_fail {err_s} | p95 {p95_s} | fb {fb_s} | w1_fault {}/{} | ejected {ej} | blocked {eb} | closed {cl}",
            run.name,
            fmt_i64_opt(info.and_then(|i| i.failed)),
            fmt_i64_opt(info.and_then(|i| i.received)),
        );
    }

    println!("Cell medians (valid runs only):");
    for &(variant, _) in PART_B_VARIANTS {
        let all_v: Vec<&ReportRun> = b_runs
            .iter()
            .copied()
            .filter(|r| r.policy == variant)
            .collect();
        let valid_v: Vec<&ReportRun> = all_v
            .iter()
            .copied()
            .filter(|r| r.label.is_none())
            .collect();
        let sucs: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| success_rate(r).map(|s| s * 100.0))
            .collect();
        let k6_fails: Vec<Option<f64>> = valid_v.iter().map(|r| failed_count(r)).collect();
        let w1_fails: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| {
                ac50_info
                    .get(&r.name)
                    .and_then(|i| i.failed)
                    .map(|x| x as f64)
            })
            .collect();
        let ejects: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| {
                r.events_counts
                    .as_ref()
                    .map(|e| e.get("ejected").copied().unwrap_or(0) as f64)
            })
            .collect();
        let p95s: Vec<Option<f64>> = valid_v
            .iter()
            .map(|r| metric(r, "measured_success_duration", "p(95)"))
            .collect();
        println!(
            "  {variant:16} (valid {}/{}): success {} | k6_fail {} | w1_fault_fail {} | ejected {} | p95 {}",
            valid_v.len(),
            all_v.len(),
            fmt_med_range(&sucs, 3, "%"),
            fmt_med_range(&k6_fails, 0, ""),
            fmt_med_range(&w1_fails, 0, ""),
            fmt_med_range(&ejects, 0, ""),
            fmt_med_range(&p95s, 2, " ms"),
        );
    }
}

fn collect_prefix(
    prefix: &str,
    part_filter: Option<&str>,
    results: &Path,
    problems: &mut Vec<String>,
) -> Vec<ReportRun> {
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

    let chosen_plan = plan(prefix, BLOCKS, part_filter);
    let chosen_names: HashSet<&str> = chosen_plan.iter().map(|(n, _)| n.as_str()).collect();
    let full_plan = plan(prefix, BLOCKS, None);
    let full_names: HashSet<&str> = full_plan.iter().map(|(n, _)| n.as_str()).collect();

    let mut found_chosen: HashSet<String> = HashSet::new();
    for name in &folders {
        if parse_name(prefix, name).is_none() {
            problems.push(format!("{name}: name does not parse, ignored"));
        } else if chosen_names.contains(name.as_str()) {
            found_chosen.insert(name.clone());
        } else if !full_names.contains(name.as_str()) {
            problems.push(format!("{name}: not a run of the plan, ignored"));
        }
    }

    struct LoadedFiles {
        checks: Option<Value>,
        env: Option<Value>,
        summary: Option<Value>,
        local_problems: Vec<String>,
    }

    let to_load: Vec<String> = chosen_plan
        .iter()
        .filter(|(name, _)| found_chosen.contains(name))
        .map(|(name, _)| name.clone())
        .collect();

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

    let mut runs = Vec::with_capacity(loaded_map.len());
    for (name, _) in &chosen_plan {
        if let Some(files) = loaded_map.remove(name) {
            problems.extend(files.local_problems);
            if let Some(c) = &files.checks {
                if !c.get("run_valid").is_some_and(|v| v.is_boolean()) {
                    problems.push(format!(
                        "{name}: checks.json run_valid is not true or false"
                    ));
                }
            }
            let parsed = parse_name(prefix, name).unwrap();
            runs.push(ReportRun {
                prefix: prefix.to_string(),
                name: name.clone(),
                scenario: parsed.scenario,
                rate: parsed.rate.to_string(),
                rate_int: parsed.rate,
                policy: parsed.policy,
                block: parsed.block,
                reasons: extract_reasons(files.checks.as_ref()),
                checks: files.checks,
                env: files.env,
                summary: files.summary,
                label: None,
                events_counts: None,
            });
        }
    }
    runs
}

pub fn report(
    prefixes: &[String],
    part_filter: Option<&str>,
    results: &Path,
) -> Result<i32, String> {
    let unique: HashSet<&String> = prefixes.iter().collect();
    if unique.len() != prefixes.len() {
        return Err("a prefix is given twice: its runs would be counted twice".to_string());
    }
    let mut problems = Vec::new();
    let mut runs = Vec::new();
    for prefix in prefixes {
        runs.extend(collect_prefix(prefix, part_filter, results, &mut problems));
    }

    let mut by_cell: HashMap<(&str, &str, i64), Vec<&str>> = HashMap::new();
    for r in &runs {
        by_cell
            .entry((r.scenario.as_str(), r.policy.as_str(), r.block))
            .or_default()
            .push(r.name.as_str());
    }
    for (name, _) in plan("p", BLOCKS, part_filter) {
        let parsed = parse_name("p", &name).unwrap();
        match by_cell.get(&(
            parsed.scenario.as_str(),
            parsed.policy.as_str(),
            parsed.block,
        )) {
            None => {
                if prefixes.len() == 1 {
                    let expected = name.replacen("p-", &format!("{}-", prefixes[0]), 1);
                    problems.push(format!("{expected}: folder is missing"));
                } else {
                    problems.push(format!(
                        "{}-{}-{}-b{}: folder is missing across prefixes ({})",
                        parsed.scenario,
                        parsed.rate,
                        parsed.policy,
                        parsed.block,
                        prefixes.join(", ")
                    ));
                }
            }
            Some(folders) if folders.len() > 1 => {
                problems.push(format!(
                    "{}-{}-{}-b{}: duplicate cell across prefixes ({})",
                    parsed.scenario,
                    parsed.rate,
                    parsed.policy,
                    parsed.block,
                    folders.join(", ")
                ));
            }
            Some(_) => {}
        }
    }

    type ExtraRes = (
        Option<Value>,
        Option<HashMap<String, usize>>,
        Option<Ac50Faults>,
        Vec<String>,
    );
    let extra_res: Vec<ExtraRes> = runs
        .par_iter()
        .map(|run| {
            let folder = results.join(&run.name);
            let mut lp = Vec::new();
            let summary = if run.env.is_some() {
                if let Some(s) = &run.summary {
                    Some(s.clone())
                } else {
                    let mut dummy = Vec::new();
                    load_json_object(&folder, "summary.json", &mut dummy)
                }
            } else {
                None
            };
            let ev = if folder.is_dir() {
                events(&folder, &mut lp)
            } else {
                None
            };
            let ac50 = if run.env.is_some() && run.scenario == "ac50" && folder.is_dir() {
                Some(read_ac50_faults(&folder, &run.name, &mut lp))
            } else {
                None
            };
            (summary, ev, ac50, lp)
        })
        .collect();

    let mut ac50_info: HashMap<String, Ac50Faults> = HashMap::new();
    for (run, (summary, ev, ac50, lp)) in runs.iter_mut().zip(extra_res.into_iter()) {
        run.summary = summary;
        run.events_counts = ev;
        if let Some(info) = ac50 {
            ac50_info.insert(run.name.clone(), info);
        }
        problems.extend(lp);
    }

    println!("RECORDS");
    if problems.is_empty() {
        println!("OK: every run has checks.json, env.json, summary.json and events.jsonl");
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
        for column in ["weak", "mix", "duration", "faults", "worker_config", "seed"] {
            let mut found: IndexMap<String, usize> = IndexMap::new();
            for &run in &own {
                if let Some(env) = &run.env {
                    let val = env.get("load").and_then(|l| l.get(column));
                    *found.entry(py_repr_val(val)).or_insert(0) += 1;
                }
            }
            println!(
                "{prefix} {column}: {} distinct: {}",
                found.len(),
                show_counter(&found)
            );
        }
    }

    let mut invalid_indices = Vec::new();
    for (idx, run) in runs.iter_mut().enumerate() {
        if run
            .checks
            .as_ref()
            .is_some_and(|c| c.get("run_valid").and_then(|v| v.as_bool()) != Some(true))
        {
            run.label = Some(label(run).to_string());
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
    for prefix in prefixes {
        for scen in ["e04", "e05", "ac50"] {
            let group: Vec<&ReportRun> = counted
                .iter()
                .copied()
                .filter(|r| &r.prefix == prefix && r.scenario == scen)
                .collect();
            if group.is_empty() {
                continue;
            }
            let variants: Vec<&str> = if scen == "ac50" {
                PART_B_VARIANTS.iter().map(|(v, _)| *v).collect()
            } else {
                PART_A_VARIANTS.iter().map(|(v, _)| *v).collect()
            };
            let var_str = variants
                .into_iter()
                .filter_map(|v| {
                    let sub: Vec<&ReportRun> =
                        group.iter().copied().filter(|r| r.policy == v).collect();
                    if sub.is_empty() {
                        None
                    } else {
                        Some(format!("{v} {}", ratio(&sub)))
                    }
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
                "{prefix} {scen}: {} valid; {var_str}; labels: {labels_str}",
                ratio(&group)
            );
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

    print_part_a(
        &runs,
        "e04",
        "PART A: E04 COMPONENT ABLATIONS (equal workers, 2400 req/s)",
    );
    print_part_a(
        &runs,
        "e05",
        "PART A: E05 COMPONENT ABLATIONS (WEAK=a, 2940 req/s)",
    );
    print_part_b(&runs, &ac50_info);

    println!(
        "\nCAVEATS (PB-56): fixed-weights shifts traffic-average weights on 70% light (C up, L down vs full); \
         ignore-class mixes classes in one latency EWMA; score-all can drop error awareness when any worker \
         expires after 10 s (read score-all without upstream errors and check fallback_rate)."
    );

    Ok(if !problems.is_empty() || mismatches > 0 {
        1
    } else {
        0
    })
}

pub fn main(prefixes: &[String], part_filter: Option<&str>, results: &Path) -> i32 {
    match report(prefixes, part_filter, results) {
        Ok(code) => code,
        Err(err) => {
            eprintln!("pb29: {err}");
            1
        }
    }
}
