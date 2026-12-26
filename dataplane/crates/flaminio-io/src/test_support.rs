//! Test-only memory engine with real verified credentials and independently controlled clocks.
use flaminio_format::{Uuid, layout::LayoutParams, mkfs::FormatOptions};
use flaminio_metaclient::{Answer, Call, pb};
use flaminio_net::handoff::{Purpose, VerifiedHandoff};
use flaminio_net::token::TokenKey;
use flaminio_node::clock::{
    ClockDomain, ClockFault, ClockQualification, ClockReading, ElapsedClock,
};
use flaminio_node::engine::{Engine, EngineConfig, Input, Io, MetaPort, Output};
use flaminio_node::replica::ReplicaService;
use flaminio_repl::types::Timing;
use flaminio_store::{MemDevice, Store, StoreConfig};
use ring::signature::{Ed25519KeyPair, KeyPair};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, mpsc};
pub const NONCE: [u8; 32] = [83; 32];
pub const OP: &str = "00112233-4455-4677-8899-aabbccddeeff";
pub const OTHER_OP: &str = "10112233-4455-4677-8899-aabbccddeeff";

pub fn rawurl(bytes: &[u8]) -> String {
    b64(bytes)
        .trim_end_matches('=')
        .replace('+', "-")
        .replace('/', "_")
}

/// Independent signed fixture construction; only the production verifiers create proofs.
pub fn initialization_credentials(
    volume: &str,
    node: &str,
    epoch: u64,
    first: u64,
    operation: &str,
    nonce: &[u8; 32],
) -> (Vec<u8>, Vec<u8>, Vec<u8>) {
    let key = signer();
    let (token, _) = credentials(volume, node, epoch, first, nonce);
    let mut ticket = b"FLCI\x01".to_vec();
    ticket.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    ticket.extend_from_slice(volume.as_bytes());
    ticket.extend_from_slice(&first.to_be_bytes());
    ticket.extend_from_slice(&epoch.to_be_bytes());
    ticket.extend_from_slice(&(node.len() as u16).to_be_bytes());
    ticket.extend_from_slice(node.as_bytes());
    let hex = operation.replace('-', "");
    for pair in hex.as_bytes().chunks_exact(2) {
        ticket.push(u8::from_str_radix(std::str::from_utf8(pair).unwrap(), 16).unwrap());
    }
    ticket.push(2);
    ticket.extend_from_slice(key.sign(&ticket).as_ref());
    let mut handoff = b"FLCH\x01\x02".to_vec();
    handoff.extend_from_slice(nonce);
    handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
    handoff.extend_from_slice(key.sign(&handoff).as_ref());
    (ticket, token, handoff)
}
#[derive(Default)]
pub struct Clock {
    pub ns: AtomicU64,
    pub failed: AtomicBool,
    pub reads: std::sync::atomic::AtomicUsize,
    pub fail_on_read: std::sync::atomic::AtomicUsize,
}
impl ElapsedClock for Clock {
    fn read(&self) -> Result<ClockReading, ClockFault> {
        let read = self.reads.fetch_add(1, Ordering::SeqCst) + 1;
        if self.failed.load(Ordering::SeqCst) || self.fail_on_read.load(Ordering::SeqCst) == read {
            return Err(ClockFault::SampleFailed);
        }
        let n = self.ns.load(Ordering::SeqCst) as u128;
        Ok(ClockReading {
            monotonic_before_ns: n,
            boottime_ns: n,
            monotonic_after_ns: n,
        })
    }
}
pub fn b64(bytes: &[u8]) -> String {
    const ALPHABET: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::new();
    for b in bytes.chunks(3) {
        let n = (b[0] as u32) << 16
            | (b.get(1).copied().unwrap_or(0) as u32) << 8
            | b.get(2).copied().unwrap_or(0) as u32;
        out.push(ALPHABET[(n >> 18) as usize] as char);
        out.push(ALPHABET[((n >> 12) & 63) as usize] as char);
        out.push(if b.len() > 1 {
            ALPHABET[((n >> 6) & 63) as usize] as char
        } else {
            '='
        });
        out.push(if b.len() > 2 {
            ALPHABET[(n & 63) as usize] as char
        } else {
            '='
        });
    }
    out
}

