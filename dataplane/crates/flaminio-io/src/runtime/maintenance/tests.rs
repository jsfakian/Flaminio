//! The node's half of the lifecycle, on the real `Node` and the real socket handler. The engine's
//! outputs are scripted, and its inputs read, except in the last tests, which run the engine.
use super::*;
use crate::control::ClockControl;
use crate::test_support::{
    Fixture, NONCE, OP, b64, credentials, initialization_credentials, proof, rawurl, token_key,
};
use flaminio_node::engine::Secret;
use flaminio_store::MemDevice;
use std::io::{BufRead, BufReader, Write};
use std::os::unix::net::UnixStream;
use std::sync::OnceLock;
use std::sync::atomic::AtomicU64;
use std::thread::{self, JoinHandle};

/// The epoch of the maintenance starts, and of the client attaches that follow.
const E: u64 = 8;
const CLIENT: u64 = 9;
const LATE: Duration = Duration::from_secs(31);
/// Of an attach with 20 000 ms.
const LIMIT: Duration = Duration::from_secs(20);
/// The main thread's wait, where a test lets it run out: on real time.
const SHORT: Duration = Duration::from_millis(20);

struct FakeClock {
    base: Instant,
    passed: Mutex<Duration>,
    gone: OnceLock<Arc<Condvar>>,
}
impl Clock for FakeClock {
    fn now(&self) -> Instant {
        self.base + *self.passed.lock().unwrap()
    }
}
impl FakeClock {
    fn advance(&self, by: Duration) {
        *self.passed.lock().unwrap() += by;
        self.gone.get().unwrap().notify_all();
    }
}

struct Dir(std::path::PathBuf);
impl Dir {
    fn new() -> Self {
        static NEXT: AtomicU64 = AtomicU64::new(0);
        let n = NEXT.fetch_add(1, Ordering::Relaxed);
        let name = format!("flaminio-maintenance-{}-{n}", std::process::id());
        Self(std::env::temp_dir().join(name))
    }
}
impl Drop for Dir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

type Script = Box<dyn FnOnce() + Send>;

struct World {
    node: Arc<Node<MemDevice>>,
    /// What the node sends to its engine, which these tests play.
    inputs: Mutex<mpsc::Receiver<Input>>,
    sent: Mutex<Vec<String>>,
    /// What the node hands to its main thread, which these tests run.
    starts: Mutex<mpsc::Receiver<Control>>,
    clock: Arc<FakeClock>,
    /// Runs at the next wake of the engine: the first of a start comes once its attach is queued.
    at_wake: Arc<Mutex<Option<Script>>>,
    marks: Mutex<RunMarks>,
    dir: Dir,
    asked: Mutex<Vec<JoinHandle<String>>>,
    /// Generation and epoch of each client reservation that reached the main thread.
    reserved: Arc<Mutex<Vec<(u64, u64)>>>,
}

fn attached(generation: u64) -> Output {
    Output::Attached {
        volume: "v".into(),
        generation,
        epoch: E,
        size: 1 << 20,
    }
}
fn mark(generation: u64) -> Output {
    Output::MarkEpoch {
        volume: "v".into(),
        generation,
        epoch: E,
    }
}
fn detached(volume: &str, generation: u64) -> Output {
    Output::Detached {
        volume: volume.into(),
        generation,
    }
}
fn maintain(volume: &str, epoch: u64) -> Output {
    let (token, handoff) = credentials(volume, "fl-a", epoch, 1, &NONCE);
    Output::Maintain {
        volume: volume.into(),
        epoch,
        token: Secret(token),
        handoff: Secret(handoff),
    }
}

fn eventually(what: &str, mut done: impl FnMut() -> bool) {
    let by = Instant::now() + Duration::from_secs(20);
    while !done() {
        assert!(Instant::now() < by, "never: {what}");
        thread::sleep(Duration::from_millis(1));
    }
}

/// A client attach of "v" by each of the socket's commands.
#[derive(Clone, Copy, Debug)]
enum Path {
    Attach,
    AttachWithin(u64),
    Operation,
    Init,
}
impl Path {
    fn line(self, epoch: u64) -> String {
        let (token, handoff) = credentials("v", "fl-a", epoch, 1, &NONCE);
        let plain = format!("attach v {} {}", b64(&token), rawurl(&handoff));
        match self {
            Self::Attach => plain,
            Self::AttachWithin(ms) => format!("{plain} {ms}"),
            Self::Operation => format!(
                "attach-operation v {OP} {} {}",
                rawurl(&token),
                rawurl(&handoff)
            ),
            Self::Init => {
                let (ticket, token, handoff) =
                    initialization_credentials("v", "fl-a", epoch, 1, OP, &NONCE);
                format!(
                    "attach-init v {OP} {} {} {}",
                    rawurl(&ticket),
                    rawurl(&token),
                    rawurl(&handoff)
                )
            }
        }
    }
}

