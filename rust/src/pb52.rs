use clap::Parser;
use indexmap::IndexMap;
use rayon::prelude::*;
use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fmt::Write as _;
use std::fs::{self, OpenOptions};
use std::io::{BufWriter, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;

use crate::pb50::{
    self, check_prefix_re, execute_with_env, exposed, fault_parameters, load_run, make_run,
    metrics_for, provenance_warning, rejected_settings, validate_run_env, LoadedEvent, PlannedRun,
    RejectionFinding, ScoreRecord,
};
use crate::pilot::host_ready;
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;
use crate::shlex_util;

pub const STAGE: &str = "integrated";
pub const SEED: i64 = 501;
pub const SETTING: &str = "f5-c2000";
pub const POLICIES: &[&str] = &["rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"];
pub const BURSTS: &[&str] = &["pf3a", "pf3b2", "pf3b3", "pf3b5"];
pub const SCENARIOS: &[&str] = &["pf1", "pf2", "pf3a", "pf3b2", "pf3b3", "pf3b5", "pf6"];
pub const DECAY_CONFIG: &str = "config/pb52/proxy-decay-f5-c2000.json";
pub const NOT_PASSED: &str = "NOT PASSED: results reported, nothing frozen, the owner decides";

pub fn plan(stage: &str, prefix: &str) -> Result<Vec<PlannedRun>, String> {
    if stage != STAGE {
        return Err(format!("stage must be {STAGE}"));
    }
    let (o, u) = fault_parameters(SEED as u64);
    let mut runs = Vec::new();
    for &scenario in SCENARIOS {
        let mut policies: Vec<&str> = POLICIES
            .iter()
            .copied()
            .filter(|&p| p != "lrt" || !BURSTS.contains(&scenario))
            .collect();
        PyRandom::from_str(&format!("{SEED}:{scenario}")).shuffle(&mut policies);
        for policy in policies {
            let mut run = make_run(
                stage, scenario, policy, SETTING, SEED, o, u, false, "r0", "x0", prefix,
            );
            if policy == "lrt-decay" {
                run.settings_config = DECAY_CONFIG.to_string();
            }
            runs.push(run);
        }
    }
    Ok(runs)
}

pub fn attempt(run: &PlannedRun, retry: &str, exposure: &str) -> PlannedRun {
    let base = run.id.rsplitn(3, '-').nth(2).unwrap();
    // Wait: rsplitn(3, '-') on "a-b-r0-x0" yields ["x0", "r0", "a-b"] -> nth(2) is "a-b"
    let mut out = run.clone();
    out.id = format!("{base}-{retry}-{exposure}");
    out.retry = retry.to_string();
    out.exposure = exposure.to_string();
    out
}

pub fn driver_log(folder: &Path) -> PathBuf {
    let name = folder.file_name().unwrap().to_string_lossy();
    folder.with_file_name(format!("{name}.driver.log"))
}

#[derive(Clone, Debug)]
pub struct AttemptEvidence {
    pub run_id: String,
    pub folder: bool,
    pub valid: bool,
    pub event_file: bool,
    pub exposed: Option<bool>,
    pub ejections: Option<usize>,
    pub git_commit: Option<String>,
    pub config_hash: Option<String>,
    pub rejections: Vec<RejectionFinding>,
    pub attempts: Option<i64>,
    pub successes: Option<i64>,
}

impl AttemptEvidence {
    pub fn to_json(&self) -> Value {
        let mut m = Map::new();
        m.insert("run_id".to_string(), json!(self.run_id));
        m.insert("folder".to_string(), json!(self.folder));
        m.insert("valid".to_string(), json!(self.valid));
        m.insert("event_file".to_string(), json!(self.event_file));
        m.insert("exposed".to_string(), json!(self.exposed));
        m.insert("ejections".to_string(), json!(self.ejections));
        m.insert("git_commit".to_string(), json!(self.git_commit));
        m.insert("config_hash".to_string(), json!(self.config_hash));
        m.insert(
            "rejections".to_string(),
            Value::Array(self.rejections.iter().map(|r| r.to_json()).collect()),
        );
        if let Some(a) = self.attempts {
            m.insert("attempts".to_string(), json!(a));
        }
        if let Some(s) = self.successes {
            m.insert("successes".to_string(), json!(s));
        }
        Value::Object(m)
    }
}

pub type AttemptRecord = (PlannedRun, Arc<Vec<LoadedEvent>>);

pub fn read_attempt(
    run: &PlannedRun,
    folder: &Path,
) -> Result<(Option<AttemptEvidence>, Option<AttemptRecord>), String> {
    if !folder.exists() && !driver_log(folder).exists() {
        return Ok((None, None));
    }
    let recorded = folder.is_dir();
    if folder.exists() && !recorded {
        return Err(format!("expected a run directory at {}", folder.display()));
    }
    let checks_file = folder.join("checks.json");
    let checks: Value = if checks_file.is_file() {
        let b = fs::read(&checks_file).map_err(|e| e.to_string())?;
        serde_json::from_slice(&b).map_err(|e| e.to_string())?
    } else {
        json!({})
    };
    if !checks.is_object() {
        return Err(format!("{} checks.json must be an object", run.id));
    }
    let valid = checks.get("run_valid").and_then(|v| v.as_bool()) == Some(true);
    let event_file = folder.join("events.jsonl").is_file();
    let env_file = folder.join("env.json");
    let env: Value = if env_file.is_file() {
        match fs::read(&env_file)
            .map_err(|e| e.to_string())
            .and_then(|b| serde_json::from_slice::<Value>(&b).map_err(|e| e.to_string()))
        {
            Ok(v) if v.is_object() => v,
            Ok(_) => {
                if valid {
                    return Err(format!(
                        "{} has invalid env.json: env.json must be an object",
                        run.id
                    ));
                }
                json!({})
            }
            Err(e) => {
                if valid {
                    return Err(format!("{} has invalid env.json: {e}", run.id));
                }
                json!({})
            }
        }
    } else {
        json!({})
    };

    if valid {
        validate_run_env(run, &env)?;
        let load = env.get("load").and_then(|v| v.as_object());
        let mut mismatches = Vec::new();
        for (key, expected) in [("target", "http://proxy:8080"), ("weak", "none")] {
            let got = load.and_then(|m| m.get(key));
            if got.and_then(|v| v.as_str()) != Some(expected) {
                mismatches.push(format!(
                    "{key}={} (planned {expected:?})",
                    pb50::fmt_val_repr(got)
                ));
            }
        }
        if !mismatches.is_empty() {
            return Err(format!(
                "run {} env.json load mismatch: {}",
                run.id,
                mismatches.join("; ")
            ));
        }
        for key in ["git_commit", "config_hash"] {
            match env.get(key) {
                None | Some(Value::Null) => {
                    return Err(format!("{} env.json missing {key}", run.id));
                }
                Some(Value::String(s)) if !s.trim().is_empty() => {}
                _ => {
                    return Err(format!("{} env.json has invalid {key}", run.id));
                }
            }
        }
    }

    let mut evidence = AttemptEvidence {
        run_id: run.id.clone(),
        folder: recorded,
        valid,
        event_file,
        exposed: None,
        ejections: None,
        git_commit: env
            .get("git_commit")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string()),
        config_hash: env
            .get("config_hash")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string()),
        rejections: Vec::new(),
        attempts: None,
        successes: None,
    };

    if !event_file
        || !env_file.is_file()
        || !checks_file.is_file()
        || !folder.join("summary.json").is_file()
    {
        return Ok((Some(evidence), None));
    }

    let data = match load_run(folder) {
        Ok(d) => d,
        Err(e) => {
            if valid {
                return Err(format!("{} has invalid run data: {e}", run.id));
            }
            return Ok((Some(evidence), None));
        }
    };
    evidence.ejections = Some(data.events.iter().filter(|e| e.event == "ejected").count());
    if !valid {
        return Ok((Some(evidence), None));
    }
    let exp = match exposed(run, &data.events) {
        Ok(v) => v,
        Err(e) => {
            return Err(format!("{} has invalid run data: {e}", run.id));
        }
    };
    evidence.exposed = Some(exp);
    let (attempts, successes, _, _) = metrics_for(&data, None);
    evidence.attempts = attempts;
    evidence.successes = successes;
    Ok((
        Some(evidence),
        Some((run.clone(), Arc::clone(&data.events))),
    ))
}

