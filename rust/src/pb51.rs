use clap::Parser;
use rayon::prelude::*;
use rust_decimal::Decimal;
use serde::Deserialize;
use serde_json::value::RawValue;
use serde_json::Value;
use std::borrow::Cow;
use std::collections::{BTreeSet, HashMap};
use std::fs::{self, File};
use std::io::{BufRead, BufReader};
use std::path::{Path, PathBuf};
use std::str::FromStr;

use crate::pb50::{
    self, check_prefix_re, execute_with_env, fault_parameters, load_run, make_run, run_id,
    run_stage_with, valid_folder, validate_run_env, LoadedEvent, LoadedRun, PlannedRun,
};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;
use crate::shlex_util;
use crate::time_util::parse_rfc3339;

pub const POLICIES: &[&str] = &["lrt-decay", "lrt"];
pub const SCENARIOS: &[&str] = &["pf4", "pf6"];
pub const RECOVERY_WINDOW: i64 = 30;

pub fn seeds_for(stage: &str) -> Result<Vec<i64>, String> {
    match stage {
        "pilot" => Ok((301..=305).collect()),
        "evaluation" => Ok((401..=405).collect()),
        _ => Err(format!("unknown stage: {stage}")),
    }
}

fn fmt_fault_time(x: f64) -> String {
    let s = format!("{x:.3}");
    s.trim_end_matches('0').trim_end_matches('.').to_string()
}

pub fn faults_for(scenario: &str, o: f64, u: f64) -> String {
    if scenario == "pf4" {
        format!(
            "worker1:{}:{}",
            fmt_fault_time(5.0 + o),
            fmt_fault_time(25.0 + u)
        )
    } else {
        pb50::faults_for(scenario, o, u)
    }
}

pub fn plan(stage: &str, prefix: &str) -> Result<Vec<PlannedRun>, String> {
    let seeds = seeds_for(stage)?;
    let mut runs = Vec::new();
    for seed in seeds {
        let (o, u) = fault_parameters(seed as u64);
        for &scenario in SCENARIOS {
            let mut policies: Vec<&str> = POLICIES.to_vec();
            PyRandom::from_str(&format!("{seed}:{scenario}")).shuffle(&mut policies);
            for policy in policies {
                let setting = if policy == "lrt-decay" {
                    "decay"
                } else {
                    "off"
                };
                let mut run = make_run(
                    stage, scenario, policy, setting, seed, o, u, false, "r0", "x0", prefix,
                );
                run.faults = faults_for(scenario, o, u);
                if scenario == "pf4" {
                    run.worker_config = "config/pb51/worker-slowdown200.json".to_string();
                }
                if setting == "decay" {
                    run.settings_config = "config/pb51/proxy-decay.json".to_string();
                }
                runs.push(run);
            }
        }
    }
    Ok(runs)
}

pub fn execute_run(command: &PlannedRun, root: &Path, results: &str) -> Result<i32, String> {
    let pilot =
        std::env::var("PILOT_COMMAND").unwrap_or_else(|_| "experiments/pilot.sh".to_string());
    let pilot_parts = shlex_util::split(&pilot)?;
    let mut args = vec![
        "env".to_string(),
        format!("SCENARIO=pb51-{}", command.scenario),
    ];
    args.extend(pilot_parts);
    let override_cmd = shlex_util::join(args.iter().map(|s| s.as_str()));
    let assign_log = if command.scenario == "pf4" {
        "true"
    } else {
        "false"
    };
    execute_with_env(
        command,
        root,
        results,
        &[("ASSIGNMENT_LOG".to_string(), assign_log.to_string())],
        Some(&override_cmd),
    )
}

pub fn run_stage(stage: &str, root: &Path, results: &str, prefix: &str) -> Result<(), String> {
    let runs = plan(stage, prefix)?;
    let m = format!("{prefix}-{stage}-");
    run_stage_with(
        stage,
        root,
        results,
        prefix,
        Some(&m),
        Some(runs),
        execute_run,
    )
}