impl World {
    fn new(start_limit: Duration) -> Arc<Self> {
        let fixture = Fixture::unattached(None);
        let (sender, inputs) = mpsc::channel();
        let at_wake: Arc<Mutex<Option<Script>>> = Default::default();
        let script = at_wake.clone();
        let mut runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            sender,
            Arc::new(move || {
                let script = script.lock().unwrap().take();
                if let Some(script) = script {
                    script();
                }
            }),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            7,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        );
        let clock = Arc::new(FakeClock {
            base: Instant::now(),
            passed: Mutex::default(),
            gone: OnceLock::new(),
        });
        Arc::get_mut(&mut runtime).unwrap().waits = Waits {
            clock: clock.clone(),
            start_limit,
            ..Default::default()
        };
        clock.gone.set(runtime.waits.gone.clone()).unwrap();
        let (tx, starts) = mpsc::channel();
        runtime.serve_maintenance(2, tx);
        let dir = Dir::new();
        Arc::new(Self {
            node: Arc::new(Node::new(
                fixture.engine,
                runtime,
                Arc::new(EventFd::new().unwrap()),
            )),
            inputs: Mutex::new(inputs),
            sent: Mutex::default(),
            starts: Mutex::new(starts),
            clock,
            at_wake,
            marks: Mutex::new(RunMarks::open(&dir.0).unwrap()),
            dir,
            asked: Mutex::default(),
            reserved: Arc::default(),
        })
    }

    fn runtime(&self) -> &Arc<Runtime> {
        &self.node.runtime
    }

    /// Everything sent to the engine so far.
    fn sent(&self) -> Vec<String> {
        let mut sent = self.sent.lock().unwrap();
        for input in self.inputs.lock().unwrap().try_iter() {
            sent.push(match input {
                Input::Attach {
                    volume,
                    proof,
                    generation,
                    kind: Kind::Maintenance,
                } => {
                    assert!(proof.matches_target(&volume, "fl-a", proof.claims().epoch));
                    format!("attach {volume} {generation}")
                }
                Input::Marked { volume, generation } => format!("marked {volume} {generation}"),
                Input::DetachMaintenance {
                    volume,
                    generation,
                    why,
                } => format!("end {volume} {generation}: {why}"),
                Input::MaintainFailed { volume, epoch } => format!("failed {volume} {epoch}"),
                _ => "another input".into(),
            });
        }
        sent.clone()
    }

    fn phase(&self) -> &'static str {
        let registry = self.runtime().registry.lock().unwrap();
        let entry = registry.maintenance.by_volume.get("v");
        entry.map_or("none", |e| e.phase.name())
    }

    fn places(&self) -> usize {
        let registry = self.runtime().registry.lock().unwrap();
        registry.maintenance.by_volume.len()
    }

    fn mark_file(&self) -> Option<String> {
        std::fs::read_to_string(self.dir.0.join("epochs/v")).ok()
    }

    fn at_wake(&self, script: impl FnOnce() + Send + 'static) {
        *self.at_wake.lock().unwrap() = Some(Box::new(script));
    }

    /// The main thread takes what the router handed to it.
    fn main_thread(&self) {
        loop {
            let Ok(Control::Maintain(start)) = self.starts.lock().unwrap().try_recv() else {
                return;
            };
            let mut marks = self.marks.lock().unwrap();
            self.runtime()
                .start_maintenance(start, &token_key(), &NONCE, &mut marks);
        }
    }

    fn start(self: &Arc<Self>, volume: &str) {
        self.node.route(vec![maintain(volume, E)]);
        self.main_thread();
    }

    /// Sends a line to the socket's handler, whose answer the thread gives.
    fn ask(&self, line: String) -> JoinHandle<String> {
        let (ctl, requests) = mpsc::channel();
        let (runtime, reserved) = (self.runtime().clone(), self.reserved.clone());
        thread::spawn(move || {
            // The main thread, for a client attach: it answers as if the device had started.
            let main = thread::spawn({
                let runtime = runtime.clone();
                move || {
                    for control in requests {
                        let Control::Attach {
                            reservation, reply, ..
                        } = control
                        else {
                            panic!("not an attach");
                        };
                        assert!(!runtime.registry.lock().unwrap().maintenance.holds("v"));
                        let (entry, epoch) =
                            (&reservation.entry, reservation.entry.proof.claims().epoch);
                        reserved.lock().unwrap().push((entry.generation, epoch));
                        reply.send("ok /dev/ublkb7".into()).unwrap();
                    }
                }
            });
            let clock = ClockControl {
                domain: runtime.clock.clone(),
                nonce: NONCE,
                key: token_key(),
            };
            let (mut client, server) = UnixStream::pair().unwrap();
            writeln!(client, "{line}").unwrap();
            crate::control::serve(server, &ctl, &runtime, &clock);
            drop(ctl);
            main.join().unwrap();
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            answer.trim_end().into()
        })
    }

    fn answer(&self, line: impl Into<String>) -> String {
        self.ask(line.into()).join().unwrap()
    }

    /// Asks, and goes on once the socket's thread waits for the entry or has answered.
    fn ask_waiting(&self, line: String) {
        let waiting = || self.runtime().waits.waiting.load(Ordering::SeqCst);
        let before = waiting();
        let asked = self.ask(line);
        eventually("a wait or an answer", || {
            waiting() > before || asked.is_finished()
        });
        self.asked.lock().unwrap().push(asked);
    }

    fn answers(&self) -> Vec<String> {
        let asked = std::mem::take(&mut *self.asked.lock().unwrap());
        asked.into_iter().map(|a| a.join().unwrap()).collect()
    }

    /// The target of "v" is starting, running or ending, its start's part of the main thread
    /// done. Its generation is 1.
    fn reach(self: &Arc<Self>, phase: &str) {
        let w = self.clone();
        self.at_wake(move || w.node.route(vec![mark(1)]));
        self.start("v");
        if phase != "starting" {
            self.node.route(vec![attached(1)]);
        }
        if phase == "ending" {
            let mut registry = self.runtime().registry.lock().unwrap();
            self.runtime()
                .end_maintenance(&mut registry, "v", 1, "a test");
        }
        assert_eq!((self.phase(), self.places()), (phase, 1));
    }
}

