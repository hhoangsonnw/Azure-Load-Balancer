use cloudadapt::pb50::{self, fault_instances, fault_parameters, faults_for, PlannedRun};
use cloudadapt::pb52::{
    self, attempt, plan, read_attempt, score_stage, BURSTS, DECAY_CONFIG, NOT_PASSED, POLICIES,
    SCENARIOS, STAGE,
};
use cloudadapt::root::find_repo_root;
use cloudadapt::time_util::parse_rfc3339;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::path::{Path, PathBuf};
use tempfile::TempDir;

const BASE: &str = "config/pb50/proxy-f5-c2000.json";

fn ev(kind: &str, seconds: u32, backend: &str) -> Value {
    json!({
        "event": kind,
        "time": format!("2026-01-01T00:00:{seconds:02}+00:00"),
        "backend": backend,
    })
}

fn write_run(
    results: &Path,
    run: &PlannedRun,
    valid: bool,
    underexposed: bool,
    extra: &[Value],
    commit: &str,
    event_file: bool,
) -> PathBuf {
    let folder = results.join(&run.id);
    fs::create_dir_all(&folder).unwrap();
    let load = json!({
        "policy": run.policy,
        "seed": run.seed,
        "faults": run.faults,
        "proxy_config": run.settings_config,
        "worker_config": run.worker_config,
        "rate_per_s": 2050,
        "warmup": "30s",
        "duration": "70s",
        "vus": 50,
        "min_success": run.min_success,
        "mix": "light",
        "target": "http://proxy:8080",
        "weak": "none",
    });
    let hash_src = format!("{}:{}", run.settings_config, run.worker_config);
    let mut sum = Sha256::digest(hash_src.as_bytes());
    let config_hash: String = sum.iter().map(|b| format!("{b:02x}")).collect();
    let _ = &mut sum;
    fs::write(
        folder.join("checks.json"),
        serde_json::to_vec(&json!({"run_valid": valid})).unwrap(),
    )
    .unwrap();
    fs::write(
        folder.join("summary.json"),
        serde_json::to_vec(&json!({"metrics": {}})).unwrap(),
    )
    .unwrap();
    fs::write(
        folder.join("env.json"),
        serde_json::to_vec(
            &json!({"load": load, "git_commit": commit, "config_hash": config_hash}),
        )
        .unwrap(),
    )
    .unwrap();

    if event_file {
        let mut events = extra.to_vec();
        for fault in run.faults.split(',').filter(|s| !s.is_empty()) {
            let parts: Vec<&str> = fault.split(':').collect();
            let on = parts[1];
            let off = parts[2];
            let mut failed = if BURSTS[1..].contains(&run.scenario.as_str()) {
                run.scenario.chars().last().unwrap().to_digit(10).unwrap() as i64
            } else {
                1
            };
            if underexposed {
                failed = 0;
            }
            let on_s: f64 = if on == "start" {
                0.0
            } else {
                on.parse().unwrap()
            };
            let off_s: f64 = if off == "end" {
                70.0
            } else {
                off.parse().unwrap()
            };
            let fmt_ts = |secs: f64| {
                let total_ms = (secs * 1000.0).round() as i64;
                let s = total_ms / 1000;
                let ms = total_ms % 1000;
                let m = s / 60;
                let rem_s = s % 60;
                format!("2026-01-01T00:{m:02}:{rem_s:02}.{ms:03}000+00:00")
            };
            events.push(
                json!({"event": "fault_injected", "time": fmt_ts(on_s), "backend": "worker1"}),
            );
            events.push(json!({"event": "fault_cleared", "time": fmt_ts(off_s), "backend": "worker1", "received": failed, "failed": failed}));
        }
        events.sort_by(|a, b| a["time"].as_str().cmp(&b["time"].as_str()));
        let text: String = events.iter().map(|e| format!("{e}\n")).collect();
        fs::write(folder.join("events.jsonl"), text).unwrap();
    }
    folder
}

#[test]
fn exact_matrix_and_decay_config() {
    let runs = plan(STAGE, "pb52").unwrap();
    assert_eq!(runs, plan(STAGE, "pb52").unwrap());
    let ids: HashSet<_> = runs.iter().map(|r| &r.id).collect();
    assert_eq!(ids.len(), 45);
    let (o, u) = fault_parameters(501);
    for run in &runs {
        assert_eq!(run.faults, faults_for(&run.scenario, o, u));
        assert_eq!(run.setting, "f5-c2000");
        assert_eq!(
            run.settings_config,
            if run.policy == "lrt-decay" {
                DECAY_CONFIG
            } else {
                BASE
            }
        );
    }
    let root = find_repo_root();
    let baseline: Value = serde_json::from_slice(&fs::read(root.join(BASE)).unwrap()).unwrap();
    let mut decay: Value =
        serde_json::from_slice(&fs::read(root.join(DECAY_CONFIG)).unwrap()).unwrap();
    assert_eq!(
        decay.as_object_mut().unwrap().remove("lrt_decay").unwrap(),
        json!({"idle_ms": 10000})
    );
    assert_eq!(decay, baseline);
    let _ = (SCENARIOS, POLICIES);
}

