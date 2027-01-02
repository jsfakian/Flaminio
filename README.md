# Flaminio

**Fast, secure, self-healing block storage for Kubernetes.**

Flaminio turns the local disks of your Kubernetes nodes into a replicated, highly available
block storage pool. You add a disk and it joins the pool. You pull a disk and the data moves
somewhere else. You lose a node and your volumes keep serving I/O. You lose a whole cluster
and you restore from an encrypted, immutable backup.

> **Status: replicated Phase-1 system, in the lab.** Metadata over etcd, mutual TLS,
> epoch/ISR fencing, CSI integration, failover and drain are implemented. Replica membership
> is bound to the opened store UUID and a service-owned lifetime ([#90](docs/issues/90/spec.md),
> [protocol](docs/replication-protocol.md)). A new metadata database starts in identity mode
> `LEGACY`; create, attach and replica sessions require administrator enrollment and
> activation. Installation, recovery and operational completeness are still under development;
> the operator, encryption at rest and backups are planned. This is not ready for production
> data. The [2026-11-12 correctness audit](docs/audits/2026-11-12/README.md) records known
> defects, validation evidence and unsupported environments. Historical results are in the
> [MVP plan](docs/mvp-plan.md), [lab guide](docs/lab.md) and [benchmarks](docs/benchmarks/).
> Current replicated-node admission requires the qualified physical clock profile below;
> the historical VM results do not qualify that profile or authorize a VM bypass. Store
> replacement and enrollment were checked once on two physical servers
> ([report](docs/issues/90/report.md)); the shared VMs refuse storage admission.
>
> **Phase 1 under way** ([plan](docs/phase1-plan.md)). The failover and consistency rules
> (in-sync replica sets, epoch fencing, replica-confirmed leases, reconciliation after
> failover) are implemented as a pure state machine and checked by a deterministic simulator
> ([protocol](docs/replication-protocol.md)). The metadata service (Go, on a dedicated etcd)
> runs in the lab on a 3-member etcd cluster with a witness node. In the lab:
> - a partitioned target serves no read after its lease and loses no acknowledged write;
> - Kubernetes uses Flaminio volumes through its CSI driver (shown on k3s before #79; the lab
>   now runs upstream Kubernetes v1.35.0 through kubeadm, the CSI node plugin's only kubelet
>   profile, where the driver deploys; the volume test needs a host qualified for the physical
>   clock profile);
> - when a node is powered off, its pod comes back on the other node with its data in about
>   two minutes;
> - a node can be drained while it serves I/O: its replicas move to another node, verified
>   under load. Volumes that no client holds move too ([#17](docs/issues/17/spec.md); not yet run in
>   the lab);
> - a pod reads its volume at 91% of the raw disk at QD1 (69% at QD32, 55% for 1M sequential:
>   [work in progress](docs/followups.md));
> - a chaos run (replica restarts, partitions, metadata outages, slow links, crashed targets)
>   found no corruption and no I/O error on 2026-10-09. It did not check for lost writes: `make chaos`
>   now checks the histories of four blocks for them ([#49](docs/issues/49/spec.md); not yet run in the lab).

---

## Why another storage system?

Cloud-native block storage usually forces a choice between:

- **Simple but slow.** Easy to install, but each I/O goes through several user/kernel copies and
  protocol hops, and rebuilds copy a whole replica.
- **Fast but heavy.** Excellent performance, but you need dedicated storage experts to run it,
  dedicated hugepages and CPU cores, and a separate operational model.

Flaminio aims to give you **close to raw-device performance**, with the **operational simplicity
of a Kubernetes-native app** and **security turned on by default**.

## Design goals

| Goal | What it means in practice |
|---|---|
| **Performance** | A thread-per-core, shared-nothing data plane in Rust on `io_uring` with direct I/O to raw block devices (no filesystem under the replicas). `ublk` for a low-overhead local block device. Reads come from the local replica when it is in sync. |
| **Security by default** | mTLS on every control and replication link. Per-volume encryption at rest, done on the node that runs the workload, so **replica nodes only ever see ciphertext**. KMS integration, signed releases, a minimal-privilege runtime. |
| **Effortless device lifecycle** | Disks are discovered automatically and claimed by policy. Removing a disk safely drains it first. A disk that fails suddenly is handled the same way as a planned removal, only faster. |
| **Configurable replication** | Replication factor 1–5 per StorageClass, with failure-domain-aware placement (disk, node, rack, zone). Erasure coding is on the roadmap. |
| **Fast, safe failover** | Epoch-based fencing and replica-confirmed leases, so split-brain is impossible by construction. Node-wide out-of-service marks require verified shutdown evidence (default observe-only; see issue #82). Volumes fail over once the old target is fenced (otherwise after a bounded lease timeout). |
| **Fast rebuilds** | Volumes are split into chunks that are spread across the cluster. Rebuilds run many-to-many, and a replica that comes back after a short outage only resyncs the regions it missed. |
| **Disaster recovery** | Crash- and application-consistent snapshots, incremental deduplicated backups to S3-compatible storage (client-side encrypted and optionally immutable), and asynchronous replication to a second cluster. |
| **Data integrity** | End-to-end checksums, background scrubbing, and automatic repair from a healthy replica. |

### Non-goals (for now)

- A shared/distributed filesystem (CephFS-style). RWX comes later through an NFS gateway.
- Object storage.
- Running outside Kubernetes.

## How it works (30-second version)

```
   Pod ──▶ /dev/ublkbN ──▶ Volume Target (on the pod's node)
                             │   encrypts, checksums, fans out writes
              ┌──────────────┼──────────────┐
              ▼              ▼              ▼
          Chunk replica   Chunk replica   Chunk replica      (on different failure domains)
          node-a/nvme0    node-c/nvme1    node-f/nvme0
```

- A **volume** is split into **chunks** (256 MiB by default). Each chunk has *N* replicas placed in
  different failure domains.
  Volumes contain whole chunks, with power-of-two chunk sizes from 1 MiB through 1 GiB;
  [geometry and per-RF admission limits](docs/ARCHITECTURE.md#4-core-concepts) also apply.
- A **Volume Target** runs on the node that uses the volume. It exposes a block device to the pod
  and sends every write to all in-sync replicas of the affected chunk in parallel.
- A small **replicated metadata service**, backed by a dedicated etcd cluster (not the Kubernetes
  one), stores placement, epochs and in-sync sets. It is not consulted on normal reads and
  writes, so I/O keeps running even if it loses quorum. Kubernetes CRDs hold only *intent*
  (what you asked for), not high-churn internal state.
- **Node agents** discover and manage disks, run the replica store, and report health.
  A data node reports the UUID of the store it opened. Membership, sources and cleanup bind
  that exact store, not a reusable node name.

The full design is in **[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)**.

## What using it looks like (target UX)

Let Flaminio claim every empty NVMe disk on storage nodes:

```yaml
apiVersion: storage.flaminio.io/v1alpha1
kind: DevicePolicy
metadata:
  name: nvme-all
spec:
  nodeSelector:
    matchLabels:
      flaminio.io/storage-node: "true"
  deviceSelector:
    type: nvme
    minSize: 100Gi
    mustBeEmpty: true          # never claims a disk that has partitions or a filesystem signature
  deviceClass: fast
```

Define a StorageClass:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: flaminio-fast-r3
provisioner: csi.flaminio.io
allowVolumeExpansion: true
volumeBindingMode: WaitForFirstConsumer
parameters:
  deviceClass: fast
  replicas: "3"
  minInSyncReplicas: "2"       # writes block (they are not silently degraded) below this
  failureDomain: zone          # spread replicas across zones (falls back per policy)
  encryption: "true"
  kmsProvider: vault-prod
  dataLocality: preferred      # try to keep one replica on the consumer's node
  backupPolicy: hourly-s3
```

Remove a disk safely:

```bash
kubectl flaminio disk drain node-c/nvme1      # moves chunks off the disk, then marks it Drained
kubectl flaminio disk release node-c/nvme1    # wipes it (crypto-erase) and gives it back
```

## Comparison (initial positioning)

This is our own early positioning. We need to check it against current releases before we
publish it anywhere.

| | Flaminio (planned) | Longhorn (v1 engine) |
|---|---|---|
| Replica storage | Raw block device, own on-disk format | Sparse files on a host filesystem |
| Data path | Rust, `io_uring`, `ublk` / NVMe-oF | Per-volume engine, iSCSI frontend |
| Replication unit | 256 MiB chunks, declustered | Whole volume replica |
| Rebuild | Many-to-many, dirty-region resync | Mostly full replica rebuild |
| Internal state | Dedicated etcd-backed metadata service, off the I/O path | Kubernetes CRDs (etcd) |
| Fencing | Epochs enforced by replicas | Relies on Kubernetes node/attach state |
| Encryption at rest | Built in, replicas hold ciphertext only | Via LUKS / CSI options |
| Disk lifecycle | Policy-driven discovery, drain, crypto-erase | Manual disk config per node |

## Requirements (target)

- Kubernetes with the upstream kubelet exactly v1.35.0 on every storage node: the CSI node
  plugin refuses any other kubelet version and vendor builds such as k3s. It also needs a
  root-owned kubelet inventory per node
  and the fail-closed admission policy `deploy/csi/admission.yaml`. Upgrading an existing
  installation is quiesced: drain volumes, upgrade the metadata service and nodes, then the
  driver. A volume detached before the upgrade that records holds needs one `flaminio-meta unhold`
  ([order, and going back](docs/lab.md#upgrading-and-going-back-docsissues17)). See the [#79 upgrade notes](docs/upgrade/79-csi-mount-ownership.md) and
  [ADR 0021](docs/adr/0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md).
- After an upgrade, once every metadata instance and node is new, `flaminio-meta capacity-init --all`
  computes what each node has promised: until then nodes take no new replica
  ([capacity](docs/lab.md#capacity-72); `make capacity-check`).
- The replicas of a node that stays away are replaced automatically only after
  `flaminio-meta rebuild-policy 600 on`. It is off by default: turn it on once every metadata instance
  is new ([node states](docs/lab.md#node-states-and-the-automatic-rebuild-45); `make rebuild-test`, not
  run yet).
- Every node reads the stored blocks of its disk 14 days after its start and again 14 days after each pass, at up
  to 32 MiB/s, and reports those that do not match their checksums. It repairs none. A restart begins the 14 days
  again ([scrub passes](docs/lab.md#scrub-passes-46); neither `make scrub-check` nor a measurement of its cost has
  run yet).
- Volumes can grow while no pod uses them, as raw block and ext4, by whole chunks; none shrinks. It needs `--volume-expansion`
  on every metadata instance, a second rollout once every metadata instance and data plane is new. It is off by default. **Leave it off outside the lab:** if one node of a new chunk is down or full at the next
  attach, I/O to that chunk waits and an ext4 volume does not mount until that node is back, or never if it is gone;
  while ext4 hangs so, no other volume on the pod's node can be mounted or unmounted
  ([growing volumes](docs/lab.md#growing-volumes-70); `make csi-expand`, not run yet). After a growth, an older data plane cannot
  serve the volume. Remove the flag before going back to an older metadata service, which would not start with it.
- A StorageClass can limit the requests and bytes per second of its volumes (`qosIops`, `qosBytesPerSecond`), once every metadata
  instance runs with `--qos`: off by default, and a second rollout too. Before going back to an older version, remove the flag,
  then delete the limited volumes. Low limits have side effects: read [volume limits](docs/lab.md#volume-limits-75) first
  (`make qos-check`, not run yet).
- Linux kernel ≥ 6.6 with `ublk_drv` ([ADR 0003](docs/adr/0003-kernel-baseline.md))
  - Meets the baseline: Ubuntu 24.04 (6.8), Ubuntu 22.04 with the HWE kernel, RHEL / Rocky /
    Alma 10 (6.12), Debian 13 (6.12)
  - **Does not meet it:** RHEL 9 family (5.14), Debian 12 (6.1)
- x86_64 or arm64
- **Qualified lease clock:** physical-boottime-v1, matching node/source and root-owned operator
  attestation, fixed 5 s leases / 100,000 ppm pairwise rate bound, qualified read error and
  resolution ≤ 1 µs, no live rollback. Unknown/virtual host provenance is refused; containers
  need the qualified physical host's provenance. Current lab VMs do not meet this profile.
  `flaminio-io clock-check --clock-contract PATH --json` observes prerequisites without metadata
  contact; `node --clock-contract PATH` enforces admission. The check cannot prove future drift
  or rollback safety. See [the clock contract](docs/issues/83/design.md).
- **Bare metal (first target):** at least 3 nodes for replicated volumes. 3 or 5 nodes run the
  metadata service. A 10 GbE network at minimum. 25 GbE+ or RDMA recommended for NVMe-class
  performance.
- **Edge (phase 4):** 1 node, 2 nodes + a small witness, or 3 nodes
- **Cloud (phase 5)**

The current node runtime supports 1–16 attached volumes (`--max-volumes`, default 8), each on
its own device and attachment generation, and besides them up to `--max-maintenance` (0–16, default 2)
targets without a device, which move the volumes that no client holds during a drain. Persist `--state-dir` (default `/var/lib/flaminio`)
across restarts: its per-volume epoch marks become durable before any target Hello. CSI checks
the daemon's authoritative device lifetime around a pinned device fd before tools or mounts.
The [#15 report](docs/issues/15/report.md) records local validation; held-device/kernel,
two-volume fault and performance qualification remain pending on admitted physical hosts.

## Roadmap

| Phase | Scope |
|---|---|
| **0. Foundations** | On-disk format, replica store, single-node volumes, `ublk` frontend, benchmark harness |
| **1. Replicated MVP** | Metadata service (etcd-backed), chunk placement, synchronous replication, ISR + epoch fencing + replica-confirmed leases, CSI driver (RWO, block + fs), device discovery and drain |
| **2. Resilience** | Dirty-region resync, many-to-many rebuild, scrubbing (built: each node checks its own disk) and repair (not built), gray-failure detection (built, first step: reads prefer the quick replicas; its thresholds are not measured), live data-plane upgrade, chaos test suite (built, first step: block histories are checked under `make chaos`'s faults; not run yet) |
| **3. Security & DR** | Encryption at rest + KMS (Vault, KMIP), snapshots and clones, incremental S3 backups, immutable backups, restore to another cluster |
| **4. Edge** | Compact mode, 1-node / 2-node + witness / 3-node topologies, TPM-sealed keys, async cross-cluster replication (edge → central), WAN-tolerant backups |
| **5. Cloud** | Cloud KMS providers, instance-store NVMe, zone-cost-aware placement, autoscaler integration |
| **6. Scale & reach** | Erasure coding, RDMA transport, NVMe-oF export and vhost-user-blk for VMs, RWX via NFS gateway, instant restore, UI |

Phases 0–3 target **bare metal**. Edge and cloud follow in that order
([ADR 0004](docs/adr/0004-target-environments.md)).

## Repository layout (planned)

```
flaminio/
├── dataplane/          # Rust: I/O engine, replica store, volume target, frontends, node agent, privileged helper
├── control/            # Go: operator, CSI driver, controllers, admission webhooks
├── meta/               # Go: metadata service (dedicated etcd backend initially)
├── api/                # CRDs (Go types) and gRPC/protobuf definitions
├── cli/                # kubectl-flaminio plugin
├── deploy/             # Helm chart, manifests
├── test/               # e2e, chaos (fault injection), performance benchmarks
├── scripts/            # test-lab automation (VMs on the test servers), driven by the Makefile
├── Makefile            # `make help`: build, test, lint, lab VMs, benchmarks
├── .github/            # CI workflows, on GitHub-hosted runners (docs/ci.md)
└── docs/               # architecture, ADRs, format spec, lab guide, benchmarks
```

## Contributing

The project is at the design stage. The most useful thing you can do right now is review
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), especially its **Open questions** section.

Before a pull request: `make lint test race hygiene contracts`. CI runs the same targets on every
pull request ([docs/ci.md](docs/ci.md)).

## License

Apache License 2.0 (proposed).
