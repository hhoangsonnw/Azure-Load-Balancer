use indexmap::IndexMap;
use rayon::prelude::*;
use serde::Deserialize;
use serde_json::Value;
use std::borrow::Cow;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::Path;

use crate::pb25::POLICIES;
use crate::pb25_report::{
    check_order, collect, json_number_f64, load_json_object, parse_name, py_repr_val, ratio,
    settings, show_counter, ReportRun,
};
use crate::pb26_report::label;
use crate::pb27_report::{events, metric};
use crate::pb28::plan;
use crate::pb50::{format_python_g, median_f64};
use crate::time_util::{parse_rfc3339, ExactTime};

pub const MIN_SUCCESS_PCT: f64 = 99.0;

#[derive(Deserialize)]
struct AssignmentLogLine<'a> {
    #[serde(borrow)]
    msg: Option<Cow<'a, str>>,
    #[serde(borrow)]
    assigned_at: Option<Cow<'a, str>>,
    #[serde(borrow)]
    backend: Option<Cow<'a, str>>,
}

#[derive(Deserialize)]
struct Pb28EventLine<'a> {
    #[serde(borrow)]
    event: Cow<'a, str>,
    #[serde(borrow)]
    time: Option<Cow<'a, str>>,
    #[serde(borrow)]
    origin_time: Option<Cow<'a, str>>,
    detection_s: Option<Value>,
    passive_ejection_s: Option<Value>,
    effective_exclusion_s: Option<Value>,
}

#[derive(Clone, Debug, Default)]
struct E06Events {
    run_start: Option<ExactTime>,
    fault_injected: Option<ExactTime>,
    fault_cleared: Option<ExactTime>,
    run_end: Option<ExactTime>,
}

#[derive(Clone, Debug, Default)]
struct E07Summary {
    origin_time: Option<ExactTime>,
    detection_s: Option<f64>,
    passive_ejection_s: Option<f64>,
    passive_label: String,
    effective_exclusion_s: Option<f64>,
    found: bool,
}

#[derive(Clone, Debug, Default)]
struct WindowShare {
    worker1: usize,
    total: usize,
}

impl WindowShare {
    fn pct_str(&self) -> String {
        if self.total == 0 {
            "n/a".to_string()
        } else {
            format!(
                "{:.2}% ({}/{})",
                (self.worker1 as f64 / self.total as f64) * 100.0,
                self.worker1,
                self.total
            )
        }
    }

    fn pct_opt(&self) -> Option<f64> {
        if self.total == 0 {
            None
        } else {
            Some((self.worker1 as f64 / self.total as f64) * 100.0)
        }
    }
}

#[derive(Clone, Debug, Default)]
struct E06Stats {
    pre: WindowShare,
    fault: WindowShare,
    post: WindowShare,
}

#[derive(Clone, Debug, Default)]
struct RunTelemetry {
    e06: Option<E06Stats>,
    e07_summary: Option<E07Summary>,
    failover_s: Option<f64>,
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

fn trim_ascii(mut b: &[u8]) -> &[u8] {
    while b.first().is_some_and(|c| c.is_ascii_whitespace()) {
        b = &b[1..];
    }
    while b.last().is_some_and(|c| c.is_ascii_whitespace()) {
        b = &b[..b.len() - 1];
    }
    b
}

fn label_val(v: Option<&Value>) -> String {
    match v {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => n.to_string(),
        _ => "n/a".to_string(),
    }
}

fn read_pb28_events(
    folder: &Path,
    scenario: &str,
    folder_name: &str,
    problems: &mut Vec<String>,
) -> (Option<E06Events>, Option<E07Summary>) {
    let path = folder.join("events.jsonl");
    let Ok(file) = File::open(&path) else {
        return (None, None);
    };
    let mut reader = BufReader::with_capacity(64 * 1024, file);
    let mut buf = Vec::new();
    let mut e06 = E06Events::default();
    let mut e07 = E07Summary::default();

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
        let Ok(ev) = serde_json::from_str::<Pb28EventLine>(line) else {
            continue;
        };
        match ev.event.as_ref() {
            "run_start" if scenario == "e06" => {
                if let Some(t) = ev.time.as_deref().and_then(|s| parse_rfc3339(s).ok()) {
                    e06.run_start = Some(t);
                }
            }
            "fault_injected" if scenario == "e06" => {
                if let Some(t) = ev.time.as_deref().and_then(|s| parse_rfc3339(s).ok()) {
                    e06.fault_injected = Some(t);
                }
            }
            "fault_cleared" if scenario == "e06" => {
                if let Some(t) = ev.time.as_deref().and_then(|s| parse_rfc3339(s).ok()) {
                    e06.fault_cleared = Some(t);
                }
            }
            "run_end" if scenario == "e06" => {
                if let Some(t) = ev.time.as_deref().and_then(|s| parse_rfc3339(s).ok()) {
                    e06.run_end = Some(t);
                }
            }
            "detection_summary" if scenario == "e07" => {
                e07.found = true;
                e07.origin_time = ev
                    .origin_time
                    .as_deref()
                    .or(ev.time.as_deref())
                    .and_then(|s| parse_rfc3339(s).ok());
                e07.detection_s = json_number_f64(ev.detection_s.as_ref());
                e07.passive_ejection_s = json_number_f64(ev.passive_ejection_s.as_ref());
                e07.passive_label = label_val(ev.passive_ejection_s.as_ref());
                e07.effective_exclusion_s = json_number_f64(ev.effective_exclusion_s.as_ref());
            }
            _ => {}
        }
    }

