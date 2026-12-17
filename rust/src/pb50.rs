use clap::Parser;
use indexmap::IndexMap;
use rayon::prelude::*;
use regex::Regex;
use rust_decimal::Decimal;
use serde_json::{json, Map, Value};
use std::borrow::Cow;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs::{self, File, OpenOptions};
use std::io::{BufRead, BufReader, BufWriter, Write};
use std::path::{Path, PathBuf};
use std::str::FromStr;
use std::sync::Arc;

use crate::pilot::{host_ready, wait_for_pilot};
use crate::pyrand::{round_half_even_3, PyRandom};
use crate::root::find_repo_root;
use crate::runs::read_runs;
use crate::shlex_util;
use crate::time_util::{parse_rfc3339, ExactTime};

pub const POLICIES: &[&str] = &["rr", "lr", "lrt"];
pub const BURSTS: &[&str] = &["pf3b2", "pf3b3", "pf3b5"];
pub const SCENARIOS: &[&str] = &[
    "pf1", "pf2", "pf3a", "pf3b2", "pf3b3", "pf3b5", "pf5", "pf6",
];

pub fn all_settings() -> Vec<String> {
    let mut s = vec!["off".to_string()];
    for f in [2, 3, 5] {
        for c in [2000, 5000, 10000] {
            s.push(format!("f{f}-c{c}"));
        }
    }
    s
}

pub fn setting_config(setting: &str) -> String {
    if setting == "off" {
        "config/proxy.compose.json".to_string()
    } else {
        format!("config/pb50/proxy-{setting}.json")
    }
}

pub fn fault_parameters(seed: u64) -> (f64, f64) {
    let mut rng = PyRandom::from_u64(seed);
    let o = round_half_even_3(rng.uniform(0.0, 2.0));
    let u = round_half_even_3(rng.uniform(0.0, 10.0));
    (o, u)
}

pub fn stage_scenarios(stage: &str) -> Vec<&'static str> {
    if stage == "selection" {
        SCENARIOS.to_vec()
    } else {
        let mut s = SCENARIOS[..6].to_vec();
        s.push("pf6");
        s
    }
}

pub fn scenario_policies(scenario: &str) -> Vec<(&'static str, usize)> {
    if scenario == "pf3a" || BURSTS.contains(&scenario) {
        vec![("rr", 1), ("lr", 1)]
    } else {
        POLICIES.iter().map(|&p| (p, 1)).collect()
    }
}

#[allow(clippy::too_many_arguments)]
pub fn run_id(
    stage: &str,
    scenario: &str,
    policy: &str,
    setting: &str,
    seed: i64,
    aa: bool,
    retry: &str,
    exposure: &str,
    prefix: &str,
) -> String {
    let mut value = format!("{prefix}-{stage}-{scenario}-{policy}-{setting}-s{seed}");
    if aa {
        value.push_str("-aa");
    }
    value.push_str(&format!("-{retry}-{exposure}"));
    debug_assert!(is_valid_id(&value));
    value
}

pub fn is_valid_id(s: &str) -> bool {
    let bytes = s.as_bytes();
    !bytes.is_empty()
        && (bytes[0].is_ascii_lowercase() || bytes[0].is_ascii_digit())
        && bytes
            .iter()
            .all(|&b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

fn fmt_fault_time(x: f64) -> String {
    let s = format!("{x:.3}");
    let s = s.trim_end_matches('0').trim_end_matches('.');
    s.to_string()
}

pub fn faults_for(scenario: &str, o: f64, u: f64) -> String {
    match scenario {
        "pf1" => "worker1:start:end".to_string(),
        "pf2" => {
            let on = 5.0 + o;
            format!(
                "worker1:{}:{}",
                fmt_fault_time(on),
                fmt_fault_time(on + 30.0 + u)
            )
        }
        "pf3a" => (0..10)
            .map(|i| {
                let on = 5.0 + o + 5.0 * (i as f64);
                let off = 6.0 + o + 5.0 * (i as f64);
                format!("worker1:{}:{}", fmt_fault_time(on), fmt_fault_time(off))
            })
            .collect::<Vec<_>>()
            .join(","),
        s if BURSTS.contains(&s) => format!(
            "worker1:{}:{},worker1:{}:{}",
            fmt_fault_time(5.0 + o),
            fmt_fault_time(6.0 + o),
            fmt_fault_time(30.0 + o),
            fmt_fault_time(31.0 + o),
        ),
        "pf5" => "worker1:start:end,worker2:start:end,worker3:start:end".to_string(),
        _ => String::new(),
    }
}

#[derive(Clone, Debug, PartialEq)]
pub struct PlannedRun {
    pub id: String,
    pub stage: String,
    pub scenario: String,
    pub policy: String,
    pub setting: String,
    pub seed: i64,
    pub o: f64,
    pub u: f64,
    pub aa: bool,
    pub retry: String,
    pub exposure: String,
    pub faults: String,
    pub min_success: i64,
    pub worker_config: String,
    pub settings_config: String,
}

#[allow(clippy::too_many_arguments)]
pub fn make_run(
    stage: &str,
    scenario: &str,
    policy: &str,
    setting: &str,
    seed: i64,
    o: f64,
    u: f64,
    aa: bool,
    retry: &str,
    exposure: &str,
    prefix: &str,
) -> PlannedRun {
    let burst = BURSTS.contains(&scenario) || scenario == "pf3a";
    let burst_size = if scenario == "pf3a" {
        Some(1usize)
    } else if BURSTS.contains(&scenario) {
        scenario
            .chars()
            .last()
            .and_then(|c| c.to_digit(10))
            .map(|d| d as usize)
    } else {
        None
    };
    let worker_config = if matches!(scenario, "pf1" | "pf2" | "pf5") {
        "config/worker.fault-sample.json".to_string()
    } else if burst {
        format!("config/pb50/worker-burst{}.json", burst_size.unwrap())
    } else {
        "config/worker.json".to_string()
    };
    PlannedRun {
        id: run_id(
            stage, scenario, policy, setting, seed, aa, retry, exposure, prefix,
        ),
        stage: stage.to_string(),
        scenario: scenario.to_string(),
        policy: policy.to_string(),
        setting: setting.to_string(),
        seed,
        o,
        u,
        aa,
        retry: retry.to_string(),
        exposure: exposure.to_string(),
        faults: faults_for(scenario, o, u),
        min_success: if matches!(scenario, "pf1" | "pf2" | "pf5") {
            0
        } else {
            10000
        },
        worker_config,
        settings_config: setting_config(setting),
    }
}

pub fn plan(
    stage: &str,
    advanced: Option<&[String]>,
    prefix: &str,
) -> Result<Vec<PlannedRun>, String> {
    if stage != "screening" && stage != "selection" {
        return Err("stage must be screening or selection".to_string());
    }
    let all = all_settings();
    let settings: Vec<String> = if stage == "screening" {
        all.clone()
    } else {
        let mut v = vec!["off".to_string()];
        if let Some(adv) = advanced {
            v.extend(adv.iter().cloned());
        }
        v
    };
    if stage == "selection" {
        let uniq: HashSet<&String> = settings.iter().collect();
        if !(1..=4).contains(&(settings.len() - 1))
            || uniq.len() != settings.len()
            || settings.iter().any(|s| !all.contains(s))
        {
            return Err("selection requires one to four distinct advanced settings".to_string());
        }
    }
    let seeds: Vec<i64> = if stage == "screening" {
        vec![101]
    } else {
        (201..=205).collect()
    };
    let mut result = Vec::new();
    for seed in seeds {
        let (o, u) = fault_parameters(seed as u64);
        for scenario in stage_scenarios(stage) {
            let mut pairs: Vec<(String, String, bool)> = Vec::new();
            for (policy, _) in scenario_policies(scenario) {
                for setting in &settings {
                    pairs.push((policy.to_string(), setting.clone(), false));
                }
            }
            if stage == "selection" && scenario == "pf6" {
                for &policy in POLICIES {
                    pairs.push((policy.to_string(), "off".to_string(), true));
                }
            }
            let mut rng = PyRandom::from_str(&format!("{seed}:{scenario}"));
            rng.shuffle(&mut pairs);
            for (policy, setting, aa) in pairs {
                result.push(make_run(
                    stage, scenario, &policy, &setting, seed, o, u, aa, "r0", "x0", prefix,
                ));
            }
        }
    }
    Ok(result)
}

#[derive(Clone, Debug)]
pub struct LoadedEvent {
    pub raw: Option<Value>,
    pub event: String,
    pub backend: Option<String>,
    pub time_str: Option<String>,
    pub parsed_time: Option<ExactTime>,
    pub failures: Option<i64>,
    pub received: Option<i64>,
    pub failed: Option<i64>,
    pub ready: Option<bool>,
    pub outcome: Option<String>,
}

impl LoadedEvent {
    pub fn from_value(raw: Value) -> Result<Self, String> {
        let obj = raw
            .as_object()
            .ok_or_else(|| "event must be a JSON object".to_string())?;
        let event = obj
            .get("event")
            .and_then(|v| v.as_str())
            .ok_or_else(|| "event missing 'event' string".to_string())?
            .to_string();
        let backend = obj
            .get("backend")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string());
        let time_str = obj
            .get("time")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string());
        let parsed_time = time_str.as_deref().and_then(|s| parse_rfc3339(s).ok());
        let failures = obj.get("failures").and_then(|v| v.as_i64());
        let received = obj.get("received").and_then(|v| v.as_i64());
        let failed = obj.get("failed").and_then(|v| v.as_i64());
        let ready = obj.get("ready").and_then(|v| v.as_bool());
        let outcome = obj
            .get("outcome")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string());
        Ok(Self {
            raw: Some(raw),
            event,
            backend,
            time_str,
            parsed_time,
            failures,
            received,
            failed,
            ready,
            outcome,
        })
    }

    fn from_typed(parsed: TypedEventLine<'_>) -> Self {
        let time_str = parsed.time.map(|s| s.into_owned());
        let parsed_time = time_str.as_deref().and_then(|s| parse_rfc3339(s).ok());
        Self {
            raw: None,
            event: parsed.event.into_owned(),
            backend: parsed.backend.map(|s| s.into_owned()),
            time_str,
            parsed_time,
            failures: parsed.failures,
            received: parsed.received,
            failed: parsed.failed,
            ready: parsed.ready,
            outcome: parsed.outcome.map(|s| s.into_owned()),
        }
    }

    pub fn time(&self) -> Result<ExactTime, String> {
        if let Some(t) = &self.parsed_time {
            return Ok(t.clone());
        }
        match &self.time_str {
            Some(s) => parse_rfc3339(s),
            None => Err("event missing 'time'".to_string()),
        }
    }

    pub fn get_i64(&self, key: &str) -> Option<i64> {
        match key {
            "failures" if self.failures.is_some() => self.failures,
            "received" if self.received.is_some() => self.received,
            "failed" if self.failed.is_some() => self.failed,
            _ => self.raw.as_ref()?.get(key)?.as_i64(),
        }
    }

    pub fn get_bool(&self, key: &str) -> Option<bool> {
        if key == "ready" && self.ready.is_some() {
            return self.ready;
        }
        self.raw.as_ref()?.get(key)?.as_bool()
    }

    pub fn get_str(&self, key: &str) -> Option<&str> {
        if key == "outcome" {
            if let Some(s) = self.outcome.as_deref() {
                return Some(s);
            }
        }
        self.raw.as_ref()?.get(key)?.as_str()
    }

    pub fn raw_value(&self) -> Value {
        if let Some(raw) = &self.raw {
            return raw.clone();
        }
        let mut m = Map::new();
        m.insert("event".to_string(), Value::String(self.event.clone()));
        if let Some(t) = &self.time_str {
            m.insert("time".to_string(), Value::String(t.clone()));
        }
        if let Some(b) = &self.backend {
            m.insert("backend".to_string(), Value::String(b.clone()));
        }
        if let Some(v) = self.failures {
            m.insert("failures".to_string(), json!(v));
        }
        if let Some(v) = self.received {
            m.insert("received".to_string(), json!(v));
        }
        if let Some(v) = self.failed {
            m.insert("failed".to_string(), json!(v));
        }
        if let Some(v) = self.ready {
            m.insert("ready".to_string(), json!(v));
        }
        if let Some(v) = &self.outcome {
            m.insert("outcome".to_string(), Value::String(v.clone()));
        }
        Value::Object(m)
    }

    pub fn raw_get(&self, key: &str) -> Value {
        self.raw
            .as_ref()
            .and_then(|v| v.get(key))
            .cloned()
            .unwrap_or(Value::Null)
    }
}