#[derive(Clone, Copy, Debug)]
enum Step {
    /// The main thread takes a `Maintain`; these steps come once its attach is queued, before it
    /// reads its waiter.
    Start(&'static [Step]),
    /// The same with a handoff of another process.
    BadStart,
    /// The engine's outputs of generation 1, routed.
    Mark,
    Attached,
    Detached,
    MarkAndDetached,
    AttachedAndDetached,
    /// No mark can be written.
    NoMarks,
    Root,
    Client(Path),
    /// The waits' clock moves on, and whoever waited answers.
    Pass(Duration),
    /// The main thread's time-out, when the entry is gone.
    LateTimeout,
    Is(&'static str),
}

fn walk(w: &Arc<World>, steps: &'static [Step]) {
    for step in steps {
        let route = |outputs| w.node.route(outputs);
        match *step {
            Step::Start(then) => {
                let inner = w.clone();
                w.at_wake(move || walk(&inner, then));
                w.start("v");
            }
            Step::BadStart => {
                let (token, handoff) = credentials("v", "fl-a", E, 1, &[84; 32]);
                route(vec![Output::Maintain {
                    volume: "v".into(),
                    epoch: E,
                    token: Secret(token),
                    handoff: Secret(handoff),
                }]);
                w.main_thread();
            }
            Step::Mark => route(vec![mark(1)]),
            Step::Attached => route(vec![attached(1)]),
            Step::Detached => route(vec![detached("v", 1)]),
            Step::MarkAndDetached => route(vec![mark(1), detached("v", 1)]),
            Step::AttachedAndDetached => route(vec![attached(1), detached("v", 1)]),
            Step::NoMarks => std::fs::remove_dir_all(w.dir.0.join("epochs")).unwrap(),
            Step::Root => w.ask_waiting("maintenance end v".into()),
            Step::Client(path) => w.ask_waiting(path.line(CLIENT)),
            Step::Pass(by) => {
                w.clock.advance(by);
                eventually("answers at the limit", || {
                    w.asked.lock().unwrap().iter().all(|a| a.is_finished())
                });
            }
            Step::LateTimeout => {
                let mut registry = w.runtime().registry.lock().unwrap();
                assert!(!w.runtime().end_maintenance(&mut registry, "v", 1, "late"));
            }
            Step::Is(phase) => assert_eq!(w.phase(), phase),
        }
    }
}

const OK: &str = "ok /dev/ublkb7";
const NOT_ENDED: &str = "error: v: the maintenance target did not end within 30 s";
const OUT_OF_TIME: &str =
    "error: v: the attach's time ran out waiting for the maintenance target to end";
const STALE: &str = "error: v: epoch: at or below the maintenance target's";

#[test]
fn maintenance_entry_lifecycle() {
    use Step::*;
    const ATTACH: &str = "attach v 1";
    const MARKED: &str = "marked v 1";
    const BY_ROOT: &str = "end v 1: ended by root";
    const BY_CLIENT: &str = "end v 1: a client attach";
    const NO_MARK: &str = "end v 1: its run mark failed";
    const TIMED_OUT: &str = "end v 1: its start timed out";
    const C: Step = Client(Path::Attach);
    struct Row {
        /// The design's row: state, event.
        name: &'static str,
        /// The main thread's time runs out in the row.
        short: bool,
        steps: &'static [Step],
        /// All that the engine was sent.
        sent: &'static [&'static str],
        then: &'static str,
        /// To the socket's commands, in order, once the entry is gone.
        answers: &'static [&'static str],
        marked: bool,
    }
    #[rustfmt::skip]
    let rows = [
        Row { name: "none: a Maintain passes", short: false, steps: &[Start(&[Is("starting"), Detached])], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "none: a Maintain is refused", short: false, steps: &[BadStart], sent: &["failed v 8"], then: "none", answers: &[], marked: false },
        Row { name: "starting: MarkEpoch, written", short: false, steps: &[Start(&[Mark])], sent: &[ATTACH, MARKED], then: "starting", answers: &[], marked: true },
        Row { name: "starting: MarkEpoch, failed", short: false, steps: &[NoMarks, Start(&[Mark])], sent: &[ATTACH, NO_MARK], then: "ending", answers: &[], marked: false },
        Row { name: "starting: time-out", short: true, steps: &[Start(&[])], sent: &[ATTACH, TIMED_OUT], then: "ending", answers: &[], marked: false },
        Row { name: "starting: Attached", short: false, steps: &[Start(&[Mark]), Attached], sent: &[ATTACH, MARKED], then: "running", answers: &[], marked: true },
        Row { name: "starting: Detached, refused", short: false, steps: &[Start(&[Detached, Is("none")])], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "starting: Detached, after Marked", short: false, steps: &[Start(&[Mark]), Detached], sent: &[ATTACH, MARKED], then: "none", answers: &[], marked: true },
        Row { name: "starting: Detached ahead of its Attached", short: false, steps: &[Start(&[Mark]), Detached, Attached], sent: &[ATTACH, MARKED], then: "none", answers: &[], marked: true },
        Row { name: "starting: Attached and Detached in one batch", short: false, steps: &[Start(&[Mark]), AttachedAndDetached], sent: &[ATTACH, MARKED], then: "none", answers: &[], marked: true },
        Row { name: "starting: root, before the mark", short: false, steps: &[Start(&[Root, Is("ending"), Detached])], sent: &[ATTACH, BY_ROOT], then: "none", answers: &["ok"], marked: false },
        Row { name: "starting: root, after the mark", short: false, steps: &[Start(&[Mark]), Root], sent: &[ATTACH, MARKED, BY_ROOT], then: "ending", answers: &["ok"], marked: true },
        Row { name: "starting: a client, before the mark", short: false, steps: &[Start(&[C, Is("ending"), Detached])], sent: &[ATTACH, BY_CLIENT], then: "none", answers: &[OK], marked: false },
        Row { name: "starting: a client, after the mark", short: false, steps: &[Start(&[Mark]), C], sent: &[ATTACH, MARKED, BY_CLIENT], then: "ending", answers: &[OK], marked: true },
        Row { name: "running: Detached", short: false, steps: &[Start(&[Mark]), Attached, Detached], sent: &[ATTACH, MARKED], then: "none", answers: &[], marked: true },
        Row { name: "running: root", short: false, steps: &[Start(&[Mark]), Attached, Root], sent: &[ATTACH, MARKED, BY_ROOT], then: "ending", answers: &["ok"], marked: true },
        Row { name: "running: a client", short: false, steps: &[Start(&[Mark]), Attached, C], sent: &[ATTACH, MARKED, BY_CLIENT], then: "ending", answers: &[OK], marked: true },
        Row { name: "ending: Attached", short: false, steps: &[Start(&[Mark]), Root, Attached], sent: &[ATTACH, MARKED, BY_ROOT], then: "ending", answers: &["ok"], marked: true },
        Row { name: "ending: Detached", short: false, steps: &[Start(&[Mark]), Attached, Root, Detached], sent: &[ATTACH, MARKED, BY_ROOT], then: "none", answers: &["ok"], marked: true },
        Row { name: "ending: MarkEpoch", short: false, steps: &[Start(&[Root, Mark])], sent: &[ATTACH, BY_ROOT], then: "ending", answers: &["ok"], marked: false },
        Row { name: "ending: time-out", short: true, steps: &[Start(&[Root])], sent: &[ATTACH, BY_ROOT], then: "ending", answers: &["ok"], marked: false },
        Row { name: "ending: time-out after a client", short: true, steps: &[Start(&[C])], sent: &[ATTACH, BY_CLIENT], then: "ending", answers: &[OK], marked: false },
        Row { name: "ending, timed out: a client", short: true, steps: &[Start(&[]), C], sent: &[ATTACH, TIMED_OUT], then: "ending", answers: &[OK], marked: false },
        Row { name: "ending: root", short: false, steps: &[Start(&[Mark]), Attached, C, Root], sent: &[ATTACH, MARKED, BY_CLIENT], then: "ending", answers: &[OK, "ok"], marked: true },
        Row { name: "ending: a client", short: false, steps: &[Start(&[Mark]), Attached, Root, C], sent: &[ATTACH, MARKED, BY_ROOT], then: "ending", answers: &["ok", OK], marked: true },
        Row { name: "ending: root past 30 s", short: false, steps: &[Start(&[Mark]), Attached, Root, Pass(LATE)], sent: &[ATTACH, MARKED, BY_ROOT], then: "ending", answers: &[NOT_ENDED], marked: true },
        Row { name: "ending: a client past 30 s", short: false, steps: &[Start(&[Mark]), Attached, C, Pass(LATE)], sent: &[ATTACH, MARKED, BY_CLIENT], then: "ending", answers: &[NOT_ENDED], marked: true },
        Row { name: "ending: a client past its own limit", short: false, steps: &[Start(&[Mark]), Attached, Client(Path::AttachWithin(20_000)), Pass(LIMIT)], sent: &[ATTACH, MARKED, BY_CLIENT], then: "ending", answers: &[OUT_OF_TIME], marked: true },
        Row { name: "gone: MarkEpoch behind the removal", short: false, steps: &[Start(&[MarkAndDetached])], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "gone: Detached from the waiter", short: false, steps: &[Start(&[Detached])], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "gone: time-out behind the removal", short: false, steps: &[Start(&[Detached]), LateTimeout], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "gone: root", short: false, steps: &[Start(&[Detached]), Root], sent: &[ATTACH], then: "none", answers: &["error: v: no maintenance target here"], marked: false },
        Row { name: "gone: a client", short: false, steps: &[Start(&[Detached]), C], sent: &[ATTACH], then: "none", answers: &[OK], marked: false },
        Row { name: "gone: Attached or MarkEpoch", short: false, steps: &[Start(&[Detached]), Mark, Attached], sent: &[ATTACH], then: "none", answers: &[], marked: false },
        Row { name: "gone: a second Detached", short: false, steps: &[Start(&[Mark]), Attached, Detached, Detached], sent: &[ATTACH, MARKED], then: "none", answers: &[], marked: true },
    ];
    for row in rows {
        let name = row.name;
        let w = World::new(if row.short { SHORT } else { METADATA_LIMIT });
        walk(&w, row.steps);
        assert_eq!(w.sent(), row.sent, "{name}");
        assert_eq!(w.phase(), row.then, "{name}");
        assert_eq!(w.places(), usize::from(row.then != "none"), "{name}");
        let mark = row.marked.then(|| format!("{E}\n"));
        assert_eq!(w.mark_file(), mark, "{name}");
        // While the entry stands, no client has reserved.
        if row.then != "none" {
            assert_eq!(*w.reserved.lock().unwrap(), [], "{name}");
        }
        // Its one end frees the place once, and whoever waits goes on.
        w.node.route(vec![detached("v", 1)]);
        assert_eq!((w.phase(), w.places()), ("none", 0), "{name}");
        assert_eq!(w.answers(), row.answers, "{name}");
        let clients = row.answers.iter().filter(|a| **a == OK).count();
        let reserved = vec![(2, CLIENT); clients];
        assert_eq!(*w.reserved.lock().unwrap(), reserved, "{name}");
        w.node.route(vec![detached("v", 1)]);
        assert_eq!(w.sent(), row.sent, "{name}: sent after the end");
        assert!(w.runtime().registry.lock().unwrap().entries.is_empty());
    }
}

