use clap::{Args, Parser, Subcommand};
use indexmap::IndexMap;
use regex::Regex;
use rust_decimal::prelude::ToPrimitive;
use rust_decimal::{Decimal, RoundingStrategy};
use serde_json::{json, Map, Value};
use std::collections::{HashMap, HashSet};
use std::fs::{self, OpenOptions};
use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::OnceLock;
use std::time::{Duration, Instant, SystemTime};

use crate::config_hash::config_hash;
use crate::pilot::{host_ready, wait_for_pilot};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;
use crate::runs::{parse_decimal, read_runs, RunRow};
use crate::shlex_util;

pub const RESULTS: &str = "results/pilot";
pub const CONFIG: &str = "config/pb50/proxy-f5-c2000.json";
pub const CLASSES: &[&str] = &["light", "cpu", "io"];
pub const FACTORS: &[&str] = &["0.1", "0.2", "0.5"];
pub const STAGES: &[&str] = &["pool", "one-worker", "idle", "knee", "reference", "lrt"];
pub const SECOND_CAPACITY: &str = "amend-capacity-second";
pub const SECOND_IDLE: &str = "idle-f";
pub const CAPACITY_START: i64 = 1100;
pub const FIXED_STAGES: &[&str] = &["idle", "reference", "lrt"];
pub const CPU_SECONDS: i64 = 120;
pub const CPU_COST_RATE: i64 = 150;
pub const CPU_CHECK_RATE: i64 = 1000;

pub fn target_url(target: &str) -> Option<&'static str> {
    match target {
        "pool" => Some("http://proxy:8080"),
        "worker1" => Some("http://worker1:8080"),
        _ => None,
    }
}

pub fn climbs_for(
    stage: &str,
) -> &'static [(&'static str, &'static str, &'static str, &'static str)] {
    match stage {
        "pool" => &[
            ("pool-light", "light", "pool", "none"),
            ("pool-e04", "e04", "pool", "none"),
        ],
        "one-worker" => &[
            ("worker-none", "e04", "worker1", "none"),
            ("worker-weak", "e04", "worker1", "a"),
        ],
        "knee" => &[("knee", "e04", "worker1", "none")],
        _ => &[],
    }
}

pub fn amend_climb_spec(stage: &str) -> Option<(&'static str, &'static str, i64)> {
    match stage {
        "amend-capacity" => Some(("knee", "worker1", CAPACITY_START)),
        "amend-pool" => Some(("pool-e04", "pool", 4000)),
        SECOND_CAPACITY => Some(("knee-f", "worker1", CAPACITY_START)),
        _ => None,
    }
}

fn attempt_line_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"^run_id=([a-z0-9-]+) rate=([0-9]+) duration=([0-9]+s) (PASS|FAIL)(?: .*)?$")
            .unwrap()
    })
}

fn load_reason_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(
            r"^(?:k6 exit code 99|dropped share exceeds 1% \([0-9]+ dropped, [0-9]+ attempts\)|generator CPU peak [0-9]+(?:\.[0-9]+)?(?:e[+-][0-9]+)?% exceeds [0-9]+%)$",
        )
        .unwrap()
    })
}

fn generator_cpu_reason_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"generator CPU peak [0-9]+(?:\.[0-9]+)?(?:e[+-][0-9]+)?% exceeds [0-9]+%")
            .unwrap()
    })
}

fn host_network_error_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"(?i)network is unreachable|no route to host|no such host").unwrap()
    })
}

pub fn validate_identifier(value: &str) -> Result<String, String> {
    let bytes = value.as_bytes();
    if !bytes.is_empty()
        && (bytes[0].is_ascii_lowercase() || bytes[0].is_ascii_digit())
        && bytes
            .iter()
            .all(|&b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    {
        Ok(value.to_string())
    } else {
        Err("expected [a-z0-9][a-z0-9-]*".to_string())
    }
}

pub fn nonneg_decimal(value: &str) -> Result<Decimal, String> {
    let result = parse_decimal(value)?;
    if result.is_sign_negative() {
        return Err(format!("expected a non-negative number, got {value}"));
    }
    Ok(result)
}

pub fn decimal_from_json_value(v: &Value) -> Option<Decimal> {
    let num = v.as_number()?;
    let s = num.to_string();
    parse_decimal(&s).ok()
}

pub fn round_half_up(value: Decimal, unit: &str) -> Result<Decimal, String> {
    if unit == "1E+1" {
        let scaled = value / Decimal::from(10);
        let rounded = scaled.round_dp_with_strategy(0, RoundingStrategy::MidpointAwayFromZero);
        return Ok(rounded * Decimal::from(10));
    }
    let dp = match unit {
        "1" => 0,
        "0.1" => 1,
        _ => return Err(format!("unsupported unit {unit}")),
    };
    Ok(value.round_dp_with_strategy(dp, RoundingStrategy::MidpointAwayFromZero))
}

pub fn dec_to_f64(d: Decimal) -> f64 {
    d.to_string().parse::<f64>().unwrap_or(0.0)
}

pub fn duration(rate: i64) -> i64 {
    let base = 60i64.max((10500 + rate - 1) / rate);
    10 * ((base + 9) / 10)
}

pub fn attempts_for(name: &str, step: &str, count: usize) -> Vec<String> {
    let first = format!("{name}-{step}");
    let mut out = vec![first.clone()];
    for attempt in 2..=count {
        out.push(format!("{first}-r{attempt}"));
    }
    out
}

#[derive(Clone, Debug)]
pub struct ClimbProgress {
    pub rate: i64,
    pub sustainable: i64,
    pub coarse_failure: i64,
    pub linear: bool,
}

impl Default for ClimbProgress {
    fn default() -> Self {
        Self {
            rate: 100,
            sustainable: 0,
            coarse_failure: 0,
            linear: false,
        }
    }
}

impl ClimbProgress {
    pub fn advance(&mut self, passed: bool) {
        if passed {
            self.sustainable = self.rate;
        }
        if self.linear {
            self.rate = if passed { self.rate + 100 } else { 0 };
            return;
        }
        if passed {
            if self.coarse_failure == 0 {
                self.rate += 1000;
                return;
            }
        } else if self.coarse_failure != 0 || self.sustainable == 0 {
            self.rate = 0;
            return;
        } else {
            self.coarse_failure = self.rate;
        }
        let fine_rate = self.sustainable + 100;
        self.rate = if fine_rate < self.coarse_failure {
            fine_rate
        } else {
            0
        };
    }
}

pub type EnvPairs = Vec<(String, String)>;

#[allow(clippy::too_many_arguments)]
pub fn pilot_env(
    name: &str,
    rate: &str,
    seconds: &str,
    mix: &str,
    target: &str,
    weak: &str,
    vus: i64,
    config: &str,
    seed: i64,
    policy: &str,
) -> EnvPairs {
    let dur = if seconds.ends_with('s') && !seconds.starts_with('<') {
        seconds.to_string()
    } else {
        format!("{seconds}s")
    };
    vec![
        ("RESULTS".to_string(), RESULTS.to_string()),
        ("SCENARIO".to_string(), name.to_string()),
        ("RATE".to_string(), rate.to_string()),
        ("DURATION".to_string(), dur),
        ("MIX".to_string(), mix.to_string()),
        (
            "TARGET".to_string(),
            target_url(target).unwrap().to_string(),
        ),
        ("WEAK".to_string(), weak.to_string()),
        ("VUS".to_string(), vus.to_string()),
        ("PROXY_CONFIG".to_string(), config.to_string()),
        (
            "WORKER_CONFIG".to_string(),
            "config/worker.json".to_string(),
        ),
        ("SEED".to_string(), seed.to_string()),
        ("POLICY".to_string(), policy.to_string()),
        ("WARMUP".to_string(), "30s".to_string()),
        ("MIN_SUCCESS".to_string(), "10000".to_string()),
        ("FAULTS".to_string(), String::new()),
        ("ASSIGNMENT_LOG".to_string(), "false".to_string()),
    ]
}

pub fn set_env_pair(env: &mut EnvPairs, key: &str, val: &str) {
    if let Some((_, v)) = env.iter_mut().find(|(k, _)| k == key) {
        *v = val.to_string();
    } else {
        env.push((key.to_string(), val.to_string()));
    }
}

pub fn get_env_pair<'a>(env: &'a [(String, String)], key: &str) -> Option<&'a str> {
    env.iter().find(|(k, _)| k == key).map(|(_, v)| v.as_str())
}

pub fn pilot_cmd(name: &str) -> Result<Vec<String>, String> {
    let pilot =
        std::env::var("PILOT_COMMAND").unwrap_or_else(|_| "experiments/pilot.sh".to_string());
    let mut parts = shlex_util::split(&pilot)?;
    parts.push(name.to_string());
    Ok(parts)
}

pub fn print_pilot(name: &str, env: &[(String, String)]) -> Result<(), String> {
    let mut tokens = Vec::with_capacity(env.len() + 2);
    for (key, value) in env {
        if key == "RATE" && value == "$LRT_RATE" {
            tokens.push("RATE=\"$LRT_RATE\"".to_string());
        } else {
            tokens.push(format!("{key}={}", shlex_util::quote(value)));
        }
    }
    let cmd = pilot_cmd(name)?;
    tokens.push(shlex_util::join(cmd.iter().map(|s| s.as_str())));
    println!("{}", tokens.join(" "));
    Ok(())
}

pub fn clean_commit(root: &Path) -> Result<String, String> {
    let status_out = Command::new("git")
        .args([
            "status",
            "--porcelain",
            "--untracked-files=all",
            "--",
            "cmd",
            "internal",
            "config",
            "deploy",
            "experiments",
            "rust",
            ":(exclude)rust/target",
            "go.mod",
            "go.sum",
        ])
        .current_dir(root)
        .output()
        .map_err(|e| e.to_string())?;
    if !status_out.status.success() {
        return Err(format!(
            "git status failed: {}",
            String::from_utf8_lossy(&status_out.stderr)
        ));
    }
    let status = String::from_utf8_lossy(&status_out.stdout);
    if !status.is_empty() {
        return Err(format!(
            "PB-24 requires clean run inputs:\n{}",
            status.trim_end()
        ));
    }
    let rev_out = Command::new("git")
        .args(["rev-parse", "HEAD"])
        .current_dir(root)
        .output()
        .map_err(|e| e.to_string())?;
    if !rev_out.status.success() {
        return Err(format!(
            "git rev-parse failed: {}",
            String::from_utf8_lossy(&rev_out.stderr)
        ));
    }
    Ok(String::from_utf8_lossy(&rev_out.stdout).trim().to_string())
}

pub fn wait_for_host() {
    loop {
        let (ready, reason) = host_ready();
        if ready {
            return;
        }
        println!("{reason}");
        let _ = std::io::stdout().flush();
        std::thread::sleep(Duration::from_secs(5));
    }
}

#[derive(Clone, Debug)]
pub struct Run {
    pub row: RunRow,
    pub env: Value,
    pub checks: Value,
}

impl Run {
    pub fn name(&self) -> &str {
        self.row
            .get("run_id")
            .and_then(|v| v.as_str())
            .unwrap_or("")
    }

    pub fn valid(&self) -> bool {
        self.row.get("run_valid").and_then(|v| v.as_str()) == Some("true")
    }

    pub fn invalid_reason(&self) -> &str {
        self.row
            .get("invalid_reason")
            .and_then(|v| v.as_str())
            .unwrap_or("")
    }

    pub fn class_stat(&self, cls: &str, field: &str) -> Result<Decimal, String> {
        let stats = self
            .checks
            .get("class_latency")
            .and_then(|v| v.as_object())
            .and_then(|m| m.get(cls))
            .and_then(|v| v.as_object())
            .ok_or_else(|| format!("{}: missing {cls} {field}", self.name()))?;
        let val = stats
            .get(field)
            .ok_or_else(|| format!("{}: missing {cls} {field}", self.name()))?;
        if !val.is_number() {
            return Err(format!(
                "{}: invalid {cls} {field}, expected a JSON number",
                self.name()
            ));
        }
        let d = decimal_from_json_value(val)
            .ok_or_else(|| format!("{}: invalid {cls} {field}", self.name()))?;
        if d.is_sign_negative() {
            return Err(format!("{}: invalid {cls} {field}", self.name()));
        }
        Ok(d)
    }