pub fn signer() -> Ed25519KeyPair {
    Ed25519KeyPair::from_seed_unchecked(&[83; 32]).unwrap()
}
pub fn credentials(
    volume: &str,
    node: &str,
    epoch: u64,
    first: u64,
    nonce: &[u8; 32],
) -> (Vec<u8>, Vec<u8>) {
    let key = signer();
    let mut token = b"FLCT\x02".to_vec();
    token.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    token.extend_from_slice(volume.as_bytes());
    token.extend_from_slice(&epoch.to_be_bytes());
    token.extend_from_slice(&(node.len() as u16).to_be_bytes());
    token.extend_from_slice(node.as_bytes());
    token.extend_from_slice(&0i64.to_be_bytes());
    token.extend_from_slice(&first.to_be_bytes());
    token.extend_from_slice(key.sign(&token).as_ref());
    let mut handoff = b"FLCH\x01\x01".to_vec();
    handoff.extend_from_slice(nonce);
    handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
    handoff.extend_from_slice(key.sign(&handoff).as_ref());
    (token, handoff)
}
pub fn proof(volume: &str, epoch: u64, nonce: &[u8; 32]) -> VerifiedHandoff {
    let (token, handoff) = credentials(volume, "fl-a", epoch, 1, nonce);
    token_key()
        .verify_handoff(&token, &handoff, nonce, Purpose::Normal)
        .unwrap()
}
pub fn proof_fe0(volume: &str, epoch: u64, lid: [u8; 16], nonce: &[u8; 32]) -> VerifiedHandoff {
    let key = signer();
    let mut token = b"FLCT\x03".to_vec();
    token.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    token.extend_from_slice(volume.as_bytes());
    token.extend_from_slice(&epoch.to_be_bytes());
    token.extend_from_slice(&("fl-a".len() as u16).to_be_bytes());
    token.extend_from_slice(b"fl-a");
    token.extend_from_slice(&0i64.to_be_bytes());
    token.extend_from_slice(&0u64.to_be_bytes());
    token.extend_from_slice(&lid);
    token.extend_from_slice(key.sign(&token).as_ref());
    let mut handoff = b"FLCH\x01\x01".to_vec();
    handoff.extend_from_slice(nonce);
    handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
    handoff.extend_from_slice(key.sign(&handoff).as_ref());
    token_key()
        .verify_handoff(&token, &handoff, nonce, Purpose::Normal)
        .unwrap()
}
pub fn token_key() -> TokenKey {
    TokenKey::from_raw(signer().public_key().as_ref()).unwrap()
}
struct Meta {
    volume: Arc<Mutex<pb::Volume>>,
    sender: mpsc::Sender<Input>,
    calls: Arc<Mutex<Vec<Call>>>,
    history: Mutex<std::collections::BTreeMap<String, pb::Volume>>,
    grants: Mutex<std::collections::BTreeMap<Vec<u8>, pb::OpenReplicaGrantRequest>>,
    earned: Mutex<std::collections::BTreeSet<(String, String, u64, u32)>>,
    next_grant: Mutex<u64>,
}
impl MetaPort for Meta {
    fn call(&self, id: u64, call: Call) {
        self.calls.lock().unwrap().push(call.clone());
        let answer = match call {
            Call::GetVolume(request) => {
                let volume = self.volume.lock().unwrap().clone();
                let mut history = self.history.lock().unwrap();
                history.insert(volume.id.clone(), volume);
                Answer::GetVolume(pb::GetVolumeResponse {
                    volume: history.get(&request.id).cloned(),
                })
            }
            Call::ListNodes(_) => Answer::ListNodes(pb::ListNodesResponse {
                nodes: ["fl-a", "fl-b"]
                    .into_iter()
                    .map(|id| pb::Node {
                        id: id.into(),
                        address: "127.0.0.1:1".into(),
                        store_uuid: Uuid([83; 16]).to_string(),
                        store_generation: 1,
                        ..Default::default()
                    })
                    .collect(),
            }),
            Call::RegisterNode(_) => Answer::RegisterNode(pb::RegisterNodeResponse {}),
            Call::NodeHeartbeat(_) => {
                Answer::NodeHeartbeat(pb::NodeHeartbeatResponse { ttl_seconds: 10 })
            }
            Call::ChangeIsr(_) => panic!("RF1 fixture never needs to shrink ISR"),
            Call::OpenReplicaGrant(r) => {
                let mut next = self.next_grant.lock().unwrap();
                *next += 1;
                let mut grant = vec![0u8; 32];
                grant[..8].copy_from_slice(&next.to_be_bytes());
                grant[8] = 1;
                self.grants.lock().unwrap().insert(grant.clone(), r);
                Answer::OpenReplicaGrant(pb::OpenReplicaGrantResponse {
                    grant,
                    cursor: 0,
                    request_digest: vec![2; 32],
                    expires_in_ms: 30_000,
                })
            }
            Call::ReadReplicaGrantPage(r) => {
                let Some(open) = self.grants.lock().unwrap().get(&r.grant).cloned() else {
                    return self
                        .sender
                        .send(Input::Meta {
                            id,
                            answer: Answer::Failed {
                                code: flaminio_metaclient::Code::NotFound,
                                message: "unknown grant".into(),
                            },
                        })
                        .unwrap();
                };
                let earned = self.earned.lock().unwrap();
                let start = r.cursor as usize;
                let end = start.saturating_add(256).min(open.chunks.len());
                Answer::ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse {
                    assignments: open.chunks[start.min(open.chunks.len())..end]
                        .iter()
                        .map(|&chunk| {
                            let held = earned.contains(&(
                                open.node.clone(),
                                open.volume.clone(),
                                open.first_epoch,
                                chunk,
                            ));
                            pb::SessionAssignment {
                                chunk,
                                role: if held {
                                    pb::Role::Member as i32
                                } else {
                                    pb::Role::Initial as i32
                                },
                                r#ref: Some(pb::ReplicaRef {
                                    node: open.node.clone(),
                                    device_uuid: open.store_uuid.clone(),
                                }),
                                operation: if held { Vec::new() } else { vec![7; 16] },
                                chunk_version: 1,
                                pending_initial_count: if held { 0 } else { 1 },
                                ..Default::default()
                            }
                        })
                        .collect(),
                    next_cursor: end as u32,
                    complete: end == open.chunks.len(),
                    request_digest: vec![2; 32],
                })
            }
            Call::FinishReplicaGrant(r) => {
                let Some(open) = self.grants.lock().unwrap().get(&r.grant).cloned() else {
                    return self
                        .sender
                        .send(Input::Meta {
                            id,
                            answer: Answer::Failed {
                                code: flaminio_metaclient::Code::NotFound,
                                message: "unknown grant".into(),
                            },
                        })
                        .unwrap();
                };
                Answer::FinishReplicaGrant(pb::FinishReplicaGrantResponse {
                    proof: Some(pb::ReplicaGrantProof {
                        grant: r.grant,
                        request_digest: r.request_digest,
                        floor_epoch: open.epoch,
                        store_generation: open.store_generation,
                        snapshot_revision: 1,
                        replica_gate: 1,
                        profile: open.profile,
                        legacy_incarnation: open.legacy_incarnation,
                        size_bytes: 0,
                        chunk_bytes: 0,
                    }),
                })
            }
            Call::CancelReplicaGrant(r) => {
                self.grants.lock().unwrap().remove(&r.grant);
                Answer::CancelReplicaGrant(pb::CancelReplicaGrantResponse {})
            }
            Call::CompleteInitialReplicas(r) => {
                if let Some(rf) = &r.r#ref {
                    let mut earned = self.earned.lock().unwrap();
                    for row in &r.rows {
                        earned.insert((
                            rf.node.clone(),
                            r.volume.clone(),
                            r.first_epoch,
                            row.chunk,
                        ));
                    }
                }
                Answer::CompleteInitialReplicas(pb::CompleteInitialReplicasResponse {
                    results: Vec::new(),
                })
            }
            Call::ReadIdentityVolumePage(_)
            | Call::AttachIdentityVolume(_)
            | Call::ObserveEnrollmentStore(_) => Answer::Failed {
                code: flaminio_metaclient::Code::FailedPrecondition,
                message: "identity page fixture is not used by this test".into(),
            },
            Call::ListTombstones(_) => Answer::ListTombstones(pb::ListTombstonesResponse {
                complete: true,
                ..Default::default()
            }),
            Call::ListReleases(_) => Answer::ListReleases(Default::default()),
            Call::ConfirmRelease(_) => Answer::ConfirmRelease(pb::ConfirmReleaseResponse {}),
            Call::ConfirmDeletion(_) => Answer::ConfirmDeletion(pb::ConfirmDeletionResponse {}),
            Call::ReplaceReplicaStore(_) => Answer::Failed {
                code: flaminio_metaclient::Code::FailedPrecondition,
                message: "replacement fixture is not used by this test".into(),
            },
            Call::ListMaintenance(_) | Call::StartMaintenance(_) | Call::EndMaintenance(_) => {
                Answer::Failed {
                    code: flaminio_metaclient::Code::Unimplemented,
                    message: "maintenance is not modelled by this test".into(),
                }
            }
        };
        self.sender.send(Input::Meta { id, answer }).unwrap();
    }
}
pub struct Fixture {
    pub engine: Engine<MemDevice>,
    pub rx: mpsc::Receiver<Input>,
    pub tx: mpsc::Sender<Input>,
    pub clock: Arc<Clock>,
    pub proof: VerifiedHandoff,
    pub metadata: Arc<Mutex<pb::Volume>>,
    pub meta_calls: Arc<Mutex<Vec<Call>>>,
}
impl Fixture {
    pub fn new() -> Self {
        let mut f = Self::unattached(None);
        f.engine.handle(Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: f.proof.clone(),
        });
        let out = f.drain();
        assert!(
            out.iter().any(|o| matches!(o, Output::Attached { .. })),
            "{out:?}"
        );
        f.engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op: 100,
            io: Io::Write {
                offset: 0,
                data: vec![0x55; 4096].into(),
            },
        });
        let out = f.drain();
        assert!(
            out.iter().any(|o| matches!(
                o,
                Output::Done {
                    op: 100,
                    result: Ok(_),
                    permit: Some(_),
                    ..
                }
            )),
            "{out:?}"
        );
        f
    }
    pub fn unattached(volume: Option<pb::Volume>) -> Self {
        Self::configured(volume, 256 << 20, None)
    }
    pub fn configured(
        volume: Option<pb::Volume>,
        device_size: u64,
        heartbeat: Option<std::time::Duration>,
    ) -> Self {
        let clock = Arc::new(Clock::default());
        let domain = Arc::new(
            ClockDomain::new(clock.clone(), ClockQualification::new(1, 1, 1000).unwrap()).unwrap(),
        );
        let net = flaminio_node::net::spawn(
            flaminio_node::net::NetConfig {
                clock: domain.clone(),
                trust_domain: "test".into(),
                local_node: "fl-a".into(),
                opened_store: [83; 16],
                store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
                server: None,
                client: None,
            },
            Arc::new(|_| {}),
        )
        .unwrap();
        let device = MemDevice::new(device_size);
        Store::format(
            &device,
            &FormatOptions {
                disk_uuid: Uuid([83; 16]),
                cluster_uuid: Uuid::NIL,
                format_nonce: 1,
                created_unix_secs: 0,
                layout: LayoutParams {
                    journal_size: Some(16 << 20),
                    ..Default::default()
                },
                label: String::new(),
            },
        )
        .unwrap();
        let (tx, rx) = mpsc::channel();
        let volume = Arc::new(Mutex::new(volume.unwrap_or_else(|| {
            pb::Volume {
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
                chunks: (0..2)
                    .map(|_| pb::ChunkMeta {
                        replicas: vec!["fl-a".into()],
                        isr: vec!["fl-a".into()],
                        ..Default::default()
                    })
                    .collect(),
                ..Default::default()
            }
        })));
        let meta_calls = Arc::new(Mutex::new(Vec::new()));
        let engine = Engine::new(
            EngineConfig {
                node: "fl-a".into(),
                address: "127.0.0.1:1".into(),
                timing: Timing::default(),
                max_io: 64,
                heartbeat,
                max_maintenance: 0,
                latency: None,
            },
            ReplicaService::new(Store::open(device, StoreConfig::default()).unwrap()),
            net,
            Box::new(Meta {
                volume: volume.clone(),
                sender: tx.clone(),
                calls: meta_calls.clone(),
                history: Mutex::new(Default::default()),
                grants: Mutex::new(Default::default()),
                earned: Mutex::new(Default::default()),
                next_grant: Mutex::new(0),
            }),
            domain,
            NONCE,
        )
        .unwrap();
        let proof = proof("v", 5, &NONCE);
        Self {
            engine,
            rx,
            tx,
            clock,
            proof,
            metadata: volume,
            meta_calls,
        }
    }
    pub fn drain(&mut self) -> Vec<Output> {
        let mut out = Vec::new();
        for _ in 0..12 {
            while let Ok(i) = self.rx.try_recv() {
                self.engine.handle(i);
            }
            self.engine.turn();
            let batch = self.engine.take_output();
            for o in &batch {
                if let Output::MarkEpoch {
                    volume, generation, ..
                } = o
                {
                    self.engine.handle(Input::Marked {
                        volume: volume.clone(),
                        generation: *generation,
                    });
                }
            }
            out.extend(batch);
            out.extend(self.engine.take_output());
        }
        out
    }
}
