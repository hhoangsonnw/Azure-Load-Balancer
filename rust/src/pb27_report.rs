use indexmap::IndexMap;
use rayon::prelude::*;
use serde::Deserialize;
use serde_json::Value;
use std::borrow::Cow;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs;
use std::path::Path;

use crate::pb24::EnvPairs;
use crate::pb25_report::{
    check_order, collect, json_number_f64, load_json_object, parse_name, py_repr_val, ratio,
    settings, show_counter, ReportRun,
};
use crate::pb26_report::label;
use crate::pb50::{format_python_g, median_f64};

pub const P95_PCT: i64 = -10;
pub const SUCCESS_PP: f64 = 0.5;
pub const MIN_PAIRS: usize = 5;
pub const CLASSES: &[&str] = &["cpu", "io", "light"];

#[derive(Deserialize)]
struct EventNameOnly<'a> {
    #[serde(borrow)]
    event: Cow<'a, str>,
}

pub fn events(folder: &Path, problems: &mut Vec<String>) -> Option<HashMap<String, usize>> {
    use std::io::{BufRead, BufReader};

    let folder_name = folder.file_name().unwrap().to_string_lossy();
    let path = folder.join("events.jsonl");
    let file = match fs::File::open(&path) {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            problems.push(format!("{folder_name}: events.jsonl is missing"));
            return None;
        }
        Err(e) => {
            problems.push(format!("{folder_name}: events.jsonl cannot be read: {e}"));
            return None;
        }
    };
    let mut reader = BufReader::with_capacity(64 * 1024, file);
    let mut buf = Vec::new();
    let mut found: HashMap<String, usize> = HashMap::new();
    let mut number = 0usize;
    loop {
        buf.clear();
        match reader.read_until(b'\n', &mut buf) {
            Ok(0) => break,
            Ok(_) => {}
            Err(e) => {
                problems.push(format!("{folder_name}: events.jsonl cannot be read: {e}"));
                return None;
            }
        }
        number += 1;
        let mut line_bytes = buf.as_slice();
        if let Some(stripped) = line_bytes.strip_suffix(b"\n") {
            line_bytes = stripped;
        }
        if let Some(stripped) = line_bytes.strip_suffix(b"\r") {
            line_bytes = stripped;
        }
        let line = match std::str::from_utf8(line_bytes) {
            Ok(t) => t,
            Err(e) => {
                problems.push(format!("{folder_name}: events.jsonl cannot be read: {e}"));
                return None;
            }
        };
        match serde_json::from_str::<EventNameOnly>(line) {
            Ok(ev) => {
                *found.entry(ev.event.into_owned()).or_insert(0) += 1;
            }
            Err(_) => {
                problems.push(format!(
                    "{folder_name}: events.jsonl line {number} is not an event"
                ));
            }
        }
    }
    for name in ["run_start", "run_end"] {
        if found.get(name).copied().unwrap_or(0) == 0 {
            problems.push(format!("{folder_name}: events.jsonl has no {name} event"));
        }
    }
    Some(found)
}

pub fn metric(run: &ReportRun, key: &str, field: &str) -> Option<f64> {
    let item = run
        .summary
        .as_ref()?
        .get("metrics")?
        .get(key)?
        .as_object()?;
    json_number_f64(item.get(field))
}

pub fn success_rate(run: &ReportRun) -> Option<f64> {
    let attempts = metric(run, "http_reqs{scenario:measure}", "count")?;
    if attempts == 0.0 {
        return None;
    }
    let successes = metric(run, "measured_successful_requests", "count")?;
    Some(successes / attempts)
}

pub fn class_p95(run: &ReportRun, cls: &str) -> Option<f64> {
    let item = run
        .checks
        .as_ref()?
        .get("class_latency")?
        .get(cls)?
        .as_object()?;
    json_number_f64(item.get("p95_ms"))
}

pub fn pairs<'a>(
    runs: &'a [ReportRun],
    policy: &str,
    base: &str,
) -> Vec<(&'a str, i64, &'a ReportRun, &'a ReportRun)> {
    let mut index: BTreeMap<(&str, i64, &str), &ReportRun> = BTreeMap::new();
    for run in runs {
        if run.checks.is_some() {
            index.insert((run.prefix.as_str(), run.block, run.policy.as_str()), run);
        }
    }
    let mut found = Vec::new();
    for (&(prefix, block, name), &run) in &index {
        if name == policy {
            if let Some(&other) = index.get(&(prefix, block, base)) {
                let run_valid = run
                    .checks
                    .as_ref()
                    .and_then(|c| c.get("run_valid"))
                    .and_then(|v| v.as_bool())
                    == Some(true);
                let other_valid = other
                    .checks
                    .as_ref()
                    .and_then(|c| c.get("run_valid"))
                    .and_then(|v| v.as_bool())
                    == Some(true);
                if run_valid && other_valid {
                    found.push((prefix, block, run, other));
                }
            }
        }
    }
    found
}

