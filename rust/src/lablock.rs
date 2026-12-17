use std::ffi::CString;
use std::os::unix::ffi::OsStrExt;
use std::path::{Path, PathBuf};

use crate::root::find_repo_root;

pub const FD: i32 = 9;

pub fn lock_path() -> Option<PathBuf> {
    let home = std::env::var_os("HOME")?;
    if home.is_empty() {
        return None;
    }
    Some(PathBuf::from(home).join(".cloudadapt").join("lab.lock"))
}

pub fn verify_fd_matches(fd: i32, path: &Path) -> bool {
    let c_path = match CString::new(path.as_os_str().as_bytes()) {
        Ok(p) => p,
        Err(_) => return false,
    };
    unsafe {
        let mut st_fd: libc::stat = std::mem::zeroed();
        if libc::fstat(fd, &mut st_fd) != 0 {
            return false;
        }
        let mut st_path: libc::stat = std::mem::zeroed();
        if libc::stat(c_path.as_ptr(), &mut st_path) != 0 {
            return false;
        }
        st_fd.st_dev == st_path.st_dev && st_fd.st_ino == st_path.st_ino
    }
}

pub fn pass_fds() -> Option<i32> {
    let pid_str = std::env::var("CLOUDADAPT_LAB_LOCK_PID").ok()?;
    if pid_str != std::process::id().to_string() {
        return None;
    }
    let lock = lock_path()?;
    let c_lock = CString::new(lock.as_os_str().as_bytes()).ok()?;

    unsafe {
        let probe = libc::open(c_lock.as_ptr(), libc::O_RDWR | libc::O_NOFOLLOW);
        if probe < 0 {
            return None;
        }
        let mut st_fd: libc::stat = std::mem::zeroed();
        let mut st_probe: libc::stat = std::mem::zeroed();
        let same = libc::fstat(FD, &mut st_fd) == 0
            && libc::fstat(probe, &mut st_probe) == 0
            && st_fd.st_dev == st_probe.st_dev
            && st_fd.st_ino == st_probe.st_ino;

        let res = if same {
            if libc::flock(probe, libc::LOCK_EX | libc::LOCK_NB) == 0 {
                None
            } else {
                let err = std::io::Error::last_os_error().raw_os_error();
                if err == Some(libc::EWOULDBLOCK) || err == Some(libc::EAGAIN) {
                    if libc::flock(FD, libc::LOCK_EX | libc::LOCK_NB) == 0 {
                        Some(FD)
                    } else {
                        None
                    }
                } else {
                    None
                }
            }
        } else {
            None
        };
        libc::close(probe);
        res
    }
}

fn find_helper() -> PathBuf {
    if let Ok(cwd) = std::env::current_dir() {
        let p = cwd.join("experiments").join("lab-lock.sh");
        if p.is_file() {
            return p;
        }
    }
    find_repo_root().join("experiments").join("lab-lock.sh")
}

pub fn hold(kind: &str) {
    if pass_fds().is_some() {
        return;
    }
    std::env::remove_var("CLOUDADAPT_LAB_LOCK_PID");
    let helper = find_helper();
    let exe = std::env::current_exe().expect("resolve current executable");
    let args: Vec<String> = std::env::args().skip(1).collect();

    let mut argv_strings = Vec::with_capacity(6 + args.len());
    argv_strings.push("bash".to_string());
    argv_strings.push("-c".to_string());
    argv_strings.push("source \"$1\" || exit; shift; hold_lab \"$@\"".to_string());
    argv_strings.push("lab-lock".to_string());
    argv_strings.push(helper.to_string_lossy().into_owned());
    argv_strings.push(kind.to_string());
    argv_strings.push(exe.to_string_lossy().into_owned());
    argv_strings.extend(args);

    let c_args: Vec<CString> = argv_strings
        .iter()
        .map(|s| CString::new(s.as_str()).expect("nul in arg"))
        .collect();
    let mut ptrs: Vec<*const libc::c_char> = c_args.iter().map(|s| s.as_ptr()).collect();
    ptrs.push(std::ptr::null());

    let c_bash = CString::new("bash").unwrap();
    unsafe {
        libc::execvp(c_bash.as_ptr(), ptrs.as_ptr());
    }
    let err = std::io::Error::last_os_error();
    panic!("execvp bash failed: {err}");
}
