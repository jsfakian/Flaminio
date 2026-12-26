//! The scrub pass beside the engine's other work (docs/issues/46). The driver's own tests, with a
//! clock under test, are in `src/scrub/tests.rs`.

use super::*;
use flaminio_format::checksum::block_checksums;
use flaminio_node::clock::ClockFault;
use flaminio_node::scrub::{
    ScrubAnswer, ScrubConfig, ScrubEnd, ScrubPass, ScrubRead, ScrubReader, ScrubReport, ScrubStatus,
};
use flaminio_store::{BlockDevice, ScrubFindingKind};

#[cfg(feature = "lab-tools")]
#[path = "fixture.rs"]
mod fixture;

/// Keeps the reads for the test to answer, or not.
#[derive(Clone, Default)]
struct Held(Arc<Mutex<Vec<ScrubRead>>>);

impl ScrubReader for Held {
    fn submit(&self, read: ScrubRead) {
        self.0.lock().unwrap().push(read);
    }
}

impl Held {
    fn count(&self) -> usize {
        self.0.lock().unwrap().len()
    }

    /// Does the read that is out and answers it, as the reader's thread does.
    fn answer(&self, engine: &mut Engine<MemDevice>) -> bool {
        let Some(read) = self.0.lock().unwrap().pop() else {
            return false;
        };
        let mut buf = vec![0; read.len];
        engine.device().read_at(read.offset, &mut buf).unwrap();
        engine.handle(Input::ScrubDone {
            id: read.id,
            result: Ok(block_checksums(&buf)),
        });
        true
    }
}

fn enable(engine: &mut Engine<MemDevice>) -> Held {
    let held = Held::default();
    let cfg = ScrubConfig::new(1024, None).unwrap();
    engine.enable_scrub(Box::new(held.clone()), cfg, Instant::now());
    held
}

fn start(engine: &mut Engine<MemDevice>) -> ScrubAnswer {
    let (reply, answer) = mpsc::channel();
    engine.handle(Input::ScrubStart { reply });
    answer.try_recv().unwrap()
}

fn stop(engine: &mut Engine<MemDevice>) -> ScrubAnswer {
    let (reply, answer) = mpsc::channel();
    engine.handle(Input::ScrubStop { reply });
    answer.try_recv().unwrap()
}

fn status(engine: &mut Engine<MemDevice>) -> ScrubStatus {
    let (reply, answer) = mpsc::channel();
    engine.handle(Input::ScrubStatus { reply });
    answer.try_recv().unwrap()
}

fn report(engine: &mut Engine<MemDevice>) -> ScrubReport {
    status(engine).scrub.expect("a scrub")
}

/// Runs the pass to its end, with nothing else to do.
fn finish(engine: &mut Engine<MemDevice>, held: &Held) -> ScrubPass {
    let deadline = Instant::now() + Duration::from_secs(20);
    while report(engine).running.is_some() {
        assert!(Instant::now() < deadline, "the pass does not end");
        if !held.answer(engine) {
            engine.scrub_step(Instant::now());
        }
    }
    report(engine).last.unwrap()
}

/// The directory of a test's identities, and what a node needs of them.
struct Lab {
    dir: std::path::PathBuf,
    ids: BTreeMap<&'static str, Files>,
    signer: Ed25519KeyPair,
    model: Arc<Mutex<Model>>,
}

impl Lab {
    fn new(name: &str) -> Self {
        let dir =
            std::env::temp_dir().join(format!("flaminio-scrub-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        Self {
            ids: identities(&dir),
            dir,
            signer: Ed25519KeyPair::from_seed_unchecked(&[46; 32]).unwrap(),
            model: Arc::default(),
        }
    }

    fn key(&self) -> TokenKey {
        TokenKey::from_raw(self.signer.public_key().as_ref()).unwrap()
    }

    fn engine(
        &self,
        name: &str,
        timing: Timing,
        heartbeat: Option<Duration>,
    ) -> (Engine<MemDevice>, mpsc::Receiver<Input>) {
        let model = self.model.clone();
        hand_driven(name, &self.ids[name], self.key(), model, timing, heartbeat)
    }

    /// An engine whose store has a volume of its own, written and detached.
    fn written(&self) -> (Engine<MemDevice>, mpsc::Receiver<Input>) {
        let (mut engine, rx) = self.engine("fl-a", quiet(), Some(Duration::from_millis(5)));
        self.model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));
        attach(&mut engine, &rx, &self.signer, 2);
        write_at_0(&mut engine, &rx, 1, pattern(1, MIB));
        detach(&mut engine, &rx);
        (engine, rx)
    }
}

