//! Maintenance targets (docs/issues/17, S9 to S14): the engine's half, with a fake metadata
//! service. The node's half is the registry's.

use flaminio_metaclient::Code;
use flaminio_repl::maintenance::{BACK_OFF, CALL_LIMIT};

use super::*;

/// The generation of the attach of "v".
const G: u64 = 15;

struct Calls(Arc<Mutex<Vec<(u64, Call)>>>);
impl MetaPort for Calls {
    fn call(&self, id: u64, call: Call) {
        self.0.lock().unwrap().push((id, call));
    }
}

/// The engine of fl-a, and the metadata service it calls.
struct Node {
    f: Fixture,
    sent: Arc<Mutex<Vec<(u64, Call)>>>,
    records: BTreeMap<String, pb::Volume>,
    fail: fn(&Call) -> Option<Code>,
    /// Calls that get no answer until [`Node::release`].
    hold: fn(&Call) -> bool,
    held: Vec<(u64, Call)>,
    /// Every call, in order.
    log: Vec<Call>,
    out: Vec<Output>,
    /// Places taken, and whether "v" was backed off, when `Detached` of `G` was taken.
    at_end: Option<(usize, bool)>,
}

impl Node {
    fn new(limit: usize) -> Self {
        let mut f = Fixture::new(1);
        f.identity();
        f.engine.targets.clear();
        f.engine.meta_waits.clear();
        f.engine.out.clear();
        f.engine.cfg.max_maintenance = limit;
        f.engine.maintainer = Maintainer::new(0, limit);
        let sent = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(Calls(sent.clone()));
        Self {
            f,
            sent,
            records: BTreeMap::new(),
            fail: |_| None,
            hold: |_| false,
            held: Vec::new(),
            log: Vec::new(),
            out: Vec::new(),
            at_end: None,
        }
    }

    /// Volume `id` names fl-a as its maintenance target at epoch 7, to move fl-b's copy of chunk 0.
    fn maintained(&mut self, id: &str) -> &mut pb::Volume {
        let mut v = self.f.volume.clone();
        v.id = id.into();
        v.maintenance = true;
        set_work(&mut v, true);
        self.records.insert(id.into(), v);
        self.records.get_mut(id).unwrap()
    }

    fn v(&mut self) -> &mut pb::Volume {
        self.records.get_mut("v").unwrap()
    }

    /// Takes the outputs of one step.
    fn collect(&mut self) {
        for o in self.f.engine.take_output() {
            let generation = match &o {
                Output::Attached { generation, .. }
                | Output::AttachFailed { generation, .. }
                | Output::Deposed { generation, .. }
                | Output::TargetFailed { generation, .. }
                | Output::MarkEpoch { generation, .. }
                | Output::Detached { generation, .. } => *generation,
                _ => 0,
            };
            if generation == G {
                assert!(self.at_end.is_none(), "an output after Detached: {o:?}");
                if matches!(o, Output::Detached { .. }) {
                    let now = self.f.clock.0.load(Ordering::Relaxed);
                    let m = self.f.engine.maintenance();
                    self.at_end = Some((m.places(), m.backs_off(&"v".into(), now)));
                }
            }
            self.out.push(o);
        }
    }

    fn step(&mut self, input: Input) {
        self.f.engine.handle(input);
        self.collect();
    }

    /// Answers the calls made, and those that the answers cause.
    fn serve(&mut self) {
        loop {
            let calls = std::mem::take(&mut *self.sent.lock().unwrap());
            if calls.is_empty() {
                return;
            }
            for (id, call) in calls {
                self.log.push(call.clone());
                if (self.hold)(&call) {
                    self.held.push((id, call));
                } else {
                    self.answer(id, call);
                }
            }
        }
    }

    fn release(&mut self) {
        self.hold = |_| false;
        for (id, call) in std::mem::take(&mut self.held) {
            self.answer(id, call);
        }
        self.serve();
    }

    fn answer(&mut self, id: u64, call: Call) {
        let failed = |code, message: &str| Answer::Failed {
            code,
            message: message.into(),
        };
        let gone = || failed(Code::NotFound, "no such volume");
        let answer = if let Some(code) = (self.fail)(&call) {
            failed(code, "refused")
        } else {
            match call {
                Call::ListMaintenance(r) => {
                    assert_eq!(r.node, "fl-a");
                    let named = |v: &&pb::Volume| v.maintenance && v.target == "fl-a";
                    let entry = |v: &pb::Volume| pb::MaintenanceEntry {
                        volume: v.id.clone(),
                        epoch: v.epoch,
                    };
                    Answer::ListMaintenance(pb::ListMaintenanceResponse {
                        entries: self.records.values().filter(named).map(entry).collect(),
                    })
                }
                Call::GetVolume(r) => match self.records.get(&r.id) {
                    None => gone(),
                    Some(v) if v.paged_legacy => too_large(),
                    Some(v) => Answer::GetVolume(pb::GetVolumeResponse {
                        volume: Some(v.clone()),
                    }),
                },
                Call::ReadIdentityVolumePage(r) => {
                    let v = &self.records[&r.volume];
                    if r.next_chunk > 0 {
                        // As the service: later pages name the incarnation.
                        assert_eq!(r.legacy_incarnation, v.legacy_incarnation);
                    }
                    self.f.volume = v.clone();
                    Answer::ReadIdentityVolumePage(page_of(&self.f, r.next_chunk))
                }
                Call::StartMaintenance(r) => {
                    assert_eq!(
                        (r.node.as_str(), &r.target_nonce[..]),
                        ("fl-a", &[83; 32][..])
                    );
                    let v = self.records.get_mut(&r.volume).unwrap();
                    v.epoch += 1;
                    let lid = v.paged_legacy.then_some(LID);
                    let (token, target_handoff) = signed(&r.volume, v.epoch, lid);
                    let mut v = v.clone();
                    if v.paged_legacy {
                        v.chunks.clear();
                    }
                    Answer::StartMaintenance(pb::StartMaintenanceResponse {
                        volume: Some(v),
                        token,
                        target_handoff,
                    })
                }
                Call::EndMaintenance(r) => {
                    let v = self.records.get_mut(&r.volume);
                    let v = v.filter(|v| v.maintenance && v.epoch == r.epoch);
                    let applied = v.map(|v| v.maintenance = false).is_some();
                    Answer::EndMaintenance(pb::EndMaintenanceResponse { applied })
                }
                Call::ListNodes(_) => Answer::ListNodes(pb::ListNodesResponse {
                    nodes: ["fl-a", "fl-b", "fl-c"]
                        .map(|id| pb::Node {
                            id: id.into(),
                            address: "127.0.0.1:1".into(),
                            store_uuid: Uuid([81; 16]).to_string(),
                            store_generation: 1,
                            ..Default::default()
                        })
                        .into(),
                }),
                // Sweeps, and the grants, which [`Fixture::finish_hellos`] answers.
                _ => return,
            }
        };
        self.step(Input::Meta { id, answer });
    }

