//! One engine and router per node. Lock order is registry -> entry -> engine; the steady
//! I/O path takes only the engine mutex, and lifecycle outputs are routed after unlocking it.
use std::collections::{BTreeMap, HashMap};
use std::ops::{Deref, DerefMut};
use std::os::fd::{AsRawFd, RawFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, OnceLock, Weak, mpsc};
use std::time::{Duration, Instant};

use flaminio_net::handoff::VerifiedHandoff;
use flaminio_node::clock::{ClockDomain, SuccessPermit};
use flaminio_node::engine::{DeleteReply, Engine, Input, Output};
use flaminio_store::BlockDevice;
use flaminio_uring::EventFd;

use crate::devices::HeldDevice;
#[cfg(test)]
use crate::devices::Rdev;
use crate::ublk::{Event, Waiter};

type Wake = Arc<dyn Fn() + Send + Sync>;
#[derive(Clone, Copy, Eq, PartialEq)]
pub(crate) enum State {
    Starting,
    Running,
    Stopping,
}
impl State {
    pub(crate) fn name(self) -> &'static str {
        match self {
            Self::Starting => "starting",
            Self::Running => "running",
            Self::Stopping => "stopping",
        }
    }
}
pub(crate) struct EntryData {
    pub state: State,
    pub id: Option<u32>,
    pub held: Option<HeldDevice>,
    pub detach: bool,
    pub stopped: bool,
    pub ended: bool,
    since: Option<Instant>,
    logged: bool,
}
pub(crate) struct Entry {
    pub volume: String,
    pub generation: u64,
    pub proof: VerifiedHandoff,
    pub live: Arc<AtomicBool>,
    pub data: Mutex<EntryData>,
    pub ended: Condvar,
    pub lifecycle: mpsc::Sender<Output>,
    pub answers: Mutex<mpsc::Receiver<Output>>,
    pub stop: mpsc::Sender<()>,
    pub stops: Mutex<mpsc::Receiver<()>>,
}
impl Entry {
    pub(crate) fn stopping(data: &mut EntryData) {
        data.state = State::Stopping;
        data.since.get_or_insert_with(Instant::now);
    }
}
pub(crate) struct Registry {
    pub entries: BTreeMap<String, Arc<Entry>>,
    /// Attempt-specific completion flags, set by the engine's reply owner, never the socket.
    deletes: BTreeMap<String, Arc<AtomicBool>>,
    pub marks: BTreeMap<String, u64>,
    pub limit: usize,
    pub running: usize,
    next_generation: u64,
}
pub(crate) trait EngineAccess: Send + Sync {
    fn retry_permit(&self, volume: &str, proof: &VerifiedHandoff) -> Option<SuccessPermit>;
}
/// Non-generic control handle. It never owns a device-control handle.
pub(crate) struct Runtime {
    pub registry: Mutex<Registry>,
    pub clock: Arc<ClockDomain>,
    pub sender: mpsc::Sender<Input>,
    pub wake: Wake,
    pub boot: String,
    pub instance: u64,
    pub node_name: String,
    pub access: OnceLock<Weak<dyn EngineAccess>>,
    pub next_id: Mutex<u32>,
    metrics: Mutex<Metrics>,
}
#[derive(Default)]
struct Metrics {
    lock_wait: Duration,
    lateness: Duration,
}
impl Runtime {
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn new(
        clock: Arc<ClockDomain>,
        sender: mpsc::Sender<Input>,
        wake: Wake,
        boot: String,
        instance: u64,
        node_name: String,
        limit: usize,
        marks: BTreeMap<String, u64>,
        first_id: u32,
    ) -> Arc<Self> {
        Arc::new(Self {
            registry: Mutex::new(Registry {
                entries: BTreeMap::new(),
                deletes: BTreeMap::new(),
                marks,
                limit,
                running: 0,
                next_generation: 1,
            }),
            clock,
            sender,
            wake,
            boot,
            instance,
            node_name,
            access: OnceLock::new(),
            next_id: Mutex::new(first_id),
            metrics: Mutex::new(Metrics::default()),
        })
    }
    pub(crate) fn send(&self, input: Input) {
        let _ = self.sender.send(input);
        (self.wake)();
    }
    pub(crate) fn delete(
        &self,
        volume: &str,
        reply: mpsc::Sender<Result<usize, String>>,
    ) -> Result<(), String> {
        let mut registry = self.registry.lock().expect("registry");
        if registry.entries.contains_key(volume) {
            return Err("volume is attached or attaching here".into());
        }
        registry
            .deletes
            .retain(|_, done| !done.load(Ordering::Acquire));
        if registry.deletes.contains_key(volume) {
            return Err("a delete is under way".into());
        }
        let completed = Arc::new(AtomicBool::new(false));
        registry.deletes.insert(volume.into(), completed.clone());
        // Reservation and queueing are atomic with respect to reserve(). The reply guard
        // releases this attempt even on send failure or when the engine drops queued input.
        self.sender
            .send(Input::DeleteReplicas {
                volume: volume.into(),
                reply: DeleteReply::tracked(reply, completed),
            })
            .map_err(|_| "the node is shutting down".to_string())?;
        drop(registry);
        (self.wake)();
        Ok(())
    }
    pub(crate) fn take_id(&self) -> Result<u32, String> {
        let mut next = self.next_id.lock().expect("id counter");
        if *next > crate::devices::MAX_ID {
            return Err("limit: no ublk id left in this run; restart the node".into());
        }
        let id = *next;
        *next += 1;
        Ok(id)
    }
    pub(crate) fn existing_retry(
        &self,
        volume: &str,
        proof: &VerifiedHandoff,
    ) -> Option<Result<u32, String>> {
        let registry = self.registry.lock().expect("registry");
        let entry = registry.entries.get(volume)?;
        let data = entry.data.lock().expect("entry");
        if data.state != State::Running
            || !entry.live.load(Ordering::SeqCst)
            || entry.proof.capability() != proof.capability()
        {
            return Some(Err(format!("{volume} is {} here", data.state.name())));
        }
        let permit = self
            .access
            .get()
            .and_then(Weak::upgrade)
            .and_then(|e| e.retry_permit(volume, proof));
        Some(match permit {
            Some(permit) => {
                permit.consume();
                Ok(data.id.expect("running id"))
            }
            None => Err(format!(
                "{volume}: existing target lifetime is no longer live"
            )),
        })
    }
    pub(crate) fn reserve(
        self: &Arc<Self>,
        volume: &str,
        proof: VerifiedHandoff,
    ) -> Result<Reservation, String> {
        if !crate::epochs::valid_volume(volume) {
            return Err(format!("{volume}: invalid volume name"));
        }
        let claims = proof.claims();
        if claims.volume != volume || claims.node != self.node_name || claims.first_epoch == 0 {
            return Err(format!(
                "{volume}: handoff volume, node or FirstEpoch mismatch"
            ));
        }
        let mut registry = self.registry.lock().expect("registry");
        registry
            .deletes
            .retain(|_, done| !done.load(Ordering::Acquire));
        if registry.deletes.contains_key(volume) {
            return Err(format!("{volume}: volume is pending deletion"));
        }
        if let Some(entry) = registry.entries.get(volume) {
            return Err(format!(
                "{volume} is {} here",
                entry.data.lock().expect("entry").state.name()
            ));
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            claims.epoch,
            registry.marks.get(volume).copied().unwrap_or(0),
            0,
        ) {
            return Err(format!(
                "{volume}: epoch: at or below the volume's durable run mark"
            ));
        }
        if *self.next_id.lock().expect("id counter") > crate::devices::MAX_ID {
            return Err(format!(
                "{volume}: limit: no ublk id left in this run; restart the node"
            ));
        }
        if registry.entries.len() >= registry.limit {
            return Err(format!(
                "{volume}: limit: {} volumes attached or attaching",
                registry.limit
            ));
        }
        let generation = registry.next_generation;
        registry.next_generation = generation.checked_add(1).ok_or_else(|| {
            format!("{volume}: limit: attachment generations exhausted; restart the node")
        })?;
        let (lifecycle, answers) = mpsc::channel();
        let (stop, stops) = mpsc::channel();
        let entry = Arc::new(Entry {
            volume: volume.into(),
            generation,
            proof,
            live: Arc::new(AtomicBool::new(false)),
            data: Mutex::new(EntryData {
                state: State::Starting,
                id: None,
                held: None,
                detach: false,
                stopped: false,
                ended: false,
                since: None,
                logged: false,
            }),
            ended: Condvar::new(),
            lifecycle,
            answers: Mutex::new(answers),
            stop,
            stops: Mutex::new(stops),
        });
        registry.entries.insert(volume.into(), entry.clone());
        Ok(Reservation {
            runtime: Arc::downgrade(self),
            entry,
            begun: false,
        })
    }
    pub(crate) fn remove(&self, entry: &Arc<Entry>) {
        let mut registry = self.registry.lock().expect("registry");
        if registry
            .entries
            .get(&entry.volume)
            .is_none_or(|current| current.generation != entry.generation)
        {
            return;
        }
        let mut data = entry.data.lock().expect("entry");
        let held = data.held.take();
        data.ended = true;
        entry.live.store(false, Ordering::SeqCst);
        registry.entries.remove(&entry.volume);
        drop(data);
        drop(registry);
        drop(held);
        entry.ended.notify_all();
    }
    pub(crate) fn route(&self, outputs: Vec<Output>) {
        for output in outputs {
            let (volume, generation) = match &output {
                Output::Attached {
                    volume, generation, ..
                }
                | Output::AttachFailed {
                    volume, generation, ..
                }
                | Output::MarkEpoch {
                    volume, generation, ..
                }
                | Output::Detached {
                    volume, generation, ..
                }
                | Output::Deposed {
                    volume, generation, ..
                } => (volume, *generation),
                _ => unreachable!("I/O output left router"),
            };
            let entry = {
                let r = self.registry.lock().expect("registry");
                r.entries
                    .get(volume)
                    .filter(|e| e.generation == generation)
                    .cloned()
            };
            if let Some(entry) = entry {
                crate::node::log_output(&output);
                if matches!(output, Output::Deposed { .. }) {
                    {
                        let mut data = entry.data.lock().expect("entry");
                        if data.state != State::Starting {
                            Entry::stopping(&mut data);
                        }
                        entry.live.store(false, Ordering::SeqCst);
                    }
                    let _ = entry.stop.send(());
                }
                let _ = entry.lifecycle.send(output);
            } else {
                eprintln!(
                    "flaminio-io: dropping stale output for {volume} generation {generation}"
                );
            }
        }
    }
    pub(crate) fn status(&self, volume: Option<&str>) -> String {
        let registry = self.registry.lock().expect("registry");
        if let Some(volume) = volume {
            let Some(entry) = registry.entries.get(volume) else {
                return "ok none".into();
            };
            let data = entry.data.lock().expect("entry");
            let mut answer = format!("ok {volume} {}", data.state.name());
            if let (Some(id), Some(held)) = (data.id, data.held.as_ref()) {
                answer.push_str(&format!(
                    " /dev/ublkb{id} {} {} {}",
                    held.rdev, self.instance, entry.generation
                ));
            }
            answer
        } else {
            for entry in registry.entries.values() {
                let data = entry.data.lock().expect("entry");
                if data.state == State::Running {
                    return format!(
                        "ok {} /dev/ublkb{}",
                        entry.volume,
                        data.id.expect("running id")
                    );
                }
            }
            "ok none".into()
        }
    }
    pub(crate) fn list(&self) -> String {
        let r = self.registry.lock().expect("registry");
        let mut s = format!("ok limit {}", r.limit);
        for (volume, entry) in &r.entries {
            s.push_str(&format!(
                " {volume} {}",
                entry.data.lock().expect("entry").state.name()
            ));
        }
        s
    }
    pub(crate) fn device_info(&self, volume: &str) -> String {
        let r = self.registry.lock().expect("registry");
        let Some(entry) = r.entries.get(volume) else {
            return "ok none".into();
        };
        let data = entry.data.lock().expect("entry");
        let mut s = format!(
            "ok {volume} {} {} {} {} {}",
            data.state.name(),
            self.boot,
            self.instance,
            entry.generation,
            entry.proof.claims().first_epoch
        );
        if data.state != State::Starting {
            let (Some(id), Some(held)) = (data.id, data.held.as_ref()) else {
                return format!("error: {volume}: device identity unavailable");
            };
            s.push_str(&format!(" /dev/ublkb{id} {} {}", held.rdev, held.diskseq));
        }
        s
    }
    /// Capture and compare under registry -> entry; the waiter holds this Arc, never a later V.
    pub(crate) fn detach(&self, volume: &str, identity: Option<&Identity>) -> String {
        let (entry, already_stopped, held) = {
            let mut r = self.registry.lock().expect("registry");
            let Some(entry) = r.entries.get(volume).cloned() else {
                return if identity.is_some() {
                    "ok absent".into()
                } else {
                    format!("error: {volume} is not attached here")
                };
            };
            let mut data = entry.data.lock().expect("entry");
            if let Some(expected) = identity
                && !identity_matches(expected, self, &entry, &data)
            {
                return format!("error: {volume}: identity: stale attachment");
            }
            if data.state == State::Starting {
                return format!("error: {volume} is attaching");
            }
            data.detach = true;
            Entry::stopping(&mut data);
            entry.live.store(false, Ordering::SeqCst);
            let stopped = data.stopped;
            let held = if stopped { data.held.take() } else { None };
            if stopped {
                data.ended = true;
                r.entries.remove(volume);
                entry.ended.notify_all();
            }
            drop(data);
            (entry, stopped, held)
        };
        drop(held);
        if !already_stopped {
            let _ = entry.stop.send(());
        }
        let data = entry.data.lock().expect("entry");
        let (data, _) = entry
            .ended
            .wait_timeout_while(data, Duration::from_secs(30), |d| !d.ended)
            .expect("detach wait");
        if !data.ended {
            format!("error: {volume}: the device did not stop within 30 s")
        } else if identity.is_some() {
            "ok detached".into()
        } else {
            "ok".into()
        }
    }
    pub(crate) fn report(&self) {
        let m = self.metrics.lock().expect("metrics");
        eprintln!(
            "flaminio-io: engine max lock wait {:.3} ms; max heartbeat lateness {:.3} ms",
            m.lock_wait.as_secs_f64() * 1000.,
            m.lateness.as_secs_f64() * 1000.
        );
        drop(m);
        let r = self.registry.lock().expect("registry");
        for (volume, entry) in &r.entries {
            let mut data = entry.data.lock().expect("entry");
            if data
                .since
                .is_some_and(|at| at.elapsed() >= Duration::from_secs(300))
                && !data.logged
            {
                eprintln!(
                    "flaminio-io: {volume}: stopping for over 5 minutes; root detach required"
                );
                data.logged = true;
            }
        }
    }
}
pub(crate) struct Reservation {
    runtime: Weak<Runtime>,
    pub entry: Arc<Entry>,
    pub begun: bool,
}
impl Drop for Reservation {
    fn drop(&mut self) {
        if !self.begun
            && let Some(runtime) = self.runtime.upgrade()
        {
            runtime.remove(&self.entry);
        }
    }
}

