# 0023. Placement charges a per-node capacity ledger in its own transaction

- **Status:** Accepted
- **Date:** 2026-12-24 (accepted with the plan of [#72](https://github.com/jsfakian/Flaminio/issues/72) on 2026-11-13; updated
  to what was built)

## Context

Concurrent creates, moves and replacements must never promise more than a node's store can hold (ARCHITECTURE §11.6).
Placement counted replicas, not bytes, and no record held what a node had promised.

## Decision

- **A ledger per node** in etcd, `capacity/<node>`: one chunk size and one slot for every copy that the records name on
  it, written or not. A copy belongs to a store, the ledger to the node: copies on two stores of a node are two. While a volume is
  created, its claim, `capacity-claims/<volume>`, holds its charge.
- **Every transaction that names a copy on a node charges it there,** comparing the ledger it read. This binds every
  later placement path, too (#45, #51, #70).
- **A charge leaves only with the node's confirmation** that the copies are deleted (`ConfirmDeletion`, `ConfirmRelease`), in the same
  transaction. The one exception is a create that was never published: no store can hold a copy of it, so its rollback
  is followed by a transaction that removes the claim and releases its charge. The deletion of a published volume settles a claim that is left
  before it removes the header.
- **Admission** needs both the ledger and the use that the store reports to fit, with the new copies, a share of the store: 80% for
  creates, 95% for moves and replacements. The report comes with the data plane's heartbeat, from the node's own
  identity only, and expires with it. A node without a report or a readable ledger takes no copy.
- **Initialization** (`InitCapacity`) marks the ledgers, computes them from the records at one revision, and writes each only
  if its mark is untouched. A release always rewrites a mark, so none is lost.
- **Charging too much is the safe side:** where a volume's, a chunk's or a tombstone's record does not parse, nothing is released, and the
  nodes that its chunks or rows name keep their earlier ledgers.
- **No lock or lease.** A conflict is a failed compare, read again and retried. The I/O path is not touched.

## Alternatives

- **Scanning the records at each admission:** nothing to initialize, but a full scan for each move.
- **Releasing a move's source when the move completes:** the copy is still on the disk, so drains and creates could promise a
  store 140% of its size.
- **A class-wide operation with grants on the nodes:** one slow node would stall every create and move of its class.
- **Telemetry only:** two creates could both count on the same free space.

## Consequences

- A create may place on at most 110 nodes, for the size of its transaction.
- The copies of a lost disk stay charged for as long as the node is in use, even once their volumes are deleted: only the lost store
  could confirm them, and nothing else may release them. A way for an administrator to retire a lost store is open. A node whose ledger is above about half its budget
  cannot rebuild in place on a new disk.
- Older metadata instances charge nothing: after an upgrade, `flaminio-meta capacity-init --all` runs once every instance is new.
- The watermarks are fixed in this step.
