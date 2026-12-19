use cloudadapt::pb25::BLOCKS;
use cloudadapt::pb29::{self, plan};
use cloudadapt::pb29_report::report;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::process::Command;
use tempfile::TempDir;

const PINNED_DRY_RUN: &str = "8f1cd83f1993eb8e573f77f96d31df0bf387765c507a851fbc868df702d0e907";

#[test]
fn plan_counts_parts_and_pinned_dry_run() {
    let all_runs = plan("demo", BLOCKS, None);
    assert_eq!(all_runs.len(), 60);
    let names: HashSet<_> = all_runs.iter().map(|(n, _)| n).collect();
    assert_eq!(names.len(), 60);

    assert_eq!(plan("demo", BLOCKS, Some("a")).len(), 40);
    assert_eq!(plan("demo", BLOCKS, Some("b")).len(), 20);
    assert_eq!(plan("demo", BLOCKS, Some("e04")).len(), 20);
    assert_eq!(plan("demo", BLOCKS, Some("e05")).len(), 20);
    assert_eq!(plan("demo", BLOCKS, Some("ac50")).len(), 20);

    let exe = env!("CARGO_BIN_EXE_pb29");
    let out = Command::new(exe)
        .args(["run", "pb29dry", "--dry-run"])
        .output()
        .unwrap();
    assert!(out.status.success());
    let sum: String = Sha256::digest(&out.stdout)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    assert_eq!(sum, PINNED_DRY_RUN);
    let _ = (pb29::E04_RATE, pb29::E05_RATE, pb29::AC50_RATE);
}

fn write_campaign(
    dir: &std::path::Path,
    prefix: &str,
    blocks: &[i64],
    part: Option<&str>,
    drop_ac50_clear: bool,
) {
    let mut dropped = false;
    for (idx, (name, env)) in plan(prefix, blocks, part).into_iter().enumerate() {
        let get = |key: &str| {
            env.iter()
                .find(|(k, _)| k == key)
                .unwrap()
                .1
                .as_str()
                .to_string()
        };
        let proxy_cfg = get("PROXY_CONFIG");
        let worker_cfg = get("WORKER_CONFIG");
        let weak = get("WEAK");
        let mix = get("MIX");
        let faults = get("FAULTS");
        let rate: i64 = get("RATE").parse().unwrap();
        let is_ac50 = name.contains("-ac50-");

        let folder = dir.join(&name);
        fs::create_dir_all(&folder).unwrap();

        let p95 = if name.contains("fixed-weights") {
            9.0
        } else {
            10.0
        };
        let checks = json!({
            "run_valid": true,
            "invalid_reasons": [],
            "dropped_share": 0.0,
            "fallback_rate": 0.01,
            "fallback_flag": false,
            "generator_cpu_peak_pct": 45.0,
            "generator_cpu_limit_pct": 160,
            "class_latency": {
                "cpu": {"p95_ms": p95 * 1.5},
                "io": {"p95_ms": p95 * 1.2},
                "light": {"p95_ms": p95 * 0.5},
            }
        });
        let hour = 10 + (idx / 60);
        let min = idx % 60;
        let meta = json!({
            "name": name,
            "started_at": format!("2026-12-18T{hour:02}:{min:02}:00Z"),
            "git_commit": "c1",
            "config_hash": format!("h-{}", proxy_cfg.rsplit('/').next().unwrap()),
            "docker": {"ncpu": 8, "mem_total_bytes": 8322383872i64},
            "load": {
                "policy": "halb", "seed": 1, "rate_per_s": rate, "vus": 200,
                "weak": weak, "mix": mix, "warmup": "30s", "duration": "60s",
                "faults": faults, "proxy_config": proxy_cfg, "worker_config": worker_cfg,
            }
        });
        let successes = if name.contains("err-off-pass-off") {
            95000
        } else {
            99990
        };
        let summary = json!({
            "metrics": {
                "measured_success_duration": {"p(95)": p95, "p(99)": p95 * 2.0},
                "http_reqs{scenario:measure}": {"count": 100000},
                "measured_successful_requests": {"count": successes},
            }
        });
        fs::write(
            folder.join("checks.json"),
            serde_json::to_vec(&checks).unwrap(),
        )
        .unwrap();
        fs::write(folder.join("env.json"), serde_json::to_vec(&meta).unwrap()).unwrap();
        fs::write(
            folder.join("summary.json"),
            serde_json::to_vec(&summary).unwrap(),
        )
        .unwrap();

        let events = if is_ac50 {
            let mut s = concat!(
                "{\"event\":\"run_start\",\"time\":\"2026-12-18T10:00:00Z\"}\n",
                "{\"event\":\"fault_injected\",\"time\":\"2026-12-18T10:00:15Z\",\"backend\":\"worker1\"}\n",
                "{\"event\":\"ejected\",\"time\":\"2026-12-18T10:00:15.05Z\",\"backend\":\"worker1\"}\n",
            ).to_string();
            if !drop_ac50_clear || dropped {
                s.push_str("{\"event\":\"fault_cleared\",\"time\":\"2026-12-18T10:00:45Z\",\"backend\":\"worker1\",\"received\":20,\"failed\":20}\n");
            } else {
                dropped = true;
            }
            s.push_str("{\"event\":\"run_end\",\"time\":\"2026-12-18T10:01:00Z\"}\n");
            s
        } else {
            concat!(
                "{\"event\":\"run_start\",\"time\":\"2026-12-18T10:00:00Z\"}\n",
                "{\"event\":\"run_end\",\"time\":\"2026-12-18T10:01:00Z\"}\n",
            )
            .to_string()
        };
        fs::write(folder.join("events.jsonl"), events).unwrap();
    }
}

