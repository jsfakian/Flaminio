# Replication protocol (phase 1)

The rules that keep a replicated volume consistent through replica failures, target failover,
partitions and metadata outages. This refines ARCHITECTURE §8 into something precise enough to
implement and to check by simulation. The reference implementation is the crate
`dataplane/crates/flaminio-repl`. It has no I/O, and its simulator checks the replication rules
below ([§9](#9-how-it-is-checked)). Metadata response acquisition is also checked against
both KV backends ([§2](#2-metadata-transitions)).

## 1. Actors and state

| Actor | Durable state | Volatile state |
|---|---|---|
| **Metadata service** (linearizable; etcd) | Identity mode (`LEGACY`, `ENROLLING`, `ACTIVE`). Per node: observed store UUID and service-owned lifetime generation. Per volume: `epoch`, target node, `minInSyncReplicas`, first epoch, and for a proven first-epoch-0 volume its signed legacy incarnation. Per chunk: exact `ReplicaRef`s (`node` and disk UUID), ISR refs, `isr_ver`, and unconsumed initial-pending refs | — |
| **Replica** (one per node that holds chunk replicas) | Opened superblock disk UUID. Per volume: `fenced_epoch`. Per chunk: block contents | Per volume: the current identity session and the resync filters (§7). Per chunk: the **uncertain set** (§6) |
| **Target** (one per attached volume) | None | Epoch, cached placement and ISR as exact refs, sessions bound to those refs, in-flight writes, lease confirmations |

A **ReplicaRef** is the pair `(node, disk UUID)`. Format writes a new random UUID into the
superblock; the node reports the UUID of the store it actually opened. The metadata service
owns the lifetime generation: a UUID change or enrollment advances it, while an address, label
or process restart keeps it. Registration never rewrites earned membership. Only the exact
store that earned a replica may count as that member for a read, repair or resync source, a
lease confirmation or a write acknowledgement. A reusable node name is not replica identity.

Ordinary mutations, Attach and replica sessions require identity mode `ACTIVE`. A new or
existing database starts in `LEGACY`. Enrollment is administrator maintenance. Snapshot
and root identity profiles are not implemented: requesting them refuses before allocation.
#51 catch-up, #58 roots and #72 capacity accounting are not
implemented here.

Write versions are `(epoch, seq)`. `seq` restarts at 0 in each epoch and increases with every
write the target sends.

Every operation covers an **extent**: a run of blocks within one chunk. A request that spans
chunks is split at chunk boundaries. Locks, uncertain sets, dirty sets and resync filters are
sets of extents. Rules below that speak of "a block" apply to every block of an extent.

## 2. Metadata transitions

Two kinds of transition decide who may write and which replicas are in sync: `Attach` and
`ChangeIsr`. A few more record whether a client holds the volume, and give a volume without one a
target for maintenance (below). Each request is atomic; an ISR request changes only the chunks it
names, not the whole volume.

- **`Attach(volume, node)`:** `epoch += 1`, target := node. Returns the new epoch, placement and
  ISR. Called by the failover controller, or for a first attach. The volume is then **held**.
- **`ChangeIsr(volume, epoch, [(chunk, expected_isr_ver, new_isr)])`:** applied only if
  - the request names 1–64 distinct chunks,
  - `epoch` equals the volume's current epoch,
  - every `expected_isr_ver` matches,
  - every `new_isr` is a subset of the chunk's replicas, and
  - every `new_isr` has at least `minInSyncReplicas` members.

  Each changed chunk gets `isr_ver += 1`. Otherwise nothing changes, and the reply carries the
  current epoch and chunk state. A target that sees a higher epoch has been **deposed**.

A retried `ChangeIsr` whose earlier attempt was applied gets a version mismatch. The target
then compares the ISR in the reply with the one it proposed.

**Held, and maintenance** (docs/issues/17). The volume's record says whether a client's attach stands:
the volume is held from a client's attach until its unhold. A maintenance target is the target of a
volume that is not held: it has no device and takes no client I/O, and carries out the volume's
moves (§7). Each row is one conditional write of the volume's header; none changes a chunk.

| Transition | Applies when | Effect |
|---|---|---|
| `Attach`: a client's | always | `epoch += 1`, target := node, held |
| the same, repeated by a publish | always | nothing if the volume is held and node is its target; else as `Attach` |
| the same, by the node's agent for its own target | target = node | `epoch += 1`, held |
| `UnholdVolume`: a client's attach on node has ended | target = node, held, no first format in progress | not held |
| `AttachMaintenance`: the drain's | not held | `epoch += 1`, target := node, under maintenance |
| `StartMaintenance`: the maintenance node's | under maintenance, target = node | `epoch += 1`, and the token |
| `EndMaintenance`: the maintenance node's | under maintenance, target = node, same epoch | not held |

- **A client wins.** Its attach is applied whatever the record says, and deposes a maintenance target
  as any older one. A maintenance attach is applied only while the volume is not held, so it never
  takes a volume from a client.
- **An unhold fences nothing** and stops no target. One that names another node than the target
  changes nothing.
- **A record without the mark** that names a target is held: a volume attached before this rule
  existed stays its client's until it is unheld. A volume never attached is not held.
- **What cannot be undone needs a held volume:** a node's agent can reserve a volume's first format, or
  settle its unknown use, only while a client holds it.
- The rule serves clients, not safety: every one of these targets is fenced by the next epoch (§3).

**Growth** (docs/issues/70). `ExpandVolume` appends whole chunks to a volume, in steps of one
conditional write each, and nothing shrinks a volume. A step changes no epoch, and no placement, ISR
or version of an earlier chunk.

- **The attached size** is the committed size that a target read at its attach, and it serves that
  size until it ends. A view of its epoch may have more chunks: the target applies it to the chunks
  it attached with, so their ISR changes and moves go on, and ignores the others. The next attach
  serves them, after the usual fencing and reconciliation (§3, §6).
- **The new copies are initial ones** (§3), all pending, under an operation of the step's own. The
  chunk serves once every one of them is earned. Until then its ISR does not change and its replicas
  do not move.
- **A volume without a recorded first epoch does not grow:** a replica could not tell an initial copy
  from one that an earlier volume of the name left.
- **A replica's known size** of a volume that it holds chunks of rises only with a Hello that its
  fence accepts and whose size is at most the volume's committed one, once the chunks and the fence of
  that session are durable. The grant's proof states the committed size (§3): a target's word is not
  enough, as a false size would refuse every honest target after it. After a restart the known size is
  the largest that its chunks recorded; a chunk outside its own recorded size makes the volume
  unsupported there. A smaller size is refused, unless the Hello is below the
  fence: that one gets `Stale`, whatever its size, and changes no size, chunk or fence. Another chunk
  size is refused at any epoch, below the fence too (`volume exists here`).
- **A replica without room** for the chunks that a session's grant would create refuses the session
  (`slots`) before any cleanup, fence or creation. Slots that the cleanup would free count as free. To
  the target it is a member that does not answer. A target whose own node refuses for that still
  completes its attach, without a local session, and goes on trying that node.

Metadata responses preserve a coherent read point for their header and chunk records:

- `GetVolume` validates the header's modification revision before and after one atomic
  chunk-prefix snapshot. A changed revision retries within the request's bounded context;
  chunk corruption is classified only after the header is validated.
- `Attach` pins response construction and token claims to the exact revision returned by its
  successful conditional commit. A superseded or unpublished pin returns `Aborted`. Every
  error after a known commit reports the committed volume, epoch and revision while preserving
  backend or context status. A failed response can therefore leave an already committed epoch.
- `ChangeIsr` reads its header and named chunks in one atomic read set, including refusal
  replies. Successful conditional-write replies describe the commit point. Duplicate indices
  retain their existing policy refusal and repeated response positions in request order.

Later operations can supersede any returned view; ordinary epoch/session fencing still
applies. Both KV backends' deterministic service tests check these response-snapshot rules.
They introduce no metadata-service round trip on the steady-state I/O path.

The target sends at most one change request at a time and selects pending chunks cyclically,
so recovery of a volume with more than 64 chunks progresses through several transactions.
Changes deferred to a later request retain their pending membership and write requirements:
an omitted shrink is not committed, and a pending joiner still counts where the protocol
requires it. A lost or refused reply is recovered from authoritative metadata; a reply from
an expired request or an earlier target instance cannot answer a later batch.

## 3. Sessions and fencing

A target talks to each replica over a **session**: one ordered connection, opened by
`HelloIdentity`. Session numbers increase within an epoch. The chunk set is captured by the
target when it sends Hello and travels with that request. The reply has a row for each of them that
the replica holds; one without a row gets nothing from the reply, and the session opens all the
same. Every identity session requires mutual TLS and exact ALPN
`flaminio-repl/4`. Legacy `Hello` / `Fenced` frames are refused. The synthetic local Hello uses
the same bootstrap.

`HelloIdentity` names the volume, first epoch, epoch, session, expected receiver store UUID and
lifetime generation, token, geometry and captured chunks. Ordinary sessions use profile 0 and
FLCTv2 with a positive first epoch. A proven first-epoch-0 volume uses profile 3 and FLCTv3
with the enrolled nonzero legacy incarnation. Profiles 1, 2 and 4 refuse. The local Hello
selects the profile from the volume's first epoch.

- **On `HelloIdentity`**, the replica first checks that the expected store UUID and generation
  match the opened store. It then obtains a complete current metadata grant for the token,
  first epoch, epoch, exact ref and each chunk's role before any cleanup, fence or create.
  A missing or changed identity, an unsupported profile, an incomplete grant or a metadata
  outage refuses the session. A higher durable fence still answers `Stale`.
  - The finished grant's proof states the volume's **committed size and chunk size**, of the header
    that the finish found unchanged. A Hello with a larger size or another chunk size is refused
    (`size`) before any cleanup, fence or create; a smaller size is a target attached before a growth.
    0, from an older metadata service, is not checked.
  - A **MEMBER** grant never creates a missing chunk.
  - A chunk whose record does not name this store has a row of its own in the grant,
    **ROLE_NOT_HELD** (docs/issues/13): the replica creates nothing for it and reports no row,
    even if a copy is still on its disk, and the session's other chunks open as usual.
  - Only an **INITIAL**, **MOVE_DEST** or **REPLACEMENT_DEST** grant may create an empty
    destination chunk. INITIAL is consumable per exact chunk and ref: after the create and
    fence are durable, metadata completion consumes that pending authority, and a new Hello
    must obtain MEMBER before the copy can acknowledge, source or confirm a lease. Consumed
    INITIAL never recreates an absent earned chunk. A completion names one operation and at most
    32 chunks, and a grown volume may have pending copies of several operations (§2): the replica
    sends a request for each run of chunks with the same one, in turn, before the new Hello.
  - A proven first-epoch-0 volume never deletes its preserved chunks.
  - After authorization, a positive-incarnation session may delete earlier-incarnation chunks,
    then durably sets `fenced_epoch := epoch`. The checked fence must be durable before the
    session is Ready. The replica then replies `FencedIdentity` with its actual store UUID and
    generation and the uncertain set of every chunk that it holds, but those granted ROLE_NOT_HELD.
  - Newly created authorized chunks have explicit empty rows; retained copies that the Hello did
    not name may appear as extra rows. An empty MEMBER row is not trusted as earned data.
- **A later move, replacement or role change** closes the old session. The target sends a new
  Hello; there is no in-place grant extension. `BeginResync` on a session opened before that
  change is refused.
- **A Hello whose grant changed meanwhile** (`grant_changed`: the volume's membership moved while
  the replica read the grant, which the target's own next change does) is sent again at once. So
  is one that completed the node's initial copies (`initial_complete_reopen`). Both together are
  sent again at most 4 times until a session opens. `Stale` deposes the target; any other refusal
  waits for the request timeout, which fails the member.
- **Before accepting a Hello reply**, the target validates the complete `FencedIdentity`
  report: the actual store UUID and generation match the session, sorted unique in-range chunk
  IDs, bounded counts and checked ordered nonoverlapping
  extents within chunk geometry. A non-Fenced or malformed reply grants no session, lease,
  first-fence or ready facts. A chunk that the Hello named and the reply leaves out is no error:
  it is not taken as fenced there, so the target waits for that member as for one that does not
  answer (§6), and if the member was in the chunk's ISR the target logs it, once a reply. `Stale` still deposes first. Both local and remote reply paths
  use this validation. The Fenced codec checks counts, shape and body size before
  allocation/send; an encoding refusal writes no bytes.
- **A volume created again** (docs/issues/30): its token carries its first epoch, above every
  epoch an earlier volume of the name reached. After the grant authorizes the session, and
  before the fence check, a positive-incarnation replica deletes every chunk of the name fenced
  below the first epoch, durably, in one commit per journal batch (one in practice); a crash
  between batches leaves the rest, still below the first epoch, for the next Hello. It then
  forgets the volume's fence and sessions if they were only those chunks'. What it deletes is
  an earlier volume's: every chunk and fence a volume's own sessions make is at one of its
  epochs, above its first epoch. So the new volume neither adopts the earlier one's data nor is
  deposed by its fences, and the earlier volume's sessions there end. A proven first-epoch-0
  volume skips this delete.
- **Every other request** carries `(epoch, session)`:
  - `epoch < fenced_epoch` gets `Stale`;
  - any other session that is not the current one is **dropped** without effect;
  - a chunk of the session that the replica has none to serve from, as its role is ROLE_NOT_HELD
    or its copy was deleted since, gets **`NotHeld`** (below).

  So a message delayed on an old connection can never act after a new session has started.
  A Write's version and optional prune, and a Settle's bound, must also carry that session's
  epoch; a foreign-epoch field drops the request before uncertainty changes. A same-epoch
  bound remains the target's existing claim about completed writes.
- **`NotHeld`** (docs/issues/13) tells a target that missed the commit of its own drop: the
  answer was lost, and the copy is deleted.
  - *The replica* reads the chunk's record from the metadata service, one read at a time, and
    answers with it, if it does not name this store. If the read fails or the record names the
    store, the request is dropped. Nothing about deleted copies is remembered.
  - *The target* adopts the record only if it equals a change that this target proposed and that is
    still open, epoch and version included, and that drops the sender and no other ISR member. So a
    node that lies can only have itself dropped. At most 4 open proposals a chunk are kept.
  - *An adopted drop is provisional,* since the sender may have quoted it before it was committed.
    The target goes on without the sender, but sends the same drop again, in a request of its own,
    before any other change of the chunk, until the metadata service's answer or view settles it.
    Until then, a join that was under way stays pending, and members that another open drop leaves out
    are not read. If another change was committed at that version, or the drop is refused at the old
    one, the target is deposed, and the volume attaches again.
  - *Any other `NotHeld`* fails the session, except one from a store that the target's view no
    longer names: that only fails the request, whose work goes to another member.
- **On timeout**, the target treats a request as failed, closes that session, and opens a new
  one with a new number later. Replies on a closed session are ignored.
- **One target per epoch, for its whole life.** Session numbers are the target's own
  (volatile) counter, so a target that restarts, even on the same node, must not reuse its
  epoch. A new process would number its sessions from 1 again: a replica would drop them as
  older than the last one seen, and if numbers collided, it could take messages of the dead
  process's sessions as the new one's. Every target start therefore comes with a new epoch
  from the metadata service. When the node is already the target, its agent may ask for one
  itself (`Attach` with `only_if_target`); otherwise the CSI controller or the failover
  controller attaches it.

## 4. Writes

1. A write locks its block (range lock). Reads of the block wait too: two ISR members can
   briefly disagree while a write is in flight.
2. The target assigns `seq` and sends the write to the **write set**: the ISR plus the replicas
   being resynced (§7). Each write carries `acked_below`: every write with a lower `seq` is
   complete.
3. The write **completes** when every member of the target's *current* ISR has acknowledged it.
   Then the client gets its answer and the lock is released.
4. **If an ISR member fails** (timeout, closed session):
   - **if removing it keeps the ISR at or above the minimum,** the target proposes
     `ChangeIsr(ISR − r)`. Writes waiting for `r` complete only **after the change is committed**.
     This is what stops a stale replica from ever being chosen as a source after a failover;
   - **otherwise** the writes block. The target reopens a session to `r` and **resends every
     in-flight write that `r` has not acknowledged**. No write completed while `r` was away, so
     `r` is then complete again.
5. **`Stale` from any replica, or a higher epoch in a metadata reply,** deposes the target. It
   fails all its pending operations and stops.

## 5. Leases: who may serve reads

A target may return a read for a chunk only while **every member of the chunk's lease set**
has confirmed the target's epoch within the last `L`:

- **Lease set:** `ISR ∪ {replicas whose ISR expansion is in flight}`.
- **Confirmation:** a heartbeat or I/O reply to a request sent at local time `t` confirms until
  `t + L`.
- **Read check:** the lease is checked when the reply arrives.

Expansions count from the moment they are proposed. Shrinks count only once they are committed.
So the lease set always contains the ISR that the metadata service holds.

**Read sources.** Reads go only to ISR members **whose removal is not in flight**. A member
being removed may already be out of the metadata service's ISR, so a new target would not fence
it (§6). A removal the target takes back stays in flight for reads until a newer ISR version: the
request may still commit, so the target asks for the ISR as it is now until it learns of one. Under this rule, an old target only ever reads from members of the
metadata service's current ISR.

**Failed local reads** (`Target::on_read_failed`, docs/issues/5). The data plane reads the local
replica's store itself, so a local read can fail with no reply: a device read error, or a
checksum mismatch. The data plane then reports the failure at once.
- **The read is sent again** to another read source, ahead of the reads queued after it.
- **The local replica stays a member**, and its session stays open. Only that read avoids it.
- **If the chunk has no other ISR member**, members being removed not counted, the read goes
  back to the local replica once more. If it fails there again, it ends as unreadable, and the
  client gets an I/O error.
- **If its other members exist but none can be used yet**, the read waits for one, like any
  queued read.
- **Nothing else changes.** No data or membership changes, and the lease and read-source
  rules apply to the read again, so a failed local read cannot affect linearizability. Only
  client reads fail over this way. A remote replica whose read fails still gets no reply,
  and the request timeout handles it.

### Fast reads

Most reads are served by the target's own node from its local replica. The fast path admits
such a read at once, instead of putting it through the target's queue. The data plane then
reads the store itself, with no message to the local replica. The read is linearized while the
three conditions below all held.

1. **Admission** (`Target::try_fast_read`). The same rules as the queue, checked at once:
   - the chunk is serving;
   - the local replica is a usable ISR member: in the ISR, not being removed, its session open;
   - the lease holds;
   - no operation in flight holds an overlapping lock, and no client operation waits on an
     overlapping extent ahead of it.

   The read takes its blocks' lock. Then the local replica's own rules admit it on the target's
   session: fencing above all.
2. **The device read**, some time later.
3. **Completion** (`Target::finish_fast_read`). The data counts only if all of these hold:
   - the lease still holds;
   - the local replica stayed a usable ISR member on the same session throughout: a counter of
     the local node's departures from the ISR must be unchanged;
   - **the local replica is still fenced at the read's epoch.**

   Otherwise the read goes through the queue.

Why the last two conditions (both found by the simulator, finding 9):
- **Membership.** A move can drop the local replica and add it back during a slow device read.
  The chunk is then recreated empty and refilled by a resync. The lease, which covers the
  current ISR, still holds, but the replica's data is not the ISR's.
- **Fencing.** A newer target that fences *every* ISR member needs no takeover wait (§6). It can
  write to the local replica while an old target's read, admitted before the fence, is still
  under way. The old target's lease, from earlier confirmations, still holds. A newer target
  writes only to replicas it has fenced, so "still fenced at our epoch after the read" rules
  this out.

  The slow path is safe here because the replica checks fencing at the moment it reads. The
  data plane's earlier direct local reads admitted first and read later, and so shared this
  flaw. They now answer `Stale` if the replica was fenced meanwhile.

## 6. Failover: fencing and reconciliation

A new target starts from `Attach`, which bumps the epoch. For each chunk:

1. **Fence.** Send `HelloIdentity` to every replica. Each Ready reply fences that exact store
   and returns its **uncertain set**: blocks written in the replica's recent window, meaning
   writes that might not have completed. The window is defined below. A replica whose opened
   UUID is not the earned ref cannot fence as that member: the old membership stays named and
   unavailable. The current target may remove it from the ISR only where the existing minimum
   permits; otherwise it waits. A lost ref is never a read, repair or resync source, and its
   delayed acknowledgements or lease confirmations do not transfer to a new UUID.
2. **Wait for the ISR to be fenced.** The chunk may serve I/O only when **every ISR member is
   fenced**. If some ISR members do not answer, the target waits
   `ceil((L + E) × (1 + ρ)) + E` (E = 3 µs) from the first fence of an ISR member, then removes the silent ones with `ChangeIsr` (if the ISR stays at
   or above the minimum; otherwise it keeps waiting). Why the wait is needed:
   - Until every ISR member is fenced, the old target may still hold a valid lease. It can then
     read from an unfenced member.
   - If the new target served reads earlier, the two could return different outcomes for the
     same unfinished write.
   - After the wait, the old lease has expired, because it needed the fenced member's
     confirmation.
3. **Reconcile.** For every extent in the union of the ISR members' uncertain sets, send
   `Digest{chunk, ext}` to every ISR member, in pieces of up to 65 536 blocks (digests carry
   no data, so one covers a default chunk). Each reply is one CRC-32C per block, of what a
   read returns: an unwritten block reads as zeros, so replicas compare by content whatever
   their layout (the simulator uses the block's value). Repair only the blocks
   whose digests disagree: pick one ISR member as the **authority**, read its value and write
   it to the whole ISR as an ordinary write of the new epoch. When those writes complete (or
   when every digest already matched), every ISR member agrees on every block. Blocks outside
   the union already agreed, because their last write completed.
   - Digests and repair read only from earned ISR stores. A blank or replaced store is not an
     authority: if every earned ISR store is lost, reads, writes, repair and resync refuse
     until that authority returns. There is no automatic promotion of an out-of-ISR or empty
     store, and no below-minimum exception.
   - A member removed from the ISR while reconciliation is still running may not have been
     compared. Its dirty set for the later resync is the whole chunk, not only writes in flight.
   - **Order** (docs/issues/11). The digests of chunks fenced together are queued from the
     lowest chunk up, ahead of earlier work. While a client operation waits on a chunk that does
     not serve yet, each free slot of the target's bulk work (4 in the data plane) goes first to
     the waited chunks' digests and repairs, in the order clients first waited on them, with at
     most one resync item in flight beside them; with no chunk waited, the queue goes in its
     order. Client operations keep their submission order either way.
4. **Serve.** The chunk is ready.

**When no wait is needed.** If every ISR member answers, the chunk serves as soon as it is
reconciled. An older target can then neither read nor write:
- it reads only from members of the metadata service's ISR (§5), and every one of them now
  refuses it;
- it cannot complete writes, because every write needs the whole ISR to acknowledge.

**The uncertain set on a replica:**
- **Membership:** a write's extent enters the set, with the write's version `(e, s)`, before
  its store action. Failed or unanswered attempts stay covered until completion proof prunes
  them.
- **Pruning:** entries are pruned using the `acked_below` carried by writes. A write with
  `prune = (e, a)` removes entries older than `(e, a)`.
- **Reconciliation writes** carry no `prune`, so a target that dies mid-reconciliation leaves
  the old entries for the next one.
- **Settling.** Once a chunk is reconciled, the target sends every ISR member
  `Settle{below}`, with `below` the version of the chunk's oldest write in flight (nothing is in
  flight at that moment, so `below` is the next version). The replicas drop the entries below
  it. A replica joining the ISR gets the same.
  - The repairs themselves are entries too.
  - Without settling, the next target would reconcile everything again, until client writes
    happened to prune it.
- **Bounded retention.** Each volume has a 65,536-slot budget: one reserved slot per held
  chunk plus its retained precise write records. A shared arena reuses freed records across
  chunks; historical per-chunk allocation cannot accumulate. At full demand, a retained
  write coarsens only its chunk to a whole-chunk cover carrying the maximum full
  `(epoch, seq)` version it represents. Adding a chunk coarsens the lowest-numbered chunk
  holding records if needed; the added chunk starts empty. Other chunks remain unchanged.
- **Pruning a coarse cover** requires a current-session bound strictly greater than its
  maximum version. Later writes update that maximum, including repair writes without prune.
  Partial pruning keeps the whole cover. Once cleared, the chunk retains precise records
  again; the independent restart cover below can still require a whole-chunk report.
- **Representable reports.** Every held chunk has a row, even if empty. At most 65,536 rows
  and 65,536 aggregate extents give a Fenced body of `13 + 8*N + 8*T` bytes, at most
  1,048,589 within the unchanged 1,048,704-byte body limit. A held set above the budget, or an
  unsupported chunk index found at startup, quarantines that volume without deleting its
  data or changing durable fences. Other volumes can still serve. Runtime additions above
  the budget are refused before creating or fencing the named volume's chunks, after the
  existing earlier-incarnation cleanup.
- **The set is volatile.** After a restart, a replica fenced at epoch `f` reports **every block
  of its chunks** as uncertain:
  - it cannot tell which of its recent writes completed;
  - every write it applied had an epoch of at most `f`.

  That lasts until a write prunes, or a `Settle` arrives, with an epoch above `f`. Such a target
  has reconciled the chunk, so everything older is settled. The cost: a failover soon after a replica restart
  reconciles whole chunks. The data plane makes that cheaper by comparing digests first.

Coarsening also occurs during ordinary workloads. Writes prune only their own chunk, so idle
chunks retain their last in-flight window. At 256 MiB chunks and depth 128, a sequential fill
of a 128 GiB volume reaches the precise-record budget after 508 of its 512 chunks. A stalled
write can likewise hold the prune bound while writes elsewhere fill it. Each chunk written
while full is reconciled whole at the next takeover unless a later prune/Settle clears its
cover; other chunks retain precision. This changes recovery cost, never acknowledgement or
readiness rules. The budget is per volume, not an aggregate node memory or scheduling limit.

The target's existing reconciliation union retains spatial runs bounded by active volume
geometry: at most the sum of `ceil(blocks_per_chunk / 2)` nonadjacent runs. Repeated identical
reports add no history; a whole-chunk cover absorbs older runs. New report/required/chunk scans
are linear in their inputs, while insertion into the existing run map costs O(T log U + A),
with U retained runs and A absorbed runs. The replica report budget does not add a target-map
admission policy; aggregate resource work remains #75.

Upgrade producers and consumers together before new attach/provisioning: old producers can
omit just-created empty rows, which strict consumers refuse. Mixed-version rolling support
is not certified and has no missing-row fallback. A quarantined volume stays untouched until
the existing replica deletion for a metadata-deleted volume, or explicit operator cleanup and
restart. Geometry admission is the separate #80 contract; no automatic migration is implied.

## 7. Resync and rejoin

A replica outside the ISR rejoins in four steps. Rejoin is for the same earned store UUID.
A same-node disk with a different UUID is a replacement, not a dirty-set rejoin.

1. **`BeginResync{chunk}`** on the current identity session, and only for a chunk and role the
   session's grant allows. From then on, the replica remembers which blocks of the chunk it
   received live writes for (the *resync filter*), and the target adds it to the write set.
   A REJOIN grant never creates a missing chunk.
2. **Copy.** For each block to copy, read it from an ISR member and send `Copy{block, value}`.
   The replica **skips a copy for any block in its filter**, because the live write is newer.
   Copies take **no lock**, so a resync never stalls client I/O. The filter is what keeps a copy
   read before a live write from landing after it.
3. **Propose.** Propose `ChangeIsr(ISR + r)` only when:
   - every copy is acknowledged;
   - **`r` has acknowledged every live write sent to it**, including writes that have already
     completed on the ISR without `r`;
   - every write in flight on the chunk has reached `r`.

   `r` joins the lease set and the write quorum at once.
4. **Join.** On commit, `r` is an ISR member.

**Writes in flight at `BeginResync`** are replayed to `r` after its BeginResync acknowledgement,
before snapshot work is queued. Even a member that acknowledged a write earlier needs this
fresh replay, because BeginResync installed a new filter. Earlier same-chunk Write request
correlations are retired so an old acknowledgement cannot satisfy the new round's receipt.
Replay extents enter the resync's live set, and its unacknowledged receipts survive normal
client-write completion until fresh acknowledgement or resync abort.

An ordered source session alone is insufficient: a request can be dropped without closing
the stream, so a later source read can return the older value before that write is admitted
on retry. Replay and independent receipts prevent a stale copy from joining after the client
write leaves the target's active-write map. The same rule covers the real copier's direct
source reads (ARCHITECTURE §11.4).

**Which blocks to copy:**
- **If this target removed `r` itself:** the blocks of writes in flight to `r` at the removal,
  plus every block written since then.
- **Otherwise:** every block of the chunk.
- **Skipping unwritten ranges (follow-ups §3):** the target first sends `Mapped{chunk, ext}` to
  a source ISR member, in pieces of at most 65 536 blocks so that each reply fits a frame. It
  waits for every piece, copies only the mapped sub-extents, and sends `Discard` to `r` for
  the holes so stale data does not survive. Writes that land while Mapped is in flight are
  force-copied. Digests (§6) further skip blocks that already match.

**Bulk work is bounded.** Repairs (§6) and resync copies share each replica's ordered session
with client writes and heartbeats. A target therefore keeps at most a few of them in flight (4
by default, each at most `max_io` blocks). Unbounded, a resync queues so much data ahead of
the heartbeats that their requests time out. The session then fails, the resync aborts, and it
starts over: a livelock. That happened in the lab, not in the first simulator (§10).

A failure of `r` during resync aborts it, with no metadata change. The target keeps its dirty
set and tries again later.

### Moves (drain)

Draining a node moves its chunk replicas elsewhere, one chunk at a time, while the volume
serves I/O.
- **Drain mark and admission.** Marking a node draining advances the shared placement gate and
  assigns a drain generation (the marker's modification revision). Create and `MoveReplica`
  claims compare that gate; a currently draining destination is refused
  (`destination "…" is draining`). Earlier creating reservations keep their
  `admission_generation` and may finish publishing. `CheckDrain` accounts for those reservations,
  chunk replicas and incoming `moving.to`, then validates the same generation before completion
  (docs/issues/78).
- **An administrator only requests a move.** `MoveReplica{chunk, from, to}` records
  `moving = (from, to)` on the chunk. It is refused unless `from` holds a replica, `to` does
  not and has no released copy of it left to delete, no move is pending, the chunk has room for one
  more release (below), and `to` is neither draining, failed nor forgotten. A refusal says why. It changes neither the replica set nor the
  ISR, and bumps no version.
- **The request keeps the volume's failure domain** (docs/issues/18). Under `strict`, it is refused
  when `to` shares a domain at the volume's level with a replica that stays (every one but `from`),
  or, at `rack` or `zone`, when `to` or a replica that stays has no label there. The decision is on
  the node records as read, and the move is recorded only if they, the chunk and the header are
  unchanged. A `bestEffort` volume's move is not refused: the drain prefers the higher level. This
  is the only check: `ChangeIsr` carries out recorded moves and never looks at domains, so a move
  recorded before a label changed completes.
- **The target carries it out, under its epoch,** with conditional `ChangeIsr` requests (§2),
  which may now also change the replica set. It polls its volume (`refresh`, 2 s) to learn of
  requests; the poll has its own slot, so an ISR change never waits behind it.
  1. **Add.** The new replica set is the old one plus `to`; the ISR is unchanged. `to` is now a
     replica outside the ISR. After the move is recorded, the target opens a new Hello whose
     grant names `to` as `MOVE_DEST`. The ordinary resync (above) copies the whole chunk to it
     (a granted `BeginResync` for a chunk it does not hold makes it create the chunk, empty)
     and joins it.
  2. **Drop.** Once `to` is in the ISR, the new replica set is the old one minus `from`, and the
     new ISR excludes `from`. The metadata service refuses a drop whose new ISR lacks `to`, and
     clears `moving` when it applies one.
- **Keeping the ISR minimum.** A drop goes only while the ISR without `from` (and without
  members being removed) stays at the minimum. When any committed change shrinks the ISR, the
  target trims its pending removals to what the minimum allows; writes then wait for those
  members (§4).
- **Reads and writes during a drop.** Until the drop commits, `from` is an ordinary ISR member:
  every write still needs its acknowledgement.
- **An emitted source removal retires it from reads.** The target keeps source/expected-version
  evidence independently of mutable proposal state. Timeouts, local cancellation and an
  equal-version refresh cannot make it readable again; a strictly newer authoritative version
  resolves the old conditional update. Pending read receipts are retired/requeued, local fast
  reads lose their generation, and affected snapshot-source work aborts safely.
- **After the drop**, nothing depends on `from`'s copy. The simulator deletes it at that
  moment, so a move that dropped its source too early loses data visibly.
- **A target that dies mid-move** leaves the request in place: the next target finds `to`
  either still outside the replica set, or outside the ISR (it resyncs it in full), or in the
  ISR (it drops `from`).

A move needs a running target. For a volume that no client holds, the drain asks for a maintenance
target (§2), on a node that has a replica of the volume or is the destination of one of its moves. The
node starts it under a new epoch, only while a move is pending, and ends it once none is. It fences,
reconciles, resyncs and moves by the rules above. If a client attaches meanwhile, the client's target
finds the move half done, as after any target that died. A held volume is left to its client's target:
if none runs, its moves wait.

### Moves off a failed node

The metadata service records a state for each data node: active, missing or failed (docs/issues/45,
[ADR 0024](adr/0024-node-failure-requests-ordinary-moves-by-an-outage-aware-wait.md)). **A state says
where replicas should be, never which data is good.** No ISR, version, minimum, replica set or fence
changes because of it, no target is deposed, and no session, read, write or lease looks at it. So a
node declared failed by mistake costs copies, never a write.

While the policy is on, the rebuild requests, for each replica on a failed node, the move that a drain
would request, and a maintenance target for a volume that no client holds. Chunks with the fewest in-sync
members on active nodes go first. The rules above carry the moves out unchanged:
- **The source may be down.** The resync copies from an ISR member. A source that is down has left
  the ISR, or leaves it at the drop.
- **At the ISR minimum,** a running target still moves a chunk off a member that is down: a write that
  waits for that member is replayed to the joiner, and completes with the drop. A new target cannot begin
  with fewer ISR members than the minimum on alive nodes: it stays in fencing (§6). So for such a chunk
  of a volume that is not held, the rebuild asks nothing.
- **A failed node that comes back** opens its sessions as any node. Outside an ISR it is resynced, inside
  one it answers again, and its pending moves go on and drop it. It stays failed, so it takes no new
  replica, until an administrator admits it.
- **What blocks a move:** no destination, two unconfirmed releases, a held volume whose target's node is
  down, no node for a maintenance target, the minimum as above, or a pending move whose destination is
  missing or failed. No move is withdrawn. Other volumes go on, but one that is not held gets no
  maintenance target while a pending move of its own is of the last two kinds.

### Replacement

Metadata `ReplaceReplicaStore` may record a same-node store replacement only after the old ref
is already out of the ISR by a committed ordinary shrink, with an unchanged current target,
epoch and chunk version, the currently observed new ref and lifetime, no conflicting move, and
at least one surviving earned ISR source. The destination stays ineligible as a source until
reconstruction and join. The identity simulator reconstructs the whole current chunk, including
holes and live writes; a dirty-only reconstruction is a caught mutation. Snapshot-stage and
root reconstruction are not implemented and refuse with those profiles. After ordinary ISR
removal the current target calls `ReplaceReplicaStore`, reconstructs the complete current
chunk, rechecks that frontier and joins the new ref before dropping the old one.

- **One implementation.** `flaminio-repl/src/replacement.rs` holds these rules. The node engine
  and the simulator run the same code.
- **Withheld chunks.** From the loss of a store until a chunk's replacement begins, its node's new
  store is left out of that chunk's sessions, and serves the node's others. For that chunk the
  node has failed, whatever its session: it is not fenced, confirms no lease, serves no read, and
  leaves the ISR as soon as the minimum allows, before a member that is only unreachable: the
  target never asks for an ISR of lost stores alone. A takeover's removals are decided anew at
  each pass until one commits, as a fenced member may lose its store meanwhile. So a chunk that
  cannot be replaced holds up no other, and an empty store never passes for a member. Once a
  replacement has begun, only its new store will do: the old one, put back, is left out too.
- **Initial copies pending.** The service refuses every ISR change of such a chunk, and with it
  the whole request, so the target leaves the chunk out of its requests.
- **A join of a store lost since** is given up: the target makes the same change without it. Only
  the new version ends the join, as the request that named the store may still be applied.
- **A refused request** is made again after the next refresh, and the chunks after it go first. A
  chunk whose two release slots are full is not asked for.
- **Every copy is full unless its store earned the data.** Dirty sets belong to the store that
  missed the writes. A store that is not in the ISR, and was not removed from it by this target,
  is copied in full, whatever its grant calls it.
- **A lost destination.** If the new store is lost too before it joins, the request stays
  pending: there is no way to cancel it. `flaminio-meta stores` reports the chunk.

### Released copies

A drop leaves the old copy on its disk, and records its store in the chunk's `released_refs`,
which holds two. Every 30 s a node lists the chunks its store was released from, deletes those
copies, and confirms them. A confirmation names the revision of each chunk's record in that
listing, with the exact store, its generation and the volume's first epoch. One listed before a
later change to the chunk is refused, so a copy that was placed there
again is never confirmed away. A chunk with two unconfirmed releases cannot move or be replaced
again until one is confirmed.

A node keeps no fence for a volume of which it deleted the last copy. An older target is refused there all the same:
every session needs a grant, and the metadata service grants none for an epoch that is not the volume's.

A target that missed the commit of its own drop learns of it from the node that deleted the copy
(`NotHeld`, §3).

A store that is gone never confirms. For a node gone for good, an administrator's `ForgetNode` clears the releases and
tombstone rows of all its stores, and marks the node: no later move, placement or registration names it
(docs/issues/13). It is refused unless the node is failed and not alive (docs/issues/45).

## 8. Timing assumptions

- **Delays:** none are bounded. Messages may be delayed arbitrarily or lost with their
  connection.
- **Clocks:** the qualified physical-boottime-v1 profile bounds every pair's relative rate by
  `1 + ρ`, with L = 5 s, ρ = 100,000 ppm, absolute read error/resolution ≤ 1 µs and elapsed
  observation error E = 3 µs. The takeover bound is `ceil((L + E) × (1 + ρ)) + E`, or
  5,500,007 µs. No wall-clock synchronization. Root-owned operator attestation and observed
  physical provenance are required; software probes do not certify the rate or rollback claim.
- **Discontinuities:** fresh BOOTTIME samples authorize each admission and completion. Atomic
  daemon-wide quarantine forbids new success permits and sessions in the faulted generation,
  including queued callbacks, copied/zero-copy reads and buffered replies. Earlier permits may
  deliver after the fault. Restart requires an agent/admin new-epoch Attach signed over the
  new process challenge (FLCH); old standalone tokens do not restart a target. Durable fences,
  ISR/reconciliation gates and unresolved writes remain authoritative.
- **Excluded events:** current unqualified VMs, live migration and running memory/disk rollback.
  Supported process pauses and physical suspend are distinct from stopped/rolled-back virtual
  clocks. The latter can evade local detection and are prohibited. The 1 ms suspend-offset
  tolerance is an observation bound, never a clock-accuracy or lease-extension allowance.
  See [#83](issues/83/design.md) and [ADR 0020](adr/0020-admit-qualified-physical-clocks-and-quarantine-faults.md).
- **Liveness:** every node eventually comes back and partitions heal. Then all ISRs become full
  again.

## 9. How it is checked

The simulator (`flaminio-repl/src/sim/`) runs the three state machines on one thread, in event
order, from a seed. A seed reproduces a run exactly. Each run has two phases:

- **Chaos.** Each run picks:
  - its topology: 3–4 nodes, RF 2–3, `minInSyncReplicas` from 1 to RF, 1–2 chunks of 2–6
    blocks (3–8 chunks in the campaign with more chunks, where clients wait on chunks still
    reconciling, §6 step 3);
  - operations of 1–3 blocks, and repairs and copies of 1–3 blocks;
  - its timing: lease 2–6 s, clock rates up to 10% apart;
  - its client pace, and a read share of 50, 80 or 95%;
  - in half the runs, a share of 5 or 20% of the target's client reads from its own replica
    that fail during chaos, as failed local reads (§5). The final reads are never failed.

  Faults then arrive every few seconds:
  - crashes and restarts;
  - single-link partitions;
  - isolation of a whole node, half the time the target's node, so that the old target keeps
    serving its client;
  - random multi-link cuts;
  - slow links;
  - message delay spikes;
  - metadata outages.

  The failover controller attaches the volume elsewhere when its target is gone or cut off
  from the metadata service, after a detection delay of 0.1–10 s. It also fails over at random
  moments with the old target alive. In two thirds of the runs it also requests replica moves
  (§7), and the moved-away copies are deleted as soon as a drop commits. A campaign of its own adds
  unholds and maintenance attaches (§2) that name any node, whatever the record says, targets without
  a client, and moves for them to carry out. Another grows the volume by one or two chunks at a time,
  at most 4 times a run, beside moves and failovers (§2, growth). There, a replica creates its copies
  of the new chunks at the first Hello that names them, and once the faults stop, a volume that grew
  since its attach is attached again. That simulator has no pending copies, so it allows ISR changes
  of a new chunk that the service would refuse.
- **Settle and check.** Heal everything, wait until the current target has full ISRs and
  nothing in flight, read every block, and settle again.

**What each run checks:**

1. **Linearizability**, per block (Wing & Gong search). A write that never got an answer may
   take effect or not, but only before the first operation of a later epoch on that block
   completes. So an old, unacknowledged write can never resurface over newer data.
2. **Convergence:** every replica of every chunk holds identical blocks.
3. **Liveness:** every ISR is full, and every operation of the final target has completed.
4. **Conservative uncertainty:** an independent shadow retains exact accepted write
   extents/versions and the original prune/restart proof. Every report must cover all of its
   remaining records. It does not use the arena/coarse-marker algorithm as its oracle.
5. **Representation and authority:** retained state and allocation stay within the configured
   budget, and an injected invalid Fenced reply cannot change session, lease, first-fence or
   chunk-ready facts.
6. **Store identity**, in a separate ordinary identity simulator that drives the same bootstrap
   machine as the remote and local adapters: only the earned store UUID may source, acknowledge
   or confirm a lease; INITIAL is consumed only after durable create and fence; a MEMBER grant
   never recreates a missing chunk; replacement reconstructs the whole current range; an
   unsupported snapshot or root profile refuses before allocation. Snapshot-stage and root
   completeness are not claimed.

   Its replacement runs (`sim/replacement.rs`) also move and lose chunks, with each node's sweep of
   released copies as a listing that may be old when it deletes, and with a lookup that reads the
   volume's epoch and the chunk's record apart. In runs of their own, one node **forges** its answers:
   `NotHeld` with a record that no change made, of another epoch, of a proposal that is closed or
   that drops others, or with its own open drop before it is committed. What is checked: a target
   adopts only a record that was committed, or a drop of the sender that the sender itself quoted
   early; an early one ends as the drop made, or with the target deposed; no copy in use is deleted;
   and a forgotten node gets no chunk back. One risk is accepted: if another node is attached before an
   early drop is made, it may count the sender's copy, which may lack writes. From then on, that chunk's
   data is not checked in the run.

7. **Held volumes** (docs/issues/17), against the simulator's own record of who holds the volume: no
   maintenance attach, start or end is applied while a client holds it, and the metadata's word on
   held agrees with that record after every request.
8. **Node states** (docs/issues/45), in runs of their own on the identity simulator: nodes stop, are cut
   off, fail and are admitted, among moves off them and maintenance attaches. A failure or an admission
   leaves every chunk record and epoch as it was, and no move to a failed node is accepted.
9. **Growth** (docs/issues/70): a target that took a view of its epoch knows each chunk it attached with
   at least at the view's version, with its move. In the identity simulator, a volume that grew before
   its first attach, or twice between two attaches, has every initial copy earned in one session, and
   the next is Ready.

Small-budget campaigns use 8 or 16 slots so normal writes, repairs, partitions and restarts
exercise coarsening. Forged-epoch campaigns alter Write prunes and Settle bounds only during
chaos; a configured zero percentage consumes no random draws. The same principle applies to
invalid Fenced injection. After faults stop, ordinary liveness and final-history checks still
apply. Operation/allocation counters check actual bounds instead of wall-clock performance.

**Scripted scenarios** reproduce the two split-brain cases exactly, instead of waiting for a
seed to stumble on them:
- an old target cut off from everything but its local replica, still serving its client;
- a failover while an ISR removal is committed but its reply has not reached the old target.

**Mutation checks:** each rule has a test-only switch that breaks it, and a test asserts that
the simulator then fails. A failure must break linearizability, convergence, conservative
uncertainty, the uncertainty budget, invalid-reply authority or the adoption of views, and only on a seed that passes
with no switch on: a seed that fails clean is a bug, and fails the check at once. Other failures
(liveness) are passed over and counted. Bounded-uncertainty mutations deliberately drop a
coarse cover, prune it too early, exceed retention, accept a foreign epoch or accept an invalid
Fenced reply; their actual search results are recorded in the #86 implementation report.
Identity mutations use named clean witnesses rather than a seed search; each listed check
fails when its switch is on and passes with no switch. Historical first catches, searched
on 2026-11-04 (docs/issues/11):

| Broken rule | Caught by (first failing seed) | With 3–8 chunks |
|---|---|---|
| Acknowledge once a removal is proposed, not committed (§4) | seed 49 | |
| Accept requests from an old session (§3) | seed 40 | |
| No reconciliation after failover (§6) | seed 1 | seed 1 |
| Trust digests from a single ISR member (§6) | seed 1 | seed 1 |
| Reconciliation writes prune uncertain sets (§6) | seed 104 | |
| Settling before the repairs are done (§6) | seed 211 | seed 21 |
| No lease check on reads (§5) | seed 561, split-brain scenario | |
| No takeover wait (§6) | seed 75, split-brain scenario | |
| Reads from a member being removed (§5) | removal-in-flight scenario | |
| Joiner counts for leases and writes only once committed (§5, §7) | seed 49 | |
| Removed member's dirty set omits writes in flight (§7) | seed 7 | seed 7 |
| No resync filter on the replica (§7) | seed 163 | seed 335 |
| A move's destination joins the ISR without a resync (§7, moves) | seed 2 | seed 2 |
| A move drops its source before the destination is in the ISR (§7, moves) | seed 3 | |
| A dropped replica's acknowledgements still count once it is added back (§7, moves) | seed 1183196: a write must wait on one member across a drop and a re-add | |
| Fast reads without the lease check (§5, fast reads) | seed 561; split-brain scenario | |
| Fast reads without the membership check (§5, fast reads) | seed 18962 | |
| Fast reads without the fencing check at completion (§5, fast reads) | seed 103223: a slow device read must straddle a complete takeover |
| Earn INITIAL before durable create/fence (§3) | `catches_earn_before_initial_durable` |
| Reissue consumed INITIAL (§3) | `catches_reissue_consumed_initial` |
| Treat a new store UUID as the old member (§1, §6) | `catches_identity_alias` |
| Transfer an old acknowledgement or lease to a new ref (§6) | `catches_transfer_old_ack_lease` |
| Bootstrap from an old token (§3) | `catches_bootstrap_old_token` |
| Become Ready before the fence is durable (§3) | `catches_ready_before_fence` |
| `BeginResync` without a grant (§7) | `catches_begin_without_grant` |
| Accept a cancelled grant (§3) | `catches_accept_cancelled_grant` |
| Replace a store without the chunk version | `catches_replace_without_version` |
| Name the replica set again when a joined new store rejoins (§7) | `catches_rejoin_names_replicas` |
| Name, in a Hello, chunks the new store is not assigned (§7) | `catches_hello_names_lost_copies` |
| Join a store that was lost while its copy ran (§7) | `catches_join_for_lost_store` |
| Let a new store stand for the lost one the ISR names (§7) | `catches_new_store_stands_for_lost` |
| Go on asking for the join of a lost store (§7) | `catches_keep_lost_joiner` |
| Repeat a refused replacement ahead of the others (§7) | `catches_refused_first` |
| Join from a stale frontier (§7) | `catches_join_stale_frontier` |
| Grant a placed move destination REJOIN (§7, moves) | `catches_placed_destination_rejoins` |
| Delete a released copy from an old listing (§7) | `catches_delete_by_old_listing` |
| Confirm a release without its revisions (§7) | `catches_confirm_without_revision` |
| Move a chunk to a store that still has to delete its copy (§7) | `catches_move_while_released` |
| Forget a node's releases without marking the node (§7) | `catches_forget_without_mark` |
| Take a failed node out of its chunks' ISRs (§7) | `catches_fail_removes_isr` |
| Record a move to a failed node (§7) | `catches_move_to_failed` |
| Forget a node that is not failed (§7) | `catches_forget_not_failed` |
| Forget a node that is alive (§7) | `catches_forget_alive` |
| Refuse a whole grant for one chunk not assigned to the store (§3) | `catches_refuse_unassigned` |
| Take a named chunk without a row as fenced (§3) | `catches_fence_without_a_row` |
| Adopt a `NotHeld` record of another epoch (§3) | `catches_not_held_any_epoch` |
| Adopt any record of the next version (§3) | `catches_not_held_any_next_version` |
| Adopt a proposal that was refused or given up (§3) | `catches_not_held_keep_closed` |
| Adopt a proposal that does not drop the sender (§3) | `catches_not_held_any_sender` |
| Adopt a proposal that leaves out other members too (§3) | `catches_not_held_other_leavers` |
| Take an adopted drop for committed, and not send it again (§3) | `catches_not_held_is_final` |
| Read again, after an adoption, from members that open changes leave out (§3) | `catches_not_held_forgets_blocks` |
| Read from a joiner of an adopted drop before a view confirms it (§3) | `catches_not_held_reads_joiners` |
| End a pending join once a drop without it is adopted (§3) | `catches_not_held_ends_join` |
| Leave lost members out of an adopted drop that is sent again (§3) | `catches_resend_without_lost_members` |
| Clean up a first-epoch-0 volume's chunks (§3) | `catches_legacy_zero_epoch_cleanup` |
| Collect a create plan that a live authority still names | `identity_gc_weak_classifier_is_required_counterexample` |
| Reconstruct a replacement from the dirty set only | `catches_replacement_dirty_only` |
| Promote a blank store as source (§6) | `catches_promote_blank_source` |
| Accept an unsupported snapshot or root profile | `catches_accept_unsupported_profile` | |
| Ignore a view of a volume that grew since the attach (§2, growth) | `catches_drop_grown_view`: seed 1 of the campaign with growth; the grown volume's scenario | |
| Complete initial copies of several operations in one request (§3) | `catches_mix_initial_operations` | |
| Create a lost chunk that a MEMBER row names, beside an INITIAL row (§3) | `catches_create_missing_member` | |

The seed numbers move whenever the simulator changes, so the tests search up to 20 000 seeds,
and 60 000 for reconciliation pruning, early settling and fast reads without the membership
check. That bug is rare by nature: the target must die between
two repairs that are usually sent together. The fencing check and the dropped-acknowledgements
check try their seed only, and fail if it no longer catches. A one-chunk seed moves only if the order of the target's work with no
chunk waited changes (§6 step 3), which a test pins down: then the order is the bug.
`scripts/dev/mutation-search.sh CHECK END [JOBS]` finds a check's first catch in `[0, END)`,
split over every core.

**Commands:**
- `make test` runs the unit tests, the scenarios, a 200-seed campaign, 200 seeds of the
  campaign with more chunks and of the one with growth, and the identity clean witnesses and mutation checks;
- `make sim` runs 20 000 seeds plus every mutation check, and 2 000 seeds of the campaigns with
  more chunks and with growth, in release;
- `cargo run --release -p flaminio-repl --example sim -- <first> <count>` runs any range of
  seeds;
- `FLAMINIO_SIM_TRACE=chunk,block` prints every message, ISR change and failover touching
  one block.

## 10. What the simulator found

The first draft of the protocol had these flaws, each found by the simulator or by working out
a scenario for it:

1. **A rejoining replica could join the ISR without a write it had missed.**
   - A live write sent to it was lost when its connection broke.
   - The write had already completed on the ISR, so the target's "everything acknowledged"
     check, which looked only at writes in flight, passed.
   - Result: diverging replicas, and a stale read after a later failover.
   - Fix: track every live write sent to the joiner until it acknowledges it (§7).
2. **Old reads during failover** (found while designing the scenarios).
   - An old target with a valid lease could read from a member whose removal was already
     committed, so the new target would not fence it.
   - Fix: never read from members being removed (§5). With that rule, the earlier "fence every
     replica, not only the ISR" condition is unnecessary and was dropped.
3. **Resync copies held block locks**, which made the replica's resync filter dead code that no
   test could exercise.
   - Copies are now lock-free, as ARCHITECTURE §11.4 describes, and the filter is checked.
4. **Liveness:** reconciliation work could queue behind client operations that were waiting for
   it. Only client operations are now ordered per block.
5. **Livelock under real bandwidth** (found in the lab, step 4e). A resync issued all its
   copies at once.
   - Over 1 GbE, gigabytes queued ahead of the heartbeats on the replica's session.
   - The heartbeats timed out, the session failed, the resync aborted, and it started again,
     every 8 s.
   - The simulator's links have no bandwidth, so it could not see this.
   - Fix: repairs and copies in flight are bounded (§7). The simulator now runs with bounds
     of 1–4, which also made the reconciliation-pruning mutation easier to catch.
6. **Reconciling again and again** (found in the lab, step 4d). After a replica restart, every
   later failover reconciled the whole volume (16 GiB, 150–260 s before the first read).
   - The restart marker, and the repairs' own entries, cleared only through client writes.
   - The simulator's chunks are a few blocks, so a needless reconciliation costs it nothing:
     a performance bug cannot show there.
   - Fix: `Settle` (§6). A move between running nodes now serves its first read in 15 ms.
     Its mutation (settling before the repairs are done) is caught.
7. **A drop under pending removals** (moves, phase 1 step 6). A move's drop was proposed
   while the chunk had four ISR members; two members then failed, and their removals were
   allowed against four. Once the drop committed, the removals would have left one member,
   below the minimum, and the metadata service refused the combined request forever.
   - Before moves, the ISR shrank only through the target's own removals, so this could not
     happen.
   - Fix: trim pending removals to what the minimum allows after any change that shrinks the
     ISR (§7, moves).
8. **The volume poll delayed ISR changes** (found by the removal-in-flight scenario). The
   target's poll first shared the single slot of its ISR changes, so a poll on a slow
   metadata link held back an urgent removal. The poll now has its own slot.
9. **Fast reads** (§5, phase 1 performance work). With fast reads in the simulator:
   - 9 of the first 20 000 seeds returned zeros: a slow read of a replica that a move had
     dropped and re-added in between. The fix is the membership check.
   - 2 of the next 200 000 returned a value that a newer target had written but never
     completed: a slow read across a complete takeover. The fix is the fencing check. The data
     plane's earlier direct local reads had the same gap, because the simulator modelled
     replica reads as instantaneous. It now models a fast read as its admission, a device read
     at a random later time (sometimes longer than a lease), and its completion.

**Results:** 320 000 random seeds passed before moves (on average 4 failovers, 2.5 crashes and
7 partitions per run). With moves, 220 000 seeds passed (2026-10-09). With moves and fast
reads, 320 000 seeds pass (seeds 0–319 999, 2026-10-10), all scenarios pass, and every
mutation above is caught.
