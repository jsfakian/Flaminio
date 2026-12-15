//! Direct-mode ublk ownership: held kernel identities, monotone ids and trusted records.
//! Device control and filesystem work in this module never run under runtime locks.
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::unix::fs::{DirBuilderExt, FileTypeExt, MetadataExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::sync::{Arc, mpsc};
use std::thread;
use std::time::{Duration, Instant};

use libublk::ctrl::{UblkCtrl, UblkCtrlBuilder};
use libublk::{UblkError, UblkFlags, sys};

pub(crate) use flaminio_io::text::{MAX_ID, Rdev, Record, RecordedInfo, canonical_boot, parse_id};
pub(crate) const RECORDS: &str = "/run/flaminio/ublk";
const CLEANUP_LIMIT: Duration = Duration::from_secs(5);

#[cfg(test)]
mod kernel_tests;

pub(crate) fn boot_uuid() -> Result<String, String> {
    let boot = fs::read_to_string("/proc/sys/kernel/random/boot_id")
        .map_err(|e| format!("host boot UUID: {e}"))?;
    let boot = boot.trim_end_matches('\n');
    if !canonical_boot(boot) {
        return Err("noncanonical host boot UUID".into());
    }
    Ok(boot.to_string())
}

pub(crate) fn async_delete(release: &str) -> bool {
    let mut parts = release.split('.');
    let Some(major) = parts.next().and_then(|v| v.parse::<u32>().ok()) else {
        return false;
    };
    let Some(minor) = parts.next().and_then(|v| v.parse::<u32>().ok()) else {
        return false;
    };
    (major, minor) >= (6, 9)
}

pub(crate) fn deletion_policy() -> bool {
    flaminio_uring::device::kernel_release().is_ok_and(|s| async_delete(&s))
}

fn rdev_from_raw(rdev: u64) -> Rdev {
    Rdev {
        major: libc::major(rdev),
        minor: libc::minor(rdev),
    }
}

/// The fd belongs to the entry until final root detach, including deposition and stopped.
pub(crate) struct HeldDevice {
    pub _file: File,
    pub rdev: Rdev,
    pub diskseq: u64,
}
impl HeldDevice {
    pub(crate) fn open(path: &Path, sysfs: &Path, id: u32) -> io::Result<Self> {
        if path != Path::new(&format!("/dev/ublkb{id}"))
            && path.file_name().and_then(|s| s.to_str()) != Some(&format!("ublkb{id}"))
        {
            return Err(io::Error::other("device path does not name its ublk disk"));
        }
        let (file, rdev) = Self::open_block(path)?;
        let named = fs::read_to_string(sysfs.join(format!("ublkb{id}/dev")))?;
        if Rdev::parse(named.trim_end_matches('\n')) != Some(rdev) {
            return Err(io::Error::other(
                "held device differs from the kernel's named ublk disk",
            ));
        }
        let diskseq = flaminio_uring::device::disk_sequence(&file)?;
        Ok(Self {
            _file: file,
            rdev,
            diskseq,
        })
    }

    fn open_block(path: &Path) -> io::Result<(File, Rdev)> {
        let file = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK)
            .open(path)?;
        let meta = file.metadata()?;
        if !meta.file_type().is_block_device() {
            return Err(io::Error::other("ublk path is not a block device"));
        }
        Ok((file, rdev_from_raw(meta.rdev())))
    }
}

/// Whether the kernel made ublk disk `id` read-only (issue #79, R3/R6): its sysfs `ro` is 1, as
/// `UBLK_ATTR_READ_ONLY` sets it. A kernel that ignored the attribute fails the create. A
/// read-only device's `/run` record is a writable one's; only the kernel's disk differs.
pub(crate) fn read_only_disk(sysfs: &Path, id: u32) -> io::Result<()> {
    let mut ro = String::new();
    File::open(sysfs.join(format!("ublkb{id}/ro")))?
        .take(8)
        .read_to_string(&mut ro)?;
    if ro != "1\n" {
        return Err(io::Error::other(
            "the kernel did not make the ublk disk read-only",
        ));
    }
    Ok(())
}