#[derive(Deserialize)]
struct AssignmentLogLine<'a> {
    #[serde(borrow)]
    msg: Option<Cow<'a, str>>,
    #[serde(borrow)]
    assigned_at: Option<Cow<'a, str>>,
    #[serde(borrow)]
    backend: Option<Cow<'a, str>>,
}

pub fn pf4_assignments(
    folder: &Path,
    events: &[LoadedEvent],
) -> Result<(i64, i64, String), String> {
    let worker1_events: Vec<&LoadedEvent> = events
        .iter()
        .filter(|e| e.backend.as_deref() == Some("worker1"))
        .collect();
    let clears: Vec<&&LoadedEvent> = worker1_events
        .iter()
        .filter(|e| e.event == "fault_cleared")
        .collect();
    if clears.len() != 1 {
        return Err("expected one worker1 fault_cleared event".to_string());
    }
    let start = clears[0].time()?;
    let end = start.add_seconds(RECOVERY_WINDOW);
    let injections: Vec<&&LoadedEvent> = worker1_events
        .iter()
        .filter(|e| e.event == "fault_injected")
        .collect();
    let fault_start = if injections.len() == 1 {
        injections[0].time().ok()
    } else {
        None
    };

    let log_path = folder.join("services.log");
    let file = File::open(&log_path).map_err(|e| format!("{}: {e}", log_path.display()))?;
    let mut reader = BufReader::with_capacity(256 * 1024, file);
    let mut recovered = 0i64;
    let mut total = 0i64;
    let mut fault_worker1 = 0i64;
    let mut fault_total = 0i64;
    let mut buf = Vec::with_capacity(4096);

    loop {
        buf.clear();
        let n = reader
            .read_until(b'\n', &mut buf)
            .map_err(|e| format!("{}: {e}", log_path.display()))?;
        if n == 0 {
            break;
        }
        let line = trim_trailing_newline(&buf);
        let Some(pipe_pos) = memchr::memchr(b'|', line) else {
            continue;
        };
        let fields = trim_ascii(&line[pipe_pos + 1..]);
        let payload = match memchr::memchr(b' ', fields) {
            Some(sp) => trim_start_ascii(&fields[sp + 1..]),
            None => continue,
        };
        if !payload.starts_with(b"{") {
            continue;
        }
        let record: AssignmentLogLine =
            serde_json::from_slice(payload).map_err(|e| format!("{}: {e}", log_path.display()))?;
        if record.msg.as_deref() == Some("assignment") {
            let assigned_str = record
                .assigned_at
                .as_deref()
                .ok_or_else(|| "missing assigned_at".to_string())?;
            let assigned_at = parse_rfc3339(assigned_str)?;
            let backend = record
                .backend
                .as_deref()
                .ok_or_else(|| "missing backend".to_string())?;
            if start <= assigned_at && assigned_at <= end {
                total += 1;
                if backend == "worker1" {
                    recovered += 1;
                }
            } else if let Some(fs) = &fault_start {
                if *fs <= assigned_at && assigned_at < start {
                    fault_total += 1;
                    if backend == "worker1" {
                        fault_worker1 += 1;
                    }
                }
            }
        }
    }

    let fault = match &fault_start {
        Some(fs) if *fs <= start => format!("{fault_worker1}/{fault_total}"),
        _ => "unavailable".to_string(),
    };
    Ok((recovered, total, fault))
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

fn trim_start_ascii(mut b: &[u8]) -> &[u8] {
    while let Some(&first) = b.first() {
        if first.is_ascii_whitespace() {
            b = &b[1..];
        } else {
            break;
        }
    }
    b
}

fn trim_ascii(b: &[u8]) -> &[u8] {
    let mut b = trim_start_ascii(b);
    while let Some(&last) = b.last() {
        if last.is_ascii_whitespace() {
            b = &b[..b.len() - 1];
        } else {
            break;
        }
    }
    b
}

#[derive(Deserialize)]
struct RawSummary<'a> {
    #[serde(borrow)]
    metrics: Option<HashMap<Cow<'a, str>, &'a RawValue>>,
}

