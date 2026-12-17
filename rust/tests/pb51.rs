use cloudadapt::pb50::{self, fault_parameters};
use cloudadapt::pb51::{self, faults_for, plan, score_stage, POLICIES, SCENARIOS};
use cloudadapt::pyrand::PyRandom;
use cloudadapt::root::find_repo_root;
use serde_json::{json, Value};
use std::collections::HashSet;
use std::fs;
use std::path::Path;
use tempfile::TempDir;

const GIT_COMMIT: &str = "0123456789abcdef0123456789abcdef01234567";

fn write_runs(
    results: &Path,
    stage: &str,
    bad_share: Option<(i64, &str)>,
    p95_map: &[(i64, (f64, f64))],
    retry: bool,
    shared_hash: bool,
) {
    for run in plan(stage, "pb51").unwrap() {
        let mut run_id = run.id.clone();
        let decay = run.policy == "lrt-decay";
        if retry && run.scenario == "pf4" && decay {
            let invalid = results.join(&run_id);
            fs::create_dir_all(&invalid).unwrap();
            fs::write(invalid.join("checks.json"), r#"{"run_valid":false}"#).unwrap();
            run_id = run_id.replace("-r0-x0", "-r1-x0");
        }
        let folder = results.join(&run_id);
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
            "min_success": 10000,
            "mix": "light",
        });
        let config_hash = if shared_hash {
            format!("shared-{}-hash", run.scenario)
        } else {
            format!("{}-{}-hash", run.policy, run.scenario)
        };
        fs::write(
            folder.join("env.json"),
            serde_json::to_vec(
                &json!({"load": load, "git_commit": GIT_COMMIT, "config_hash": config_hash}),
            )
            .unwrap(),
        )
        .unwrap();
        fs::write(
            folder.join("checks.json"),
            serde_json::to_vec(&json!({"run_valid": true, "dropped_share": 0.003})).unwrap(),
        )
        .unwrap();
        let pair = p95_map
            .iter()
            .find(|(s, _)| *s == run.seed)
            .map(|(_, p)| *p)
            .unwrap_or((2.0, 2.1));
        let p95_val = if decay { pair.1 } else { pair.0 };
        let mut measured = json!({"p(95)": p95_val});
        if decay {
            measured["p(99)"] = json!(3.4);
            measured["avg"] = json!(1.8);
        }
        fs::write(
            folder.join("summary.json"),
            serde_json::to_vec(&json!({"metrics": {"http_req_duration": {"p(95)": 999}, "measured_success_duration": measured}})).unwrap(),
        )
        .unwrap();
        if run.scenario == "pf6" {
            fs::write(folder.join("events.jsonl"), "").unwrap();
            continue;
        }
        let start = "2026-01-01T00:00:25.000000001Z";
        let end = "2026-01-01T00:00:55.000000001Z";
        let injection = "2026-01-01T00:00:05.000000001Z";
        let evs = format!(
            "{}\n{}\n",
            json!({"event": "fault_injected", "backend": "worker1", "time": injection}),
            json!({"event": "fault_cleared", "backend": "worker1", "time": start, "received": 1729}),
        );
        fs::write(folder.join("events.jsonl"), evs).unwrap();
        if bad_share == Some((run.seed, "missing")) && decay {
            continue;
        }
        let mut recovered = if decay { 1 } else { 0 };
        if bad_share == Some((run.seed, run.policy.as_str())) {
            recovered = if decay { 0 } else { 2 };
        }
        let mut rows = vec![
            (start, if recovered >= 1 { "worker1" } else { "worker2" }),
            (end, if recovered == 2 { "worker1" } else { "worker2" }),
        ];
        rows.extend(std::iter::repeat_n(("2026-01-01T00:00:40Z", "worker3"), 8));
        rows.push(("2026-01-01T00:00:25Z", "worker1"));
        rows.push(("2026-01-01T00:00:55.000000002Z", "worker1"));
        rows.push((injection, "worker2"));
        rows.push(("2026-01-01T00:00:05Z", "worker1"));

        let mut log = String::new();
        for (ts, backend) in rows {
            let entry = json!({
                "msg": "assignment",
                "assigned_at": ts,
                "backend": backend,
                "time": "2026-01-01T00:00:56Z",
                "class": "light",
                "policy": run.policy,
            });
            log.push_str(&format!("proxy-1 | 2026-01-01T00:00:56Z {entry}\n"));
        }
        fs::write(folder.join("services.log"), log).unwrap();
    }
}

