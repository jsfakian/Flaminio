//! Test vectors for the membership of a chunk by exact store (docs/issues/90).
//!
//! Drives [`IdentityMetadata`], which the simulator runs the data plane against, through random
//! attach transitions, ISR changes, moves, replacements, store losses, confirmed releases and
//! forgotten nodes, valid and not, and prints one JSON object per line: the request, whether it was applied, and the chunk after it,
//! with the role each store is granted on it. The Go metadata service replays them
//! (`meta/service`). A store is `n<node>/<number>`.
//!
//! The nodes' states (docs/issues/45) have rows of their own: a `node_*` transition or a
//! `forget_refused`, with the node's records after it in `status`. The runs from [`STATES`] on go
//! through them; an earlier run only declares a node failed before it forgets it.
//!
//! `cargo run -p flaminio-repl --example identity_vectors > ../meta/testdata/isr-identity-vectors.jsonl`

#[path = "support/transitions.rs"]
mod transitions;

use std::collections::BTreeSet;
use std::fmt::Write;

use flaminio_repl::meta::{IdentityMetadata, ReplaceRequest};
use flaminio_repl::node_state::{NodeState, NodeTransition};
use flaminio_repl::replacement::Change;
use flaminio_repl::sim::Rng;
use flaminio_repl::types::{NodeId, Profile, ReplicaRef, Role, VolumeId};

const VOL: VolumeId = 1;
/// The first run with node states.
const STATES: u64 = 300;

fn store(node: NodeId, number: u8) -> ReplicaRef {
    let mut id = [0; 16];
    id[15] = number;
    ReplicaRef::new(node, id)
}

fn name(r: ReplicaRef) -> String {
    format!("\"n{}/{}\"", r.node, r.store[15])
}

fn names(refs: &[ReplicaRef]) -> String {
    let mut refs = refs.to_vec();
    refs.sort();
    let refs: Vec<String> = refs.into_iter().map(name).collect();
    format!("[{}]", refs.join(","))
}

fn role(m: &IdentityMetadata, r: ReplicaRef) -> &'static str {
    match m.select_role(VOL, 0, r).map(|row| row.role) {
        Ok(Role::Initial) => "INITIAL",
        Ok(Role::Member) => "MEMBER",
        Ok(Role::MoveDest) => "MOVE_DEST",
        Ok(Role::ReplacementDest) => "REPLACEMENT_DEST",
        Ok(Role::Rejoin) => "REJOIN",
        Ok(Role::NotHeld) => "NOT_HELD",
        Ok(other) => panic!("role {other:?}"),
        Err(_) => "",
    }
}

fn after(m: &IdentityMetadata) -> String {
    let v = m.volume(VOL).unwrap();
    let c = &v.chunks[0];
    let moving = match c.moving_from.zip(c.moving_to) {
        Some((from, to)) => format!(
            "{{\"from\":{},\"to\":{},\"operation\":{},\"replacement\":{}}}",
            name(from),
            name(to),
            c.move_operation[15],
            c.replacement
        ),
        None => "null".into(),
    };
    // Of every store the chunk names.
    let named = [&c.replica_refs, &c.released].into_iter().flatten();
    let named: BTreeSet<ReplicaRef> = named.copied().chain(c.moving_to).collect();
    let roles: Vec<String> = named
        .into_iter()
        .map(|r| format!("{}:\"{}\"", name(r), role(m, r)))
        .collect();
    format!(
        "{{{},\"replicas\":{},\"isr\":{},\"isr_ver\":{},\"moving\":{moving},\"released\":{},\"pending\":{},\"roles\":{{{}}}}}",
        transitions::record(v.epoch, v.target, v.hold),
        names(&c.replica_refs),
        names(&c.isr_refs),
        c.isr_ver,
        names(&c.released),
        names(&c.initial_pending),
        roles.join(",")
    )
}

/// A row about a node's state, which leaves the chunk as it was.
fn state_row(m: &IdentityMetadata, op: &str, node: NodeId, applied: bool) -> String {
    let status = m.node_status(node);
    let state = match status.state {
        NodeState::Active => "active",
        NodeState::Missing => "missing",
        NodeState::Failed => "failed",
    };
    format!(
        "{{\"op\":\"{op}\",\"node\":\"n{node}\",\"applied\":{applied},\"status\":{{\"state\":\"{state}\",\"alive\":{}}},\"after\":{}}}",
        status.alive,
        after(m)
    )
}

fn node_transition(m: &mut IdentityMetadata, node: NodeId, t: NodeTransition) -> String {
    let op = match t {
        NodeTransition::Heartbeat => "node_heartbeat",
        NodeTransition::Lapse => "node_lapse",
        NodeTransition::Missing => "node_missing",
        NodeTransition::Timeout => "node_timeout",
        NodeTransition::Fail => "node_fail",
        NodeTransition::Admit => "node_admit",
    };
    let applied = m.node_transition(node, t).is_ok();
    state_row(m, op, node, applied)
}

