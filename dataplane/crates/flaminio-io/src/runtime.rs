//! One engine and router per node. Lock order is registry -> entry -> engine; the steady
//! I/O path takes only the engine mutex, and lifecycle outputs are routed after unlocking it.
use std::collections::{BTreeMap, HashMap};
use std::ops::{Deref, DerefMut};
use std::os::fd::{AsRawFd, RawFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, OnceLock, Weak, mpsc};
use std::time::{Duration, Instant};

use flaminio_net::handoff::{Purpose, VerifiedHandoff};
use flaminio_node::clock::{ClockDomain, SuccessPermit};
use flaminio_node::engine::{AttachmentAuthority, DeleteReply, Engine, Input, Output};
use flaminio_store::BlockDevice;
use flaminio_uring::EventFd;

use crate::devices::{HeldDevice, Rdev};
use crate::ublk::{Event, Waiter};

mod maintenance;
pub(crate) use maintenance::Start;

type Wake = Arc<dyn Fn() + Send + Sync>;
#[cfg(test)]
#[derive(Clone, Copy)]
struct WaitObservation {
    next: Instant,
    sampled: Instant,
    flushes: u64,
    pending_io: bool,
    /// This round called `turn`, not `flush`.
    turned: bool,
    scrub_due: Option<Instant>,
    qos_due: Option<Instant>,
}
#[cfg(test)]
struct WaitObserver<D: BlockDevice> {
    sample_flushes: fn(&Core<D>) -> u64,
    before_wait: Box<dyn FnMut(WaitObservation) -> Instant + Send>,
}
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
    pub authority: AttachmentAuthority,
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
    fn stopping_notice(data: &mut EntryData, now: Instant) -> bool {
        if data
            .since
            .is_some_and(|at| now.saturating_duration_since(at) >= Duration::from_secs(300))
            && !data.logged
        {
            data.logged = true;
            true
        } else {
            false
        }
    }
}
/// A read-only frontend (issue #79, readonly raw block): a second, read-only ublk device over a
/// live attachment generation, for one readonly publication's key. It reads the attachment's
/// target and never attaches, marks an epoch or advances the generation.
pub(crate) struct Frontend {
    pub volume: String,
    pub generation: u64,
    pub first_epoch: u64,
    pub key: String,
    pub data: Mutex<FrontendData>,
    pub ended: Condvar,
    pub stop: mpsc::Sender<()>,
    pub stops: Mutex<mpsc::Receiver<()>>,
}
pub(crate) struct FrontendData {
    pub state: State,
    pub id: Option<u32>,
    pub held: Option<HeldDevice>,
    pub ended: bool,
}
/// What `attach-readonly` found: the key's running device, or a new frontend to serve.
pub(crate) enum ReadonlyStart {
    Running(u32),
    New { frontend: Arc<Frontend>, size: u64 },
}
type FrontendIndex = (String, u64, String);
fn frontend_index(frontend: &Frontend) -> FrontendIndex {
    (
        frontend.volume.clone(),
        frontend.generation,
        frontend.key.clone(),
    )
}
pub(crate) struct Registry {
    /// Devices only.
    pub entries: BTreeMap<String, Arc<Entry>>,
    /// Maintenance targets, which have no device: a volume never has both.
    maintenance: maintenance::Entries,
    /// Read-only frontends by (volume, attachment generation, readonly device key), until
    /// their device is deleted. Lock order: registry -> entry -> frontend -> engine, nested in
    /// `reserve_readonly` and `readonly_running`; under the registry, `remove_readonly` takes
    /// the engine, then the frontend, one after the other, never both.
    pub readonly: BTreeMap<FrontendIndex, Arc<Frontend>>,
    /// Attempt-specific completion flags, set by the engine's reply owner, never the socket.
    deletes: BTreeMap<String, Arc<AtomicBool>>,
    pub marks: BTreeMap<String, u64>,
    pub limit: usize,
    pub running: usize,
    next_generation: u64,
}
pub(crate) trait EngineAccess: Send + Sync {
    fn retry_permit(
        &self,
        volume: &str,
        proof: &VerifiedHandoff,
        authority: &AttachmentAuthority,
    ) -> Option<SuccessPermit>;
    fn add_readonly(
        &self,
        volume: &str,
        generation: u64,
        key: &str,
        stop: mpsc::Sender<()>,
    ) -> Result<u64, String>;
    fn has_readonly(&self, generation: u64, key: &str) -> bool;
    fn remove_readonly(&self, generation: u64, key: &str);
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
    waits: maintenance::Waits,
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
                maintenance: Default::default(),
                readonly: BTreeMap::new(),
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
            waits: Default::default(),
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
        if registry.entries.contains_key(volume) || registry.maintenance.holds(volume) {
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
        self.existing_authorized_retry(volume, proof, &AttachmentAuthority::Normal)
    }
    pub(crate) fn existing_authorized_retry(
        &self,
        volume: &str,
        proof: &VerifiedHandoff,
        authority: &AttachmentAuthority,
    ) -> Option<Result<u32, String>> {
        let registry = self.registry.lock().expect("registry");
        let entry = registry.entries.get(volume)?;
        let data = entry.data.lock().expect("entry");
        if !entry.authority.same_operation(authority) || !authority.matches_proof(proof) {
            return Some(Err(format!(
                "{volume}: stale attachment operation or purpose"
            )));
        }
        if data.state != State::Running
            || !entry.live.load(Ordering::SeqCst)
            || !proof.matches_target(volume, &entry.proof.claims().node, entry.proof.claims().epoch)
            || proof.claims().first_epoch != entry.proof.claims().first_epoch
            || proof.claims().legacy_incarnation != entry.proof.claims().legacy_incarnation
            // Reserved recovery can reissue credentials for this same operation lifetime.
            || (authority.operation().is_none() && entry.proof.capability() != proof.capability())
        {
            return Some(Err(format!("{volume} is {} here", data.state.name())));
        }
        let permit = self
            .access
            .get()
            .and_then(Weak::upgrade)
            .and_then(|e| e.retry_permit(volume, proof, authority));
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
    #[cfg(test)]
    pub(crate) fn reserve(
        self: &Arc<Self>,
        volume: &str,
        proof: VerifiedHandoff,
    ) -> Result<Reservation, String> {
        self.reserve_authorized(volume, proof, AttachmentAuthority::Normal)
    }
    #[cfg(test)]
    pub(crate) fn reserve_authorized(
        self: &Arc<Self>,
        volume: &str,
        proof: VerifiedHandoff,
        authority: AttachmentAuthority,
    ) -> Result<Reservation, String> {
        self.reserve_within(volume, proof, authority, crate::control::ATTACH_LIMIT)
    }
    /// Reserves the volume for a client attach. A maintenance target of it ends first, which may
    /// take up to `within`, the attach's own limit.
    pub(crate) fn reserve_within(
        self: &Arc<Self>,
        volume: &str,
        proof: VerifiedHandoff,
        authority: AttachmentAuthority,
        within: Duration,
    ) -> Result<Reservation, String> {
        if !crate::epochs::valid_volume(volume) {
            return Err(format!("{volume}: invalid volume name"));
        }
        let claims = proof.claims();
        if claims.volume != volume
            || claims.node != self.node_name
            || !authority.matches_proof(&proof)
            || (claims.first_epoch == 0 && claims.legacy_incarnation == [0; 16])
            || (claims.first_epoch != 0 && claims.legacy_incarnation != [0; 16])
        {
            return Err(format!(
                "{volume}: handoff volume, node or FirstEpoch mismatch"
            ));
        }
        if authority.purpose() == Purpose::Initialization && claims.first_epoch == 0 {
            return Err(format!(
                "{volume}: FirstEpoch 0 cannot start a fresh filesystem initialization"
            ));
        }
        let registry = self.registry.lock().expect("registry");
        let mut registry = self.end_for_client(registry, volume, claims.epoch, within)?;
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
            authority,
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
            let Some(output) = self.route_maintenance(output) else {
                continue;
            };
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
                }
                | Output::TargetFailed {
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
                if matches!(output, Output::Deposed { .. } | Output::TargetFailed { .. }) {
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
            if entry.authority.purpose() == Purpose::Initialization {
                return format!(
                    "error: {volume}: private initialization requires exact operation status"
                );
            }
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
                if data.state == State::Running && entry.authority.purpose() == Purpose::Normal {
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
        if entry.authority.purpose() == Purpose::Initialization {
            return format!(
                "error: {volume}: private initialization requires exact operation status"
            );
        }
        if entry.proof.claims().first_epoch == 0 {
            return format!("error: {volume}: FirstEpoch 0 requires device-info-v2");
        }
        let data = entry.data.lock().expect("entry");
        match self.identity_fields(entry, &data) {
            Ok(fields) => format!("ok {fields}"),
            Err(error) => format!("error: {error}"),
        }
    }
    pub(crate) fn device_info_v2(&self, volume: &str) -> String {
        let r = self.registry.lock().expect("registry");
        let Some(entry) = r.entries.get(volume) else {
            return "ok none".into();
        };
        if entry.authority.purpose() == Purpose::Initialization {
            return format!(
                "error: {volume}: private initialization requires exact operation status"
            );
        }
        let data = entry.data.lock().expect("entry");
        match self.identity_fields_v2(entry, &data) {
            Ok(fields) => format!("ok {fields}"),
            Err(error) => format!("error: {error}"),
        }
    }
    /// Lookup never adopts by name: an occupied different operation/purpose is stale.
    /// The epoch is the immutable verified start-token epoch, not later metadata history.
    pub(crate) fn operation_status(
        &self,
        volume: &str,
        operation: &str,
        purpose: Purpose,
    ) -> String {
        if !crate::epochs::valid_volume(volume)
            || !flaminio_repl::initialization::valid_operation(operation)
        {
            return "error: invalid attachment operation".into();
        }
        let r = self.registry.lock().expect("registry");
        let Some(entry) = r.entries.get(volume) else {
            return "ok none".into();
        };
        if entry.authority.operation() != Some(operation) || entry.authority.purpose() != purpose {
            return format!("error: {volume}: stale attachment operation or purpose");
        }
        if purpose == Purpose::Normal && entry.proof.claims().first_epoch == 0 {
            return format!("error: {volume}: FirstEpoch 0 requires attachment-status-v2");
        }
        let data = entry.data.lock().expect("entry");
        let epoch = entry.proof.claims().epoch;
        if data.state == State::Starting {
            return format!("ok starting {operation} {epoch}");
        }
        match self.identity_fields(entry, &data) {
            Ok(fields) => format!("ok bound {operation} {epoch} {fields}"),
            Err(error) => format!("error: {error}"),
        }
    }
    pub(crate) fn operation_status_v2(&self, volume: &str, operation: &str) -> String {
        if !crate::epochs::valid_volume(volume)
            || !flaminio_repl::initialization::valid_operation(operation)
        {
            return "error: invalid attachment operation".into();
        }
        let r = self.registry.lock().expect("registry");
        let Some(entry) = r.entries.get(volume) else {
            return "ok none".into();
        };
        if entry.authority.operation() != Some(operation)
            || entry.authority.purpose() != Purpose::Normal
        {
            return format!("error: {volume}: stale attachment operation or purpose");
        }
        let data = entry.data.lock().expect("entry");
        let epoch = entry.proof.claims().epoch;
        if data.state == State::Starting {
            return format!("ok starting {operation} {epoch}");
        }
        match self.identity_fields_v2(entry, &data) {
            Ok(fields) => format!("ok bound {operation} {epoch} {fields}"),
            Err(error) => format!("error: {error}"),
        }
    }
    fn identity_fields(&self, entry: &Entry, data: &EntryData) -> Result<String, String> {
        let mut fields = format!(
            "{} {} {} {} {} {}",
            entry.volume,
            data.state.name(),
            self.boot,
            self.instance,
            entry.generation,
            entry.proof.claims().first_epoch,
        );
        if data.state != State::Starting {
            let (Some(id), Some(held)) = (data.id, data.held.as_ref()) else {
                return Err(format!("{}: device identity unavailable", entry.volume));
            };
            fields.push_str(&format!(" /dev/ublkb{id} {} {}", held.rdev, held.diskseq));
        }
        Ok(fields)
    }
    fn identity_fields_v2(&self, entry: &Entry, data: &EntryData) -> Result<String, String> {
        let claims = entry.proof.claims();
        let lid = if claims.first_epoch == 0 {
            if claims.legacy_incarnation == [0; 16] {
                return Err(format!(
                    "{}: FirstEpoch 0 requires a nonzero LID",
                    entry.volume
                ));
            }
            flaminio_io::text::format_lid(claims.legacy_incarnation)
        } else {
            "-".into()
        };
        let mut fields = format!(
            "{} {} {} {} {} {} {}",
            entry.volume,
            data.state.name(),
            self.boot,
            self.instance,
            entry.generation,
            claims.first_epoch,
            lid,
        );
        if data.state != State::Starting {
            let (Some(id), Some(held)) = (data.id, data.held.as_ref()) else {
                return Err(format!("{}: device identity unavailable", entry.volume));
            };
            fields.push_str(&format!(" /dev/ublkb{id} {} {}", held.rdev, held.diskseq));
        }
        Ok(fields)
    }
    /// Capture and compare under registry -> entry; the waiter holds this Arc, never a later V.
    pub(crate) fn detach(&self, volume: &str, identity: Option<&Identity>) -> String {
        self.detach_within(volume, identity, Duration::from_secs(30))
    }
    pub(crate) fn detach_v2(
        &self,
        volume: &str,
        identity: &flaminio_io::text::IdentityV2,
    ) -> String {
        let v1 = Identity {
            boot: identity.boot.clone(),
            instance: identity.instance,
            generation: identity.generation,
            first_epoch: identity.first_epoch,
            rdev: identity.rdev,
            diskseq: identity.diskseq,
        };
        self.detach_within_lid(
            volume,
            Some(&v1),
            Some(identity.lid),
            Duration::from_secs(30),
        )
    }
    fn detach_within(&self, volume: &str, identity: Option<&Identity>, within: Duration) -> String {
        self.detach_within_lid(volume, identity, None, within)
    }
    fn detach_within_lid(
        &self,
        volume: &str,
        identity: Option<&Identity>,
        lid: Option<Option<[u8; 16]>>,
        within: Duration,
    ) -> String {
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
            if identity.is_some()
                && entry.proof.claims().first_epoch == 0
                && identity.is_some_and(|id| id.first_epoch != 0)
            {
                return format!("error: {volume}: FirstEpoch 0 requires detach-device-v2");
            }
            if let Some(expected_lid) = lid {
                let claims = entry.proof.claims();
                let lid_ok = if claims.first_epoch == 0 {
                    expected_lid == Some(claims.legacy_incarnation)
                } else {
                    expected_lid.is_none()
                };
                if identity.is_some_and(|id| claims.first_epoch != id.first_epoch) || !lid_ok {
                    return format!("error: {volume}: identity: stale attachment");
                }
            }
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
            .wait_timeout_while(data, within, |d| !d.ended)
            .expect("detach wait");
        if !data.ended {
            format!("error: {volume}: the device did not stop within 30 s")
        } else if identity.is_some() {
            "ok detached".into()
        } else {
            "ok".into()
        }
    }
    fn engine_access(&self) -> Option<Arc<dyn EngineAccess>> {
        self.access.get().and_then(Weak::upgrade)
    }
    /// `attach-readonly`: authorized by the live writable attachment's whole identity, like a
    /// conditional detach. Idempotent per key; reserves, attaches and marks nothing.
    pub(crate) fn reserve_readonly(
        &self,
        volume: &str,
        identity: &Identity,
        key: &str,
    ) -> Result<ReadonlyStart, String> {
        if !crate::epochs::valid_volume(volume) || !flaminio_io::text::valid_readonly_key(key) {
            return Err("invalid attach-readonly arguments".into());
        }
        let none = || format!("{volume}: no writable attachment to serve read-only");
        let mut r = self.registry.lock().expect("registry");
        let Some(entry) = r.entries.get(volume).cloned() else {
            return Err(none());
        };
        if entry.authority.purpose() != Purpose::Normal {
            return Err(none());
        }
        let data = entry.data.lock().expect("entry");
        if !identity_matches(identity, self, &entry, &data) {
            return Err(format!("{volume}: identity: stale attachment"));
        }
        if data.state != State::Running || !entry.live.load(Ordering::SeqCst) {
            return Err(none());
        }
        let index = (volume.to_string(), entry.generation, key.to_string());
        if let Some(existing) = r.readonly.get(&index) {
            let d = existing.data.lock().expect("frontend");
            return match (d.state, d.id, d.held.is_some()) {
                (State::Running, Some(id), true) => self
                    .engine_access()
                    .and_then(|e| e.retry_permit(volume, &entry.proof, &entry.authority))
                    .map(|permit| {
                        permit.consume();
                        ReadonlyStart::Running(id)
                    })
                    .ok_or_else(|| format!("{volume}: the attachment is no longer live")),
                (state, ..) => Err(format!("{volume}: read-only device is {}", state.name())),
            };
        }
        let access = self.engine_access().ok_or_else(none)?;
        let (stop, stops) = mpsc::channel();
        let size = access
            .add_readonly(volume, entry.generation, key, stop.clone())
            .map_err(|e| format!("{volume}: {e}"))?;
        drop(data);
        let frontend = Arc::new(Frontend {
            volume: volume.into(),
            generation: entry.generation,
            first_epoch: entry.proof.claims().first_epoch,
            key: key.into(),
            data: Mutex::new(FrontendData {
                state: State::Starting,
                id: None,
                held: None,
                ended: false,
            }),
            ended: Condvar::new(),
            stop,
            stops: Mutex::new(stops),
        });
        r.readonly.insert(index, frontend.clone());
        Ok(ReadonlyStart::New { frontend, size })
    }
    /// The frontend's device is up and held: it runs if it is still registered here and in the
    /// engine, and its attachment is still live. Otherwise the caller drops `held`, unlocked.
    pub(crate) fn readonly_running(
        &self,
        frontend: &Arc<Frontend>,
        held: HeldDevice,
    ) -> Result<(), HeldDevice> {
        let r = self.registry.lock().expect("registry");
        let registered = r
            .readonly
            .get(&frontend_index(frontend))
            .is_some_and(|f| Arc::ptr_eq(f, frontend));
        let Some(entry) = r
            .entries
            .get(&frontend.volume)
            .filter(|entry| entry.generation == frontend.generation)
        else {
            return Err(held);
        };
        let entry_data = entry.data.lock().expect("entry");
        let mut data = frontend.data.lock().expect("frontend");
        let access = self.engine_access();
        if !registered
            || !entry.live.load(Ordering::SeqCst)
            || entry_data.state != State::Running
            || data.state != State::Starting
            || !access
                .as_ref()
                .is_some_and(|e| e.has_readonly(frontend.generation, &frontend.key))
        {
            return Err(held);
        }
        // The success is the attachment's: its clock and authority at completion, as a retry.
        let Some(permit) =
            access.and_then(|e| e.retry_permit(&entry.volume, &entry.proof, &entry.authority))
        else {
            return Err(held);
        };
        permit.consume();
        data.held = Some(held);
        data.state = State::Running;
        Ok(())
    }
    /// The frontend's device is deleted (or was never made): forget it here and in the engine.
    pub(crate) fn remove_readonly(&self, frontend: &Arc<Frontend>) {
        let held = {
            let mut r = self.registry.lock().expect("registry");
            let index = frontend_index(frontend);
            if r.readonly
                .get(&index)
                .is_some_and(|f| Arc::ptr_eq(f, frontend))
            {
                r.readonly.remove(&index);
                if let Some(access) = self.engine_access() {
                    access.remove_readonly(frontend.generation, &frontend.key);
                }
            }
            let mut data = frontend.data.lock().expect("frontend");
            data.state = State::Stopping;
            data.ended = true;
            data.held.take()
        };
        drop(held);
        frontend.ended.notify_all();
    }
    /// `readonly-device-info VOLUME MAJ:MIN`: the read-only device's identity, like `device-info`.
    /// It never answers "starting": a starting device holds no rdev yet, so it is `ok none`.
    pub(crate) fn readonly_device_info(&self, volume: &str, rdev: Rdev) -> String {
        let r = self.registry.lock().expect("registry");
        for frontend in r.readonly.values().filter(|f| f.volume == volume) {
            let data = frontend.data.lock().expect("frontend");
            let Some(held) = data.held.as_ref().filter(|h| h.rdev == rdev) else {
                continue;
            };
            if data.state != State::Running {
                return format!("error: {volume}: read-only device is {}", data.state.name());
            }
            return format!(
                "ok {volume} running {} {} {} {} {} {}",
                self.boot,
                self.instance,
                frontend.generation,
                frontend.first_epoch,
                held.rdev,
                held.diskseq
            );
        }
        "ok none".into()
    }
    /// `detach-readonly`: a conditional teardown of one read-only device by its own identity.
    /// It never ends the writable attachment.
    pub(crate) fn detach_readonly(&self, volume: &str, identity: &Identity) -> String {
        self.detach_readonly_within(volume, identity, Duration::from_secs(30))
    }
    fn detach_readonly_within(
        &self,
        volume: &str,
        identity: &Identity,
        within: Duration,
    ) -> String {
        let frontend = {
            let r = self.registry.lock().expect("registry");
            let Some(frontend) = r
                .readonly
                .values()
                .find(|f| {
                    f.volume == volume
                        && f.data
                            .lock()
                            .expect("frontend")
                            .held
                            .as_ref()
                            .is_some_and(|h| h.rdev == identity.rdev)
                })
                .cloned()
            else {
                return "ok absent".into();
            };
            let mut data = frontend.data.lock().expect("frontend");
            if identity.boot != self.boot
                || identity.instance != self.instance
                || identity.generation != frontend.generation
                || identity.first_epoch != frontend.first_epoch
                || data
                    .held
                    .as_ref()
                    .is_none_or(|h| h.diskseq != identity.diskseq)
            {
                return format!("error: {volume}: identity: stale attachment");
            }
            data.state = State::Stopping;
            drop(data);
            frontend
        };
        let _ = frontend.stop.send(());
        let data = frontend.data.lock().expect("frontend");
        let (data, _) = frontend
            .ended
            .wait_timeout_while(data, within, |d| !d.ended)
            .expect("detach wait");
        if data.ended {
            "ok detached".into()
        } else {
            format!(
                "error: {volume}: the device did not stop within {}",
                crate::control::seconds(within)
            )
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
            if Entry::stopping_notice(&mut data, Instant::now()) {
                eprintln!(
                    "flaminio-io: {volume}: stopping for over 5 minutes; root detach required"
                );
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
        && (identity.first_epoch != 0 || entry.proof.claims().legacy_incarnation != [0; 16])
        && data
            .held
            .as_ref()
            .is_some_and(|h| h.rdev == identity.rdev && h.diskseq == identity.diskseq)
}
struct Route {
    generation: u64,
    /// Submitted by a read-only frontend (issue #79): the writable device's purge leaves it.
    readonly: bool,
    waiter: Waiter,
    wake: Arc<EventFd>,
}
pub(crate) struct Core<D: BlockDevice> {
    pub engine: Engine<D>,
    routes: HashMap<u64, Route>,
    next_op: u64,
    #[cfg(test)]
    before_piece: Option<Box<dyn FnOnce() + Send>>,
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
        let outputs = self.engine.take_output();
        self.route_outputs(outputs, origin)
    }
    fn route_outputs(
        &mut self,
        outputs: Vec<Output>,
        origin: Option<RawFd>,
    ) -> (Vec<Output>, Vec<Arc<EventFd>>) {
        let mut lifecycle = Vec::new();
        let mut wakes: Vec<Arc<EventFd>> = Vec::new();
        #[cfg(test)]
        if outputs.iter().any(|o| matches!(o, Output::Piece { .. }))
            && let Some(pause) = self.before_piece.take()
        {
            pause();
        }
        for output in outputs {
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
    #[cfg(test)]
    pub(crate) fn submit(
        &mut self,
        generation: u64,
        volume: String,
        io: flaminio_node::engine::Io,
        waiter: Waiter,
        wake: Arc<EventFd>,
    ) {
        self.submit_from(false, generation, volume, io, waiter, wake);
    }
    /// `readonly`: the request comes from a read-only frontend of `generation`.
    pub(crate) fn submit_from(
        &mut self,
        readonly: bool,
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
                readonly,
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
    #[cfg(test)]
    waiting: Mutex<Option<WaitObserver<D>>>,
}
impl<D: BlockDevice> Node<D> {
    pub(crate) fn new(engine: Engine<D>, runtime: Arc<Runtime>, eventfd: Arc<EventFd>) -> Self {
        Self {
            core: Mutex::new(Core {
                engine,
                routes: HashMap::new(),
                next_op: 1,
                #[cfg(test)]
                before_piece: None,
            }),
            runtime,
            eventfd,
            #[cfg(test)]
            waiting: Mutex::new(None),
        }
    }
    /// Routes lifecycle outputs, in the engine's order: a start must find the place that an end
    /// before it freed.
    fn route(&self, outputs: Vec<Output>) {
        let mut rest = Vec::new();
        for output in outputs {
            if let Output::Maintain {
                volume,
                epoch,
                token,
                handoff,
            } = output
            {
                self.runtime.route(std::mem::take(&mut rest));
                self.runtime.maintain(Start {
                    volume,
                    epoch,
                    token: token.0,
                    handoff: handoff.0,
                });
            } else {
                rest.push(output);
            }
        }
        self.runtime.route(rest);
    }
    pub(crate) fn pump(&self, origin: Option<RawFd>) {
        let (outputs, wakes) = {
            let mut core = self.core.lock().expect("engine");
            core.flush();
            let gather = core.take_gather_timer();
            let qos = core.take_qos_timer();
            if gather.is_some() || qos.is_some() {
                self.eventfd.signal();
            }
            core.outputs(origin)
        };
        for wake in wakes {
            wake.signal();
        }
        self.route(outputs);
    }
    /// The writable device of `generation` ended: drop its routes. Its read-only frontends'
    /// routes stay: their tags still wait for the engine's answer (`NotAttached` once the
    /// generation detached), and each route ends with it.
    pub(crate) fn purge(&self, generation: u64) {
        let mut core = self.core.lock().expect("engine");
        core.routes
            .retain(|_, r| r.generation != generation || r.readonly);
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
        let permit =
            core.attachment_permit_with_authority(&entry.volume, &entry.proof, &entry.authority)?;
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
    fn retry_permit(
        &self,
        volume: &str,
        proof: &VerifiedHandoff,
        authority: &AttachmentAuthority,
    ) -> Option<SuccessPermit> {
        self.core
            .lock()
            .ok()?
            .attachment_permit_with_authority(volume, proof, authority)
    }
    fn add_readonly(
        &self,
        volume: &str,
        generation: u64,
        key: &str,
        stop: mpsc::Sender<()>,
    ) -> Result<u64, String> {
        self.core
            .lock()
            .map_err(|_| "engine unavailable".to_string())?
            .add_readonly_frontend(volume, generation, key, stop)
    }
    fn has_readonly(&self, generation: u64, key: &str) -> bool {
        self.core
            .lock()
            .is_ok_and(|core| core.has_readonly_frontend(generation, key))
    }
    fn remove_readonly(&self, generation: u64, key: &str) {
        if let Ok(mut core) = self.core.lock() {
            core.remove_readonly_frontend(generation, key);
        }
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
    pub(crate) fn drive(&self, inputs: mpsc::Receiver<Input>) -> std::io::Result<()> {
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
                // A wake for the scrub alone takes no turn, which looks at every request in flight.
                let due = if healthy {
                    core.next_turn().min(turn)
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
                // Here, and not in `pump`: a scan or a plan would delay a queue thread's I/O.
                // Afterwards `scrub_due` is later than this, so waiting for it cannot spin.
                core.scrub_step(Instant::now());
                {
                    let mut metrics = self.runtime.metrics.lock().expect("metrics");
                    metrics.lock_wait = metrics.lock_wait.max(acquired - start);
                    metrics.lateness = metrics.lateness.max(lateness);
                }
                core.take_gather_timer();
                core.take_qos_timer();
                let next = if self.runtime.clock.status().is_healthy() {
                    core.next_turn().min(turn)
                } else {
                    // Quarantine retains only already-submitted work; old maintenance
                    // deadlines can no longer advance and must not cause a busy loop.
                    turn
                };
                let next = if count == 64 {
                    Instant::now()
                } else {
                    // A pass goes on in quarantine too: it needs no clock but the process's own.
                    // Nothing is held in quarantine.
                    let others = core.scrub_due().into_iter().chain(core.qos_due());
                    others.fold(next, Instant::min)
                };
                let outputs = core.outputs(None);
                #[cfg(test)]
                let next = WaitObservation {
                    next,
                    sampled: Instant::now(),
                    // Launch, route removal and the wait decision describe one
                    // engine state; the blocking observer runs outside Core.
                    flushes: self
                        .waiting
                        .lock()
                        .expect("wait observer")
                        .as_ref()
                        .map_or(0, |observer| (observer.sample_flushes)(&core)),
                    pending_io: !core.no_routes(),
                    turned: sent >= due,
                    scrub_due: core.scrub_due(),
                    qos_due: core.qos_due(),
                };
                (outputs, next, stop)
            };
            for wake in wakes {
                wake.signal();
            }
            self.route(outputs);
            if stop {
                self.runtime.report();
                return Ok(());
            }
            if Instant::now() >= report {
                self.runtime.report();
                report = Instant::now() + Duration::from_secs(10);
            }
            #[cfg(test)]
            let next = self
                .waiting
                .lock()
                .expect("wait observer")
                .as_mut()
                .map_or(next.next, |observer| (observer.before_wait)(next));
            self.eventfd
                .wait(next.saturating_duration_since(Instant::now()))?;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::{Fixture, NONCE, proof, proof_fe0};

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

    /// Answers each read at once, from the engine's own thread, with the checksum of 0x55 blocks,
    /// or with `error`. While `hold`, it keeps the reads instead.
    struct ScrubDisk {
        sender: mpsc::Sender<Input>,
        wake: Wake,
        reads: Arc<Mutex<Vec<u64>>>,
        hold: bool,
        error: Option<&'static str>,
    }
    impl flaminio_node::scrub::ScrubReader for ScrubDisk {
        fn submit(&self, read: flaminio_node::scrub::ScrubRead) {
            self.reads.lock().unwrap().push(read.id);
            if self.hold {
                return;
            }
            let crc = flaminio_format::checksum::crc32c(&[0x55; 4096]);
            let result = match self.error {
                Some(e) => Err(std::io::Error::other(e)),
                None => Ok(vec![crc; read.len / 4096]),
            };
            let id = read.id;
            let _ = self.sender.send(Input::ScrubDone { id, result });
            (self.wake)();
        }
    }

    /// A live node whose volume is written whole, 512 blocks, with a scrub at `rate` MiB/s.
    /// The ids of the reads, as they are issued.
    #[allow(clippy::type_complexity)]
    fn scrub_node(
        rate: u64,
        hold: bool,
        error: Option<&'static str>,
    ) -> (
        Arc<Node<flaminio_store::MemDevice>>,
        mpsc::Receiver<Input>,
        Arc<Mutex<Vec<u64>>>,
    ) {
        use flaminio_node::scrub::ScrubConfig;
        let (node, inputs) = live_node();
        let reads = Arc::new(Mutex::new(Vec::new()));
        let mut core = node.core.lock().unwrap();
        let (tx, rx) = smol::channel::unbounded();
        for offset in [0, 1 << 20] {
            core.submit(
                1,
                "v".into(),
                flaminio_node::engine::Io::Write {
                    offset,
                    data: vec![0x55; 1 << 20].into(),
                },
                tx.clone(),
                Arc::new(EventFd::new().unwrap()),
            );
        }
        while !core.no_routes() {
            core.turn();
            core.outputs(None);
        }
        while let Ok(event) = rx.try_recv() {
            assert!(matches!(event, Event::Done(Ok(None))));
        }
        let disk = ScrubDisk {
            sender: node.runtime.sender.clone(),
            wake: node.runtime.wake.clone(),
            reads: reads.clone(),
            hold,
            error,
        };
        let cfg = ScrubConfig::new(rate, None).unwrap();
        core.enable_scrub(Box::new(disk), cfg, Instant::now());
        drop(core);
        (node, inputs, reads)
    }

    /// One line on the node's control socket, and its answer.
    fn ask(node: &Node<flaminio_store::MemDevice>, line: &str) -> String {
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixStream;
        let clock = crate::control::ClockControl {
            domain: node.runtime.clock.clone(),
            nonce: NONCE,
            key: crate::test_support::token_key(),
        };
        let (mut client, server) = UnixStream::pair().unwrap();
        writeln!(client, "{line}").unwrap();
        let (ctl, _requests) = mpsc::channel();
        crate::control::serve(server, &ctl, &node.runtime, &clock);
        let mut answer = String::new();
        BufReader::new(client).read_line(&mut answer).unwrap();
        answer.strip_suffix('\n').unwrap().to_string()
    }

    fn scrub_status(node: &Node<flaminio_store::MemDevice>) -> serde_json::Value {
        let answer = ask(node, "scrub status");
        serde_json::from_str(answer.strip_prefix("ok ").unwrap()).unwrap()
    }

    /// Asks for the status until the last pass is `pass`.
    fn scrub_ended(node: &Node<flaminio_store::MemDevice>, pass: u64) -> serde_json::Value {
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            let status = scrub_status(node);
            if status["last"]["pass"] == pass {
                return status;
            }
            assert!(Instant::now() < deadline, "the pass does not end: {status}");
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    fn stop(
        node: &Node<flaminio_store::MemDevice>,
        engine: std::thread::JoinHandle<std::io::Result<()>>,
    ) {
        node.runtime.send(Input::Stop);
        engine.join().unwrap().unwrap();
    }

    /// The real engine thread with nothing else to do, healthy and in quarantine: it waits no
    /// longer than to the scrub's `due`, and its wakes for the scrub alone take no turn.
    #[test]
    fn an_idle_engine_thread_wakes_for_the_scrub_without_a_turn() {
        for quarantined in [false, true] {
            // 32 reads of 64 KiB, one each 2 ms.
            let (node, inputs, reads) = scrub_node(32, false, None);
            if quarantined {
                node.runtime
                    .clock
                    .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
            }
            let waits = Arc::new(Mutex::new(Vec::new()));
            let seen = waits.clone();
            *node.waiting.lock().unwrap() = Some(WaitObserver {
                sample_flushes: |_| 0,
                before_wait: Box::new(move |planned| {
                    seen.lock().unwrap().push(planned);
                    planned.next
                }),
            });
            let started = Instant::now();
            node.runtime.send(Input::ScrubStart {
                reply: mpsc::channel().0,
            });
            let worker = node.clone();
            let engine = std::thread::spawn(move || worker.drive(inputs));
            let deadline = started + Duration::from_secs(20);
            while reads.lock().unwrap().len() < 32 {
                assert!(Instant::now() < deadline, "quarantined={quarantined}");
                std::thread::sleep(Duration::from_millis(1));
            }
            let status = scrub_ended(&node, 1);
            stop(&node, engine);
            let elapsed = started.elapsed();
            assert_eq!(status["last"]["result"], "complete");
            assert_eq!(status["last"]["checked_blocks"], 512);
            assert_eq!(status["last"]["mismatches"], 0);

            let waits = waits.lock().unwrap();
            let due: Vec<_> = waits.iter().filter(|w| w.scrub_due.is_some()).collect();
            assert!(!due.is_empty(), "the pass never waited for its rate");
            for wait in due {
                assert!(wait.next <= wait.scrub_due.unwrap(), "sleeps past `due`");
            }
            // A turn each 10 ms, whatever the scrub does.
            let turns = waits.iter().filter(|w| w.turned).count() as u128;
            assert!(
                turns <= elapsed.as_millis() / 10 + 1,
                "{turns} turns in {elapsed:?}, quarantined={quarantined}"
            );
        }
    }

    /// "v" at 500 requests a second. The clock stands still at the attach, so a request waits
    /// for 2 ms of it.
    fn limited_node() -> (Arc<Node<flaminio_store::MemDevice>>, mpsc::Receiver<Input>) {
        let mut fixture = Fixture::unattached(None);
        fixture.metadata.lock().unwrap().qos = Some(flaminio_metaclient::pb::QosPolicy {
            iops: 500,
            ..Default::default()
        });
        fixture.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: fixture.proof.clone(),
        });
        let attached = |o: &Output| matches!(o, Output::Attached { .. });
        assert!(fixture.drain().iter().any(attached));
        node_of(fixture)
    }

    fn submit_read(node: &Node<flaminio_store::MemDevice>) -> smol::channel::Receiver<Event> {
        let (tx, rx) = smol::channel::unbounded();
        node.core.lock().unwrap().submit(
            1,
            "v".into(),
            flaminio_node::engine::Io::Read {
                offset: 0,
                len: 4096,
            },
            tx,
            Arc::new(EventFd::new().unwrap()),
        );
        rx
    }

    /// #75: with a request held, the engine's thread sleeps no longer than to its credit.
    #[test]
    fn the_engine_thread_wakes_for_a_held_request() {
        let (node, inputs) = limited_node();
        let answer = submit_read(&node);
        let (seen, waits) = mpsc::channel();
        *node.waiting.lock().unwrap() = Some(WaitObserver {
            sample_flushes: |_| 0,
            before_wait: Box::new(move |planned| {
                let _ = seen.send(planned);
                planned.next
            }),
        });
        let worker = node.clone();
        let engine = std::thread::spawn(move || worker.drive(inputs));
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            // A turn each 10 ms, or the credit, whichever comes first.
            let wait = waits.recv_timeout(deadline - Instant::now()).unwrap();
            let due = wait.qos_due.expect("a request is held");
            assert!(wait.next <= due, "sleeps past the credit");
            if wait.next == due {
                break;
            }
        }
        assert!(answer.try_recv().is_err());
        stop(&node, engine);
    }

    /// #75: a queue's thread that holds a request wakes the engine's, once for each new deadline.
    #[test]
    fn a_pump_signals_an_earlier_qos_deadline() {
        let (node, _inputs) = limited_node();
        let pumped = || {
            std::thread::scope(|s| s.spawn(|| node.pump(None)).join().unwrap());
            node.eventfd.drain()
        };
        pumped();
        assert!(!pumped(), "a signal without a held request");
        let _first = submit_read(&node);
        assert!(pumped(), "the engine's thread sleeps on");
        let _second = submit_read(&node);
        assert!(!pumped(), "the deadline is the same");
    }

    #[test]
    fn a_queue_threads_pump_runs_no_scrub_step() {
        let (node, _inputs, reads) = scrub_node(1024, true, None);
        node.core.lock().unwrap().handle(Input::ScrubStart {
            reply: mpsc::channel().0,
        });
        for _ in 0..3 {
            node.pump(None);
        }
        assert!(reads.lock().unwrap().is_empty(), "read from a queue thread");
        node.core.lock().unwrap().scrub_step(Instant::now());
        assert_eq!(reads.lock().unwrap().len(), 1, "the pass was due");
    }

    #[test]
    fn a_held_read_stops_neither_the_socket_nor_client_io() {
        let (node, inputs, reads) = scrub_node(1024, true, None);
        let worker = node.clone();
        let engine = std::thread::spawn(move || worker.drive(inputs));
        assert_eq!(ask(&node, "scrub stop"), "ok idle");
        assert_eq!(scrub_status(&node)["state"], "idle");
        assert_eq!(ask(&node, "scrub start"), "ok started 1");
        let deadline = Instant::now() + Duration::from_secs(10);
        while reads.lock().unwrap().is_empty() {
            assert!(Instant::now() < deadline, "no read");
            std::thread::sleep(Duration::from_millis(1));
        }
        let (tx, rx) = smol::channel::unbounded();
        for i in 0..8 {
            node.core.lock().unwrap().submit(
                1,
                "v".into(),
                flaminio_node::engine::Io::Write {
                    offset: i * 4096,
                    data: vec![0x66; 4096].into(),
                },
                tx.clone(),
                Arc::new(EventFd::new().unwrap()),
            );
            node.pump(None);
            let event = loop {
                assert!(Instant::now() < deadline, "write {i} is not answered");
                match rx.try_recv() {
                    Ok(event) => break event,
                    Err(_) => std::thread::sleep(Duration::from_micros(200)),
                }
            };
            assert!(matches!(event, Event::Done(Ok(None))));
        }
        assert_eq!(ask(&node, "scrub start"), "ok already-running 1");
        assert_eq!(ask(&node, "scrub stop"), "ok stopping 1");
        // It ends once the read is back.
        let status = scrub_status(&node);
        assert_eq!(status["state"], "running");
        assert_eq!(status["generation"], "0000000000000007");
        assert!(status["last"].is_null());
        let id = reads.lock().unwrap()[0];
        node.runtime.send(Input::ScrubDone {
            id,
            result: Err(std::io::Error::other("late")),
        });
        let status = scrub_ended(&node, 1);
        assert_eq!(status["last"]["result"], "stopped");
        assert_eq!(status["last"]["reason"], "operator");
        assert_eq!(reads.lock().unwrap().len(), 1, "a read after the stop");

        // A pass needs no clock, so the socket's three requests work in quarantine.
        node.runtime
            .clock
            .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
        assert_eq!(ask(&node, "scrub start"), "ok started 2");
        assert_eq!(scrub_status(&node)["running"]["pass"], 2);
        assert_eq!(ask(&node, "scrub stop"), "ok stopping 2");
        stop(&node, engine);
    }

    /// Through the real engine, healthy and in quarantine.
    #[cfg(feature = "lab-tools")]
    #[test]
    fn the_fixture_answers_from_the_engine() {
        let (node, inputs) = live_node();
        let worker = node.clone();
        let engine = std::thread::spawn(move || worker.drive(inputs));
        assert_eq!(ask(&node, "fixture status"), "ok none");
        let refused = "error: v: not a volume of the scrub check";
        assert_eq!(ask(&node, "fixture pin v 0 0"), refused);
        let absent = ask(&node, "fixture pin scrub-1-0123abcd 0 0");
        assert!(
            absent.starts_with("error: scrub-1-0123abcd: no such chunk "),
            "{absent}"
        );
        node.runtime
            .clock
            .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
        assert_eq!(ask(&node, "fixture status"), "ok none");
        let refused = "error: clock quarantined; operator restart required";
        assert_eq!(ask(&node, "fixture pin v 0 0"), refused);
        for command in ["check", "release"] {
            let line = format!("fixture {command} 0000000000000007-1");
            assert_eq!(ask(&node, &line), "error: no such lease");
        }
        stop(&node, engine);
    }

    #[test]
    fn an_error_text_stays_out_of_the_status() {
        const TEXT: &str = "a \"quoted\" \\ text\nof two lines";
        let (node, inputs, _) = scrub_node(1024, false, Some(TEXT));
        let log = Arc::new(Mutex::new(Vec::new()));
        let lines = log.clone();
        node.core
            .lock()
            .unwrap()
            .set_log(Box::new(move |l| lines.lock().unwrap().push(l.to_string())));
        let worker = node.clone();
        let engine = std::thread::spawn(move || worker.drive(inputs));
        assert_eq!(ask(&node, "scrub start"), "ok started 1");
        let status = scrub_ended(&node, 1);
        stop(&node, engine);
        assert_eq!(status["last"]["result"], "complete");
        assert_eq!(status["last"]["unreadable"], 512);
        assert_eq!(status["last"]["findings"][511]["kind"], "unreadable");
        assert!(!status.to_string().contains("quoted"));
        let log = log.lock().unwrap();
        assert!(log.iter().any(|l| l.contains("quoted")));
        assert!(log.iter().all(|l| !l.contains('\n')), "a log line is cut");
    }

    fn held(id: u32) -> HeldDevice {
        static NEXT: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "flaminio-held-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        let file = std::fs::File::create(&path).unwrap();
        std::fs::remove_file(path).unwrap();
        HeldDevice {
            _file: file,
            rdev: Rdev {
                major: 259,
                minor: id,
            },
            diskseq: 12,
        }
    }

    fn live_node() -> (Arc<Node<flaminio_store::MemDevice>>, mpsc::Receiver<Input>) {
        node_of(Fixture::new())
    }

    fn node_of(fixture: Fixture) -> (Arc<Node<flaminio_store::MemDevice>>, mpsc::Receiver<Input>) {
        let fd = Arc::new(EventFd::new().unwrap());
        let wake = {
            let fd = fd.clone();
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
        let node = Arc::new(Node::new(fixture.engine, runtime.clone(), fd));
        let access = node.clone() as Arc<dyn EngineAccess>;
        runtime.access.set(Arc::downgrade(&access)).ok().unwrap();
        (node, fixture.rx)
    }

    fn operation_node(
        private: bool,
    ) -> (
        Arc<Node<flaminio_store::MemDevice>>,
        mpsc::Receiver<Input>,
        VerifiedHandoff,
        AttachmentAuthority,
    ) {
        use crate::test_support::{OP, initialization_credentials, token_key};
        let mut fixture = Fixture::unattached(None);
        let (proof, authority) = if private {
            let (ticket, token, handoff) =
                initialization_credentials("v", "fl-a", 5, 1, OP, &NONCE);
            let key = token_key();
            let mut metadata = fixture.metadata.lock().unwrap();
            metadata.use_profile = 2;
            metadata.initialization = Some(flaminio_metaclient::pb::InitializationState {
                state: 3,
                effective_profile: 2,
                first_epoch: 1,
                epoch: 5,
                node: "fl-a".into(),
                operation: OP.into(),
            });
            (
                key.verify_handoff(&token, &handoff, &NONCE, Purpose::Initialization)
                    .unwrap(),
                AttachmentAuthority::Initialization(key.verify_initialization(&ticket).unwrap()),
            )
        } else {
            (
                fixture.proof.clone(),
                AttachmentAuthority::Operation(OP.into()),
            )
        };
        fixture.engine.handle(Input::AttachOperation {
            volume: "v".into(),
            generation: 1,
            proof: proof.clone(),
            authority: authority.clone(),
        });
        assert!(
            fixture
                .drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { .. }))
        );
        let fd = Arc::new(EventFd::new().unwrap());
        let runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            fixture.tx,
            Arc::new(|| {}),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            7,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        );
        let node = Arc::new(Node::new(fixture.engine, runtime.clone(), fd));
        let access = node.clone() as Arc<dyn EngineAccess>;
        runtime.access.set(Arc::downgrade(&access)).ok().unwrap();
        (node, fixture.rx, proof, authority)
    }

    #[test]
    fn operation_registry_status_retry_and_private_visibility_preserve_exact_authority() {
        use crate::test_support::{OP, OTHER_OP};
        for private in [false, true] {
            let (node, inputs, proof, authority) = operation_node(private);
            let runtime = &node.runtime;
            let mut reservation = runtime
                .reserve_authorized("v", proof.clone(), authority.clone())
                .unwrap();
            reservation.begun = true;
            let entry = reservation.entry.clone();
            assert_eq!(
                runtime.operation_status("v", OP, authority.purpose()),
                format!("ok starting {OP} 5")
            );
            assert!(
                runtime
                    .existing_authorized_retry("v", &proof, &authority)
                    .unwrap()
                    .is_err()
            );
            assert!(
                runtime
                    .reserve_authorized("v", proof.clone(), authority.clone())
                    .is_err()
            );
            assert_eq!(runtime.registry.lock().unwrap().entries.len(), 1);
            entry.data.lock().unwrap().id = Some(83);
            // Fake completion only: the production engine checks authority, not a real block device.
            node.running(&entry, held(83), true).unwrap().consume();
            let expected = format!(
                "ok bound {OP} 5 v running 01234567-89ab-cdef-0123-456789abcdef 7 1 1 /dev/ublkb83 259:83 12"
            );
            assert_eq!(
                runtime.operation_status("v", OP, authority.purpose()),
                expected
            );
            for _ in 0..3 {
                assert_eq!(
                    runtime.existing_authorized_retry("v", &proof, &authority),
                    Some(Ok(83))
                );
            }
            assert!(runtime.existing_retry("v", &proof).unwrap().is_err());
            assert!(
                runtime
                    .operation_status("v", OTHER_OP, authority.purpose())
                    .starts_with("error:")
            );
            let other_purpose = if private {
                Purpose::Normal
            } else {
                Purpose::Initialization
            };
            assert!(
                runtime
                    .operation_status("v", OP, other_purpose)
                    .starts_with("error:")
            );
            assert!(
                runtime
                    .existing_authorized_retry(
                        "v",
                        &proof,
                        &AttachmentAuthority::Operation(OTHER_OP.into())
                    )
                    .unwrap()
                    .is_err()
            );
            if private {
                assert!(runtime.device_info("v").starts_with("error:"));
                assert!(runtime.status(Some("v")).starts_with("error:"));
                assert_eq!(runtime.status(None), "ok none");
                assert_eq!(runtime.list(), "ok limit 8 v running");
            }
            assert_eq!(entry.generation, 1);
            assert!(Arc::ptr_eq(
                &entry,
                &runtime.registry.lock().unwrap().entries["v"]
            ));
            assert!(inputs.try_recv().is_err());
            assert_eq!(*runtime.next_id.lock().unwrap(), 0);
            {
                let mut data = entry.data.lock().unwrap();
                Entry::stopping(&mut data);
            }
            assert_eq!(
                runtime.operation_status("v", OP, authority.purpose()),
                expected.replace(" running ", " stopping ")
            );
            assert!(entry.data.lock().unwrap().held.is_some());
            assert!(
                runtime
                    .existing_authorized_retry("v", &proof, &authority)
                    .unwrap()
                    .is_err()
            );
            runtime
                .clock
                .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
            assert!(
                runtime
                    .existing_authorized_retry("v", &proof, &authority)
                    .unwrap()
                    .is_err()
            );
        }
    }

    #[test]
    fn operation_reissued_initialization_credentials_retry_only_the_retained_live_lifetime() {
        use crate::test_support::{OP, OTHER_OP, initialization_credentials, signer, token_key};
        let reissued =
            |volume: &str, node: &str, epoch, first, operation: &str, nonce: &[u8; 32]| {
                let (ticket, mut token, _) =
                    initialization_credentials(volume, node, epoch, first, operation, nonce);
                token.truncate(token.len() - 64);
                let issued_at = token.len() - 16;
                token[issued_at..issued_at + 8].copy_from_slice(&60i64.to_be_bytes());
                token.extend_from_slice(signer().sign(&token).as_ref());
                let mut handoff = b"FLCH\x01\x02".to_vec();
                handoff.extend_from_slice(nonce);
                handoff.extend_from_slice(
                    ring::digest::digest(&ring::digest::SHA256, &token).as_ref(),
                );
                handoff.extend_from_slice(signer().sign(&handoff).as_ref());
                (
                    token_key()
                        .verify_handoff(&token, &handoff, nonce, Purpose::Initialization)
                        .unwrap(),
                    AttachmentAuthority::Initialization(
                        token_key().verify_initialization(&ticket).unwrap(),
                    ),
                )
            };
        let (node, inputs, original, authority) = operation_node(true);
        let runtime = &node.runtime;
        let (fresh, fresh_authority) = reissued("v", "fl-a", 5, 1, OP, &NONCE);
        assert_eq!(original.claims().issued_at, 0);
        assert_eq!(fresh.claims().issued_at, 60);
        assert!(original.capability() != fresh.capability());
        let mut reservation = runtime
            .reserve_authorized("v", original.clone(), authority)
            .unwrap();
        reservation.begun = true;
        let entry = reservation.entry.clone();
        assert!(
            runtime
                .existing_authorized_retry("v", &fresh, &fresh_authority)
                .unwrap()
                .is_err()
        );
        entry.data.lock().unwrap().id = Some(83);
        node.running(&entry, held(83), true).unwrap().consume();
        let bound = runtime.operation_status("v", OP, Purpose::Initialization);
        let marks = runtime.registry.lock().unwrap().marks.clone();
        assert_eq!(
            runtime.existing_authorized_retry("v", &fresh, &fresh_authority),
            Some(Ok(83))
        );
        assert_eq!(
            runtime.operation_status("v", OP, Purpose::Initialization),
            bound
        );
        for (proof, authority) in [
            reissued("other", "fl-a", 5, 1, OP, &NONCE),
            reissued("v", "fl-b", 5, 1, OP, &NONCE),
            reissued("v", "fl-a", 5, 2, OP, &NONCE),
            reissued("v", "fl-a", 6, 1, OP, &NONCE),
            reissued("v", "fl-a", 5, 1, OTHER_OP, &NONCE),
            reissued("v", "fl-a", 5, 1, OP, &[84; 32]),
            (
                proof("v", 5, &NONCE),
                AttachmentAuthority::Operation(OP.into()),
            ),
        ] {
            assert!(
                node.core
                    .lock()
                    .unwrap()
                    .attachment_permit_with_authority("v", &proof, &authority)
                    .is_none()
            );
            assert!(
                runtime
                    .existing_authorized_retry("v", &proof, &authority)
                    .unwrap()
                    .is_err()
            );
        }
        assert_eq!(entry.generation, 1);
        assert!(entry.proof.capability() == original.capability());
        assert!(Arc::ptr_eq(
            &entry,
            &runtime.registry.lock().unwrap().entries["v"]
        ));
        assert_eq!(runtime.registry.lock().unwrap().marks, marks);
        assert_eq!(*runtime.next_id.lock().unwrap(), 0);
        assert!(inputs.try_recv().is_err());
        assert!(node.core.lock().unwrap().take_output().is_empty());
        Entry::stopping(&mut entry.data.lock().unwrap());
        assert!(
            runtime
                .existing_authorized_retry("v", &fresh, &fresh_authority)
                .unwrap()
                .is_err()
        );
        runtime.registry.lock().unwrap().marks.insert("v".into(), 5);
        runtime.remove(&entry);
        assert!(
            runtime
                .existing_authorized_retry("v", &fresh, &fresh_authority)
                .is_none()
        );
        assert!(
            runtime
                .reserve_authorized("v", fresh, fresh_authority)
                .is_err()
        );
    }

    #[test]
    fn operation_lost_replies_and_conditional_detach_never_adopt_or_remove_a_replacement() {
        use crate::test_support::{OP, OTHER_OP};
        let (node, inputs, proof, authority) = operation_node(true);
        let runtime = &node.runtime;
        let mut reservation = runtime
            .reserve_authorized("v", proof.clone(), authority.clone())
            .unwrap();
        reservation.begun = true;
        let entry = reservation.entry.clone();
        entry.data.lock().unwrap().id = Some(83);
        node.running(&entry, held(83), true).unwrap().consume();
        let status = runtime.operation_status("v", OP, Purpose::Initialization); // lost attach response
        let _lost_status = runtime.operation_status("v", OP, Purpose::Initialization);
        assert_eq!(
            runtime.operation_status("v", OP, Purpose::Initialization),
            status
        );
        let words: Vec<_> = status.split(' ').collect();
        let identity =
            Identity::parse(&[words[6], words[7], words[8], words[9], words[11], words[12]])
                .unwrap();
        for (field, value) in [
            (0, "11234567-89ab-cdef-0123-456789abcdef"),
            (1, "8"),
            (2, "2"),
            (3, "2"),
            (4, "260:83"),
            (4, "259:84"),
            (5, "13"),
        ] {
            let mut tuple = vec![words[6], words[7], words[8], words[9], words[11], words[12]];
            tuple[field] = value;
            assert!(
                runtime
                    .detach("v", Some(&Identity::parse(&tuple).unwrap()))
                    .contains("stale attachment")
            );
            assert!(!entry.data.lock().unwrap().detach);
            assert!(inputs.try_recv().is_err());
        }
        // Server execution is delayed until after replacement. The old tuple cannot select it.
        runtime.remove(&entry);
        let replacement = runtime
            .reserve_authorized(
                "v",
                crate::test_support::proof("v", 6, &NONCE),
                AttachmentAuthority::Operation(OTHER_OP.into()),
            )
            .unwrap();
        assert!(
            runtime
                .detach("v", Some(&identity))
                .contains("stale attachment")
        );
        assert!(!replacement.entry.data.lock().unwrap().detach);
        assert!(
            runtime
                .operation_status("v", OP, Purpose::Initialization)
                .starts_with("error:")
        );
        assert_eq!(
            runtime.operation_status("v", OTHER_OP, Purpose::Normal),
            format!("ok starting {OTHER_OP} 6")
        );
        assert!(inputs.try_recv().is_err());
    }

    #[test]
    fn operation_socket_waiter_loss_keeps_begun_attempt_and_consumed_epoch_owned() {
        use crate::test_support::OP;
        let runtime = runtime();
        let authority = AttachmentAuthority::Operation(OP.into());
        let proof = proof("v", 5, &NONCE);
        let mut reservation = runtime
            .reserve_authorized("v", proof.clone(), authority.clone())
            .unwrap();
        reservation.begun = true;
        let entry = reservation.entry.clone();
        drop(reservation); // waiter disappeared, actual attempt still owns entry
        assert_eq!(
            runtime.operation_status("v", OP, Purpose::Normal),
            format!("ok starting {OP} 5")
        );
        assert!(
            runtime
                .reserve_authorized("v", proof.clone(), authority.clone())
                .is_err()
        );
        runtime.registry.lock().unwrap().marks.insert("v".into(), 5);
        runtime.remove(&entry);
        assert_eq!(
            runtime.operation_status("v", OP, Purpose::Normal),
            "ok none"
        );
        assert!(runtime.reserve_authorized("v", proof, authority).is_err());
        assert_eq!(*runtime.next_id.lock().unwrap(), 0);
    }

    #[test]
    fn concurrent_reservations_cannot_oversubscribe_and_late_starts_keep_their_slot() {
        let (runtime, inputs) = runtime_with_inputs();
        runtime.registry.lock().unwrap().limit = 8;
        let barrier = Arc::new(std::sync::Barrier::new(18));
        let workers: Vec<_> = (0..17)
            .map(|i| {
                let runtime = runtime.clone();
                let barrier = barrier.clone();
                std::thread::spawn(move || {
                    let volume = format!("v{i}");
                    let proof = proof(&volume, 5, &NONCE);
                    barrier.wait();
                    runtime.reserve(&volume, proof)
                })
            })
            .collect();
        barrier.wait();
        let mut reserved = Vec::new();
        for worker in workers {
            match worker.join().unwrap() {
                Ok(mut r) => {
                    r.begun = true;
                    reserved.push(r);
                }
                Err(why) => assert!(why.contains(": limit:"), "{why}"),
            }
        }
        assert_eq!(reserved.len(), 8);
        let old = reserved.pop().unwrap().entry.clone();
        // A caller timeout does not remove a device whose startup has begun.
        drop(reserved);
        assert_eq!(runtime.registry.lock().unwrap().entries.len(), 8);
        old.data.lock().unwrap().state = State::Running;
        assert!(runtime.reserve("next", proof("next", 5, &NONCE)).is_err());
        runtime.remove(&old);
        assert!(runtime.reserve("next", proof("next", 5, &NONCE)).is_ok());
        assert!(
            inputs.try_recv().is_err(),
            "reservation cannot consult metadata"
        );
    }

    #[test]
    fn reservations_validate_claims_marks_and_names_before_slot_or_metadata() {
        use crate::test_support::{credentials, token_key};
        let (runtime, inputs) = runtime_with_inputs();
        for volume in ["", "../v", "a b", &"a".repeat(129)] {
            assert!(runtime.reserve(volume, proof("v", 5, &NONCE)).is_err());
        }
        assert!(runtime.reserve("w", proof("v", 5, &NONCE)).is_err());
        let (token, handoff) = credentials("v", "fl-b", 5, 1, &NONCE);
        let wrong_node = token_key()
            .verify_handoff(
                &token,
                &handoff,
                &NONCE,
                flaminio_net::handoff::Purpose::Normal,
            )
            .unwrap();
        assert!(runtime.reserve("v", wrong_node).is_err());
        runtime.registry.lock().unwrap().marks.insert("v".into(), 5);
        for epoch in [4, 5] {
            assert!(
                runtime
                    .reserve("v", proof("v", epoch, &NONCE))
                    .err()
                    .unwrap()
                    .contains(": epoch:")
            );
        }
        assert!(runtime.registry.lock().unwrap().entries.is_empty());
        assert!(inputs.try_recv().is_err());
        let v = "a".repeat(128);
        assert!(runtime.reserve(&v, proof(&v, 5, &NONCE)).is_ok());
        assert!(runtime.reserve("v", proof("v", 6, &NONCE)).is_ok());
    }

    #[test]
    fn list_bound_and_legacy_status_cover_all_entry_states() {
        let runtime = runtime();
        runtime.registry.lock().unwrap().limit = 16;
        let mut reservations = Vec::new();
        for i in 0..16 {
            let name = format!("{i:02}{}", "v".repeat(126));
            let mut r = runtime.reserve(&name, proof(&name, 5, &NONCE)).unwrap();
            r.begun = true;
            r.entry.data.lock().unwrap().state = State::Stopping;
            reservations.push(r);
        }
        assert!(runtime.list().len() < 4096);
        assert_eq!(runtime.status(None), "ok none");
        for (i, state) in [State::Starting, State::Running, State::Stopping]
            .into_iter()
            .enumerate()
        {
            let entry = &reservations[i].entry;
            let mut data = entry.data.lock().unwrap();
            data.state = state;
            data.id = Some(i as u32);
            data.held = Some(held(i as u32));
            drop(data);
            assert!(runtime.status(Some(&entry.volume)).contains(state.name()));
        }
        assert_eq!(
            runtime.status(None),
            format!("ok {} /dev/ublkb1", reservations[1].entry.volume)
        );
        assert_eq!(runtime.status(Some("missing")), "ok none");
    }

    #[test]
    fn exact_live_retry_returns_the_existing_device_and_cannot_restart_a_dead_target() {
        let (node, inputs) = live_node();
        let mut reservation = node.runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        reservation.begun = true;
        reservation.entry.data.lock().unwrap().id = Some(83);
        node.running(&reservation.entry, held(83), false)
            .unwrap()
            .consume();
        assert_eq!(
            node.runtime.existing_retry("v", &proof("v", 5, &NONCE)),
            Some(Ok(83))
        );
        assert!(
            node.runtime
                .existing_retry("v", &proof("v", 6, &NONCE))
                .unwrap()
                .is_err()
        );
        assert!(
            inputs.try_recv().is_err(),
            "retry must create no new engine start"
        );
        node.core.lock().unwrap().handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        assert!(
            node.runtime
                .existing_retry("v", &proof("v", 5, &NONCE))
                .unwrap()
                .is_err()
        );
    }

    #[test]
    fn detach_waits_for_its_generation_with_both_final_stop_interleavings() {
        for end_first in [false, true] {
            let (node, _inputs) = live_node();
            let mut r = node.runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
            r.begun = true;
            let old = r.entry.clone();
            old.data.lock().unwrap().id = Some(83);
            node.running(&old, held(83), false).unwrap().consume();
            if end_first {
                node.device_ended(&old, true);
            }
            let runtime = node.runtime.clone();
            let (tx, rx) = mpsc::channel();
            let detach = std::thread::spawn(move || {
                tx.send(runtime.detach("v", None)).unwrap();
            });
            if !end_first {
                old.stops
                    .lock()
                    .unwrap()
                    .recv_timeout(Duration::from_secs(2))
                    .unwrap();
                // Stop/delete may block on its device thread; these locks remain available.
                assert!(node.core.try_lock().is_ok());
                assert!(node.runtime.registry.try_lock().is_ok());
                assert!(node.runtime.list().contains("v stopping"));
                assert!(node.runtime.reserve("w", proof("w", 5, &NONCE)).is_ok());
                node.device_ended(&old, true);
            }
            let answered = if end_first {
                Some(rx.recv_timeout(Duration::from_secs(2)).unwrap())
            } else {
                None
            };
            let replacement = node.runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
            assert_eq!(
                answered.unwrap_or_else(|| rx.recv_timeout(Duration::from_secs(2)).unwrap()),
                "ok"
            );
            detach.join().unwrap();
            node.device_ended(&old, true); // duplicate finalization cannot touch new V
            node.runtime.remove(&old);
            assert!(Arc::ptr_eq(
                &node.runtime.registry.lock().unwrap().entries["v"],
                &replacement.entry
            ));
            assert!(!replacement.entry.data.lock().unwrap().detach);
            assert_eq!(node.runtime.registry.lock().unwrap().running, 0);
        }
    }

    #[test]
    fn stopping_report_is_emitted_once_at_five_minutes_and_stale_deposition_is_ignored() {
        let runtime = runtime();
        let mut r = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        r.begun = true;
        let old = r.entry.clone();
        {
            let mut data = old.data.lock().unwrap();
            Entry::stopping(&mut data);
            let since = data.since.unwrap();
            assert!(!Entry::stopping_notice(
                &mut data,
                since + Duration::from_secs(299)
            ));
            assert!(Entry::stopping_notice(
                &mut data,
                since + Duration::from_secs(300)
            ));
            assert!(!Entry::stopping_notice(
                &mut data,
                since + Duration::from_secs(600)
            ));
        }
        runtime.remove(&old);
        let newer = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
        runtime.route(vec![Output::Deposed {
            volume: "v".into(),
            generation: old.generation,
        }]);
        assert_eq!(newer.entry.data.lock().unwrap().state.name(), "starting");
        assert!(newer.entry.stops.lock().unwrap().try_recv().is_err());
        assert!(newer.entry.answers.lock().unwrap().try_recv().is_err());
    }

    #[test]
    fn detach_timeout_retains_the_stopping_entry_until_its_actual_final_stop() {
        let (node, _inputs) = live_node();
        let mut r = node.runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        r.begun = true;
        r.entry.data.lock().unwrap().id = Some(83);
        node.running(&r.entry, held(83), false).unwrap().consume();
        // The private duration seam executes the actual 30-second timeout branch without
        // adding thirty seconds to each hermetic test invocation.
        for _ in 0..2 {
            assert_eq!(
                node.runtime.detach_within("v", None, Duration::ZERO),
                "error: v: the device did not stop within 30 s"
            );
            assert!(node.runtime.list().contains("v stopping"));
            assert!(r.entry.data.lock().unwrap().held.is_some());
        }
        assert!(node.core.try_lock().is_ok());
        assert!(node.runtime.registry.try_lock().is_ok());
        node.device_ended(&r.entry, true);
        assert!(node.runtime.registry.lock().unwrap().entries.is_empty());
        assert!(r.entry.data.lock().unwrap().held.is_none());
    }

    #[test]
    fn ten_thousand_inputs_with_two_lock_contenders_keep_engine_wait_and_turns_bounded() {
        let (node, inputs) = live_node();
        let stopped = Arc::new(AtomicBool::new(false));
        let contenders: Vec<_> = (0..2)
            .map(|_| {
                let node = node.clone();
                let stopped = stopped.clone();
                std::thread::spawn(move || {
                    while !stopped.load(Ordering::Acquire) {
                        drop(node.core.lock().unwrap());
                        std::thread::yield_now();
                    }
                })
            })
            .collect();
        for _ in 0..10_000 {
            node.runtime.send(Input::Nop);
        }
        let worker_node = node.clone();
        let worker = std::thread::spawn(move || worker_node.drive(inputs).unwrap());
        let (tx, rx) = mpsc::channel();
        node.runtime.send(Input::InspectLocal {
            volume: "v".into(),
            offset: 0,
            len: 4096,
            reply: tx,
        });
        let complete = rx.recv_timeout(Duration::from_secs(5));
        node.runtime.send(Input::Stop);
        worker.join().unwrap();
        stopped.store(true, Ordering::Release);
        for contender in contenders {
            contender.join().unwrap();
        }
        assert!(
            complete.is_ok(),
            "input sentinel did not complete: {complete:?}"
        );
        let metrics = node.runtime.metrics.lock().unwrap();
        assert!(
            metrics.lock_wait < Duration::from_millis(100),
            "lock wait {:?}",
            metrics.lock_wait
        );
        assert!(
            metrics.lateness < Duration::from_millis(100),
            "turn lateness {:?}",
            metrics.lateness
        );
    }

    #[test]
    fn remote_piece_is_routed_before_local_completion_while_the_engine_lock_is_paused() {
        use flaminio_metaclient::pb;
        use flaminio_net::frame::Frame;
        use flaminio_node::engine::Io;
        use flaminio_node::net::NetEvent;
        let mut fixture = Fixture::unattached(Some(pb::Volume {
            use_profile: pb::UseProfile::Unknown as i32,
            initialization: Some(pb::InitializationState {
                state: pb::InitializationPhase::SealedRaw as i32,
                effective_profile: pb::UseProfile::Raw as i32,
                first_epoch: 1,
                ..Default::default()
            }),
            id: "v".into(),
            size_bytes: 2 << 20,
            chunk_bytes: 1 << 20,
            replicas: 1,
            min_isr: 1,
            epoch: 5,
            target: "fl-a".into(),
            chunks: ["fl-a", "fl-b"]
                .into_iter()
                .map(|node| pb::ChunkMeta {
                    replicas: vec![node.into()],
                    isr: vec![node.into()],
                    ..Default::default()
                })
                .collect(),
            ..Default::default()
        }));
        fixture.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "v".into(),
            generation: 1,
            proof: fixture.proof.clone(),
        });
        assert!(
            fixture
                .drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { .. }))
        );
        // The real Target opens local req 1, then remote req 2/key 1. Its fake network
        // peer answers the actual production input; no target or routing model is used.
        fixture.engine.handle(Input::Net(NetEvent::Reply {
            key: 1,
            frame: Frame::Fenced {
                req: 2,
                uncertain: vec![(1, vec![])],
            },
        }));
        fixture.drain();
        let runtime = runtime();
        let node = Arc::new(Node::new(
            fixture.engine,
            runtime,
            Arc::new(EventFd::new().unwrap()),
        ));
        let (tx, rx) = smol::channel::unbounded();
        node.core.lock().unwrap().submit(
            1,
            "v".into(),
            Io::ReadDirect {
                offset: (1 << 20) - 4096,
                len: 8192,
            },
            tx,
            Arc::new(EventFd::new().unwrap()),
        );
        node.pump(None);
        let lr = match rx.try_recv().unwrap() {
            Event::Local(lr) => lr,
            _ => panic!("expected local half"),
        };
        let mut bytes = vec![0x99; 8192];
        let plan = node
            .core
            .lock()
            .unwrap()
            .plan_local_read(&lr, &mut bytes[..4096])
            .unwrap();
        assert!(plan.reads().is_empty()); // new, known-zero local chunk
        assert_eq!(&bytes[..4096], &[0; 4096]);
        let (paused, pause) = mpsc::channel();
        node.core.lock().unwrap().before_piece = Some(Box::new(move || {
            paused.send(()).unwrap();
            std::thread::sleep(Duration::from_millis(200));
        }));
        let remote_node = node.clone();
        let remote = std::thread::spawn(move || {
            let mut core = remote_node.core.lock().unwrap();
            core.handle(Input::Net(NetEvent::Reply {
                key: 1,
                frame: Frame::Data {
                    req: 7,
                    data: vec![0x77; 4096],
                },
            }));
            drop(core);
            remote_node.pump(None);
        });
        pause.recv_timeout(Duration::from_secs(2)).unwrap();
        let local_node = node.clone();
        let (started, starting) = mpsc::channel();
        let local = std::thread::spawn(move || {
            started.send(()).unwrap();
            let mut core = local_node.core.lock().unwrap();
            core.local_read_done(&lr, Some(plan), true);
            drop(core);
            local_node.pump(None);
        });
        starting.recv_timeout(Duration::from_secs(2)).unwrap();
        // Deliberately never wait for local completion before the fixed pause releases.
        remote.join().unwrap();
        local.join().unwrap();
        match rx.try_recv().unwrap() {
            Event::Piece { at, data } => bytes[at..at + data.len()].copy_from_slice(&data),
            _ => panic!("Done overtook the remote data"),
        }
        assert!(matches!(rx.try_recv().unwrap(), Event::Done(Ok(None))));
        assert_eq!(&bytes[..4096], &[0; 4096]);
        assert_eq!(&bytes[4096..], &[0x77; 4096]);
        assert!(rx.try_recv().is_err());
        assert!(node.core.lock().unwrap().no_routes());
    }

    #[test]
    fn two_real_targets_share_commits_keep_same_tag_routes_and_discard_a_detached_generations_reads()
     {
        use flaminio_node::engine::Io;
        use std::sync::atomic::AtomicUsize;
        let mut fixture = Fixture::new();
        let meta = fixture.metadata.clone();
        {
            let mut v = meta.lock().unwrap();
            v.id = "w".into();
        }
        fixture.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof("w", 5, &NONCE),
        });
        assert!(
            fixture.drain().iter().any(
                |o| matches!(o, Output::Attached { volume, generation: 2, .. } if volume == "w")
            )
        );
        let node = Node::new(fixture.engine, runtime(), Arc::new(EventFd::new().unwrap()));
        let before = node.core.lock().unwrap().device().flushes();
        let (vtx, vrx) = smol::channel::unbounded();
        let (wtx, wrx) = smol::channel::unbounded();
        let vwake = Arc::new(EventFd::new().unwrap());
        let wwake = Arc::new(EventFd::new().unwrap());
        {
            let mut core = node.core.lock().unwrap();
            core.add_arrivals(1, Arc::new(AtomicUsize::new(2)));
            core.add_arrivals(2, Arc::new(AtomicUsize::new(3)));
            assert_eq!(core.arrivals(), 5);
            for (volume, generation, tx, wake, byte) in [
                ("v", 1, vtx.clone(), vwake.clone(), 0x11),
                ("w", 2, wtx.clone(), wwake.clone(), 0x22),
            ] {
                core.submit(
                    generation,
                    volume.into(),
                    Io::Write {
                        offset: 0,
                        data: vec![byte; 4096].into(),
                    },
                    tx,
                    wake,
                );
            }
        }
        node.pump(None);
        assert_eq!(
            node.core.lock().unwrap().device().flushes() - before,
            1,
            "both targets must share one durable commit"
        );
        assert!(matches!(vrx.try_recv().unwrap(), Event::Done(Ok(None))));
        assert!(matches!(wrx.try_recv().unwrap(), Event::Done(Ok(None))));
        {
            let mut core = node.core.lock().unwrap();
            core.submit(
                1,
                "v".into(),
                Io::ReadDirect {
                    offset: 0,
                    len: 4096,
                },
                vtx.clone(),
                vwake.clone(),
            );
            core.submit(
                2,
                "w".into(),
                Io::Read {
                    offset: 0,
                    len: 4096,
                },
                wtx.clone(),
                wwake.clone(),
            );
        }
        node.pump(None);
        let old = match vrx.try_recv().unwrap() {
            Event::Local(lr) => lr,
            _ => panic!("expected direct local read"),
        };
        let old_plan = node
            .core
            .lock()
            .unwrap()
            .plan_local_read(&old, &mut vec![0; 4096])
            .unwrap();
        assert!(
            matches!(wrx.try_recv().unwrap(), Event::Done(Ok(Some(data))) if data == vec![0x22;4096])
        );
        node.core.lock().unwrap().handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        node.pump(None);
        assert!(matches!(
            vrx.try_recv().unwrap(),
            Event::Done(Err(flaminio_node::engine::IoError::NotAttached))
        ));
        node.purge(1);
        assert_eq!(node.core.lock().unwrap().arrivals(), 3);
        {
            let mut v = meta.lock().unwrap();
            v.id = "v".into();
            v.epoch = 6;
        }
        node.core.lock().unwrap().handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "v".into(),
            generation: 3,
            proof: proof("v", 6, &NONCE),
        });
        for _ in 0..12 {
            let mut core = node.core.lock().unwrap();
            while let Ok(input) = fixture.rx.try_recv() {
                core.handle(input);
            }
            core.turn();
            for output in core.take_output() {
                if let Output::MarkEpoch {
                    volume, generation, ..
                } = output
                {
                    core.handle(Input::Marked { volume, generation });
                }
            }
        }
        {
            let mut core = node.core.lock().unwrap();
            assert_eq!(core.attachment_generation("v"), Some(3));
            assert!(core.try_fast_read("v", 1, 0, 4096).is_none());
            assert!(core.plan_local_read(&old, &mut vec![0; 4096]).is_err());
            core.local_read_done(&old, Some(old_plan), true);
            assert!(core.take_output().is_empty());
            core.submit(
                3,
                "v".into(),
                Io::Read {
                    offset: 0,
                    len: 4096,
                },
                vtx,
                vwake,
            );
            core.submit(
                2,
                "w".into(),
                Io::Read {
                    offset: 0,
                    len: 4096,
                },
                wtx,
                wwake,
            );
        }
        node.pump(None);
        assert!(
            matches!(vrx.try_recv().unwrap(), Event::Done(Ok(Some(data))) if data == vec![0x11;4096])
        );
        assert!(
            matches!(wrx.try_recv().unwrap(), Event::Done(Ok(Some(data))) if data == vec![0x22;4096])
        );
        assert!(node.core.lock().unwrap().no_routes());
        assert!(vrx.try_recv().is_err());
        assert!(wrx.try_recv().is_err());
    }

    #[test]
    fn async_commits_follow_first_and_last_devices_and_sync_override() {
        for sync in [false, true] {
            let (node, _inputs) = live_node();
            node.core
                .lock()
                .unwrap()
                .set_commit_target_bytes(flaminio_node::engine::DEFAULT_COMMIT_TARGET_BYTES);
            assert!(!node.core.lock().unwrap().holding());
            let mut r = node.runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
            r.begun = true;
            r.entry.data.lock().unwrap().id = Some(83);
            node.running(&r.entry, held(83), sync).unwrap().consume();
            assert_eq!(node.core.lock().unwrap().holding(), !sync);
            node.device_ended(&r.entry, true);
            assert!(!node.core.lock().unwrap().holding());
            assert_eq!(node.runtime.registry.lock().unwrap().running, 0);
        }
    }

    #[test]
    fn gather_and_arrival_deadlines_armed_by_a_queue_wake_the_input_worker() {
        use flaminio_node::engine::Io;
        use flaminio_store::MemDevice;
        use std::sync::atomic::AtomicUsize;

        struct Worker {
            node: Arc<Node<MemDevice>>,
            resume: Option<mpsc::Sender<()>>,
            thread: Option<std::thread::JoinHandle<std::io::Result<()>>>,
        }
        impl Drop for Worker {
            fn drop(&mut self) {
                if let Some(resume) = self.resume.take() {
                    let _ = resume.send(());
                }
                self.node.runtime.send(Input::Stop);
                let result = self.thread.take().unwrap().join();
                if !std::thread::panicking() {
                    result.unwrap().unwrap();
                }
            }
        }

        for (arriving, overdue, expired_gather) in [
            (0, false, false),
            (1, false, false),
            (0, true, false),
            (1, true, false),
            (0, false, true),
            (1, false, true),
            (0, true, true),
            (1, true, true),
        ] {
            let (node, inputs) = live_node();
            let (waiting, waits) = mpsc::channel();
            let (parked, parked_rx) = mpsc::channel();
            let (resume, resumed) = mpsc::channel();
            let eventfd = node.eventfd.clone();
            let mut first_wait = true;
            *node.waiting.lock().unwrap() = Some(WaitObserver {
                sample_flushes: |core| core.device().flushes(),
                before_wait: Box::new(move |planned| {
                    if std::mem::take(&mut first_wait) {
                        // This is the real worker, before its real ppoll. Remove earlier
                        // wakes before allowing the queue to arm its new deadline.
                        eventfd.drain();
                        parked.send(()).unwrap();
                        resumed.recv_timeout(Duration::from_secs(2)).unwrap();
                        // Make that one stale wait outlast the wake bound. Only pump's
                        // real eventfd signal can promptly advance the worker; later
                        // waits use the production deadline unchanged.
                        return Instant::now() + Duration::from_secs(2);
                    }
                    let _ = waiting.send(planned);
                    planned.next
                }),
            });
            let worker_node = node.clone();
            let mut worker = Worker {
                node: node.clone(),
                resume: Some(resume),
                thread: Some(std::thread::spawn(move || worker_node.drive(inputs))),
            };
            parked_rx.recv_timeout(Duration::from_secs(2)).unwrap();
            let (tx, rx) = smol::channel::unbounded();
            let (initial_due, due, flushes) = {
                let mut core = node.core.lock().unwrap();
                core.set_async_commits(true);
                core.set_commit_target_bytes(8 << 20);
                core.set_commit_gather(Duration::from_millis(2));
                // Land a two-write group so the next group's count target is two.
                // One request on its own may correctly launch early by the count rule.
                let (prime, primed) = smol::channel::unbounded();
                for offset in [0, 64 << 10] {
                    core.submit(
                        1,
                        "v".into(),
                        Io::Write {
                            offset,
                            data: vec![0x33; 64 << 10].into(),
                        },
                        prime.clone(),
                        Arc::new(EventFd::new().unwrap()),
                    );
                }
                for _ in 0..3 {
                    core.flush();
                    core.outputs(None);
                }
                assert!(matches!(primed.try_recv(), Ok(Event::Done(Ok(None)))));
                assert!(matches!(primed.try_recv(), Ok(Event::Done(Ok(None)))));
                if expired_gather {
                    // Staging after the previous group's gather expires arms a
                    // fresh window. Force the race that exposed a stale capture.
                    std::thread::sleep(
                        core.next_wakeup().saturating_duration_since(Instant::now()),
                    );
                }
                core.submit(
                    1,
                    "v".into(),
                    Io::Write {
                        offset: 128 << 10,
                        data: vec![0x44; 64 << 10].into(),
                    },
                    tx,
                    Arc::new(EventFd::new().unwrap()),
                );
                core.flush();
                assert!(core.outputs(None).0.is_empty());
                assert!(
                    rx.try_recv().is_err(),
                    "positive control must arm a held group"
                );
                // Staging can replace an expired gather. Capture that actual
                // window before arrivals can extend an already-due one by 8 ms.
                let due = core.next_wakeup();
                if expired_gather {
                    // Also cross the new gather before registering arrivals.
                    // The captured base must still get exactly one extension.
                    std::thread::sleep(due.saturating_duration_since(Instant::now()));
                }
                core.add_arrivals(1, Arc::new(AtomicUsize::new(arriving)));
                (
                    due,
                    due + if arriving > 0 {
                        Duration::from_millis(8)
                    } else {
                        Duration::ZERO
                    },
                    core.device().flushes(),
                )
            };
            if overdue {
                // Instrumentation or scheduling can let the deadline pass before
                // pump or the worker runs. An immediate launch is then correct.
                std::thread::sleep(due.saturating_duration_since(Instant::now()));
            }
            node.pump(None);
            if overdue {
                let core = node.core.lock().unwrap();
                assert!(core.device().flushes() > flushes);
                assert!(
                    !core.no_routes(),
                    "an overdue commit is launched while its frontend route still exists"
                );
            }
            let released = Instant::now();
            worker.resume.take().unwrap().send(()).unwrap();
            let awakened = waits.recv_timeout(Duration::from_millis(100));
            let mut observed = None;
            let mut planned = Vec::new();
            if let Ok(first) = awakened {
                planned.push(first);
            }
            if awakened.is_ok() {
                while Instant::now() < due + Duration::from_secs(1) {
                    if node.core.lock().unwrap().device().flushes() > flushes {
                        observed = Some(Instant::now());
                        break;
                    }
                    std::thread::sleep(Duration::from_micros(100));
                }
                // Include a real wait planned after the request completed. Its
                // next window belongs to a later group, not the tested deadline.
                while observed.is_some()
                    && !planned
                        .iter()
                        .any(|wait| wait.flushes > flushes && !wait.pending_io && wait.next > due)
                {
                    let remaining =
                        (due + Duration::from_secs(1)).saturating_duration_since(Instant::now());
                    let Ok(wait) = waits.recv_timeout(remaining) else {
                        break;
                    };
                    planned.push(wait);
                }
            }
            // Stop only after recording the wake result: its own signal must not
            // satisfy the queue-wake oracle. Drop also releases and joins on panic.
            drop(worker);
            let first = awakened.expect("queue signal must wake the worker within 100 ms");
            assert!(first.sampled - released < Duration::from_millis(100));
            let at = observed.expect("input worker failed to release the armed group");
            assert!(matches!(rx.try_recv(), Ok(Event::Done(Ok(None)))));
            planned.extend(waits.try_iter());
            assert!(
                planned
                    .iter()
                    .any(|wait| wait.flushes > flushes && !wait.pending_io && wait.next > due),
                "the trace must include a later wait after the tested request completed"
            );
            for wait in &planned {
                if wait.flushes > flushes {
                    // Launch ends this deadline even when its frontend route
                    // still awaits the next completion/maintenance turn.
                    continue;
                }
                let deadline = if wait.sampled < initial_due {
                    initial_due
                } else {
                    due
                };
                if wait.sampled < deadline {
                    assert!(
                        wait.next <= deadline,
                        "worker must wait no later than its armed deadline: arrivals={arriving}, overdue={overdue}, expired_gather={expired_gather}, next={:?}, deadline={deadline:?}",
                        wait.next,
                    );
                }
            }
            let late = at.saturating_duration_since(due);
            eprintln!(
                "acceptance: arrivals={arriving}, overdue={overdue}, expired_gather={expired_gather}, worker wake {:?}, deadline lateness {late:?}, exact gather/arrival waits {}/{}",
                first.sampled - released,
                planned.iter().any(|wait| wait.next == initial_due),
                planned.iter().any(|wait| wait.next == due),
            );
            assert!(at >= due, "held group launched before its deadline");
            assert!(
                late < Duration::from_millis(100),
                "deadline launch exceeded the engine bound: {late:?}"
            );
        }
    }

    #[test]
    fn attach_readonly_stale_identity_refuses_without_engine_effect_or_generation_bump() {
        const KEY: &str = "0123456789abcdef0123456789abcdef";
        let text = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12";
        let parse = |words: &[&str]| Identity::parse(words).unwrap();
        let (node, inputs) = live_node();
        let runtime = &node.runtime;
        let words: Vec<_> = text.split_whitespace().collect();
        // No attachment yet: nothing to serve.
        assert_eq!(
            runtime
                .reserve_readonly("v", &parse(&words), KEY)
                .err()
                .unwrap(),
            "v: no writable attachment to serve read-only"
        );
        let mut reservation = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        reservation.begun = true;
        reservation.entry.data.lock().unwrap().id = Some(83);
        node.running(&reservation.entry, held(83), false)
            .unwrap()
            .consume();
        for (field, value) in [
            (0, "11234567-89ab-cdef-0123-456789abcdef"),
            (1, "8"),
            (2, "2"),
            (3, "2"),
            (4, "260:83"),
            (4, "259:84"),
            (5, "13"),
        ] {
            let mut stale = words.clone();
            stale[field] = value;
            assert_eq!(
                runtime
                    .reserve_readonly("v", &parse(&stale), KEY)
                    .err()
                    .unwrap(),
                "v: identity: stale attachment"
            );
            assert!(runtime.registry.lock().unwrap().readonly.is_empty());
            assert!(!node.core.lock().unwrap().has_readonly_frontend(1, KEY));
        }
        assert!(
            inputs.try_recv().is_err(),
            "no engine input: no attach, no epoch"
        );
        assert_eq!(*runtime.next_id.lock().unwrap(), 0);
        // The matching identity serves over generation 1 and advances nothing.
        let Ok(ReadonlyStart::New { frontend, size }) =
            runtime.reserve_readonly("v", &parse(&words), KEY)
        else {
            panic!("no frontend");
        };
        assert_eq!(
            (size, frontend.generation, frontend.first_epoch),
            (2 << 20, 1, 1)
        );
        assert!(node.core.lock().unwrap().has_readonly_frontend(1, KEY));
        assert_eq!(
            runtime
                .reserve_readonly("v", &parse(&words), KEY)
                .err()
                .unwrap(),
            "v: read-only device is starting"
        );
        frontend.data.lock().unwrap().id = Some(90);
        assert!(runtime.readonly_running(&frontend, held(90)).is_ok());
        assert!(matches!(
            runtime.reserve_readonly("v", &parse(&words), KEY),
            Ok(ReadonlyStart::Running(90))
        ));
        assert_eq!(
            runtime.readonly_device_info(
                "v",
                Rdev {
                    major: 259,
                    minor: 90
                }
            ),
            "ok v running 01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:90 12"
        );
        assert_eq!(
            runtime.readonly_device_info(
                "v",
                Rdev {
                    major: 259,
                    minor: 83
                }
            ),
            "ok none"
        );
        // A conditional teardown by the read-only device's own identity.
        let own = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:90 12";
        let own: Vec<_> = own.split_whitespace().collect();
        for (field, value) in [
            (0, "11234567-89ab-cdef-0123-456789abcdef"),
            (1, "8"),
            (2, "2"),
            (3, "2"),
            (5, "13"),
        ] {
            let mut stale = own.clone();
            stale[field] = value;
            assert_eq!(
                runtime.detach_readonly("v", &parse(&stale)),
                "error: v: identity: stale attachment"
            );
            assert!(frontend.data.lock().unwrap().state == State::Running);
        }
        let mut other = own.clone();
        other[4] = "259:91";
        assert_eq!(runtime.detach_readonly("v", &parse(&other)), "ok absent");
        let device = {
            let (runtime, frontend) = (runtime.clone(), frontend.clone());
            std::thread::spawn(move || {
                frontend.stops.lock().unwrap().recv().unwrap();
                runtime.remove_readonly(&frontend);
            })
        };
        assert_eq!(runtime.detach_readonly("v", &parse(&own)), "ok detached");
        device.join().unwrap();
        assert_eq!(runtime.detach_readonly("v", &parse(&own)), "ok absent");
        assert!(!node.core.lock().unwrap().has_readonly_frontend(1, KEY));
        assert!(reservation.entry.data.lock().unwrap().state == State::Running);
        // The per-attachment cap, then the generation's detach stops every frontend.
        let mut frontends = Vec::new();
        for n in 0..flaminio_node::engine::MAX_READONLY_FRONTENDS {
            let key = format!("{n:032x}");
            let Ok(ReadonlyStart::New { frontend, .. }) =
                runtime.reserve_readonly("v", &parse(&words), &key)
            else {
                panic!("frontend {n}");
            };
            frontends.push(frontend);
        }
        assert!(
            runtime
                .reserve_readonly("v", &parse(&words), KEY)
                .err()
                .unwrap()
                .starts_with("v: limit: 64 read-only devices")
        );
        node.core.lock().unwrap().handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        for frontend in &frontends {
            assert!(frontend.stops.lock().unwrap().try_recv().is_ok());
            assert!(
                !node
                    .core
                    .lock()
                    .unwrap()
                    .has_readonly_frontend(1, &frontend.key)
            );
        }
        assert!(inputs.try_recv().is_err());
        assert_eq!(
            runtime
                .reserve("w", proof("w", 5, &NONCE))
                .unwrap()
                .entry
                .generation,
            2
        );
    }

    const RO_KEY: &str = "0123456789abcdef0123456789abcdef";
    const WRITABLE: &str = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12";

    fn parse_identity(text: &str) -> Identity {
        Identity::parse(&text.split_whitespace().collect::<Vec<_>>()).unwrap()
    }

    /// v's live writable attachment, generation 1 at 259:83, and its identity.
    fn readonly_attachment() -> (
        Arc<Node<flaminio_store::MemDevice>>,
        mpsc::Receiver<Input>,
        Reservation,
        Identity,
    ) {
        let (node, inputs) = live_node();
        let mut reservation = node.runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        reservation.begun = true;
        reservation.entry.data.lock().unwrap().id = Some(83);
        node.running(&reservation.entry, held(83), false)
            .unwrap()
            .consume();
        (node, inputs, reservation, parse_identity(WRITABLE))
    }

    fn new_frontend(runtime: &Runtime, identity: &Identity, key: &str) -> Arc<Frontend> {
        match runtime.reserve_readonly("v", identity, key) {
            Ok(ReadonlyStart::New { frontend, .. }) => frontend,
            Ok(ReadonlyStart::Running(_)) => panic!("{key}: already running"),
            Err(e) => panic!("{key}: {e}"),
        }
    }

    #[test]
    fn readonly_success_takes_an_attachment_permit_at_completion() {
        let (node, inputs, _reservation, identity) = readonly_attachment();
        let runtime = &node.runtime;
        let running = new_frontend(runtime, &identity, RO_KEY);
        running.data.lock().unwrap().id = Some(90);
        assert!(runtime.readonly_running(&running, held(90)).is_ok());
        let starting = new_frontend(runtime, &identity, "1123456789abcdef0123456789abcdef");
        // The clock fails after the lines were admitted, before the device completes.
        runtime
            .clock
            .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
        assert!(runtime.readonly_running(&starting, held(91)).is_err());
        {
            let data = starting.data.lock().unwrap();
            assert!(data.state == State::Starting && data.held.is_none());
        }
        // A retry of the running key answers no device either.
        assert_eq!(
            runtime
                .reserve_readonly("v", &identity, RO_KEY)
                .err()
                .unwrap(),
            "v: the attachment is no longer live"
        );
        assert!(inputs.try_recv().is_err());
    }

    #[test]
    fn readonly_running_refuses_a_removed_frontend_or_a_detached_generation() {
        let (node, _inputs, reservation, identity) = readonly_attachment();
        let runtime = &node.runtime;
        let removed = new_frontend(runtime, &identity, RO_KEY);
        runtime.remove_readonly(&removed);
        assert!(runtime.readonly_running(&removed, held(90)).is_err());
        {
            let data = removed.data.lock().unwrap();
            assert!(data.state == State::Stopping && data.ended && data.held.is_none());
        }
        assert!(runtime.registry.lock().unwrap().readonly.is_empty());
        let detached = new_frontend(runtime, &identity, RO_KEY);
        node.core.lock().unwrap().handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        assert!(detached.stops.lock().unwrap().try_recv().is_ok());
        assert!(runtime.readonly_running(&detached, held(91)).is_err());
        {
            let data = detached.data.lock().unwrap();
            assert!(data.state == State::Starting && data.held.is_none());
        }
        assert!(reservation.entry.data.lock().unwrap().state == State::Running);
    }

    #[test]
    fn readonly_ready_refuses_a_disk_the_kernel_left_writable() {
        let sysfs = std::env::temp_dir().join(format!("flaminio-ro-ready-{}", std::process::id()));
        std::fs::create_dir_all(sysfs.join("ublkb90")).unwrap();
        for ro in [None, Some("0\n"), Some("1\n")] {
            let (node, _inputs, _reservation, identity) = readonly_attachment();
            let runtime = &node.runtime;
            let frontend = new_frontend(runtime, &identity, RO_KEY);
            match ro {
                Some(ro) => std::fs::write(sysfs.join("ublkb90/ro"), ro).unwrap(),
                None => {
                    let _ = std::fs::remove_file(sysfs.join("ublkb90/ro"));
                }
            }
            let (reply, answer) = mpsc::channel();
            let open = |path: &std::path::Path, root: &std::path::Path, id: u32| {
                assert_eq!(
                    (path, root, id),
                    (std::path::Path::new("/dev/ublkb90"), sysfs.as_path(), 90)
                );
                Ok(held(90))
            };
            let ok = ro == Some("1\n");
            assert_eq!(
                crate::ublk::readonly_ready(
                    runtime,
                    &frontend,
                    "/dev/ublkb90",
                    90,
                    &sysfs,
                    open,
                    &reply
                ),
                ok,
                "{ro:?}"
            );
            let answer = answer.try_recv().unwrap();
            let data = frontend.data.lock().unwrap();
            if ok {
                assert_eq!(answer, "ok /dev/ublkb90");
                assert!(data.state == State::Running && data.held.is_some());
            } else {
                assert!(
                    answer.starts_with("error: v: no read-only ublk facility"),
                    "{ro:?}: {answer}"
                );
                assert!(data.state == State::Stopping && data.ended && data.held.is_none());
                assert!(runtime.registry.lock().unwrap().readonly.is_empty());
                assert!(!node.core.lock().unwrap().has_readonly_frontend(1, RO_KEY));
            }
        }
        std::fs::remove_dir_all(sysfs).unwrap();
    }

    #[test]
    fn readonly_and_writable_identities_and_volumes_never_cross() {
        let (node, inputs, reservation, identity) = readonly_attachment();
        let runtime = &node.runtime;
        let frontend = new_frontend(runtime, &identity, RO_KEY);
        frontend.data.lock().unwrap().id = Some(90);
        assert!(runtime.readonly_running(&frontend, held(90)).is_ok());
        // detach-readonly with the writable device's identity: no read-only device has it.
        assert_eq!(runtime.detach_readonly("v", &identity), "ok absent");
        // detach-device with the read-only device's identity: not the attachment's.
        let readonly = parse_identity("01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:90 12");
        assert_eq!(
            runtime.detach("v", Some(&readonly)),
            "error: v: identity: stale attachment"
        );
        {
            let data = reservation.entry.data.lock().unwrap();
            assert!(data.state == State::Running && !data.detach);
        }
        assert!(reservation.entry.live.load(Ordering::SeqCst));
        assert!(frontend.data.lock().unwrap().state == State::Running);
        assert!(frontend.stops.lock().unwrap().try_recv().is_err());
        // attach-readonly naming another live volume with v's identity.
        let mut w = runtime.reserve("w", proof("w", 5, &NONCE)).unwrap();
        w.begun = true;
        {
            let mut data = w.entry.data.lock().unwrap();
            data.state = State::Running;
            data.id = Some(84);
            data.held = Some(held(84));
        }
        w.entry.live.store(true, Ordering::SeqCst);
        assert_eq!(
            runtime
                .reserve_readonly("w", &identity, RO_KEY)
                .err()
                .unwrap(),
            "w: identity: stale attachment"
        );
        assert!(
            !node
                .core
                .lock()
                .unwrap()
                .has_readonly_frontend(w.entry.generation, RO_KEY)
        );
        assert_eq!(runtime.registry.lock().unwrap().readonly.len(), 1);
        assert!(inputs.try_recv().is_err());
        // No device thread here: the teardown reports its real limit.
        assert_eq!(
            runtime.detach_readonly_within("v", &readonly, Duration::from_millis(100)),
            "error: v: the device did not stop within 0.1 s"
        );
    }

    #[test]
    fn attach_readonly_never_serves_an_initialization_attachment() {
        let (node, inputs, proof, authority) = operation_node(true);
        let runtime = &node.runtime;
        let mut reservation = runtime.reserve_authorized("v", proof, authority).unwrap();
        reservation.begun = true;
        reservation.entry.data.lock().unwrap().id = Some(83);
        node.running(&reservation.entry, held(83), true)
            .unwrap()
            .consume();
        assert_eq!(
            runtime
                .reserve_readonly("v", &parse_identity(WRITABLE), RO_KEY)
                .err()
                .unwrap(),
            "v: no writable attachment to serve read-only"
        );
        assert!(runtime.registry.lock().unwrap().readonly.is_empty());
        assert!(!node.core.lock().unwrap().has_readonly_frontend(1, RO_KEY));
        assert!(inputs.try_recv().is_err());
    }

    #[test]
    fn direct_socket_reports_each_state_and_quarantine_gates_new_conditional_detach() {
        use crate::test_support::token_key;
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixStream;
        let (node, inputs) = live_node();
        let runtime = &node.runtime;
        let (ctl, requests) = mpsc::channel();
        let clock = crate::control::ClockControl {
            domain: runtime.clock.clone(),
            nonce: NONCE,
            key: token_key(),
        };
        let command = |line: &str| {
            let (mut client, server) = UnixStream::pair().unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            writeln!(client, "{line}").unwrap();
            crate::control::serve(server, &ctl, runtime, &clock);
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            answer.trim_end_matches('\n').to_string()
        };
        assert_eq!(command("status"), "ok none");
        assert_eq!(command("device-info v"), "ok none");
        assert_eq!(command("device-info-v2 v"), "ok none");
        let mut r = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        r.begun = true;
        for state in [State::Starting, State::Running, State::Stopping] {
            {
                let mut data = r.entry.data.lock().unwrap();
                data.state = state;
                if state != State::Starting {
                    data.id = Some(83);
                    data.held = Some(held(83));
                }
            }
            assert!(command("status v").starts_with(&format!("ok v {}", state.name())));
            assert!(command("device-info v").starts_with(&format!(
                "ok v {} 01234567-89ab-cdef-0123-456789abcdef 7 1 1",
                state.name()
            )));
            assert!(command("device-info-v2 v").starts_with(&format!(
                "ok v {} 01234567-89ab-cdef-0123-456789abcdef 7 1 1 -",
                state.name()
            )));
            assert_eq!(command("list"), format!("ok limit 8 v {}", state.name()));
            assert_eq!(
                command("status"),
                if state == State::Running {
                    "ok v /dev/ublkb83"
                } else {
                    "ok none"
                }
            );
        }
        let identity = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12";
        r.entry.data.lock().unwrap().stopped = true;
        assert_eq!(
            command(&format!("detach-device v {identity}")),
            "ok detached"
        );
        assert_eq!(command(&format!("detach-device v {identity}")), "ok absent");
        let replacement = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
        assert_eq!(
            command(&format!("detach-device v {identity}")),
            "error: v: identity: stale attachment"
        );
        assert!(!replacement.entry.data.lock().unwrap().detach);
        assert!(inputs.try_recv().is_err());
        assert!(requests.try_recv().is_err());
        runtime
            .clock
            .quarantine(flaminio_node::clock::ClockFault::SampleFailed);
        for line in [
            format!("detach-device v {identity}"),
            "delete v".into(),
            "detach v".into(),
            format!("attach-readonly v {identity} 0123456789abcdef0123456789abcdef"),
            format!("detach-readonly v {identity}"),
        ] {
            assert_eq!(
                command(&line),
                "error: clock quarantined; operator restart required"
            );
        }
        assert!(!replacement.entry.data.lock().unwrap().detach);
        assert!(inputs.try_recv().is_err());
        assert!(requests.try_recv().is_err(), "no read-only device started");
        assert!(runtime.registry.lock().unwrap().readonly.is_empty());
        assert!(!node.core.lock().unwrap().has_readonly_frontend(
            replacement.entry.generation,
            "0123456789abcdef0123456789abcdef"
        ));
    }

    #[test]
    fn local_pool_exhaustion_logs_the_pool_and_affects_another_target() {
        const CHILD: &str = "FLAMINIO_TEST_LOCAL_POOL_EXHAUSTION";
        if std::env::var_os(CHILD).is_none() {
            let output = std::process::Command::new(std::env::current_exe().unwrap())
                .args(["--exact", "runtime::tests::local_pool_exhaustion_logs_the_pool_and_affects_another_target", "--nocapture"])
                .env(CHILD, "1").output().unwrap();
            assert!(
                output.status.success(),
                "fixture failed: {}",
                String::from_utf8_lossy(&output.stderr)
            );
            let logs = String::from_utf8_lossy(&output.stderr);
            assert!(
                logs.lines().any(|line| line.contains("data clusters")),
                "A15-S5-OOS: local exhaustion must log the pool that ran out; stderr was:\n{logs}"
            );
            return;
        }
        use flaminio_metaclient::pb;
        use flaminio_node::engine::Io;
        let mut f = Fixture::unattached(Some(pb::Volume {
            use_profile: pb::UseProfile::Unknown as i32,
            initialization: Some(pb::InitializationState {
                state: pb::InitializationPhase::SealedRaw as i32,
                effective_profile: pb::UseProfile::Raw as i32,
                first_epoch: 1,
                ..Default::default()
            }),
            id: "v".into(),
            size_bytes: 1 << 30,
            chunk_bytes: 1 << 30,
            replicas: 1,
            min_isr: 1,
            epoch: 5,
            target: "fl-a".into(),
            chunks: vec![pb::ChunkMeta {
                replicas: vec!["fl-a".into()],
                isr: vec!["fl-a".into()],
                ..Default::default()
            }],
            ..Default::default()
        }));
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "v".into(),
            generation: 1,
            proof: f.proof.clone(),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { .. }))
        );
        f.metadata.lock().unwrap().id = "w".into();
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof("w", 5, &NONCE),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { volume, .. } if volume == "w"))
        );
        let capacity = f.engine.service().store().stats().data_clusters;
        let cluster = f.engine.cluster_size();
        let mut exhausted = false;
        for i in 0..=capacity {
            let op = 10_000 + i;
            f.engine.handle(Input::Io {
                volume: "v".into(),
                generation: 1,
                op,
                io: Io::Write {
                    offset: i * cluster,
                    data: vec![0x11; 4096].into(),
                },
            });
            let out = f.drain();
            if !out
                .iter()
                .any(|o| matches!(o, Output::Done { op: done, result: Ok(_), .. } if *done == op))
            {
                exhausted = true;
                break;
            }
        }
        assert!(exhausted, "fixture did not exhaust its real data allocator");
        let stats = f.engine.service().store().stats();
        assert_eq!(stats.data_used, capacity);
        f.engine.handle(Input::Io {
            volume: "w".into(),
            generation: 2,
            op: 99_999,
            io: Io::Write {
                offset: 0,
                data: vec![0x22; 4096].into(),
            },
        });
        assert!(!f.drain().iter().any(|o| matches!(
            o,
            Output::Done {
                op: 99_999,
                result: Ok(_),
                ..
            }
        )));
        assert_eq!(f.engine.attachment_generation("v"), Some(1));
        assert_eq!(f.engine.attachment_generation("w"), Some(2));
        assert!(f.engine.clock_domain().status().is_healthy());
        f.engine.service().store().fsck(false).unwrap();
        for (volume, generation, offset, op) in [("v", 1, 0, 100_001), ("w", 2, cluster, 100_002)] {
            f.engine.handle(Input::Io {
                volume: volume.into(),
                generation,
                op,
                io: Io::Read { offset, len: 4096 },
            });
        }
        let out = f.drain();
        assert!(out.iter().any(|o| matches!(o, Output::Done { op: 100_001, result: Ok(Some(data)), .. } if data == &vec![0x11;4096])));
        assert!(out.iter().any(|o| matches!(o, Output::Done { op: 100_002, result: Ok(Some(data)), .. } if data == &vec![0;4096])));
    }

    #[test]
    fn a_real_store_error_fails_both_targets_writes() {
        use flaminio_node::engine::Io;
        let mut f = Fixture::new();
        f.metadata.lock().unwrap().id = "w".into();
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof("w", 5, &NONCE),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { volume, .. } if volume == "w"))
        );
        f.engine.device().fail_after(Some(0));
        for (volume, generation, op) in [("v", 1, 200_001), ("w", 2, 200_002)] {
            f.engine.handle(Input::Io {
                volume: volume.into(),
                generation,
                op,
                io: Io::Write {
                    offset: 4096,
                    data: vec![0x44; 4096].into(),
                },
            });
        }
        let mut out = f.drain();
        // Respect ordinary outage waiting: advance the actual qualified elapsed clock,
        // feeding real timeout/heartbeat/refresh turns rather than forcing deposition.
        for seconds in 1..=4 {
            f.clock.ns.store(seconds * 1_000_000_000, Ordering::SeqCst);
            out.extend(f.drain());
            assert!(f.engine.clock_domain().status().is_healthy());
        }
        for op in [200_001, 200_002] {
            assert!(out.iter().any(|o| matches!(o, Output::Done { op: done, result: Err(_), permit: None, .. } if *done == op)),
                "A15-S6-STORE-ERROR: failed local store must fail both writes; op {op}, outputs {out:?}");
        }
    }

    #[test]
    fn terminal_store_failure_keeps_completed_success_and_fails_each_pending_write_once() {
        use flaminio_node::engine::{Io, IoError};
        let mut f = Fixture::new();
        f.metadata.lock().unwrap().id = "w".into();
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof("w", 5, &NONCE),
        });
        assert!(f.drain().iter().any(|o| matches!(
            o, Output::Attached { volume, .. } if volume == "w"
        )));
        f.engine.handle(Input::Io {
            volume: "v".into(),
            generation: 1,
            op: 200_004,
            io: Io::Write {
                offset: 4096,
                data: vec![0x33; 4096].into(),
            },
        });
        // Leave the durable success in the engine's output batch while the next writes fail.
        f.engine.flush();
        f.engine.device().fail_after(Some(0));
        for (volume, generation, op) in [("v", 1, 200_005), ("w", 2, 200_006)] {
            f.engine.handle(Input::Io {
                volume: volume.into(),
                generation,
                op,
                io: Io::Write {
                    offset: 8192,
                    data: vec![0x44; 4096].into(),
                },
            });
        }
        let mut out = f.drain();
        out.extend(f.drain());
        assert_eq!(
            out.iter()
                .filter(|o| matches!(
                    o,
                    Output::Done {
                        op: 200_004,
                        result: Ok(_),
                        permit: Some(_),
                        ..
                    }
                ))
                .count(),
            1
        );
        for (volume, generation, op) in [("v", 1, 200_005), ("w", 2, 200_006)] {
            assert_eq!(out.iter().filter(|o| matches!(o,
                Output::Done { generation: g, op: done, result: Err(IoError::StoreFailed), permit: None }
                    if *g == generation && *done == op
            )).count(), 1);
            assert_eq!(out.iter().filter(|o| matches!(o,
                Output::TargetFailed { volume: v, generation: g } if v == volume && *g == generation
            )).count(), 1);
        }
    }

    #[test]
    fn terminal_store_failure_stops_only_the_captured_device_generation() {
        let runtime = runtime();
        let mut r = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
        r.begun = true;
        let old = r.entry.clone();
        old.data.lock().unwrap().state = State::Running;
        runtime.route(vec![Output::TargetFailed {
            volume: "v".into(),
            generation: old.generation,
        }]);
        assert_eq!(old.data.lock().unwrap().state.name(), "stopping");
        assert!(!old.live.load(Ordering::SeqCst));
        old.stops.lock().unwrap().try_recv().unwrap();
        assert!(matches!(
            old.answers.lock().unwrap().try_recv().unwrap(),
            Output::TargetFailed { .. }
        ));
        runtime.remove(&old);
        let newer = runtime.reserve("v", proof("v", 6, &NONCE)).unwrap();
        runtime.route(vec![Output::TargetFailed {
            volume: "v".into(),
            generation: old.generation,
        }]);
        assert_eq!(newer.entry.data.lock().unwrap().state.name(), "starting");
        assert!(newer.entry.stops.lock().unwrap().try_recv().is_err());
        assert!(newer.entry.answers.lock().unwrap().try_recv().is_err());
    }

    #[test]
    fn terminal_store_failure_cancels_prepared_and_unpublished_targets() {
        use flaminio_node::engine::{Io, IoError};
        for marked in [false, true] {
            let mut f = Fixture::new();
            f.metadata.lock().unwrap().id = "w".into();
            f.engine.handle(Input::Attach {
                kind: flaminio_node::engine::Kind::Client,
                volume: "w".into(),
                generation: 2,
                proof: proof("w", 5, &NONCE),
            });
            while let Ok(input) = f.rx.try_recv() {
                f.engine.handle(input);
            }
            assert!(f.engine.take_output().iter().any(|o| matches!(
                o,
                Output::MarkEpoch { volume, generation: 2, .. } if volume == "w"
            )));
            // Queue actual local work, then fail its device. Marking W starts its Hello by
            // settling that work; the fault must cancel W before that Hello can succeed.
            f.engine.device().fail_after(Some(0));
            f.engine.handle(Input::Io {
                volume: "v".into(),
                generation: 1,
                op: 200_003,
                io: Io::Write {
                    offset: 4096,
                    data: vec![0x44; 4096].into(),
                },
            });
            if marked {
                f.engine.handle(Input::Marked {
                    volume: "w".into(),
                    generation: 2,
                });
            }
            let mut out = f.drain();
            assert!(f.engine.service().store().is_poisoned());
            assert_eq!(f.engine.service().volume_fence("w"), 0);
            assert!(
                f.engine
                    .service()
                    .store()
                    .chunks()
                    .iter()
                    .all(|c| { c.key.volume != flaminio_node::volume_uuid("w") })
            );
            assert_eq!(f.engine.attachment_generation("v"), None);
            assert_eq!(f.engine.attachment_generation("w"), None);
            assert!(out.iter().any(|o| matches!(
                o,
                Output::AttachFailed { volume, generation: 2, .. }
                    | Output::TargetFailed { volume, generation: 2 } if volume == "w"
            )));
            let calls = f.meta_calls.lock().unwrap().len();
            f.engine.handle(Input::Marked {
                volume: "w".into(),
                generation: 2,
            });
            f.engine.handle(Input::Attach {
                kind: flaminio_node::engine::Kind::Client,
                volume: "w".into(),
                generation: 3,
                proof: proof("w", 6, &NONCE),
            });
            out.extend(f.drain());
            assert_eq!(f.meta_calls.lock().unwrap().len(), calls);
            assert!(out.iter().any(|o| matches!(
                o,
                Output::AttachFailed { volume, generation: 3, .. } if volume == "w"
            )));
            assert_eq!(
                out.iter()
                    .filter(|o| matches!(
                        o,
                        Output::Done {
                            op: 200_003,
                            result: Err(IoError::StoreFailed),
                            permit: None,
                            ..
                        }
                    ))
                    .count(),
                1
            );
            assert!(!out.iter().any(|o| matches!(
                o,
                Output::Attached { .. }
                    | Output::MarkEpoch { .. }
                    | Output::Done { result: Ok(_), .. }
            )));
        }
    }

    #[test]
    fn an_ordinary_disconnected_last_isr_keeps_its_write_waiting() {
        use flaminio_metaclient::pb;
        use flaminio_node::{engine::Io, net::NetEvent};
        let mut f = Fixture::unattached(Some(pb::Volume {
            use_profile: pb::UseProfile::Unknown as i32,
            initialization: Some(pb::InitializationState {
                state: pb::InitializationPhase::SealedRaw as i32,
                effective_profile: pb::UseProfile::Raw as i32,
                first_epoch: 1,
                ..Default::default()
            }),
            id: "v".into(),
            size_bytes: 1 << 20,
            chunk_bytes: 1 << 20,
            replicas: 1,
            min_isr: 1,
            epoch: 5,
            target: "fl-a".into(),
            chunks: vec![pb::ChunkMeta {
                replicas: vec!["fl-b".into()],
                isr: vec!["fl-b".into()],
                ..Default::default()
            }],
            ..Default::default()
        }));
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "v".into(),
            generation: 1,
            proof: f.proof.clone(),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { .. }))
        );
        f.engine.handle(Input::Net(NetEvent::Lost {
            key: 1,
            why: "ordinary disconnected peer".into(),
        }));
        f.engine.handle(Input::Io {
            volume: "v".into(),
            generation: 1,
            op: 400_001,
            io: Io::Write {
                offset: 0,
                data: vec![0x55; 4096].into(),
            },
        });
        for seconds in 0..=4 {
            f.clock.ns.store(seconds * 1_000_000_000, Ordering::SeqCst);
            let out = f.drain();
            assert!(
                !out.iter()
                    .any(|o| matches!(o, Output::Done { op: 400_001, .. })),
                "an ordinary last-ISR outage must keep waiting, not fail/ack: {out:?}"
            );
            assert_eq!(f.engine.attachment_generation("v"), Some(1));
            assert!(f.engine.clock_domain().status().is_healthy());
            f.engine.service().store().fsck(false).unwrap();
        }
    }

    #[test]
    fn deletion_turns_preserve_two_targets_io_heartbeats_and_renewed_leases() {
        use flaminio_metaclient::Call;
        use flaminio_net::{session::AcceptedIdentity, token::IdentityClaims};
        use flaminio_node::{engine::Io, net::NetEvent};
        use flaminio_repl::types::Profile;
        const CHUNKS: usize = 1025;
        // Five actual bounded deletion turns, on a sparse memory store with enough slots.
        // Logical elapsed time exceeds the original lease. No physical timing is claimed.
        let mut f = Fixture::configured(None, 64 << 30, Some(Duration::from_nanos(1)));
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "v".into(),
            generation: 1,
            proof: f.proof.clone(),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { volume, .. } if volume == "v"))
        );
        f.metadata.lock().unwrap().id = "w".into();
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof("w", 5, &NONCE),
        });
        assert!(
            f.drain()
                .iter()
                .any(|o| matches!(o, Output::Attached { volume, .. } if volume == "w"))
        );
        let (replies, peer) = smol::channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 500,
            replies,
            accepted: Box::new(AcceptedIdentity {
                peer_node: "fl-b".into(),
                req: 1,
                epoch: 5,
                session: 1,
                first_epoch: 1,
                profile: Profile::Ordinary,
                mode: 0,
                claims: IdentityClaims {
                    volume: "x".into(),
                    epoch: 5,
                    node: "fl-b".into(),
                    issued_at: 0,
                    first_epoch: 1,
                    legacy_incarnation: [0; 16],
                    version: 2,
                },
                size: (CHUNKS as u64) << 20,
                chunk_size: 1 << 20,
                chunks: (0..CHUNKS as u32).collect(),
                receiver_node: "fl-a".into(),
                store: f.engine.service().store_id(),
                store_generation: 1,
                volume: "x".into(),
                token: Vec::new(),
            }),
        }));
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            while let Ok(i) = f.rx.try_recv() {
                f.engine.handle(i);
            }
            let held = f
                .engine
                .service()
                .store()
                .chunks()
                .iter()
                .filter(|c| c.key.volume == flaminio_node::volume_uuid("x"))
                .count();
            if held == CHUNKS {
                break;
            }
            assert!(
                Instant::now() < deadline,
                "identity Hello did not materialize volume x"
            );
            f.engine.turn();
        }
        let _ = peer.try_recv();
        let (reply, answer) = mpsc::channel();
        f.engine.handle(Input::DeleteReplicas {
            volume: "x".into(),
            reply: reply.into(),
        });
        assert_eq!(f.engine.service().volume_fence("x"), u64::MAX);
        f.meta_calls.lock().unwrap().clear();
        let mut remaining = CHUNKS;
        for step in 0..5 {
            let before = f.engine.device().flushes();
            let heartbeat_before = f
                .meta_calls
                .lock()
                .unwrap()
                .iter()
                .filter(|c| matches!(c, Call::NodeHeartbeat(_)))
                .count();
            f.clock
                .ns
                .store((step + 1) * 2_000_000_000, Ordering::SeqCst);
            for (volume, generation, op, byte) in [
                ("v", 1, 300_000 + step * 2, 0x11),
                ("w", 2, 300_001 + step * 2, 0x22),
            ] {
                // W stays idle past its original lease, so its successful fast reads
                // require peer heartbeats rather than leases refreshed by write replies.
                if volume == "w" && step < 3 {
                    continue;
                }
                f.engine.handle(Input::Io {
                    volume: volume.into(),
                    generation,
                    op,
                    io: Io::Write {
                        offset: step * 4096,
                        data: vec![byte; 4096].into(),
                    },
                });
            }
            // Exactly one turn: calling Fixture::drain would accidentally finish all five.
            f.engine.turn();
            while let Ok(input) = f.rx.try_recv() {
                f.engine.handle(input);
            }
            f.engine.flush();
            let out = f.engine.take_output();
            for op in [300_000 + step * 2, 300_001 + step * 2] {
                if op % 2 == 1 && step < 3 {
                    continue;
                }
                assert!(out.iter().any(|o| matches!(o, Output::Done { op: done, result: Ok(None), permit: Some(_), .. } if *done == op)), "step {step}: {out:?}");
            }
            assert_eq!(
                f.engine.device().flushes() - before,
                2,
                "one shared I/O commit and one delete commit per turn"
            );
            remaining = remaining.saturating_sub(256);
            let disk_remaining = f
                .engine
                .service()
                .store()
                .chunks()
                .iter()
                .filter(|c| c.key.volume == flaminio_node::volume_uuid("x"))
                .count();
            assert_eq!(disk_remaining, remaining);
            let heartbeat_after = f
                .meta_calls
                .lock()
                .unwrap()
                .iter()
                .filter(|c| matches!(c, Call::NodeHeartbeat(_)))
                .count();
            assert!(
                heartbeat_after > heartbeat_before,
                "node heartbeat stalled in delete step {step}"
            );
            for (volume, generation, expected) in
                [("v", 1, 0x11), ("w", 2, if step < 3 { 0 } else { 0x22 })]
            {
                let fast = f
                    .engine
                    .try_fast_read(volume, generation, step * 4096, 4096)
                    .expect("target lease was not renewed between deletion turns");
                let mut bytes = vec![0; 4096];
                let plan = f.engine.plan_fast_read(&fast, 0, &mut bytes).unwrap();
                for read in plan.reads() {
                    f.engine
                        .device()
                        .read_at(
                            read.device_offset,
                            &mut bytes[read.buf_offset..read.buf_offset + read.len],
                        )
                        .unwrap();
                }
                plan.verify(&bytes).unwrap();
                assert_eq!(bytes, vec![expected; 4096]);
                f.engine.finish_plan(plan);
                f.engine
                    .finish_fast_read(volume, generation, fast, true)
                    .unwrap()
                    .consume();
            }
            assert!(f.engine.clock_domain().status().is_healthy());
            if remaining > 0 {
                assert!(answer.try_recv().is_err());
            }
        }
        assert_eq!(answer.try_recv().unwrap().unwrap(), CHUNKS);
        assert_eq!(f.engine.attachment_generation("v"), Some(1));
        assert_eq!(f.engine.attachment_generation("w"), Some(2));
    }

    /// A volume of first epoch 0 is named by its incarnation: the commands without one refuse.
    #[test]
    fn first_epoch_zero_needs_the_versioned_commands() {
        const OP: &str = "00112233-4455-4677-8899-aabbccddeeff";
        const BOOT: &str = "01234567-89ab-cdef-0123-456789abcdef";
        const LID: &str = "01010101-0101-0101-0101-010101010101";
        let runtime = runtime();
        let authority = AttachmentAuthority::Operation(OP.into());
        let proof = proof_fe0("v", 5, [1; 16], &NONCE);
        let mut r = runtime.reserve_authorized("v", proof, authority).unwrap();
        r.begun = true;
        let v1 = |v2: &str| format!("error: v: FirstEpoch 0 requires {v2}");
        let status = |op| runtime.operation_status("v", op, Purpose::Normal);
        assert_eq!(status(OP), v1("attachment-status-v2"));
        assert_eq!(runtime.device_info("v"), v1("device-info-v2"));
        assert_eq!(
            runtime.device_info_v2("v"),
            format!("ok v starting {BOOT} 7 1 0 {LID}")
        );
        assert_eq!(
            runtime.operation_status_v2("v", OP),
            format!("ok starting {OP} 5")
        );
        {
            let mut data = r.entry.data.lock().unwrap();
            data.state = State::Running;
            data.id = Some(83);
            data.held = Some(held(83));
        }
        let fields = format!("v running {BOOT} 7 1 0 {LID} /dev/ublkb83 259:83 12");
        assert_eq!(runtime.device_info_v2("v"), format!("ok {fields}"));
        assert_eq!(
            runtime.operation_status_v2("v", OP),
            format!("ok bound {OP} 5 {fields}")
        );
        assert_eq!(
            runtime.operation_status_v2("v", "ff112233-4455-4677-8899-aabbccddeeff"),
            "error: v: stale attachment operation or purpose"
        );
        let positive = Identity::parse(&[BOOT, "7", "1", "1", "259:83", "12"]).unwrap();
        assert_eq!(runtime.detach("v", Some(&positive)), v1("detach-device-v2"));
        let detach = |words: [&str; 7]| {
            let identity = flaminio_io::text::IdentityV2::parse(&words).unwrap();
            runtime.detach_v2("v", &identity)
        };
        let exact = [BOOT, "7", "1", "0", LID, "259:83", "12"];
        let other_lid = LID.replacen("01", "02", 1);
        for (field, value) in [
            (0, "11234567-89ab-cdef-0123-456789abcdef"),
            (1, "8"),
            (2, "2"),
            (4, other_lid.as_str()),
            (5, "259:84"),
            (6, "13"),
        ] {
            let mut stale = exact;
            stale[field] = value;
            assert_eq!(detach(stale), "error: v: identity: stale attachment");
        }
        let mut positive = exact;
        (positive[3], positive[4]) = ("1", "-");
        assert!(detach(positive).starts_with("error: v: "));
        r.entry.data.lock().unwrap().stopped = true;
        assert_eq!(detach(exact), "ok detached");
    }

    /// The CSI driver's side of this exchange is TestFirstEpochZeroExchange, over the same file.
    #[test]
    fn first_epoch_zero_exchange_matches_the_csi_driver() {
        let x: serde_json::Value = serde_json::from_str(include_str!(
            "../../../../control/csi/testdata/first-epoch-zero-control.json"
        ))
        .unwrap();
        let runtime = runtime();
        let (ctl, _requests) = mpsc::channel();
        let clock = crate::control::ClockControl {
            domain: runtime.clock.clone(),
            nonce: NONCE,
            key: crate::test_support::token_key(),
        };
        let check = |step: &str| {
            use std::io::{BufRead, BufReader, Write};
            let (mut client, server) = std::os::unix::net::UnixStream::pair().unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            writeln!(client, "{}", x[step]["command"].as_str().unwrap()).unwrap();
            crate::control::serve(server, &ctl, &runtime, &clock);
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            assert_eq!(
                answer.trim_end_matches('\n'),
                x[step]["answer"].as_str().unwrap(),
                "{step}"
            );
        };
        let operation = x["operation"].as_str().unwrap();
        let authority = AttachmentAuthority::Operation(operation.into());
        let proof = proof_fe0("v", x["epoch"].as_u64().unwrap(), [1; 16], &NONCE);
        let mut r = runtime.reserve_authorized("v", proof, authority).unwrap();
        r.begun = true;
        for step in ["device_info", "status_v1", "status_starting"] {
            check(step);
        }
        {
            let mut data = r.entry.data.lock().unwrap();
            data.state = State::Running;
            data.id = Some(83);
            data.held = Some(held(83));
        }
        for step in ["device_info", "status_v1", "status_bound", "detach_stale"] {
            check(step);
        }
        assert!(!r.entry.data.lock().unwrap().detach);
        r.entry.data.lock().unwrap().stopped = true;
        check("detach");
    }

    #[test]
    fn delayed_old_lid_detach_does_not_stop_the_replacement() {
        let runtime = runtime();
        let old = proof_fe0("v", 5, [1; 16], &NONCE);
        let mut reservation = runtime.reserve("v", old).unwrap();
        reservation.begun = true;
        let entry = reservation.entry.clone();
        {
            let mut data = entry.data.lock().unwrap();
            data.id = Some(83);
            data.state = State::Running;
            data.held = Some(HeldDevice {
                _file: std::fs::File::open("/dev/null").unwrap(),
                rdev: Rdev {
                    major: 259,
                    minor: 83,
                },
                diskseq: 12,
            });
        }
        drop(reservation);
        {
            let mut registry = runtime.registry.lock().unwrap();
            registry.entries.remove("v");
        }
        let new = proof_fe0("v", 6, [2; 16], &NONCE);
        let mut replacement = runtime.reserve("v", new).unwrap();
        replacement.begun = true;
        {
            let mut data = replacement.entry.data.lock().unwrap();
            data.id = Some(84);
            data.state = State::Running;
            data.held = Some(HeldDevice {
                _file: std::fs::File::open("/dev/null").unwrap(),
                rdev: Rdev {
                    major: 259,
                    minor: 84,
                },
                diskseq: 13,
            });
        }
        let stale = flaminio_io::text::IdentityV2 {
            boot: runtime.boot.clone(),
            instance: runtime.instance,
            generation: entry.generation,
            first_epoch: 0,
            lid: Some([1; 16]),
            rdev: Rdev {
                major: 259,
                minor: 83,
            },
            diskseq: 12,
        };
        assert_eq!(
            runtime.detach_v2("v", &stale),
            "error: v: identity: stale attachment"
        );
        assert!(!replacement.entry.data.lock().unwrap().detach);
        let current = flaminio_io::text::IdentityV2 {
            boot: runtime.boot.clone(),
            instance: runtime.instance,
            generation: replacement.entry.generation,
            first_epoch: 0,
            lid: Some([2; 16]),
            rdev: Rdev {
                major: 259,
                minor: 84,
            },
            diskseq: 13,
        };
        {
            let mut data = replacement.entry.data.lock().unwrap();
            data.state = State::Stopping;
            data.stopped = true;
        }
        assert_eq!(runtime.detach_v2("v", &current), "ok detached");
    }
}