#[test]
fn plan_counts_seeds_and_budget() {
    let pilot = plan("pilot", "pb51").unwrap();
    let evaluation = plan("evaluation", "pb51").unwrap();
    assert_eq!(pilot.len(), 20);
    assert_eq!(evaluation.len(), 20);
    let pilot_ids: HashSet<_> = pilot.iter().map(|r| &r.id).collect();
    let eval_ids: HashSet<_> = evaluation.iter().map(|r| &r.id).collect();
    assert!(pilot_ids.is_disjoint(&eval_ids));
    for (stage, runs, first_seed) in [
        ("pilot", &pilot, 301i64),
        ("evaluation", &evaluation, 401i64),
    ] {
        for seed in first_seed..first_seed + 5 {
            for scenario in SCENARIOS {
                let pair: Vec<_> = runs
                    .iter()
                    .filter(|r| r.seed == seed && r.scenario == *scenario)
                    .collect();
                let mut expected = vec!["lrt-decay", "lrt"];
                PyRandom::from_str(&format!("{seed}:{scenario}")).shuffle(&mut expected);
                let got: Vec<&str> = pair.iter().map(|r| r.policy.as_str()).collect();
                assert_eq!(got, expected);
                for r in pair {
                    assert_eq!((r.o, r.u), fault_parameters(seed as u64));
                    let setting = if r.policy == "lrt-decay" {
                        "decay"
                    } else {
                        "off"
                    };
                    assert_eq!(
                        r.id,
                        format!(
                            "pb51-{stage}-{scenario}-{}-{setting}-s{seed}-r0-x0",
                            r.policy
                        )
                    );
                }
            }
        }
    }
    let _ = POLICIES;
}

#[test]
fn fault_strings_and_configs() {
    assert_eq!(faults_for("pf4", 0.123, 4.5), "worker1:5.123:29.5");
    assert_eq!(faults_for("pf4", 0.0, 10.0), "worker1:5:35");
    assert_eq!(faults_for("pf6", 1.0, 2.0), "");

    let root = find_repo_root();
    let mut proxy: Value =
        serde_json::from_slice(&fs::read(root.join("config/pb51/proxy-decay.json")).unwrap())
            .unwrap();
    let base: Value =
        serde_json::from_slice(&fs::read(root.join("config/proxy.compose.json")).unwrap()).unwrap();
    assert_eq!(
        proxy.as_object_mut().unwrap().remove("lrt_decay").unwrap(),
        json!({"idle_ms": 10000})
    );
    assert_eq!(proxy, base);
}

#[test]
fn score_stage_runs_on_synthetic_fixtures() {
    let dir = TempDir::new().unwrap();
    let res = dir.path().join("results");
    fs::create_dir_all(&res).unwrap();
    write_runs(&res, "evaluation", None, &[], true, false);
    score_stage("evaluation", dir.path(), "results", "pb51").unwrap();
    let _ = (pb50::valid_folder, pb51::pf4_assignments);
}

#[test]
fn adversarial_pf4_boundary_and_nan_and_provenance() {
    // 1. Inclusive PF4 boundary [clearance, clearance + 30s] and strict [injection, clearance)
    let dir = TempDir::new().unwrap();
    let res = dir.path().join("results");
    fs::create_dir_all(&res).unwrap();
    write_runs(&res, "evaluation", None, &[], false, false);
    let decay_pf4 = plan("evaluation", "pb51")
        .unwrap()
        .into_iter()
        .find(|r| r.scenario == "pf4" && r.policy == "lrt-decay")
        .unwrap();
    let loaded = pb50::load_run(&res.join(&decay_pf4.id)).unwrap();
    let (recovered, total, fault) =
        pb51::pf4_assignments(&res.join(&decay_pf4.id), &loaded.events).unwrap();
    assert_eq!((recovered, total, fault.as_str()), (1, 10, "1/2"));

    let exe = env!("CARGO_BIN_EXE_pb51");
    let out = std::process::Command::new(exe)
        .args([
            "score",
            "evaluation",
            "--results",
            "results",
            "--prefix",
            "pb51",
        ])
        .env("CLOUDADAPT_ROOT", dir.path())
        .output()
        .unwrap();
    assert!(out.status.success());
    let stdout = String::from_utf8_lossy(&out.stdout);
    assert!(stdout.contains("CRITERIA 2 AND 3 HOLD"), "{stdout}");

    // 2. Reject NaN / Inf / negative / string in measured_duration_from_raw
    for bad in [
        r#"{"metrics":{"measured_success_duration":{"p(95)":NaN}}}"#,
        r#"{"metrics":{"measured_success_duration":{"p(95)":-0.5}}}"#,
        r#"{"metrics":{"measured_success_duration":{"p(95)":"2.0"}}}"#,
    ] {
        assert!(pb51::measured_duration_from_raw(bad.as_bytes(), "p(95)", "P95").is_err());
    }

    // 3. Mixed git_commit fails evaluation with DO NOT INCLUDE
    let first_env = res.join(&decay_pf4.id).join("env.json");
    let mut env: Value = serde_json::from_slice(&fs::read(&first_env).unwrap()).unwrap();
    env["git_commit"] = json!("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef");
    fs::write(&first_env, serde_json::to_vec(&env).unwrap()).unwrap();
    let out2 = std::process::Command::new(exe)
        .args([
            "score",
            "evaluation",
            "--results",
            "results",
            "--prefix",
            "pb51",
        ])
        .env("CLOUDADAPT_ROOT", dir.path())
        .output()
        .unwrap();
    assert!(out2.status.success());
    let stdout2 = String::from_utf8_lossy(&out2.stdout);
    assert!(stdout2.contains("DO NOT INCLUDE"), "{stdout2}");
    let _ = score_stage;
}
