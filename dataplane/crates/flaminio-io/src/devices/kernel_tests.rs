//! Opt-in kernel evidence, with memory-only targets and no node, lease or clock authority.
use super::*;
use libublk::io::{BufDescList, UblkDev, UblkQueue};
use libublk::{BufDesc, UblkIORes};
use std::collections::BTreeMap;
use std::process::Command;
use std::rc::Rc;
use std::sync::Mutex;

const WAIT: Duration = Duration::from_secs(10);

fn require_gate() {
    assert_eq!(
        std::env::var("FLAMINIO_UBLK_KERNEL_GATES").as_deref(),
        Ok("1")
    );
    assert_eq!(fs::metadata("/proc/self").expect("current UID").uid(), 0);
    assert_ne!(
        fs::read_link("/proc/self/ns/mnt").expect("current mount namespace"),
        fs::read_link("/proc/1/ns/mnt").expect("host mount namespace"),
        "kernel gates require an isolated mount namespace"
    );
    let metadata =
        fs::symlink_metadata("/run/ublksrvd").expect("private libublk metadata directory");
    assert!(
        trusted_records_directory(metadata.is_dir(), metadata.uid(), metadata.mode()),
        "kernel gates require a root-owned mode 0700 libublk metadata directory"
    );
}

fn inventory() -> Vec<String> {
    let mut names = Vec::new();
    for (directory, prefix) in [
        ("/sys/class/ublk-char", "ublkc"),
        ("/sys/class/block", "ublkb"),
    ] {
        if let Ok(entries) = fs::read_dir(directory) {
            for entry in entries {
                let name = entry.expect("read kernel inventory").file_name();
                let name = name.to_string_lossy();
                if name.starts_with(prefix) {
                    names.push(name.into_owned());
                }
            }
        }
    }
    names.sort();
    names
}

fn wait_until(mut condition: impl FnMut() -> bool) {
    let deadline = Instant::now() + WAIT;
    while !condition() {
        assert!(Instant::now() < deadline, "kernel evidence wait expired");
        thread::sleep(Duration::from_millis(10));
    }
}

struct Scratch {
    directory: PathBuf,
    records: Arc<Records>,
    owned: BTreeMap<u32, RecordedInfo>,
    next: u32,
    run_directory_mode: Option<u32>,
}

impl Scratch {
    fn new() -> Self {
        require_gate();
        assert!(
            Path::new("/dev/ublk-control").exists(),
            "load stock ublk_drv first"
        );
        assert!(
            inventory().is_empty(),
            "refusing a host with pre-existing ublk devices"
        );
        // libublk's run directory is fixed, so refuse stale foreign metadata too.
        let run_directory_mode = match fs::symlink_metadata("/run/ublksrvd") {
            Ok(meta) => {
                assert!(meta.is_dir() && meta.uid() == 0);
                assert!(
                    fs::read_dir("/run/ublksrvd").unwrap().next().is_none(),
                    "refusing pre-existing libublk metadata"
                );
                Some(meta.mode())
            }
            Err(error) if error.kind() == io::ErrorKind::NotFound => None,
            Err(error) => panic!("libublk metadata inventory: {error}"),
        };
        let release = flaminio_uring::device::kernel_release().expect("kernel release");
        println!("kernel={release} async_delete={}", async_delete(&release));
        println!("libublk_metadata_before=[] directory_mode={run_directory_mode:?}");
        let directory = std::env::temp_dir().join(format!(
            "flaminio-ublk-kernel-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("timestamp")
                .as_nanos()
        ));
        fs::DirBuilder::new()
            .mode(0o700)
            .create(&directory)
            .expect("scratch directory");
        let records = Arc::new(Records::open(&directory.join("records")).expect("private records"));
        Self {
            directory,
            records,
            owned: BTreeMap::new(),
            next: 0,
            run_directory_mode,
        }
    }

    fn reserve(&mut self) -> u32 {
        let id = self.next;
        self.next += 1;
        id
    }

    fn add(&mut self, flags: u64) -> UblkCtrl {
        let id = self.reserve();
        let ctrl = add(id, flags).expect("add owned scratch device");
        self.remember(&ctrl);
        ctrl
    }

    fn remember(&mut self, ctrl: &UblkCtrl) {
        let info = recorded_info(ctrl.dev_info());
        println!("owned id={} info={info:?}", info.id);
        assert!(self.owned.insert(info.id, info).is_none());
    }