#[derive(Clone, Debug)]
pub struct LoadedRun {
    pub env: Value,
    pub checks: Value,
    pub summary: Value,
    pub events: Arc<Vec<LoadedEvent>>,
    pub ejection_blocked_count: usize,
}

#[derive(serde::Deserialize)]
struct TypedEventLine<'a> {
    #[serde(borrow)]
    event: Cow<'a, str>,
    #[serde(default, borrow)]
    backend: Option<Cow<'a, str>>,
    #[serde(default, borrow)]
    time: Option<Cow<'a, str>>,
    #[serde(default)]
    failures: Option<i64>,
    #[serde(default)]
    received: Option<i64>,
    #[serde(default)]
    failed: Option<i64>,
    #[serde(default)]
    ready: Option<bool>,
    #[serde(default, borrow)]
    outcome: Option<Cow<'a, str>>,
}

pub fn load_run(directory: &Path) -> Result<LoadedRun, String> {
    let read_json = |name: &str| -> Result<Value, String> {
        let path = directory.join(name);
        let data = fs::read(&path).map_err(|e| format!("{}: {e}", path.display()))?;
        serde_json::from_slice(&data).map_err(|e| format!("{}: {e}", path.display()))
    };
    let env = read_json("env.json")?;
    let checks = read_json("checks.json")?;
    let summary = read_json("summary.json")?;

    let events_path = directory.join("events.jsonl");
    let file = File::open(&events_path).map_err(|e| format!("{}: {e}", events_path.display()))?;
    let mut reader = BufReader::with_capacity(64 * 1024, file);
    let mut buf = Vec::with_capacity(512);
    let mut events = Vec::new();
    let mut ejection_blocked_count = 0usize;

    loop {
        buf.clear();
        let n = reader
            .read_until(b'\n', &mut buf)
            .map_err(|e| format!("{}: {e}", events_path.display()))?;
        if n == 0 {
            break;
        }
        let trimmed = trim_ascii_bytes(&buf);
        if trimmed.is_empty() {
            continue;
        }
        if trimmed.starts_with(b"{\"event\":\"ejection_blocked\",") && trimmed.ends_with(b"}") {
            ejection_blocked_count += 1;
            continue;
        }
        if (trimmed.starts_with(b"{\"event\":\"outcome_ignored\",")
            || trimmed.starts_with(b"{\"event\":\"half_open\",")
            || trimmed.starts_with(b"{\"event\":\"fault_burst_used_up\","))
            && trimmed.ends_with(b"}")
        {
            continue;
        }
        if trimmed.starts_with(b"{\"event\":\"closed\",")
            || trimmed.starts_with(b"{\"event\":\"readiness_changed\",")
            || trimmed.starts_with(b"{\"event\":\"probe_result\",")
            || trimmed.starts_with(b"{\"event\":\"run_start\",")
            || trimmed.starts_with(b"{\"event\":\"run_end\",")
            || trimmed.starts_with(b"{\"event\":\"streak_reset\",")
        {
            let parsed: TypedEventLine = serde_json::from_slice(trimmed)
                .map_err(|e| format!("{}: {e}", events_path.display()))?;
            events.push(LoadedEvent::from_typed(parsed));
            continue;
        }

        let val: Value = serde_json::from_slice(trimmed)
            .map_err(|e| format!("{}: {e}", events_path.display()))?;
        let ev_name = val.get("event").and_then(|v| v.as_str());
        if ev_name == Some("ejection_blocked") {
            ejection_blocked_count += 1;
        } else if matches!(
            ev_name,
            Some("outcome_ignored" | "half_open" | "fault_burst_used_up")
        ) {
            continue;
        } else {
            events.push(LoadedEvent::from_value(val)?);
        }
    }

    Ok(LoadedRun {
        env,
        checks,
        summary,
        events: Arc::new(events),
        ejection_blocked_count,
    })
}

fn trim_ascii_bytes(mut b: &[u8]) -> &[u8] {
    while let Some(&first) = b.first() {
        if first.is_ascii_whitespace() {
            b = &b[1..];
        } else {
            break;
        }
    }
    while let Some(&last) = b.last() {
        if last.is_ascii_whitespace() {
            b = &b[..b.len() - 1];
        } else {
            break;
        }
    }
    b
}

pub fn threshold(setting: &str) -> i64 {
    if setting == "off" {
        0
    } else {
        setting[1..]
            .split('-')
            .next()
            .unwrap()
            .parse::<i64>()
            .unwrap()
    }
}

pub fn cooldown(setting: &str) -> i64 {
    if setting == "off" {
        0
    } else {
        setting.split('c').nth(1).unwrap().parse::<i64>().unwrap()
    }
}

pub fn validate_burst_failures(run: &PlannedRun, events: &[LoadedEvent]) -> Result<(), String> {
    let scenario = run.scenario.as_str();
    if scenario != "pf3a" && !BURSTS.contains(&scenario) {
        return Ok(());
    }
    let planned = if scenario == "pf3a" {
        1
    } else {
        scenario.chars().last().unwrap().to_digit(10).unwrap() as i64
    };
    for cleared in events {
        if cleared.event != "fault_cleared" || cleared.backend.as_deref() != Some("worker1") {
            continue;
        }
        let failed = cleared.get_i64("failed").unwrap_or(0);
        if failed > planned {
            return Err(format!(
                "burst fault exceeded planned size for {}: failed={failed}, planned={planned}",
                run.id
            ));
        }
    }
    Ok(())
}

pub fn fault_instances<'a>(
    events: &'a [LoadedEvent],
    backend: &str,
) -> Vec<(&'a LoadedEvent, &'a LoadedEvent, Option<&'a LoadedEvent>)> {
    let injected: Vec<&LoadedEvent> = events
        .iter()
        .filter(|e| e.event == "fault_injected" && e.backend.as_deref() == Some(backend))
        .collect();
    let cleared: Vec<&LoadedEvent> = events
        .iter()
        .filter(|e| e.event == "fault_cleared" && e.backend.as_deref() == Some(backend))
        .collect();
    injected
        .iter()
        .enumerate()
        .filter_map(|(i, &on)| {
            cleared
                .get(i)
                .map(|&cl| (on, cl, injected.get(i + 1).copied()))
        })
        .collect()
}

pub fn exposed(run: &PlannedRun, events: &[LoadedEvent]) -> Result<bool, String> {
    validate_burst_failures(run, events)?;
    let s = run.scenario.as_str();
    if matches!(s, "pf1" | "pf2" | "pf5") {
        let cleared: Vec<&LoadedEvent> = events
            .iter()
            .filter(|e| e.event == "fault_cleared")
            .collect();
        let expected = if s == "pf5" { 3 } else { 1 };
        return Ok(cleared.len() == expected
            && cleared
                .iter()
                .all(|e| e.get_i64("received").unwrap_or(0) >= 1));
    }
    if s != "pf3a" && !BURSTS.contains(&s) {
        return Ok(true);
    }
    let n = if s == "pf3a" {
        1
    } else {
        s.chars().last().unwrap().to_digit(10).unwrap() as i64
    };
    let instances = fault_instances(events, "worker1");
    let expected_instances = if s == "pf3a" { 10 } else { 2 };
    if instances.len() != expected_instances {
        return Ok(false);
    }
    let thresh = threshold(&run.setting);
    for (injected, off, next_injected) in instances {
        let failed = off.get_i64("failed").unwrap_or(0);
        let start = injected.time()?;
        let end = match next_injected {
            Some(ni) => Some(ni.time()?),
            None => None,
        };
        let mut has_ejection = false;
        for e in events {
            if e.event == "ejected" && e.backend.as_deref() == Some("worker1") {
                let t = e.time()?;
                if t >= start && end.as_ref().is_none_or(|en| t < *en) {
                    has_ejection = true;
                    break;
                }
            }
        }
        if failed == n || (failed >= thresh && has_ejection) {
            continue;
        }
        return Ok(false);
    }
    Ok(true)
}

#[derive(Clone, Debug)]
pub struct RejectionFinding {
    pub rule: String,
    pub run_id: String,
    pub event: Option<Value>,
}

impl RejectionFinding {
    pub fn to_json(&self) -> Value {
        let mut m = Map::new();
        m.insert("rule".to_string(), Value::String(self.rule.clone()));
        m.insert("run_id".to_string(), Value::String(self.run_id.clone()));
        if let Some(ev) = &self.event {
            m.insert("event".to_string(), ev.clone());
        }
        Value::Object(m)
    }
}

#[derive(Clone, Debug)]
pub struct ScoreRecord {
    pub run: PlannedRun,
    pub events: Arc<Vec<LoadedEvent>>,
    pub attempts: Option<i64>,
    pub successes: Option<i64>,
    pub f_val: Option<f64>,
    pub p95: Option<Decimal>,
    pub data: Option<Arc<LoadedRun>>,
}

pub type RejectionMap = IndexMap<String, Vec<RejectionFinding>>;
pub type RejectionResult = Result<(RejectionMap, Option<String>), String>;
pub type ScoreValuesResult = Result<
    (
        IndexMap<String, SettingScoreRow>,
        RejectionMap,
        Option<String>,
    ),
    String,
>;
pub type ExposureTarget = ((String, String, i64), Vec<PlannedRun>);