fn run_report_bin(dir: &std::path::Path, extra_args: &[&str]) -> (i32, String) {
    let exe = env!("CARGO_BIN_EXE_pb29");
    let dir_s = dir.to_str().unwrap();
    let mut args = vec!["report", "--results", dir_s];
    args.extend_from_slice(extra_args);
    let out = Command::new(exe).args(&args).output().unwrap();
    (
        out.status.code().unwrap_or(-1),
        String::from_utf8_lossy(&out.stdout).into_owned(),
    )
}

#[test]
fn report_synthetic_campaign_duplicate_and_missing_ac50_clear() {
    let dir = TempDir::new().unwrap();
    write_campaign(dir.path(), "demo", BLOCKS, None, false);
    let code = report(&["demo".to_string()], None, dir.path()).unwrap();
    assert_eq!(code, 0);

    let (bin_code, out) = run_report_bin(dir.path(), &["demo"]);
    assert_eq!(bin_code, 0, "{out}");
    assert!(out.contains("OK: every run has"), "{out}");
    assert!(out.contains("P95 vs full -10.00% (n 5)"), "{out}");

    let err = report(&["demo".to_string(), "demo".to_string()], None, dir.path()).unwrap_err();
    assert!(err.contains("given twice"), "{err}");

    let bad_dir = TempDir::new().unwrap();
    write_campaign(bad_dir.path(), "demo", BLOCKS, None, true);
    let bad_code = report(&["demo".to_string()], None, bad_dir.path()).unwrap();
    assert_eq!(bad_code, 1);
}

#[test]
fn report_fails_on_incomplete_campaign_and_passes_when_split_across_prefixes() {
    let one_block = TempDir::new().unwrap();
    write_campaign(one_block.path(), "demo", &[1], None, false);
    let (code, out) = run_report_bin(one_block.path(), &["demo"]);
    assert_eq!(code, 1, "{out}");
    assert!(
        out.contains("demo-e04-2400-full-b2: folder is missing"),
        "{out}"
    );
    assert!(
        out.contains("demo-ac50-2050-err-on-pass-on-b5: folder is missing"),
        "{out}"
    );
    assert!(
        out.lines()
            .any(|l| l.contains("fixed-weights") && l.contains("P95 vs full -10.00% (n 1)")),
        "{out}"
    );

    let missing_4_5 = TempDir::new().unwrap();
    write_campaign(missing_4_5.path(), "demo", &[1, 2, 3], None, false);
    let (code, out) = run_report_bin(missing_4_5.path(), &["demo"]);
    assert_eq!(code, 1, "{out}");
    assert!(
        out.contains("demo-e04-2400-full-b4: folder is missing"),
        "{out}"
    );
    assert!(
        out.contains("demo-ac50-2050-err-on-pass-on-b5: folder is missing"),
        "{out}"
    );

    let split = TempDir::new().unwrap();
    write_campaign(split.path(), "p1", &[1, 2, 3], None, false);
    write_campaign(split.path(), "p2", &[4, 5], None, false);
    let (code, out) = run_report_bin(split.path(), &["p1", "p2"]);
    assert_eq!(code, 0, "{out}");
    assert!(out.contains("OK: every run has"), "{out}");
    assert!(out.contains("P95 vs full -10.00% (n 5)"), "{out}");
}

#[test]
fn report_part_filter_ignores_other_parts_and_flags_non_plan_or_missing() {
    let full = TempDir::new().unwrap();
    write_campaign(full.path(), "demo", BLOCKS, None, false);
    let (code, out) = run_report_bin(full.path(), &["--part", "e04", "demo"]);
    assert_eq!(code, 0, "{out}");
    assert!(out.contains("OK: every run has"), "{out}");
    assert!(out.contains("PART A: E04"), "{out}");
    assert!(!out.contains("not a run of the plan"), "{out}");
    assert!(!out.contains("PART A: E05"), "{out}");
    assert!(!out.contains("PART B: AC-50"), "{out}");

    let e04_only = TempDir::new().unwrap();
    write_campaign(e04_only.path(), "demo", BLOCKS, Some("e04"), false);
    let (code, out) = run_report_bin(e04_only.path(), &["--part", "e04", "demo"]);
    assert_eq!(code, 0, "{out}");
    assert!(out.contains("OK: every run has"), "{out}");

    fs::create_dir_all(full.path().join("demo-e04-2400-bogus-b1")).unwrap();
    fs::create_dir_all(full.path().join("demo-e04-2400-full-b6")).unwrap();
    let (code, out) = run_report_bin(full.path(), &["--part", "e04", "demo"]);
    assert_eq!(code, 1, "{out}");
    assert!(
        out.contains("demo-e04-2400-bogus-b1: not a run of the plan, ignored"),
        "{out}"
    );
    assert!(
        out.contains("demo-e04-2400-full-b6: not a run of the plan, ignored"),
        "{out}"
    );

    fs::remove_dir_all(e04_only.path().join("demo-e04-2400-full-b5")).unwrap();
    let (code, out) = run_report_bin(e04_only.path(), &["--part", "e04", "demo"]);
    assert_eq!(code, 1, "{out}");
    assert!(
        out.contains("demo-e04-2400-full-b5: folder is missing"),
        "{out}"
    );
}