    fn record(&self, id: u32, info: Option<RecordedInfo>) {
        self.records
            .create(
                id,
                &Record {
                    volume: format!("kernel-{id}"),
                    instance: 1,
                    generation: 1,
                    info,
                },
            )
            .expect("create own private record");
    }

    fn remove(&self, id: u32) {
        match existing(id, deletion_policy()) {
            Ok(ctrl) => {
                assert_eq!(
                    self.owned.get(&id),
                    Some(&recorded_info(ctrl.dev_info())),
                    "ownership changed"
                );
                let _ = ctrl.kill_dev();
                ctrl.del_dev().expect("delete exact owned device");
            }
            Err(error) => assert!(absent(&error), "query owned device: {error:?}"),
        }
    }

    fn finish(&self) {
        for id in self.owned.keys() {
            self.remove(*id);
        }
        assert!(fs::read_dir("/run/ublksrvd").unwrap().next().is_none());
        if let Some(mode) = self.run_directory_mode {
            assert_eq!(fs::symlink_metadata("/run/ublksrvd").unwrap().mode(), mode);
        }
        wait_until(|| inventory().is_empty());
        for id in self.owned.keys() {
            assert!(
                existing(*id, false).is_err_and(|e| absent(&e)),
                "owned id {id} remains"
            );
            assert!(!Path::new(&format!("/run/ublksrvd/{id:04}.json")).exists());
        }
        println!(
            "cleanup=confirmed owned_ids={:?} inventory={:?} libublk_metadata_after=[]",
            self.owned.keys(),
            inventory()
        );
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        // All held block fds and target workers are scoped after Scratch and drop first.
        for (id, info) in &self.owned {
            if let Ok(ctrl) = existing(*id, deletion_policy()) {
                if recorded_info(ctrl.dev_info()) == *info {
                    let _ = ctrl.kill_dev();
                    if let Err(error) = ctrl.del_dev() {
                        eprintln!("cleanup own id {id}: {error}");
                    }
                } else {
                    eprintln!("refusing cleanup of changed identity at owned id {id}");
                }
            }
        }
        if let Err(error) = fs::remove_dir_all(&self.directory) {
            eprintln!("remove private scratch: {error}");
        }
        if self.run_directory_mode.is_none()
            && let Ok(meta) = fs::symlink_metadata("/run/ublksrvd")
            && meta.is_dir()
            && meta.uid() == 0
            && let Ok(mut entries) = fs::read_dir("/run/ublksrvd")
            && entries.next().is_none()
        {
            let _ = fs::remove_dir("/run/ublksrvd");
        }
    }
}

fn add(id: u32, flags: u64) -> Result<UblkCtrl, UblkError> {
    let ctrl = UblkCtrlBuilder::default()
        .name("flaminio-kernel-gate")
        .id(id as i32)
        .nr_queues(1)
        .depth(16)
        .io_buf_bytes(4096)
        .ctrl_flags(flags)
        .dev_flags(UblkFlags::UBLK_DEV_F_ADD_DEV)
        .build()?;
    ctrl.disown();
    Ok(ctrl)
}

struct Target {
    id: u32,
    stop: mpsc::Sender<()>,
    worker: Option<thread::JoinHandle<Result<i32, UblkError>>>,
}