#[test]
fn every_client_attach_path_ends_the_target_first() {
    const TEN: Path = Path::AttachWithin(10_000);
    for phase in ["starting", "running", "ending"] {
        for path in [Path::Attach, TEN, Path::Operation, Path::Init] {
            let case = format!("{path:?} over {phase}");
            let w = World::new(METADATA_LIMIT);
            w.reach(phase);
            let before = w.sent();
            for stale in [E - 1, E] {
                w.ask_waiting(path.line(stale));
                assert!(w.asked.lock().unwrap()[0].is_finished(), "{case}: waits");
                assert_eq!(w.answers(), [STALE], "{case}");
            }
            assert_eq!((w.phase(), w.sent()), (phase, before.clone()), "{case}");
            let mut ended = before;
            if phase != "ending" {
                ended.push("end v 1: a client attach".into());
            }
            // Just within the limit it waits; at the limit it is refused, and nothing is
            // reserved.
            let (limit, refusal) = match path {
                Path::AttachWithin(ms) => (Duration::from_millis(ms), OUT_OF_TIME),
                _ => (END_LIMIT, NOT_ENDED),
            };
            w.ask_waiting(path.line(CLIENT));
            w.clock.advance(limit - Duration::from_millis(1));
            thread::sleep(Duration::from_millis(5));
            assert!(!w.asked.lock().unwrap()[0].is_finished(), "{case}");
            w.clock.advance(Duration::from_millis(1));
            assert_eq!(w.answers(), [refusal], "{case}");
            assert_eq!((w.phase(), w.places()), ("ending", 1), "{case}");
            assert_eq!(w.runtime().list(), "ok limit 8", "{case}");
            // The retry goes on once the target has ended.
            w.ask_waiting(path.line(CLIENT));
            w.node.route(vec![detached("v", 1)]);
            assert_eq!(w.answers(), [OK], "{case}");
            assert_eq!(*w.reserved.lock().unwrap(), [(2, CLIENT)], "{case}");
            assert_eq!(w.sent(), ended, "{case}");
        }
    }
}

