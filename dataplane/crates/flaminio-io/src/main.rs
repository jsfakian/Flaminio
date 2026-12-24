//! `flaminio-io`: the Flaminio data-plane daemon.
//!
//! - `digest`: offline per-chunk checksums on quiesced storage.
//! - `clock-check`: read-only inspection of the explicit physical clock contract.
//! - `node`: qualified, authenticated replicas and targets started through a signed
//!   current-process agent/admin Attach handoff. Legacy `serve`/`replica` starts refuse.

mod cli;
mod epochs;
use flaminio_io::clock;
#[cfg(target_os = "linux")]
mod control;
#[cfg(target_os = "linux")]
mod devices;
mod node;
mod proto;
#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
mod remote;
mod replica;
#[cfg(target_os = "linux")]
mod runtime;
#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
mod scrub_io;
#[cfg(target_os = "linux")]
mod ublk;
#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
mod volume;

use std::process::ExitCode;

fn install_abort_hook() {
    std::panic::set_hook(Box::new(|info| {
        eprintln!("flaminio-io: fatal panic: {info}");
        std::process::abort();
    }));
}

fn main() -> ExitCode {
    install_abort_hook();
    let args: Vec<String> = std::env::args().skip(1).collect();
    let result = match args.first().map(String::as_str) {
        Some("replica") => Err("legacy replica is unsupported; use node --clock-contract PATH for qualified authenticated storage".into()),
        Some("clock-check") => clock::main(&args[1..]),
        Some("digest") => cli::main("digest", &args[1..]),
        Some("node") => node::main(&args[1..]),
        #[cfg(target_os = "linux")]
        _ => ublk::main(args),
        #[cfg(not(target_os = "linux"))]
        _ => Err("node requires a qualified Linux host; del needs Linux (ublk); digest is offline".into()),
    };
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("flaminio-io: {e}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod test_support;

#[cfg(all(test, target_os = "linux"))]
mod panic_tests {
    #[test]
    fn thread_panic_child() {
        if std::env::var_os("FLAMINIO_TEST_ABORT_CHILD").is_none() {
            return;
        }
        super::install_abort_hook();
        let _ = std::thread::spawn(|| panic!("test device thread panic")).join();
    }
    #[test]
    fn device_thread_panic_aborts_the_whole_process() {
        use std::os::unix::process::ExitStatusExt;
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "panic_tests::thread_panic_child", "--nocapture"])
            .env("FLAMINIO_TEST_ABORT_CHILD", "1")
            .current_dir("/tmp")
            .output()
            .unwrap();
        assert_eq!(output.status.signal(), Some(libc::SIGABRT));
        assert!(String::from_utf8_lossy(&output.stderr).contains("fatal panic"));
    }
}
