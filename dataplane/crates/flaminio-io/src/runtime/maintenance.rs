//! Maintenance targets on the node (docs/issues/17, design, "The maintenance node"): the
//! registry's entries, and the lifecycle that the main thread, the router, root and a client
//! attach drive. Every change of an entry's phase is made under the registry's lock. The engine's
//! `Detached` is the last word on a generation: only the router, on that, removes the entry.
use super::*;
use crate::epochs::{MarkFs, RunMarks};
use crate::ublk::{Control, METADATA_LIMIT};
use flaminio_net::token::TokenKey;
use flaminio_node::engine::Kind;
use std::sync::MutexGuard;

/// How long root's end and a client attach wait for a maintenance target to end (S12).
const END_LIMIT: Duration = Duration::from_secs(30);
/// Bounds a wake-up that never comes.
const SLICE: Duration = Duration::from_millis(100);

/// A start that the engine asks for. It holds the volume's token: not `Debug`, never logged.
pub(crate) struct Start {
    pub volume: String,
    pub epoch: u64,
    pub token: Vec<u8>,
    pub handoff: Vec<u8>,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Phase {
    Starting,
    Running,
    Ending,
}
impl Phase {
    fn name(self) -> &'static str {
        match self {
            Self::Starting => "starting",
            Self::Running => "running",
            Self::Ending => "ending",
        }
    }
}

struct Maintained {
    generation: u64,
    epoch: u64,
    phase: Phase,
    /// To the main thread, while it starts the target.
    lifecycle: mpsc::Sender<Output>,
}

/// The registry's maintenance entries. Only [`Runtime::reserve_maintenance`] inserts one.
#[derive(Default)]
pub(crate) struct Entries {
    by_volume: BTreeMap<String, Maintained>,
    limit: usize,
    /// To the main thread; None: this node starts no maintenance target.
    starts: Option<mpsc::Sender<Control>>,
}
impl Entries {
    pub(super) fn holds(&self, volume: &str) -> bool {
        self.by_volume.contains_key(volume)
    }
    fn generation(&mut self, volume: &str, generation: u64) -> Option<&mut Maintained> {
        self.by_volume
            .get_mut(volume)
            .filter(|e| e.generation == generation)
    }
}

/// What the waits for a maintenance target read; the tests replace it.
pub(crate) trait Clock: Send + Sync {
    fn now(&self) -> Instant;
}
struct SystemClock;
impl Clock for SystemClock {
    fn now(&self) -> Instant {
        Instant::now()
    }
}

pub(super) struct Waits {
    /// With the registry's mutex: an entry was removed.
    gone: Arc<Condvar>,
    clock: Arc<dyn Clock>,
    /// How long the main thread waits for the engine to ask for a start's run mark.
    start_limit: Duration,
    #[cfg(test)]
    waiting: std::sync::atomic::AtomicUsize,
}
impl Default for Waits {
    fn default() -> Self {
        Self {
            gone: Arc::new(Condvar::new()),
            clock: Arc::new(SystemClock),
            start_limit: METADATA_LIMIT,
            #[cfg(test)]
            waiting: Default::default(),
        }
    }
}

impl Runtime {
    /// Lets this node start up to `limit` maintenance targets, on the thread that serves `starts`.
    pub(crate) fn serve_maintenance(&self, limit: usize, starts: mpsc::Sender<Control>) {
        let mut registry = self.registry.lock().expect("registry");
        registry.maintenance.limit = limit;
        registry.maintenance.starts = Some(starts);
    }

    /// Hands a start to the main thread, which takes it in turn with the socket's attaches.
    pub(super) fn maintain(&self, start: Start) {
        let starts = {
            let registry = self.registry.lock().expect("registry");
            registry.maintenance.starts.clone()
        };
        let (volume, epoch) = (start.volume.clone(), start.epoch);
        if starts.is_none_or(|starts| starts.send(Control::Maintain(start)).is_err()) {
            self.refuse_maintenance(volume, epoch, "this node starts none");
        }
    }

    /// The one answer to a start that got no entry.
    fn refuse_maintenance(&self, volume: String, epoch: u64, why: &str) {
        eprintln!("flaminio-io: {volume}: maintenance start refused at epoch {epoch}: {why}");
        self.send(Input::MaintainFailed { volume, epoch });
    }

