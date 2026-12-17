use clap::{Args, Parser, Subcommand};
use std::collections::BTreeSet;
use std::path::Path;

use crate::pb24::{pilot_env, print_pilot, set_env_pair, validate_identifier, EnvPairs, Records};
use crate::pb25::{self, parse_block_arg, pb25_records, BLOCKS, POLICIES, RESULTS};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const E05_RATE: i64 = 2940;
pub const E05_SECONDS: i64 = 60;
pub const E05_SEED: i64 = 1;
pub const H1_POLICIES: &[&str] = &["halb", "lr"];
pub const WEAK: &str = "a";

pub fn plan(prefix: &str, blocks: &[i64], passive_off: bool) -> Vec<(String, EnvPairs)> {
    let mut runs = Vec::new();
    let unique_blocks: BTreeSet<i64> = blocks.iter().copied().collect();
    for block in unique_blocks {
        let mut policies: Vec<&str> = if passive_off {
            H1_POLICIES.to_vec()
        } else {
            POLICIES.to_vec()
        };
        let seed_s = if passive_off {
            format!("pb27-off-{block}")
        } else {
            format!("pb27-{block}")
        };
        PyRandom::from_str(&seed_s).shuffle(&mut policies);
        for policy in policies {
            let off_sfx = if passive_off { "-off" } else { "" };
            let name = format!("{prefix}-e05-{E05_RATE}-{policy}{off_sfx}-b{block}");
            let config = if policy == "lrt-decay" {
                "config/frozen/proxy-lrt-decay.json".to_string()
            } else {
                format!("config/frozen/proxy-weak-a{off_sfx}.json")
            };
            let rate_s = E05_RATE.to_string();
            let sec_s = E05_SECONDS.to_string();
            let mut env = pilot_env(
                &name, &rate_s, &sec_s, "e04", "pool", WEAK, 200, &config, E05_SEED, policy,
            );
            set_env_pair(&mut env, "RESULTS", RESULTS);
            set_env_pair(&mut env, "SCENARIO", "E05");
            runs.push((name, env));
        }
    }
    runs
}

#[derive(Parser)]
#[command(
    about = "Run the PB-27 evaluation runs for E05 (unequal capacity, H1); plan fixed in EV-243."
)]
struct Cli {
    #[command(subcommand)]
    command: Pb27Cmd,
}

#[derive(Subcommand)]
enum Pb27Cmd {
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
    passive_off: bool,
    #[arg(long)]
    dry_run: bool,
}

#[derive(Args)]
struct ReportArgs {
    #[arg(required = true, value_parser = validate_identifier)]
    prefix: Vec<String>,
    #[arg(long)]
    results: Option<String>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let is_dry = match &cli.command {
        Pb27Cmd::Run(r) => r.dry_run,
        Pb27Cmd::Report(_) => true,
    };
    if !is_dry {
        if let Err(err) = pb25::refuse_env() {
            eprintln!("pb27: {err}");
            return 1;
        }
        crate::lablock::hold("pb27");
    }
    let root = find_repo_root();
    match cli.command {
        Pb27Cmd::Report(args) => {
            let res_dir = match args.results {
                Some(r) => Path::new(&r).to_path_buf(),
                None => root.join(RESULTS),
            };
            crate::pb27_report::main(&args.prefix, plan, &res_dir)
        }
        Pb27Cmd::Run(args) => {
            let blocks = if args.block.is_empty() {
                BLOCKS.to_vec()
            } else {
                args.block
            };
            let runs = plan(&args.prefix, &blocks, args.passive_off);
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
                    eprintln!("pb27: {err}");
                    1
                }
            }
        }
    }
}