pub fn measured_duration_from_raw(
    raw_summary_bytes: &[u8],
    stat: &str,
    label: &str,
) -> Result<Decimal, String> {
    let parsed: RawSummary = serde_json::from_slice(raw_summary_bytes)
        .map_err(|_| format!("measured {label} must be a number in milliseconds"))?;
    let metrics = parsed
        .metrics
        .ok_or_else(|| "missing metrics".to_string())?;
    let msd_raw = metrics
        .get("measured_success_duration")
        .ok_or_else(|| "missing measured_success_duration".to_string())?;
    let fields: HashMap<Cow<'_, str>, &RawValue> = serde_json::from_str(msd_raw.get())
        .map_err(|_| format!("measured {label} must be a number in milliseconds"))?;
    let val_raw = fields
        .get(stat)
        .ok_or_else(|| format!("missing {stat}"))?
        .get()
        .trim();
    // Reject booleans, strings, null, arrays, objects — must be JSON number
    let first = val_raw.as_bytes().first().copied().unwrap_or(0);
    if !(first.is_ascii_digit() || first == b'-') {
        return Err(format!("measured {label} must be a number in milliseconds"));
    }
    let value = if val_raw.contains('e') || val_raw.contains('E') {
        Decimal::from_scientific(val_raw)
    } else {
        Decimal::from_str(val_raw)
    }
    .map_err(|_| format!("measured {label} must be finite and nonnegative"))?;
    if value.is_sign_negative() {
        return Err(format!("measured {label} must be finite and nonnegative"));
    }
    Ok(value)
}

pub fn measured_duration(summary: &Value, stat: &str, label: &str) -> Result<Decimal, String> {
    let raw = summary
        .get("metrics")
        .and_then(|v| v.get("measured_success_duration"))
        .and_then(|v| v.get(stat))
        .ok_or_else(|| format!("missing {stat}"))?;
    let num = raw
        .as_number()
        .ok_or_else(|| format!("measured {label} must be a number in milliseconds"))?;
    let s = num.to_string();
    let value = if s.contains('e') || s.contains('E') {
        Decimal::from_scientific(&s)
    } else {
        Decimal::from_str(&s)
    }
    .map_err(|_| format!("measured {label} must be finite and nonnegative"))?;
    if value.is_sign_negative() {
        return Err(format!("measured {label} must be finite and nonnegative"));
    }
    Ok(value)
}

pub fn reported_duration_raw(raw_summary: Option<&[u8]>, stat: &str, label: &str) -> String {
    match raw_summary.and_then(|s| measured_duration_from_raw(s, stat, label).ok()) {
        Some(v) => format!("{v} ms"),
        None => "unavailable".to_string(),
    }
}

pub fn reported_duration(summary: Option<&Value>, stat: &str, label: &str) -> String {
    match summary.and_then(|s| measured_duration(s, stat, label).ok()) {
        Some(v) => format!("{v} ms"),
        None => "unavailable".to_string(),
    }
}

pub fn load_valid_run(
    root: &Path,
    run: &PlannedRun,
    prefix: &str,
) -> Result<(String, PathBuf, LoadedRun), String> {
    let retry = run_id(
        &run.stage,
        &run.scenario,
        &run.policy,
        &run.setting,
        run.seed,
        false,
        "r1",
        "x0",
        prefix,
    );
    for cid in [&run.id, &retry] {
        let folder = root.join(cid);
        if valid_folder(&folder) {
            return Ok((cid.clone(), folder.clone(), load_run(&folder)?));
        }
    }
    Err(format!("no valid run in {} or {retry}", run.id))
}