    /// The main thread's part of a start: the checks of a normal attach, the entry, and the run
    /// mark. It ends with `Input::Marked`; the router takes the entry from there.
    pub(crate) fn start_maintenance<F: MarkFs>(
        &self,
        start: Start,
        key: &TokenKey,
        nonce: &[u8; 32],
        marks: &mut RunMarks<F>,
    ) {
        let Start {
            volume,
            epoch,
            token,
            handoff,
        } = start;
        let reserved = key
            .verify_handoff(&token, &handoff, nonce, Purpose::Normal)
            .map_err(|_| "invalid current-process target handoff".to_string())
            .and_then(|proof| self.reserve_maintenance(&volume, epoch, proof));
        let (generation, answers) = match reserved {
            Ok(reserved) => reserved,
            Err(why) => return self.refuse_maintenance(volume, epoch, &why),
        };
        let deadline = Instant::now() + self.waits.start_limit;
        let (why, detail) = loop {
            match answers.recv_timeout(deadline.saturating_duration_since(Instant::now())) {
                Ok(Output::MarkEpoch { .. }) => {
                    let starting = {
                        let mut registry = self.registry.lock().expect("registry");
                        let entry = registry.maintenance.generation(&volume, generation);
                        entry.is_some_and(|e| e.phase == Phase::Starting)
                    };
                    if !starting {
                        return;
                    }
                    // No registry/engine lock is held during the durability boundary.
                    if let Err(e) = marks.persist(&volume, epoch) {
                        break ("its run mark failed", e);
                    }
                    self.registry
                        .lock()
                        .expect("registry")
                        .marks
                        .insert(volume.clone(), epoch);
                    return self.send(Input::Marked { volume, generation });
                }
                Ok(Output::Detached { .. }) => return,
                Ok(_) => {}
                Err(_) => {
                    let detail = "no answer from the metadata service before the start's deadline";
                    break ("its start timed out", detail.into());
                }
            }
        };
        let mut registry = self.registry.lock().expect("registry");
        if self.end_maintenance(&mut registry, &volume, generation, why) {
            eprintln!("flaminio-io: {volume}: maintenance start at epoch {epoch}: {detail}");
        }
    }

    /// The only way a maintenance entry is made. Its attach is queued in the same hold of the
    /// lock, so whoever sees the entry can only queue its end behind it.
    fn reserve_maintenance(
        &self,
        volume: &str,
        epoch: u64,
        proof: VerifiedHandoff,
    ) -> Result<(u64, mpsc::Receiver<Output>), String> {
        let claims = proof.claims();
        if !crate::epochs::valid_volume(volume)
            || !proof.matches_target(volume, &self.node_name, epoch)
            || (claims.first_epoch == 0) == (claims.legacy_incarnation == [0; 16])
        {
            return Err("handoff volume, node, epoch or FirstEpoch mismatch".into());
        }
        let mut registry = self.registry.lock().expect("registry");
        registry
            .deletes
            .retain(|_, done| !done.load(Ordering::Acquire));
        if registry.deletes.contains_key(volume) {
            return Err("volume is pending deletion".into());
        }
        if registry.entries.contains_key(volume) || registry.maintenance.holds(volume) {
            return Err("the volume has a target here".into());
        }
        if registry.maintenance.by_volume.len() >= registry.maintenance.limit {
            let limit = registry.maintenance.limit;
            return Err(format!("limit: {limit} maintenance targets"));
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            epoch,
            registry.marks.get(volume).copied().unwrap_or(0),
            0,
        ) {
            return Err("epoch: at or below the volume's durable run mark".into());
        }
        let generation = registry.next_generation;
        registry.next_generation = generation
            .checked_add(1)
            .ok_or("limit: attachment generations exhausted; restart the node")?;
        self.sender
            .send(Input::Attach {
                volume: volume.into(),
                proof,
                generation,
                kind: Kind::Maintenance,
            })
            .map_err(|_| "the node is shutting down")?;
        let (lifecycle, answers) = mpsc::channel();
        registry.maintenance.by_volume.insert(
            volume.into(),
            Maintained {
                generation,
                epoch,
                phase: Phase::Starting,
                lifecycle,
            },
        );
        drop(registry);
        (self.wake)();
        Ok((generation, answers))
    }

    /// Asks the engine to end this generation, once: false if that was asked, or it is gone.
    fn end_maintenance(
        &self,
        registry: &mut Registry,
        volume: &str,
        generation: u64,
        why: &'static str,
    ) -> bool {
        let entry = registry.maintenance.generation(volume, generation);
        let Some(entry) = entry.filter(|e| e.phase != Phase::Ending) else {
            return false;
        };
        entry.phase = Phase::Ending;
        self.send(Input::DetachMaintenance {
            volume: volume.into(),
            generation,
            why,
        });
        true
    }