impl Target {
    fn start(ctrl: UblkCtrl) -> Self {
        let id = ctrl.dev_info().dev_id;
        let (stop, stops) = mpsc::channel();
        let stops = Mutex::new(stops);
        let (ready, readiness) = mpsc::channel();
        let worker = thread::spawn(move || {
            // The control ring is thread-local even for a moved, disowned control.
            init_control_ring()?;
            ctrl.run_target(
                |dev| {
                    dev.set_default_params(4 << 20);
                    Ok(())
                },
                |qid, dev: &UblkDev| {
                    let mut buffers = dev.alloc_queue_io_bufs();
                    for buffer in &mut buffers {
                        buffer.as_mut_slice().fill(0);
                    }
                    let buffers = Rc::new(buffers);
                    let queue = UblkQueue::new(qid, dev)
                        .expect("scratch queue")
                        .submit_fetch_commands_unified(BufDescList::Slices(Some(&buffers)))
                        .expect("scratch fetches");
                    queue.wait_and_handle_io(|q, tag, _| {
                        let bytes = (q.get_iod(tag).nr_sectors << 9) as i32;
                        q.complete_io_cmd_unified(
                            tag,
                            BufDesc::Slice(buffers[tag as usize].as_slice()),
                            Ok(UblkIORes::Result(bytes)),
                        )
                        .expect("scratch completion");
                    });
                },
                move |ctrl| {
                    let _ = ready.send(());
                    let deadline = Instant::now() + Duration::from_secs(30);
                    loop {
                        if !matches!(
                            stops
                                .lock()
                                .expect("scratch stop")
                                .recv_timeout(Duration::from_millis(20)),
                            Err(mpsc::RecvTimeoutError::Timeout)
                        ) {
                            break;
                        }
                        // The real CLI may stop this target from another process.
                        if Instant::now() >= deadline
                            || ctrl.read_dev_info().is_err()
                            || ctrl.dev_info().state != sys::UBLK_S_DEV_LIVE as u16
                        {
                            break;
                        }
                    }
                    let _ = ctrl.kill_dev();
                },
            )
        });
        let target = Self {
            id,
            stop,
            worker: Some(worker),
        };
        readiness.recv_timeout(WAIT).expect("scratch target ready");
        wait_until(|| Path::new(&format!("/dev/ublkb{id}")).exists());
        target
    }

    fn held(&self) -> HeldDevice {
        HeldDevice::open(
            Path::new(&format!("/dev/ublkb{}", self.id)),
            Path::new("/sys/class/block"),
            self.id,
        )
        .expect("production held-device identity")
    }

    fn teardown(&mut self) -> Result<(), String> {
        let _ = self.stop.send(());
        if let Some(worker) = self.worker.take() {
            worker
                .join()
                .map_err(|_| "scratch target worker panicked".to_owned())?
                .map_err(|error| format!("scratch target stop: {error}"))?;
        }
        Ok(())
    }

    fn stop(&mut self) {
        self.teardown().expect("scratch target teardown");
    }
}

impl Drop for Target {
    fn drop(&mut self) {
        if let Err(error) = self.teardown() {
            // Startup may already be unwinding; Scratch must still get its cleanup turn.
            let _ = writeln!(io::stderr(), "{error}");
        }
    }
}

// The Go parent owns the control pipe. Its mount cases run in a separate child
// namespace, which must exit before STOP/EOF releases these memory-only targets.
#[test]
#[ignore = "root, explicit opt-in and an otherwise empty ublk host required"]
fn kernel_csi_mount_bridge() {
    assert_eq!(
        std::env::var("FLAMINIO_CSI_UBLK_BRIDGE_CONTROL").as_deref(),
        Ok("1"),
        "bridge requires its Go parent controller"
    );
    let mut scratch = Scratch::new();
    let mut targets = [Target::start(scratch.add(0)), Target::start(scratch.add(0))];
    for target in &targets {
        let held = target.held();
        println!(
            "\nFLAMINIO_CSI_DEVICE {} {} /dev/ublkb{} {} {}",
            std::process::id(),
            target.id,
            target.id,
            held.rdev,
            held.diskseq
        );
    }
    println!("FLAMINIO_CSI_READY");
    io::stdout().flush().expect("bridge identity flush");
    let (signal, signals) = mpsc::channel();
    thread::spawn(move || {
        let mut command = [0; 5];
        let read = io::stdin().read_exact(&mut command);
        let accepted = match read {
            Ok(()) => command == *b"STOP\n",
            Err(error) => error.kind() == io::ErrorKind::UnexpectedEof,
        };
        let _ = signal.send(accepted);
    });
    let accepted = signals.recv_timeout(Duration::from_secs(20));
    for target in &mut targets {
        target.stop();
    }
    scratch.finish();
    assert!(
        accepted.is_ok_and(|valid| valid),
        "bridge control deadline/command"
    );
}