pub(crate) fn recorded_info(i: sys::ublksrv_ctrl_dev_info) -> RecordedInfo {
    RecordedInfo {
        id: i.dev_id,
        queues: i.nr_hw_queues,
        depth: i.queue_depth,
        bytes: i.max_io_buf_bytes,
        flags: i.flags,
        uid: i.owner_uid,
        gid: i.owner_gid,
    }
}
/// Holding this object retains the exclusive directory flock for the whole node process.
pub(crate) struct Records {
    dir: PathBuf,
    _lock: File,
}
fn trusted_records_directory(directory: bool, uid: u32, mode: u32) -> bool {
    directory && uid == 0 && mode & 0o7777 == 0o700
}
impl Records {
    pub(crate) fn open(dir: &Path) -> Result<Self, String> {
        if let Some(parent) = dir.parent() {
            match fs::DirBuilder::new().mode(0o700).create(parent) {
                Ok(()) => {}
                Err(e) if e.kind() == io::ErrorKind::AlreadyExists => {}
                Err(e) => return Err(format!("{}: {e}", parent.display())),
            }
            let m = fs::symlink_metadata(parent).map_err(|e| e.to_string())?;
            if !m.is_dir() || m.uid() != 0 || m.mode() & 0o022 != 0 {
                return Err(
                    "ublk records parent must be a root-owned non-writable directory".into(),
                );
            }
        }
        match fs::DirBuilder::new().mode(0o700).create(dir) {
            Ok(()) => {}
            Err(e) if e.kind() == io::ErrorKind::AlreadyExists => {}
            Err(e) => return Err(format!("{}: {e}", dir.display())),
        }
        let m = fs::symlink_metadata(dir).map_err(|e| e.to_string())?;
        if !trusted_records_directory(m.is_dir(), m.uid(), m.mode()) {
            return Err(
                "ublk records directory must be root-owned mode 0700 and not a symlink".into(),
            );
        }
        let lock = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_DIRECTORY | libc::O_CLOEXEC)
            .open(dir)
            .map_err(|e| e.to_string())?;
        let opened = lock.metadata().map_err(|e| e.to_string())?;
        if opened.ino() != m.ino() || opened.dev() != m.dev() {
            return Err("ublk records directory changed while opening".into());
        }
        flaminio_uring::device::lock_exclusive(&lock)
            .map_err(|e| format!("the node is running (ublk records lock): {e}"))?;
        Ok(Self {
            dir: dir.into(),
            _lock: lock,
        })
    }
    pub(crate) fn ids(&self) -> Result<Vec<u32>, String> {
        let mut ids = Vec::new();
        for entry in fs::read_dir(&self.dir).map_err(|e| e.to_string())? {
            let entry = entry.map_err(|e| e.to_string())?;
            let name = entry.file_name();
            if let Some(id) = name.to_str().and_then(parse_id) {
                ids.push(id);
            } else {
                eprintln!("flaminio-io: unrecognized ublk record {name:?} left alone");
            }
        }
        Ok(ids)
    }
    pub(crate) fn first_id(&self, sysfs: &Path, floor: i32) -> Result<u32, String> {
        let mut next = floor.max(0) as u32;
        for id in self.ids()? {
            next = next.max(id + 1);
        }
        match fs::read_dir(sysfs) {
            Ok(entries) => {
                for entry in entries {
                    let entry = entry.map_err(|e| e.to_string())?;
                    if let Some(id) = entry
                        .file_name()
                        .to_str()
                        .and_then(|s| s.strip_prefix("ublkc"))
                        .and_then(parse_id)
                    {
                        next = next.max(id + 1);
                    }
                }
            }
            Err(e) if e.kind() == io::ErrorKind::NotFound => {}
            Err(e) => return Err(format!("scan ublk ids: {e}")),
        }
        Ok(next)
    }
    pub(crate) fn create(&self, id: u32, record: &Record) -> io::Result<()> {
        let mut f = OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC)
            .open(self.dir.join(id.to_string()))?;
        if let Err(e) = f.write_all(record.encode().as_bytes()) {
            let _ = self.remove(id);
            return Err(e);
        }
        Ok(())
    }
    pub(crate) fn update(&self, id: u32, record: &Record) -> io::Result<()> {
        let tmp = self.dir.join(format!(".{id}.tmp"));
        match fs::remove_file(&tmp) {
            Ok(()) => {}
            Err(e) if e.kind() == io::ErrorKind::NotFound => {}
            Err(e) => return Err(e),
        }
        let result = (|| {
            let mut f = OpenOptions::new()
                .write(true)
                .create_new(true)
                .mode(0o600)
                .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC)
                .open(&tmp)?;
            f.write_all(record.encode().as_bytes())?;
            fs::rename(&tmp, self.dir.join(id.to_string()))
        })();
        if result.is_err() {
            let _ = fs::remove_file(tmp);
        }
        result
    }
    pub(crate) fn remove(&self, id: u32) -> io::Result<()> {
        match fs::remove_file(self.dir.join(id.to_string())) {
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
            r => r,
        }
    }
    fn read(&self, id: u32) -> io::Result<Option<Record>> {
        let file = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC)
            .open(self.dir.join(id.to_string()))?;
        if !file.metadata()?.is_file() {
            return Ok(None);
        }
        let mut bytes = Vec::new();
        file.take(4097).read_to_end(&mut bytes)?;
        Ok(Record::decode(&bytes, id))
    }
    fn remove_temporaries(&self) -> io::Result<()> {
        for entry in fs::read_dir(&self.dir)? {
            let entry = entry?;
            let name = entry.file_name();
            if name
                .to_str()
                .and_then(|s| s.strip_prefix('.'))
                .and_then(|s| s.strip_suffix(".tmp"))
                .and_then(parse_id)
                .is_some()
            {
                fs::remove_file(entry.path())?;
            }
        }
        Ok(())
    }
}

