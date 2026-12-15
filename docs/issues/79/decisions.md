# Issue #79: review choices — draft

## Approvals

- **Spec:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Design:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Spec:** approved by Ioannis Sfakianakis, 2026-11-20, of the published clear snapshot (`docs/issues/publication-2026-11-20.json`, content_sha256=`d6dfc00934502cfe198187a7b8d2d3df75e6420701988ef6988b5c6af03361f3`).
- **Design:** approved by Ioannis Sfakianakis, 2026-11-20, of the same published clear snapshot.

Approved with the recommended answer to each open question (see Settled at approval). The 2026-11-20 approval covers the published clear post-review text (including every plan-review fix recorded after the earlier 2026-11-13 approval, where present). Nothing is implemented yet.
- **Raw-block readonly spec and design** ([readonly-block](readonly-block/)): approved by Ioannis
  Sfakianakis, 2026-12-14, as written, with ADR 0022, and with the recommended answer to each open
  question (Raw-block readonly, below). The ublk revision of 2026-12-12 had no plan review loop of
  its own before the approval. Nothing of it is implemented yet.

## Settled at approval

- **Ownership direction** ([ADR proposal](adr-proposal.md), Decision proposed and Options): the
  Proposed choice, persistent intent plus live kernel evidence, with its stated consequences
  (state loss can block operations until quiesced reconciliation; unprovable leaves may remain).
  The [ADR proposal](adr-proposal.md) is accepted with the plan.
- **Initialization authority** ([initialization contract](initialization-contract.md), the whole
  Proposed contract; [design](design.md), Ownership and crash boundaries): accepted as written,
  including the R2 scope amendment that adds permanent metadata use state, its RPCs and per-method
  authorization to #79, and its rule that an uncertain Start or an initialization daemon restart
  needs quiesced manual recovery, never another format.
- **Kubelet cleanup profile** ([kubelet cleanup contract](kubelet-cleanup-contract.md), the whole
  Proposed R2 contract; [design](design.md), Access and cleanup): accepted as written. The initial
  supported profile is upstream Kubernetes v1.35.0 with its path templates and deployment
  enforcement; other kubelet versions need a new pinned-source qualification.
- **Raw-block readonly mechanism** ([spec](spec.md), Open questions; [design](design.md), Access
  and cleanup; [ADR proposal](adr-proposal.md), Decision proposed): no recommendation in the plan.
  Settled 2026-11-13 (user's instruction): neither is chosen in this plan; a later plan chooses
  before S5's raw-block readonly is implemented, and it stays a release gate for #79 (see below). Until a tested mechanism is approved, the
  design's interim rule holds: readonly block publish returns `FailedPrecondition` before
  exposure, never a global `BLKROSET` on the shared device.
- **Not settled here:** the plan depends on #15's shared device-lifetime amendment (`8af7aeb`) and
  #83's fresh-process contract (`5a2fcd8`); each is accepted, or not, with its own issue's plan.

## Settled at the user's instruction of 2026-11-13

- **Raw-block readonly mechanism:** neither a per-publication device mechanism nor an explicit
  restriction is chosen in this plan; a later plan of #79, with its own proof (and an ADR if the
  mechanism needs one), chooses before S5's raw-block readonly enforcement is implemented, and
  the choice stays a release gate for #79. Until then the design's interim rule holds (readonly
  block publish returns `FailedPrecondition` before exposure, never a global `BLKROSET` on the
  shared ublk device), and the intent's and S5's promise stand. Recommended by Claude, no
  recommendation in the plan: deferred because the one choice available without a proven
  mechanism, an explicit restriction, would narrow S5's readonly for both block and filesystem
  and the issue's consistent block and filesystem handling.

## Choices resolved in R1

- **R1-S1/S6:** retain incarnation access/format history beyond path retirement; reject raw/fs
  profile conflicts and all other stages/effects before probe/format. Persist format-start and
  fail closed on uncertain completion rather than introducing automatic format repair.
- **R1-S2/S3:** depend on #15's concrete shared lifetime profile at 8af7aeb. Authoritative
  device-info/open/device-info compares all expected identity; detach is conditional at daemon
  execution. Legacy lifecycle effects fail closed, without changing old callers' wire formats.
- **R1-S4/S5:** normal unmount closes mounted-root FDs and uses a trusted pinned parent/path
  under exclusive cooperative namespace mutation. Preserve ambiguous leaves after interruption;
  persistent inode/type evidence cannot authorize an unlink without the original live witness.
- **R1-S7/S8/C3:** daemon-side ID grammar, effective readonly for both modes and the full built-
  image ext4-loop lifecycle are required, with adversarial cases mapped in design tests.

