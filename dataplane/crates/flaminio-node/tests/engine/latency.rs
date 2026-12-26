//! The judgement of a volume's nodes in the engine (docs/issues/47): the log, and the reads of a
//! slow local device. The target's clock stands still but where a test moves it, so a write takes
//! as long as the test says, however slow the machine is.

use super::*;
use flaminio_net::frame::Frame;
use flaminio_node::clock::{ClockDomain, ClockFault, ClockQualification, ClockReading};
use flaminio_node::engine::{FastLocal, LocalRead, latency_line};
use flaminio_node::net::NetEvent;
use flaminio_repl::latency::{LatencyConfig, LatencyJudgement};
use flaminio_store::{BlockDevice, DeferredDevice};
use std::sync::atomic::{AtomicU64, Ordering};

const MS: u64 = 1_000;
const WINDOW: u64 = 1_000 * MS;
const BLOCK: u64 = 4096;
/// The writes of a window, and the fewest that judge a node.
const WRITES: u64 = 4;
/// A block that only the attach writes to.
const READ: u64 = 9 * BLOCK;

fn config() -> LatencyConfig {
    LatencyConfig {
        window: WINDOW,
        min_samples: WRITES,
        lapse: 2,
        hold_cap: 2,
        ..LatencyConfig::default()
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

/// fl-a, driven by hand on a device whose commits the test completes, and fl-b. Both have "v".
struct Two {
    engine: Engine<DeferredDevice>,
    rx: mpsc::Receiver<Input>,
    clock: Arc<Clock>,
    log: mpsc::Receiver<String>,
    model: Arc<Mutex<Model>>,
    signer: Ed25519KeyPair,
    dir: std::path::PathBuf,
    _b: Node,
    /// The attach.
    generation: u64,
    next_op: u64,
    /// fl-a's commits stay in flight.
    stuck: bool,
    /// Local reads wait in `reads`.
    keep_reads: bool,
    reads: Vec<LocalRead>,
    local_reads: usize,
    /// Requests that fl-b acknowledged: writes, once the attach is done.
    acks: u64,
    /// fl-b's acknowledgements wait here.
    held: Option<Vec<Input>>,
    /// The session with fl-b.
    open: bool,
    buf: Vec<u8>,
    done: BTreeSet<u64>,
    attached: u64,
}

impl Two {
    fn new(name: &str) -> Self {
        let mut t = Self::start(name, config()).unwrap();
        t.attach(2);
        assert_eq!(t.logged(), [""; 0]);
        t
    }

    fn start(name: &str, latency: LatencyConfig) -> Result<Self, &'static str> {
        let dir = std::env::temp_dir().join(format!("flaminio-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let ids = identities(&dir);
        let signer = Ed25519KeyPair::from_seed_unchecked(&[47; 32]).unwrap();
        let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
        let model = Arc::new(Mutex::new(Model::default()));
        let any = || TcpListener::bind((LOCALHOST, 0)).unwrap();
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
            // Longer than any test lets pass.
            timing: Timing {
                lease: 20 * WINDOW,
                ..quiet()
            },
            max_io: 64,
            heartbeat: None,
            max_maintenance: 0,
            latency: Some(latency),
        };
        let meta = Box::new(FakeMeta {
            node: "fl-a".into(),
            model: model.clone(),
            inbox: tx,
        });
        let device = DeferredDevice::new(store().into_device());
        let store = Store::open(device, StoreConfig::default()).unwrap();
        let service = ReplicaService::new(store);
        let mut engine = Engine::new(cfg, service, net, meta, domain, NONCE).inspect_err(|_| {
            let _ = std::fs::remove_dir_all(&dir);
        })?;
        engine.set_async_commits(true);
        engine.set_commit_target_bytes(0);
        let (log_tx, log) = mpsc::channel();
        engine.set_log(Box::new(move |line| {
            let _ = log_tx.send(line.to_string());
        }));
        both_registered(&model);
        model.lock().unwrap().volume = Some(volume(&["fl-a", "fl-b"], 2));
        Ok(Self {
            engine,
            rx,
            clock,
            log,
            model,
            signer,
            dir,
            _b: b,
            generation: 0,
            next_op: 1,
            stuck: false,
            keep_reads: false,
            reads: Vec::new(),
            local_reads: 0,
            acks: 0,
            held: None,
            open: false,
            buf: vec![0; BLOCK as usize],
            done: BTreeSet::new(),
            attached: 0,
        })
    }

    fn attach(&mut self, epoch: u64) {
        if self.generation > 0 {
            self.engine.handle(Input::Detach {
                volume: "v".into(),
                generation: self.generation,
            });
        }
        self.model.lock().unwrap().volume.as_mut().unwrap().epoch = epoch;
        self.generation += 1;
        self.engine.handle(Input::Attach {
            kind: Kind::Client,
            generation: self.generation,
            volume: "v".into(),
            proof: proof(&self.signer, token(&self.signer, "v", epoch, "fl-a")).unwrap(),
        });
        // A target waits for the lease of the one before, and connects again to a replica that
        // was not ready. That takes the clock, which can run ahead of the network: fl-b may leave
        // the ISR meanwhile, and join it again.
        self.open = false;
        let deadline = Instant::now() + Duration::from_secs(60);
        while self.attached != epoch
            || !self.open
            || isr(&self.model).iter().any(|c| c.len() < 2)
            || !self.reads_fast(READ)
            || !self.reads_fast(CHUNK)
        {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for the attach"
            );
            self.pass(100 * MS);
            self.turn();
            thread::sleep(Duration::from_millis(1));
        }
        // Its answer is the last that fl-b owes: from here on, each is a test's write.
        let data = pattern(1, BLOCK).into();
        let offset = READ;
        let op = self.submit(Io::Write { offset, data });
        self.until("the first write", |t| t.done.contains(&op));
        // The windows of the tests hold their own writes only.
        self.end_window();
    }

    /// One turn, after the inputs that arrived.
    fn turn(&mut self) {
        while let Ok(i) = self.rx.try_recv() {
            if let Some(held) = &mut self.held
                && matches!(
                    &i,
                    Input::Net(NetEvent::Reply {
                        frame: Frame::Ok { .. },
                        ..
                    })
                )
            {
                held.push(i);
                continue;
            }
            match &i {
                Input::Net(NetEvent::Lost { .. }) => self.open = false,
                Input::Net(NetEvent::Reply { frame, .. }) => match frame {
                    Frame::Ok { .. } => self.acks += 1,
                    Frame::Fenced { .. } | Frame::FencedIdentity { .. } => self.open = true,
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
                Output::Attached { epoch, .. } => self.attached = epoch,
                Output::AttachFailed { why, .. } => panic!("{why}"),
                Output::LocalRead(lr) => {
                    self.local_reads += 1;
                    self.reads.push(lr);
                }
                Output::Piece { at, data, .. } => {
                    self.buf[at..at + data.len()].copy_from_slice(&data)
                }
                Output::Done { op, result, .. } => {
                    result.unwrap();
                    assert!(self.done.insert(op));
                }
                _ => {}
            }
        }
        if !self.keep_reads {
            self.serve_reads();
        }
    }

    fn serve_reads(&mut self) {
        for lr in std::mem::take(&mut self.reads) {
            let piece = &mut self.buf[lr.at..lr.at + lr.len];
            let plan = self.engine.plan_local_read(&lr, piece).unwrap();
            for r in plan.reads() {
                let to = &mut piece[r.buf_offset..r.buf_offset + r.len];
                self.engine.device().read_at(r.device_offset, to).unwrap();
            }
            let ok = plan.verify(piece).is_ok();
            self.engine.local_read_done(&lr, Some(plan), ok);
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

    fn submit(&mut self, io: Io) -> u64 {
        let op = self.next_op;
        self.next_op += 1;
        self.engine.handle(Input::Io {
            generation: self.generation,
            volume: "v".into(),
            op,
            io,
        });
        op
    }

    /// Writes the first blocks of chunk 0, and lets time pass until fl-a's device has them, which
    /// fl-b has at once.
    fn write_all(&mut self, takes: u64) {
        self.begin_writes();
        self.pass(takes);
        self.end_writes();
    }

    /// Returns with the writes acknowledged by fl-b, and in flight on fl-a.
    fn begin_writes(&mut self) {
        self.stuck = true;
        let acks = self.acks + WRITES;
        for i in 0..WRITES {
            let data = pattern(7, BLOCK).into();
            let offset = i * BLOCK;
            self.submit(Io::Write { offset, data });
        }
        self.until("fl-b's acknowledgements", |t| t.acks == acks);
        assert!(self.engine.device().in_flight());
    }

    fn end_writes(&mut self) {
        self.stuck = false;
        let last = self.next_op;
        self.until("the writes", |t| (1..last).all(|op| t.done.contains(&op)));
    }

    fn pass(&self, time: u64) {
        self.clock.0.fetch_add(time, Ordering::SeqCst);
    }

    fn end_window(&mut self) {
        let now = self.clock.0.load(Ordering::SeqCst);
        self.pass(WINDOW - now % WINDOW);
        self.turn();
    }

    fn slow_window(&mut self) {
        self.write_all(20 * MS);
        self.end_window();
    }

    fn quick_window(&mut self) {
        self.write_all(0);
        self.end_window();
    }

    /// The judgements logged since the last call. The attach may log a resync of fl-b.
    fn logged(&self) -> Vec<String> {
        let lines = self.log.try_iter();
        lines.filter(|l| l.contains(": latency of ")).collect()
    }

    /// Of a block that both have, on the caller's thread.
    fn fast_read(&mut self, offset: u64) -> Option<FastLocal> {
        self.engine
            .try_fast_read("v", self.generation, offset, BLOCK)
    }

    fn end_fast_read(&mut self, read: FastLocal) -> bool {
        self.engine
            .finish_fast_read("v", self.generation, read, true)
            .is_some()
    }

    fn reads_fast(&mut self, offset: u64) -> bool {
        self.fast_read(offset)
            .is_some_and(|read| self.end_fast_read(read))
    }

    /// Reads [`READ`] through the queue: whether fl-a's device served it.
    fn read_locally(&mut self) -> bool {
        let before = self.local_reads;
        self.buf.fill(0);
        let op = self.submit(Io::ReadDirect {
            offset: READ,
            len: BLOCK,
        });
        self.until("the read", |t| t.done.contains(&op));
        assert_eq!(self.buf, pattern(1, BLOCK));
        self.local_reads > before
    }
}

impl Drop for Two {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

const SLOW: &str = "flaminio-node: v: latency of fl-a at epoch 2: slow for at least 1 windows: \
                    samples 4, behind 4, late 15000 us, median (estimate) 20479 us, others 0 us";
const QUICK: &str = "flaminio-node: v: latency of fl-a at epoch 2: not slow: samples 4, behind 0, \
                     late 0 us, median (estimate) 0 us, others 0 us";

/// S9: the reads of a slow local device leave the fast path and go to fl-b, and return after the
/// fault.
#[test]
fn reads_leave_a_slow_local_device_and_return() {
    let mut t = Two::new("latency-local");
    t.quick_window();
    assert!(t.reads_fast(READ) && t.read_locally());

    t.slow_window();
    assert_eq!(t.logged(), [SLOW]);
    assert!(!t.reads_fast(READ) && !t.read_locally());

    t.quick_window();
    assert_eq!(t.logged(), [QUICK]);
    assert!(t.reads_fast(READ) && t.read_locally());
}

/// S12: the line names the node that is slow, not the target's. The local reads stay.
#[test]
fn a_slow_peer_is_named_in_the_log() {
    let mut t = Two::new("latency-peer");
    t.held = Some(Vec::new());
    for i in 0..WRITES {
        let data = pattern(7, BLOCK).into();
        let offset = i * BLOCK;
        t.submit(Io::Write { offset, data });
    }
    t.until("fl-b's acknowledgements", |t| {
        t.held.as_ref().unwrap().len() as u64 == WRITES
    });
    // fl-a's own commits take turns, not time.
    for _ in 0..4 * WRITES {
        t.turn();
    }
    t.pass(20 * MS);
    for i in t.held.take().unwrap() {
        t.engine.handle(i);
    }
    t.end_writes();
    t.end_window();
    assert_eq!(t.logged(), [SLOW.replace("fl-a", "fl-b")]);
    assert!(t.reads_fast(READ) && t.read_locally());
}

/// S10: a read under way when fl-a becomes slow ends where it is. One still queued goes where the
/// judgement says when it starts.
#[test]
fn a_change_of_judgement_leaves_the_reads_under_way() {
    let mut t = Two::new("latency-under-way");
    // A read has its blocks to itself.
    let other = READ + BLOCK;
    let fast = t.fast_read(other).unwrap();
    t.keep_reads = true;
    t.buf.fill(0);
    let sent = t.submit(Io::ReadDirect {
        offset: READ,
        len: BLOCK,
    });
    t.until("the local read", |t| !t.reads.is_empty());
    t.begin_writes();
    // Behind the write of its block.
    let queued = t.submit(Io::ReadDirect {
        offset: 0,
        len: BLOCK,
    });
    t.end_window();
    let log = t.logged();
    assert!(log.len() == 1 && log[0].contains("fl-a at epoch 2: slow"));

    assert!(t.end_fast_read(fast));
    assert!(!t.reads_fast(other));
    assert!(!t.done.contains(&sent) && !t.done.contains(&queued));
    t.serve_reads();
    t.until("the read sent before", |t| t.done.contains(&sent));
    assert_eq!(t.buf, pattern(1, BLOCK));
    assert_eq!(t.local_reads, 1);
    t.end_writes();
    assert!(t.done.contains(&queued));
    assert_eq!((t.local_reads, &t.buf), (1, &pattern(7, BLOCK)));
}

/// S12: a line for each change, and none for a window that changes nothing.
#[test]
fn each_change_of_judgement_is_logged_once() {
    let mut t = Two::new("latency-log");
    t.quick_window();
    assert_eq!(t.logged(), [""; 0]);
    t.slow_window();
    assert_eq!(t.logged(), [SLOW]);
    t.slow_window();
    t.slow_window();
    assert_eq!(t.logged(), [""; 0]);
    t.quick_window();
    assert_eq!(t.logged(), [QUICK]);
    t.quick_window();
    assert_eq!(t.logged(), [""; 0]);
    t.slow_window();
    assert_eq!(
        t.logged(),
        [SLOW.replace("at least 1 windows", "at least 2 windows")]
    );
    // Two windows without a write.
    t.end_window();
    assert_eq!(t.logged(), [""; 0]);
    t.end_window();
    assert_eq!(
        t.logged(),
        [
            "flaminio-node: v: latency of fl-a at epoch 2: not slow (unjudged_lapse): samples 0, \
          behind 0, late 0 us, median (estimate) - us, others - us"
        ]
    );
    t.end_window();
    assert_eq!(t.logged(), [""; 0]);
}

/// S5: the volume's next target knows nothing of what this one judged.
#[test]
fn a_target_that_an_attach_replaces_leaves_no_judgement() {
    let mut t = Two::new("latency-replaced");
    t.slow_window();
    t.quick_window();
    t.slow_window();
    let holds = |log: Vec<String>| log.iter().filter(|l| l.contains("2 windows")).count();
    assert_eq!(holds(t.logged()), 1);
    assert!(!t.reads_fast(READ));

    t.attach(3);
    assert!(t.reads_fast(READ) && t.read_locally());
    t.quick_window();
    assert_eq!(t.logged(), [""; 0]);
    t.slow_window();
    assert_eq!(t.logged(), [SLOW.replace("epoch 2", "epoch 3")]);
}

#[test]
fn an_engine_does_not_start_with_a_refused_latency_configuration() {
    let refused = LatencyConfig {
        window: 0,
        ..config()
    };
    let why = Two::start("latency-refused", refused).err();
    assert_eq!(why, Some("the latency window is empty"));
}

/// S12: the forms that the lab check parses.
#[test]
fn the_latency_line_is_fixed() {
    let slow = LatencyJudgement {
        node: 1,
        slow: true,
        lapsed: false,
        hold_windows: 8,
        window_end: 5_000_000,
        samples: 412,
        behind: 410,
        late_us: 4_871_000,
        median_us_estimate: Some(114_687),
        peer_median_us_estimate: Some(895),
    };
    let line = |j: &LatencyJudgement| latency_line("vol-1", "fl-b", 7, j);
    let head = "flaminio-node: vol-1: latency of fl-b at epoch 7:";
    let figures = "samples 412, behind 410, late 4871000 us";
    assert_eq!(
        line(&slow),
        format!(
            "{head} slow for at least 8 windows: {figures}, median (estimate) 114687 us, others \
             895 us"
        )
    );
    let quick = LatencyJudgement {
        slow: false,
        median_us_estimate: None,
        peer_median_us_estimate: None,
        ..slow
    };
    assert_eq!(
        line(&quick),
        format!("{head} not slow: {figures}, median (estimate) - us, others - us")
    );
    // Too few samples to judge by have a median as well.
    let lapsed = LatencyJudgement {
        slow: false,
        lapsed: true,
        ..slow
    };
    assert_eq!(
        line(&lapsed),
        format!(
            "{head} not slow (unjudged_lapse): {figures}, median (estimate) 114687 us, others \
             895 us"
        )
    );
}