    /// One scan, and what follows from it.
    fn scan(&mut self) {
        self.f.engine.next_maintenance = Instant::now();
        self.f.engine.turn();
        self.collect();
        self.serve();
    }

    /// Lets the targets read their volumes again.
    fn refresh(&mut self) {
        self.f.clock.0.fetch_add(40, Ordering::Relaxed);
        self.f.engine.turn();
        self.collect();
        self.serve();
    }

    /// The proof of the one start handed over since the last call.
    fn started(&mut self) -> VerifiedHandoff {
        let mut starts = self.starts();
        assert_eq!(starts.len(), 1);
        starts.remove(0)
    }

    fn starts(&mut self) -> Vec<VerifiedHandoff> {
        let mut starts = Vec::new();
        self.out.retain(|o| {
            let Output::Maintain {
                volume,
                epoch,
                token,
                handoff,
            } = o
            else {
                return true;
            };
            let proof = verified(&(token.0.clone(), handoff.0.clone()));
            assert!(proof.matches_target(volume, "fl-a", *epoch));
            starts.push(proof);
            false
        });
        starts
    }

    fn attach(&mut self, proof: VerifiedHandoff, generation: u64) {
        self.step(Input::Attach {
            volume: proof.claims().volume.clone(),
            proof,
            generation,
            kind: Kind::Maintenance,
        });
        self.serve();
    }

    fn marked(&mut self, volume: &str, generation: u64) {
        self.step(Input::Marked {
            volume: volume.into(),
            generation,
        });
        self.serve();
    }

    fn detach(&mut self, generation: u64) {
        self.step(Input::DetachMaintenance {
            volume: "v".into(),
            generation,
            why: "ended by root",
        });
        self.serve();
    }

    /// The maintenance target of "v" runs at epoch 8.
    fn running(limit: usize) -> Self {
        let mut n = Self::new(limit);
        n.maintained("v");
        n.run();
        n
    }

    fn run(&mut self) {
        self.scan();
        let proof = self.started();
        self.attach(proof, G);
        self.marked("v", G);
        assert!(matches!(
            std::mem::take(&mut self.out)[..],
            [
                Output::MarkEpoch { generation: G, .. },
                Output::Attached { generation: G, .. }
            ]
        ));
    }

    fn runs(&self) -> bool {
        self.f.engine.targets.contains_key("v")
    }

    fn poison(&mut self) {
        self.f.engine.service.store().device().fail_after(Some(0));
        let hello = other_volume(1);
        assert!(self.f.engine.service.hello(&hello).is_err());
        assert!(self.f.engine.service.store().is_poisoned());
    }

    fn count(&self, is: fn(&Call) -> bool) -> usize {
        self.log.iter().filter(|c| is(c)).count()
    }

    /// The epochs at which "v"'s maintenance was ended.
    fn ends(&self) -> Vec<u64> {
        let end = |c: &Call| match c {
            Call::EndMaintenance(r) => {
                assert_eq!((r.volume.as_str(), r.node.as_str()), ("v", "fl-a"));
                Some(r.epoch)
            }
            _ => None,
        };
        self.log.iter().filter_map(end).collect()
    }
}

fn is_list(c: &Call) -> bool {
    matches!(c, Call::ListMaintenance(_))
}

fn is_start(c: &Call) -> bool {
    matches!(c, Call::StartMaintenance(_))
}

fn is_get(c: &Call) -> bool {
    matches!(c, Call::GetVolume(_))
}

fn set_work(v: &mut pb::Volume, work: bool) {
    let c = &mut v.chunks[0];
    (c.moving_from_ref, c.moving_to_ref) = if work {
        (Some(store_of("fl-b", 81)), Some(store_of("fl-c", 81)))
    } else {
        (None, None)
    };
    c.move_kind = i32::from(work);
    c.move_operation = if work { vec![7; 16] } else { vec![] };
    c.isr_ver += 1;
}

/// A session of fl-b's target of "w".
fn other_volume(epoch: u64) -> Accepted {
    Accepted {
        peer_node: "fl-b".into(),
        req: 1,
        epoch,
        session: 1,
        claims: Claims {
            volume: "w".into(),
            epoch,
            node: "fl-b".into(),
            issued_at: 0,
            first_epoch: 1,
            legacy_incarnation: [0; 16],
        },
        size: 2 << 20,
        chunk_size: 1 << 20,
        chunks: vec![0, 1],
    }
}