#[test]
fn target_failure_unwinding_reaches_outer_cleanup() {
    const CHILD: &str = "FLAMINIO_UBLK_TARGET_FAILURE_CHILD";
    let Ok(failure) = std::env::var(CHILD) else {
        for failure in ["error", "panic"] {
            let output = Command::new(std::env::current_exe().expect("test executable"))
                .args([
                    "--exact",
                    "devices::kernel_tests::target_failure_unwinding_reaches_outer_cleanup",
                    "--nocapture",
                ])
                .env(CHILD, failure)
                .output()
                .expect("run isolated teardown regression");
            assert!(
                output.status.success(),
                "{failure} worker unwinding failed: {}\n{}",
                output.status,
                String::from_utf8_lossy(&output.stderr)
            );
        }
        return;
    };

    struct Cleanup<'a>(&'a std::cell::Cell<bool>);
    impl Drop for Cleanup<'_> {
        fn drop(&mut self) {
            self.0.set(true);
        }
    }

    let cleaned = std::cell::Cell::new(false);
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        let _cleanup = Cleanup(&cleaned);
        let (stop, _stops) = mpsc::channel();
        let (ready, readiness) = mpsc::channel::<()>();
        let _target = Target {
            id: 0,
            stop,
            worker: Some(thread::spawn(move || {
                drop(ready);
                if failure == "panic" {
                    panic!("injected target worker panic");
                }
                Err(UblkError::OtherError(-libc::EIO))
            })),
        };
        readiness.recv_timeout(WAIT).expect("scratch target ready");
    }));
    assert!(result.is_err(), "startup failure must still be reported");
    assert!(cleaned.get());
}

#[test]
fn explicit_target_stop_reports_worker_error() {
    let (stop, _stops) = mpsc::channel();
    let mut target = Target {
        id: 0,
        stop,
        worker: Some(thread::spawn(|| Err(UblkError::OtherError(-libc::EIO)))),
    };
    assert!(
        std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| target.stop())).is_err(),
        "explicit stop must report the worker failure"
    );
}

struct PendingControls {
    held: Option<HeldDevice>,
    delete: Option<thread::JoinHandle<()>>,
    add: Option<thread::JoinHandle<()>>,
}
impl PendingControls {
    fn release(&mut self) {
        drop(self.held.take());
        for worker in [&mut self.delete, &mut self.add] {
            if let Some(worker) = worker.take()
                && worker.join().is_err()
            {
                eprintln!("owned control worker panicked");
            }
        }
    }
}
impl Drop for PendingControls {
    fn drop(&mut self) {
        self.release();
    }
}

fn wait_child(child: &mut std::process::Child, allowance: Duration) -> std::process::ExitStatus {
    let deadline = Instant::now() + allowance;
    loop {
        if let Some(status) = child.try_wait().expect("wait owned helper") {
            return status;
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            panic!("owned helper timed out");
        }
        thread::sleep(Duration::from_millis(10));
    }
}

fn async_refused_child(id: u32) {
    require_gate();
    let expected = std::env::var("FLAMINIO_UBLK_EXPECTED_RECORD").expect("parent ownership record");
    let expected = Record::decode(expected.as_bytes(), id).expect("parent record grammar");
    assert_eq!(
        expected.info,
        Some(recorded_info(existing(id, false).unwrap().dev_info()))
    );
    let executor = smol::LocalExecutor::new();
    let task = executor.spawn(async move {
        libublk::ctrl_async::UblkCtrlAsync::new_async(
            Some("flaminio-kernel-refused".into()),
            id as i32,
            1,
            16,
            4096,
            0,
            0,
            UblkFlags::UBLK_DEV_F_ADD_DEV,
        )
        .await
        .is_err()
    });
    // The pinned vendor's test_helpers::ublk_join_tasks drives these same control CQEs.
    // No blocking submit: the parent can terminate this child without cancelling a live
    // pointer-bearing command future inside the parent's address space.
    while !task.is_finished() {
        while executor.try_tick() {}
        libublk::with_ctrl_ring_mut(|ring| {
            ring.submit().map_err(UblkError::IOError)?;
            libublk::uring_async::ublk_reap_events_with_handler(ring, |cqe| {
                libublk::uring_async::ublk_wake_task(cqe.user_data(), cqe);
            })?;
            Ok::<_, UblkError>(())
        })
        .expect("drive asynchronous control events");
        thread::sleep(Duration::from_millis(1));
    }
    assert!(
        smol::block_on(task),
        "owned id unexpectedly accepted duplicate ADD"
    );
}