#[test]
fn clean_stage_passes_and_writes_both_reports() {
    let dir = TempDir::new().unwrap();
    let results = dir.path().join("results");
    fs::create_dir_all(&results).unwrap();
    for run in plan(STAGE, "pb52").unwrap() {
        write_run(&results, &run, true, false, &[], "pilot-commit", true);
    }
    let root = find_repo_root();
    let res = score_stage(STAGE, &root, results.to_str().unwrap(), "pb52").unwrap();
    assert_eq!(res["overall"], "PASS");
    assert_eq!(res["runs_without_events_count"], 0);
    assert!(results.join("pb52-integrated-score.json").is_file());
    assert!(results.join("pb52-integrated-score.md").is_file());
}

#[test]
fn config_hash_drift_and_rejections() {
    let dir = TempDir::new().unwrap();
    let results = dir.path().join("results");
    fs::create_dir_all(&results).unwrap();
    for run in plan(STAGE, "pb52").unwrap() {
        let extra = if run.policy == "rr" && run.scenario == "pf6" {
            vec![ev("ejected", 10, "worker1")]
        } else {
            vec![]
        };
        let folder = write_run(&results, &run, true, false, &extra, "pilot-commit", true);
        if run.policy == "rr" && run.scenario == "pf6" {
            let mut env: Value =
                serde_json::from_slice(&fs::read(folder.join("env.json")).unwrap()).unwrap();
            env["config_hash"] = json!("drift-hash");
            fs::write(folder.join("env.json"), serde_json::to_vec(&env).unwrap()).unwrap();
        }
    }
    let root = find_repo_root();
    let res = score_stage(STAGE, &root, results.to_str().unwrap(), "pb52").unwrap();
    assert_eq!(res["overall"], NOT_PASSED);
    assert_eq!(res["policies"]["rr"]["verdict"], "fail");
    assert_eq!(res["policies"]["lr"]["verdict"], "pass");
    assert!(!res["config_hash_comparison"]["mismatches"]
        .as_array()
        .unwrap()
        .is_empty());
}

#[test]
fn reader_accepts_unchanged_real_pb50_pf2_archive() {
    let root = find_repo_root();
    let (o, u) = fault_parameters(101);
    let historical = pb50::make_run(
        "screening",
        "pf2",
        "rr",
        "f5-c2000",
        101,
        o,
        u,
        false,
        "r0",
        "x0",
        "pb50",
    );
    let source = root.join("results/pilot").join(&historical.id);
    if !source.is_dir() {
        return;
    }
    let dir = TempDir::new().unwrap();
    let archive = dir.path().join(&historical.id);
    fs::create_dir_all(&archive).unwrap();
    for name in ["env.json", "checks.json", "summary.json", "events.jsonl"] {
        fs::copy(source.join(name), archive.join(name)).unwrap();
    }
    let (ev_opt, rec_opt) = read_attempt(&historical, &archive).unwrap();
    let evidence = ev_opt.unwrap();
    assert!(evidence.valid && evidence.event_file && evidence.exposed == Some(true));
    assert_eq!(
        (evidence.attempts, evidence.successes, evidence.ejections),
        (Some(143499), Some(143479), Some(1))
    );
    let (_, events) = rec_opt.unwrap();
    let instances = fault_instances(&events, "worker1");
    assert_eq!(instances.len(), 1);
    let (start, clear, _) = instances[0];
    assert!(
        parse_rfc3339(start.time_str.as_deref().unwrap()).unwrap()
            < parse_rfc3339(clear.time_str.as_deref().unwrap()).unwrap()
    );
    assert_eq!(
        (clear.get_i64("received"), clear.get_i64("failed")),
        (Some(20), Some(20))
    );
    let _ = attempt(&historical, "r1", "x0");
    let _ = pb52::driver_log(&archive);
}

#[test]
fn adversarial_rejects_target_weak_and_unexpected_folder_and_missing_provenance() {
    let root = find_repo_root();
    let run = &plan(STAGE, "pb52").unwrap()[0];

    // 1. Target != http://proxy:8080 and weak != none must fail on valid runs
    for (field, val) in [("target", "http://worker1:8080"), ("weak", "a")] {
        let dir = TempDir::new().unwrap();
        let results = dir.path().join("results");
        fs::create_dir_all(&results).unwrap();
        let folder = write_run(&results, run, true, false, &[], "commit1", true);
        let env_path = folder.join("env.json");
        let mut env: Value = serde_json::from_slice(&fs::read(&env_path).unwrap()).unwrap();
        env["load"][field] = json!(val);
        fs::write(&env_path, serde_json::to_vec(&env).unwrap()).unwrap();
        let err = read_attempt(run, &folder).unwrap_err();
        assert!(err.contains(field), "{err}");
    }

    // 2. Empty git_commit or config_hash must fail
    for field in ["git_commit", "config_hash"] {
        let dir = TempDir::new().unwrap();
        let results = dir.path().join("results");
        fs::create_dir_all(&results).unwrap();
        let folder = write_run(&results, run, true, false, &[], "commit1", true);
        let env_path = folder.join("env.json");
        let mut env: Value = serde_json::from_slice(&fs::read(&env_path).unwrap()).unwrap();
        env[field] = json!("   ");
        fs::write(&env_path, serde_json::to_vec(&env).unwrap()).unwrap();
        assert!(read_attempt(run, &folder).is_err());
    }

    // 3. Unexpected run folder stops score_stage
    let dir = TempDir::new().unwrap();
    let results = dir.path().join("results");
    fs::create_dir_all(results.join("pb52-integrated-bogus")).unwrap();
    let err = score_stage(STAGE, &root, results.to_str().unwrap(), "pb52").unwrap_err();
    assert!(err.contains("unexpected run folders"), "{err}");
}