    pub fn check_load(&self, planned: &[(String, String)]) -> Result<(), String> {
        let fields = [
            ("RATE", "rate_per_s"),
            ("DURATION", "duration"),
            ("MIX", "mix"),
            ("TARGET", "target"),
            ("WEAK", "weak"),
            ("VUS", "vus"),
            ("PROXY_CONFIG", "proxy_config"),
            ("WORKER_CONFIG", "worker_config"),
            ("SEED", "seed"),
            ("POLICY", "policy"),
            ("WARMUP", "warmup"),
            ("MIN_SUCCESS", "min_success"),
            ("FAULTS", "faults"),
        ];
        let planned_scen = get_env_pair(planned, "SCENARIO").unwrap_or("");
        let env_scen = self.env.get("scenario").and_then(|v| v.as_str());
        let row_scen = self.row.get("scenario").and_then(|v| v.as_str());
        let load = self.env.get("load").and_then(|v| v.as_object());

        let mut mismatch = env_scen != Some(planned_scen) || row_scen != Some(planned_scen);
        if !mismatch {
            for (key, field) in fields {
                let expected = get_env_pair(planned, key).unwrap_or("");
                let got_str = match load.and_then(|m| m.get(field)) {
                    Some(Value::String(s)) => s.clone(),
                    Some(Value::Number(n)) => n.to_string(),
                    Some(Value::Bool(true)) => "True".to_string(),
                    Some(Value::Bool(false)) => "False".to_string(),
                    None | Some(Value::Null) => "None".to_string(),
                    Some(other) => other.to_string(),
                };
                if got_str != expected {
                    mismatch = true;
                    break;
                }
            }
        }
        if mismatch {
            return Err(format!(
                "{}: recorded load differs from the PB-24 command",
                self.name()
            ));
        }
        let planned_rate: i64 = get_env_pair(planned, "RATE")
            .and_then(|s| s.parse().ok())
            .unwrap_or(-1);
        if self.row.get("offered_rps").and_then(|v| v.as_int()) != Some(planned_rate) {
            return Err(format!(
                "{}: offered rate differs from the PB-24 command",
                self.name()
            ));
        }
        Ok(())
    }

    pub fn require_successes(
        &self,
        stage: &str,
    ) -> Result<Option<IndexMap<String, Decimal>>, String> {
        let successes = self.row.get("successes").and_then(|v| v.as_int());
        let attempts = self.row.get("attempts").and_then(|v| v.as_int());
        if !self.valid() || successes.is_none_or(|s| s < 10000) {
            return Err(format!(
                "{}: need a valid run with at least 10000 successes",
                self.name()
            ));
        }
        let mix = self
            .env
            .get("load")
            .and_then(|v| v.get("mix"))
            .and_then(|v| v.as_str())
            .unwrap_or("");
        let classes: Vec<&str> = if mix == "e04" {
            CLASSES.to_vec()
        } else {
            vec![mix]
        };
        let idle_p95 = if stage == "idle" {
            let mut m = IndexMap::new();
            for &cls in CLASSES {
                m.insert(cls.to_string(), self.class_stat(cls, "p95_ms")?);
            }
            Some(m)
        } else {
            None
        };
        for cls in classes {
            let count = self.class_stat(cls, "count")?;
            if stage == "reference" && count < Decimal::from(10000) {
                return Err(format!("{}: fewer than 10000 class successes", self.name()));
            }
            if count < Decimal::ONE {
                return Err(format!("{}: no successful {cls} requests", self.name()));
            }
        }
        let s = successes.unwrap();
        let a = attempts.unwrap_or(0);
        if a <= 0 || (s as i128) * 100 < (a as i128) * 99 {
            return Err(format!("{}: need at least 99% success", self.name()));
        }
        Ok(idle_p95)
    }

    pub fn generator_evidence(&self) -> Result<Value, String> {
        let peak_val = self
            .checks
            .get("generator_cpu_peak_pct")
            .cloned()
            .unwrap_or_else(|| Value::String("unavailable".to_string()));
        let limit_val = self
            .checks
            .get("generator_cpu_limit_pct")
            .cloned()
            .unwrap_or_else(|| Value::String("unavailable".to_string()));
        let workers_val = self
            .checks
            .get("worker_cpu_cores")
            .cloned()
            .unwrap_or_else(|| json!({}));

        if !workers_val.is_null()
            && workers_val.as_str() != Some("unavailable")
            && !workers_val.is_object()
        {
            return Err(format!(
                "{}: malformed CPU telemetry, expected a worker CPU mapping",
                self.name()
            ));
        }

        let check_cpu = |v: &Value| -> bool {
            if v.is_null() || v.as_str() == Some("unavailable") {
                return true;
            }
            v.is_number() && decimal_from_json_value(v).is_some()
        };
        let mut cpu_ok = check_cpu(&peak_val) && check_cpu(&limit_val);
        if cpu_ok {
            if let Some(obj) = workers_val.as_object() {
                cpu_ok = obj.values().all(check_cpu);
            }
        }
        if !cpu_ok {
            return Err(format!(
                "{}: malformed CPU telemetry, expected finite numbers",
                self.name()
            ));
        }

        let dropped = match self.row.get("dropped").and_then(|v| v.as_int()) {
            Some(d) => json!(d),
            None => Value::String("unavailable".to_string()),
        };
        Ok(json!({
            "run_id": self.name(),
            "invalid_reason": self.invalid_reason(),
            "generator_cpu_peak_pct": peak_val,
            "generator_cpu_limit_pct": limit_val,
            "dropped": dropped,
            "worker_cpu_cores": workers_val,
        }))
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum RecordsMode {
    Pb24,
    Pb25 {
        expected_ncpu: i64,
        expected_mem: i64,
    },
    Pb26 {
        expected_ncpu: i64,
        expected_mem: i64,
    },
}

type CachedRows = (
    Option<(SystemTime, u64)>,
    Vec<RunRow>,
    HashMap<String, Vec<usize>>,
);
type ClimbReplay = (i64, Vec<Run>, Vec<(Run, bool, bool)>);

pub struct Records {
    pub root: PathBuf,
    pub results: PathBuf,
    pub csv_path: PathBuf,
    pub commit: Option<String>,
    pub mode: RecordsMode,
    pub invalid: Vec<String>,
    cached_rows: Option<CachedRows>,
}

impl Records {
    pub fn new(root: PathBuf) -> Self {
        let results = root.join(RESULTS);
        let csv_path = results.join("runs.csv");
        Self {
            root,
            results,
            csv_path,
            commit: None,
            mode: RecordsMode::Pb24,
            invalid: Vec::new(),
            cached_rows: None,
        }
    }

    pub fn new_raw(root: PathBuf, mode: RecordsMode) -> Self {
        let results = root.join("results").join("raw");
        let csv_path = root.join("results").join("runs.csv");
        Self {
            root,
            results,
            csv_path,
            commit: None,
            mode,
            invalid: Vec::new(),
            cached_rows: None,
        }
    }

    pub fn invalidate_cache(&mut self) {
        self.cached_rows = None;
    }

    pub fn rows(&mut self) -> Result<&[RunRow], String> {
        let sig = fs::metadata(&self.csv_path)
            .ok()
            .and_then(|m| m.modified().ok().map(|t| (t, m.len())));
        let needs_reload = match &self.cached_rows {
            Some((prev_sig, _, _)) => *prev_sig != sig,
            None => true,
        };
        if needs_reload {
            let loaded = match read_runs(&self.csv_path) {
                Ok(r) => r,
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => Vec::new(),
                Err(e) => return Err(e.to_string()),
            };
            let mut index: HashMap<String, Vec<usize>> = HashMap::with_capacity(loaded.len());
            for (i, row) in loaded.iter().enumerate() {
                if let Some(id) = row.get("run_id").and_then(|v| v.as_str()) {
                    index.entry(id.to_string()).or_default().push(i);
                }
            }
            self.cached_rows = Some((sig, loaded, index));
        }
        Ok(&self.cached_rows.as_ref().unwrap().1)
    }

    fn rows_by_id(&mut self, name: &str) -> Result<Vec<RunRow>, String> {
        let _ = self.rows()?;
        let (_, all, index) = self.cached_rows.as_ref().unwrap();
        Ok(index
            .get(name)
            .map(|idxs| idxs.iter().map(|&i| all[i].clone()).collect())
            .unwrap_or_default())
    }

    pub fn read(
        &mut self,
        name: &str,
        planned: Option<&[(String, String)]>,
        config_hashes: Option<&mut HashMap<(String, String), String>>,
    ) -> Result<Run, String> {
        let folder = self.results.join(name);
        if !matches!(self.mode, RecordsMode::Pb24) {
            for file in ["env.json", "checks.json"] {
                let p = folder.join(file);
                if p.is_file() {
                    let v: Value =
                        serde_json::from_slice(&fs::read(&p).map_err(|e| e.to_string())?)
                            .map_err(|e| e.to_string())?;
                    if !v.is_object() {
                        return Err(format!("{name}: {file} is not a JSON object"));
                    }
                }
            }
        }

        let matching = self.rows_by_id(name)?;
        if matching.len() != 1 {
            return Err(format!(
                "{name}: expected one CSV row, found {}",
                matching.len()
            ));
        }
        let row = matching.into_iter().next().unwrap();
        let env: Value =
            serde_json::from_slice(&fs::read(folder.join("env.json")).map_err(|e| e.to_string())?)
                .map_err(|e| e.to_string())?;
        let checks: Value = serde_json::from_slice(
            &fs::read(folder.join("checks.json")).map_err(|e| e.to_string())?,
        )
        .map_err(|e| e.to_string())?;

        let commit = env.get("git_commit").and_then(|v| v.as_str());
        let load = env.get("load").and_then(|v| v.as_object());
        let row_valid_str = row.get("run_valid").and_then(|v| v.as_str());
        let row_valid_bool = match row_valid_str {
            Some("true") => Some(true),
            Some("false") => Some(false),
            _ => None,
        };
        let checks_valid = checks.get("run_valid").and_then(|v| v.as_bool());
        if env.get("name").and_then(|v| v.as_str()) != Some(name)
            || commit.is_none_or(|c| c.is_empty())
            || row.get("git_commit").and_then(|v| v.as_str()) != commit
            || row_valid_bool.is_none()
            || checks_valid != row_valid_bool
            || load.is_none()
        {
            return Err(format!("{name}: run record disagrees with runs.csv"));
        }
        let commit = commit.unwrap().to_string();
        let recorded_hash = env.get("config_hash").and_then(|v| v.as_str());
        if recorded_hash.is_none()
            || row.get("config_hash").and_then(|v| v.as_str()) != recorded_hash
        {
            return Err(format!(
                "{name}: config_hash in env.json disagrees with runs.csv"
            ));
        }
        let recorded_hash = recorded_hash.unwrap().to_string();

        if self.commit.is_none() {
            self.commit = Some(commit.clone());
        }
        if self.commit.as_deref() != Some(&commit) {
            return Err(format!(
                "{name}: git_commit {commit} differs from {}",
                self.commit.as_deref().unwrap_or("")
            ));
        }
        let run = Run {
            row: row.clone(),
            env: env.clone(),
            checks: checks.clone(),
        };
        if let Some(p) = planned {
            run.check_load(p)?;
        }
        let load_map = load.unwrap();
        let load_seed = match load_map.get("seed") {
            Some(Value::String(s)) => s.clone(),
            Some(Value::Number(n)) => n.to_string(),
            None | Some(Value::Null) => "None".to_string(),
            Some(other) => other.to_string(),
        };
        let load_policy = load_map.get("policy").and_then(|v| v.as_str());
        if row.get("seed").and_then(|v| v.as_str()) != Some(&load_seed)
            || row.get("policy").and_then(|v| v.as_str()) != load_policy
        {
            return Err(format!(
                "{name}: run record disagrees with runs.csv on seed or policy"
            ));
        }
        if let Some(hashes) = config_hashes {
            let proxy_cfg = load_map
                .get("proxy_config")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let worker_cfg = load_map
                .get("worker_config")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let key = (proxy_cfg.to_string(), worker_cfg.to_string());
            if !hashes.contains_key(&key) {
                let h = config_hash(&self.root, &key.0, &key.1)?;
                hashes.insert(key.clone(), h);
            }
            if recorded_hash != hashes[&key] {
                return Err(format!(
                    "{name}: recorded config_hash differs from current config for {}, {}",
                    key.0, key.1
                ));
            }
        }

        match self.mode {
            RecordsMode::Pb24 => {}
            RecordsMode::Pb25 {
                expected_ncpu,
                expected_mem,
            }
            | RecordsMode::Pb26 {
                expected_ncpu,
                expected_mem,
            } => {
                let docker = env.get("docker");
                let ok = docker.and_then(|d| d.as_object()).is_some_and(|m| {
                    m.get("ncpu").and_then(|v| v.as_i64()) == Some(expected_ncpu)
                        && m.get("mem_total_bytes").and_then(|v| v.as_i64()) == Some(expected_mem)
                });
                if !ok {
                    return Err(format!(
                        "{name}: env.json docker is {}, need ncpu {expected_ncpu} and mem_total_bytes {expected_mem}",
                        docker.map(|d| d.to_string()).unwrap_or_else(|| "None".to_string())
                    ));
                }
                if matches!(self.mode, RecordsMode::Pb26 { .. }) {
                    if let Some(p) = planned {
                        let high = load_map.get("high_rate_per_s").and_then(|v| v.as_i64());
                        let expected_high = get_env_pair(p, "HIGH_RATE")
                            .filter(|s| !s.is_empty())
                            .and_then(|s| s.parse::<i64>().ok());
                        if high != expected_high {
                            return Err(format!(
                                "{name}: env.json high_rate_per_s {high:?} differs from the plan"
                            ));
                        }
                    }
                }
            }
        }
        Ok(run)
    }

    pub fn existing_run(
        &mut self,
        names: &[String],
        climbs: &[String],
        attempt_count: usize,
    ) -> Result<Option<String>, String> {
        let mut paths: HashSet<String> = HashSet::new();
        let mut stems: HashSet<String> = HashSet::new();
        if self.results.is_dir() {
            for entry in fs::read_dir(&self.results).map_err(|e| e.to_string())? {
                let entry = entry.map_err(|e| e.to_string())?;
                let fname = entry.file_name().to_string_lossy().into_owned();
                if let Some((stem, _)) = fname.split_once('.') {
                    stems.insert(stem.to_string());
                } else {
                    stems.insert(fname.clone());
                }
                paths.insert(fname);
            }
        }
        let row_ids: HashSet<String> = self
            .rows()?
            .iter()
            .filter_map(|r| {
                r.get("run_id")
                    .and_then(|v| v.as_str())
                    .map(|s| s.to_string())
            })
            .collect();
        let mut taken = paths;
        taken.extend(row_ids);
        for name in names {
            if taken.contains(name) {
                return Ok(Some(format!("run {name}")));
            }
        }
        for name in climbs {
            let pat = format!(
                r"^{}-(?:[0-9]+(?:-r[2-{attempt_count}])?|climb\.log)$",
                regex::escape(name)
            );
            let re = Regex::new(&pat).unwrap();
            if taken.iter().any(|entry| re.is_match(entry)) {
                return Ok(Some(format!("climb or run for {name}")));
            }
        }
        if !matches!(self.mode, RecordsMode::Pb24) {
            for name in names {
                if stems.contains(name) {
                    return Ok(Some(format!("run {name}")));
                }
            }
        }
        Ok(None)
    }

    pub fn refuse_existing(
        &mut self,
        names: &[String],
        climbs: &[String],
        attempt_count: usize,
    ) -> Result<(), String> {
        if let Some(existing) = self.existing_run(names, climbs, attempt_count)? {
            return Err(format!("refusing existing {existing}"));
        }
        Ok(())
    }

    pub fn pilot(&mut self, name: &str, env: &[(String, String)]) -> Result<Run, String> {
        self.refuse_existing(&[name.to_string()], &[], 3)?;
        wait_for_host();
        if !matches!(self.mode, RecordsMode::Pb24) {
            check_docker(name)?;
        }
        if clean_commit(&self.root)?.as_str() != self.commit.as_deref().unwrap_or("") {
            return Err(format!("{name}: git_commit changed during stage"));
        }
        let mut child_env: HashMap<String, String> = std::env::vars().collect();
        for (k, v) in env {
            child_env.insert(k.clone(), v.clone());
        }
        let cmd = pilot_cmd(name)?;
        let (result, interrupted) =
            wait_for_pilot(&cmd, &self.root, &child_env, None, false).map_err(|e| e.to_string())?;
        if let Some(sig) = interrupted {
            if sig == libc::SIGINT {
                std::process::exit(130);
            }
            std::process::exit(128 + sig);
        }
        if matches!(result, 129 | 130 | 143) {
            std::process::exit(result);
        }
        if result < 0 {
            std::process::exit(128 - result);
        }
        self.invalidate_cache();
        let run = self.read(name, Some(env), None)?;
        if !matches!(self.mode, RecordsMode::Pb24) {
            if !run.valid() {
                self.invalid
                    .push(format!("{name}: {}", run.invalid_reason()));
                if result == 0 {
                    return Err(format!("{name}: pilot exited 0 despite an invalid record"));
                }
            }
        } else if result != 0 && run.valid() {
            return Err(format!(
                "{name}: pilot exited {result} despite a valid record"
            ));
        }
        Ok(run)
    }
}

pub const DOCKER: &str = "8 8322383872";
pub const NCPU_CONST: i64 = 8;
pub const MEM_TOTAL_CONST: i64 = 8_322_383_872;
pub const DOCKER_TIMEOUT_SECS: u64 = 10;

pub fn check_docker(name: &str) -> Result<(), String> {
    let mut child = Command::new("docker")
        .args(["info", "--format", "{{.NCPU}} {{.MemTotal}}"])
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit())
        .spawn()
        .map_err(|e| e.to_string())?;
    let deadline = Instant::now() + Duration::from_secs(DOCKER_TIMEOUT_SECS);
    loop {
        match child.try_wait().map_err(|e| e.to_string())? {
            Some(status) => {
                if !status.success() {
                    return Err(format!("docker info exited with {status}"));
                }
                let mut stdout = String::new();
                if let Some(mut pipe) = child.stdout.take() {
                    std::io::Read::read_to_string(&mut pipe, &mut stdout)
                        .map_err(|e| e.to_string())?;
                }
                let found = stdout.trim().to_string();
                if found != DOCKER {
                    return Err(format!(
                        "stopped before {name}: Docker reports NCPU and MemTotal '{found}', need '{DOCKER}' (8 CPUs, 8 GiB)"
                    ));
                }
                return Ok(());
            }
            None => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err(format!(
                        "stopped before {name}: docker info did not answer in {DOCKER_TIMEOUT_SECS} s"
                    ));
                }
                std::thread::sleep(Duration::from_millis(20));
            }
        }
    }
}

