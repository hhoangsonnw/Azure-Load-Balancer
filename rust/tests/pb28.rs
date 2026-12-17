use cloudadapt::pb25::BLOCKS;
use cloudadapt::pb28::{self, plan};
use cloudadapt::pb28_report::report;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::process::Command;
use tempfile::TempDir;

const PINNED_DRY_RUN: &str = "a6137ed062004165ab97db25add13a2b680e0993675682fd7e22eed355a8ef71";

#[test]
fn plan_counts_filters_and_pinned_dry_run() {
    let all_runs = plan("demo", BLOCKS, None);
    assert_eq!(all_runs.len(), 70);
    let names: HashSet<_> = all_runs.iter().map(|(n, _)| n).collect();
    assert_eq!(names.len(), 70);

    let e06 = plan("demo", BLOCKS, Some("e06"));
    assert_eq!(e06.len(), 35);
    assert!(e06.iter().all(|(n, _)| n.contains("-e06-2050-")));

    let e07 = plan("demo", BLOCKS, Some("e07"));
    assert_eq!(e07.len(), 35);
    assert!(e07.iter().all(|(n, _)| n.contains("-e07-2050-")));

    let exe = env!("CARGO_BIN_EXE_pb28");
    let out = Command::new(exe)
        .args(["run", "pb28dry", "--dry-run"])
        .output()
        .unwrap();
    assert!(out.status.success());
    let sum: String = Sha256::digest(&out.stdout)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    assert_eq!(sum, PINNED_DRY_RUN);
    let _ = (pb28::E06_RATE, pb28::E07_RATE);
}

fn write_synthetic_campaign(dir: &std::path::Path, drop_detection_on_first_e07: bool) {
    let mut dropped = false;
    for (idx, (name, env)) in plan("demo", &[1], None).into_iter().enumerate() {
        let policy = env.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str();
        let proxy_cfg = env
            .iter()
            .find(|(k, _)| k == "PROXY_CONFIG")
            .unwrap()
            .1
            .as_str();
        let worker_cfg = env
            .iter()
            .find(|(k, _)| k == "WORKER_CONFIG")
            .unwrap()
            .1
            .as_str();
        let faults = env.iter().find(|(k, _)| k == "FAULTS").unwrap().1.as_str();
        let is_e06 = name.contains("-e06-");

        let folder = dir.join(&name);
        fs::create_dir_all(&folder).unwrap();
        let checks = json!({
            "run_valid": true,
            "invalid_reasons": [],
            "dropped_share": 0.0,
            "generator_cpu_peak_pct": 40.0,
            "generator_cpu_limit_pct": 160,
        });
        let mins = idx as u32;
        let meta = json!({
            "name": name,
            "started_at": format!("2026-12-17T10:{mins:02}:00Z"),
            "git_commit": "c1",
            "config_hash": "h1",
            "docker": {"ncpu": 8, "mem_total_bytes": 8322383872i64},
            "load": {
                "policy": policy, "seed": 1, "rate_per_s": 2050, "vus": 200,
                "weak": "none", "mix": "light", "warmup": "30s", "duration": "60s",
                "faults": faults, "proxy_config": proxy_cfg, "worker_config": worker_cfg,
            }
        });
        let summary = json!({
            "metrics": {
                "measured_success_duration": {"p(95)": 5.0, "p(99)": 12.0},
                "http_reqs{scenario:measure}": {"count": 100000},
                "measured_successful_requests": {"count": 99990},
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

        if is_e06 {
            let events = concat!(
                "{\"event\":\"run_start\",\"time\":\"2026-12-17T10:00:00Z\"}\n",
                "{\"event\":\"fault_injected\",\"time\":\"2026-12-17T10:00:15Z\",\"backend\":\"worker1\"}\n",
                "{\"event\":\"fault_cleared\",\"time\":\"2026-12-17T10:00:45Z\",\"backend\":\"worker1\"}\n",
                "{\"event\":\"run_end\",\"time\":\"2026-12-17T10:01:00Z\"}\n",
            );
            fs::write(folder.join("events.jsonl"), events).unwrap();
            let services = concat!(
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:05Z\",\"backend\":\"worker1\"}\n",
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:06Z\",\"backend\":\"worker2\"}\n",
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20Z\",\"backend\":\"worker2\"}\n",
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:50Z\",\"backend\":\"worker1\"}\n",
            );
            fs::write(folder.join("services.log"), services).unwrap();
        } else {
            let mut events = concat!(
                "{\"event\":\"run_start\",\"time\":\"2026-12-17T10:00:00Z\"}\n",
                "{\"event\":\"fault_injected\",\"time\":\"2026-12-17T10:00:20Z\",\"backend\":\"worker1\",\"cause\":\"worker_killed\"}\n",
            ).to_string();
            if !drop_detection_on_first_e07 || dropped {
                events.push_str(
                    "{\"event\":\"detection_summary\",\"time\":\"2026-12-17T10:00:20Z\",\"origin_time\":\"2026-12-17T10:00:20Z\",\"backend\":\"worker1\",\"detection_s\":2.5,\"passive_ejection_s\":0.05,\"effective_exclusion_s\":0.05}\n",
                );
            } else {
                dropped = true;
            }
            events.push_str("{\"event\":\"run_end\",\"time\":\"2026-12-17T10:01:00Z\"}\n");
            fs::write(folder.join("events.jsonl"), events).unwrap();
            let services = concat!(
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20.040Z\",\"backend\":\"worker1\"}\n",
                "proxy-1 | x {\"msg\":\"assignment\",\"assigned_at\":\"2026-12-17T10:00:20.060Z\",\"backend\":\"worker2\"}\n",
            );
            fs::write(folder.join("services.log"), services).unwrap();
        }
    }
}

#[test]
fn report_synthetic_campaign_duplicate_and_missing_detection() {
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