pub(crate) fn absent(error: &UblkError) -> bool {
    match error {
        UblkError::OtherError(e) | UblkError::UringIOError(e) => *e == -libc::ENODEV,
        UblkError::IOError(e) => e.raw_os_error() == Some(libc::ENODEV),
        _ => false,
    }
}

pub(crate) fn existing(id: u32, asynchronous: bool) -> Result<UblkCtrl, UblkError> {
    UblkCtrlBuilder::default()
        .id(id as i32)
        .dev_flags(if asynchronous {
            UblkFlags::UBLK_DEV_F_DEL_DEV_ASYNC
        } else {
            UblkFlags::empty()
        })
        .build()
}

fn delete_result(id: u32, records: &Records, result: Result<i32, UblkError>) {
    match result {
        Ok(_) => {
            if let Err(e) = records.remove(id) {
                eprintln!("flaminio-io: remove ublk record {id}: {e}");
            }
        }
        Err(e) if absent(&e) => {
            let _ = records.remove(id);
        }
        Err(e) => eprintln!("flaminio-io: delete ublk {id}: {e}; keeping its record"),
    }
}

/// The owning handle is disowned before any fallible setup, so failed deletion never retries
/// synchronously in Drop. On old kernels only this detached worker can wait for the last close.
fn init_control_ring() -> Result<(), UblkError> {
    // libublk's command ring is thread-local even though its disowned handle is Send.
    libublk::ublk_init_ctrl_task_ring(|ring| {
        if ring.is_none() {
            *ring = Some(
                io_uring::IoUring::<io_uring::squeue::Entry128>::builder()
                    .build(16)
                    .map_err(UblkError::IOError)?,
            );
        }
        Ok(())
    })
}

pub(crate) fn delete(ctrl: UblkCtrl, records: Arc<Records>, asynchronous: bool) {
    let id = ctrl.dev_info().dev_id;
    if asynchronous {
        let result = ctrl.del_dev();
        delete_result(id, &records, result);
    } else {
        thread::spawn(move || {
            let result = init_control_ring().and_then(|_| ctrl.del_dev());
            delete_result(id, &records, result);
        });
    }
}

/// Same trusted policy at startup and offline. The aggregate retry/wait allowance is five
/// seconds; live/unknown/malformed devices are retained, never inferred from a pid or path.
pub(crate) fn cleanup(
    records: Arc<Records>,
    asynchronous: bool,
    wait_deletes: bool,
) -> Result<(), String> {
    cleanup_with(records, asynchronous, wait_deletes, &KernelCleanup)
}