pub fn verdict(
    run: &Run,
    idle: Option<&IndexMap<String, Decimal>>,
) -> Result<(Vec<String>, Vec<String>), String> {
    let mut labels = Vec::new();
    if !run.valid() {
        labels.push(format!("invalid: {}", run.invalid_reason()));
    }
    let a = run.row.get("attempts").and_then(|v| v.as_int());
    let s = run.row.get("successes").and_then(|v| v.as_int());
    match (a, s) {
        (Some(a), Some(s)) => {
            if s < 10000 {
                labels.push("successes below 10000".to_string());
            }
            if a <= 0 || (s as i128) * 100 < (a as i128) * 99 {
                labels.push("success share below 99%".to_string());
            }
        }
        _ => labels.push("successes/attempts unavailable".to_string()),
    }
    let mut knee = Vec::new();
    if let Some(idle_map) = idle {
        if run.valid() {
            for (cls, &limit) in idle_map {
                let p95 = run.class_stat(cls, "p95_ms")?;
                let two_limit = Decimal::from(2) * limit;
                if p95 > two_limit {
                    knee.push(format!(
                        "{cls} p95 {p95} ms exceeds twice idle ({two_limit} ms)"
                    ));
                }
            }
        }
    }
    Ok((labels, knee))
}

pub fn require_load_failures(records: &Records, name: &str, runs: &[Run]) -> Result<(), String> {
    let mut non_load = Vec::new();
    for run in runs {
        if !run.valid()
            && !run
                .invalid_reason()
                .split("; ")
                .all(|r| load_reason_re().is_match(r))
        {
            non_load.push(format!("{}: {}", run.name(), run.invalid_reason()));
        }
        let k6_path = records.results.join(run.name()).join("k6.log");
        match fs::File::open(&k6_path) {
            Ok(file) => {
                let mut reader = BufReader::new(file);
                let mut buf = Vec::new();
                while reader.read_until(b'\n', &mut buf).unwrap_or(0) > 0 {
                    let line = String::from_utf8_lossy(&buf);
                    if let Some(m) = host_network_error_re().find(&line) {
                        non_load.push(format!(
                            "{}: host network error ({})",
                            run.name(),
                            m.as_str()
                        ));
                        break;
                    }
                    buf.clear();
                }
            }
            Err(e) => {
                let msg = e.to_string();
                let short = msg.split(" (os error").next().unwrap_or(&msg);
                non_load.push(format!("{}: could not read k6.log ({short})", run.name()));
            }
        }
    }
    if !non_load.is_empty() {
        return Err(format!(
            "{name}: rerun under a new name after non-load failures in the final step: {}",
            non_load.join("; ")
        ));
    }
    Ok(())
}

#[allow(clippy::too_many_arguments)]
pub fn climb(
    records: &mut Records,
    name: &str,
    mix: &str,
    target: &str,
    weak: &str,
    vus: i64,
    config: &str,
    idle: Option<&IndexMap<String, Decimal>>,
    dry_run: bool,
    idle_name: Option<&str>,
    start_rate: Option<i64>,
) -> Result<(), String> {
    let mut progress = match start_rate {
        Some(sr) => ClimbProgress {
            rate: sr,
            linear: true,
            ..Default::default()
        },
        None => ClimbProgress::default(),
    };
    if dry_run {
        if progress.linear {
            let sr = start_rate.unwrap();
            println!(
                "# Start at {sr} requests/s and add 100 until a step fails. \
                 After a first-attempt failure, run both retries and require two passes."
            );
            let dur = duration(sr).to_string();
            let rate_s = sr.to_string();
            print_pilot(
                &attempts_for(name, &rate_s, 3)[0],
                &pilot_env(name, &rate_s, &dur, mix, target, weak, vus, config, 1, "rr"),
            )?;
        } else {
            println!(
                "# Start at 100 requests/s and add 1000 until a step fails; then add 100 from the last pass, \
                 below the failed coarse rate. After a first-attempt failure, run both retries."
            );
            print_pilot(
                &format!("{name}-<rate>[-r2|-r3]"),
                &pilot_env(
                    name,
                    "<rate>",
                    "<measured-seconds>",
                    mix,
                    target,
                    weak,
                    vus,
                    config,
                    1,
                    "rr",
                ),
            )?;
        }
        return Ok(());
    }

    records.refuse_existing(&[], &[name.to_string()], 3)?;
    fs::create_dir_all(&records.results).map_err(|e| e.to_string())?;
    let mut log = OpenOptions::new()
        .write(true)
        .create_new(true)
        .open(records.results.join(format!("{name}-climb.log")))
        .map_err(|e| e.to_string())?;
    let mut emit = |line: &str| {
        println!("{line}");
        let _ = std::io::stdout().flush();
        let _ = writeln!(log, "{line}");
        let _ = log.flush();
    };

    emit(
        "Pass criterion: valid, >=10000 successes, >=99% success, and within any idle P95 limits.",
    );
    if let Some(idn) = idle_name {
        emit(&format!("idle_run={idn}"));
    }
    let mut final_runs: Vec<Run> = Vec::new();
    while progress.rate != 0 {
        let rate = progress.rate;
        let seconds = duration(rate);
        let rate_s = rate.to_string();
        let sec_s = seconds.to_string();
        let env = pilot_env(
            name, &rate_s, &sec_s, mix, target, weak, vus, config, 1, "rr",
        );
        let mut passes = 0usize;
        let mut runs = Vec::new();
        let mut last_idx = 0usize;
        for (index, attempt) in attempts_for(name, &rate_s, 3).into_iter().enumerate() {
            last_idx = index;
            let res = (|| -> Result<(Run, Vec<String>, Vec<String>), String> {
                let run = records.pilot(&attempt, &env)?;
                let (base, knee) = verdict(&run, idle)?;
                Ok((run, base, knee))
            })();
            let (run, base, knee) = match res {
                Ok(v) => v,
                Err(err) => {
                    emit(&format!(
                        "run_id={attempt} rate={rate} duration={seconds}s ERROR {err}"
                    ));
                    emit("sustainable_rate=unavailable");
                    return Err(err);
                }
            };
            runs.push(run);
            let passed_this = base.is_empty() && knee.is_empty();
            let result_str = if passed_this { "PASS" } else { "FAIL" };
            if passed_this {
                passes += 1;
            }
            let mut joined = base;
            joined.extend(knee);
            let reasons = if joined.is_empty() {
                "criteria met".to_string()
            } else {
                joined.join("; ")
            };
            emit(&format!(
                "run_id={attempt} rate={rate} duration={seconds}s {result_str} {reasons}"
            ));
            if index == 0 && passes > 0 {
                break;
            }
        }
        let passed = passes >= if last_idx == 0 { 1 } else { 2 };
        if !passed {
            final_runs = runs;
        }
        progress.advance(passed);
    }
    if let Err(e) = require_load_failures(records, name, &final_runs) {
        emit("sustainable_rate=unavailable");
        return Err(e);
    }
    let sust = if progress.sustainable != 0 {
        progress.sustainable.to_string()
    } else {
        "none".to_string()
    };
    emit(&format!("sustainable_rate={sust}"));
    Ok(())
}

