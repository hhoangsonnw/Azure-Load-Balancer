use cloudadapt::pb50::{
    self, choose, cooldown, excluded_ready_fraction, exposed, exposure_repeat_targets,
    fault_parameters, faults_for, load_run, lrt_pf1_exposure_summary, lrt_pf2_exposure_summary,
    make_run, merge_rejections, metrics_for, pareto, plan, provenance_warning, rejected_settings,
    report_run, run_id, run_stage_with, score_candidate_ids, score_provenance, score_stage,
    score_values, setting_config, threshold, unrejected_insufficient, valid_folder,
    validate_run_env, LoadedEvent, PlannedRun, ScoreRecord, SettingScoreRow, BURSTS, POLICIES,
};
use cloudadapt::root::find_repo_root;
use indexmap::IndexMap;
use rust_decimal::Decimal;
use serde_json::{json, Value};
use std::collections::HashSet;
use std::fs;
use std::sync::Arc;
use tempfile::TempDir;

fn ev(kind: &str, when: u32, backend: &str, extra: Value) -> LoadedEvent {
    let mut obj = extra.as_object().cloned().unwrap_or_default();
    obj.insert("event".to_string(), json!(kind));
    obj.insert(
        "time".to_string(),
        json!(format!("2026-01-01T00:00:{when:02}Z")),
    );
    obj.insert("backend".to_string(), json!(backend));
    LoadedEvent::from_value(Value::Object(obj)).unwrap()
}

fn record(
    setting: &str,
    scenario: &str,
    policy: &str,
    seed: i64,
    events: Vec<LoadedEvent>,
    p95: Option<Decimal>,
    aa: bool,
) -> ScoreRecord {
    let run = PlannedRun {
        id: format!("test-{scenario}-{policy}-{setting}-{seed}"),
        stage: "selection".to_string(),
        scenario: scenario.to_string(),
        policy: policy.to_string(),
        setting: setting.to_string(),
        seed,
        o: 1.0,
        u: 2.0,
        aa,
        retry: "r0".to_string(),
        exposure: "x0".to_string(),
        faults: String::new(),
        min_success: 0,
        worker_config: String::new(),
        settings_config: String::new(),
    };
    ScoreRecord {
        run,
        events: Arc::new(events),
        attempts: Some(100),
        successes: Some(99),
        f_val: Some(0.01),
        p95,
        data: None,
    }
}

#[test]
fn proxy_configs_and_burst_worker_configs_match() {
    let root = find_repo_root();
    let base: Value =
        serde_json::from_slice(&fs::read(root.join("config/proxy.compose.json")).unwrap()).unwrap();
    for f in [2, 3, 5] {
        for c in [2000, 5000, 10000] {
            let mut cfg: Value = serde_json::from_slice(
                &fs::read(root.join(format!("config/pb50/proxy-f{f}-c{c}.json"))).unwrap(),
            )
            .unwrap();
            let passive = cfg
                .as_object_mut()
                .unwrap()
                .remove("passive_health")
                .unwrap();
            assert_eq!(cfg, base);
            assert_eq!(
                passive,
                json!({"consecutive_failures": f, "cooldown_ms": c, "max_ejected": 1})
            );
        }
    }
    let worker_base: Value =
        serde_json::from_slice(&fs::read(root.join("config/worker.fault-sample.json")).unwrap())
            .unwrap();
    for n in [1, 2, 3, 5] {
        let mut cfg: Value = serde_json::from_slice(
            &fs::read(root.join(format!("config/pb50/worker-burst{n}.json"))).unwrap(),
        )
        .unwrap();
        let fault = cfg
            .as_object_mut()
            .unwrap()
            .remove("workload_fault")
            .unwrap();
        let mut wb = worker_base.clone();
        wb.as_object_mut().unwrap().remove("workload_fault");
        assert_eq!(cfg, wb);
        assert_eq!(fault, json!({"profile": "error", "error_count": n}));
    }
}