    if scenario == "e06" {
        if e06.fault_injected.is_none() {
            problems.push(format!(
                "{folder_name}: events.jsonl has no fault_injected event"
            ));
        }
        if e06.fault_cleared.is_none() {
            problems.push(format!(
                "{folder_name}: events.jsonl has no fault_cleared event"
            ));
        }
        (Some(e06), None)
    } else if scenario == "e07" {
        if !e07.found {
            problems.push(format!(
                "{folder_name}: events.jsonl has no detection_summary event"
            ));
        }
        (None, Some(e07))
    } else {
        (None, None)
    }
}

fn scan_assignments_e06(
    folder: &Path,
    ev: &E06Events,
    problems: &mut Vec<String>,
) -> Option<E06Stats> {
    let folder_name = folder.file_name().unwrap().to_string_lossy();
    let (Some(rs), Some(fi), Some(fc), Some(re)) = (
        &ev.run_start,
        &ev.fault_injected,
        &ev.fault_cleared,
        &ev.run_end,
    ) else {
        return None;
    };
    let log_path = folder.join("services.log");
    let file = match File::open(&log_path) {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            problems.push(format!("{folder_name}: services.log is missing"));
            return None;
        }
        Err(e) => {
            problems.push(format!("{folder_name}: services.log cannot be read: {e}"));
            return None;
        }
    };
    let finder = memchr::memmem::Finder::new(b"\"assignment\"");
    let mut reader = BufReader::with_capacity(256 * 1024, file);
    let mut buf = Vec::with_capacity(4096);
    let mut stats = E06Stats::default();
    loop {
        buf.clear();
        let Ok(n) = reader.read_until(b'\n', &mut buf) else {
            break;
        };
        if n == 0 {
            break;
        }
        if finder.find(&buf).is_none() {
            continue;
        }
        let line = trim_trailing_newline(&buf);
        let Some(pipe_pos) = memchr::memchr(b'|', line) else {
            continue;
        };
        let fields = trim_ascii(&line[pipe_pos + 1..]);
        let Some(sp) = memchr::memchr(b' ', fields) else {
            continue;
        };
        let payload = trim_ascii(&fields[sp + 1..]);
        if !payload.starts_with(b"{") {
            continue;
        }
        let Ok(record) = serde_json::from_slice::<AssignmentLogLine>(payload) else {
            continue;
        };
        if record.msg.as_deref() != Some("assignment") {
            continue;
        }
        let (Some(ts_s), Some(backend)) =
            (record.assigned_at.as_deref(), record.backend.as_deref())
        else {
            continue;
        };
        let Ok(ts) = parse_rfc3339(ts_s) else {
            continue;
        };
        let is_w1 = backend == "worker1";
        if &ts >= rs && &ts < fi {
            stats.pre.total += 1;
            if is_w1 {
                stats.pre.worker1 += 1;
            }
        } else if &ts >= fi && &ts < fc {
            stats.fault.total += 1;
            if is_w1 {
                stats.fault.worker1 += 1;
            }
        } else if &ts >= fc && &ts <= re {
            stats.post.total += 1;
            if is_w1 {
                stats.post.worker1 += 1;
            }
        }
    }
    Some(stats)
}