/// S9: the record's epoch, then its token, then the durable run mark, then the first Hello.
#[test]
fn a_listed_volume_starts_and_says_no_hello_before_its_run_mark() {
    let mut n = Node::new(1);
    n.maintained("v");
    n.scan();
    assert_eq!(n.v().epoch, 8);
    let proof = n.started();
    n.attach(proof, G);
    for _ in 0..3 {
        n.refresh();
        n.scan();
    }
    assert_eq!(
        n.out,
        [Output::MarkEpoch {
            volume: "v".into(),
            generation: G,
            epoch: 8
        }]
    );
    let said_hello = |n: &Node| {
        (
            !n.f.engine.keys.is_empty(),
            n.count(|c| matches!(c, Call::OpenReplicaGrant(_))) > 0,
        )
    };
    n.serve();
    assert_eq!(said_hello(&n), (false, false));
    n.out.clear();
    n.marked("v", G);
    assert_eq!(said_hello(&n), (true, true));
    assert_eq!(n.f.engine.run_marks["v"], 8);
    assert!(matches!(n.out[..], [Output::Attached { epoch: 8, .. }]));
    // The next scans read it, and start nothing.
    n.scan();
    n.scan();
    assert_eq!((n.count(is_list), n.count(is_start)), (6, 1));
    assert!(n.runs() && n.ends().is_empty());
}

