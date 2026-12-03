//! An eventfd: lets other threads wake a thread that waits on an io_uring.
#![allow(unsafe_code)]

use std::fs::File;
use std::io::{self, Read, Write};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::time::Duration;

/// A non-blocking eventfd. Any thread may signal it; the waiting thread reads it (for
/// example with an io_uring read) to learn it was signalled.
#[derive(Debug)]
pub struct EventFd(File);

impl EventFd {
    pub fn new() -> io::Result<Self> {
        // SAFETY: eventfd takes no pointers; on success the returned descriptor is new and
        // owned by nobody else, so OwnedFd may take it.
        let fd = unsafe { libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK) };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: as above, `fd` is a fresh descriptor that we own.
        Ok(Self(File::from(unsafe { OwnedFd::from_raw_fd(fd) })))
    }

    /// Wakes the waiter. Never blocks: the counter saturating only means a wake-up is pending.
    pub fn signal(&self) {
        let _ = (&self.0).write(&1u64.to_ne_bytes());
    }

    /// Clears pending signals without blocking. Returns whether there were any.
    pub fn drain(&self) -> bool {
        let mut b = [0u8; 8];
        (&self.0).read(&mut b).is_ok()
    }

    /// Wait with nanosecond precision. A signal received before this call remains readable;
    /// only the sole waiter drains it, after ppoll, so timer rearming cannot lose a wake-up.
    pub fn wait(&self, timeout: Duration) -> io::Result<()> {
        let mut fd = libc::pollfd {
            fd: self.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        };
        let ts = libc::timespec {
            tv_sec: timeout.as_secs().min(i64::MAX as u64) as libc::time_t,
            tv_nsec: timeout.subsec_nanos().into(),
        };
        // SAFETY: fd and ts are initialized and live for this call; one pollfd is provided.
        let result = unsafe { libc::ppoll(&mut fd, 1, &ts, std::ptr::null()) };
        if result < 0 {
            let e = io::Error::last_os_error();
            if e.kind() != io::ErrorKind::Interrupted {
                return Err(e);
            }
        }
        self.drain();
        Ok(())
    }
}

impl AsRawFd for EventFd {
    fn as_raw_fd(&self) -> RawFd {
        self.0.as_raw_fd()
    }
}