fn scan_failover_e07(
    folder: &Path,
    summary: &E07Summary,
    problems: &mut Vec<String>,
) -> Option<f64> {
    let folder_name = folder.file_name().unwrap().to_string_lossy();
    let log_path = folder.join("services.log");
    let file = match File::open(&log_path) {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            problems.push(format!("{folder_name}: services.log is missing"));
            return None;
        }
        Err(e) => {
            problems.push(format!("{folder_name}: services.log cannot be read: {e}"));
            return None;
        }
    };
    let origin = summary.origin_time.as_ref()?;
    let finder = memchr::memmem::Finder::new(b"\"assignment\"");
    let mut reader = BufReader::with_capacity(256 * 1024, file);
    let mut buf = Vec::with_capacity(4096);
    let mut last_bad: Option<ExactTime> = None;
    loop {
        buf.clear();
        let Ok(n) = reader.read_until(b'\n', &mut buf) else {
            break;
        };
        if n == 0 {
            break;
        }
        if finder.find(&buf).is_none() {
            continue;
        }
        let line = trim_trailing_newline(&buf);
        let Some(pipe_pos) = memchr::memchr(b'|', line) else {
            continue;
        };
        let fields = trim_ascii(&line[pipe_pos + 1..]);
        let Some(sp) = memchr::memchr(b' ', fields) else {
            continue;
        };
        let payload = trim_ascii(&fields[sp + 1..]);
        if !payload.starts_with(b"{") {
            continue;
        }
        let Ok(record) = serde_json::from_slice::<AssignmentLogLine>(payload) else {
            continue;
        };
        if record.msg.as_deref() != Some("assignment")
            || record.backend.as_deref() != Some("worker1")
        {
            continue;
        }
        let Some(ts_s) = record.assigned_at.as_deref() else {
            continue;
        };
        let Ok(ts) = parse_rfc3339(ts_s) else {
            continue;
        };
        if &ts >= origin && last_bad.as_ref().is_none_or(|prev| &ts > prev) {
            last_bad = Some(ts);
        }
    }
    last_bad.map(|ts| ts.sub_f64_seconds(origin))
}

fn fmt_sec(val: Option<f64>) -> String {
    match val {
        None => "n/a".to_string(),
        Some(v) => format!("{} s", format_python_g(v, 4)),
    }
}

fn fmt_ms(val: Option<f64>) -> String {
    match val {
        None => "n/a".to_string(),
        Some(v) => format!("{v:.2}"),
    }
}

fn fmt_opt_range(vals: &[Option<f64>], unit: &str) -> String {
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
        "{:.3}{} ({:.3} to {:.3}, n {}/{})",
        med,
        unit,
        min,
        max,
        present.len(),
        vals.len()
    )
}

