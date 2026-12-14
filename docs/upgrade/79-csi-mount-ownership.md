# Upgrading to CSI mount ownership (#79)

The CSI node plugin now owns what it mounts: it keeps a durable record of every stage and
publication, checks the kernel's mounts and the data plane's device lifetime before every
retry or cleanup, and formats a filesystem only with the metadata service's one-shot grant for
a new filesystem volume. The decision is [ADR 0021](../adr/0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md);
the plan, choices and evidence are in [docs/issues/79](../issues/79/) (`decisions.md`,
`report.md`).

The upgrade is quiesced and has no automatic migration: existing mounts are never adopted, and
nothing deletes volume data. There is no fallback to the previous lifecycle and no switch to
turn the new one off. Read the whole page before starting.

## Requirements

- **Kubelet profile `kubernetes-v1.35.0`, the only one qualified.** Every node that runs the
  node plugin runs the upstream Kubernetes kubelet exactly v1.35.0
  (`status.nodeInfo.kubeletVersion` is `v1.35.0`), one kubelet per host and kubelet root.
  Vendor builds of the same version are another profile and are refused: k3s (for example
  `v1.35.0+k3s1`), RKE2, distribution-patched kubelets. Another
  version or distribution needs its own pinned-source qualification (a later plan; see
  [follow-ups](../followups.md) §17).
- **Linux 6.6 or later** ([ADR 0003](../adr/0003-kernel-baseline.md)) with `open_tree`,
  `mount_setattr` and `move_mount`. The image's own `blkid`, `mkfs.ext4` and `mount` run with
  inherited descriptors.
- **The DaemonSet controller's identity.** The admission policy exempts the node plugin's Pods
  only when the API server's DaemonSet controller creates them as
  `system:serviceaccount:kube-system:daemon-set-controller` (kube-controller-manager with
  `--use-service-account-credentials`, kubeadm's default) or `system:kube-controller-manager`
  (without it). Confirm which one your control plane uses before applying the policy. On any
  other identity the node plugin's Pods are refused, and the policy must not be used on that
  cluster (decision 79-U7a-R2-3).
- **The kubelet root is shared.** The plugin mounts `--kubelet-root` with Bidirectional
  propagation and refuses to serve unless that mount is in a shared peer group.
- **The kubelet root and its parents are root-owned and writable by root only.**
  `--kubelet-root` and each directory above it (`/`, `/var`, `/var/lib` for the default) must be
  a directory, not a symbolic link, owned by root, without group or other write permission. The
  plugin refuses to start otherwise, before it listens, with `node paths: pin kubelet root:
  trusted ancestor "kubelet": directory must be root-owned and non-writable by group/others`
  (the name is the offending component). Upstream's kubelet v1.35.0 deb from pkgs.k8s.io
  (`kubelet_1.35.0-1.1`) ships `/var/lib/kubelet` as `root:root` mode 0775, and installing or
  upgrading that package applies that mode again. After installing it, and after every
  reinstall or upgrade of it, tighten the root, and check its parents (never loosen them):

  ```bash
  test -d /var/lib/kubelet && ! test -L /var/lib/kubelet &&
      sudo chown root:root /var/lib/kubelet && sudo chmod go-w /var/lib/kubelet
  stat -c '%n %U:%G %a' / /var /var/lib /var/lib/kubelet   # each root:root, no group/other w
  ```
- **The metadata service and every data-plane node (`flaminio-io node`) are upgraded first**,
  to the same release: the node plugin uses their operation-bound attach, status and
  conditional-detach commands and the initialization methods.

## New node plugin flags

| Flag | Default | Meaning |
|---|---|---|
| `--kubelet-root` | `/var/lib/kubelet` | The kubelet's root directory; must equal the inventory's `kubelet_root` and the admission ConfigMap's `kubeletRoot` |
| `--node-state-dir` | `/var/lib/kubelet/plugins/csi.flaminio.io/node-state` | The plugin's private state (root, mode 0700): owner records, `profiles/`, `lock`. Keep it across restarts; never edit it |
| `--kubelet-profile` | none, required | `kubernetes-v1.35.0`, the only accepted value |
| `--kubelet-inventory` | none, required | The node's inventory file; `deploy/csi/driver.yaml` mounts `/etc/flaminio/kubelet-inventory.json` |

The node plugin also needs the in-cluster API (its service account reads its Node, PVs and Pods;
`deploy/csi/rbac.yaml`). `--node-id` must be the Kubernetes Node's name; the DaemonSet passes
`spec.nodeName`.

**The CSI socket moves** from `/var/lib/kubelet/plugins/csi.flaminio.io/csi.sock` to its own
directory, `/var/lib/kubelet/plugins/csi.flaminio.io/socket/csi.sock` (decision 79-U7b-F-1). Only
that directory is mounted, as `/csi`, in the node plugin and in its registrar and liveness-probe
sidecars; `--node-state-dir` beside it is reached only through the plugin's kubelet-root
mount, so the sidecars cannot reach the state. The plugin refuses to start unless the socket's
directory is root-owned, writable only by root, neither at, above nor below `--node-state-dir`,
and holds nothing but its socket. The registrar registers the new path when the DaemonSet's
Pods are recreated, and the kubelet re-registers the driver there; nothing else changes for
the kubelet. The old socket file in the plugin directory is left over and unused: once the
rollout is done, remove it on each node with `sudo rm
/var/lib/kubelet/plugins/csi.flaminio.io/csi.sock` (that one socket file only, never the
directory).

## The kubelet inventory

Each node has one file, `/etc/flaminio/kubelet-inventory.json`, written by an administrator
after verifying that node's kubelet: a regular file with one link, owned by root and writable by
nobody else, under root-owned directories, at most 4 KiB. Its content is exactly this canonical
JSON, one line, fields in this order, no spaces, with at most one trailing newline:

```json
{"schema":1,"profile":"kubernetes-v1.35.0","node":"NODE","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":"HEX","kubelet_config_sha256":"HEX"}
```

- `node` is the Kubernetes Node name; `kubelet_root` the kubelet's `--root-dir` (no trailing
  slash), equal to the plugin's `--kubelet-root`;
