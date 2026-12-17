use cloudadapt::check_trace::check_trace;
use cloudadapt::root::find_repo_root;

fn main() {
    let root = find_repo_root();
    match check_trace(&root) {
        Ok(msg) => println!("{msg}"),
        Err(problems) => {
            println!("PROBLEMS:");
            for p in problems {
                println!(" - {p}");
            }
            std::process::exit(1);
        }
    }
}