pub fn percent(new: Option<f64>, old: Option<f64>) -> Option<f64> {
    match (new, old) {
        (Some(n), Some(o)) if o != 0.0 => Some((n - o) / o * 100.0),
        _ => None,
    }
}

fn show_signed2(v: Option<f64>) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => format!("{x:+.2}"),
    }
}

fn show_signed3(v: Option<f64>) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => format!("{x:+.3}"),
    }
}

fn show_3(v: Option<f64>) -> String {
    match v {
        None => "n/a".to_string(),
        Some(x) => format!("{x:.3}"),
    }
}

fn median_opt(values: &[Option<f64>]) -> Option<f64> {
    let vals: Vec<f64> = values.iter().filter_map(|&v| v).collect();
    if vals.is_empty() {
        None
    } else {
        Some(median_f64(&vals))
    }
}

pub fn h1(runs: &[ReportRun], suffix: &str) {
    let title = if suffix.is_empty() {
        "passive health ON (primary)"
    } else {
        "passive health OFF (matched runs)"
    };
    let found = pairs(runs, &format!("halb{suffix}"), &format!("lr{suffix}"));
    println!(
        "\nH1 {title}: {} valid pairs (HALB and Least Requests both valid in the same block)",
        found.len()
    );
    if found.is_empty() && suffix.is_empty() {
        println!("no valid pair: nothing to compare");
    }
    let mut diffs: Vec<Option<f64>> = Vec::new();
    let mut successes: Vec<Option<f64>> = Vec::new();
    let mut per_class: HashMap<&str, Vec<Option<f64>>> =
        CLASSES.iter().map(|&c| (c, Vec::new())).collect();

    for (prefix, block, halb, lr) in &found {
        let diff = percent(
            metric(halb, "measured_success_duration", "p(95)"),
            metric(lr, "measured_success_duration", "p(95)"),
        );
        let delta = match (success_rate(halb), success_rate(lr)) {
            (Some(h), Some(l)) => Some((h - l) * 100.0),
            _ => None,
        };
        diffs.push(diff);
        successes.push(delta);
        let mut class_parts = Vec::with_capacity(CLASSES.len());
        for &cls in CLASSES {
            let val = percent(class_p95(halb, cls), class_p95(lr, cls));
            per_class.get_mut(cls).unwrap().push(val);
            class_parts.push(format!("{cls} P95 diff {}%", show_signed2(val)));
        }
        println!(
            "{prefix} b{block}: P95 diff {}% | success diff {} pp | {}",
            show_signed2(diff),
            show_signed3(delta),
            class_parts.join(" | ")
        );
    }
    if found.is_empty() {
        return;
    }
    let low = median_opt(&diffs);
    let rate = median_opt(&successes);
    let worst = successes
        .iter()
        .filter_map(|&v| v.map(f64::abs))
        .max_by(|a, b| a.total_cmp(b));
    let min_diff = diffs
        .iter()
        .filter_map(|&v| v)
        .min_by(|a, b| a.total_cmp(b));
    let max_diff = diffs
        .iter()
        .filter_map(|&v| v)
        .max_by(|a, b| a.total_cmp(b));
    let per_cls_str: Vec<String> = CLASSES
        .iter()
        .map(|&cls| format!("{cls} {}%", show_signed2(median_opt(&per_class[cls]))))
        .collect();
    println!(
        "median paired P95 diff {}% (n {}, range {} to {}); median success diff {} pp (largest absolute {} pp); per class median P95 diff: {}",
        show_signed2(low),
        found.len(),
        show_signed2(min_diff),
        show_signed2(max_diff),
        show_signed3(rate),
        show_3(worst),
        per_cls_str.join(", ")
    );
    let n_part = if suffix.is_empty() {
        format!(
            "n >= {MIN_PAIRS}: {}; ",
            if found.len() >= MIN_PAIRS {
                "yes"
            } else {
                "NO"
            }
        )
    } else {
        String::new()
    };
    let p95_ok = match low {
        None => "n/a",
        Some(v) if v <= (P95_PCT as f64) => "yes",
        Some(_) => "NO",
    };
    let suc_ok = match rate {
        None => "n/a",
        Some(v) if v.abs() <= SUCCESS_PP => "yes",
        Some(_) => "NO",
    };
    println!(
        "criteria: {n_part}median P95 diff <= {P95_PCT}%: {p95_ok}; median success diff within {SUCCESS_PP} pp: {suc_ok}"
    );
}

