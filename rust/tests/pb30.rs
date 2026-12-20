use cloudadapt::pb24::EnvPairs;
use cloudadapt::pb25::{self, BLOCKS};
use cloudadapt::pb25_report::{collect, parse_name, ReportRun};
use cloudadapt::pb26;
use cloudadapt::pb27;
use cloudadapt::pb28;
use cloudadapt::pb29;
use cloudadapt::pb29_report::parse_name as pb29_parse_name;
use cloudadapt::pb30_report::{format_paired_group, PAIRED_POLICIES, PB29_ABLATION_POLICIES};
use serde_json::{json, Value};
use std::fs;
use std::path::Path;
use std::process::Command;
use tempfile::TempDir;

#[allow(clippy::too_many_arguments)]
fn write_run_folder(
    root: &Path,
    name: &str,
    started_at: &str,
    policy: &str,
    rate: i64,
    config_hash: &str,
    proxy_cfg: &str,
    valid: bool,
    reasons: &[&str],
    p95: f64,
    attempts: i64,
    successes: i64,
) {
    let folder = root.join(name);
    fs::create_dir_all(&folder).unwrap();
    let checks = json!({
        "run_valid": valid,
        "invalid_reasons": reasons,
        "dropped_share": if attempts > 0 { (attempts - successes) as f64 / attempts as f64 } else { 0.0 },
        "fallback_rate": 0.0,
        "fallback_flag": false,
        "generator_cpu_peak_pct": 40.0,
        "generator_cpu_limit_pct": 160,
        "class_latency": {
            "cpu": {"p95_ms": p95 * 1.5},
            "io": {"p95_ms": p95 * 1.1},
            "light": {"p95_ms": p95 * 0.5},
        }
    });
    let meta = json!({
        "name": name,
        "started_at": started_at,
        "git_commit": "c1",
        "config_hash": config_hash,
        "docker": {"ncpu": 8, "mem_total_bytes": 8322383872i64},
        "load": {
            "policy": policy,
            "seed": 1,
            "rate_per_s": rate,
            "vus": 200,
            "weak": "a",
            "mix": "e04",
            "duration": "60s",
            "proxy_config": proxy_cfg,
        }
    });
    let summary = json!({
        "metrics": {
            "measured_success_duration": {"p(95)": p95, "p(99)": p95 * 2.0},
            "http_reqs{scenario:measure}": {"count": attempts},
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
}

fn collect_pb27(dir: &Path, prefix: &str) -> Vec<ReportRun> {
    let mut problems = Vec::new();
    collect(
        prefix,
        dir,
        |p, b| pb27::plan(p, b, false),
        parse_name,
        &mut problems,
    )
}

#[test]
fn paired_known_diffs_odd_and_even_medians_and_ranges() {
    let dir = TempDir::new().unwrap();
    let halb_p95 = [8.0, 9.0, 13.0, 10.0];
    let halb_suc = [990, 995, 1000, 1000];
    let rr_p95 = [9.0, 10.0, 12.0, 15.0];
    let rr_suc = [992, 996, 1000, 1000];

    for (idx, (name, env)) in pb27::plan("demo", &[1, 2, 3, 4], false)
        .into_iter()
        .enumerate()
    {
        let policy = env.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str();
        let proxy_cfg = env
            .iter()
            .find(|(k, _)| k == "PROXY_CONFIG")
            .unwrap()
            .1
            .as_str();
        let block = parse_name("demo", &name).unwrap().block as usize;
        let (p95, suc, valid, reasons): (f64, i64, bool, Vec<&str>) = match policy {
            "lr" => (10.0, 1000, true, vec![]),
            "halb" if block <= 3 => (halb_p95[block - 1], halb_suc[block - 1], true, vec![]),
            "halb" => (halb_p95[3], halb_suc[3], false, vec!["CPU sampling failed"]),
            "rr" => (rr_p95[block - 1], rr_suc[block - 1], true, vec![]),
            _ => (11.0, 1000, true, vec![]),
        };
        let hour = 10 + idx / 60;
        let min = idx % 60;
        write_run_folder(
            dir.path(),
            &name,
            &format!("2026-12-17T{hour:02}:{min:02}:00Z"),
            policy,
            2940,
            "h1",
            proxy_cfg,
            valid,
            &reasons,
            p95,
            1000,
            suc,
        );
    }

    let runs = collect_pb27(dir.path(), "demo");
    let out = format_paired_group("E05 2940 (demo)", &runs, "lr", PAIRED_POLICIES);

    assert!(out.contains("E05 2940 (demo) | halb vs lr"));
    assert!(out.contains("demo b1: P95 diff -20.00% | success diff -1.000 pp"));
    assert!(out.contains("demo b2: P95 diff -10.00% | success diff -0.500 pp"));
    assert!(out.contains("demo b3: P95 diff +30.00% | success diff +0.000 pp"));
    assert!(
        out.contains("demo b4: excluded (demo-e05-2940-halb-b4: invalid (CPU sampling failed))")
    );
    // Odd n = 3: sorted [-20, -10, +30] -> median -10.00%, sorted [-1.0, -0.5, 0.0] -> median -0.500 pp.
    assert!(out.contains(
        "  summary: P95 diff median -10.00% (range -20.00% to +30.00%, n 3) | success diff median -0.500 pp (range -1.000 pp to +0.000 pp, n 3)"
    ));

    // Even n = 4: sorted [-10, 0, +20, +50] -> median +10.00%, sorted [-0.8, -0.4, 0, 0] -> median -0.200 pp.
    assert!(out.contains("E05 2940 (demo) | rr vs lr"));
    assert!(out.contains(
        "  summary: P95 diff median +10.00% (range -10.00% to +50.00%, n 4) | success diff median -0.200 pp (range -0.800 pp to +0.000 pp, n 4)"
    ));
}

#[test]
fn paired_excludes_invalid_missing_lr_missing_and_n0() {
    let dir = TempDir::new().unwrap();
    for (idx, (name, env)) in pb27::plan("demo", &[1, 2, 3, 4], false)
        .into_iter()
        .enumerate()
    {
        let policy = env.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str();
        let proxy_cfg = env
            .iter()
            .find(|(k, _)| k == "PROXY_CONFIG")
            .unwrap()
            .1
            .as_str();
        let block = parse_name("demo", &name).unwrap().block;

        // Omit halb in b2 and lr in b3 from disk completely.
        if (policy == "halb" && block == 2) || (policy == "lr" && block == 3) {
            continue;
        }
        let (valid, reasons): (bool, Vec<&str>) = match (policy, block) {
            ("halb", 1) => (
                false,
                vec!["dropped share exceeds 1% (50 dropped, 1000 attempts)"],
            ),
            ("lr", 4) => (false, vec!["k6 exit code 99"]),
            _ => (true, vec![]),
        };
        let hour = 10 + idx / 60;
        let min = idx % 60;
        write_run_folder(
            dir.path(),
            &name,
            &format!("2026-12-17T{hour:02}:{min:02}:00Z"),
            policy,
            2940,
            "h1",
            proxy_cfg,
            valid,
            &reasons,
            10.0,
            1000,
            1000,
        );
    }

    let runs = collect_pb27(dir.path(), "demo");
    let out = format_paired_group("E05 2940 (demo)", &runs, "lr", PAIRED_POLICIES);

    assert!(out.contains(
        "demo b1: excluded (demo-e05-2940-halb-b1: invalid (dropped share exceeds 1% (50 dropped, 1000 attempts)))"
    ));
    assert!(out.contains("demo b2: excluded (demo-e05-2940-halb-b2: missing)"));
    assert!(out.contains("demo b3: excluded (demo-e05-2940-lr-b3: missing)"));
    assert!(out.contains("demo b4: excluded (demo-e05-2940-lr-b4: invalid (k6 exit code 99))"));
    let halb_section = out
        .split("E05 2940 (demo) | halb vs lr")
        .nth(1)
        .unwrap()
        .split("E05 2940 (demo) | lrt-decay vs lr")
        .next()
        .unwrap();
    assert!(halb_section.contains(
        "summary: P95 diff median n/a (range n/a, n 0) | success diff median n/a (range n/a, n 0)"
    ));
}

#[test]
fn paired_keeps_lrt_and_lrt_decay_apart_despite_shared_config_hash() {
    let dir = TempDir::new().unwrap();
    for (idx, (name, env)) in pb27::plan("demo", &[1, 2, 3], false)
        .into_iter()
        .enumerate()
    {
        let policy = env.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str();
        let proxy_cfg = env
            .iter()
            .find(|(k, _)| k == "PROXY_CONFIG")
            .unwrap()
            .1
            .as_str();
        let (p95, suc) = match policy {
            "lr" => (10.0, 1000),
            "lrt" => (11.0, 998),
            "lrt-decay" => (8.0, 995),
            _ => (10.0, 1000),
        };
        let hour = 10 + idx / 60;
        let min = idx % 60;
        write_run_folder(
            dir.path(),
            &name,
            &format!("2026-12-17T{hour:02}:{min:02}:00Z"),
            policy,
            2940,
            "shared-config-hash",
            proxy_cfg,
            true,
            &[],
            p95,
            1000,
            suc,
        );
    }

    let runs = collect_pb27(dir.path(), "demo");
    let out = format_paired_group("E05 2940 (demo)", &runs, "lr", PAIRED_POLICIES);

    let lrt_section = out
        .split("E05 2940 (demo) | lrt vs lr")
        .nth(1)
        .unwrap()
        .split("E05 2940 (demo) | p2c vs lr")
        .next()
        .unwrap();
    assert!(lrt_section.contains("P95 diff +10.00% | success diff -0.200 pp"));
    assert!(lrt_section.contains("P95 diff median +10.00% (range +10.00% to +10.00%, n 3)"));

    let decay_section = out
        .split("E05 2940 (demo) | lrt-decay vs lr")
        .nth(1)
        .unwrap();
    assert!(decay_section.contains("P95 diff -20.00% | success diff -0.500 pp"));
    assert!(decay_section.contains("P95 diff median -20.00% (range -20.00% to -20.00%, n 3)"));
}

#[test]
fn paired_pb29_ablations_vs_full() {
    let dir = TempDir::new().unwrap();
    for (idx, (name, env)) in pb29::plan("demo", &[1, 2, 3, 4], Some("e04"))
        .into_iter()
        .enumerate()
    {
        let parsed = pb29_parse_name("demo", &name).unwrap();
        let policy = parsed.policy;
        let proxy_cfg = env_val(&env, "PROXY_CONFIG");
        let block = parsed.block;
        // Omit score-all b2 from disk to test missing ablation run handling.
        if policy == "score-all" && block == 2 {
            continue;
        }
        let (p95, suc, valid, reasons): (f64, i64, bool, Vec<&str>) = match (policy.as_str(), block)
        {
            ("full", _) => (20.0, 1000, true, vec![]),
            ("fixed-weights", 1) => (18.0, 1000, true, vec![]),
            ("fixed-weights", 2) => (19.0, 1000, true, vec![]),
            ("fixed-weights", 3) => (17.0, 995, true, vec![]),
            ("fixed-weights", 4) => (18.0, 950, false, vec!["dropped share exceeds 1%"]),
            ("ignore-class", _) => (22.0, 1000, true, vec![]),
            ("score-all", 1) => (40.0, 998, true, vec![]),
            ("score-all", 3) => (60.0, 996, true, vec![]),
            ("score-all", 4) => (
                30.0,
                1000,
                false,
                vec!["generator CPU peak 170% exceeds 160%"],
            ),
            _ => (20.0, 1000, true, vec![]),
        };
        let hour = 10 + idx / 60;
        let min = idx % 60;
        write_run_folder(
            dir.path(),
            &name,
            &format!("2026-12-19T{hour:02}:{min:02}:00Z"),
            &policy,
            2400,
            "h-pb29",
            &proxy_cfg,
            valid,
            &reasons,
            p95,
            1000,
            suc,
        );
    }

    let mut problems = Vec::new();
    let runs = collect(
        "demo",
        dir.path(),
        |p, b| pb29::plan(p, b, Some("e04")),
        pb29_parse_name,
        &mut problems,
    );
    let out = format_paired_group("E04 2400 (demo)", &runs, "full", PB29_ABLATION_POLICIES);

    assert!(out.contains("E04 2400 (demo) | fixed-weights vs full"));
    assert!(out.contains("demo b1: P95 diff -10.00% | success diff +0.000 pp"));
    assert!(out.contains("demo b2: P95 diff -5.00% | success diff +0.000 pp"));
    assert!(out.contains("demo b3: P95 diff -15.00% | success diff -0.500 pp"));
    assert!(out.contains(
        "demo b4: excluded (demo-e04-2400-fixed-weights-b4: invalid (dropped share exceeds 1%))"
    ));
    assert!(out.contains(
        "  summary: P95 diff median -10.00% (range -15.00% to -5.00%, n 3) | success diff median +0.000 pp (range -0.500 pp to +0.000 pp, n 3)"
    ));

    assert!(out.contains("E04 2400 (demo) | ignore-class vs full"));
    assert!(out.contains("  summary: P95 diff median +10.00% (range +10.00% to +10.00%, n 4)"));

    assert!(out.contains("E04 2400 (demo) | score-all vs full"));
    assert!(out.contains("demo b2: excluded (demo-e04-2400-score-all-b2: missing)"));
    assert!(out.contains("demo b4: excluded (demo-e04-2400-score-all-b4: invalid (generator CPU peak 170% exceeds 160%))"));
    assert!(out.contains("  summary: P95 diff median +150.00% (range +100.00% to +200.00%, n 2)"));
}

#[test]
fn pb30_binary_exits_nonzero_on_empty_results() {
    let dir = TempDir::new().unwrap();
    let exe = env!("CARGO_BIN_EXE_pb30");
    let out = Command::new(exe)
        .args(["--results", dir.path().to_str().unwrap()])
        .output()
        .unwrap();
    assert!(!out.status.success());
}

fn env_val(env: &EnvPairs, key: &str) -> String {
    env.iter()
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.clone())
        .unwrap_or_default()
}

fn write_campaign_runs(
    dir: &Path,
    runs: Vec<(String, EnvPairs)>,
    day: u32,
    is_pb26: bool,
    is_pb27: bool,
    is_pb28: bool,
    is_pb29: bool,
) {
    for (idx, (name, env)) in runs.into_iter().enumerate() {
        let folder = dir.join(&name);
        fs::create_dir_all(&folder).unwrap();
        let policy = env_val(&env, "POLICY");
        let rate: i64 = env_val(&env, "RATE").parse().unwrap();
        let high_rate = env_val(&env, "HIGH_RATE");
        let proxy_cfg = env_val(&env, "PROXY_CONFIG");
        let worker_cfg = env_val(&env, "WORKER_CONFIG");
        let weak = env_val(&env, "WEAK");
        let mix = env_val(&env, "MIX");
        let faults = env_val(&env, "FAULTS");
        let seed: i64 = env_val(&env, "SEED").parse().unwrap();
        let dur_s = env_val(&env, "DURATION");

        let p95 = match policy.as_str() {
            "lr" => 10.0,
            "lrt-decay" => 8.5,
            _ => 9.0,
        };
        let checks = json!({
            "run_valid": true,
            "invalid_reasons": [],
            "dropped_share": 0.0,
            "fallback_rate": 0.01,
            "fallback_flag": false,
            "generator_cpu_peak_pct": 40.0,
            "generator_cpu_limit_pct": 160,
            "class_latency": {
                "cpu": {"p95_ms": p95 * 1.5},
                "io": {"p95_ms": p95 * 1.2},
                "light": {"p95_ms": p95 * 0.5},
            }
        });

        let mut load = serde_json::Map::new();
        load.insert("policy".to_string(), json!(policy));
        load.insert("seed".to_string(), json!(seed));
        load.insert("rate_per_s".to_string(), json!(rate));
        load.insert("vus".to_string(), json!(200));
        load.insert("weak".to_string(), json!(weak));
        load.insert("mix".to_string(), json!(mix));
        load.insert("warmup".to_string(), json!("30s"));
        load.insert("duration".to_string(), json!(format!("{dur_s}s")));
        load.insert("faults".to_string(), json!(faults));
        load.insert("proxy_config".to_string(), json!(proxy_cfg));
        load.insert(
            "worker_config".to_string(),
            json!(if worker_cfg.is_empty() {
                "config/worker.json".to_string()
            } else {
                worker_cfg
            }),
        );
        if is_pb26 && !high_rate.is_empty() {
            load.insert(
                "high_rate_per_s".to_string(),
                json!(high_rate.parse::<i64>().unwrap()),
            );
        }

        let hour = 10 + (idx / 60);
        let min = idx % 60;
        let meta = json!({
            "name": name,
            "started_at": format!("2026-12-{day:02}T{hour:02}:{min:02}:00Z"),
            "git_commit": "c1",
            "config_hash": format!("h-{}", proxy_cfg.rsplit('/').next().unwrap()),
            "docker": {"ncpu": 8, "mem_total_bytes": 8322383872i64},
            "load": Value::Object(load),
        });

        let mut metrics = serde_json::Map::new();
        metrics.insert(
            "measured_success_duration".to_string(),
            json!({"p(95)": p95, "p(99)": p95 * 2.0}),
        );
        metrics.insert(
            "http_reqs{scenario:measure}".to_string(),
            json!({"count": 100000}),
        );
        metrics.insert(
            "measured_successful_requests".to_string(),
            json!({"count": 99990}),
        );
        if is_pb26 && name.contains("-e03-") {
            for step in ["low1", "high", "low2"] {
                metrics.insert(
                    format!("step_attempts{{step:{step}}}"),
                    json!({"count": 10000}),
                );
                metrics.insert(
                    format!("step_successes{{step:{step}}}"),
                    json!({"count": 10000}),
                );
                metrics.insert(
                    format!("step_success_duration{{step:{step}}}"),
                    json!({"p(50)": 1.0, "p(95)": 2.0, "p(99)": 3.0}),
                );
            }
        }
        let summary = json!({ "metrics": Value::Object(metrics) });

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

        if is_pb27 || is_pb28 || is_pb29 {
            let mut events =
                "{\"event\":\"run_start\",\"time\":\"2026-12-17T10:00:00Z\"}\n".to_string();
            if is_pb28 && name.contains("-e06-") {
                events.push_str(
                    "{\"event\":\"fault_injected\",\"time\":\"2026-12-17T10:00:15Z\",\"backend\":\"worker1\"}\n\
                     {\"event\":\"fault_cleared\",\"time\":\"2026-12-17T10:00:45Z\",\"backend\":\"worker1\"}\n",
                );
                fs::write(
                    folder.join("services.log"),
                    "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:05Z\",\"backend\":\"worker1\"}\n\
                     proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20Z\",\"backend\":\"worker2\"}\n\
                     proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:50Z\",\"backend\":\"worker1\"}\n",
                )
                .unwrap();
            } else if is_pb28 && name.contains("-e07-") {
                events.push_str(
                    "{\"event\":\"detection_summary\",\"time\":\"2026-12-17T10:00:20Z\",\"origin_time\":\"2026-12-17T10:00:20Z\",\"backend\":\"worker1\",\"detection_s\":2.5,\"passive_ejection_s\":0.05,\"effective_exclusion_s\":0.05}\n",
                );
                fs::write(
                    folder.join("services.log"),
                    "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20.040Z\",\"backend\":\"worker1\"}\n\
                     proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20.060Z\",\"backend\":\"worker2\"}\n",
                )
                .unwrap();
            } else if is_pb29 && name.contains("-ac50-") {
                events.push_str(
                    "{\"event\":\"fault_injected\",\"time\":\"2026-12-17T10:00:15Z\",\"backend\":\"worker1\"}\n\
                     {\"event\":\"fault_cleared\",\"time\":\"2026-12-17T10:00:45Z\",\"backend\":\"worker1\",\"received\":100,\"failed\":5}\n",
                );
            }
            events.push_str("{\"event\":\"run_end\",\"time\":\"2026-12-17T10:01:00Z\"}\n");
            fs::write(folder.join("events.jsonl"), events).unwrap();
        }
    }
}

fn write_full_pb30_fixture(dir: &Path) {
    write_campaign_runs(
        dir,
        pb25::plan("pb25eval1", BLOCKS),
        15,
        false,
        false,
        false,
        false,
    );
    write_campaign_runs(
        dir,
        pb25::plan("pb25eval2", &[4, 5]),
        15,
        false,
        false,
        false,
        false,
    );
    write_campaign_runs(
        dir,
        pb26::plan("pb26eval1", BLOCKS),
        16,
        true,
        false,
        false,
        false,
    );
    write_campaign_runs(
        dir,
        pb27::plan("pb27eval1", BLOCKS, false),
        17,
        false,
        true,
        false,
        false,
    );
    write_campaign_runs(
        dir,
        pb28::plan("pb28eval1", BLOCKS, None),
        18,
        false,
        false,
        true,
        false,
    );
    write_campaign_runs(
        dir,
        pb29::plan("pb29eval2", BLOCKS, None),
        19,
        false,
        false,
        false,
        true,
    );
}

#[test]
fn pb30_binary_runs_all_reports_is_deterministic_and_excludes_pb29eval1() {
    let dir = TempDir::new().unwrap();
    write_full_pb30_fixture(dir.path());
    // Decoy aborted campaign that pb30 must ignore completely.
    write_campaign_runs(
        dir.path(),
        pb29::plan("pb29eval1", &[1], Some("e04")),
        19,
        false,
        false,
        false,
        true,
    );

    let exe = env!("CARGO_BIN_EXE_pb30");
    let out1 = Command::new(exe)
        .args(["--results", dir.path().to_str().unwrap()])
        .output()
        .unwrap();
    let out2 = Command::new(exe)
        .args(["--results", dir.path().to_str().unwrap()])
        .output()
        .unwrap();

    assert!(
        out1.status.success(),
        "pb30 exited {}: stderr={}",
        out1.status,
        String::from_utf8_lossy(&out1.stderr)
    );
    assert_eq!(out1.stdout, out2.stdout);
    let stdout = String::from_utf8(out1.stdout).unwrap();
    assert!(!stdout.contains("pb29eval1"));
    assert!(stdout.contains("=== PAIRED VS LEAST REQUESTS ==="));
    assert!(stdout.contains("E01 6200 (pb25 headline: pb25eval1:1,2,3 pb25eval2:4,5)"));
    assert!(stdout.contains("E07 2050 (pb28eval1)"));
    assert!(stdout.contains("=== PAIRED PB-29 ABLATIONS VS FULL ==="));
    assert!(stdout.contains("E04 2400 (pb29eval2) | fixed-weights vs full"));
    assert!(stdout.contains("E04 2400 (pb29eval2) | ignore-class vs full"));
    assert!(stdout.contains("E04 2400 (pb29eval2) | score-all vs full"));
    assert!(stdout.contains("E05 2940 (pb29eval2) | fixed-weights vs full"));
    let paired_section = stdout
        .split("=== PAIRED VS LEAST REQUESTS ===")
        .nth(1)
        .unwrap();
    assert!(!paired_section.contains("ac50"));
    assert!(!paired_section.contains("AC50"));
    assert!(!paired_section.contains("err-on-pass-on"));
}

#[test]
fn pb30_binary_exits_nonzero_when_any_expected_block_is_missing() {
    let exe = env!("CARGO_BIN_EXE_pb30");
    for prefix in [
        "pb25eval1",
        "pb25eval2",
        "pb26eval1",
        "pb27eval1",
        "pb28eval1",
        "pb29eval2",
    ] {
        let dir = TempDir::new().unwrap();
        write_full_pb30_fixture(dir.path());
        let mut deleted = 0usize;
        for entry in fs::read_dir(dir.path()).unwrap() {
            let entry = entry.unwrap();
            let name = entry.file_name().to_string_lossy().into_owned();
            if name.starts_with(&format!("{prefix}-"))
                && name.ends_with("-b5")
                && entry.path().is_dir()
            {
                fs::remove_dir_all(entry.path()).unwrap();
                deleted += 1;
            }
        }
        assert!(deleted > 0, "expected at least one -b5 folder for {prefix}");

        let out = Command::new(exe)
            .args(["--results", dir.path().to_str().unwrap()])
            .output()
            .unwrap();
        let stdout = String::from_utf8_lossy(&out.stdout);
        assert!(
            !out.status.success(),
            "{prefix} missing block 5 unexpectedly exited 0"
        );
        assert!(
            stdout.contains(&format!(
                "expected block 5 of prefix {prefix} has no run folders"
            )),
            "{prefix} missing block 5 not named in stdout:\n{stdout}"
        );
    }
}