#[test]
#[ignore = "root, explicit opt-in and an otherwise empty ublk host required"]
fn kernel_lifetime_failed_add_and_delete_progress() {
    if let Ok(id) = std::env::var("FLAMINIO_UBLK_REFUSED_ID") {
        async_refused_child(id.parse().expect("parent owned id"));
        return;
    }
    let mut scratch = Scratch::new();
    let ctrl = scratch.add(0);
    let info = recorded_info(ctrl.dev_info());
    let mut target = Target::start(ctrl);
    let before = Instant::now();
    assert!(add(target.id, 0).is_err());
    assert_eq!(
        recorded_info(existing(target.id, false).unwrap().dev_info()),
        info
    );
    assert!(before.elapsed() < Duration::from_secs(2));
    println!(
        "failed_add_sync=survived elapsed_ms={}",
        before.elapsed().as_millis()
    );
    let before = Instant::now();
    let mut child = Command::new(std::env::current_exe().expect("current test binary"))
        .args([
            "--exact",
            "devices::kernel_tests::kernel_lifetime_failed_add_and_delete_progress",
            "--ignored",
            "--nocapture",
        ])
        .env("FLAMINIO_UBLK_REFUSED_ID", target.id.to_string())
        .env(
            "FLAMINIO_UBLK_EXPECTED_RECORD",
            Record {
                volume: "kernel-refused".into(),
                instance: 1,
                generation: 1,
                info: Some(info.clone()),
            }
            .encode(),
        )
        .spawn()
        .expect("bounded asynchronous refused-add helper");
    assert!(wait_child(&mut child, Duration::from_secs(2)).success());
    assert_eq!(
        recorded_info(existing(target.id, false).unwrap().dev_info()),
        info
    );
    assert!(before.elapsed() < Duration::from_secs(2));
    println!(
        "failed_add_async=survived elapsed_ms={}",
        before.elapsed().as_millis()
    );
    let held = target.held();
    println!(
        "held id={} rdev={} diskseq={}",
        target.id, held.rdev, held.diskseq
    );
    target.stop();

    if deletion_policy() {
        existing(target.id, true)
            .unwrap()
            .del_dev()
            .expect("async deletion");
        assert!(
            existing(target.id, false).is_ok(),
            "deleted/open id remains queryable"
        );
        assert!(add(target.id, 0).is_err(), "held id must reject ADD");
        let mut other = Target::start(scratch.add(0));
        let other_held = other.held();
        assert_ne!(
            other_held.rdev, held.rdev,
            "held minor must not be reassigned"
        );
        println!(
            "async_deleted_open=held next_id={} next_rdev={} old_rdev={}",
            other.id, other_held.rdev, held.rdev
        );
        drop(other_held);
        other.stop();
        scratch.remove(other.id);
    }
    drop(held);
    scratch.remove(target.id);

    let mut target = Target::start(scratch.add(0));
    let held = target.held();
    target.stop();
    let id = target.id;
    let (entered, entry) = mpsc::channel();
    let (deleted, deletion) = mpsc::channel();
    let mut pending = PendingControls {
        held: Some(held),
        delete: None,
        add: None,
    };
    pending.delete = Some(thread::spawn(move || {
        let ctrl = existing(id, false).expect("sync delete own control");
        entered.send(()).unwrap();
        let result = ctrl.del_dev().map_err(|e| e.to_string());
        let _ = deleted.send(result);
    }));
    entry.recv_timeout(WAIT).expect("sync delete entered");
    thread::sleep(Duration::from_millis(100));
    let early_delete = deletion.try_recv();
    let delete_pending = matches!(early_delete, Err(mpsc::TryRecvError::Empty));
    assert!(
        existing(id, false).is_ok(),
        "held id answers GET_DEV_INFO during delete"
    );
    let next = scratch.reserve();
    let (added, addition) = mpsc::channel();
    pending.add = Some(thread::spawn(move || {
        let result = add(next, 0).map_err(|e| e.to_string());
        if let Err(mpsc::SendError(Ok(ctrl))) = added.send(result) {
            let _ = ctrl.del_dev();
        }
    }));
    let early = addition.recv_timeout(Duration::from_secs(1));
    let progressed = early.is_ok();
    println!(
        "sync_delete_pending_while_held={delete_pending} add_next_while_held={progressed} id={id} next={next}"
    );
    // Release before every join/assertion: a kernel holding its control mutex is an observed
    // outcome, never permission to strand an uninterruptible control operation.
    pending.release();
    let result = match early {
        Ok(result) => result,
        Err(_) => addition.recv_timeout(WAIT).expect("ADD after last close"),
    };
    if delete_pending {
        deletion
            .recv_timeout(WAIT)
            .expect("sync DEL after last close")
            .expect("sync delete result");
    } else {
        early_delete
            .expect("sync delete worker answered")
            .expect("sync delete result");
    }
    let ctrl = result.expect("next owned ADD");
    scratch.remember(&ctrl);
    println!(
        "sync_control_outcome={} scope=kernel-control-only",
        if delete_pending && !progressed {
            "add-blocked-until-last-close"
        } else {
            "add-progressed"
        }
    );
    scratch.finish();
}

