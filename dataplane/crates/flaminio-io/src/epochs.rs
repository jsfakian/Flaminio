//! Durable per-volume run marks. Filesystem work happens on the attach driver, never while
//! holding the engine lock; only a fully synced mark permits `Input::Marked`.

use std::collections::BTreeMap;
#[cfg(target_os = "linux")]
use std::fs::OpenOptions;
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::path::{Path, PathBuf};

const MAX_MARK: u64 = 21;

pub(crate) use flaminio_io::text::{decode_epoch as decode, valid_volume};

/// The ordered durability boundary is injectable without adding a production override.
pub(crate) trait MarkFs {
    type File: Write;
    /// Create a private directory if absent and validate its owner/mode without following links.
    fn directory(&self, path: &Path) -> io::Result<bool>;
    fn sync_directory(&self, path: &Path) -> io::Result<()>;
    fn names(&self, path: &Path) -> io::Result<Vec<String>>;
    fn read(&self, path: &Path) -> io::Result<Vec<u8>>;
    fn unlink(&self, path: &Path) -> io::Result<()>;
    fn create(&self, path: &Path) -> io::Result<Self::File>;
    fn sync_file(&self, file: &Self::File) -> io::Result<()>;
    fn rename(&self, from: &Path, to: &Path) -> io::Result<()>;
}

pub(crate) struct DiskFs;

impl MarkFs for DiskFs {
    type File = File;

    fn directory(&self, path: &Path) -> io::Result<bool> {
        #[cfg(target_os = "linux")]
        {
            use std::os::unix::fs::{DirBuilderExt, MetadataExt};
            let created = match fs::DirBuilder::new().mode(0o700).create(path) {
                Ok(()) => true,
                Err(e) if e.kind() == io::ErrorKind::AlreadyExists => false,
                Err(e) => return Err(e),
            };
            let m = fs::symlink_metadata(path)?;
            if !m.is_dir()
                || m.uid() != flaminio_uring::clock::effective_uid()
                || m.mode() & 0o7777 != 0o700
            {
                return Err(io::Error::other(
                    "state directory must be a non-symlink directory owned by this process with mode 0700",
                ));
            }
            Ok(created)
        }
        #[cfg(not(target_os = "linux"))]
        {
            let _ = path;
            Err(io::Error::other("durable run marks require Linux"))
        }
    }

    fn sync_directory(&self, path: &Path) -> io::Result<()> {
        nofollow(path, false)?.sync_all()
    }

    fn names(&self, path: &Path) -> io::Result<Vec<String>> {
        fs::read_dir(path)?
            .filter_map(|entry| match entry {
                Ok(entry) => match entry.file_name().into_string() {
                    Ok(name) => Some(Ok(name)),
                    Err(_) => {
                        eprintln!("flaminio-io: run mark with a non-UTF8 name left alone");
                        None
                    }
                },
                Err(e) => Some(Err(e)),
            })
            .collect()
    }

    fn read(&self, path: &Path) -> io::Result<Vec<u8>> {
        let file = nofollow(path, false)?;
        if !file.metadata()?.is_file() {
            return Err(io::Error::other("run mark is not a regular file"));
        }
        let mut bytes = Vec::new();
        file.take(MAX_MARK + 1).read_to_end(&mut bytes)?;
        Ok(bytes)
    }

    fn unlink(&self, path: &Path) -> io::Result<()> {
        match fs::remove_file(path) {
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
            other => other,
        }
    }

    fn create(&self, path: &Path) -> io::Result<Self::File> {
        nofollow(path, true)
    }

    fn sync_file(&self, file: &Self::File) -> io::Result<()> {
        file.sync_all()
    }

    fn rename(&self, from: &Path, to: &Path) -> io::Result<()> {
        fs::rename(from, to)
    }
}

fn nofollow(path: &Path, create: bool) -> io::Result<File> {
    #[cfg(target_os = "linux")]
    {
        use std::os::unix::fs::OpenOptionsExt;
        let mut options = OpenOptions::new();
        options.custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK);
        if create {
            options.write(true).create_new(true).mode(0o600);
        } else {
            options.read(true);
        }
        options.open(path)
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = (path, create);
        Err(io::Error::other("durable run marks require Linux"))
    }
}

pub(crate) struct RunMarks<F: MarkFs = DiskFs> {
    fs: F,
    dir: PathBuf,
    marks: BTreeMap<String, u64>,
}