#[test]
fn an_end_as_the_wait_expires_wins() {
    let w = World::new(METADATA_LIMIT);
    w.reach("running");
    w.ask_waiting("maintenance end v".into());
    w.ask_waiting(Path::Attach.line(CLIENT));
    {
        // One hold of the lock: the waiters see the end and the time together.
        let mut registry = w.runtime().registry.lock().unwrap();
        registry.maintenance.by_volume.remove("v").unwrap();
        w.runtime().waits.gone.notify_all();
        w.clock.advance(LATE);
    }
    assert_eq!(w.answers(), ["ok", OK]);
}

#[test]
fn two_clients_over_one_target_end_it_once() {
    let w = World::new(METADATA_LIMIT);
    w.reach("running");
    w.ask_waiting(Path::Attach.line(CLIENT));
    w.ask_waiting(Path::Operation.line(CLIENT));
    w.node.route(vec![detached("v", 1)]);
    // Who comes second meets the first's entry, or finds it gone: a matter between clients.
    let answers = w.answers();
    assert!(answers.iter().any(|a| a == OK), "{answers:?}");
    let busy = "error: v is starting here";
    assert!(answers.iter().all(|a| a == OK || a == busy), "{answers:?}");
    let ends = w.sent().iter().filter(|s| s.starts_with("end")).count();
    assert_eq!(ends, 1);
}

