//! A volume's limits in the engine (docs/issues/75): which requests wait, for how long, and how
//! they end. The engine's clock stands still but where a test moves it, so credit and timeouts
//! are exact, however slow the machine is.

use super::*;
use flaminio_metaclient::Code;
use flaminio_net::frame::Frame;
use flaminio_node::clock::{ClockDomain, ClockFault, ClockQualification, ClockReading};
use flaminio_node::engine::IoError;
use flaminio_node::net::NetEvent;
use flaminio_repl::latency::LatencyConfig;
use flaminio_store::DeferredDevice;
use std::sync::atomic::{AtomicU64, Ordering};

const MS: u64 = 1_000;
const SEC: u64 = 1_000 * MS;
const BLOCK: u64 = 4096;

fn limits(iops: u64, bytes_per_second: u64, burst_iops: u64, burst_bytes: u64) -> pb::QosPolicy {
    pb::QosPolicy {
        iops,
        bytes_per_second,
        burst_iops,
        burst_bytes,
    }
}

/// In microseconds.
struct Clock(AtomicU64);

impl flaminio_node::clock::ElapsedClock for Clock {
    fn read(&self) -> Result<ClockReading, ClockFault> {
        let ns = u128::from(self.0.load(Ordering::SeqCst)) * 1000;
        Ok(ClockReading {
            monotonic_before_ns: ns,
            boottime_ns: ns,
            monotonic_after_ns: ns,
        })
    }
}

/// The model, but for reads of the volume that it refuses.
struct Meta {
    model: FakeMeta,
    refusal: Arc<Mutex<Option<(Code, String)>>>,
}

impl MetaPort for Meta {
    fn call(&self, id: u64, call: Call) {
        let refusal = self.refusal.lock().unwrap().clone();
        match refusal {
            Some((code, message)) if matches!(call, Call::GetVolume(_)) => {
                let answer = Answer::Failed { code, message };
                self.model.inbox.send(Input::Meta { id, answer }).unwrap();
            }
            _ => self.model.call(id, call),
        }
    }
}

/// fl-a, driven by hand, and fl-b for a volume with two replicas.
struct Limited {
    engine: Engine<DeferredDevice>,
    rx: mpsc::Receiver<Input>,
    clock: Arc<Clock>,
    log: mpsc::Receiver<String>,
    model: Arc<Mutex<Model>>,
    refusal: Arc<Mutex<Option<(Code, String)>>>,
    signer: Ed25519KeyPair,
    dir: std::path::PathBuf,
    _b: Option<Node>,
    /// The last attach.
    generation: u64,
    next_op: u64,
    /// fl-a's commits stay in flight.
    stuck: bool,
    /// The session with fl-b.
    open: bool,
    /// Requests that fl-b acknowledged on it.
    acks: usize,
    done: Vec<(u64, Result<(), IoError>)>,
    /// The other outputs.
    out: Vec<Output>,
}

