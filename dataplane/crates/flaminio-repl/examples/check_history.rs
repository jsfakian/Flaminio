//! Checks the block histories of a sealed run (docs/issues/49), and prints the verdict as JSON.
//!
//! `cargo run --release -p flaminio-repl --example check_history -- --manifest PATH`
//!
//! Exits 0 for a pass, 1 for a violation, 2 if undecided or used wrongly.

use std::io::Write;
use std::path::Path;
use std::process::ExitCode;

use flaminio_repl::sim::history::{Report, check_run};

fn main() -> ExitCode {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    let report = match &args[..] {
        [flag, path] if flag == "--manifest" => check_run(Path::new(path)),
        _ => Report::undecided("usage: check_history --manifest PATH"),
    };
    let mut out = std::io::stdout().lock();
    match writeln!(out, "{}", report.to_json()).and_then(|()| out.flush()) {
        Ok(()) => ExitCode::from(report.exit_code()),
        Err(_) => ExitCode::from(2),
    }
}