#[test]
fn a_start_that_comes_while_a_client_waits_is_ended_too() {
    let w = World::new(METADATA_LIMIT);
    w.reach("running");
    w.ask_waiting(Path::Attach.line(CLIENT));
    {
        // The end of generation 1, and generation 5 in its place before the client looks.
        let mut registry = w.runtime().registry.lock().unwrap();
        let entry = registry.maintenance.by_volume.get_mut("v").unwrap();
        (entry.generation, entry.phase) = (5, Phase::Running);
        w.runtime().waits.gone.notify_all();
    }
    eventually("the second end", || {
        w.sent().iter().any(|s| s == "end v 5: a client attach")
    });
    w.node.route(vec![detached("v", 5)]);
    assert_eq!(w.answers(), [OK]);
}

#[test]
fn the_run_mark_is_durable_before_marked() {
    let w = World::new(METADATA_LIMIT);
    let seen = Arc::new(Mutex::new(None));
    let (at_mark, at_marked, see) = (w.clone(), w.clone(), seen.clone());
    w.at_wake(move || {
        at_mark.node.route(vec![mark(1)]);
        at_mark.at_wake(move || {
            *see.lock().unwrap() = Some((at_marked.sent(), at_marked.mark_file()));
        });
    });
    w.start("v");
    let sent = vec!["attach v 1".into(), "marked v 1".into()];
    assert_eq!(*seen.lock().unwrap(), Some((sent, Some("8\n".into()))));
    assert_eq!(w.runtime().registry.lock().unwrap().marks["v"], E);
    // Never again at this epoch (S13).
    w.node.route(vec![detached("v", 1)]);
    w.start("v");
    assert_eq!(w.sent().last().unwrap(), "failed v 8");
}

#[test]
fn a_reserved_start_has_its_attach_queued_already() {
    let w = World::new(METADATA_LIMIT);
    let reserved = w
        .runtime()
        .reserve_maintenance("v", E, proof("v", E, &NONCE));
    assert_eq!(reserved.unwrap().0, 1);
    assert_eq!(w.sent(), ["attach v 1"]);
}