pub fn climb_command(
    name: &str,
    mix: &str,
    target: &str,
    weak: &str,
    vus: i64,
    idle_run_id: Option<&str>,
) -> Vec<String> {
    let mut args = vec![
        "experiments/climb.sh".to_string(),
        name.to_string(),
        "pb24".to_string(),
        "--mix".to_string(),
        mix.to_string(),
        "--target".to_string(),
        target.to_string(),
        "--weak".to_string(),
        weak.to_string(),
        "--vus".to_string(),
        vus.to_string(),
        "--proxy-config".to_string(),
        CONFIG.to_string(),
    ];
    if let Some(idn) = idle_run_id {
        args.push("--idle-run".to_string());
        args.push(idn.to_string());
    }
    args
}

pub fn idle_run(
    records: &mut Records,
    prefix: &str,
    config_hashes: Option<&mut HashMap<(String, String), String>>,
) -> Result<(Run, IndexMap<String, Decimal>), String> {
    let name = format!("{prefix}-idle");
    let dur = duration(20).to_string();
    let env = pilot_env(
        &name, "20", &dur, "e04", "worker1", "none", 50, CONFIG, 1, "rr",
    );
    let run = records.read(&name, Some(&env), config_hashes)?;
    let idle = run.require_successes("idle")?.unwrap();
    Ok((run, idle))
}

#[allow(clippy::too_many_arguments, clippy::type_complexity)]
pub fn replay_climb(
    records: &mut Records,
    name: &str,
    mix: &str,
    target: &str,
    weak: &str,
    idle: Option<&IndexMap<String, Decimal>>,
    idle_name: Option<&str>,
    mut config_hashes: Option<&mut HashMap<(String, String), String>>,
    start_rate: Option<i64>,
) -> Result<(i64, Vec<Run>, Vec<(Run, bool, bool)>), String> {
    let log_text = fs::read_to_string(records.results.join(format!("{name}-climb.log")))
        .map_err(|e| e.to_string())?;
    let log: Vec<&str> = log_text.lines().collect();
    if let Some(idn) = idle_name {
        let recorded: Vec<&str> = log
            .iter()
            .copied()
            .filter(|l| l.starts_with("idle_run="))
            .collect();
        let expected = format!("idle_run={idn}");
        if recorded != [expected.as_str()] {
            return Err(format!("{name}: climb log must record idle_run={idn}"));
        }
    }
    let mut steps: Vec<(i64, Vec<(Run, bool, bool)>)> = Vec::new();
    let vus = if target == "pool" && start_rate.is_none() {
        50
    } else {
        200
    };
    for &line in &log {
        if !line.starts_with("run_id=") {
            continue;
        }
        let Some(caps) = attempt_line_re().captures(line) else {
            return Err(format!("{name}: incomplete or malformed climb log"));
        };
        let attempt = caps.get(1).unwrap().as_str();
        let rate: i64 = caps
            .get(2)
            .unwrap()
            .as_str()
            .parse()
            .map_err(|_| format!("{name}: malformed rate"))?;
        let seconds = caps.get(3).unwrap().as_str();
        let status = caps.get(4).unwrap().as_str();
        let expected_dur = duration(rate);
        if rate == 0 || seconds != format!("{expected_dur}s") {
            return Err(format!("{attempt}: unexpected duration in climb log"));
        }
        if steps.last().is_none_or(|(r, _)| *r != rate) {
            steps.push((rate, Vec::new()));
        }
        let entries = &mut steps.last_mut().unwrap().1;
        let ids = attempts_for(name, &rate.to_string(), 3);
        if entries.len() >= ids.len() || attempt != ids[entries.len()] {
            return Err(format!("{name}: out-of-order attempt {attempt}"));
        }
        let rate_s = rate.to_string();
        let dur_s = expected_dur.to_string();
        let env = pilot_env(
            name, &rate_s, &dur_s, mix, target, weak, vus, CONFIG, 1, "rr",
        );
        let run = records.read(attempt, Some(&env), config_hashes.as_deref_mut())?;
        let (base, knee) = verdict(&run, idle)?;
        let passed = base.is_empty() && knee.is_empty();
        if passed != (status == "PASS") {
            return Err(format!(
                "{attempt}: run record disagrees with climb verdict"
            ));
        }
        entries.push((run, passed, !knee.is_empty()));
    }

    let mut progress = match start_rate {
        Some(sr) => ClimbProgress {
            rate: sr,
            linear: true,
            ..Default::default()
        },
        None => ClimbProgress::default(),
    };
    let mut passing: Vec<Run> = Vec::new();
    let mut final_entries: Vec<(Run, bool, bool)> = Vec::new();
    if steps.is_empty() {
        return Err(format!("{name}: no recorded climb attempts"));
    }
    for (rate, entries) in steps {
        let expected_len = if entries[0].1 { 1 } else { 3 };
        if rate != progress.rate || entries.len() != expected_len {
            return Err(format!("{name}: incomplete climb at {rate} requests/s"));
        }
        let successes: Vec<Run> = entries
            .iter()
            .filter(|(_, p, _)| *p)
            .map(|(r, _, _)| r.clone())
            .collect();
        let passed = successes.len() >= if entries.len() == 1 { 1 } else { 2 };
        if passed {
            passing = successes;
        } else {
            final_entries = entries;
        }
        progress.advance(passed);
    }
    if progress.rate != 0 {
        return Err(format!(
            "{name}: incomplete climb, expected {} requests/s",
            progress.rate
        ));
    }
    let final_runs: Vec<Run> = final_entries.iter().map(|(r, _, _)| r.clone()).collect();
    require_load_failures(records, name, &final_runs)?;
    let sust = if progress.sustainable != 0 {
        progress.sustainable.to_string()
    } else {
        "none".to_string()
    };
    if log.last().copied() != Some(format!("sustainable_rate={sust}").as_str()) {
        return Err(format!("{name}: missing or inconsistent sustainable_rate"));
    }
    Ok((progress.sustainable, passing, final_entries))
}

pub fn needs_saturation_decision(run: &Run, knee: bool) -> bool {
    let drops = run.row.get("dropped").and_then(|v| v.as_int());
    let attempts = run.row.get("attempts").and_then(|v| v.as_int());
    matches!(drops, Some(d) if d > 0)
        && (!knee || matches!(attempts, Some(a) if (99 * (drops.unwrap() as i128)) > (a as i128)))
}

pub fn e05_saturated(sample: &Value, worker_limit: Decimal, workers: &[&str]) -> bool {
    let cores = sample.get("worker_cpu_cores").and_then(|v| v.as_object());
    let mut readings = Vec::with_capacity(workers.len());
    for &w in workers {
        let val = cores
            .and_then(|m| m.get(w))
            .and_then(decimal_from_json_value);
        let Some(v) = val else {
            return false;
        };
        readings.push(v);
    }
    let Some(peak) = sample
        .get("generator_cpu_peak_pct")
        .and_then(decimal_from_json_value)
    else {
        return false;
    };
    let Some(limit) = sample
        .get("generator_cpu_limit_pct")
        .and_then(decimal_from_json_value)
    else {
        return false;
    };
    let threshold = Decimal::new(95, 2) * worker_limit;
    readings.iter().all(|&w| w >= threshold) && peak >= Decimal::ZERO && peak <= limit
}

pub fn usable_climb(
    name: &str,
    replay: (i64, Vec<Run>, Vec<(Run, bool, bool)>),
    judgments: &HashMap<String, String>,
    pool: bool,
    worker_limit: Option<Decimal>,
) -> Result<Value, String> {
    let (rate, passing, end) = replay;
    let mut failed = Vec::new();
    for (run, passed, _) in &end {
        if !passed {
            match run.generator_evidence() {
                Ok(ev) => failed.push(ev),
                Err(e) => return Err(format!("{name}: {rate} requests/s is a lower bound. {e}")),
            }
        }
    }
    let evidence = serde_json::to_string(&failed).unwrap();
    let over_limit = failed.iter().any(|sample| {
        matches!(
            (
                sample.get("generator_cpu_peak_pct").and_then(decimal_from_json_value),
                sample.get("generator_cpu_limit_pct").and_then(decimal_from_json_value)
            ),
            (Some(p), Some(l)) if p > l
        )
    });
    if let Some(wl) = worker_limit {
        if !failed.iter().all(|s| e05_saturated(s, wl, &["worker1"])) {
            return Err(format!(
                "{name}: {rate} requests/s is a lower bound; each final-step failure needs \
                 worker1 CPU >= {} cores and generator CPU within its limit. \
                 No E05 load derived. {evidence}",
                Decimal::new(95, 2) * wl
            ));
        }
    }
    let dropped = !pool
        && worker_limit.is_none()
        && end
            .iter()
            .any(|(run, passed, knee)| !passed && needs_saturation_decision(run, *knee));
    let decision = if pool || worker_limit.is_some() {
        None
    } else {
        judgments.get(name).cloned()
    };
    if over_limit || (dropped && decision.as_deref() == Some("unsaturated")) {
        return Err(format!(
            "{name}: {rate} requests/s is a lower bound; generator limited. {evidence}"
        ));
    }
    if dropped && decision.is_none() {
        return Err(format!(
            "{name}: {rate} requests/s is a lower bound pending owner saturation decision; \
             supply --saturation {name}=saturated|unsaturated. {evidence}"
        ));
    }
    if rate == 0 {
        return Err(format!("{name}: no sustainable rate; {evidence}"));
    }
    Ok(json!({
        "rate_rps": rate,
        "runs": passing.iter().map(|r| r.name().to_string()).collect::<Vec<_>>(),
        "terminal_failures": failed,
        "owner_saturation_decision": decision,
    }))
}

pub fn fixed_stage(
    stage: &str,
    prefix: &str,
    sweep_rate: Option<&str>,
    idle_suffix: &str,
) -> Vec<(String, EnvPairs)> {
    let mut out = Vec::new();
    if stage == "idle" {
        let name = format!("{prefix}-{idle_suffix}");
        let dur = duration(20).to_string();
        out.push((
            name.clone(),
            pilot_env(
                &name, "20", &dur, "e04", "worker1", "none", 50, CONFIG, 1, "rr",
            ),
        ));
    } else if stage == "reference" {
        let dur = duration(20).to_string();
        for &cls in CLASSES {
            let name = format!("{prefix}-reference-{cls}");
            out.push((
                name.clone(),
                pilot_env(&name, "20", &dur, cls, "pool", "none", 50, CONFIG, 1, "rr"),
            ));
        }
    } else if stage == "lrt" {
        let sr = sweep_rate.unwrap_or("");
        for seed in 1u64..=5 {
            let mut order: Vec<&str> = FACTORS.to_vec();
            PyRandom::from_u64(seed).shuffle(&mut order);
            for factor in order {
                let last_ch = factor.chars().last().unwrap();
                let name = format!("{prefix}-lrt-a{last_ch}-s{seed}");
                let cfg = format!("config/pb24/proxy-lrt-{factor}.json");
                out.push((
                    name.clone(),
                    pilot_env(
                        &name,
                        sr,
                        "60",
                        "e04",
                        "pool",
                        "none",
                        200,
                        &cfg,
                        seed as i64,
                        "lrt",
                    ),
                ));
            }
        }
    }
    out
}

pub fn prefix_overrides(
    items: &[String],
    choices: &[&str],
    flag: &str,
) -> Result<HashMap<String, String>, String> {
    let mut overrides = HashMap::new();
    for item in items {
        let (name, replacement) = item.split_once('=').unwrap_or((item.as_str(), ""));
        if !choices.contains(&name)
            || overrides.contains_key(name)
            || validate_identifier(replacement).is_err()
        {
            return Err(format!(
                "use --{flag}-prefix {}=PREFIX once per known {flag}",
                flag.to_uppercase()
            ));
        }
        overrides.insert(name.to_string(), replacement.to_string());
    }
    Ok(overrides)
}

pub fn climb_names(prefix: &str, items: &[String]) -> Result<HashMap<String, String>, String> {
    let mut suffixes = Vec::new();
    for &st in &["pool", "one-worker", "knee"] {
        for &(suffix, _, _, _) in climbs_for(st) {
            suffixes.push(suffix);
        }
    }
    let overrides = prefix_overrides(items, &suffixes, "climb")?;
    let mut map = HashMap::new();
    for suffix in suffixes {
        let p = overrides.get(suffix).map(|s| s.as_str()).unwrap_or(prefix);
        map.insert(suffix.to_string(), format!("{p}-{suffix}"));
    }
    Ok(map)
}

pub fn require_campaign_commit(
    records: &mut Records,
    scenarios: &HashSet<String>,
) -> Result<(), String> {
    let commit = clean_commit(&records.root)?;
    records.commit = Some(commit.clone());
    for row in records.rows()? {
        let scen = row.get("scenario").and_then(|v| v.as_str()).unwrap_or("");
        if scenarios.contains(scen) {
            let row_commit = row.get("git_commit").and_then(|v| v.as_str()).unwrap_or("");
            if row_commit != commit {
                let id = row.get("run_id").and_then(|v| v.as_str()).unwrap_or("");
                return Err(format!(
                    "{id}: git_commit differs from this stage's {commit}"
                ));
            }
        }
    }
    Ok(())
}