#[test]
fn plan_counts_and_seed_draws() {
    let screening = plan("screening", None, "pb50").unwrap();
    assert_eq!(screening.len(), 170);
    let adv: Vec<String> = pb50::all_settings()[1..5].to_vec();
    let selection = plan("selection", Some(&adv), "pb50").unwrap();
    assert_eq!(selection.len(), 515);

    for s in 201..=205 {
        let pf6: Vec<&PlannedRun> = selection
            .iter()
            .filter(|r| r.scenario == "pf6" && r.seed == s)
            .collect();
        assert_eq!(pf6.iter().filter(|r| r.aa).count(), POLICIES.len());
    }
    assert_eq!(screening[0].o, fault_parameters(101).0);
    assert_eq!(screening[0].u, fault_parameters(101).1);
}

#[test]
fn fault_strings_and_settings() {
    let (o, u) = (0.123, 4.5);
    assert_eq!(faults_for("pf1", o, u), "worker1:start:end");
    assert_eq!(faults_for("pf2", o, u), "worker1:5.123:39.623");
    assert_eq!(faults_for("pf3a", o, u).matches("worker1:").count(), 10);
    assert_eq!(
        faults_for("pf3b3", o, u),
        "worker1:5.123:6.123,worker1:30.123:31.123"
    );
    assert_eq!(faults_for("pf5", o, u).matches("worker").count(), 3);
    assert_eq!(faults_for("pf6", o, u), "");
    assert_eq!(setting_config("off"), "config/proxy.compose.json");
    assert_eq!(threshold("off"), 0);
    assert_eq!(cooldown("f3-c5000"), 5000);
}

#[test]
fn exposure_and_repeat_selection() {
    let run = PlannedRun {
        id: "r".to_string(),
        stage: "screening".to_string(),
        scenario: "pf3b3".to_string(),
        policy: "rr".to_string(),
        setting: "f3-c2000".to_string(),
        seed: 101,
        o: 1.0,
        u: 1.0,
        aa: false,
        retry: "r0".to_string(),
        exposure: "x0".to_string(),
        faults: String::new(),
        min_success: 10000,
        worker_config: String::new(),
        settings_config: String::new(),
    };
    let burst = vec![
        ev("fault_injected", 5, "worker1", json!({})),
        ev(
            "fault_cleared",
            6,
            "worker1",
            json!({"received": 4, "failed": 3}),
        ),
        ev("fault_injected", 30, "worker1", json!({})),
        ev(
            "fault_cleared",
            31,
            "worker1",
            json!({"received": 3, "failed": 3}),
        ),
    ];
    assert!(exposed(&run, &burst).unwrap());
    let mut bad_burst = burst[..3].to_vec();
    bad_burst.push(ev(
        "fault_cleared",
        31,
        "worker1",
        json!({"received": 1, "failed": 1}),
    ));
    assert!(!exposed(&run, &bad_burst).unwrap());

    let mut off_rec = record("off", "pf3b3", "rr", 201, burst, None, false);
    off_rec.run.id = "off-run".to_string();
    let bad_rec = record("f3-c2000", "pf3b3", "rr", 201, bad_burst, None, false);
    let block = vec![bad_rec, off_rec];
    let repeats = exposure_repeat_targets(&block, &HashSet::new()).unwrap();
    assert_eq!(repeats.len(), 1);
    let rej: HashSet<String> = ["f3-c2000".to_string()].into_iter().collect();
    assert!(exposure_repeat_targets(&block, &rej).unwrap().is_empty());
}

#[test]
fn lrt_pf2_and_pf1_and_pf5_insufficient() {
    let lrt_pf2 = record(
        "f2-c2000",
        "pf2",
        "lrt",
        201,
        vec![ev(
            "fault_cleared",
            6,
            "worker1",
            json!({"received": 0, "failed": 0}),
        )],
        None,
        false,
    );
    assert!(
        exposure_repeat_targets(std::slice::from_ref(&lrt_pf2), &HashSet::new())
            .unwrap()
            .is_empty()
    );
    assert!(unrejected_insufficient(&[lrt_pf2], &HashSet::new())
        .unwrap()
        .is_empty());

    let rr_pf2 = record(
        "f2-c2000",
        "pf2",
        "rr",
        201,
        vec![ev(
            "fault_cleared",
            6,
            "worker1",
            json!({"received": 0, "failed": 0}),
        )],
        None,
        false,
    );
    assert_eq!(
        exposure_repeat_targets(std::slice::from_ref(&rr_pf2), &HashSet::new())
            .unwrap()
            .len(),
        1
    );
    assert_eq!(
        unrejected_insufficient(&[rr_pf2], &HashSet::new()).unwrap(),
        vec!["test-pf2-rr-f2-c2000-201".to_string()]
    );
}