pub fn rejected_settings(records: &[ScoreRecord], stage: &str) -> RejectionResult {
    let mut rejected: IndexMap<String, Vec<RejectionFinding>> = IndexMap::new();
    for rec in records {
        let run = &rec.run;
        let events: &[LoadedEvent] = &rec.events;
        validate_burst_failures(run, events)?;
        let setting = &run.setting;
        let mut push_cause = |rule: &str, ev: &LoadedEvent| {
            rejected
                .entry(setting.clone())
                .or_default()
                .push(RejectionFinding {
                    rule: rule.to_string(),
                    run_id: run.id.clone(),
                    event: Some(ev.raw_value()),
                });
        };

        if run.scenario == "pf6" {
            if let Some(e) = events.iter().find(|e| e.event == "ejected") {
                push_cause("X-1", e);
            }
        }
        if run.scenario == "pf3a" {
            let thresh = threshold(setting);
            for (injected, cleared, next_injected) in fault_instances(events, "worker1") {
                let start = injected.time()?;
                let end = match next_injected {
                    Some(ni) => Some(ni.time()?),
                    None => None,
                };
                let failure_count = cleared.get_i64("failed").unwrap_or(0);
                let mut ejected_in_window: Option<&LoadedEvent> = None;
                for e in events {
                    if e.event == "ejected" && e.backend.as_deref() == Some("worker1") {
                        let t = e.time()?;
                        if t >= start && end.as_ref().is_none_or(|en| t < *en) {
                            ejected_in_window = Some(e);
                            break;
                        }
                    }
                }
                let instance_exposed =
                    failure_count == 1 || (failure_count >= thresh && ejected_in_window.is_some());
                if instance_exposed {
                    if let Some(e) = ejected_in_window {
                        push_cause("X-2", e);
                    }
                }
            }
        }

        let mut active: HashSet<Option<String>> = HashSet::new();
        let mut probes: HashSet<Option<String>> = HashSet::new();
        for e in events {
            let b = e.backend.clone();
            if e.event == "ejected" {
                active.insert(b.clone());
                if active.len() > 1 {
                    push_cause("X-3", e);
                    break;
                }
            } else if e.event == "closed" {
                active.remove(&b);
            }
            if e.event == "probe_start" {
                if probes.contains(&b) {
                    push_cause("X-3", e);
                    break;
                }
                probes.insert(b);
            } else if e.event == "probe_result" {
                probes.remove(&b);
            }
        }

        if run.scenario == "pf2" || BURSTS.contains(&run.scenario.as_str()) {
            let cleared: Vec<&LoadedEvent> = events
                .iter()
                .filter(|e| e.event == "fault_cleared" && e.backend.as_deref() == Some("worker1"))
                .collect();
            for c in cleared {
                let end = c.time()?.add_seconds(20);
                let mut triggered = false;
                for e in events {
                    if e.backend.as_deref() == Some("worker1") && e.event == "ejected" {
                        let et = e.time()?;
                        if et <= end {
                            let mut has_close = false;
                            for x in events {
                                if x.backend.as_deref() == Some("worker1") && x.event == "closed" {
                                    let xt = x.time()?;
                                    if et <= xt && xt <= end {
                                        has_close = true;
                                        break;
                                    }
                                }
                            }
                            if !has_close {
                                triggered = true;
                                break;
                            }
                        }
                    }
                }
                if triggered {
                    push_cause("X-4", c);
                    break;
                }
            }
        }
    }

    if stage == "selection" {
        let mut grouped: IndexMap<(String, i64), IndexMap<String, &ScoreRecord>> = IndexMap::new();
        for rec in records {
            let run = &rec.run;
            if run.scenario == "pf6" {
                let key = if run.aa {
                    format!("{}-aa", run.setting)
                } else {
                    run.setting.clone()
                };
                grouped
                    .entry((run.policy.clone(), run.seed))
                    .or_default()
                    .insert(key, rec);
            }
        }
        let mut tol_by_pair: HashMap<(String, i64), Decimal> = HashMap::new();
        let mut aa_ok = true;
        for ((policy, seed), pair) in &grouped {
            let Some(off) = pair.get("off") else {
                continue;
            };
            let Some(off_p95) = off.p95 else {
                continue;
            };
            let tol = (off_p95.abs() * Decimal::new(5, 2)).max(Decimal::new(1, 1));
            for (key, value) in pair {
                if key.ends_with("-aa") {
                    if let Some(v_p95) = value.p95 {
                        if (v_p95 - off_p95).abs() >= tol {
                            aa_ok = false;
                        }
                    }
                }
            }
            tol_by_pair.insert((policy.clone(), *seed), tol);
        }
        if aa_ok {
            let mut all_settings: BTreeSet<String> = BTreeSet::new();
            for rec in records {
                if rec.run.scenario == "pf6" && rec.run.setting != "off" {
                    all_settings.insert(rec.run.setting.clone());
                }
            }
            for setting in all_settings {
                for &policy in POLICIES {
                    let mut deltas: Vec<Decimal> = Vec::new();
                    for ((candidate_policy, seed), pair) in &grouped {
                        if candidate_policy != policy {
                            continue;
                        }
                        if let (Some(off), Some(val)) = (pair.get("off"), pair.get(&setting)) {
                            if let (Some(op), Some(vp)) = (off.p95, val.p95) {
                                deltas.push(vp - op - tol_by_pair[&(policy.to_string(), *seed)]);
                            }
                        }
                    }
                    if !deltas.is_empty() && median_decimal(&deltas) > Decimal::ZERO {
                        let run_id = records
                            .iter()
                            .find(|r| {
                                r.run.scenario == "pf6"
                                    && r.run.policy == policy
                                    && r.run.setting == setting
                            })
                            .map(|r| r.run.id.clone())
                            .unwrap_or_default();
                        rejected
                            .entry(setting.clone())
                            .or_default()
                            .push(RejectionFinding {
                                rule: "X-5".to_string(),
                                run_id,
                                event: None,
                            });
                    }
                }
            }
        } else {
            return Ok((
                rejected,
                Some("A/A pairs exceed tolerance; owner must decide".to_string()),
            ));
        }
    }

    Ok((rejected, None))
}

fn median_decimal(values: &[Decimal]) -> Decimal {
    let mut sorted = values.to_vec();
    sorted.sort();
    let n = sorted.len();
    if n % 2 == 1 {
        sorted[n / 2]
    } else {
        (sorted[n / 2 - 1] + sorted[n / 2]) / Decimal::from(2)
    }
}

pub fn median_f64(values: &[f64]) -> f64 {
    let mut sorted = values.to_vec();
    sorted.sort_by(|a, b| a.total_cmp(b));
    let n = sorted.len();
    if n % 2 == 1 {
        sorted[n / 2]
    } else {
        (sorted[n / 2 - 1] + sorted[n / 2]) / 2.0
    }
}

pub fn metrics_for(
    data: &LoadedRun,
    row_p95: Option<Decimal>,
) -> (Option<i64>, Option<i64>, Option<f64>, Option<Decimal>) {
    let s = data.summary.get("metrics").and_then(|v| v.as_object());
    let get_count = |key: &str| -> Option<i64> { s?.get(key)?.as_object()?.get("count")?.as_i64() };
    let attempts = get_count("http_reqs{scenario:measure}");
    let successes = get_count("measured_successful_requests");
    let f = match (attempts, successes) {
        (Some(a), Some(suc)) if a != 0 => Some(1.0 - (suc as f64) / (a as f64)),
        _ => None,
    };
    (attempts, successes, f, row_p95)
}

pub fn lrt_pf1_received_zero(record: &ScoreRecord) -> bool {
    record.run.exposure == "x0"
        && record.run.scenario == "pf1"
        && record.run.policy == "lrt"
        && record
            .events
            .iter()
            .any(|e| e.event == "fault_cleared" && e.get_i64("received").unwrap_or(0) == 0)
}

pub fn lrt_pf2_received_zero(record: &ScoreRecord) -> bool {
    record.run.scenario == "pf2"
        && record.run.policy == "lrt"
        && record
            .events
            .iter()
            .any(|e| e.event == "fault_cleared" && e.get_i64("received").unwrap_or(0) == 0)
}

pub fn lrt_pf5_received_zero(record: &ScoreRecord) -> bool {
    record.run.scenario == "pf5"
        && record.run.policy == "lrt"
        && record
            .events
            .iter()
            .any(|e| e.event == "fault_cleared" && e.get_i64("received").unwrap_or(0) == 0)
}

pub fn lrt_pf1_left_out_seeds(records: &[ScoreRecord]) -> BTreeSet<i64> {
    records
        .iter()
        .filter(|r| lrt_pf1_received_zero(r))
        .map(|r| r.run.seed)
        .collect()
}

pub fn lrt_pf2_left_out_seeds(records: &[ScoreRecord]) -> BTreeSet<i64> {
    records
        .iter()
        .filter(|r| lrt_pf2_received_zero(r))
        .map(|r| r.run.seed)
        .collect()
}

pub fn excluded_ready_fraction(events: &[LoadedEvent], start: &ExactTime) -> Result<f64, String> {
    let end = start.add_seconds(20);
    let mut ordered: Vec<(ExactTime, &LoadedEvent)> = Vec::with_capacity(events.len());
    for e in events {
        ordered.push((e.time()?, e));
    }
    ordered.sort_by(|a, b| a.0.cmp(&b.0));

    let mut excluded = false;
    let mut ready = false;
    for (at, event) in &ordered {
        if at > start {
            continue;
        }
        if event.backend.as_deref() == Some("worker1") {
            match event.event.as_str() {
                "readiness_changed" => ready = event.get_bool("ready").unwrap_or(false),
                "ejected" => excluded = true,
                "closed" => excluded = false,
                _ => {}
            }
        }
    }

    let mut cursor = start.clone();
    let mut overlap = Decimal::ZERO;
    for (at, event) in &ordered {
        if at < start {
            continue;
        }
        if at >= &end {
            break;
        }
        if excluded && ready {
            overlap += at.sub_seconds_decimal(&cursor);
        }
        cursor = at.clone();
        if event.backend.as_deref() == Some("worker1") {
            match event.event.as_str() {
                "ejected" => excluded = true,
                "closed" => excluded = false,
                "readiness_changed" => ready = event.get_bool("ready").unwrap_or(false),
                _ => {}
            }
        }
    }
    if excluded && ready {
        overlap += end.sub_seconds_decimal(&cursor);
    }
    let capped = overlap.min(Decimal::from(20));
    let frac = capped / Decimal::from(20);
    Ok(f64::from_str(&frac.to_string()).unwrap_or(0.0))
}

#[derive(Clone, Debug)]
pub struct SettingScoreRow {
    pub f: Option<f64>,
    pub r: Option<f64>,
    pub j: Option<f64>,
    pub j_min: Option<f64>,
    pub j_max: Option<f64>,
    pub j_by_repetition: Vec<f64>,
    pub rejections: Vec<RejectionFinding>,
}

impl SettingScoreRow {
    pub fn to_json(&self) -> Value {
        json!({
            "F": self.f,
            "R": self.r,
            "J": self.j,
            "J_min": self.j_min,
            "J_max": self.j_max,
            "J_by_repetition": self.j_by_repetition,
            "rejections": self.rejections.iter().map(|r| r.to_json()).collect::<Vec<_>>(),
        })
    }
}