    /// The router's step for an output of a maintenance generation; any other is given back.
    pub(super) fn route_maintenance(&self, output: Output) -> Option<Output> {
        let (Output::Attached {
            volume, generation, ..
        }
        | Output::MarkEpoch {
            volume, generation, ..
        }
        | Output::Detached { volume, generation }) = &output
        else {
            return Some(output);
        };
        let mut registry = self.registry.lock().expect("registry");
        let Some(entry) = registry.maintenance.generation(volume, *generation) else {
            return Some(output);
        };
        let lifecycle = entry.lifecycle.clone();
        match &output {
            Output::Attached { epoch, .. } if entry.phase == Phase::Starting => {
                entry.phase = Phase::Running;
                eprintln!("flaminio-io: maintenance target of {volume} at epoch {epoch}");
            }
            Output::Detached { .. } => {
                registry.maintenance.by_volume.remove(volume);
                self.waits.gone.notify_all();
            }
            _ => {}
        }
        let _ = lifecycle.send(output);
        None
    }

    /// Waits until the generation's entry is removed, at most until `by` on the waits' clock. The
    /// entry is read before the clock: gone wins.
    fn wait_gone<'a>(
        &self,
        mut registry: MutexGuard<'a, Registry>,
        volume: &str,
        generation: u64,
        by: Instant,
    ) -> (MutexGuard<'a, Registry>, bool) {
        #[cfg(test)]
        self.waits.waiting.fetch_add(1, Ordering::SeqCst);
        let gone = loop {
            if registry
                .maintenance
                .generation(volume, generation)
                .is_none()
            {
                break true;
            }
            let left = by.saturating_duration_since(self.waits.clock.now());
            if left.is_zero() {
                break false;
            }
            registry = self
                .waits
                .gone
                .wait_timeout(registry, left.min(SLICE))
                .expect("registry")
                .0;
        };
        #[cfg(test)]
        self.waits.waiting.fetch_sub(1, Ordering::SeqCst);
        (registry, gone)
    }

    /// S12: a client attach at `epoch` ends the volume's maintenance target and waits for it, at
    /// most 30 s, or `within` if that is less. The caller reserves in the hold this gives back.
    pub(super) fn end_for_client<'a>(
        &self,
        mut registry: MutexGuard<'a, Registry>,
        volume: &str,
        epoch: u64,
        within: Duration,
    ) -> Result<MutexGuard<'a, Registry>, String> {
        let by = self.waits.clock.now() + within.min(END_LIMIT);
        while let Some(entry) = registry.maintenance.by_volume.get(volume) {
            if epoch <= entry.epoch {
                return Err(format!(
                    "{volume}: epoch: at or below the maintenance target's"
                ));
            }
            let generation = entry.generation;
            self.end_maintenance(&mut registry, volume, generation, "a client attach");
            let gone;
            (registry, gone) = self.wait_gone(registry, volume, generation, by);
            if !gone && within < END_LIMIT {
                return Err(format!(
                    "{volume}: the attach's time ran out waiting for the maintenance target to end"
                ));
            }
            if !gone {
                return Err(not_ended(volume));
            }
        }
        Ok(registry)
    }

    /// `maintenance`
    pub(crate) fn maintenance_status(&self) -> String {
        let registry = self.registry.lock().expect("registry");
        let mut s = format!("ok limit {}", registry.maintenance.limit);
        for (volume, entry) in &registry.maintenance.by_volume {
            s.push_str(&format!(" {volume} {} {}", entry.phase.name(), entry.epoch));
        }
        s
    }

    /// `maintenance end VOLUME`
    pub(crate) fn maintenance_end(&self, volume: &str) -> String {
        let mut registry = self.registry.lock().expect("registry");
        let Some(entry) = registry.maintenance.by_volume.get(volume) else {
            return format!("error: {volume}: no maintenance target here");
        };
        let generation = entry.generation;
        self.end_maintenance(&mut registry, volume, generation, "ended by root");
        let by = self.waits.clock.now() + END_LIMIT;
        if self.wait_gone(registry, volume, generation, by).1 {
            "ok".into()
        } else {
            format!("error: {}", not_ended(volume))
        }
    }
}

fn not_ended(volume: &str) -> String {
    format!("{volume}: the maintenance target did not end within 30 s")
}

#[cfg(test)]
mod tests;