- the two digests are 64 lowercase hex digits: the SHA-256 of the kubelet binary you verified
  against the upstream v1.35.0 release, and of the kubelet configuration file you reviewed. The
  plugin checks their form, not the host's files: they record what the administrator verified.

For example, on the node:

```bash
bin=$(sha256sum /usr/bin/kubelet | cut -d' ' -f1)          # the verified upstream binary
cfg=$(sha256sum /var/lib/kubelet/config.yaml | cut -d' ' -f1)
printf '{"schema":1,"profile":"kubernetes-v1.35.0","node":"%s","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":"%s","kubelet_config_sha256":"%s"}\n' \
    "$(hostname)" "$bin" "$cfg" | sudo install -D -o root -g root -m 0644 /dev/stdin /etc/flaminio/kubelet-inventory.json
```

(Use the real paths of your kubelet binary and configuration, and the Node's name if it differs
from the host name.) A malformed or mismatching inventory stops the plugin before it listens,
and it names the refusal in its log. A missing one never starts it: `driver.yaml` mounts the
file as a hostPath of type `File`, so the node's Pod stays in `ContainerCreating` and its events
(`kubectl -n flaminio-system describe pod POD`) show the hostPath type check failing for
`/etc/flaminio/kubelet-inventory.json`.

`scripts/csi-install-check.py` compares the admission ConfigMap's `kubeletRoot` with the node
DaemonSet's `--kubelet-root`; it cannot read the inventories on the hosts. The plugin compares
its inventory's `kubelet_root` with its `--kubelet-root` at every start, so the two checks
together bind all three.

