# Vendored libublk 0.4.8

Flaminio maintains this copy of [libublk-rs](https://github.com/ublk-org/libublk-rs),
from crates.io version 0.4.8, upstream commit `7ae2f0997d2aa00b58df7a628a013b4d19fbe2c1`.
The archive SHA-256 is `212246283957aba80cbd6f04586d19eb57cf94aa49232c2a8a6b25b72c356239`.
Upstream's MIT and Apache-2.0 licenses remain in `libublk/`.

The approved local changes in `libublk.patch` implement two ownership requirements:

- Mark failed device-lifecycle constructors deleted, in both synchronous and asynchronous
  constructors, so their Drop cannot delete a device they did not add (#74/#15).
- Wait for queue setup in AUTO_BUF_REG mode too, so a failed zero-copy queue prevents START_DEV
  and the caller can stop and drain the other queues (#15).

No helper, privilege-separation, QoS or other upstream changes are included. Both Cargo graphs
patch crates.io to this directory. `check-libublk.py` checks the complete packaged source
inventory and pinned hashes; update provenance and patch deliberately when changing this copy.
The upstream generated Cargo.lock, Cargo.toml.orig and registry-only VCS metadata are omitted.
No external upstream message or pull request was sent.
