use clap::{Args, Parser, Subcommand};
use std::path::Path;

use crate::pb24::{
    pilot_env, print_pilot, set_env_pair, validate_identifier, EnvPairs, Records, RecordsMode,
    MEM_TOTAL_CONST, NCPU_CONST,
};
use crate::pb25::{self, parse_block_arg, ReportArgs, BLOCKS, POLICIES, RESULTS};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const E03_RATE: i64 = 2480;
pub const E03_HIGH_RATE: i64 = 5580;
pub const E03_SECONDS: i64 = 180;
pub const E04_RATE: i64 = 2400;
pub const E04_SECONDS: i64 = 60;
pub const E04_SEED: i64 = 1;

pub fn plan(prefix: &str, blocks: &[i64]) -> Vec<(String, EnvPairs)> {
    let mut runs = Vec::new();
    let unique_blocks: std::collections::BTreeSet<i64> = blocks.iter().copied().collect();
    let scenarios = [
        ("e03", E03_RATE, Some(E03_HIGH_RATE), E03_SECONDS, "light"),
        ("e04", E04_RATE, None, E04_SECONDS, "e04"),
    ];
    for block in unique_blocks {
        for (scenario, rate, high, seconds, mix) in scenarios {
            let mut policies: Vec<&str> = POLICIES.to_vec();
            PyRandom::from_str(&format!("pb26-{scenario}-{block}")).shuffle(&mut policies);
            for policy in policies {
                let rates = match high {
                    Some(h) => format!("{rate}-{h}"),
                    None => rate.to_string(),
                };
                let name = format!("{prefix}-{scenario}-{rates}-{policy}-b{block}");
                let config = if policy == "lrt-decay" {
                    "config/frozen/proxy-lrt-decay.json"
                } else {
                    "config/frozen/proxy.json"
                };
                let rate_s = rate.to_string();
                let sec_s = seconds.to_string();
                let mut env = pilot_env(
                    &name, &rate_s, &sec_s, mix, "pool", "none", 200, config, E04_SEED, policy,
                );
                set_env_pair(&mut env, "RESULTS", RESULTS);
                set_env_pair(&mut env, "SCENARIO", &scenario.to_uppercase());
                set_env_pair(
                    &mut env,
                    "HIGH_RATE",
                    &high.map(|h| h.to_string()).unwrap_or_default(),
                );
                runs.push((name, env));
            }
        }
    }
    runs
}

pub fn pb26_records(root: &Path) -> Records {
    Records::new_raw(
        root.to_path_buf(),
        RecordsMode::Pb26 {
            expected_ncpu: NCPU_CONST,
            expected_mem: MEM_TOTAL_CONST,
        },
    )
}

#[derive(Parser)]
#[command(
    about = "Run the PB-26 evaluation runs for E03 (spike) and E04 (mixed work); plan fixed in EV-240."
)]
struct Cli {
    #[command(subcommand)]
    command: Pb26Cmd,
}

#[derive(Subcommand)]
enum Pb26Cmd {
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

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let is_dry = match &cli.command {
        Pb26Cmd::Run(r) => r.dry_run,
        Pb26Cmd::Report(_) => true,
    };
    if !is_dry {
        if let Err(err) = pb25::refuse_env() {
            eprintln!("pb26: {err}");
            return 1;
        }
        crate::lablock::hold("pb26");
    }
    let root = find_repo_root();
    match cli.command {
        Pb26Cmd::Report(args) => {
            let res_dir = match args.results {
                Some(r) => Path::new(&r).to_path_buf(),
                None => root.join(RESULTS),
            };
            crate::pb26_report::main(&args.prefix, &args.headline, plan, &res_dir)
        }
        Pb26Cmd::Run(args) => {
            let blocks = if args.block.is_empty() {
                BLOCKS.to_vec()
            } else {
                args.block
            };
            let runs = plan(&args.prefix, &blocks);
            let mut records = pb26_records(&root);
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
                    eprintln!("pb26: {err}");
                    1
                }
            }
        }
    }
}