#[test]
fn a_refused_start_is_reported_once_and_changes_nothing() {
    type Prepare = Box<dyn Fn(&World)>;
    let device = |state: super::super::State| {
        move |w: &World| {
            let mut r = w.runtime().reserve("v", proof("v", 5, &NONCE)).unwrap();
            r.begun = true;
            r.entry.data.lock().unwrap().state = state;
        }
    };
    let plain = |_: &World| {};
    let cases: Vec<(&str, Prepare, Output)> = vec![
        ("another volume's token", Box::new(plain), {
            let Output::Maintain { token, handoff, .. } = maintain("w", E) else {
                unreachable!()
            };
            Output::Maintain {
                volume: "v".into(),
                epoch: E,
                token,
                handoff,
            }
        }),
        ("another node's token", Box::new(plain), {
            let (token, handoff) = credentials("v", "fl-b", E, 1, &NONCE);
            Output::Maintain {
                volume: "v".into(),
                epoch: E,
                token: Secret(token),
                handoff: Secret(handoff),
            }
        }),
        ("another epoch's token", Box::new(plain), {
            let (token, handoff) = credentials("v", "fl-a", E + 1, 1, &NONCE);
            Output::Maintain {
                volume: "v".into(),
                epoch: E,
                token: Secret(token),
                handoff: Secret(handoff),
            }
        }),
        (
            "at the run mark",
            Box::new(|w: &World| {
                let mut registry = w.runtime().registry.lock().unwrap();
                registry.marks.insert("v".into(), E);
            }),
            maintain("v", E),
        ),
        (
            "a starting device",
            Box::new(device(super::super::State::Starting)),
            maintain("v", E),
        ),
        (
            "a running device",
            Box::new(device(super::super::State::Running)),
            maintain("v", E),
        ),
        (
            "a stopped device",
            Box::new(device(super::super::State::Stopping)),
            maintain("v", E),
        ),
        (
            "a pending delete",
            Box::new(|w: &World| {
                let mut registry = w.runtime().registry.lock().unwrap();
                registry.deletes.insert("v".into(), Default::default());
            }),
            maintain("v", E),
        ),
        (
            "a limit of 0",
            Box::new(|w: &World| w.runtime().registry.lock().unwrap().maintenance.limit = 0),
            maintain("v", E),
        ),
        (
            "no main thread",
            Box::new(|w: &World| {
                w.runtime().registry.lock().unwrap().maintenance.starts = None;
            }),
            maintain("v", E),
        ),
    ];
    for (name, prepare, output) in cases {
        let w = World::new(METADATA_LIMIT);
        prepare(&w);
        let before = w.runtime().list();
        w.node.route(vec![output]);
        w.main_thread();
        assert_eq!(w.sent(), ["failed v 8"], "{name}");
        assert_eq!(w.places(), 0, "{name}");
        assert_eq!(w.runtime().list(), before, "{name}");
        assert_eq!(w.mark_file(), None, "{name}");
    }
}

#[test]
fn the_limit_counts_maintenance_targets_only() {
    let w = World::new(SHORT);
    let _device = w.runtime().reserve("d", proof("d", 5, &NONCE)).unwrap();
    // Two starts whose time runs out keep their places until the engine has ended them.
    w.start("v");
    w.start("w");
    w.start("x");
    assert_eq!(w.sent().last().unwrap(), "failed x 8");
    assert_eq!(w.answer("maintenance"), "ok limit 2 v ending 8 w ending 8");
    // An end frees its place for a start behind it in the same batch.
    w.node
        .route(vec![detached("v", 2), maintain("x", E), detached("w", 3)]);
    w.main_thread();
    assert_eq!(w.answer("maintenance"), "ok limit 2 x ending 8");
    assert_eq!(w.runtime().list(), "ok limit 8 d starting");
    let failed = w.sent().iter().filter(|s| s.starts_with("failed")).count();
    assert_eq!(failed, 1);
}

#[test]
fn an_end_is_routed_before_a_start_behind_it() {
    let w = World::new(METADATA_LIMIT);
    w.reach("running");
    // Without a main thread the router refuses the start itself, and wakes the engine.
    w.runtime().registry.lock().unwrap().maintenance.starts = None;
    let places = Arc::new(Mutex::new(None));
    let (at, seen) = (w.clone(), places.clone());
    w.at_wake(move || *seen.lock().unwrap() = Some(at.places()));
    w.node.route(vec![detached("v", 1), maintain("x", E)]);
    assert_eq!(*places.lock().unwrap(), Some(0));
}

