# Test lab

Two servers with KVM VMs, driven from a workstation with `make`. The VMs are where the data
plane is built, tested and benchmarked on Linux (see [mvp-plan.md](mvp-plan.md)). Phase 1 adds a
small witness VM and a metadata cluster (see [below](#phase-1-witness-overlay-and-metadata)).

**Clock admission (#83):** these KVM VMs are unqualified for physical-boottime-v1. The strict
node daemon refuses storage startup here; do not supply a false physical attestation or add a
bypass. Replicated-node campaigns below document earlier results/procedures and need a separately
qualified host/profile before they can run against this revision. Offline disk/store tools and
injected-clock tests do not grant replicated-node admission. Metadata and injected-clock
unit/loopback tests do not qualify a hypervisor. No shared host suspend, VM pause or rollback
campaign is authorized by the issue's implementation/testing workflow. The servers themselves
can serve as qualified data nodes: [Physical nodes](#physical-nodes-qualified-clock).

The legacy MVP `ublk.sh up` / `replica.sh up` paths have no authorized metadata handoff and
now refuse before prepare, format or systemd-run, including on physical hosts. Their down/status
commands remain available for cleanup. Use the qualified `node` flow for replicated targets;
offline disk/store utilities do not substitute for target admission.

**Store identity (#90):** a new metadata database starts in identity mode `LEGACY`. Create,
attach, registration of an opened store, and replica sessions require administrator enrollment
and `flaminio-meta enroll-store activate`. `FORMAT=1` reformats a disk and writes a new store
UUID; that new store does not inherit the old UUID's earned membership. The lab run on the two
physical servers is in [the report](issues/90/report.md). The shared VMs still refuse storage admission under #83; do not invent a
physical attestation or a VM bypass. A separately authorized pre-#83 VM reformat would be
exploratory only and is not production qualification.

```
 workstation ── ssh ──▶ rhythm (147.52.71.227)              rhythm-backup (147.52.71.226)
   make …                 └─ fl-a  192.168.122.50 (NAT)        └─ fl-b  192.168.122.51 (NAT)
                             8 vCPU, 16 GiB                        4 vCPU, 8 GiB
                             /dev/vdb 100 GiB on SATA SSD          /dev/vdb 100 GiB on NVMe

 replication path:  fl-a ──NAT──▶ 147.52.71.226:7410 ──DNAT──▶ fl-b:7410
                    (rhythm-backup forwards the port only for traffic from 147.52.71.227)
```

Both VMs run Ubuntu 26.04 (kernel 7.0, the same as the hosts) with `ublk` and `io_uring`
available. Both use the same libvirt definition
([`scripts/templates/libvirt-domain.xml`](../scripts/templates/libvirt-domain.xml)): q35,
host-passthrough CPU, and a virtio-blk data disk backed by a preallocated raw file with
`cache=none` and `io=native`. So the two sides differ only in hardware.

## Qualified physical clock admission and restart

This procedure is for a separately qualified physical deployment, not the KVM guests above.
Provision a root-owned regular clock-contract file (for example mode 0600), with no symlink and
no group/world write permission. Its JSON schema is strict; replace these identity/source
placeholders and attest the booleans only after hardware qualification and deployment checks:

```json
{
  "version": 1,
  "profile": "physical-boottime-v1",
  "node": "your-node-id",
  "host_kind": "physical",
  "clocksource": "your-qualified-clocksource",
  "lease_us": 5000000,
  "drift_ppm": 100000,
  "rate_bound_attested": true,
  "observation_error_ns": 1000,
  "no_live_rollback": true
}
```

Qualification covers the pairwise rate bound, physical suspend behavior and absolute read error
at most 1 µs, including quantization. Reported clock resolution alone does not prove accuracy.
All nodes use the fixed timing profile. Coordinate the upgrade and exclude older binaries
before advertising this profile; mixed-profile timing is not qualified. Virtualization, live
migration and rollback remain
excluded; trusted root/hypervisor operators must honor those exclusions. Containers require
read-only host proc/sys provenance under `/run/flaminio/host`; readonly input files, matching
source and physical provenance are checked rather than inferred from the container identity.

`flaminio-io clock-check --clock-contract /etc/flaminio/clock-contract.json --json` is read-only
and makes no metadata call. Exit 0 reports satisfied prerequisites, not measured clock-rate or
rollback certification; exit 1 refuses. Start `node` with the same `--clock-contract` file and
matching node identity. No force/environment fallback qualifies an unsupported host.

On a clock fault, `clock-status` remains available on the root-only control socket and reports
the sticky quarantined generation/reason. Diagnose before restarting. Keep the existing disks
and uncertainty evidence: unanswered writes may have landed. Start the daemon unattached, read
its new `attach-challenge`, and have the authorized node agent/administrator obtain an Attach
under only-if-target semantics bound to that nonce. Pass the exact FLCT and FLCH to the daemon;
old startup tokens and old process handoffs cannot resume it. Metadata outage or changed target
blocks recovery. Full ISR fencing, required wait and reconciliation still precede serving.
For metactl, the global `--target-nonce HEX` flag precedes
`attach VOLUME NODE only-if-target`; HEX is 64 lowercase characters. Protojson `.token` and
`.targetHandoff` are standard base64; only the latter changes encoding for the socket. Guest
`node.sh attach VOLUME NODE META` performs this flow and rejects supplied standalone tokens.
`CLOCK_CONTRACT` selects a different operator contract file path; it never generates one or
bypasses its checks. Startup/claim preflight runs before implicit formatting.

A good later clock sample never clears quarantine. Private initialization interrupted by a
future #79 daemon restart requires quiesced manual recovery, without another format.

## Requirements on the workstation

- SSH aliases `rhythm` and `rhythm-backup` in `~/.ssh/config`, with key login.
- **rhythm accepts SSH only from 147.52.71.0/24.** From anywhere else (off campus, no VPN), relay
  through rhythm-backup: `export HOST_A_JUMP=rhythm-backup`, then use `make` as usual.
- **bash ≥ 4.4.** macOS ships bash 3.2: run `brew install bash`. The scripts refuse to run on
  older versions.
- Optional: `shellcheck` (used by `make lint`).

Your public key (`~/.ssh/id_rsa.pub`, overridable with `SSH_PUBKEY_FILE`) is injected into the
VMs, which are reached through the hosts with SSH `ProxyJump`. VM host keys are kept in
`.lab/known_hosts`, not in your `~/.ssh/known_hosts`.

## Quick start

```bash
make lab-check          # reachability, sudo, KVM, libvirt
make lab-up             # host-prep → vm-create → net-setup → provision → deploy → net-check
make vm-status
make vm-test            # test suite on Linux, in fl-a
make bench-raw          # fio read baseline of the raw data disks (JOBS=. adds writes)
make bench-store        # replica-store read benchmark (FORMAT=0 reuses the formatted disk)
make help               # everything else
```

Lab targets take `VM=a|b|w|all|cluster` (`all` is the two data VMs, `cluster` adds fl-w). Settings live in [`scripts/lab.conf`](../scripts/lab.conf), and
any of them can be overridden from the environment (for example `VM_A_CPUS=16 make vm-create`).

## What the scripts change on the servers

All of it is idempotent, and everything Flaminio-specific is named or tagged `flaminio-lab`.

| Step | Change | Undo |
|---|---|---|
| `host-prep` | Installs `qemu-system-x86 qemu-utils libvirt-daemon-system libvirt-clients cloud-image-utils` where missing. Adds the user to the `libvirt` and `kvm` groups. Defines and autostarts the `default` storage pool and network if needed | Remove the packages manually |
| `host-prep` | ufw: allows traffic in on `virbr0` (DHCP/DNS for VMs) and, where routed traffic is denied by default, routes in and out of `virbr0` | `sudo ufw status numbered`, then delete the `flaminio-lab` rules |
| `vm-create` | Volumes `fl-*-root.qcow2`, `fl-*-data.img`, `fl-*-seed.iso` and the cached `flaminio-resolute-base.qcow2` in the `default` pool. A DHCP reservation in the `default` network. The domain itself. `~/flaminio-lab/` | `make vm-destroy CONFIRM=yes` (keeps the base image) |
| `net-setup` | `nat PREROUTING` DNAT rules with matching `FORWARD` accept rules, each restricted to the other server's address:<br>• rhythm-backup: TCP 7410 to fl-b (replication) and UDP 51822 to fl-b's WireGuard port<br>• rhythm: UDP 51821 and 51823 to fl-a and fl-w | `make net-teardown` |
| `mesh-up` | In the VMs: `wireguard-tools`, `/etc/wireguard/wg0.{key,conf}`, `wg-quick@wg0` enabled | `make mesh-down` |
| `pki-issue` | In the VMs: keys and certificates in `/etc/flaminio/pki`, `/etc/flaminio/meta-pki` and `/etc/flaminio/agent-pki`, the lock `/etc/flaminio/.pki.lock`, the system group `flaminio-meta-pki`. On the workstation: the two lab CAs and the token key in `.lab/pki` | Delete the directories, the lock and the group |
| `etcd-up` | In the VMs: etcd in `/usr/local/bin`, `flaminio-etcd.service`, data in `/var/lib/flaminio-etcd` | `make etcd-down`; `lab.sh etcd wipe cluster` with `CONFIRM=yes` deletes the data |
| `meta-up` | In the VMs: `/usr/local/bin/flaminio-meta`, `flaminio-meta.service` | `make meta-down` |
| `meta-flags` | In the VMs: `/etc/flaminio/meta-flags`, which `meta-up` keeps | `make meta-flags VOLUME_EXPANSION=0 QOS=0` |
| `qos-check` | If the first of `CSI_TEST_NODES` has no fio image: in its containerd, the image `docker.io/flaminio/fio:<FIO_VERSION>`; in fl-a, `~/fio-static/<FIO_VERSION>/`, where fio is built. On the workstation: the runs' logs in `.lab/qos-check/`, with `fio` and `fio-image.tar` if the import failed, and the checks of the node's containers in `.lab/phys/<node>/docker.log` | The image: `phys-down`, or on the node `sudo /opt/flaminio-k8s/bin/ctr --address /run/flaminio-containerd/containerd.sock -n k8s.io images rm <image>`. The rest: delete it |
| `k8s-up` | In fl-a, fl-b and fl-w: containerd and `ctr` in `/usr/local/bin`, runc in `/usr/local/sbin`, `containerd.service`, `/etc/containerd`, `/etc/crictl.yaml`; the pkgs.k8s.io keyring and apt pin (its apt source only while the packages install), and the held packages kubeadm, kubelet, kubectl, cri-tools, kubernetes-cni; `/etc/modules-load.d/flaminio-k8s.conf`, `/etc/sysctl.d/90-flaminio-k8s.conf`; kubeadm's `/etc/kubernetes`, `/var/lib/kubelet`, `/var/lib/etcd` (fl-w), flannel's `/etc/cni/net.d` and `/opt/cni/bin/flannel`. In fl-a and fl-b: `/etc/flaminio/kubelet-inventory.json` | `make k8s-down`; `CONFIRM=yes make k8s-uninstall` removes all of it |

`net-setup` makes the tagged rules exactly the configured set: it removes every `flaminio-lab`
rule, then adds them again. The rules are **not persistent**: after a server reboots, run
`make net-setup` again. `make net-check` and `make mesh-check` tell you whether the paths work.

## Phase 1: witness, overlay and metadata

```
 rhythm                                              rhythm-backup
   fl-a 192.168.122.50  wg 10.77.0.1  ◀── UDP ──▶       fl-b 192.168.122.51  wg 10.77.0.2
   fl-w 192.168.122.52  wg 10.77.0.3  (witness)
   each VM:  etcd :2379/:2380  ·  flaminio-meta :7400   (bound to the overlay address)
```

- **fl-w** (2 vCPU, 4 GiB) is the third etcd member: the 2-node + witness topology of
  ARCHITECTURE §1.2. It is registered with the label `flaminio.io/witness`, so placement never
  puts volume data on it. It shares rhythm with fl-a, so losing rhythm loses two of three
  members: it demonstrates quorum behavior, not failure independence.
- **Overlay.** The two servers' libvirt networks are separate NATs on the same subnet. A
  WireGuard mesh (10.77.0.0/24) joins the three VMs:
  - fl-a and fl-w reach each other directly on rhythm's bridge;
  - across the servers, each VM's WireGuard port is forwarded from its host's uplink, for the
    other server's address only;
  - all inter-VM traffic of the cluster (etcd, metadata service, later Kubernetes) is
    encrypted.

  Each private key is generated in its VM and never leaves it.
- **Identities** (`make pki-issue`). Two lab CAs live on the workstation in `.lab/pki`:
  - a **workload CA** for the metadata service, the data planes and the administrator;
  - an **etcd CA** that signs only etcd members and the metadata service's etcd clients. A
    node's workload certificate can therefore never talk to etcd.

  Each VM makes its own keys (ECDSA P-256) and sends only certificate requests. Identities are
  SPIFFE IDs in the trust domain `flaminio-lab` (for example
  `spiffe://flaminio-lab/flaminio/node/fl-b/io`). Certificates last 30 days (`CERT_DAYS`, or
  `CERT_LIFE`) and are [renewed](#certificates-and-their-renewal-16) without a restart; in a
  cluster the operator will issue 24-hour ones. The lab administrator's
  key is on fl-a. `.lab/pki` also holds the Ed25519 key that signs capability tokens.
- **etcd** 3.7.2: the official release, checked against its published SHA-256 sums. It runs as
  one member per VM, on the overlay address only, with TLS 1.3 and client certificates
  required from peers and clients.
- **flaminio-meta** runs on every VM against all three etcd members:
  - it requires mutual TLS and checks each method's caller rule (`meta.proto`);
  - `Attach` issues signed capability tokens;
  - it is a sandboxed systemd service with a dynamic, unprivileged user, and gets the token
    key as a systemd credential. It reads its two pairs in `/etc/flaminio/meta-pki`, through the
    group `flaminio-meta-pki`, so that it sees a renewal;
  - it is built on the workstation (`GOOS=linux`) and copied in by `make meta-up`;
  - a periodic create-recovery worker resumes interrupted volume creates and reclaims private
    plan keys with delete-only transactions (docs/issues/76, [ADR 0016](adr/0016-create-retains-immutable-admitted-plan.md)).
    Under etcd NOSPACE those deletes can proceed, but clearing the alarm still needs the usual
    operator compaction/defrag/disarm. Roll out metadata writers under a maintenance barrier so
    old create writers are excluded before relying on the never-published rollback exception.

```bash
make cluster-up      # fl-w, port forwards, overlay, identities, etcd and flaminio-meta
make mesh-check      # ping every VM pair over the overlay
make etcd-status     # one line per member: leader, raft term and index
make meta-smoke      # register nodes, create and attach a volume, lose one then two etcd members
```

`make meta-smoke` records an earlier run (2026-10-09). Against this revision it also needs
identity mode `ACTIVE` after enrollment; that activation has not been run in the lab.

1. Starts each data node's service, waits until it has registered the store it opened, and
   labels the nodes. fl-w is registered as a witness, without a store.
2. Creates a 1 GiB volume (RF 2, 256 MiB chunks), with every replica on fl-a and fl-b.
3. Attaches it through fl-b's service (epoch first+1; a volume starts at its first epoch, the
   revision of its claim: #30).
4. Stops etcd on fl-w and attaches again: it works (epoch first+2).
5. Stops etcd on fl-b as well: the service refuses, without quorum.
6. Restarts both members: the state is intact (epoch first+2).
7. Checks refusals:
   - a plain-text client;
   - a node identity creating a volume;
   - etcd without a client certificate;
   - etcd with a node's workload certificate.

### Certificates and their renewal (#16)

A certificate is rotated by replacing its files. Every long-lived process reads its own pair every
15 seconds, and presents the new one from its next handshake on; open connections stay open
([ADR 0013](adr/0013-certificates-rotate-by-file-replacement.md)). etcd reads its files at each
handshake. **Nothing has to be restarted.**

```bash
make pki-renew                              # renews the pairs with less than half their life left, on every VM
make pki-renew CERT_LIFE=24h EVERY=1h       # again every hour, until interrupted: for lives of hours
FORCE=1 make pki-renew VM=b                 # every pair of fl-b, whatever its age
scripts/lab.sh pki renew rhythm             # a physical node: only when it is named
make pki-issue                              # the pairs of fl-a, fl-b and fl-w but csi-controller, by hand; VM=c for fl-c
```

- **Where the files are,** on each node. `scripts/guest/pki.sh` holds the list. A key or directory
  that exists keeps its owner, group and mode.

  | Directory | Pairs | Read by |
  |---|---|---|
  | `/etc/flaminio/meta-pki` (group `flaminio-meta-pki`) | `meta`, `meta-etcd` | the metadata service |
  | `/etc/flaminio/agent-pki` (root) | `agent` | the CSI node plugin, which mounts the directory; `node.sh attach` |
  | `/etc/flaminio/pki` (root) | `etcd`, `io`, `admin`, `csi-controller`, and the CAs and the token key | etcd, `flaminio-io`, the administrator |

  The CSI controller and the failover controller read theirs from the Secret
  `flaminio-csi-controller-tls`, which the renewal updates from fl-w's `csi-controller` pair. The
  kubelet takes about a minute to show it to the pods. `make pki-issue` does not issue that pair:
  `make csi-deploy` does, once, when there is no such Secret; then `make pki-renew` renews it when it is
  due, and `FORCE=1 make pki-renew VM=w` at any time, with fl-w's other pairs. In the demo the Secret is
  left as it is: to renew it,
  `scripts/lab.sh kubectl delete secret -n flaminio-system flaminio-csi-controller-tls`, then
  `make csi-deploy`.
- **A renewal** makes a new key on the node, which never leaves it, has it signed on the workstation,
  and puts the two files in place by renames, under a lock. It restarts nothing and issues nothing that
  is not there already. A VM it cannot reach does not stop the others: it ends with
  `fl-b: unreachable; not renewed: ...` and exit 255, or 1 if anything else failed; the next run tries
  again.
- **The schedule** runs on the workstation, which holds the CAs (`.lab/pki`), and must stay on. Without
  `EVERY` there is one pass. The default life of 30 days needs a pass every week or two.
- **The physical nodes** are never in the default set: they also run production applications, and an
  unattended loop does not touch them. Name them (`VM="rhythm rhythm-backup"`, or the command above):
  their containers are then checked before and after, as for everything `phys-up` does. If one changed,
  or they cannot be listed any more, the renewal ends with an error after the other machines of that
  pass, also with `EVERY`: check that server before you start it again.
- **`CERT_LIFE`** (`scripts/lab.conf`, or the environment; also for `make pki-issue`) is a duration of
  10 minutes or more, such as `24h` or `30m`. Keep `EVERY` under a quarter of it. A command that runs
  and exits reads its pair once: a `flaminio-meta drain` can run for 30 minutes, and with a life near
  that a late reconnection of it can be refused. Start the drain again.
- **What a process logs:** `certificate picked up` at its start and at each renewal, with the identity,
  serial and expiry; `certificate refused`, with the reason, for files it cannot use (it keeps the pair it
  has); `certificate expires soon`, from a third of the life left; `certificate expired`.
  `sudo journalctl -u flaminio-node | grep certificate` on a VM; `kubectl logs -n flaminio-system <pod> |
  grep certificate` for the pods (`make csi-logs` shows only their last lines).
- **An expired certificate:** `make pki-renew`. An expired pair is due, and the process takes the new one
  within 15 seconds, with no restart. Until then its open connections go on and its new ones are refused
  (`certificate expired`, `CertificateExpired`, `expired certificate`).
- **A new CA or token key** still needs a restart of everything.

**`make rotation-test`** (not run yet; it needs what `node-fault` and `csi-test` need, with `vol1` and
fl-c) issues certificates of 30 minutes, renews them for six hours under a pod that writes and verifies
data, and runs `node-fault`, `partition-test`, `csi-test` and `meta-smoke` meanwhile. The pod is stopped
for `node-fault` and `meta-smoke`, which restart the nodes, and verifies its data when it starts again. No
service or pod may restart in the rest of each hour, and every process must pick up ten renewals.
`EXPIRE=c` then lets fl-c's pairs expire: its sessions go on, new ones are refused after a partition, and
one renewal brings it back. The week: `HOURS=168 CERT_LIFE=24h EVERY=1h make rotation-test`. It formats
no disk, but `node-fault` and `meta-smoke` restart data planes, whose replicas reconcile. However it ends
it issues 30-day certificates again and deletes what it made; its logs are in
`.lab/rotation/<run>/`. What it cannot restore after a failure it names on the terminal and in
`restore.log` there, which also has the restore's steps. Only a `csi-test` that failed leaves its
namespaces, which the check names: delete them before the next run.

#### Upgrading to renewable certificates, and going back

Before #16, `meta`, `meta-etcd` and `agent` were in `/etc/flaminio/pki` too, and every process read its
pair once. A pair still there is `due`, so any renewal moves it, and the old files go. What runs is not
disturbed, but **an old metadata service or CSI node plugin that restarts between steps 1 and its own
step does not start**: do the steps one after the other, and start no renewal loop before the last.
The scripts of this version attach (`vol attach`) only on a node whose `agent` pair has moved.

*Upgrading:*
1. `make pki-issue`: the new layout on fl-a, fl-b and fl-w.
2. `make meta-up`: the metadata service reads its pairs there. Without step 1 it stops before it changes
   anything.
3. The data planes. Delete the pods that use Flaminio volumes first, for a node does not stop while one is
   mounted; then `make deploy` and `make node-up`. For fl-c, `make node-down VM=c` first, then
   `make data-node-up`, which also moves its pairs: the agent reads the disk's metadata to claim it, and can
   refuse a disk that a running node is changing (it never formats it). That command also restarts the
   overlay's interface on every member, one after the other: a short interruption of their sessions.
4. The physical nodes, if there are any: `make phys-up` again ([below](#physical-nodes-qualified-clock)), which
   also moves their pairs.
5. `make csi-deploy`: the node plugin mounts `/etc/flaminio/agent-pki`.

From then on nothing restarts for a certificate.

*Going back:*
1. With this version: stop the renewal loop, and `FORCE=1 make pki-renew` with `CERT_LIFE` unset (and the
   physical nodes by name). The older processes read their pair once, so it must last.
2. With the older checkout: `make pki-issue`, and `make pki-issue VM=c`. It puts `meta`, `meta-etcd` and
   `agent` in `/etc/flaminio/pki` again; the new directories stay, so what runs goes on.
3. With the older checkout: `make meta-up`, then steps 3 to 5 above.
4. On each node, `sudo rm -rf /etc/flaminio/meta-pki /etc/flaminio/agent-pki /etc/flaminio/.pki.lock`, once
   nothing of this version runs there (`scripts/lab.sh exec b '...'`).

### Store identity enrollment and activation

Ordinary create, attach and replica service refuse until identity mode is `ACTIVE`. Stop old
metadata binaries, targets and provisioners first. Enrollment is administrator-only mutual TLS
and is not a lab result. `make node-up` and `make meta-smoke` activate identity mode when the
metadata inventory is empty; a database that already holds nodes or volumes still needs the
administrator steps below.

```bash
# Administrator credentials on the metadata client. Digests are operator-reviewed hashes.
flaminio-meta enroll-store begin --operation UUID \
  --evidence-sha256 HEX --binary-inventory-sha256 HEX --expected-mode-revision N \
  --active-profiles 0
flaminio-io node ... --enroll-operation UUID    # observe the opened store, then exit
flaminio-meta enroll-store inventory --operation UUID --expected-revision N
flaminio-meta enroll-store bind --operation UUID --expected-revision N \
  --inventory-generation N --batch UUID --file bindings.json
flaminio-meta enroll-store verify --operation UUID --expected-revision N
flaminio-meta enroll-store activate --operation UUID --expected-revision N \
  --inventory-generation N --inventory-sha256 HEX --verify-sha256 HEX \
  --binary-inventory-sha256 HEX
flaminio-meta enroll-store status --operation UUID
```

`inventory` and `verify` return at most 16 rows: repeat with `--cursor` set to the printed
`nextCursor` until `complete`. Digests may be given as printed (base64) or in hex. `bind`'s file
is a JSON list of up to 16 `{"item": …, "evidenceDigest": …, "knownOriginal": true, "refs": …}`, in
inventory order; it may take only the first of them, so continue after the printed
`status.enrollCursor` items, with a new `--batch`.
After `activate`, run `flaminio-meta capacity-init`: nodes registered earlier have no [capacity ledger](#capacity-72), and
without one nothing is placed on them.
`item` and `correct` inspect or repair a converted inventory row. `--active-profiles` defaults
to `0` (ordinary). Profiles `1`, `2` and `4` refuse. A proven first-epoch-0 volume needs
profile `3` and its enrolled legacy incarnation. An empty new cluster still inventories and
activates. After activation, `flaminio-meta get VOLUME` reports `replicaRefs` and `isrRefs`;
legacy `replicas` and `isr` name arrays are empty. `flaminio-meta nodes` includes each node's
observed `storeUuid` and `storeGeneration`.

`flaminio-meta stores [VOLUME]` prints one JSON line for each volume and chunk that needs
attention: quarantined volumes, stores that the membership names but their nodes no longer have
(`lost_isr`, `lost`), moves and replacements under way, released copies not yet deleted, and why a
chunk is blocked. It prints nothing when every chunk is on the stores it names.

### Phase-1 nodes and a replicated volume

```bash
make deploy                       # build flaminio-io on fl-a and fl-b
FORMAT=1 make node-up             # both nodes serve replicas (FORMAT=1 reformats the data disks
                                  # and writes a new store UUID)
make vol-create                   # vol1: 16 GiB, RF 2, placed by the metadata service
make vol-attach VM=a              # fl-a becomes vol1's target; prints its allocated device path
make vol-show                     # epoch, target, ISR per chunk
make node-fault                   # verified writes through a replica restart, then failover
```

These commands need identity mode `ACTIVE` and a host admitted for the physical clock profile.
The lab VMs cannot run them against this revision.

A node is `flaminio-io node` as the systemd unit `flaminio-node`:
- it replicates on port 7411 of the overlay, over mutual TLS with the node's `io` identity in
  `/etc/flaminio/pki`;
- each volume target gets a distinct allocated `/dev/ublkbN`; legacy MVP startup paths refuse;
- `vol attach` preflights the target's healthy challenge before detach/metadata effects, then
  performs the explicit administrator metadata placement. The guest helper fetches its current
  challenge and uses its own agent certificate for a fresh only-if-target Attach with that nonce.
  It validates the returned token/handoff and sends
  `attach VOLUME TOKEN HANDOFF MS` to `/run/flaminio/node.sock`. TOKEN keeps standard base64;
  HANDOFF is canonical unpadded base64url (179 characters).

  One credential pair is retained across bounded busy/socket retries; a newer epoch cannot
  reuse an older live target. Normal higher-epoch observation/deposition/drain must retire it
  before the retained proof starts. Outage or an old mounted lifetime can delay retirement and
  produce an explicit timeout/error; status cannot authorize adoption or unconditional detach.
  Metadata placement and agent credentials stay separate; no credentials are passed in host
  ENV_VARS. Replicas keep their durable state.

### Multiple volumes and persistent node state (#15)

The current runtime takes `--max-volumes 1..16` (default 8), passed by `node.sh` as
`MAX_VOLUMES`, `--max-maintenance 0..16` (default 2, 0 starts none; `MAX_MAINTENANCE`, passed only if
set), the [maintenance targets](#a-third-data-node-and-drains-step-6) it runs at a time, which take no
device and none of the volumes' places, the scrub's `--scrub-rate-mib` and `--scrub-period-hours`
([below](#scrub-passes-46)), and `--state-dir` (default `/var/lib/flaminio`, `STATE_DIR` in the script).
Persist this directory across process and host restarts; its `epochs/VOLUME` marks must not be
removed when a volume is detached or recreated. The directory is mode 0700 and owned by the
node user. Mark persistence runs outside the engine lock and precedes every new target Hello.

The shared engine worker runs with or without devices. Every device has its own generation,
queues and wake; a stopping entry retains its slot and held device fd until final detach.
Root-only `list`, `status VOLUME` and `device-info VOLUME` inspect the entries. Device-info
includes verified FirstEpoch, host boot UUID, process instance, attachment generation,
device rdev and diskseq. A proven first-epoch-0 volume uses `device-info-v2` and
`detach-device-v2`, which also compare the enrolled legacy incarnation. `detach-device`
compares the complete expected lifetime atomically; the CSI node plugin's unstage uses the
matching detach command, never the name-only `detach` (#79).

Direct-mode records live under root-owned mode-0700 `/run/flaminio/ublk`, protected by an
exclusive flock. `node.sh down` refuses mounted recorded devices, stops the unit, then runs
`flaminio-io cleanup`. Cleanup acts only on recorded, dead devices with matching returned
kernel fields, and leaves unknown or mismatched devices alone. Records are separate from
persistent epoch marks. A clock-quarantined process still requires operator restart.

On an admitted physical deployment, `make multi-vol VOL2=vol2` runs distinct finite write/verify
rounds with separate logs, measures at least ten minutes of overlapping completions, and
deposes one target while the other continues. `make node-fault OTHER=vol2` ends and verifies
the other load before stopping fl-a for failover; `make node-fault-both VOL2=vol2` swaps roles.
These commands have not been run for #15. Standalone kernel-control and production cleanup/CLI
checks passed on Linux 6.8 and 7.0, as did eight real HostMounter mount-evidence cases on each
kernel and an actual race-instrumented S9 run. See the [post-merge lab record](issues/15/lab-gates-2026-12-03.md)
for the compatibility fix, exact scope and private-namespace rerun procedures.
The full admitted-node held-fd/attach and raw-block matrices, queue-failure checks and physical
deletion/performance bounds remain pending.

`make bench-ab A=REV B=REV` resolves both commits, builds pinned archives and uses each
revision's script/binary. Both builds must pass clock admission. Reads precede reset-disk
writes; repetitions alternate A/B and compare each median share of raw. The archive adapter
binds the selected binary without changing HOME or versioned function logic. The campaign can
take hours and reformat disks; run it only after explicit authorization and scratch-volume checks.

### Block durability contract (#84)

`make block-contracts NODE=<node> CONFIRM=yes` measures what NODE's kernel sees of a volume: a
cacheless device without discard, no flush, FUA or discard issued to it, and the store flushing its
own device ([procedure](issues/84/kernel-check.md), [results](benchmarks/2026-12-23-block-contracts.md)). NODE is `a`, `b`, or a
physical node, with no volume attached and another data node alive. One run measures the buffer mode
and queue count its node already runs with, so it takes two; on rhythm:

```bash
QUEUES=2 scripts/lab.sh phys node-up rhythm && make block-contracts NODE=rhythm CONFIRM=yes
VOL=<run> make vol-delete                 # <run>: the id the check prints
ZERO_COPY=1 QUEUES=2 scripts/lab.sh phys node-up rhythm && make block-contracts NODE=rhythm CONFIRM=yes
VOL=<run> make vol-delete
scripts/lab.sh phys node-up rhythm        # restore: the node with its default settings
```

- **The check changes** three things: it creates one 1 GiB RF2 volume `bc-…`, attaches it on NODE and
  writes under 32 MiB to it. It deletes, detaches, restarts and formats nothing.
- **The restore** is the command it prints. After an interrupted run it also prints what to check
  and remove on NODE by hand; the next run refuses until both are done.
- **`make vol-delete` finds the volume's nodes itself:** a volume on the physical nodes alone is
  detached and deleted there, and no data VM's node is asked or started. It refuses, with nothing
  deleted, while the node of one of them is not running.
- Exit 0 is a pass, 1 a failure, 2 a refusal (nothing was changed), 3 unsupported. The result is
  also in `.lab/block-contracts/<run>.json`.

### Scrub passes (#46)

A pass reads every stored block of one node's disk and compares it with its checksum
([spec](issues/46/spec.md)). It only reads. **Nothing is repaired:** the replica stays in its ISRs, and serves a
bad block as before. A node starts a pass by itself 14 days after its start, and then 14 days after each pass
ended. **A restart begins the period again**, and forgets the last pass and its findings: a node restarted more
often than its period runs no pass by itself.

```bash
make scrub-start VM=b             # "started 3", or "already-running 3"; VM=a|b|c or a physical node; default a and b
make scrub-status VM=b            # JSON; scripts/lab.sh scrub-status b | jq .last   leaves make's own lines out
make scrub-stop VM=b              # "stopping 3", or "idle"; the pass ends once its read is back
SCRUB_RATE_MIB=64 SCRUB_PERIOD_HOURS=off make node-up      # 1 to 1024 (default 32); 1 to 87600 (default 336), or off
```

A start or a stop that got no answer may still have happened: look at the status. The rate is a ceiling. What a pass
costs the clients, and how long it takes, **has not been measured**; at 32 MiB/s, 100 GiB of stored blocks take at
least 53 minutes.

**The status:**
- `running` and `last` are passes: number (`pass`), `start`, `end`, `result` (`complete`, `stopped`, `failed`),
  `reason` (`operator`, `shutdown`, `poisoned`), blocks checked, skipped (written meanwhile) and about how many
  are left, and the findings. `since_start` has the sums since the node started, with the running pass.
- A finding is a block that did not match its checksum twice (`mismatch`), or that could not be read
  (`unreadable`): volume, chunk, layer, and the 4 KiB block within the chunk. A pass lists its first 1,024;
  `omitted_findings` counts the others. A later write to the block does not take it off the list; the next pass
  does. The node logs each one that is listed.
- `next_start` is when the next pass starts by itself. Times are in seconds since 1970, worked out anew for each
  answer: do not compare those of two answers. Passes count from 1 again after a restart: a pass is known by its
  number and `generation`.
- `state` `unavailable`, with reason `buffered`: a node started with `--buffered` runs no pass.

**Which volume is it?** A replica knows no volume names. A finding has the store's id, as `node.sh copies` prints
it: the first 16 bytes of the SHA-256 of `flaminio-volume:` and the name. For `vol1`:

```bash
printf 'flaminio-volume:%s' vol1 | sha256sum | sed -E 's/^(.{8})(.{4})(.{4})(.{4})(.{12}).*/\1-\2-\3-\4-\5/'
```

**Measuring beside a pass.** This is not done yet. Before any measurement:
1. `make scrub-build`: every data node must run the flaminio-io that is installed there, and a default build. A
   node that does not run fails it; to ask only some, `make scrub-build VM="rhythm rhythm-backup"`. The bench
   targets do not ask by themselves;
2. start the nodes with `SCRUB_PERIOD_HOURS=off`, so that no pass starts by itself;
3. then the [performance plan](performance-plan.md)'s rules: fio's 4K QD32 and 1M reads and writes on vol1, three
   interleaved runs with and without a pass, on the target's node and then on the other replica's. Record the pass's
   rate and length, the throughput and p99 of fio, the binaries' hashes and the raw logs. The default rate stays if the
   results with a pass are within 10%.

**`make scrub-check TARGET=a CONFIRM=yes`** shows that a pass finds a damaged block, and nothing else. **It has not
run: the run is owed, and no result exists.** The lab's VMs cannot run the data plane since #83: there it refuses with
that reason, before it changes anything. The physical nodes get no fixture build. On a volume of its own (1 GiB,
RF 2, `scrub-…`), attached on TARGET, with fio writing and verifying from 64 MiB on:
1. on the other replica's node, one bit of the volume's first block is flipped **on the disk, under the running
   node**. The block is saved first;
2. a pass there ends complete, with exactly that block as its finding;
3. a pass on TARGET ends complete, with none;
4. no epoch or ISR changed, no session failed, and fio's data verifies;
5. the saved block is written back, and a pass there finds nothing.

It needs a build that can lease the block meanwhile, on every data node:

```bash
LAB_TOOLS=1 make deploy                    # flaminio-io with the lab's fixture; VM=c for fl-c
make node-down && make node-up             # it runs from the node's next start. fl-c too: VM=c, not data-node-up
make scrub-check TARGET=a CONFIRM=yes      # a pass reads the whole disk: it runs two on one node, one on the other
VOL=<run> make vol-delete                  # <run>: the id that the check prints
make deploy && make node-down && make node-up       # back to a default build
make deploy VM=c && make node-down VM=c && make node-up VM=c       # fl-c too, if there is one
make scrub-build                           # every node runs the default build again
```

- **It refuses, with nothing changed:** a default build; a clock that is not admitted; anything attached on
  TARGET; a data node that is not active and alive; a node outside the data VMs that takes replicas (drain it); and
  whatever an earlier run left.
- **Before each write to the disk** it checks that the one flaminio-io that runs stores on this disk, that the
  superblock has the id the node gave, that the place is a block of the data area, and, last, that the node still
  has the block as it was. It asks that again after the write: any other answer is reported as a `POSSIBLE STRAY
  WRITE`, with its offset. That takes a restart of the node just then.
- **However it ends, it tries to put the block back.** It writes nothing if the node restarted or the block changed
  since: then the check fails, and the block stays wrong until its volume is deleted.
- **After a run that was killed,** or if it says that the outcome is not known:

  ```bash
  make scrub-check RESTORE=<run> CONFIRM=yes       # on every data node; it can be run again
  VOL=<run> make vol-delete
  ```

  It says for each node whether the block is back, was not put back, or that there is nothing to put back there. What was saved is
  on the node, in `/var/lib/flaminio/scrub-check/<run>`, until then.
- Its logs are in `.lab/scrub/<run>/`.

### Slow replicas: gray failure (#47)

A volume's target times each write on every replica in the chunk's ISR, and compares each node with the others on the
same writes. A node that is late for most of a window of 5 s is **slow**: reads prefer the chunk's other in-sync
replicas until it is quick again. Nothing else changes: the slow node stays in the ISR, and every write still waits for
it. A bulk copy or a repair reads by the same preference. The judgement is on by default, on every node.

| Threshold | Default |
|---|---|
| A replica is behind on a write | above 5 ms, and above 4 times the median of the others |
| Slow | behind on more than half of a window's writes (at least 32), or late for more than half of the window |
| Not slow | behind on under 10% of them and late for under 10% of the window, once it has been slow for its hold |
| The hold | one window; twice as long each time it turns slow again within 64 windows, up to 64 |
| No writes to judge by for 3 windows | not slow |

**The 5 ms and the 4 are provisional.** The lab's healthy write times with two replicas have not been measured, and must be
before a rollout ([follow-ups §22](followups.md#22-gray-failures)).

**The log is all there is to see.** There is no report on request yet: it comes with #71's telemetry socket. The
target's node logs a line for each change:

```text
flaminio-node: vol1: latency of fl-b at epoch 7: slow for at least 1 windows: samples 412, behind 410, late 4871000 us, median (estimate) 114687 us, others 895 us
flaminio-node: vol1: latency of fl-b at epoch 7: not slow: samples 2210, behind 3, late 9100 us, median (estimate) 895 us, others 767 us
flaminio-node: vol1: latency of fl-b at epoch 7: not slow (unjudged_lapse): samples 0, behind 0, late 0 us, median (estimate) - us, others - us
```

```bash
scripts/lab.sh exec fl-a "sudo journalctl -u flaminio-node -o cat | grep ': latency of '"      # on the target's node
```

- The figures are those of the window that decided: the writes counted, how many the node was behind on, how long it was
  late, and the median times of the node and of the others. A median is an estimate: never below the true one, and less than
  a quarter above it. A figure without a sample is `-`.
- `unjudged_lapse`: the writes stopped. Nothing shows that the node is quick again. A volume that is written in bursts can
  log a slow node and its lapse again and again, about twice in 20 s.
- **It names a node, not a disk.** The target cannot tell a slow disk from a slow link.
- **A slow link at the target's own node looks like slow peers.** The local replica is served in the process, so every
  other node is late against it. With two replicas, one of them local, the log names the healthy remote node; with
  three, the two remote nodes are late alike, and it names nobody. The reads of a chunk with a local replica are not
  affected: they stay local. Those of the other chunks may leave a healthy node. So before you blame the node that a
  log names, look at what other targets say of it, and at the link of the target's own node.

**`make gray-failure-check`** slows the link of a replica's node, and shows that the reads leave it and come back once.
**It has not run: the run is owed, and no result exists.** The lab's VMs cannot run the data plane since #83: there it
refuses with that reason, before it changes anything. A slow link stands for a slow disk: the lab has no way to slow a disk.

```bash
make data-node-up                 # it needs three data nodes: the target holds no replica
make gray-failure-check TARGET=c REPLICAS="a b" MODE=after CONFIRM=yes
```

On a volume of its own (4 GiB in 16 chunks, RF 2, `gray-…`), attached on TARGET, with every replica on REPLICAS:
1. set-up: the replicas are moved there, every ISR fills, and the volume is written once and attached again: a
   new target has judged nobody yet;
2. healthy: random reads and writes (16 KiB, 4 in flight each) for four windows. The bytes that each replica's node
   sends on the overlay, read each second, show which of them serves the reads;
3. fault: 100 ms on every packet that this node sends on the overlay, for four windows;
4. recovery: the fault ends, and four windows more;
5. the verdict, below;
6. clean-up: the fault ends, the load stops, and the volume is detached and deleted.

| It fails unless | `MODE=before` | `MODE=after` |
|---|---|---|
| the volume's epoch, ISRs and their versions are as before the fault, and no I/O failed | yes | yes |
| each second of writes took 100 ms or more on average during the fault: every write waited for the slow node | yes | yes |
| the reads are on the other node within two windows of the fault's start, and back within two windows of its end (each plus 1 s), and stay | – | yes |
| the target's log has exactly two judgements, slow and then not slow, both of the slowed node | – | yes |
| no session of the volume failed | – | yes |

- **`MODE=before`** gives the latency to compare with. Deploy the build from before the change (`make deploy` in a
  checkout of the commit before it, then `make node-down && make node-up`, and fl-c too), and run the check from this
  checkout. Repeat both modes by the [performance plan](performance-plan.md)'s rules. The check does not look at which build runs:
  record the binaries' hashes with the results.
- The latency of the reads and the writes, and what each node sent, are in `figures` for each phase, with fio's
  logs, in `.lab/gray-failure/<run>/`. The load's files stay in `/tmp` on TARGET's node.
- **It takes the lab over for some minutes,** hence `CONFIRM=yes`. The fault slows everything on the overlay that this
  node sends: its etcd member and its metadata service too.
- **It refuses, with nothing changed:** a clock that is not admitted; a store identity mode that is not ACTIVE; anything
  attached on a data node; one of the three nodes that is not active and alive, or is draining; a qdisc on `wg0`
  of any of them, such as an earlier fault; and an earlier run's volume.
- **However it ends, it ends the fault first,** then stops the load and deletes its volume, and only that. What it could not
  undo it names, with the command.
- **If it is killed,** a timer on the slowed node ends the fault: 50 s after it began, 30 s later than the check would
  have. The volume stays: once no fio runs on TARGET, `VOL=<run> make vol-delete`. The next run names it.

### A third data node, and drains (step 6)

```bash
make data-node-up                 # fl-c: VM, overlay, identities, build; its disk claimed by the agent
make agent-disks VM=c             # every device of a VM, with the claim policy's verdict
make drain-test                   # drain fl-b into fl-c under a verified write load; back again
make domain-drain-test            # drains and a volume's failure domain; no other volume may exist
make drain-unattached             # drains of volumes that no client holds; no other volume may exist
make capacity-check               # the capacity ledgers of fl-a and fl-b; volumes of its own, no data
make rebuild-test                 # the replicas of a failed fl-b are replaced; no other volume may exist
```

**fl-c** is a data VM on rhythm, beside fl-a and fl-w: 4 vCPU, 8 GiB, a 100 GiB data disk. It
gives drains a destination; it adds no failure independence. It is on the overlay, but it is
not an etcd member.

**The node agent** (`flaminio-agent`, [`control/agent`](../control/agent)) finds the node's
block devices and applies the claim policy:
- it **refuses** anything read-only, removable, virtual (loop, device mapper, ublk…), mounted,
  partitioned, in use by another device, smaller than 1 GiB, or not matching the serial
  selector (`data` in the lab);
- it **refuses any device that holds anything**: a signature lsblk or blkid knows
  (filesystems, partition tables, RAID, LVM), or any non-zero byte in the first or last MiB;
- a device with a Flaminio superblock is **ours**, used as it is;
- otherwise the one blank device is formatted, and the node starts on it.

**Drains** (`flaminio-meta drain <node>`, [`control/drain`](../control/drain)):
1. The node is marked draining (drain generation = marker revision). New creates and direct
   moves cannot admit that node while the generation remains marked
   ([docs/issues/78](issues/78/spec.md)).
2. A move is requested for each of its chunk replicas, to the least loaded node that may take
   it: live, not a witness, not draining, without a replica of the chunk or a released copy it has
   yet to delete, and allowed by the volume's failure domain (`get` shows `failureDomain` and
   `failureDomainPolicy`). Under `strict`, that is a node in no domain of the replicas that stay;
   at `rack` or `zone`, neither it nor they may lack the label. Under `bestEffort`, a node that
   shares no domain at the highest level that has one, from the volume's down to `node`, chunk by
   chunk ([docs/issues/18](issues/18/spec.md)).
3. Each volume's target carries the moves out, under its epoch: it adds the destination,
   resyncs it, and drops the source once the destination is in sync
   ([protocol](replication-protocol.md) §7, moves). For a volume that no client holds, the drain asks
   for a maintenance target (below).
4. Each iteration calls `CheckDrain` for the retained generation before success. Progress may
   show pending creations (earlier hidden reservations) and incoming moves; a zero visible
   replica count alone never finishes the drain.
   It also counts unavailable (quarantined) volumes: their replicas cannot move, so a drain of a
   node that holds or may hold one waits until the volume is corrected. A very large volume from before the
   identity records is read by pages, and can be listed for a step or two while it changes fast.

**Blocked chunks.** A chunk that no node may take is blocked: the drain moves the rest, tries it
again at every step, and shows it in its progress, with the reason for each volume's first one:

```
6 chunk replicas left, 2 moving; 4 blocked (no destination): v1 (zone/strict, 4 chunks: destination "fl-c" shares zone "lab-a" with replica "fl-a")
```

Once every replica left on the node is blocked, the command fails (exit 1) and names the volumes;
the node stays draining. Add a node in another domain, or label or relabel one, and drain again;
or `undrain`. `move` asks for one chunk by hand: a `strict` volume's is refused as the drain's is
(`failure domain collision: …`), a `bestEffort` one's is not. A chunk that only waits for released
copies to be deleted is not blocked: the drain goes on, and says so.

**Volumes that no client holds** ([docs/issues/17](issues/17/spec.md)). A volume is *held* from a
client's attach until its unhold: Kubernetes' unpublish, or `lab.sh vol detach` (`get` shows `held`,
and `maintenance`). The drain leaves a held volume to its client's target. For one that is not held,
never attached ones included, it makes a node the volume's maintenance target: a target without a
device, which makes the moves and ends. The node is alive, not draining, and has a replica of the
volume or is about to. The progress names each volume left:

```
12 chunk replicas left, 12 moving; vol1: in use on fl-a; vol2: maintenance on fl-c; vol3: waiting: no eligible node
```

- `in use on NODE`: held; its target there makes the moves. If none runs, the drain waits: start
  its client again (its pod, or `vol attach` for a test volume), or unhold it once it is detached.
- `maintenance on NODE`: that node was **asked**. The line does not say that a target runs there; the
  node's socket does.
- `waiting: WHY`: nothing makes its moves now.
- `, no progress for D` follows once no replica of the volume has left the node for 5 minutes.

The drain asks another node when that one is no longer alive, when its start failed, or when it has
taken no epoch for 5 minutes. A node that comes back before its heartbeat expires keeps the volume. A
client can attach at any moment: it takes the volume over, and on the maintenance node its device
waits for that target to end, at most 30 s.

Root on a node sees and ends its maintenance targets through `/run/flaminio/node.sock`. `status` and
`list` never show them:

```
maintenance              ->  ok limit 2 vol2 running 41      (starting, running or ending, and the epoch)
maintenance end VOLUME   ->  ok, once it has ended; a drain asks again at its next step
```

```bash
{ cat scripts/guest/common.sh; echo 'control maintenance'; } | scripts/lab.sh exec c bash    # or: echo 'control "maintenance end vol2"'
```

By hand, as the administrator: `flaminio-meta unhold <volume> <node>` records that the client's attach
on the node has ended, and `flaminio-meta maintain <volume> <node>` is the drain's request. Without
`applied` in the answer, nothing changed. Unhold only a volume that is detached there: a drain could
otherwise take it from its client.

**`lab.sh vol detach [a|b|c]`** detaches the test volume on the node, then unholds it. If the unhold
fails, so does the command, and the volume stays held; run it again. It changes nothing while another
node is the target. A node that is not running fails it before the unhold: start the node, or unhold by
hand. `make bench-pod`, `make bench-reads` and `make csi-test` let the test volume go in the same way,
but ignore a failure.

**Label every storage node.** Under `strict` at `rack` or `zone`, no creation, move or drain puts a
replica of a chunk of two replicas or more on a node without that label, so label a new node
before it is needed. When a node loses its label, or its record, the other replicas of its chunks
cannot move: label it again, or move its own replica first. *Upgrading:* where StorageClasses use
`rack` or `zone` with `strict`, label every storage node before the metadata service is upgraded
to the version that records failure domains, or creations that counted the unlabelled nodes as one
domain are refused after it. Volumes created before that version keep no protection: they read as
`node`, `strict`.

**No rollback of the metadata service** below that version once it has created a volume
([architecture §18](ARCHITECTURE.md#18-upgrades-and-operations)).

The command waits until `CheckDrain` reports complete. An interrupted creator can block completion
until fenced `DeleteVolume` or create recovery resolves it; undrain/re-drain invalidates the
old generation. A canceled command leaves its mark in place; restarting recovers the same
current generation. Completion certifies metadata placement at the final marker comparison;
it does not authorize shutdown or certify physical replica erasure.

Upgrade this protocol under a maintenance barrier: stop old metadata writers and drain
controllers before starting the new versions. Initialize the placement gate before admitting
new work; it must have a positive revision newer than retained legacy drain markers, which
keep their original generations. Legacy Creating headers without `admission_generation` count
as earlier reservations. Mixed old/new writers are not supported. The inventory scan is
conservative: an earlier interrupted creation on another node can also block completion until
recovery or explicitly fenced deletion resolves it.

**`make drain-test`:**
1. fio writes 4 GiB of verified data to vol1 on fl-a while fl-b is drained into fl-c.
2. fl-a's and fl-b's nodes stop, vol1 fails over to fl-c, and fio verifies every byte there,
   from fl-c's replicas alone.
3. Everything restarts, and fl-c is drained back into fl-b, so vol1 is back on fl-a and fl-b.

After each drain, within 120 s, the drained node must list no copy of vol1 (`node.sh copies`), and no copy of it
may wait for its deletion (#13). This check has not run yet. It stops before the first drain if an earlier move's
copy of vol1 is still waiting after 120 s. One of a store formatted since never goes: run the test on another volume
then (`VOL=vol2`, created first); deleting vol1 would leave its id taken.

**`make domain-drain-test`** (as `drain-test`, it needs nodes that can attach a volume, and
`make data-node-up`; it stops if any volume exists): with fl-c in a zone of its own, a
`zone`/`strict` volume on fl-a and fl-b moves to fl-c when fl-b is drained, and back. With fl-c in
fl-a's zone, the same drain fails with the volume blocked, and a move by hand is refused; a
`zone`/`bestEffort` volume moves. It deletes its two volumes, `dz18s` and `dz18b`, and leaves fl-c
without a zone.

**`make drain-unattached`** (not run yet; it needs what `domain-drain-test` needs, and stops if any
volume exists, if fl-a, fl-b or fl-c is draining, or if another data node could take a replica):
1. fl-b is drained into fl-c while it holds a volume written with verified data (`SIZE`, 4G) then
   detached, and one never attached. Then, with the nodes of fl-a and fl-b stopped, fl-c alone serves
   both: the written data verifies, and the volume never attached takes a verified write.
2. The same with two new volumes, both written: once every move is requested, the data plane of the
   node that runs the first one's maintenance target is killed, and started again a minute later. The
   drain completes, on that node or on another, and both volumes verify from fl-c alone.
3. Once the node's socket shows the maintenance target of a pod's volume running, the pod is started on
   that node: it mounts the volume and verifies its data. Without the CSI driver this step is skipped,
   and the check says so; if Kubernetes does not answer, the check stops before it changes anything.
4. `drain-test`, on a volume of its own.

It formats nothing. Its own drains have a time limit that grows with `SIZE`, under 30 minutes. However
it ends, it stops its drain, undrains fl-b and fl-c, starts the nodes again and deletes the volumes it
made, `du17-…`, its pod's namespace and volume, and only those. What it cannot restore it
names, with the command, on the terminal and in `restore.log`, which also has the restore's steps.
That file and the drains' progress are in `.lab/drain-unattached/<run>/`.

The nodes delete a drained node's old copies within about 30 s
([Deleting volumes](#deleting-volumes-and-the-copies-they-leave)).

#### Dirty-region resync (#44)

`scripts/checks/dirty-resync.sh` measures what a resync moves when a replica node comes back. **It has
not run, and no result exists: the measurement is owed.** It is written for fl-a and fl-b, which cannot
run the data plane since #83; there it refuses with that reason, before it changes anything. Before it can run,
either the check is adapted to the [physical nodes](#physical-nodes-qualified-clock), or the VMs are qualified.

It makes six runs, alternating between two kinds, each on a volume of its own (16 GiB in 64 chunks, RF 2,
attached on fl-a, replicas on fl-a and fl-b):
1. 64 MiB are written at the start of every chunk (4 GiB), and every ISR is full;
2. fl-b's data plane is stopped, and every ISR is fl-a alone;
3. 128 MiB of random data are written in half of the chunks: half over that data, half where nothing was.
   In a *replaced* run the volume is detached and attached again halfway, so that the target that resyncs
   fl-b does not have the dirty set of the one before; in a *same* run one target serves throughout;
4. fl-b's data plane starts, and the check waits until every ISR is full, at most 300 s;
5. the whole volume is compared through fl-a. Then fl-a's data plane is stopped, the volume attached on
   fl-b, and compared again: only fl-b's own copy can answer.

*It reports,* for each run and as median and spread of the three of a kind (over 10% is marked unstable):
the bytes fl-b received and sent on the overlay in step 4; the target's own figures for the resync, from the
line `resync_summary` of fl-a's node log (planned, compared, copied and discarded blocks, chunks joined and
how many from a dirty set, aborted rounds, time); and the wall time, which includes the node's start, and
whose resolution is the polling's (0.5 s and the time of one query). Then the differences between the two kinds, in total and per GiB that fl-b held.
Read the difference in bytes received with care: it is small by construction and follows the volume's holes, not the
data held. The digests' cost is the difference in bytes sent.

*A run fails* when a comparison fails; when the ISRs are not full 300 s after step 4 began, or the watch on them is lost;
when the log has no summary, more than one, or one of another epoch; when
a round was aborted, or fewer than 64 chunks joined; when other than the 128 MiB were copied; when a *same* run
did not resync from the dirty set alone, or planned more than 128 MiB, or a *replaced* run used any dirty set; when fl-b received more than 160 MiB (the 128 and an allowance of 32), or
less than 128; or when a counter or the clock went back. The check stops too when the UTC day or the binaries
change between runs. **Expect it to fail for now:** a chunk that joins
restarts fl-b's other resyncs, and the target counts those as aborted ([follow-ups](followups.md) §3, item 6).

*It needs,* and refuses with nothing changed otherwise:
- fl-a and fl-b with admitted clocks, their data planes running with no volume attached, on the binaries on their
  disks (`make node-up`). The sources deployed there must be those of this checkout's commit (`make deploy`), with no
  uncommitted change in `dataplane/`. That the binaries were built from them is not checked, as after a
  failed build: the results name that commit for the sources, and the binaries by their hashes;
- the store identity mode `ACTIVE`: in it, the nodes confirm the deletions themselves;
- no other node that would take a replica (drain it or stop it), and no volume with a replica on fl-a or
  fl-b attached on fl-c or a physical node.

Run it alone: it stops and starts both data planes, with the settings that `make node-up` would use, so
give it the same variables if the nodes run with others. It formats nothing. However it ends, it tries twice to
start the nodes it stopped and to delete its volume, `dirty-resync-…`, and only that: a copy on a node
that it does not start, like fl-c, waits for that node. What it cannot undo it names, with the command, on the terminal and in `restore.log`. While it cannot
stop its own writes in a VM, it leaves that VM as it is and does not delete the volume. The logs, the figures (`run-N.json`), the raw
counters (`run-N.counters`) and `summary.md` are in `.lab/dirty-resync/<run>/`. To keep the results, copy `summary.md` to
`docs/benchmarks/<date>-dirty-resync.md` and the rest to `docs/benchmarks/data/<date>-dirty-resync/`.

#### Copies that moves and deletions leave (#13)

`scripts/checks/releases.sh` checks that the nodes delete the copies that nothing needs any more. **It has not run:
the run is owed.** As the resync check above, it is written for the lab's VMs, which cannot run the data plane since
#83: there it refuses with that reason, before it changes anything. On a volume of its own (1 GiB in 4 chunks, RF 1,
on fl-b, attached on fl-a), written with verified data:
1. every chunk moves to fl-c. Within 300 s fl-b lists no copy of the volume, no record names one to delete, and the
   data verifies;
2. every chunk moves back to fl-b, with the same checks on fl-c;
3. fl-b's data plane is stopped, and the volume deleted: the deletion stays pending for fl-b alone, and a create with
   the same name is refused. Once fl-b's data plane runs again, its copies are gone within 60 s, and the deletion ends;
4. a volume created again with the name reads zeros throughout.

It refuses, with nothing changed, if any volume exists, if fl-a, fl-b or fl-c is draining or its data plane does not
run, if fl-b or fl-c cannot list its copies, or if the store identity mode is not `ACTIVE`. It formats nothing. However it ends, it starts
fl-b's data plane, with the settings that `make node-up` would use, and deletes its volume, `releases-…`, and only
that; the deletion also starts the data plane of fl-a or fl-c if it has stopped by then. What it cannot undo it names, with the command, on the terminal and in `.lab/releases/<run>/restore.log`.

#### Capacity (#72)

Every node has a ledger of what the copies placed on it may take. A create, a move and the replacement of a lost
store charge it, and are refused with `RESOURCE_EXHAUSTED` beyond a share of what the node's data plane reports: 80% for
creates, 95% for the others. The deletion of a copy gives it back once the node confirms it. `flaminio-meta nodes` shows
both, `committedBytes` and `report`. **A node without a report or a ledger takes no copy:** an administrator's `heartbeat`
clears the report until the data plane's next.

A new node gets its ledger when it registers. Those of older nodes are computed from the records by
`flaminio-meta capacity-init`, which `make meta-up` runs for the whole cluster. It exits 2, with a line for each node that is
not finished, saying what to do. `--all` computes every node's again.

*Upgrading:* the metadata service, every instance; then the data planes; then `flaminio-meta capacity-init --all`, as an
instance of the older version charges nothing. Until a node's data plane is new, it reports nothing: creates, moves
and drains to it are refused. After going back to an older version and up again, run `capacity-init --all` again.

`make capacity-check` checks it on fl-a and fl-b. **It has not run: the lab's VMs cannot attach a volume (#83).** A volume larger
than the cluster is refused; one that fills fl-a to 80% is placed there and charged exactly; one more chunk moves
there from fl-b; with both deleted, the ledgers are as before. It refuses, with nothing changed, while a deletion
waits or fl-a or fl-b is draining. It writes no data and formats nothing; after a failure it names its volumes that are left,
`cap-…`.

#### Node states and the automatic rebuild (#45)

Every data node has a state. `flaminio-meta nodes` shows it, with since when, why and by whom (`state`,
`stateSinceUnixMs`, `stateReason`, `stateActor`):

| State | Meaning | It ends |
|---|---|---|
| active | it heartbeats, or never has yet | |
| missing | its heartbeat lapsed (10 s) | active at its next heartbeat; failed after the wait, if the policy is on |
| failed | missing for longer than the wait, or declared by an administrator; it takes no new replica | only when an administrator admits it, even if it is back |

Witnesses have none: nodes with the label and without a store. A witness is registered with its label
before its first heartbeat: the label is refused on a node that has a store or a state. A state says
where replicas should be, never which data is good: a failed node that runs still serves the replicas it
has ([protocol](replication-protocol.md#moves-off-a-failed-node) §7).
While the policy is on, the metadata service requests a move of each replica off every failed node, and a
maintenance target for the volumes that no client holds, as a drain would.

```bash
metactl nodes                             # the states, and the policy (waitSeconds; "enabled" only if it is on)
metactl rebuild-policy 600 on             # fail a node missing for 600 s, and rebuild; 1 to 86400 s, off by default
metactl fail-node NODE REASON             # at once; the node may be running
metactl admit-node NODE REASON            # a failed node takes replicas again; it is missing first if it is not alive
metactl rebuild-status [NODE]             # what is left on the failed nodes, and what blocks it
metactl forget NODE REASON                # a failed node gone for good: see "A node gone for good"
```

`metactl` stands for `flaminio-meta` with the administrator's connection flags. The reason is one
argument of printable text, at most 256 bytes, and may not be empty. Every identity can read it. A
command that is refused because the state or the policy changed meanwhile, or that fails otherwise: look
at the state first, then repeat it if it is still needed. The service logs who asked for what, also if
the store did not confirm the change.

- **Turn the policy on only once every metadata instance is new** (`rebuild-policy … on`). An older one
  knows no states, and may place replicas on a failed node. Nothing checks this.
- **With the policy off,** no node is failed by the wait, and nothing is requested. `fail-node`,
  `admit-node` and `forget` still work, a failed node still takes no new replica, and moves requested
  before go on. Turning it off, or admitting the node, also stops a pass that is running.
- **The wait** counts only time in which the service sees other nodes' heartbeats. So an outage of the
  service or of etcd fails no node: at most 6 s of each count.
- **Where RF equals the number of data nodes,** as on a 2-node edge site, a failed node's chunks have no
  destination, and every creation of that RF is refused until the node is admitted, even if it is back.
  Keep the policy off there, or the wait long.

**`rebuild-status`** prints, for each failed node, whether it is `reprotected` (no chunk names it any
more), the replicas left by the number of in-sync copies on active nodes (`lost_by_redundancy`), the moves
pending off it and to it, and the blocked chunks by reason. A volume being created is not counted, in
`reprotected` either, until it exists. It fails for a node that is not failed. It reads the records
only: a request that the service refused is in the log of the metadata instance that made it. A volume in
`unavailable_volumes` could not be read, and no node counts as re-protected meanwhile. One that is read by pages
(very large, from before the identity records) may be there only because it changes fast: ask again. The reasons:

| Reason | What to do |
|---|---|
| `no_destination` | no active node may take the replica: add or admit one, or make room; the detail says why |
| `releases` | copies of the chunk wait to be deleted: start the nodes that hold them |
| `no_target` | a client holds the volume, and its node is down: start the node, or fail the volume over |
| `no_maintenance_node` | no client holds the volume, and no node can run its maintenance target |
| `isr_minimum` | fewer of the chunk's in-sync copies than its minimum are on nodes that are alive: start one of the others |
| `destination_lost` | a move goes to a node that is missing or failed (the detail says which). Missing: start it. Failed: start it, then `admit-node` it, since it stays failed. If it is gone for good, see below |

**A failed node that comes back** stays failed. Its moves go on, and it deletes its copies. Admit it once
it may take replicas again. **It may come back with a new disk:** the metadata service knows each store by
its identity (#90), so a node on a formatted disk is a new store. It never passes for the old one, and
what is still placed on the node is copied in full. Before you format the disk:
- check that `rebuild-status` counts no replica of redundancy 0: no active node has an in-sync copy of
  that chunk, and the disk may hold the only one. It must name no volume in `unavailable_volumes` either:
  the counts leave those out;
- see "Formatting a node's store", below: nobody confirms the deletion of the old store's copies. A move
  and a replacement of one chunk can then wait for each other
  ([#134](https://github.com/jsfakian/Flaminio/issues/134)).

**A move whose destination is gone for good** never ends: no command withdraws it, and forgetting the
destination does not either. If no client holds the volume, it gets no maintenance target, and its other
chunks keep their reduced redundancy too. Until a command exists ([follow-ups](followups.md) §20), either
attach the volume, so that its client's target carries out the other moves; or run `metactl maintain VOLUME
NODE`, and once the other moves are done, end that target on NODE as root (`maintenance end VOLUME`, as
above). The one chunk stays as it is.

**etcd needs periodic compaction** (`--auto-compaction-mode`, `--auto-compaction-retention`): heartbeats
write a revision for each node every 3 s, and the rebuild at most one every 5 s while a node is missing.
The lab's `scripts/guest/etcd.sh` sets none ([follow-ups](followups.md) §20).

**A record that cannot be read** is logged once (`rebuild observer`, with `about`) and never overwritten:
- **The clock** (`about=clock`): no node becomes missing or fails by the wait, until it is repaired. Delete the
  etcd key `/flaminio/v1/rebuild-clock`, then `/flaminio/v1/rebuild-observer`: the next owner starts a clock at
  zero. A node that is missing already then waits longer, by all the time the old clock had counted: use
  `fail-node` for it.
- **The ownership** (`about=ownership`): no instance runs the rebuild. Delete `/flaminio/v1/rebuild-observer`.
- **A node's state** (`nodes` shows none, with the reason): the node takes no new replica. `fail-node`, then
  `admit-node`.

**`make rebuild-test`** checks it on fl-a, fl-b and fl-c. **It has not run: the run is owed, and no result
exists.** The lab's VMs cannot run the data plane since #83: there it refuses with that reason, before it
changes anything. On two volumes of its own (16 GiB in 64 chunks, RF 2, minimum 1, on fl-a and fl-b), one
attached on fl-a, the other written and then detached:
1. the policy is set to 5 s, on;
2. fl-b's data plane is stopped under verified writes. fl-b fails by itself, and within 600 s no chunk
   names it, and both volumes are in sync on fl-a and fl-c. No write fails;
3. fl-b's data plane starts. fl-b stays failed, and deletes its copies within 60 s. Admitted, it takes
   the replicas of an RF 3 volume, which is then deleted;
4. fl-c is drained, which moves the replicas back to fl-b. fl-b is declared failed while it runs, under
   verified writes, with the same result as in 2, and is admitted again;
5. with the policy off, so that no node fails, fl-c alone and then fl-a alone, the other data planes
   stopped, serves every byte of both volumes.

For steps 2 and 4 it logs two figures. The time is from the first look that finds fl-b failed (one every
second) to the first that finds it re-protected (one every 2 s). The bytes are all that fl-c received on the
overlay from just before fl-b is stopped or declared failed: the copies, the load's own writes, and in step 2
what came before fl-b failed, when fl-c had no replica yet. It does not measure the link.

It refuses, with nothing changed:
- if any volume exists, or the store identity mode is not `ACTIVE`;
- unless every data node is active and alive: with a wait of 5 s, a missing one would fail at once. A node
  that was forgotten but is still registered counts too;
- if a data node other than the three takes replicas (drain it), or one of the three is draining;
- if a metadata instance shows no states.

Run it alone: any data node that lapses meanwhile is failed after 5 s. It formats no disk. However it
ends, it tries twice to set the policy back, start the data planes that are stopped (with the settings
that `make node-up` would use), admit the nodes that failed through it, undrain fl-c, and delete its
volumes, `rebuild-…`, and only those. It leaves alone a policy that somebody else set meanwhile, and a node
that somebody else declared failed. What it cannot undo it names, with the command, on the terminal and in
`.lab/rebuild/<run>/restore.log`. **Look there after a failure: a node that is left failed takes no
replica.**

#### Upgrading, and going back (docs/issues/17)

*Upgrading*, each step once the whole of the one before is done:
1. the metadata service, every instance (`make meta-up`);
2. the data planes (`make deploy` and `make node-up`; `make data-node-up` for fl-c), the CSI driver
   (`make csi-deploy`), and the checkout that runs `lab.sh`;
3. drains (`flaminio-meta drain`);
4. **unhold every volume that was detached before the upgrade,** once each. Its record says held, and
   a drain would wait for a client that is gone. This lists the held volumes and their nodes
   (`metactl` stands for `flaminio-meta` with the administrator's connection flags):

   ```bash
   for v in $(metactl volumes | jq -r '.ids[]?'); do metactl get "$v" | jq -r '.volume | select(.held) | "\(.id) \(.target)"'; done
   metactl unhold <volume> <node>      # each one that is attached nowhere, and that no pod uses
   ```

   A volume in use needs nothing: its next unpublish or `vol detach` unholds it. Nor does one that was
   never attached.

With #13, a deletion whose copies are not all known keeps its id taken. During the upgrade an older metadata instance
still frees such an id unchecked; after going back, it refuses those deletions whole, so their copies and ids stay
until the newer version is back.

*Going back*, the other way round, and not at all once a node was forgotten
([A node gone for good](#deleting-volumes-and-the-copies-they-leave)):
1. stop the drains, and start none. Turn the [rebuild](#node-states-and-the-automatic-rebuild-45) off, and
   drain the nodes that stay failed: an older metadata instance ignores the states, and would place replicas there;
2. the CSI driver and `lab.sh`, which unhold, and the data planes;
3. the metadata service, last, and **only once no volume is marked** not held or under maintenance: an older
   one cannot read a marked volume (`DataLoss`), so it could not attach, though nothing is lost. This lists the
   marked volumes:

   ```bash
   for v in $(metactl volumes | jq -r '.ids[]?'); do metactl get "$v" | jq -r '.volume | select(.target and (.held | not)) | "\(.id) \(.target)"'; done
   ```

   A client's attach clears the mark, and with step 2 done nothing sets it again. For a volume of Kubernetes,
   start a pod that uses it; for a test volume of the lab, `lab.sh vol attach`. **Never clear it with
   `flaminio-meta attach` on a volume of Kubernetes:** that command attaches as a raw volume. It is refused for
   one that holds a filesystem, and it settles for good, as raw, one whose use is not recorded yet (not
   published since #90): no pod could then mount its filesystem. While a volume is still marked, keep the newer
   metadata service: the older CSI driver and data planes work with it.

And only if this version has created no volume: the rule on recorded failure
domains ("No rollback of the metadata service", above) holds too.

### Deleting volumes, and the copies they leave

```bash
make vol-delete                           # vol1, and its replicas on every node
```

A deleted volume leaves a tombstone, which names each store that may hold copies of it. Every 5 s each
running data node, fl-c included, lists the tombstones of its store, deletes those copies and confirms. The last
confirmation removes the tombstone; until then the volume's id cannot be created again. If it is not known what the
deletion had to delete, the id may stay taken ([follow-ups](followups.md) §13). A move, a drain or a
replacement leaves a *release* in the chunk's record in the same way: the node that lost the chunk looks for those
every 30 s. A node does not delete a deleted volume's copies while the volume is attached there. Both need the identity mode `ACTIVE`.
Nobody confirms by hand.

`make vol-delete`, and the write campaign's deletions (wbench at every reset, vol1 at its start):
1. detach the volume on its nodes (every data VM, or the physical nodes it is on), and delete it from the metadata
   service;
2. start every one of those VMs' nodes that is not running (a stopped physical node refuses the deletion), as it is.
   Only the campaign's node starts with its store formatted (the campaign formats it anyway), and not while its
   store still has copies to delete, of any volume: a new store cannot confirm for the old one;
3. wait, at most `TOMBSTONE_WAIT` seconds (120), until no node is pending. After that they stop, and name the nodes
   still pending: start those, then run the same command again (`RESUME=<dir> make bench-writes`, or
   `make vol-delete`).

Every reset formats the disk of the campaign's node. So a campaign also stops at its start, before it changes
anything, when a volume other than wbench and vol1 has a replica there, or when the node still has copies of one to
delete; and each reset waits for such copies, as in 3.

fl-c counts as a data node only when the checkout that runs the lab has `.lab/fl-c/created`,
which `make data-node-up` writes. A new checkout or worktree of a lab where fl-c exists needs it
written by hand (`mkdir -p .lab/fl-c && touch .lab/fl-c/created`): without it, a deletion does not
start fl-c, but still waits for it if it has copies.

`flaminio-meta tombstones [node]` lists the tombstones pending for one node, or for every registered node, by the
store that each has now. One that waits for a store since formatted or lost is not listed, and its id stays taken.
The metadata service logs every confirmation, with the node, the caller and its certificate: `deletion confirmed`,
and `release confirmed` with the number of chunks. `flaminio-meta releases NODE` lists the chunks moved off a node
whose copies its present store still has to delete, `{}` if there are none; volumes that
it cannot speak for are named in `leftOut` (see "Formatting a node's store"). A move that is refused says why in `reason`, for example `node fl-b releases chunk 3`.

**What a node has on its disk:** `node.sh copies [VOLUME]` prints one line, `ok HASH:INDEX:FENCE ...`, a chunk copy
each, and changes nothing. `HASH` stands for the volume; to see which are a volume's, name it:

```bash
bash -c 'source scripts/lab.sh help >/dev/null; run_on_vm fl-c "$SCRIPTS/guest/node.sh" copies vol1'
```

**A node gone for good** never confirms, so the ids of volumes deleted with a copy on it stay taken, and chunks
released from it may not move. An administrator then forgets it (docs/issues/13, docs/issues/45):

```bash
flaminio-meta fail-node NODE REASON       # unless it is failed already
flaminio-meta forget NODE REASON          # there is no way back
```

- *Only a failed node that is not alive:* any other is refused. A run that stopped halfway can be repeated
  whatever the state.
- *Only on evidence from outside the cluster* that this machine will not return: it is powered off, or its
  disk is destroyed. **Failed is no such evidence:** a node that is only cut off from the metadata service
  fails in the same way, and may still be running.

- *Only once every metadata instance runs the version that has `forget`,* and with no rollback to an older one
  afterwards: an older instance ignores the mark, so it would let the node register, be undrained and be given
  chunks again, and a drop would leave a release for it that nobody clears.
- *Only for a node that never comes back,* with its disk. For one that may, wait: its sweep does the rest.
- *For good:* the id is never used again, and nothing is placed on it or moved to it. Its releases and tombstones are
  cleared.
- *Rerun it* after an error, and while its answer names volumes in `pending`: those were being created.
- Its replicas stay in the records until the [rebuild](#node-states-and-the-automatic-rebuild-45) or
  `flaminio-meta drain NODE` moves them, and forgetting stops neither. Best wait with
  `forget` until `rebuild-status NODE` says `reprotected`. Do not wait if what is left cannot end: a move
  to this node, to another that is gone for good, a replacement of this node's store, or a volume in
  `unavailable_volumes` that nothing will repair.
- It is never admitted again.
- A witness has no state, so it cannot be forgotten. It holds no copy, so nothing waits for it.
- A move already going to it is not cancelled, and cannot finish.
- *If the machine does return,* reformat its disk first, then let it register under a new id: its old copies are
  still on the disk.

**Copies that no record names,** from before the releases, are deleted by no sweep. By hand, only for a volume that
no longer exists: `flaminio-meta get VOLUME` answers `NotFound`, `flaminio-meta tombstones` does not name it, and
`copies VOLUME` on the node lists copies. Then, on that node:

```bash
bash -c 'source scripts/lab.sh help >/dev/null; ENV_VARS="VOLUME=oldvol" run_on_vm fl-c "$SCRIPTS/guest/node.sh" delete'
```

It deletes every copy of that volume on the node, whatever the records say, so never run it for a volume that exists.
Copies whose volume's name is not known can only go with the store, formatted as follows.

**Formatting a node's store** (`metactl` stands for `flaminio-meta` with the administrator's connection flags). A
drain ends before the node has deleted the copies it leaves, and a formatted store never confirms them: the chunks'
places, and later the volumes' ids, would stay taken, and only `forget` would free them. So:
1. `metactl drain NODE`;
2. with the node's data plane running, wait until the first prints `{}` and the second no `volume`:

   ```bash
   metactl releases NODE
   metactl tombstones NODE
   ```

   `releases` also names, in `leftOut`, the volumes with a copy there that it cannot speak for: being created or
   deleted, quarantined, or with a record that cannot be read. A volume whose records do not say which stores hold a
   copy is named for every node. Format nothing while one is named. A create under way ends by itself; only for a volume
   whose deletion was cut short, delete it again: `VOL=<its id> make vol-delete` (without `VOL` it deletes `vol1`).
   For one that is quarantined or damaged nothing else ends it: delete it only if its data is not needed; its id may
   stay taken. A volume from before store identity can also name the node in `fencedRefs`
   (`metactl get`): only its deletion, or `forget`, ends that.

   Both ask for the store that the node has now, and `releases` fails if none is known: stop there then. A
   `releasedRefs` entry of the node with another `deviceUuid` (`metactl get`) waits for a store that is gone already:
   waiting does not help, and formatting again harms nothing. Only `forget` clears it, which needs the node failed and stopped, and retires its id.
   Deleting its volume does not: the volume's id then stays taken. The same holds for a node whose disk is lost before
   this step;
3. stop the node, start it with `FORMAT=1`, then `metactl undrain NODE`.

### Partition test (step 5)

```bash
make partition-test               # HOLD=30: seconds the partition lasts after fl-b took over
```

It needs the nodes and vol1 from the section above, and the administrator identity on fl-w
(`make pki-issue VM=w`; the test issues it if it is missing). Starting nodes that are down
is part of the test; running nodes are left alone. The test:

1. Makes fl-a the target, waits for full ISRs, and writes `gen-1` at 1 GiB.
2. Starts two probes on fl-a's allocated volume device, one O_DIRECT 4 KiB operation at a time, each
   logged with its start and end time:
   - a reader at 1 GiB;
   - a writer of `writer-1`, `writer-2`, … at 2 GiB.
3. Cuts fl-a off the overlay with iptables on `wg0` (both ways; SSH is unaffected). fl-a keeps
   its local etcd member and metadata service, which have no quorum alone.
4. From fl-w, as the administrator, attaches vol1 to fl-b. fl-b must:
   - read `gen-1`;
   - read at 2 GiB the last write fl-a acknowledged, or the one in flight at the cut;
   - write `gen-2` and read it back.
5. Heals the overlay after `HOLD` seconds. fl-a must be told it was deposed, and then rejoin
   every ISR as a replica.

Checks, each on one VM's clock:
- no read on fl-a that started 5 s (the lease) or more after the cut succeeded;
- no write on fl-a that started after the cut was acknowledged.

The probe logs are kept in `.lab/partition-{reader,writer}.log`. Afterwards vol1's target is
fl-b; `make vol-attach VM=a` moves it back.

## Investor / colleague demo (Mac control plane)

For a talk with the k3s server on this Mac (Lima guest, NoSchedule) and workers on fl-a / fl-b,
see [demo.md](demo.md) and [demo-competitors.md](demo-competitors.md):

```bash
export DEMO_CP_SRC_IP=…           # this Mac as the lab hosts see it
make demo-up && make csi-deploy && make demo-obs && make demo
```

The day-to-day lab control plane remains fl-w (`make k8s-up` below). The demo stays on k3s,
whose kubelet the CSI node plugin refuses (#79): on the demo, Flaminio volumes cannot be
staged or published. Its agents on fl-a and fl-b cannot share the VMs with the lab's kubeadm
cluster, so run `CONFIRM=yes make k8s-uninstall` before `make demo-up`; afterwards,
`RESTORE_LAB_K8S=1 make demo-down`, which runs `CONFIRM=yes make k8s-uninstall` (removing the
demo's k3s agents) and then `make k8s-up`, restoring the kubeadm lab.

## Kubernetes (upstream v1.35.0, kubeadm)

```bash
make k8s-up                       # control plane on fl-w, workers fl-a and fl-b; kubelet inventories (pins in lab.conf)
make k8s-status                   # containerd and kubelet per VM, nodes, pods
make k8s-smoke                    # cross-node pod traffic, DNS, services, Pod Security, witness taint
make k8s-inventory                # tighten fl-a's and fl-b's kubelet root, re-verify their kubelet, rewrite their inventories
make kubectl ARGS='get nodes -o wide'
make k8s-down                     # stop the kubelet, its pods and containerd (state kept; k8s-up starts them again)
CONFIRM=yes make k8s-uninstall    # kubeadm reset; remove Kubernetes, and any k3s, and their state
```

The lab runs upstream Kubernetes exactly v1.35.0, so that its storage nodes qualify for the CSI
node plugin's only kubelet profile, `kubernetes-v1.35.0` (#79; decisions 79-U7b-K-*). Requires
the overlay (`make mesh-up`). Layout:
- **Control plane on the witness fl-w** (`kubeadm init`). It keeps kubeadm's `NoSchedule`
  taint and is labelled `flaminio.io/witness=true`, so no workload, CSI node plugin included,
  runs where there is no volume data. Its own etcd, the API server's, is a static Pod that
  listens on 127.0.0.1:2379/2380 only, beside the metadata etcd on 10.77.0.3:2379/2380, and keeps
  its data in `/var/lib/etcd` (the metadata etcd's is `/var/lib/flaminio-etcd`).
- **Workers fl-a and fl-b** (`kubeadm join`, with a bootstrap token valid one hour, made for each
  `k8s-up`, passed to each worker over ssh's stdin into a root-only file, and deleted, with the
  one `kubeadm init` made, once the workers have joined), labelled `flaminio.io/storage=true`. Each Node's name is its VM's name, which is
  also its Flaminio node id and the CSI node plugin's `--node-id`.
- **Addresses:** every node address is its overlay address. The API server listens only on
  10.77.0.3:6443, and flannel's VXLAN runs over `wg0`, so pod traffic between the servers is
  encrypted. Pods are in 10.244.0.0/16, services in 10.96.0.0/12.
- **Kubelet:** kubeadm's defaults: root `/var/lib/kubelet`, configuration
  `/var/lib/kubelet/config.yaml`, the systemd cgroup driver. kube-controller-manager keeps
  `--use-service-account-credentials=true` (checked by `k8s-up` and `csi-deploy`).
- **The kubelet root is root-owned and writable by root only**, as the CSI node plugin requires
  of it and of `/`, `/var` and `/var/lib` (it refuses to start otherwise: `trusted ancestor
  "kubelet": directory must be root-owned and non-writable by group/others`). pkgs.k8s.io's
  `kubelet_1.35.0-1.1` ships `/var/lib/kubelet` mode 0775, and each install or upgrade of the
  package applies that again, so `scripts/guest/kubeadm.sh kubelet-root` runs `chown root:root`
  and `chmod go-w` on it (refusing a symbolic link) on every `k8s-up`, held packages included,
  before `kubeadm init` or `join`, and on fl-a and fl-b before each kubelet inventory. It checks
  the parents and refuses, changing nothing, if one is not root-owned or is group- or
  other-writable: fix that by hand. After upgrading the kubelet package by hand, run `make
  k8s-inventory`.
- **Secrets** are encrypted at rest (`secretbox`, a key made on fl-w in
  `/etc/kubernetes/enc`). The admin kubeconfig, `/etc/kubernetes/admin.conf`, is readable by
  root only.
- **Versions and pins** (`scripts/lab.conf`): kubeadm, kubelet and kubectl `1.35.0-*` from
  pkgs.k8s.io's v1.35 repository, held, with cri-tools and kubernetes-cni (apt checks each
  package against the signed index; the signing key must have `KUBERNETES_APT_KEY_FPR`);
  containerd and runc from their releases, checked against `CONTAINERD_SHA256` and
  `RUNC_SHA256`; flannel's `kube-flannel.yml` checked against `FLANNEL_SHA256`, with one
  checked edit (`--iface=wg0`). The control-plane images (registry.k8s.io, kubeadm's for
  v1.35.0) and flannel's (`ghcr.io/flannel-io`, as its pinned manifest names them) are pinned
  by tag, not by digest: the registry decides what a tag pulls.
- **The apt key expires.** pkgs.k8s.io's signing key (`KUBERNETES_APT_KEY_FPR`) expires on
  2026-12-29 unless the project extends it. Its source,
  `/etc/apt/sources.list.d/flaminio-kubernetes.list`, exists only while `k8s-up` installs the
  packages (it refreshes that source alone, then removes it), so the VMs' other `apt-get update`s
  never read it, and a `k8s-up` on VMs whose packages are already installed and held fetches
  nothing. After the expiry, a fresh install fails at that refresh: if the project extended the
  key (same fingerprint), rerun `make k8s-up`, which downloads it again; if it published a new
  key, check its fingerprint against [the Kubernetes documentation](https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/install-kubeadm/)
  and set `KUBERNETES_APT_KEY_FPR` in `scripts/lab.conf` (a decision in docs/issues/79).
- **Kubelet inventory:** `k8s-up` (and `make k8s-inventory`, and every `csi-deploy`) checks that
  fl-a's and fl-b's Nodes report kubelet `v1.35.0`, then runs `kubeadm.sh kubelet-root` (above)
  and `scripts/guest/kubelet-inventory.sh` on each. It writes `/etc/flaminio/kubelet-inventory.json` (root, 0644; the
  [upgrade notes'](upgrade/79-csi-mount-ownership.md) canonical JSON) only when the kubelet
  root and its parents are root-owned directories that only root may write (it names the path,
  owner and mode otherwise), the kubelet binary is exactly the upstream release's (`KUBELET_SHA256`, the SHA-256 dl.k8s.io publishes,
  equal to the binary in `kubelet_1.35.0-1.1`), prints `Kubernetes v1.35.0`, is the kubelet
  unit's only process, runs with `--config=/var/lib/kubelet/config.yaml` and no other kubelet
  root, and its client certificate is `system:node:<VM>`. A copy of each is kept in
  `.lab/csi-install/`.
- **k3s:** `k8s-up` refuses a VM where k3s is installed (an older lab's, or the demo's agents):
  `CONFIRM=yes make k8s-uninstall` removes it, with k3s's own uninstallers.

`make k8s-uninstall` first checks every VM, read-only, and refuses before touching any while a
Flaminio device is mounted under `/var/lib/kubelet` on one (`make csi-undeploy` first). A
Flaminio mount published after that pre-check is caught only by that VM's own re-check, at the
start of its uninstall. It runs
`kubeadm reset` (its output is shown if it fails, as is a failing k3s uninstaller's), then removes what `k8s-up` installed and
what reset leaves: the packages and their apt source, containerd, runc and their configuration,
`/etc/kubernetes`, `/var/lib/kubelet` (the CSI node plugin's private state with it), the API
server's `/var/lib/etcd`, containerd's images, the CNI configuration, flannel's interfaces and
the `KUBE-`, `CNI-` and flannel iptables rules, and the kubelet inventory. It never touches the
data disks, the metadata etcd, `flaminio-meta`, the node units, or the rest of `/etc/flaminio`.

`make kubectl` runs kubectl on fl-w and needs nothing on the workstation. For a local kubectl
(within one minor version of v1.35):

```bash
make k8s-tunnel                   # in one terminal: 127.0.0.1:16443 -> fl-w's API server
export KUBECONFIG=$PWD/.lab/kubeconfig
kubectl get nodes
```

### CSI driver

```bash
make node-up                      # the data plane on fl-a and fl-b (outside Kubernetes, for now)
make csi-deploy                   # inventories, image, rbac.yaml, install check, admission policy, driver, live check
make csi-status                   # pods, StorageClass, PVs, VolumeAttachments
make csi-test                     # a PVC is written on one node, then verified on the other; then readonly raw block
make csi-expand                   # claims grow and keep their data (#70, below); needs CSI_TEST_NODES and make meta-flags
make qos-check                    # a volume's limits hold (#75, below); needs CSI_TEST_NODES and make meta-flags
make csi-failover                 # refused on lab VMs (issue #82): no supported shutdown authority
make csi-logs
make csi-undeploy                 # the test namespaces, the driver, then the admission policy
```

**`make csi-test`'s last step: readonly raw block** (#79, [plan](issues/79/readonly-block/);
not a gate), on the Node where its pod first ran, with `deploy/lab/csi-block-ro-test.yaml` in the
namespace `flaminio-test-block` (Pod Security `baseline`: its Pods run as root, without
capabilities). A writer Pod writes a 64 MiB pattern to a Block PVC with `dd oflag=direct` and
exits; then a static readOnly PV (`flaminio-test-block-ro`, reclaim policy Retain) on the same
volume handle is bound to a reader Pod whose claim is readOnly: kubelet v1.35.0 sends a readonly
block publish only for the Pod's own readOnly claim, not for the PV's `csi.readOnly`, and then also
grants the container read-only device access (the kernel's own refusal of writes is shown by
`make csi-mount-test`'s root tests). The reader reads the pattern with `dd iflag=direct`, its
device must be read-only (`blockdev --getro` prints 1), and an `O_DIRECT` write and a
`blkdiscard` must fail on that read-only ublk device of its own; it then stays running, and the
Node must have exactly one read-only ublk device. The step deletes the reader Pod, checks that
no read-only ublk device remains on that Node, and deletes its namespace, PVCs and static PV.
It reformats nothing.

**The reboot check, by hand** (#79, readonly raw block R7): `KEEP=1 make csi-test` leaves the
reader Pod running, holding its readonly publication, with its namespace and static PV. Reboot
that Node (`sudo reboot` on it). Once it is Ready again, the reader Pod has ended and kubelet
unpublishes it: the node plugin retires the previous boot's record without asking the data plane
(its log shows no read-only device request for it), no read-only ublk device is left
(`cat /sys/block/ublkb*/ro` shows no 1), and no owner record has one: this prints nothing, and
any error output means the check did not run,
`sudo find /var/lib/kubelet/plugins/csi.flaminio.io/node-state -maxdepth 1 -type f -name '[0-9a-f]*' -exec grep -l '"readonly_device"' {} +`.
Then `kubectl delete namespace flaminio-test-block` and
`kubectl delete pv flaminio-test-block-ro`. `KEEP=1` also leaves the first step's Pod (`data-0`,
namespace `flaminio-test`) on the other server: delete that namespace too.

On a server, a reboot leaves three things to restore by hand, and the reader's publication is
unpublished only after the last: the VMs it hosts are not autostarted (`sudo virsh start fl-w
fl-a fl-c` on rhythm), the port forwards are gone (`make net-setup`), and the data node is not
restarted (`flaminio-node` is not enabled): `CLOCK_ATTESTATION=user-2026-12-11 PHYS=a make
phys-up` (`PHYS=b` for rhythm-backup), never `PHYS=all` while the other server holds a published
volume (below).

**`make csi-deploy`** follows the [upgrade notes](upgrade/79-csi-mount-ownership.md)' install,
steps 5 to 9; it stops at the first refusal, and keeps every file it checked in
`.lab/csi-install/`:
1. the kubelet inventories of fl-a and fl-b (`k8s inventory`, above);
2. the identities, `rbac.yaml`, the controller's Secret, and the image imported into each node's
   containerd (`ctr -n k8s.io images import`);
3. kube-controller-manager runs with `--use-service-account-credentials=true` (the DaemonSet
   controller identity the policy exempts);
4. the system workloads recorded (`workloads-live.json`: every Pod and workload), then
   `scripts/csi-install-check.py` on the planned `admission.yaml` (with the exemptions below) and
   the rendered `driver.yaml`, as `kubectl apply --dry-run=client -o json` prints them, against
   them. On a redeploy, the installed node DaemonSet and the Pods it controls are left out: the
   planned DaemonSet replaces them;
5. only if that passes, `admission.yaml`, then `driver.yaml`, and the rollouts;
6. the live check: `csi-install-check.py` on the installed policy, binding, ConfigMap and
   workloads.

**Admission exemptions** (`CSI_ADMISSION_EXEMPTIONS` in `scripts/lab.conf`, audited): the lab's
only system workloads that the policy would otherwise deny are kube-proxy
(`kube-system/kube-proxy`: privileged, hostPaths `/run/xtables.lock` and `/lib/modules`) and
flannel (`kube-flannel/flannel`: hostPaths `/run/flannel`, `/opt/cni/bin`, `/etc/cni/net.d`,
`/run/xtables.lock`). The control plane's static Pods are mirror Pods, exempt as such, and none
of their hostPaths is at, above or below `/var/lib/kubelet`. None of these uses a Bidirectional
mount, and none may: only the Flaminio node plugin is allowed one (79-U7b-F-2). CoreDNS and every lab workload
(`k8s-smoke`, `csi-test`, `bench-pod`, the CSI controller and failover controller) pass as
tenants: no privilege, hostPath or Bidirectional mount. What cannot coexist with the policy
(79-U7a-R2-4):
- **the Longhorn comparison** (`make demo-longhorn`): its manager and CSI plugin need privileged
  Pods and hostPaths under `/var/lib/kubelet`, `/dev` and `/proc`. It runs only on the demo's k3s
  cluster, where the policy is not applied (and where the CSI node plugin refuses to serve);
- **the failover controller's `manual-lockout-v1` hostPaths** (`/etc/flaminio/failover`,
  `/var/lib/flaminio/failover-proofs`, commented out in `driver.yaml`): denied (79-U7b-5). The
  lab keeps the default observe-only failover, and `make csi-failover` refuses anyway (#82);
- **a data-plane Pod** (ADR 0012, proposed): the lab's data plane is the `flaminio-node`
  systemd unit, outside Kubernetes, so nothing in the lab is affected; such a Pod would need its
  own exemption, and its hostPaths `/dev` and `/run/flaminio` are allowed, but `/var/lib/kubelet`
  would not be.

The driver is one binary, `flaminio-csi` ([`control/csi`](../control/csi),
[`control/failover`](../control/failover)), in three roles:
- **Controller** (a Deployment on fl-w). It creates, deletes and publishes volumes in the
  metadata service as the identity `.../admin/csi-controller`. Its key is made on fl-w and
  kept in a Secret.
  - Publishing makes the pod's node the volume's target; publishing again to the current
    target changes nothing.
  - Unpublishing records that the pod's node no longer holds the volume, so that a drain may move it
    ([docs/issues/17](issues/17/spec.md)). It stops no target: the next attach fences the old one. It
    needs the metadata service: while none answers, the unpublish fails and Kubernetes retries it, and
    the volume cannot attach elsewhere.
  - A volume is formatted for the first time only while it is held, so a publish comes first, as
    Kubernetes always does it.
- **Node plugin** (a DaemonSet on fl-a and fl-b). Before it listens it pins `--kubelet-root`
  and its private `--node-state-dir`, reads the node's kubelet inventory
  (`--kubelet-inventory`, `/etc/flaminio/kubelet-inventory.json`), checks its Node's kubelet
  version and its own identity against `--kubelet-profile=kubernetes-v1.35.0`, and opens its
  owner records; any refusal stops it. Each RPC records its intent before an effect and checks
  the kernel's mounts and the daemon's device lifetime before a retry or cleanup:
  1. an operation-bound attach (`attach-operation`), recovered by `attachment-status` after a
     lost reply, never by volume name;
  2. authoritative device-info, a no-follow open checking rdev/sysfs/diskseq, then the complete
     lifetime query again; the checked fd is kept through every effect;
  3. ext4 formatting only with the metadata service's one-shot grant for a new filesystem
     volume, through that fd;
  4. mounts through pinned descriptors, refusing another volume's or an unrecorded mount;
     unpublish and unstage unmount only their own recorded mount, and unstage detaches only
     the recorded lifetime (`detach-device`).

  The [#79 upgrade notes](upgrade/79-csi-mount-ownership.md) give the flags, the inventory's
  format, the admission policy (`deploy/csi/admission.yaml`, applied after `rbac.yaml` and
  checked with `scripts/csi-install-check.py`; `make csi-deploy` applies it, above) and the
  requests now refused.

  `MaxVolumesPerNode` is the daemon's reported limit (default 8); genuine legacy discovery
  reports 1. Restart the plugin after changing the daemon's limit. An unavailable or malformed
  daemon response fails discovery rather than inventing a limit.
- **Failover controller** (a Deployment on fl-w). Default is **observe-only**: NotReady plus
  missing metadata heartbeat may select candidates, but without
  `--failover-authority-config` no out-of-service taint is written (`evidence-unavailable`).
  The only supported authority is `manual-lockout-v1` (physical lockout; lab VMs unsupported).
  Scoped partition recovery is unavailable. `make csi-failover` refuses before power or
  mutation. Epoch fencing still protects Flaminio volumes on attach (see `make partition-test`).

The StorageClass `flaminio` takes `replicas` (default 2), `minIsr` (1), `chunkSize` (256Mi),
`failureDomain` (`node`|`rack`|`zone`) and `failureDomainPolicy` (`strict`|`bestEffort`),
and the limits of [Volume limits](#volume-limits-75).
Label storage nodes with `topology.kubernetes.io/zone` and `flaminio.io/rack` so zone/rack
placement has distinct domains (see docs/followups.md §4). Volumes are `ReadWriteOnce` or
`ReadWriteOncePod`, as a filesystem or a raw block device. The image is built without a
container engine (`crane`, on a pinned Ubuntu base) and imported into each node's containerd;
nothing is pushed to a registry.

`chunkSize` must be a power of two from 1 MiB through 1 GiB. CSI returns a whole-chunk
capacity within the requested range: with 256 MiB chunks, requesting 300 MiB selects 512 MiB,
while a 400 MiB limit refuses that request. With no required size it prefers 1 GiB; a smaller
positive limit is rounded down, with at least one chunk required. Direct metadata creates
must already be whole chunks. The stricter per-RF chunk ceilings and 4 MiB metadata budget
are documented in [architecture §4](ARCHITECTURE.md#4-core-concepts).

Upgrade metadata admission before CSI/nodes and pause creates while admission versions are
mixed. Unsupported existing volumes are refused without automatic migration or deletion.
Local chunk-slot exhaustion is a resource error even when geometry fits; freeing/reclaiming
space is separate from choosing supported geometry.

#### Growing volumes (#70)

The metadata service grows a volume only if it runs with `--volume-expansion`, which is off by default:

```bash
make meta-up                                             # the unit that reads the flags, and a binary that knows them
make meta-flags VOLUME_EXPANSION=1                       # on each instance (VM=w: on that one); 0 turns it off
CSI_TEST_NODES="rhythm rhythm-backup" make csi-expand
```

**Turn it on in the lab only.** A new chunk serves once every one of its copies has been made, at the attach after the
growth, and until then a copy cannot be placed on another node. If a node of one new chunk is down or full then, the I/O
to that chunk waits until the node is back; if the node is gone for good, for ever. An ext4 volume then does not mount,
so its old data cannot be read either. **The whole node waits with it:** the step that hangs on the device (`blkid`, `mount`, `resize2fs`,
`umount`) holds the CSI node plugin's one lock, so no other volume on that node is staged, published, grown or
unmounted until it ends. Outside the lab the flag stays off until such a copy can be placed again, which
is a follow-up ([decisions](issues/70/decisions.md), "For the user", 2). Before it goes on, every metadata instance and
every data plane must be of this version; after a growth, an older data plane cannot serve the volume, so do not go back to one. Take the flag away before you go back to an older metadata service: it does
not know the flag, and would not start.

**To grow a volume,** offline only, raw block or ext4:
1. Stop its pod, and wait until the volume is detached: no `kubectl get volumeattachment` row names its PV.
2. Raise the claim's `spec.resources.requests.storage`. The size is rounded up to whole chunks of the volume (256 MiB by
   default), so the PV can become a little larger than asked. `flaminio-meta expand <volume> <size>` does not round: it
   refuses a larger size that is not whole chunks. No volume shrinks: a smaller size changes nothing.
3. Wait until the PV has the new size (`kubectl get pv`). A pod started before that attaches with the old size, or a
   part of the growth, and must be stopped and started again.
4. Start the pod. The device has the new size from this attach on, and an ext4 filesystem grows before the pod starts.

A claim raised while its pod runs changes the volume's record only: the device keeps its size, and the kubelet reports
"unstage and stage it again (offline expansion)". Stop the pod, wait for the detach, and start it again.

`make meta-flags` writes `/etc/flaminio/meta-flags`, which `make meta-up` keeps, and restarts the instances one at a
time. It stops at the first that does not answer within `META_WAIT` (60 s), and says how to undo it. An instance whose
binary does not know the flag, or whose unit is from before the flags, is refused before anything changes on it: it would
only crash and be started again. An answer does not show that the flag is on; `make csi-expand` does. The flag of the
[volume limits](#volume-limits-75), `QOS=0|1`, is set in the same way; a flag that is not given stays as it is.

While the flag is off, a claim that is made larger waits. The resizer takes the refusal for "in use" and does not ask
again while a pod uses the claim. Once the flag is on, the claim grows after its pod has stopped.

**`make csi-expand`** (`scripts/checks/csi-expand.sh`) checks it. **It has not run: the run is owed,** and so are those of
`make meta-flags` and `make csi-mount-test` with the growth of a mounted ext4. It needs `CSI_TEST_NODES`, since the lab's
VMs cannot attach a volume (#83), and `make csi-deploy` of this version, for the resizer. It takes about 15 minutes; this
is an estimate, never measured.
1. Through each metadata instance, a volume of 1 MiB is created, grown to 2 MiB and deleted
   (`csi-expand-probe-<vm>-<time>-<random>`). An instance without the flag, or an older one, stops the check, which names it.
2. Raw block (`deploy/lab/csi-expand-block.yaml`): a pod with a claim of 4 GiB, and 64 MiB of random data at the start
   of its device. The pod stops, the claim grows to 6 GiB, and the pod starts again. The volume's record, the claim and
   the device must have 6 GiB; 64 MiB are written past the old end; old and added data must have their SHA-256 sums.
   Then its node is cordoned and the pod deleted: on the other node, size and data are checked again.
3. ext4 (`deploy/lab/csi-test.yaml`): the same. The filesystem must have grown by 90% of the 2 GiB or more, and takes
   a file larger than all that was free before.

It refuses, with nothing changed, while the namespace `flaminio-test` exists (`KEEP=1 make csi-test` leaves one), while a
probe of another run does, and unless both nodes are Ready and not cordoned. However it ends, a Ctrl-C included, it uncordons
the node that it cordoned, and deletes what this run made, and only that: its probes, and the namespace `flaminio-test`,
which carries the run's id as a label, with its claim and volume. It formats no disk. What it cannot undo it names, with the command, on the
terminal and in `.lab/csi-expand/<run>/restore.log`. After a `kill -9`, uncordon the node and delete the namespace by hand.
A power failure of a node with a grown volume is not tested: `make csi-failover` refuses to run (#82).

#### Volume limits (#75)

A StorageClass limits each of its volumes with four parameters: decimal numbers without a suffix, 0 by default.

| Parameter | Limit |
|---|---|
| `qosIops` | requests per second, reads and writes together; 0: none |
| `qosBytesPerSecond` | bytes per second, reads and writes together; 0: none, otherwise 1048576 (1 MiB/s) or more |
| `qosBurstIops` | requests that may come at once after a pause; 0: one second of `qosIops`. Only with `qosIops` |
| `qosBurstBytes` | the same in bytes; 0: one second of `qosBytesPerSecond`, otherwise 1048576 or more. Only with `qosBytesPerSecond` |

A volume gets its limits when it is created, and keeps them: neither the StorageClass nor an annotation of the claim
changes them later. A request over the limit waits; it does not fail. A volume starts without credit at each attach.

**Turn them on in two rollouts.** The metadata service creates a limited volume only if it runs with `--qos`, which is off by
default. Nothing checks this order. An older instance creates the volume without its limits: the claim then stays pending, and
its event says so. The volume is empty; delete it by hand after the upgrade, if no PV names it. The claim binds once the volume's
tombstone is gone (`flaminio-meta tombstones`):

```bash
make meta-up                                             # 1. this version everywhere: every metadata instance,
CLOCK_ATTESTATION=user-2026-12-11 PHYS=a make phys-up    #    every data plane (PHYS=b too; the VMs: make node-up),
make csi-deploy                                          #    and the CSI driver
make meta-flags QOS=1                                    # 2. then the flag, on each instance
CSI_TEST_NODES="rhythm rhythm-backup" make qos-check
```

**To go back to an older version,** in this order:
1. `make meta-flags QOS=0`: no new limited volume. Those that exist keep their limits and are served.
2. Delete the StorageClasses with limits, and every limited volume, with its claim. Move its data first: nothing takes
   the limits off a volume.
3. Only then install the older version.

An older metadata instance refuses a limited volume (`DataLoss`): it cannot be attached there, and scans over all volumes,
such as a drain, fail or stop at it. It can only delete it, as a damaged one: the space then stays charged to the nodes until
`flaminio-meta capacity-init --all`. An older data plane is refused the volume when it attaches it, after the volume's
target has moved: the pod waits until a node of this version attaches it. An older metadata service does not know the flag
either, and would not start with it.

**Choose the limits with care:**
- **The longest wait.** Every request that the device has taken can wait for those before it: at the lowest limits (1 request/s,
  or 1 MiB/s with `--io-buf` 1M) 1 s for each, so 128 s with the default depth of 128 and one queue, and more with more
  queues. Further requests wait in the kernel, without a bound.
- **No `kernel.hung_task_panic=1`** on any node that may attach a limited volume, which is every node where its pod may run.
  The kernel reports a task that waits for more than 120 s as hung, and with that setting it panics.
- **For a filesystem, `qosIops` of 100 or more.** A volume is formatted once. If `mkfs.ext4` does not end within the 2
  minutes that the kubelet waits, it is cut, and the volume is never formatted again: it needs a manual recovery, or a
  new claim. For 591 GiB it makes at least 326 requests, so below 3 requests/s it cannot end in time, and somewhat above
  that it may not. This was counted on a file, not measured on a device. Raw block volumes are not formatted.
- **A slow unmount holds up the node's other volumes.** An unmount writes what the page cache still has: 1 GiB at 1 MiB/s
  takes 17 minutes. The node plugin does one thing at a time, so until then no other volume of that node is staged, published
  or removed. Low byte limits suit raw block volumes, or pods that sync before they stop. Any `sync` of the whole host waits for
  those writes too, that of a shutdown included. A memory limit for the pod bounds what it can leave in the page cache.
- **A read-only device may stop slowly.** The read-only devices of a raw block volume (#79) share its limits. One stops once the reads that it still has
  were served in their turn, so at a low limit an unpublish can fail with `the device did not stop within 30 s`. The kubelet repeats
  it, and it succeeds once they are done; each try holds up the node's other volumes for up to 30 s. A new such device can wait in the same way.
- **A small burst can keep a volume below its rate:** credit above the burst is lost while the data plane is busy with something else.
- **Below about 7 requests/s, slow replicas are not found** ([Slow replicas](#slow-replicas-gray-failure-47)): a volume with
  fewer than 32 writes in 5 s is not judged.

**`make qos-check`** (`scripts/checks/qos-check.sh`) checks it. **It has not run: the run is owed,** and so is that of
`make meta-flags QOS=1`. Until then nobody has seen that the kernel keeps a request that waits for longer than its timeout of
30 s. It needs `CSI_TEST_NODES` with physical nodes, since the lab's VMs cannot attach a volume (#83), and both rollouts
above. It takes about 5 minutes; this is an estimate, never measured.
1. Through each metadata instance, a volume of 1 MiB with limits is created and deleted (`qos-probe-<vm>-<time>-<random>`).
   An instance without the flag, or an older one, stops the check, which names it.
2. If the first node has no fio image, it gets one, which stays. fio is built in fl-a, and the image on the workstation: an
   import takes every image that an archive names, so a node that runs other containers takes none from a VM. Its Docker
   containers are checked before and after, as for everything that `phys-up` does.
3. `deploy/lab/qos-check.yaml`: a pod on the first node with a raw block claim of 1 GiB, 200 requests/s and 1 MiB/s. fio reads
   4 KiB blocks for 60 s, 32 at a time, then writes 1 MiB blocks for 90 s, 64 at a time.
4. It passes if the volume's record has these limits, and both jobs ran their time without an error. Over its T seconds, the
   first made 190 T to 200 T + 200 requests, the second wrote 0.95 T to T + 1 MiB, and one write took 30 s or more. The device
   must be the same disk before and after, and the node's kernel log must have no `I/O error` or `timed out` line for it. The
   verdict names the kernel's version: another kernel needs a run of its own.

It refuses, with nothing changed, while a namespace, StorageClass or probe of another run exists, unless both nodes are
Ready and not cordoned, and if the first has another `kernel.hung_task_panic` than 0. It touches no other pod's volume. However it ends, a Ctrl-C
included, it deletes what this run made, and only that: its probes, and the namespace and the StorageClass
`qos-check-<time>-<random>`, with the claim and its volume. It formats no disk. What it cannot delete it names, with the command, on
the terminal and in `.lab/qos-check/<run>/restore.log`. After a `kill -9`, find what is left with
`make kubectl ARGS='get namespaces,storageclasses -l flaminio.io/qos-check'` and delete it by hand.

### Phase-1 benchmark and chaos run (step 8)

```bash
make bench-pod                    # NODE=fl-b RUNTIME=30: reads from a pod, against the raw disk
make chaos                        # ROUNDS=4 SEED=n SIZE=4G: faults under load, crashes, then the block histories are checked
```

**`make bench-pod`.** A pod on `NODE` gets a 16 GiB Flaminio volume as a raw block device.
1. With topology (`WaitForFirstConsumer`), the CSI controller learns the pod's node, and the
   metadata service puts a replica of every chunk there, so reads are local.
2. The pod writes the whole volume once (never-written blocks would read as zeros), then runs
   the read jobs of `make bench-raw`.
3. The same jobs then read the node's raw data disk, read-only.

The table shows both, and the pod's share of raw. fio in the pod is built statically from the
`FIO_VERSION` tag of fio's repository (in fl-a), on the same pinned base image as the CSI
driver.

**`make chaos`** (#49). `ROUNDS` rounds of faults on `VOL` (vol1), under two loads: fio writes `SIZE` (4G) of verified data, and a
client, `flaminio-history`, writes and reads four blocks and records each request and its answer. The target alternates between
fl-a and fl-b. **Not run yet in this form:** it refuses the lab VMs, whose clocks are not admitted (#83), and does not reach the
physical servers ([follow-ups §25](followups.md)).

Each round:
1. Once every ISR is full, fio starts on the target. Until it ends, faults hit the rest, one after another, 20 at most:
   - the other data node stops for 10 s;
   - it is cut off the overlay for 15 s;
   - 100 ms are added to each packet that it sends, for 20 s (a timer there ends this after 80 s, whatever becomes of the run);
   - fl-w's etcd member and metadata service stop for 20 s.

   Each fault must be confirmed in effect, and then confirmed healed. fio must end with no error.
2. Once every ISR is full again, the target's node is killed with SIGKILL while writes of the client are in flight.
3. The volume fails over to the other node. A new client goes on there, and fio verifies every byte. Then the killed node starts.

**What is checked.** At the end the checker looks for an order of all the client's requests that explains each answer, across the
kills. If there is none, it names the block and the kind: `lost_write`, `stale_read`, `resurfaced_write` or `foreign_content`.
This covers the first block of four chunks (0, n/2, 3n/4 and n−1 of n), not the volume: of the rest, fio's verification says only that
its own writes are there. A record that is incomplete, or that the checker cannot decide within its limits, is `undecided`, and that
fails the run too. So does a round without a fault, a kill without a write in flight, or an error while the target was alive.

**The seed.** `SEED` (1 to 18 digits) fixes the sequence of the faults, not their timing. Without one, the run draws it, and prints and keeps it.
`ROUNDS` is 124 at most, and all histories together 128 MiB: a run that needs more fails.

**It refuses, with nothing changed,** if:
- a clock is not admitted, the store identity mode is not active, a link is cut or slow, or fl-w's services do not answer;
- an earlier run from this workstation is not healed;
- either data node has another volume, which the kills would hit;
- `VOL` is named as a volume of the CSI driver or of another check, has other than 2 replicas with a minimum of 1, or fewer than 8 chunks;
- one of the four checked chunks is not on fl-a and fl-b, `SIZE` is not whole MiB, or fio would reach the checked block of chunk n/2.

fio overwrites `VOL`. Each node that the run restarts starts with the lab's defaults: a node that you had started with other settings, such as
`STATE_DIR` or `ZERO_COPY`, does not get them back.

**What is kept,** in `.lab/chaos/run-<16 hex>/`: `report`, `verdict.json`, the histories (`segment-<n>`) and their `manifest`, `faults.log`, `fio.log`,
`seed`, `heal-ledger`, and after a failure `restore.log`. The `manifest` and `verdict.json` are written by the check at the end: a run that fails before
it says why in `report`, and has no verdict. The run deletes none of it, nor the histories on the VMs, in
`~/.flaminio-lab/chaos-<16 hex>/`. To check a kept run again:

```bash
cargo run --release --manifest-path dataplane/Cargo.toml -p flaminio-repl --example check_history -- \
    --manifest .lab/chaos/run-<16 hex>/manifest
```

**If it is interrupted** it heals its faults and ends its clients and fio jobs, and names what it could not undo. After a `kill -9`:

```bash
make chaos-heal RUN_DIR=.lab/chaos/run-<16 hex>   # from the run's ledger; safe to repeat
```

Never run it beside a run that still goes on: it cannot tell, and would heal that run's faults and end its clients, so the run fails. A delay that a version
before #49 left behind is not its own; end that with `scripts/lab.sh exec fl-b sudo tc qdisc del dev wg0 root` (or fl-a).

## Physical nodes (qualified clock)

The lab VMs cannot run the data plane (#83). The two servers can: both are physical, with the
`tsc` clock source, and the user attested their clock contract on 2026-12-11 (decisions
79-U7b-P-*). `make phys-up` makes them Flaminio data nodes and Kubernetes workers of the lab's
kubeadm cluster (control plane fl-w), beside what already runs there, for `make csi-test` (#79,
follow-ups §18):

| Node | Server | Overlay | Data device |
|---|---|---|---|
| `rhythm` | rhythm | 10.77.0.5 | the file `/var/lib/flaminio-lab/data.img` (100 GiB, preallocated), on a loop device with direct I/O (`flaminio-data-loop.service`) |
| `rhythm-backup` | rhythm-backup | 10.77.0.6 | the logical volume `ssd/flaminio-data` (100 GiB), on a new RAID1 `/dev/md/ssd` over the two Micron 5400 SSDs `PHYS_B_MD_DISKS` names (`scripts/lab.conf`); the rest of the volume group stays free |

Neither server's HDDs is ever named: the array's disks are the two by-id paths of the
allowlist, and each is checked unused (whole, non-rotational, fixed; no partition, holder, mount,
swap, md or LVM use; `wipefs --no-act` and `blkid -p` find nothing) just before `mdadm --create`.

```bash
make phys-firewall                                       # only where ufw is active: see below
CLOCK_ATTESTATION=user-2026-12-11 make phys-up            # both servers (PHYS=a|b|all)
make csi-deploy                                          # inventories and image for the servers too
CSI_TEST_NODES="rhythm rhythm-backup" make csi-test      # the test Pod on the two servers only
make phys-status
CONFIRM=yes make phys-down                               # everything below, but the md array and VG
```

Needs the lab's port forwards (`make net-setup`: its `iptables` rules do not survive a server's
reboot, and without them the other server cannot reach the VMs after `mesh up`), the overlay
among the VMs (`make mesh-up`), Kubernetes (`make k8s-up`) and the
metadata service (`make cluster-up`); the lab user's passwordless sudo on the servers, as
`host-prep` does.

**`make phys-up`** starts with read-only checks on both servers, so nothing is touched if one
refuses: the attestation; physical, clock source `tsc`, `ublk_drv` available; no `wg0` or
Kubernetes it did not make, none of the five Kubernetes packages installed by anyone else
(k8s-install would change and hold it), and no k3s; every container running; the VMs reaching
each other over `virbr0`. It records the containers, the host-wide settings and the published ports, and
logs the ports published on 127.0.0.1. Then come the cluster's kube-proxy configuration (below)
and the build; per server the data device, containerd, the Kubernetes packages, flaminio-io, the
identities and the clock contract; the overlay; per server `kubeadm join`, the wait for the Node
and its kube-proxy and flannel Pods, and the checks against that record; then the kubelet
inventories, the nodes (formatting a data device only if both of its 4 KiB ends are zero and
`blkid` finds nothing), and the checks again. It can run again after a failure: what is already
in place is not rewritten, and a restart follows what is on the server (flaminio-containerd
restarts if it started before its files last changed; kube-proxy's Pods if their annotation is
not the configuration's hash), so a run interrupted between a write and its restart completes
it on the next. **It restarts the data node (`flaminio-node`) on every selected server:** a
volume published there loses its device under its mounts, and its Pod fails; the plugin then
refuses to unpublish it (its device lifetime changed) until its mounts are unmounted by hand.
Select only the servers without published volumes (`PHYS=a` or `PHYS=b`). If a run stops early, the containers are compared with the run's baseline on
the way out, and a change is reported.

**The clock contract** is written only with `CLOCK_ATTESTATION=user-2026-12-11` (the user's
attestation of 2026-12-11): `/etc/flaminio/clock-contract.json`, root-owned, mode 0600, with
`clocksource` `tsc`, the node's id, `host_kind` `physical` and the values of
[Qualified physical clock admission](#qualified-physical-clock-admission-and-restart). Without
it, `phys-up` refuses before it contacts a server. An existing contract that differs is never
replaced. `flaminio-io clock-check` must accept it; if it refuses, a contract written in that
run is removed again.

**Docker is never touched.** Kubernetes runs on its own containerd 2.3.8 and runc v1.5.3 under
`/opt/flaminio-k8s` (`flaminio-containerd.service`, `/etc/flaminio-containerd`,
`/var/lib/flaminio-containerd`, socket `/run/flaminio-containerd/containerd.sock`, NRI off):
Docker's `/etc/containerd`, `/run/containerd`, `/var/lib/containerd`, `containerd.service` and
`/usr/bin/containerd` are never written. One exception the scripts cannot avoid: containerd's
runc shims put their sockets in `/run/containerd/s/` (fixed in containerd, hashed by socket
address, so they never collide with Docker's; each shim removes its own). runc's state is in
`/run/flaminio-containerd/runc`. Apt runs with `NEEDRESTART_SUSPEND=1`, so Ubuntu's needrestart
restarts no service.

Every step that changes a server runs between two snapshots of `docker inspect` (name, id,
state, start time, restart count of every running container): before it, every container must be
running, and on rhythm-backup one must match `gymreel` (`PHYS_B_GUARD`); after it, if a
container that ran before stopped, restarted or was recreated, the run stops at once and says
so. The snapshot of the first checks is the run's baseline: it is compared again once the Node's
Pods run and at the end, so a restart between two steps shows too. The snapshots are in
`.lab/phys/NODE/docker.log`. The guard cannot tell why a container ended: **a one-shot or
scheduled container (a migration, a cron job) that finishes meanwhile stops the run**. Check
that it was meant to end, then run the command again; better, pick a time when none is due.

The build of flaminio-io runs on rhythm (or, with `PHYS_BUILD_ON=local`, on the workstation:
Linux x86_64 with Docker), in the pinned `rust:1.99.0-slim-bookworm` image
(`PHYS_BUILD_IMAGE`, by digest), in a container bounded to 8 CPUs, 16 GiB and 4096 processes
(`PHYS_BUILD_CPUS`, `PHYS_BUILD_MEMORY`, `PHYS_BUILD_PIDS`), from the tracked files
(`git ls-files -c`: a new file must be at least staged). The container goes when it ends; the
image stays, also after `phys-down`. Use `PHYS_BUILD_ON=local` while rhythm's `DOCKER-USER` rule
drops what its containers receive from outside the campus network: the build there cannot
download its packages. Where it ran, `sudo docker image rm IMAGE` with
`PHYS_BUILD_IMAGE`'s value (`scripts/lab.conf`) removes it.

**Swap stays on.** The kubelet runs with `failSwapOn: false` and `memorySwap.swapBehavior:
NoSwap` (a kubeadm patch), and `kubeadm join` ignores only its `Swap` preflight check. Nothing
runs `swapoff`.

**The firewall** is the separate step `make phys-firewall`, run only where ufw is active
(`sudo ufw status`). Its only changes: `ufw allow in on wg0`, and the overlay's port
(UDP 51830) from the other server's address. The VMs on the same server reach it through
`virbr0`, which `host-prep` already allows. If you prefer to run it yourself, on each server:

```bash
sudo ufw allow in on wg0 comment 'flaminio-lab overlay'
sudo ufw allow proto udp from OTHER_SERVER_IP to any port 51830 comment 'flaminio-lab overlay'
```

**What else changes on the hosts.** Kubernetes needs `br_netfilter` (flannel's pod traffic
crosses the `cni0` bridge): with it loaded, the bridges of Docker and libvirt (`docker0`,
`br-*`, `virbr0`) send their traffic through iptables too. Docker's and `host-prep`'s rules are
expected to accept it, and `phys-up` checks that they do: it logs `br_netfilter` and the
`bridge-nf-call` settings before and after, the server's VMs must still ping the server and each
other over `virbr0`, and every published TCP port that answered on loopback before must still
answer (a connection opened and closed at once).

kube-proxy changes no host-wide sysctl: its configuration
(`scripts/lab.sh k8s kube-proxy`, which `phys-up` runs before a server joins; `k8s-up` sets it
on a new cluster) turns NodePorts on localhost off, so it leaves `route_localnet` alone (on, it
could open the ports published on 127.0.0.1 to the network), and leaves the conntrack limit and
its TCP and UDP timeouts at the kernel's values. `phys-up` compares all six with the
preflight's, and if one changed it stops and prints the `sysctl -w` that restores it. To give
the VM cluster kubeadm's own kube-proxy configuration back, replace the ConfigMap's
`config.conf` with `sudo kubeadm config print init-defaults --component-configs
KubeProxyConfiguration`'s KubeProxyConfiguration document, with `clusterCIDR: 10.244.0.0/16`
(`kubectl -n kube-system edit configmap kube-proxy` on fl-w), then `kubectl -n kube-system
rollout restart daemonset kube-proxy`. NodePorts are served on the
overlay (10.77.0.0/24) only, also on the VMs; kube-proxy's health and metrics endpoints are on
127.0.0.1, and the server's kubelet listens on its overlay address. kube-proxy adds its `KUBE-*`
chains; flannel adds `FLANNEL-*` chains and the `cni0` and `flannel.1` links.

| Step | Change | Undo |
|---|---|---|
| `phys-firewall` | ufw: in on `wg0`; UDP 51830 from the other server | `sudo ufw status numbered`, then delete the two `flaminio-lab overlay` rules |
| `phys-up` (rhythm) | `/var/lib/flaminio-lab/data.img` and its marker `data.img.flaminio`, `flaminio-data-loop.service` | `phys-down` |
| `phys-up` (rhythm-backup) | `mdadm`, `lvm2` if missing; `/dev/md/ssd` (RAID1 over the two SSDs, in `/etc/mdadm/mdadm.conf` and the initramfs); the PV and VG `ssd`; the LV `ssd/flaminio-data`, tagged `flaminio-lab-phys` (an LV of that name without the tag is adopted only if blank) | `phys-down` removes the LV only, and only with the tag. The array and VG stay (the user's decision of 2026-12-11); to remove them by hand: `sudo vgremove ssd && sudo pvremove /dev/md/ssd && sudo mdadm --stop /dev/md/ssd && sudo mdadm --zero-superblock DISK…`, the line out of `mdadm.conf`, `sudo update-initramfs -u` |
| `phys-up` | containerd, runc and ctr in `/opt/flaminio-k8s`; `/etc/flaminio-containerd`; `flaminio-containerd.service`; `/var/lib/flaminio-containerd`, `/run/flaminio-containerd` | `phys-down` |
| `phys-up` | the pkgs.k8s.io keyring and apt pin, the held packages kubeadm, kubelet, kubectl, cri-tools, kubernetes-cni (as `k8s-up`); missing `curl gpg socat ethtool conntrack iptables`; `/etc/modules-load.d/flaminio-k8s.conf` (br_netfilter), `/etc/sysctl.d/90-flaminio-k8s.conf` (bridge-nf-call); `/etc/kubernetes` (and `flaminio-patches`), `/var/lib/kubelet`, `/etc/cni/net.d/10-flannel.conflist`, flannel's state in `/var/lib/cni`, `/opt/cni/bin/flannel`, `/etc/flaminio/kubelet-inventory.json`; `/var/lib/flaminio-lab/k8s` (the marker: which of these packages were not there before) | `phys-down` (only the packages the marker names; br_netfilter stays loaded until a reboot or `sudo modprobe -r br_netfilter`; the installed apt tools stay) |
| `phys-up` | `/opt/flaminio/bin/flaminio-io`; `/etc/flaminio/pki`, `/etc/flaminio/agent-pki`, `/etc/flaminio/.pki.lock`; `/etc/flaminio/clock-contract.json`; the `flaminio-node` unit (as `node-up`), `/var/lib/flaminio`; `wireguard-tools`, `/etc/wireguard/wg0.{key,conf}`, `wg-quick@wg0` | `phys-down` (`wireguard-tools` stays) |
| `phys-up` | on fl-w: the Nodes `rhythm`, `rhythm-backup`; on fl-a, fl-b, fl-c, fl-w: the overlay's two new peers | `phys-down` |
| `phys-up` | the cluster's kube-proxy configuration (its ConfigMap, and a restart of the DaemonSet if it differed) | none needed: the lab's configuration from now on |
| `phys-up` (rhythm) | the build image in Docker | `sudo docker image rm IMAGE` |

**`CONFIRM=yes make phys-down`** checks first, read-only, on every selected server: no
`/dev/ublkb*` mounted, no volume with a replica on the node and no tombstone of it in the
metadata. Then it stops the node, runs `kubeadm reset` against the separate containerd, removes
everything of the table above but the array, its volume group, the ufw rules, `wireguard-tools`
and the apt tools, deletes the Nodes and the overlay's peers. Of iptables it removes only
Kubernetes' and flannel's rules and chains (`KUBE-*`, `CNI-*`, `FLANNEL*`), never a whole table:
Docker's, ufw's and libvirt's rules stay. It ends with the same checks as `phys-up`: the
containers, host-wide settings, published ports and VMs as before it. It refuses a Kubernetes
that `phys-up` did not install (no marker), a logical volume that is open or without its tag,
an image file without its marker, and leaves a `wg0.conf` that is not the lab's.
`CONFIRM=yes make k8s-uninstall` refuses while a server is joined.

## Running the tests yourself

| Command | Where | Duration | What it checks |
|---|---|---|---|
| `make test` | workstation | 2 min | Rust and Go unit and integration tests |
| `make sim` | workstation | 5 min | 20,000 simulated runs of the replication protocol (`SEEDS`), then every injected bug must be caught |
| `make meta-interop` | workstation | 1 min | the Rust metadata client against the Go service, over mutual TLS |
| `make check` | workstation | 10 min | all of the above, plus `make lint` |
| `make csi-mount-test` | workstation, root (sudo), physical host | a few minutes | the CSI image's own blkid/mkfs.ext4/resize2fs/mount on disposable ext4 and raw loops: stage, growth of one of two mounted stages (#70, not run yet), publish, readonly and writable writes, refused busy/stacked/child unmounts, injected tool failures, native unmount and complete cleanup; and readonly raw block on real read-only ublk devices that a local flaminio-io serves (it loads `ublk_drv`): every write path refused, `O_DIRECT` coherence, plugin crashes, nothing left. Opt-in, not in `make test`, `make check` or CI; never on lab VMs |
| `make csi-admission-test` | workstation, Docker | 1 min (after the first image pull) | the CSI node plugin's admission policy (`deploy/csi/admission.yaml`) on a real kube-apiserver v1.35.0 in Docker: each denial per container class, the node plugin's exemption and its forgeries, mirror Pods, exempt agents, missing and non-canonical parameters, type checking, and `scripts/csi-install-check.py` before and after the install. Opt-in, not in `make test`, `make check` or CI; never the lab |
| `make vm-test` | fl-a | 5 min | the test suite on Linux, including io_uring and ublk |
| `make meta-smoke` | lab | 2 min | metadata through etcd member loss; refusal of unauthenticated callers |
| `make node-fault` | lab | 5–10 min | verified writes through a replica restart; ISR restored; failover |
| `make node-fault-both` | admitted physical deployment | two fault runs | both volume roles through replica restart and failover |
| `make multi-vol` | admitted physical deployment | at least 10 min plus setup | distinct verified volumes, continuous overlapping completions, isolation on deposition |
| `make block-contracts NODE=… CONFIRM=yes` | admitted node | about 2 min per run, two runs | the [block durability contract](#block-durability-contract-84) as the kernel sees it: limits, issued requests, discard refused, read back; leaves its volume for `make vol-delete` |
| `make bench-ab A=REV B=REV` | admitted physical deployment | hours | pinned-build read/write shares of raw; reset-disk writes require explicit authorization |
| `make partition-test` | lab | 3–5 min | the old target, cut off, serves no stale reads and loses no acknowledged write |
| `make bench-pod` | lab | 10 min | reads from a pod with a Flaminio volume against the raw disk |
| `make bench-reads` | lab | 15 min per run | `VOL` (vol1) against raw by the [performance plan](performance-plan.md)'s rules: raw reads where the volume's data is on the disk, found by tracing a read of it (bpftrace); ends with fio's check of every block. `MODE=zero-copy\|verify`, `QUEUES`, `POLL_US`, `NUMJOBS` |
| `make chaos` | lab | not run yet in this form; refused on the lab VMs (#83) | [random faults](#phase-1-benchmark-and-chaos-run-step-8) under a verified write load, each round ending with a crashed target and a verified failover; then the histories of four blocks are checked for lost writes and stale reads (#49) |
| `make drain-test` | lab | 15–25 min | a node drained under a verified write load; the destination then serves every byte alone; the drained node keeps no copy (this last check has not run yet) (needs `make data-node-up`) |
| `make domain-drain-test` | lab | not run yet | drains keep a `zone`/`strict` volume's zones or fail with the reason; `bestEffort` falls back (needs `make data-node-up` and no volume) |
| `make drain-unattached` | lab | not run yet | drains move volumes that no client holds, through a crash of the maintenance node; ends with `drain-test` (needs `make data-node-up` and no volume) |
| `make capacity-check` | lab | not run yet; refused on the lab VMs (#83) | [the capacity ledgers](#capacity-72) follow creates, a move and deletions exactly, and stop them at the watermarks |
| `make rebuild-test` | lab | not run yet; refused on the lab VMs (#83) | [the replicas of a failed node are replaced](#node-states-and-the-automatic-rebuild-45) with no command, after a stop and after a declaration, under verified writes; each node alone then serves every byte (needs `make data-node-up` and no volume) |
| `make scrub-check TARGET=… CONFIRM=yes` | lab | not run yet; refused on the lab VMs (#83) | [a block damaged on a replica's disk](#scrub-passes-46) is found by a scrub pass, and nothing else is; the check puts it back (needs `LAB_TOOLS=1 make deploy`); leaves its volume for `make vol-delete` |
| `make gray-failure-check TARGET=c REPLICAS="a b" MODE=… CONFIRM=yes` | lab | not run yet; refused on the lab VMs (#83) | with the link of a replica's node slow, [the reads go to the other replica](#slow-replicas-gray-failure-47) and come back once; no ISR changes (needs `make data-node-up`, and nothing attached) |
| `scripts/checks/dirty-resync.sh` | lab | not run yet; refused on the lab VMs (#83) | [what a resync moves](#dirty-region-resync-44) after a node's absence, with the same target and with a replaced one |
| `scripts/checks/releases.sh` | lab | not run yet; refused on the lab VMs (#83) | [the copies that moves and deletions leave](#copies-that-moves-and-deletions-leave-13) are deleted, and a volume created again reads zeros |
| `make rotation-test` | lab | not run yet; 6 h, or a week | [certificates renewed](#certificates-and-their-renewal-16) again and again under load and faults, with no restart; with `EXPIRE=c`, an expired node refused, then back (needs `make data-node-up`, `vol1` and the CSI driver) |
| `make k8s-smoke` | lab | 1 min | Kubernetes over the overlay |
| `make csi-test` | lab | 5 min | a PVC provisioned, formatted, written, moved to the other node, verified; then readonly raw block on the first node (cannot run on the lab VMs: the data plane needs a host qualified for the physical clock profile, #83; with `CSI_TEST_NODES="rhythm rhythm-backup"` on the [physical nodes](#physical-nodes-qualified-clock); follow-ups §18) |
| `make csi-expand` | lab | not run yet; about 15 min (an estimate); the lab VMs cannot (#83) | [claims grow](#growing-volumes-70) from 4 to 6 GiB while no pod uses them, as raw block and ext4, and keep their old and added data on both of `CSI_TEST_NODES` (needs `make meta-flags VOLUME_EXPANSION=1`) |
| `make qos-check` | lab | not run yet; about 5 min (an estimate); the lab VMs cannot (#83) | [a volume's limits](#volume-limits-75) hold: fio on a raw block claim with 200 requests/s and 1 MiB/s is no faster and not much slower, and writes that wait for more than 30 s do not fail (needs `make meta-flags QOS=1`) |
| `make csi-failover` | lab | — | refused (issue #82): lab VMs have no supported shutdown authority; physical-host qualification is separate |
| `make lab-test` | lab | about 30 min | every lab test above, in order |

From an empty lab, before the lab tests:

```bash
make lab-up && make cluster-up             # VMs, overlay, identities, etcd, metadata service
make deploy && FORMAT=1 make node-up       # nodes on fl-a and fl-b; FORMAT=1 writes a new store UUID
                                          # node-up activates identity mode on an empty cluster
make vol-create && make vol-attach VM=a    # the test volume; needs identity mode ACTIVE
make k8s-up && make csi-deploy             # Kubernetes and the CSI driver
```

## Long-running jobs

`bench-raw` and `bench-store` run inside the VM as a transient systemd unit. The workstation
only polls for output, so a dropped SSH connection (laptop sleep, network change) does not kill
the run. If the connection drops anyway, rerun the target, or read the log in the VM at
`~/.flaminio-lab/<unit>.log`.

## Health checks

- `make vm-status` runs a trivial process on **every vCPU** of each VM and reports any vCPU
  where processes fail, plus whether CET is on.
- `make vm-console-log VM=a` shows a VM's console (kernel messages, panics), which is logged on
  its host in `/var/log/libvirt/qemu/<vm>-console.log`.
- `make vm-restart VM=b FORCE=1` hard-resets a hung guest.

## Known issues

### 2026-10-08: CET (shadow stack) failures in guests

**Symptoms.** About an hour after boot, every user process scheduled on **vCPU 2** of fl-a was
killed with `segfault at 7726019fffb0 ... error 46`, while the other seven vCPUs were fine
(`taskset -c 2 /bin/true` failed 5 times out of 5; every other vCPU succeeded 5 out of 5). Page-fault error
`0x46` is `WRITE | USER | SHSTK`: a shadow-stack write. The fault address was the same in every
process, including processes that had never enabled shadow stacks, which points to a stale
shadow-stack pointer on that vCPU rather than to anything in the processes or on disk. In the
same period fl-b hung: vCPU 0 spinning in the guest kernel (privilege level 0, not halted, interrupts
enabled), with no console log to say why.

**Environment.** Host and guest kernels 7.0.0-34. Host-passthrough CPUs (Xeon 6527P and Xeon
E-2436, both with CET). Both guests reported `user_shstk`.

**Workaround (lab only).** The guests boot with `clearcpuid=user_shstk ibt=off`
(`GUEST_KERNEL_ARGS` in `scripts/lab.conf`, applied by `make provision`), and consoles are now
logged so a recurrence leaves evidence. This disables a security feature **inside the lab VMs
only**. It is a workaround for KVM/CET on these kernels, not a product decision. Before
re-enabling it (`GUEST_KERNEL_ARGS=""`), retest with newer host kernels and QEMU, and consider
reporting upstream with the evidence above. The failing processes were unrelated programs
(`systemd`, `sshd`, `lsblk`, `dash`). The first fault (uptime 3304 s) came about 20 minutes into
a store benchmark run, so the benchmark load may have triggered the bug. It is not known
whether it did. Per-vCPU CPU state is kernel/KVM territory, which a userspace program cannot
corrupt without a kernel bug.

## Security notes

- The replication port is reachable only from rhythm's address. This was checked: a
  connection from elsewhere does not get through.
- VMs accept SSH key logins only (no passwords). The `ubuntu` user has passwordless sudo inside
  the VM.
- The VMs sit on each host's NAT network, so nothing else on the campus network can reach them.
- Overlay traffic between the VMs is encrypted by WireGuard, and etcd and the metadata
  service add mutual TLS on top. The forwarded UDP ports accept only the other server's
  address.
- Replication traffic in the MVP is **not yet encrypted**. mTLS comes with the replication
  protocol (ARCHITECTURE §15.2). Until then, don't put real data in the lab.

## Troubleshooting

| Symptom | Check |
|---|---|
| `bash >= 4.4 required` | `brew install bash`, and make sure `/opt/homebrew/bin` comes before `/bin` in `PATH` |
| `make net-check` fails | `scripts/lab.sh net-setup` again. Then `ENV_VARS=… scripts/host/net-forward.sh status` on rhythm-backup, or simply look for `flaminio-lab` in `sudo iptables -S FORWARD` |
| `certificate expired`, `CertificateExpired` or `expired certificate` in a log | `make pki-renew`, with `VM=<server>` for a physical node; the demo's Secret as above. Nothing to restart |
| VM has no network | `make vm-console VM=a` (exit with `Ctrl-]`), and check `sudo ufw status` on the host |
| VM unreachable after it was recreated | It got a new host key. `make vm-destroy` cleans `.lab/known_hosts`; otherwise run `ssh-keygen -R <ip> -f .lab/known_hosts` |
