use indexmap::IndexMap;
use regex::Regex;
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::sync::OnceLock;

use crate::pb24::EnvPairs;
use crate::pb25::POLICIES;
use crate::pb25_report::{
    check_order, collect, json_number_f64, load_reason_re, overloaded, parse_headline, py_repr_val,
    ratio, settings, show_counter, ParsedName, ReportRun,
};
use crate::pb50::format_python_g;

pub const STEPS: &[(&str, i64, i64)] = &[("low1", 0, 60), ("high", 60, 120), ("low2", 120, 180)];
pub const RAMP: f64 = 1.0;

fn name_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"^(?P<scenario>e0[34])-(?P<rate>\d+)(?:-(?P<high>\d+))?-(?P<policy>[a-z].*)-b(?P<block>\d+)$")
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

pub fn label(run: &ReportRun) -> &'static str {
    if overloaded(run) {
        return "measurement invalid";
    }
    if run
        .reasons
        .iter()
        .any(|r| r.starts_with("dropped share exceeds 1%"))
        && run.reasons.iter().all(|r| load_reason_re().is_match(r))
    {
        return "not sustained";
    }
    "other"
}

pub fn planned_arrivals(low: f64, high: f64) -> HashMap<&'static str, f64> {
    let ramp = (low + high) / 2.0 * RAMP;
    [
        ("low1", 60.0 * low),
        ("high", ramp + 59.0 * high),
        ("low2", ramp + 59.0 * low),
    ]
    .into_iter()
    .collect()
}

pub struct StepRow {
    pub step: &'static str,
    pub attempts: Option<f64>,
    pub successes: Option<f64>,
    pub failures: Option<f64>,
    pub share: Option<f64>,
    pub p50: Option<f64>,
    pub p95: Option<f64>,
    pub p99: Option<f64>,
}

pub fn step_rows(run: &ReportRun, problems: &mut Vec<String>) -> Vec<StepRow> {
    let metrics = run
        .summary
        .as_ref()
        .and_then(|s| s.get("metrics"))
        .and_then(|v| v.as_object());
    let load = run
        .env
        .as_ref()
        .and_then(|e| e.get("load"))
        .and_then(|v| v.as_object());
    let low = json_number_f64(load.and_then(|m| m.get("rate_per_s")));
    let high = json_number_f64(load.and_then(|m| m.get("high_rate_per_s")));
    let planned = match (low, high) {
        (Some(l), Some(h)) => planned_arrivals(l, h),
        _ => HashMap::new(),
    };
    if run.env.is_some() && planned.is_empty() {
        problems.push(format!(
            "{}: env.json has no rate_per_s and high_rate_per_s",
            run.name
        ));
    }

    let mut rows = Vec::with_capacity(STEPS.len());
    for &(step, _, _) in STEPS {
        let metric = |name: &str| -> Option<&serde_json::Map<String, Value>> {
            metrics?.get(&format!("{name}{{step:{step}}}"))?.as_object()
        };
        let attempts = json_number_f64(metric("step_attempts").and_then(|m| m.get("count")));
        let mut successes = json_number_f64(metric("step_successes").and_then(|m| m.get("count")));
        if run.summary.is_some() && attempts.is_none() {
            problems.push(format!(
                "{}: summary.json has no step_attempts{{step:{step}}}",
                run.name
            ));
        }
        if successes.is_none() && attempts.is_some() {
            successes = Some(0.0);
        }
        let failures = match (attempts, successes) {
            (Some(a), Some(s)) => Some(a - s),
            _ => None,
        };
        let share = match (attempts, planned.get(step)) {
            (Some(a), Some(&p)) => Some((p - a) / p),
            _ => None,
        };
        let pct = |key: &str| -> Option<f64> {
            json_number_f64(metric("step_success_duration").and_then(|m| m.get(key)))
        };
        rows.push(StepRow {
            step,
            attempts,
            successes,
            failures,
            share,
            p50: pct("p(50)"),
            p95: pct("p(95)"),
            p99: pct("p(99)"),
        });
    }
    rows
}

fn cell_g(val: Option<f64>) -> String {
    match val {
        None => "n/a".to_string(),
        Some(v) => format_python_g(v, 6),
    }
}

fn cell_2f(val: Option<f64>) -> String {
    match val {
        None => "n/a".to_string(),
        Some(v) => format!("{v:.2}"),
    }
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

    let mut tables: HashMap<String, Vec<StepRow>> = HashMap::new();
    for run in &runs {
        if run.scenario == "e03" && run.checks.is_some() {
            tables.insert(run.name.clone(), step_rows(run, &mut problems));
        }
    }

    println!("RECORDS");
    if problems.is_empty() {
        println!("OK: every run has checks.json, env.json and summary.json");
    } else {
        println!("{}", problems.join("\n"));
    }

    println!("\nORDER");
    let mut order_runs: Vec<ReportRun> = runs
        .iter()
        .filter(|r| r.env.is_some())
        .map(|r| {
            let mut copy = r.clone();
            copy.rate = "E03+E04".to_string();
            copy
        })
        .collect();
    let order_refs: Vec<&ReportRun> = order_runs.iter().collect();
    let mismatches = check_order(&order_refs);
    order_runs.clear();

    println!("\nSETTINGS");
    for prefix in prefixes {
        let own: Vec<&ReportRun> = runs.iter().filter(|r| &r.prefix == prefix).collect();
        settings(prefix, &own);
        for column in ["high_rate_per_s", "seed"] {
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
    let keys: BTreeSet<(&str, &str)> = counted
        .iter()
        .map(|r| (r.prefix.as_str(), r.scenario.as_str()))
        .collect();
    for (prefix, scenario) in keys {
        let group: Vec<&ReportRun> = counted
            .iter()
            .copied()
            .filter(|r| r.prefix == prefix && r.scenario == scenario)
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
            "{prefix} {scenario}: {} valid; {policies_str}; labels: {labels_str}",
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
        let scenarios: BTreeSet<&str> = chosen.iter().map(|r| r.scenario.as_str()).collect();
        for scenario in scenarios {
            let at: Vec<&ReportRun> = chosen
                .iter()
                .copied()
                .filter(|r| r.scenario == scenario)
                .collect();
            let pols: Vec<String> = POLICIES
                .iter()
                .filter(|&&p| at.iter().any(|r| r.policy == p))
                .map(|&p| {
                    let sub: Vec<&ReportRun> =
                        at.iter().copied().filter(|r| r.policy == p).collect();
                    format!("{p} {}", ratio(&sub))
                })
                .collect();
            println!("{scenario}: {} valid; {}", ratio(&at), pols.join(" "));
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

    println!(
        "\nSTEPS (E03; successes and failures are counts of requests that started in the window; the dropped share \
         is DERIVED: (planned arrivals - attempts) / planned arrivals, planned from the stages of pilot.js)"
    );
    for run in &runs {
        if let Some(rows) = tables.get(&run.name) {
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
            for row in rows {
                let share_str = match row.share {
                    None => "n/a".to_string(),
                    Some(s) => format!("{:+.2}%", s * 100.0),
                };
                println!(
                    "{} | {valid_str} | {} | attempts {} | successes {} | failures {} | p50 {} ms | p95 {} ms | p99 {} ms | derived dropped share {share_str}",
                    run.name,
                    row.step,
                    cell_g(row.attempts),
                    cell_g(row.successes),
                    cell_g(row.failures),
                    cell_2f(row.p50),
                    cell_2f(row.p95),
                    cell_2f(row.p99),
                );
            }
        }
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
            eprintln!("pb26: {err}");
            1
        }
    }
}