#[test]
fn report_excludes_invalid_run_from_pair_and_median() {
    let dir = TempDir::new().unwrap();
    write_campaign(dir.path(), "demo", BLOCKS, None, false);

    let mark_invalid = |name: &str| {
        let folder = dir.path().join(name);
        let checks = json!({
            "run_valid": false,
            "invalid_reasons": ["dropped share exceeds 1% (200 dropped, 100000 attempts)"],
            "dropped_share": 0.02,
            "fallback_rate": 0.01,
            "fallback_flag": false,
            "generator_cpu_peak_pct": 45.0,
            "generator_cpu_limit_pct": 160,
            "class_latency": {
                "cpu": {"p95_ms": 148.5},
                "io": {"p95_ms": 118.8},
                "light": {"p95_ms": 49.5},
            }
        });
        let summary = json!({
            "metrics": {
                "measured_success_duration": {"p(95)": 99.0, "p(99)": 198.0},
                "http_reqs{scenario:measure}": {"count": 100000},
                "measured_successful_requests": {"count": 99800},
            }
        });
        fs::write(
            folder.join("checks.json"),
            serde_json::to_vec(&checks).unwrap(),
        )
        .unwrap();
        fs::write(
            folder.join("summary.json"),
            serde_json::to_vec(&summary).unwrap(),
        )
        .unwrap();
    };

    mark_invalid("demo-e04-2400-fixed-weights-b1");
    mark_invalid("demo-e05-2940-full-b1");

    let (code, out) = run_report_bin(dir.path(), &["demo"]);
    assert_eq!(code, 0, "{out}");
    assert!(
        out.contains("demo-e04-2400-fixed-weights-b1 | INVALID"),
        "{out}"
    );
    assert!(out.contains("demo-e05-2940-full-b1 | INVALID"), "{out}");
    assert!(
        out.contains("demo-e04-2400-fixed-weights-b1: not sustained"),
        "{out}"
    );
    assert!(
        out.contains("demo-e05-2940-full-b1: not sustained"),
        "{out}"
    );

    let e04_section = out
        .split("PART A: E04")
        .nth(1)
        .unwrap()
        .split("PART A: E05")
        .next()
        .unwrap();
    assert!(
        e04_section.lines().any(|l| {
            l.contains("fixed-weights")
                && l.contains("(valid 4/5)")
                && l.contains("p95 9.00 ms (9.00 to 9.00, n 4/4)")
                && l.contains("P95 vs full -10.00% (n 4)")
        }),
        "{e04_section}"
    );

    let e05_section = out
        .split("PART A: E05")
        .nth(1)
        .unwrap()
        .split("PART B: AC-50")
        .next()
        .unwrap();
    assert!(
        e05_section.lines().any(|l| {
            l.contains("full")
                && l.contains("(valid 4/5)")
                && l.contains("p95 10.00 ms (10.00 to 10.00, n 4/4)")
        }),
        "{e05_section}"
    );
    assert!(
        e05_section.lines().any(|l| {
            l.contains("fixed-weights")
                && l.contains("(valid 5/5)")
                && l.contains("P95 vs full -10.00% (n 4)")
        }),
        "{e05_section}"
    );
}

#[test]
fn report_fails_on_overlapping_split_across_prefixes() {
    let dir = TempDir::new().unwrap();
    write_campaign(dir.path(), "p1", &[1, 2, 3], None, false);
    fs::remove_dir_all(dir.path().join("p1-e04-2400-ignore-class-b3")).unwrap();
    write_campaign(dir.path(), "p2", &[3, 4, 5], None, false);

    let (code, out) = run_report_bin(dir.path(), &["p1", "p2"]);
    assert_eq!(code, 1, "{out}");
    assert!(!out.contains("OK: every run has"), "{out}");
    assert!(
        out.contains(
            "e04-2400-full-b3: duplicate cell across prefixes (p1-e04-2400-full-b3, p2-e04-2400-full-b3)"
        ),
        "{out}"
    );
    assert!(
        out.contains(
            "ac50-2050-err-on-pass-on-b3: duplicate cell across prefixes (p1-ac50-2050-err-on-pass-on-b3, p2-ac50-2050-err-on-pass-on-b3)"
        ),
        "{out}"
    );
    assert!(
        !out.contains("e04-2400-ignore-class-b3: duplicate cell"),
        "{out}"
    );
    assert!(!out.contains("folder is missing"), "{out}");
}