impl Limited {
    fn new(name: &str, replicas: &[&str], timing: Timing, latency: Option<LatencyConfig>) -> Self {
        let dir = std::env::temp_dir().join(format!("flaminio-qos-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let ids = identities(&dir);
        let signer = Ed25519KeyPair::from_seed_unchecked(&[75; 32]).unwrap();
        let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
        let model = Arc::new(Mutex::new(Model::default()));
        let any = || TcpListener::bind((LOCALHOST, 0)).unwrap();
        let b = replicas.contains(&"fl-b").then(|| {
            let b = start_node_timed(
                any(),
                [1; 16],
                "fl-b",
                &ids["fl-b"],
                key.clone(),
                model.clone(),
                store(),
                quiet(),
            );
            // It refuses sessions until it has read its own registration back, and a second try
            // would take time, which stands still.
            wait_model(&model, "fl-b's registration", |m| {
                (m.calls.iter()).any(|(n, c)| n == "fl-b" && matches!(c, Call::ListNodes(_)))
            });
            copies(&b);
            b
        });
        let listener = any();
        let address = listener.local_addr().unwrap().to_string();
        let (tx, rx) = mpsc::channel::<Input>();
        let sink = Mutex::new(tx.clone());
        let clock = Arc::new(Clock(AtomicU64::new(0)));
        let qualified = ClockQualification::new(1, 1, 1000).unwrap();
        let domain = Arc::new(ClockDomain::new(clock.clone(), qualified).unwrap());
        let net = test_net(
            domain.clone(),
            "fl-a",
            &ids["fl-a"],
            listener,
            key,
            Arc::new(move |e| {
                let _ = sink.lock().unwrap().send(Input::Net(e));
            }),
        );
        let cfg = EngineConfig {
            node: "fl-a".into(),
            address,
            timing,
            max_io: 64,
            heartbeat: None,
            max_maintenance: 0,
            latency,
        };
        let refusal = Arc::new(Mutex::new(None));
        let meta = Box::new(Meta {
            model: FakeMeta {
                node: "fl-a".into(),
                model: model.clone(),
                inbox: tx,
            },
            refusal: refusal.clone(),
        });
        let device = DeferredDevice::new(store().into_device());
        let store = Store::open(device, StoreConfig::default()).unwrap();
        let service = ReplicaService::new(store);
        let mut engine = Engine::new(cfg, service, net, meta, domain, NONCE).unwrap();
        engine.set_async_commits(true);
        engine.set_commit_target_bytes(0);
        engine.set_commit_gather(Duration::ZERO);
        let (log_tx, log) = mpsc::channel();
        engine.set_log(Box::new(move |line| {
            let _ = log_tx.send(line.to_string());
        }));
        model.lock().unwrap().volume = Some(volume(replicas, 2));
        Self {
            engine,
            rx,
            clock,
            log,
            model,
            refusal,
            signer,
            dir,
            _b: b,
            generation: 0,
            next_op: 1,
            stuck: false,
            open: false,
            acks: 0,
            done: Vec::new(),
            out: Vec::new(),
        }
    }

    /// "v" on fl-a alone, attached at time 0.
    fn attached(name: &str, qos: pb::QosPolicy) -> Self {
        let mut t = Self::new(name, &["fl-a"], quiet(), None);
        t.record(|v| v.qos = Some(qos));
        t.attach("v");
        assert_eq!(t.now(), 0);
        t
    }

    fn record(&self, change: impl FnOnce(&mut pb::Volume)) {
        change(self.model.lock().unwrap().volume.as_mut().unwrap());
    }

    fn try_attach(&mut self, volume: &str, kind: Kind) {
        let epoch = self.model.lock().unwrap().volume.as_ref().unwrap().epoch;
        self.generation += 1;
        self.turn();
        self.out.clear();
        self.engine.handle(Input::Attach {
            kind,
            generation: self.generation,
            volume: volume.into(),
            proof: proof(&self.signer, token(&self.signer, volume, epoch, "fl-a")).unwrap(),
        });
        self.until("the answer to the attach", |t| {
            t.out.iter().any(|o| {
                matches!(
                    o,
                    Output::Attached { .. } | Output::AttachFailed { .. } | Output::Detached { .. }
                )
            })
        });
    }

    fn attach(&mut self, volume: &str) {
        self.try_attach(volume, Kind::Client);
        let attached = |o: &Output| matches!(o, Output::Attached { .. });
        assert!(self.out.iter().any(attached), "{:?}", self.out);
    }

    /// As [`Limited::attach`], and waits for the session with fl-b. It is refused at first, and
    /// tried again after [`Timing::reconnect`]: a microsecond, so only a few pass. Then fl-b owes
    /// an answer for each chunk: without them, the time that a test lets pass would fail it.
    fn attach_both(&mut self) {
        self.attach("v");
        assert_eq!(self.now(), 0);
        let deadline = Instant::now() + Duration::from_secs(60);
        while !self.open {
            assert!(Instant::now() < deadline, "no session with fl-b");
            self.pass(1);
            self.turn();
            thread::sleep(Duration::from_millis(1));
        }
        self.until("fl-b's answers", |t| t.acks == 2);
    }

    fn turn(&mut self) {
        while let Ok(i) = self.rx.try_recv() {
            match &i {
                Input::Net(NetEvent::Lost { .. }) => self.open = false,
                Input::Net(NetEvent::Reply { frame, .. }) => match frame {
                    Frame::Ok { .. } => self.acks += 1,
                    Frame::Fenced { .. } | Frame::FencedIdentity { .. } => {
                        (self.open, self.acks) = (true, 0);
                    }
                    _ => {}
                },
                _ => {}
            }
            self.engine.handle(i);
        }
        while !self.stuck && self.engine.device().in_flight() {
            self.engine.device().complete();
        }
        self.engine.turn();
        for o in test_outputs(&mut self.engine) {
            match o {
                Output::Done { op, result, .. } => self.done.push((op, result.map(|_| ()))),
                o => self.out.push(o),
            }
        }
    }

    /// Enough for all that fl-a can do by itself, without time.
    fn settle(&mut self) {
        for _ in 0..8 {
            self.turn();
        }
    }

    fn until(&mut self, what: &str, is: impl Fn(&Self) -> bool) {
        let deadline = Instant::now() + Duration::from_secs(60);
        while !is(self) {
            assert!(Instant::now() < deadline, "timed out waiting for {what}");
            self.turn();
            thread::sleep(Duration::from_millis(1));
        }
    }

    fn now(&self) -> u64 {
        self.clock.0.load(Ordering::SeqCst)
    }

    fn pass(&self, time: u64) {
        self.clock.0.fetch_add(time, Ordering::SeqCst);
    }

    fn pass_to(&self, time: u64) {
        assert!(self.clock.0.swap(time, Ordering::SeqCst) <= time);
    }

    fn submit_to(&mut self, volume: &str, generation: u64, io: Io) -> u64 {
        let op = self.next_op;
        self.next_op += 1;
        self.engine.handle(Input::Io {
            generation,
            volume: volume.into(),
            op,
            io,
        });
        op
    }

    fn write(&mut self, offset: u64, len: u64) -> u64 {
        let data = pattern(7, len).into();
        self.submit_to("v", self.generation, Io::Write { offset, data })
    }

    fn read(&mut self, offset: u64) -> u64 {
        let len = BLOCK;
        self.submit_to("v", self.generation, Io::Read { offset, len })
    }

    /// Whether the fast path admits a read of the block at `offset`, and `ok` ends it well.
    fn fast_read(&mut self, offset: u64, ok: bool) -> Option<bool> {
        let g = self.generation;
        let read = self.engine.try_fast_read("v", g, offset, BLOCK)?;
        Some(self.engine.finish_fast_read("v", g, read, ok).is_some())
    }

    /// The requests that ended, all of them well, in that order.
    fn ended(&self) -> Vec<u64> {
        let ok = |(op, result): &(u64, Result<(), IoError>)| {
            assert_eq!(result, &Ok(()), "op {op}");
            *op
        };
        self.done.iter().map(ok).collect()
    }

    /// How many requests the volume's credit admits now: writes of a block, all answered.
    fn credit(&mut self) -> usize {
        let before = self.done.len();
        for _ in 0..100 {
            if self.engine.qos_due().is_some() {
                break;
            }
            self.write(0, BLOCK);
            self.settle();
        }
        self.done.len() - before
    }
}

impl Drop for Limited {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// S2: charged by chunk, the first request would take what the second needs.
#[test]
fn a_request_across_chunks_is_charged_once() {
    let mut t = Limited::attached("chunks", limits(1, 0, 2, 0));
    t.pass(2 * SEC);
    t.write(CHUNK - BLOCK, 2 * BLOCK);
    t.write(0, BLOCK);
    t.settle();
    assert_eq!(t.ended(), [1, 2]);
    assert_eq!(
        (t.engine.qos_due(), t.engine.take_qos_timer()),
        (None, None)
    );
    t.write(0, BLOCK);
    t.settle();
    assert_eq!(t.ended(), [1, 2]);
    assert!(t.engine.qos_due().is_some());
    // Released, it goes to the device in the same flush.
    t.pass(SEC);
    t.engine.flush();
    assert!(t.engine.device().in_flight());
}

/// S2: a fast read is charged when it is admitted, and only then.
#[test]
fn fast_reads_share_the_bucket() {
    let mut t = Limited::attached("fast", limits(1, 0, 3, 0));
    assert_eq!(t.fast_read(CHUNK, true), None, "an empty bucket");
    t.pass(3 * SEC);
    // Behind the write of its block, which the target decides, not the limits.
    t.stuck = true;
    t.write(0, BLOCK);
    t.settle();
    assert_eq!(t.fast_read(0, true), None);
    let queued = t.read(0);
    t.settle();
    assert_eq!((t.ended().len(), t.engine.qos_due()), (0, None));
    t.stuck = false;
    t.settle();
    assert_eq!(t.ended(), [1, queued]);

    assert_eq!(t.fast_read(CHUNK, true), Some(true), "the third credit");
    assert_eq!(t.fast_read(CHUNK, true), None);
    let waits = t.read(CHUNK);
    t.settle();
    assert_eq!(t.ended(), [1, queued]);
    t.pass(SEC);
    t.settle();
    assert_eq!(t.ended(), [1, queued, waits]);
    assert_eq!(t.fast_read(CHUNK, true), None, "the read took the credit");
}

#[test]
fn a_fast_read_refused_at_finish_is_charged_again() {
    let mut t = Limited::attached("finish", limits(1, 0, 2, 0));
    t.pass(2 * SEC);
    assert_eq!(t.fast_read(0, false), Some(false));
    let again = t.read(0);
    t.settle();
    assert_eq!(t.ended(), [again]);
    t.read(0);
    t.settle();
    assert_eq!(t.ended(), [again]);
    assert!(t.engine.qos_due().is_some());
}

/// S4: what the credit would cover waits all the same, a fast read included.
#[test]
fn a_request_behind_a_held_one_waits() {
    let mut t = Limited::attached("order", limits(0, MIB, 0, 0));
    let large = t.write(0, MIB);
    t.pass(SEC / 2);
    let small = t.write(CHUNK, BLOCK);
    assert_eq!(t.fast_read(CHUNK, true), None);
    let read = t.read(CHUNK);
    t.settle();
    assert!(t.ended().is_empty());
    // Covered, and nobody released it yet.
    t.pass(SEC / 2);
    assert_eq!(t.fast_read(CHUNK, true), None);
    let last = t.write(CHUNK, BLOCK);
    t.settle();
    assert_eq!(t.ended(), [large]);
    t.pass(SEC);
    t.settle();
    assert_eq!(t.ended(), [large, small, read, last]);
    assert_eq!(t.fast_read(CHUNK, true), Some(true));
}

/// S3: no attach starts with the credit of the one before.
#[test]
fn each_attach_starts_with_an_empty_bucket() {
    let mut t = Limited::attached("empty", limits(1, 0, 5, 0));
    for epoch in [2, 3] {
        if epoch == 3 {
            t.pass(5 * SEC);
            t.engine.handle(Input::Detach {
                volume: "v".into(),
                generation: t.generation,
            });
            t.record(|v| v.epoch = epoch);
            t.done.clear();
            let start = t.now();
            t.attach("v");
            assert_eq!(t.now(), start);
        }
        let first = t.write(0, BLOCK);
        t.pass(SEC - 1);
        t.settle();
        assert!(t.ended().is_empty());
        t.pass(1);
        t.settle();
        assert_eq!(t.ended(), [first]);
    }
}

#[test]
fn an_unusable_qos_policy_fails_the_attach() {
    let mut t = Limited::new("unusable", &["fl-a"], quiet(), None);
    t.record(|v| v.qos = Some(limits(0, MIB - 1, 0, 0)));
    t.try_attach("v", Kind::Client);
    let why = "unusable QoS policy: bytes_per_second must be 0 or at least 1048576";
    assert_eq!(
        t.out,
        [Output::AttachFailed {
            volume: "v".into(),
            generation: 1,
            why: why.into(),
        }]
    );
    t.write(0, BLOCK);
    t.settle();
    assert_eq!(t.done, [(1, Err(IoError::NotAttached))]);
}

/// S5: as the metadata service refuses a limited volume to a data plane that does not enforce it.
#[test]
fn a_refused_volume_read_fails_the_attach() {
    let mut t = Limited::new("refused", &["fl-a"], quiet(), None);
    let refusal = "volume v has a QoS policy and this data plane does not enforce it";
    *t.refusal.lock().unwrap() = Some((Code::FailedPrecondition, refusal.into()));
    t.try_attach("v", Kind::Client);
    let [Output::AttachFailed { why, .. }] = &t.out[..] else {
        panic!("{:?}", t.out);
    };
    assert!(why.contains(refusal), "{why}");
    t.write(0, BLOCK);
    t.settle();
    assert_eq!(t.done, [(1, Err(IoError::NotAttached))]);
}

/// A maintenance target serves no client: no policy keeps it from its work.
#[test]
fn a_maintenance_target_of_a_limited_volume_starts() {
    for qos in [limits(1, 0, 0, 0), limits(0, 0, 1, 0)] {
        let mut t = Limited::new("maintenance", &["fl-a"], quiet(), None);
        t.record(|v| {
            v.maintenance = true;
            v.qos = Some(qos);
        });
        t.try_attach("v", Kind::Maintenance);
        let attached = |o: &Output| matches!(o, Output::Attached { .. });
        assert!(t.out.iter().any(attached), "{:?}", t.out);
        t.write(0, BLOCK);
        t.settle();
        assert_eq!(t.done, [(1, Err(IoError::NotAttached))]);
    }
}

/// Ends the target of "v" with a request in flight and three held, which all get `error`, once.
fn held_requests_end(name: &str, error: IoError, end: impl FnOnce(&mut Limited)) {
    let timing = Timing {
        refresh: SEC / 2,
        ..quiet()
    };
    let mut t = Limited::new(name, &["fl-a"], timing, None);
    t.record(|v| v.qos = Some(limits(1, 0, 0, 0)));
    t.attach("v");
    t.pass(SEC);
    t.settle();
    t.stuck = true;
    for i in 0..4 {
        t.write(i * BLOCK, BLOCK);
    }
    t.settle();
    assert!(t.engine.device().in_flight());
    assert_eq!(t.done, []);
    assert!(t.engine.qos_due().is_some());

    end(&mut t);
    t.settle();
    let want = [1, 2, 3, 4].map(|op| (op, Err(error.clone())));
    assert_eq!(t.done, want);
    assert_eq!(t.engine.qos_due(), None, "a timer is left");
    assert_eq!(t.engine.attachment_generation("v"), None);
    // Their credit comes, and nothing of them.
    t.pass(10 * SEC);
    t.settle();
    assert_eq!(t.done, want);
    assert_eq!(t.engine.qos_due(), None);
}

#[test]
fn held_requests_fail_on_detach() {
    held_requests_end("detach", IoError::NotAttached, |t| {
        t.engine.handle(Input::Detach {
            volume: "v".into(),
            generation: t.generation,
        });
    });
}

#[test]
fn held_requests_fail_when_the_target_is_deposed() {
    held_requests_end("deposed", IoError::Deposed, |t| {
        t.record(|v| (v.epoch, v.target) = (3, "fl-b".into()));
        t.pass(SEC / 2);
        t.until("the refresh", |t| !t.done.is_empty());
        let deposed = |o: &Output| matches!(o, Output::Deposed { .. });
        assert!(t.out.iter().any(deposed), "{:?}", t.out);
    });
}

#[test]
fn held_requests_fail_when_the_volume_is_deleted() {
    held_requests_end("deleted", IoError::Deposed, |t| {
        *t.refusal.lock().unwrap() = Some((Code::NotFound, "no such volume".into()));
        t.pass(SEC / 2);
        t.until("the refresh", |t| !t.done.is_empty());
    });
}

#[test]
fn held_requests_fail_with_the_store() {
    held_requests_end("store", IoError::StoreFailed, |t| {
        t.engine.device().fail_commit();
    });
}

#[test]
fn held_requests_fail_when_the_clock_is_quarantined() {
    held_requests_end("clock", IoError::ClockQuarantined, |t| {
        t.engine.clock_domain().quarantine(ClockFault::SampleFailed);
    });
}

/// S4: nothing held is on its way to a replica, so no session fails, though each write waits for
/// longer than a request may take. Time passes only while no request is in flight.
#[test]
fn held_writes_outlast_the_request_timeout() {
    let timing = Timing {
        request_timeout: 300 * MS,
        reconnect: 1,
        ..quiet()
    };
    let mut t = Limited::new("timeout", &["fl-a", "fl-b"], timing, None);
    t.record(|v| v.qos = Some(limits(2, 0, 1, 0)));
    t.attach_both();
    let ops: Vec<u64> = (0..6).map(|i| t.write(i * BLOCK, BLOCK)).collect();
    for k in 0..ops.len() {
        // From the attach, at 0.
        t.pass_to((k as u64 + 1) * SEC / 2 - 1);
        t.settle();
        assert_eq!(t.ended(), ops[..k]);
        t.pass(1);
        t.until("the write", |t| t.done.len() > k);
        assert_eq!(t.ended(), ops[..=k]);
    }
    let model = t.model.lock().unwrap();
    assert!(model.batches.is_empty(), "{:?}", model.batches);
    drop(model);
    assert!(isr(&t.model).iter().all(|c| c.len() == 2));
}

/// The instant is as far from the engine's turn as the head from its credit. It is given again
/// only if it becomes earlier.
#[test]
fn the_qos_timer_names_the_heads_instant() {
    let mut t = Limited::attached("timer", limits(1, 0, 0, 0));
    t.record(|v| {
        v.id = "w".into();
        v.qos = Some(limits(8, 0, 0, 0));
    });
    t.attach("w");
    let due = |t: &mut Limited, rest: u64| {
        let before = Instant::now();
        t.engine.flush();
        let after = Instant::now();
        let due = t.engine.qos_due().unwrap();
        let rest = Duration::from_micros(rest);
        assert!(before + rest <= due && due <= after + rest);
        assert!(t.engine.next_wakeup() <= due);
        due
    };
    let write = || Io::Write {
        offset: 0,
        data: pattern(7, BLOCK).into(),
    };
    assert_eq!(t.engine.qos_due(), None);

    t.submit_to("v", 1, write());
    let at = due(&mut t, SEC);
    assert_eq!(t.engine.take_qos_timer(), Some(at));
    t.pass(SEC / 2);
    t.submit_to("v", 1, write());
    due(&mut t, SEC / 2);
    assert_eq!(t.engine.take_qos_timer(), None, "the same instant");

    // "w" has the credit of the half second since its attach.
    for _ in 0..5 {
        t.submit_to("w", 2, write());
    }
    let at = due(&mut t, SEC / 8);
    assert_eq!(t.engine.take_qos_timer(), Some(at), "earlier");
    t.pass(SEC / 8);
    due(&mut t, SEC * 3 / 8);
    t.pass(SEC * 3 / 8);
    due(&mut t, SEC);
    assert_eq!(t.engine.take_qos_timer(), None, "later");
    // Before the next turn, which comes after 10 ms.
    t.pass(SEC - MS);
    let at = due(&mut t, MS);
    assert_eq!(t.engine.next_wakeup(), at);
}

/// S4: each volume waits for its own credit only.
#[test]
fn a_volume_that_waits_does_not_delay_another() {
    let mut t = Limited::attached("two", limits(1, 0, 0, 0));
    t.record(|v| {
        v.id = "w".into();
        v.qos = Some(limits(10, 0, 0, 0));
    });
    t.attach("w");
    let write = || Io::Write {
        offset: 0,
        data: pattern(7, BLOCK).into(),
    };
    let slow = t.submit_to("v", 1, write());
    let quick = [0; 3].map(|_| t.submit_to("w", 2, write()));
    for n in 1..=3 {
        t.pass(SEC / 10);
        t.settle();
        assert_eq!(t.ended(), quick[..n]);
    }
    // One that never waits, too.
    t.record(|v| {
        v.id = "x".into();
        v.qos = None;
    });
    t.attach("x");
    let free = t.submit_to("x", 3, write());
    t.settle();
    assert_eq!(t.ended(), [quick[0], quick[1], quick[2], free]);
    t.pass(SEC * 7 / 10);
    t.settle();
    assert_eq!(t.ended().last(), Some(&slow));
}

/// S3: a refresh that shows a larger volume, or another policy, leaves the buckets as they are.
#[test]
fn a_volume_that_grew_keeps_its_buckets() {
    let timing = Timing {
        refresh: 10 * SEC,
        ..quiet()
    };
    let mut t = Limited::new("grown", &["fl-a"], timing, None);
    t.record(|v| v.qos = Some(limits(1, 0, 100, 0)));
    t.attach("v");
    t.record(|v| {
        v.chunks.push(v.chunks[0].clone());
        v.size_bytes += CHUNK;
        v.qos = Some(limits(50, 0, 0, 0));
    });
    let reads = |t: &Limited| {
        let calls = &t.model.lock().unwrap().calls;
        (calls
            .iter()
            .filter(|(_, c)| matches!(c, Call::GetVolume(_))))
        .count()
    };
    let before = reads(&t);
    t.pass(10 * SEC);
    t.settle();
    assert_eq!(reads(&t), before + 1, "no refresh");
    assert_eq!(t.credit(), 10);
}

const SLOW: &str = "v: latency of fl-a at epoch 2: slow for at least 1 windows: samples 4";
const WINDOW: u64 = 100 * MS;

/// fl-a and fl-b with "v", once four writes made fl-a's device slow. They took the whole burst,
/// at the time that is returned.
fn slow_local_device(name: &str) -> (Limited, u64) {
    let latency = LatencyConfig {
        window: WINDOW,
        min_samples: 4,
        lapse: 2,
        hold_cap: 2,
        ..LatencyConfig::default()
    };
    let timing = Timing {
        reconnect: 1,
        ..quiet()
    };
    let mut t = Limited::new(name, &["fl-a", "fl-b"], timing, Some(latency));
    t.record(|v| v.qos = Some(limits(1, 0, 4, 0)));
    t.attach_both();
    t.pass_to(4 * SEC);
    t.settle();
    let start = t.now();
    t.stuck = true;
    let acks = t.acks + 4;
    for i in 0..4 {
        t.write(i * BLOCK, BLOCK);
    }
    t.until("fl-b's acknowledgements", |t| t.acks == acks);
    t.pass(20 * MS);
    t.stuck = false;
    t.until("the writes", |t| t.done.len() == 4);
    t.pass(WINDOW - 20 * MS);
    t.settle();
    let log = judgements(&t);
    assert!(log.len() == 1 && log[0].contains(SLOW), "{log:?}");
    (t, start)
}

fn judgements(t: &Limited) -> Vec<String> {
    let lines = t.log.try_iter();
    lines.filter(|l| l.contains(": latency of ")).collect()
}

/// #47: as many writes as judge a node wait through its windows, which count none of them.
#[test]
fn held_writes_are_no_samples() {
    let (mut t, start) = slow_local_device("samples");
    for i in 0..4 {
        t.write(i * BLOCK, BLOCK);
    }
    for _ in 0..2 {
        t.pass(WINDOW);
        t.settle();
    }
    let log = judgements(&t);
    let lapsed = "not slow (unjudged_lapse): samples 0,";
    assert!(log.len() == 1 && log[0].contains(lapsed), "{log:?}");
    // Nor when they go out, long after they came.
    for n in 1..=4 {
        t.pass_to(start + n * SEC);
        t.until("the write", |t| t.done.len() as u64 == 4 + n);
    }
    t.pass(WINDOW);
    t.settle();
    assert_eq!(judgements(&t), [""; 0]);
}

/// The fast path refuses a read that another member serves better, for nothing: the queue charges
/// it.
#[test]
fn a_fast_read_that_another_member_serves_is_charged_once() {
    let (mut t, start) = slow_local_device("better");
    t.pass_to(start + 2 * SEC);
    let ended = t.done.len();
    assert_eq!(t.fast_read(0, true), None);
    t.read(0);
    assert_eq!(t.fast_read(BLOCK, true), None);
    t.read(BLOCK);
    t.settle();
    assert_eq!(t.engine.qos_due(), None, "charged twice");
    t.until("the reads", |t| t.done.len() == ended + 2);
    t.read(0);
    t.settle();
    assert!(t.engine.qos_due().is_some());
}
