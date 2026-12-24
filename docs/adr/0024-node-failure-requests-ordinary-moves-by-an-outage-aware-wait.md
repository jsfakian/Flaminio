# 0024. Node failure requests ordinary moves, after a wait that outages do not count in

- **Status:** Accepted
- **Date:** 2026-12-24 (accepted with the plan of [#45](https://github.com/jsfakian/Flaminio/issues/45) on 2026-11-13; updated
  to what was built)

## Context

A node that stays away leaves its chunks with fewer copies until somebody drains it. ARCHITECTURE §10 wants the replicas
replaced after a wait. The metadata service knew only that a heartbeat had lapsed, which an outage of the service itself
looks like too. A wrong decision must cost copies at most, never data.

## Decision

- **Three states of a data node** in etcd, `node-state/<node>`: active, missing, failed, with the time, reason and actor for people to
  read. A node without a record is active; a witness has no state. A lapsed heartbeat makes a node missing, its next one active
  again. The wait, or an administrator (`fail-node`), makes it failed.
- **A state says where replicas should be, never which data is good.** It changes no ISR, minimum, replica set, epoch or fence, and
  deposes no target. Sessions, reads, writes and leases never read it. A failed node takes no new replica; what follows from it is
  requests alone: ordinary moves (protocol §7) and maintenance attaches (ADR 0014).
- **Failed is sticky.** Only an administrator's admission (`admit-node`) ends it.
- **Failed is no evidence that a node is gone.** Forgetting a node (#13) stays a declaration of its own, for a failed node that is
  not alive.
- **The wait counts credit, not time.** One metadata instance at a time, the owner of a key with a lease, ticks every second. A tick
  credits its own interval, at most 1 s, if an active node's heartbeat was seen to commit at most 5 s before; one more than 2 s late credits
  nothing. The credit is stored while a node is missing, and survives a restart or a change of owner. So up to 6 s of each outage of the service
  count, and the rest does not.
- **Every write is a conditional transaction.** A transition compares the state it read; one into or out of failed also bumps the placement
  gate (ADR 0019), so no placement decided before it commits after it. A failure by the wait compares the liveness: a heartbeat that commits
  first wins. The rebuild's requests compare the ownership.
- **One policy for the cluster:** the wait, 600 s by default, and on or off. It is off by default, and gates only what the
  service does by itself: failing a missing node, and the rebuild's requests. An administrator turns it on once every metadata instance is new.

## Alternatives

- **A deadline by the wall clock:** simple, but counts the service's outages and clock steps.
- **A deadline in memory:** a restart loses the wait, and two instances disagree.
- **Active again by itself:** a node that comes and goes would be rebuilt and reused again and again.
- **Removing a failed node from the ISRs:** an observation would then decide which data is good, and could lose a write.

## Consequences

- A wrong declaration, by a partition too, costs copies and an admission.
- The credit does not prove that the missing node could reach the service: other nodes' heartbeats stand for that.
- A partition of the service from every node for longer than the wait fails none, since no active node's heartbeat commits.
- Where RF equals the number of data nodes, as on ADR 0006's 2-node edge site, a failed node's chunks have no destination, and creations of that RF
  are refused until it is admitted: such a site keeps the policy off, or the wait long.
- An older metadata instance knows no state and may place on a failed node: nothing checks that all are new.
- A held volume whose target's node is lost waits for a failover. A chunk with fewer in-sync members on alive nodes than its minimum
  is not moved by a new target. A move whose destination is gone for good is never withdrawn. All are reported, not solved.
- Many-to-many copying, a bound on the moves asked at once and a reserve of space are later steps of #45.