/// A way a generation ends: its name, what ends it, whether its target ran, and how often the
/// record's maintenance is ended.
type Way = (&'static str, fn(&mut Node), bool, usize);

/// Each way a maintenance generation ends gives one `Detached`, last, and one report, which the
/// `Maintainer` has when `Detached` is taken.
#[test]
fn maintenance_generation_end() {
    fn attach_after(n: &mut Node, change: fn(&mut pb::Volume)) {
        let proof = n.started();
        change(n.v());
        n.attach(proof, G);
    }
    fn attach_failing(n: &mut Node, fail: fn(&Call) -> Option<Code>) {
        let proof = n.started();
        n.fail = fail;
        n.attach(proof, G);
        n.fail = |_| None;
    }
    fn prepared(n: &mut Node) {
        let proof = n.started();
        n.attach(proof, G);
        assert!(n.f.engine.prepared.contains_key("v"));
    }
    fn target(n: &mut Node) {
        prepared(n);
        n.marked("v", G);
        assert!(n.runs());
    }
    fn taken_by_a_client(v: &mut pb::Volume) {
        v.epoch += 1;
        (v.maintenance, v.held) = (false, true);
    }
    let ways: [Way; 28] = [
        (
            "a handoff to another process",
            |n| {
                let proof = n.started();
                n.f.engine.nonce = [84; 32];
                n.attach(proof, G);
                n.f.engine.nonce = [83; 32];
            },
            false,
            1,
        ),
        (
            "the run mark",
            |n| {
                n.f.engine.run_marks.insert("v".into(), 8);
                attach_after(n, |_| {});
            },
            false,
            1,
        ),
        (
            "the local fence",
            |n| {
                let mut hello = other_volume(9);
                hello.claims.volume = "v".into();
                n.f.engine.service.hello(&hello).unwrap();
                attach_after(n, |_| {});
            },
            false,
            1,
        ),
        (
            "a volume being deleted",
            |n| {
                n.f.engine.pending_delete.insert("v".into());
                attach_after(n, |_| {});
                n.f.engine.pending_delete.clear();
            },
            false,
            1,
        ),
        (
            "the volume's read failed",
            |n| attach_failing(n, |c| is_get(c).then_some(Code::Unavailable)),
            false,
            1,
        ),
        (
            "the nodes' read failed",
            |n| {
                attach_failing(n, |c| {
                    matches!(c, Call::ListNodes(_)).then_some(Code::Unavailable)
                })
            },
            false,
            1,
        ),
        (
            "a later epoch",
            |n| attach_after(n, taken_by_a_client),
            false,
            1,
        ),
        (
            "no maintenance record",
            |n| attach_after(n, |v| v.maintenance = false),
            false,
            1,
        ),
        (
            "a held record",
            |n| attach_after(n, |v| v.held = true),
            false,
            1,
        ),
        (
            "another node's record",
            |n| attach_after(n, |v| v.target = "fl-b".into()),
            false,
            1,
        ),
        (
            "ended before the volume's read",
            |n| {
                let proof = n.started();
                n.hold = is_get;
                n.attach(proof, G);
                assert!(n.f.engine.attaching.contains_key("v"));
                n.detach(G);
                n.release();
            },
            false,
            1,
        ),
        (
            "ended before the run mark",
            |n| {
                prepared(n);
                n.detach(G);
                n.marked("v", G);
                assert!(n.f.engine.keys.is_empty(), "a Hello after the end");
            },
            false,
            1,
        ),
        (
            "a failed store",
            |n| {
                n.poison();
                attach_after(n, |_| {});
            },
            false,
            1,
        ),
        (
            "the store failed under the attach",
            |n| {
                let proof = n.started();
                n.hold = is_get;
                n.attach(proof, G);
                n.poison();
                n.release();
            },
            false,
            1,
        ),
        (
            "the store failed before the run mark",
            |n| {
                prepared(n);
                n.poison();
                n.marked("v", G);
            },
            false,
            1,
        ),
        (
            "a clock fault before the attach",
            |n| {
                let proof = n.started();
                n.f.clock.fail_after(0);
                n.attach(proof, G);
            },
            false,
            0,
        ),
        (
            "a clock fault before the run mark",
            |n| {
                prepared(n);
                n.f.clock.fail_after(0);
                n.marked("v", G);
            },
            false,
            0,
        ),
        (
            "root",
            |n| {
                target(n);
                n.detach(G);
            },
            true,
            1,
        ),
        (
            "a plain detach",
            |n| {
                target(n);
                n.step(Input::Detach {
                    volume: "v".into(),
                    generation: G,
                });
                n.serve();
            },
            true,
            1,
        ),
        (
            "no work",
            |n| {
                target(n);
                set_work(n.v(), false);
                n.refresh();
                assert!(n.runs());
                n.scan();
            },
            true,
            1,
        ),
        (
            "deposed, by the scan",
            |n| {
                target(n);
                taken_by_a_client(n.v());
                n.scan();
            },
            true,
            0,
        ),
        (
            "deposed, by the target's read",
            |n| {
                target(n);
                taken_by_a_client(n.v());
                n.refresh();
            },
            true,
            0,
        ),
        (
            "gone, by the scan",
            |n| {
                target(n);
                n.records.clear();
                n.scan();
            },
            true,
            0,
        ),
        (
            "gone, by the target's read",
            |n| {
                target(n);
                n.records.clear();
                n.refresh();
            },
            true,
            0,
        ),
        (
            "the store failed",
            |n| {
                target(n);
                n.poison();
                n.scan();
            },
            true,
            1,
        ),
        (
            "a clock fault",
            |n| {
                target(n);
                n.f.clock.fail_after(0);
                n.scan();
            },
            true,
            0,
        ),
        (
            "a clock fault before its end was taken",
            |n| {
                target(n);
                n.f.engine.handle(Input::DetachMaintenance {
                    volume: "v".into(),
                    generation: G,
                    why: "ended by root",
                });
                n.f.clock.fail_after(0);
                n.collect();
            },
            true,
            1,
        ),
        (
            "a clock fault in the step that ran it",
            |n| {
                prepared(n);
                // Attached and Detached of one step both reach the driver.
                n.f.engine.handle(Input::Marked {
                    volume: "v".into(),
                    generation: G,
                });
                n.f.clock.fail_after(0);
                n.collect();
            },
            true,
            0,
        ),
    ];
    for (name, end, ran, ends) in ways {
        let mut n = Node::new(1);
        n.maintained("v");
        n.scan();
        end(&mut n);
        n.f.engine.turn();
        n.collect();
        n.serve();
        let detached = Output::Detached {
            volume: "v".into(),
            generation: G,
        };
        let count = |is: &dyn Fn(&Output) -> bool| n.out.iter().filter(|o| is(o)).count();
        assert_eq!(count(&|o| *o == detached), 1, "{name}: {:?}", n.out);
        assert_eq!(
            count(&|o| matches!(o, Output::Attached { .. })),
            usize::from(ran),
            "{name}"
        );
        assert_eq!(
            count(&|o| {
                matches!(
                    o,
                    Output::AttachFailed { .. }
                        | Output::Deposed { .. }
                        | Output::TargetFailed { .. }
                )
            }),
            0,
            "{name}: {:?}",
            n.out
        );
        assert_eq!(n.at_end, Some((0, !ran)), "{name}: the report was late");
        assert_eq!(n.ends(), vec![8; ends], "{name}");
        assert!(!n.runs() && n.f.engine.prepared.is_empty(), "{name}");
        assert_eq!(n.count(is_start), 1, "{name}");
        if n.f.engine.quarantined {
            continue;
        }
        // Asked of this node again: at once after a target that ran, 5 minutes after one that
        // did not.
        n.maintained("v").epoch = 20;
        n.scan();
        if n.f.engine.service.store().is_poisoned() {
            n.f.clock.0.fetch_add(BACK_OFF, Ordering::Relaxed);
            n.scan();
            assert_eq!(n.count(is_start), 1, "{name}: a start without a store");
            continue;
        }
        assert_eq!(n.count(is_start), 1 + usize::from(ran), "{name}");
        if !ran {
            n.f.clock.0.fetch_add(BACK_OFF, Ordering::Relaxed);
            n.scan();
            assert_eq!(n.count(is_start), 2, "{name}");
        }
    }
}

/// A start that the driver refuses is reported by it, and has no generation to end.
#[test]
fn a_start_refused_by_the_driver_ends_the_maintenance_and_backs_off() {
    let mut n = Node::new(1);
    n.maintained("v");
    n.scan();
    n.started();
    n.step(Input::MaintainFailed {
        volume: "v".into(),
        epoch: 8,
    });
    n.serve();
    assert!(n.out.is_empty(), "{:?}", n.out);
    assert_eq!(n.ends(), [8]);
    let m = n.f.engine.maintenance();
    assert_eq!((m.places(), m.backs_off(&"v".into(), 0)), (0, true));
    n.maintained("v").epoch = 9;
    n.scan();
    assert_eq!(n.count(is_start), 1);
}

#[test]
fn a_detach_of_another_generation_changes_nothing() {
    let mut n = Node::running(1);
    n.detach(G + 1);
    assert!(n.runs() && n.out.is_empty() && n.ends().is_empty());
    n.detach(G);
    assert_eq!(n.out.len(), 1);
    n.detach(G);
    assert_eq!((n.out.len(), n.ends().len()), (1, 1));

    // A client's target, of the same generation number too.
    let mut n = client_target();
    n.detach(G);
    assert!(n.runs() && n.out.is_empty() && n.ends().is_empty());
}

/// A client's target of "v" runs at epoch 7.
fn client_target() -> Node {
    let mut n = Node::new(1);
    let v = n.maintained("v");
    (v.maintenance, v.held) = (false, true);
    n.step(Input::Attach {
        volume: "v".into(),
        proof: proof(),
        generation: G,
        kind: Kind::Client,
    });
    n.serve();
    n.marked("v", G);
    n.out.clear();
    assert!(n.runs());
    n
}

/// S9: the record at the token's epoch decides the kind. The other way round, a maintenance
/// attach on a client epoch, is in `maintenance_generation_end`.
#[test]
fn a_maintenance_epoch_starts_no_device() {
    let mut n = Node::new(0);
    n.maintained("v");
    n.step(Input::Attach {
        volume: "v".into(),
        proof: proof(),
        generation: G,
        kind: Kind::Client,
    });
    n.serve();
    assert_eq!(
        n.out,
        [Output::AttachFailed {
            volume: "v".into(),
            generation: G,
            why: "epoch: a maintenance epoch starts no device".into(),
        }]
    );
    assert!(n.f.engine.prepared.is_empty() && n.ends().is_empty());
}

/// S12: a client's attach at or below the target's epoch is refused, and ends nothing.
#[test]
fn a_stale_token_leaves_the_target_running() {
    let mut n = Node::running(1);
    for epoch in [7, 8] {
        n.step(Input::Attach {
            volume: "v".into(),
            proof: verified(&signed("v", epoch, None)),
            generation: 16,
            kind: Kind::Client,
        });
        n.serve();
        assert!(
            matches!(
                std::mem::take(&mut n.out)[..],
                [Output::AttachFailed { generation: 16, .. }]
            ),
            "{epoch}"
        );
    }
    n.scan();
    assert!(n.runs() && n.ends().is_empty());
    assert_eq!(n.f.engine.attachment_generation("v"), Some(G));
}

/// S10: the same target serves a fast read as a client's, and nothing as a maintenance one.
#[test]
fn a_maintenance_target_serves_no_client() {
    let mut n = Node::new(1);
    let v = n.maintained("v");
    // Only fl-a's copy, so that nothing waits for a peer.
    v.replicas = 1;
    for c in &mut v.chunks {
        c.replica_refs.truncate(1);
        c.isr_refs.truncate(1);
    }
    v.chunks[0].moving_from_ref = Some(store_of("fl-a", 81));
    n.run();
    n.f.finish_hellos();
    n.f.engine.turn();
    n.collect();
    n.out.clear();
    for (op, io) in [
        Io::Read {
            offset: 0,
            len: 4096,
        },
        Io::ReadDirect {
            offset: 0,
            len: 4096,
        },
        Io::Write {
            offset: 0,
            data: vec![1; 4096].into(),
        },
    ]
    .into_iter()
    .enumerate()
    {
        let op = op as u64;
        n.step(Input::Io {
            volume: "v".into(),
            generation: G,
            op,
            io,
        });
        assert_eq!(
            std::mem::take(&mut n.out),
            [Output::Done {
                generation: G,
                op,
                result: Err(IoError::NotAttached),
                permit: None
            }]
        );
    }
    let e = &mut n.f.engine;
    let token = verified(&signed("v", 8, None));
    let (stop, _) = mpsc::channel();
    let refused = |e: &mut Engine<MemDevice>| {
        (
            e.try_fast_read("v", G, 1 << 20, 4096).is_none(),
            e.attachment_permit("v", &token).is_none(),
            e.add_readonly_frontend("v", G, "k", stop.clone()).is_err(),
        )
    };
    assert_eq!(refused(e), (true, true, true));
    e.targets.get_mut("v").unwrap().kind = Kind::Client;
    assert_eq!(
        refused(e),
        (false, false, false),
        "refused for another reason"
    );
}

/// Docs/issues/47: a maintenance target judges its nodes as a client's does, with no device to
/// drive the engine, and none does unless the engine is told how.
#[test]
fn a_maintenance_target_judges_its_nodes() {
    const WINDOW: u64 = 1_000;
    for judged in [true, false] {
        let mut n = Node::new(1);
        n.f.engine.cfg.latency = judged.then(|| LatencyConfig {
            window: WINDOW,
            ..LatencyConfig::default()
        });
        n.maintained("v");
        n.run();
        let start = n.f.clock.0.load(Ordering::Relaxed);
        let end = (start / WINDOW + 1) * WINDOW;
        n.f.clock.0.store(end, Ordering::Relaxed);
        // Whatever drives the engine wakes in time to close a window, with no I/O either.
        for kind in [Kind::Client, Kind::Maintenance] {
            n.f.engine.targets.get_mut("v").unwrap().kind = kind;
            assert!(n.f.engine.next_turn() <= Instant::now() + Duration::from_millis(10));
        }
        n.f.engine.turn();
        let report = n.f.engine.targets["v"].sm.latency(end + 1);
        assert_eq!(report.window_age_us, judged.then_some(1));
    }
}

/// S11: a target ends once neither the record nor its own view has a move.
#[test]
fn a_target_ends_when_its_own_view_has_no_move_either() {
    let mut n = Node::running(1);
    set_work(n.v(), false);
    n.scan();
    n.scan();
    assert!(n.runs(), "its own view still has the move");
    n.refresh();
    // A replacement is a move too.
    let moving = n.v().chunks[1].clone();
    n.v().chunks[1] = pb::ChunkMeta {
        isr_ver: 1,
        ..replacing(moving)
    };
    n.scan();
    assert!(n.runs(), "the record has a move");
    n.refresh();
    n.v().chunks[1].isr_ver = 2;
    let c = &mut n.v().chunks[1];
    (c.moving_from_ref, c.moving_to_ref, c.move_kind) = (None, None, 0);
    n.scan();
    assert!(n.runs() && n.ends().is_empty());
    n.refresh();
    n.scan();
    assert!(!n.runs());
    assert_eq!(n.ends(), [8]);
    assert!(!n.v().maintenance);
    n.scan();
    assert_eq!((n.count(is_start), n.ends().len()), (1, 1));
}

#[test]
fn a_record_without_work_takes_no_epoch() {
    let mut n = Node::new(1);
    set_work(n.maintained("v"), false);
    n.scan();
    assert_eq!((n.v().epoch, n.v().maintenance), (7, false));
    assert_eq!((n.count(is_start), n.ends()), (0, vec![7]));
    assert!(n.out.is_empty());
}

/// Only an answer that there is no such volume ends a target: a failed call says nothing.
#[test]
fn a_failed_call_ends_and_starts_nothing() {
    let mut n = Node::running(1);
    for code in [
        Code::Unavailable,
        Code::FailedPrecondition,
        Code::PermissionDenied,
        Code::DataLoss,
    ] {
        n.fail = match code {
            Code::Unavailable => |c| is_get(c).then_some(Code::Unavailable),
            Code::FailedPrecondition => |c| is_get(c).then_some(Code::FailedPrecondition),
            Code::PermissionDenied => |c| is_get(c).then_some(Code::PermissionDenied),
            _ => |c| is_get(c).then_some(Code::DataLoss),
        };
        n.scan();
        n.refresh();
        assert!(n.runs() && n.out.is_empty() && n.ends().is_empty());
    }

    // A start that failed without its epoch is asked again at the next listing.
    let mut n = Node::new(1);
    n.maintained("v");
    n.fail = |c| is_start(c).then_some(Code::Unavailable);
    n.scan();
    n.fail = |_| None;
    assert_eq!((n.count(is_start), n.ends().len()), (1, 0));
    n.scan();
    assert_eq!((n.count(is_start), n.ends().len()), (2, 0));
    assert_eq!(n.started().claims().epoch, 8);
}

/// S11: a start that took its epoch and then failed, or got no answer, is ended at that epoch, and
/// the volume starts again no sooner than the back-off, under a new ask.
#[test]
fn a_start_that_failed_after_its_commit_is_ended_and_backs_off() {
    for answered in [true, false] {
        let mut n = Node::new(1);
        n.maintained("v");
        if answered {
            n.fail = |c| is_start(c).then_some(Code::Unavailable);
        } else {
            n.hold = is_start;
        }
        n.scan();
        n.v().epoch = 8;
        n.fail = |_| None;
        n.hold = |_| false;
        if !answered {
            n.f.clock.0.fetch_add(CALL_LIMIT, Ordering::Relaxed);
        }
        n.scan();
        assert_eq!((n.count(is_start), n.ends()), (1, vec![8]));
        assert!(!n.v().maintenance && n.starts().is_empty());
        // Asked of this node again: that ask stands until the back-off is over.
        n.maintained("v").epoch = 9;
        n.f.clock.0.fetch_add(BACK_OFF - 1, Ordering::Relaxed);
        n.scan();
        n.scan();
        assert_eq!((n.count(is_start), n.ends()), (1, vec![8]));
        n.f.clock.0.fetch_add(1, Ordering::Relaxed);
        n.scan();
        assert_eq!((n.count(is_start), n.ends()), (2, vec![8]));
        assert_eq!(n.started().claims().epoch, 10);
    }
}

/// The answer to a start that was given up changes nothing for the start made after it.
#[test]
fn a_late_answer_to_an_earlier_start_is_ignored() {
    for fails in [true, false] {
        let mut n = Node::new(1);
        n.maintained("v");
        n.hold = is_start;
        n.scan();
        n.f.clock.0.fetch_add(CALL_LIMIT, Ordering::Relaxed);
        n.scan();
        assert_eq!((n.count(is_start), n.held.len()), (2, 2));
        if fails {
            n.fail = |c| is_start(c).then_some(Code::Unavailable);
        }
        let (id, call) = n.held.remove(0);
        n.answer(id, call);
        n.serve();
        n.fail = |_| None;
        assert_eq!(n.f.engine.maintenance().places(), 1, "fails: {fails}");
        assert!(n.starts().is_empty(), "fails: {fails}");
        n.release();
        assert_eq!(n.started().claims().epoch, if fails { 8 } else { 9 });
        assert_eq!((n.count(is_start), n.ends().len()), (2, 0));
    }
}

/// Volumes whose calls fail, or get no answer, sort first and fill the limit.
#[test]
fn failing_volumes_do_not_keep_a_healthy_one_waiting() {
    fn of_z(c: &Call) -> bool {
        match c {
            Call::GetVolume(r) => r.id == "z",
            Call::StartMaintenance(r) => r.volume == "z",
            _ => false,
        }
    }
    type Fail = fn(&Call) -> Option<Code>;
    let none: Fail = |_| None;
    let get: Fail = |c| (is_get(c) && !of_z(c)).then_some(Code::DataLoss);
    let start: Fail = |c| (is_start(c) && !of_z(c)).then_some(Code::Unavailable);
    for (name, fail, held) in [
        ("reads", get, false),
        ("starts", start, false),
        ("no answers", none, true),
    ] {
        let mut n = Node::new(2);
        for id in ["a", "b", "c", "z"] {
            n.maintained(id);
        }
        n.fail = fail;
        if held {
            n.hold = |c| is_get(c) && !of_z(c);
            n.scan();
            assert!(n.starts().is_empty());
            n.f.clock.0.fetch_add(CALL_LIMIT, Ordering::Relaxed);
        }
        n.scan();
        assert_eq!(n.started().claims().volume, "z", "{name}");
        if held {
            // The late answers: only the read of "c" still has its place.
            n.release();
            assert_eq!(n.started().claims().volume, "c");
        }
    }
}

/// Makes "v" a volume of `chunks` chunks that is read in pages.
fn in_pages(n: &mut Node, chunks: u32) {
    let v = n.maintained("v");
    v.size_bytes = u64::from(chunks) << 20;
    let row = v.chunks[1].clone();
    v.chunks.resize(chunks as usize, row);
    (v.first_epoch, v.legacy_incarnation, v.paged_legacy) = (0, LID.to_vec(), true);
    v.initialization.as_mut().unwrap().first_epoch = 0;
}

fn is_page(c: &Call) -> bool {
    matches!(c, Call::ReadIdentityVolumePage(_))
}

#[test]
fn a_page_of_a_read_given_up_asks_for_no_other() {
    let mut n = Node::new(1);
    in_pages(&mut n, PAGED);
    n.hold = is_page;
    n.scan();
    n.f.clock.0.fetch_add(CALL_LIMIT, Ordering::Relaxed);
    n.scan();
    assert_eq!((n.count(is_page), n.held.len()), (2, 2));
    let (id, call) = n.held.remove(0);
    n.answer(id, call);
    n.serve();
    assert_eq!(n.count(is_page), 2, "the first read went on");
    // The second goes on, page by page, and starts the volume.
    n.release();
    assert_eq!((n.count(is_page), n.count(is_start)), (3, 1));
    n.started();
}

/// A read has the call limit for each of its pages, not for all of them.
#[test]
fn a_long_read_goes_on_while_its_pages_come() {
    let mut n = Node::new(1);
    in_pages(&mut n, 3 * SECOND + 1);
    n.hold = is_page;
    n.scan();
    for page in 1..=4 {
        assert_eq!((n.count(is_page), n.held.len()), (page, 1));
        n.f.clock.0.fetch_add(CALL_LIMIT - 1, Ordering::Relaxed);
        n.scan();
        let (id, call) = n.held.remove(0);
        n.answer(id, call);
        n.serve();
    }
    let calls = [is_get, is_page, is_start].map(|is| n.count(is));
    assert_eq!(calls, [1, 4, 1]);
    n.started();
}

/// The scans of a running target add no read to one that is not finished. One given up stops at
/// its next answer.
#[test]
fn a_running_target_is_read_once_at_a_time() {
    fn reads(n: &Node) -> Vec<u64> {
        let waits = n.f.engine.meta_waits.iter();
        waits
            .filter(|(_, w)| matches!(w, MetaWait::MaintenanceView { .. }))
            .map(|(&id, _)| id)
            .collect()
    }
    fn answer(n: &mut Node, read: u64) {
        let i = n.held.iter().position(|(id, _)| *id == read).unwrap();
        let (id, call) = n.held.remove(i);
        n.answer(id, call);
        n.serve();
    }
    let mut n = Node::new(1);
    in_pages(&mut n, PAGED);
    n.run();
    n.hold = is_page;
    n.scan();
    let old = reads(&n);
    assert_eq!(old.len(), 1);
    for _ in 0..5 {
        n.scan();
        assert_eq!(reads(&n), old);
    }
    n.f.clock.0.fetch_add(CALL_LIMIT, Ordering::Relaxed);
    n.scan();
    let both = reads(&n);
    assert_eq!(both.len(), 2);
    answer(&mut n, old[0]);
    assert_eq!(reads(&n), both[1..], "the read given up went on");
    // The new one goes on to its second page and its end, and the next scan reads again.
    answer(&mut n, both[1]);
    let last = reads(&n);
    assert_eq!(last.len(), 1);
    answer(&mut n, last[0]);
    assert!(reads(&n).is_empty() && n.runs());
    n.scan();
    assert_eq!(reads(&n).len(), 1);
}

#[test]
fn a_page_not_full_or_with_too_many_rows_ends_the_read() {
    for rows in [0, 1, SECOND - 1, PAGED + 1] {
        let mut n = Node::new(1);
        in_pages(&mut n, PAGED);
        n.hold = is_page;
        n.scan();
        let (id, _) = n.held.remove(0);
        n.f.volume = n.v().clone();
        let mut page = page_of(&n.f, 0);
        let row = page.chunks.remove(0);
        page.chunks = (0..rows)
            .map(|index| pb::IndexedChunk {
                index,
                ..row.clone()
            })
            .collect();
        page.next_chunk = rows;
        n.step(Input::Meta {
            id,
            answer: Answer::ReadIdentityVolumePage(page),
        });
        n.serve();
        assert_eq!((n.count(is_page), n.count(is_start)), (1, 0), "{rows}");
        assert_eq!(n.f.engine.maintenance().places(), 0, "{rows}");
    }
}

/// A node whose store has failed takes no epoch, whenever it failed.
#[test]
fn a_failed_store_starts_nothing() {
    let mut n = Node::new(1);
    n.maintained("v");
    n.poison();
    n.scan();
    assert_eq!((n.count(is_list), n.count(is_start)), (1, 0));

    let mut n = Node::new(1);
    n.maintained("v");
    n.hold = is_get;
    n.scan();
    n.poison();
    n.release();
    assert_eq!((n.count(is_get), n.count(is_start)), (1, 0));
    assert_eq!(n.v().epoch, 7);
}

#[test]
fn a_formatted_start_shows_no_credential() {
    let o = Output::Maintain {
        volume: "v".into(),
        epoch: 8,
        token: Secret(vec![171; 3]),
        handoff: Secret(vec![205; 3]),
    };
    for text in [format!("{o:?}"), format!("{o:#?}")] {
        assert!(text.contains("\"v\"") && text.contains('8'), "{text}");
        assert!(!text.contains("171") && !text.contains("205"), "{text}");
    }
}

/// S19: a metadata service that has no maintenance.
#[test]
fn an_older_metadata_service_is_asked_again() {
    let mut n = Node::new(1);
    n.maintained("v");
    n.fail = |c| is_list(c).then_some(Code::Unimplemented);
    n.scan();
    assert!(n.f.engine.maintenance_unknown);
    n.scan();
    // And a sweep's call, which nothing answers.
    assert_eq!((n.count(is_list), n.log.len()), (2, 3), "{:?}", n.log);
    n.fail = |_| None;
    n.scan();
    n.started();
}

#[test]
fn at_most_the_limit_runs_and_an_invalid_id_is_dropped() {
    let mut n = Node::new(2);
    for id in ["a", "b", "c", "../x", "", "a b"] {
        n.maintained(id);
    }
    n.scan();
    let named = |starts: &[VerifiedHandoff]| {
        let id = |p: &VerifiedHandoff| p.claims().volume.clone();
        starts.iter().map(id).collect::<Vec<_>>()
    };
    let starts = n.starts();
    assert_eq!(named(&starts), ["a", "b"]);
    for (generation, proof) in (1..).zip(starts) {
        n.attach(proof, generation);
    }
    n.marked("a", 1);
    n.scan();
    assert!(n.starts().is_empty());
    assert_eq!(n.f.engine.maintenance().places(), 2);
    n.step(Input::DetachMaintenance {
        volume: "a".into(),
        generation: 1,
        why: "ended by root",
    });
    n.serve();
    assert_eq!(named(&n.starts()), ["c"]);

    let mut none = Node::new(0);
    none.maintained("v");
    none.scan();
    assert_eq!((none.count(is_list), none.count(is_start)), (0, 0));
}

/// S9: nothing starts beside a target or an attach of the volume, or its deletion.
#[test]
fn a_volume_in_use_or_being_deleted_starts_nothing() {
    let mut n = client_target();
    // The client's epoch ended elsewhere, and its target does not know yet.
    n.maintained("v").epoch = 9;
    n.scan();
    assert_eq!((n.count(is_list), n.count(is_start)), (1, 0));

    let mut n = Node::new(1);
    n.maintained("v");
    n.f.engine.pending_delete.insert("v".into());
    n.scan();
    assert_eq!(n.count(is_start), 0);
    // Its deletion began after the listing.
    n.f.engine.pending_delete.clear();
    n.hold = is_get;
    n.scan();
    n.f.engine.pending_delete.insert("v".into());
    n.release();
    assert_eq!(n.count(is_start), 0);
    n.f.engine.pending_delete.clear();
    n.scan();
    assert_eq!(n.count(is_start), 1);
}

/// A volume that was never formatted, or whose use is unknown, is maintained as any other.
#[test]
fn the_use_of_a_volume_does_not_matter() {
    for (state, effective) in [
        (pb::InitializationPhase::Unknown, pb::UseProfile::Unknown),
        (pb::InitializationPhase::FreshFs, pb::UseProfile::Ext4),
    ] {
        let mut n = Node::new(1);
        let v = n.maintained("v");
        v.use_profile = effective as i32;
        let u = v.initialization.as_mut().unwrap();
        (u.state, u.effective_profile) = (state as i32, effective as i32);
        n.run();
        assert!(n.runs());
    }
}

/// A volume read in pages: no token names its incarnation before the start.
#[test]
fn a_paged_volume_is_maintained() {
    let mut n = Node::new(1);
    in_pages(&mut n, PAGED);
    n.run();
    assert!(n.f.engine.targets["v"].paged);
    n.scan();
    assert!(n.runs() && n.ends().is_empty());
    set_work(n.v(), false);
    n.refresh();
    n.scan();
    assert!(!n.runs());
    assert_eq!(n.ends(), [8]);
}

/// Finding 1 of the plan: a target of either kind ends when its volume is gone.
#[test]
fn a_deleted_volume_ends_a_client_target_too() {
    let mut n = client_target();
    n.records.clear();
    n.refresh();
    let deposed = Output::Deposed {
        volume: "v".into(),
        generation: G,
    };
    assert_eq!(n.out, [deposed]);
    assert!(!n.runs());

    // By the answer to an ISR change.
    let mut f = Fixture::new(1);
    f.engine.take_output();
    let gone = Answer::Failed {
        code: Code::NotFound,
        message: "no such volume".into(),
    };
    f.answer(ISR, gone);
    assert!(matches!(
        f.engine.take_output()[..],
        [Output::Deposed { .. }]
    ));
}

/// The answer to an end, or its failure, lets the next scan send it again; until then none does.
#[test]
fn a_failed_end_is_sent_again_and_an_unanswered_one_is_not() {
    let mut n = Node::running(1);
    n.hold = |c| matches!(c, Call::EndMaintenance(_));
    n.detach(G);
    n.scan();
    n.scan();
    assert_eq!(n.ends(), [8]);
    n.fail = |c| matches!(c, Call::EndMaintenance(_)).then_some(Code::Unavailable);
    n.release();
    n.fail = |_| None;
    n.scan();
    assert_eq!(n.ends(), [8, 8]);
    assert!(!n.v().maintenance);
}