These are review fixes to draft contracts, not evidence of implementation or human acceptance.
Raw-block readonly mechanism/support: Settled 2026-11-13 (user's instruction): neither is chosen
in this plan; a later plan chooses, and it stays a release gate (see below).

## Choices resolved in R2

- **Review79-R2-C1:** replace R1's unspecified trusted history inventory/local profile authority
  with permanent metadata use state atomically created for new volumes. FreshFs and one-shot
  Start CAS are the only format authority; raw/unknown/legacy/import/restore never grant it.
  This explicitly amends intent's metadata exclusion and requires per-method auth, an executable
  model with caught mutants, and coordinated #76 fullidentity/#80 budget integration. No new
  steady-state metadata RPC/lock is introduced; shared #15 lifetime remains unchanged.
- **Review79-R2-C2:** replace vague cooperative ownership with upstream kubelet v1.35.0's verified
  executor/path/teardown contract, concrete admitted-writer restrictions and startup profile checks.
  Preserve normal successful parent-relative unmount; arbitrary trusted root mutation cannot be
  atomically fenced by Linux6.6 umount2 and is explicitly outside that deployment contract.
- **Review79-R2-S3:** fsync unbound operation intent before metadata/daemon attachment, persist
  returned epoch, then bind authoritative lifetime before probe/effects. New daemon operation
  wrappers make lost replies recoverable without adopting/detaching a different entry. An unknown
  Start outcome intentionally blocks automatic formatting and requires quiesced maintenance.

These supersede only the stated R1 assumptions. All architecture remains Proposed/unaccepted;
implementation/conformance remain unresolved, not approvals or test results. Raw-block readonly:
Settled 2026-11-13 (user's instruction): neither is chosen in this plan (see below).

## Choices resolved in R3

- **Review79-R3-C1:** require a named public-init admission bypass mutant and an independent
  event/history oracle; forbidden ordinary credential issuance fails even when another layer still
  blocks the resulting public attachment. Do not test a gate by reusing its own predicate.
- **Review79-R3-C2:** remove unused local authority_revision; no RPC returns it. Keep authoritative
  epoch/operation/nonce locally and keep conditional header-revision transactions at the service.
- **Review79-R3-S3:** compose required Proposed #83 fresh-process contract at5a2fcd8 exactly.
  First Reserve stores nonce and mints purpose2 FLCH only after the new epoch CAS; same Reserved
  op/node/epoch/nonce can recover credentials, changed daemon nonce cannot. Same-daemon plugin
  restart remains supported; init daemon restart requires quiesced manual recovery. Normal
  ReadyFs/Raw recovery obtains fresh Attach epoch/purpose1 FLCH. No FLCT/FLCI wire change.

These remain draft review corrections, not acceptance or proof that planned tests have run.

## Implementation integration (U1)

- Base is merged main `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935`, after PR #110. The #15,
  #76, #80 and #83 dependencies are implemented; their historical unimplemented references in
  approved planning text do not justify recreating or weakening the landed contracts.
- All approved additive protobuf tags are free in this base. Preserve the exact fields,
  shared request/response messages and Unknown-zero semantics. Scoped `buf:lint:ignore`
  comments cover only the frozen RPC shared-name/uniqueness and enum-zero naming conflicts;
  global lint rules remain enabled.
- Rust's metadata protobufs in `flaminio-metaclient/src/pb.rs` are hand-written prost types.
  U1 aligns them explicitly with the additive schema and supplies Unknown/None defaults to
  existing constructors; merely ignoring unknown fields during decode is not wire parity.
- Snapshot revision is server-internal CAS context, not a local authority revision or RPC
  field. Prepare returns no credential permission in any state; its response has no credentials
  and it has no daemon nonce. Actual ordinary handoffs still require the later fresh Attach.
- **Reserve replay:** if Reserve observing epoch 11 commits Reserved at epoch 12 and loses its
  reply, repeating stale expected epoch 11 refuses without mutation or credentials. Exact-op
  Get with expected epoch 0 recovers the stored epoch without credentials; the same operation,
  node and process nonce may then recover credentials using observed epoch 12 while that is
  still the current header epoch. No second reservation or epoch advance occurs. CSI request
  recovery performs this readback rather than treating stale RPC success as authority.
- **Completed Finish replay:** the original ReadyFs operation history retains its initialization
  epoch, node and nonce. A replay must observe the current header epoch and still match the
  current target and retained operation/node/nonce. After a normal same-node move from epoch
  12 to 13, stale expected 12 refuses; refreshed expected 13 may acknowledge the completed
  operation without mutation, credentials or another Start permission, retaining history epoch
  12. A target change to another node refuses the old node's Finish even at observed epoch 13.
  This composes repeated-Finish acknowledgement with the appendix's current-target/observed-
  epoch checks; lost Finish can also be reconciled by reading ReadyFs directly.
- Shared model test vectors use a neutral numeric DTO and explicit nonce bytes, independent
  of Go/Rust model serde representation. It is a test fixture format, not a storage/wire schema.

U1 does not enable header/service initialization authority. Persistence, transaction/auth and
all ordinary credential-issuance gates are implemented together in U3. The user's separate
raw-block readonly decision remains deferred with the approved interim refusal.

## Metadata integration choices (U3; implementation pending)

- **79-U3-I1:** preserve immutable desired CreateProfile independently from effective use.
  Nonnew desired Raw/Ext4 with effective Unknown is valid and may seal once to Raw or
  recognized ReadyFs without formatting. The U1 validator/constructor correction and
  regressions belong to U3a; no origin is inferred solely from desired identity. FreshFs,
  Reserved/Started and retained successful initialization history still require explicit
  Ext4 create identity. This corrects implementation of the accepted nonfresh-origin rule.
- **79-U3-I2:** Prepare preserves the epoch and target for every admitted same-target retry,
  including normal Raw/ReadyFs states. Unknown may require a sealing CAS, but that same-target
  admission still does not advance the epoch or return credentials. Different-target normal
  placement retains the checked epoch advance. This composes existing UnlessTarget placement
  idempotence: a controller's earlier FreshFs observation can race completed initialization
  and normal attachment before Prepare executes, so the RPC itself must avoid deposing that
  live target. Ordinary Attach and actual fresh-process handoff semantics are unchanged.
- Existing #76 CreateSpec has no schema marker. An absent additive `use_profile` decodes
  as immutable Unknown for old headers/creation roots. New encoding always writes the field,
  including zero. Present null, malformed or unknown-enum profiles refuse. Existing #80
  incomplete identity-pair rejection remains; old Unknown cannot match an explicit new
  Raw/Ext4 retry or use the legacy scalar exception for that request. No new schema marker
  or absence-to-FreshFs inference is introduced.
- History-free persisted authority encodes `target_nonce` as the empty JSON string `""`,
  rather than JSON null. This composes with the strict drain inventory decoder; do not
  weaken its null, duplicate or case checks. Missing legacy authority remains Unknown;
  malformed present authority is rejected rather than normalized.
- The approved B=3072 profile composes ADR 0018's fixed 4 MiB envelope. Its effective chunk
  caps for replication factors 1–5 are 5136/3880/3118/2606/2238. Keep the accepted baseline
  ADR unchanged; update current architecture limits and #79's implementation/ADR evidence.
- U3a contains offline models/shared bounds. U3b enables Header/Create authority, all five
  RPC/auth paths and every ordinary credential-issuance gate together. Needed clients are
  wired for actual consumers; no unused Rust mutation API is added merely for symmetry.

- U3b's consumed `PlanOrdinaryAdmission` helper plans ordinary same-target admission without
  advancing the epoch or granting credentials. It validates the complete snapshot/current
  target and reuses the ordinary mode guard, so FreshFs/Reserved/Started still refuse before
  the existing UnlessTarget shortcut. Unknown may seal in a CAS; known normal retries and
  epoch MAX remain valid. Keep this policy in the pure Go/Rust models rather than duplicating
  a service enum guard or using Prepare, which also admits private initialization placement.
  Actual credential issuance continues through ordinary new-epoch Attach. This adds no wire
  field or unused Rust mutation RPC.
- StartInitialization dispatches once to the current preferred endpoint with the existing
  attempt timeout. After dispatch, transport failure, deadline or cancellation returns its
  first outcome without endpoint replay. The durable started marker prevents subsequent
  lifecycle retries after uncertainty; other safe/idempotent wrappers retain their retry
  policy. This preserves the accepted one-shot permission and manual-recovery boundary.

## Daemon integration choices (U4; implementation pending)

- Reuse the merged #15 revision-5 lifetime/conditional-detach ABI and #83 process handoff;
  historical plan commit references do not replace the landed contracts.
- Both new operation attach commands retain the existing success payload `ok /dev/ublkbN`.
  The path is not identity authority. After success or a lost reply, the caller queries the
  exact operation status, checks the verified token epoch/current nonce and complete #15
  tuple, then uses those exact-status reads around open before binding or device effects.
- A stopping entry uses the frozen `ok bound OP EPOCH` prefix and complete existing #15
  fields, including `running|stopping`; no new status variant is introduced. Consumers refuse
  or wait before effects on a stopping entry. Private initialization recovery/identity uses
  exact initialization-status, without name-only public attachment adoption.
- Ordinary start requires positive consistent SealedRaw or ReadyFs authority. Missing/None,
  Unknown, unsupported or inconsistent metadata refuses. Canonical desired and effective
  profiles can differ after nonfresh sealing. ReadyFs initialization node/epoch are history
  and may differ from the current target/epoch on a legitimate cross-node remount.
- The public protobuf state intentionally omits persisted schema/nonce/revision. Validate its
  public shape; use the signed FLCI/FLCH and current process proof for private initialization
  binding, without fabricating missing persisted fields. Status reports the entry's immutable
  verified start-token epoch, not a later observed metadata epoch.

- **79-U4-R1-1:** a live exact Reserved operation can receive a new valid FLCT/FLCH pair
  whose signed issue/expiry fields differ. Incoming signatures, exact incoming FLCH-to-FLCT
  digest, current process nonce and matching FLCI remain mandatory. Live retry identity is
  immutable volume/node/FirstEpoch/start epoch/operation/purpose, not original credential
  bytes. Return only the retained live generation/device after a fresh engine permit;
  never replace its proof/authority, start another session or relax consumed-absent,
  Starting/stopping/deposed/quarantined refusals. Add explicit reissued-credential replay
  regressions. This implements the already accepted Reserved replay contract.

## CSI foundation integration choices (U5; implementation pending)

- U5a supplies pinned paths, strict read-only mount/device-use snapshots, held-FD foundations
  and one consumed Go #15 revision-5 conditional-detach client. U4 added Rust daemon commands;
  actual Go operation clients/parsers belong to U6. Do not duplicate clients or invent ABI.
- Private bootstrap acquisition validates/pins trusted roots and state placement, then owns
  only private 0700 state-directory setup and a 0600 lifetime flock. It grants no volume-path,
  mount/tool/device/metadata/daemon authority. U7's complete live profile validation issues
  the opaque qualified session while retaining these same resources. No public bool/proof
  bypass; failure releases resources before any listener/socket unlink.
- New lifecycle mutators require that qualified session. U5 remains additive; the complete
  Node migration is U6 and production startup/deployment activation is U7. Exact UID/PV
  source binding comes from the pinned v1.35.0 profile, not a broad guessed path grammar.
- Complete read-only mount/device-use snapshots include topology, namespace, stat/root/flags
  and block-node rdev/diskseq; devtmpfs mountinfo numbers alone cannot identify block binds.
  Allow valid kernel escaped characters and omitted parents outside a namespace/chroot view,
  but reject control characters in CSI requests and incomplete/ambiguous relevant evidence.
  No arbitrary inaccessible-namespace inspection claim or source-string authorization.
- **79-U5a-I1:** mountinfo Root is bounded decoded opaque kernel evidence, not universally
  a canonical pathname. Linux's [mountinfo emitter](https://github.com/torvalds/linux/blob/v6.6/fs/proc_namespace.c#L145-L150)
  delegates it to filesystem `show_path`; [nsfs](https://github.com/torvalds/linux/blob/v6.6/fs/nsfs.c#L238-L244)
  emits namespace labels. Preserve those values without guessing a pseudo-path grammar.
  Mountpoint Path and CSI requests remain strict canonical absolute paths; only pinned
  descriptors/stat/topology and complete device lifetimes authorize effects, never Root text.
- **79-U5a-R1-1:** mountinfo decoding accepts every valid kernel row: any `\ooo` octal escape
  (1-0377; the kernel escapes ` \t\n\\`, and `,` `=` in `seq_show_option` values), decoded
  after splitting options so `\054` never splits one; an empty field only at the source
  position (`mount -t tmpfs "" X`); `ParentID == ID` as a namespace root that ends a parent
  chain. Raw spaces/control bytes, decoded NUL and other empty fields stay refused.
- **79-U5a-R1-2:** the second mountinfo read compares only relevant evidence, never the whole
  table. Pin/Inspect: the namespace and the entries at the path, at its ancestors and below it.
  Snapshot: the entries that may be uses (R1-3). Any change there fails; no retry is added —
  churn of node-capable mounts fails the snapshot and the CSI call is retried by kubelet.
- **79-U5a-R1-3:** a device-use snapshot classifies each entry from mountinfo first. An entry
  may be a use iff its Device equals the expected rdev, or it may bind a block node: its fstype
  is not in the exact list `autofs binfmt_misc bpf cgroup cgroup2 configfs debugfs devpts
  efivarfs fusectl mqueue nsfs proc pstore securityfs selinuxfs sysfs tracefs` (kernel-created
  inodes only, no mknod) and its VFS options lack `nodev` (the kernel refuses opening a device
  node through such a mount, `may_open_dev`). Every other type (FUSE, network, unknown) may.
  Entries that cannot be uses are never opened, so hidden ones (binfmt_misc over autofs) are
  harmless; an entry that may be a use must be visible at its path (its own STATX_MNT_ID) or
  the snapshot fails. The same-path stack refusal is replaced by that visibility rule.
- **79-U5a-R1-4:** possible uses are first classified from cached attributes only (`statx`
  `AT_STATX_DONT_SYNC` on an `O_PATH` root: type, rdev, inode, mount ID); full `fstat`/
  `fstatfs` and the mountinfo flag comparison run only for a candidate filesystem use and a
  bound block node of the expected rdev (and Inspect's target). `b.mu` is held only for the
  two table reads, not across root inspection. Residual bound: a mountpoint's path walk can
  still wait on a parent network filesystem's dentry revalidation; it then blocks only that
  call. Unprivileged FUSE mounts are `nodev` and never opened. A snapshot is point in time and
  does not exclude this process's own concurrent pin/Inspect: U6/U7 callers hold a per-volume
  exclusion across a snapshot and the action it authorizes (79-U5a-R2-5).
- **79-U5a-R1-5:** a mount is identified by STATX_MNT_ID plus inode type, rdev and inode
  (block binds also by diskseq), never by `st_dev` against mountinfo Device (btrfs reports a
  per-subvolume anonymous `st_dev`). Filesystem uses are classified by mountinfo Device. The
  separate `st_dev` check was cut: a matching mount ID already fixes the superblock.
- **79-U5a-R1-6:** a pin that fails after its exclusive creation removes the leaf it created
  through the pinned parent, only if a no-follow `statx` of the name still shows the witness's
  mount ID, device, inode and type (a mount on it or a substituted name is preserved; the
  kernel also refuses unlinking a mountpoint). No witness is handed back with an error. The
  file leaf's witness is the exclusive-create descriptor itself (`O_RDONLY`), not a reopen.
  Residual (79-U5a-R2-4): the kernel has no remove-if-same-inode, so a same-type substitution
  between that `statx` and `unlinkat` can be removed; it needs write access to the pinned
  trusted parent, which is root-owned and not group/world-writable, so only root can race it.
- **79-U5a-R1-7:** `beneath(p, "/")` holds for every absolute path. Private state is refused at
  `/`, at or above the kubelet root, and at, above or below `pods` or
  `plugins/kubernetes.io/csi`.
- **79-U5a-R1-8 / N1:** the snapshot's diskseq and bound-identity comparisons live in the
  portable classifier behind a `mountRoots` seam (tested in `make test`); the real Linux roots
  are covered by a root/loop-gated test. A complete device lifetime also requires a nonzero rdev.
- **79-U5a-R2-1:** when a snapshot attributes no filesystem use to the device (block binds
  only, or none), it reopens the held pin's own descriptor through `/proc/self/fd` (never a
  path) `O_RDONLY|O_EXCL`, re-verifies its rdev and diskseq, and closes it at once. Every mounted
  block filesystem claims its device exclusively and two cannot claim one device, so `EBUSY`
  (a filesystem with an anonymous mountinfo Device such as btrfs or bcachefs, dm/md, another
  `O_EXCL` opener) fails the snapshot closed with a distinct error. With a filesystem use
  attributed the probe is skipped, since that filesystem holds the claim. An unrelated btrfs
  mount stays harmless (R1-5 is kept). The brief claim can make a concurrent exclusive open of
  the device elsewhere (mount, mkfs) fail transiently; callers serialize per volume (R2-5).
  `O_NONBLOCK` is not used: it only skips removable-media checks, which ublk lacks.
  `errUnattributedHolder` means "in use by something not attributed", not a transient fault: a
  running workload that opens its published raw volume `O_EXCL` makes every block-bind-only
  snapshot return it for as long as it holds the device. U6/U7 treat it as in use (a refusal,
  `FailedPrecondition`-style), never as a reason to retry silently in a loop or to proceed, and
  rely on an all-clear snapshot only where no workload should hold the device (before
  attach/format, at unstage after unpublish) (79-U5a-R3-2).
- **79-U5a-R2-3:** no syscall creates and opens a directory at once. If opening the witness
  of a just-created leaf directory fails, the pin removes it best effort (`AT_REMOVEDIR`; the
  kernel refuses a non-empty directory or a mountpoint), so a retry does not see it as foreign.
  This removal shares the R2-4 same-type residual: an empty directory swapped in at the name
  by a root writer of the trusted parent could be removed (79-U5a-R3-3).
- The per-incarnation profile cache has exactly schema, volume, first_epoch, profile,
  operation, authority_epoch, target_nonce, purpose and initialization_progress. It records
  Raw/Ext4 mode, not permanent per-stage access/readonly/flags; full requests stay path owners.
  Progress is none -> started -> tool_succeeded, with no skip/back/reset or changed positive
  binding. None has empty op/nonce/purpose and epoch0. Positive progress requires Ext4 and
  the exact init binding/purpose. Fsync started before Start and durable tool success before
  Finish. Retain the init binding across normal attachments/path retirement; no marker grants
  format authority. Ordinary ReadyFs caches can remain none without fabricating tool success.
- Keep the frozen flat path fields/five phases. Unbound intent retains known incarnation
  FirstEpoch and namespace even without a device tuple. Normal publications inherit their
  owned stage's daemon operation identity; their canonical path ownership is separate.
- After rename then directory-fsync failure, the complete recoverable record can be old or
  new. Return failure and stop dependent effects; do not promise the old bytes survived or
  ignore the error. A later retry requires valid evidence and durability reconciliation.
- Format success includes durability on the retained verified descriptor, beyond an arbitrary
  zero process exit. Native cleanup closes all mounted-root references before ordinary
  parent-relative UMOUNT_NOFOLLOW; only the continuous original underlying-leaf witness may
  authorize unlink. Interrupted/reopened identical-inode evidence remains insufficient.
- The durable capability keeps the design's exact keys `access_type`, `access_mode`,
  `fs_type`, `flags`: block/mount, numeric CSI mode 1/2/6/7, empty/ext4 filesystem, and
  sorted unique normalized flags. U6 normalizes requests; the store validates this value.
  A stage owner's `stage` equals its canonical path; a publication links its owned stage.
- Owner `mount_namespace` is the exact nonnull object `{device, inode}`, both unsigned
  integers from the pinned namespace's raw stat device/inode. `boot_id` is the canonical
  host boot UUID, retained with FirstEpoch and namespace even in unbound intent. Exactly
  `daemon_instance`, `attach_generation`, `device_path`, `device_rdev`, `device_diskseq`
  are all null together in reserved_unbound, otherwise all present. Leaf/device numbers
  use canonical major:minor strings; inode fields are unsigned integers. Well-formed
  old-boot/namespace records remain reconciliation evidence, never current live authority.
  Profile modes are numeric Raw=1/Ext4=2; nonce uses canonical base64 JSON bytes, empty `""`.
- Initial unbound intent already has its operation UUID and intended normal/initialization
  purpose. Before a grant, epoch0 permits either an empty nonce or the valid challenge nonce
  persisted before Reserve/Attach; after issuance, epoch exceeds FirstEpoch and nonce is
  nonempty/valid. A challenge is not a grant. Unobserved leaf evidence uses `0:0`/inode0;
  absent mount evidence uses ID0, empty root/filesystem/options and source inode0. Preserve
  actual observed evidence rather than clearing it merely because a phase changes.
- Bound records are limited to 64 KiB per owner, 4 KiB per profile and 16,384 total keyed
  records. Keys are lowercase SHA256 without an extension. Reserve exact temporary names
  `.tmp-<64 lowercase hex key>-<32 lowercase random hex>`. Under the same lifetime flock,
  validate the complete bounded inventory before cleanup; unknown entries or bad type,
  owner, mode or link count fail closed. Only recognized uncommitted regular root-owned
  0600/single-link temporaries can be unlinked parent-relative, followed by directory fsync.
  Never read/adopt their bytes or remove keyed records. Reopen after durability uncertainty
  validates the complete recoverable inventory and fsyncs both directories before effects;
  live operation/authority reconciliation remains mandatory in U6.

## Durable store choices (U5b)

Where the design and the bullets above are silent, U5b takes the narrowest fail-closed option:

- **79-U5b-1 (layout):** owner records live directly in `node-state-dir` beside `lock`;
  profiles in its `profiles/` subdirectory (root 0700, created under the flock). Those are the
  "both directories". The state directory may hold only `lock`, `profiles`, owner keys and
  exact temporaries; `profiles/` only profile keys and temporaries. At most 16 temporaries
  across both; the 16,384-record bound counts owners plus profiles.
- **79-U5b-2 (encoding):** a record must be byte-identical to the store's own canonical JSON
  (field order as listed, no whitespace, Go string escaping). Unknown, duplicate, case-variant,
  missing, null (except the reserved_unbound tuple), wrong-type or trailing data is corrupt.
  Strings are UTF-8 without NUL, evidence strings at most 4096 bytes; evidence that cannot be
  stored so fails the operation. Purposes are `"normal"`/`"initialization"` (profile `none`
  uses `""`); initialization is only a filesystem stage's, a publication's is normal.
- **79-U5b-3 (record rules):** `created` requires observed leaf evidence; `0:0` iff inode 0;
  mount ID 0 iff empty root/filesystem/options/source; namespace device and inode nonzero;
  every phase but reserved_unbound has a granted epoch. Capability: modes 1/2/6/7, mode 2 and
  `ro` imply readonly, `rw` forbids it, no ro+rw or two atime flags. A replacement keeps the
  owner identity (path, kind, volume, stage, capability, readonly, FirstEpoch, boot) and
  observed leaf evidence; removing is terminal; a bound operation keeps its tuple, epoch,
  nonce and purpose; a different operation starts reserved_unbound; normal never becomes
  initialization; an unbound operation's epoch never decreases; mount namespace may change
  only to the current namespace of the same, current boot. New owners record the current
  boot and namespace; a publication links an existing stage owner of its volume/FirstEpoch.
- **79-U5b-4 (retire and durability):** only a reserved_unbound or removing owner can be
  retired, never with a held leaf witness or a linked publication; profiles have no removal.
  Open and `recover()` validate every name, entry and record (contents and links) before
  unlinking temporaries, then fsync both directories. Any failed mutation poisons the store:
  reads and writes are refused until `recover()` succeeds; a temporary seen while open fails
  listing. The store opens only from a qualified session, once per lifetime lock, and refuses
  once its bootstrap (and so the lifetime flock) is closed.
- **79-U5b-5 (leaf witness):** the original exclusive-creation witness is taken into volatile
  bookkeeping only after the durable owner records `created` and leaf device/inode/type that
  match it. Unlink needs that durable removing owner, the held witness and a fresh pin that
  created nothing; the parent is fsynced after it. A released or lost witness is never rebuilt:
  the leaf is then preserved as residue.

### U5b code review, round 1

- **79-U5b-R1-1 (mount evidence namespace):** mount IDs are comparable only within their
  recorded namespace, so a replacement that changes any mount evidence (ID, root, filesystem,
  VFS or super options, source inode) to a non-empty value must record the current namespace
  of the current boot, like a namespace change. Clearing it to the empty form after a verified
  unmount stays allowed from any namespace or boot.
- **79-U5b-R1-2 (forward phases):** a new owner is created reserved_unbound. Within one
  operation the phase only moves forward, reserved_unbound < bound < preparing < ready, or to
  removing from any phase. The design has no backward move: a ready retry never remounts, and
  the initialization-to-normal handoff takes a new operation, which starts reserved_unbound.
- **79-U5b-R1-3 (observed leaf):** once leaf evidence is recorded, whether the plugin created
  the leaf is immutable with it: an observed leaf is never relabelled created.
- **79-U5b-R1-4 (live publication links):** a publication inherits its owned stage's normal
  daemon operation. When one is created, and when it leaves reserved_unbound for a live phase,
  its stage must be normal, bound/preparing/ready (not reserved_unbound, not removing), of the
  same access type and operation, and a bound publication's device tuple equals the stage's.
  Recovery and listing keep only the structural link (stage kind, volume, FirstEpoch): the
  stage moves on legitimately while a publication exists (to removing during teardown, to a
  new operation after a restart), so applying the live rule to history would make a store of
  legitimate records unopenable, which no reconciliation could then clear.
- **79-U5b-R1-5 (record bound is permanent):** profiles are never removed (79-U5b-1, -4) and
  count toward the 16,384-record bound, so after about 16k volume incarnations on one node
  createOwner and putProfile refuse permanently. That fails closed (no state is dropped or
  overwritten); a reclamation rule is open in docs/followups.md, item 15, to be decided later.
- **79-U5b-R1-N (nits):** recovery validates the top directory (bounds, every owner, links)
  before creating `profiles/`; a removing owner cannot take a created-leaf witness; the
  production store states uid 0; removeWitnessedLeaf documents that the fresh pin's root is
  consumed once its checks pass. An entropy failure before any file exists still poisons:
  79-U5b-4 makes every failed mutation poison, and that rule is kept.

## Native mount, tool and unmount primitives (U5c)

Where the design and the bullets above are silent, U5c takes the narrowest fail-closed option.
The primitives (`control/csi/mount_native.go`, `mount_linux.go`, stub `mount_other.go`) need a
qualified session, a verified device pin and pinned paths; U6 wires them into the lifecycle.

- **79-U5c-1 (probe contract):** `blkid -p -o export` reads the inherited held descriptor.
  Exit 0 with no diagnostics: `TYPE=ext4` without `PTTYPE` is ext4. Any other type, a partition
  table or an untyped signature is foreign. Exit 8 is ambiguous. libblkid also exits 2 when it
  cannot open or read the device, so exit 2 with no output only makes a blank candidate. It is
  blank only if the first and last MiB of the held descriptor read back in full as zeros.
  Nonzero bytes there are unrecognized content. Any other exit, a signal, cancellation,
  oversized output, malformed lines, a short or failed read, size 0 or a changed held lifetime
  is undetermined (an error, never a class). Only blank may precede a format. A volume that is
  not zero in those windows can't be formatted; it fails closed with no repair path.
- **79-U5c-2 (tools):** the tools are fixed absolute paths in the shipped image's merged
  `/usr` (`/usr/sbin/blkid`, `/usr/sbin/mkfs.ext4`, `/usr/bin/mount`). Each runs with only `PATH`
  and `LC_ALL=C` in its environment, cwd `/`, stdin `/dev/null` and 64 KiB output bounds.
  mount alone also gets `LIBMOUNT_FORCE_MOUNT2=always` (amended in 79-U5c-R1-2): libmount 2.39
  and later attach through `fsopen`/`fsmount`/`move_mount`, which does not follow the
  `/proc/self/fd/4` target without `MOVE_MOUNT_T_SYMLINKS`, while classic `mount(2)` (verified
  here on util-linux 2.37.2) does. Older libmount never reads the variable.
  Operands are inherited descriptors `/proc/self/fd/3` (device) and `/proc/self/fd/4` (leaf),
  passed after `--`. mkfs keeps the legacy `lazy_itable_init/lazy_journal_init/nodiscard`
  options but drops `-F`, so mke2fs keeps its mounted/in-use refusals. mount runs with
  `--no-canonicalize --internal-only --no-mtab -t ext4`. U7b's image test must prove these paths
  and operands on the shipped tools. Its shipped-image test (`make csi-mount-test`) must also
  confirm that the shipped util-linux honours `LIBMOUNT_FORCE_MOUNT2=always` and that the stage
  mount lands on the pinned leaf that fd 4 names.
- **79-U5c-3 (format):** the primitive probes again just before it spawns the tool, and only
  blank proceeds. Success needs exit 0, an fsync of the held descriptor, a re-probe that finds
  ext4 and the same held lifetime. `errFormatRefused` means the tool never ran.
  `errFormatUnverified` means it may have, so it is never retried. Start and the started
  marker stay with the caller.
- **79-U5c-4 (publication attributes):** every attribute is set on the detached clone before
  `move_mount`. `ro` is set iff readonly. `nosuid`, `noexec` and `nodiratime` are set iff
  requested. `nodev` is always set for filesystems and always cleared for block. The atime mode
  is set exactly (`relatime` when none is requested), and `nosymfollow` is cleared. Propagation
  is unchanged, so the clone shares the stage's peer group and the attachment propagates to
  kubelet. Afterwards mountinfo's VFS option set must equal the request exactly. An inherited
  `idmapped` or any other extra option is a mismatch, and so is a readonly superblock under a
  writable request.
- **79-U5c-5 (readonly block):** `bindBlockPublication` refuses readonly with
  `errReadonlyBlockUnsupported` before any effect: this is the interim gate.
- **79-U5c-6 (stage mount and verified sources):** the stage mount follows the design
  (util-linux, held device and pinned leaf inherited). Before any effect, the target leaf must
  be its pinned inode on the kubelet root mount, with nothing mounted at or below it. A
  filesystem publication clones the pinned stage root only if its unique, childless mount
  matches the recorded stage evidence on the held device. A block publication clones the held
  device node descriptor itself, never a path. Afterwards each effect is inspected: it must be
  the only mount at the path, attached to the pinned leaf's mount, with no children, on the
  expected device/root/inode, and the held lifetime must be unchanged. A bound block node also
  needs its diskseq checked. The pin's open block descriptor keeps the device inode alive, so
  its `dev_t` cannot be reused while held: a mount's device equal to the expected `Rdev`, plus
  the held diskseq check, names this lifetime.
- **79-U5c-7 (no rollback in primitives):** after an effect, any mismatch, or a failed tool that
  still left a mount at the path, returns `errUnverifiedMount` with the observed evidence. A
  `move_mount` failure attached nothing. U6 rolls back only when evidence still matches the new
  mount (S5).
- **79-U5c-8 (unmount):** unmount needs a fresh pin that created nothing and the recorded
  evidence (mount entry identity and mounted-root stat). It must be the unique mount at the path,
  with no children; its parent mount must be the pinned parent's and the kubelet root's. The
  pin's leaf must be that mounted root. The primitive closes that leaf, then calls
  `umount2(/proc/self/fd/PARENT/BASE, UMOUNT_NOFOLLOW)`. `EBUSY` returns `errMountBusy`.
  Afterwards it checks that the mount ID is gone and nothing is mounted at or below the path.
  Callers close every other mount-root reference first (e.g. a stage pin used as a publication
  source). Unmount is never lazy, forced or recursive. Once the checks pass, the pin's leaf is
  consumed whatever follows, so a retry needs a fresh pin. The path-based `umount2` removes
  whatever is on top of the path at that moment. That residual is accepted: under the design,
  the plugin alone mutates mounts under the kubelet root.
- **79-U5c-9 (serialization):** mount-namespace effects hold the bootstrap mutex on a locked
  thread across their pre-checks and the effect. They release it for the post-effect Inspect,
  which takes it itself. Probe and format take no path lock; callers hold the per-volume
  exclusion (79-U5a-R2-5).

### U5c code review, round 1

- **79-U5c-R1-1 (evidence on every unverified effect):** refines 79-U5c-7. An unverified mount
  tool (it failed, yet the path has a mount or the table could not be read) and a failed close
  of an attached clone both continue to the post-effect inspection once the bootstrap mutex is
  released. The primitive returns what inspection observed, still wrapped in
  `errUnverifiedMount`, even when the inspection matches. The tool runner reports an exit status
  the process reached on its own even if the context expired afterwards. A process the deadline
  interrupted stays an error, and so does exit 0 racing the deadline's kill (Go reports the
  context error). The mount table then decides whether the result is unverified.
- **79-U5c-R1-2 (mount API pin):** see 79-U5c-2. The only util-linux here is 2.37.2: its
  libmount reads only `LIBMOUNT_DEBUG`, `_FSTAB`, `_MTAB`, `_UTAB` and `_SWAPS`, so it ignores
  the variable. That the newer libmount honours it (values `always`, `never`, `auto`) comes from
  upstream util-linux 2.39 and later, not from a local run. U7b proves it on the shipped image.
- **79-U5c-R1-3 (probe precondition):** a changed held lifetime or a held descriptor that cannot
  be duplicated, found before blkid runs, is `errProbeUndetermined` like the post-tool check.
  `errUnqualifiedPaths` stays distinct.
- **79-U5c-R1-N (nits):** `bindFilesystemPublication` refuses a recorded readonly stage
  superblock under a writable request before any effect. The primitives' `readonly` is the
  effective readonly that U6 derives (request OR reader-only access mode; design "Access and
  cleanup").

## Capability normalization and controller integration (U6a)

Where the design and the bullets above are silent, U6a takes the narrowest fail-closed option.
`control/csi/capability.go` normalizes; `controller.go` integrates the create profile and Prepare.

- **79-U6a-1 (activation gate):** the create profile and Prepare placement sit behind
  `Controller.UseAuthority`, default off; U7b turns it on with the node lifecycle. Explicit Ext4
  creates FreshFs, and Prepare seals Unknown to the requested profile. Today's node code
  attaches with an ordinary Attach that sends no profile, so it would refuse FreshFs and ReadyFs
  volumes (Unknown is admitted as Raw). Turning the flag on before U6b/U7b would therefore break
  filesystem staging. While off, the controller sends no profile and publishes with
  `Attach(UnlessTarget)`, the same requests as before.
  - **Seal consequence (79-U6a-R1-1):** the same wire is not the same outcome. The U3b service
    seals an Unknown volume Raw at its first ordinary admission (`admitOrdinary`), and both the
    flag-off controller and today's node attach without a profile. So any filesystem volume
    published by a build with U3b and the flag off is permanently SealedRaw, and after
    activation its ControllerPublish fails FailedPrecondition with no reset. Therefore no
    release or deployment may run the U3b metadata service with the controller flag or the node
    lifecycle off, and the flag never becomes an operator toggle that defaults to off. #79 ships
    whole, activated by U7b; an intermediate build of this branch is not deployed to a cluster
    with filesystem volumes it needs to keep.
- **79-U6a-2 (normalization):** normalization runs whether or not the gate is on, in
  CreateVolume, ControllerPublish and ValidateVolumeCapabilities. It is input validation with no
  dependency on the node. Node RPCs keep `checkCapabilities` until U6b. The result is the store's
  `ownerCapability` plus effective readonly (request OR mode 2 OR an `ro` flag), and it must pass
  the store's `validate`, which refuses ro+rw, two atime modes and rw under effective readonly.
  - Modes 1, 2, 6 and 7 only. Mount `fs_type` is `""` or `ext4`, stored as `ext4`. Block has no
    flags (`[]`) and fs_type `""`.
  - Each mount flag must be exactly one allowlisted flag. That refuses commas, whitespace,
    control bytes, case variants and `key=value`. Flags are deduplicated and sorted, and
    filesystems get `nosuid,nodev` added.
  - Normalization adds nothing else. `ro`/`rw` stay as given, and no implicit `relatime` is
    added, so spelling a request differently is a changed request, never a silent match.
  - A non-empty `volume_mount_group` is refused: VOLUME_MOUNT_GROUP is not advertised, and a group
    would otherwise be ignored.
  - Refusals are InvalidArgument and do not echo flag text, which may carry secrets or control
    bytes.
  - **Upgrade item (79-U6a-R1-3):** these refusals apply with the flag off too, in CreateVolume
    (StorageClass `mountOptions`), ControllerPublish (PV `mountOptions`) and Validate. After
    upgrade, a PV or StorageClass with a non-allowlisted flag (for example `discard`,
    `data=ordered`, `errors=remount-ro`), `ro`+`rw`, two atime modes, `rw` under readonly, a
    `volume_mount_group` or a mixed block/filesystem request is refused. The repo's StorageClass
    sets no `mountOptions`. U7b's release and upgrade notes must list these; whether `discard`
    joins the allowlist is a design change, not U6a's.
- **79-U6a-3 (publication table):** `checkPublication` applies the CSI single-node table to a
  publication at a new path, for U6b. The publication keeps its stage's access type, fs_type and
  mode. Only SINGLE_NODE_MULTI_WRITER admits more than one publication, and only when all of
  them are mode 7. SINGLE_NODE_WRITER and READER_ONLY are read narrowly as one publication at a
  time. Readonly and flags are per publication. Refusals are FailedPrecondition. An incompatible
  same-path retry stays the caller's AlreadyExists.
- **79-U6a-4 (profile identity at the controller):** with the gate on, ControllerPublish and
  ValidateVolumeCapabilities refuse a capability whose profile contradicts the volume's
  immutable create profile.
  - ControllerPublish refuses it with FailedPrecondition before Prepare. The create profile
    cannot change within the FirstEpoch that Prepare compares.
  - ValidateVolumeCapabilities returns it unconfirmed. If the create profile is Unknown, it
    compares the sealed effective profile instead. If both are Unknown, it confirms, since the
    first admission seals.
  - CreateVolume, gate on or off, requires the reply's create profile to equal the one sent;
    otherwise it returns Internal.
  - **Activation hazard (79-U6a-R1-2):** the create profile is part of the immutable create
    identity, so a CreateVolume retry that crosses activation (created Unknown with the flag
    off, retried Ext4/Raw with it on), or meets a legacy header, gets AlreadyExists; a metadata
    service that drops `use_profile` yields Internal on every retry. The PVC never binds and,
    with no PV, nothing deletes the volume. Correct under the identity rule; U7b's activation
    procedure quiesces in-flight CreateVolume and upgrades the metadata service first, and a
    volume left this way needs operator deletion.
- **79-U6a-5 (Prepare call):** a read-only GetVolume supplies FirstEpoch.
  - FirstEpoch 0 is FailedPrecondition, since legacy volumes need the quiesced upgrade.
  - An Unimplemented Prepare is FailedPrecondition (coordinated upgrade), like CheckCreateVolume.
  - Prepare's reply must name the same volume, the requested target, the same FirstEpoch and the
    same create profile. Otherwise the call returns Internal. The publish context keeps
    `epoch` from that reply.
  - Prepare errors pass through, including FailedPrecondition when Reserved/Started work refuses
    another target or the permanent use conflicts. Retrying Prepare on another endpoint is safe:
    a same-target retry keeps its epoch (79-U3-I2).

## Node lifecycle (U6b)

Where the design and the bullets above are silent, U6b takes the narrowest fail-closed option.
`control/csi/node_lifecycle.go` (validation, stage, publish), `node_attach.go` (operation
attach, one-shot initialization) and `node_cleanup.go` (unpublish, unstage) build the four RPCs
on the U5 primitives, the U4 daemon operation commands and the U3b metadata methods.

- **79-U6b-1 (activation gate):** one unexported field, `Node.lifecycle`, gates all four RPCs
  together; nil keeps the pre-#79 lifecycle. It holds the qualified session, the open state
  store and the seams (host primitives, control socket, metadata client). There is no exported
  switch: U7b's qualified startup constructs it, in the same change that turns
  `Controller.UseAuthority` on and deletes the pre-#79 lifecycle and the nil branch
  (79-U6a-R1-1). Until then no build of this branch is deployed with filesystem volumes to keep.
- **79-U6b-2 (serialization):** `Node.mu`, held for each whole RPC, is the per-volume exclusion
  across a device-use snapshot and the action it authorizes (79-U5a-R2-5).
- **79-U6b-3 (readonly raw block):** a block request whose effective readonly is set (the
  request, reader-only mode or `ro`) is refused `FailedPrecondition` during validation, before
  any state, daemon, metadata or mount call, at NodePublish and also at NodeStage (a reader-only
  block stage could never be published). The primitive's own refusal stays a second gate.
- **79-U6b-4 (lost replies):** credentials are never kept, in memory or on disk. A daemon
  attach reply is never trusted; once an epoch is granted, the exact operation status is
  queried first. A normal operation whose entry is absent takes a fresh `OnlyIfTarget` Attach
  epoch under the same operation (an unbound epoch only rises). An initialization whose entry
  is absent may only replay its exact Reserved credentials with the stored nonce equal to the
  current challenge; otherwise `FailedPrecondition` and quiesced manual recovery. A lost
  Reserve reply is recovered from the read-only `GetVolume` initialization state (operation,
  node, epoch), then the same-process Reserve replay; no credentials come from the read.
- **79-U6b-5 (unfinished initialization):** NodeUnstage, and retiring a previous boot's
  record, refuse an initialization record (`FailedPrecondition`) until its incarnation is
  ReadyFs by that operation or no longer exists (NotFound or another FirstEpoch). The record is
  the only local intent for quiesced manual recovery.
- **79-U6b-6 (error codes):** path traversal of a symlink or another mount, a non-directory
  component or a wrong leaf type is `InvalidArgument`; a request path without the session's
  exact mapping is `InvalidArgument` in all four RPCs (U7a supplies mappings for recorded
  owners after API objects disappear); an unqualified session is `FailedPrecondition`. Other
  inspection, pin, probe, format and native effect failures are `Internal`, and so is every
  state store failure, after which the next RPC first runs the store's `recover()`. A busy
  unmount, a changed or ended device lifetime, a stopping entry and an entry of another
  operation are `FailedPrecondition`; a starting entry and daemon transport failures are
  `Unavailable`. Metadata statuses pass through, except Unimplemented, which is
  `FailedPrecondition` (coordinated upgrade).
- **79-U6b-7 (unrecorded mounts):** effects are recorded before they need cleanup
  (`preparing` with leaf evidence, then the mount). A verified mount whose ready record fails
  to persist is rolled back at once from its in-memory evidence. If that also fails, or the
  plugin crashed between the mount and the ready record, the mount has no recorded evidence: it
  is never adopted, and all four RPCs refuse it `FailedPrecondition` until quiesced
  reconciliation. An unverified effect with evidence is recorded first, then rolled back only
  through `unmountOwned` against that record.
- **79-U6b-8 (restart before effects):** a bound or preparing normal stage whose daemon
  lifetime ended, with nothing mounted and no recorded mount, takes a new normal operation
  (`reserved_unbound`, leaf evidence kept) and attaches again. With a mount or mount evidence
  it is an unexplained live change. A bound initialization whose attachment ended needs manual
  recovery (initialization contract).
- **79-U6b-9 (previous boot):** a previous boot's record cannot own a live object. NodeStage and
  NodePublish retire one at their own path (a stage's publications first), and NodeUnpublish and
  NodeUnstage retire theirs, only while nothing is mounted at the path; otherwise
  `FailedPrecondition`. Its created leaves have no witness and stay as residue.
- **79-U6b-10 (mount namespace):** a current-boot record whose mount evidence names another
  mount namespace is relocated only after its device lifetime passed the status/open/status
  check and the live mount matches all recorded evidence (unique, childless, parent the kubelet
  root mount, root, filesystem, VFS and super options, source inode and device); the new mount
  ID and namespace are persisted. A rollback never relocates. One with nothing mounted at its
  path here whose lifetime is not shown ended (its exact status is not none) may still own a
  mount in its own namespace: it waits for quiesced reconciliation, with no automatic retirement
  while its lifetime verifies (79-U6b-R2-1, 79-U6b-R3-1).
- **79-U6b-11 (exact retries):** a ready stage or publication is checked locally (daemon
  status/open/status of the recorded lifetime, and the recorded mount) without a metadata
  read, and nothing is remounted. NodeStage's effective readonly comes from reader-only mode or
  an `ro` flag, since the request has no readonly field.
- **79-U6b-12 (initialization handoff):** after Finish (or a read-back ReadyFs for the same
  operation), the held pin is closed, the private entry is conditionally detached with its
  recorded lifetime (absent or a replacement is success), and its absence is persisted as a new
  normal operation, which attaches with `use_profile` Ext4 under a fresh epoch and probes ext4
  before mounting. The incarnation profile is written (mode, progress none) with the first
  intent when absent; the started marker precedes Start and tool success precedes Finish.
- **79-U6b-13 (daemon replies):** an operation status epoch must be canonical decimal. A
  conditional detach refused as `identity: stale attachment`, or an operation status of another
  operation, means this record's lifetime is gone: cleanup continues and the replacement is
  untouched. Operation attach commands are sent once; their recovery is the status query.

### U6b independent testing findings

- **79-U6b-I1 (ready record without its mount; amended by 79-U6b-R1-A3):** a ready stage or
  publication whose recorded mount is gone (its ready record became durable although the write
  reported failure, so the verified mount was rolled back; or the mount was removed behind the
  plugin) is never remounted (79-U6b-11): remounting the same operation would need a ready
  record to go back to preparing, which the store's forward-only phases forbid, or a mount
  effect not preceded by a preparing record (79-U6b-7). A publication's stage lookup refuses a
  stage whose mount is gone `FailedPrecondition`. Its own NodeUnstageVolume or
  NodeUnpublishVolume cleans it up (an absent mount is a completed unmount; a stage's recorded
  lifetime is then conditionally detached), and, since kubelet sends no cleanup RPC after a
  final error, so does the record's own retry, which then starts over with a new record and
  operation (79-U6b-R1-A3; this replaces the original refusal of the retry). The crash tables'
  `state.replace:ready` after-effect boundary therefore completes by the stage retry alone.
- **79-U6b-I2 (stage path before effects):** NodeStage without a record inspects its path
  (no-follow, beneath the pinned root) right after the local records preflight, before any
  metadata read, store write, grant or attach: a wrong leaf type is `InvalidArgument`, any
  mount there `FailedPrecondition` (S1, 79-U6b-6). prepareStage and format check again once the
  device is held. A resumed record is not inspected early: its own mount may be there.
- **79-U6b-I3 (symlink leaf):** inspection reports a symlink leaf as an error wrapping `ELOOP`,
  the errno a no-follow traversal gives for a symlink component, so `pathStatus` maps it to
  `InvalidArgument` like any other symlink traversal; no message is matched.
- **79-U6b-I4 (unbound cleanup):** a `reserved_unbound` record has no tuple, so it cannot be
  persisted removing. Unpublish and unstage retire it directly once inspection shows nothing
  mounted at its path (`FailedPrecondition` otherwise, or if it holds mount evidence); the store
  retires unbound owners. A stage intent with a granted epoch first has its daemon entry found
  by the exact operation's status and, if present and matching the record's epoch, volume,
  FirstEpoch and boot, conditionally detached with the complete tuple that status reported,
  after the status/open/status check and an all-clear snapshot (detachRecorded); an absent or
  replaced entry is left alone, a starting one is `Unavailable` and a mismatch
  `FailedPrecondition`, both keeping the record. Never a name-only detach. Unfinished
  initialization records stay kept (79-U6b-5). A created leaf of an unbound record (a stage
  renewed after its lifetime ended) is never unlinked, since that needs a durable removing
  owner (79-U5b-5): it stays as residue.

### U6b code review, round 1

The root finding: under the pinned kubelet profile, NodeUnpublishVolume follows only a
NodePublishVolume that succeeded or ended uncertain (a timeout or `Unavailable`), and
NodeUnstageVolume likewise; a final error (`InvalidArgument`, `AlreadyExists`,
`FailedPrecondition`, `Internal`, ...) is retried while a pod needs the volume, never cleaned
up. The cleanup appendix ([kubelet-cleanup-contract.md](kubelet-cleanup-contract.md)) pins the
ordering (cleanup RPCs before kubelet removes paths, errors keep paths) but not this rule; it
comes from the reviewers' reading of v1.35's CSI client and operation generator and is not
re-verified here. The choices below do not depend on it: they only make a record that owns
nothing live stop blocking, and retire it through the rules unpublish and unstage already use.

- **79-U6b-R1-A1 (failed publish):** NodePublish verifies, before writing a new publication
  record, the target (leaf type, nothing mounted), the live publications for the
  `checkPublication` table, the stage's lifetime (status/open/status) and, for a filesystem, the
  stage's recorded mount; the design's "Publish reserves before device()" means before any
  device effect, and these checks are read-only like the preflight. A publication record whose
  path has nothing mounted owns nothing live: NodePublish at its own path, another
  publication's NodePublish and NodeUnstage retire it as NodeUnpublish would (`removePath`:
  removing, then its created leaf removed only with its continuous witness), instead of
  refusing or counting it. "Nothing mounted" is the rule NodeUnpublish already treats as a
  completed unmount, so it also covers a ready publication whose mount is gone (79-U6b-I1),
  not only records without mount evidence. A mounted one still blocks and counts. A found,
  mounted record of an earlier stage operation is `FailedPrecondition` (the unmounted follower
  that took the stage's new operation is now retired instead).
- **79-U6b-R1-A2 (target checks before writes):** a new target's wrong leaf type
  (`InvalidArgument`) and an unrecorded mount there (`FailedPrecondition`) are refused before
  `state.create`, by A1's early inspection.
- **79-U6b-R1-A3 (stage retry cleans up):** NodeStage at a current-boot ready filesystem
  record with nothing mounted at its path runs unstage's steps itself (`removeStage`: live
  publications refuse; removing; conditional detach of the recorded lifetime after an all-clear
  snapshot; retire), then stages again with a new record and operation. No phase goes back.
  Only the ready phase needs this: a bound or preparing normal stage already resumes forward on
  its retry (79-U6b-8), and an unfinished initialization record stays kept (79-U6b-5).
- **79-U6b-R1-A4 (restart only on none):** only an operation status of none ends a lifetime that
  a new operation may replace (79-U6b-8). An entry of another operation, or a changed lifetime
  under the recorded operation, is `FailedPrecondition` from the status/open/status check
  itself, with no new grant (79-U6b-6). Conditional detach keeps 79-U6b-13: there, another
  operation's entry is a replacement left alone.
- **79-U6b-R1-A5 (previous boot first):** NodeStage and NodePublish retire a previous boot's
  record at their path (refused while anything is mounted there) before comparing requests, so
  a changed capability after a reboot is a new request, not `AlreadyExists`. A record of
  another kind or volume at the path is still `AlreadyExists`.
- **79-U6b-R1-B1 (previous-boot unstage):** NodeUnstage and NodeStage share one removal
  (`removeStage`; the separate previous-boot path is gone): publications with nothing mounted,
  of any boot, are retired first (A1), and only a mounted one refuses.
- **79-U6b-R1-B3 (cleanup refusal tests):** tests only; the unbound and conditional-detach
  refusals each have a regression test.
- **79-U6b-R1-B4 (own volume):** initialization settlement reads only its own volume: a
  `GetVolume` reply for another volume is `Internal`, and the record is kept.
- **79-U6b-R1-B5 (relocation only for a mount):** cleanup inspects the path first. Nothing
  mounted is a completed unmount and needs no relocation, so another namespace's record whose
  lifetime ended is retired; the verified lifetime is required only to relocate a present mount.
- **79-U6b-R1-B6 (filesystem unstage snapshot first):** before a current-boot filesystem stage
  is unmounted, its operation's entry passes the same checks as the detach and, when running, a
  device-use snapshot whose only allowed use is the live stage mount; another mount use, a
  starting entry or a mismatch refuses with no write and no unmount. A non-mount exclusive
  holder of the device is caught only by the all-clear snapshot before the detach, after the
  unmount and the removing write (wording softened by 79-U6b-R2-4).
- **79-U6b-R1-N (nits):** a metadata Attach reply must raise an already granted epoch (an
  unbound epoch only rises, 79-U6b-4); the daemon's attach refusal is added to the status
  check's error message; a ready filesystem publication retry checks its stage's mount (A1); a
  created leaf is unlinked only under a removing record, and an unbound record's witness is
  released with the leaf kept (79-U6b-I4); a failure after the unlink logs the removal as
  incomplete, not as a preserved leaf; the request's path mappings must stay immutable while
  RPCs run, or be locked by U7a, which supplies them.

### U6b code review, round 2

- **79-U6b-R2-1 (invisible mount, live lifetime):** inspection and the mount checks see only the
  plugin's current mount namespace. A current-boot publication record with mount evidence
  (`MountID` set) from another mount namespace, and nothing mounted at its path here, is kept
  as live (`hiddenLive`) unless the exact status of its recorded operation is none (its lifetime
  shown ended): it then blocks NodeUnstage (and NodeStage's ready-record cleanup), counts in
  `checkPublication` for a new publication, and its own NodePublish retry is
  `FailedPrecondition` instead of retiring it. Any other status error refuses (fail closed).
  Ended lifetime and nothing mounted is retired as before (79-U6b-R1-B5); a previous boot's
  record is unchanged (79-U6b-9). NodeUnpublish's own cleanup refuses such a record too
  (79-U6b-R3-1).
- **79-U6b-R2-2 (restage never reformats, test):** the ready-write-fault retry test stages a
  blank FreshFs volume to completion first (one format, one Start, ReadyFs), so its
  no-reformat assertions (formats and starts stay 1, no new Reserve, ext4, the stage mounted
  again under a new operation) check a really initialized volume.
- **79-U6b-R2-3 (publication retry needs the stage mount):** a ready filesystem publication's
  exact retry also requires its stage's recorded mount (79-U6b-R1-A1, R1-N). This is stricter
  than CSI idempotency and intended: kubelet does not retry a NodePublishVolume that completed,
  and a publication over a lost stage mount is not served. No code change.
- **79-U6b-R2-4 (B6 wording):** 79-U6b-R1-B6 now says what the pre-unmount check covers: other
  mount uses refuse before any write or unmount; a non-mount exclusive holder is caught only by
  the pre-detach snapshot.

### U6b code review, round 3

- **79-U6b-R3-1 (hidden mount on cleanup):** `unmountRecorded`, the cleanup of NodeUnpublish,
  NodeUnstage and the ready-record retries, applies 79-U6b-R2-1 itself: a current-boot record
  with mount evidence from another mount namespace, nothing mounted at its path here and its
  lifetime not shown ended (`hiddenLive`) is `FailedPrecondition` (quiesced reconciliation)
  with nothing written; a status error other than none refuses too. Otherwise NodeUnpublish,
  kubelet's normal order, would retire the publication and the following NodeUnstage would
  detach under the other namespace's mount. The same holds for a stage: the device-use
  snapshot sees only this namespace's mounts, so a hidden stage mount is not caught before the
  detach (a block stage's bind holds no exclusive claim). An ended lifetime (status none) and a
  previous boot's record are retired as before (79-U6b-R1-B5, 79-U6b-9); a mount that
  reappears at the path is relocated as before (79-U6b-10).
- **79-U6b-R3-2 (nit):** the ready-write-fault subtest is named for its scenario (restage).

## Kubelet profile, live mapping and admission (U7a)

Where the cleanup appendix and the bullets above are silent, U7a takes the narrowest fail-closed
option. `control/csi/kubelet_profile.go` qualifies the profile and maps paths;
`deploy/csi/admission.yaml` and `rbac.yaml` are the policy and the node's API scope;
`scripts/csi-install-check.py` checks an installation. Nothing is activated: `Node.lifecycle`
stays unset and `qualifyKubeletProfile` has no production caller until U7b's startup.

- **79-U7a-1 (kubelet inventory):** the administrator-verified inventory is one root-owned file
  per node, its exact canonical JSON (like the state records, 79-U5b-2): `schema` 1, `profile`,
  `node`, `kubelet_root`, `kubelet_binary_sha256`, `kubelet_config_sha256`. The node reads it
  without following links beneath trusted root-owned ancestors (a single-link regular file
  only root can write, at most 4 KiB) and requires its profile, node and kubelet root to equal
  `--kubelet-profile`, this node and `--kubelet-root`: that is the "root path config" check, since
  no API exposes the kubelet's root directory. The two digests are the administrator's record of
  the verified upstream binary and config; the node checks their form, not the host's files (host
  root is trusted). One inventory per node naming one root is the one-kubelet-per-host/root
  attestation. U7b chooses the file's path flag and mounts it.
- **79-U7a-2 (live mapping):** a PV_NAME maps when a live GET of that PV shows this driver, the
  request's volume handle, the path's volume mode (`Block` for block templates; absent or
  `Filesystem` otherwise), phase `Bound` and a claimRef. A POD_UID maps when exactly one Pod
  with that UID is in a live list of the claim's namespace filtered by `spec.nodeName` = this
  node, and one of its volumes uses the claim: a `persistentVolumeClaim` of that name, or a
  generic ephemeral volume, whose claim is named `<pod>-<volume>`. The claimRef supplies the claim, so
  the node needs no PVC access. Reads carry no resourceVersion, so the API server answers from
  current state, never an informer cache. The filesystem stage template has no PV name: its
  path is SHA-256 of the volume handle under this driver, so it maps by the template alone.
- **79-U7a-3 (when mappings are admitted):** request validation before `Node.mu` checks only the
  templates' structure. Under `Node.mu`, after the store's recovery, each RPC rebuilds the
  session's mappings: every durable owner record's own (its path, volume, kind and access type,
  the mapping stored for deletion retries), then the request's paths. A NodeStage or
  NodePublish target is adopted only after the live read of 79-U7a-2, even when a record is
  there, so a retired-and-renewed record never inherits a mapping from an earlier read.
  NodeUnpublish, NodeUnstage and a publish's staging path use the template alone: with a
  record, the record is the stored mapping; without one, the RPC can only report absence or
  refuse an unrecorded mount, so a cleanup retry after the API objects are gone is not refused
  forever. The request's path wins over another volume's record there, so the lifecycle's own
  refusal (AlreadyExists, FailedPrecondition) stands. A mapping from an earlier RPC never
  survives the rebuild, and a refused path is left unmapped. Not a template with the 79-U7a-4
  grammar, or not mapped by the API, is InvalidArgument (79-U6b-6); an API failure is
  Unavailable. A test fixture profile (no API mapper) keeps its static table.
- **79-U7a-4 (grammar):** POD_UID is the API server's canonical lowercase UUID. Static Pods'
  kubelet-local UIDs are not, and their mirror Pods have other UIDs, so they are not supported.
  PV_NAME, and the node name, are DNS-1123 subdomains (at most 253 bytes); kubelet's escaping
  (`/` to `~`) leaves a valid PV name unchanged, so the escaped path component equals it.
- **79-U7a-5 (qualification):** the session is issued only after, in order: the profile is exactly
  `kubernetes-v1.35.0`; the inventory matches (79-U7a-1); the bootstrap is still open (its
  lifetime flock held), the mount namespace is the pinned one, the kubelet root is still a
  trusted root-owned directory on its pinned mount, and that mount is in a shared peer group
  (`shared:N`: the Bidirectional propagation that carries effects to the kubelet's
  namespace); the live Node reports `status.nodeInfo.kubeletVersion` exactly `v1.35.0` (a
  vendor build such as `v1.35.0+k3s1` is another profile); and a SelfSubjectReview shows the API
  server authenticates the plugin as `system:serviceaccount:flaminio-system:flaminio-csi-node`,
  the only identity the admission policy exempts ("admission-policy identity"). Any refusal
  closes the bootstrap, before a listener exists. The checks run at startup; a kubelet upgrade
  first drains volumes and restarts the plugin (appendix), which then requalifies.
- **79-U7a-6 (RBAC):** the node ClusterRole is get nodes and get/list/watch persistent volumes
  and pods, nothing else. RBAC cannot limit a DaemonSet's shared service account to each Pod's
  own Node; the plugin reads only its own. A SelfSubjectReview persists nothing and is allowed to
  every authenticated user by the default `system:basic-user` role, so it needs no grant.
  Kubernetes API access reuses `failover.APIClient` (new `Get`, `SelfSubject`, `ErrNotFound`),
  with no client-go dependency.
- **79-U7a-7 (admission policy):** one ValidatingAdmissionPolicy over Pod CREATE/UPDATE and the
  `pods/ephemeralcontainers` subresource, failurePolicy Fail, and one binding with Deny, no
  matchResources (every namespace) and a parameter ConfigMap
  `flaminio-system/flaminio-csi-admission` with parameterNotFoundAction Deny. Tenants are denied a
  privileged container, hostPID, a SYS_ADMIN, SYS_PTRACE or ALL capability (any case, with or
  without `CAP_`), any hostPath volume and a Bidirectional mount, in containers, init and
  ephemeral containers. The node DaemonSet's Pods (the node service account in flaminio-system
  with a controller owner reference to DaemonSet flaminio-csi-node) are exempt; any other Pod
  with that identity is denied. The creator is not checked: only administrators may create Pods
  there (appendix). Mirror Pods created by a node (`system:nodes`) are exempt (a static Pod
  runs from host root's manifest; the mirror is a reflection). Trusted system mount agents are
  the parameter's comma-separated `namespace/serviceaccount` entries, never in flaminio-system;
  they still may not use a hostPath that is non-canonical or at, above or below the kubelet root
  (the parameter's `kubeletRoot`). The CEL was compiled and evaluated offline with cel-go on
  untyped sample Pods; type-checking against the API server's schema is U7b's admission check.
  Applying the policy is U7b's deployment change.
- **79-U7a-8 (install validator):** `scripts/csi-install-check.py` reads `kubectl get -o json`
  output, read-only. It rejects a missing or weakened policy or binding (not Fail, not exactly
  Deny, narrowed, other paramRef, no parameters); the policy is narrowed when its
  matchConstraints are not exactly the shipped scope (CREATE and UPDATE of core v1 pods and
  pods/ephemeralcontainers, no or empty namespace and object selectors, no
  excludeResourceRules, matchPolicy absent or Equivalent: the API server's defaults are
  accepted) or it has any matchConditions (the shipped policy has none), and the binding when
  it has matchResources. The node plugin's Pods are recognised as the policy's nodePod does:
  flaminio-system, service account flaminio-csi-node and a controller owner reference to
  DaemonSet flaminio-csi-node; a DaemonSet-owned Pod with another service account is checked as
  a tenant and as a hostPath manager. It also rejects a competing writer exemption (malformed,
  wildcard, duplicate, in flaminio-system, or an exempt identity with an overlapping hostPath);
  an overlapping hostPath manager (any Pod or workload template other than the node
  DaemonSet's, exempt or not, with a non-canonical hostPath or one at, above or below the kubelet
  root); any other user of the node identity; a missing node DaemonSet; and pre-existing tenant
  violations the policy never saw. It does not compare the installed policy's expressions with
  the shipped file. `scripts/tools/csi-install-check-test.sh` (in `make lint`) runs it on fixtures
  and checks the shipped policy and node ClusterRole.

### U7a code review, round 1

- **79-U7a-R1-1 (a block publish's stage PV):** NodePublish's stage path is never read live; a
  filesystem stage has no API mapping to read (its path is SHA-256 of the volume handle). A
  block stage path carries a PV name from its template alone, so `admit` requires every stage
  path of a request with a block publish to be a block stage naming the publish path's PV,
  which the live read verified; otherwise errUnmapped and nothing of the request is mapped. A
  string comparison, no API read. The version refusal says the profile requires exactly
  v1.35.0.
- **79-U7a-R1-2 (`Node.mu` across live reads):** `admit` runs under `Node.mu` and makes the
  live API reads of 79-U7a-2 while holding it, so a slow API server delays every node RPC of
  this plugin. The wait is bounded by the RPC's context deadline, which the reads honour;
  holding the lock keeps the read and the mapping it authorizes one decision (79-U6b-2).
- **79-U7a-R1-3 (installed policy equals the shipped one):** `scripts/csi-install-check.py`
  now requires the installed policy's failurePolicy, paramKind, variables and validations to
  equal deploy/csi/admission.yaml's, and its matchConstraints to equal them once the API
  server's defaults (matchPolicy Equivalent, empty selectors, rule scope `*`) are filled in
  and each rule's lists are compared as sets. This supersedes 79-U7a-8's "does not compare".
  The validator keeps to the standard library (the CI runner is self-hosted; PyYAML is not
  guaranteed): it reads the shipped file, relative to the script, with a strict reader of the
  YAML subset that file uses and refuses anything else as bad input (exit 2). A misread can
  only make the installed policy, which the API server returns as JSON, differ: the check
  fails closed. The script test cross-checks the reader with PyYAML when it is installed.
- **79-U7a-R1-4 (who creates the node Pod):** supersedes 79-U7a-7's "the creator is not
  checked". On CREATE, nodePod needs `request.userInfo.username` to be the DaemonSet
  controller: `system:serviceaccount:kube-system:daemon-set-controller` (kube-controller-manager
  with `--use-service-account-credentials`, kubeadm's default) or `system:kube-controller-manager`
  (without it). Both are cluster control-plane identities, trusted per the appendix; no other
  user, administrators included, can create a Pod that passes as the node plugin. UPDATE keeps
  the exemption (the service account is immutable, so the identity was gated at CREATE). On
  the `pods/ephemeralcontainers` subresource no Pod is ever a nodePod, so any ephemeral
  container on a node-identity Pod is denied by the first validation. The validator cannot see
  a creator: it requires a node Pod's controller owner reference to carry the node DaemonSet's
  uid, and refuses an ephemeral container in a node plugin Pod.
- **79-U7a-R1-5 (mirror Pods in the validator):** the mirror annotation is honoured only on a
  Pod (never a workload template) with a controller owner reference to Node `spec.nodeName`
  (apiVersion v1), as the kubelet creates it. The policy's own mirrorPod is unchanged: it
  needs the creating user in `system:nodes`, and NodeRestriction ties a node's mirror Pods to
  itself.
- **79-U7a-R1-6 (exempt agents' host trees):** besides a hostPath that is not canonical or is
  at, above or below the kubelet root, an exempt agent may not use `/`, `/proc` or anything
  below it (`/proc/<pid>/root` is the host root), `/sys`, `/run`, `/var/run` (79-U7a-R2-1),
  `/var` or `/var/lib`, in the policy and the validator. The policy also denies a system agent
  when the parameter `kubeletRoot` is not canonical (absolute, not `/`, no trailing slash, no
  empty, `.` or `..` component), the only requests that use it; the validator refuses such a
  ConfigMap. The checks are textual: a symlinked kubelet root or hostPath, a bind mount of the
  kubelet root elsewhere, or a hostPath below `/run` or `/sys` that reaches it another way are
  residual trust in the host root and the administrator who audits each exemption (appendix). The
  node's profile check does not compare its `--kubelet-root` with the ConfigMap: the node
  ClusterRole has no ConfigMap access (79-U7a-6) and stays minimal. Its inventory already binds
  the root per node (79-U7a-1); U7b's install run of the validator compares the ConfigMap's
  `kubeletRoot` with the node DaemonSet's `--kubelet-root` argument and every node's inventory.
- **79-U7a-R1-7 (apply order and blast radius):** admission.yaml defines the parameter
  ConfigMap before the binding and is applied after rbac.yaml, which creates the namespace. Its
  header says to inventory the cluster's privileged and hostPath system workloads and list them
  in `exemptions`, and to run the validator against the live cluster, before applying; and
  that deleting the ConfigMap denies all Pod creation. Exemption entries must match whole
  (`re.fullmatch`), so a trailing newline is malformed.
- **79-U7a-R1-8 (CEL type-checking stays a U7b gate):** no cel-go dependency is added. U7b's
  admission integration test on a real API server is the binding check (units.md).
- **79-U7a-R2-1 (`/var/run`):** `/var/run`, a symlink to `/run` on mainstream distributions,
  joins the exempt agents' denied host trees in admission.yaml's last system-agent validation
  and the validator's `AGENT_DENIED`. It has `/run`'s semantics: the exact path is denied, a
  canonical path below it (`/var/run/xtables.lock`, like `/run/xtables.lock`) is allowed. Other
  textual aliases of a denied tree or of the kubelet root (another symlink, a bind mount) remain
  residual trust in the host root and the auditing administrator (79-U7a-R1-6).
- **79-U7a-R2-2 (PyYAML cross-check is reported):** the script test prints whether it
  cross-checked the validator's reader with PyYAML or skipped it because PyYAML is not
  installed; it never skips silently.
- **79-U7a-R2-3 (fixed DaemonSet-controller identities):** the identities that may create the
  node plugin's Pods stay fixed in the policy (`daemon-set-controller` service account or
  `system:kube-controller-manager`); no ConfigMap key is added. A cluster whose controller
  manager uses another identity gets the node plugin's Pods refused (fail closed) and must not
  use this policy until a superseding plan change. Stated in admission.yaml's header; U7b's
  install confirms it (units.md).
- **79-U7a-R2-4 (what cannot coexist):** an exemption never permits hostPaths at `/`, `/proc`
  and below, `/sys`, `/run`, `/var/run`, `/var`, `/var/lib` or overlapping the kubelet root, so
  workloads needing those (other CSI node plugins, node-exporter-style agents) cannot coexist
  with this policy. Stated in admission.yaml's header and U7b's inventory bullet.

## Startup, activation and deployment (U7b, part 1)

Where the design and the bullets above are silent, U7b takes the narrowest fail-closed option.
`control/csi/node.go` (`NewNode`), `control/cmd/flaminio-csi/main.go` and
`deploy/csi/driver.yaml` activate the U6b lifecycle and the U6a controller together
(79-U6a-R1-1, 79-U6b-1).

- **79-U7b-1 (node startup, no legacy lifecycle):** `csi.NewNode` is the node plugin's only
  constructor and the only production code that sets `Node.lifecycle`. Before any listener, in
  order: `acquirePathBootstrap(--kubelet-root, --node-state-dir)`, `qualifyKubeletProfile` with
  the in-cluster API client (`failover.InCluster`, now required in node mode; the same client
  feeds the topology labels), `openStateStore`, then the lifecycle with the host primitives, the
  control socket and the agent's metadata client. Any refusal releases what was acquired and the
  command exits non-zero; nothing falls back. The bootstrap's flock and the store stay open for
  the life of the process. The pre-#79 lifecycle is deleted, not kept behind a switch: the nil
  branch, `Node.device` and its retained-credentials map, `checkMounted`, `unmount`, the
  `Mounter` interface and `HostMounter`'s `FSType`/`Format`/`Mount`/`Unmount`/`IsMountPoint`/
  `mountDevice`/`blockDevice`, `checkCapabilities`, and `Node.Meta`/`Node.Mounter`. The Node's
  `Dataplane` narrows to `List` (NodeGetInfo) and `Delete` (tombstone sweep), and the control
  socket client loses the name-only `Attach` (with its retry loop and remaining-time operand),
  `Detach`, `Status` and `DeviceInfo`; the lifecycle uses only the operation-bound commands. A
  `Node` built without `NewNode` (tests only) refuses all four volume RPCs `FailedPrecondition`.
- **79-U7b-2 (controller):** `Controller.UseAuthority` and its ordinary `Attach(UnlessTarget)`
  and no-profile branches are deleted rather than set true: every CreateVolume sends the create
  profile and every ControllerPublish goes through `PrepareVolumeUse`. Tests that need an
  Unknown volume create it through the metadata client as a pre-#79 controller did.
- **79-U7b-3 (flags):** `--kubelet-root` (default `/var/lib/kubelet`), `--node-state-dir`
  (default `/var/lib/kubelet/plugins/csi.flaminio.io/node-state`), `--kubelet-profile` and
  `--kubelet-inventory`, the last two required with no default (an empty one refuses before the
  bootstrap). The deployment's inventory is `/etc/flaminio/kubelet-inventory.json`, a read-only
  hostPath file at the same path. `--node-id` stays the one node name: the metadata node, the
  inventory's `node` and the Kubernetes Node (the DaemonSet passes `spec.nodeName`).
- **79-U7b-4 (state directory mount; superseded by 79-U7b-F-1):** the design's "mount the plugin directory separately at
  that host path" is met through the kubelet root's mount, which already shows
  `/var/lib/kubelet/plugins/csi.flaminio.io/node-state` at its host path; no second hostPath is
  added. A hostPath mounted inside the Bidirectional kubelet root mount would be created under a
  shared mount, so the container runtime's bind would propagate onto the host and stack there
  on every plugin start. `/csi` stays the socket mount. Residual: the registrar and
  liveness-probe sidecars, which mount `/csi` (the plugin directory), can reach `node-state`
  (root 0700) as root; they are same-Pod images the administrator deploys.
- **79-U7b-5 (admission fit):** the node DaemonSet's Pods are exactly the policy's `nodePod`
  (flaminio-system, service account flaminio-csi-node, controller owner reference to DaemonSet
  flaminio-csi-node, created by the DaemonSet controller); privileged, hostPaths and the
  Bidirectional kubelet root are allowed only there. The controller and failover Deployments
  pass as tenants (emptyDir and Secret volumes only, all capabilities dropped). The failover
  Deployment's commented-out manual-lockout-v1 hostPath mounts (#82) would be denied; enabling
  that authority needs its config and proofs from another volume source, which the operator
  notes must say.
- **79-U7b-6 (publication table):** verified: `checkPublication` runs in `publishOwned`, now the
  only NodePublishVolume path (79-U6a-3).

## Conformance harness, install check and release notes (U7b, part 2)

- **79-U7b-7 (shipped-image harness):** `make csi-mount-test` runs
  `scripts/dev/csi-mount-test.sh`, beside the other opt-in harnesses (`meta-interop`,
  `clock-interop`): `scripts/tools/` holds the script tests `make lint` runs, which this one must
  never be. The design's "disposable `scripts/tools/` tests" names the kind, not the directory.
  It builds the image with `scripts/dev/csi-image.sh` as `make csi-deploy` does, exports its root
  filesystem with the pinned crane, unpacks it as root onto its own tmpfs in a private mount
  namespace and runs the root-gated `control/csi` tests (`FLAMINIO_CSI_ROOT_LOOP_TEST=1`,
  `FLAMINIO_CSI_PATH_ROOT_TEST=1`) chrooted there, so the tools are the image's own. That is
  the image's userspace on the host kernel, without a container runtime: the runtime's seccomp,
  the shared kubelet-root propagation, the kubelet profile and admission are not exercised
  (follow-up 18). A listed test that fails, skips or does not run fails the run; so does a mount
  or loop left behind (a leaked loop backed in its tmpfs is detached). It refuses a host with
  `/etc/flaminio` or a running kubelet, k3s or flaminio-io. The new
  `TestRootNativeMountRefusalsAndInjectedFailuresOnLoops` adds the feasible real injections: a
  cancelled format (refused, mkfs never ran), a failed mount tool on a blank device (no mount
  left), a partition table and an existing ext4 (format refused), a writable publication's
  writes, and stacked and child mounts refusing the normal unmount. A mkfs killed mid-run and
  fsync failures are timing- or fault-dependent and stay with the fake-tool unit tests
  (79-U5c-3). A tmpfs mounted through inherited fd 4 with `LIBMOUNT_FORCE_MOUNT2=always`
  checks the variable directly on the image's libmount (79-U5c-R1-2).
- **79-U7b-8 (lab admission):** `scripts/lab.sh` does not apply `admission.yaml`. Its k3s
  nodes are refused by the profile (79-U7a-5), so the node plugin cannot serve there whatever
  the policy; applying a cluster-wide Deny policy to the lab would only deny its other
  privileged or hostPath workloads (the Longhorn comparison demo among them). The plan's lab
  install (units.md: inventory, exemptions, the validator before the policy) waits for
  qualified lab nodes, follow-up 17; the procedure is in docs/upgrade/79-csi-mount-ownership.md. *Superseded by 79-U7b-K-7* once the lab moved to upstream v1.35.0.
- **79-U7b-9 (install check, kubelet root):** `scripts/csi-install-check.py` requires the node
  DaemonSet's `flaminio-csi` container to pass exactly one `--kubelet-root` (in `command` or
  `args`, any form Go's flag package reads: one or two dashes, `=` or the next word) equal to
  the ConfigMap's `kubeletRoot`; no such container, none or two are refused. *Amended (U7b
  test fixes):* Go's flag package stops at `--` (consumed) and at the first non-flag word,
  and every `flaminio-csi` mode now refuses to start when parsing leaves any argument
  (`fs.NArg() > 0`) instead of silently running with the defaults of the flags it never read.
  The validator reads the container's argv (`command` + `args`, which must name the program
  and the mode `node`; without a `command` the image's entrypoint is unknown and nothing is
  read) exactly where Go does, takes the next word as the value of a flag without `=` (every
  node flag takes a value), and refuses anything left after that point; only the
  `--kubelet-root` values read before it count. A trailing `--` leaves nothing and passes. The inventories
  are on the hosts: the node compares its inventory's `kubelet_root` with `--kubelet-root` at
  start (79-U7a-1), which closes the chain. Before the first install the validator runs on the
  planned objects (`kubectl apply --dry-run=client -o json` of admission.yaml and the rendered
  driver.yaml) with the live workloads, since the installed-policy checks cannot pass before
  the policy exists; after applying, on the installed objects.
- **79-U7b-10 (release notes):** the repository keeps no release notes, changelog or upgrade
  directory, so the notes are a new `docs/upgrade/79-csi-mount-ownership.md`, linked from
  README.md, docs/lab.md and ADR 0021. No operator command sends `attachment-status`,
  `initialization-status` or `detach-device` (the lab's `node.sh` sends none of them): the
  notes give the exact socket lines and a python3 sender like `node.sh`'s.
- **79-U7b-11 (ADR):** the accepted proposal is ADR 0021, status Accepted, dated 2026-11-13
  (plan approval), with #15 and #83 named as the merged contracts they now are (units.md).
  `adr-proposal.md` stays as the plan's record.

## U7b test fixes

- **79-U7b-12 (harness guards):** `scripts/dev/csi-mount-test.sh __inside` refuses to run
  unless its `/proc/self/ns/mnt` differs from PID 1's (it cannot read either: refused too), so
  its mounts can never land in the host's namespace even if called directly. The running-node
  guard is one `pgrep -x 'kubelet.*|kubelite|k3s.*|k0s.*|flaminio-io'`: any kubelet-prefixed
  process name, MicroK8s' `kubelite`, k3s's (`k3s-server`, `k3s-agent`) and k0s's processes.
  `scripts/tools/csi-mount-test-guards-test.sh` checks both without root: the namespace guard
  in an unprivileged user + PID + mount namespace, where PID 1 shares the harness's mount
  namespace (refused) and one more `unshare -m` below it passes to its first, stubbed, mount.
- **79-U7b-13 (host /dev and /proc in the chroot):** `/dev` is a bind of the host's (loop
  devices and `/dev/loop-control` are host-wide) and `/proc` a new proc mount of the host's
  PID namespace, writable, so `/proc/sys` is the host's; `/sys` is bound read-only. The tests
  need `/dev` for their loops and `/proc` for `mountinfo`, `/proc/self/fd` mount targets and
  the namespace checks; none touches a host device node other than the loops it attaches, nor
  writes a sysctl (`control/csi` only reads `/proc`). A read-only `/proc` (a bind remount, as
  `/sys`) looks feasible from that reading but is not adopted: the root harness has not been
  run with it, and an unverified change to an unrun harness could break it. Documented in the
  harness header; follow-up 18 keeps the harness's other gaps.
- **79-U7b-14 (refusal assertions on loops):** in
  `TestRootNativeMountRefusalsAndInjectedFailuresOnLoops` the failed mount on a blank device
  must be the mount tool's own exit (`mount exit` in the error). A stacked mount at the
  publication pins (mounts at the path itself are not children, `validateVolumePath`), and a
  pin failure now fails the test; `unmountOwned` must refuse with its own "not the unique
  recorded mount without children", never `errMountBusy` (the kernel's EBUSY after umount2).
  A child mount below the stage is refused by the plugin, before umount2, at both layers: a
  pin taken before the child appeared is refused by `unmountOwned` (same message, not
  `errMountBusy`), and a fresh pin by `validateVolumePath` ("volume path has a child mount").
  The old test pinned after mounting the child, so the harness would have failed there.
- **79-U7b-15 (unused per-volume status):** `ControlSocket.VolumeStatus` and
  `parseVolumeStatus` (added by #15) had no production caller and no use in the plan: the
  lifecycle reads the exact operation status and `device-info`. Deleted with their tests;
  the data plane's `status [VOLUME]` command is unchanged.

## U7b review round 1 fixes

- **79-U7b-R1-1 (install check input, B1):** each file `scripts/csi-install-check.py` reads
  holds one JSON object, a `List`, or JSON values back to back with whitespace between them
  (`json.JSONDecoder.raw_decode` in a loop), since `kubectl apply --dry-run=client -o json` on a
  multi-document file may print concatenated objects. An empty file, trailing text or a
  non-object value is bad input (exit 2). The upgrade notes say the check reads either shape.
- **79-U7b-R1-2 (drain gate, B2):** the gate is that no VolumeAttachment with
  `spec.attacher` `csi.flaminio.io` (`DriverName`, the CSIDriver's name) remains; the per-node
  check filters by Flaminio's device nodes, not by CSI path: a mount whose source is
  `/dev/ublkbN` (a filesystem stage or publication) or whose root is `/ublkbN` (a raw-block
  publication: the old plugin's `mount --bind /dev/ublkbN`, and U5c's `bindBlockPublication`,
  which clones the held device node onto the publication file, both mount `/dev`'s devtmpfs
  at root `/ublkbN`). A raw-block stage is not a mount in either plugin.
- **79-U7b-R1-3 (manual socket sender, B3):** the notes' `ctl` takes the command and each field
  as separate arguments, checks the command's arity and each field's form (volume: the
  `domain.ValidID` grammar; operation: lowercase UUIDv4, the data plane's `valid_operation`,
  not 64 hex as the finding guessed; boot id: lowercase UUID, `canonical_boot`; decimals;
  `MAJ:MIN`) with `re.fullmatch`, and builds the line from the checked fields; anything else
  exits non-zero before connecting. It runs with `python3 -I`.
  `TestUpgradeNotesSocketSenderRefusesMalformedFields` runs the notes' helper against a
  stand-in socket.
- **79-U7b-R1-4 (inventory and render, B4):** a missing inventory never starts the plugin: the
  hostPath of type `File` keeps the Pod in `ContainerCreating` with a FailedMount event; only a
  malformed or mismatching one is a logged refusal. The notes say so in the inventory section
  and step 8, and step 7.2 renders `driver.yaml`'s only placeholders, `{{CSI_IMAGE}}` and
  `{{META_ENDPOINTS}}`, with a `sed` line equivalent to the lab's `render`; the notes test
  checks that line fills every placeholder `driver.yaml` has.
- **79-U7b-R1-5 (harness guards, B6):** `scripts/dev/csi-mount-test.sh` also refuses a host
  with `/var/lib/kubelet` or `/run/flaminio`, and needs `sudo` only when not already root. Its
  header states the build runs as whoever invokes make, and that it covers the root-only
  primitives of S3–S7 while S1, S2 and S8 stay with the unit tests. Amends 79-U7b-7.
- **79-U7b-R1-6 (Nits taken):** A1 stale comment removed and the findings test's doc comment
  restored; A2 the source scan's literal-`Meta`, exact-count design stated; A4
  `deviceInfoError` and `attachError` moved to `node_attach.go`; B5 README states the exact
  kubelet requirement without a version range; B8 ADR 0021 keeps the proposal's sentence that
  the incomplete raw-block readonly capability does not fulfil #79's done criteria.
- **79-U7b-R1-7 (A3 accepted):** `List` mapping an old daemon's usage reply to a volume limit of
  1 is kept: it only lowers NodeGetInfo's advertised limit, and an old daemon fails the
  operation-bound commands anyway.
- **79-U7b-R1-8 (B7 accepted):** the install check's flag reader accepting flag names Go's flag
  package rejects is kept: such a container fails closed at start (`flag provided but not
  defined`), so the check can only pass a DaemonSet whose Pods never serve.

## Admission integration harness (U7b, lab gate 79-U7a-R1-8)

- **79-U7b-L-1 (local Docker harness):** at the user's choice the admission integration test
  is `scripts/dev/csi-admission-test.sh` (`make csi-admission-test`): opt-in and local, beside
  `csi-mount-test`, never in `make test`, `make check`, CI or the lab, and never against the
  lab cluster. It talks only to its own API server: every kubectl call passes the kubeconfig
  it writes in its scratch directory, which `KUBECONFIG` also names. Its containers and
  network carry a random run id in their names and a `flaminio.admission-test=<id>` label, and
  an EXIT trap removes them and the scratch directory whatever happens.
  `scripts/tools/csi-admission-test-guards-test.sh` (run by `make lint`) checks without Docker
  the refusals (no docker, openssl or python3; an unreachable daemon, before any other docker
  call), that cleanup names only the run's objects, the digest pins, the 127.0.0.1-only
  publish, kubectl's kubeconfig and that only its make target runs it.
- **79-U7b-L-2 (pinned images and client):** kube-apiserver and kube-controller-manager
  v1.35.0, etcd 3.6.6-0 (kubeadm's for 1.35) and kubectl v1.35.0, all from registry.k8s.io and
  pinned by digest; the run logs each reference and image id. kubectl is copied out of the
  pinned `registry.k8s.io/kubectl:v1.35.0` image rather than taken from the host: a host
  kubectl may be outside the one-minor skew of a v1.35.0 server (the workstation's is v1.31.9).
- **79-U7b-L-3 (topology):** a throwaway CA, serving and client certificates and service
  account key generated with openssl in the scratch directory (valid one day). etcd runs over
  mutual TLS on the run's own Docker network, on a tmpfs, and is never published; the API
  server is published only on a random 127.0.0.1 port. Authorization is Node,RBAC with the
  NodeRestriction plugin, as a kubeadm cluster runs, anonymous authentication off and
  `--allow-privileged=true` (otherwise the API refuses privileged Pods before admission, and the
  privileged cases would not reach the policy). ValidatingAdmissionPolicy is GA and on by
  default. No kubelet or scheduler: admission is all the cases need, and Pods stay Pending.
- **79-U7b-L-4 (type checking):** `status.typeChecking` is written by the controller manager's
  `validatingadmissionpolicy-status-controller`, not by the API server (without it the status
  stays empty). The harness runs kube-controller-manager with only that controller, bound to its
  bootstrap role, so no DaemonSet controller creates Pods; the case passes once
  `status.observedGeneration` equals the policy's generation with no `expressionWarnings`. A
  cost-estimate rejection would refuse the create: the policy case requires `kubectl apply` of
  admission.yaml to succeed with no warning.
- **79-U7b-L-5 (identities and denials):** the admin impersonates the DaemonSet controller
  (`system:serviceaccount:kube-system:daemon-set-controller`), `system:kube-controller-manager`
  (bound to the daemon-set-controller role, as a controller manager without
  `--use-service-account-credentials` must be), the node `system:node:n1` in `system:nodes`,
  a tenant user and the node service account. The tenant may create and update Pods and
  ephemeral containers in every namespace, flaminio-system included, so that a denial can only
  be the policy's: each deny case requires the API's text
  `ValidatingAdmissionPolicy 'flaminio-csi-node-paths' with binding 'flaminio-csi-node-paths'
  denied request: ` followed by the expected message. The API server reports the first failing
  validation, so each case carries one violation. Refusals by something else (RBAC,
  NodeRestriction, the API's validation) are separate expectations that must not carry that
  text. No controller manager creates the default service accounts, so the harness creates
  those the Pods use, and a `flaminio-csi-node` service account in the tenant namespace so the
  other-namespace forgery reaches the policy.
- **79-U7b-L-6 (Bidirectional; amended by 79-U7b-F-2):** the API refuses Bidirectional propagation in an
  unprivileged container before admission ("Bidirectional mount propagation is available only
  to privileged containers"), and a case shows it. A Bidirectional case is therefore a
  privileged container with a Bidirectional mount, denied with the privileged message, which
  precedes the Bidirectional validation; that validation cannot fire first for a tenant Pod on
  this API version and stays as defence in depth.
- **79-U7b-L-7 (ephemeral containers):** added through the `pods/ephemeralcontainers`
  subresource (a PUT of the Pod with the container appended, `dryRun=All`). hostPID and
  hostPath are Pod fields the subresource cannot set; their ephemeral cases add a container to
  Pods created before the policy (`legacy-hostpid`, `legacy-hostpath`), which the request
  carries whole, and the policy denies. The same Pods are the pre-existing violations the
  install check must report (and only them) in both modes; the live check passes once they are
  deleted. The DaemonSet controller has no RBAC for that subresource, so the ephemeral
  container on the node plugin's Pod is tried as the admin and as the tenant.
- **79-U7b-L-8 (node plugin Pods):** built from the applied DaemonSet's template (driver.yaml
  rendered with a dummy image and metadata endpoint) with the DaemonSet's uid as controller
  owner reference and the node affinity the controller sets. Allowed as the DaemonSet
  controller and as `system:kube-controller-manager`; denied as admin, tenant (the node
  identity message) and node (NodeRestriction), without an owner reference, with a
  non-controller one, with another service account and in another namespace (both then
  tenants: the hostPath message). One is created for real, for the ephemeral, UPDATE and live
  install check cases.
- **79-U7b-L-9 (mirror Pods):** created as the node in `kube-system`, bound to `n1` with a
  controller owner reference to Node `n1` (what NodeRestriction lets a node create and what the
  install check recognises as a mirror Pod), privileged with a hostPath at `/etc/ssl/certs`;
  the same object from the tenant is denied (hostPath).
- **79-U7b-L-10 (parameters):** the exempt agent is `agents/node-agent`, patched into the
  shipped ConfigMap after applying admission.yaml as shipped. Parameter changes reach the policy
  through an informer, so those cases retry for up to 60 s; their probes use names no object
  has, since an allowed dry run of an existing name is AlreadyExists. A deleted ConfigMap denies
  with "failed to configure binding: no params found for policy binding with `Deny`
  parameterNotFoundAction", for tenants, the node plugin, mirror Pods and exempt agents alike;
  re-applying admission.yaml and the exemption restores them.

## Lab on upstream Kubernetes v1.35.0 (lab enablement, follow-up 17)

At the user's choice ("Rebuild lab Kubernetes") the lab's Kubernetes moves from k3s to upstream
v1.35.0 through kubeadm, so its storage nodes qualify for the `kubernetes-v1.35.0` profile.
`scripts/guest/kubeadm.sh` replaces `k3s.sh` for the lab; `k3s.sh` stays for the demo.

- **79-U7b-K-1 (packages and pins):** kubeadm, kubelet and kubectl come from pkgs.k8s.io's
  `core:/stable:/v1.35` apt repository, pinned by apt preferences at `1.35.0-*` and held;
  cri-tools (`1.35.0-*`) and kubernetes-cni (`KUBERNETES_CNI_VERSION`, 1.8.0) are pinned and
  held too, since kubeadm and kubelet pull them. apt checks each package against the
  repository's signed index; the downloaded `Release.key` must have the pinned fingerprint
  `KUBERNETES_APT_KEY_FPR` (DE15B144…9A296436). The key expires 2026-12-29 unless the project
  extends it (same fingerprint); a new key needs a new pin. Verified on 2026-12-10: the deb's
  `/usr/bin/kubelet` is byte-identical to `dl.k8s.io/release/v1.35.0/bin/linux/amd64/kubelet`,
  whose published SHA-256 is `KUBELET_SHA256`. *Amended (review KR1-2):* so that the key's
  expiry never breaks the VMs' other `apt-get update`s (wg.sh, provision.sh, bench-reads.sh,
  host_prereqs), `flaminio-kubernetes.list` exists only during the install: written, refreshed
  alone (`-o Dir::Etc::sourcelist=<list> -o Dir::Etc::sourceparts=- -o
  APT::Get::List-Cleanup=0`), and removed once the packages are installed and held, or when that
  fails. host_prereqs removes a list an older run left before the system's refresh. When every
  package is already installed and held at its pin (`dpkg-query` status `hi`, version), nothing
  is fetched, so `k8s-up` on an installed lab keeps working after the expiry; docs/lab.md says
  what to do for a fresh install then.
- **79-U7b-K-2 (runtime):** containerd 2.3.8 (the 2.3 LTS line, which containerd recommends for
  Kubernetes 1.35) and runc v1.5.3 (containerd 2.3.8's tested runc), from their GitHub releases,
  checked against SHA-256 sums pinned in `lab.conf` (cross-checked with the releases' published
  sums), not against sums fetched with them. containerd's configuration sets only the runc
  runtime's `SystemdCgroup = true`, matching kubeadm's systemd cgroup driver; its unit is the
  release's `containerd.service`, inlined. Tools are called by path (`/usr/bin/kubectl`,
  `/usr/local/bin/ctr`), never a k3s symlink, and `kubeadm.sh` refuses a VM where k3s is installed.
- **79-U7b-K-3 (control plane and etcd):** `kubeadm init` on fl-w with the API server advertised
  and bound on its overlay address, `127.0.0.1` and that address as certificate SANs (for the
  tunnel), Secrets encrypted with a `secretbox` key made on fl-w, the default control-plane
  taint and the label `flaminio.io/witness=true`. kubeadm's stacked etcd would bind the overlay
  address's 2379/2380, where the metadata etcd listens: its client and peer URLs are overridden
  to 127.0.0.1 only (`etcd.local.extraArgs`, which replace kubeadm's defaults by name) with data
  in `/var/lib/etcd`, and preflight's `Port-2379` and `Port-2380` checks, which bind every
  address, are ignored. The API server keeps kubeadm's `--etcd-servers=https://127.0.0.1:2379`.
  The etcd Pod's `kubeadm.kubernetes.io/etcd.advertise-client-urls` annotation still names the
  overlay address; only control-plane joins, `kubeadm upgrade` and reset's `remove-etcd-member`
  read it. The lab does none of the first two, and `uninstall` skips that phase and removes
  `/var/lib/etcd` itself, so nothing kubeadm runs connects to the metadata etcd.
  kube-controller-manager keeps kubeadm's `--use-service-account-credentials=true` (verified in
  kubeadm v1.35.0's source); `k8s-up` and `csi-deploy` check it on the live mirror Pod before
  the policy is applied (79-U7a-R2-3).
- **79-U7b-K-4 (workers and names):** fl-a and fl-b join with a bootstrap token valid one hour
  (made at each `k8s-up`) and the CA hash, given to `kubeadm join` in a root-only configuration
  file that is removed afterwards, not on a command line. Each Node's name is its VM's name, set
  explicitly: the Flaminio node id, the CSI `--node-id` (`spec.nodeName`) and the inventory's
  `node` are the same string. The token and hash are validated in lab.sh before they reach a
  remote shell. *Amended (review KR1-3):* they no longer travel as `TOKEN=`/`CA_HASH=` words on
  the ssh and `env` command lines: lab.sh writes "TOKEN CA_HASH" over ssh's stdin into the
  root-only `/run/flaminio-kubeadm-join` (`sudo install -m 600 /dev/stdin`; tmpfs), which
  `kubeadm.sh agent` reads once, removes before anything else, and validates. After the last
  join, `kubeadm.sh token-delete` on fl-w deletes every bootstrap token by its id (the public
  half), `k8s-up`'s and the one `kubeadm init` always makes (kubeadm defaults an empty
  `bootstrapTokens` to one token, and its `bootstrap-token` phase is needed for joins). A join
  that fails leaves its token to expire within the hour.
- **79-U7b-K-5 (CNI):** flannel v0.28.11, the release's `kube-flannel.yml` checked against a
  pinned SHA-256, with one checked edit (`--iface=wg0` after `--kube-subnet-mgr`), and the pod
  CIDR 10.244.0.0/16, its default, so no other edit. Chosen over kube-router and others as the
  smallest change from the k3s lab, whose flannel VXLAN already ran over `wg0`; it needs one
  exemption (hostPaths `/run/flannel`, `/opt/cni/bin`, `/etc/cni/net.d`, `/run/xtables.lock`, all
  allowed for an exempt agent).
- **79-U7b-K-6 (kubelet inventory):** `scripts/guest/kubelet-inventory.sh write` writes
  `/etc/flaminio/kubelet-inventory.json` only after checking: the Node name's DNS-1123 grammar;
  the binary `/usr/bin/kubelet` is root-owned, not group/world-writable, prints exactly
  `Kubernetes v1.35.0` and has SHA-256 `KUBELET_SHA256`; the kubelet unit's main process is the
  only `kubelet` process and runs that binary, with exactly one `--config=/var/lib/kubelet/config.yaml`
  and no `--root-dir` other than `/var/lib/kubelet`; its client certificate's subject is
  `system:node:NODE`; the configuration file is a root-owned regular file. The digests are
  those of that binary and that file (79-U7a-1: the administrator's record). The file is the
  canonical JSON plus one newline, root-owned, 0644, one link, replaced by an atomic rename and
  left alone when unchanged. lab.sh first requires the Node's `status.nodeInfo.kubeletVersion`
  to be exactly `KUBERNETES_VERSION`. It runs at `k8s-up`, `k8s inventory` and each
  `csi-deploy`, for the storage nodes only.
- **79-U7b-K-7 (lab admission, supersedes 79-U7b-8):** with qualified nodes the lab applies the
  policy. `csi-deploy` (lab, not demo) runs the plan's install: inventories; rbac; the
  controller-manager identity check; the live workloads recorded; `csi-install-check.py` on the
  planned `admission.yaml` (exemptions filled in) and rendered `driver.yaml`, as client dry runs
  print them, against those workloads; only if it passes, `admission.yaml`, then `driver.yaml`;
  then the live check on the installed objects. On a redeploy the installed node DaemonSet and
  the Pods it controls (by uid) are left out of the pre-install workloads, since the planned
  DaemonSet replaces them and the check takes exactly one; any other Pod with the node identity
  stays and is refused. `csi-undeploy` removes the binding, the policy and then the ConfigMap,
  in that order, after the driver.
- **79-U7b-K-8 (exemptions and what cannot coexist):** `CSI_ADMISSION_EXEMPTIONS` is a fixed,
  audited list in `lab.conf`, not derived from the cluster: `kube-system/kube-proxy`
  (privileged; `/run/xtables.lock`, `/lib/modules`) and `kube-flannel/flannel`. lab.sh refuses a
  malformed entry, one in flaminio-system or a duplicate before it goes into the manifest.
  Static control-plane Pods are mirror Pods; their hostPaths (`/etc/kubernetes/*`,
  `/etc/ssl/certs`, CA directories, `/var/lib/etcd`, the flexvolume directory) neither overlap
  `/var/lib/kubelet` nor are denied trees. CoreDNS and every lab workload pass as tenants.
  Cannot coexist (79-U7a-R2-4): the Longhorn comparison (privileged, hostPaths under
  `/var/lib/kubelet`, `/dev`, `/proc`), which runs only on the demo's k3s where the policy is
  not applied; the failover's `manual-lockout-v1` hostPaths (79-U7b-5), unused in the lab
  (#82). The data plane stays a systemd unit, so ADR 0012's privileged Pod is not in the lab.
- **79-U7b-K-9 (uninstall):** `k8s-uninstall` (CONFIRM=yes) refuses while a Flaminio device
  (filesystem or raw-block bind) is mounted under `/var/lib/kubelet`; runs k3s's own
  uninstallers if present (the old lab's cluster, the demo's agents); `kubeadm reset -f`
  without `remove-etcd-member` (79-U7b-K-3); refuses if any mount remains under the kubelet
  root; then purges the packages, the apt source, key and pin, containerd, runc, their
  configuration and state, `/etc/kubernetes`, `/var/lib/kubelet`, `/var/lib/etcd`, the CNI
  configuration and flannel's binary, interfaces and namespaces, the `KUBE-`/`CNI-`/flannel
  iptables rules (as k3s-killall does), and the kubelet inventory, with `rm --one-file-system`.
  The data disk, the metadata etcd (`/var/lib/flaminio-etcd`), `flaminio-meta`, the node units
  and the rest of `/etc/flaminio` are never touched.
- **79-U7b-K-10 (demo and confirmations):** the demo (`scripts/demo/*`, Lima k3s) is unchanged
  and stays on k3s, which the node plugin refuses; it needs `k8s-uninstall` first. *Amended
  (review KR1-1):* `RESTORE_LAB_K8S=1 make demo-down` restores the kubeadm lab: after the demo's
  namespaces and marker go, `scripts/demo/reset.sh` runs `CONFIRM=yes lab.sh k8s uninstall`
  (fl-a, fl-b and fl-w: the demo's k3s agents, any k3s left on fl-w, any kubeadm state; the
  variable is the confirmation) and then `lab.sh k8s up`, so the separate k8s-uninstall step
  after demo-down is gone from docs/lab.md and demo.md.
  `confirm.sh`'s "nothing can sweep" check now also requires the `kubelet` unit to be absent or
  inactive and disabled, as for k3s.

### Lab Kubernetes review fixes (review KR1)

- **79-U7b-K-11 (uninstall: checks before removal, closed on errors, visible failures):**
  `k8s-uninstall` first runs the read-only `kubeadm.sh mounts` on fl-a, fl-b and fl-w and refuses
  before touching any VM if one has a Flaminio device mounted under `/var/lib/kubelet`. Every
  mount guard reads `findmnt`'s whole output first and refuses if findmnt fails (a failing
  findmnt, or SIGPIPE under `grep -q` with pipefail, used to read as "nothing mounted"). A
  failing `kubeadm reset` refuses with the last 40 lines of its output on stderr; a failing k3s
  uninstaller prints the same and a WARNING, and the uninstall goes on (k8s-up refuses a VM
  where k3s remains). Each iptables table is saved whole before the filtered restore, so a
  failing save restores nothing; `/etc/rancher/k3s` is removed with `--one-file-system` like
  the rest. The iptables filter (`kube_rules_filter`) and kubeadm init's configuration
  (`init_config`) are functions, so `lab-kubernetes-test.sh` checks them offline, with the
  uninstall run against a fake VM whose sudo records instead of running.
- **79-U7b-K-12 (k3s refuses the kubeadm lab):** `k3s.sh server` and `agent` refuse where
  `/usr/bin/kubelet` or `/etc/kubernetes` exists or the `kubelet` unit is loaded, as kubeadm.sh's
  `no_k3s` does for k3s: `CONFIRM=yes make k8s-uninstall` first.
- **79-U7b-K-13 (the demo's kubeconfig):** `k8s-uninstall` keeps `.lab/kubeconfig` while the
  demo is active (`.lab/demo/active`): it is then the Lima API server's, not the lab's.
- **79-U7b-K-14 (review nits):** host_prereqs applies only `/etc/sysctl.d/90-flaminio-k8s.conf`
  (`sysctl -p`), not every sysctl file; kubelet-inventory.sh fsyncs the temporary inventory
  before the rename and the directory after it; `CSI_ADMISSION_EXEMPTIONS` set but empty means
  no exemption (`${VAR=default}` in lab.conf); the control-plane and flannel images are pinned by
  tag, not digest (docs/lab.md), as kubeadm and flannel's pinned manifest name them.
- **79-U7b-K-15 (no bootstrap token or join file outlives a failed `k8s up`; review KR2-2):**
  a failed `kubeadm.sh token`, a malformed token, a failed pass of the token over stdin or a
  failed join goes through `k8s_join_abort`: it removes `/run/flaminio-kubeadm-join` from the VM
  being joined, runs `token-delete` on the server (warning if either fails: the tokens expire
  within the hour), then dies. The Ready wait follows the normal `token-delete`, so it needs
  nothing more; a failing normal `token-delete` now dies. `kubeadm.sh agent` reads and removes
  the join file before any validation, so an invalid node name or address leaves none.
- **79-U7b-K-16 (the pkgs.k8s.io source on a kill; review nit):** `install_kubernetes` removes
  the source in an EXIT trap while it exists, with HUP, INT and TERM turned into an exit, then
  clears both traps; a SIGKILL's leftover is removed by the next `host_prereqs`.
- **79-U7b-K-17 (`RESTORE_LAB_K8S=1` needs an active demo; review nit):** demo-down with
  `RESTORE_LAB_K8S=1` and no demo marker refuses before anything ("no demo was active; use make
  k8s-uninstall/k8s-up") instead of rebuilding a possibly healthy lab; its closing hint names
  `CONFIRM=yes make k8s-uninstall`, then `make k8s-up`, since rerunning with the marker gone
  would refuse (docs/demo.md says so).
- **79-U7b-K-18 (tests; review KR2-1):** token-delete runs against a fake kubeadm printing a
  v1.35 `token list` table (header, init's token, k8s-up's, an upper-case malformed line): it
  deletes each well-formed id once by its 6-character id, and refuses when list or delete fails.
  `install_kubernetes` runs against a configurable dpkg: it fetches, writes the source,
  refreshes it, installs, holds and removes the source when one package is `ii`, one is held at
  another version, or kubernetes-cni is missing; nothing is fetched when all five are `hi` at the
  pins. Each catches its mutation (awk `{print $1}`, the `hi ` prefix dropped, the
  kubernetes-cni clause replaced by `true`), as do the KR2-2 and nit cases theirs (checked).

### Lab finding: the kubelet package's root mode

- **79-U7b-K-19 (the kubelet root tightened at install; the plugin's rule unchanged):** on the
  lab (kubeadm v1.35.0 from pkgs.k8s.io) the CSI node plugin refused to start on fl-a and fl-b
  with `node paths: pin kubelet root: trusted ancestor "kubelet": directory must be root-owned
  and non-writable by group/others`. Upstream's `kubelet_1.35.0-1.1_amd64.deb` ships
  `./var/lib/kubelet/` as `drwxrwxr-x root/root` (`dpkg-deb -c`), so the lab's kubelet root was
  0775. The plugin's rule (spec and design S1: the kubelet root and its parents trusted,
  root-owned, writable by root only) is right and stays as it is; the install side is fixed.
  `kubeadm.sh`'s `install_kubernetes` ends, whether it installed the packages or found them held
  (a rerun, or an upgrade that applied the package's mode again), with `tighten_kubelet_root`,
  so `server` and `agent` run it before `kubeadm init` and `join`: it checks `/`, `/var` and
  `/var/lib` (directories, not links, root-owned, no group or other write) and refuses,
  changing nothing, otherwise; it refuses a kubelet root that is a link or not a directory; then
  `chown root:root` and `chmod go-w` it, and checks it as its parents. Only root may write the
  checked parents, so nobody else can swap the root between the link check and the chown and
  chmod. The same is the idempotent `kubeadm.sh kubelet-root` action, which `lab.sh k8s
  inventory` (run by `k8s-up` and `csi-deploy`) runs on fl-a and fl-b before each inventory.
  `kubelet-inventory.sh` refuses, before its other checks and writing nothing, a kubelet root or
  parent that is not a root-owned directory (no link) without group or other write, naming the
  path, owner uid and mode, so a node fails qualification rather than at the plugin's start.
  The upgrade notes' Requirements and docs/lab.md tell operators to keep the root and its
  parents so, and to tighten the root after installing or upgrading the package. Tests
  (`lab-kubernetes-test.sh`): the tightening after a fresh install and with the packages held,
  before `kubeadm init` and `join` in both cases; `kubelet-root` on a 0775 non-root-owned root,
  again (unchanged), and its refusals (each parent at 0775, 0757 or not root-owned; a linked or
  missing root; a chown that does not take), changing nothing; `k8s up` and `k8s inventory`
  run it on each data node before its inventory, and its refusal writes none; the inventory
  refuses a 0775 or non-root-owned root, a group- or other-writable or non-root-owned parent,
  and a linked root. Each of 20 mutations (the chmod, the chown, the parents, `/`, the link
  check, the check after the chmod, the owner or group-write test in either script, the call
  moved into the not-held branch or after init and join, the action removed, lab.sh's call
  removed, ignored or moved after the inventory) fails the test (checked).

### Admission harness review fixes

- **79-U7b-L-11 (derived policy; superseded by 79-U7b-F-2, which removes it):** the harness builds, from `kubectl apply --dry-run=client -o
  json` of the shipped admission.yaml, a throwaway policy, binding and ConfigMap named
  `flaminio-admission-test-derived`, with empty exemptions and without exactly the privileged
  validation (it refuses to build otherwise). Its Pods run as the exempt agent
  `agents/node-agent` without a hostPath, which the shipped policy allows, so only the copy
  denies them: privileged + Bidirectional in containers, initContainers and
  ephemeralContainers must get "Bidirectional mount propagation is not allowed" under the copy's
  names and without the shipped policy's. The copy is then deleted and the same Pod is allowed
  again. Removing the Bidirectional validation from admission.yaml fails those three cases
  (checked). Amends L-6: on v1.35.0 the API refuses Bidirectional in an unprivileged container
  before admission, and the privileged validation denies a privileged one first, so the shipped
  cases are named "privileged + Bidirectional denied (privileged message)".
- **79-U7b-L-12 (exempt agents and Bidirectional; superseded by 79-U7b-F-2):** the shipped policy holds an exempt system
  mount agent to its hostPath rules only, not to the privileged, capability or Bidirectional
  rules. The orchestrator reads the cleanup appendix ("forbidding tenant Pods with privileged …
  and forbidding mountPropagation Bidirectional"; "trusted system mount agents must have
  explicit audited exemptions and must not access these allocated CSI paths") as forbidding
  Bidirectional for tenants: the node plugin itself needs it, and an exempt agent is trusted
  under the path rules. The harness asserts a privileged agent with a Bidirectional hostPath
  mount is allowed at `/run/flannel` and denied with the agent path message at
  `/var/lib/kubelet`.
- **79-U7b-L-13 (type-checking control and versions):** an unbound copy of the policy
  (`flaminio-admission-test-typeerror`) with one more validation comparing the boolean hostPID
  with a string must get `expressionWarnings` from the type checker; it is then deleted. The
  harness asserts `serverVersion.gitVersion` is v1.35.0 and the controller manager logs
  `"Starting" version="v1.35.0"`.
- **79-U7b-L-14 (clauses):** every non-canonical kubeletRoot form is tested (relative, `/`,
  `//`, `/./`, `/../`, trailing `/`, `/.`, `/..`); a hostPath ending `/.` or relative is denied
  with the agent path message, and one with a `..` component is refused by the API itself
  ("must not contain '..'"), which the harness asserts; a ConfigMap without `exemptions`
  exempts no one; an agent listed but running in flaminio-system is a tenant; the node-plugin
  controller reference is denied with a wrong apiVersion, kind or name; capability spellings
  include CAP_ALL, CAP_SYS_PTRACE and sys_ptrace. Each parameter case starts from a state where
  its probe is allowed and returns there afterwards; parameters are restored in one event and
  every follow-up check retries.
- **79-U7b-L-15 (host isolation):** kubectl runs with `HOME` and `--cache-dir` in the scratch
  directory; a `DOCKER_HOST` or current docker context that is not a local unix socket is
  refused before any docker call; the EXIT trap is set before the scratch directory exists and
  HUP, INT and TERM go through it; etcd and kube-controller-manager run as the invoking user
  with all capabilities dropped and no-new-privileges; kube-apiserver runs as the invoking user
  with all capabilities dropped except NET_BIND_SERVICE and without no-new-privileges (its
  binary carries that file capability; the exec fails otherwise); the guard test whitelists the
  harness's docker subcommands and checks each call names only the run's objects or the pinned
  images. Run: 124 cases, 124 ok.

## Socket directory and Bidirectional fixes (U7b, at the user's instruction)

The user asked for proper fixes of the two residuals 79-U7b-4 and 79-U7b-L-12 left open.

- **79-U7b-F-1 (socket directory beside the state; supersedes 79-U7b-4):** the node
  DaemonSet's `/csi` is now the hostPath `/var/lib/kubelet/plugins/csi.flaminio.io/socket`
  (volume `socket-dir`, `DirectoryOrCreate`), mounted at `/csi` in the node plugin, the
  registrar and the liveness probe; the registrar's `--kubelet-registration-path` is
  `/var/lib/kubelet/plugins/csi.flaminio.io/socket/csi.sock`, and every `--csi-address` and
  `--endpoint` stays `/csi/csi.sock`. `--node-state-dir` keeps the design's default,
  `/var/lib/kubelet/plugins/csi.flaminio.io/node-state`, reached only through the kubelet
  root's Bidirectional mount (no hostPath nested in it, for 79-U7b-4's reason), so the sidecars
  no longer reach the state. In Go, `newNode` checks the socket right after the bootstrap,
  before the profile and the API, and refuses (`node socket: …`, releasing the bootstrap): an
  endpoint other than `unix:///path`; by path (`socketPathConflict`) a socket that is not
  canonical or whose directory is at, above or below the state, at or above the kubelet root
  (so `/`) or overlaps a volume subtree; and on the opened directory (`checkSocketDir`, which
  reaches it as `openTrustedDirectory` does: root-owned, not writable by group or others, no
  links) anything not disjoint from the state. The directory is a separate mount at another
  path in the plugin's namespace, so paths alone cannot show that: `socketDirDisjoint`
  refuses a directory with the state's or its `profiles` directory's device and inode (the
  store admits no other directory below the state, `scanState`) and one holding anything but
  its socket (a socket left by a previous start), since every directory above the state holds
  an entry on the way to it. The install check (`scripts/csi-install-check.py`) reads the last
  `--node-state-dir` (as Go's flag package keeps it; the default without one or without a
  single flaminio-csi container) and refuses, on the node DaemonSet and its Pods, any other
  container in any class mounting a hostPath at, above or below it, the node plugin mounting a
  hostPath at or below it, and a non-canonical hostPath in either. The upgrade notes say the
  socket moves, the registrar and kubelet re-register it when the Pods are recreated, and the
  old `csi.sock` in the plugin directory may be removed by hand. Tests: `TestSocketPathConflict`
  and `TestSocketDirDisjoint` (unprivileged), `TestRootPathsSocketDirTrustAndPlace` and the
  socket refusals of `TestRootNewNodeRefusalsReleaseTheBootstrap` (root, `make csi-mount-test`),
  the install-check cases (sidecars at the plugin directory, the state, `profiles`, the kubelet
  root, `/var`, `/`, a non-canonical path, an init container, a moved and a repeated
  `--node-state-dir`, the plugin's separate state hostPath at its host path and elsewhere) and
  the shipped driver.yaml's layout (`TestRootPathsSocketDirTrustAndPlace` joins
  `csi-mount-test`'s required tests). Each rule's test fails with the rule removed (checked; the
  root tests in an unprivileged user-namespace chroot, `make csi-mount-test` runs them as
  root).
- **79-U7b-F-2 (Bidirectional for the node plugin only; supersedes 79-U7b-L-12 and L-11,
  amends L-6):** the contract's "forbidding mountPropagation Bidirectional" is read as general,
  not only for tenants. The policy's validation is `variables.nodePod ||
  !variables.bidirectional`: every Pod but the node plugin's, exempt system mount agents and
  mirror Pods included, in containers, init containers and ephemeral containers, is denied with
  "Bidirectional mount propagation is not allowed". The validation keeps its place after the
  privileged one and before the agent path rules, so a tenant still reports the privileged
  message (L-6) and an exempt agent with a Bidirectional hostPath at `/var/lib/kubelet` reports
  the Bidirectional one. The install check refuses a Bidirectional mount in any Pod or workload
  but the node plugin's: an exempt agent's as a competing writer exemption, a mirror Pod's and
  a tenant's as a violation. The admission harness drops the derived policy (L-11), since the
  shipped validation is now directly reachable: an exempt agent's privileged + Bidirectional
  hostPath at `/run/flannel` and at `/var/lib/kubelet`, and its privileged + Bidirectional
  container, init container and ephemeral container, are denied with the Bidirectional
  message; a privileged agent container and ephemeral container without it are allowed; a
  mirror Pod with a Bidirectional mount is denied from its node. Run: 126 cases, 126 ok; with
  the old tenant-only expression the six Bidirectional denials fail (checked), as does the
  install-check test's check of the shipped expression.

## Physical lab nodes

`make csi-test` cannot run on the lab VMs (#83, follow-ups §18). The two servers, rhythm and
rhythm-backup, are physical with the `tsc` clock source; `make phys-up`
(`scripts/host/phys-node.sh`, `lab.sh phys`) makes them data nodes and workers of the lab's
kubeadm v1.35.0 cluster beside what runs there. The user decided on 2026-12-11: the data
devices (P-2), going ahead on rhythm-backup beside its production Docker app, and the clock
contract's attestation (P-9). The HDDs of both servers are reserved to the user and never
named.

- **79-U7b-P-1 (names and addresses):** node ids, Node names and certificate names `rhythm`
  and `rhythm-backup` (`PHYS_A`, `PHYS_B`), overlay addresses 10.77.0.5 and 10.77.0.6. The
  workstation records progress in `.lab/phys/NODE/member` (installed, in the overlay) and
  `joined` (a Kubernetes Node), so `mesh up`, `k8s inventory`, `csi deploy` and `csi logs`
  include the servers only once they are there.
- **79-U7b-P-2 (data devices, the user's decision):** rhythm: the preallocated 100 GiB file
  `/var/lib/flaminio-lab/data.img`, on a loop device with direct I/O that
  `flaminio-data-loop.service` attaches at boot (`losetup --find --nooverlap --direct-io=on`);
  the loop device is looked up at node start (`losetup --associated`), not named by udev; its
  `loop/dio` must read 1. The file is used or removed only if its marker
  `data.img.flaminio` names its inode and size, so a file the scripts did not make is never
  taken; the filesystem must keep 20 GiB free beside it. rhythm-backup: a new RAID1
  `/dev/md/ssd` over the two Micron 5400 SSDs, named by `/dev/disk/by-id` paths in the
  allowlist `PHYS_B_MD_DISKS` (exactly two, distinct); LVM on it (PV and VG `ssd`), and one
  100 GiB LV `ssd/flaminio-data`, the rest of the VG free. Each disk is re-checked unused just
  before `mdadm --create`: a whole SATA or NVMe disk, non-rotational, not removable, without
  partitions, holders or mounts, not swap, not in `/proc/mdstat`, not a PV, and `wipefs
  --no-act` and `blkid -p` find nothing. An existing array is used only if it is RAID1 over
  exactly the two disks; an existing VG only if it is on the array alone; an existing LV only
  at exactly 100 GiB. The array goes into `mdadm.conf` and the initramfs once.
- **79-U7b-P-3 (format only a blank device):** `phys-up` formats the data device
  (`FORMAT=1`) only if both 4 KiB ends, where the superblock's two copies live, are zero and
  `blkid -p` finds nothing; otherwise the node starts on what is there. An LV the run has just
  created gets its first and last MiB zeroed (an LV can reuse old extents).
- **79-U7b-P-4 (`br_netfilter`):** needed: flannel's pod traffic crosses the `cni0` bridge,
  and kube-proxy's service rules must see it. With it loaded, the host's other bridges
  (`docker0`, `br-*`, `virbr0`) go through iptables as well: checked, P-21. It stays loaded
  after `phys-down` (unloading it under Docker is the user's call; documented).
- **79-U7b-P-5 (a separate containerd):** Kubernetes runs on containerd 2.3.8 and runc v1.5.3
  (the lab's pins and checksums) under `/opt/flaminio-k8s`, with its own configuration, unit,
  root, state and socket (`/run/flaminio-containerd/containerd.sock`), NRI disabled (its
  default socket would be shared) and the opt plugin's path moved; `ctr` is called with
  `--address`, and no `/etc/crictl.yaml` is written. Docker's containerd, its files and units
  are never named. One unavoidable deviation from "never touch `/run/containerd`": containerd
  2.x places its shims' sockets in `/run/containerd/s/` whatever its state directory
  (hard-coded in containerd); they are named by a hash of the socket address, so they cannot
  collide with Docker's, and each shim removes its own. The scripts never write or delete
  there.
- **79-U7b-P-6 (the Docker guard):** every mutating step on a server runs between two
  snapshots of every container (`docker inspect`: name, id, state, start time, restart count;
  read-only). Before it: every container running, and on rhythm-backup one matching `gymreel`
  (`PHYS_B_GUARD`), or nothing is done. After it: a container that ran before and is gone,
  stopped, restarted or recreated stops the run at once with that message, whatever the step
  did. The snapshots are logged in `.lab/phys/NODE/docker.log`.
- **79-U7b-P-7 (the build):** flaminio-io is built once, on rhythm, in
  `rust:1.99.0-slim-bookworm` pinned by digest (`PHYS_BUILD_IMAGE`; its release must equal
  `dataplane/rust-toolchain.toml`'s channel), from the tracked sources (`git ls-files`), with
  `cargo build --release --locked`; no Rust is installed on either server, and nothing is
  built on rhythm-backup. bookworm's glibc 2.36 runs on both servers' newer glibc. Each server
  installs the binary root-owned in `/opt/flaminio/bin` only at the SHA-256 the workstation
  computed; the node script and the clock check use that fixed path only if it, its directory
  and `/opt/flaminio` are root-owned and not group- or world-writable.
- **79-U7b-P-8 (swap):** the servers' swap stays on (shared hosts). The kubelet gets
  `failSwapOn: false` and `memorySwap.swapBehavior: NoSwap` (Kubernetes workloads do not use
  swap) through a kubeadm patch, and `kubeadm join` ignores the `Swap` preflight check alone.
  Nothing calls `swapoff`.
- **79-U7b-P-9 (the clock contract, the user's attestation):** written only with
  `CLOCK_ATTESTATION=user-2026-12-11` and only on a physical host (`systemd-detect-virt`
  none) whose clock source is `tsc`: `/etc/flaminio/clock-contract.json`, root-owned, 0600,
  with `clocksource` `tsc`, the node's id, `host_kind` `physical`, `lease_us` 5000000,
  `drift_ppm` 100000, `rate_bound_attested` true, `observation_error_ns` 1000,
  `no_live_rollback` true. An existing contract must be exactly that, or the run refuses and
  replaces nothing. `flaminio-io clock-check` must accept it; if it refuses, a contract written
  in that run is removed.
- **79-U7b-P-10 (the overlay and the firewall):** the servers are WireGuard peers of the lab
  overlay on port 51830. A peer on the same server reaches a server through `virbr0`'s address
  (192.168.122.1); a peer on the other server through the server's public address, as the
  VMs' forwarded ports. `wg0.conf`'s first line marks it as the lab's; `phys-up` refuses a
  `wg0` without it, and `phys-down` removes only a marked one. The firewall is the separate
  step `phys-firewall`: `ufw allow in on wg0` and the overlay port from the other server's
  address, nothing broader; the user may run the two commands instead (docs/lab.md).
- **79-U7b-P-11 (`phys-down`'s scope):** first, read-only on every selected server: no
  `/dev/ublkb*` mounted, no volume with a replica on the node and no tombstone naming it
  (metactl). Then the node stops; `kubeadm reset` against the separate containerd; the
  packages, kubeadm's and flannel's files, the separate containerd, the marked overlay, the data
  device (the file if its marker matches; the LV if not open or mounted), flaminio-io, the
  identities, the contract and the state go. The md array, its VG, the ufw rules,
  `wireguard-tools` and the apt tools stay. Of iptables only rules that jump to or mention
  `KUBE-`, `CNI-` or flannel, and those chains, are deleted, one by one; never a table restore,
  so Docker's, ufw's and libvirt's rules stay.
- **79-U7b-P-12 (csi-test on the servers):** `CSI_TEST_NODES="rhythm rhythm-backup"` adds a
  required node affinity on `metadata.name` (matchFields) to the test Pod, and the test checks
  that both of its placements are among the two. Placement of the volume's replicas needs no
  change: the metadata service places only on live (heartbeating) nodes, and the lab VMs'
  data planes are refused (#83), so only the servers are alive. Without `CSI_TEST_NODES` the
  manifest is unchanged.
- **79-U7b-P-13 (the VM cluster's commands):** `k8s up`'s Ready wait counts the three VMs by
  name (a joined server does not count), and `k8s uninstall` refuses while a server is joined
  (`phys-down` first).
- **79-U7b-P-14 (kubelet and Docker's containerd):** the kubelet's cAdvisor may read Docker's
  containerd socket for container stats (read-only); the scripts configure nothing for it.

Review round 1 (PR1; P-15 to P-24 amend the entries they name):

- **79-U7b-P-15 (no blind window; amends P-6, PR1-1):** the wait for the Node (Ready, and its
  kube-proxy and flannel Pods Running) is a guarded step too, and so is the data plane's start.
  `phys-up` and `phys-down` also keep the snapshot of their read-only checks as the run's
  baseline, and compare it once the Node's Pods run (before the next server joins) and at the
  end: a container that restarted between two steps shows there only. `phys_guarded` refuses to
  run in a condition (`if`, `||`, `!`…), where bash ignores errexit and a failing command would
  not stop the step. The guard cannot tell why a container ended: a one-shot or cron container
  that finishes during a step stops the run (documented; run it again).
- **79-U7b-P-16 (kube-proxy changes no host-wide sysctl; amends P-4, PR1-2):** one
  KubeProxyConfiguration for the cluster: `iptables.localhostNodePorts: false` (kube-proxy
  then leaves `route_localnet`, which would open loopback-published ports to the network, as it
  is), `conntrack.maxPerCore`, `min`, `tcpEstablishedTimeout` and `tcpCloseWaitTimeout` 0 (the
  kernel's values kept). `kubeadm init` gets it on a new cluster; on the running one `lab.sh k8s
  kube-proxy`, which `phys-up` runs before a server joins, replaces the ConfigMap's
  `config.conf` and restarts the DaemonSet, only if it differs. The limit is included beyond the
  review's two timeouts since kube-proxy would raise it the same way. The preflight records
  `route_localnet`, the conntrack limit and timeouts and logs the ports published on 127.0.0.1;
  P-15's two checks refuse any change of the former and print the `sysctl -w` that restores it.
- **79-U7b-P-17 (the volume's tag; amends P-2, PR1-3):** `lvcreate --addtag
  flaminio-lab-phys`. An existing `ssd/flaminio-data` is used only with that tag, or adopted
  (tagged) if it has none and is blank as P-3 defines; `lvremove` needs the tag. The path must
  be a block device before anything is written to it.
- **79-U7b-P-18 (Kubernetes removed only where phys-up installed it; amends P-11, PR1-4):**
  `/var/lib/flaminio-lab/k8s`, written before the first Kubernetes change, names the packages
  that were not installed before. Without it the uninstall refuses if Kubernetes is there, and
  otherwise touches nothing of Kubernetes, the CNI, iptables or apt. With it, it purges the
  packages it names only, and removes flannel's files only: `10-flannel.conflist` of
  `/etc/cni/net.d`, and `flannel`, `networks/cbr0` and `results/cbr0-*` of `/var/lib/cni`.
- **79-U7b-P-19 (the attestation first; amends P-9, PR1-5):** `phys-up` checks
  `CLOCK_ATTESTATION` before it contacts a server, and the server's preflight checks it again.
- **79-U7b-P-20 (runc's state; amends P-5, PR1-6):** runc's `Root` is
  `/run/flaminio-containerd/runc`; containerd's default is `/run/containerd/runc`, Docker's. The
  shims' sockets stay the only use of `/run/containerd`.
- **79-U7b-P-21 (the bridges, measured; amends P-4, PR1-11):** instead of asserting that the
  other bridges' traffic is accepted, the run checks it: `br_netfilter` and both
  `bridge-nf-call` settings are logged before and after, the server's VMs must ping the server
  and each other over `virbr0`, and every TCP port its containers publish on loopback or on
  every address that answered a connection on loopback must still answer. The VMs are checked
  before any change, once `br_netfilter` is loaded, and with P-15's two checks.
- **79-U7b-P-22 (bounded build, no service restarted by apt; amends P-7, PR1-7):** the build
  container gets 8 CPUs, 16 GiB without swap and 4096 processes (`PHYS_BUILD_*`), a sixth of
  rhythm's CPUs. Its image stays in rhythm's Docker, so a later build pulls nothing; docs/lab.md
  gives the command that removes it. The sources are `git ls-files -c`, never untracked files.
  Every apt command on a server runs with `NEEDRESTART_SUSPEND=1`, or Ubuntu's needrestart could
  restart Docker.
- **79-U7b-P-23 (a rerun changes nothing; PR1-9):** files are written only if they differ;
  `flaminio-containerd` restarts only if its binaries, configuration or unit changed, and
  `modprobe`, `sysctl -p`, `daemon-reload` and `update-initramfs` run only when needed.
- **79-U7b-P-24 (listeners on the overlay; PR1-10):** the server's kubelet listens on its
  overlay address. kube-proxy's configuration is the cluster's, so no node's address fits in it:
  `nodePortAddresses` is the overlay's subnet, 10.77.0.0/24, and `healthzBindAddress`
  127.0.0.1:10256, not 0.0.0.0: only a cloud load balancer uses that endpoint, and kubeadm's
  DaemonSet has no probe on it.
- **79-U7b-P-25 (phys-down fails closed):** found while testing the replica check: a volume
  whose record could not be read counted as one without replicas on the node. It now refuses.

Review round 2 (PR2):

- **79-U7b-P-26 (restarts follow the server's state; amends P-23, PR2-1):** a run interrupted
  between a write and its restart left the restart undone: the next run saw nothing to write.
  Now flaminio-containerd restarts when it runs and started (`ActiveEnterTimestamp`) before the
  last change of its configuration, unit, containerd, shim or runc. systemd reloads when the
  unit was written or `NeedDaemonReload` is not `no`; the loop unit likewise. kube-proxy's Pods
  carry the annotation `flaminio.io/kube-proxy-config`, the SHA-256 of the lab's configuration;
  the ConfigMap and the annotation are compared and patched separately, so the roll follows the
  next run too. The temporary files of the patch are gone: it is passed as an argument (not a
  secret).
- **79-U7b-P-27 (no foreign Kubernetes package; amends P-18, PR2-2):** the preflight refuses
  if any of the five packages is installed and the marker does not name it: `k8s-install` would
  change its version and hold it, and the uninstall would leave it so. Recording the earlier
  version and hold, to restore them, was the alternative; refusing keeps the uninstall simple,
  and a server with such a package needs a person's look anyway.
- **79-U7b-P-28 (UDP timeouts, and the abort path; amends P-16, P-15; PR2-3 and the nits):**
  kube-proxy's `conntrack.udpTimeout` and `udpStreamTimeout` are 0s too, and the preflight's
  record and the checks include `nf_conntrack_udp_timeout` and `_stream`. When `phys-up` or
  `phys-down` stops early, an EXIT trap compares each recorded server's containers with the
  run's baseline and reports a change; it does not change the exit status. docs/lab.md gives the
  way back to kubeadm's kube-proxy configuration on the VM cluster.

Review round 3 (PR3):

- **79-U7b-P-29 (when containerd is stale; amends P-26, PR3-1 and the nits):** the files'
  change times (ctime), not their mtimes: `tar` keeps the release archive's old mtimes, so a
  newer containerd extracted while the old one ran looked older than it and was not restarted.
  The service's start comes from `systemctl show --timestamp=unix` ("@SECONDS", systemd 248 and
  later; both servers' are newer); anything else counts as stale, never parsed from local time,
  whose zone abbreviations `date` may misread. The abort path's snapshots run under
  `PHYS_SSH_TIMEOUT=60` (`timeout` around ssh), so an unreachable server cannot hold the exit.


## Settled at the user's instruction of 2026-12-14

- **Raw-block readonly leaves this pull request:** #114 ships with the interim refusal
  (`FailedPrecondition` before exposure, 79-U6b-3 and 79-U5c-5). The mechanism gets its own
  plan, review, approval and pull request; #79 stays open until then, and ADR 0021 keeps the
  gate. One constraint on that plan: a loop device per publication is rejected, for a
  denial-of-service risk.
- **The volume check runs on the two servers:** `make phys-firewall`, `make phys-up`,
  `make csi-deploy` and `make csi-test` on rhythm and rhythm-backup, with the clock attestation
  of 2026-12-11 (79-U7b-P-9). rhythm-backup's CI runners are paused meanwhile: their job
  containers come and go, which the Docker guard (79-U7b-P-6) would take for a change.
- **79-U7b-P-30 (the build's place; amends P-7, P-22):** found in the lab run: rhythm's
  `DOCKER-USER` chain drops what its containers receive from outside the campus network (it
  protects the Whisper service), so the build there could not download its packages. The rule
  is the server's and stays. `PHYS_BUILD_ON=local` runs the same pinned, bounded container on
  the workstation (Linux x86_64 only); the default stays `server`. The servers still install
  the binary only at the SHA-256 the workstation computed.
- **79-U7b-P-31 (mdadm's arguments):** found in the lab run: mdadm 4.3 (rhythm-backup) drops the
  devices after a `--` and refused the create ("not enough devices"), before writing anything.
  The call no longer passes `--`; the disks are allowlisted `/dev/disk/by-id` paths, which cannot
  start with `-`. The test's fake mdadm refuses a `--` the same way.
- **79-U7b-P-32 (the overlay check waits for a handshake):** found in the lab run: just after
  `mesh up`, pairs across the two servers missed `mesh check`'s 3-second window and answered a
  minute later; WireGuard retries a lost handshake only after 5 s. A pair that does not answer
  gets one more try, up to 12 s for its first reply. A pair that stays silent still fails.

## Raw-block readonly: a second read-only ublk device (approved 2026-12-14)

The later plan that the 2026-11-13 decision deferred, in its own pull request (the user's
instruction of 2026-12-14: #114 ships with the interim refusal). The plan first chose a
per-publication read-only **loop** device; a review found that a tenant can use the loop
driver's consumer ioctls on its own loop devices for a node-wide denial of service the plugin
cannot prevent. On 2026-12-12 the user switched the mechanism to a **second read-only ublk
device** served by the data plane, which has no consumer-reachable redirect, clear or free
ioctl. ADR 0022 was revised in place (still superseding 0021). The loop-era residue store, its
256-record bound and the stacked-loop scan are dropped with the loop mechanism. The user
approved the ublk [spec](readonly-block/spec.md) and [design](readonly-block/design.md) on
2026-12-14.

Settled by the user's answers: a reader that must see another publication's writes uses
`O_DIRECT` reads or an `fsync` writer; buffered reads through a read-only publication may lag,
and that is accepted and documented in ADR 0022 and the user docs (2026-12-12).

- **79-RB-1 (cleanup contract; number reuse under ublk):** the pinned profile
  `kubernetes-v1.35.0` keeps kubelet's lock loop over each block publication (MapBlockVolume
  attaches a loop over the published block path, kubelet v1.35.0 `util.go` L447-L452; detached
  first at unmap, L471-L472), now over the readonly ublk device. It is defence in depth, not
  load-bearing: a ublk device exposes no consumer-reachable ioctl to free, clear or redirect it,
  so a tenant cannot free its own publication device's number mid-run. The daemon frees the
  number only at the plugin's teardown (`detach-readonly` at NodeUnpublish), which runs when the
  publication is unbound; under this profile the container is terminated and the publication
  unmapped before NodeUnpublish, so there is no live device-cgroup grant to a reused number, and
  while any opener holds the device the daemon defers the kernel delete to the last close.
  Readonly raw block therefore needs no new kubelet-profile qualification beyond #79's accepted
  cleanup contract.
- **79-RB-2 (the interim refusal ends):** once the ublk units land, a readonly raw-block
  publication gets its own read-only ublk device instead of `FailedPrecondition`; this replaces
  79-U6b-3 and 79-U5c-5.
- **79-RB-3 (#15 device lifetime, amended):** the data plane serves one writable device plus a
  set of read-only ublk frontends per live attachment generation, added and torn down through
  three new root-only control-socket verbs (`attach-readonly`, `readonly-device-info`,
  `detach-readonly`); this amends issue #15's implemented device-lifetime contract and control
  grammar. ADR 0015 (node-wide shutdown authority) is untouched and needs no superseding ADR.
- **79-RB-4 (authorization of `attach-readonly`, the recommended answer):** identity-matched
  over the root-only socket against the live writable attachment's #15 identity, like
  `detach-device`; no fresh capability handoff at NodePublish, no token minted or persisted, no
  publish-time metadata round trip.
- **79-RB-5 (the ADR form, the recommended answer):** ADR 0022 carries the #15 device-lifetime
  amendment; #15's contract is not held to be ADR-level, and ADR 0015 needs no superseding ADR.
- **79-RB-6 (the key's form; unit RB2):** the readonly device key is exactly 32 lowercase hex
  characters (a UUIDv4's 16 bytes, hex, no dashes; `^[0-9a-f]{32}$`), the design's "bounded
  lowercase hex" made exact. The owner record and `attach-readonly` refuse any other form.
- **79-RB-7 (busy read-only devices; unit RB1):** a read-only device that is starting or
  stopping makes `attach-readonly` for its key and `readonly-device-info` reply `error: VOLUME:
  read-only device is starting` / `is stopping` (the contract's `error: …`) instead of waiting
  or answering `ok none`: the device may still exist. The plugin fails closed and retries.
- **79-RB-8 (what a read-only device is served over; unit RB1):** only a normal-purpose,
  running writable attachment; a private-initialization attachment answers `no writable
  attachment to serve read-only`. Past 64 read-only devices an attachment answers `limit: 64
  read-only devices on this attachment`.
- **79-RB-9 (copy mode; unit RB1):** read-only devices always run in copy mode, where the
  handler refuses every non-read with `-EPERM`; the zero-copy handler serves writable devices
  only. Before exposure the daemon requires the kernel's `ublkbN/ro` to read 1.
- **79-RB-10 (a control route; unit RB1):** the daemon starts read-only requests on their own
  control thread, so they never wait behind a writable attach's metadata phase; writable
  attaches still go through the main loop. Lock order: registry, attachment entry, read-only
  device, engine.
- **79-RB-11 (the volume's size in the R5 check; unit RB3):** "the volume's" size and logical
  block size are sampled from the stage's held writable device (`pin.blockState()`); the live
  read-only device must equal both that and its record. A `readonly-device-info` reply with a
  leading zero is refused (the daemon never sends one).
- **79-RB-12 (finding a recorded device again; unit RB4):** only an `intent` record is resumed by
  its key (`attach-readonly` again). A `created` record, on resume or ready retry, finds its
  device by the recorded number (`/sys/dev/block/MAJ:MIN`, then the pinned number and the full
  R5 check), never by asking the daemon to create by key: that could serve a new device behind
  an existing bind (R8) and would find the device by key rather than by its recorded identity
  (R9). A `created` device that vanished while the attachment lives keeps its preparing record
  refusing until unpublish, or a sibling publication or unstage retires it.
- **79-RB-13 (resumable, narrowed; unit RB4):** a record resumes only if it is preparing, of this
  boot, holds a device record, has nothing mounted, and belongs to the stage's operation and the
  same request; anything else retires as before.
- **79-RB-14 (check before record; unit RB4):** the R5 check runs on the candidate device before
  `created` is written, so the record holds exactly what was checked; a failed check leaves
  `intent`, and the retry is idempotent by key. R5 runs again after the bind; a failure rolls
  the bind back (FailedPrecondition).
- **79-RB-15 (codes outside the named messages; unit RB4):** a key collision or a failed key
  generation is Internal; a teardown whose verification fails is Unavailable with state
  retained; a busy reply during teardown (79-RB-7) counts as deferred.
- **79-RB-16 (the root tests' crashes and host; unit RB5):** the root tests' "plugin killed"
  crashes are failures injected at each boundary through the lifecycle's seams, then a restart
  from the durable store, with the kernel, daemon and mounts keeping their state, as the unit
  tests do; killing a separate plugin process at an exact boundary would need hooks in the
  plugin. `make csi-mount-test` now runs a local `flaminio-io` with its own in-process metadata
  service, so it needs a physical host (the daemon's clock admission refuses virtualized ones,
  ADR 0020) and loads `ublk_drv`; the readonly tests fail rather than skip elsewhere.
- **79-RB-17 (the lab reader's readOnly claim; found in the lab run):** kubelet v1.35.0 sends a
  readonly block NodePublish only for the Pod's own readOnly claim: `getReadOnlyFromSpec`
  (`pkg/volume/csi/csi_util.go`) returns the volume spec's ReadOnly and ignores the PV's
  `spec.csi.readOnly`, and a ReadOnlyMany PV maps to the multi-node reader mode this driver
  refuses. The lab run with a readOnly PV and a writable claim got a writable publication (no
  `readonly`, `SINGLE_NODE_MULTI_WRITER`), so the plugin rightly bound the volume device, and the
  reader's `blockdev --getro` check failed. The reader's claim is now readOnly; kubelet then
  also grants the container read-only device access, so the lab step shows the publication's
  device is read-only (`--getro`), and the kernel's own write refusal stays the root tests' to
  show.