pub fn report(
    prefixes: &[String],
    scenario_filter: Option<&str>,
    results: &Path,
) -> Result<i32, String> {
    let unique: HashSet<&String> = prefixes.iter().collect();
    if unique.len() != prefixes.len() {
        return Err("a prefix is given twice: its runs would be counted twice".to_string());
    }
    let mut problems = Vec::new();
    let mut runs = Vec::new();
    let planned_fn = |prefix: &str, blocks: &[i64]| plan(prefix, blocks, scenario_filter);
    for prefix in prefixes {
        runs.extend(collect(
            prefix,
            results,
            planned_fn,
            parse_name,
            &mut problems,
        ));
    }

    type ExtraRes = (
        Option<Value>,
        Option<HashMap<String, usize>>,
        RunTelemetry,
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
            let mut telem = RunTelemetry::default();
            if run.env.is_some() && folder.is_dir() {
                let (e06_ev, e07_ev) = read_pb28_events(&folder, &run.scenario, &run.name, &mut lp);
                if let Some(e06) = e06_ev {
                    telem.e06 = scan_assignments_e06(&folder, &e06, &mut lp);
                }
                if let Some(e07) = e07_ev {
                    telem.failover_s = scan_failover_e07(&folder, &e07, &mut lp);
                    telem.e07_summary = Some(e07);
                }
            }
            (summary, ev, telem, lp)
        })
        .collect();

    let mut telemetry: HashMap<String, RunTelemetry> = HashMap::with_capacity(runs.len());
    for (run, (summary, ev, telem, lp)) in runs.iter_mut().zip(extra_res.into_iter()) {
        run.summary = summary;
        run.events_counts = ev;
        telemetry.insert(run.name.clone(), telem);
        problems.extend(lp);
    }

    println!("RECORDS");
    if problems.is_empty() {
        println!(
            "OK: every run has checks.json, env.json, summary.json, events.jsonl and services.log"
        );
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
        for column in [
            "mix",
            "duration",
            "warmup",
            "faults",
            "worker_config",
            "seed",
        ] {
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
        for scen in ["e06", "e07"] {
            let group: Vec<&ReportRun> = counted
                .iter()
                .copied()
                .filter(|r| &r.prefix == prefix && r.scenario == scen)
                .collect();
            if group.is_empty() {
                continue;
            }
            let policies_str = POLICIES
                .iter()
                .filter_map(|&p| {
                    let sub: Vec<&ReportRun> =
                        group.iter().copied().filter(|r| r.policy == p).collect();
                    if sub.is_empty() {
                        None
                    } else {
                        Some(format!("{p} {}", ratio(&sub)))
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
                "{prefix} {scen}: {} valid; {policies_str}; labels: {labels_str}",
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

    let e06_runs: Vec<&ReportRun> = runs
        .iter()
        .filter(|r| r.scenario == "e06" && r.checks.is_some())
        .collect();
    if !e06_runs.is_empty() {
        println!("\nE06 SLOWDOWN (worker1 traffic share pre/fault/post + overall latency ms)");
        for &run in &e06_runs {
            let valid_str = if run.label.is_none() {
                "valid"
            } else {
                "INVALID"
            };
            let p95 = fmt_ms(metric(run, "measured_success_duration", "p(95)"));
            let p99 = fmt_ms(metric(run, "measured_success_duration", "p(99)"));
            let stats = telemetry.get(&run.name).and_then(|t| t.e06.as_ref());
            let (pre, fault, post) = match stats {
                Some(s) => (s.pre.pct_str(), s.fault.pct_str(), s.post.pct_str()),
                None => ("n/a".to_string(), "n/a".to_string(), "n/a".to_string()),
            };
            println!(
                "{} | {valid_str} | p95 {p95} | p99 {p99} | worker1 pre {pre} | fault {fault} | post {post}",
                run.name
            );
        }
        println!("E06 policy medians (valid runs only):");
        for &policy in POLICIES {
            let valid: Vec<&ReportRun> = e06_runs
                .iter()
                .copied()
                .filter(|r| r.policy == policy && r.label.is_none())
                .collect();
            let p95s: Vec<Option<f64>> = valid
                .iter()
                .map(|r| metric(r, "measured_success_duration", "p(95)"))
                .collect();
            let p99s: Vec<Option<f64>> = valid
                .iter()
                .map(|r| metric(r, "measured_success_duration", "p(99)"))
                .collect();
            let pres: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e06.as_ref())
                        .and_then(|s| s.pre.pct_opt())
                })
                .collect();
            let faults: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e06.as_ref())
                        .and_then(|s| s.fault.pct_opt())
                })
                .collect();
            let posts: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e06.as_ref())
                        .and_then(|s| s.post.pct_opt())
                })
                .collect();
            println!(
                "  {policy:9} (valid {}/{}): p95 {} | p99 {} | worker1 pre {} | fault {} | post {}",
                valid.len(),
                e06_runs.iter().filter(|r| r.policy == policy).count(),
                fmt_opt_range(&p95s, " ms"),
                fmt_opt_range(&p99s, " ms"),
                fmt_opt_range(&pres, "%"),
                fmt_opt_range(&faults, "%"),
                fmt_opt_range(&posts, "%"),
            );
        }
    }

    let e07_runs: Vec<&ReportRun> = runs
        .iter()
        .filter(|r| r.scenario == "e07" && r.checks.is_some())
        .collect();
    if !e07_runs.is_empty() {
        println!("\nE07 FAILURE & AC-30 DRILL (origin = docker kill event; failover_s = last worker1 assignment after origin)");
        for &run in &e07_runs {
            let valid_str = if run.label.is_none() {
                "valid"
            } else {
                "INVALID"
            };
            let attempts = metric(run, "http_reqs{scenario:measure}", "count");
            let successes = metric(run, "measured_successful_requests", "count");
            let (suc_s, loss_s) = match (attempts, successes) {
                (Some(a), Some(s)) if a > 0.0 => {
                    let pct = (s / a) * 100.0;
                    let ok_tag = if pct >= MIN_SUCCESS_PCT {
                        "PASS"
                    } else {
                        "FAIL"
                    };
                    (
                        format!("{pct:.3}% ({ok_tag})"),
                        format!("{:.0}", (a - s).max(0.0)),
                    )
                }
                _ => ("n/a".to_string(), "n/a".to_string()),
            };
            let telem = telemetry.get(&run.name);
            let sum = telem.and_then(|t| t.e07_summary.as_ref());
            let det = fmt_sec(sum.and_then(|s| s.detection_s));
            let pas = match sum {
                Some(s) if s.passive_ejection_s.is_some() => fmt_sec(s.passive_ejection_s),
                Some(s) if !s.passive_label.is_empty() => s.passive_label.clone(),
                _ => "n/a".to_string(),
            };
            let eff = fmt_sec(sum.and_then(|s| s.effective_exclusion_s));
            let fo = fmt_sec(telem.and_then(|t| t.failover_s));
            println!(
                "{} | {valid_str} | success {suc_s} | loss {loss_s} | detection_s {det} | passive_ejection_s {pas} | effective_exclusion_s {eff} | failover_s {fo}",
                run.name
            );
        }
        println!("E07 policy medians & ranges (valid runs only):");
        for &policy in POLICIES {
            let valid: Vec<&ReportRun> = e07_runs
                .iter()
                .copied()
                .filter(|r| r.policy == policy && r.label.is_none())
                .collect();
            let dets: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e07_summary.as_ref())
                        .and_then(|s| s.detection_s)
                })
                .collect();
            let pass: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e07_summary.as_ref())
                        .and_then(|s| s.passive_ejection_s)
                })
                .collect();
            let effs: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    telemetry
                        .get(&r.name)
                        .and_then(|t| t.e07_summary.as_ref())
                        .and_then(|s| s.effective_exclusion_s)
                })
                .collect();
            let fos: Vec<Option<f64>> = valid
                .iter()
                .map(|r| telemetry.get(&r.name).and_then(|t| t.failover_s))
                .collect();
            let sucs: Vec<Option<f64>> = valid
                .iter()
                .map(|r| {
                    match (
                        metric(r, "http_reqs{scenario:measure}", "count"),
                        metric(r, "measured_successful_requests", "count"),
                    ) {
                        (Some(a), Some(s)) if a > 0.0 => Some((s / a) * 100.0),
                        _ => None,
                    }
                })
                .collect();
            println!(
                "  {policy:9} (valid {}/{}): success {} | detection_s {} | passive_ejection_s {} | effective_exclusion_s {} | failover_s {}",
                valid.len(),
                e07_runs.iter().filter(|r| r.policy == policy).count(),
                fmt_opt_range(&sucs, "%"),
                fmt_opt_range(&dets, " s"),
                fmt_opt_range(&pass, " s"),
                fmt_opt_range(&effs, " s"),
                fmt_opt_range(&fos, " s"),
            );
        }
    }

    Ok(if !problems.is_empty() || mismatches > 0 {
        1
    } else {
        0
    })
}

pub fn main(prefixes: &[String], scenario_filter: Option<&str>, results: &Path) -> i32 {
    match report(prefixes, scenario_filter, results) {
        Ok(code) => code,
        Err(err) => {
            eprintln!("pb28: {err}");
            1
        }
    }
}