pub fn run_stage(stage: &str, root: &Path, results: &str, prefix: &str) -> Result<(), String> {
    let runs = plan(stage, prefix)?;
    let pilot =
        std::env::var("PILOT_COMMAND").unwrap_or_else(|_| "experiments/pilot.sh".to_string());
    let pilot_parts = shlex_util::split(&pilot)?;
    let res_dir = root.join(results);

    for (index, run) in runs.iter().enumerate() {
        let idx = index + 1;
        for exposure in ["x0", "x1"] {
            let mut valid_record: Option<AttemptEvidence> = None;
            let mut last_cmd = attempt(run, "r0", exposure);
            for retry in ["r0", "r1"] {
                let command = attempt(run, retry, exposure);
                last_cmd = command.clone();
                let folder = res_dir.join(&command.id);
                if !folder.exists() && !driver_log(&folder).exists() {
                    loop {
                        let (ready, reason) = host_ready();
                        if ready {
                            break;
                        }
                        println!("{idx}/{} {}: {reason}", runs.len(), command.id);
                        let _ = std::io::stdout().flush();
                        std::thread::sleep(std::time::Duration::from_secs(5));
                    }
                    let mut args = vec![
                        "env".to_string(),
                        format!("SCENARIO=pb52-{}", command.scenario),
                    ];
                    args.extend(pilot_parts.iter().cloned());
                    let cmd_str = shlex_util::join(args.iter().map(|s| s.as_str()));
                    execute_with_env(&command, root, results, &[], Some(&cmd_str))?;
                }
                let (ev_opt, rec_opt) = read_attempt(&command, &folder)?;
                if rec_opt.is_some() {
                    valid_record = ev_opt;
                    break;
                }
            }
            let Some(evidence) = valid_record else {
                let first = attempt(run, "r0", exposure).id;
                return Err(format!(
                    "invalid runs {first} and {}; ask the owner",
                    last_cmd.id
                ));
            };
            let status = if evidence.exposed == Some(true) {
                "valid and exposed"
            } else {
                "valid, not exposed"
            };
            println!("{idx}/{} {}: {status}", runs.len(), last_cmd.id);
            let _ = std::io::stdout().flush();
            if evidence.exposed == Some(true) {
                break;
            }
        }
    }
    Ok(())
}