**A kubelet change** (upgrade, reinstall, configuration or root change) on a node with Flaminio
volumes: drain the node's volumes first (below), change the kubelet, tighten the kubelet root
again (a package install or upgrade resets it to 0775; Requirements, above), update the
inventory, and restart the node plugin's Pod on that node, which requalifies at start. Only
v1.35.0 is qualified, so a kubelet upgrade leaves that node without a CSI node plugin.

## Requests now refused

After the upgrade these are refused, most of which the previous release accepted
(79-U6a-R1-3, 79-U6b-3, 79-U7a-4):

- mount flags outside `ro`, `rw`, `nosuid`, `nodev`, `noexec`, `noatime`, `relatime`,
  `strictatime`, `nodiratime`, each given alone: for example `discard`, `data=ordered`,
  `errors=remount-ro`, from a StorageClass's or PV's `mountOptions` (InvalidArgument);
- `ro` together with `rw`, two atime modes, or `rw` under a readonly request or a reader-only
  access mode;
- any `volume_mount_group`, a filesystem type other than ext4, an access mode other than the
  single-node ones (SINGLE_NODE_WRITER, SINGLE_NODE_READER_ONLY, SINGLE_NODE_SINGLE_WRITER,
  SINGLE_NODE_MULTI_WRITER), and a request mixing block and filesystem;
- a second publication of a volume other than under SINGLE_NODE_MULTI_WRITER, a stage or
  target already used by another volume or capability (AlreadyExists or FailedPrecondition);
- paths other than kubelet v1.35.0's templates under `--kubelet-root`, and static Pods'
  volumes (their kubelet-local UIDs do not name an API Pod);
- legacy volumes whose FirstEpoch is 0, and live mounts the plugin has no record of, such as
  every mount the previous release made (below);
- a volume created before the upgrade has unknown history: an ext4 it already holds mounts,
  but it is never formatted, and its first use after the upgrade (filesystem or raw block)
  seals it, so the other kind is refused for good. A blank pre-upgrade volume therefore cannot
  become a filesystem volume; create a new one.

A readonly raw-block publication and a reader-only raw-block stage are accepted: each readonly
publication gets a read-only device of its own (Readonly raw block, below).

The repository's StorageClass sets no `mountOptions`. Check your StorageClasses and PVs:

```bash
kubectl get storageclass,pv -o json | python3 -c 'import json, sys
for i in json.load(sys.stdin)["items"]:
    o = i.get("mountOptions") or i.get("spec", {}).get("mountOptions")
    if o: print(i["kind"], i["metadata"]["name"], o)'
```

## Readonly raw block

A raw-block publication whose effective readonly is set (the request's `readonly`, a PV's
`csi.readOnly`, a reader-only access mode or an `ro` flag) is bound to a read-only ublk device
of its own, which the data plane serves over the volume's live attachment: not to the volume's
device ([ADR 0022](../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md),
[plan](../issues/79/readonly-block/)). The kernel refuses every write call to it
(`set_disk_ro`; a root `BLKROSET 0` does not clear it), and the data plane refuses any write that
reaches it. The volume's own device and its other publications stay writable. Unpublishing tears
down only that publication's device; while something still holds it open, NodeUnpublish returns
FailedPrecondition with its state kept, and a retry finishes once it is closed.

- **The data plane must be this release's.** The node plugin asks it for the device over the
  control socket (`attach-readonly`); an older daemon does not know the request, and the
  publication fails closed (FailedPrecondition), as on a kernel without the ublk read-only
  attribute or disk sequence numbers. Step 4 of the procedure upgrades the data plane first.
- **Coherence.** A write is acknowledged once an `O_DIRECT` write, or a buffered write and then
  an `fsync`, has completed. An `O_DIRECT` read through a readonly publication returns every
  write acknowledged through another publication before the read started: both devices read the
  same live store. A buffered read may return data cached earlier in the readonly device's own
  page cache, as a reader on another node could. A reader that must see another publication's
  writes reads with `O_DIRECT`, or its writers `fsync`.
