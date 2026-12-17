use std::fs;
use std::io::Write;

use crate::pb24::{clean_commit, fixed_stage, pilot_env, set_env_pair, Records, Run, CONFIG};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const COST_RATE: i64 = 150;
pub const COST_SECONDS: i64 = 120;
pub const COST_VUS: i64 = 50;
pub const COST_BLOCKS: i64 = 5;
pub const CHECK_RATE: i64 = 1000;
pub const COMMIT: &str = "3b067b797b8afe095da5856187565dd9677b66c9";

fn core_limit(rate: i64) -> f64 {
    if rate == COST_RATE {
        0.7
    } else {
        0.85
    }
}

fn rejection(records: &Records, run: &Run, rate: i64) -> Option<String> {
    if !run.valid() {
        return Some(format!("invalid: {}", run.invalid_reason()));
    }
    let expected = rate * COST_SECONDS;
    let successes = run.row.get("successes").and_then(|v| v.as_int());
    let attempts = run.row.get("attempts").and_then(|v| v.as_int());
    if successes != attempts {
        let diff = match (attempts, successes) {
            (Some(a), Some(s)) => (a - s).to_string(),
            _ => "unknown".to_string(),
        };
        return Some(format!("failed requests: {diff}"));
    }
    let s = successes?;
    if s < 10000 || (s - expected).abs() * 100 > expected {
        return Some(format!("successes {s} not within 1% of {expected}"));
    }
    let workers_path = records.results.join(run.name()).join("workers.json");
    let workers: serde_json::Value = serde_json::from_slice(&fs::read(workers_path).ok()?).ok()?;
    let mut cores = [0.0f64; 3];
    for (idx, name) in ["worker1", "worker2", "worker3"].iter().enumerate() {
        let Some(v) = workers
            .get(*name)
            .and_then(|w| w.get("cpu_cores"))
            .and_then(|c| c.as_f64())
        else {
            return Some(format!("missing CPU reading: {workers}"));
        };
        cores[idx] = v;
    }
    if workers["worker1"]["throttled_periods"].as_i64() != Some(0) {
        return Some("worker1 was throttled".to_string());
    }
    let background = (cores[1] + cores[2]) / 2.0;
    let limit = core_limit(rate);
    if cores[0] > limit {
        return Some(format!("worker1 used {:.3} cores, above {limit}", cores[0]));
    }
    if cores[0] < 5.0 * background {
        return Some(format!("signal below 5 times background: {cores:?}"));
    }
    None
}

fn measure(
    records: &mut Records,
    scenario: &str,
    run_id: &str,
    mix: &str,
    rate: i64,
    seed: i64,
) -> Result<(), String> {
    let rate_s = rate.to_string();
    let sec_s = COST_SECONDS.to_string();
    for attempt in [
        run_id.to_string(),
        format!("{run_id}-r2"),
        format!("{run_id}-r3"),
    ] {
        let env = pilot_env(
            scenario, &rate_s, &sec_s, mix, "worker1", "none", COST_VUS, CONFIG, seed, "rr",
        );
        let run = records.pilot(&attempt, &env)?;
        let reason = rejection(records, &run, rate);
        match &reason {
            None => {
                println!("cost_run={attempt} ACCEPTED");
                let _ = std::io::stdout().flush();
                return Ok(());
            }
            Some(r) => {
                println!("cost_run={attempt} REJECTED {r}");
                let _ = std::io::stdout().flush();
            }
        }
    }
    Err(format!(
        "{run_id}: third rejection; the stage yields no value"
    ))
}

pub fn cost_runs_main() -> i32 {
    let args: Vec<String> = std::env::args().collect();
    if !(2..=3).contains(&args.len()) {
        eprintln!("Usage: pb24-cost-runs cost|rate-check|generator-check [prefix]");
        return 1;
    }
    let stage = &args[1];
    let prefix = args.get(2).map(|s| s.as_str()).unwrap_or("pb24");
    let root = find_repo_root();
    let mut records = Records::new(root.clone());
    let commit = match clean_commit(&root) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("{e}");
            return 1;
        }
    };
    if commit != COMMIT {
        eprintln!("expected the campaign commit {COMMIT}, found {commit}");
        return 1;
    }
    records.commit = Some(commit);

    let res = match stage.as_str() {
        "cost" => (|| -> Result<(), String> {
            for block in 1..=COST_BLOCKS {
                let mut order = ["light", "cpu", "io"];
                PyRandom::from_u64(block as u64).shuffle(&mut order);
                for mix in order {
                    measure(
                        &mut records,
                        &format!("{prefix}-cpucost-{mix}"),
                        &format!("{prefix}-cpucost-{mix}-b{block}"),
                        mix,
                        COST_RATE,
                        block,
                    )?;
                }
            }
            Ok(())
        })(),
        "rate-check" => (|| -> Result<(), String> {
            for block in 1..=3 {
                let mut order = ["light", "io", "e04"];
                PyRandom::from_u64(block as u64).shuffle(&mut order);
                for mix in order {
                    measure(
                        &mut records,
                        &format!("{prefix}-cpurate-{mix}"),
                        &format!("{prefix}-cpurate-{mix}-b{block}"),
                        mix,
                        CHECK_RATE,
                        block,
                    )?;
                }
            }
            Ok(())
        })(),
        "generator-check" => (|| -> Result<(), String> {
            for vus in [200, 400, 800] {
                let name = format!("{prefix}-gencheck-v{vus}");
                let env = pilot_env(
                    &name, "12300", "60", "light", "worker1", "none", vus, CONFIG, 1, "rr",
                );
                let run = records.pilot(&name, &env)?;
                let dropped = run
                    .row
                    .get("dropped")
                    .map(|v| v.to_display_string())
                    .unwrap_or_default();
                println!(
                    "generator_check={name} valid={} dropped={dropped} reason={}",
                    run.valid(),
                    run.invalid_reason()
                );
                let _ = std::io::stdout().flush();
            }
            Ok(())
        })(),
        _ => {
            eprintln!("Usage: pb24-cost-runs cost|rate-check|generator-check [prefix]");
            return 1;
        }
    };
    if let Err(e) = res {
        eprintln!("{e}");
        return 1;
    }
    println!("STAGE COMPLETE {stage}");
    0
}

pub fn lrt_runs_main() -> i32 {
    let args: Vec<String> = std::env::args().collect();
    let prefix = args.get(1).map(|s| s.as_str()).unwrap_or("pb24r1000");
    let root = find_repo_root();
    let mut records = Records::new(root.clone());
    let commit = match clean_commit(&root) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("{e}");
            return 1;
        }
    };
    if commit != COMMIT {
        eprintln!("expected the campaign commit {COMMIT}, found {commit}");
        return 1;
    }
    records.commit = Some(commit);

    for (name, mut env) in fixed_stage("lrt", prefix, Some("1000"), "idle") {
        set_env_pair(&mut env, "VUS", "200");
        match records.pilot(&name, &env).and_then(|run| {
            run.require_successes("lrt")?;
            let p95 = run
                .row
                .get("p95_ms")
                .map(|v| v.to_display_string())
                .unwrap_or_default();
            println!("sweep_run={name} ACCEPTED p95_ms={p95}");
            let _ = std::io::stdout().flush();
            Ok(())
        }) {
            Ok(()) => {}
            Err(e) => {
                eprintln!("{e}");
                return 1;
            }
        }
    }
    println!("STAGE COMPLETE lrt");
    0
}
