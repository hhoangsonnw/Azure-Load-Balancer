use clap::Parser;
use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write as _;
use std::path::Path;

use crate::pb25::{self, RESULTS};
use crate::pb25_report::{self, collect, parse_headline, parse_name as pb25_parse_name, ReportRun};
use crate::pb26;
use crate::pb26_report::{self, parse_name as pb26_parse_name};
use crate::pb27;
use crate::pb27_report::{self, metric, pairs, percent, success_rate};
use crate::pb28;
use crate::pb28_report;
use crate::pb29;
use crate::pb29_report;
use crate::pb50::median_f64;
use crate::root::find_repo_root;

pub const PB25_PREFIXES: &[&str] = &["pb25eval1", "pb25eval2"];
pub const PB25_HEADLINE: &[&str] = &["pb25eval1:1,2,3", "pb25eval2:4,5"];
pub const PB26_PREFIXES: &[&str] = &["pb26eval1"];
pub const PB27_PREFIXES: &[&str] = &["pb27eval1"];
pub const PB28_PREFIXES: &[&str] = &["pb28eval1"];
pub const PB29_PREFIXES: &[&str] = &["pb29eval2"];
pub const PAIRED_POLICIES: &[&str] = &["rr", "wrr", "lrt", "p2c", "halb", "lrt-decay"];
pub const PB29_ABLATION_POLICIES: &[&str] = &["fixed-weights", "ignore-class", "score-all"];
pub const EXPECTED_BLOCKS: &[(&str, &[i64])] = &[
    ("pb25eval1", pb25::BLOCKS),
    ("pb25eval2", &[4, 5]),
    ("pb26eval1", pb25::BLOCKS),
    ("pb27eval1", pb25::BLOCKS),
    ("pb28eval1", pb25::BLOCKS),
    ("pb29eval2", pb25::BLOCKS),
];

#[derive(Parser)]
#[command(
    about = "Reproduce every evaluation report and paired vs Least Requests summary (AC-31)."
)]
struct Cli {
    #[arg(long)]
    results: Option<String>,
}

fn to_strings(items: &[&str]) -> Vec<String> {
    items.iter().map(|s| (*s).to_string()).collect()
}

fn check_report_status(name: &str, res: Result<i32, String>) -> bool {
    match res {
        Ok(0) => false,
        Ok(code) => {
            eprintln!("pb30: {name} report exited with status {code}");
            true
        }
        Err(err) => {
            eprintln!("pb30: {name} report failed: {err}");
            true
        }
    }
}

fn is_valid_run(run: &ReportRun) -> bool {
    run.checks
        .as_ref()
        .and_then(|c| c.get("run_valid"))
        .and_then(|v| v.as_bool())
        == Some(true)
}

fn exclusion_note(
    run: Option<&ReportRun>,
    prefix: &str,
    block: i64,
    policy: &str,
) -> Option<String> {
    match run {
        None => Some(format!("{prefix} b{block} {policy}: missing")),
        Some(r) if r.checks.is_none() => {
            if r.env.is_some() || r.summary.is_some() {
                Some(format!("{}: missing checks.json", r.name))
            } else {
                Some(format!("{}: missing", r.name))
            }
        }
        Some(r) if !is_valid_run(r) => {
            let reason = if r.reasons.is_empty() {
                "unknown reason".to_string()
            } else {
                r.reasons.join("; ")
            };
            Some(format!("{}: invalid ({reason})", r.name))
        }
        Some(_) => None,
    }
}

fn fmt_summary(vals: &[f64], decimals: usize, unit: &str) -> String {
    if vals.is_empty() {
        return "n/a (range n/a, n 0)".to_string();
    }
    let med = median_f64(vals);
    let min = vals.iter().copied().min_by(|a, b| a.total_cmp(b)).unwrap();
    let max = vals.iter().copied().max_by(|a, b| a.total_cmp(b)).unwrap();
    format!(
        "{med:+.decimals$}{unit} (range {min:+.decimals$}{unit} to {max:+.decimals$}{unit}, n {})",
        vals.len()
    )
}

