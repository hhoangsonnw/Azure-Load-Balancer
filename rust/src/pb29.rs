use clap::{Args, Parser, Subcommand, ValueEnum};
use std::collections::BTreeSet;
use std::path::Path;

use crate::pb24::{pilot_env, print_pilot, set_env_pair, validate_identifier, EnvPairs, Records};
use crate::pb25::{self, parse_block_arg, pb25_records, BLOCKS, RESULTS};
use crate::pyrand::PyRandom;
use crate::root::find_repo_root;

pub const E04_RATE: i64 = 2400;
pub const E05_RATE: i64 = 2940;
pub const AC50_RATE: i64 = 2050;
pub const DURATION_SECONDS: i64 = 60;
pub const VUS: i64 = 200;
pub const SEED: i64 = 1;
pub const AC50_WORKER_CONFIG: &str = "config/worker.fault-sample.json";
pub const AC50_FAULTS: &str = "worker1:15:45";

pub const PART_A_VARIANTS: &[(&str, &str)] = &[
    ("full", "config/frozen/proxy.json"),
    (
        "fixed-weights",
        "config/frozen/proxy-halb-fixed-weights.json",
    ),
    ("ignore-class", "config/frozen/proxy-halb-ignore-class.json"),
    ("score-all", "config/frozen/proxy-halb-score-all.json"),
];

pub const PART_B_VARIANTS: &[(&str, &str)] = &[
    ("err-on-pass-on", "config/frozen/proxy.json"),
    ("err-on-pass-off", "config/frozen/proxy-passive-off.json"),
    ("err-off-pass-on", "config/frozen/proxy-halb-error-off.json"),
    (
        "err-off-pass-off",
        "config/frozen/proxy-halb-error-off-passive-off.json",
    ),
];

#[derive(Clone, Copy, Debug, Eq, PartialEq, ValueEnum)]
pub enum PartArg {
    A,
    B,
    E04,
    E05,
    Ac50,
}

impl PartArg {
    pub fn as_str(self) -> &'static str {
        match self {
            PartArg::A => "a",
            PartArg::B => "b",
            PartArg::E04 => "e04",
            PartArg::E05 => "e05",
            PartArg::Ac50 => "ac50",
        }
    }
}

fn plan_part_a_block(
    prefix: &str,
    block: i64,
    scen_slug: &str,
    scen_env: &str,
    rate: i64,
    weak: &str,
) -> Vec<(String, EnvPairs)> {
    let mut variants = PART_A_VARIANTS.to_vec();
    PyRandom::from_str(&format!("pb29-{scen_slug}-{block}")).shuffle(&mut variants);
    let rate_s = rate.to_string();
    let sec_s = DURATION_SECONDS.to_string();
    variants
        .into_iter()
        .map(|(variant, config)| {
            let name = format!("{prefix}-{scen_slug}-{rate}-{variant}-b{block}");
            let mut env = pilot_env(
                &name, &rate_s, &sec_s, "e04", "pool", weak, VUS, config, SEED, "halb",
            );
            set_env_pair(&mut env, "RESULTS", RESULTS);
            set_env_pair(&mut env, "SCENARIO", scen_env);
            (name, env)
        })
        .collect()
}

fn plan_part_b_block(prefix: &str, block: i64) -> Vec<(String, EnvPairs)> {
    let mut variants = PART_B_VARIANTS.to_vec();
    PyRandom::from_str(&format!("pb29-ac50-{block}")).shuffle(&mut variants);
    let rate_s = AC50_RATE.to_string();
    let sec_s = DURATION_SECONDS.to_string();
    variants
        .into_iter()
        .map(|(variant, config)| {
            let name = format!("{prefix}-ac50-{AC50_RATE}-{variant}-b{block}");
            let mut env = pilot_env(
                &name, &rate_s, &sec_s, "light", "pool", "none", VUS, config, SEED, "halb",
            );
            set_env_pair(&mut env, "RESULTS", RESULTS);
            set_env_pair(&mut env, "SCENARIO", "AC50");
            set_env_pair(&mut env, "WORKER_CONFIG", AC50_WORKER_CONFIG);
            set_env_pair(&mut env, "FAULTS", AC50_FAULTS);
            (name, env)
        })
        .collect()
}

pub fn plan(prefix: &str, blocks: &[i64], part: Option<&str>) -> Vec<(String, EnvPairs)> {
    let mut runs = Vec::new();
    let unique_blocks: BTreeSet<i64> = blocks.iter().copied().collect();
    for block in unique_blocks {
        if matches!(part, None | Some("a") | Some("e04")) {
            runs.extend(plan_part_a_block(
                prefix,
                block,
                "e04",
                "E04-ablation",
                E04_RATE,
                "none",
            ));
        }
        if matches!(part, None | Some("a") | Some("e05")) {
            runs.extend(plan_part_a_block(
                prefix,
                block,
                "e05",
                "E05-ablation",
                E05_RATE,
                "a",
            ));
        }
        if matches!(part, None | Some("b") | Some("ac50")) {
            runs.extend(plan_part_b_block(prefix, block));
        }
    }
    runs
}

#[derive(Parser)]
#[command(about = "Run the PB-29 RQ2 HALB ablation and AC-50 2x2 runs (plan fixed in EV-251).")]
struct Cli {
    #[command(subcommand)]
    command: Pb29Cmd,
}

#[derive(Subcommand)]
enum Pb29Cmd {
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
    part: Option<PartArg>,
    #[arg(long)]
    dry_run: bool,
}

#[derive(Args)]
struct ReportArgs {
    #[arg(required = true, value_parser = validate_identifier)]
    prefix: Vec<String>,
    #[arg(long, value_enum)]
    part: Option<PartArg>,
    #[arg(long)]
    results: Option<String>,
}

pub fn cli_main() -> i32 {
    let cli = Cli::parse();
    let is_dry = match &cli.command {
        Pb29Cmd::Run(r) => r.dry_run,
        Pb29Cmd::Report(_) => true,
    };
    if !is_dry {
        if let Err(err) = pb25::refuse_env() {
            eprintln!("pb29: {err}");
            return 1;
        }
        crate::lablock::hold("pb29");
    }
    let root = find_repo_root();
    match cli.command {
        Pb29Cmd::Report(args) => {
            let res_dir = match args.results {
                Some(r) => Path::new(&r).to_path_buf(),
                None => root.join(RESULTS),
            };
            let part = args.part.map(PartArg::as_str);
            crate::pb29_report::main(&args.prefix, part, &res_dir)
        }
        Pb29Cmd::Run(args) => {
            let blocks = if args.block.is_empty() {
                BLOCKS.to_vec()
            } else {
                args.block
            };
            let part = args.part.map(PartArg::as_str);
            let runs = plan(&args.prefix, &blocks, part);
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
                    eprintln!("pb29: {err}");
                    1
                }
            }
        }
    }
}
