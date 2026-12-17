use cloudadapt::pb24::DOCKER;
use cloudadapt::pb25::{self, plan, refuse_env, BLOCKS, POLICIES};
use cloudadapt::pb25_report::{check_order, parse_headline, report, ReportRun};
use serde_json::json;
use std::collections::HashSet;
use std::fs;
use std::process::Command;
use tempfile::TempDir;

#[test]
fn plan_counts_order_and_fixed_values() {
    let runs = plan("demo", BLOCKS);
    assert_eq!(runs.len(), 98);
    let names: HashSet<_> = runs.iter().map(|(n, _)| n).collect();
    assert_eq!(names.len(), 98);
    let first_seven: Vec<&str> = runs[..7]
        .iter()
        .map(|(_, e)| e.iter().find(|(k, _)| k == "POLICY").unwrap().1.as_str())
        .collect();
    assert_eq!(
        first_seven,
        vec!["lrt", "rr", "lr", "p2c", "wrr", "lrt-decay", "halb"]
    );
    assert_eq!(POLICIES.len(), 7);
}

#[test]
fn refuse_env_guards_before_lock() {
    let exe = env!("CARGO_BIN_EXE_pb25");
    for (k, v) in [
        ("PILOT_COMMAND", "/bin/false"),
        ("BASH_ENV", "/tmp/x"),
        ("DOCKER_DEFAULT_PLATFORM", "linux/amd64"),
        ("BASH_FUNC_foo%%", "() { :; }"),
    ] {
        let out = Command::new(exe)
            .args(["run", "demo", "--dry-run"])
            .env(k, v)
            .env_remove(pb25::FAKES)
            .output()
            .unwrap();
        assert_eq!(out.status.code(), Some(1), "env {k} should fail");
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(stderr.contains("pb25:"), "{stderr}");
    }
    let _ = (refuse_env, DOCKER);
}

#[test]
fn report_missing_prefix_exits_1() {
    let dir = TempDir::new().unwrap();
    let code = report(&["missing".to_string()], &[], plan, dir.path()).unwrap();
    assert_eq!(code, 1);
    let _ = fs::read_dir(dir.path()).unwrap();
}

#[test]
fn adversarial_refuses_host_probe_and_shellopts_without_fakes() {
    let exe = env!("CARGO_BIN_EXE_pb25");
    for (k, v) in [("HOST_PROBE", "/bin/true"), ("SHELLOPTS", "errexit")] {
        let out = Command::new(exe)
            .args(["run", "demo", "--dry-run"])
            .env(k, v)
            .env_remove(pb25::FAKES)
            .output()
            .unwrap();
        assert_eq!(out.status.code(), Some(1), "env {k} should fail");
    }
}

#[test]
fn report_rejects_duplicate_prefix_and_headline_overflow() {
    let dir = TempDir::new().unwrap();
    let err = report(
        &["demo".to_string(), "demo".to_string()],
        &[],
        plan,
        dir.path(),
    )
    .unwrap_err();
    assert!(err.contains("given twice"), "{err}");

    let err = parse_headline(
        &["demo:99999999999999999999999".to_string()],
        &["demo".to_string()],
    )
    .unwrap_err();
    assert!(err.contains("invalid block"), "{err}");
}

#[test]
fn check_order_rejects_mixed_naive_and_aware_timestamps() {
    let mk = |name: &str, started_at: &str| ReportRun {
        prefix: "demo".to_string(),
        name: name.to_string(),
        scenario: "e01".to_string(),
        rate: "6200".to_string(),
        rate_int: 6200,
        policy: "rr".to_string(),
        block: 1,
        checks: None,
        env: Some(json!({ "started_at": started_at })),
        summary: None,
        reasons: Vec::new(),
        label: None,
        events_counts: None,
    };
    let r1 = mk("demo-e01-6200-rr-b1", "2026-12-17T10:00:00Z");
    let r2 = mk("demo-e01-6200-lr-b1", "2026-12-17T10:01:00");
    assert_eq!(check_order(&[&r1, &r2]), 1);
}
