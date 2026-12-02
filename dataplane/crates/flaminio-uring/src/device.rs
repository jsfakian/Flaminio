//! Small Linux ownership operations used by the ublk frontend. No device I/O is hidden here.
#![allow(unsafe_code)]

use std::fs::File;
use std::io;
use std::os::fd::AsRawFd;

/// Keep the lock for the open file's lifetime, refusing another process without waiting.
pub fn lock_exclusive(file: &File) -> io::Result<()> {
    // SAFETY: flock takes an integer descriptor and flags, and retains no pointers.
    if unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

/// The kernel's nonzero block-device lifetime sequence, obtained from the held object.
pub fn disk_sequence(file: &File) -> io::Result<u64> {
    let mut sequence = 0u64;
    // BLKGETDISKSEQ = _IOR(0x12, 128, __u64), as in linux/fs.h.
    // SAFETY: sequence is an aligned, initialized u64, writable throughout ioctl.
    if unsafe { libc::ioctl(file.as_raw_fd(), 0x8008_1280, &mut sequence) } < 0 {
        return Err(io::Error::last_os_error());
    }
    if sequence == 0 {
        return Err(io::Error::other("kernel returned a zero disk sequence"));
    }
    Ok(sequence)
}

/// uname's release string; an unparsable result must use synchronous deletion off-thread.
pub fn kernel_release() -> io::Result<String> {
    let mut name = std::mem::MaybeUninit::<libc::utsname>::uninit();
    // SAFETY: uname initializes the complete struct on success.
    if unsafe { libc::uname(name.as_mut_ptr()) } != 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: successful uname initialized name, including a NUL-terminated release array.
    let name = unsafe { name.assume_init() };
    // SAFETY: uname guarantees a NUL-terminated release string inside name.
    let release = unsafe { std::ffi::CStr::from_ptr(name.release.as_ptr()) };
    Ok(release.to_string_lossy().into_owned())
}