/// The trusted cleanup policy is shared with the fake kernel; only kernel operations and
/// time/waits differ. No cleanup authority or alternate root is exposed outside this module.
trait CleanupOps {
    type Control;
    fn get(&self, id: u32, asynchronous: bool) -> Result<Self::Control, UblkError>;
    fn info(&self, ctrl: &Self::Control) -> sys::ublksrv_ctrl_dev_info;
    fn delete(
        &self,
        ctrl: Self::Control,
        records: Arc<Records>,
        asynchronous: bool,
    ) -> Option<mpsc::Receiver<()>>;
    fn now(&self) -> Instant;
    fn sleep(&self, duration: Duration);
    fn wait(&self, receiver: mpsc::Receiver<()>, duration: Duration) -> bool;
}
struct KernelCleanup;
impl CleanupOps for KernelCleanup {
    type Control = UblkCtrl;
    fn get(&self, id: u32, asynchronous: bool) -> Result<UblkCtrl, UblkError> {
        existing(id, asynchronous)
    }
    fn info(&self, ctrl: &UblkCtrl) -> sys::ublksrv_ctrl_dev_info {
        ctrl.dev_info()
    }
    fn delete(
        &self,
        ctrl: UblkCtrl,
        records: Arc<Records>,
        asynchronous: bool,
    ) -> Option<mpsc::Receiver<()>> {
        let id = ctrl.dev_info().dev_id;
        if asynchronous {
            delete_result(id, &records, ctrl.del_dev());
            None
        } else {
            let (tx, rx) = mpsc::channel();
            thread::spawn(move || {
                let result = init_control_ring().and_then(|_| ctrl.del_dev());
                delete_result(id, &records, result);
                let _ = tx.send(());
            });
            Some(rx)
        }
    }
    fn now(&self) -> Instant {
        Instant::now()
    }
    fn sleep(&self, duration: Duration) {
        thread::sleep(duration);
    }
    fn wait(&self, receiver: mpsc::Receiver<()>, duration: Duration) -> bool {
        receiver.recv_timeout(duration).is_ok()
    }
}
fn cleanup_with<K: CleanupOps>(
    records: Arc<Records>,
    asynchronous: bool,
    wait_deletes: bool,
    kernel: &K,
) -> Result<(), String> {
    records
        .remove_temporaries()
        .map_err(|e| format!("remove record temporaries: {e}"))?;
    let deadline = kernel.now() + CLEANUP_LIMIT;
    let mut pending = Vec::new();
    for id in records.ids()? {
        match records.read(id) {
            Ok(Some(record)) => pending.push((id, record)),
            Ok(None) => eprintln!("flaminio-io: malformed ublk record {id} left alone"),
            Err(e) => eprintln!("flaminio-io: unreadable ublk record {id} left alone: {e}"),
        }
    }
    let mut deleting = Vec::new();
    loop {
        let mut retry = Vec::new();
        for (id, record) in pending {
            let ctrl = match kernel.get(id, asynchronous) {
                Ok(ctrl) => ctrl,
                Err(e) if absent(&e) => {
                    let _ = records.remove(id);
                    continue;
                }
                Err(e) => {
                    eprintln!("flaminio-io: GET_DEV_INFO {id}: {e}; keeping record");
                    continue;
                }
            };
            let info = kernel.info(&ctrl);
            if record
                .info
                .as_ref()
                .is_none_or(|saved| *saved != recorded_info(info))
                || info.flags & sys::UBLK_F_USER_RECOVERY as u64 != 0
            {
                eprintln!("flaminio-io: unknown or mismatched ublk {id} left alone");
                continue;
            }
            if info.state != sys::UBLK_S_DEV_DEAD as u16 {
                retry.push((id, record));
                continue;
            }
            if let Some(rx) = kernel.delete(ctrl, records.clone(), asynchronous) {
                deleting.push((id, rx));
            }
        }
        if retry.is_empty() {
            break;
        }
        if kernel.now() >= deadline {
            for (id, _) in retry {
                eprintln!(
                    "flaminio-io: recorded ublk {id} still not dead after 5 s; keeping record"
                );
            }
            break;
        }
        kernel.sleep(
            Duration::from_millis(100).min(deadline.saturating_duration_since(kernel.now())),
        );
        pending = retry;
    }
    if wait_deletes {
        for (id, rx) in deleting {
            if !kernel.wait(rx, deadline.saturating_duration_since(kernel.now())) {
                eprintln!("flaminio-io: ublk {id} still held open; keeping record");
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::{Cell, RefCell};
    use std::collections::{BTreeMap, BTreeSet};

    struct Temp(PathBuf);
    impl Temp {
        fn new() -> Self {
            static NEXT: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
            let path = std::env::temp_dir().join(format!(
                "flaminio-record-acceptance-{}-{}",
                std::process::id(),
                NEXT.fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            ));
            fs::DirBuilder::new().mode(0o700).create(&path).unwrap();
            Self(path)
        }
        fn records(&self) -> Arc<Records> {
            // Policy tests below vary root ownership facts separately. This non-root fixture
            // begins after directory admission and uses the real no-follow record I/O/flock.
            let lock = File::open(&self.0).unwrap();
            flaminio_uring::device::lock_exclusive(&lock).unwrap();
            Arc::new(Records {
                dir: self.0.clone(),
                _lock: lock,
            })
        }
    }
    impl Drop for Temp {
        fn drop(&mut self) {
            fs::remove_dir_all(&self.0).unwrap();
        }
    }

    #[test]
    fn held_device_open_refuses_symlinks_and_regular_files_before_sysfs() {
        use std::os::unix::fs::symlink;
        let temp = Temp::new();
        let path = temp.0.join("ublkb15");
        let target = temp.0.join("regular");
        fs::write(&target, b"untouched").unwrap();
        symlink(&target, &path).unwrap();
        let sysfs = temp.0.join("absent-sysfs");
        let error = HeldDevice::open(&path, &sysfs, 15).err().unwrap();
        assert_eq!(error.raw_os_error(), Some(libc::ELOOP));
        fs::remove_file(&path).unwrap();
        fs::write(&path, b"untouched").unwrap();
        let error = HeldDevice::open(&path, &sysfs, 15).err().unwrap();
        assert_eq!(error.to_string(), "ublk path is not a block device");
        assert_eq!(fs::read(&target).unwrap(), b"untouched");
        assert_eq!(fs::read(&path).unwrap(), b"untouched");
    }

    #[test]
    fn held_device_open_block_refuses_character_devices() {
        // /dev/null is safe to open read-only but cannot pass the unchanged ublkbN name
        // gate. Exercise the same private syscall/type boundary used by HeldDevice::open.
        let error = HeldDevice::open_block(Path::new("/dev/null"))
            .err()
            .unwrap();
        assert_eq!(error.to_string(), "ublk path is not a block device");
    }

    fn info(id: u32) -> sys::ublksrv_ctrl_dev_info {
        sys::ublksrv_ctrl_dev_info {
            dev_id: id,
            nr_hw_queues: 2,
            queue_depth: 128,
            max_io_buf_bytes: 524288,
            state: sys::UBLK_S_DEV_DEAD as u16,
            ..Default::default()
        }
    }
    fn record(id: u32) -> Record {
        Record {
            volume: "v".into(),
            instance: 1,
            generation: 1,
            info: Some(recorded_info(info(id))),
        }
    }
    struct FakeKernel {
        base: Instant,
        elapsed: Cell<Duration>,
        devices: BTreeMap<u32, sys::ublksrv_ctrl_dev_info>,
        query_errors: BTreeMap<u32, i32>,
        delete_errors: BTreeMap<u32, i32>,
        blocked: BTreeSet<u32>,
        calls: RefCell<Vec<(String, u32)>>,
        waits: RefCell<Vec<Duration>>,
        held: RefCell<Vec<mpsc::Sender<()>>>,
    }
    impl FakeKernel {
        fn new() -> Self {
            Self {
                base: Instant::now(),
                elapsed: Cell::new(Duration::ZERO),
                devices: BTreeMap::new(),
                query_errors: BTreeMap::new(),
                delete_errors: BTreeMap::new(),
                blocked: BTreeSet::new(),
                calls: RefCell::new(Vec::new()),
                waits: RefCell::new(Vec::new()),
                held: RefCell::new(Vec::new()),
            }
        }
    }
    impl CleanupOps for FakeKernel {
        type Control = sys::ublksrv_ctrl_dev_info;
        fn get(&self, id: u32, _: bool) -> Result<Self::Control, UblkError> {
            self.calls.borrow_mut().push(("get".into(), id));
            if let Some(errno) = self.query_errors.get(&id) {
                return Err(UblkError::OtherError(-errno));
            }
            self.devices
                .get(&id)
                .copied()
                .ok_or(UblkError::OtherError(-libc::ENODEV))
        }
        fn info(&self, ctrl: &Self::Control) -> Self::Control {
            *ctrl
        }
        fn delete(
            &self,
            ctrl: Self::Control,
            records: Arc<Records>,
            asynchronous: bool,
        ) -> Option<mpsc::Receiver<()>> {
            let id = ctrl.dev_id;
            self.calls.borrow_mut().push(("delete".into(), id));
            if self.blocked.contains(&id) {
                assert!(!asynchronous);
                let (tx, rx) = mpsc::channel();
                self.held.borrow_mut().push(tx);
                return Some(rx);
            }
            delete_result(
                id,
                &records,
                self.delete_errors
                    .get(&id)
                    .map_or(Ok(0), |errno| Err(UblkError::OtherError(-errno))),
            );
            None
        }
        fn now(&self) -> Instant {
            self.base + self.elapsed.get()
        }
        fn sleep(&self, duration: Duration) {
            self.elapsed.set(self.elapsed.get() + duration);
        }
        fn wait(&self, receiver: mpsc::Receiver<()>, duration: Duration) -> bool {
            self.waits.borrow_mut().push(duration);
            if receiver.try_recv().is_ok() {
                true
            } else {
                self.sleep(duration);
                false
            }
        }
    }

    #[test]
    fn record_files_are_bounded_nofollow_exclusive_and_keep_foreign_targets_unchanged() {
        use std::os::unix::fs::symlink;
        let temp = Temp::new();
        let records = temp.records();
        let outside = temp.0.join("foreign");
        fs::write(&outside, b"untouched").unwrap();
        symlink(&outside, temp.0.join("83")).unwrap();
        assert!(records.create(83, &record(83)).is_err());
        assert!(records.read(83).is_err());
        fs::remove_file(temp.0.join("83")).unwrap();
        records.create(83, &record(83)).unwrap();
        symlink(&outside, temp.0.join(".83.tmp")).unwrap();
        records.update(83, &record(83)).unwrap();
        assert!(records.read(83).unwrap().is_some());
        assert_eq!(fs::read(&outside).unwrap(), b"untouched");
        fs::write(temp.0.join("84"), vec![b'1'; 4097]).unwrap();
        assert!(records.read(84).unwrap().is_none());
        for invalid in ["01", "-1", "1048576", "10000000"] {
            fs::write(temp.0.join(invalid), b"malformed").unwrap();
        }
        let mut ids = records.ids().unwrap();
        ids.sort();
        assert_eq!(ids, [83, 84]);
        assert!(trusted_records_directory(true, 0, 0o40700));
        for facts in [
            (false, 0, 0o700),
            (true, 1, 0o700),
            (true, 0, 0o755),
            (true, 0, 0o1700),
        ] {
            assert!(!trusted_records_directory(facts.0, facts.1, facts.2));
        }
        let second = File::open(&temp.0).unwrap();
        assert!(flaminio_uring::device::lock_exclusive(&second).is_err());
    }

    #[test]
    fn first_id_is_above_present_and_all_recorded_ids_and_respects_the_floor() {
        let temp = Temp::new();
        let records = temp.records();
        let sysfs = temp.0.join("sysfs");
        fs::create_dir(&sysfs).unwrap();
        fs::write(sysfs.join("ublkc9"), b"").unwrap();
        fs::write(temp.0.join("12"), b"malformed but reserves this id").unwrap();
        fs::write(temp.0.join(".999.tmp"), b"ignored").unwrap();
        assert_eq!(records.first_id(&sysfs, -1).unwrap(), 13);
        assert_eq!(records.first_id(&sysfs, 20).unwrap(), 20);
        fs::write(sysfs.join("ublkc1048575"), b"").unwrap();
        assert_eq!(records.first_id(&sysfs, -1).unwrap(), MAX_ID + 1);
        fs::remove_file(sysfs.join("ublkc1048575")).unwrap();
        fs::write(temp.0.join("1048575"), b"unreadable record").unwrap();
        assert_eq!(records.first_id(&sysfs, -1).unwrap(), MAX_ID + 1);
    }

    #[test]
    fn cleanup_only_deletes_recorded_dead_matching_nonrecovery_devices() {
        let temp = Temp::new();
        let records = temp.records();
        let mut kernel = FakeKernel::new();
        for id in 0..15 {
            records.create(id, &record(id)).unwrap();
            kernel.devices.insert(id, info(id));
        }
        // Every identity field matters, with a matching recorded DEAD device as the control.
        kernel.devices.get_mut(&1).unwrap().nr_hw_queues += 1;
        kernel.devices.get_mut(&2).unwrap().queue_depth += 1;
        kernel.devices.get_mut(&3).unwrap().max_io_buf_bytes += 1;
        kernel.devices.get_mut(&4).unwrap().flags = 1 << 20;
        kernel.devices.get_mut(&5).unwrap().owner_uid = 1;
        kernel.devices.get_mut(&6).unwrap().owner_gid = 1;
        kernel.devices.get_mut(&7).unwrap().flags = sys::UBLK_F_USER_RECOVERY as u64;
        kernel.devices.get_mut(&8).unwrap().state = sys::UBLK_S_DEV_LIVE as u16;
        kernel.devices.get_mut(&9).unwrap().dev_id = 90;
        let mut unknown = record(10);
        unknown.info = None;
        records.update(10, &unknown).unwrap();
        kernel.devices.remove(&11); // ENODEV removes only its record
        kernel.query_errors.insert(12, libc::EIO);
        kernel.delete_errors.insert(13, libc::EIO);
        kernel.delete_errors.insert(14, libc::ENODEV);
        kernel.devices.insert(99, info(99)); // unrecorded dead device never queried
        fs::write(temp.0.join("01"), b"invalid name").unwrap();
        fs::write(temp.0.join("15"), vec![b'1'; 4097]).unwrap();
        let before: BTreeMap<_, _> = (1..=13)
            .filter(|id| *id != 11)
            .map(|id| (id, fs::read(temp.0.join(id.to_string())).unwrap()))
            .collect();
        cleanup_with(records.clone(), true, true, &kernel).unwrap();
        let mut deleted: Vec<_> = kernel
            .calls
            .borrow()
            .iter()
            .filter(|(op, _)| op == "delete")
            .map(|(_, id)| *id)
            .collect();
        deleted.sort();
        assert_eq!(deleted, [0, 13, 14]);
        for id in [0, 11, 14] {
            assert!(!temp.0.join(id.to_string()).exists());
        }
        for (id, bytes) in before {
            assert_eq!(fs::read(temp.0.join(id.to_string())).unwrap(), bytes);
        }
        assert_eq!(kernel.elapsed.get(), CLEANUP_LIMIT);
        assert!(
            kernel
                .calls
                .borrow()
                .iter()
                .all(|(_, id)| *id != 99 && *id != 15)
        );
    }

    #[test]
    fn old_kernel_cleanup_has_one_aggregate_wait_and_preserves_blocked_delete_records() {
        let temp = Temp::new();
        let records = temp.records();
        let mut kernel = FakeKernel::new();
        for id in 0..3 {
            records.create(id, &record(id)).unwrap();
            kernel.devices.insert(id, info(id));
            kernel.blocked.insert(id);
        }
        cleanup_with(records.clone(), false, true, &kernel).unwrap();
        assert_eq!(
            *kernel.waits.borrow(),
            [CLEANUP_LIMIT, Duration::ZERO, Duration::ZERO]
        );
        assert_eq!(kernel.elapsed.get(), CLEANUP_LIMIT);
        assert_eq!(records.ids().unwrap().len(), 3);
        let temp = Temp::new();
        let records = temp.records();
        let mut kernel = FakeKernel::new();
        records.create(1, &record(1)).unwrap();
        kernel.devices.insert(1, info(1));
        kernel.blocked.insert(1);
        cleanup_with(records.clone(), false, false, &kernel).unwrap();
        assert!(
            kernel.waits.borrow().is_empty(),
            "startup must never wait for DEL_DEV"
        );
        assert!(temp.0.join("1").exists());
    }
    #[test]
    fn record_identity_and_kernel_release_parsers_are_bounded() {
        assert_eq!(parse_id("1048575"), Some(MAX_ID));
        for s in ["", "01", "-1", "+1", "1048576", "10000000"] {
            assert_eq!(parse_id(s), None);
        }
        for release in ["6.9.0", "6.10.1-custom", "7.0.0"] {
            assert!(async_delete(release));
        }
        for release in ["6.8.12", "6", "6.bad.1", "bad"] {
            assert!(!async_delete(release));
        }
        let record = Record {
            volume: "v".into(),
            instance: 1,
            generation: 2,
            info: Some(RecordedInfo {
                id: 83,
                queues: 2,
                depth: 128,
                bytes: 524288,
                flags: 0,
                uid: 0,
                gid: 0,
            }),
        };
        let bytes = record.encode();
        assert_eq!(
            Record::decode(bytes.as_bytes(), 83).unwrap().info,
            record.info
        );
        assert!(Record::decode(bytes.as_bytes(), 84).is_none());
        assert!(Record::decode(&vec![b'x'; 4097], 83).is_none());
        assert!(Record::decode(b"v 1 0\n", 83).is_none());
        assert!(Record::decode(b"v 1 2 83 2 128 524288 0 0 0 extra\n", 83).is_none());
    }
}