pub fn score_values(records: &[ScoreRecord], stage: &str) -> ScoreValuesResult {
    let mut settings: Vec<String> = records
        .iter()
        .map(|r| r.run.setting.clone())
        .collect::<HashSet<_>>()
        .into_iter()
        .collect();
    settings.sort_by_key(|x| (-threshold(x), cooldown(x)));

    let (rejected, aa_reason) = rejected_settings(records, stage)?;
    let lrt_pf1_left_out = lrt_pf1_left_out_seeds(records);
    let lrt_pf2_left_out = lrt_pf2_left_out_seeds(records);

    // Index records by (setting, seed, scenario, policy, aa) for O(1) lookup
    let mut by_key: HashMap<(&str, i64, &str, &str, bool), Vec<&ScoreRecord>> = HashMap::new();
    let mut seeds_by_setting: HashMap<&str, BTreeSet<i64>> = HashMap::new();
    for r in records {
        seeds_by_setting
            .entry(r.run.setting.as_str())
            .or_default()
            .insert(r.run.seed);
        by_key
            .entry((
                r.run.setting.as_str(),
                r.run.seed,
                r.run.scenario.as_str(),
                r.run.policy.as_str(),
                r.run.aa,
            ))
            .or_default()
            .push(r);
    }

    for setting in &settings {
        let empty_seeds = BTreeSet::new();
        let seeds = seeds_by_setting
            .get(setting.as_str())
            .unwrap_or(&empty_seeds);
        for &seed in seeds {
            for scenario in ["pf1", "pf2"] {
                for (policy, _) in scenario_policies(scenario) {
                    if scenario == "pf2" && policy == "lrt" && lrt_pf2_left_out.contains(&seed) {
                        continue;
                    }
                    if scenario == "pf1" && policy == "lrt" && lrt_pf1_left_out.contains(&seed) {
                        continue;
                    }
                    let matches: Vec<&ScoreRecord> = records
                        .iter()
                        .filter(|r| {
                            r.run.setting == *setting
                                && r.run.seed == seed
                                && r.run.scenario == scenario
                                && r.run.policy == policy
                        })
                        .collect();
                    if matches.len() != 1 || matches[0].f_val.is_none() {
                        return Err(format!(
                            "missing {scenario}/{policy} F value for {setting}/seed{seed}"
                        ));
                    }
                }
            }
            for scenario in ["pf2", "pf3b2", "pf3b3", "pf3b5"] {
                for (policy, _) in scenario_policies(scenario) {
                    if scenario == "pf2" && policy == "lrt" && lrt_pf2_left_out.contains(&seed) {
                        continue;
                    }
                    let matches: Vec<&ScoreRecord> = records
                        .iter()
                        .filter(|r| {
                            r.run.setting == *setting
                                && r.run.seed == seed
                                && r.run.scenario == scenario
                                && r.run.policy == policy
                        })
                        .collect();
                    let expected_instances = if BURSTS.contains(&scenario) { 2 } else { 1 };
                    let count = matches
                        .iter()
                        .flat_map(|r| r.events.iter())
                        .filter(|e| {
                            e.event == "fault_cleared" && e.backend.as_deref() == Some("worker1")
                        })
                        .count();
                    if matches.len() != 1 || count != expected_instances {
                        return Err(format!(
                            "missing {scenario}/{policy} R instance for {setting}/seed{seed}"
                        ));
                    }
                }
            }
        }
        if stage == "selection" {
            for &seed in seeds {
                for (policy, _) in scenario_policies("pf6") {
                    let mut pair_settings = vec!["off"];
                    if setting != "off" {
                        pair_settings.push(setting.as_str());
                    }
                    for pair_setting in pair_settings {
                        let aas: &[bool] = if pair_setting == "off" {
                            &[false, true]
                        } else {
                            &[false]
                        };
                        for &aa in aas {
                            let matches = by_key
                                .get(&(pair_setting, seed, "pf6", policy, aa))
                                .map(|v| v.as_slice())
                                .unwrap_or(&[]);
                            if matches.len() != 1 || matches[0].p95.is_none() {
                                let kind = if aa { "A/A" } else { "off" };
                                return Err(format!(
                                    "missing X-5 {kind} P95 for {pair_setting}/{policy}/seed{seed}"
                                ));
                            }
                        }
                    }
                }
            }
        }
    }

    let mut per_f: IndexMap<(String, i64), Vec<f64>> = IndexMap::new();
    let mut per_r: IndexMap<(String, i64, String, String), f64> = IndexMap::new();
    for r in records {
        let run = &r.run;
        if (run.scenario == "pf2" && run.policy == "lrt" && lrt_pf2_left_out.contains(&run.seed))
            || (run.scenario == "pf1"
                && run.policy == "lrt"
                && lrt_pf1_left_out.contains(&run.seed))
        {
            continue;
        }
        if (run.scenario == "pf1" || run.scenario == "pf2")
            && POLICIES.contains(&run.policy.as_str())
        {
            if let Some(f) = r.f_val {
                per_f
                    .entry((run.setting.clone(), run.seed))
                    .or_default()
                    .push(f);
            }
        }
        if run.scenario == "pf2" || BURSTS.contains(&run.scenario.as_str()) {
            let mut vals = Vec::new();
            for c in r.events.iter() {
                if c.event == "fault_cleared" && c.backend.as_deref() == Some("worker1") {
                    vals.push(excluded_ready_fraction(&r.events, &c.time()?)?);
                }
            }
            if !vals.is_empty() {
                let m = vals.iter().sum::<f64>() / (vals.len() as f64);
                per_r.insert(
                    (
                        run.setting.clone(),
                        run.seed,
                        run.scenario.clone(),
                        run.policy.clone(),
                    ),
                    m,
                );
            }
        }
    }

    let mut rows = IndexMap::new();
    for setting in &settings {
        let mut f_rep = Vec::new();
        let mut r_rep = Vec::new();
        let mut j_rep = Vec::new();
        let empty_seeds = BTreeSet::new();
        let seeds = seeds_by_setting
            .get(setting.as_str())
            .unwrap_or(&empty_seeds);
        for &seed in seeds {
            let f_vals = per_f.get(&(setting.clone(), seed));
            let f = f_vals
                .filter(|v| !v.is_empty())
                .map(|v| v.iter().sum::<f64>() / (v.len() as f64));
            let mut r_vals = Vec::new();
            for scenario in ["pf2", "pf3b2", "pf3b3", "pf3b5"] {
                let s_vals: Vec<f64> = per_r
                    .iter()
                    .filter(|((st, sd, sc, _), _)| st == setting && *sd == seed && sc == scenario)
                    .map(|(_, &v)| v)
                    .collect();
                if !s_vals.is_empty() {
                    r_vals.push(s_vals.iter().sum::<f64>() / (s_vals.len() as f64));
                }
            }
            let r = if r_vals.len() == 4 {
                Some(r_vals.iter().sum::<f64>() / 4.0)
            } else {
                None
            };
            if let Some(fv) = f {
                f_rep.push(fv);
            }
            if let Some(rv) = r {
                r_rep.push(rv);
            }
            if let (Some(fv), Some(rv)) = (f, r) {
                j_rep.push(0.5 * fv / 0.001 + 0.5 * rv / 0.05);
            }
        }
        let j_min = j_rep.iter().copied().min_by(|a, b| a.total_cmp(b));
        let j_max = j_rep.iter().copied().max_by(|a, b| a.total_cmp(b));
        rows.insert(
            setting.clone(),
            SettingScoreRow {
                f: if f_rep.is_empty() {
                    None
                } else {
                    Some(median_f64(&f_rep))
                },
                r: if r_rep.is_empty() {
                    None
                } else {
                    Some(median_f64(&r_rep))
                },
                j: if j_rep.is_empty() {
                    None
                } else {
                    Some(median_f64(&j_rep))
                },
                j_min,
                j_max,
                j_by_repetition: j_rep,
                rejections: rejected.get(setting).cloned().unwrap_or_default(),
            },
        );
    }

    Ok((rows, rejected, aa_reason))
}

pub fn pareto(
    rows: &IndexMap<String, SettingScoreRow>,
    rejected: &IndexMap<String, Vec<RejectionFinding>>,
) -> Vec<String> {
    let eligible: Vec<String> = rows
        .iter()
        .filter(|(s, v)| {
            s.as_str() != "off"
                && rejected.get(*s).is_none_or(|r| r.is_empty())
                && v.f.is_some()
                && v.r.is_some()
        })
        .map(|(s, _)| s.clone())
        .collect();
    eligible
        .iter()
        .filter(|b| {
            let vb = &rows[*b];
            let bf = vb.f.unwrap();
            let br = vb.r.unwrap();
            !eligible.iter().any(|a| {
                if a == *b {
                    return false;
                }
                let va = &rows[a];
                let af = va.f.unwrap();
                let ar = va.r.unwrap();
                af <= bf && ar <= br && (af < bf || ar < br)
            })
        })
        .cloned()
        .collect()
}

#[derive(Clone, Debug, PartialEq)]
pub struct ChooseResult {
    pub choice: Option<String>,
    pub reason: Option<String>,
    pub advanced: Vec<String>,
}

pub fn choose(
    stage: &str,
    rows: &IndexMap<String, SettingScoreRow>,
    rejected: &IndexMap<String, Vec<RejectionFinding>>,
    aa_reason: Option<&str>,
) -> ChooseResult {
    let viable = pareto(rows, rejected);
    if viable.is_empty() {
        return ChooseResult {
            choice: None,
            reason: Some("no settings pass rejection and Pareto rules".to_string()),
            advanced: vec![],
        };
    }
    if stage == "screening" {
        let mut adv = viable;
        adv.sort_by(|a, b| {
            let ja = rows[a].j.unwrap_or(f64::INFINITY);
            let jb = rows[b].j.unwrap_or(f64::INFINITY);
            ja.total_cmp(&jb)
                .then_with(|| (-threshold(a), cooldown(a)).cmp(&(-threshold(b), cooldown(b))))
        });
        adv.truncate(4);
        return ChooseResult {
            choice: None,
            reason: None,
            advanced: adv,
        };
    }
    if let Some(reason) = aa_reason {
        return ChooseResult {
            choice: None,
            reason: Some(reason.to_string()),
            advanced: vec![],
        };
    }
    let best = viable
        .iter()
        .min_by(|a, b| {
            let ja = rows[*a].j.unwrap_or(f64::INFINITY);
            let jb = rows[*b].j.unwrap_or(f64::INFINITY);
            ja.total_cmp(&jb)
                .then_with(|| (-threshold(a), cooldown(a)).cmp(&(-threshold(b), cooldown(b))))
        })
        .unwrap()
        .clone();

    let best_reps = &rows[&best].j_by_repetition;
    let ties: Vec<String> = viable
        .iter()
        .filter(|s| {
            let s_reps = &rows[*s].j_by_repetition;
            s_reps.len() == best_reps.len()
                && s_reps
                    .iter()
                    .zip(best_reps.iter())
                    .all(|(a, b)| a - b < 0.5)
        })
        .cloned()
        .collect();
    for s in &viable {
        if !ties.contains(s) {
            let beats = rows[s]
                .j_by_repetition
                .iter()
                .zip(best_reps.iter())
                .filter(|(a, b)| a < b)
                .count();
            if beats >= 2 {
                return ChooseResult {
                    choice: None,
                    reason: Some(format!(
                        "inconsistent: {s} beats {best} in at least two repetitions"
                    )),
                    advanced: vec![],
                };
            }
        }
    }
    let chosen = ties
        .into_iter()
        .min_by_key(|s| (-threshold(s), cooldown(s)))
        .unwrap();
    ChooseResult {
        choice: Some(chosen),
        reason: None,
        advanced: vec![],
    }
}

pub fn merge_rejections(
    rows: &mut IndexMap<String, SettingScoreRow>,
    rejected: &mut IndexMap<String, Vec<RejectionFinding>>,
    extra_records: &[ScoreRecord],
    stage: &str,
) -> Result<(), String> {
    let (extra, _) = rejected_settings(extra_records, stage)?;
    for (setting, causes) in extra {
        let entry = rejected.entry(setting).or_default();
        let mut known: HashSet<(String, String)> = entry
            .iter()
            .map(|item| (item.rule.clone(), item.run_id.clone()))
            .collect();
        for item in causes {
            let key = (item.rule.clone(), item.run_id.clone());
            if known.insert(key) {
                entry.push(item);
            }
        }
    }
    for (setting, row) in rows.iter_mut() {
        row.rejections = rejected.get(setting).cloned().unwrap_or_default();
    }
    Ok(())
}

pub fn valid_folder(folder: &Path) -> bool {
    let Ok(bytes) = fs::read(folder.join("checks.json")) else {
        return false;
    };
    let Ok(val) = serde_json::from_slice::<Value>(&bytes) else {
        return false;
    };
    val.get("run_valid").and_then(|v| v.as_bool()) == Some(true)
}

