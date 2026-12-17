use clap::{Args, Parser, Subcommand};
use std::collections::{BTreeSet, HashSet};
use std::env;
use std::path::Path;

use crate::pb24::{
    clean_commit, pilot_env, print_pilot, set_env_pair, validate_identifier, EnvPairs, Records,
    RecordsMode, MEM_TOTAL_CONST, NCPU_CONST,
};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const RESULTS: &str = "results/raw";
pub const POLICIES: &[&str] = &["rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"];
pub const BLOCKS: &[i64] = &[1, 2, 3, 4, 5];
pub const E01_RATE: i64 = 6200;
pub const RATES: &[i64] = &[3100, E01_RATE, 9300, 12400];
pub const FAKES: &str = "PB25_TEST_FAKES";
pub const FAKED: &[&str] = &["PILOT_COMMAND", "HOST_PROBE"];
pub const INHERITED: &[&str] = &[
    "BASH_ENV",
    "ENV",
    "SHELLOPTS",
    "BASHOPTS",
    "DOCKER_DEFAULT_PLATFORM",
];

pub fn plan(prefix: &str, blocks: &[i64]) -> Vec<(String, EnvPairs)> {
    let mut runs = Vec::new();
    let unique_blocks: BTreeSet<i64> = blocks.iter().copied().collect();
    for block in unique_blocks {
        let rates: &[i64] = if block <= 3 { RATES } else { &[E01_RATE] };
        for &rate in rates {
            let scenario = if rate == E01_RATE { "E01" } else { "E02" };
            let mut policies: Vec<&str> = POLICIES.to_vec();
            PyRandom::from_str(&format!("pb25-{block}-{rate}")).shuffle(&mut policies);
            for policy in policies {
                let name = format!(
                    "{prefix}-{}-{rate}-{policy}-b{block}",
                    scenario.to_lowercase()
                );
                let config = if policy == "lrt-decay" {
                    "config/frozen/proxy-lrt-decay.json"
                } else {
                    "config/frozen/proxy.json"
                };
                let rate_s = rate.to_string();
                let mut env = pilot_env(
                    &name, &rate_s, "60", "light", "pool", "none", 200, config, block, policy,
                );
                set_env_pair(&mut env, "RESULTS", RESULTS);
                set_env_pair(&mut env, "SCENARIO", scenario);
                runs.push((name, env));
            }
        }
    }
    runs
}

pub fn refuse_env() -> Result<(), String> {
    let fakes: Vec<&str> = FAKED
        .iter()
        .copied()
        .filter(|k| env::var_os(k).is_some())
        .collect();
    if !fakes.is_empty() && env::var(FAKES).as_deref() != Ok("1") {
        return Err(format!(
            "{} set: a real campaign never uses fakes (tests set {FAKES}=1)",
            fakes.join(", ")
        ));
    }
    let inherited_set: HashSet<&str> = INHERITED.iter().copied().collect();
    let mut inherited: Vec<String> = env::vars()
        .map(|(k, _)| k)
        .filter(|k| inherited_set.contains(k.as_str()) || k.starts_with("BASH_FUNC_"))
        .collect();
    inherited.sort();
    if !inherited.is_empty() {
        return Err(format!(
            "{} set: a real campaign never inherits shell or Docker settings that can change a run",
            inherited.join(", ")
        ));
    }
    Ok(())
}

pub fn refuse_unsafe(records: &mut Records, runs: &[(String, EnvPairs)]) -> Result<(), String> {
    refuse_env()?;
    let names: Vec<String> = runs.iter().map(|(n, _)| n.clone()).collect();
    records.refuse_existing(&names, &[], 3)
}

pub fn campaign(records: &mut Records, runs: &[(String, EnvPairs)]) -> Result<i32, String> {
    refuse_unsafe(records, runs)?;
    records.commit = Some(clean_commit(&records.root)?);

    // On SIGTERM/SIGHUP exit 128 + signum; wait_for_pilot handles signals during pilots,
    // and outside pilots default/termination works cleanly.
    for (name, env) in runs {
        records.pilot(name, env)?;
    }
    if !records.invalid.is_empty() {
        eprintln!("invalid runs:");
        for item in &records.invalid {
            eprintln!("{item}");
        }
        return Ok(1);
    }
    Ok(0)
}

pub fn pb25_records(root: &Path) -> Records {
    Records::new_raw(
        root.to_path_buf(),
        RecordsMode::Pb25 {
            expected_ncpu: NCPU_CONST,
            expected_mem: MEM_TOTAL_CONST,
        },
    )
}

pub fn parse_block_arg(s: &str) -> Result<i64, String> {
    let n: i64 = s.parse().map_err(|_| format!("invalid block {s}"))?;
    if BLOCKS.contains(&n) {
        Ok(n)
    } else {
        Err(format!("invalid choice: {n} (choose from 1, 2, 3, 4, 5)"))
    }
}

#[derive(Parser)]
#[command(about = "Run the PB-25 evaluation runs for E01 and E02 (plan fixed in EV-229).")]
struct Cli {
    #[command(subcommand)]
    command: Pb25Cmd,
}

#[derive(Subcommand)]
enum Pb25Cmd {
    Run(RunArgs),
    Report(ReportArgs),
}

#[derive(Args)]
struct RunArgs {
    #[arg(value_parser = validate_identifier)]
    prefix: String,
    #[arg(long, num_args = 1.., value_parser = parse_block_arg)]
    block: Vec<i64>,
    #[arg(long)]
    dry_run: bool,
}

#[derive(Args)]
pub struct ReportArgs {
    #[arg(required = true, value_parser = validate_identifier)]
    pub prefix: Vec<String>,
    #[arg(long)]
    pub results: Option<String>,
    #[arg(long, value_name = "PREFIX:B[,B...]")]
    pub headline: Vec<String>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let is_dry = match &cli.command {
        Pb25Cmd::Run(r) => r.dry_run,
        Pb25Cmd::Report(_) => true,
    };
    if !is_dry {
        if let Err(err) = refuse_env() {
            eprintln!("pb25: {err}");
            return 1;
        }
        crate::lablock::hold("pb25");
    }
    let root = find_repo_root();
    match cli.command {
        Pb25Cmd::Report(args) => {
            let res_dir = match args.results {
                Some(r) => Path::new(&r).to_path_buf(),
                None => root.join(RESULTS),
            };
            crate::pb25_report::main(&args.prefix, &args.headline, plan, &res_dir)
        }
        Pb25Cmd::Run(args) => {
            let blocks = if args.block.is_empty() {
                BLOCKS.to_vec()
            } else {
                args.block
            };
            let runs = plan(&args.prefix, &blocks);
            let mut records = pb25_records(&root);
            let res = if args.dry_run {
                refuse_unsafe(&mut records, &runs).and_then(|_| {
                    for (name, env) in &runs {
                        print_pilot(name, env)?;
                    }
                    Ok(0)
                })
            } else {
                campaign(&mut records, &runs)
            };
            match res {
                Ok(code) => code,
                Err(err) => {
                    eprintln!("pb25: {err}");
                    1
                }
            }
        }
    }
}
