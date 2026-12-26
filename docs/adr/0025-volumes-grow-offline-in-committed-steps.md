# 0025. Volumes grow offline, in committed steps that the next attach serves

- **Status:** Accepted
- **Date:** 2026-12-26 (accepted with the plan of [#70](https://github.com/jsfakian/Flaminio/issues/70) on 2026-11-13; updated
  to what was built)

## Context

Kubernetes makes claims larger. The metadata service, the targets, the replicas' sessions and the ublk device all take a volume's size at
the attach. A replica creates chunks only for a Hello, and a new Hello replaces the target's session, which the target counts as a failure of
that member for every chunk it holds: a running target cannot take new chunks without dropping good copies. Linux 6.6 (ADR 0003) cannot resize
a live ublk device. A large growth does not fit in one etcd transaction.

## Decision

- **A growth is a sequence of steps, each complete in itself.** A step is one conditional transaction. It appends at most 64 whole chunks,
  raises the size in the header, and charges the nodes' ledgers (ADR 0023). It compares the header, the placement gate (ADR 0019), the replica
  gate, the identity mode and each ledger. Nothing records a growth in progress: every committed size is a whole volume, and a request cut short
  leaves a smaller whole one. A step changes no epoch and no earlier chunk. Nothing shrinks a volume.
- **A target serves the size it attached with.** It applies later views to its own chunks and ignores the others; the next attach serves
  them. So the growth is offline: the device takes the new size when an attach creates it.
- **New chunks start as those of a new volume.** Each copy is an initial one, on an exact store, under an operation of its step. A chunk
  serves once every copy is earned, and until then its ISR and its placement do not change.
- **A replica's known size rises only by a Hello that its fence accepts,** and never above the committed size, which the grant states (an older
  metadata service states none, and then nothing is checked). A replica without
  room for the new chunks refuses before its fence moves.
- **A chunk's descriptor keeps the size of its creation.** The bytes of the format are unchanged. The metadata service has the volume's size.
- **Growth is off by default.** The metadata service refuses it without `--volume-expansion`.
- **ext4 grows with `resize2fs`,** on the device that the node plugin has verified and holds (ADR 0022). Raw block needs no tool.

## Alternatives

- **A growth in progress, with chunks added to a running target:** needs a session that takes chunks without a new Hello, and a way out of a growth that is stuck.
- **A new volume and a copy of the data:** a migration, not a growth.
- **A larger header and device alone:** shows chunks that no replica holds.
- **A chunk that serves with some of its copies:** a replica could then not tell a copy that was never made from one that was lost.

## Consequences

- The controller's success changes metadata only. The device and the filesystem grow when the volume is staged again. Online growth and XFS
  need decisions of their own.
- **One missing node stops a new chunk.** If a node of a new chunk is down or full at the attach after a growth, the I/O to that chunk waits
  for it, for ever if it is gone. An ext4 volume then does not mount, and its old data, though safe, cannot be read. The step
  that hangs holds the node plugin's lock, so the other volumes of that node are not staged or unmounted either. The flag stays off outside
  the lab until a pending initial copy can be placed again.
- A volume without a recorded first epoch does not grow: a replica could not tell its own copy from one that an earlier volume of the name left.
- The largest volume is that of the identity records' bound: 2364 chunks with RF 2, which is 591 GiB with chunks of 256 MiB. Volumes read
  by pages are above it, and do not grow.
- After a growth an older data plane cannot serve the volume.
- The descriptors alone do not give a volume's size (#54).