pub fn validate_run_env(planned: &PlannedRun, env: &Value) -> Result<(), String> {
    let load = env.get("load").and_then(|v| v.as_object());
    let mut mismatches = Vec::new();
    let check_str = |key: &str, expected: &str, mismatches: &mut Vec<String>| {
        let got = load.and_then(|m| m.get(key));
        let ok = got.and_then(|v| v.as_str()) == Some(expected);
        if !ok {
            mismatches.push(format!(
                "{key}={} (planned {expected:?})",
                fmt_val_repr(got)
            ));
        }
    };
    let check_i64 = |key: &str, expected: i64, mismatches: &mut Vec<String>| {
        let got = load.and_then(|m| m.get(key));
        let ok = got.and_then(|v| v.as_i64()) == Some(expected);
        if !ok {
            mismatches.push(format!("{key}={} (planned {expected})", fmt_val_repr(got)));
        }
    };

    check_str("policy", &planned.policy, &mut mismatches);
    check_i64("seed", planned.seed, &mut mismatches);
    check_str("faults", &planned.faults, &mut mismatches);
    check_str("proxy_config", &planned.settings_config, &mut mismatches);
    check_str("worker_config", &planned.worker_config, &mut mismatches);
    check_i64("rate_per_s", 2050, &mut mismatches);
    check_str("warmup", "30s", &mut mismatches);
    check_str("duration", "70s", &mut mismatches);
    check_i64("vus", 50, &mut mismatches);
    check_i64("min_success", planned.min_success, &mut mismatches);
    check_str("mix", "light", &mut mismatches);

    if !mismatches.is_empty() {
        return Err(format!(
            "run {} env.json load mismatch: {}",
            planned.id,
            mismatches.join("; ")
        ));
    }
    Ok(())
}

pub fn fmt_val_repr(val: Option<&Value>) -> String {
    match val {
        None | Some(Value::Null) => "None".to_string(),
        Some(Value::Bool(true)) => "True".to_string(),
        Some(Value::Bool(false)) => "False".to_string(),
        Some(Value::Number(n)) => n.to_string(),
        Some(Value::String(s)) => format!("{s:?}"),
        Some(other) => other.to_string(),
    }
}

pub fn provenance_warning(commits: &[String]) -> String {
    if commits.len() <= 1 {
        String::new()
    } else {
        format!(
            "Warning: selected runs contain multiple git_commit values: {}",
            commits.join(", ")
        )
    }
}

pub fn score_provenance(records: &[ScoreRecord]) -> Value {
    let mut commits: BTreeSet<String> = BTreeSet::new();
    let mut hashes_by_setting: BTreeMap<String, BTreeSet<String>> = BTreeMap::new();
    for rec in records {
        if let Some(data) = &rec.data {
            if let Some(c) = data.env.get("git_commit").and_then(|v| v.as_str()) {
                commits.insert(c.to_string());
            }
            if let Some(h) = data.env.get("config_hash").and_then(|v| v.as_str()) {
                hashes_by_setting
                    .entry(rec.run.setting.clone())
                    .or_default()
                    .insert(h.to_string());
            }
        }
    }
    let commits_vec: Vec<String> = commits.into_iter().collect();
    let mut map = Map::new();
    for (k, v) in hashes_by_setting {
        map.insert(k, Value::Array(v.into_iter().map(Value::String).collect()));
    }
    json!({
        "git_commits": commits_vec,
        "config_hashes_by_setting": map,
    })
}

pub fn execute_with_env(
    command: &PlannedRun,
    root: &Path,
    results: &str,
    extra_env: &[(String, String)],
    pilot_override: Option<&str>,
) -> Result<i32, String> {
    let pilot = match pilot_override {
        Some(p) => p.to_string(),
        None => {
            std::env::var("PILOT_COMMAND").unwrap_or_else(|_| "experiments/pilot.sh".to_string())
        }
    };
    let mut args = shlex_util::split(&pilot)?;
    args.push(command.id.clone());

    let mut child_env: HashMap<String, String> = std::env::vars().collect();
    for (k, v) in [
        ("RATE", "2050"),
        ("DURATION", "70s"),
        ("WARMUP", "30s"),
        ("VUS", "50"),
        ("MIX", "light"),
        ("TARGET", "http://proxy:8080"),
        ("WEAK", "none"),
        ("POLICY", &command.policy),
        ("FAULTS", &command.faults),
        ("PROXY_CONFIG", &command.settings_config),
        ("WORKER_CONFIG", &command.worker_config),
        ("RESULTS", results),
    ] {
        child_env.insert(k.to_string(), v.to_string());
    }
    child_env.insert("SCENARIO".to_string(), format!("pb50-{}", command.scenario));
    child_env.insert("SEED".to_string(), command.seed.to_string());
    child_env.insert("MIN_SUCCESS".to_string(), command.min_success.to_string());
    for (k, v) in extra_env {
        child_env.insert(k.clone(), v.clone());
    }

    let log_dir = root.join(results);
    fs::create_dir_all(&log_dir).map_err(|e| e.to_string())?;
    let folder = log_dir.join(&command.id);
    let driver_log = log_dir.join(format!("{}.driver.log", command.id));
    if folder.exists() || driver_log.exists() {
        return Err(format!(
            "refusing to overwrite existing run folder or driver log for {}",
            command.id
        ));
    }
    let output = File::create(&driver_log).map_err(|e| e.to_string())?;
    let (code, interrupted) =
        wait_for_pilot(&args, root, &child_env, Some(output), true).map_err(|e| e.to_string())?;
    if let Some(sig) = interrupted {
        if sig == libc::SIGINT {
            std::process::exit(130);
        }
        std::process::exit(128 + sig);
    }
    Ok(code)
}

pub fn execute(command: &PlannedRun, root: &Path, results: &str) -> Result<i32, String> {
    execute_with_env(command, root, results, &[], None)
}

pub fn exposure_repeat_targets(
    records: &[ScoreRecord],
    rejected_settings: &HashSet<String>,
) -> Result<Vec<ExposureTarget>, String> {
    let mut blocks: IndexMap<(String, String, i64), Vec<&ScoreRecord>> = IndexMap::new();
    for record in records {
        let s = record.run.scenario.as_str();
        if matches!(s, "pf1" | "pf2" | "pf5" | "pf3a") || BURSTS.contains(&s) {
            blocks
                .entry((
                    record.run.scenario.clone(),
                    record.run.policy.clone(),
                    record.run.seed,
                ))
                .or_default()
                .push(record);
        }
    }
    let mut targets = Vec::new();
    for (key, block) in blocks {
        if key.0 == "pf1" && key.1 == "lrt" && block.iter().any(|r| lrt_pf1_received_zero(r)) {
            continue;
        }
        let mut insufficient = Vec::new();
        for &r in &block {
            if !lrt_pf2_received_zero(r)
                && !lrt_pf1_received_zero(r)
                && !lrt_pf5_received_zero(r)
                && !exposed(&r.run, &r.events)?
            {
                insufficient.push(r);
            }
        }
        if !insufficient.is_empty()
            && !insufficient
                .iter()
                .all(|r| rejected_settings.contains(&r.run.setting))
        {
            let selected_runs: Vec<PlannedRun> = block
                .into_iter()
                .filter(|r| {
                    !lrt_pf2_received_zero(r)
                        && !lrt_pf1_received_zero(r)
                        && !lrt_pf5_received_zero(r)
                })
                .map(|r| r.run.clone())
                .collect();
            targets.push((key, selected_runs));
        }
    }
    Ok(targets)
}

pub fn unrejected_insufficient(
    records: &[ScoreRecord],
    rejected_settings: &HashSet<String>,
) -> Result<Vec<String>, String> {
    let mut out = Vec::new();
    for r in records {
        if !lrt_pf2_received_zero(r)
            && !lrt_pf1_received_zero(r)
            && !lrt_pf5_received_zero(r)
            && !exposed(&r.run, &r.events)?
            && !rejected_settings.contains(&r.run.setting)
        {
            out.push(r.run.id.clone());
        }
    }
    Ok(out)
}

