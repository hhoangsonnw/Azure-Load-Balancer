use cloudadapt::pb24::DOCKER;
use cloudadapt::pb25::{self, plan, refuse_env, BLOCKS, POLICIES};
use cloudadapt::pb25_report::report;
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