#[test]
fn f_r_and_x1_through_x5_and_pareto() {
    let mut records = Vec::new();
    for scenario in ["pf1", "pf2"] {
        for &policy in POLICIES {
            let mut events = vec![
                ev("readiness_changed", 0, "worker1", json!({"ready": true})),
                ev(
                    "fault_cleared",
                    5,
                    "worker1",
                    json!({"received": 1, "failed": 1}),
                ),
            ];
            if scenario == "pf2" {
                events.push(ev("ejected", 6, "worker1", json!({})));
                events.push(ev("closed", 11, "worker1", json!({})));
            }
            records.push(record(
                "f2-c2000", scenario, policy, 201, events, None, false,
            ));
        }
    }
    for scenario in BURSTS {
        for policy in ["rr", "lr"] {
            let events = vec![
                ev("readiness_changed", 0, "worker1", json!({"ready": true})),
                ev(
                    "fault_cleared",
                    5,
                    "worker1",
                    json!({"received": 1, "failed": 1}),
                ),
                ev("ejected", 6, "worker1", json!({})),
                ev("closed", 11, "worker1", json!({})),
                ev(
                    "fault_cleared",
                    31,
                    "worker1",
                    json!({"received": 1, "failed": 1}),
                ),
                ev("ejected", 32, "worker1", json!({})),
                ev("closed", 37, "worker1", json!({})),
            ];
            records.push(record(
                "f2-c2000", scenario, policy, 201, events, None, false,
            ));
        }
    }
    let (rows, _, _) = score_values(&records, "screening").unwrap();
    assert!((rows["f2-c2000"].f.unwrap() - 0.01).abs() < 1e-12);
    assert!((rows["f2-c2000"].r.unwrap() - 0.25).abs() < 1e-12);

    // X1..X4
    let cases = vec![
        record(
            "f2-c2000",
            "pf6",
            "rr",
            201,
            vec![ev("ejected", 2, "worker1", json!({}))],
            None,
            false,
        ),
        record(
            "f2-c2000",
            "pf3a",
            "rr",
            201,
            vec![
                ev("fault_injected", 1, "worker1", json!({})),
                ev("ejected", 2, "worker1", json!({})),
                ev(
                    "fault_cleared",
                    3,
                    "worker1",
                    json!({"failed": 1, "received": 1}),
                ),
            ],
            None,
            false,
        ),
        record(
            "f2-c2000",
            "pf6",
            "rr",
            201,
            vec![
                ev("ejected", 1, "worker1", json!({})),
                ev("ejected", 2, "worker2", json!({})),
            ],
            None,
            false,
        ),
        record(
            "f2-c2000",
            "pf2",
            "rr",
            201,
            vec![
                ev("fault_cleared", 1, "worker1", json!({})),
                ev("ejected", 2, "worker1", json!({})),
            ],
            None,
            false,
        ),
    ];
    let (rej, _) = rejected_settings(&cases, "screening").unwrap();
    let rules: HashSet<&str> = rej["f2-c2000"].iter().map(|r| r.rule.as_str()).collect();
    assert_eq!(rules, ["X-1", "X-2", "X-3", "X-4"].into_iter().collect());

    // X-5 and A/A
    let mut x5_recs = Vec::new();
    for seed in 201..=205 {
        for &policy in POLICIES {
            x5_recs.push(record(
                "off",
                "pf6",
                policy,
                seed,
                vec![],
                Some(Decimal::from(10)),
                false,
            ));
            x5_recs.push(record(
                "f2-c2000",
                "pf6",
                policy,
                seed,
                vec![],
                Some(Decimal::from(11)),
                false,
            ));
            x5_recs.push(record(
                "off",
                "pf6",
                policy,
                seed,
                vec![],
                Some(Decimal::new(102, 1)),
                true,
            ));
            x5_recs.push(record(
                "f2-c2000",
                "pf6",
                policy,
                seed,
                vec![],
                Some(Decimal::new(103, 1)),
                true,
            ));
        }
    }
    let (rej5, reason) = rejected_settings(&x5_recs, "selection").unwrap();
    assert!(rej5["f2-c2000"].iter().any(|r| r.rule == "X-5"));
    assert!(reason.is_none());
    x5_recs.last_mut().unwrap().p95 = Some(Decimal::from(11));
    let (_, reason2) = rejected_settings(&x5_recs, "selection").unwrap();
    assert!(reason2.unwrap().contains("A/A"));

    // Pareto + tie + inconsistency
    let mut tied = IndexMap::new();
    tied.insert(
        "f2-c2000".to_string(),
        SettingScoreRow {
            f: Some(0.0),
            r: Some(0.0),
            j: Some(1.0),
            j_min: Some(1.0),
            j_max: Some(1.0),
            j_by_repetition: vec![1.0, 1.0, 1.0],
            rejections: vec![],
        },
    );
    tied.insert(
        "f3-c2000".to_string(),
        SettingScoreRow {
            f: Some(0.0),
            r: Some(0.0),
            j: Some(1.1),
            j_min: Some(1.1),
            j_max: Some(1.1),
            j_by_repetition: vec![1.1, 1.1, 1.1],
            rejections: vec![],
        },
    );
    assert_eq!(
        choose("selection", &tied, &IndexMap::new(), None)
            .choice
            .as_deref(),
        Some("f3-c2000")
    );
    assert_eq!(
        pareto(&tied, &IndexMap::new()),
        vec!["f2-c2000", "f3-c2000"]
    );
}

