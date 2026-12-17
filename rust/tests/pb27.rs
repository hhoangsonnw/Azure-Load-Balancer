use cloudadapt::pb25::BLOCKS;
use cloudadapt::pb27::{self, plan};
use cloudadapt::pb27_report::{events, report};
use serde_json::json;
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::process::Command;
use tempfile::TempDir;

const PINNED_DRY_RUN: &str = "926f7f2fbfb1bbeb1c507360119e5362ed6a02b3b61dad2af4321befaf79df77";

#[test]
fn plan_counts_and_pinned_dry_run() {
    let runs = plan("demo", BLOCKS, false);
    assert_eq!(runs.len(), 35);
    let names: HashSet<_> = runs.iter().map(|(n, _)| n).collect();
    assert_eq!(names.len(), 35);

    let off = plan("demo", &[2, 4], true);
    assert_eq!(off.len(), 4);

    let exe = env!("CARGO_BIN_EXE_pb27");
    let out = Command::new(exe)
        .args(["run", "pb27dry", "--dry-run"])
        .output()
        .unwrap();
    assert!(out.status.success());
    let sum: String = Sha256::digest(&out.stdout)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    assert_eq!(sum, PINNED_DRY_RUN);
    let _ = pb27::E05_RATE;
}

#[test]
fn report_synthetic_clean_campaign() {
    let dir = TempDir::new().unwrap();
    for (idx, (name, env)) in plan("demo", BLOCKS, false).into_iter().enumerate() {
        let policy = env.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str();
        let proxy_cfg = env
            .iter()
            .find(|(k, _)| k == "PROXY_CONFIG")
            .unwrap()
            .1
            .as_str();
        let value = match policy {
            "halb" => 80.0,
            "lr" => 100.0,
            _ => 120.0,
        };
        let folder = dir.path().join(&name);
        fs::create_dir_all(&folder).unwrap();
        let checks = json!({
            "run_valid": true,
            "invalid_reasons": [],
            "dropped_share": 0.0,
            "generator_cpu_peak_pct": 50,
            "generator_cpu_limit_pct": 160,
            "class_latency": {
                "cpu": {"p95_ms": value},
                "io": {"p95_ms": value * 0.5},
                "light": {"p95_ms": value * 0.1},
            }
        });
        let mins = idx as u32;
        let meta = json!({
            "name": name,
            "started_at": format!("2026-12-17T10:{mins:02}:00Z"),
            "git_commit": "c1",
            "config_hash": "h1",
            "docker": {"ncpu": 8, "mem_total_bytes": 8322383872i64},
            "load": {
                "policy": policy, "seed": 1, "rate_per_s": 2940, "vus": 200,
                "weak": "a", "mix": "e04", "duration": "60s", "proxy_config": proxy_cfg,
            }
        });
        let summary = json!({
            "metrics": {
                "measured_success_duration": {"p(95)": value},
                "http_reqs{scenario:measure}": {"count": 1000},
                "measured_successful_requests": {"count": 1000},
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
        fs::write(
            folder.join("events.jsonl"),
            "{\"event\":\"run_start\"}\n{\"event\":\"run_end\"}\n",
        )
        .unwrap();
    }
    let code = report(&["demo".to_string()], plan, dir.path()).unwrap();
    assert_eq!(code, 0);
}

#[test]
fn events_streams_and_reports_malformed_lines() {
    let dir = TempDir::new().unwrap();
    let folder = dir.path().join("demo-e05-2940-halb-b1");
    fs::create_dir_all(&folder).unwrap();
    fs::write(
        folder.join("events.jsonl"),
        concat!(
            "{\"event\":\"run_start\",\"ts\":\"2026-12-17T10:00:00Z\"}\r\n",
            "{\"event\":\"ejection_blocked\",\"backend\":\"w1\"}\n",
            "not-json\n",
            "{\"event\":\"ejection_blocked\",\"backend\":\"w1\"}\n",
            "{\"event\":\"run_end\",\"ts\":\"2026-12-17T10:01:00Z\"}\n",
        ),
    )
    .unwrap();
    let mut problems = Vec::new();
    let counts = events(&folder, &mut problems).unwrap();
    assert_eq!(counts.get("run_start"), Some(&1));
    assert_eq!(counts.get("run_end"), Some(&1));
    assert_eq!(counts.get("ejection_blocked"), Some(&2));
    assert_eq!(
        problems,
        vec!["demo-e05-2940-halb-b1: events.jsonl line 3 is not an event"]
    );
}
