use std::path::{Path, PathBuf};

fn looks_like_repo(dir: &Path) -> bool {
    dir.join("go.mod").is_file()
        || dir.join("experiments/lab-lock.sh").is_file()
        || dir.join("docs/agent").is_dir()
}

pub fn find_repo_root() -> PathBuf {
    if let Ok(val) = std::env::var("CLOUDADAPT_ROOT") {
        if !val.is_empty() {
            return PathBuf::from(val);
        }
    }
    if let Ok(cwd) = std::env::current_dir() {
        if looks_like_repo(&cwd) {
            return cwd;
        }
    }
    if let Ok(exe) = std::env::current_exe() {
        for ancestor in exe.ancestors() {
            if looks_like_repo(ancestor) {
                return ancestor.to_path_buf();
            }
        }
    }
    std::env::current_dir().unwrap_or_else(|_| PathBuf::from("."))
}
