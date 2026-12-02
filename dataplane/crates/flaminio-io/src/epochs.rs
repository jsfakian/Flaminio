//! Durable per-volume run marks. Filesystem work happens on the attach driver, never while
//! holding the engine lock; only a fully synced mark permits `Input::Marked`.

use std::collections::BTreeMap;
#[cfg(target_os = "linux")]
use std::fs::OpenOptions;
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::path::{Path, PathBuf};

const MAX_MARK: u64 = 21;

pub(crate) fn valid_volume(volume: &str) -> bool {
    let b = volume.as_bytes();
    (1..=128).contains(&b.len())
        && b[0].is_ascii_alphanumeric()
        && b.iter()
            .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(c))
}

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
            let created = fs
                .directory(&dir)
                .map_err(|e| format!("{}: {e}", dir.display()))?;
            if created {
                let parent = dir
                    .parent()
                    .filter(|p| !p.as_os_str().is_empty())
                    .unwrap_or(Path::new("."));
                fs.sync_directory(parent)
                    .map_err(|e| format!("sync {}: {e}", parent.display()))?;
            }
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
        if epoch == 0 || self.marks.get(volume).is_some_and(|&old| epoch <= old) {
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

fn decode(bytes: &[u8]) -> Option<u64> {
    if bytes.len() as u64 > MAX_MARK {
        return None;
    }
    let digits = bytes.strip_suffix(b"\n").unwrap_or(bytes);
    if digits.is_empty() || digits[0] == b'0' || !digits.iter().all(u8::is_ascii_digit) {
        return None;
    }
    std::str::from_utf8(digits).ok()?.parse().ok()
}

#[cfg(test)]
mod tests {
    use super::*;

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