pub fn compare_hashes(policies: &IndexMap<String, Value>) -> Value {
    let mut observed: IndexMap<(String, String), BTreeMap<String, BTreeSet<String>>> =
        IndexMap::new();
    for (policy, data) in policies {
        let proxy_cfg = data["proxy_config"].as_str().unwrap().to_string();
        for scenario in data["scenarios"].as_object().unwrap().values() {
            let worker_cfg = scenario["worker_config"].as_str().unwrap().to_string();
            let entry = observed
                .entry((proxy_cfg.clone(), worker_cfg))
                .or_default()
                .entry(policy.clone())
                .or_default();
            for row in scenario["attempts"].as_array().unwrap() {
                if row["valid"].as_bool() == Some(true) {
                    if let Some(h) = row["config_hash"].as_str() {
                        entry.insert(h.to_string());
                    }
                }
            }
        }
    }

    let mut groups: HashMap<String, Map<String, Value>> = HashMap::new();
    let mut mismatches = Vec::new();
    for ((proxy, worker), hashes) in observed {
        let mut hashes_by_policy = Map::new();
        let mut distinct: BTreeSet<String> = BTreeSet::new();
        let mut all_nonempty = true;
        for (policy, values) in hashes {
            if values.is_empty() {
                all_nonempty = false;
            }
            for v in &values {
                distinct.insert(v.clone());
            }
            hashes_by_policy.insert(
                policy,
                Value::Array(values.into_iter().map(Value::String).collect()),
            );
        }
        let status = if distinct.len() > 1 {
            let s = "different recorded hashes for the same config paths";
            mismatches.push(format!(
                "AC-49 configuration drift for {proxy} and {worker} ({s})"
            ));
            s
        } else if all_nonempty {
            "same recorded hash across applicable policies"
        } else {
            "insufficient recorded hashes"
        };
        groups.entry(proxy).or_default().insert(
            worker,
            json!({
                "status": status,
                "config_hashes_by_policy": hashes_by_policy,
            }),
        );
    }

    let rr_proxy = policies["rr"]["proxy_config"].as_str().unwrap();
    let by_worker = groups.remove(rr_proxy).unwrap_or_default();
    let decay_by_worker = groups.remove(DECAY_CONFIG).unwrap_or_default();
    json!({
        "basis": "ConfigHash hashes the proxy and worker JSON. The policy flag is outside the hash.",
        "limit": "The run record provides input paths and a combined digest. \
                  It provides no per-input digest for the exact bytes used at run time.",
        "by_worker_config": by_worker,
        "decay_by_worker_config": decay_by_worker,
        "mismatches": mismatches,
    })
}

