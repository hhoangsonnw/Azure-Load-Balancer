use serde_json::Value;
use std::collections::HashMap;
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicI32, Ordering};

use crate::{lablock, shlex_util};

static RECEIVED_SIG: AtomicI32 = AtomicI32::new(0);
static CHILD_PGID: AtomicI32 = AtomicI32::new(0);

extern "C" fn signal_handler(sig: libc::c_int) {
    let _ = RECEIVED_SIG.compare_exchange(0, sig, Ordering::SeqCst, Ordering::SeqCst);
    let pgid = CHILD_PGID.load(Ordering::SeqCst);
    if pgid > 0 {
        let first = RECEIVED_SIG.load(Ordering::SeqCst);
        if first > 0 {
            unsafe {
                libc::killpg(pgid, first);
            }
        }
    }
}

pub fn host_ready() -> (bool, String) {
    if let Ok(probe) = std::env::var("HOST_PROBE") {
        if !probe.is_empty() {
            let parts = match shlex_util::split(&probe) {
                Ok(p) if !p.is_empty() => p,
                _ => return (false, "host probe failed".to_string()),
            };
            let output = Command::new(&parts[0]).args(&parts[1..]).output();
            let out = match output {
                Ok(o) if o.status.success() => o.stdout,
                _ => return (false, "host probe failed".to_string()),
            };
            let state: Value = match serde_json::from_slice(&out) {
                Ok(v) => v,
                Err(_) => {
                    return (
                        false,
                        "HOST_PROBE must print JSON with ac_power and load1".to_string(),
                    )
                }
            };
            let ac = state.get("ac_power").and_then(|v| v.as_bool()) == Some(true);
            let load = state.get("load1").and_then(|v| v.as_f64()).unwrap_or(99.0);
            return readiness_verdict(ac, load);
        }
    }

    let batt = match Command::new("pmset").args(["-g", "batt"]).output() {
        Ok(o) if o.status.success() => String::from_utf8_lossy(&o.stdout).into_owned(),
        _ => {
            return (
                false,
                "pmset -g batt unavailable; waiting for AC Power".to_string(),
            )
        }
    };
    let ac = batt.contains("AC Power");
    let mut loadavg = [0.0f64; 3];
    let n = unsafe { libc::getloadavg(loadavg.as_mut_ptr(), 3) };
    if n < 1 {
        return (false, "1-minute load unavailable".to_string());
    }
    readiness_verdict(ac, loadavg[0])
}

fn readiness_verdict(ac: bool, load: f64) -> (bool, String) {
    if ac && load < 6.0 {
        (true, "ready".to_string())
    } else if !ac {
        (false, "waiting for AC Power".to_string())
    } else {
        (
            false,
            format!("waiting for 1-minute load below 6 (now {load})"),
        )
    }
}

pub enum PilotOutput {
    Inherit,
    File(std::fs::File),
}

/// Exact port of `pb50.wait_for_pilot(args, cwd=..., env=..., stdout=..., stderr=...)`.
/// Returns `(exit_code_or_neg_signal, Option<interrupted_signal>)`.
pub fn wait_for_pilot(
    args: &[String],
    cwd: &Path,
    env: &HashMap<String, String>,
    stdout_file: Option<std::fs::File>,
    merge_stderr: bool,
) -> std::io::Result<(i32, Option<i32>)> {
    RECEIVED_SIG.store(0, Ordering::SeqCst);
    CHILD_PGID.store(0, Ordering::SeqCst);

    let pass_fd = lablock::pass_fds();

    let mut old_actions: [libc::sigaction; 3] = unsafe { std::mem::zeroed() };
    let sigs = [libc::SIGINT, libc::SIGTERM, libc::SIGHUP];
    unsafe {
        let mut new_action: libc::sigaction = std::mem::zeroed();
        new_action.sa_sigaction = signal_handler as usize;
        libc::sigemptyset(&mut new_action.sa_mask);
        new_action.sa_flags = 0;
        for (idx, &sig) in sigs.iter().enumerate() {
            libc::sigaction(sig, &new_action, &mut old_actions[idx]);
        }
    }

    let result = (|| -> std::io::Result<(i32, Option<i32>)> {
        let mut cmd = Command::new(&args[0]);
        cmd.args(&args[1..]).current_dir(cwd).env_clear().envs(env);
        if let Some(file) = stdout_file {
            if merge_stderr {
                let err_file = file.try_clone()?;
                cmd.stdout(Stdio::from(file));
                cmd.stderr(Stdio::from(err_file));
            } else {
                cmd.stdout(Stdio::from(file));
            }
        }
        unsafe {
            cmd.pre_exec(move || {
                if libc::setsid() == -1 {
                    return Err(std::io::Error::last_os_error());
                }
                if let Some(fd) = pass_fd {
                    // Clear FD_CLOEXEC so the child inherits the lab lock fd.
                    if libc::fcntl(fd, libc::F_SETFD, 0) == -1 {
                        return Err(std::io::Error::last_os_error());
                    }
                }
                Ok(())
            });
        }
        let mut child: Child = cmd.spawn()?;
        let pid = child.id() as libc::pid_t;
        CHILD_PGID.store(pid, Ordering::SeqCst);
        let first = RECEIVED_SIG.load(Ordering::SeqCst);
        if first > 0 {
            unsafe {
                libc::killpg(pid, first);
            }
        }

        let status = loop {
            match child.wait() {
                Ok(s) => break s,
                Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
                Err(e) => return Err(e),
            }
        };

        use std::os::unix::process::ExitStatusExt;
        let code = if let Some(c) = status.code() {
            c
        } else if let Some(sig) = status.signal() {
            -sig
        } else {
            1
        };
        let sig = RECEIVED_SIG.load(Ordering::SeqCst);
        Ok((code, if sig != 0 { Some(sig) } else { None }))
    })();

    CHILD_PGID.store(0, Ordering::SeqCst);
    unsafe {
        for (idx, &sig) in sigs.iter().enumerate() {
            libc::sigaction(sig, &old_actions[idx], std::ptr::null_mut());
        }
    }
    result
}