pub fn run_stage_with<F>(
    stage: &str,
    root: &Path,
    results: &str,
    prefix: &str,
    match_sub: Option<&str>,
    runs_override: Option<Vec<PlannedRun>>,
    exec_fn: F,
) -> Result<(), String>
where
    F: Fn(&PlannedRun, &Path, &str) -> Result<i32, String>,
{
    let runs = match runs_override {
        Some(r) => r,
        None => {
            let scorepath = root
                .join(results)
                .join(format!("{prefix}-screening-score.json"));
            let advanced: Option<Vec<String>> = if stage == "selection" {
                if !scorepath.exists() {
                    return Err("selection requires screening score JSON".to_string());
                }
                let val: Value =
                    serde_json::from_slice(&fs::read(&scorepath).map_err(|e| e.to_string())?)
                        .map_err(|e| e.to_string())?;
                Some(
                    val.get("advanced")
                        .and_then(|v| v.as_array())
                        .map(|arr| {
                            arr.iter()
                                .filter_map(|x| x.as_str().map(|s| s.to_string()))
                                .collect()
                        })
                        .unwrap_or_default(),
                )
            } else {
                None
            };
            let mut r = plan(stage, advanced.as_deref(), prefix)?;
            if let Some(m) = match_sub {
                r.retain(|x| x.id.contains(m));
            }
            r
        }
    };

    let mut blocks: IndexMap<(String, i64), Vec<PlannedRun>> = IndexMap::new();
    for cmd in &runs {
        blocks
            .entry((cmd.scenario.clone(), cmd.seed))
            .or_default()
            .push(cmd.clone());
    }
    let total = runs.len();
    let mut index = 0usize;
    let mut completed_records: Vec<ScoreRecord> = Vec::new();
    let res_dir = root.join(results);

    for ((scenario, seed), block) in blocks {
        for planned in &block {
            index += 1;
            let mut command = planned.clone();
            let folder = res_dir.join(&command.id);
            let mut valid = folder.exists() && valid_folder(&folder);
            let driver_log = res_dir.join(format!("{}.driver.log", command.id));
            if !valid && !folder.exists() && !driver_log.exists() {
                loop {
                    let (ok, why) = host_ready();
                    if ok {
                        break;
                    }
                    println!("{index}/{total} {}: {why}", command.id);
                    let _ = std::io::stdout().flush();
                    std::thread::sleep(std::time::Duration::from_secs(5));
                }
                exec_fn(&command, root, results)?;
                valid = folder.exists() && valid_folder(&folder);
            }
            if !valid {
                let mut retry = command.clone();
                retry.retry = "r1".to_string();
                retry.id = run_id(
                    stage,
                    &scenario,
                    &command.policy,
                    &command.setting,
                    seed,
                    command.aa,
                    "r1",
                    &command.exposure,
                    prefix,
                );
                let retry_folder = res_dir.join(&retry.id);
                let retry_log = res_dir.join(format!("{}.driver.log", retry.id));
                if !retry_folder.exists() && !retry_log.exists() {
                    loop {
                        let (ok, why) = host_ready();
                        if ok {
                            break;
                        }
                        println!("waiting: {why}");
                        let _ = std::io::stdout().flush();
                        std::thread::sleep(std::time::Duration::from_secs(5));
                    }
                    exec_fn(&retry, root, results)?;
                }
                if !valid_folder(&retry_folder) {
                    return Err(format!("invalid runs {} and {}", command.id, retry.id));
                }
                command = retry;
            }
            println!("{index}/{total} {}: valid", command.id);
            let _ = std::io::stdout().flush();
        }
        if match_sub.is_some() {
            continue;
        }
        let mut records: Vec<ScoreRecord> = Vec::new();
        for planned in &block {
            let mut actual = planned.clone();
            let retry_id = run_id(
                stage,
                &scenario,
                &actual.policy,
                &actual.setting,
                seed,
                actual.aa,
                "r1",
                &actual.exposure,
                prefix,
            );
            if !valid_folder(&res_dir.join(&actual.id)) && valid_folder(&res_dir.join(&retry_id)) {
                actual.id = retry_id;
            }
            let folder = res_dir.join(&actual.id);
            if valid_folder(&folder) {
                let data = load_run(&folder)?;
                records.push(ScoreRecord {
                    run: actual,
                    events: Arc::clone(&data.events),
                    attempts: None,
                    successes: None,
                    f_val: None,
                    p95: None,
                    data: None,
                });
            }
        }
        completed_records.extend(records.clone());
        let (already_rejected, _) = rejected_settings(&completed_records, stage)?;
        let rejected_names: HashSet<String> = already_rejected
            .iter()
            .filter(|(_, causes)| {
                causes
                    .iter()
                    .any(|c| matches!(c.rule.as_str(), "X-1" | "X-2" | "X-3" | "X-4"))
            })
            .map(|(s, _)| s.clone())
            .collect();
        let block_targets = exposure_repeat_targets(&records, &rejected_names)?;
        for (target_key, target_runs) in block_targets {
            let (target_scenario, policy, target_seed) = target_key;
            let mut replacements: Vec<ScoreRecord> = Vec::new();
            for original in target_runs {
                let mut repeat = original.clone();
                repeat.exposure = "x1".to_string();
                repeat.id = run_id(
                    stage,
                    &target_scenario,
                    &policy,
                    &original.setting,
                    target_seed,
                    original.aa,
                    "r0",
                    "x1",
                    prefix,
                );
                let mut folder = res_dir.join(&repeat.id);
                let driver_log = res_dir.join(format!("{}.driver.log", repeat.id));
                if !folder.exists() && !driver_log.exists() {
                    loop {
                        let (ok, why) = host_ready();
                        if ok {
                            break;
                        }
                        println!("waiting: {why}");
                        let _ = std::io::stdout().flush();
                        std::thread::sleep(std::time::Duration::from_secs(5));
                    }
                    exec_fn(&repeat, root, results)?;
                }
                if !valid_folder(&folder) {
                    let mut retry = repeat.clone();
                    retry.retry = "r1".to_string();
                    retry.id = run_id(
                        stage,
                        &target_scenario,
                        &policy,
                        &original.setting,
                        target_seed,
                        original.aa,
                        "r1",
                        "x1",
                        prefix,
                    );
                    let retry_folder = res_dir.join(&retry.id);
                    let retry_log = res_dir.join(format!("{}.driver.log", retry.id));
                    if !retry_folder.exists() && !retry_log.exists() {
                        loop {
                            let (ok, why) = host_ready();
                            if ok {
                                break;
                            }
                            println!("waiting: {why}");
                            let _ = std::io::stdout().flush();
                            std::thread::sleep(std::time::Duration::from_secs(5));
                        }
                        exec_fn(&retry, root, results)?;
                    }
                    if !valid_folder(&retry_folder) {
                        return Err(format!("invalid runs {} and {}", repeat.id, retry.id));
                    }
                    folder = retry_folder;
                    repeat = retry;
                }
                let data = load_run(&folder)?;
                replacements.push(ScoreRecord {
                    run: repeat,
                    events: Arc::clone(&data.events),
                    attempts: None,
                    successes: None,
                    f_val: None,
                    p95: None,
                    data: None,
                });
            }
            completed_records.extend(replacements.clone());
            let (current_rejections, _) = rejected_settings(&completed_records, stage)?;
            let current_rejected: HashSet<String> = current_rejections
                .iter()
                .filter(|(_, causes)| {
                    causes
                        .iter()
                        .any(|c| matches!(c.rule.as_str(), "X-1" | "X-2" | "X-3" | "X-4"))
                })
                .map(|(s, _)| s.clone())
                .collect();
            let failed = unrejected_insufficient(&replacements, &current_rejected)?;
            if !failed.is_empty() {
                return Err(format!(
                    "insufficient exposure after -x1 repeat for {scenario}/{policy}/seed{seed}: {}",
                    failed.join(", ")
                ));
            }
        }
    }
    Ok(())
}

pub fn score_candidate_ids(run: &PlannedRun, prefix: &str, repeated: bool) -> Vec<String> {
    let exposure = if repeated { "x1" } else { "x0" };
    ["r1", "r0"]
        .into_iter()
        .map(|retry| {
            run_id(
                &run.stage,
                &run.scenario,
                &run.policy,
                &run.setting,
                run.seed,
                run.aa,
                retry,
                exposure,
                prefix,
            )
        })
        .collect()
}

/// Format float matching Python `{:.6g}`.
pub fn fmt_6g(value: Option<f64>) -> String {
    match value {
        None => "unavailable".to_string(),
        Some(v) => format_python_g(v, 6),
    }
}

pub fn format_python_g(v: f64, sig: usize) -> String {
    if v == 0.0 {
        return "0".to_string();
    }
    if !v.is_finite() {
        return v.to_string();
    }
    let abs = v.abs();
    let exp = abs.log10().floor() as i32;
    let sig_i = sig as i32;
    if exp < -4 || exp >= sig_i {
        // Scientific notation like Python `{:.6g}` -> e.g. `1.23457e-05`
        let s = format!("{:.*}", sig - 1, abs / 10f64.powi(exp));
        let trimmed = s.trim_end_matches('0').trim_end_matches('.');
        let sign = if v < 0.0 { "-" } else { "" };
        format!("{sign}{trimmed}e{exp:+03}")
    } else {
        let dec = (sig_i - 1 - exp).max(0) as usize;
        let s = format!("{v:.*}", dec);
        if s.contains('.') {
            s.trim_end_matches('0').trim_end_matches('.').to_string()
        } else {
            s
        }
    }
}

pub fn state_seconds(events: &[LoadedEvent]) -> Value {
    let mut starts = Vec::new();
    let mut ends = Vec::new();
    for e in events {
        if e.event == "run_start" {
            if let Ok(t) = e.time() {
                starts.push(t);
            }
        } else if e.event == "run_end" {
            if let Ok(t) = e.time() {
                ends.push(t);
            }
        }
    }
    if starts.is_empty() || ends.is_empty() {
        return json!({});
    }
    let begin = &starts[0];
    let end = &ends[ends.len() - 1];
    let total_dur = end.sub_f64_seconds(begin);
    let mut result = Map::new();
    for backend in ["worker1", "worker2", "worker3"] {
        let mut excluded = false;
        let mut last = begin.clone();
        let mut excluded_ns = Decimal::ZERO;
        for e in events {
            if e.backend.as_deref() != Some(backend)
                || (e.event != "ejected" && e.event != "closed")
            {
                continue;
            }
            let Ok(mut now) = e.time() else {
                continue;
            };
            if now < *begin {
                now = begin.clone();
            }
            if now > *end {
                now = end.clone();
            }
            if excluded && now > last {
                excluded_ns += now.sub_seconds_decimal(&last);
            }
            excluded = e.event == "ejected";
            last = now;
        }
        if excluded && *end > last {
            excluded_ns += end.sub_seconds_decimal(&last);
        }
        let excluded_f = f64::from_str(&excluded_ns.to_string()).unwrap_or(0.0);
        let closed_f = (total_dur - excluded_f).max(0.0);
        result.insert(
            backend.to_string(),
            json!({
                "closed": closed_f,
                "excluded": excluded_f,
            }),
        );
    }
    Value::Object(result)
}

pub fn report_run(rec: &ScoreRecord) -> Result<Value, String> {
    let run = &rec.run;
    let events: &[LoadedEvent] = &rec.events;
    let mut faults = Vec::new();
    for e in events {
        if e.event == "fault_injected" || e.event == "fault_cleared" {
            let mut m = Map::new();
            for k in [
                "event",
                "backend",
                "requested_time",
                "time",
                "difference_ms",
                "received",
                "failed",
            ] {
                m.insert(k.to_string(), e.raw_get(k));
            }
            faults.push(Value::Object(m));
        }
    }
    let streak: Vec<Value> = events
        .iter()
        .filter(|e| e.event == "streak_reset" || e.event == "ejected")
        .map(|e| match e.get_i64("failures") {
            Some(n) => json!(n),
            None => Value::Null,
        })
        .collect();
    let received_failed: Vec<Value> = events
        .iter()
        .filter(|e| e.event == "fault_cleared")
        .map(|e| {
            json!({
                "backend": e.raw_get("backend"),
                "received": e.raw_get("received"),
                "failed": e.raw_get("failed"),
            })
        })
        .collect();

    let unavailable_i64 = |v: Option<i64>| -> Value {
        match v {
            Some(x) => json!(x),
            None => Value::String("unavailable".to_string()),
        }
    };
    let unavailable_f64 = |v: Option<f64>| -> Value {
        match v {
            Some(x) => json!(x),
            None => Value::String("unavailable".to_string()),
        }
    };
    let p95_val = match rec.p95 {
        Some(d) => json!(f64::from_str(&d.to_string()).unwrap_or(0.0)),
        None => Value::String("unavailable".to_string()),
    };

    let mut report = json!({
        "run_id": run.id,
        "seed": run.seed,
        "o": run.o,
        "u": run.u,
        "requested_observed_faults": faults,
        "received_failed": received_failed,
        "failure_run_lengths": streak,
        "exposed": exposed(run, events)?,
        "attempts": unavailable_i64(rec.attempts),
        "successes": unavailable_i64(rec.successes),
        "F": unavailable_f64(rec.f_val),
        "p95": p95_val,
    });

    if run.scenario == "pf5" {
        let data = rec.data.as_ref();
        let metrics = data
            .and_then(|d| d.summary.get("metrics"))
            .and_then(|v| v.as_object());
        let count =
            |name: &str| -> Option<i64> { metrics?.get(name)?.as_object()?.get("count")?.as_i64() };
        let dropped = count("dropped_iterations{scenario:measure}");
        let measured = count("http_reqs{scenario:measure}");
        let scheduled = match (rec.attempts, dropped) {
            (Some(a), Some(d)) => json!(a + d),
            _ => Value::String("unavailable".to_string()),
        };
        let failures = match (rec.attempts, rec.successes) {
            (Some(a), Some(s)) => json!(a - s),
            _ => Value::String("unavailable".to_string()),
        };
        let mut outcomes: BTreeSet<String> = BTreeSet::new();
        for e in events {
            if e.event == "probe_result" {
                if let Some(o) = e.get_str("outcome") {
                    outcomes.insert(o.to_string());
                }
            }
        }
        let mut probe_results = Map::new();
        for outcome in outcomes {
            let cnt = events
                .iter()
                .filter(|e| e.event == "probe_result" && e.get_str("outcome") == Some(&outcome))
                .count();
            probe_results.insert(outcome, json!(cnt));
        }
        let fail_open_events: Vec<Value> = events
            .iter()
            .filter(|e| e.event == "fail_open_start" || e.event == "fail_open_end")
            .map(|e| e.raw_value())
            .collect();
        let pf5_obj = json!({
            "scheduled_attempts_plus_dropped": scheduled,
            "completed_iterations": unavailable_i64(measured),
            "failures": failures,
            "dropped": unavailable_i64(dropped),
            "ejections": events.iter().filter(|e| e.event == "ejected").count(),
            "ejection_blocked": data.map(|d| d.ejection_blocked_count).unwrap_or(0),
            "probe_results": probe_results,
            "fail_open_events": fail_open_events,
            "backend_state_seconds": state_seconds(events),
        });
        report
            .as_object_mut()
            .unwrap()
            .insert("pf5".to_string(), pf5_obj);
    }

    Ok(report)
}