pub fn format_paired_group(
    title: &str,
    runs: &[ReportRun],
    baseline: &str,
    policies: &[&str],
) -> String {
    let mut out = String::new();
    if runs.is_empty() {
        let _ = writeln!(out, "{title}: no runs");
        return out;
    }

    let blocks: BTreeSet<(&str, i64)> = runs.iter().map(|r| (r.prefix.as_str(), r.block)).collect();
    let mut by_key: BTreeMap<(&str, i64, &str), &ReportRun> = BTreeMap::new();
    for run in runs {
        by_key.insert((run.prefix.as_str(), run.block, run.policy.as_str()), run);
    }

    for &policy in policies {
        let valid_pairs = pairs(runs, policy, baseline);
        let valid_map: BTreeMap<(&str, i64), (&ReportRun, &ReportRun)> = valid_pairs
            .into_iter()
            .map(|(prefix, block, pol, base_run)| ((prefix, block), (pol, base_run)))
            .collect();

        let _ = writeln!(out, "{title} | {policy} vs {baseline}");
        let mut p95_diffs = Vec::new();
        let mut suc_diffs = Vec::new();

        for &(prefix, block) in &blocks {
            if let Some(&(pol_run, base_run)) = valid_map.get(&(prefix, block)) {
                let p95_diff = percent(
                    metric(pol_run, "measured_success_duration", "p(95)"),
                    metric(base_run, "measured_success_duration", "p(95)"),
                );
                let suc_diff = match (success_rate(pol_run), success_rate(base_run)) {
                    (Some(p), Some(b)) => Some((p - b) * 100.0),
                    _ => None,
                };
                if let Some(v) = p95_diff {
                    p95_diffs.push(v);
                }
                if let Some(v) = suc_diff {
                    suc_diffs.push(v);
                }
                let p95_s = match p95_diff {
                    Some(v) => format!("{v:+.2}%"),
                    None => "n/a".to_string(),
                };
                let suc_s = match suc_diff {
                    Some(v) => format!("{v:+.3} pp"),
                    None => "n/a".to_string(),
                };
                let _ = writeln!(
                    out,
                    "  {prefix} b{block}: P95 diff {p95_s} | success diff {suc_s}"
                );
            } else {
                let mut notes = Vec::new();
                if let Some(note) = exclusion_note(
                    by_key.get(&(prefix, block, policy)).copied(),
                    prefix,
                    block,
                    policy,
                ) {
                    notes.push(note);
                }
                if let Some(note) = exclusion_note(
                    by_key.get(&(prefix, block, baseline)).copied(),
                    prefix,
                    block,
                    baseline,
                ) {
                    notes.push(note);
                }
                let _ = writeln!(out, "  {prefix} b{block}: excluded ({})", notes.join("; "));
            }
        }

        let _ = writeln!(
            out,
            "  summary: P95 diff median {} | success diff median {}",
            fmt_summary(&p95_diffs, 2, "%"),
            fmt_summary(&suc_diffs, 3, " pp")
        );
    }

    out
}

fn check_expected_blocks(
    prefix: &str,
    expected: &[i64],
    runs: &[&ReportRun],
    problems: &mut Vec<String>,
) {
    for &block in expected {
        if !runs.iter().any(|r| r.prefix == prefix && r.block == block) {
            problems.push(format!(
                "expected block {block} of prefix {prefix} has no run folders"
            ));
        }
    }
}

fn filter_group(runs: &[ReportRun], scenario: &str, rate: i64) -> Vec<ReportRun> {
    runs.iter()
        .filter(|r| r.scenario == scenario && r.rate_int == rate)
        .cloned()
        .collect()
}