pub fn report<F>(prefixes: &[String], plan_fn: F, results: &Path) -> Result<i32, String>
where
    F: Fn(&str, &[i64], bool) -> Vec<(String, EnvPairs)>,
{
    let unique: HashSet<&String> = prefixes.iter().collect();
    if unique.len() != prefixes.len() {
        return Err("a prefix is given twice: its runs would be counted twice".to_string());
    }
    let mut problems = Vec::new();
    let mut runs = Vec::new();
    let planned_fn = |prefix: &str, blocks: &[i64]| -> Vec<(String, EnvPairs)> {
        let mut r = plan_fn(prefix, blocks, false);
        let off = plan_fn(prefix, blocks, true);
        let present: HashSet<String> = off
            .iter()
            .filter(|(name, _)| results.join(name).is_dir())
            .map(|(name, _)| name.rsplit_once("-b").unwrap().1.to_string())
            .collect();
        for (name, env) in off {
            let b = name.rsplit_once("-b").unwrap().1;
            if present.contains(b) {
                r.push((name, env));
            }
        }
        r
    };
    for prefix in prefixes {
        runs.extend(collect(
            prefix,
            results,
            planned_fn,
            parse_name,
            &mut problems,
        ));
    }

    // Parallelize summary.json & events.jsonl reads across runs
    type ExtraRes = (Option<Value>, Option<HashMap<String, usize>>, Vec<String>);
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
            (summary, ev, lp)
        })
        .collect();
    for (run, (summary, ev, lp)) in runs.iter_mut().zip(extra_res.into_iter()) {
        run.summary = summary;
        run.events_counts = ev;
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
        for column in ["weak", "mix", "duration", "seed"] {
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
        let group: Vec<&ReportRun> = counted
            .iter()
            .copied()
            .filter(|r| &r.prefix == prefix)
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
            "{prefix} e05: {} valid; {policies_str}; labels: {labels_str}",
            ratio(&group)
        );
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

    println!(
        "\nEJECTIONS (events.jsonl; `ejected` = a backend was ejected, `ejection_blocked` = the cap refused one)"
    );
    for run in &runs {
        if let Some(ev) = &run.events_counts {
            let valid_str = if run
                .checks
                .as_ref()
                .and_then(|c| c.get("run_valid"))
                .and_then(|v| v.as_bool())
                == Some(true)
            {
                "valid"
            } else {
                "INVALID"
            };
            println!(
                "{} | {valid_str} | ejected {} | ejection_blocked {}",
                run.name,
                ev.get("ejected").copied().unwrap_or(0),
                ev.get("ejection_blocked").copied().unwrap_or(0)
            );
        }
    }
    let primary_cnt = runs
        .iter()
        .filter(|r| {
            r.events_counts
                .as_ref()
                .is_some_and(|e| e.get("ejected").copied().unwrap_or(0) > 0)
                && (r.policy == "halb" || r.policy == "lr")
        })
        .count();
    let others_cnt = runs
        .iter()
        .filter(|r| {
            r.events_counts
                .as_ref()
                .is_some_and(|e| e.get("ejected").copied().unwrap_or(0) > 0)
                && !matches!(r.policy.as_str(), "halb" | "lr" | "halb-off" | "lr-off")
        })
        .count();
    println!(
        "ejections in HALB or Least Requests primary runs: {primary_cnt} run(s){}",
        if primary_cnt > 0 {
            ": matched passive-off runs are required (AC-29, EV-67); primary results stay with their interpretation qualified"
        } else {
            ": matched passive-off runs are not required by AC-29"
        }
    );
    println!(
        "ejections in the other policies' runs: {others_cnt} run(s) (exploratory; AC-29 asks for matched runs for HALB and Least Requests only)"
    );

    h1(&runs, "");
    if runs.iter().any(|r| r.policy.ends_with("-off")) {
        h1(&runs, "-off");
    }

    println!(
        "\nLIMITS: one concurrent capacity 29 for every worker, including the half-CPU one, so HALB's active-work term \
         under-counts load on it (OQ-130, EV-227); the load is not lowered for any policy; `lrt` and `lrt-decay` share a \
         config_hash; medians here are over the valid pairs only."
    );
    Ok(if !problems.is_empty() || mismatches > 0 {
        1
    } else {
        0
    })
}

pub fn main<F>(prefixes: &[String], plan_fn: F, results: &Path) -> i32
where
    F: Fn(&str, &[i64], bool) -> Vec<(String, EnvPairs)>,
{
    match report(prefixes, plan_fn, results) {
        Ok(code) => code,
        Err(err) => {
            eprintln!("pb27: {err}");
            1
        }
    }
}