- **Before a downgrade, unpublish every readonly raw-block publication** (delete or evict the Pods
  that use them). A plugin without readonly raw block refuses its whole state while any record has
  a read-only device, so every Flaminio volume on that node stops until those publications are
  unpublished by a plugin that knows them. On each node this prints nothing once they are gone;
  it lists the owner records (the files named by 64 hex digits directly in the root-only state
  directory, not its `profiles`) that still have one. Root expands and searches them; any error
  output means the check did not run:

  ```bash
  sudo find /var/lib/kubelet/plugins/csi.flaminio.io/node-state -maxdepth 1 -type f -name '[0-9a-f]*' -exec grep -l '"readonly_device"' {} +
  ```

  The data plane's `/run/flaminio/ublk` records keep their shape: an older daemon reaps a
  leftover read-only device by its kernel identity, as it does any device.

## Upgrade procedure

1. **Quiesce volume creation.** Stop the controller so no CreateVolume is in flight:
   `kubectl -n flaminio-system scale deploy/flaminio-csi-controller --replicas=0`. The create
   profile is part of a volume's immutable identity: a CreateVolume started by the old
   controller and retried by the new one gets AlreadyExists for good, and with no PV nothing
   deletes that volume (79-U6a-R1-2). A PVC left Pending that way: delete the PVC, then its
   volume (`pvc-...`) from the metadata service with
   `flaminio-meta --server HOST:PORT --cert ... --key ... --ca ... delete VOLUME`.
2. **Drain every Flaminio volume from every node.** Delete or evict the Pods that use them (for
   example `kubectl drain NODE --ignore-daemonsets`), so the old plugin unpublishes and
   unstages them. The gate is that no VolumeAttachment of the driver remains; this prints
   nothing:

   ```bash
   kubectl get volumeattachments -o jsonpath='{range .items[?(@.spec.attacher=="csi.flaminio.io")]}{.metadata.name}{"\n"}{end}'
   ```

   Then, on each node, nothing of a Flaminio device (`/dev/ublkbN`) is mounted; this prints
   nothing:

   ```bash
   findmnt -rn -v -o SOURCE,FSROOT,TARGET | awk '$1 ~ /^\/dev\/ublkb[0-9]+(\[|$)/ || $2 ~ /^\/ublkb[0-9]+$/'
   ```

   A filesystem volume's stage and publications are mounts whose source is `/dev/ublkbN`. A
   raw-block publication is a bind mount of the device node itself onto the publication file
   (the old plugin binds `/dev/ublkbN`; the new one clones the device node it holds): its
   source is `/dev`'s filesystem (`devtmpfs` or `udev`) and its root `/ublkbN`. A raw-block
   stage is no mount at all. The new plugin has no record of the old one's mounts and refuses
   them (FailedPrecondition) until they are unmounted by hand (79-U6b-7).
3. **Remove the old driver** (`kubectl delete -f` with the old `deploy/csi/driver.yaml`; in the
   lab, `make csi-undeploy`).
4. **Upgrade the metadata service, then the data-plane nodes**, every instance (in the lab:
   `make deploy`, `make meta-up`, `make node-up`). A filesystem volume published while the
   metadata service is new but the CSI driver is old is sealed Raw for good (79-U6a-R1-1): never
   run the new metadata service with the old driver serving.
5. **Qualify each node:** upstream kubelet v1.35.0, its kubelet root and that root's parents
   root-owned and writable by root only (Requirements, above), and its inventory (above).