/// The row, and whether the node was forgotten.
fn forget(m: &mut IdentityMetadata, node: NodeId) -> (String, bool) {
    let Ok(taken) = m.forget(node) else {
        return (state_row(m, "forget_refused", node, false), false);
    };
    // As `domain.Forget` reports it: whether a release went. The node is marked anyway.
    let row = format!(
        "{{\"op\":\"forget\",\"node\":\"n{node}\",\"applied\":{},\"after\":{}}}",
        taken > 0,
        after(m)
    );
    (row, true)
}

fn main() {
    let mut out = String::new();
    for seed in 0..STATES + 100 {
        let mut r = Rng::new(seed);
        let n = r.range(3, 5) as NodeId;
        let rf = r.range(1, 3) as usize;
        let min_isr = r.range(1, rf as u64) as usize;
        // Each node's stores are numbered from 1; the last one is its current one.
        let mut stores = vec![1u8; n as usize];
        let mut m = IdentityMetadata::default();
        for i in 0..n {
            m.register_store(i, store(i, 1).store).unwrap();
        }
        let first = r.range(0, u64::from(n) - 1) as NodeId;
        let placed: Vec<ReplicaRef> = (0..rf as NodeId)
            .map(|i| store((first + i) % n, 1))
            .collect();
        m.create_volume(
            VOL,
            1,
            min_isr,
            Profile::Ordinary,
            vec![placed.clone()],
            [7; 16],
        )
        .unwrap();
        // One run in eight keeps an initial copy pending: it changes nothing until then.
        let pending = usize::from(r.pct(12));
        for &p in &placed[pending..] {
            let ver = m.volume(VOL).unwrap().chunks[0].isr_ver;
            m.complete_initial(VOL, p, [7; 16], &[(0, ver)], true)
                .unwrap();
        }
        writeln!(
            out,
            "{{\"op\":\"create\",\"min_isr\":{min_isr},\"after\":{}}}",
            after(&m)
        )
        .unwrap();
        let mut forgotten = Vec::new();
        let mut operation = 0u8;
        for step in 0..r.range(15, 70) {
            let c = m.volume(VOL).unwrap().chunks[0].clone();
            // One run in four forgets a node, once: one that has a copy to delete, if there is any
            // for a while.
            let forgets = seed < STATES && seed % 4 == 0 && forgotten.is_empty();
            if forgets && (step >= 10 && !c.released.is_empty() || step == 40) {
                let node = c.released.first().map_or(0, |r| r.node);
                let failed = node_transition(&mut m, node, NodeTransition::Fail);
                writeln!(out, "{failed}\n{}", forget(&mut m, node).0).unwrap();
                forgotten.push(node);
                continue;
            }
            if seed >= STATES && r.pct(50) {
                let node = r.range(0, u64::from(n) - 1) as NodeId;
                let status = m.node_status(node);
                let t = match r.range(0, 149) {
                    // The next step of a node that stays away.
                    100.. if status.alive => NodeTransition::Lapse,
                    100.. if status.state == NodeState::Active => NodeTransition::Missing,
                    100.. => NodeTransition::Timeout,
                    0..20 => NodeTransition::Heartbeat,
                    20..40 => NodeTransition::Lapse,
                    40..60 => NodeTransition::Missing,
                    60..72 => NodeTransition::Timeout,
                    72..82 => NodeTransition::Fail,
                    82..95 => NodeTransition::Admit,
                    _ => {
                        let (row, done) = forget(&mut m, node);
                        writeln!(out, "{row}").unwrap();
                        if done {
                            forgotten.push(node);
                        }
                        continue;
                    }
                };
                writeln!(out, "{}", node_transition(&mut m, node, t)).unwrap();
                continue;
            }
            let any = |r: &mut Rng, stores: &[u8]| {
                let node = r.range(0, u64::from(n) - 1) as NodeId;
                store(node, r.range(1, u64::from(stores[node as usize])) as u8)
            };
            let current = |node: NodeId, stores: &[u8]| store(node, stores[node as usize]);
            let (request, applied) = match r.range(0, 129) {
                100.. => {
                    let v = m.volume(VOL).unwrap();
                    let (t, node) = transitions::pick(&mut r, n, v.epoch, v.target, v.hold);
                    let ok = m.transition(VOL, node, t).is_ok();
                    (transitions::request(t, node), ok)
                }
                0..7 => {
                    let node = r.range(0, u64::from(n) - 1) as NodeId;
                    if forgotten.contains(&node) {
                        // It registers no store any more.
                        continue;
                    }
                    stores[node as usize] += 1;
                    let new = current(node, &stores);
                    m.register_store(node, new.store).unwrap();
                    (format!("\"op\":\"lose\",\"to\":{}", name(new)), true)
                }
                7..20 => {
                    let from = if r.pct(85) {
                        r.pick(&c.replica_refs)
                    } else {
                        any(&mut r, &stores)
                    };
                    let node = r.range(0, u64::from(n) - 1) as NodeId;
                    let to = current(node, &stores);
                    operation += 1;
                    let mut op = [0; 16];
                    op[15] = operation;
                    let ok = m.begin_move(VOL, 0, from, to, op).is_ok();
                    let (from, to) = (name(from), name(to));
                    (
                        format!(
                            "\"op\":\"move\",\"from\":{from},\"to\":{to},\"operation\":{operation}"
                        ),
                        ok,
                    )
                }
                24..44 => {
                    let lost: Vec<ReplicaRef> = (c.replica_refs.iter().copied())
                        .filter(|r| r.store[15] != stores[r.node as usize])
                        .collect();
                    let old = if !lost.is_empty() && r.pct(85) {
                        r.pick(&lost)
                    } else {
                        any(&mut r, &stores)
                    };
                    let new = if r.pct(90) {
                        current(old.node, &stores)
                    } else {
                        any(&mut r, &stores)
                    };
                    let generation = m.lifetime(new.node).unwrap().generation;
                    let expected = generation - u64::from(generation > 1 && r.pct(10));
                    operation += 1;
                    let mut op = [0; 16];
                    op[15] = operation;
                    let ok = m
                        .replace_store(ReplaceRequest {
                            vol: VOL,
                            chunk: 0,
                            old,
                            new,
                            expected_ver: c.isr_ver,
                            expected_generation: expected,
                            operation: op,
                            profile: Profile::Ordinary,
                        })
                        .is_ok();
                    let observed = name(current(new.node, &stores));
                    let (old, new) = (name(old), name(new));
                    (
                        format!(
                            "\"op\":\"replace\",\"from\":{old},\"to\":{new},\"observed\":{observed},\"generation\":{generation},\"expected_generation\":{expected},\"operation\":{operation}"
                        ),
                        ok,
                    )
                }
                44..54 => {
                    let which = if !c.released.is_empty() && r.pct(80) {
                        r.pick(&c.released)
                    } else {
                        any(&mut r, &stores)
                    };
                    let ok = m.confirm_release(VOL, 0, which, c.revision);
                    (format!("\"op\":\"confirm\",\"from\":{}", name(which)), ok)
                }
                _ => {
                    let mut isr: Vec<ReplicaRef> = (c.replica_refs.iter().copied())
                        .filter(|x| {
                            let lost = x.store[15] != stores[x.node as usize];
                            r.pct(if lost { 20 } else { 80 })
                        })
                        .collect();
                    // During a move: its steps, plausible or not.
                    let mut replicas = None;
                    if let Some((from, to)) = c.moving_from.zip(c.moving_to)
                        && r.pct(65)
                    {
                        let mut refs = c.replica_refs.clone();
                        if refs.contains(&to) {
                            refs.retain(|x| *x != from || r.pct(10));
                            isr.retain(|x| *x != from || r.pct(10));
                        } else {
                            refs.push(to);
                        }
                        if !isr.contains(&to) && r.pct(70) {
                            isr.push(to);
                        }
                        replicas = Some(refs);
                    } else if r.pct(4) {
                        replicas = Some(c.replica_refs.clone());
                    }
                    if r.pct(4) {
                        isr.push(any(&mut r, &stores));
                    }
                    isr.sort();
                    isr.dedup();
                    let held = c.moving_to.map(|_| c.move_operation);
                    let expected_op = match held {
                        Some(op) if r.pct(92) => Some(op),
                        Some(_) => None,
                        None => r.pct(4).then_some([9; 16]),
                    };
                    let change = Change {
                        chunk: 0,
                        expected_ver: c.isr_ver - u64::from(c.isr_ver > 0 && r.pct(6)),
                        isr,
                        replicas,
                        operation: expected_op,
                    };
                    let epoch = m.volume(VOL).unwrap().epoch;
                    let ok = m.change_isr(VOL, epoch, std::slice::from_ref(&change));
                    let refs = change.replicas.map_or("null".into(), |r| names(&r));
                    (
                        format!(
                            "\"op\":\"change_isr\",\"expected_ver\":{},\"new_isr\":{},\"new_replicas\":{refs},\"operation\":{}",
                            change.expected_ver,
                            names(&change.isr),
                            change.operation.map_or(0, |op| op[15])
                        ),
                        ok,
                    )
                }
            };
            writeln!(
                out,
                "{{{request},\"applied\":{applied},\"after\":{}}}",
                after(&m)
            )
            .unwrap();
        }
    }
    print!("{out}");
}
