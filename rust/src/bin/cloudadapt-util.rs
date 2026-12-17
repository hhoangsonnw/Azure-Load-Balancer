use cloudadapt::lablock;
use cloudadapt::pb50::{self, make_run};
use cloudadapt::pb51;
use cloudadapt::pb52;
use cloudadapt::shlex_util;
use rust_decimal::Decimal;
use std::fs::{self, OpenOptions};
use std::path::Path;

fn main() {
    let args: Vec<String> = std::env::args().collect();
    if args.len() < 2 {
        eprintln!("usage: cloudadapt-util <subcommand> ...");
        std::process::exit(2);
    }
    let code = match args[1].as_str() {
        "csv-count" => cmd_csv_count(&args[2..]),
        "csv-row" => cmd_csv_row(&args[2..]),
        "csv-append" => cmd_csv_append(&args[2..]),
        "verify-fd" => cmd_verify_fd(&args[2..]),
        "check-pilot-readers" => cmd_check_pilot_readers(&args[2..]),
        "lablock-guard" => cmd_lablock_guard(&args[2..]),
        "nested-campaign" => cmd_nested_campaign(&args[2..]),
        other => {
            eprintln!("unknown subcommand: {other}");
            2
        }
    };
    std::process::exit(code);
}

fn cmd_csv_count(args: &[String]) -> i32 {
    if args.len() != 2 {
        return 2;
    }
    let path = Path::new(&args[0]);
    let run_id = &args[1];
    if !path.exists() {
        println!("0");
        return 0;
    }
    let Ok(mut rdr) = csv::Reader::from_path(path) else {
        return 1;
    };
    let Ok(headers) = rdr.headers().cloned() else {
        return 1;
    };
    let Some(idx) = headers.iter().position(|h| h == "run_id") else {
        println!("0");
        return 0;
    };
    let mut count = 0usize;
    for rec in rdr.records() {
        let Ok(rec) = rec else {
            return 1;
        };
        if rec.get(idx) == Some(run_id.as_str()) {
            count += 1;
        }
    }
    println!("{count}");
    0
}

fn cmd_csv_row(args: &[String]) -> i32 {
    if args.len() != 2 {
        return 2;
    }
    let path = Path::new(&args[0]);
    let run_id = &args[1];
    if !path.exists() {
        return 3;
    }
    let Ok(mut rdr) = csv::Reader::from_path(path) else {
        return 3;
    };
    let Ok(headers) = rdr.headers().cloned() else {
        return 3;
    };
    let Some(id_idx) = headers.iter().position(|h| h == "run_id") else {
        return 3;
    };
    let mut matches = Vec::new();
    for rec in rdr.records() {
        let Ok(rec) = rec else {
            return 3;
        };
        if rec.get(id_idx) == Some(run_id.as_str()) {
            matches.push(rec);
        }
    }
    if matches.len() != 1 {
        return 3;
    }
    let row = &matches[0];
    for field in ["run_valid", "successes", "attempts", "invalid_reason"] {
        let val = headers
            .iter()
            .position(|h| h == field)
            .and_then(|i| row.get(i))
            .unwrap_or("");
        let clean = val.replace(['\t', '\r', '\n'], " ");
        println!("{clean}");
    }
    0
}

fn cmd_csv_append(args: &[String]) -> i32 {
    if args.len() != 7 {
        return 2;
    }
    let csv_path = Path::new(&args[0]);
    let header_csv = &args[1];
    let run_id = &args[2];
    let valid = &args[3];
    let successes = &args[4];
    let attempts = &args[5];
    let reason = &args[6];

    let headers: Vec<&str> = header_csv.split(',').collect();
    let mut row = vec!["unavailable"; headers.len()];
    let set_col = |row: &mut Vec<&str>, name: &str, val: &'static str| {
        if let Some(i) = headers.iter().position(|&h| h == name) {
            row[i] = val;
        }
    };
    let _ = set_col;
    if let Some(i) = headers.iter().position(|&h| h == "run_id") {
        row[i] = run_id;
    }
    if let Some(i) = headers.iter().position(|&h| h == "attempts") {
        row[i] = attempts;
    }
    if let Some(i) = headers.iter().position(|&h| h == "successes") {
        row[i] = successes;
    }
    if let Some(i) = headers.iter().position(|&h| h == "run_valid") {
        row[i] = valid;
    }
    if let Some(i) = headers.iter().position(|&h| h == "invalid_reason") {
        row[i] = reason;
    }

    let exists = csv_path.exists();
    if let Some(parent) = csv_path.parent() {
        let _ = fs::create_dir_all(parent);
    }
    let Ok(file) = OpenOptions::new().create(true).append(true).open(csv_path) else {
        return 1;
    };
    let mut wtr = csv::Writer::from_writer(file);
    if !exists && wtr.write_record(&headers).is_err() {
        return 1;
    }
    if wtr.write_record(&row).is_err() {
        return 1;
    }
    if wtr.flush().is_err() {
        return 1;
    }
    0
}