pub fn score_stage(stage: &str, root: &Path, results: &str, prefix: &str) -> Result<Value, String> {
    let directory = root.join(results);
    let scorepath = directory.join(format!("{prefix}-{stage}-score.json"));
    let mdpath = scorepath.with_extension("md");
    if scorepath.exists() || mdpath.exists() {
        return Err(format!(
            "refusing to overwrite score files for {prefix}-{stage}"
        ));
    }

    let runs = plan(stage, prefix)?;
    let candidates: HashMap<String, Vec<PlannedRun>> = runs
        .iter()
        .map(|run| {
            let c = ["x0", "x1"]
                .into_iter()
                .flat_map(|exposure| {
                    ["r0", "r1"]
                        .into_iter()
                        .map(move |retry| attempt(run, retry, exposure))
                })
                .collect();
            (run.id.clone(), c)
        })
        .collect();
    let expected_ids: BTreeSet<String> = candidates
        .values()
        .flat_map(|v| v.iter().map(|c| c.id.clone()))
        .collect();

    if directory.is_dir() {
        let dir_prefix = format!("{prefix}-{stage}-");
        let mut unexpected: Vec<String> = fs::read_dir(&directory)
            .map_err(|e| e.to_string())?
            .filter_map(|e| e.ok())
            .filter(|e| e.path().is_dir())
            .filter_map(|e| {
                let name = e.file_name().to_string_lossy().into_owned();
                if name.starts_with(&dir_prefix) && !expected_ids.contains(&name) {
                    Some(name)
                } else {
                    None
                }
            })
            .collect();
        unexpected.sort();
        if !unexpected.is_empty() {
            return Err(format!("unexpected run folders: {}", unexpected.join(", ")));
        }
    }

    // Load all candidate attempts in parallel
    let flat_cmds: Vec<PlannedRun> = runs
        .iter()
        .flat_map(|r| candidates[&r.id].iter().cloned())
        .collect();
    let loaded: Vec<(String, Result<_, String>)> = flat_cmds
        .into_par_iter()
        .map(|cmd| {
            let res = read_attempt(&cmd, &directory.join(&cmd.id));
            (cmd.id, res)
        })
        .collect();
    let mut attempt_map = HashMap::with_capacity(loaded.len());
    for (id, res) in loaded {
        attempt_map.insert(id, res?);
    }

    let mut policies: IndexMap<String, Value> = IndexMap::new();
    let mut commits: BTreeSet<String> = BTreeSet::new();
    let mut missing_events: Vec<String> = Vec::new();
    let mut pf6_ejections: IndexMap<String, Value> = IndexMap::new();

    for &policy in POLICIES {
        let mut scenarios_map: IndexMap<String, Value> = IndexMap::new();
        let mut records: Vec<ScoreRecord> = Vec::new();
        let mut rows_by_id: HashMap<String, usize> = HashMap::new();
        let mut all_rows_storage: Vec<(String, Vec<AttemptEvidence>)> = Vec::new();

        let policy_runs: Vec<&PlannedRun> = runs.iter().filter(|r| r.policy == policy).collect();
        let config = policy_runs[0].settings_config.clone();
        let mut hashes: BTreeSet<String> = BTreeSet::new();

        for run in policy_runs {
            let mut rows: Vec<AttemptEvidence> = Vec::new();
            for command in &candidates[&run.id] {
                let (ev_opt, rec_opt) = attempt_map.remove(&command.id).unwrap();
                let Some(evidence) = ev_opt else {
                    continue;
                };
                if evidence.folder && !evidence.event_file {
                    missing_events.push(command.id.clone());
                }
                if evidence.valid {
                    if let Some(c) = &evidence.git_commit {
                        commits.insert(c.clone());
                    }
                    if let Some(h) = &evidence.config_hash {
                        hashes.insert(h.clone());
                    }
                }
                if let Some((rec_run, events)) = rec_opt {
                    records.push(ScoreRecord {
                        run: rec_run,
                        events,
                        attempts: None,
                        successes: None,
                        f_val: None,
                        p95: None,
                        data: None,
                    });
                }
                rows_by_id.insert(command.id.clone(), all_rows_storage.len());
                rows.push(evidence);
            }
            all_rows_storage.push((run.scenario.clone(), rows));
        }

        let (rejected, _) = rejected_settings(&records, stage)?;
        let rejections = rejected.get(SETTING).cloned().unwrap_or_default();

        // Attach rejections to attempts
        for finding in &rejections {
            for (_, rows) in &mut all_rows_storage {
                if let Some(ev) = rows.iter_mut().find(|r| r.run_id == finding.run_id) {
                    ev.rejections.push(finding.clone());
                }
            }
        }

        let mut complete = true;
        for run in runs.iter().filter(|r| r.policy == policy) {
            let (_, rows) = all_rows_storage
                .iter()
                .find(|(sc, _)| sc == &run.scenario)
                .unwrap();
            let selected = rows.last().cloned().unwrap_or(AttemptEvidence {
                run_id: run.id.clone(),
                folder: false,
                valid: false,
                event_file: false,
                exposed: None,
                ejections: None,
                git_commit: None,
                config_hash: None,
                rejections: Vec::new(),
                attempts: None,
                successes: None,
            });
            let status = if rows.is_empty() {
                "missing"
            } else if !selected.valid {
                "invalid"
            } else if selected.exposed.is_none() {
                "missing evidence"
            } else if selected.exposed == Some(true) {
                "exposed"
            } else {
                "not exposed"
            };
            if status != "exposed" {
                complete = false;
            }
            let scen_rejections: Vec<Value> = rows
                .iter()
                .flat_map(|row| row.rejections.iter().map(|f| f.to_json()))
                .collect();
            let attempts_json: Vec<Value> = rows.iter().map(|r| r.to_json()).collect();
            scenarios_map.insert(
                run.scenario.clone(),
                json!({
                    "run_id": selected.run_id,
                    "valid": selected.valid,
                    "exposed": selected.exposed,
                    "ejections": selected.ejections,
                    "status": status,
                    "worker_config": run.worker_config,
                    "attempts": attempts_json,
                    "rejections": scen_rejections,
                }),
            );
        }

        let verdict = if !rejections.is_empty() {
            "fail"
        } else if complete {
            "pass"
        } else {
            "not shown"
        };
        let cfg_bytes = fs::read(root.join(&config)).map_err(|e| e.to_string())?;
        let sum = Sha256::digest(&cfg_bytes);
        let mut sha_hex = String::with_capacity(64);
        for b in sum {
            let _ = write!(sha_hex, "{b:02x}");
        }
        pf6_ejections.insert(
            policy.to_string(),
            scenarios_map["pf6"]["ejections"].clone(),
        );
        let rej_json: Vec<Value> = rejections.iter().map(|f| f.to_json()).collect();
        let scens_val = Value::Object(scenarios_map.into_iter().collect());
        policies.insert(
            policy.to_string(),
            json!({
                "verdict": verdict,
                "scenarios": scens_val,
                "rejections": rej_json,
                "proxy_config": config,
                "proxy_config_sha256": sha_hex,
                "config_hashes": hashes.into_iter().collect::<Vec<_>>(),
            }),
        );
    }

    let commits_vec: Vec<String> = commits.into_iter().collect();
    let warning = if !commits_vec.is_empty() {
        provenance_warning(&commits_vec)
    } else {
        "Warning: no git_commit values were recorded for this stage".to_string()
    };
    let commit_mismatch: Option<String> = if commits_vec.len() != 1 {
        Some("PB-52 requires exactly one git_commit across valid attempts".to_string())
    } else {
        None
    };
    let comparison = compare_hashes(&policies);
    let mismatches_arr = comparison["mismatches"].as_array().unwrap();
    let passed = commit_mismatch.is_none()
        && mismatches_arr.is_empty()
        && policies.values().all(|p| p["verdict"] == "pass");
    let overall = if passed { "PASS" } else { NOT_PASSED };
    missing_events.sort();

    let policies_val = Value::Object(policies.into_iter().collect());
    let pf6_val = Value::Object(pf6_ejections.into_iter().collect());
    let result = json!({
        "stage": stage,
        "prefix": prefix,
        "setting": SETTING,
        "overall": overall,
        "policies": policies_val,
        "pf6_ejections": pf6_val,
        "git_commits": commits_vec,
        "git_commit_warning": warning,
        "git_commit_mismatch": commit_mismatch,
        "config_hash_comparison": comparison,
        "runs_without_events": missing_events,
        "runs_without_events_count": missing_events.len(),
        "all_run_folders_have_events": missing_events.is_empty(),
    });

    fs::create_dir_all(&directory).map_err(|e| e.to_string())?;
    {
        let f = OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&scorepath)
            .map_err(|e| e.to_string())?;
        let mut w = BufWriter::with_capacity(64 * 1024, f);
        serde_json::to_writer_pretty(&mut w, &result).map_err(|e| e.to_string())?;
        w.write_all(b"\n").map_err(|e| e.to_string())?;
        w.flush().map_err(|e| e.to_string())?;
    }
    {
        let mut f = OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&mdpath)
            .map_err(|e| e.to_string())?;
        f.write_all(markdown(&result).as_bytes())
            .map_err(|e| e.to_string())?;
    }

    for (policy, data) in result["policies"].as_object().unwrap() {
        println!("{policy}: {}", data["verdict"].as_str().unwrap());
    }
    println!("Run folders without events.jsonl: {}", missing_events.len());
    if !warning.is_empty() {
        println!("{warning}");
    }
    if let Some(cm) = &commit_mismatch {
        println!("{cm}");
    }
    for m in mismatches_arr {
        println!("{}", m.as_str().unwrap());
    }
    println!("{overall}");

    Ok(result)
}