impl Drop for Lab {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

fn detach(engine: &mut Engine<MemDevice>, rx: &mpsc::Receiver<Input>) {
    engine.handle(Input::Detach {
        volume: "v".into(),
        generation: 1,
    });
    let want = |o: &Output| matches!(o, Output::Detached { .. });
    drive(engine, rx, &mut [], &mut |_, _, _| {}, &want);
}

#[test]
fn a_node_without_a_reader_has_no_scrub() {
    let lab = Lab::new("none");
    let (mut engine, _rx) = lab.engine("fl-a", quiet(), None);
    assert_eq!(start(&mut engine), ScrubAnswer::Unavailable);
    assert_eq!(stop(&mut engine), ScrubAnswer::Unavailable);
    let want = ScrubStatus {
        disk: Uuid([1; 16]),
        scrub: None,
    };
    assert_eq!(status(&mut engine), want);
    engine.scrub_step(Instant::now());
    assert_eq!(engine.scrub_due(), None);
    // As without a scrub in the program: a read that no one asked for.
    let result = Ok(vec![1]);
    engine.handle(Input::ScrubDone { id: 1, result });
}

/// A read that is out across an attach, client I/O and a detach, while heartbeats go on. Then the
/// pass goes on, over a store whose replicas have no target.
#[test]
fn a_held_read_outlives_an_attach_and_a_detach() {
    let lab = Lab::new("attach");
    let (mut engine, rx) = lab.written();
    let held = enable(&mut engine);
    assert_eq!(start(&mut engine), ScrubAnswer::Started(1));
    engine.scrub_step(Instant::now());
    assert_eq!(held.count(), 1);

    let model = &lab.model;
    model.lock().unwrap().volume.as_mut().unwrap().epoch = 3;
    attach(&mut engine, &rx, &lab.signer, 3);
    // In chunk 0, whose first cluster is being read.
    write_at_0(&mut engine, &rx, 2, pattern(2, 8192));
    model.lock().unwrap().heartbeats.clear();
    let deadline = Instant::now() + Duration::from_secs(20);
    while !model.lock().unwrap().heartbeats.contains_key("fl-a") {
        assert!(Instant::now() < deadline, "no heartbeat");
        pump(&mut engine, &rx);
        engine.scrub_step(Instant::now());
        assert_eq!(engine.scrub_due(), None, "a read is out");
    }
    detach(&mut engine, &rx);
    assert_eq!((held.count(), report(&mut engine).last), (1, None));

    let pass = finish(&mut engine, &held);
    assert_eq!(pass.ended.unwrap().1, ScrubEnd::Complete);
    // The two blocks written meanwhile, or their cluster.
    assert!(pass.skipped >= 2, "{pass:?}");
    assert_eq!((pass.checked + pass.skipped, pass.findings), (256, vec![]));
}

/// Two nodes on threads of their own, a pass's read held on each: writes and the sessions'
/// heartbeats go on for longer than a lease, and no member is lost.
#[test]
fn held_reads_hold_neither_the_target_nor_a_replica() {
    let lab = Lab::new("held");
    let start_one = |name| {
        let (held, listener) = (Held::default(), TcpListener::bind((LOCALHOST, 0)).unwrap());
        let reader = Box::new(held.clone());
        let (files, model) = (&lab.ids[name], lab.model.clone());
        let node = start_node_with(
            listener,
            [1; 16],
            name,
            files,
            lab.key(),
            model,
            store(),
            short(),
            |engine| engine.enable_scrub(reader, ScrubConfig::default(), Instant::now()),
        );
        (node, held)
    };
    let nodes = [start_one("fl-a"), start_one("fl-b")];
    both_registered(&lab.model);
    lab.model.lock().unwrap().volume = Some(volume(&["fl-a", "fl-b"], 2));
    let a = &nodes[0].0;
    let capability = token(&lab.signer, "v", 2, "fl-a");
    assert_eq!(attach_result(a, &lab.signer, capability), Ok(2));
    let write = |op: u64| {
        let bytes = pattern(op as u8, 4096);
        let (offset, data) = (op % 16 * 4096, bytes.clone().into());
        a.io(op, Io::Write { offset, data });
        (offset, bytes)
    };
    write(1);

    for (node, held) in &nodes {
        let (reply, answer) = mpsc::channel();
        node.inputs.send(Input::ScrubStart { reply }).unwrap();
        let answer = answer.recv_timeout(Duration::from_secs(10)).unwrap();
        assert_eq!(answer, ScrubAnswer::Started(1));
        // The thread steps by itself.
        let deadline = Instant::now() + Duration::from_secs(10);
        while held.count() == 0 {
            assert!(Instant::now() < deadline, "no read issued");
            thread::sleep(Duration::from_millis(1));
        }
    }
    let begun = Instant::now();
    let mut op = 2;
    while begun.elapsed() < Duration::from_micros(2 * short().lease) {
        let (offset, bytes) = write(op);
        let read = a.io(op + 1, Io::Read { offset, len: 4096 });
        assert_eq!(read.unwrap(), bytes);
        op += 2;
        thread::sleep(Duration::from_millis(5));
    }
    assert_eq!(isr(&lab.model), vec![vec!["fl-a", "fl-b"]; 2]);
    assert!(lab.model.lock().unwrap().batches.is_empty());
    assert!(nodes.iter().all(|(_, held)| held.count() == 1));
}

/// What a run of two nodes leaves for others to see.
#[derive(Debug, PartialEq)]
struct Trace {
    /// Client operations and their results.
    done: Vec<String>,
    /// Each node's metadata calls, sorted: the two nodes' order is a race.
    calls: Vec<String>,
    isr: Vec<Vec<String>>,
    /// Each node's copies with their fences, its sessions so far, its store's use, and the writes
    /// to its disk but for the test's own.
    nodes: Vec<String>,
}

/// A replicated volume written and read on two engines driven by hand, with a pass on each of
/// them if `scrub`, and in it a block of the member's disk damaged if `damage`.
fn replicated(name: &str, scrub: bool, damage: bool) -> Trace {
    let lab = Lab::new(name);
    let mut nodes = ["fl-a", "fl-b"].map(|n| lab.engine(n, quiet(), None));
    let helds = nodes.each_mut().map(|(e, _)| enable(e));
    let mut buf = vec![0; 64 << 10];
    let mut done = Vec::new();
    let mut damaged = false;
    // Turns both until `want`, doing the reads of the passes and of the client.
    let mut until = |nodes: &mut [(Engine<MemDevice>, mpsc::Receiver<Input>); 2],
                     want: &mut dyn FnMut(&Output) -> bool| {
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            assert!(Instant::now() < deadline, "timed out");
            let mut found = false;
            for (i, (engine, rx)) in nodes.iter_mut().enumerate() {
                let out = pump(engine, rx);
                engine.scrub_step(Instant::now());
                if let Some(read) = helds[i].0.lock().unwrap().first()
                    && (i, damage, damaged) == (1, true, false)
                {
                    // Block 1 of what it reads first: chunk 0's, which is not written again.
                    damaged = true;
                    let at = read.offset + 4096;
                    engine.device().write_at(at, &[0xEE; 4096]).unwrap();
                }
                helds[i].answer(engine);
                for o in out {
                    if let Output::LocalRead(lr) = o {
                        serve_local_read(engine, &mut buf, &lr, false);
                        continue;
                    }
                    found |= want(&o);
                    if let Output::Done { op, result, .. } = &o {
                        done.push(format!("{op}: {result:?}"));
                    }
                }
            }
            if found {
                return;
            }
        }
    };
    let deadline = Instant::now() + Duration::from_secs(20);
    // Each engine has its registration's answer: before it, a node refuses sessions, and the target
    // tries again only after a request timeout.
    while (nodes.iter()).any(|(e, _)| e.service().store_generation() == 0) {
        assert!(Instant::now() < deadline, "not registered");
        nodes.iter_mut().for_each(|(e, rx)| drop(pump(e, rx)));
    }
    lab.model.lock().unwrap().volume = Some(volume(&["fl-a", "fl-b"], 2));
    nodes[0].0.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(&lab.signer, token(&lab.signer, "v", 2, "fl-a")).unwrap(),
    });
    until(&mut nodes, &mut |o| matches!(o, Output::Attached { .. }));

    let mut io = |nodes: &mut [_; 2], op: u64, io: Io| {
        let nodes: &mut [(Engine<MemDevice>, mpsc::Receiver<Input>); 2] = nodes;
        nodes[0].0.handle(Input::Io {
            volume: "v".into(),
            generation: 1,
            op,
            io,
        });
        until(
            nodes,
            &mut |o| matches!(o, Output::Done { op: d, .. } if *d == op),
        );
    };
    let write = |op: u64, offset, len| Io::Write {
        offset,
        data: pattern(op as u8, len).into(),
    };
    io(&mut nodes, 1, write(1, 0, MIB));
    if scrub {
        for (engine, _) in &mut nodes {
            assert_eq!(start(engine), ScrubAnswer::Started(1));
        }
    }
    for op in 2..30 {
        io(&mut nodes, op, write(op, CHUNK + op % 8 * 8192, 8192));
        let (offset, len) = (512 << 10, 4096);
        io(&mut nodes, 100 + op, Io::Read { offset, len });
    }
    if scrub {
        for (i, (engine, _)) in nodes.iter_mut().enumerate() {
            let pass = finish(engine, &helds[i]);
            assert_eq!(pass.ended.unwrap().1, ScrubEnd::Complete);
            assert!(pass.checked >= 255);
            let found: Vec<_> = pass.findings.iter().map(|f| (f.block, f.kind)).collect();
            let want = [(1, ScrubFindingKind::Mismatch)];
            assert_eq!(found, want[..usize::from(damage && i == 1)]);
        }
    }
    // The target and the member go on after the finding.
    io(&mut nodes, 200, write(200, 2 * MIB, 8192));

    let m = lab.model.lock().unwrap();
    // The sweeps go by the clock.
    let timed = |c: &Call| matches!(c, Call::ListTombstones(_) | Call::ListReleases(_));
    let mut calls: Vec<String> = (m.calls.iter())
        .filter(|(_, c)| !timed(c))
        .map(|(n, c)| {
            let call = format!("{c:?}");
            format!("{n} {}", call.split(['(', ' ']).next().unwrap())
        })
        .collect();
    calls.sort();
    drop(m);
    Trace {
        done,
        calls,
        isr: isr(&lab.model),
        nodes: (nodes.iter().enumerate())
            .map(|(i, (e, _))| {
                let own = u64::from(damage && i == 1);
                let writes = e.device().mutations() - own;
                let s = e.service();
                let (copies, stats) = (s.copies(None), s.store().stats());
                format!(
                    "{copies:?} {} used {} quarantined {} writes {writes}",
                    s.sessions_started(),
                    stats.data_used,
                    stats.data_quarantined
                )
            })
            .collect(),
    }
}