pub fn report(results: &Path) -> i32 {
    let pb25_prefixes = to_strings(PB25_PREFIXES);
    let pb25_headline = to_strings(PB25_HEADLINE);
    let pb26_prefixes = to_strings(PB26_PREFIXES);
    let pb27_prefixes = to_strings(PB27_PREFIXES);
    let pb28_prefixes = to_strings(PB28_PREFIXES);
    let pb29_prefixes = to_strings(PB29_PREFIXES);

    let mut failed = false;

    println!("=== PB-25 (pb25eval1, pb25eval2; headline pb25eval1:1,2,3 pb25eval2:4,5) ===");
    failed |= check_report_status(
        "pb25",
        pb25_report::report(&pb25_prefixes, &pb25_headline, pb25::plan, results),
    );

    println!("\n=== PB-26 (pb26eval1) ===");
    failed |= check_report_status(
        "pb26",
        pb26_report::report(&pb26_prefixes, &[], pb26::plan, results),
    );

    println!("\n=== PB-27 (pb27eval1) ===");
    failed |= check_report_status(
        "pb27",
        pb27_report::report(&pb27_prefixes, pb27::plan, results),
    );

    println!("\n=== PB-28 (pb28eval1) ===");
    failed |= check_report_status("pb28", pb28_report::report(&pb28_prefixes, None, results));

    println!("\n=== PB-29 (pb29eval2) ===");
    failed |= check_report_status("pb29", pb29_report::report(&pb29_prefixes, None, results));

    let mut problems = Vec::new();
    let mut pb25_runs = Vec::new();
    for prefix in &pb25_prefixes {
        pb25_runs.extend(collect(
            prefix,
            results,
            pb25::plan,
            pb25_parse_name,
            &mut problems,
        ));
    }
    let headline_sel = match parse_headline(&pb25_headline, &pb25_prefixes) {
        Ok(sel) => sel,
        Err(err) => {
            problems.push(err);
            BTreeSet::new()
        }
    };

    let pb26_runs = collect(
        PB26_PREFIXES[0],
        results,
        pb26::plan,
        pb26_parse_name,
        &mut problems,
    );
    let pb27_runs = collect(
        PB27_PREFIXES[0],
        results,
        |p, b| pb27::plan(p, b, false),
        pb25_parse_name,
        &mut problems,
    );
    let pb28_runs = collect(
        PB28_PREFIXES[0],
        results,
        |p, b| pb28::plan(p, b, None),
        pb25_parse_name,
        &mut problems,
    );
    let pb29_runs = collect(
        PB29_PREFIXES[0],
        results,
        |p, b| pb29::plan(p, b, None),
        pb29_report::parse_name,
        &mut problems,
    );

    let mut all_collected: Vec<&ReportRun> = Vec::new();
    all_collected.extend(pb25_runs.iter());
    all_collected.extend(pb26_runs.iter());
    all_collected.extend(pb27_runs.iter());
    all_collected.extend(pb28_runs.iter());
    all_collected.extend(pb29_runs.iter());
    for &(prefix, expected) in EXPECTED_BLOCKS {
        check_expected_blocks(prefix, expected, &all_collected, &mut problems);
    }

    let pb25_head_runs: Vec<ReportRun> = pb25_runs
        .into_iter()
        .filter(|r| headline_sel.contains(&(r.prefix.clone(), r.block)))
        .collect();

    let groups = [
        (
            "E01 6200 (pb25 headline: pb25eval1:1,2,3 pb25eval2:4,5)",
            filter_group(&pb25_head_runs, "e01", 6200),
        ),
        (
            "E02 3100 (pb25 headline: pb25eval1:1,2,3)",
            filter_group(&pb25_head_runs, "e02", 3100),
        ),
        (
            "E02 9300 (pb25 headline: pb25eval1:1,2,3)",
            filter_group(&pb25_head_runs, "e02", 9300),
        ),
        (
            "E02 12400 (pb25 headline: pb25eval1:1,2,3)",
            filter_group(&pb25_head_runs, "e02", 12400),
        ),
        (
            "E03 2480-5580 (pb26eval1)",
            filter_group(&pb26_runs, "e03", 2480),
        ),
        (
            "E04 2400 (pb26eval1)",
            filter_group(&pb26_runs, "e04", 2400),
        ),
        (
            "E05 2940 (pb27eval1)",
            filter_group(&pb27_runs, "e05", 2940),
        ),
        (
            "E06 2050 (pb28eval1)",
            filter_group(&pb28_runs, "e06", 2050),
        ),
        (
            "E07 2050 (pb28eval1)",
            filter_group(&pb28_runs, "e07", 2050),
        ),
    ];

    println!("\n=== PAIRED VS LEAST REQUESTS ===");
    for (title, group_runs) in &groups {
        if group_runs.is_empty() {
            problems.push(format!("no runs for {title}"));
        }
        print!(
            "{}",
            format_paired_group(title, group_runs, "lr", PAIRED_POLICIES)
        );
    }

    let pb29_groups = [
        (
            "E04 2400 (pb29eval2)",
            filter_group(&pb29_runs, "e04", pb29::E04_RATE),
        ),
        (
            "E05 2940 (pb29eval2)",
            filter_group(&pb29_runs, "e05", pb29::E05_RATE),
        ),
    ];

    println!("\n=== PAIRED PB-29 ABLATIONS VS FULL ===");
    for (title, group_runs) in &pb29_groups {
        if group_runs.is_empty() {
            problems.push(format!("no runs for {title}"));
        }
        print!(
            "{}",
            format_paired_group(title, group_runs, "full", PB29_ABLATION_POLICIES)
        );
    }

    if !problems.is_empty() {
        println!("\nPAIRED PROBLEMS");
        for problem in &problems {
            println!("{problem}");
        }
        failed = true;
    }

    if failed {
        1
    } else {
        0
    }
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let root = find_repo_root();
    let res_dir = match cli.results {
        Some(r) => Path::new(&r).to_path_buf(),
        None => root.join(RESULTS),
    };
    report(&res_dir)
}
