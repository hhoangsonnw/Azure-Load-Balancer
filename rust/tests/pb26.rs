use cloudadapt::pb25::BLOCKS;
use cloudadapt::pb26::{self, plan};
use cloudadapt::pb26_report::{label, planned_arrivals, report};
use cloudadapt::root::find_repo_root;
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::fs;
use std::process::Command;
use tempfile::TempDir;

const PINNED_DRY_RUN: &str = "2d0926236191af2dbb7eca4973a80a1d57cd39a3cbb0c1af1b4c59ba882e2d9e";

#[test]
fn plan_counts_and_pinned_dry_run() {
    let runs = plan("demo", BLOCKS);
    assert_eq!(runs.len(), 70);
    let names: HashSet<_> = runs.iter().map(|(n, _)| n).collect();
    assert_eq!(names.len(), 70);

    let exe = env!("CARGO_BIN_EXE_pb26");
    let out = Command::new(exe)
        .args(["run", "pb26dry", "--dry-run"])
        .output()
        .unwrap();
    assert!(out.status.success());
    let sum: String = Sha256::digest(&out.stdout)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    assert_eq!(sum, PINNED_DRY_RUN);

    let arrivals = planned_arrivals(2480.0, 5580.0);
    assert_eq!(arrivals["low1"], 148800.0);
    let _ = (label, pb26::E03_RATE);
}

#[test]
fn pilot_sh_high_rate_validation_and_report() {
    let root = find_repo_root();
    let tmp = TempDir::new().unwrap();
    let stubs = tmp.path().join("stubs");
    fs::create_dir_all(&stubs).unwrap();
    for name in ["go", "docker"] {
        let p = stubs.join(name);
        fs::write(
            &p,
            "#!/bin/sh\necho 'stub: pilot.sh got past its validation' >&2\nexit 99\n",
        )
        .unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(&p, fs::Permissions::from_mode(0o755)).unwrap();
        }
    }
    let out = Command::new("/bin/bash")
        .arg(root.join("experiments/pilot.sh"))
        .arg("x")
        .env_clear()
        .env("PATH", format!("{}:/usr/bin:/bin", stubs.display()))
        .env("HOME", tmp.path())
        .env("RATE", "2480")
        .env("VUS", "200")
        .env("DURATION", "180s")
        .env("SCENARIO", "E03")
        .env("HIGH_RATE", "2480")
        .output()
        .unwrap();
    assert_eq!(out.status.code(), Some(2));
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("HIGH_RATE must be greater than RATE"),
        "{stderr}"
    );
    assert!(!stderr.contains("stub:"));

    let code = report(&["missing".to_string()], &[], plan, tmp.path()).unwrap();
    assert_eq!(code, 1);

    let runs = plan("demo", BLOCKS);
    let e03 = runs
        .iter()
        .find(|(n, _)| n.contains("-e03-"))
        .map(|(_, e)| e)
        .unwrap();
    assert!(e03.iter().any(|(k, v)| k == "HIGH_RATE" && v == "5580"));
    assert!(e03.iter().any(|(k, v)| k == "DURATION" && v == "180s"));
    let e04 = runs
        .iter()
        .find(|(n, _)| n.contains("-e04-"))
        .map(|(_, e)| e)
        .unwrap();
    assert!(e04.iter().any(|(k, v)| k == "HIGH_RATE" && v.is_empty()));

    let out_overflow = Command::new("/bin/bash")
        .arg(root.join("experiments/pilot.sh"))
        .arg("x")
        .env_clear()
        .env("PATH", format!("{}:/usr/bin:/bin", stubs.display()))
        .env("HOME", tmp.path())
        .env("RATE", "2480")
        .env("VUS", "200")
        .env("DURATION", "180s")
        .env("SCENARIO", "E03")
        .env("HIGH_RATE", "18446744073709551617")
        .output()
        .unwrap();
    assert_eq!(out_overflow.status.code(), Some(2));
    let stderr_overflow = String::from_utf8_lossy(&out_overflow.stderr);
    assert!(
        stderr_overflow.contains("HIGH_RATE must be a positive integer"),
        "{stderr_overflow}"
    );
    assert!(!stderr_overflow.contains("stub:"));

    let err = report(
        &["demo".to_string(), "demo".to_string()],
        &[],
        plan,
        tmp.path(),
    )
    .unwrap_err();
    assert!(err.contains("given twice"), "{err}");
}