pub fn lrt_pf1_exposure_summary(
    records: &[ScoreRecord],
    x1_runs: &[(i64, String, String, bool)],
) -> Value {
    let left_out = lrt_pf1_left_out_seeds(records);
    let mut groups = Vec::new();
    for &seed in &left_out {
        let mut matching: Vec<&ScoreRecord> = records
            .iter()
            .filter(|r| r.run.scenario == "pf1" && r.run.policy == "lrt" && r.run.seed == seed)
            .collect();
        matching.sort_by(|a, b| a.run.setting.cmp(&b.run.setting));
        let runs: Vec<Value> = matching
            .into_iter()
            .map(|rec| {
                let received: Vec<Value> = rec
                    .events
                    .iter()
                    .filter(|e| e.event == "fault_cleared")
                    .map(|e| e.raw_get("received"))
                    .collect();
                json!({
                    "setting": rec.run.setting,
                    "run_id": rec.run.id,
                    "fault_cleared_received": received,
                })
            })
            .collect();
        let unused: Vec<Value> = x1_runs
            .iter()
            .filter(|(s, _, _, _)| *s == seed)
            .map(|(s, setting, run_id, valid)| {
                json!({"seed": s, "setting": setting, "run_id": run_id, "valid": valid})
            })
            .collect();
        groups.push(json!({
            "scenario": "pf1",
            "policy": "lrt",
            "seed": seed,
            "runs": runs,
            "x1_runs_not_used": unused,
        }));
    }
    let seeds: BTreeSet<i64> = records
        .iter()
        .filter(|r| r.run.scenario == "pf1" && r.run.policy == "lrt")
        .map(|r| r.run.seed)
        .collect();
    let counted = seeds.difference(&left_out).count();
    json!({
        "counted_seeds": counted,
        "left_out_groups": groups,
    })
}

pub fn lrt_pf2_exposure_summary(records: &[ScoreRecord]) -> Value {
    let left_out = lrt_pf2_left_out_seeds(records);
    let mut groups = Vec::new();
    for &seed in &left_out {
        let mut matching: Vec<&ScoreRecord> = records
            .iter()
            .filter(|r| r.run.scenario == "pf2" && r.run.policy == "lrt" && r.run.seed == seed)
            .collect();
        matching.sort_by(|a, b| a.run.setting.cmp(&b.run.setting));
        let runs: Vec<Value> = matching
            .into_iter()
            .map(|rec| {
                let received: Vec<Value> = rec
                    .events
                    .iter()
                    .filter(|e| e.event == "fault_cleared")
                    .map(|e| e.raw_get("received"))
                    .collect();
                json!({
                    "setting": rec.run.setting,
                    "run_id": rec.run.id,
                    "fault_cleared_received": received,
                })
            })
            .collect();
        groups.push(json!({
            "scenario": "pf2",
            "policy": "lrt",
            "seed": seed,
            "runs": runs,
        }));
    }
    let seeds: BTreeSet<i64> = records
        .iter()
        .filter(|r| r.run.scenario == "pf2" && r.run.policy == "lrt")
        .map(|r| r.run.seed)
        .collect();
    let counted = seeds.difference(&left_out).count();
    json!({
        "counted_seeds": counted,
        "left_out_groups": groups,
    })
}

pub fn lrt_pf5_exposure_summary(
    records: &[ScoreRecord],
    x1_runs: &[(i64, String, String, bool)],
) -> Result<Value, String> {
    let mut left_out = BTreeSet::new();
    for r in records {
        if lrt_pf5_received_zero(r) && !exposed(&r.run, &r.events)? {
            left_out.insert(r.run.seed);
        }
    }
    let mut groups = Vec::new();
    for &seed in &left_out {
        let mut matching: Vec<&ScoreRecord> = records
            .iter()
            .filter(|r| r.run.scenario == "pf5" && r.run.policy == "lrt" && r.run.seed == seed)
            .collect();
        matching.sort_by(|a, b| a.run.setting.cmp(&b.run.setting));
        let runs: Vec<Value> = matching
            .into_iter()
            .map(|rec| {
                let received: Vec<Value> = rec
                    .events
                    .iter()
                    .filter(|e| e.event == "fault_cleared")
                    .map(|e| e.raw_get("received"))
                    .collect();
                json!({
                    "setting": rec.run.setting,
                    "run_id": rec.run.id,
                    "fault_cleared_received": received,
                })
            })
            .collect();
        let unused: Vec<Value> = x1_runs
            .iter()
            .filter(|(s, _, _, _)| *s == seed)
            .map(|(s, setting, run_id, valid)| {
                json!({"seed": s, "setting": setting, "run_id": run_id, "valid": valid})
            })
            .collect();
        groups.push(json!({
            "scenario": "pf5",
            "policy": "lrt",
            "seed": seed,
            "runs": runs,
            "x1_runs_not_used": unused,
        }));
    }
    let seeds: BTreeSet<i64> = records
        .iter()
        .filter(|r| r.run.scenario == "pf5" && r.run.policy == "lrt")
        .map(|r| r.run.seed)
        .collect();
    let counted = seeds.difference(&left_out).count();
    Ok(json!({
        "counted_seeds": counted,
        "left_out_groups": groups,
    }))
}

pub fn score_stage(stage: &str, root: &Path, results: &str, prefix: &str) -> Result<Value, String> {
    let res_dir = root.join(results);
    let scorepath = res_dir.join(format!("{prefix}-{stage}-score.json"));
    let mdpath = scorepath.with_extension("md");
    if scorepath.exists() || mdpath.exists() {
        return Err(format!(
            "refusing to overwrite score files for {prefix}-{stage}"
        ));
    }

    let csvpath = if results == "results/raw" {
        root.join("results").join("runs.csv")
    } else {
        res_dir.join("runs.csv")
    };
    if !csvpath.exists() {
        return Err(format!("missing planned run table: {}", csvpath.display()));
    }
    let rows_csv = read_runs(&csvpath).map_err(|e| e.to_string())?;
    let mut table: HashMap<String, Option<Decimal>> = HashMap::with_capacity(rows_csv.len());
    for row in rows_csv {
        if let Some(id) = row.get("run_id").and_then(|v| v.as_str()) {
            let p95 = row.get("p95_ms").and_then(|v| v.as_decimal());
            table.insert(id.to_string(), p95);
        }
    }

    let advanced: Option<Vec<String>> = if stage == "selection" {
        let p = res_dir.join(format!("{prefix}-screening-score.json"));
        let val: Value = serde_json::from_slice(&fs::read(&p).map_err(|e| e.to_string())?)
            .map_err(|e| e.to_string())?;
        Some(
            val.get("advanced")
                .and_then(|v| v.as_array())
                .map(|arr| {
                    arr.iter()
                        .filter_map(|x| x.as_str().map(|s| s.to_string()))
                        .collect()
                })
                .unwrap_or_default(),
        )
    } else {
        None
    };

    let expected = plan(stage, advanced.as_deref(), prefix)?;
    let mut blocks_with_repeats: HashSet<(String, String, i64)> = HashSet::new();
    for run in &expected {
        let key = (run.scenario.clone(), run.policy.clone(), run.seed);
        let ids = [
            run_id(
                stage,
                &run.scenario,
                &run.policy,
                &run.setting,
                run.seed,
                run.aa,
                "r0",
                "x1",
                prefix,
            ),
            run_id(
                stage,
                &run.scenario,
                &run.policy,
                &run.setting,
                run.seed,
                run.aa,
                "r1",
                "x1",
                prefix,
            ),
        ];
        if ids
            .iter()
            .any(|c| table.contains_key(c) || res_dir.join(c).exists())
        {
            blocks_with_repeats.insert(key);
        }
    }

    // Collect all valid candidate IDs to load in parallel once (never parse a 38 MB events.jsonl twice!)
    let mut all_candidates: BTreeSet<String> = BTreeSet::new();
    for run in &expected {
        for retry in ["r0", "r1"] {
            for exposure in ["x0", "x1"] {
                let cid = run_id(
                    stage,
                    &run.scenario,
                    &run.policy,
                    &run.setting,
                    run.seed,
                    run.aa,
                    retry,
                    exposure,
                    prefix,
                );
                if table.contains_key(&cid) {
                    all_candidates.insert(cid);
                }
            }
        }
    }
    let loaded_results: Vec<_> = all_candidates
        .into_iter()
        .collect::<Vec<_>>()
        .into_par_iter()
        .map(|cid| {
            let folder = res_dir.join(&cid);
            let res = if valid_folder(&folder) {
                load_run(&folder).map(|r| Some(Arc::new(r)))
            } else {
                Ok(None)
            };
            (cid, res)
        })
        .collect();

    let mut loaded_map: HashMap<String, Arc<LoadedRun>> =
        HashMap::with_capacity(loaded_results.len());
    for (cid, res) in loaded_results {
        if let Some(run) = res? {
            loaded_map.insert(cid, run);
        }
    }

    let mut records: Vec<ScoreRecord> = Vec::new();
    let mut rejection_records: Vec<ScoreRecord> = Vec::new();
    let mut pf1_lrt_x1_runs: Vec<(i64, String, String, bool)> = Vec::new();
    let mut pf5_lrt_x1_runs: Vec<(i64, String, String, bool)> = Vec::new();

    for run in &expected {
        let retry0 = run_id(
            stage,
            &run.scenario,
            &run.policy,
            &run.setting,
            run.seed,
            run.aa,
            "r0",
            "x0",
            prefix,
        );
        let retry1 = run_id(
            stage,
            &run.scenario,
            &run.policy,
            &run.setting,
            run.seed,
            run.aa,
            "r1",
            "x0",
            prefix,
        );
        let repeat0 = run_id(
            stage,
            &run.scenario,
            &run.policy,
            &run.setting,
            run.seed,
            run.aa,
            "r0",
            "x1",
            prefix,
        );
        let repeat1 = run_id(
            stage,
            &run.scenario,
            &run.policy,
            &run.setting,
            run.seed,
            run.aa,
            "r1",
            "x1",
            prefix,
        );
        let original_candidates = [retry1.clone(), retry0.clone(), run.id.clone()];
        let key = (run.scenario.clone(), run.policy.clone(), run.seed);
        let pf1_lrt = run.scenario == "pf1" && run.policy == "lrt";
        let pf5_lrt = run.scenario == "pf5" && run.policy == "lrt";

        let make_rec = |candidate: &str, data: &Arc<LoadedRun>| -> ScoreRecord {
            let mut actual = run.clone();
            actual.id = candidate.to_string();
            actual.exposure =
                if candidate == repeat0 || candidate == repeat1 || candidate.contains("-x1") {
                    "x1".to_string()
                } else {
                    "x0".to_string()
                };
            actual.retry = if candidate.contains("-r1-") {
                "r1".to_string()
            } else {
                "r0".to_string()
            };
            let row_p95 = table.get(candidate).copied().flatten();
            let (attempts, successes, f_val, p95) = metrics_for(data, row_p95);
            ScoreRecord {
                run: actual,
                events: Arc::clone(&data.events),
                attempts,
                successes,
                f_val,
                p95,
                data: Some(Arc::clone(data)),
            }
        };

        let candidates: Vec<String> = if pf1_lrt || pf5_lrt {
            for candidate in [&retry0, &retry1, &repeat0, &repeat1] {
                let folder = res_dir.join(candidate);
                let exists = table.contains_key(candidate) || folder.exists();
                let valid = table.contains_key(candidate) && loaded_map.contains_key(candidate);
                if (candidate == &repeat0 || candidate == &repeat1) && exists {
                    let item = (run.seed, run.setting.clone(), candidate.clone(), valid);
                    if pf1_lrt {
                        pf1_lrt_x1_runs.push(item);
                    } else {
                        pf5_lrt_x1_runs.push(item);
                    }
                }
                if let Some(data) = loaded_map.get(candidate) {
                    if data.checks.get("run_valid").and_then(|v| v.as_bool()) == Some(true) {
                        rejection_records.push(make_rec(candidate, data));
                    }
                }
            }
            vec![retry0.clone(), retry1.clone()]
        } else if blocks_with_repeats.contains(&key) {
            for candidate in &original_candidates {
                if let Some(data) = loaded_map.get(candidate) {
                    if data.checks.get("run_valid").and_then(|v| v.as_bool()) == Some(true) {
                        let mut rec = make_rec(candidate, data);
                        rec.run.exposure = "x0".to_string();
                        rejection_records.push(rec);
                    }
                }
            }
            score_candidate_ids(run, prefix, true)
        } else {
            score_candidate_ids(run, prefix, false)
        };

        let mut valid_candidates = Vec::new();
        for candidate in &candidates {
            if let Some(data) = loaded_map.get(candidate) {
                if data.checks.get("run_valid").and_then(|v| v.as_bool()) == Some(true) {
                    let rec = make_rec(candidate, data);
                    valid_candidates.push(rec.clone());
                    rejection_records.push(rec);
                }
            }
        }
        if valid_candidates.is_empty() {
            return Err(format!(
                "missing planned scored run {} or a valid replacement",
                run.id
            ));
        }
        let selected = valid_candidates.into_iter().next().unwrap();
        validate_run_env(run, &selected.data.as_ref().unwrap().env)?;
        records.push(selected);
    }

    let (mut rows, mut rejected, aa_reason) = score_values(&records, stage)?;
    if !rejection_records.is_empty() {
        merge_rejections(&mut rows, &mut rejected, &rejection_records, stage)?;
    }
    let result = choose(stage, &rows, &rejected, aa_reason.as_deref());
    let lrt_pf2_summary = lrt_pf2_exposure_summary(&records);
    let lrt_pf1_summary = lrt_pf1_exposure_summary(&records, &pf1_lrt_x1_runs);
    let lrt_pf5_summary = lrt_pf5_exposure_summary(&records, &pf5_lrt_x1_runs)?;
    let provenance = score_provenance(&records);
    let commits: Vec<String> = provenance["git_commits"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|v| v.as_str().map(|s| s.to_string()))
        .collect();

    let mut settings_json = Map::new();
    for (k, row) in &rows {
        settings_json.insert(k.clone(), row.to_json());
    }
    let mut runs_json = Vec::with_capacity(records.len());
    for rec in &records {
        runs_json.push(report_run(rec)?);
    }

    let out = json!({
        "stage": stage,
        "prefix": prefix,
        "settings": settings_json,
        "advanced": result.advanced,
        "choice": result.choice,
        "reason": result.reason,
        "runs": runs_json,
        "lrt_pf1_exposure": lrt_pf1_summary,
        "lrt_pf2_exposure": lrt_pf2_summary,
        "lrt_pf5_exposure": lrt_pf5_summary,
        "provenance": provenance,
    });

    fs::create_dir_all(&res_dir).map_err(|e| e.to_string())?;
    {
        let f = OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&scorepath)
            .map_err(|e| e.to_string())?;
        let mut w = BufWriter::with_capacity(64 * 1024, f);
        serde_json::to_writer_pretty(&mut w, &out).map_err(|e| e.to_string())?;
        w.write_all(b"\n").map_err(|e| e.to_string())?;
        w.flush().map_err(|e| e.to_string())?;
    }
    {
        let mut f = OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&mdpath)
            .map_err(|e| e.to_string())?;
        let md = render_markdown(
            stage,
            &rows,
            &result,
            &commits,
            &lrt_pf1_summary,
            &lrt_pf2_summary,
            &lrt_pf5_summary,
        );
        f.write_all(md.as_bytes()).map_err(|e| e.to_string())?;
    }

    Ok(out)
}