/// Neither a pass nor what it finds on a member of the ISR changes anything that others see.
#[test]
fn a_pass_and_a_finding_change_nothing() {
    let without = replicated("without", false, false);
    assert_eq!(without.isr, vec![vec!["fl-a", "fl-b"]; 2]);
    assert_eq!(without.done.len(), 58);
    assert_eq!(replicated("pass", true, false), without);
    assert_eq!(replicated("finding", true, true), without);
}

/// As `Node::drive` will: it sleeps until `next_wakeup`, turns the targets only at `next_turn`,
/// and steps the scrub after either.
#[test]
fn a_wake_for_the_scrub_alone_needs_no_turn() {
    let lab = Lab::new("wake");
    let (mut engine, _rx) = lab.written();
    let held = Held::default();
    let begun = Instant::now();
    let hour = Duration::from_secs(3600);
    let cfg = ScrubConfig::new(1, Some(1)).unwrap();
    engine.enable_scrub(Box::new(held.clone()), cfg, begun);
    assert_eq!(engine.scrub_due(), Some(begun + hour));
    // The clock is the caller's.
    let mut now = begun + hour;
    engine.scrub_step(now - Duration::from_nanos(1));
    assert_eq!(held.count(), 0);
    // Neither a turn nor a flush, which queue threads make, does the scrub's work.
    engine.turn();
    engine.flush();
    assert_eq!(held.count(), 0);
    let mut reads = 0;
    loop {
        engine.scrub_step(now);
        assert!(engine.scrub_due().is_none_or(|due| due > now));
        if report(&mut engine).running.is_none() {
            break;
        }
        assert_eq!(held.count(), 1, "a wake at the due time reads");
        assert_eq!(engine.next_wakeup(), engine.next_turn());
        // Its answer comes at the process's own time, long before the test's.
        assert!(held.answer(&mut engine));
        reads += 1;
        let due = engine.scrub_due().unwrap();
        now = now.max(due);
    }
    assert_eq!(reads, 16);

    // Of the two deadlines, the earlier.
    assert_eq!(start(&mut engine), ScrubAnswer::Started(2));
    let due = engine.scrub_due().unwrap();
    assert!(engine.next_wakeup() <= due);
    engine.turn();
    assert!(engine.next_turn() > due);
    assert_eq!(engine.next_wakeup(), due);
}