pub fn pool_e04(
    records: &mut Records,
    name: &str,
    judgments: &HashMap<String, String>,
) -> Result<i64, String> {
    let rep = replay_climb(records, name, "e04", "pool", "none", None, None, None, None)?;
    let rate = usable_climb(name, rep, judgments, true, None)?;
    Ok(rate["rate_rps"].as_i64().unwrap() / 4)
}

pub fn run_stage(
    records: &mut Records,
    stage: &str,
    prefix: &str,
    judgments: &HashMap<String, String>,
    dry_run: bool,
    names: Option<HashMap<String, String>>,
    stage_prefixes: Option<&HashMap<String, String>>,
) -> Result<(), String> {
    if amend_climb_spec(stage).is_some() {
        return run_amend_stage(records, stage, prefix, dry_run);
    }
    let names = match names {
        Some(n) => n,
        None => climb_names(prefix, &[])?,
    };
    let mut prefixes: HashMap<String, String> = FIXED_STAGES
        .iter()
        .map(|&s| (s.to_string(), prefix.to_string()))
        .collect();
    if let Some(sp) = stage_prefixes {
        for (k, v) in sp {
            prefixes.insert(k.clone(), v.clone());
        }
    }
    let stages: Vec<&str> = if stage == "all" {
        STAGES.to_vec()
    } else {
        vec![stage]
    };

    if !dry_run {
        let mut scenario_names: HashSet<String> = HashSet::new();
        for (s, chosen) in &prefixes {
            for (name, _) in fixed_stage(s, chosen, None, "idle") {
                scenario_names.insert(name);
            }
        }
        for v in names.values() {
            scenario_names.insert(v.clone());
        }
        require_campaign_commit(records, &scenario_names)?;
        let mut fixed = Vec::new();
        for &s in &stages {
            if let Some(chosen) = prefixes.get(s) {
                for (name, _) in fixed_stage(s, chosen, None, "idle") {
                    fixed.push(name);
                }
            }
        }
        let mut climbs = Vec::new();
        for &s in &stages {
            for &(suffix, _, _, _) in climbs_for(s) {
                climbs.push(names[suffix].clone());
            }
        }
        records.refuse_existing(&fixed, &climbs, 3)?;
    }

    for s in stages {
        let stage_climbs = climbs_for(s);
        if !stage_climbs.is_empty() {
            for &(suffix, mix, target, weak) in stage_climbs {
                let name = &names[suffix];
                let vus = if target == "pool" { 50 } else { 200 };
                let idle_name = if s == "knee" {
                    Some(format!("{}-idle", prefixes["idle"]))
                } else {
                    None
                };
                let args = climb_command(name, mix, target, weak, vus, idle_name.as_deref());
                if dry_run {
                    println!("{}", shlex_util::join(args.iter().map(|x| x.as_str())));
                    climb(
                        records, name, mix, target, weak, vus, CONFIG, None, true, None, None,
                    )?;
                } else {
                    if clean_commit(&records.root)?.as_str()
                        != records.commit.as_deref().unwrap_or("")
                    {
                        return Err("git_commit changed during stage".to_string());
                    }
                    let idle = if s == "knee" {
                        Some(idle_run(records, &prefixes["idle"], None)?.1)
                    } else {
                        None
                    };
                    climb(
                        records,
                        name,
                        mix,
                        target,
                        weak,
                        vus,
                        CONFIG,
                        idle.as_ref(),
                        false,
                        idle_name.as_deref(),
                        None,
                    )?;
                }
            }
            continue;
        }

        let rate: Option<String> = if s == "lrt" {
            let pool_name = &names["pool-e04"];
            if dry_run {
                Some("$LRT_RATE".to_string())
            } else {
                let r = pool_e04(records, pool_name, judgments)?;
                if r * 60 < 10000 {
                    return Err(format!(
                        "LRT cannot offer 10000 requests at {r} requests/s in the approved 60s"
                    ));
                }
                Some(r.to_string())
            }
        } else {
            None
        };
        if dry_run && s == "lrt" {
            println!(
                "# LRT_RATE is one quarter of the verified sustainable rate from {} (rounded down).",
                names["pool-e04"]
            );
        }
        for (name, env) in fixed_stage(s, &prefixes[s], rate.as_deref(), "idle") {
            if dry_run {
                print_pilot(&name, &env)?;
            } else {
                let run = records.pilot(&name, &env)?;
                run.require_successes(s)?;
            }
        }
    }
    Ok(())
}

pub fn capacity_work(run: &Run, cost_units: &HashMap<&str, i64>) -> Result<Decimal, String> {
    let mut total = Decimal::ZERO;
    for &cls in CLASSES {
        let count = run.class_stat(cls, "count")?;
        let mean_ms = run.class_stat(cls, "mean_ms")?;
        total += count * mean_ms * Decimal::from(cost_units[cls]);
    }
    Ok(total)
}

fn capacity_report(status: &str) -> Map<String, Value> {
    let mut m = Map::new();
    m.insert("status".to_string(), json!(status));
    m.insert("units".to_string(), Value::Null);
    m.insert("per_run_units".to_string(), json!([]));
    m.insert("ignore_class_units".to_string(), Value::Null);
    m.insert("runs".to_string(), json!([]));
    m.insert("idle_run".to_string(), Value::Null);
    m.insert("cpu_limit_ms".to_string(), Value::Null);
    m.insert("knee_runs".to_string(), json!([]));
    m
}