/// Format Decimal percentage matching Python `f"{d.normalize():%}"` (`0%`, `10%`, `0.3%`, etc.).
fn fmt_pct_normalized(d: Decimal) -> String {
    let pct = (d.normalize() * Decimal::from(100)).normalize();
    if pct.is_zero() {
        "0%".to_string()
    } else {
        format!("{pct}%")
    }
}

fn decimal_from_value(v: &Value) -> Option<Decimal> {
    let num = v.as_number()?;
    let s = num.to_string();
    let d = if s.contains('e') || s.contains('E') {
        Decimal::from_scientific(&s).ok()?
    } else {
        Decimal::from_str(&s).ok()?
    };
    Some(d)
}

fn median_decimal(values: &[Decimal]) -> Decimal {
    let mut sorted = values.to_vec();
    sorted.sort();
    let n = sorted.len();
    if n % 2 == 1 {
        sorted[n / 2]
    } else {
        (sorted[n / 2 - 1] + sorted[n / 2]) / Decimal::from(2)
    }
}

pub fn score_stage(stage: &str, root: &Path, results: &str, prefix: &str) -> Result<(), String> {
    println!("{}", stage.to_uppercase());
    let planned = plan(stage, prefix)?;
    let results_dir = root.join(results);

    // Parallelize loading + PF4 services.log scanning across all 20 runs!
    struct RunOutcome {
        run_id: String,
        env: Value,
        raw_summary: Vec<u8>,
        pf4: Option<(i64, i64, String, Option<Decimal>)>,
    }

    let outcomes: Vec<Result<RunOutcome, String>> = planned
        .par_iter()
        .map(|run| {
            let (actual_id, folder, data) = load_valid_run(&results_dir, run, prefix)?;
            let mut check_run = run.clone();
            check_run.id = actual_id.clone();
            validate_run_env(&check_run, &data.env)?;
            let raw_summary = fs::read(folder.join("summary.json")).unwrap_or_default();
            let pf4 = if run.scenario == "pf4" {
                let (recovered, total, fault) = pf4_assignments(&folder, &data.events)?;
                let dropped = data
                    .checks
                    .get("dropped_share")
                    .and_then(decimal_from_value)
                    .filter(|&d| d >= Decimal::ZERO && d <= Decimal::ONE);
                Some((recovered, total, fault, dropped))
            } else {
                None
            };
            Ok(RunOutcome {
                run_id: actual_id,
                env: data.env,
                raw_summary,
                pf4,
            })
        })
        .collect();

    let mut metrics: HashMap<(&str, i64, &str), Decimal> = HashMap::new();
    let mut summaries: HashMap<(i64, &str), Vec<u8>> = HashMap::new();
    let mut commits: HashMap<&str, BTreeSet<String>> =
        POLICIES.iter().map(|&p| (p, BTreeSet::new())).collect();
    let mut hashes: HashMap<(&str, &str), BTreeSet<String>> = HashMap::new();
    for &p in POLICIES {
        for &s in SCENARIOS {
            hashes.insert((p, s), BTreeSet::new());
        }
    }
    let mut identity_failures: Vec<String> = Vec::new();

    for (run, outcome_res) in planned.iter().zip(outcomes.into_iter()) {
        let scenario = run.scenario.as_str();
        let seed = run.seed;
        let policy = run.policy.as_str();
        let res = (|| -> Result<Decimal, String> {
            let outcome = outcome_res?;
            let actual_id = &outcome.run_id;
            let env = &outcome.env;
            if let Some(c) = env
                .get("git_commit")
                .and_then(|v| v.as_str())
                .filter(|s| !s.is_empty())
            {
                commits.get_mut(policy).unwrap().insert(c.to_string());
            } else {
                identity_failures.push(format!("{actual_id} missing git_commit"));
            }
            if let Some(h) = env
                .get("config_hash")
                .and_then(|v| v.as_str())
                .filter(|s| !s.is_empty())
            {
                hashes
                    .get_mut(&(policy, scenario))
                    .unwrap()
                    .insert(h.to_string());
            } else {
                identity_failures.push(format!("{actual_id} missing config_hash"));
            }
            if let Some((recovered, total, fault, dropped)) = outcome.pf4 {
                let dropped_share = match dropped {
                    Some(d) => format!("dropped share={}", fmt_pct_normalized(d)),
                    None => "dropped share unavailable".to_string(),
                };
                println!(
                    "PF4 {actual_id} recovery worker1 assignments={recovered}/{total} \
                     fault worker1 assignments={fault} {dropped_share}"
                );
                if total == 0 {
                    return Err("no proxy assignments in the PF4 recovery window".to_string());
                }
                let share = Decimal::from(recovered) / Decimal::from(total);
                println!("{actual_id} worker1 share={}", fmt_pct_normalized(share));
                Ok(share)
            } else {
                let value = measured_duration_from_raw(&outcome.raw_summary, "p(95)", "P95")?;
                summaries.insert((seed, policy), outcome.raw_summary);
                println!("{actual_id} P95={value} ms");
                Ok(value)
            }
        })();
        match res {
            Ok(val) => {
                metrics.insert((scenario, seed, policy), val);
            }
            Err(exc) => {
                println!("{} unavailable ({exc})", run.id);
            }
        }
    }

    let mut stage_commits: BTreeSet<String> = BTreeSet::new();
    for values in commits.values() {
        stage_commits.extend(values.iter().cloned());
    }
    if stage_commits.len() > 1 {
        identity_failures.push("git_commit differs across the stage".to_string());
    }
    for &policy in POLICIES {
        let c_vals = &commits[policy];
        let c_str = if c_vals.is_empty() {
            "unavailable".to_string()
        } else {
            c_vals.iter().cloned().collect::<Vec<_>>().join(", ")
        };
        println!("{policy} git_commit={c_str}");
        for &scenario in SCENARIOS {
            let h_vals = &hashes[&(policy, scenario)];
            let h_str = if h_vals.is_empty() {
                "unavailable".to_string()
            } else {
                h_vals.iter().cloned().collect::<Vec<_>>().join(", ")
            };
            println!("{policy} {} config_hash={h_str}", scenario.to_uppercase());
            if h_vals.len() > 1 {
                identity_failures.push(format!(
                    "config_hash differs for {policy} {}",
                    scenario.to_uppercase()
                ));
            }
        }
    }

    let seeds = seeds_for(stage)?;
    let min_share = Decimal::new(10, 2); // 0.10
    let mut pf4_failures: Vec<i64> = Vec::new();
    let mut deltas: Vec<Decimal> = Vec::new();
    let mut margins: Vec<Decimal> = Vec::new();
    let mut outside_t: BTreeSet<i64> = seeds.iter().copied().collect();

    for &seed in &seeds {
        let decay = metrics.get(&("pf4", seed, "lrt-decay")).copied();
        let baseline = metrics.get(&("pf4", seed, "lrt")).copied();
        let reason = match (decay, baseline) {
            (Some(d), Some(b)) if d >= min_share && b < min_share => None,
            (Some(_), Some(_)) => Some("requires lrt-decay >= 10% and lrt < 10%"),
            _ => Some("share unavailable"),
        };
        if let Some(r) = reason {
            pf4_failures.push(seed);
            println!("PF4 seed {seed} FAIL ({r})");
        } else {
            println!("PF4 seed {seed} PASS");
        }

        for (stat, label) in [("p(99)", "P99"), ("avg", "mean")] {
            let values = POLICIES
                .iter()
                .map(|&p| {
                    format!(
                        "{p}={}",
                        reported_duration_raw(
                            summaries.get(&(seed, p)).map(|v| v.as_slice()),
                            stat,
                            label
                        )
                    )
                })
                .collect::<Vec<_>>()
                .join(" ");
            println!("PF6 seed {seed} {label} {values}");
        }

        let decay6 = metrics.get(&("pf6", seed, "lrt-decay")).copied();
        let base6 = metrics.get(&("pf6", seed, "lrt")).copied();
        let (Some(d6), Some(b6)) = (decay6, base6) else {
            println!("PF6 seed {seed} P95 pair unavailable");
            continue;
        };
        let delta = d6 - b6;
        let prod = Decimal::new(5, 2) * b6;
        let min_tol = Decimal::new(1, 1);
        let tolerance = if prod >= min_tol { prod } else { min_tol };
        deltas.push(delta);
        margins.push(delta - tolerance);
        if delta <= tolerance {
            outside_t.remove(&seed);
        }
        println!("PF6 seed {seed} lrt-decay={d6} ms lrt={b6} ms delta={delta} ms T={tolerance} ms");
    }

    let mut failures: Vec<String> = Vec::new();
    if !pf4_failures.is_empty() {
        let s = pf4_failures
            .iter()
            .map(|x| x.to_string())
            .collect::<Vec<_>>()
            .join(", ");
        failures.push(format!("criterion 2 failed for PF4 seeds {s}"));
    }
    if margins.len() == seeds.len() {
        let median_margin = median_decimal(&margins);
        println!(
            "PF6 median delta={} ms median(delta - T)={median_margin} ms",
            median_decimal(&deltas)
        );
        if median_margin > Decimal::ZERO {
            failures
                .push("criterion 3 failed because PF6 median(delta - T) exceeds zero".to_string());
        }
    } else {
        failures.push("criterion 3 lacks all five PF6 P95 pairs".to_string());
    }

    if stage == "evaluation" {
        failures.extend(identity_failures);
        if !failures.is_empty() {
            println!("DO NOT INCLUDE");
            for reason in failures {
                println!("{reason}");
            }
        } else {
            let commit = stage_commits.iter().next().unwrap();
            let short = &commit[..commit.len().min(7)];
            println!(
                "CRITERIA 2 AND 3 HOLD: include only if go test ./internal/router/... \
                 -run 'TestLRTLimitation|TestLRTVariant' passes at commit {short}"
            );
        }
    } else {
        for reason in identity_failures {
            println!("WARNING: {reason}");
        }
    }

    let seed_list: Vec<String> = if outside_t.is_empty() {
        seeds.iter().map(|s| s.to_string()).collect()
    } else {
        outside_t.iter().map(|s| s.to_string()).collect()
    };
    let all_within = if outside_t.is_empty() { "yes" } else { "no" };
    println!(
        "PF6 every seed within T: {all_within} (seeds {})",
        seed_list.join(", ")
    );
    Ok(())
}