#[test]
fn events_jsonl_reader_and_env_validation() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("env.json"), "{}").unwrap();
    fs::write(dir.path().join("checks.json"), "{}").unwrap();
    fs::write(dir.path().join("summary.json"), "{}").unwrap();
    let e1 = r#"{"event":"ejected","time":"2026-01-01T00:00:01Z","backend":"worker1"}"#;
    let e2 = r#"{"event":"ejection_blocked","time":"2026-01-01T00:00:02Z","backend":"worker1"}"#;
    fs::write(dir.path().join("events.jsonl"), format!("{e1}\n{e2}\n")).unwrap();
    let loaded = load_run(dir.path()).unwrap();
    assert_eq!(loaded.events.len(), 1);
    assert_eq!(loaded.events[0].event, "ejected");
    assert_eq!(loaded.ejection_blocked_count, 1);

    let planned = make_run(
        "screening",
        "pf1",
        "rr",
        "off",
        101,
        1.0,
        2.0,
        false,
        "r0",
        "x0",
        "pb50",
    );
    let mut env = json!({
        "load": {
            "policy": "rr",
            "seed": 101,
            "faults": planned.faults,
            "proxy_config": planned.settings_config,
            "worker_config": planned.worker_config,
            "rate_per_s": 2050,
            "warmup": "30s",
            "duration": "70s",
            "vus": 50,
            "min_success": planned.min_success,
            "mix": "light",
        }
    });
    assert!(validate_run_env(&planned, &env).is_ok());
    env["load"]["rate_per_s"] = json!(2049);
    assert!(validate_run_env(&planned, &env).is_err());
}

#[test]
fn retry_and_score_candidate_ids() {
    let run = make_run(
        "selection",
        "pf2",
        "rr",
        "f2-c2000",
        201,
        1.0,
        2.0,
        false,
        "r0",
        "x0",
        "pb50",
    );
    let cands = score_candidate_ids(&run, "pb50", true);
    assert_eq!(
        cands,
        vec![
            run_id(
                "selection",
                "pf2",
                "rr",
                "f2-c2000",
                201,
                false,
                "r1",
                "x1",
                "pb50"
            ),
            run_id(
                "selection",
                "pf2",
                "rr",
                "f2-c2000",
                201,
                false,
                "r0",
                "x1",
                "pb50"
            ),
        ]
    );
    let _ = (
        valid_folder,
        merge_rejections,
        metrics_for,
        excluded_ready_fraction,
        report_run,
        score_stage,
        run_stage_with::<fn(&PlannedRun, &std::path::Path, &str) -> Result<i32, String>>,
        lrt_pf1_exposure_summary,
        lrt_pf2_exposure_summary,
        score_provenance,
        provenance_warning,
    );
}
