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

pub(crate) const MAX_ID: u32 = 1_048_575;
pub(crate) const RECORDS: &str = "/run/flaminio/ublk";
const CLEANUP_LIMIT: Duration = Duration::from_secs(5);

pub(crate) fn parse_id(s: &str) -> Option<u32> {
    if s.is_empty()
        || s.len() > 7
        || (s.len() > 1 && s.starts_with('0'))
        || !s.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    s.parse().ok().filter(|id| *id <= MAX_ID)
}

pub(crate) fn nonzero(s: &str) -> Option<u64> {
    if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    s.parse().ok().filter(|v| *v != 0)
}

pub(crate) fn canonical_boot(s: &str) -> bool {
    s.len() == 36
        && s.bytes().enumerate().all(|(i, b)| {
            if [8, 13, 18, 23].contains(&i) {
                b == b'-'
            } else {
                b.is_ascii_digit() || (b'a'..=b'f').contains(&b)
            }
        })
        && s.bytes().any(|b| b != b'0' && b != b'-')
}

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

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) struct Rdev {
    pub major: u32,
    pub minor: u32,
}
impl std::fmt::Display for Rdev {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}:{}", self.major, self.minor)
    }
}
impl Rdev {
    pub(crate) fn parse(s: &str) -> Option<Self> {
        let (major, minor) = s.split_once(':')?;
        let decimal = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
        if !decimal(major) || !decimal(minor) {
            return None;
        }
        Some(Self {
            major: major.parse().ok()?,
            minor: minor.parse().ok()?,
        })
    }
    fn from_raw(rdev: u64) -> Self {
        Self {
            major: libc::major(rdev),
            minor: libc::minor(rdev),
        }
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
        let file = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK)
            .open(path)?;
        let meta = file.metadata()?;
        if !meta.file_type().is_block_device() {
            return Err(io::Error::other("ublk path is not a block device"));
        }
        let rdev = Rdev::from_raw(meta.rdev());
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
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(crate) struct RecordedInfo {
    pub id: u32,
    pub queues: u16,
    pub depth: u16,
    pub bytes: u32,
    pub flags: u64,
    pub uid: u32,
    pub gid: u32,
}
impl From<sys::ublksrv_ctrl_dev_info> for RecordedInfo {
    fn from(i: sys::ublksrv_ctrl_dev_info) -> Self {
        Self {
            id: i.dev_id,
            queues: i.nr_hw_queues,
            depth: i.queue_depth,
            bytes: i.max_io_buf_bytes,
            flags: i.flags,
            uid: i.owner_uid,
            gid: i.owner_gid,
        }
    }
}
#[derive(Clone, Debug)]
pub(crate) struct Record {
    pub volume: String,
    pub instance: u64,
    pub generation: u64,
    pub info: Option<RecordedInfo>,
}
impl Record {
    // Fixed line grammar: VOLUME INSTANCE GEN [ID QUEUES DEPTH BYTES FLAGS UID GID]\n.
    fn encode(&self) -> String {
        let mut s = format!("{} {} {}", self.volume, self.instance, self.generation);
        if let Some(i) = &self.info {
            s.push_str(&format!(
                " {} {} {} {} {} {} {}",
                i.id, i.queues, i.depth, i.bytes, i.flags, i.uid, i.gid
            ));
        }
        s.push('\n');
        s
    }
    pub(crate) fn decode(bytes: &[u8], id: u32) -> Option<Self> {
        if bytes.len() > 4096 || !bytes.ends_with(b"\n") {
            return None;
        }
        let s = std::str::from_utf8(&bytes[..bytes.len() - 1]).ok()?;
        let v: Vec<&str> = s.split(' ').collect();
        if ![3, 10].contains(&v.len()) || !crate::epochs::valid_volume(v[0]) {
            return None;
        }
        let mut r = Self {
            volume: v[0].into(),
            instance: nonzero(v[1])?,
            generation: nonzero(v[2])?,
            info: None,
        };
        if v.len() == 10 {
            let decimal = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
            if !v[3..].iter().all(|s| decimal(s)) || parse_id(v[3])? != id {
                return None;
            }
            r.info = Some(RecordedInfo {
                id,
                queues: v[4].parse().ok()?,
                depth: v[5].parse().ok()?,
                bytes: v[6].parse().ok()?,
                flags: v[7].parse().ok()?,
                uid: v[8].parse().ok()?,
                gid: v[9].parse().ok()?,
            });
            let i = r.info.as_ref()?;
            if i.queues == 0 || i.depth == 0 || i.bytes == 0 {
                return None;
            }
        }
        Some(r)
    }
}

/// Holding this object retains the exclusive directory flock for the whole node process.
pub(crate) struct Records {
    dir: PathBuf,
    _lock: File,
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
        if !m.is_dir() || m.uid() != 0 || m.mode() & 0o7777 != 0o700 {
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
    records
        .remove_temporaries()
        .map_err(|e| format!("remove record temporaries: {e}"))?;
    let deadline = Instant::now() + CLEANUP_LIMIT;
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
            let ctrl = match existing(id, asynchronous) {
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
            let info = ctrl.dev_info();
            if record
                .info
                .as_ref()
                .is_none_or(|saved| *saved != RecordedInfo::from(info))
                || info.flags & sys::UBLK_F_USER_RECOVERY as u64 != 0
            {
                eprintln!("flaminio-io: unknown or mismatched ublk {id} left alone");
                continue;
            }
            if info.state != sys::UBLK_S_DEV_DEAD as u16 {
                retry.push((id, record));
                continue;
            }
            if asynchronous {
                delete_result(id, &records, ctrl.del_dev());
            } else {
                let records = records.clone();
                let (tx, rx) = mpsc::channel();
                thread::spawn(move || {
                    let result = init_control_ring().and_then(|_| ctrl.del_dev());
                    delete_result(id, &records, result);
                    let _ = tx.send(());
                });
                deleting.push((id, rx));
            }
        }
        if retry.is_empty() {
            break;
        }
        if Instant::now() >= deadline {
            for (id, _) in retry {
                eprintln!(
                    "flaminio-io: recorded ublk {id} still not dead after 5 s; keeping record"
                );
            }
            break;
        }
        thread::sleep(
            Duration::from_millis(100).min(deadline.saturating_duration_since(Instant::now())),
        );
        pending = retry;
    }
    if wait_deletes {
        for (id, rx) in deleting {
            if rx
                .recv_timeout(deadline.saturating_duration_since(Instant::now()))
                .is_err()
            {
                eprintln!("flaminio-io: ublk {id} still held open; keeping record");
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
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