#[derive(Parser)]
#[command(about = "Plan, run and score the PB-51 LRT idle-decay inclusion check.")]
struct Cli {
    #[arg(value_parser = ["plan", "run", "score"])]
    command: String,
    #[arg(value_parser = ["pilot", "evaluation"])]
    stage: String,
    #[arg(long, default_value = "pb51")]
    prefix: String,
    #[arg(long, default_value = "results/pilot")]
    results: String,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    if !check_prefix_re(&cli.prefix) {
        eprintln!("error: --prefix must match [a-z0-9][a-z0-9-]*");
        return 2;
    }
    if cli.command == "run" {
        crate::lablock::hold("pb51");
    }
    let root = find_repo_root();
    let res = match cli.command.as_str() {
        "plan" => match plan(&cli.stage, &cli.prefix) {
            Ok(runs) => {
                for (i, run) in runs.iter().enumerate() {
                    let line = format!("{}/{} {} {}", i + 1, runs.len(), run.id, run.faults);
                    println!("{}", line.trim_end());
                }
                println!("total: {} runs", runs.len());
                Ok(())
            }
            Err(e) => Err(e),
        },
        "run" => run_stage(&cli.stage, &root, &cli.results, &cli.prefix),
        _ => score_stage(&cli.stage, &root, &cli.results, &cli.prefix),
    };
    if let Err(e) = res {
        eprintln!("pb51: {e}");
        return 1;
    }
    0
}