impl RunMarks {
    pub fn open(state_dir: &Path) -> Result<Self, String> {
        Self::with_fs(state_dir, DiskFs)
    }
}

impl<F: MarkFs> RunMarks<F> {
    pub(crate) fn with_fs(state_dir: &Path, fs: F) -> Result<Self, String> {
        for dir in [state_dir.to_path_buf(), state_dir.join("epochs")] {
            fs.directory(&dir)
                .map_err(|e| format!("{}: {e}", dir.display()))?;
            // An earlier mkdir may have survived a process exit or failed parent fsync.
            // Existing directories need the same barrier before any mark can be acknowledged.
            let parent = dir
                .parent()
                .filter(|p| !p.as_os_str().is_empty())
                .unwrap_or(Path::new("."));
            fs.sync_directory(parent)
                .map_err(|e| format!("sync {}: {e}", parent.display()))?;
        }
        let dir = state_dir.join("epochs");
        let mut marks = BTreeMap::new();
        for name in fs
            .names(&dir)
            .map_err(|e| format!("list {}: {e}", dir.display()))?
        {
            if let Some(volume) = name.strip_prefix('.').and_then(|s| s.strip_suffix(".tmp")) {
                if valid_volume(volume) {
                    fs.unlink(&dir.join(&name))
                        .map_err(|e| format!("remove stale run mark {name}: {e}"))?;
                }
                continue;
            }
            if !valid_volume(&name) {
                eprintln!("flaminio-io: invalid run mark name {name:?} left alone");
                continue;
            }
            let epoch = fs
                .read(&dir.join(&name))
                .ok()
                .and_then(|bytes| decode(&bytes));
            if epoch.is_none() {
                eprintln!(
                    "flaminio-io: {name}: malformed or unreadable run mark; attaches refused"
                );
            }
            marks.insert(name, epoch.unwrap_or(u64::MAX));
        }
        Ok(Self { fs, dir, marks })
    }

    pub fn snapshot(&self) -> BTreeMap<String, u64> {
        self.marks.clone()
    }

    pub fn check(&self, volume: &str, epoch: u64) -> Result<(), String> {
        if !valid_volume(volume) {
            return Err("invalid volume name".into());
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            epoch,
            self.marks.get(volume).copied().unwrap_or(0),
            0,
        ) {
            return Err("epoch: at or below the volume's durable run mark".into());
        }
        Ok(())
    }

    /// Success means the complete durable sequence finished. The caller may now acknowledge
    /// `Marked`; failure must detach this generation without sending its first Hello.
    pub fn persist(&mut self, volume: &str, epoch: u64) -> Result<(), String> {
        self.check(volume, epoch)?;
        let tmp = self.dir.join(format!(".{volume}.tmp"));
        let result = (|| {
            self.fs.unlink(&tmp)?;
            let mut file = self.fs.create(&tmp)?;
            writeln!(file, "{epoch}")?;
            self.fs.sync_file(&file)?;
            drop(file);
            self.fs.rename(&tmp, &self.dir.join(volume))?;
            self.fs.sync_directory(&self.dir)
        })();
        if let Err(e) = result {
            if let Err(cleanup) = self.fs.unlink(&tmp) {
                eprintln!("flaminio-io: {volume}: remove failed run mark temporary: {cleanup}");
            }
            return Err(format!("run mark: {e}"));
        }
        self.marks.insert(volume.to_string(), epoch);
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::RefCell;
    use std::rc::Rc;

    struct Temp(PathBuf);
    impl Temp {
        fn new() -> Self {
            static NEXT: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
            Self(std::env::temp_dir().join(format!(
                "flaminio-mark-order-{}-{}",
                std::process::id(),
                NEXT.fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            )))
        }
    }
    impl Drop for Temp {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }
    #[derive(Default)]
    struct Trace {
        events: Vec<String>,
        fail: Option<String>,
    }
    impl Trace {
        fn step(&mut self, step: String) -> io::Result<()> {
            self.events.push(step.clone());
            if self.fail.as_ref() == Some(&step) {
                // A one-shot failure also lets the real cleanup run.
                self.fail = None;
                return Err(io::Error::other(format!("injected {step}")));
            }
            Ok(())
        }
    }
    struct RecordingFs(Rc<RefCell<Trace>>);
    struct RecordingFile {
        file: File,
        trace: Rc<RefCell<Trace>>,
        written: bool,
    }
    impl Write for RecordingFile {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            if !self.written {
                self.trace.borrow_mut().step("write".into())?;
                self.written = true;
            }
            self.file.write(data)
        }
        fn flush(&mut self) -> io::Result<()> {
            self.file.flush()
        }
    }
    impl RecordingFs {
        fn step(&self, op: &str, path: &Path) -> io::Result<()> {
            self.0.borrow_mut().step(format!("{op}:{}", path.display()))
        }
    }
    impl MarkFs for RecordingFs {
        type File = RecordingFile;
        fn directory(&self, path: &Path) -> io::Result<bool> {
            self.step("directory", path)?;
            DiskFs.directory(path)
        }
        fn sync_directory(&self, path: &Path) -> io::Result<()> {
            self.step("sync-directory", path)?;
            DiskFs.sync_directory(path)
        }
        fn names(&self, path: &Path) -> io::Result<Vec<String>> {
            DiskFs.names(path)
        }
        fn read(&self, path: &Path) -> io::Result<Vec<u8>> {
            DiskFs.read(path)
        }
        fn unlink(&self, path: &Path) -> io::Result<()> {
            self.step("unlink", path)?;
            DiskFs.unlink(path)
        }
        fn create(&self, path: &Path) -> io::Result<Self::File> {
            self.step("create-exclusive", path)?;
            Ok(RecordingFile {
                file: DiskFs.create(path)?,
                trace: self.0.clone(),
                written: false,
            })
        }
        fn sync_file(&self, file: &Self::File) -> io::Result<()> {
            self.0.borrow_mut().step("sync-file".into())?;
            DiskFs.sync_file(&file.file)
        }
        fn rename(&self, from: &Path, to: &Path) -> io::Result<()> {
            self.step("rename", to)?;
            DiskFs.rename(from, to)
        }
    }