6. **RBAC:** `kubectl apply -f deploy/csi/rbac.yaml` (it creates `flaminio-system` and the
   node plugin's read-only ClusterRole).
7. **Admission policy**, after `rbac.yaml` and before the driver:
   1. Inventory the cluster's privileged and hostPath system workloads (CNI, kube-proxy,
      storage provisioners and their helper Pods, monitoring agents) and put each one's
      `namespace/serviceaccount` in the `exemptions` of `deploy/csi/admission.yaml`'s ConfigMap
      (comma-separated); set `kubeletRoot` to the plugin's `--kubelet-root`. Workloads not
      listed can no longer create Pods.
   2. Render the driver: `deploy/csi/driver.yaml` has two placeholders, `{{CSI_IMAGE}}` (the
      CSI image, which every node must already hold: `imagePullPolicy: Never`) and
      `{{META_ENDPOINTS}}` (the metadata service's `HOST:PORT` list, comma-separated), filled
      in as the lab's `render` does:

      ```bash
      image=REGISTRY/flaminio-csi:TAG meta=HOST:PORT,HOST:PORT
      sed -e "s|{{CSI_IMAGE}}|$image|g" -e "s|{{META_ENDPOINTS}}|$meta|g" deploy/csi/driver.yaml >driver.yaml
      grep -n '{{' driver.yaml   # prints nothing: every placeholder is filled
      ```

   3. Check the planned objects against the live cluster, read-only:

      ```bash
      kubectl get pods,daemonsets,deployments,statefulsets,replicasets,replicationcontrollers,jobs,cronjobs \
          -A -o json >workloads.json
      kubectl apply --dry-run=client -o json -f deploy/csi/admission.yaml >admission.json
      kubectl apply --dry-run=client -o json -f driver.yaml >driver.json   # the rendered driver.yaml
      scripts/csi-install-check.py admission.json driver.json workloads.json
      ```

      Each file may hold one object, a `List`, or several objects printed back to back, as
      `kubectl` prints them; the check reads any of these. Fix everything it reports. It rejects a competing writer exemption, a hostPath manager
      at, above or below the kubelet root, other users of the node identity, pre-existing
      tenant violations, a Bidirectional mount anywhere but in the node plugin (exempt agents
      and mirror Pods included), a node DaemonSet whose `--kubelet-root` differs from
      `kubeletRoot`, and one whose sidecars mount a hostPath at, above or below
      `--node-state-dir` or whose plugin mounts the state through a separate hostPath.
   4. `kubectl apply -f deploy/csi/admission.yaml`.

   **What cannot coexist with the policy:** an exemption never permits a hostPath at `/`,
   `/proc` or below it, `/sys`, `/run`, `/var/run`, `/var`, `/var/lib`, or at, above or below the
   kubelet root (79-U7a-R2-4), nor Bidirectional mount propagation, which only the Flaminio
   node plugin may use (79-U7b-F-2; mirror Pods neither). Workloads that need those, such as
   other CSI node plugins, node-exporter-style agents and mount agents that propagate mounts
   back to the host, cannot run on a cluster with this policy. Tenants can no longer run
   privileged containers, hostPID, `SYS_ADMIN`/`SYS_PTRACE`/`ALL`, hostPath volumes or
   Bidirectional mounts, in any container class.

   **Deleting or breaking the ConfigMap `flaminio-system/flaminio-csi-admission` denies all Pod
   creation in the cluster.** To remove the policy, delete the binding first:
   `kubectl delete validatingadmissionpolicybinding flaminio-csi-node-paths`, then the policy
   `flaminio-csi-node-paths`, then the ConfigMap.
8. **Apply the driver**, after every node has its inventory: `kubectl apply -f driver.yaml`,
   the one rendered in step 7.2, and wait for
   `kubectl -n flaminio-system rollout status ds/flaminio-csi-node`. If the DaemonSet's Pods
   are not created and its events (`kubectl -n flaminio-system describe ds flaminio-csi-node`)
   show a denial by `flaminio-csi-node-paths`, the DaemonSet controller has another identity:
   remove the policy as above and do not use it there. A node's Pod stuck in
   `ContainerCreating` whose events show the hostPath type check failing for
   `/etc/flaminio/kubelet-inventory.json` has no inventory: write it (above). A node plugin
   that starts and exits names its refusal in its log (paths, socket directory, profile,
   inventory, kubelet version, identity, propagation); `trusted ancestor "kubelet"` is the
   package's 0775 kubelet root (Requirements, above).
9. **Check the live installation:** rerun step 7.3's commands with the installed objects in
   place of the planned ones:

   ```bash
   kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings -o json >policy.json
   kubectl get configmap -n flaminio-system flaminio-csi-admission -o json >params.json
   scripts/csi-install-check.py policy.json params.json workloads.json   # workloads.json fetched again
   ```

10. **Resume:** uncordon the nodes and let the Pods come back.

**Failover controller (#82):** the policy treats `flaminio-failover` as a tenant, and an
exemption is never in `flaminio-system`. The `manual-lockout-v1` hostPath mounts commented out
in `driver.yaml` (`/etc/flaminio/failover`, `/var/lib/flaminio/failover-proofs`) are therefore
denied on a cluster with this policy (79-U7b-5): enabling that authority needs its
configuration and proofs from another volume source, which is not qualified here. The default
observe-only failover is unaffected.

## Operating notes

**Uncertain format (manual format repair).** A filesystem volume is formatted at most once,
on its first stage, and only with the metadata service's grant. If that format may have run
but its success was not recorded (a crash, a lost reply, a daemon restart during
initialization), the volume is left Started or Reserved and NodeStage keeps refusing it: no
node retries the format, and no command turns the volume back into a fresh one. Check it with
`flaminio-meta ... get VOLUME` (`initialization.state`). The only repair is quiesced and manual:
keep the volume, recover its data by other means if needed, then delete the PVC and create a new
one, which is a new incarnation with its own one-shot format. A block volume that already holds
data is never formatted, and an existing ext4 is mounted, never reformatted.

**Residual leaves.** The plugin removes only a directory or file it created and has watched
continuously since (79-U5b-5). After a plugin restart, a crash or a previous boot, such
leaves stay under `ROOT/plugins/kubernetes.io/csi/` or `ROOT/pods/*/volumes/kubernetes.io~csi/`
(the kubelet removes its own after a successful unpublish or unstage). They are harmless. Remove
one by hand only when nothing is mounted there (`findmnt`), no Pod on the node uses its volume
and no record names it (`sudo find /var/lib/kubelet/plugins/csi.flaminio.io/node-state -maxdepth 1 -type f -name '[0-9a-f]*' -exec grep -lF PATH {} +`: root lists the records, so it prints nothing only
when none names it; any error output means the check did not run),
and only with `rmdir` or `rm` of that one empty entry, never recursively.

**State directory.** Losing or editing `--node-state-dir` does not reset anything: live mounts
without records are refused until they are unmounted by hand after draining the node, and the
metadata service's initialization state still decides formatting.

**"…mount is in another mount namespace and its device lifetime is live; quiesced
reconciliation is required."** NodeUnpublish or NodeUnstage keeps returning this
FailedPrecondition for a record of this boot whose mount was made in another mount namespace,
for example by a plugin container whose mounts did not propagate (79-U6b-10, R2-1, R3-1). The
way out, in this order (79-U6b-R5-1):

1. Find the record: `sudo find /var/lib/kubelet/plugins/csi.flaminio.io/node-state -maxdepth 1 -type f -name '[0-9a-f]*' -exec grep -l '"volume":"VOLUME"' {} +` (root lists
   the records; any error output means the search did not run).
   Note its `path`, `mount_namespace.inode`, `operation`, `purpose`, `boot_id`,
   `daemon_instance`, `attach_generation`, `first_epoch`, `device_rdev` and `device_diskseq`.
2. In that mount namespace (`lsns -t mnt` lists namespaces by inode; enter one with
   `sudo nsenter -t PID -m`), unmount every mount of the volume, publications first, then the
   stage, with plain `umount` (never `-l` or `-f`), and confirm that nothing else uses the
   device (`findmnt -S /dev/ublkbN` prints nothing in any namespace).
3. Only then end the device lifetime by detaching the record's exact operation. No operator
   command sends these lines: write them to the data plane's root-only control socket, as the
   lab's `node.sh` does. This sender takes each field as its own argument and refuses, before
   connecting, any command or field outside its form: the volume id, the operation (a UUIDv4,
   lowercase), the boot id (a UUID, lowercase), decimals and `MAJ:MIN`:

   ```bash
   ctl() { sudo python3 -I -c 'import re, socket, sys
   F = {"VOLUME": "[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}", "N": "[0-9]{1,20}", "MAJ:MIN": "[0-9]{1,10}:[0-9]{1,10}",
        "OPERATION": "[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}",
        "BOOT_ID": "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"}
   C = {"attachment-status": ["VOLUME", "OPERATION"], "initialization-status": ["VOLUME", "OPERATION"],
        "detach-device": ["VOLUME", "BOOT_ID", "N", "N", "N", "MAJ:MIN", "N"]}
   w = sys.argv[1:]; form = C.get(w[0] if w else "")
   if form is None or len(w) != 1 + len(form) or not all(re.fullmatch(F[k], a) for k, a in zip(form, w[1:])):
       sys.exit("ctl: refused: %r" % w)
   s = socket.socket(socket.AF_UNIX); s.settimeout(60); s.connect("/run/flaminio/node.sock")
   s.sendall((" ".join(w) + "\n").encode()); print(s.makefile().readline().strip())' "$@"; }
   ctl attachment-status VOLUME OPERATION      # initialization-status for purpose "initialization"
   ```

   The reply is `ok bound OPERATION EPOCH VOLUME STATE BOOT_ID INSTANCE GENERATION FIRST_EPOCH
   /dev/ublkbN MAJ:MIN DISKSEQ` for a live entry of that operation. Only when it is and its
   fields equal the record's, detach that exact lifetime:

   ```bash
   ctl detach-device VOLUME BOOT_ID INSTANCE GENERATION FIRST_EPOCH MAJ:MIN DISKSEQ
   ```

   It answers `ok detached`, `ok absent`, or `error: VOLUME: identity: stale attachment` when
   the volume's entry is another lifetime, which it leaves untouched. Never use the name-only
   `detach VOLUME`. `ok none` from the status query means the lifetime already ended; an
   `error: … stale attachment operation or purpose` means the entry is another operation's:
   detach nothing. `ok starting …`: wait and query again.
4. Query the status again until it is `ok none`, then retry: the next NodeUnpublish or
   NodeUnstage retires the record.

Unmounting alone is not enough: while the lifetime is live the record stays and the call keeps
refusing. Detaching before the unmount pulls the device from under a live mount, and nothing
checks a manual detach.

The related "…record is from another mount namespace and its device lifetime ended" means a
mount is at the path here while its recorded device lifetime is gone: with the node drained,
unmount that path by hand (plain `umount`), then retry.

**Initialization records** (`purpose` `initialization`) stay until the metadata service shows
that incarnation ReadyFs by the same operation or the volume is gone (79-U6b-5): they are the
only local intent for a quiesced manual recovery.

## What was not verified

The shipped-image loop test (`make csi-mount-test`), the admission test on a real API server
(`make csi-admission-test`) and a deployment on the lab's upstream kubelet v1.35.0 nodes
(`make k8s-up`, `make csi-deploy`; [lab guide](../lab.md)) passed on 2026-12-11. Readonly raw
block passed `make csi-mount-test` on 2026-12-14 (Linux 6.8, real read-only ublk devices of a
local data plane); its lab step and a node reboot wait for the same qualified nodes. The volume
test (`make csi-test`) needs nodes qualified for the physical clock profile (#83), which the lab
VMs are not. See [follow-ups](../followups.md) §16–§18 and the
[#79 report](../issues/79/report.md).