#[test]
fn a_quarantined_clock_does_not_stop_a_pass() {
    let lab = Lab::new("quarantine");
    let (mut engine, rx) = lab.written();
    let held = enable(&mut engine);
    start(&mut engine);
    engine.scrub_step(Instant::now());
    assert_eq!(held.count(), 1);
    engine.clock_domain().quarantine(ClockFault::SampleFailed);
    pump(&mut engine, &rx);

    let pass = finish(&mut engine, &held);
    assert_eq!(pass.ended.unwrap().1, ScrubEnd::Complete);
    assert_eq!((pass.checked, pass.id), (256, 1));
    // And another starts, waits for its time and stops.
    assert_eq!(start(&mut engine), ScrubAnswer::Started(2));
    let due = engine.scrub_due().unwrap();
    assert!(engine.next_wakeup() <= due);
    assert_eq!(stop(&mut engine), ScrubAnswer::Stopping(2));
    assert_eq!(stop(&mut engine), ScrubAnswer::Idle);
    // The rest is still refused.
    let (reply, answer) = mpsc::channel();
    engine.handle(Input::DeleteReplicas {
        volume: "v".into(),
        reply: reply.into(),
    });
    assert!(answer.try_recv().unwrap().is_err());
    // The node's stop ends a pass here too.
    start(&mut engine);
    engine.scrub_step(engine.scrub_due().unwrap().max(Instant::now()));
    assert_eq!(held.count(), 1);
    assert!(!engine.handle(Input::Stop));
    let last = report(&mut engine).last.unwrap();
    assert_eq!((last.id, last.ended.unwrap().1), (3, ScrubEnd::Shutdown));
}

/// The node's stop ends the pass, and waits for no read.
#[test]
fn a_node_stops_with_a_read_out() {
    let lab = Lab::new("stop");
    let (mut engine, _rx) = lab.written();
    let held = enable(&mut engine);
    start(&mut engine);
    engine.scrub_step(Instant::now());
    assert_eq!(held.count(), 1);
    assert!(!engine.handle(Input::Stop));
    let last = report(&mut engine).last.unwrap();
    assert_eq!(last.ended.unwrap().1, ScrubEnd::Shutdown);
}