#[test]
#[ignore = "root, explicit opt-in and an otherwise empty ublk host required"]
fn kernel_record_cleanup_and_cli() {
    let mut scratch = Scratch::new();
    let matching = scratch.add(0).dev_info().dev_id;
    scratch.record(matching, scratch.owned.get(&matching).cloned());
    let mut live = Target::start(scratch.add(0));
    scratch.record(live.id, scratch.owned.get(&live.id).cloned());
    let mut kept = vec![live.id];
    for field in ["owner", "flags", "queues"] {
        let id = scratch.add(0).dev_info().dev_id;
        let mut info = scratch.owned[&id].clone();
        match field {
            "owner" => info.uid += 1,
            "flags" => info.flags ^= 1,
            _ => info.queues += 1,
        }
        scratch.record(id, Some(info));
        kept.push(id);
    }
    let unrecorded = scratch.add(0).dev_info().dev_id;
    kept.push(unrecorded);
    let recovery = scratch
        .add(sys::UBLK_F_USER_RECOVERY as u64)
        .dev_info()
        .dev_id;
    scratch.record(recovery, scratch.owned.get(&recovery).cloned());
    kept.push(recovery);
    let refused_record = scratch.reserve();
    scratch.record(refused_record, None);
    let gone = scratch.add(0).dev_info().dev_id;
    scratch.record(gone, scratch.owned.get(&gone).cloned());
    scratch.remove(gone);
    let before = Instant::now();
    cleanup(scratch.records.clone(), deletion_policy(), true).expect("production cleanup");
    assert!(before.elapsed() < Duration::from_secs(6));
    for id in [matching, gone] {
        assert!(existing(id, false).is_err_and(|e| absent(&e)));
    }
    for id in [matching, refused_record, gone] {
        assert!(!scratch.records.dir.join(id.to_string()).exists());
    }
    for id in &kept {
        assert!(
            existing(*id, false).is_ok(),
            "cleanup removed retained id {id}"
        );
    }
    for id in kept.iter().filter(|id| **id != unrecorded) {
        assert!(scratch.records.dir.join(id.to_string()).exists());
    }
    println!(
        "cleanup_matrix=pass matching_dead_removed={matching} live_kept={} mismatches_kept={:?} unrecorded_kept={unrecorded} recovery_kept={recovery} absent_records_removed={refused_record},{gone}",
        live.id,
        &kept[1..4]
    );
    live.stop();

    let mut held_target = Target::start(scratch.add(0));
    let held = held_target.held();
    held_target.stop();
    let id = held_target.id;
    scratch.record(id, scratch.owned.get(&id).cloned());
    let before = Instant::now();
    cleanup(scratch.records.clone(), false, true).expect("production sync fallback cleanup");
    let elapsed = before.elapsed();
    let retained = scratch.records.dir.join(id.to_string()).exists();
    println!(
        "sync_cleanup_while_held_ms={} record_retained={retained}",
        elapsed.as_millis()
    );
    drop(held);
    assert!(elapsed < Duration::from_secs(6));
    assert!(
        retained,
        "sync cleanup must retain its blocked deletion record"
    );
    wait_until(|| !scratch.records.dir.join(id.to_string()).exists());
    cleanup(scratch.records.clone(), false, true).expect("cleanup after last close");
    assert!(existing(id, false).is_err_and(|e| absent(&e)));

    let cli = std::env::var("FLAMINIO_UBLK_CLI").expect("explicit merged release CLI path");
    assert!(Path::new(&cli).is_absolute());
    let mut cli_target = Target::start(scratch.add(0));
    let cli_id = cli_target.id;
    assert_eq!(
        scratch.owned.get(&cli_id),
        Some(&recorded_info(existing(cli_id, false).unwrap().dev_info()))
    );
    let mut child = Command::new(cli)
        .args(["del", "--id", &cli_id.to_string()])
        .spawn()
        .expect("production del CLI");
    let status = wait_child(&mut child, WAIT);
    cli_target.stop();
    assert!(status.success());
    assert!(existing(cli_id, false).is_err_and(|e| absent(&e)));
    println!(
        "production_del_cli=pass id={cli_id} asynchronous={}",
        deletion_policy()
    );
    scratch.finish();
}