pub(crate) use flaminio_io::text::Identity;
fn identity_matches(
    identity: &Identity,
    runtime: &Runtime,
    entry: &Entry,
    data: &EntryData,
) -> bool {
    identity.boot == runtime.boot
        && identity.instance == runtime.instance
        && identity.generation == entry.generation
        && identity.first_epoch == entry.proof.claims().first_epoch
        && data
            .held
            .as_ref()
            .is_some_and(|h| h.rdev == identity.rdev && h.diskseq == identity.diskseq)
}
struct Route {
    generation: u64,
    waiter: Waiter,
    wake: Arc<EventFd>,
}
pub(crate) struct Core<D: BlockDevice> {
    pub engine: Engine<D>,
    routes: HashMap<u64, Route>,
    next_op: u64,
}
impl<D: BlockDevice> Deref for Core<D> {
    type Target = Engine<D>;
    fn deref(&self) -> &Self::Target {
        &self.engine
    }
}
impl<D: BlockDevice> DerefMut for Core<D> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        &mut self.engine
    }
}
impl<D: BlockDevice> Core<D> {
    fn outputs(&mut self, origin: Option<RawFd>) -> (Vec<Output>, Vec<Arc<EventFd>>) {
        let mut lifecycle = Vec::new();
        let mut wakes: Vec<Arc<EventFd>> = Vec::new();
        for output in self.engine.take_output() {
            let (generation, op, event, last, permit) = match output {
                Output::Done {
                    generation,
                    op,
                    result,
                    permit,
                } => (generation, op, Event::Done(result), true, permit),
                Output::LocalRead(lr) => (lr.generation, lr.op, Event::Local(lr), false, None),
                Output::Piece {
                    generation,
                    op,
                    at,
                    data,
                    ..
                } => (generation, op, Event::Piece { at, data }, false, None),
                other => {
                    lifecycle.push(other);
                    continue;
                }
            };
            // Every I/O output is delivered while the same mutex still orders engine output.
            if self
                .routes
                .get(&op)
                .is_some_and(|r| r.generation == generation)
            {
                if let Some(route) = self.routes.get(&op) {
                    if let Some(permit) = permit {
                        permit.consume();
                    }
                    let _ = route.waiter.try_send(event);
                    if origin != Some(route.wake.as_raw_fd())
                        && !wakes.iter().any(|wake| Arc::ptr_eq(wake, &route.wake))
                    {
                        wakes.push(route.wake.clone());
                    }
                }
                if last {
                    self.routes.remove(&op);
                }
            } else {
                eprintln!("flaminio-io: dropping stale op {op} generation {generation}");
            }
        }
        (lifecycle, wakes)
    }
    pub(crate) fn submit(
        &mut self,
        generation: u64,
        volume: String,
        io: flaminio_node::engine::Io,
        waiter: Waiter,
        wake: Arc<EventFd>,
    ) {
        let op = self.next_op;
        self.next_op = self.next_op.checked_add(1).unwrap_or_else(|| {
            eprintln!("flaminio-io: operation ids exhausted");
            std::process::abort()
        });
        self.routes.insert(
            op,
            Route {
                generation,
                waiter,
                wake,
            },
        );
        self.engine.handle(Input::Io {
            volume,
            generation,
            op,
            io,
        });
    }
    #[cfg(test)]
    pub(crate) fn no_routes(&self) -> bool {
        self.routes.is_empty()
    }
}
pub(crate) struct Node<D: BlockDevice> {
    pub core: Mutex<Core<D>>,
    pub runtime: Arc<Runtime>,
    pub eventfd: Arc<EventFd>,
}
impl<D: BlockDevice> Node<D> {
    pub(crate) fn new(engine: Engine<D>, runtime: Arc<Runtime>, eventfd: Arc<EventFd>) -> Self {
        Self {
            core: Mutex::new(Core {
                engine,
                routes: HashMap::new(),
                next_op: 1,
            }),
            runtime,
            eventfd,
        }
    }
    pub(crate) fn pump(&self, origin: Option<RawFd>) {
        let (outputs, wakes) = {
            let mut core = self.core.lock().expect("engine");
            core.flush();
            if core.take_gather_timer().is_some() {
                self.eventfd.signal();
            }
            core.outputs(origin)
        };
        for wake in wakes {
            wake.signal();
        }
        self.runtime.route(outputs);
    }
    pub(crate) fn purge(&self, generation: u64) {
        let mut core = self.core.lock().expect("engine");
        core.routes.retain(|_, r| r.generation != generation);
        core.remove_arrivals(generation);
    }
    pub(crate) fn running(
        &self,
        entry: &Entry,
        held: HeldDevice,
        sync_commits: bool,
    ) -> Option<SuccessPermit> {
        let mut r = self.runtime.registry.lock().expect("registry");
        if r.entries
            .get(&entry.volume)
            .is_none_or(|current| current.generation != entry.generation)
        {
            return None;
        }
        let mut data = entry.data.lock().expect("entry");
        let mut core = self.core.lock().expect("engine");
        let permit = core.attachment_permit(&entry.volume, &entry.proof)?;
        if data.state != State::Starting {
            return None;
        }
        data.held = Some(held);
        data.state = State::Running;
        entry.live.store(true, Ordering::SeqCst);
        r.running += 1;
        if r.running == 1 {
            core.set_async_commits(!sync_commits);
        }
        Some(permit)
    }
    pub(crate) fn device_ended(&self, entry: &Arc<Entry>, was_running: bool) {
        let held = {
            let mut registry = self.runtime.registry.lock().expect("registry");
            if registry
                .entries
                .get(&entry.volume)
                .is_none_or(|current| current.generation != entry.generation)
            {
                return;
            }
            let mut data = entry.data.lock().expect("entry");
            if data.stopped {
                return;
            }
            if was_running {
                registry.running -= 1;
                if registry.running == 0 {
                    self.core.lock().expect("engine").set_async_commits(false);
                }
            }
            data.stopped = true;
            Entry::stopping(&mut data);
            entry.live.store(false, Ordering::SeqCst);
            if data.detach || data.held.is_none() {
                let held = data.held.take();
                data.ended = true;
                registry.entries.remove(&entry.volume);
                held
            } else {
                None
            }
        };
        drop(held);
        entry.ended.notify_all();
    }
}
impl<D: BlockDevice + Send> EngineAccess for Node<D> {
    fn retry_permit(&self, volume: &str, proof: &VerifiedHandoff) -> Option<SuccessPermit> {
        self.core.lock().ok()?.attachment_permit(volume, proof)
    }
}
impl<D: BlockDevice + Send + 'static> Node<D> {
    pub(crate) fn engine_thread(
        self: Arc<Self>,
        inputs: mpsc::Receiver<Input>,
    ) -> std::io::Result<std::thread::JoinHandle<()>> {
        std::thread::Builder::new()
            .name("flaminio-engine".into())
            .spawn(move || {
                let result = self.drive(inputs);
                if let Err(e) = &result {
                    eprintln!("flaminio-io: engine: {e}");
                }
                // Returning from main can wait on workers in device control. End the process.
                std::process::exit(if result.is_ok() { 0 } else { 1 });
            })
    }
    fn drive(&self, inputs: mpsc::Receiver<Input>) -> std::io::Result<()> {
        let mut turn = Instant::now();
        let mut report = turn + Duration::from_secs(10);
        loop {
            let start = Instant::now();
            let ((outputs, wakes), next, stop) = {
                let mut core = self.core.lock().expect("engine");
                let acquired = Instant::now();
                let mut stop = false;
                let mut count = 0;
                for input in inputs.try_iter().take(64) {
                    count += 1;
                    if !core.handle(input) {
                        stop = true;
                        break;
                    }
                }
                let sent = Instant::now();
                let healthy = self.runtime.clock.status().is_healthy();
                let due = if healthy {
                    core.next_wakeup().min(turn)
                } else {
                    turn
                };
                let lateness = sent.saturating_duration_since(due);
                if sent >= due {
                    core.turn();
                    turn = sent + Duration::from_millis(10);
                } else {
                    core.flush();
                }
                {
                    let mut metrics = self.runtime.metrics.lock().expect("metrics");
                    metrics.lock_wait = metrics.lock_wait.max(acquired - start);
                    metrics.lateness = metrics.lateness.max(lateness);
                }
                core.take_gather_timer();
                let next = if count == 64 {
                    Instant::now()
                } else if self.runtime.clock.status().is_healthy() {
                    core.next_wakeup().min(turn)
                } else {
                    // Quarantine retains only already-submitted work; old maintenance
                    // deadlines can no longer advance and must not cause a busy loop.
                    turn
                };
                (core.outputs(None), next, stop)
            };
            for wake in wakes {
                wake.signal();
            }
            self.runtime.route(outputs);
            if stop {
                self.runtime.report();
                return Ok(());
            }
            if Instant::now() >= report {
                self.runtime.report();
                report = Instant::now() + Duration::from_secs(10);
            }
            self.eventfd
                .wait(next.saturating_duration_since(Instant::now()))?;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::{Fixture, NONCE, proof};

    fn runtime() -> Arc<Runtime> {
        runtime_with_inputs().0
    }

    fn runtime_with_inputs() -> (Arc<Runtime>, mpsc::Receiver<Input>) {
        let fixture = Fixture::new();
        let runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            fixture.tx,
            Arc::new(|| {}),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            7,
            "fl-a".into(),
            1,
            Default::default(),
            0,
        );
        (runtime, fixture.rx)
    }

    #[test]
    fn deletion_admission_belongs_to_the_queued_attempt_not_the_socket_waiter() {
        let (runtime, inputs) = runtime_with_inputs();
        let (reply, answer) = mpsc::channel();
        runtime.delete("v", reply).unwrap();
        let input = inputs.try_recv().unwrap();
        assert!(answer.recv_timeout(Duration::ZERO).is_err());
        drop(answer); // The socket's deadline does not release admission.
        assert!(runtime.reserve("v", proof("v", 5, &NONCE)).is_err());
        let (reply, _) = mpsc::channel();
        assert_eq!(
            runtime.delete("v", reply).unwrap_err(),
            "a delete is under way"
        );
        let old = runtime.registry.lock().unwrap().deletes["v"].clone();
        drop(input); // Actual engine completion or dropped work releases only this attempt.
        let (reply, _) = mpsc::channel();
        runtime.delete("v", reply).unwrap();
        let newer = inputs.try_recv().unwrap();
        old.store(true, Ordering::Release);
        assert!(runtime.reserve("v", proof("v", 5, &NONCE)).is_err());
        drop(newer);
        let reservation = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        for state in [State::Starting, State::Running, State::Stopping] {
            reservation.entry.data.lock().unwrap().state = state;
            let (reply, _) = mpsc::channel();
            assert!(runtime.delete("v", reply).is_err());
        }
        assert!(inputs.try_recv().is_err());
    }

    #[test]
    fn reservation_is_atomic_and_unbegun_guards_release_the_slot() {
        let runtime = runtime();
        let reservation = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        assert_eq!(runtime.list(), "ok limit 1 v starting");
        assert!(
            runtime
                .reserve("other", proof("other", 5, &NONCE))
                .err()
                .unwrap()
                .starts_with("other: limit:")
        );
        assert_eq!(
            runtime.device_info("v"),
            "ok v starting 01234567-89ab-cdef-0123-456789abcdef 7 1 1"
        );
        drop(reservation);
        assert_eq!(runtime.list(), "ok limit 1");
        let next = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
        assert_eq!(next.entry.generation, 2);
    }

    #[test]
    fn conditional_detach_retries_compare_the_whole_captured_lifetime() {
        let runtime = runtime();
        let mut reservation = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        reservation.begun = true;
        let entry = reservation.entry.clone();
        {
            let mut data = entry.data.lock().unwrap();
            data.id = Some(83);
            data.state = State::Stopping;
            data.stopped = true;
            data.held = Some(HeldDevice {
                _file: std::fs::File::open("/dev/null").unwrap(),
                rdev: Rdev {
                    major: 259,
                    minor: 83,
                },
                diskseq: 12,
            });
        }
        let text = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12";
        let identity = Identity::parse(&text.split_whitespace().collect::<Vec<_>>()).unwrap();
        // Each valid-but-stale field must refuse before changing the captured entry.
        for (field, value) in [
            (0, "11234567-89ab-cdef-0123-456789abcdef"),
            (1, "8"),
            (2, "2"),
            (3, "2"),
            (4, "260:83"),
            (4, "259:84"),
            (5, "13"),
        ] {
            let mut words: Vec<_> = text.split_whitespace().collect();
            words[field] = value;
            let stale = Identity::parse(&words).unwrap();
            assert_eq!(
                runtime.detach("v", Some(&stale)),
                "error: v: identity: stale attachment"
            );
            let data = entry.data.lock().unwrap();
            assert!(!data.detach);
            assert_eq!(data.id, Some(83));
            assert!(data.held.is_some());
            drop(data);
            assert!(Arc::ptr_eq(
                runtime.registry.lock().unwrap().entries.get("v").unwrap(),
                &entry
            ));
        }
        assert_eq!(runtime.detach("v", Some(&identity)), "ok detached");
        assert_eq!(runtime.detach("v", Some(&identity)), "ok absent");
        let replacement = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
        assert_eq!(
            runtime.detach("v", Some(&identity)),
            "error: v: identity: stale attachment"
        );
        assert!(!replacement.entry.data.lock().unwrap().detach);
        assert_eq!(runtime.list(), "ok limit 1 v starting");
    }

    #[test]
    fn another_devices_queue_zero_keeps_its_distinct_wake() {
        let fixture = Fixture::new();
        let runtime = runtime();
        let node = Node::new(fixture.engine, runtime, Arc::new(EventFd::new().unwrap()));
        let v = Arc::new(EventFd::new().unwrap());
        let w = Arc::new(EventFd::new().unwrap());
        let (v_tx, v_rx) = smol::channel::unbounded();
        let (w_tx, w_rx) = smol::channel::unbounded();
        {
            let mut core = node.core.lock().unwrap();
            core.submit(
                1,
                "V".into(),
                flaminio_node::engine::Io::Read {
                    offset: 0,
                    len: 4096,
                },
                v_tx,
                v.clone(),
            );
            core.submit(
                2,
                "W".into(),
                flaminio_node::engine::Io::Read {
                    offset: 0,
                    len: 4096,
                },
                w_tx,
                w.clone(),
            );
            assert_eq!(core.next_op, 3);
        }
        node.pump(Some(v.as_raw_fd()));
        assert!(matches!(v_rx.try_recv(), Ok(Event::Done(Err(_)))));
        assert!(matches!(w_rx.try_recv(), Ok(Event::Done(Err(_)))));
        assert!(!v.drain(), "the current queue needs no extra wake");
        assert!(w.drain(), "another device's queue zero needs its own wake");
    }

    #[test]
    fn sole_receiver_runs_without_devices_and_stops_with_its_owned_receiver() {
        let fixture = Fixture::new();
        let eventfd = Arc::new(EventFd::new().unwrap());
        let wake = {
            let fd = eventfd.clone();
            Arc::new(move || fd.signal()) as Wake
        };
        let runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            fixture.tx,
            wake,
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            7,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        );
        let node = Arc::new(Node::new(fixture.engine, runtime.clone(), eventfd));
        let (done, completed) = mpsc::channel();
        let worker = std::thread::spawn(move || {
            let result = node.drive(fixture.rx);
            let _ = done.send(result);
        });
        for _ in 0..130 {
            runtime.send(Input::Nop);
        }
        runtime.send(Input::Stop);
        completed
            .recv_timeout(Duration::from_secs(2))
            .unwrap()
            .unwrap();
        worker.join().unwrap();
    }
}