fn json_sorted_compact(val: &Value) -> String {
    match val {
        Value::Object(obj) => {
            let sorted: BTreeMap<&str, &Value> = obj.iter().map(|(k, v)| (k.as_str(), v)).collect();
            let items: Vec<String> = sorted
                .into_iter()
                .map(|(k, v)| {
                    format!(
                        "{}: {}",
                        serde_json::to_string(k).unwrap(),
                        json_sorted_compact(v)
                    )
                })
                .collect();
            format!("{{{}}}", items.join(", "))
        }
        Value::Array(arr) => {
            let items: Vec<String> = arr.iter().map(json_sorted_compact).collect();
            format!("[{}]", items.join(", "))
        }
        other => serde_json::to_string(other).unwrap(),
    }
}

pub fn markdown(result: &Value) -> String {
    let comparison = &result["config_hash_comparison"];
    let mut lines = vec![
        format!("# PB-52 {} score", result["stage"].as_str().unwrap()),
        String::new(),
        result["overall"].as_str().unwrap().to_string(),
        String::new(),
    ];
    if let Some(cm) = result["git_commit_mismatch"].as_str() {
        lines.push(cm.to_string());
        lines.push(String::new());
    }
    for m in comparison["mismatches"].as_array().unwrap() {
        lines.push(m.as_str().unwrap().to_string());
        lines.push(String::new());
    }
    lines.extend([
        "## Policy verdicts".to_string(),
        String::new(),
        "| Policy | Verdict | PF6 ejections | Proxy config | Proxy SHA-256 | Recorded config_hash |".to_string(),
        "|---|---|---:|---|---|---|".to_string(),
    ]);
    for (policy, data) in result["policies"].as_object().unwrap() {
        let count = match &result["pf6_ejections"][policy] {
            Value::Null => "unavailable".to_string(),
            v => v.to_string(),
        };
        let hashes_vec: Vec<&str> = data["config_hashes"]
            .as_array()
            .unwrap()
            .iter()
            .filter_map(|v| v.as_str())
            .collect();
        let hashes = if hashes_vec.is_empty() {
            "unavailable".to_string()
        } else {
            hashes_vec.join(", ")
        };
        lines.push(format!(
            "| {policy} | {} | {count} | `{}` | `{}` | {hashes} |",
            data["verdict"].as_str().unwrap(),
            data["proxy_config"].as_str().unwrap(),
            data["proxy_config_sha256"].as_str().unwrap(),
        ));
    }
    let commits_vec: Vec<&str> = result["git_commits"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|v| v.as_str())
        .collect();
    let commits = if commits_vec.is_empty() {
        "unavailable".to_string()
    } else {
        commits_vec.join(", ")
    };
    let missing_vec: Vec<&str> = result["runs_without_events"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|v| v.as_str())
        .collect();
    let missing = if missing_vec.is_empty() {
        "none".to_string()
    } else {
        missing_vec.join(", ")
    };
    lines.extend([
        String::new(),
        format!(
            "Run folders without events.jsonl ({}) — {missing}",
            result["runs_without_events_count"]
        ),
        format!("Recorded git commits — {commits}"),
    ]);
    if let Some(w) = result["git_commit_warning"].as_str() {
        if !w.is_empty() {
            lines.push(w.to_string());
        }
    }
    lines.extend([
        String::new(),
        "## Configuration hash comparison".to_string(),
        String::new(),
        comparison["basis"].as_str().unwrap().to_string(),
        comparison["limit"].as_str().unwrap().to_string(),
        String::new(),
    ]);
    for (worker, group) in comparison["by_worker_config"].as_object().unwrap() {
        lines.push(format!(
            "- `{worker}` — {}",
            group["status"].as_str().unwrap()
        ));
    }
    lines.extend([
        String::new(),
        "### lrt-decay configuration hashes".to_string(),
        String::new(),
    ]);
    for (worker, group) in comparison["decay_by_worker_config"].as_object().unwrap() {
        lines.push(format!(
            "- `{worker}` — {}",
            group["status"].as_str().unwrap()
        ));
    }
    for (policy, data) in result["policies"].as_object().unwrap() {
        lines.extend([
            String::new(),
            format!("## {policy}"),
            String::new(),
            "| Scenario | Run ID | Valid | Exposed | Ejections | X tests |".to_string(),
            "|---|---|---|---|---:|---|".to_string(),
        ]);
        for (name, scenario) in data["scenarios"].as_object().unwrap() {
            let attempts = scenario["attempts"].as_array().unwrap();
            let row_list: Vec<&Value> = if attempts.is_empty() {
                vec![scenario]
            } else {
                attempts.iter().collect()
            };
            for row in row_list {
                let count = match &row["ejections"] {
                    Value::Null => "unavailable".to_string(),
                    v => v.to_string(),
                };
                let exposed_str = match row["exposed"].as_bool() {
                    None => "unavailable",
                    Some(true) => "yes",
                    Some(false) => "not exposed",
                };
                let rules_vec: Vec<&str> = row["rejections"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .filter_map(|f| f["rule"].as_str())
                    .collect();
                let rules = if rules_vec.is_empty() {
                    "—".to_string()
                } else {
                    rules_vec.join(", ")
                };
                let valid_str = if row["valid"].as_bool().unwrap_or(false) {
                    "True"
                } else {
                    "False"
                };
                lines.push(format!(
                    "| {} | `{}` | {valid_str} | {exposed_str} | {count} | {rules} |",
                    name.to_uppercase(),
                    row["run_id"].as_str().unwrap(),
                ));
            }
        }
        let rej = data["rejections"].as_array().unwrap();
        if !rej.is_empty() {
            lines.push(String::new());
            for finding in rej {
                let event = json_sorted_compact(&finding["event"]);
                lines.push(format!(
                    "- {} in `{}` — `{event}`",
                    finding["rule"].as_str().unwrap(),
                    finding["run_id"].as_str().unwrap(),
                ));
            }
        }
    }
    lines.join("\n") + "\n"
}

#[derive(Parser)]
#[command(about = "Plan, run and score the PB-52 integrated passive-health pilot.")]
struct Cli {
    #[arg(value_parser = ["plan", "run", "score"])]
    command: String,
    #[arg(value_parser = [STAGE])]
    stage: String,
    #[arg(long, default_value = "pb52")]
    prefix: String,
    #[arg(long, default_value = "results/pilot")]
    results: String,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    if !check_prefix_re(&cli.prefix) {
        eprintln!("error: --prefix must match [a-z0-9][a-z0-9-]*");
        return 2;
    }
    if cli.command == "run" {
        crate::lablock::hold("pb52");
    }
    let root = find_repo_root();
    let res = match cli.command.as_str() {
        "plan" => match plan(&cli.stage, &cli.prefix) {
            Ok(runs) => {
                for (i, run) in runs.iter().enumerate() {
                    let line = format!("{}/{} {} {}", i + 1, runs.len(), run.id, run.faults);
                    println!("{}", line.trim_end());
                }
                for (label, get_val) in [
                    (
                        "policy",
                        (|r: &PlannedRun| r.policy.as_str()) as fn(&PlannedRun) -> &str,
                    ),
                    (
                        "scenario",
                        (|r: &PlannedRun| r.scenario.as_str()) as fn(&PlannedRun) -> &str,
                    ),
                ] {
                    let mut counts: IndexMap<&str, usize> = IndexMap::new();
                    for r in &runs {
                        *counts.entry(get_val(r)).or_insert(0) += 1;
                    }
                    let summary = counts
                        .into_iter()
                        .map(|(k, v)| format!("{k}={v}"))
                        .collect::<Vec<_>>()
                        .join(", ");
                    println!("by {label}: {summary}");
                }
                println!("total: {} runs", runs.len());
                Ok(())
            }
            Err(e) => Err(e),
        },
        "run" => run_stage(&cli.stage, &root, &cli.results, &cli.prefix),
        _ => score_stage(&cli.stage, &root, &cli.results, &cli.prefix).map(|_| ()),
    };
    if let Err(e) = res {
        eprintln!("pb52: {e}");
        return 1;
    }
    0
}