fn cmd_verify_fd(args: &[String]) -> i32 {
    if args.len() != 2 {
        return 2;
    }
    let Ok(fd) = args[0].parse::<i32>() else {
        return 2;
    };
    if lablock::verify_fd_matches(fd, Path::new(&args[1])) {
        0
    } else {
        1
    }
}

fn cmd_check_pilot_readers(args: &[String]) -> i32 {
    if args.len() != 2 {
        return 2;
    }
    let folder = Path::new(&args[0]);
    let valid = args[1] == "true";
    let name = folder.file_name().unwrap().to_string_lossy().into_owned();
    let mut run = make_run(
        "pilot", "pf6", "rr", "off", 1, 0.0, 0.0, false, "r0", "x0", "fixture",
    );
    run.id = name.clone();
    run.settings_config = "config/proxy.compose.json".to_string();
    run.worker_config = "config/worker.json".to_string();
    run.min_success = 10000;

    assert_eq!(pb50::valid_folder(folder), valid);
    let (ev_opt, rec_opt) = pb52::read_attempt(&run, folder).expect("read_attempt");
    let evidence = ev_opt.expect("evidence");
    assert_eq!(evidence.valid, valid);
    assert_eq!(rec_opt.is_some(), valid);
    if valid {
        let (run_id, path, data) = pb51::load_valid_run(folder.parent().unwrap(), &run, "fixture")
            .expect("load_valid_run");
        assert_eq!(run_id, name);
        assert_eq!(path, folder);
        let (_, successes, _, _) = pb50::metrics_for(&data, None);
        assert_eq!(successes, Some(10000));
        assert_eq!(
            pb51::measured_duration(&data.summary, "p(95)", "P95").unwrap(),
            Decimal::from(2)
        );
    } else {
        let err = pb51::load_valid_run(folder.parent().unwrap(), &run, "fixture").unwrap_err();
        assert!(err.contains("no valid run"), "unexpected error: {err}");
    }
    assert_eq!(
        fs::read_to_string(folder.join("k6_cpu.log")).unwrap(),
        "160.00%\n"
    );
    let times = fs::read_to_string(folder.join("k6_cpu.log.times")).unwrap();
    assert_eq!(times.lines().count(), 1);
    0
}

fn cmd_lablock_guard(args: &[String]) -> i32 {
    if args.len() != 1 {
        return 2;
    }
    lablock::hold(&args[0]);
    println!("past the guard");
    0
}

fn cmd_nested_campaign(args: &[String]) -> i32 {
    if args.len() != 1 {
        return 2;
    }
    let cwd = std::env::current_dir().unwrap();
    match args[0].as_str() {
        "pb51" => {
            let cmd = pb51::plan("pilot", "pb51")
                .unwrap()
                .into_iter()
                .next()
                .unwrap();
            match pb51::execute_run(&cmd, &cwd, "results/pilot") {
                Ok(code) => code,
                Err(e) => {
                    eprintln!("{e}");
                    1
                }
            }
        }
        "pb52" => {
            let run = pb52::plan(pb52::STAGE, "pb52")
                .unwrap()
                .into_iter()
                .next()
                .unwrap();
            let pilot = std::env::var("PILOT_COMMAND")
                .unwrap_or_else(|_| "experiments/pilot.sh".to_string());
            let pilot_parts = shlex_util::split(&pilot).unwrap();
            let mut cmd_args = vec!["env".to_string(), format!("SCENARIO=pb52-{}", run.scenario)];
            cmd_args.extend(pilot_parts);
            let cmd_str = shlex_util::join(cmd_args.iter().map(|s| s.as_str()));
            match pb50::execute_with_env(&run, &cwd, "results/pilot", &[], Some(&cmd_str)) {
                Ok(code) => code,
                Err(e) => {
                    eprintln!("{e}");
                    1
                }
            }
        }
        _ => 2,
    }
}
