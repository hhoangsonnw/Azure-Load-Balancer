use clap::{Args, Parser, Subcommand, ValueEnum};
use std::collections::BTreeSet;
use std::path::Path;

use crate::pb24::{pilot_env, print_pilot, set_env_pair, validate_identifier, EnvPairs, Records};
use crate::pb25::{self, parse_block_arg, pb25_records, BLOCKS, POLICIES, RESULTS};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const E06_RATE: i64 = 2050;
pub const E07_RATE: i64 = 2050;
pub const DURATION_SECONDS: i64 = 60;
pub const E06_SECONDS: i64 = 60;
pub const E07_SECONDS: i64 = 60;
pub const VUS: i64 = 200;
pub const SEED: i64 = 1;
pub const E06_WORKER_CONFIG: &str = "config/pb51/worker-slowdown200.json";
pub const E06_FAULTS: &str = "worker1:15:45";
pub const E07_WORKER_CONFIG: &str = "config/worker.json";
pub const E07_FAULTS: &str = "worker1:kill:20";

#[derive(Clone, Copy, Debug, Eq, PartialEq, ValueEnum)]
pub enum ScenarioArg {
    E06,
    E07,
}

impl ScenarioArg {
    pub fn as_str(self) -> &'static str {
        match self {
            ScenarioArg::E06 => "e06",
            ScenarioArg::E07 => "e07",
        }
    }
}

fn proxy_config_for(policy: &str) -> &'static str {
    if policy == "lrt-decay" {
        "config/frozen/proxy-lrt-decay.json"
    } else {
        "config/frozen/proxy.json"
    }
}

fn plan_e06_block(prefix: &str, block: i64) -> Vec<(String, EnvPairs)> {
    let mut policies: Vec<&str> = POLICIES.to_vec();
    PyRandom::from_str(&format!("pb28-e06-{block}")).shuffle(&mut policies);
    let rate_s = E06_RATE.to_string();
    let sec_s = E06_SECONDS.to_string();
    policies
        .into_iter()
        .map(|policy| {
            let name = format!("{prefix}-e06-{E06_RATE}-{policy}-b{block}");
            let mut env = pilot_env(
                &name,
                &rate_s,
                &sec_s,
                "light",
                "pool",
                "none",
                VUS,
                proxy_config_for(policy),
                SEED,
                policy,
            );
            set_env_pair(&mut env, "RESULTS", RESULTS);
            set_env_pair(&mut env, "SCENARIO", "E06");
            set_env_pair(&mut env, "WORKER_CONFIG", E06_WORKER_CONFIG);
            set_env_pair(&mut env, "FAULTS", E06_FAULTS);
            set_env_pair(&mut env, "ASSIGNMENT_LOG", "true");
            (name, env)
        })
        .collect()
}

fn plan_e07_block(prefix: &str, block: i64) -> Vec<(String, EnvPairs)> {
    let mut policies: Vec<&str> = POLICIES.to_vec();
    PyRandom::from_str(&format!("pb28-e07-{block}")).shuffle(&mut policies);
    let rate_s = E07_RATE.to_string();
    let sec_s = E07_SECONDS.to_string();
    policies
        .into_iter()
        .map(|policy| {
            let name = format!("{prefix}-e07-{E07_RATE}-{policy}-b{block}");
            let mut env = pilot_env(
                &name,
                &rate_s,
                &sec_s,
                "light",
                "pool",
                "none",
                VUS,
                proxy_config_for(policy),
                SEED,
                policy,
            );
            set_env_pair(&mut env, "RESULTS", RESULTS);
            set_env_pair(&mut env, "SCENARIO", "E07");
            set_env_pair(&mut env, "WORKER_CONFIG", E07_WORKER_CONFIG);
            set_env_pair(&mut env, "FAULTS", E07_FAULTS);
            set_env_pair(&mut env, "ASSIGNMENT_LOG", "true");
            (name, env)
        })
        .collect()
}

pub fn plan(prefix: &str, blocks: &[i64], scenario: Option<&str>) -> Vec<(String, EnvPairs)> {
    let mut runs = Vec::new();
    let unique_blocks: BTreeSet<i64> = blocks.iter().copied().collect();
    for block in unique_blocks {
        if scenario.is_none() || scenario == Some("e06") {
            runs.extend(plan_e06_block(prefix, block));
        }
        if scenario.is_none() || scenario == Some("e07") {
            runs.extend(plan_e07_block(prefix, block));
        }
    }
    runs
}

#[derive(Parser)]
#[command(
    about = "Run the PB-28 evaluation runs for E06 (slowdown) and E07 (worker kill, EV-248)."
)]
struct Cli {
    #[command(subcommand)]
    command: Pb28Cmd,
}

#[derive(Subcommand)]
enum Pb28Cmd {
    Run(RunArgs),
    Report(ReportArgs),
}

#[derive(Args)]
struct RunArgs {
    #[arg(value_parser = validate_identifier)]
    prefix: String,
    #[arg(long, num_args = 1.., value_parser = parse_block_arg)]
    block: Vec<i64>,
    #[arg(long, value_enum)]
    scenario: Option<ScenarioArg>,
    #[arg(long)]
    dry_run: bool,
}

#[derive(Args)]
struct ReportArgs {
    #[arg(required = true, value_parser = validate_identifier)]
    prefix: Vec<String>,
    #[arg(long, value_enum)]
    scenario: Option<ScenarioArg>,
    #[arg(long)]
    results: Option<String>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let is_dry = match &cli.command {
        Pb28Cmd::Run(r) => r.dry_run,
        Pb28Cmd::Report(_) => true,
    };
    if !is_dry {
        if let Err(err) = pb25::refuse_env() {
            eprintln!("pb28: {err}");
            return 1;
        }
        crate::lablock::hold("pb28");
    }
    let root = find_repo_root();
    match cli.command {
        Pb28Cmd::Report(args) => {
            let res_dir = match args.results {
                Some(r) => Path::new(&r).to_path_buf(),
                None => root.join(RESULTS),
            };
            let scen = args.scenario.map(ScenarioArg::as_str);
            crate::pb28_report::main(&args.prefix, scen, &res_dir)
        }
        Pb28Cmd::Run(args) => {
            let blocks = if args.block.is_empty() {
                BLOCKS.to_vec()
            } else {
                args.block
            };
            let scen = args.scenario.map(ScenarioArg::as_str);
            let runs = plan(&args.prefix, &blocks, scen);
            let mut records: Records = pb25_records(&root);
            let res = if args.dry_run {
                pb25::refuse_unsafe(&mut records, &runs).and_then(|_| {
                    for (name, env) in &runs {
                        print_pilot(name, env)?;
                    }
                    Ok(0)
                })
            } else {
                pb25::campaign(&mut records, &runs)
            };
            match res {
                Ok(code) => code,
                Err(err) => {
                    eprintln!("pb28: {err}");
                    1
                }
            }
        }
    }
}
