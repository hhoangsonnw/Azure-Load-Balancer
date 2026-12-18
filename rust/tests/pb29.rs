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

fn write_synthetic_campaign(dir: &std::path::Path, drop_ac50_clear: bool) {
    let mut dropped = false;
    for (idx, (name, env)) in plan("demo", &[1], None).into_iter().enumerate() {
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
        let mins = idx as u32;
        let meta = json!({
            "name": name,
            "started_at": format!("2026-12-18T10:{mins:02}:00Z"),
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

#[test]
fn report_synthetic_campaign_duplicate_and_missing_ac50_clear() {
    let dir = TempDir::new().unwrap();
    write_synthetic_campaign(dir.path(), false);
    let code = report(&["demo".to_string()], None, dir.path()).unwrap();
    assert_eq!(code, 0);

    let err = report(&["demo".to_string(), "demo".to_string()], None, dir.path()).unwrap_err();
    assert!(err.contains("given twice"), "{err}");

    let bad_dir = TempDir::new().unwrap();
    write_synthetic_campaign(bad_dir.path(), true);
    let bad_code = report(&["demo".to_string()], None, bad_dir.path()).unwrap();
    assert_eq!(bad_code, 1);
}
