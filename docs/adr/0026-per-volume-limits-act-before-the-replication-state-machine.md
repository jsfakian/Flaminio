# 0026. Per-volume limits act before the replication state machine

- **Status:** Accepted
- **Date:** 2026-12-26 (accepted with the plan of [#75](https://github.com/jsfakian/Flaminio/issues/75) on 2026-11-13; updated
  to what was built)

## Context

A volume needs limits on requests and bytes that several queues and split requests cannot get around, and that hold after a failover and a
restart. A target fails a session when a request that it sent waits longer than its request timeout, and the ISR then shrinks. So a limit that
delays a request after the target sent it would turn throttling into lost redundancy.

## Decision

- **What counts:** the client's READ and WRITE requests per second, and its bytes per second, reads and writes together. A request is charged once, when it
  is admitted, before the engine splits it at chunk boundaries or replicates it. The one exception: a fast read that is refused after its
  reads takes the slow path, and is charged there again. FLUSH and DISCARD cost nothing.
- **Where:** in the engine, for the volume's target, before the target's state machine and before a fast read. A request without credit waits there, in
  the order of arrival, and keeps its ublk tag. Limits fail no request, and never hold, reorder or drop what a target sends. A maintenance
  target serves no client and has no limits.
- **Buckets:** one for each limited dimension, per volume, empty when a target starts. A burst of 0 is one second of the rate.
- **The policy** comes from the StorageClass, is part of the volume's create identity, and never changes. A data plane says that it enforces limits when it
  reads a volume. The metadata service refuses a limited volume to one that does not.
- **Limits are off by default.** The metadata service refuses new limited volumes without `--qos`. The flag is for a second rollout, once every metadata instance
  and data plane is new; nothing checks that order. It never changes how an existing limited volume is served.
- **A volume that comes back without its limits is never deleted by software.** An older instance drops the limits of a create. The CSI controller and
  `flaminio-meta` then fail and say so. They cannot tell whether that call created the volume, and a wrong delete would lose data.

## Alternatives

- **Counting in units of 4 KiB:** with blocks of 4 KiB this is the byte limit at another scale.
- **Limits in the target's state machine or the transport:** the wait counts against the request timeout, and a busy volume loses replicas.
- **Buckets per queue:** they multiply the limit by the number of queues.
- **A full bucket at the start:** each failover or restart would grant another burst.

## Consequences

- An older metadata instance refuses a limited volume, and scans over all volumes stop at it. The only safe rollback deletes the limited volumes first,
  while every instance is new: an older one deletes such a volume as a damaged one, and its space stays charged until `capacity-init --all`.
- **Waits are long at low limits.** A request can wait for all that came before it: 128 s at 1 request/s with the default depth of 128. Such tasks trip the
  kernel's hung-task warning, so no node that may attach a limited volume may set `kernel.hung_task_panic=1`.
- That a waiting request does not fail rests on the kernel, which starts the timeout of a privileged ublk request again. This is assumed from 6.6 on. Kernels
  on which `make qos-check` has shown it: none yet.
- **A very low request limit can spoil a new ext4 volume:** it is formatted once, within the kubelet's 2 minutes. The guide asks for 100 requests/s or more.
- **A slow unmount holds up the node's other volumes,** since the CSI node plugin handles one request at a time.
- Below about 7 requests/s a volume makes too few writes for its slow replicas to be found (#47).
- Later steps, such as background scheduling, must keep the rule that nothing delays what a target has sent.

## Confirmation

The gate's tests, with a time of their own (`flaminio-node/src/qos.rs`). The engine's tests (`tests/engine/qos.rs`): held writes outlast the request timeout with no
change of the ISR, and each held request is answered once however its target ends. The interop test, for the refusal of a data plane that does not enforce limits. In
the lab `make qos-check`, which has not run.