fn render_markdown(
    stage: &str,
    rows: &IndexMap<String, SettingScoreRow>,
    result: &ChooseResult,
    commits: &[String],
    lrt_pf1_summary: &Value,
    lrt_pf2_summary: &Value,
    lrt_pf5_summary: &Value,
) -> String {
    let mut out = String::new();
    out.push_str(&format!("# PB-50 {stage} score\n\n"));
    out.push_str("| Setting | F | R | J | J range | Rejections |\n|---|---:|---:|---:|---:|---|\n");
    for (setting, row) in rows {
        let rej_str = if row.rejections.is_empty() {
            "—".to_string()
        } else {
            row.rejections
                .iter()
                .map(|x| format!("{} {}", x.rule, x.run_id))
                .collect::<Vec<_>>()
                .join(", ")
        };
        out.push_str(&format!(
            "| {setting} | {} | {} | {} | {}–{} | {rej_str} |\n",
            fmt_6g(row.f),
            fmt_6g(row.r),
            fmt_6g(row.j),
            fmt_6g(row.j_min),
            fmt_6g(row.j_max),
        ));
    }
    if stage == "screening" {
        let adv = if result.advanced.is_empty() {
            "none".to_string()
        } else {
            result.advanced.join(", ")
        };
        out.push_str(&format!("\nAdvanced: {adv}\n"));
    } else {
        let ch = result.choice.as_deref().unwrap_or("none");
        let rsn = match &result.reason {
            Some(r) if !r.is_empty() => format!(" — {r}"),
            _ => String::new(),
        };
        out.push_str(&format!("\nChoice: {ch}{rsn}\n"));
    }
    let warning = provenance_warning(commits);
    if !warning.is_empty() {
        out.push_str(&format!("\n{warning}\n"));
    }

    let write_left_out_group = |out: &mut String, summary: &Value, with_x1: bool| {
        let groups = summary["left_out_groups"].as_array().unwrap();
        if groups.is_empty() {
            out.push_str("- none\n");
            return;
        }
        for group in groups {
            let runs_str = group["runs"]
                .as_array()
                .unwrap()
                .iter()
                .map(|run| {
                    let rec = run["fault_cleared_received"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|v| match v {
                            Value::Null => "None".to_string(),
                            other => other.to_string(),
                        })
                        .collect::<Vec<_>>()
                        .join(", ");
                    format!("{}=[{rec}]", run["setting"].as_str().unwrap())
                })
                .collect::<Vec<_>>()
                .join(", ");
            if with_x1 {
                let x1_str = group["x1_runs_not_used"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|run| {
                        let valid = if run["valid"].as_bool().unwrap_or(false) {
                            "valid"
                        } else {
                            "invalid"
                        };
                        format!("{} ({valid})", run["run_id"].as_str().unwrap())
                    })
                    .collect::<Vec<_>>()
                    .join(", ");
                let x1_disp = if x1_str.is_empty() { "none" } else { &x1_str };
                out.push_str(&format!(
                    "- ({}, {}, seed {}): {runs_str}; x1 not used: {x1_disp}\n",
                    group["scenario"].as_str().unwrap(),
                    group["policy"].as_str().unwrap(),
                    group["seed"],
                ));
            } else {
                out.push_str(&format!(
                    "- ({}, {}, seed {}): {runs_str}\n",
                    group["scenario"].as_str().unwrap(),
                    group["policy"].as_str().unwrap(),
                    group["seed"],
                ));
            }
        }
    };

    out.push_str(&format!(
        "\nPF1/lrt counted seeds: {}\n",
        lrt_pf1_summary["counted_seeds"]
    ));
    out.push_str("\nPF1/lrt groups left out of F:\n");
    write_left_out_group(&mut out, lrt_pf1_summary, true);

    out.push_str(&format!(
        "\nPF2/lrt counted seeds: {}\n",
        lrt_pf2_summary["counted_seeds"]
    ));
    out.push_str("\nPF2/lrt groups left out of F and R:\n");
    write_left_out_group(&mut out, lrt_pf2_summary, false);

    out.push_str(&format!(
        "\nPF5/lrt counted seeds: {}\n",
        lrt_pf5_summary["counted_seeds"]
    ));
    out.push_str("\nPF5/lrt groups with insufficient exposure, scored from x0:\n");
    write_left_out_group(&mut out, lrt_pf5_summary, true);

    out
}

#[derive(Parser)]
#[command(about = "Plan, run and score the PB-50 passive-health pilot.")]
struct Cli {
    #[arg(value_parser = ["plan", "run", "score"])]
    command: String,
    #[arg(value_parser = ["screening", "selection"])]
    stage: String,
    #[arg(long, default_value = "pb50")]
    prefix: String,
    #[arg(long, default_value = "results/pilot", value_parser = ["results/pilot", "results/raw"])]
    results: String,
    #[arg(long)]
    r#match: Option<String>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    if cli.command == "run" {
        crate::lablock::hold("pb50");
    }
    let root = find_repo_root();
    let res = match cli.command.as_str() {
        "plan" => {
            let mut advanced: Option<Vec<String>> = None;
            if cli.stage == "selection" {
                let score = PathBuf::from(&cli.results)
                    .join(format!("{}-screening-score.json", cli.prefix));
                let score = if score.is_absolute() {
                    score
                } else {
                    root.join(score)
                };
                if score.exists() {
                    let v: Value = match fs::read(&score)
                        .ok()
                        .and_then(|b| serde_json::from_slice(&b).ok())
                    {
                        Some(v) => v,
                        None => Value::Null,
                    };
                    advanced = v.get("advanced").and_then(|a| a.as_array()).map(|arr| {
                        arr.iter()
                            .filter_map(|x| x.as_str().map(|s| s.to_string()))
                            .collect()
                    });
                } else if let Ok(env_adv) = std::env::var("PB50_ADVANCED") {
                    if !env_adv.is_empty() {
                        advanced = Some(env_adv.split(',').map(|s| s.to_string()).collect());
                    }
                } else {
                    let all = all_settings();
                    advanced = Some(all[1..5].to_vec());
                }
            }
            match plan(&cli.stage, advanced.as_deref(), &cli.prefix) {
                Ok(runs) => {
                    for (i, r) in runs.iter().enumerate() {
                        println!("{}/{} {} {}", i + 1, runs.len(), r.id, r.faults);
                    }
                    println!("total: {} runs", runs.len());
                    Ok(())
                }
                Err(e) => Err(e),
            }
        }
        "run" => run_stage_with(
            &cli.stage,
            &root,
            &cli.results,
            &cli.prefix,
            cli.r#match.as_deref(),
            None,
            execute,
        ),
        _ => score_stage(&cli.stage, &root, &cli.results, &cli.prefix).map(|_| ()),
    };
    if let Err(e) = res {
        eprintln!("pb50: {e}");
        return 1;
    }
    0
}

pub fn check_prefix_re(s: &str) -> bool {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    let re = RE.get_or_init(|| Regex::new(r"^[a-z0-9][a-z0-9-]*$").unwrap());
    re.is_match(s)
}