#[test]
fn only_the_maintenance_commands_show_the_entry() {
    let identity = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12";
    for phase in ["starting", "running", "ending"] {
        let w = World::new(METADATA_LIMIT);
        w.reach(phase);
        let sent = w.sent();
        for (line, answer) in [
            ("maintenance", format!("ok limit 2 v {phase} 8")),
            ("status", "ok none".into()),
            ("status v", "ok none".into()),
            ("list", "ok limit 8".into()),
            ("device-info v", "ok none".into()),
            ("device-info-v2 v", "ok none".into()),
            (&format!("attachment-status v {OP}"), "ok none".into()),
            (&format!("attachment-status-v2 v {OP}"), "ok none".into()),
            (&format!("initialization-status v {OP}"), "ok none".into()),
            ("detach v", "error: v is not attached here".into()),
            (&format!("detach-device v {identity}"), "ok absent".into()),
            (
                &format!("attach-readonly v {identity} 0123456789abcdef0123456789abcdef"),
                "error: v: no writable attachment to serve read-only".into(),
            ),
            (
                "delete v",
                "error: v: volume is attached or attaching here".into(),
            ),
            (
                "maintenance end w",
                "error: w: no maintenance target here".into(),
            ),
            ("maintenance end", "error: invalid command arguments".into()),
            ("maintenance v", "error: invalid command arguments".into()),
            (
                "maintenance end v v",
                "error: invalid command arguments".into(),
            ),
            ("maintenance end ../v", "error: invalid volume name".into()),
        ] {
            assert_eq!(w.answer(line), answer, "{line} while {phase}");
        }
        assert_eq!((w.phase(), w.sent()), (phase, sent));
    }
}

/// The real engine of a volume that names this node for maintenance at epoch 5, its input thread,
/// and the main thread.
struct Live {
    node: Arc<Node<MemDevice>>,
    clock: Arc<crate::test_support::Clock>,
    engine: Option<JoinHandle<()>>,
    _dir: Dir,
}
impl Live {
    fn new() -> Self {
        let fixture = Fixture::unattached(None);
        // It has no work, but its clock stands still: it never reads that, and runs on.
        fixture.metadata.lock().unwrap().maintenance = true;
        let eventfd = Arc::new(EventFd::new().unwrap());
        let wake = eventfd.clone();
        let runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            fixture.tx,
            Arc::new(move || wake.signal()),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            7,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        );
        let (starts, controls) = mpsc::channel();
        runtime.serve_maintenance(2, starts);
        let node = Arc::new(Node::new(fixture.engine, runtime.clone(), eventfd));
        let dir = Dir::new();
        let mut marks = RunMarks::open(&dir.0).unwrap();
        // Ends with the registry's sender.
        thread::spawn({
            let runtime = Arc::downgrade(&runtime);
            move || {
                while let Ok(Control::Maintain(start)) = controls.recv() {
                    let Some(runtime) = runtime.upgrade() else {
                        return;
                    };
                    runtime.start_maintenance(start, &token_key(), &NONCE, &mut marks);
                }
            }
        });
        let driven = node.clone();
        let live = Self {
            node,
            clock: fixture.clock,
            engine: Some(thread::spawn(move || driven.drive(fixture.rx).unwrap())),
            _dir: dir,
        };
        live.node.route(vec![maintain("v", 5)]);
        live.is("ok limit 2 v running 5");
        live
    }
    fn is(&self, status: &str) {
        eventually(status, || self.node.runtime.maintenance_status() == status);
    }
    fn generation(&self) -> Option<u64> {
        self.node.core.lock().unwrap().attachment_generation("v")
    }
    fn stop(mut self) {
        self.node.runtime.send(Input::Stop);
        self.engine.take().unwrap().join().unwrap();
    }
}

#[test]
fn the_real_engine_runs_a_target_that_root_ends() {
    let live = Live::new();
    assert_eq!(live.generation(), Some(1));
    {
        // It is no device: no slot, no id, and the commit policy of a node without devices.
        let registry = live.node.runtime.registry.lock().unwrap();
        assert!(registry.entries.is_empty() && registry.running == 0);
        assert_eq!(*live.node.runtime.next_id.lock().unwrap(), 0);
    }
    assert_eq!(live.node.runtime.maintenance_end("v"), "ok");
    assert_eq!(live.generation(), None);
    live.is("ok limit 2");
    live.stop();
}

#[test]
fn a_client_attach_finds_the_real_engine_free() {
    let live = Live::new();
    let runtime = live.node.runtime.clone();
    let reservation = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
    assert_eq!(live.generation(), None);
    assert_eq!(reservation.entry.generation, 2);
    drop(reservation);
    live.stop();
}

#[test]
fn a_clock_fault_or_a_stop_does_not_hang_on_a_maintenance_entry() {
    let live = Live::new();
    live.clock.failed.store(true, Ordering::SeqCst);
    live.is("ok limit 2");
    assert_eq!(
        live.node.runtime.maintenance_end("v"),
        "error: v: no maintenance target here"
    );
    // A start handed over since is refused by the engine, whose `Detached` frees its place.
    live.node.route(vec![maintain("v", 6)]);
    eventually("a second generation", || {
        live.node.runtime.registry.lock().unwrap().next_generation == 3
    });
    live.is("ok limit 2");
    live.stop();
    // A stop leaves the target to end with its process.
    Live::new().stop();
}