fn second_attempt_report(mut result: Map<String, Value>) -> Map<String, Value> {
    let st = result.get("status").and_then(|v| v.as_str()).unwrap_or("");
    if st == "no knee" || st == "no accepted value" {
        result.insert("declared_limit_units".to_string(), json!(7));
        result.insert("declared_limit_confirmed".to_string(), json!(false));
    }
    result.insert("second_attempt_after_first_result".to_string(), json!(true));
    result.insert(
        "first_attempt".to_string(),
        json!({
            "status": "no accepted value",
            "evidence": "EV-217",
            "per_run_units_approx": [25.19, 23.82, 38.50],
        }),
    );
    result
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

fn mean_decimal(values: &[Decimal]) -> Decimal {
    values.iter().copied().sum::<Decimal>() / Decimal::from(values.len())
}

#[allow(clippy::too_many_arguments)]
pub fn amend_capacity(
    records: &mut Records,
    name: &str,
    idle_name: &str,
    idle: &IndexMap<String, Decimal>,
    replay: (i64, Vec<Run>, Vec<(Run, bool, bool)>),
    config_hashes: &mut HashMap<(String, String), String>,
    collect: bool,
    second: bool,
) -> Result<Map<String, Value>, String> {
    let (rate, passing, final_entries) = replay;
    let knee_runs: Vec<String> = final_entries
        .iter()
        .filter(|(_, _, above)| *above)
        .map(|(r, _, _)| r.name().to_string())
        .collect();
    let mut result = capacity_report("no knee");
    result.insert("idle_run".to_string(), json!(idle_name));
    result.insert(
        "cpu_limit_ms".to_string(),
        json!(dec_to_f64(Decimal::from(2) * idle["cpu"])),
    );
    result.insert("knee_runs".to_string(), json!(knee_runs));
    if rate == 0 || knee_runs.len() < 2 {
        let reason = if rate == 0 {
            "the first step failed"
        } else {
            "fewer than two valid runs exceeded the CPU P95 limit at the failing step"
        };
        result.insert("reason".to_string(), json!(reason));
        return Ok(result);
    }

    let names = attempts_for(name, &rate.to_string(), if second { 5 } else { 3 });
    let seconds = duration(rate);
    let rate_s = rate.to_string();
    let sec_s = seconds.to_string();
    let env = pilot_env(
        name, &rate_s, &sec_s, "e04", "worker1", "none", 200, CONFIG, 1, "rr",
    );
    if collect {
        let start_idx = if passing.len() == 1 { 1 } else { 3 };
        for attempt in &names[start_idx..] {
            records.pilot(attempt, &env)?;
        }
    }
    let mut runs = Vec::with_capacity(names.len());
    for attempt in &names {
        runs.push(records.read(attempt, Some(&env), Some(config_hashes))?);
    }
    let costs: HashMap<&str, i64> = [("light", 1), ("cpu", 14), ("io", 1)].into_iter().collect();
    let mut work: Vec<Option<Decimal>> = Vec::with_capacity(runs.len());
    let mut failures = Vec::new();
    let mut cpu_failures = Vec::new();
    for run in &runs {
        let (base, knee) = verdict(run, Some(idle))?;
        let mut problems = base.clone();
        if !second {
            problems.extend(knee.clone());
        }
        if !problems.is_empty() {
            failures.push(format!("{}: {}", run.name(), problems.join(", ")));
            work.push(None);
        } else {
            work.push(Some(capacity_work(run, &costs)?));
        }
        if second && !knee.is_empty() {
            cpu_failures.push(format!("{}: {}", run.name(), knee.join(", ")));
        }
    }
    let measured_ms = Decimal::from(seconds * 1000);
    result.insert("status".to_string(), json!("no accepted value"));
    result.insert("runs".to_string(), json!(names));
    let per_run_units: Vec<Value> = work
        .iter()
        .map(|w| match w {
            Some(v) => json!(dec_to_f64(*v / measured_ms)),
            None => Value::Null,
        })
        .collect();
    result.insert("per_run_units".to_string(), Value::Array(per_run_units));

    if !failures.is_empty() {
        result.insert("reason".to_string(), json!(failures.join("; ")));
        return Ok(result);
    }
    let work_vals: Vec<Decimal> = work.into_iter().map(|w| w.unwrap()).collect();
    let center = if second {
        if cpu_failures.len() > 1 {
            result.insert(
                "reason".to_string(),
                json!(format!(
                    "more than one run exceeded the CPU P95 limit: {}",
                    cpu_failures.join("; ")
                )),
            );
            return Ok(result);
        }
        let c = median_decimal(&work_vals);
        let outliers: Vec<&str> = names
            .iter()
            .zip(work_vals.iter())
            .filter(|(_, &v)| Decimal::from(5) * (v - c).abs() > c)
            .map(|(n, _)| n.as_str())
            .collect();
        if outliers.len() > 1 {
            result.insert(
                "reason".to_string(),
                json!(format!(
                    "more than one run differs from the median by more than 20%: {}",
                    outliers.join(", ")
                )),
            );
            return Ok(result);
        }
        c
    } else {
        let total: Decimal = work_vals.iter().copied().sum();
        let outliers: Vec<&str> = names
            .iter()
            .zip(work_vals.iter())
            .filter(|(_, &v)| Decimal::from(5) * (Decimal::from(3) * v - total).abs() > total)
            .map(|(n, _)| n.as_str())
            .collect();
        if !outliers.is_empty() {
            result.insert(
                "reason".to_string(),
                json!(format!(
                    "per-run value differs from the mean by more than 20%: {}",
                    outliers.join(", ")
                )),
            );
            return Ok(result);
        }
        mean_decimal(&work_vals)
    };

    let flat_costs: HashMap<&str, i64> = CLASSES.iter().map(|&c| (c, 10)).collect();
    let flat_vals: Vec<Decimal> = runs
        .iter()
        .map(|r| capacity_work(r, &flat_costs))
        .collect::<Result<Vec<_>, _>>()?;
    let flat_work = if second {
        median_decimal(&flat_vals)
    } else {
        mean_decimal(&flat_vals)
    };
    result.insert("status".to_string(), json!("accepted"));
    result.insert(
        "units".to_string(),
        json!(round_half_up(center / measured_ms, "1")?.to_i64().unwrap()),
    );
    result.insert(
        "ignore_class_units".to_string(),
        json!(round_half_up(flat_work / measured_ms, "1")?
            .to_i64()
            .unwrap()),
    );
    Ok(result)
}

pub fn amend_pool(
    replay: (i64, Vec<Run>, Vec<(Run, bool, bool)>),
) -> Result<Map<String, Value>, String> {
    let (rate, passing, final_entries) = replay;
    let mut failures = Vec::new();
    for (run, passed, _) in &final_entries {
        if !passed {
            failures.push(run.generator_evidence()?);
        }
    }
    let label = if rate != 0 {
        let workers = ["worker1", "worker2", "worker3"];
        let saturated = failures.iter().all(|sample| {
            let reason = sample
                .get("invalid_reason")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            !generator_cpu_reason_re().is_match(reason)
                && e05_saturated(sample, Decimal::ONE, &workers)
        });
        if saturated {
            "worker capacity"
        } else {
            "testbed limit"
        }
    } else {
        "no result"
    };
    let mut m = Map::new();
    m.insert(
        "rate_rps".to_string(),
        if rate != 0 { json!(rate) } else { Value::Null },
    );
    m.insert("label".to_string(), json!(label));
    m.insert(
        "offered_rps".to_string(),
        if rate != 0 {
            json!(rate / 2)
        } else {
            Value::Null
        },
    );
    m.insert(
        "runs".to_string(),
        json!(passing
            .iter()
            .map(|r| r.name().to_string())
            .collect::<Vec<_>>()),
    );
    m.insert("terminal_failures".to_string(), Value::Array(failures));
    Ok(m)
}

pub fn amend_section(
    records: &mut Records,
    stage: &str,
    prefix: &str,
    config_hashes: &mut HashMap<(String, String), String>,
    collect: bool,
    dry_run: bool,
) -> Result<Option<Map<String, Value>>, String> {
    let (suffix, target, start_rate) = amend_climb_spec(stage).unwrap();
    let name = format!("{prefix}-{suffix}");
    let second = stage == SECOND_CAPACITY;
    let mut idle_name: Option<String> = None;
    let mut idle: Option<IndexMap<String, Decimal>> = None;

    if stage != "amend-pool" {
        let idle_sfx = if second { SECOND_IDLE } else { "idle" };
        let (in_name, env) = fixed_stage("idle", prefix, None, idle_sfx)
            .into_iter()
            .next()
            .unwrap();
        idle_name = Some(in_name.clone());
        if dry_run {
            print_pilot(&in_name, &env)?;
        } else {
            if collect {
                records.pilot(&in_name, &env)?;
            }
            let run = records.read(&in_name, Some(&env), Some(config_hashes))?;
            let (reasons, _) = verdict(&run, None)?;
            if !reasons.is_empty() {
                return Err(format!(
                    "{in_name}: idle run failed: {}",
                    reasons.join("; ")
                ));
            }
            let mut m = IndexMap::new();
            m.insert("cpu".to_string(), run.class_stat("cpu", "p95_ms")?);
            idle = Some(m);
        }
    }
    if dry_run || collect {
        if dry_run {
            if let Some(idn) = &idle_name {
                println!("# Judge only CPU P95, with a limit of twice the CPU P95 in {idn}.");
            }
        }
        climb(
            records,
            &name,
            "e04",
            target,
            "none",
            200,
            CONFIG,
            idle.as_ref(),
            dry_run,
            idle_name.as_deref(),
            Some(start_rate),
        )?;
    }
    if dry_run {
        if second {
            println!(
                "# Below a confirmed knee, keep the climb's attempts, then fill unused {name}-<rate>-r2 \
                 through -r5 names to reach five runs, using the same load and duration."
            );
        } else if idle_name.is_some() {
            println!(
                "# Below a confirmed knee, fill any unused {name}-<rate>-r2 and -r3 attempts \
                 to reach three runs, using the same load and duration."
            );
        }
        return Ok(None);
    }

    let replay = replay_climb(
        records,
        &name,
        "e04",
        target,
        "none",
        idle.as_ref(),
        idle_name.as_deref(),
        Some(config_hashes),
        Some(start_rate),
    )?;
    if let Some(idn) = idle_name {
        let res = amend_capacity(
            records,
            &name,
            &idn,
            idle.as_ref().unwrap(),
            replay,
            config_hashes,
            collect,
            second,
        )?;
        Ok(Some(if second {
            second_attempt_report(res)
        } else {
            res
        }))
    } else {
        Ok(Some(amend_pool(replay)?))
    }
}

pub fn run_amend_stage(
    records: &mut Records,
    stage: &str,
    prefix: &str,
    dry_run: bool,
) -> Result<(), String> {
    if !dry_run {
        let mut idle_name = format!("{prefix}-idle");
        let mut climb_names_map: HashMap<&str, String> = ["amend-capacity", "amend-pool"]
            .into_iter()
            .map(|s| (s, format!("{prefix}-{}", amend_climb_spec(s).unwrap().0)))
            .collect();
        let second_climb = format!("{prefix}-{}", amend_climb_spec(SECOND_CAPACITY).unwrap().0);
        if stage == SECOND_CAPACITY {
            idle_name = format!("{prefix}-{SECOND_IDLE}");
            let log_suffix = format!(
                "-{}-climb.log",
                amend_climb_spec(SECOND_CAPACITY).unwrap().0
            );
            if records.results.is_dir() {
                let mut logs: Vec<String> = fs::read_dir(&records.results)
                    .map_err(|e| e.to_string())?
                    .filter_map(|e| e.ok())
                    .map(|e| e.file_name().to_string_lossy().into_owned())
                    .filter(|n| n.ends_with(&log_suffix))
                    .collect();
                logs.sort();
                for log_name in logs {
                    let archived_prefix = log_name.strip_suffix(&log_suffix).unwrap();
                    let mut archived = Records::new(records.root.clone());
                    archived.results = records.results.clone();
                    archived.csv_path = records.csv_path.clone();
                    let av = amend_values(&mut archived, archived_prefix, true)?;
                    let status = av["capacity"]["status"].as_str().unwrap_or("");
                    if matches!(status, "accepted" | "no knee" | "no accepted value") {
                        return Err(format!(
                            "refusing existing run {archived_prefix}-{SECOND_IDLE}: \
                             section F for prefix {archived_prefix} completed with status {status}"
                        ));
                    }
                }
            }
            let scens: HashSet<String> = [idle_name.clone(), second_climb.clone()]
                .into_iter()
                .collect();
            require_campaign_commit(records, &scens)?;
            records.refuse_existing(&[idle_name], &[second_climb], 5)?;
        } else {
            let mut scens: HashSet<String> = climb_names_map.values().cloned().collect();
            scens.insert(idle_name.clone());
            require_campaign_commit(records, &scens)?;
            let check_names = if stage == "amend-capacity" {
                vec![idle_name]
            } else {
                vec![]
            };
            let climb_name = climb_names_map.remove(stage).unwrap();
            records.refuse_existing(&check_names, &[climb_name], 3)?;
        }
    }

    let mut config_hashes = HashMap::new();
    if let Some(result) = amend_section(
        records,
        stage,
        prefix,
        &mut config_hashes,
        !dry_run,
        dry_run,
    )? {
        println!(
            "{}",
            serde_json::to_string_pretty(&Value::Object(result.clone())).unwrap()
        );
        if result.get("status").and_then(|v| v.as_str()) == Some("no knee")
            || result.get("label").and_then(|v| v.as_str()) == Some("no result")
        {
            println!("Ask the owner before choosing a value.");
        }
    }
    Ok(())
}

pub fn amend_values(
    records: &mut Records,
    prefix: &str,
    second_attempt: bool,
) -> Result<Value, String> {
    if second_attempt {
        let name = format!("{prefix}-{}", amend_climb_spec(SECOND_CAPACITY).unwrap().0);
        let existing = records.existing_run(&[format!("{prefix}-{SECOND_IDLE}")], &[name], 5)?;
        let mut config_hashes = HashMap::new();
        if existing.is_none() {
            let mut res = capacity_report("not collected");
            res.insert(
                "reason".to_string(),
                json!(format!("{prefix}: no second-attempt runs collected")),
            );
            return Ok(json!({ "capacity": Value::Object(second_attempt_report(res)) }));
        }
        return match amend_section(
            records,
            SECOND_CAPACITY,
            prefix,
            &mut config_hashes,
            false,
            false,
        ) {
            Ok(Some(m)) => Ok(json!({ "capacity": Value::Object(m) })),
            Ok(None) => unreachable!(),
            Err(err) => {
                let mut res = capacity_report("refused");
                res.insert("reason".to_string(), json!(err));
                Ok(json!({ "capacity": Value::Object(second_attempt_report(res)) }))
            }
        };
    }

    let capacity =
        records.existing_run(&[format!("{prefix}-idle")], &[format!("{prefix}-knee")], 3)?;
    let pool = records.existing_run(&[], &[format!("{prefix}-pool-e04")], 3)?;
    if capacity.is_none() && pool.is_none() {
        return Err(format!("{prefix}: no amendment runs collected"));
    }
    let mut config_hashes = HashMap::new();
    let mut report = Map::new();
    report.insert(
        "capacity".to_string(),
        Value::Object(capacity_report("not collected")),
    );
    report.insert(
        "e04_pool".to_string(),
        json!({
            "status": "not collected",
            "rate_rps": null,
            "label": null,
            "offered_rps": null,
            "runs": [],
            "terminal_failures": [],
        }),
    );

    for (section, stage, collected) in [
        ("capacity", "amend-capacity", capacity),
        ("e04_pool", "amend-pool", pool),
    ] {
        if collected.is_some() {
            let prev_commit = records.commit.clone();
            match amend_section(records, stage, prefix, &mut config_hashes, false, false) {
                Ok(Some(m)) => {
                    report.insert(section.to_string(), Value::Object(m));
                }
                Ok(None) => {}
                Err(err) => {
                    records.commit = prev_commit;
                    report.insert(
                        section.to_string(),
                        json!({"status": "refused", "error": err}),
                    );
                }
            }
        }
    }
    Ok(Value::Object(report))
}

pub fn lrt_winner(sweep: &IndexMap<String, Value>, choice: Option<&str>) -> Result<String, String> {
    let mut medians: IndexMap<&str, Decimal> = IndexMap::new();
    for &factor in FACTORS {
        medians.insert(
            factor,
            decimal_from_json_value(&sweep[factor]["median_p95_ms"]).unwrap(),
        );
    }
    let best = *medians.values().min().unwrap();
    let winners: Vec<&str> = FACTORS
        .iter()
        .copied()
        .filter(|&f| medians[f] == best)
        .collect();
    if winners.len() == 2 && !winners.contains(&"0.2") {
        let Some(c) = choice else {
            let mut m = Map::new();
            for (k, v) in &medians {
                m.insert(k.to_string(), json!(dec_to_f64(*v)));
            }
            return Err(format!(
                "LRT median P95s (ms) {}; supply owner's --lrt-tie-choice 0.1 or 0.5",
                Value::Object(m)
            ));
        };
        if !winners.contains(&c) {
            let mut m = Map::new();
            for (k, v) in &medians {
                m.insert(k.to_string(), json!(dec_to_f64(*v)));
            }
            return Err(format!(
                "LRT median P95s (ms) {}; supply owner's --lrt-tie-choice 0.1 or 0.5",
                Value::Object(m)
            ));
        }
        return Ok(c.to_string());
    }
    if choice.is_some() {
        return Err("--lrt-tie-choice applies only when 0.1 and 0.5 tie below 0.2".to_string());
    }
    if winners.len() == 1 {
        Ok(winners[0].to_string())
    } else {
        Ok("0.2".to_string())
    }
}

#[derive(Clone, Debug)]
struct CpuSample {
    run_id: String,
    successes: i64,
    background_cores: Decimal,
    net_worker1_cores: Decimal,
    cpu_seconds_per_request: Decimal,
    rejected: Vec<Value>,
}

impl CpuSample {
    fn to_json(&self) -> Value {
        let mut m = Map::new();
        m.insert("run_id".to_string(), json!(self.run_id));
        m.insert("successes".to_string(), json!(self.successes));
        m.insert(
            "background_cores".to_string(),
            json!(dec_to_f64(self.background_cores)),
        );
        m.insert(
            "net_worker1_cores".to_string(),
            json!(dec_to_f64(self.net_worker1_cores)),
        );
        m.insert(
            "cpu_seconds_per_request".to_string(),
            json!(dec_to_f64(self.cpu_seconds_per_request)),
        );
        if !self.rejected.is_empty() {
            m.insert("rejected".to_string(), Value::Array(self.rejected.clone()));
        }
        Value::Object(m)
    }
}

fn cpu_measurement(
    records: &Records,
    run: &Run,
    rate: i64,
    core_limit: Decimal,
) -> Result<CpuSample, String> {
    if !run.valid() {
        return Err(format!("invalid: {}", run.invalid_reason()));
    }
    let successes = run.row.get("successes").and_then(|v| v.as_int());
    let attempts = run.row.get("attempts").and_then(|v| v.as_int());
    let (Some(s), Some(a)) = (successes, attempts) else {
        return Err(format!(
            "failed requests or missing counts: {} successes / {} attempts",
            run.row
                .get("successes")
                .map(|v| v.to_display_string())
                .unwrap_or_default(),
            run.row
                .get("attempts")
                .map(|v| v.to_display_string())
                .unwrap_or_default(),
        ));
    };
    if s != a {
        return Err(format!(
            "failed requests or missing counts: {s} successes / {a} attempts"
        ));
    }
    let expected = rate * CPU_SECONDS;
    if s < 10000 || (s - expected).abs() * 100 > expected {
        return Err(format!(
            "{s} successes; need at least 10000 and within 1% of {expected}"
        ));
    }
    let workers_path = records.results.join(run.name()).join("workers.json");
    let workers: Value = match fs::read(&workers_path) {
        Ok(b) => serde_json::from_slice(&b).map_err(|e| e.to_string())?,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => json!({}),
        Err(e) => return Err(e.to_string()),
    };
    let Some(wmap) = workers.as_object() else {
        return Err("missing CPU readings".to_string());
    };
    let mut cores = Vec::with_capacity(3);
    let mut w1_throttled = None;
    for (idx, w) in ["worker1", "worker2", "worker3"].iter().enumerate() {
        let sample = wmap.get(*w).and_then(|v| v.as_object());
        if idx == 0 {
            w1_throttled = sample.and_then(|m| m.get("throttled_periods"));
        }
        let c = sample
            .and_then(|m| m.get("cpu_cores"))
            .and_then(decimal_from_json_value)
            .filter(|d| !d.is_sign_negative());
        cores.push(c);
    }
    if cores.iter().any(|c| c.is_none()) {
        let dbg: Vec<String> = cores
            .iter()
            .map(|c| match c {
                Some(v) => v.to_string(),
                None => "None".to_string(),
            })
            .collect();
        return Err(format!(
            "missing CPU readings or invalid values: [{}].",
            dbg.join(", ")
        ));
    }
    let throttled = w1_throttled.and_then(|v| v.as_i64());
    if throttled != Some(0) {
        return Err("worker1 was throttled or its throttled-period count is missing".to_string());
    }
    let worker = cores[0].unwrap();
    let idle2 = cores[1].unwrap();
    let idle3 = cores[2].unwrap();
    let background = (idle2 + idle3) / Decimal::from(2);
    if worker > core_limit {
        return Err(format!("worker1 used {worker} cores, above {core_limit}"));
    }
    if worker.is_zero() || worker < Decimal::from(5) * background {
        return Err(format!(
            "worker1 signal missing or below 5 times background: {worker} versus {background}"
        ));
    }
    let net = worker - background;
    Ok(CpuSample {
        run_id: run.name().to_string(),
        successes: s,
        background_cores: background,
        net_worker1_cores: net,
        cpu_seconds_per_request: net * Decimal::from(CPU_SECONDS) / Decimal::from(s),
        rejected: Vec::new(),
    })
}

#[allow(clippy::too_many_arguments)]
fn cpu_block_run(
    records: &mut Records,
    run_ids: &HashSet<String>,
    scenario: &str,
    mix: &str,
    block: i64,
    rate: i64,
    limit: Decimal,
    config_hashes: &mut HashMap<(String, String), String>,
) -> Result<(Option<CpuSample>, Option<String>), String> {
    let rate_s = rate.to_string();
    let sec_s = CPU_SECONDS.to_string();
    let env = pilot_env(
        scenario, &rate_s, &sec_s, mix, "worker1", "none", 50, CONFIG, block, "rr",
    );
    let mut rejected = Vec::new();
    let attempts = attempts_for(scenario, &format!("b{block}"), 3);
    let mut failure = "third rejection".to_string();
    for name in &attempts {
        if !run_ids.contains(name) {
            failure = format!("missing {name}");
            break;
        }
        let run = records.read(name, Some(&env), Some(config_hashes))?;
        match cpu_measurement(records, &run, rate, limit) {
            Ok(mut sample) => {
                if !rejected.is_empty() {
                    sample.rejected = rejected;
                }
                return Ok((Some(sample), None));
            }
            Err(err) => {
                rejected.push(json!({"run_id": name, "reason": err}));
            }
        }
    }
    let details: Vec<String> = rejected
        .iter()
        .map(|r| {
            format!(
                "{} {}",
                r["run_id"].as_str().unwrap(),
                r["reason"].as_str().unwrap()
            )
        })
        .collect();
    let suffix = if details.is_empty() {
        String::new()
    } else {
        format!("; {}", details.join("; "))
    };
    Ok((
        None,
        Some(format!(
            "{}: {failure}; stage yields no value for this block{suffix}",
            attempts[0]
        )),
    ))
}

fn cpu_ratio(num: &CpuSample, den: &CpuSample) -> Decimal {
    (num.net_worker1_cores * Decimal::from(den.successes))
        / (den.net_worker1_cores * Decimal::from(num.successes))
}

pub fn cpu_cost_values(
    records: &mut Records,
    prefix: &str,
    config_hashes: &mut HashMap<(String, String), String>,
) -> Result<(Value, Option<Value>), String> {
    let run_ids: HashSet<String> = records
        .rows()?
        .iter()
        .filter_map(|r| {
            r.get("run_id")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
        })
        .collect();
    let mut measured: HashMap<&str, Vec<CpuSample>> =
        CLASSES.iter().map(|&c| (c, Vec::new())).collect();
    for block in 1..=5 {
        for &cls in CLASSES {
            let (run_opt, problem) = cpu_block_run(
                records,
                &run_ids,
                &format!("{prefix}-cpucost-{cls}"),
                cls,
                block,
                CPU_COST_RATE,
                Decimal::new(7, 1),
                config_hashes,
            )?;
            if let Some(p) = problem {
                return Err(p);
            }
            measured.get_mut(cls).unwrap().push(run_opt.unwrap());
        }
    }

    let mut costs = Map::new();
    let light_runs = &measured["light"];
    for &cls in CLASSES {
        let runs = &measured[cls];
        let ratios: Vec<Decimal> = runs
            .iter()
            .zip(light_runs.iter())
            .map(|(r, l)| cpu_ratio(r, l))
            .collect();
        let med = median_decimal(&ratios);
        let units = 1i64.max(round_half_up(med, "1")?.to_i64().unwrap());
        let ratios_json: Vec<Value> = ratios.iter().map(|&d| json!(dec_to_f64(d))).collect();
        let runs_json: Vec<Value> = runs.iter().map(|r| r.to_json()).collect();
        costs.insert(
            cls.to_string(),
            json!({
                "units": units,
                "runs": runs_json,
                "block_ratios": ratios_json,
                "min_ratio": dec_to_f64(*ratios.iter().min().unwrap()),
                "max_ratio": dec_to_f64(*ratios.iter().max().unwrap()),
            }),
        );
    }

    let rate_prefix = format!("{prefix}-cpurate-");
    let rate_check = if run_ids.iter().any(|n| n.starts_with(&rate_prefix)) {
        let mut blocks_json = Vec::new();
        let mut incomplete = Vec::new();
        for block in 1..=3 {
            let mut runs_map: IndexMap<&str, CpuSample> = IndexMap::new();
            for mix in ["light", "io", "e04"] {
                let res = cpu_block_run(
                    records,
                    &run_ids,
                    &format!("{prefix}-cpurate-{mix}"),
                    mix,
                    block,
                    CPU_CHECK_RATE,
                    Decimal::new(85, 2),
                    config_hashes,
                );
                let (run_opt, prob) = match res {
                    Ok(v) => v,
                    Err(e) => (None, Some(e)),
                };
                if let Some(p) = prob {
                    incomplete.push(p);
                } else if let Some(r) = run_opt {
                    runs_map.insert(mix, r);
                }
            }
            let mut runs_obj = Map::new();
            for (k, v) in &runs_map {
                runs_obj.insert((*k).to_string(), v.to_json());
            }
            let mut block_obj = Map::new();
            block_obj.insert("block".to_string(), json!(block));
            block_obj.insert("runs".to_string(), Value::Object(runs_obj));
            if runs_map.len() == 3 {
                let light = &runs_map["light"];
                let io = &runs_map["io"];
                let mixed = &runs_map["e04"];
                let c_ratio = cpu_ratio(&measured["cpu"][(block - 1) as usize], light);
                let i_ratio = cpu_ratio(io, light);
                let implied = (mixed.net_worker1_cores
                    - Decimal::from(700) * light.cpu_seconds_per_request
                    - Decimal::from(100) * io.cpu_seconds_per_request)
                    / Decimal::from(200);
                block_obj.insert(
                    "cpu_150_to_light_1000".to_string(),
                    json!(dec_to_f64(c_ratio)),
                );
                block_obj.insert("io_to_light_1000".to_string(), json!(dec_to_f64(i_ratio)));
                block_obj.insert(
                    "implied_cpu_seconds_per_request".to_string(),
                    json!(dec_to_f64(implied)),
                );
            }
            blocks_json.push(Value::Object(block_obj));
        }
        Some(json!({
            "offered_rps": CPU_CHECK_RATE,
            "blocks": blocks_json,
            "incomplete": incomplete,
        }))
    } else {
        None
    };

    Ok((Value::Object(costs), rate_check))
}

pub fn values(
    records: &mut Records,
    prefix: &str,
    judgments: &HashMap<String, String>,
    lrt_tie_choice: Option<&str>,
    names: Option<HashMap<String, String>>,
    stage_prefixes: Option<&HashMap<String, String>>,
) -> Result<Value, String> {
    let names = match names {
        Some(n) => n,
        None => climb_names(prefix, &[])?,
    };
    let mut prefixes: HashMap<String, String> = FIXED_STAGES
        .iter()
        .map(|&s| (s.to_string(), prefix.to_string()))
        .collect();
    if let Some(sp) = stage_prefixes {
        for (k, v) in sp {
            prefixes.insert(k.clone(), v.clone());
        }
    }

    let mut climbs: HashMap<String, Value> = HashMap::new();
    let mut diagnostics = Vec::new();
    let mut knee_replay: Option<ClimbReplay> = None;
    let mut config_hashes: HashMap<(String, String), String> = HashMap::new();

    let (idle, idle_p95) = idle_run(records, &prefixes["idle"], Some(&mut config_hashes))?;
    for &stage in &["pool", "one-worker", "knee"] {
        for &(suffix, mix, target, weak) in climbs_for(stage) {
            let name = &names[suffix];
            let idle_arg = if stage == "knee" {
                Some(&idle_p95)
            } else {
                None
            };
            let idle_name_arg = if stage == "knee" {
                Some(idle.name())
            } else {
                None
            };
            let replay = match replay_climb(
                records,
                name,
                mix,
                target,
                weak,
                idle_arg,
                idle_name_arg,
                Some(&mut config_hashes),
                None,
            ) {
                Ok(r) => r,
                Err(e) => {
                    diagnostics.push(e);
                    continue;
                }
            };
            let worker_limit = if stage == "one-worker" {
                Some(if weak == "a" {
                    Decimal::new(5, 1)
                } else {
                    Decimal::ONE
                })
            } else {
                None
            };
            match usable_climb(
                name,
                replay.clone(),
                judgments,
                target == "pool",
                worker_limit,
            ) {
                Ok(val) => {
                    climbs.insert(suffix.to_string(), val);
                    if stage == "knee" {
                        knee_replay = Some(replay);
                    }
                }
                Err(e) => {
                    diagnostics.push(e);
                }
            }
        }
    }
    if !diagnostics.is_empty() {
        return Err(diagnostics.join("\n"));
    }

    let (_, passing, end) = knee_replay.unwrap();
    let knee_runs: Vec<String> = end
        .iter()
        .filter(|(_, _, knee)| *knee)
        .map(|(r, _, _)| r.name().to_string())
        .collect();
    if knee_runs.len() < 2 {
        return Err(format!(
            "{}: terminal step did not exceed twice idle P95 in two valid runs",
            names["knee"]
        ));
    }

    let cpucost_prefix = prefixes
        .get("cpucost")
        .map(|s| s.as_str())
        .unwrap_or(prefix);
    let (costs, rate_check) = cpu_cost_values(records, cpucost_prefix, &mut config_hashes)?;
    let seconds = duration(climbs["knee"]["rate_rps"].as_i64().unwrap());

    let capacity = |cost_units: &HashMap<&str, i64>| -> Result<i64, String> {
        let mut total = Decimal::ZERO;
        for run in &passing {
            total += capacity_work(run, cost_units)?;
        }
        let mean_work = total / Decimal::from(passing.len());
        Ok(
            round_half_up(mean_work / Decimal::from(1000 * seconds), "1")?
                .to_i64()
                .unwrap(),
        )
    };

    let mut cost_unit_map: HashMap<&str, i64> = HashMap::new();
    for &cls in CLASSES {
        cost_unit_map.insert(cls, costs[cls]["units"].as_i64().unwrap());
    }
    let flat_costs: HashMap<&str, i64> = CLASSES.iter().map(|&c| (c, 10)).collect();

    let mut reference_dec: IndexMap<String, Decimal> = IndexMap::new();
    let mut reference_json = Map::new();
    for (name, env) in fixed_stage("reference", &prefixes["reference"], None, "idle") {
        let run = records.read(&name, Some(&env), Some(&mut config_hashes))?;
        run.require_successes("reference")?;
        let cls = get_env_pair(&env, "MIX").unwrap();
        let ms = round_half_up(run.class_stat(cls, "p50_ms")?, "0.1")?;
        reference_dec.insert(cls.to_string(), ms);
        reference_json.insert(cls.to_string(), json!({"ms": dec_to_f64(ms), "run": name}));
    }
    let shared_sum = reference_dec["light"] * Decimal::new(7, 1)
        + reference_dec["cpu"] * Decimal::new(2, 1)
        + reference_dec["io"] * Decimal::new(1, 1);
    let shared_reference = dec_to_f64(round_half_up(shared_sum, "0.1")?);

    let sweep_rate = climbs["pool-e04"]["rate_rps"].as_i64().unwrap() / 4;
    let sweep_rate_s = sweep_rate.to_string();
    let mut sweep_runs: HashMap<&str, Vec<String>> =
        FACTORS.iter().map(|&f| (f, Vec::new())).collect();
    let mut sweep_p95: HashMap<&str, Vec<Decimal>> =
        FACTORS.iter().map(|&f| (f, Vec::new())).collect();
    for (name, env) in fixed_stage("lrt", &prefixes["lrt"], Some(&sweep_rate_s), "idle") {
        let run = records.read(&name, Some(&env), Some(&mut config_hashes))?;
        run.require_successes("lrt")?;
        let cfg = get_env_pair(&env, "PROXY_CONFIG").unwrap();
        let stem = Path::new(cfg).file_stem().unwrap().to_str().unwrap();
        let factor = stem.strip_prefix("proxy-lrt-").unwrap();
        let factor_key = FACTORS.iter().copied().find(|&f| f == factor).unwrap();
        sweep_runs.get_mut(factor_key).unwrap().push(name);
        let p95 = run.row.get("p95_ms").and_then(|v| v.as_decimal()).unwrap();
        sweep_p95.get_mut(factor_key).unwrap().push(p95);
    }
    let mut sweep: IndexMap<String, Value> = IndexMap::new();
    for &factor in FACTORS {
        let p95s = &sweep_p95[factor];
        let med = median_decimal(p95s);
        let spread = *p95s.iter().max().unwrap() - *p95s.iter().min().unwrap();
        let p95_json: Vec<Value> = p95s.iter().map(|&d| json!(dec_to_f64(d))).collect();
        sweep.insert(
            factor.to_string(),
            json!({
                "runs": sweep_runs[factor],
                "p95_ms": p95_json,
                "median_p95_ms": dec_to_f64(med),
                "spread_p95_ms": dec_to_f64(spread),
            }),
        );
    }
    let winner_factor = lrt_winner(&sweep, lrt_tie_choice)?;
    let e05 = Decimal::new(7, 1)
        * Decimal::from(
            2 * climbs["worker-none"]["rate_rps"].as_i64().unwrap()
                + climbs["worker-weak"]["rate_rps"].as_i64().unwrap(),
        );
    let e05_rounded = round_half_up(e05, "1E+1")?.to_i64().unwrap();

    let mut idle_p95_json = Map::new();
    for (k, v) in &idle_p95 {
        idle_p95_json.insert(k.clone(), json!(dec_to_f64(*v)));
    }
    let mut ref_flat = Map::new();
    for &c in CLASSES {
        ref_flat.insert(c.to_string(), json!(shared_reference));
    }

    let mut out = Map::new();
    out.insert("git_commit".to_string(), json!(records.commit));
    out.insert(
        "rr_capacity".to_string(),
        json!({
            "light": climbs["pool-light"],
            "e04": climbs["pool-e04"],
        }),
    );
    out.insert("cost_units".to_string(), costs);
    out.insert(
        "cost_scope".to_string(),
        json!(
            "CPU demand per request at 150 requests/s, relative to light. At higher load, \
             light and io cost less CPU per request, increasing the relative cost of cpu."
        ),
    );
    if let Some(rc) = rate_check {
        out.insert("cpu_rate_check".to_string(), rc);
    }
    out.insert(
        "concurrent_capacity".to_string(),
        json!({
            "units": capacity(&cost_unit_map)?,
            "runs": passing.iter().map(|r| r.name().to_string()).collect::<Vec<_>>(),
            "last_below_knee": climbs["knee"],
            "knee_runs": knee_runs,
            "idle_run": idle.name(),
            "idle_p95_ms": idle_p95_json,
        }),
    );
    out.insert(
        "reference_latency".to_string(),
        Value::Object(reference_json),
    );
    out.insert(
        "ignore_request_class".to_string(),
        json!({
            "cost_units": flat_costs,
            "capacity_units": capacity(&flat_costs)?,
            "reference_latency_ms": ref_flat,
        }),
    );
    let sweep_obj: Map<String, Value> = sweep.into_iter().collect();
    out.insert(
        "lrt".to_string(),
        json!({
            "factor": winner_factor.parse::<f64>().unwrap(),
            "lrt_decay_factor": 0.2,
            "confound": winner_factor != "0.2",
            "offered_rps": sweep_rate,
            "pool_capacity_runs": climbs["pool-e04"]["runs"],
            "owner_tie_choice": lrt_tie_choice,
            "factors": Value::Object(sweep_obj),
        }),
    );
    out.insert(
        "e05".to_string(),
        json!({
            "offered_rps": e05_rounded,
            "unweakened": climbs["worker-none"],
            "weak": climbs["worker-weak"],
        }),
    );

    Ok(Value::Object(out))
}

pub fn saturation_options(items: &[String]) -> Result<HashMap<String, String>, String> {
    let mut options = HashMap::new();
    for item in items {
        let (name, decision) = item.split_once('=').unwrap_or((item.as_str(), ""));
        if name.is_empty()
            || (decision != "saturated" && decision != "unsaturated")
            || options.contains_key(name)
        {
            return Err("use --saturation CLIMB=saturated|unsaturated once per climb".to_string());
        }
        options.insert(name.to_string(), decision.to_string());
    }
    Ok(options)
}

#[derive(Parser)]
#[command(about = "Run and score the PB-24 pilot calibration stages.")]
struct Cli {
    #[command(subcommand)]
    command: Pb24Cmd,
}

#[derive(Subcommand)]
enum Pb24Cmd {
    Run(RunArgs),
    Values(ValuesArgs),
    AmendValues(AmendValuesArgs),
    Climb(ClimbArgs),
}

#[derive(Args)]
struct RunArgs {
    #[arg(value_parser = ["pool", "one-worker", "idle", "knee", "reference", "lrt", "all", "amend-capacity", "amend-pool", "amend-capacity-second"])]
    stage: String,
    #[arg(long)]
    dry_run: bool,
    #[arg(long, default_value = "pb24", value_parser = validate_identifier)]
    prefix: String,
    #[arg(long, value_name = "CLIMB=PREFIX")]
    climb_prefix: Vec<String>,
    #[arg(long, value_name = "STAGE=PREFIX")]
    stage_prefix: Vec<String>,
    #[arg(long, value_name = "CLIMB=DECISION")]
    saturation: Vec<String>,
}

#[derive(Args)]
struct ValuesArgs {
    #[arg(long, value_parser = ["0.1", "0.5"])]
    lrt_tie_choice: Option<String>,
    #[arg(long, default_value = "pb24", value_parser = validate_identifier)]
    prefix: String,
    #[arg(long, value_name = "CLIMB=PREFIX")]
    climb_prefix: Vec<String>,
    #[arg(long, value_name = "STAGE=PREFIX")]
    stage_prefix: Vec<String>,
    #[arg(long, value_name = "CLIMB=DECISION")]
    saturation: Vec<String>,
}

#[derive(Args)]
struct AmendValuesArgs {
    #[arg(long, default_value = "pb24", value_parser = validate_identifier)]
    prefix: String,
    #[arg(long)]
    second_attempt: bool,
}

#[derive(Args)]
struct ClimbArgs {
    #[arg(value_parser = validate_identifier)]
    name: String,
    #[arg(long, required = true, value_parser = ["light", "cpu", "io", "e04"])]
    mix: String,
    #[arg(long, required = true, value_parser = ["pool", "worker1"])]
    target: String,
    #[arg(long, required = true, value_parser = ["none", "a"])]
    weak: String,
    #[arg(long, required = true)]
    vus: i64,
    #[arg(long, required = true)]
    proxy_config: String,
    #[arg(long)]
    dry_run: bool,
    #[arg(long, value_parser = validate_identifier, conflicts_with = "idle_p95")]
    idle_run: Option<String>,
    #[arg(long, num_args = 3, value_names = ["LIGHT", "CPU", "IO"], conflicts_with = "idle_run")]
    idle_p95: Option<Vec<String>>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let needs_lock = match &cli.command {
        Pb24Cmd::Run(r) => !r.dry_run,
        Pb24Cmd::Climb(c) => !c.dry_run,
        _ => false,
    };
    if needs_lock {
        crate::lablock::hold("pb24");
    }
    let root = find_repo_root();
    let mut records = Records::new(root.clone());

    let res: Result<(), String> = match cli.command {
        Pb24Cmd::Climb(args) => (|| -> Result<(), String> {
            if args.vus <= 0 {
                return Err("--vus must be positive".to_string());
            }
            let mut idle: Option<IndexMap<String, Decimal>> = None;
            if let Some(vals) = &args.idle_p95 {
                let mut m = IndexMap::new();
                for (&cls, val) in CLASSES.iter().zip(vals.iter()) {
                    m.insert(cls.to_string(), nonneg_decimal(val)?);
                }
                idle = Some(m);
            }
            if !args.dry_run {
                records.commit = Some(clean_commit(&root)?);
                if let Some(ir) = &args.idle_run {
                    let source = records.read(ir, None, None)?;
                    idle = source.require_successes("idle")?;
                }
            }
            climb(
                &mut records,
                &args.name,
                &args.mix,
                &args.target,
                &args.weak,
                args.vus,
                &args.proxy_config,
                idle.as_ref(),
                args.dry_run,
                args.idle_run.as_deref(),
                None,
            )
        })(),
        Pb24Cmd::AmendValues(args) => (|| -> Result<(), String> {
            let report = amend_values(&mut records, &args.prefix, args.second_attempt)?;
            println!("{}", serde_json::to_string_pretty(&report).unwrap());
            let mut errors = Vec::new();
            if let Some(obj) = report.as_object() {
                for section in obj.values() {
                    if section.get("status").and_then(|v| v.as_str()) == Some("refused") {
                        let msg = section
                            .get("error")
                            .or_else(|| section.get("reason"))
                            .and_then(|v| v.as_str())
                            .unwrap_or("refused");
                        errors.push(msg.to_string());
                    }
                }
            }
            if !errors.is_empty() {
                return Err(errors.join("\npb24: "));
            }
            Ok(())
        })(),
        Pb24Cmd::Run(args) if amend_climb_spec(&args.stage).is_some() => {
            (|| -> Result<(), String> {
                if !args.climb_prefix.is_empty()
                    || !args.stage_prefix.is_empty()
                    || !args.saturation.is_empty()
                {
                    return Err(
                        "amendment stages use --prefix only to select run names".to_string()
                    );
                }
                run_stage(
                    &mut records,
                    &args.stage,
                    &args.prefix,
                    &HashMap::new(),
                    args.dry_run,
                    None,
                    None,
                )
            })()
        }
        Pb24Cmd::Run(args) => (|| -> Result<(), String> {
            let names = climb_names(&args.prefix, &args.climb_prefix)?;
            let sp = prefix_overrides(&args.stage_prefix, FIXED_STAGES, "stage")?;
            let judgments = saturation_options(&args.saturation)?;
            let known: HashSet<&String> = names.values().collect();
            let mut unknown: Vec<String> = judgments
                .keys()
                .filter(|k| !known.contains(k))
                .cloned()
                .collect();
            unknown.sort();
            if !unknown.is_empty() {
                return Err(format!(
                    "unknown climbs in --saturation: {}",
                    unknown.join(", ")
                ));
            }
            run_stage(
                &mut records,
                &args.stage,
                &args.prefix,
                &judgments,
                args.dry_run,
                Some(names),
                Some(&sp),
            )
        })(),
        Pb24Cmd::Values(args) => (|| -> Result<(), String> {
            let names = climb_names(&args.prefix, &args.climb_prefix)?;
            let prefix_stages = ["idle", "reference", "lrt", "cpucost"];
            let sp = prefix_overrides(&args.stage_prefix, &prefix_stages, "stage")?;
            let judgments = saturation_options(&args.saturation)?;
            let known: HashSet<&String> = names.values().collect();
            let mut unknown: Vec<String> = judgments
                .keys()
                .filter(|k| !known.contains(k))
                .cloned()
                .collect();
            unknown.sort();
            if !unknown.is_empty() {
                return Err(format!(
                    "unknown climbs in --saturation: {}",
                    unknown.join(", ")
                ));
            }
            let result = values(
                &mut records,
                &args.prefix,
                &judgments,
                args.lrt_tie_choice.as_deref(),
                Some(names),
                Some(&sp),
            )?;
            println!("{}", serde_json::to_string_pretty(&result).unwrap());
            Ok(())
        })(),
    };

    if let Err(e) = res {
        eprintln!("pb24: {e}");
        return 1;
    }
    0
}