    #[test]
    fn mark_durability_has_every_directory_and_file_barrier_in_order() {
        let temp = Temp::new();
        let trace = Rc::new(RefCell::new(Trace::default()));
        let mut marks = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone())).unwrap();
        let dir = temp.0.join("epochs");
        assert_eq!(
            trace.borrow().events,
            [
                format!("directory:{}", temp.0.display()),
                format!("sync-directory:{}", temp.0.parent().unwrap().display()),
                format!("directory:{}", dir.display()),
                format!("sync-directory:{}", temp.0.display()),
            ]
        );
        let tmp = dir.join(".v.tmp");
        fs::write(&tmp, "left over before rename").unwrap();
        trace.borrow_mut().events.clear();
        marks.persist("v", 17).unwrap();
        assert_eq!(
            trace.borrow().events,
            [
                format!("unlink:{}", tmp.display()),
                format!("create-exclusive:{}", tmp.display()),
                "write".into(),
                "sync-file".into(),
                format!("rename:{}", dir.join("v").display()),
                format!("sync-directory:{}", dir.display()),
            ]
        );
        assert_eq!(marks.snapshot().get("v"), Some(&17));
        assert_eq!(fs::read(dir.join("v")).unwrap(), b"17\n");
        assert!(!tmp.exists());
    }

    fn check_startup_retry(state_parent: bool) {
        let temp = Temp::new();
        let parent = if state_parent {
            temp.0.parent().unwrap()
        } else {
            &temp.0
        };
        let failure = format!("sync-directory:{}", parent.display());
        let trace = Rc::new(RefCell::new(Trace::default()));
        // Every retry uses the same real directories left by mkdir before the failed
        // parent fsync. No successful initializer may reach the attach driver's Marked.
        for _ in 0..3 {
            trace.borrow_mut().fail = Some(failure.clone());
            let error = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone()))
                .err()
                .expect("startup must retry the failed parent barrier");
            assert!(error.starts_with(&format!("sync {}: injected", parent.display())));
            assert!(!temp.0.join("epochs/v").exists());
            assert!(!trace.borrow().events.iter().any(|e| e == "sync-file"));
        }
        trace.borrow_mut().events.clear();
        let mut marks = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone())).unwrap();
        assert_eq!(trace.borrow().events, startup_events(&temp.0));
        marks.persist("v", 17).unwrap();
        assert_eq!(marks.snapshot().get("v"), Some(&17));
    }

    #[test]
    fn startup_retries_state_parent_barrier_after_repeated_failures() {
        check_startup_retry(true);
    }

    #[test]
    fn startup_retries_epochs_parent_barrier_after_repeated_failures() {
        check_startup_retry(false);
    }

    fn startup_events(state: &Path) -> Vec<String> {
        vec![
            format!("directory:{}", state.display()),
            format!("sync-directory:{}", state.parent().unwrap().display()),
            format!("directory:{}", state.join("epochs").display()),
            format!("sync-directory:{}", state.display()),
        ]
    }

    fn check_interrupted_startup(interrupted_directory: &str) {
        let temp = Temp::new();
        // Model a process exit after mkdir but before the matching parent fsync.
        assert!(DiskFs.directory(&temp.0).unwrap());
        if interrupted_directory == "epochs" {
            DiskFs.sync_directory(temp.0.parent().unwrap()).unwrap();
            assert!(DiskFs.directory(&temp.0.join("epochs")).unwrap());
        }
        let trace = Rc::new(RefCell::new(Trace::default()));
        let mut marks = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone())).unwrap();
        assert_eq!(trace.borrow().events, startup_events(&temp.0));
        marks.persist("v", 17).unwrap();
        assert_eq!(marks.snapshot().get("v"), Some(&17));
    }

    #[test]
    fn startup_syncs_existing_state_after_interrupted_initialization() {
        check_interrupted_startup("state");
    }

    #[test]
    fn startup_syncs_existing_epochs_after_interrupted_initialization() {
        check_interrupted_startup("epochs");
    }

    #[test]
    fn each_persist_failure_leaves_no_temporary_or_acknowledged_mark_and_can_retry() {
        for operation in [
            "unlink",
            "create-exclusive",
            "write",
            "sync-file",
            "rename",
            "sync-directory",
        ] {
            let temp = Temp::new();
            let trace = Rc::new(RefCell::new(Trace::default()));
            let mut marks = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone())).unwrap();
            let dir = temp.0.join("epochs");
            let tmp = dir.join(".v.tmp");
            let failure = match operation {
                "write" | "sync-file" => operation.into(),
                "unlink" | "create-exclusive" => format!("{operation}:{}", tmp.display()),
                "rename" => format!("rename:{}", dir.join("v").display()),
                _ => format!("sync-directory:{}", dir.display()),
            };
            trace.borrow_mut().fail = Some(failure);
            let error = marks.persist("v", 17).unwrap_err();
            assert!(
                error.starts_with("run mark: injected"),
                "{operation}: {error}"
            );
            assert!(!marks.snapshot().contains_key("v"), "{operation}");
            assert!(!tmp.exists(), "{operation}");
            // Directory sync may fail after rename. A retry in this process must still use
            // the complete sequence, and reopening must conservatively retain that mark.
            let reopened = RunMarks::open(&temp.0).unwrap();
            if operation == "sync-directory" {
                assert!(reopened.check("v", 17).is_err());
            }
            marks.persist("v", 18).unwrap();
            assert_eq!(marks.snapshot().get("v"), Some(&18));
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn startup_removes_stray_temporaries_and_confines_bad_marks_to_their_volume() {
        use std::os::unix::fs::{PermissionsExt, symlink};
        let temp = Temp::new();
        drop(RunMarks::open(&temp.0).unwrap());
        let dir = temp.0.join("epochs");
        let outside = temp.0.join("outside");
        fs::write(&outside, "do not touch").unwrap();
        symlink(&outside, dir.join(".v.tmp")).unwrap();
        fs::write(dir.join("bad"), "01\n").unwrap();
        fs::write(dir.join("huge"), vec![b'1'; 4097]).unwrap();
        symlink(&outside, dir.join("linked")).unwrap();
        let marks = RunMarks::open(&temp.0).unwrap();
        for volume in ["bad", "huge", "linked"] {
            assert!(marks.check(volume, u64::MAX).is_err());
        }
        assert!(marks.check("other", 1).is_ok());
        assert!(!dir.join(".v.tmp").symlink_metadata().is_ok());
        assert_eq!(fs::read_to_string(&outside).unwrap(), "do not touch");
        fs::set_permissions(&dir, fs::Permissions::from_mode(0o755)).unwrap();
        assert!(RunMarks::open(&temp.0).is_err());
        fs::set_permissions(&dir, fs::Permissions::from_mode(0o700)).unwrap();
        let link = temp.0.join("link");
        symlink(&temp.0, &link).unwrap();
        assert!(RunMarks::open(&link).is_err());
    }

    #[test]
    fn actual_attach_driver_acknowledges_only_a_complete_mark_and_tears_down_each_failed_generation()
     {
        use crate::runtime::{Node, Runtime};
        use crate::test_support::Fixture;
        use flaminio_node::engine::Input;
        use flaminio_uring::EventFd;
        use std::sync::Arc;
        use std::time::{Duration, Instant};
        for operation in [
            "success",
            "unlink",
            "create-exclusive",
            "write",
            "sync-file",
            "rename",
            "sync-directory",
        ] {
            let fixture = Fixture::unattached(None);
            let fd = Arc::new(EventFd::new().unwrap());
            let wake = {
                let fd = fd.clone();
                Arc::new(move || fd.signal()) as Arc<dyn Fn() + Send + Sync>
            };
            let runtime = Runtime::new(
                fixture.engine.clock_domain().clone(),
                fixture.tx,
                wake,
                "01234567-89ab-cdef-0123-456789abcdef".into(),
                7,
                "fl-a".into(),
                8,
                Default::default(),
                0,
            );
            let node = Arc::new(Node::new(fixture.engine, runtime.clone(), fd));
            let mut reservation = runtime.reserve("v", fixture.proof).unwrap();
            reservation.begun = true;
            let temp = Temp::new();
            let trace = Rc::new(RefCell::new(Trace::default()));
            let mut marks = RunMarks::with_fs(&temp.0, RecordingFs(trace.clone())).unwrap();
            trace.borrow_mut().events.clear();
            let dir = temp.0.join("epochs");
            let tmp = dir.join(".v.tmp");
            trace.borrow_mut().fail = match operation {
                "success" => None,
                "write" | "sync-file" => Some(operation.into()),
                "unlink" | "create-exclusive" => Some(format!("{operation}:{}", tmp.display())),
                "rename" => Some(format!("rename:{}", dir.join("v").display())),
                _ => Some(format!("sync-directory:{}", dir.display())),
            };
            let worker_node = node.clone();
            let worker = std::thread::spawn(move || worker_node.drive(fixture.rx).unwrap());
            let result = crate::ublk::prepare_attachment(
                &node,
                &reservation.entry,
                &mut marks,
                Instant::now() + Duration::from_secs(2),
            );
            runtime.send(Input::Stop);
            worker.join().unwrap();
            let core = node.core.lock().unwrap();
            if operation == "success" {
                assert_eq!(result.unwrap(), 2 << 20);
                assert_eq!(
                    core.attachment_generation("v"),
                    Some(reservation.entry.generation)
                );
                assert_eq!(marks.snapshot().get("v"), Some(&5));
                assert_eq!(
                    trace.borrow().events.last(),
                    Some(&format!("sync-directory:{}", dir.display()))
                );
                assert!(
                    !core.service().store().chunks().is_empty(),
                    "positive control must execute Hello"
                );
            } else {
                assert!(
                    result.unwrap_err().starts_with("run mark: injected"),
                    "{operation}"
                );
                assert!(
                    runtime.registry.lock().unwrap().entries.is_empty(),
                    "{operation}"
                );
                assert!(reservation.entry.data.lock().unwrap().ended, "{operation}");
                assert_eq!(core.attachment_generation("v"), None, "{operation}");
                assert!(
                    core.service().store().chunks().is_empty(),
                    "Hello escaped on {operation}"
                );
                assert!(!marks.snapshot().contains_key("v"), "{operation}");
            }
            assert!(!tmp.exists(), "{operation}");
        }
    }

    #[test]
    fn run_mark_codec_accepts_only_positive_canonical_epochs() {
        assert_eq!(decode(b"1\n"), Some(1));
        assert_eq!(decode(b"18446744073709551615\n"), Some(u64::MAX));
        for bad in [
            b"0".as_slice(),
            b"01",
            b"+1",
            b"1\n\n",
            b"18446744073709551616",
        ] {
            assert_eq!(decode(bad), None);
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn durable_mark_roundtrips_and_is_keyed_by_volume() {
        let path = std::env::temp_dir().join(format!(
            "flaminio-epochs-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let mut marks = RunMarks::open(&path).unwrap();
        marks.persist("pvc-a", 17).unwrap();
        assert!(marks.check("pvc-a", 17).is_err());
        assert!(marks.check("pvc-b", 17).is_ok());
        drop(marks);
        let mut reopened = RunMarks::open(&path).unwrap();
        assert!(reopened.check("pvc-a", 17).is_err());
        reopened.persist("pvc-a", 18).unwrap();
        assert_eq!(fs::read(path.join("epochs/pvc-a")).unwrap(), b"18\n");
        fs::remove_dir_all(path).unwrap();
    }
}
