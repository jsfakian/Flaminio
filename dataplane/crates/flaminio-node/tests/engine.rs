//! Two nodes, each a full engine (store, TLS network thread, engine thread), and a model of
//! the metadata service: a replicated volume end to end, through a replica failure and its
//! resync.

use std::collections::{BTreeMap, BTreeSet};
use std::net::{IpAddr, Ipv4Addr, TcpListener};
use std::path::Path;
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use flaminio_format::Uuid;
use flaminio_format::layout::LayoutParams;
use flaminio_format::mkfs::FormatOptions;
use flaminio_metaclient::{Answer, Call, pb};
use flaminio_net::tls::Files;
use flaminio_net::token::TokenKey;
use flaminio_node::engine::{
    Engine, EngineConfig, Input, Io, Kind, MetaPort, Output, resync_summary_line,
};
use flaminio_node::net::{self, NetConfig, ServerSide};
use flaminio_node::replica::ReplicaService;
use flaminio_repl::meta::{
    Hold, IdentityMetadata, MAX_CHANGES_PER_REQUEST, ReplaceRequest, Transition,
};
use flaminio_repl::replacement::Change;
use flaminio_repl::target::ResyncSummary;
use flaminio_repl::types::{NodeId, Profile, ReplicaRef, Timing};
use flaminio_store::{MemDevice, Store, StoreConfig};
use rcgen::{
    BasicConstraints, CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType,
};
use ring::signature::{Ed25519KeyPair, KeyPair as _};

#[path = "engine/growth.rs"]
mod growth;
#[path = "engine/latency.rs"]
mod latency;
#[path = "engine/qos.rs"]
mod qos;
#[path = "engine/scrub.rs"]
mod scrub;

const NONCE: [u8; 32] = [83; 32];
struct TestClock(Instant);
impl flaminio_node::clock::ElapsedClock for TestClock {
    fn read(&self) -> Result<flaminio_node::clock::ClockReading, flaminio_node::clock::ClockFault> {
        let ns = self.0.elapsed().as_nanos();
        Ok(flaminio_node::clock::ClockReading {
            monotonic_before_ns: ns,
            boottime_ns: ns,
            monotonic_after_ns: ns,
        })
    }
}
fn clock() -> Arc<flaminio_node::clock::ClockDomain> {
    Arc::new(
        flaminio_node::clock::ClockDomain::new(
            Arc::new(TestClock(Instant::now())),
            flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
        )
        .unwrap(),
    )
}
fn handoff(key: &Ed25519KeyPair, token: &[u8]) -> Vec<u8> {
    let mut handoff = b"FLCH\x01\x01".to_vec();
    handoff.extend_from_slice(&NONCE);
    handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, token).as_ref());
    handoff.extend_from_slice(key.sign(&handoff).as_ref());
    handoff
}
fn proof(
    key: &Ed25519KeyPair,
    token: Vec<u8>,
) -> Result<flaminio_net::handoff::VerifiedHandoff, String> {
    let handoff = handoff(key, &token);
    TokenKey::from_raw(key.public_key().as_ref())
        .unwrap()
        .verify_handoff(
            &token,
            &handoff,
            &NONCE,
            flaminio_net::handoff::Purpose::Normal,
        )
        .map_err(|_| "invalid capability token or target handoff".into())
}

const TD: &str = "lab";
const MIB: u64 = 1 << 20;
const CHUNK: u64 = 4 * MIB;
const LOCALHOST: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);

/// The metadata service, as a model with the same rules for the calls the engine makes.
#[derive(Default)]
struct Model {
    nodes: BTreeMap<String, String>,
    stores: BTreeMap<String, String>,
    volume: Option<pb::Volume>,
    /// Each node's last heartbeat.
    heartbeats: BTreeMap<String, pb::NodeHeartbeatRequest>,
    /// Registrations to refuse, as a contended or unreachable service does.
    refuse_registrations: u32,
    batches: Vec<pb::ChangeIsrRequest>,
    hold_isr_replies: bool,
    held_isr: Vec<(mpsc::Sender<Input>, u64, Answer)>,
    /// ISR changes are lost on the way to the service, and counted.
    lose_isr_calls: bool,
    lost_isr_calls: u32,
    grants: BTreeMap<Vec<u8>, pb::OpenReplicaGrantRequest>,
    earned: BTreeSet<(String, String, u64, u32)>,
    next_grant: u64,
    /// Volume "v" by exact store: the model that the Go service's rules are checked against.
    exact: Option<IdentityMetadata>,
    /// Signs the tokens of `exact`'s maintenance starts.
    signer: Option<Ed25519KeyPair>,
    /// The next change that drops this store commits, its answer is lost, and its target reaches
    /// the service no more.
    cut_after_drop: Option<ReplicaRef>,
    /// The next change that drops this store never gets to the service, nor does anything of its
    /// target after it, and the store's node deletes its copy of chunk 0 all the same.
    lose_drop: Option<ReplicaRef>,
    faulty: Option<ReplicaRef>,
    /// This node reaches the service no more.
    cut_off: Option<String>,
    /// This node's reads of the volume get no answer.
    unread: Option<String>,
    /// Its next one gets none.
    unread_once: Option<String>,
    /// Another listing of the releases follows each at once, as after a page.
    sweeping: bool,
    listings: u64,
    /// Changes the record of chunk 0 that this node reads.
    forged: Option<(String, Forge)>,
    /// Grants opened, with the chunks of each, and refused, by node.
    opened: BTreeMap<String, Vec<Vec<u32>>>,
    refused: BTreeMap<String, u32>,
    /// Every call made, by node.
    calls: Vec<(String, Call)>,
}

type Forge = fn(&mut pb::ChunkMeta, &mut u64);

struct FakeMeta {
    /// The node whose client it is.
    node: String,
    model: Arc<Mutex<Model>>,
    inbox: mpsc::Sender<Input>,
}

impl MetaPort for FakeMeta {
    fn call(&self, id: u64, call: Call) {
        let mut m = self.model.lock().unwrap();
        m.calls.push((self.node.clone(), call.clone()));
        let read = matches!(call, Call::GetVolume(_));
        if read && m.unread_once.as_ref() == Some(&self.node) {
            m.unread_once = None;
            return;
        }
        if m.cut_off.as_ref() == Some(&self.node) || read && m.unread.as_ref() == Some(&self.node) {
            return;
        }
        if let (Call::ChangeIsr(r), Some(store)) = (&call, m.lose_drop) {
            let named = |refs: &[pb::ReplicaRef]| refs.iter().any(|r| exact_ref(r) == store);
            if (r.changes.iter()).any(|c| c.change_replicas && !named(&c.new_replica_refs)) {
                m.faulty = m.lose_drop.take();
                m.cut_off = Some(self.node.clone());
                return;
            }
        }
        if let Some(mut answer) = exact_call(&mut m, &call) {
            if let (Call::ChangeIsr(_), Some(store)) = (&call, m.cut_after_drop) {
                let v = m.exact.as_ref().unwrap().volume(EXACT).unwrap();
                if v.chunks.iter().any(|c| c.released.contains(&store)) {
                    m.cut_after_drop = None;
                    // A node cut off deletes nothing: of its own drop it misses only the answer
                    // and one refresh, and with a long `meta_timeout` asks for neither again.
                    match store == ON[0] {
                        true => m.unread_once = Some(self.node.clone()),
                        false => m.cut_off = Some(self.node.clone()),
                    }
                    return;
                }
            }
            if let Answer::GetVolume(r) = &mut answer
                && let Some((_, forge)) = m.forged.as_ref().filter(|(node, _)| *node == self.node)
                && let Some(v) = &mut r.volume
            {
                forge(&mut v.chunks[0], &mut v.epoch);
            }
            let inbox = self.inbox.clone();
            if m.sweeping && matches!(call, Call::ListReleases(_)) {
                thread::spawn(move || {
                    thread::sleep(Duration::from_millis(20));
                    let _ = inbox.send(Input::Meta { id, answer });
                });
                return;
            }
            let _ = inbox.send(Input::Meta { id, answer });
            return;
        }
        if m.lose_isr_calls && matches!(&call, Call::ChangeIsr(_)) {
            m.lost_isr_calls += 1;
            return;
        }
        let hold = m.hold_isr_replies && matches!(&call, Call::ChangeIsr(_));
        let answer = match call {
            Call::RegisterNode(_) if m.refuse_registrations > 0 => {
                m.refuse_registrations -= 1;
                Answer::Failed {
                    code: flaminio_metaclient::Code::Aborted,
                    message: "too much contention".into(),
                }
            }
            Call::RegisterNode(r) => {
                let n = r.node.unwrap();
                m.stores.insert(n.id.clone(), n.store_uuid);
                m.nodes.insert(n.id, n.address);
                Answer::RegisterNode(pb::RegisterNodeResponse {})
            }
            Call::NodeHeartbeat(h) if !m.nodes.contains_key(&h.node) => Answer::Failed {
                code: flaminio_metaclient::Code::NotFound,
                message: format!("node {:?} is not registered", h.node),
            },
            Call::NodeHeartbeat(h) => {
                m.heartbeats.insert(h.node.clone(), h);
                Answer::NodeHeartbeat(pb::NodeHeartbeatResponse { ttl_seconds: 10 })
            }
            Call::ListNodes(_) => Answer::ListNodes(pb::ListNodesResponse {
                nodes: m
                    .nodes
                    .iter()
                    .map(|(id, a)| pb::Node {
                        id: id.clone(),
                        address: a.clone(),
                        store_uuid: m.stores.get(id).cloned().unwrap_or_default(),
                        store_generation: 1,
                        ..Default::default()
                    })
                    .collect(),
            }),
            Call::GetVolume(_) => Answer::GetVolume(pb::GetVolumeResponse {
                volume: m.volume.clone(),
            }),
            Call::ChangeIsr(r) => {
                m.batches.push(r.clone());
                if r.changes.is_empty() || r.changes.len() > MAX_CHANGES_PER_REQUEST {
                    let _ = self.inbox.send(Input::Meta {
                        id,
                        answer: Answer::Failed {
                            code: flaminio_metaclient::Code::InvalidArgument,
                            message: "unsupported ISR batch size".into(),
                        },
                    });
                    return;
                }
                let v = m.volume.as_mut().unwrap();
                let distinct = r.changes.iter().map(|c| c.chunk).collect::<BTreeSet<_>>();
                if r.changes.iter().any(|c| c.chunk as usize >= v.chunks.len()) {
                    let _ = self.inbox.send(Input::Meta {
                        id,
                        answer: Answer::Failed {
                            code: flaminio_metaclient::Code::InvalidArgument,
                            message: "invalid chunk list".into(),
                        },
                    });
                    return;
                }
                let ok = r.epoch == v.epoch
                    && distinct.len() == r.changes.len()
                    && r.changes.iter().all(|c| {
                        let ch = &v.chunks[c.chunk as usize];
                        let replicas = if c.change_replicas {
                            &c.new_replicas
                        } else {
                            &ch.replicas
                        };
                        ch.isr_ver == c.expected_ver
                            && c.new_isr.len() as u32 >= v.min_isr
                            && c.new_isr.iter().all(|n| replicas.contains(n))
                            && c.new_isr.iter().collect::<BTreeSet<_>>().len() == c.new_isr.len()
                            && (!c.change_replicas || valid_move(ch, c))
                    });
                if ok {
                    for c in &r.changes {
                        let ch = &mut v.chunks[c.chunk as usize];
                        let mut isr = c.new_isr.clone();
                        isr.sort();
                        isr.dedup();
                        ch.isr = isr;
                        ch.isr_ver += 1;
                        if c.change_replicas {
                            ch.replicas = c.new_replicas.clone();
                            if !ch.replicas.contains(&ch.moving_from) {
                                ch.moving_from.clear();
                                ch.moving_to.clear();
                            }
                        }
                    }
                }
                Answer::ChangeIsr(pb::ChangeIsrResponse {
                    applied: ok,
                    epoch: v.epoch,
                    chunks: r
                        .changes
                        .iter()
                        .map(|c| v.chunks[c.chunk as usize].clone())
                        .collect(),
                })
            }
            Call::OpenReplicaGrant(r) => {
                m.next_grant += 1;
                let mut grant = vec![0u8; 32];
                grant[..8].copy_from_slice(&m.next_grant.to_be_bytes());
                grant[8] = 1;
                m.grants.insert(grant.clone(), r);
                Answer::OpenReplicaGrant(pb::OpenReplicaGrantResponse {
                    grant,
                    cursor: 0,
                    request_digest: vec![2; 32],
                    expires_in_ms: 30_000,
                })
            }
            Call::ReadReplicaGrantPage(r) => {
                let Some(open) = m.grants.get(&r.grant).cloned() else {
                    return fail_grant(&self.inbox, id);
                };
                let volume = m.volume.clone();
                let rows = grant_rows(&m, &open, volume.as_ref());
                let start = (r.cursor as usize).min(rows.len());
                let end = start.saturating_add(256).min(rows.len());
                Answer::ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse {
                    assignments: rows[start..end].to_vec(),
                    next_cursor: end as u32,
                    complete: end == rows.len(),
                    request_digest: vec![2; 32],
                })
            }
            Call::FinishReplicaGrant(r) => {
                let Some(open) = m.grants.get(&r.grant) else {
                    return fail_grant(&self.inbox, id);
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
                        legacy_incarnation: open.legacy_incarnation.clone(),
                        size_bytes: m.volume.as_ref().map_or(0, |v| v.size_bytes),
                        chunk_bytes: m.volume.as_ref().map_or(0, |v| v.chunk_bytes),
                    }),
                })
            }
            Call::CancelReplicaGrant(r) => {
                m.grants.remove(&r.grant);
                Answer::CancelReplicaGrant(pb::CancelReplicaGrantResponse {})
            }
            Call::CompleteInitialReplicas(r) => {
                if let Some(rf) = &r.r#ref {
                    for row in &r.rows {
                        m.earned.insert((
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
            Call::ConfirmDeletion(_) => Answer::ConfirmDeletion(pb::ConfirmDeletionResponse {}),
            Call::ListReleases(_) => Answer::ListReleases(Default::default()),
            Call::ConfirmRelease(_) => Answer::ConfirmRelease(pb::ConfirmReleaseResponse {}),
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
        if hold {
            m.held_isr.push((self.inbox.clone(), id, answer));
            return;
        }
        let _ = self.inbox.send(Input::Meta { id, answer });
    }
}

fn fail_grant(inbox: &mpsc::Sender<Input>, id: u64) {
    let _ = inbox.send(Input::Meta {
        id,
        answer: Answer::Failed {
            code: flaminio_metaclient::Code::NotFound,
            message: "unknown grant".into(),
        },
    });
}

fn grant_rows(
    model: &Model,
    open: &pb::OpenReplicaGrantRequest,
    volume: Option<&pb::Volume>,
) -> Vec<pb::SessionAssignment> {
    open.chunks
        .iter()
        .map(|&chunk| {
            let meta = volume.and_then(|v| v.chunks.get(chunk as usize));
            let earned = model.earned.contains(&(
                open.node.clone(),
                open.volume.clone(),
                open.first_epoch,
                chunk,
            ));
            let moving = meta.is_some_and(|c| c.moving_to == open.node);
            let in_isr = meta.is_some_and(|c| c.isr.iter().any(|n| n == &open.node));
            // As the service does (`assignmentFor`).
            let (role, operation, pending) = if earned && in_isr {
                (pb::Role::Member as i32, Vec::new(), 0)
            } else if moving {
                (pb::Role::MoveDest as i32, vec![7; 16], 0)
            } else if earned {
                (pb::Role::Rejoin as i32, Vec::new(), 0)
            } else {
                (pb::Role::Initial as i32, vec![7; 16], 1)
            };
            pb::SessionAssignment {
                chunk,
                role,
                r#ref: Some(pb::ReplicaRef {
                    node: open.node.clone(),
                    device_uuid: open.store_uuid.clone(),
                }),
                operation,
                chunk_version: 1,
                snapshot_generation: 0,
                root_set_digest: Vec::new(),
                pending_initial_count: pending,
            }
        })
        .collect()
}

fn valid_move(ch: &pb::ChunkMeta, c: &pb::IsrChange) -> bool {
    if ch.moving_from.is_empty()
        || ch.moving_to.is_empty()
        || ch.moving_from == ch.moving_to
        || !ch.replicas.contains(&ch.moving_from)
    {
        return false;
    }
    let old: BTreeSet<_> = ch.replicas.iter().cloned().collect();
    let new: BTreeSet<_> = c.new_replicas.iter().cloned().collect();
    if new.len() != c.new_replicas.len() {
        return false;
    }
    let mut add = old.clone();
    add.insert(ch.moving_to.clone());
    let mut remove = old;
    remove.remove(&ch.moving_from);
    (!ch.replicas.contains(&ch.moving_to) && new == add)
        || (ch.replicas.contains(&ch.moving_from)
            && c.new_isr.contains(&ch.moving_to)
            && new == remove)
}

fn identities(dir: &Path) -> BTreeMap<&'static str, Files> {
    issue(dir, &test_ca(dir))
}

fn test_ca(dir: &Path) -> (CertificateParams, KeyPair) {
    let mut ca = CertificateParams::new(vec![]).unwrap();
    ca.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
    let ca_key = KeyPair::generate().unwrap();
    std::fs::write(dir.join("ca.pem"), ca.self_signed(&ca_key).unwrap().pem()).unwrap();
    (ca, ca_key)
}

/// A new pair for each node, in its files.
fn issue(dir: &Path, (ca, ca_key): &(CertificateParams, KeyPair)) -> BTreeMap<&'static str, Files> {
    ["fl-a", "fl-b", "fl-c"]
        .into_iter()
        .map(|name| {
            let mut p = CertificateParams::new(vec![]).unwrap();
            p.subject_alt_names = vec![
                SanType::URI(
                    format!("spiffe://{TD}/flaminio/node/{name}/io")
                        .try_into()
                        .unwrap(),
                ),
                SanType::IpAddress(LOCALHOST),
            ];
            p.extended_key_usages = vec![
                ExtendedKeyUsagePurpose::ServerAuth,
                ExtendedKeyUsagePurpose::ClientAuth,
            ];
            let key = KeyPair::generate().unwrap();
            let cert = p.signed_by(&key, &Issuer::from_params(ca, ca_key)).unwrap();
            std::fs::write(dir.join(format!("{name}.crt")), cert.pem()).unwrap();
            std::fs::write(dir.join(format!("{name}.key")), key.serialize_pem()).unwrap();
            (
                name,
                Files {
                    cert: dir.join(format!("{name}.crt")),
                    key: dir.join(format!("{name}.key")),
                    ca: dir.join("ca.pem"),
                },
            )
        })
        .collect()
}

fn test_net(
    clock: Arc<flaminio_node::clock::ClockDomain>,
    node: &str,
    files: &Files,
    listener: TcpListener,
    token_key: TokenKey,
    sink: net::Sink,
) -> net::Net {
    test_net_on([1; 16], clock, node, files, listener, token_key, sink)
}

fn test_net_on(
    opened_store: [u8; 16],
    clock: Arc<flaminio_node::clock::ClockDomain>,
    node: &str,
    files: &Files,
    listener: TcpListener,
    token_key: TokenKey,
    sink: net::Sink,
) -> net::Net {
    net::spawn(
        NetConfig {
            clock,
            trust_domain: TD.into(),
            local_node: node.into(),
            opened_store,
            store_generation: Arc::new(std::sync::atomic::AtomicU64::new(0)),
            server: Some(ServerSide {
                listener,
                tls: files.identity_server_config().unwrap(),
                token_key,
            }),
            client: Some(files.identity_client_config().unwrap()),
        },
        sink,
    )
    .unwrap()
}

fn token(key: &Ed25519KeyPair, volume: &str, epoch: u64, node: &str) -> Vec<u8> {
    let mut b = b"FLCT\x02".to_vec();
    b.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    b.extend_from_slice(volume.as_bytes());
    b.extend_from_slice(&epoch.to_be_bytes());
    b.extend_from_slice(&(node.len() as u16).to_be_bytes());
    b.extend_from_slice(node.as_bytes());
    b.extend_from_slice(&0i64.to_be_bytes());
    b.extend_from_slice(&1u64.to_be_bytes());
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

fn store() -> Store<MemDevice> {
    store_of_size(256 * MIB)
}

fn store_of_size(size: u64) -> Store<MemDevice> {
    store_with_uuid(size, [1; 16])
}

fn store_with_uuid(size: u64, uuid: [u8; 16]) -> Store<MemDevice> {
    let dev = MemDevice::new(size);
    Store::format(
        &dev,
        &FormatOptions {
            disk_uuid: Uuid(uuid),
            cluster_uuid: Uuid::NIL,
            format_nonce: 1,
            created_unix_secs: 0,
            layout: LayoutParams {
                journal_size: Some(16 * MIB),
                ..Default::default()
            },
            label: String::new(),
        },
    )
    .unwrap();
    Store::open(dev, StoreConfig::default()).unwrap()
}

#[test]
fn authenticated_malformed_hello_cannot_erase_or_fence_old_incarnation() {
    use flaminio_net::frame::Frame;
    use flaminio_net::session::{Accepted, Conn};
    use flaminio_net::token::Claims;
    use futures_lite::AsyncWriteExt;
    use futures_rustls::{TlsAcceptor, TlsConnector};
    use smol::Async;

    let dir = std::env::temp_dir().join(format!("flaminio-hostile-hello-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[80; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let acceptor = TlsAcceptor::from(ids["fl-b"].server_config().unwrap());
    let connector = TlsConnector::from(ids["fl-a"].client_config().unwrap());
    let mut service = ReplicaService::new(store());
    service
        .hello(&Accepted {
            peer_node: "fl-a".into(),
            req: 1,
            epoch: 9,
            session: 1,
            claims: Claims {
                volume: "v".into(),
                epoch: 9,
                node: "fl-a".into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
            },
            size: 4 * CHUNK,
            chunk_size: CHUNK,
            chunks: vec![0, 3],
        })
        .unwrap();
    let before = service.store().chunks();
    let mutations = service.store().device().mutations();
    for case in 0..7 {
        let mut hello = Frame::Hello {
            req: 2,
            epoch: 21,
            session: 2,
            volume: "v".into(),
            token: token_first(&signer, "v", 21, "fl-a", 20),
            size: 4 * CHUNK,
            chunk_size: CHUNK,
            chunks: vec![0, 1],
        };
        let Frame::Hello {
            size,
            chunk_size,
            chunks,
            ..
        } = &mut hello
        else {
            unreachable!()
        };
        match case {
            0 => *size = 0,
            1 => *chunk_size = 0,
            2 => *chunk_size = 4096,
            3 => *size += 4096,
            4 => *chunks = vec![0, 0],
            5 => *chunks = vec![0, 4],
            _ => *size = 65_537 * CHUNK,
        }
        assert!(hello.encode_checked().is_err());
        let listener = Async::<TcpListener>::bind((LOCALHOST, 0)).unwrap();
        let addr = listener.get_ref().local_addr().unwrap();
        smol::block_on(async {
            let server = async {
                let (io, _) = listener.accept().await.unwrap();
                let (accepted, mut conn) = flaminio_net::session::accept(io, &acceptor, TD, &key)
                    .await
                    .unwrap();
                assert_eq!(accepted.claims.first_epoch, 20);
                assert_eq!(accepted.peer_node, "fl-a");
                let why = service.hello(&accepted).unwrap_err();
                conn.send(&Frame::Refused { reason: why }).await.unwrap();
            };
            let client = async {
                let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
                let mut tls = connector.connect(LOCALHOST.into(), io).await.unwrap();
                // Deliberately bypass the checked sender as a hostile, authenticated peer.
                tls.write_all(&hello.encode()).await.unwrap();
                tls.flush().await.unwrap();
                let reply = Conn::new(tls).recv().await.unwrap();
                assert!(
                    matches!(reply, Frame::Refused { .. }),
                    "case {case}: {reply:?}"
                );
            };
            futures_lite::future::zip(server, client).await;
        });
        assert_eq!(service.store().chunks(), before, "case {case}");
        assert_eq!(
            service.store().device().mutations(),
            mutations,
            "case {case}"
        );
    }
    let _ = std::fs::remove_dir_all(dir);
}

struct Node {
    inputs: mpsc::Sender<Input>,
    outputs: mpsc::Receiver<Output>,
    worker: Option<thread::JoinHandle<Engine<MemDevice>>>,
    /// The engine's log sink.
    log: mpsc::Receiver<String>,
}

fn start_node(name: &str, files: &Files, token_key: TokenKey, model: Arc<Mutex<Model>>) -> Node {
    start_node_with_store(name, files, token_key, model, store())
}

fn start_node_with_store(
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    store: Store<MemDevice>,
) -> Node {
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    start_node_at(listener, [1; 16], name, files, token_key, model, store)
}

/// Short, so that a test of a failure does not wait long for it.
fn short() -> Timing {
    Timing {
        lease: 1_000_000,
        drift_ppm: 100_000,
        heartbeat: 200_000,
        request_timeout: 500_000,
        reconnect: 200_000,
        meta_timeout: 1_000_000,
        refresh: 1_000_000,
    }
}

fn start_node_at(
    listener: TcpListener,
    opened_store: [u8; 16],
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    store: Store<MemDevice>,
) -> Node {
    start_node_timed(
        listener,
        opened_store,
        name,
        files,
        token_key,
        model,
        store,
        short(),
    )
}

#[allow(clippy::too_many_arguments)]
fn start_node_timed(
    listener: TcpListener,
    opened_store: [u8; 16],
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    store: Store<MemDevice>,
    timing: Timing,
) -> Node {
    start_node_with(
        listener,
        opened_store,
        name,
        files,
        token_key,
        model,
        store,
        timing,
        |_| {},
    )
}

/// Starts a node whose engine `setup` had before its thread started.
#[allow(clippy::too_many_arguments)]
fn start_node_with(
    listener: TcpListener,
    opened_store: [u8; 16],
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    store: Store<MemDevice>,
    timing: Timing,
    setup: impl FnOnce(&mut Engine<MemDevice>),
) -> Node {
    let addr = listener.local_addr().unwrap();
    let (tx, rx) = mpsc::channel::<Input>();
    let sink_tx = Mutex::new(tx.clone());
    let clock = clock();
    let net = test_net_on(
        opened_store,
        clock.clone(),
        name,
        files,
        listener,
        token_key,
        Arc::new(move |e| {
            let _ = sink_tx.lock().unwrap().send(Input::Net(e));
        }),
    );
    let cfg = EngineConfig {
        node: name.into(),
        address: addr.to_string(),
        timing,
        max_io: 64,
        heartbeat: None,
        max_maintenance: 2,
        latency: None,
    };
    let meta = Box::new(FakeMeta {
        node: name.into(),
        model,
        inbox: tx.clone(),
    });
    let mut engine = Engine::new(cfg, ReplicaService::new(store), net, meta, clock, NONCE).unwrap();
    let (log_tx, log) = mpsc::channel();
    engine.set_log(Box::new(move |line| {
        let _ = log_tx.send(line.to_string());
    }));
    setup(&mut engine);
    let (otx, orx) = mpsc::channel();
    let mark_tx = tx.clone();
    let worker = thread::spawn(move || {
        engine.run(rx, move |o| {
            if let Output::MarkEpoch {
                volume, generation, ..
            } = &o
            {
                // This in-memory fixture plays the durable driver's acknowledgement.
                mark_tx
                    .send(Input::Marked {
                        volume: volume.clone(),
                        generation: *generation,
                    })
                    .unwrap();
            }
            let _ = otx.send(o);
        })
    });
    Node {
        inputs: tx,
        outputs: orx,
        worker: Some(worker),
        log,
    }
}

impl Drop for Node {
    fn drop(&mut self) {
        let _ = self.inputs.send(Input::Stop);
        if let Some(worker) = self.worker.take() {
            let result = worker.join();
            if !thread::panicking() {
                result.expect("engine worker panicked");
            }
        }
    }
}

impl Node {
    /// Stops the node: its store as it left it.
    fn stop(mut self) -> Store<MemDevice> {
        self.inputs.send(Input::Stop).unwrap();
        let engine = self.worker.take().unwrap().join().unwrap();
        let device = engine.into_service().into_store().into_device();
        Store::open(device, StoreConfig::default()).unwrap()
    }

    fn wait(&self, what: &str, f: impl Fn(&Output) -> bool) -> Output {
        let deadline = Instant::now() + Duration::from_secs(30);
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            match self.outputs.recv_timeout(left) {
                Ok(o) if f(&o) => return o,
                Ok(_) => {}
                Err(_) => panic!("timed out waiting for {what}"),
            }
        }
    }

    fn io(&self, op: u64, io: Io) -> Option<Vec<u8>> {
        self.inputs
            .send(Input::Io {
                generation: 1,
                volume: "v".into(),
                op,
                io,
            })
            .unwrap();
        match self.wait(
            "I/O",
            |o| matches!(o, Output::Done { op: o, .. } if *o == op),
        ) {
            Output::Done { result, .. } => result.unwrap_or_else(|e| panic!("op {op}: {e}")),
            _ => unreachable!(),
        }
    }

    fn inspect(&self, offset: u64, len: u64) -> Vec<u8> {
        let (tx, rx) = mpsc::channel();
        self.inputs
            .send(Input::InspectLocal {
                volume: "v".into(),
                offset,
                len,
                reply: tx.clone(),
            })
            .unwrap();
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            if let Some(bytes) = rx.recv_timeout(Duration::from_secs(10)).unwrap() {
                return bytes;
            }
            assert!(Instant::now() < deadline, "local replica");
            thread::sleep(Duration::from_millis(20));
            self.inputs
                .send(Input::InspectLocal {
                    volume: "v".into(),
                    offset,
                    len,
                    reply: tx.clone(),
                })
                .unwrap();
        }
    }
}

fn pattern(seed: u8, len: u64) -> Vec<u8> {
    (0..len)
        .map(|i| (i as u8).wrapping_mul(31).wrapping_add(seed))
        .collect()
}

fn isr(model: &Arc<Mutex<Model>>) -> Vec<Vec<String>> {
    model
        .lock()
        .unwrap()
        .volume
        .as_ref()
        .unwrap()
        .chunks
        .iter()
        .map(|c| c.isr.clone())
        .collect()
}

#[test]
fn replicated_volume_through_a_replica_failure() {
    let dir = std::env::temp_dir().join(format!("flaminio-engine-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[5; 32]).unwrap();
    let pubkey = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));

    let a = start_node("fl-a", &ids["fl-a"], pubkey.clone(), model.clone());
    let b = start_node("fl-b", &ids["fl-b"], pubkey, model.clone());
    // Both nodes register themselves; then the volume: 2 chunks, RF 2, attached to fl-a.
    let deadline = Instant::now() + Duration::from_secs(10);
    while model.lock().unwrap().nodes.len() < 2 {
        assert!(Instant::now() < deadline, "nodes did not register");
        thread::sleep(Duration::from_millis(10));
    }
    {
        let both = vec!["fl-a".to_string(), "fl-b".to_string()];
        model.lock().unwrap().volume = Some(pb::Volume {
            use_profile: pb::UseProfile::Unknown as i32,
            initialization: Some(pb::InitializationState {
                state: pb::InitializationPhase::SealedRaw as i32,
                effective_profile: pb::UseProfile::Raw as i32,
                first_epoch: 1,
                ..Default::default()
            }),
            id: "v".into(),
            size_bytes: 2 * CHUNK,
            chunk_bytes: CHUNK,
            replicas: 2,
            min_isr: 1,
            epoch: 2,
            target: "fl-a".into(),
            chunks: (0..2)
                .map(|_| pb::ChunkMeta {
                    replicas: both.clone(),
                    isr: both.clone(),
                    isr_ver: 0,
                    ..Default::default()
                })
                .collect(),
            ..Default::default()
        });
    }
    a.inputs
        .send(Input::Attach {
            kind: Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: proof(&signer, token(&signer, "v", 2, "fl-a")).unwrap(),
        })
        .unwrap();
    a.wait("attach", |o| matches!(o, Output::Attached { epoch: 2, .. }));

    // Writes, one across the chunk boundary, then read them back on the target, and from the
    // other node's own replica.
    let writes = [(0, 64 << 10, 1u8), (CHUNK - 4096, 8192, 2), (MIB, MIB, 3)];
    for (i, &(off, len, seed)) in writes.iter().enumerate() {
        a.io(
            i as u64,
            Io::Write {
                offset: off,
                data: pattern(seed, len).into(),
            },
        );
    }
    for (i, &(off, len, seed)) in writes.iter().enumerate() {
        let got = a.io(100 + i as u64, Io::Read { offset: off, len }).unwrap();
        assert!(got == pattern(seed, len), "read back {off}+{len}");
        assert!(
            b.inspect(off, len) == pattern(seed, len),
            "fl-b's replica of {off}+{len}"
        );
    }

    // fl-b stops answering. The write still completes: fl-a removes fl-b from the ISR first.
    b.inputs
        .send(Input::Deafen {
            until: Instant::now() + Duration::from_secs(3),
        })
        .unwrap();
    a.io(
        10,
        Io::Write {
            offset: 2 * MIB,
            data: pattern(4, 64 << 10).into(),
        },
    );
    assert_eq!(
        isr(&model)[0],
        vec!["fl-a".to_string()],
        "fl-b removed from chunk 0's ISR"
    );

    // fl-b comes back: it is resynced and rejoins, and holds the write it missed.
    let deadline = Instant::now() + Duration::from_secs(30);
    while isr(&model).iter().any(|c| c.len() != 2) {
        assert!(
            Instant::now() < deadline,
            "fl-b did not rejoin: {:?}",
            isr(&model)
        );
        thread::sleep(Duration::from_millis(50));
    }
    assert!(
        b.inspect(2 * MIB, 64 << 10) == pattern(4, 64 << 10),
        "fl-b resynced"
    );
    for &(off, len, seed) in &writes {
        assert!(b.inspect(off, len) == pattern(seed, len));
    }
    let _ = std::fs::remove_dir_all(&dir);
}

/// Docs/issues/44, S4: the line's exact text, which the lab check parses.
#[test]
fn the_resync_summary_line_is_fixed() {
    let s = ResyncSummary {
        node: 4,
        epoch: 7,
        planned: 32_768,
        compared: 30_000,
        copied: 20_000,
        discarded: 10,
        joined_chunks: 64,
        dirty_chunks: 63,
        aborted_rounds: 2,
        elapsed_us: 1_234_567,
    };
    assert_eq!(
        resync_summary_line("vol-1", "fl-b", &s),
        "flaminio-node: resync_summary volume=vol-1 member=fl-b epoch=7 planned_blocks=32768 \
         compared_blocks=30000 copied_blocks=20000 discarded_blocks=10 joined_chunks=64 \
         dirty_chunks=63 aborted_rounds=2 elapsed_us=1234567"
    );
}

/// Docs/issues/44, S4: fl-b is stopped, written around and started again on its store. fl-a logs
/// one line, with what the resync did.
#[test]
fn a_resynced_member_is_logged_once() {
    let dir = std::env::temp_dir().join(format!("flaminio-summary-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[44; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    // A real node's timing: a request that times out on a slow machine would abort the round.
    let start = |name: &str, listener, store| {
        let (files, key, model) = (&ids[name], key.clone(), model.clone());
        let timing = Timing::default();
        start_node_timed(listener, [1; 16], name, files, key, model, store, timing)
    };
    let any = || TcpListener::bind((LOCALHOST, 0)).unwrap();
    let a = start("fl-a", any(), store());
    let b = start("fl-b", any(), store());
    both_registered(&model);
    // One chunk: a chunk that joins changes the member's role there, which opens its session again
    // and aborts the rounds of the others.
    model.lock().unwrap().volume = Some(volume_on(1, &["fl-a", "fl-b"], "fl-a", 2));
    let capability = token(&signer, "v", 2, "fl-a");
    assert_eq!(attach_result(&a, &signer, capability), Ok(2));
    let write = |op, offset, len, seed| {
        let data = pattern(seed, len).into();
        a.io(op, Io::Write { offset, data });
    };
    write(1, 0, 256 << 10, 1);

    let address = model.lock().unwrap().nodes["fl-b"].clone();
    let kept = b.stop();
    // 16 blocks that change, 16 written again as they were, and 16 that fl-b never had.
    write(2, 0, 64 << 10, 3);
    let same = pattern(1, 256 << 10)[128 << 10..192 << 10].to_vec();
    let (offset, data) = (128 << 10, same.into());
    a.io(3, Io::Write { offset, data });
    write(4, MIB, 64 << 10, 4);
    wait_model(&model, "fl-b out of the ISR", |m| {
        let chunks = &m.volume.as_ref().unwrap().chunks;
        chunks.iter().all(|c| c.isr == ["fl-a"])
    });
    assert!(a.log.try_recv().is_err());
    let b = start("fl-b", TcpListener::bind(&address).unwrap(), kept);

    let line = a.log.recv_timeout(Duration::from_secs(30)).unwrap();
    assert!(isr(&model).iter().all(|c| c.len() == 2), "logged too early");
    let (figures, elapsed) = line.rsplit_once(" elapsed_us=").unwrap();
    assert_eq!(
        figures,
        "flaminio-node: resync_summary volume=v member=fl-b epoch=2 planned_blocks=48 \
         compared_blocks=48 copied_blocks=32 discarded_blocks=0 joined_chunks=1 dirty_chunks=1 \
         aborted_rounds=0"
    );
    assert!(elapsed.parse::<u64>().unwrap() < 30_000_000);
    // Later views, refreshed every two seconds, report nothing more.
    let more = a.log.recv_timeout(Duration::from_millis(2500));
    assert_eq!(more, Err(mpsc::RecvTimeoutError::Timeout));
    assert_eq!(b.inspect(0, 64 << 10), pattern(3, 64 << 10));
    assert_eq!(b.inspect(MIB, 64 << 10), pattern(4, 64 << 10));
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

/// Timing with no heartbeat, lease renewal, volume refresh or request timeout within a test. A test that counts
/// commits or device writes needs it: a heartbeat queued behind writes changes how they go to
/// the store (it starts a held group, and the writes behind it are not staged), and at 1 s
/// heartbeats fall inside such a test once the sanitizers slow it down. So does the 3 s request
/// timeout, while the test holds a commit in flight: the engine sends the writes again, in a
/// commit the test does not know to land.
fn quiet() -> Timing {
    Timing {
        lease: 600_000_000,
        heartbeat: 300_000_000,
        refresh: 300_000_000,
        request_timeout: 300_000_000,
        ..Timing::default()
    }
}

/// An engine on `name` for the tests to drive by hand, as the ublk frontend's threads do: its
/// inputs (network events, metadata answers) arrive on the receiver.
fn hand_driven(
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    timing: Timing,
    heartbeat: Option<Duration>,
) -> (Engine<MemDevice>, mpsc::Receiver<Input>) {
    hand_driven_on(store(), name, files, token_key, model, timing, heartbeat)
}

fn hand_driven_on(
    store: Store<MemDevice>,
    name: &str,
    files: &Files,
    token_key: TokenKey,
    model: Arc<Mutex<Model>>,
    timing: Timing,
    heartbeat: Option<Duration>,
) -> (Engine<MemDevice>, mpsc::Receiver<Input>) {
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    let addr = listener.local_addr().unwrap();
    let (tx, rx) = mpsc::channel::<Input>();
    let sink_tx = Mutex::new(tx.clone());
    let clock = clock();
    let net = test_net(
        clock.clone(),
        name,
        files,
        listener,
        token_key,
        Arc::new(move |e| {
            let _ = sink_tx.lock().unwrap().send(Input::Net(e));
        }),
    );
    let cfg = EngineConfig {
        node: name.into(),
        address: addr.to_string(),
        timing,
        max_io: 64,
        heartbeat,
        max_maintenance: 0,
        latency: None,
    };
    let meta = Box::new(FakeMeta {
        node: name.into(),
        model,
        inbox: tx,
    });
    (
        Engine::new(cfg, ReplicaService::new(store), net, meta, clock, NONCE).unwrap(),
        rx,
    )
}

/// Reads a local read's piece from the store's device into `buf`, as the ublk frontend does,
/// and reports it: failed if `fail`, else as its checksums say.
fn serve_local_read(
    engine: &mut Engine<MemDevice>,
    buf: &mut [u8],
    lr: &flaminio_node::engine::LocalRead,
    fail: bool,
) {
    use flaminio_store::BlockDevice;

    let piece = &mut buf[lr.at..lr.at + lr.len];
    let plan = engine.plan_local_read(lr, piece).unwrap();
    let mut reads: Vec<(u64, &mut [u8])> = Vec::new();
    let mut rest: &mut [u8] = piece;
    let mut base = 0;
    for r in plan.reads() {
        let (_, tail) = rest.split_at_mut(r.buf_offset - base);
        let (this, tail) = tail.split_at_mut(r.len);
        reads.push((r.device_offset, this));
        rest = tail;
        base = r.buf_offset + r.len;
    }
    engine.device().read_many(&mut reads).unwrap();
    let ok = !fail && plan.verify(&buf[lr.at..lr.at + lr.len]).is_ok();
    engine.local_read_done(lr, Some(plan), ok);
}

/// What the tests do with a local read, as the ublk frontend would: read it into the buffer and
/// report it.
type Frontend<'a> =
    dyn FnMut(&mut Engine<MemDevice>, &mut [u8], flaminio_node::engine::LocalRead) + 'a;

/// A fake driver for these pre-existing engine tests. The durable filesystem sequence is
/// exercised by the daemon tests; this acknowledges only the prepared target's generation.
fn test_outputs<D: flaminio_store::BlockDevice>(engine: &mut Engine<D>) -> Vec<Output> {
    let mut out = engine.take_output();
    let mut marked = false;
    for o in &out {
        if let Output::MarkEpoch {
            volume, generation, ..
        } = o
        {
            engine.handle(Input::Marked {
                volume: volume.clone(),
                generation: *generation,
            });
            marked = true;
        }
    }
    if marked {
        // As the real driver does, flush initial reconciliation before publishing Attached.
        engine.turn();
        out.extend(engine.take_output());
    }
    out
}

/// One turn of `engine`, after the inputs that arrived: its outputs.
fn pump(engine: &mut Engine<MemDevice>, rx: &mpsc::Receiver<Input>) -> Vec<Output> {
    let _now = Instant::now();
    while let Ok(i) = rx.try_recv() {
        engine.handle(i);
    }
    engine.turn();
    test_outputs(engine)
}

/// Drives `engine` until `want` takes an output, for at most 20 s. Local reads go to
/// `local`; pieces of direct reads read elsewhere are copied into `buf`.
fn drive(
    engine: &mut Engine<MemDevice>,
    rx: &mpsc::Receiver<Input>,
    buf: &mut [u8],
    local: &mut Frontend<'_>,
    want: &dyn Fn(&Output) -> bool,
) -> Output {
    let deadline = Instant::now() + Duration::from_secs(20);
    loop {
        assert!(Instant::now() < deadline, "timed out");
        for o in pump(engine, rx) {
            match o {
                Output::LocalRead(lr) => local(engine, buf, lr),
                Output::Piece { at, ref data, .. } if !want(&o) => {
                    buf[at..at + data.len()].copy_from_slice(data);
                }
                o if want(&o) => return o,
                _ => {}
            }
        }
        thread::sleep(Duration::from_millis(1));
    }
}

/// A volume of two chunks attached on fl-a at `epoch`, with every replica in the ISR.
fn volume(replicas: &[&str], epoch: u64) -> pb::Volume {
    let replicas: Vec<String> = replicas.iter().map(|s| s.to_string()).collect();
    pb::Volume {
        use_profile: pb::UseProfile::Unknown as i32,
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1,
            ..Default::default()
        }),
        id: "v".into(),
        size_bytes: 2 * CHUNK,
        chunk_bytes: CHUNK,
        replicas: replicas.len() as u32,
        min_isr: 1,
        epoch,
        target: "fl-a".into(),
        chunks: (0..2)
            .map(|_| pb::ChunkMeta {
                replicas: replicas.clone(),
                isr: replicas.clone(),
                isr_ver: 0,
                ..Default::default()
            })
            .collect(),
        ..Default::default()
    }
}

/// One node, its engine driven by hand, with a single-replica volume: direct reads, as the
/// ublk frontend performs them, planned by the engine and read from the store's device into
/// the caller's buffer.
#[test]
fn direct_reads_from_the_local_replica() {
    use flaminio_store::BlockDevice;

    let dir = std::env::temp_dir().join(format!("flaminio-direct-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[6; 32]).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        TokenKey::from_raw(signer.public_key().as_ref()).unwrap(),
        model.clone(),
        Timing::default(),
        None,
    );
    model.lock().unwrap().volume = Some(pb::Volume {
        use_profile: pb::UseProfile::Unknown as i32,
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1,
            ..Default::default()
        }),
        id: "v".into(),
        size_bytes: 2 * CHUNK,
        chunk_bytes: CHUNK,
        replicas: 1,
        min_isr: 1,
        epoch: 2,
        target: "fl-a".into(),
        chunks: (0..2)
            .map(|_| pb::ChunkMeta {
                replicas: vec!["fl-a".into()],
                isr: vec!["fl-a".into()],
                isr_ver: 0,
                ..Default::default()
            })
            .collect(),
        ..Default::default()
    });

    // Drives the engine until `want` returns a value, playing the ublk frontend for local
    // reads into `buf`.
    let mut buf = vec![0u8; 2 * MIB as usize];
    let run = |engine: &mut Engine<MemDevice>,
               buf: &mut Vec<u8>,
               want: &dyn Fn(&Output) -> bool|
     -> Output {
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            assert!(Instant::now() < deadline, "timed out");
            let _now = Instant::now();
            while let Ok(i) = rx.try_recv() {
                engine.handle(i);
            }
            engine.turn();
            for o in test_outputs(engine) {
                if let Output::LocalRead(lr) = &o {
                    serve_local_read(engine, buf, lr, false);
                    continue;
                }
                if want(&o) {
                    return o;
                }
            }
            thread::sleep(Duration::from_millis(1));
        }
    };

    engine.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(&signer, token(&signer, "v", 2, "fl-a")).unwrap(),
    });
    run(&mut engine, &mut buf, &|o| {
        matches!(o, Output::Attached { .. })
    });
    let off = CHUNK - MIB; // across the chunk boundary
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 1,
        io: Io::Write {
            offset: off,
            data: pattern(9, 2 * MIB).into(),
        },
    });
    let w = run(&mut engine, &mut buf, &|o| {
        matches!(o, Output::Done { op: 1, .. })
    });
    assert_eq!(
        w,
        Output::Done {
            generation: 1,
            op: 1,
            result: Ok(None),
            permit: None
        }
    );
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 2,
        io: Io::ReadDirect {
            offset: off,
            len: 2 * MIB,
        },
    });
    let r = run(&mut engine, &mut buf, &|o| {
        matches!(o, Output::Done { op: 2, .. })
    });
    assert_eq!(
        r,
        Output::Done {
            generation: 1,
            op: 2,
            result: Ok(None),
            permit: None
        },
        "data placed, not returned"
    );
    assert!(buf == pattern(9, 2 * MIB), "both pieces read into place");

    // The fast path: the same read, admitted at once and served without the queue.
    let fast_read = |engine: &mut Engine<MemDevice>, buf: &mut Vec<u8>| -> Option<bool> {
        let fast = engine.try_fast_read("v", 1, off, 2 * MIB)?;
        let pieces: Vec<(usize, usize)> = fast.pieces().collect();
        assert_eq!(pieces.len(), 2, "one piece per chunk");
        let mut ok = true;
        for (i, (at, n)) in pieces.into_iter().enumerate() {
            let piece = &mut buf[at..at + n];
            let plan = engine.plan_fast_read(&fast, i, piece).unwrap();
            let mut reads: Vec<(u64, &mut [u8])> = Vec::new();
            let mut rest: &mut [u8] = piece;
            let mut base = 0;
            for r in plan.reads() {
                let (_, tail) = rest.split_at_mut(r.buf_offset - base);
                let (this, tail) = tail.split_at_mut(r.len);
                reads.push((r.device_offset, this));
                rest = tail;
                base = r.buf_offset + r.len;
            }
            engine.device().read_many(&mut reads).unwrap();
            ok &= plan.verify(&buf[at..at + n]).is_ok();
            engine.finish_plan(plan);
        }
        Some(
            engine
                .finish_fast_read("v", 1, fast, ok)
                .map(|p| p.consume())
                .is_some(),
        )
    };
    let mut fast_buf = vec![0u8; 2 * MIB as usize];
    assert_eq!(fast_read(&mut engine, &mut fast_buf), Some(true));
    assert!(
        fast_buf == pattern(9, 2 * MIB),
        "the fast path reads the same data"
    );

    // A write in flight holds its blocks: an overlapping fast read is refused, and admitted
    // again once the write is done.
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 3,
        io: Io::Write {
            offset: off,
            data: pattern(10, 2 * MIB).into(),
        },
    });
    assert_eq!(
        fast_read(&mut engine, &mut fast_buf),
        None,
        "refused under a write"
    );
    run(&mut engine, &mut buf, &|o| {
        matches!(o, Output::Done { op: 3, .. })
    });
    assert_eq!(fast_read(&mut engine, &mut fast_buf), Some(true));
    assert!(
        fast_buf == pattern(10, 2 * MIB),
        "the write's data, after it completed"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// The request timeout of the hand-driven engines: a failed local read must be answered well
/// within it, not after it (docs/issues/5).
fn request_timeout() -> Duration {
    Duration::from_micros(Timing::default().request_timeout)
}

/// Writes `data` at 0 through `engine` as operation `op`, serving its local reads.
fn write_at_0(engine: &mut Engine<MemDevice>, rx: &mpsc::Receiver<Input>, op: u64, data: Vec<u8>) {
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op,
        io: Io::Write {
            offset: 0,
            data: data.into(),
        },
    });
    let mut serve =
        |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
    let done = drive(
        engine,
        rx,
        &mut [],
        &mut serve,
        &|o| matches!(o, Output::Done { op: o, .. } if *o == op),
    );
    assert!(
        matches!(
            done,
            Output::Done {
                result: Ok(None),
                ..
            }
        ),
        "{done:?}"
    );
}

/// Submits a direct read of `len` bytes at 0 as operation `op`.
fn read_direct_at_0(engine: &mut Engine<MemDevice>, op: u64, len: u64) {
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op,
        io: Io::ReadDirect { offset: 0, len },
    });
}

/// Attaches the volume on a hand-driven engine at `epoch`.
fn attach(
    engine: &mut Engine<MemDevice>,
    rx: &mpsc::Receiver<Input>,
    signer: &Ed25519KeyPair,
    epoch: u64,
) {
    engine.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(signer, token(signer, "v", epoch, "fl-a")).unwrap(),
    });
    let mut serve =
        |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
    drive(
        engine,
        rx,
        &mut [],
        &mut serve,
        &|o| matches!(o, Output::Attached { epoch: e, .. } if *e == epoch),
    );
}

/// Reports a local read as failed, as the frontend does when its device read fails.
fn fail_local_read(
    engine: &mut Engine<MemDevice>,
    _: &mut [u8],
    lr: flaminio_node::engine::LocalRead,
) {
    engine.local_read_done(&lr, None, false);
}

/// A failed local read on a single-replica volume ends at once, with an error (docs/issues/5), not
/// after the request timeout, and the local replica stays in the ISR.
#[test]
fn a_failed_local_read_on_the_only_replica_fails_at_once() {
    use flaminio_node::engine::IoError;

    let dir = std::env::temp_dir().join(format!("flaminio-failed-only-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        model.clone(),
        Timing::default(),
        None,
    );
    model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));
    attach(&mut engine, &rx, &signer, 2);
    write_at_0(&mut engine, &rx, 1, pattern(1, 64 << 10));

    let t = Instant::now();
    read_direct_at_0(&mut engine, 2, 64 << 10);
    let mut buf = vec![0u8; 64 << 10];
    let done = drive(&mut engine, &rx, &mut buf, &mut fail_local_read, &|o| {
        matches!(o, Output::Done { op: 2, .. })
    });
    assert!(
        t.elapsed() < request_timeout() / 2,
        "took {:?}",
        t.elapsed()
    );
    assert!(
        matches!(
            done,
            Output::Done {
                result: Err(IoError::Unreadable),
                ..
            }
        ),
        "{done:?}"
    );
    assert_eq!(isr(&model), vec![vec!["fl-a".to_string()]; 2]);
    let _ = std::fs::remove_dir_all(&dir);
}

/// A failed local read on a replicated volume is read from the other replica at once
/// (docs/issues/5), and the local replica stays in the ISR.
#[test]
fn a_failed_local_read_is_read_from_the_other_replica() {
    let dir = std::env::temp_dir().join(format!("flaminio-failed-two-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[8; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let _b = start_node("fl-b", &ids["fl-b"], key.clone(), model.clone());
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        model.clone(),
        Timing::default(),
        None,
    );
    let deadline = Instant::now() + Duration::from_secs(10);
    while !model.lock().unwrap().nodes.contains_key("fl-b") {
        assert!(Instant::now() < deadline, "fl-b did not register");
        thread::sleep(Duration::from_millis(10));
    }
    model.lock().unwrap().volume = Some(volume(&["fl-a", "fl-b"], 2));
    attach(&mut engine, &rx, &signer, 2);
    write_at_0(&mut engine, &rx, 1, pattern(2, 64 << 10));

    let t = Instant::now();
    read_direct_at_0(&mut engine, 2, 64 << 10);
    // The failed local read leaves the buffer alone: what is there came from fl-b.
    let mut buf = vec![0u8; 64 << 10];
    let done = drive(&mut engine, &rx, &mut buf, &mut fail_local_read, &|o| {
        matches!(o, Output::Done { op: 2, .. })
    });
    assert!(
        t.elapsed() < request_timeout() / 2,
        "took {:?}",
        t.elapsed()
    );
    assert!(
        matches!(
            done,
            Output::Done {
                result: Ok(None),
                ..
            }
        ),
        "{done:?}"
    );
    assert!(buf == pattern(2, 64 << 10), "fl-b's data");
    let both = vec!["fl-a".to_string(), "fl-b".to_string()];
    assert_eq!(isr(&model), vec![both; 2]);
    let _ = std::fs::remove_dir_all(&dir);
}

/// A failed local read reported after its target was deposed and replaced is ignored, even
/// when the new target's read in flight has the same session and request numbers: that read
/// completes, from one local read, well within the request timeout (docs/issues/5). Requests are
/// numbered from 1 by each target, so the old target sends a few more before its read, and the
/// new one reads until its read gets the same number.
#[test]
fn a_stale_failed_local_read_leaves_the_new_target_alone() {
    let dir = std::env::temp_dir().join(format!("flaminio-failed-stale-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[9; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        model.clone(),
        Timing::default(),
        None,
    );
    model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));

    // A direct read whose local read is held back.
    let held = |engine: &mut Engine<MemDevice>, op: u64| {
        read_direct_at_0(engine, op, 64 << 10);
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            assert!(Instant::now() < deadline, "no local read for op {op}");
            for o in pump(engine, &rx) {
                if let Output::LocalRead(lr) = o {
                    assert_eq!(lr.op, op);
                    return lr;
                }
            }
            thread::sleep(Duration::from_millis(1));
        }
    };
    attach(&mut engine, &rx, &signer, 2);
    for op in 10..16 {
        write_at_0(&mut engine, &rx, op, pattern(3, 64 << 10));
    }
    let stale = held(&mut engine, 2);
    let (_, _, req) = engine.local_read_ids(&stale).unwrap();

    // A newer epoch deposes the target, which the engine drops without purging its local
    // reads; then the volume is attached again here.
    model.lock().unwrap().volume.as_mut().unwrap().epoch = 3;
    let mut serve =
        |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
    drive(&mut engine, &rx, &mut [], &mut serve, &|o| {
        matches!(o, Output::Deposed { .. })
    });
    attach(&mut engine, &rx, &signer, 3);
    write_at_0(&mut engine, &rx, 3, pattern(4, 64 << 10));
    let mut buf = vec![0u8; 64 << 10];
    let mut op = 100;
    let fresh = loop {
        let lr = held(&mut engine, op);
        let (epoch, _, r) = engine.local_read_ids(&lr).unwrap();
        assert_eq!(epoch, 3, "the new target's epoch");
        assert!(r <= req, "request {r} went past the stale one, {req}");
        if r == req {
            break lr;
        }
        serve_local_read(&mut engine, &mut buf, &lr, false);
        let mut serve =
            |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
        drive(
            &mut engine,
            &rx,
            &mut buf,
            &mut serve,
            &|o| matches!(o, Output::Done { op: o, .. } if *o == op),
        );
        op += 1;
    };
    let fresh_op = op;

    let t = Instant::now();
    engine.local_read_done(&stale, None, false);
    buf.fill(0);
    serve_local_read(&mut engine, &mut buf, &fresh, false);
    let mut again = 0;
    let mut count = |e: &mut Engine<MemDevice>, b: &mut [u8], lr| {
        again += 1;
        serve_local_read(e, b, &lr, false);
    };
    let done = drive(
        &mut engine,
        &rx,
        &mut buf,
        &mut count,
        &|o| matches!(o, Output::Done { op: o, .. } if *o == fresh_op),
    );
    assert!(
        t.elapsed() < request_timeout() / 2,
        "took {:?}",
        t.elapsed()
    );
    assert!(
        matches!(
            done,
            Output::Done {
                result: Ok(None),
                ..
            }
        ),
        "{done:?}"
    );
    assert_eq!(again, 0, "the read was not sent again");
    assert!(buf == pattern(4, 64 << 10), "the new target's data");
    let _ = std::fs::remove_dir_all(&dir);
}

/// A local read that fails because a newer target fenced the replica meanwhile is answered
/// `Stale`, which deposes the target, rather than sent to another member or ended as
/// unreadable (docs/issues/5). fl-b becomes the volume's target at epoch 3 and fences fl-a's
/// replica while fl-a's target, at epoch 2, has a local read in flight. fl-a's target neither
/// heartbeats nor refreshes during the test, so the failed read is what tells it.
#[test]
fn a_local_read_failed_by_a_fence_deposes_the_target() {
    use flaminio_node::engine::IoError;

    let dir = std::env::temp_dir().join(format!("flaminio-failed-fenced-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[10; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key.clone(),
        model.clone(),
        quiet(),
        None,
    );
    let b = start_node("fl-b", &ids["fl-b"], key, model.clone());
    let deadline = Instant::now() + Duration::from_secs(10);
    while model.lock().unwrap().nodes.len() < 2 {
        assert!(Instant::now() < deadline, "nodes did not register");
        pump(&mut engine, &rx);
        thread::sleep(Duration::from_millis(10));
    }
    model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));
    attach(&mut engine, &rx, &signer, 2);
    write_at_0(&mut engine, &rx, 1, pattern(5, 64 << 10));
    read_direct_at_0(&mut engine, 2, 64 << 10);
    let held = loop {
        let o = pump(&mut engine, &rx);
        if let Some(lr) = o.into_iter().find_map(|o| match o {
            Output::LocalRead(lr) => Some(lr),
            _ => None,
        }) {
            break lr;
        }
        thread::sleep(Duration::from_millis(1));
    };

    // fl-b attaches at epoch 3 and fences fl-a's replica, which fl-a's engine serves.
    {
        let mut m = model.lock().unwrap();
        let v = m.volume.as_mut().unwrap();
        v.epoch = 3;
        v.target = "fl-b".into();
    }
    b.inputs
        .send(Input::Attach {
            kind: Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: proof(&signer, token(&signer, "v", 3, "fl-b")).unwrap(),
        })
        .unwrap();
    // Attached comes as fl-b's target starts; a read through it completes only once its Hello
    // has fenced fl-a's replica.
    let deadline = Instant::now() + Duration::from_secs(20);
    let mut attached = false;
    loop {
        assert!(
            Instant::now() < deadline,
            "fl-b did not read from fl-a's replica"
        );
        pump(&mut engine, &rx);
        match b.outputs.try_recv() {
            Ok(Output::Attached { epoch: 3, .. }) => {
                attached = true;
                b.inputs
                    .send(Input::Io {
                        generation: 1,
                        volume: "v".into(),
                        op: 50,
                        io: Io::Read {
                            offset: 0,
                            len: 4096,
                        },
                    })
                    .unwrap();
            }
            Ok(Output::Done { op: 50, result, .. }) => {
                assert!(attached);
                assert_eq!(result.unwrap(), Some(pattern(5, 4096)));
                break;
            }
            _ => thread::sleep(Duration::from_millis(1)),
        }
    }

    // The store refuses to plan a read at epoch 2 now, so the frontend reports it failed.
    engine.local_read_done(&held, None, false);
    let (mut done, mut deposed) = (None, false);
    let deadline = Instant::now() + Duration::from_secs(20);
    while done.is_none() || !deposed {
        assert!(
            Instant::now() < deadline,
            "done {done:?}, deposed {deposed}"
        );
        for o in pump(&mut engine, &rx) {
            match o {
                Output::Done { op: 2, result, .. } => done = Some(result),
                Output::Deposed { .. } => deposed = true,
                _ => {}
            }
        }
        thread::sleep(Duration::from_millis(1));
    }
    assert!(matches!(done, Some(Err(IoError::Deposed))), "{done:?}");
    let _ = std::fs::remove_dir_all(&dir);
}

/// An attach dropped before the metadata service answered (its frontend gave up waiting) must
/// leave nothing behind: its late answers, data or failures, neither start a target nor touch a
/// new attach of the volume (docs/issues/6, S3). The metadata answers wait in the engine's input
/// channel until the test hands them over, so they can come late, or be swapped for failures.
enum Late {
    /// Hand the answers over after the detach, then attach again.
    Ignored,
    /// Attach again at a newer epoch first, then hand all the answers over.
    BeforeNewAttach,
    /// As `BeforeNewAttach`, with the dropped attach's answers turned into failures.
    FailedBeforeNewAttach,
}

fn dropped_attach(late: Late) {
    use flaminio_node::engine::IoError;

    let dir = std::env::temp_dir().join(format!(
        "flaminio-dropped-attach-{}-{}",
        std::process::id(),
        match late {
            Late::Ignored => 0,
            Late::BeforeNewAttach => 1,
            Late::FailedBeforeNewAttach => 2,
        }
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[11; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        model.clone(),
        Timing::default(),
        None,
    );
    model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));
    let attach_input = |epoch| Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(&signer, token(&signer, "v", epoch, "fl-a")).unwrap(),
    };
    // Hands every waiting input to the engine, after `edit`, and returns its outputs.
    let deliver = |engine: &mut Engine<MemDevice>, edit: &dyn Fn(&mut Vec<Input>)| {
        let mut inputs: Vec<Input> = rx.try_iter().collect();
        edit(&mut inputs);
        let _now = Instant::now();
        for i in inputs {
            engine.handle(i);
        }
        engine.turn();
        test_outputs(engine)
    };
    let attached = |outs: &[Output]| -> Vec<u64> {
        outs.iter()
            .filter_map(|o| match o {
                Output::Attached { epoch, .. } => Some(*epoch),
                _ => None,
            })
            .collect()
    };
    let failed = |outs: &[Output]| {
        outs.iter()
            .any(|o| matches!(o, Output::AttachFailed { .. }))
    };

    // The attach's metadata calls are answered into the channel at once, at epoch 2.
    engine.handle(attach_input(2));
    engine.handle(Input::Detach {
        generation: 1,
        volume: "v".into(),
    });
    match late {
        Late::Ignored => {
            let outs = deliver(&mut engine, &|_| {});
            assert!(attached(&outs).is_empty() && !failed(&outs), "{outs:?}");
            engine.handle(Input::Io {
                generation: 1,
                volume: "v".into(),
                op: 1,
                io: Io::Read {
                    offset: 0,
                    len: 4096,
                },
            });
            let outs = test_outputs(&mut engine);
            assert!(
                outs.iter().any(|o| matches!(
                    o,
                    Output::Done {
                        generation: _,
                        op: 1,
                        result: Err(IoError::NotAttached),
                        permit: None
                    }
                )),
                "no target: {outs:?}"
            );
            engine.handle(attach_input(2));
            let mut outs = deliver(&mut engine, &|_| {});
            let deadline = Instant::now() + Duration::from_secs(5);
            while attached(&outs).is_empty() && Instant::now() < deadline {
                outs.extend(deliver(&mut engine, &|_| {}));
                thread::sleep(Duration::from_millis(1));
            }
            assert_eq!(attached(&outs), [2], "{outs:?}");
        }
        Late::BeforeNewAttach | Late::FailedBeforeNewAttach => {
            model.lock().unwrap().volume.as_mut().unwrap().epoch = 3;
            engine.handle(attach_input(3));
            let fail = matches!(late, Late::FailedBeforeNewAttach);
            // The dropped attach's answers come first in the channel: the first GetVolume and
            // the first ListNodes (the engine's own RegisterNode comes before them).
            let mut outs = deliver(&mut engine, &|inputs| {
                if !fail {
                    return;
                }
                let mut seen = (false, false);
                for i in inputs.iter_mut() {
                    let Input::Meta { answer, .. } = i else {
                        continue;
                    };
                    let first = match answer {
                        Answer::GetVolume(_) => !std::mem::replace(&mut seen.0, true),
                        Answer::ListNodes(_) => !std::mem::replace(&mut seen.1, true),
                        _ => false,
                    };
                    if first {
                        *answer = Answer::Failed {
                            code: flaminio_metaclient::Code::Unavailable,
                            message: "the dropped attach's call".into(),
                        };
                    }
                }
                assert_eq!(seen, (true, true));
            });
            let deadline = Instant::now() + Duration::from_secs(5);
            while attached(&outs).is_empty() && Instant::now() < deadline {
                outs.extend(deliver(&mut engine, &|_| {}));
                thread::sleep(Duration::from_millis(1));
            }
            assert_eq!(attached(&outs), [3], "{outs:?}");
            assert!(!failed(&outs), "{outs:?}");
        }
    }
    let _ = std::fs::remove_dir_all(&dir);
}

/// An attach of a volume the metadata service does not have fails at once, rather than waiting
/// for an answer that will not come.
#[test]
fn an_attach_of_an_unknown_volume_fails_at_once() {
    let dir = std::env::temp_dir().join(format!("flaminio-unknown-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[12; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven("fl-a", &ids["fl-a"], key, model, Timing::default(), None);
    engine.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(&signer, token(&signer, "v", 2, "fl-a")).unwrap(),
    });
    let t = Instant::now();
    let mut serve =
        |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
    let out = drive(&mut engine, &rx, &mut [], &mut serve, &|o| {
        matches!(o, Output::Attached { .. } | Output::AttachFailed { .. })
    });
    assert!(matches!(out, Output::AttachFailed { .. }), "{out:?}");
    assert!(
        t.elapsed() < Duration::from_secs(1),
        "took {:?}",
        t.elapsed()
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn late_answers_to_a_dropped_attach_start_no_target() {
    dropped_attach(Late::Ignored);
}

#[test]
fn late_answers_to_a_dropped_attach_leave_a_new_attach_alone() {
    dropped_attach(Late::BeforeNewAttach);
}

#[test]
fn late_failures_of_a_dropped_attach_leave_a_new_attach_alone() {
    dropped_attach(Late::FailedBeforeNewAttach);
}

/// A registration the metadata service refuses (contended, or unreachable at start) is sent
/// again, heartbeats or not, and so is one the service lost (docs/issues/7): the node does not stay
/// unregistered, and never live, until a restart.
#[test]
fn a_refused_or_lost_registration_is_sent_again() {
    let dir = std::env::temp_dir().join(format!("flaminio-register-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model {
        refuse_registrations: 2,
        ..Model::default()
    }));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[13; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        model.clone(),
        Timing::default(),
        Some(Duration::from_millis(20)),
    );
    let registered = |engine: &mut Engine<MemDevice>| {
        let deadline = Instant::now() + Duration::from_secs(15);
        while !model.lock().unwrap().stores.contains_key("fl-a") {
            assert!(Instant::now() < deadline, "fl-a never registered");
            pump(engine, &rx);
            thread::sleep(Duration::from_millis(5));
        }
    };
    registered(&mut engine);
    assert_eq!(model.lock().unwrap().refuse_registrations, 0);
    // The service loses the record: the next heartbeat gets NotFound, and the node registers again.
    model.lock().unwrap().nodes.clear();
    registered(&mut engine);
    let _ = std::fs::remove_dir_all(&dir);
}

/// Each heartbeat reports the store's capacity and use as they are then.
#[test]
fn heartbeat_carries_capacity() {
    let dir = std::env::temp_dir().join(format!("flaminio-capacity-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let model = Arc::new(Mutex::new(Model::default()));
    let signer = Ed25519KeyPair::from_seed_unchecked(&[14; 32]).unwrap();
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        TokenKey::from_raw(signer.public_key().as_ref()).unwrap(),
        model.clone(),
        Timing::default(),
        Some(Duration::from_millis(20)),
    );
    // The report of a heartbeat sent from now on.
    let report = |engine: &mut Engine<MemDevice>| {
        model.lock().unwrap().heartbeats.clear();
        let deadline = Instant::now() + Duration::from_secs(15);
        loop {
            assert!(Instant::now() < deadline, "no heartbeat");
            pump(engine, &rx);
            if let Some(h) = model.lock().unwrap().heartbeats.get("fl-a") {
                return h.capacity.expect("no report");
            }
            thread::sleep(Duration::from_millis(5));
        }
    };
    // What a 256 MiB device with a 16 MiB journal holds: clusters of 64 KiB, the fewest slots.
    let empty = pb::CapacityReport {
        data_bytes: 3775 << 16,
        used_bytes: 0,
        quarantined_bytes: 0,
        slots: 64,
        slots_used: 0,
    };
    assert_eq!(report(&mut engine), empty);

    model.lock().unwrap().volume = Some(volume(&["fl-a"], 2));
    attach(&mut engine, &rx, &signer, 2);
    // The attach creates the copies of both chunks, empty.
    let attached = pb::CapacityReport {
        slots_used: 2,
        ..empty
    };
    assert_eq!(report(&mut engine), attached);
    write_at_0(&mut engine, &rx, 1, pattern(1, MIB));
    assert_eq!(
        report(&mut engine),
        pb::CapacityReport {
            used_bytes: MIB,
            ..attached
        }
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// A single-node engine whose local replica's commits stay in flight until the test lands
/// them: writes are acknowledged only once durable, the next group waits for the commit, and
/// reads go on meanwhile.
#[test]
fn commits_in_flight_hold_writes_but_not_reads() {
    use flaminio_node::engine::LocalRead;
    use flaminio_store::{BlockDevice, DeferredDevice};

    let dir = std::env::temp_dir().join(format!("flaminio-async-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let files = &ids["fl-a"];
    let model = Arc::new(Mutex::new(Model::default()));
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    let addr = listener.local_addr().unwrap();
    let (tx, rx) = mpsc::channel::<Input>();
    let sink_tx = Mutex::new(tx.clone());
    let signer = Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap();
    let clock = clock();
    let net = test_net(
        clock.clone(),
        "fl-a",
        files,
        listener,
        TokenKey::from_raw(signer.public_key().as_ref()).unwrap(),
        Arc::new(move |e| {
            let _ = sink_tx.lock().unwrap().send(Input::Net(e));
        }),
    );
    let cfg = EngineConfig {
        node: "fl-a".into(),
        address: addr.to_string(),
        timing: quiet(),
        max_io: 64,
        heartbeat: None,
        max_maintenance: 0,
        latency: None,
    };
    let meta = Box::new(FakeMeta {
        node: "fl-a".into(),
        model: model.clone(),
        inbox: tx.clone(),
    });
    let dev = store().into_device();
    let deferred = Store::open(DeferredDevice::new(dev), StoreConfig::default()).unwrap();
    let mut engine =
        Engine::new(cfg, ReplicaService::new(deferred), net, meta, clock, NONCE).unwrap();
    engine.set_async_commits(true);
    // Count/time gather for the paths below; the byte-floor section turns this back on.
    engine.set_commit_target_bytes(0);
    model.lock().unwrap().volume = Some(pb::Volume {
        use_profile: pb::UseProfile::Unknown as i32,
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1,
            ..Default::default()
        }),
        id: "v".into(),
        size_bytes: 4 * CHUNK,
        chunk_bytes: CHUNK,
        replicas: 1,
        min_isr: 1,
        epoch: 2,
        target: "fl-a".into(),
        chunks: (0..4)
            .map(|_| pb::ChunkMeta {
                replicas: vec!["fl-a".into()],
                isr: vec!["fl-a".into()],
                isr_ver: 0,
                ..Default::default()
            })
            .collect(),
        ..Default::default()
    });

    // Drives the engine for `turns` turns (or until `want` matches), playing the frontend for
    // local reads into `buf`. Returns the outputs that matched.
    let mut buf = vec![0u8; MIB as usize];
    let run = |engine: &mut Engine<DeferredDevice>,
               buf: &mut Vec<u8>,
               turns: usize,
               want: &dyn Fn(&Output) -> bool|
     -> Vec<Output> {
        let mut got = Vec::new();
        for _ in 0..turns {
            let _now = Instant::now();
            while let Ok(i) = rx.try_recv() {
                engine.handle(i);
            }
            engine.turn();
            for o in test_outputs(engine) {
                if let Output::LocalRead(lr) = &o {
                    let lr: LocalRead = lr.clone();
                    let piece = &mut buf[lr.at..lr.at + lr.len];
                    let plan = engine.plan_local_read(&lr, piece).unwrap();
                    for r in plan.reads() {
                        let (o, n) = (r.buf_offset, r.len);
                        engine
                            .device()
                            .read_at(r.device_offset, &mut piece[o..o + n])
                            .unwrap();
                    }
                    let ok = plan.verify(&buf[lr.at..lr.at + lr.len]).is_ok();
                    engine.local_read_done(&lr, Some(plan), ok);
                    continue;
                }
                if want(&o) {
                    got.push(o);
                }
            }
            if !got.is_empty() && turns > 1000 {
                break;
            }
            thread::sleep(Duration::from_millis(1));
        }
        got
    };
    let until = 20_000; // turns: a ceiling, the loop stops at the first match
    let io = |engine: &mut Engine<DeferredDevice>, op: u64, io: Io| {
        engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op,
            io,
        });
    };
    let done = |op: u64| move |o: &Output| matches!(o, Output::Done { op: d, .. } if *d == op);

    engine.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "v".into(),
        proof: proof(&signer, token(&signer, "v", 2, "fl-a")).unwrap(),
    });
    run(&mut engine, &mut buf, until, &|o| {
        matches!(o, Output::Attached { .. })
    });

    io(
        &mut engine,
        1,
        Io::Write {
            offset: 0,
            data: pattern(1, 64 * 1024).into(),
        },
    );
    assert!(
        run(&mut engine, &mut buf, 50, &done(1)).is_empty(),
        "not durable yet"
    );
    assert!(engine.device().in_flight());
    // The next write waits for the commit in flight; a read of other blocks does not.
    io(
        &mut engine,
        2,
        Io::Write {
            offset: MIB,
            data: pattern(2, 64 * 1024).into(),
        },
    );
    io(
        &mut engine,
        3,
        Io::ReadDirect {
            offset: CHUNK,
            len: 64 * 1024,
        },
    );
    let r = run(&mut engine, &mut buf, until, &done(3));
    assert_eq!(
        r,
        vec![Output::Done {
            generation: 1,
            op: 3,
            result: Ok(None),
            permit: None
        }]
    );
    assert!(buf[..64 * 1024].iter().all(|&b| b == 0), "never written");
    assert!(run(&mut engine, &mut buf, 20, &done(2)).is_empty());

    engine.device().complete();
    let w = run(&mut engine, &mut buf, until, &done(1));
    assert_eq!(
        w,
        vec![Output::Done {
            generation: 1,
            op: 1,
            result: Ok(None),
            permit: None
        }]
    );
    // Then the second write's commit starts.
    assert!(run(&mut engine, &mut buf, 20, &done(2)).is_empty());
    assert!(engine.device().in_flight());
    engine.device().complete();
    assert_eq!(run(&mut engine, &mut buf, until, &done(2)).len(), 1);

    for (op, offset, seed) in [(4, 0, 1), (5, MIB, 2)] {
        io(
            &mut engine,
            op,
            Io::ReadDirect {
                offset,
                len: 64 * 1024,
            },
        );
        assert_eq!(run(&mut engine, &mut buf, until, &done(op)).len(), 1);
        assert!(
            buf[..64 * 1024] == pattern(seed, 64 * 1024),
            "write {seed} reads back"
        );
    }
    let cluster = 64 * 1024;
    let at = |i: u64| 2 * MIB + i * cluster;
    let write = |engine: &mut Engine<DeferredDevice>, op: u64, i: u64| {
        engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op,
            io: Io::Write {
                offset: at(i),
                data: pattern(op as u8, cluster).into(),
            },
        });
    };
    let acked = |engine: &mut Engine<DeferredDevice>,
                 buf: &mut Vec<u8>,
                 ops: std::ops::RangeInclusive<u64>| {
        let mut acked = Vec::new();
        while acked.len() < ops.clone().count() {
            let got = run(
                engine,
                buf,
                until,
                &|o| matches!(o, Output::Done { op, .. } if ops.contains(op)),
            );
            // Nothing in `until` turns: fail here, instead of waiting forever for a commit that
            // never landed.
            assert!(
                !got.is_empty(),
                "writes {ops:?}: only {acked:?} acknowledged; {} commits in flight, {} writes pending",
                engine.device().commits_in_flight(),
                engine.device().pending_writes()
            );
            acked.extend(got.iter().filter_map(|o| match o {
                Output::Done { op, .. } => Some(*op),
                _ => None,
            }));
        }
    };

    // Gathering: after a commit of two writes, with nothing staged, the next commit waits for
    // two writes before it starts. Count/time only (byte floor off).
    engine.set_commit_target_bytes(0);
    engine.set_commit_gather(Duration::from_secs(10));
    write(&mut engine, 10, 0);
    write(&mut engine, 11, 1);
    run(&mut engine, &mut buf, 5, &done(10));
    assert_eq!(
        engine.device().pending_writes(),
        3,
        "two writes and their batch"
    );
    engine.device().complete();
    acked(&mut engine, &mut buf, 10..=11);
    write(&mut engine, 12, 2);
    run(&mut engine, &mut buf, 20, &done(12));
    assert!(!engine.device().in_flight(), "waiting for a second write");
    write(&mut engine, 13, 3);
    run(&mut engine, &mut buf, 5, &done(12));
    assert_eq!(engine.device().pending_writes(), 3, "both in one group");
    // From here, waits end after 5 ms (the wait this completion starts included).
    engine.set_commit_gather(Duration::from_millis(5));
    engine.device().complete();
    acked(&mut engine, &mut buf, 12..=13);
    write(&mut engine, 14, 4);
    run(&mut engine, &mut buf, 30, &done(14));
    assert_eq!(
        engine.device().pending_writes(),
        2,
        "started alone after 5 ms"
    );

    // Staging: writes that arrive while a commit is in flight are staged behind it. Their data
    // goes at once; when it lands, their commit is only their journal batch.
    write(&mut engine, 15, 5);
    write(&mut engine, 16, 6);
    run(&mut engine, &mut buf, 5, &done(15));
    assert_eq!(
        engine.device().pending_writes(),
        2,
        "still the commit of write 14"
    );
    assert_eq!(
        engine.device().commits_in_flight(),
        1,
        "staged group waits for the landing (pipelined commits off)"
    );
    engine.device().complete();
    assert_eq!(run(&mut engine, &mut buf, until, &done(14)).len(), 1);
    run(&mut engine, &mut buf, 5, &done(15));
    assert!(
        engine.device().in_flight(),
        "the staged group's commit started when the first landed"
    );
    assert_eq!(engine.device().pending_writes(), 1, "their batch only");
    engine.device().complete();
    acked(&mut engine, &mut buf, 15..=16);
    for (op, i) in [(15, 5), (16, 6)] {
        io(
            &mut engine,
            100 + op,
            Io::ReadDirect {
                offset: at(i),
                len: cluster,
            },
        );
        assert_eq!(run(&mut engine, &mut buf, until, &done(100 + op)).len(), 1);
        assert!(
            buf[..cluster as usize] == pattern(op as u8, cluster),
            "write {op} reads back"
        );
    }

    // Holding (docs/issues/10): after a commit of four 1 MiB whole-cluster writes, the next group
    // waits for the writes outstanding at the landing, four, not for its window (10 s here) nor for
    // 8 MiB. Their data goes to the disk as each is staged, with nothing in flight.
    engine.set_commit_target_bytes(8 << 20);
    engine.set_commit_gather(Duration::from_secs(10));
    let write_mib = |engine: &mut Engine<DeferredDevice>, op: u64, i: u64| {
        engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op,
            io: Io::Write {
                offset: i * MIB,
                data: pattern(op as u8, MIB).into(),
            },
        });
    };
    for (op, i) in [(20u64, 0u64), (21, 1), (22, 2), (23, 3)] {
        write_mib(&mut engine, op, i);
    }
    run(&mut engine, &mut buf, 5, &done(20));
    assert!(engine.device().in_flight());
    engine.device().complete();
    acked(&mut engine, &mut buf, 20..=23);
    for (op, i) in [(24u64, 0u64), (25, 1), (26, 2), (27, 3)] {
        write_mib(&mut engine, op, i);
    }
    run(&mut engine, &mut buf, 20, &done(24));
    assert!(
        engine.device().in_flight(),
        "count rule: the four writes outstanding at the landing are back"
    );
    assert_eq!(
        engine.device().pending_writes(),
        1,
        "their batch only: their data was written as each was staged"
    );
    engine.device().complete();
    acked(&mut engine, &mut buf, 24..=27);

    // The 8 MiB rule on its own: eight 1 MiB writes staged behind a commit in flight start at
    // its landing, without waiting for the landed commit's writes to come back.
    for (op, i) in [(28u64, 4u64), (29, 5), (30, 6), (31, 7)] {
        write_mib(&mut engine, op, i);
    }
    run(&mut engine, &mut buf, 20, &done(28));
    assert!(engine.device().in_flight(), "four, by the count rule");
    for op in 32u64..40 {
        write_mib(&mut engine, op, op - 24);
    }
    run(&mut engine, &mut buf, 5, &done(28));
    assert_eq!(
        engine.device().commits_in_flight(),
        1,
        "the eight are staged behind it"
    );
    // Arm the next gather with a short window before these commits land.
    engine.set_commit_gather(Duration::from_millis(5));
    engine.device().complete();
    acked(&mut engine, &mut buf, 28..=31);
    run(&mut engine, &mut buf, 1, &done(32));
    assert!(
        engine.device().in_flight(),
        "8 MiB staged: their commit started at the landing"
    );
    assert_eq!(engine.device().pending_writes(), 1, "their batch only");
    engine.device().complete();
    acked(&mut engine, &mut buf, 32..=39);

    // 4K path: byte floor does not hold the commit for 8 MiB; the gather window ends it.
    engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 40,
        io: Io::Write {
            offset: 0,
            data: pattern(40, 4096).into(),
        },
    });
    run(&mut engine, &mut buf, 30, &done(40));
    assert!(
        engine.device().in_flight(),
        "4K started alone after the gather window, without waiting for 8 MiB"
    );
    engine.device().complete();
    acked(&mut engine, &mut buf, 40..=40);

    engine.set_async_commits(false);
    std::fs::remove_dir_all(&dir).unwrap();
}

/// A token of a volume created at first epoch `first` (version 2: docs/issues/30), as the
/// metadata service signs it.
fn token_first(key: &Ed25519KeyPair, volume: &str, epoch: u64, node: &str, first: u64) -> Vec<u8> {
    let mut b = token(key, volume, epoch, node);
    b.truncate(b.len() - 64 - 8);
    b[4] = 2;
    b.extend_from_slice(&first.to_be_bytes());
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

/// Volume "v" of `chunks` chunks on `replicas`, every replica in the ISR, attached on `target`.
fn volume_on(chunks: u64, replicas: &[&str], target: &str, epoch: u64) -> pb::Volume {
    pb::Volume {
        size_bytes: chunks * CHUNK,
        target: target.into(),
        chunks: (0..chunks)
            .map(|_| pb::ChunkMeta {
                replicas: replicas.iter().map(|s| s.to_string()).collect(),
                isr: replicas.iter().map(|s| s.to_string()).collect(),
                isr_ver: 0,
                ..Default::default()
            })
            .collect(),
        ..volume(replicas, epoch)
    }
}

/// Waits for `node`'s answer to an attach: its epoch, or why it failed.
fn attach_result(node: &Node, signer: &Ed25519KeyPair, token: Vec<u8>) -> Result<u64, String> {
    node.inputs
        .send(Input::Attach {
            kind: Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: proof(signer, token)?,
        })
        .unwrap();
    match node.wait("attach", |o| {
        matches!(o, Output::Attached { .. } | Output::AttachFailed { .. })
    }) {
        Output::Attached { epoch, .. } => Ok(epoch),
        Output::AttachFailed { why, .. } => Err(why),
        _ => unreachable!(),
    }
}

/// Registers the two nodes with the model.
fn both_registered(model: &Arc<Mutex<Model>>) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while model.lock().unwrap().nodes.len() < 2 {
        assert!(Instant::now() < deadline, "nodes did not register");
        thread::sleep(Duration::from_millis(10));
    }
}

/// A volume deleted and created again with the same name, at first epoch 1000, while fl-a and
/// fl-b keep the earlier volume's replicas (nothing deleted them): it neither adopts their data
/// nor is deposed by their fences, and the earlier volume's token is refused, at the attach and
/// by fl-b (docs/issues/30, S5 to S7).
#[test]
fn a_volume_created_again_neither_adopts_nor_is_deposed() {
    let dir = std::env::temp_dir().join(format!("flaminio-again-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[13; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node("fl-a", &ids["fl-a"], key.clone(), model.clone());
    let b = start_node("fl-b", &ids["fl-b"], key.clone(), model.clone());
    both_registered(&model);

    // The earlier volume, from before first epochs: epoch 2, a version 1 token.
    model.lock().unwrap().volume = Some(volume_on(2, &["fl-a", "fl-b"], "fl-a", 2));
    let old = token(&signer, "v", 2, "fl-a");
    assert_eq!(attach_result(&a, &signer, old.clone()), Ok(2));
    for (op, off) in [(1, 0), (2, CHUNK)] {
        a.io(
            op,
            Io::Write {
                offset: off,
                data: pattern(1, 64 << 10).into(),
            },
        );
    }
    assert!(b.inspect(0, 64 << 10) == pattern(1, 64 << 10));
    a.inputs
        .send(Input::Detach {
            generation: 1,
            volume: "v".into(),
        })
        .unwrap();
    a.wait("detach", |o| matches!(o, Output::Detached { .. }));

    // Deleted and created again at first epoch 1000; attached at 1001. (A new geometry is
    // dropped as well: the replica service's tests.)
    model.lock().unwrap().volume = Some(pb::Volume {
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1000,
            ..Default::default()
        }),
        ..volume_on(2, &["fl-a", "fl-b"], "fl-a", 1001)
    });
    let why = attach_result(&a, &signer, old.clone()).unwrap_err();
    assert!(why.starts_with("epoch: "), "{why}");
    for (what, tok) in [
        (
            "another volume's",
            token_first(&signer, "w", 1001, "fl-a", 1000),
        ),
        (
            "another node's",
            token_first(&signer, "v", 1001, "fl-b", 1000),
        ),
        ("no", Vec::new()),
    ] {
        assert!(
            attach_result(&a, &signer, tok).is_err(),
            "{what} token accepted"
        );
    }
    let new = token_first(&signer, "v", 1001, "fl-a", 1000);
    // A token that does not decode: the right one with an unknown version.
    let mut garbled = new.clone();
    garbled[4] = 9;
    let why = attach_result(&a, &signer, garbled).unwrap_err();
    assert!(why.contains("invalid capability token"), "{why}");
    assert_eq!(attach_result(&a, &signer, new), Ok(1001));
    for (op, off) in [(10, 0), (11, CHUNK)] {
        let got = a
            .io(
                op,
                Io::Read {
                    offset: off,
                    len: 64 << 10,
                },
            )
            .unwrap();
        assert!(got == vec![0; 64 << 10], "the old data at {off} is gone");
    }
    a.io(
        12,
        Io::Write {
            offset: 0,
            data: pattern(2, 64 << 10).into(),
        },
    );
    let got = a
        .io(
            13,
            Io::Read {
                offset: 0,
                len: 64 << 10,
            },
        )
        .unwrap();
    assert!(got == pattern(2, 64 << 10), "read back");
    assert!(
        b.inspect(0, 64 << 10) == pattern(2, 64 << 10),
        "fl-b's replica"
    );
    assert!(
        b.inspect(CHUNK, 64 << 10) == vec![0; 64 << 10],
        "fl-b dropped the old data"
    );

    // A session to fl-b with the earlier volume's token, from a target of it on fl-a: fl-b's
    // replica is fenced at 1001 now, so it answers Stale, and that target is deposed.
    let old_model = Arc::new(Mutex::new(Model::default()));
    {
        let live = model.lock().unwrap();
        let addr = live.nodes["fl-b"].clone();
        let store = live.stores["fl-b"].clone();
        drop(live);
        let mut m = old_model.lock().unwrap();
        m.nodes.insert("fl-b".into(), addr);
        m.stores.insert("fl-b".into(), store);
        m.volume = Some(volume_on(2, &["fl-a", "fl-b"], "fl-a", 2));
    }
    let (mut zombie, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        key,
        old_model,
        Timing::default(),
        None,
    );
    attach(&mut zombie, &rx, &signer, 2);
    zombie.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 1,
        io: Io::Write {
            offset: 0,
            data: pattern(3, 4096).into(),
        },
    });
    let mut serve =
        |e: &mut Engine<MemDevice>, b: &mut [u8], lr| serve_local_read(e, b, &lr, false);
    drive(&mut zombie, &rx, &mut [], &mut serve, &|o| {
        matches!(o, Output::Deposed { .. })
    });
    let got = a
        .io(
            14,
            Io::Read {
                offset: 0,
                len: 64 << 10,
            },
        )
        .unwrap();
    assert!(got == pattern(2, 64 << 10), "the new volume is untouched");
    let _ = std::fs::remove_dir_all(&dir);
}

/// fl-b still runs a target of the earlier volume when the new one's first Hello drops its
/// replica there: that target's I/O fails, and nothing panics (docs/issues/30, R9).
#[test]
fn a_drop_under_a_target_of_the_earlier_volume_fails_its_io() {
    let dir = std::env::temp_dir().join(format!("flaminio-zombie-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[14; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node("fl-a", &ids["fl-a"], key.clone(), model.clone());
    let b = start_node("fl-b", &ids["fl-b"], key, model.clone());
    both_registered(&model);

    model.lock().unwrap().volume = Some(volume_on(2, &["fl-a", "fl-b"], "fl-b", 2));
    assert_eq!(
        attach_result(&b, &signer, token(&signer, "v", 2, "fl-b")),
        Ok(2)
    );
    b.io(
        1,
        Io::Write {
            offset: 0,
            data: pattern(1, 64 << 10).into(),
        },
    );

    model.lock().unwrap().volume = Some(pb::Volume {
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1000,
            ..Default::default()
        }),
        ..volume_on(2, &["fl-a", "fl-b"], "fl-a", 1001)
    });
    let new = token_first(&signer, "v", 1001, "fl-a", 1000);
    assert_eq!(attach_result(&a, &signer, new), Ok(1001));
    a.io(
        2,
        Io::Write {
            offset: 0,
            data: pattern(2, 64 << 10).into(),
        },
    );

    b.inputs
        .send(Input::Io {
            generation: 1,
            volume: "v".into(),
            op: 3,
            io: Io::Write {
                offset: 0,
                data: pattern(3, 4096).into(),
            },
        })
        .unwrap();
    match b.wait("the old target's write", |o| {
        matches!(o, Output::Done { op: 3, .. })
    }) {
        Output::Done { result, .. } => assert!(result.is_err(), "{result:?}"),
        _ => unreachable!(),
    }
    let got = a
        .io(
            4,
            Io::Read {
                offset: 0,
                len: 64 << 10,
            },
        )
        .unwrap();
    assert!(got == pattern(2, 64 << 10), "the new volume is untouched");
    let _ = std::fs::remove_dir_all(&dir);
}

/// An engine with asynchronous commits on a deferred device (commits complete on command), and
/// volume "v" (16 MiB) attached, for the tests of held groups (docs/issues/10). Built with the
/// engine's defaults: the 8 MiB floor, so groups are held.
struct Holding {
    engine: Engine<flaminio_store::DeferredDevice>,
    rx: mpsc::Receiver<Input>,
    dir: std::path::PathBuf,
    buf: Vec<u8>,
    arrivals: Arc<std::sync::atomic::AtomicUsize>,
    model: Arc<Mutex<Model>>,
}

impl Holding {
    fn new(name: &str) -> Self {
        Self::new_with_pipelined(name, false)
    }

    fn new_with_pipelined(name: &str, pipelined: bool) -> Self {
        use flaminio_store::DeferredDevice;
        let dir = std::env::temp_dir().join(format!("flaminio-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let ids = identities(&dir);
        let files = &ids["fl-a"];
        let model = Arc::new(Mutex::new(Model::default()));
        let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
        let addr = listener.local_addr().unwrap();
        let (tx, rx) = mpsc::channel::<Input>();
        let sink_tx = Mutex::new(tx.clone());
        let signer = Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap();
        let clock = clock();
        let net = test_net(
            clock.clone(),
            "fl-a",
            files,
            listener,
            TokenKey::from_raw(signer.public_key().as_ref()).unwrap(),
            Arc::new(move |e| {
                let _ = sink_tx.lock().unwrap().send(Input::Net(e));
            }),
        );
        let cfg = EngineConfig {
            node: "fl-a".into(),
            address: addr.to_string(),
            timing: quiet(),
            max_io: 64,
            heartbeat: None,
            max_maintenance: 0,
            latency: None,
        };
        let meta = Box::new(FakeMeta {
            node: "fl-a".into(),
            model: model.clone(),
            inbox: tx.clone(),
        });
        let dev = store().into_device();
        let deferred = Store::open(
            DeferredDevice::new(dev),
            StoreConfig {
                pipelined_commits: pipelined,
                ..StoreConfig::default()
            },
        )
        .unwrap();
        let mut engine =
            Engine::new(cfg, ReplicaService::new(deferred), net, meta, clock, NONCE).unwrap();
        engine.set_async_commits(true);
        let arrivals = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        engine.set_arrivals(arrivals.clone());
        model.lock().unwrap().volume = Some(pb::Volume {
            use_profile: pb::UseProfile::Unknown as i32,
            initialization: Some(pb::InitializationState {
                state: pb::InitializationPhase::SealedRaw as i32,
                effective_profile: pb::UseProfile::Raw as i32,
                first_epoch: 1,
                ..Default::default()
            }),
            id: "v".into(),
            size_bytes: 4 * CHUNK,
            chunk_bytes: CHUNK,
            replicas: 1,
            min_isr: 1,
            epoch: 2,
            target: "fl-a".into(),
            chunks: (0..4)
                .map(|_| pb::ChunkMeta {
                    replicas: vec!["fl-a".into()],
                    isr: vec!["fl-a".into()],
                    isr_ver: 0,
                    ..Default::default()
                })
                .collect(),
            ..Default::default()
        });
        let mut h = Holding {
            engine,
            rx,
            dir,
            buf: vec![0u8; MIB as usize],
            arrivals,
            model,
        };
        h.engine.handle(Input::Attach {
            kind: Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: proof(&signer, token(&signer, "v", 2, "fl-a")).unwrap(),
        });
        h.run(20_000, &|o| matches!(o, Output::Attached { .. }));
        h
    }

    /// Drives the engine for `turns` turns of about 1 ms, or until an output matches `want`,
    /// playing the frontend for local reads. Returns the outputs that matched.
    fn run(&mut self, turns: usize, want: &dyn Fn(&Output) -> bool) -> Vec<Output> {
        use flaminio_store::BlockDevice;
        let mut got = Vec::new();
        for _ in 0..turns {
            let _now = Instant::now();
            while let Ok(i) = self.rx.try_recv() {
                self.engine.handle(i);
            }
            self.engine.turn();
            for o in test_outputs(&mut self.engine) {
                if let Output::LocalRead(lr) = &o {
                    let piece = &mut self.buf[lr.at..lr.at + lr.len];
                    let plan = self.engine.plan_local_read(lr, piece).unwrap();
                    for r in plan.reads() {
                        let (o, n) = (r.buf_offset, r.len);
                        self.engine
                            .device()
                            .read_at(r.device_offset, &mut piece[o..o + n])
                            .unwrap();
                    }
                    let ok = plan.verify(&self.buf[lr.at..lr.at + lr.len]).is_ok();
                    self.engine.local_read_done(lr, Some(plan), ok);
                    continue;
                }
                if want(&o) {
                    got.push(o);
                }
            }
            if !got.is_empty() {
                break;
            }
            thread::sleep(Duration::from_millis(1));
        }
        got
    }

    fn write(&mut self, op: u64, offset: u64, len: u64) {
        self.engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op,
            io: Io::Write {
                offset,
                data: pattern(op as u8, len).into(),
            },
        });
    }

    /// Drives the engine until every write of `ops` is acknowledged, completing commits as they
    /// come.
    fn acked(&mut self, ops: std::ops::RangeInclusive<u64>) {
        let mut n = 0;
        let want = ops.clone().count();
        for _ in 0..20_000 {
            if self.engine.device().in_flight() {
                self.engine.device().complete();
            }
            n += self
                .run(
                    1,
                    &|o| matches!(o, Output::Done { op, result: Ok(_), .. } if ops.contains(op)),
                )
                .len();
            if n == want {
                return;
            }
        }
        panic!("writes {ops:?} not acknowledged ({n} of {want})");
    }

    /// Turns the engine for `turns` turns without completing anything.
    fn idle(&mut self, turns: usize) {
        self.run(turns, &|_| false);
    }

    fn in_flight(&self) -> bool {
        self.engine.device().in_flight()
    }

    fn reads_back(&mut self, op: u64, offset: u64, len: u64) {
        self.engine.handle(Input::Io {
            generation: 1,
            volume: "v".into(),
            op: 1000 + op,
            io: Io::ReadDirect { offset, len },
        });
        let done = self.run(
            20_000,
            &|o| matches!(o, Output::Done { op: d, .. } if *d == 1000 + op),
        );
        assert_eq!(done.len(), 1, "read of write {op}");
        assert!(
            self.buf[..len as usize] == pattern(op as u8, len),
            "write {op} reads back"
        );
    }
}

impl Drop for Holding {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// Held groups (docs/issues/10): what a default-built engine does with large writes, and every path
/// that settles the store with a group held.
#[test]
fn holding_staged_groups() {
    use std::sync::atomic::Ordering;
    let mut h = Holding::new("holding");
    assert!(h.engine.holding(), "the default floor holds groups");
    h.engine.set_commit_gather(Duration::from_millis(1)); // 2 ms for large writes

    // A stream of four 1 MiB writes at a time: each round's group is staged, its data written
    // at once, and starts by the count rule, not the 10 s window.
    for round in 0..3u64 {
        let base = 10 + round * 4;
        for k in 0..4 {
            h.write(base + k, k * MIB, MIB);
        }
        h.idle(5);
        assert!(
            h.in_flight(),
            "round {round}: started without waiting for the window"
        );
        assert_eq!(
            h.engine.device().pending_writes(),
            1,
            "round {round}: the batch only, the data written as it was staged"
        );
        h.acked(base..=base + 3);
    }
    h.reads_back(19, MIB, MIB); // the last round: writes 18-21 at 0-3 MiB

    // At depth 1: after a commit of one write, the next starts at once (the count target is 1),
    // without waiting for the window. Write 29 waits for the four of the last landing, the
    // window, then starts alone; its landing arms a wait of 10 s for one write.
    h.write(29, 4 * MIB, MIB);
    while !h.in_flight() {
        h.idle(1);
    }
    h.engine.set_commit_gather(Duration::from_secs(10));
    h.acked(29..=29);
    for op in 30..34u64 {
        h.write(op, 4 * MIB, MIB);
        h.idle(3);
        assert!(
            h.in_flight(),
            "write {op} started without waiting for the window"
        );
        h.acked(op..=op);
    }

    // The two halves of a 1 MiB write join one commit: the second is still being copied in when
    // the first reaches the engine, from a wait whose target is 1.
    h.arrivals.store(1, Ordering::Relaxed);
    h.write(40, 5 * MIB, MIB / 2);
    h.idle(5);
    assert!(
        !h.in_flight(),
        "the first half waits for its partner being copied in"
    );
    h.arrivals.store(0, Ordering::Relaxed);
    h.write(41, 5 * MIB + MIB / 2, MIB / 2);
    h.idle(3);
    assert!(h.in_flight());
    assert_eq!(
        h.engine.device().commits_in_flight(),
        1,
        "one commit for both halves"
    );
    h.acked(40..=41);

    // Past its window, a wait whose writes are not all back goes on while writes are being
    // copied in, until they are, and at most 8 ms more.
    h.engine.set_commit_gather(Duration::from_millis(1)); // 2 ms for large writes
    h.write(42, 6 * MIB, MIB);
    h.write(43, 7 * MIB, MIB);
    h.idle(3);
    assert!(h.in_flight(), "two writes, by the count rule");
    let data = pattern(44, MIB).into(); // built before the landing: it takes milliseconds
    h.engine.take_gather_timer(); // an earlier wait's
    h.acked(42..=43); // a landing of two: the next wait's target is 2
    // The landing armed the wait, and the harness takes no timer: this is the window's end.
    let until = h
        .engine
        .take_gather_timer()
        .expect("the landing arms a wait");
    h.arrivals.store(1, Ordering::Relaxed);
    h.engine.handle(Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 44,
        io: Io::Write {
            offset: 6 * MIB,
            data,
        },
    });
    // Turns as `run` does, at instants of our own, until one is past the window: the hold ends
    // 8 ms after the window by the clock, not by turns, and a slow build (the sanitizers) can be
    // past that already, where the turn shows nothing.
    loop {
        let now = Instant::now();
        while let Ok(i) = h.rx.try_recv() {
            h.engine.handle(i);
        }
        h.engine.turn();
        if now >= until {
            if now < until + Duration::from_millis(8) {
                assert!(
                    !h.in_flight(),
                    "held past the 2 ms window while a write is being copied in"
                );
            }
            break;
        }
        thread::sleep(Duration::from_micros(200));
    }
    h.arrivals.store(0, Ordering::Relaxed);
    h.idle(3);
    assert!(h.in_flight(), "started once nothing is being copied in");
    h.acked(44..=44);
    h.write(45, 7 * MIB, MIB);
    h.idle(3);
    h.acked(45..=45);
    h.write(46, 6 * MIB, MIB);
    h.write(47, 7 * MIB, MIB);
    h.idle(3);
    h.acked(46..=47);
    h.arrivals.store(1, Ordering::Relaxed);
    let t = Instant::now();
    h.write(48, 6 * MIB, MIB);
    while !h.in_flight() {
        h.idle(1);
        assert!(
            t.elapsed() < Duration::from_secs(1),
            "the limit ends the wait"
        );
    }
    assert!(
        t.elapsed() >= Duration::from_millis(9),
        "not before the window and the limit ({:?})",
        t.elapsed()
    );
    h.acked(48..=48);
    // A small-write wait never holds for writes being copied in.
    h.write(49, 8 * MIB, 4096);
    h.idle(3);
    h.acked(49..=49);
    h.write(50, 8 * MIB + 4096, 4096);
    h.idle(3);
    assert!(h.in_flight(), "4K started without waiting on arrivals");
    h.acked(50..=50);
    h.arrivals.store(0, Ordering::Relaxed);

    // A small write queued behind a held group starts it, as the group can take no more writes
    // in order; the small write commits after it.
    h.engine.set_commit_gather(Duration::from_secs(10));
    h.write(51, 9 * MIB, MIB);
    h.write(52, 10 * MIB, MIB);
    h.idle(3);
    h.acked(51..=52); // the next wait's target is 2
    h.write(53, 9 * MIB, MIB);
    h.idle(3);
    assert!(!h.in_flight(), "the group waits for its second write");
    // Elsewhere: a write overlapping 53 would wait in the target for 53 to complete.
    h.write(54, 13 * MIB, 4096);
    h.idle(3);
    assert!(h.in_flight(), "the 4K behind the group started it");
    assert_eq!(
        h.engine.device().commits_in_flight(),
        1,
        "the group's commit; the 4K's comes after it"
    );
    // At the group's landing the 4K starts, with no wait (the window here is 10 s, and a
    // session's request times out after 3 s).
    let t = Instant::now();
    h.acked(53..=53);
    h.idle(3);
    assert!(
        h.in_flight(),
        "the 4K's commit started at the group's landing"
    );
    h.acked(54..=54);
    assert!(t.elapsed() < Duration::from_secs(1), "{:?}", t.elapsed());
    h.reads_back(53, 9 * MIB, MIB);
    h.reads_back(54, 13 * MIB, 4096);

    // Every path that settles the store, with a group held (its wait 10 s, its count not met),
    // starts it and returns.
    let hold = |h: &mut Holding, op: u64| {
        h.write(op, 11 * MIB, MIB);
        h.write(op + 1, 12 * MIB, MIB);
        h.idle(3);
        h.acked(op..=op + 1); // target 2 next
        h.write(op + 2, 11 * MIB, MIB);
        h.idle(3);
        assert!(!h.in_flight(), "write {}: held", op + 2);
    };
    // Inspecting the local replica.
    hold(&mut h, 60);
    let (tx, rx) = mpsc::channel();
    h.engine.handle(Input::InspectLocal {
        volume: "v".into(),
        offset: 11 * MIB,
        len: 4096,
        reply: tx,
    });
    let got = rx
        .recv_timeout(Duration::from_secs(5))
        .unwrap()
        .expect("inspected");
    assert_eq!(
        got[..],
        pattern(62, MIB)[..4096],
        "the held group is durable first"
    );
    h.acked(62..=62);
    // Deleting another volume's replicas.
    hold(&mut h, 70);
    let (tx, rx) = mpsc::channel();
    h.engine.handle(Input::DeleteReplicas {
        volume: "w".into(),
        reply: tx.into(),
    });
    h.engine.turn();
    rx.recv_timeout(Duration::from_secs(5))
        .unwrap()
        .expect("deleted");
    h.acked(72..=72);
    // A peer opening a session (its Hello fences the store).
    hold(&mut h, 80);
    let (replies, peer) = smol::channel::unbounded();
    h.engine.handle(Input::Net(net::NetEvent::Opened {
        conn: 99,
        accepted: Box::new(flaminio_net::session::AcceptedIdentity {
            peer_node: "fl-b".into(),
            req: 1,
            epoch: 2,
            session: 7,
            first_epoch: 1,
            profile: flaminio_repl::types::Profile::Ordinary,
            mode: 0,
            claims: flaminio_net::token::IdentityClaims {
                volume: "w".into(),
                epoch: 2,
                node: "fl-b".into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
                version: 2,
            },
            size: CHUNK,
            chunk_size: CHUNK,
            chunks: vec![0],
            receiver_node: "fl-a".into(),
            store: [1; 16],
            store_generation: 1,
            volume: "w".into(),
            token: Vec::new(),
        }),
        replies,
    }));
    let deadline = Instant::now() + Duration::from_secs(5);
    while peer.try_recv().is_err() {
        assert!(Instant::now() < deadline, "the Hello was answered");
        while let Ok(i) = h.rx.try_recv() {
            h.engine.handle(i);
        }
        h.engine.turn();
        thread::sleep(Duration::from_millis(5));
    }
    h.acked(82..=82);
    // Turning asynchronous commits off (detach), with a commit in flight, a group staged
    // behind it, and a request queued behind the group.
    h.write(90, 11 * MIB, MIB);
    h.write(91, 12 * MIB, MIB);
    h.idle(3);
    assert!(h.in_flight(), "two, by the count rule");
    h.write(92, 13 * MIB, MIB); // staged behind the commit in flight
    h.write(93, 14 * MIB + MIB / 2, 4096); // queued behind the group
    h.idle(3);
    assert_eq!(h.engine.device().commits_in_flight(), 1);
    h.engine.set_async_commits(false);
    let mut answered = Vec::new();
    for _ in 0..100 {
        for o in h.run(1, &|o| matches!(o, Output::Done { op: 90..=93, .. })) {
            if let Output::Done { op, result, .. } = o {
                assert!(result.is_ok(), "write {op}: {result:?}");
                answered.push(op);
            }
        }
        if answered.len() == 4 {
            break;
        }
    }
    answered.sort();
    assert_eq!(
        answered,
        [90, 91, 92, 93],
        "every write answered, none refused"
    );
    h.reads_back(92, 13 * MIB, MIB);
    h.reads_back(93, 14 * MIB + MIB / 2, 4096);
}

/// The attach path's Hello (a target opening its local replica's session) fences the store,
/// which settles it: a held group starts first, and its writes are answered once durable, not
/// before and not stranded (docs/issues/10, S5).
#[test]
fn an_attach_settles_a_held_group() {
    let mut h = Holding::new("holding-attach");
    h.engine.set_commit_gather(Duration::from_millis(1));
    h.write(1, 0, MIB);
    while !h.in_flight() {
        h.idle(1);
    }
    h.acked(1..=1); // a landing of one: the next wait's target is 1
    h.engine.set_commit_gather(Duration::from_secs(10));
    h.write(2, 0, MIB);
    h.write(3, MIB, MIB);
    h.idle(3);
    h.acked(2..=3); // target 2 next
    h.write(4, 0, MIB);
    h.idle(3);
    assert!(!h.in_flight(), "write 4: held");

    // Attaching a second volume: its target says Hello to the local replica.
    {
        let mut m = h.model.lock().unwrap();
        let mut w = m.volume.clone().unwrap();
        w.id = "w".into();
        m.volume = Some(w);
    }
    let signer = Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap();
    h.engine.handle(Input::Attach {
        kind: Kind::Client,
        generation: 1,
        volume: "w".into(),
        proof: proof(&signer, token(&signer, "w", 2, "fl-a")).unwrap(),
    });
    // The test completes no commit: write 4 is durable only if the Hello's settle waited for it.
    let (mut attached, mut acked) = (false, false);
    for _ in 0..5_000 {
        let got = h.run(1, &|o| {
            matches!(o, Output::Attached { .. } | Output::Done { op: 4, .. })
        });
        for o in got {
            match o {
                Output::Attached { volume, .. } => {
                    assert_eq!(volume, "w");
                    attached = true;
                }
                Output::Done { result, .. } => {
                    assert!(result.is_ok(), "write 4: {result:?}");
                    assert!(!h.in_flight(), "write 4 answered once durable");
                    acked = true;
                }
                _ => {}
            }
        }
        if attached && acked {
            break;
        }
    }
    assert!(attached, "w attached");
    assert!(acked, "the held write answered, not stranded");
    h.reads_back(4, 0, MIB);
    h.write(5, MIB, MIB);
    h.acked(5..=5);
    h.reads_back(5, MIB, MIB);
}

/// Sparse memory devices keep recovery cases small with the minimum supported 1 MiB chunks.
const SMALL_CHUNK: u64 = MIB;
// Slot capacity is based on logical device size (the256MiB default has only64 slots).
// MemDevice is sparse:8GiB supplies enough slots without allocating unwritten data blocks.
const LARGE_STORE: u64 = 8 << 30;

fn small_volume(chunks: u64) -> pb::Volume {
    pb::Volume {
        size_bytes: chunks * SMALL_CHUNK,
        chunk_bytes: SMALL_CHUNK,
        ..volume_on(chunks, &["fl-a", "fl-b"], "fl-a", 2)
    }
}

fn wait_model(model: &Arc<Mutex<Model>>, what: &str, ready: impl Fn(&Model) -> bool) {
    let deadline = Instant::now() + Duration::from_secs(40);
    loop {
        if ready(&model.lock().unwrap()) {
            return;
        }
        assert!(Instant::now() < deadline, "timed out waiting for {what}");
        thread::sleep(Duration::from_millis(5));
    }
}

#[test]
fn large_volume_recovers_with_production_batch_limit() {
    let dir = std::env::temp_dir().join(format!("flaminio-large-batches-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[81; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node_with_store(
        "fl-a",
        &ids["fl-a"],
        key.clone(),
        model.clone(),
        store_of_size(LARGE_STORE),
    );
    let b = start_node_with_store(
        "fl-b",
        &ids["fl-b"],
        key,
        model.clone(),
        store_of_size(LARGE_STORE),
    );
    both_registered(&model);
    {
        let mut m = model.lock().unwrap();
        m.volume = Some(small_volume(129));
        m.hold_isr_replies = true;
    }
    b.inputs
        .send(Input::Deafen {
            until: Instant::now() + Duration::from_secs(60),
        })
        .unwrap();
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    wait_model(&model, "the first bounded shrink", |m| {
        !m.held_isr.is_empty()
    });
    {
        let m = model.lock().unwrap();
        assert_eq!(m.batches[0].changes.len(), MAX_CHANGES_PER_REQUEST);
        assert_eq!(m.volume.as_ref().unwrap().chunks[128].isr.len(), 2);
        a.inputs
            .send(Input::Io {
                generation: 1,
                volume: "v".into(),
                op: 81,
                io: Io::Write {
                    offset: 128 * SMALL_CHUNK,
                    data: vec![81; 4096].into(),
                },
            })
            .unwrap();
        // Metadata cannot commit another batch while this lock is held. A write to the
        // deferred tail chunk must not inherit the first batch's committed shrink.
        thread::sleep(Duration::from_millis(20));
        while let Ok(o) = a.outputs.try_recv() {
            assert!(
                !matches!(o, Output::Done { op: 81, .. }),
                "deferred write answered early"
            );
        }
    }
    let held = {
        let mut m = model.lock().unwrap();
        m.hold_isr_replies = false;
        std::mem::take(&mut m.held_isr)
    };
    for (inbox, id, answer) in held {
        inbox.send(Input::Meta { id, answer }).unwrap();
    }
    match a.wait("the deferred write after its own chunk commits", |o| {
        matches!(o, Output::Done { op: 81, .. })
    }) {
        Output::Done { result, .. } => {
            result.unwrap();
        }
        _ => unreachable!(),
    }
    wait_model(&model, "all129 shrinks", |m| {
        m.volume
            .as_ref()
            .unwrap()
            .chunks
            .iter()
            .all(|c| c.isr == ["fl-a"])
    });
    {
        let m = model.lock().unwrap();
        let changed: BTreeSet<_> = m
            .batches
            .iter()
            .flat_map(|r| r.changes.iter())
            .map(|c| c.chunk)
            .collect();
        assert_eq!(changed.len(), 129);
        assert!(m.batches.len() >= 3);
        assert!(
            m.batches
                .iter()
                .all(|r| (1..=MAX_CHANGES_PER_REQUEST).contains(&r.changes.len()))
        );
    }
    b.inputs
        .send(Input::Deafen {
            until: Instant::now(),
        })
        .unwrap();
    wait_model(&model, "all129 rejoins", |m| {
        m.volume
            .as_ref()
            .unwrap()
            .chunks
            .iter()
            .all(|c| c.isr.len() == 2 && c.isr_ver >= 2)
    });
    assert_eq!(b.inspect(128 * SMALL_CHUNK, 4096), vec![81; 4096]);
    assert_eq!(
        a.io(
            82,
            Io::Read {
                offset: 128 * SMALL_CHUNK,
                len: 4096
            }
        ),
        Some(vec![81; 4096])
    );
    {
        let m = model.lock().unwrap();
        assert!(m.batches.iter().all(|r| {
            r.changes.len() <= MAX_CHANGES_PER_REQUEST
                && r.changes
                    .iter()
                    .map(|c| c.chunk)
                    .collect::<BTreeSet<_>>()
                    .len()
                    == r.changes.len()
        }));
        let joined: BTreeSet<_> = m
            .batches
            .iter()
            .flat_map(|r| r.changes.iter())
            .filter(|c| c.new_isr.len() == 2)
            .map(|c| c.chunk)
            .collect();
        assert_eq!(joined.len(), 129);
    }
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

#[test]
fn bounded_batches_complete_mixed_moves_and_preserve_data() {
    let dir = std::env::temp_dir().join(format!("flaminio-mixed-batches-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[82; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node_with_store(
        "fl-a",
        &ids["fl-a"],
        key.clone(),
        model.clone(),
        store_of_size(LARGE_STORE),
    );
    let b = start_node_with_store(
        "fl-b",
        &ids["fl-b"],
        key.clone(),
        model.clone(),
        store_of_size(LARGE_STORE),
    );
    let c = start_node_with_store(
        "fl-c",
        &ids["fl-c"],
        key,
        model.clone(),
        store_of_size(LARGE_STORE),
    );
    wait_model(&model, "three registered nodes", |m| m.nodes.len() == 3);
    model.lock().unwrap().volume = Some(small_volume(129));
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    for (op, chunk) in [0, 1, 127].into_iter().enumerate() {
        a.io(
            100 + op as u64,
            Io::Write {
                offset: chunk * SMALL_CHUNK,
                data: vec![chunk as u8 + 1; 4096].into(),
            },
        );
    }
    {
        let mut m = model.lock().unwrap();
        for (i, ch) in m.volume.as_mut().unwrap().chunks.iter_mut().enumerate() {
            if i % 3 != 2 {
                ch.moving_from = if i % 3 == 0 { "fl-b" } else { "fl-a" }.into();
                ch.moving_to = "fl-c".into();
            }
        }
    }
    wait_model(&model, "mixed moves to finish", |m| {
        m.volume
            .as_ref()
            .unwrap()
            .chunks
            .iter()
            .enumerate()
            .all(|(i, ch)| {
                let expected: Vec<_> = match i % 3 {
                    0 => vec!["fl-a", "fl-c"],
                    1 => vec!["fl-b", "fl-c"],
                    _ => vec!["fl-a", "fl-b"],
                };
                ch.moving_from.is_empty()
                    && ch.moving_to.is_empty()
                    && ch
                        .replicas
                        .iter()
                        .map(String::as_str)
                        .collect::<BTreeSet<_>>()
                        == expected.iter().copied().collect()
                    && ch.isr.iter().map(String::as_str).collect::<BTreeSet<_>>()
                        == expected.into_iter().collect()
            })
    });
    for (op, chunk) in [0, 1, 127].into_iter().enumerate() {
        let expected = vec![chunk as u8 + 1; 4096];
        assert_eq!(c.inspect(chunk * SMALL_CHUNK, 4096), expected);
        assert_eq!(
            a.io(
                200 + op as u64,
                Io::Read {
                    offset: chunk * SMALL_CHUNK,
                    len: 4096
                }
            ),
            Some(expected)
        );
    }
    {
        let m = model.lock().unwrap();
        assert!(m.batches.iter().all(|r| {
            (1..=MAX_CHANGES_PER_REQUEST).contains(&r.changes.len())
                && r.changes
                    .iter()
                    .all(|ch| ch.new_isr.len() >= m.volume.as_ref().unwrap().min_isr as usize)
        }));
        let changes: Vec<_> = m.batches.iter().flat_map(|r| &r.changes).collect();
        assert!(
            changes
                .iter()
                .any(|ch| ch.change_replicas && ch.new_replicas.len() == 3),
            "destinations added"
        );
        assert!(
            changes
                .iter()
                .any(|ch| !ch.change_replicas && ch.new_isr.len() == 3),
            "synchronized destinations joined"
        );
        assert!(
            changes
                .iter()
                .any(|ch| ch.change_replicas && ch.new_replicas.len() == 2),
            "sources removed"
        );
    }
    drop((a, b, c));
    std::fs::remove_dir_all(dir).unwrap();
}

#[test]
fn fake_meta_atomically_refuses_unsupported_batches() {
    let mut volume = small_volume(65);
    for (i, ch) in volume.chunks.iter_mut().enumerate() {
        ch.isr_ver = i as u64;
    }
    let model = Arc::new(Mutex::new(Model {
        volume: Some(volume),
        ..Default::default()
    }));
    let (inbox, replies) = mpsc::channel();
    let meta = FakeMeta {
        node: "fl-a".into(),
        model: model.clone(),
        inbox,
    };
    let changes: Vec<_> = (0..65)
        .map(|chunk| pb::IsrChange {
            chunk,
            expected_ver: chunk as u64,
            new_isr: vec!["fl-a".into()],
            ..Default::default()
        })
        .collect();
    let original = model.lock().unwrap().volume.clone().unwrap();
    meta.call(
        1,
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch: 2,
            changes: changes.clone(),
        }),
    );
    assert!(matches!(
        replies.recv().unwrap(),
        Input::Meta {
            answer: Answer::Failed {
                code: flaminio_metaclient::Code::InvalidArgument,
                ..
            },
            ..
        }
    ));
    assert_eq!(model.lock().unwrap().volume.as_ref().unwrap(), &original);
    let mut wrong = changes[..64].to_vec();
    wrong[63].expected_ver = 99;
    meta.call(
        2,
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch: 2,
            changes: wrong,
        }),
    );
    assert!(matches!(
        replies.recv().unwrap(),
        Input::Meta {
            answer: Answer::ChangeIsr(pb::ChangeIsrResponse { applied: false, .. }),
            ..
        }
    ));
    assert_eq!(model.lock().unwrap().volume.as_ref().unwrap(), &original);
    let mut duplicate = changes[..64].to_vec();
    duplicate[63] = duplicate[0].clone();
    let expected_chunks: Vec<_> = duplicate
        .iter()
        .map(|c| original.chunks[c.chunk as usize].clone())
        .collect();
    for (id, epoch) in [(4, original.epoch), (6, original.epoch - 1)] {
        meta.call(
            id,
            Call::ChangeIsr(pb::ChangeIsrRequest {
                volume: "v".into(),
                epoch,
                changes: duplicate.clone(),
            }),
        );
        let Input::Meta {
            id: reply_id,
            answer: Answer::ChangeIsr(answer),
        } = replies.recv().unwrap()
        else {
            panic!("duplicate chunks must receive an authoritative refusal")
        };
        assert_eq!(reply_id, id);
        assert!(!answer.applied);
        assert_eq!(answer.epoch, original.epoch);
        assert_eq!(answer.chunks, expected_chunks);
        assert_eq!(model.lock().unwrap().volume.as_ref().unwrap(), &original);
    }
    let mut out_of_range = changes[..64].to_vec();
    out_of_range[63].chunk = original.chunks.len() as u32;
    meta.call(
        7,
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch: 2,
            changes: out_of_range,
        }),
    );
    assert!(matches!(
        replies.recv().unwrap(),
        Input::Meta {
            answer: Answer::Failed {
                code: flaminio_metaclient::Code::InvalidArgument,
                ..
            },
            ..
        }
    ));
    assert_eq!(model.lock().unwrap().volume.as_ref().unwrap(), &original);
    let mut outside = changes[..64].to_vec();
    outside[63].new_isr = vec!["fl-c".into()];
    meta.call(
        5,
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch: 2,
            changes: outside,
        }),
    );
    assert!(matches!(
        replies.recv().unwrap(),
        Input::Meta {
            answer: Answer::ChangeIsr(pb::ChangeIsrResponse { applied: false, .. }),
            ..
        }
    ));
    assert_eq!(model.lock().unwrap().volume.as_ref().unwrap(), &original);
    let mut ordered = changes[..64].to_vec();
    ordered.reverse();
    meta.call(
        3,
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch: 2,
            changes: ordered,
        }),
    );
    let Input::Meta {
        answer: Answer::ChangeIsr(answer),
        ..
    } = replies.recv().unwrap()
    else {
        panic!("boundary refused")
    };
    assert!(answer.applied);
    assert_eq!(answer.chunks.len(), MAX_CHANGES_PER_REQUEST);
    assert!(
        answer
            .chunks
            .iter()
            .enumerate()
            .all(|(i, ch)| ch.isr == ["fl-a"] && ch.isr_ver == 64 - i as u64)
    );
    assert_eq!(
        model.lock().unwrap().volume.as_ref().unwrap().chunks[64],
        original.chunks[64]
    );
}

#[test]
fn terminal_store_failure_preserves_held_and_submitted_device_work() {
    use flaminio_node::engine::IoError;
    for pipeline in [false, true] {
        let mut h = Holding::new_with_pipelined(
            if pipeline {
                "failed-store-pipeline"
            } else {
                "failed-store-held"
            },
            pipeline,
        );
        h.engine.set_commit_target_bytes(0);
        h.engine.set_commit_gather(Duration::ZERO);
        h.write(721, 0, 4096);
        h.engine.flush();
        h.write(722, 64 << 10, 64 << 10);
        h.engine.flush();
        let submitted = h.engine.device().commits_in_flight();
        assert_eq!(submitted, if pipeline { 2 } else { 1 });
        assert_eq!(h.engine.service().store().holds_group(), !pipeline);
        h.engine.device().fail_commit();
        h.engine.turn();
        assert!(h.engine.service().store().is_poisoned());
        let mut out = test_outputs(&mut h.engine);
        for _ in 0..4 {
            h.engine.turn();
            out.extend(test_outputs(&mut h.engine));
        }
        for op in [721, 722] {
            assert_eq!(out.iter().filter(|o| matches!(o,
                Output::Done { op: done, result: Err(IoError::StoreFailed), permit: None, .. }
                    if *done == op
            )).count(), 1, "{out:?}");
        }
        assert!(
            !out.iter()
                .any(|o| matches!(o, Output::Done { result: Ok(_), .. }))
        );
        // Only the failed commit's actual completion has retired. Other submitted I/O and
        // any held Store group keep their ownership through target removal and later turns.
        assert_eq!(h.engine.device().commits_in_flight(), submitted - 1);
        assert_eq!(h.engine.service().store().holds_group(), !pipeline);
        assert_eq!(h.engine.attachment_generation("v"), None);
        if pipeline {
            h.engine.device().complete();
            h.engine.turn();
            assert!(test_outputs(&mut h.engine).is_empty());
        }
    }
}

#[test]
fn clock_quarantine_keeps_submitted_and_held_writes_until_their_real_completions() {
    use flaminio_node::clock::ClockFault;
    for pipeline in [false, true] {
        let mut h = Holding::new_with_pipelined(
            if pipeline {
                "clock-pipeline"
            } else {
                "clock-held"
            },
            pipeline,
        );
        h.engine.set_commit_target_bytes(0);
        h.engine.set_commit_gather(Duration::ZERO);
        h.write(700, 8192, 4096);
        h.acked(700..=700);
        let baseline_chunks = h.engine.service().store().chunks();
        h.write(711, 0, 4096);
        h.engine.flush();
        assert!(
            h.in_flight(),
            "real device commit must be submitted before fault"
        );
        h.write(712, 4096, 4096);
        h.engine.flush();
        let submitted = h.engine.device().commits_in_flight();
        assert!(submitted > 0);
        h.engine.clock_domain().quarantine(ClockFault::SampleFailed);
        h.engine.turn();
        let outputs = test_outputs(&mut h.engine);
        for op in [711, 712] {
            assert!(
                outputs
                    .iter()
                    .any(|o| matches!(o,Output::Done{ generation: _,op:n,result:Err(_),permit:None}if *n==op)),
                "pending operation lacked explicit error: {outputs:?}"
            );
        }
        assert!(
            !outputs
                .iter()
                .any(|o| matches!(o, Output::Done { result: Ok(_), .. }))
        );
        assert!(
            h.engine.device().commits_in_flight() >= submitted,
            "quarantine freed submitted I/O"
        );
        for _ in 0..16 {
            if h.in_flight() {
                h.engine.device().complete();
            }
            h.engine.turn();
            assert!(
                !h.engine
                    .take_output()
                    .iter()
                    .any(|o| matches!(o, Output::Done { result: Ok(_), .. }))
            );
        }
        assert!(!h.in_flight());
        let recovered = Store::open(h.engine.device().crash(99), StoreConfig::default()).unwrap();
        let chunks = recovered.chunks();
        assert_eq!(chunks.len(), baseline_chunks.len());
        for c in &chunks {
            assert_eq!(c.fenced_epoch, 2);
        }
        let key = chunks.iter().find(|c| c.key.index == 0).unwrap().key;
        let mut bytes = vec![0; 4096];
        recovered.read(key, 8192, &mut bytes, 2).unwrap();
        assert_eq!(
            bytes,
            pattern(700u64 as u8, 4096),
            "acknowledged bytes erased by quarantine"
        );
        recovered.read(key, 0, &mut bytes, 2).unwrap();
        assert_eq!(
            bytes,
            pattern(711u64 as u8, 4096),
            "submitted unanswered write disappeared"
        );
    }
}

#[test]
fn identity_remote_tls_hello_refuses_wrong_uuid_and_old_token_before_mutation() {
    use flaminio_net::frame::Frame;
    use futures_rustls::{TlsAcceptor, TlsConnector};
    use smol::Async;

    let dir = std::env::temp_dir().join(format!("flaminio-identity-hello-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[81; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let acceptor = TlsAcceptor::from(ids["fl-b"].identity_server_config().unwrap());
    let connector = TlsConnector::from(ids["fl-a"].identity_client_config().unwrap());
    let mut service = ReplicaService::new(store());
    service.set_store_generation(1);
    let before = service.store().chunks();
    let mutations = service.store().device().mutations();
    let store_id = service.store_id();

    let token_v2 = |epoch: u64| {
        let mut b = b"FLCT\x02".to_vec();
        b.extend_from_slice(&1u16.to_be_bytes());
        b.extend_from_slice(b"v");
        b.extend_from_slice(&epoch.to_be_bytes());
        b.extend_from_slice(&4u16.to_be_bytes());
        b.extend_from_slice(b"fl-a");
        b.extend_from_slice(&0i64.to_be_bytes());
        b.extend_from_slice(&1u64.to_be_bytes());
        let sig = signer.sign(&b);
        b.extend_from_slice(sig.as_ref());
        b
    };

    for (label, uuid, tok) in [
        (
            "wrong uuid",
            {
                let mut u = store_id;
                u[0] ^= 0xff;
                u
            },
            token_v2(4),
        ),
        ("old token", store_id, token_v2(3)),
    ] {
        let hello = Frame::HelloIdentity {
            version: 4,
            profile: 0,
            mode: 0,
            req: 1,
            epoch: 4,
            session: 1,
            first_epoch: 1,
            volume: "v".into(),
            receiver_node: "fl-b".into(),
            expected_device_uuid: uuid,
            expected_store_generation: 1,
            token: tok,
            size: 4 * CHUNK,
            chunk_size: CHUNK,
            chunks: vec![0],
        };
        let listener = Async::<TcpListener>::bind((LOCALHOST, 0)).unwrap();
        let addr = listener.get_ref().local_addr().unwrap();
        smol::block_on(async {
            let server = async {
                let (io, _) = listener.accept().await.unwrap();
                match flaminio_net::session::accept_identity(
                    io, &acceptor, TD, &key, "fl-b", store_id, 1,
                )
                .await
                {
                    Ok((accepted, mut conn)) => {
                        let id = flaminio_repl::types::BootstrapId {
                            process_generation: 1,
                            connection_id: 1,
                            attempt: 1,
                        };
                        let why = service
                            .begin_remote_hello(&accepted, id, 0, 1)
                            .err()
                            .unwrap_or_else(|| "accepted".into());
                        conn.send(&Frame::Refused { reason: why }).await.unwrap();
                    }
                    Err(err) => {
                        let _ = err;
                    }
                }
            };
            let client = async {
                let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
                let conn = flaminio_net::session::connect_identity(
                    io,
                    &connector,
                    LOCALHOST,
                    TD,
                    "fl-b",
                    &hello,
                    || true,
                )
                .await;
                if let Ok(mut conn) = conn {
                    let _ = conn.recv().await;
                }
            };
            futures_lite::future::zip(server, client).await;
        });
        assert_eq!(service.store().chunks(), before, "{label}");
        assert_eq!(service.store().device().mutations(), mutations, "{label}");
    }
    let _ = std::fs::remove_dir_all(dir);
}

#[test]
fn identity_local_hello_fences_after_grant_and_refuses_missing_member() {
    let dir = std::env::temp_dir().join(format!("flaminio-local-hello-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[82; 32]).unwrap();
    let pubkey = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    model.lock().unwrap().volume = Some(pb::Volume {
        use_profile: pb::UseProfile::Unknown as i32,
        initialization: Some(pb::InitializationState {
            state: pb::InitializationPhase::SealedRaw as i32,
            effective_profile: pb::UseProfile::Raw as i32,
            first_epoch: 1,
            ..Default::default()
        }),
        id: "v".into(),
        size_bytes: CHUNK,
        chunk_bytes: CHUNK,
        replicas: 1,
        min_isr: 1,
        epoch: 2,
        first_epoch: 1,
        target: "fl-a".into(),
        chunks: vec![pb::ChunkMeta {
            replicas: vec!["fl-a".into()],
            isr: vec!["fl-a".into()],
            isr_ver: 0,
            ..Default::default()
        }],
        ..Default::default()
    });
    let (mut engine, rx) = hand_driven(
        "fl-a",
        &ids["fl-a"],
        pubkey,
        model.clone(),
        quiet(),
        Some(Duration::from_millis(20)),
    );
    let deadline = Instant::now() + Duration::from_secs(10);
    while engine.service().store_generation() == 0 {
        assert!(
            Instant::now() < deadline,
            "store generation never registered"
        );
        pump(&mut engine, &rx);
        thread::sleep(Duration::from_millis(5));
    }
    attach(&mut engine, &rx, &signer, 2);
    assert_eq!(engine.service().volume_fence("v"), 2);
    assert!(!engine.service().store().chunks().is_empty());
    let _ = std::fs::remove_dir_all(dir);
}

fn identity_token(key: &Ed25519KeyPair, volume: &str, epoch: u64) -> Vec<u8> {
    let mut b = b"FLCT\x02".to_vec();
    b.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    b.extend_from_slice(volume.as_bytes());
    b.extend_from_slice(&epoch.to_be_bytes());
    b.extend_from_slice(&4u16.to_be_bytes());
    b.extend_from_slice(b"fl-a");
    b.extend_from_slice(&0i64.to_be_bytes());
    b.extend_from_slice(&1u64.to_be_bytes());
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

fn identity_hello(volume: &str, token: Vec<u8>, store: [u8; 16]) -> flaminio_net::frame::Frame {
    flaminio_net::frame::Frame::HelloIdentity {
        version: 4,
        profile: 0,
        mode: 0,
        req: 1,
        epoch: 4,
        session: 1,
        first_epoch: 1,
        volume: volume.into(),
        receiver_node: "fl-b".into(),
        expected_device_uuid: store,
        expected_store_generation: 1,
        token,
        size: 4 * CHUNK,
        chunk_size: CHUNK,
        chunks: vec![0],
    }
}

#[test]
fn ready_session_releases_pending_while_pending_hellos_stay_capped() {
    use flaminio_net::frame::Frame;
    use flaminio_net::session::{self};
    use futures_rustls::TlsConnector;
    use smol::Async;

    let dir = std::env::temp_dir().join(format!("flaminio-pending-ready-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[84; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    let addr = listener.local_addr().unwrap();
    let (tx, rx) = mpsc::channel();
    let net = test_net(
        clock(),
        "fl-b",
        &ids["fl-b"],
        listener,
        key,
        Arc::new(move |event| {
            let _ = tx.send(event);
        }),
    );
    net.set_store_generation(1);
    let connector = TlsConnector::from(ids["fl-a"].identity_client_config().unwrap());
    let store = [1; 16];
    let hello = identity_hello("ready", identity_token(&signer, "ready", 4), store);
    let mut ready = smol::block_on(async {
        let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
        session::connect_identity(io, &connector, LOCALHOST, TD, "fl-b", &hello, || true)
            .await
            .unwrap()
    });
    let replies = loop {
        if let net::NetEvent::Opened { replies, .. } =
            rx.recv_timeout(Duration::from_secs(2)).unwrap()
        {
            break replies;
        }
    };
    assert_eq!(net.admission().pending_count(), 1);
    replies
        .try_send(flaminio_node::replica::Reply::Send(Frame::FencedIdentity {
            req: 1,
            actual_device_uuid: store,
            actual_store_generation: 1,
            epoch: 4,
            session: 1,
            uncertain: vec![],
        }))
        .unwrap();
    smol::block_on(ready.recv()).unwrap();
    let deadline = Instant::now() + Duration::from_secs(2);
    while net.admission().pending_count() != 0 {
        assert!(Instant::now() < deadline, "Ready kept the pending slot");
        thread::sleep(Duration::from_millis(5));
    }

    let mut held = Vec::new();
    let mut pending_replies = Vec::new();
    for i in 0..flaminio_net::session::MAX_PENDING {
        let volume = format!("p{}", i / 2);
        let hello = identity_hello(&volume, identity_token(&signer, &volume, 4), store);
        let conn = smol::block_on(async {
            let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
            session::connect_identity(io, &connector, LOCALHOST, TD, "fl-b", &hello, || true)
                .await
                .unwrap()
        });
        held.push(conn);
        match rx.recv_timeout(Duration::from_secs(2)).unwrap() {
            net::NetEvent::Opened { replies, .. } => pending_replies.push(replies),
            net::NetEvent::Closed { .. } => panic!("pending Hello {i} closed"),
            _ => panic!("pending Hello {i} was not opened"),
        }
        assert_eq!(net.admission().pending_count(), i + 1);
    }
    assert_eq!(
        net.admission().pending_count(),
        flaminio_net::session::MAX_PENDING
    );
    let overflow = identity_hello("overflow", identity_token(&signer, "overflow", 4), store);
    let refused = smol::block_on(async {
        let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
        match session::connect_identity(io, &connector, LOCALHOST, TD, "fl-b", &overflow, || true)
            .await
        {
            Err(_) => true,
            Ok(mut conn) => conn.recv().await.is_err(),
        }
    });
    assert!(refused, "129th pending Hello must refuse");
    assert_eq!(
        net.admission().pending_count(),
        flaminio_net::session::MAX_PENDING
    );
    let _ = held;
    let _ = pending_replies;
    let _ = ready;
    let _ = std::fs::remove_dir_all(dir);
}

#[test]
fn valid_token_flood_is_bounded_per_authenticated_peer() {
    use flaminio_net::session;
    use futures_rustls::TlsConnector;
    use smol::Async;

    let dir = std::env::temp_dir().join(format!("flaminio-peer-flood-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[85; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    let addr = listener.local_addr().unwrap();
    let net = test_net(
        clock(),
        "fl-b",
        &ids["fl-b"],
        listener,
        key,
        Arc::new(|_| {}),
    );
    net.set_store_generation(1);
    let connector = TlsConnector::from(ids["fl-a"].identity_client_config().unwrap());
    let mut held = Vec::new();
    for _ in 0..flaminio_net::session::MAX_PREHELLO_PER_PEER {
        let conn = smol::block_on(async {
            let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
            session::connect_identity_tls(io, &connector, LOCALHOST, TD, "fl-b")
                .await
                .unwrap()
        });
        held.push(conn);
    }
    let deadline = Instant::now() + Duration::from_secs(2);
    while net.admission().prehello_peer_count("fl-a") < flaminio_net::session::MAX_PREHELLO_PER_PEER
    {
        assert!(Instant::now() < deadline, "peer pre-Hello charge missing");
        thread::sleep(Duration::from_millis(5));
    }
    let ninth = smol::block_on(async {
        let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
        session::connect_identity_tls(io, &connector, LOCALHOST, TD, "fl-b").await
    });
    if let Ok(mut conn) = ninth {
        let hello = identity_hello("v", identity_token(&signer, "v", 4), [1; 16]);
        assert!(smol::block_on(conn.send(&hello)).is_err() || smol::block_on(conn.recv()).is_err());
    }
    assert_eq!(
        net.admission().prehello_peer_count("fl-a"),
        flaminio_net::session::MAX_PREHELLO_PER_PEER
    );
    let _ = held;
    let _ = std::fs::remove_dir_all(dir);
}

#[test]
fn identity_tls_and_hello_deadlines_are_separate() {
    use flaminio_net::session;
    use futures_rustls::TlsConnector;
    use smol::Async;

    let dir = std::env::temp_dir().join(format!("flaminio-deadlines-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[86; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let listener = TcpListener::bind((LOCALHOST, 0)).unwrap();
    let addr = listener.local_addr().unwrap();
    let net = test_net(
        clock(),
        "fl-b",
        &ids["fl-b"],
        listener,
        key,
        Arc::new(|_| {}),
    );
    net.set_store_generation(1);

    let start = Instant::now();
    let stalled_tls = std::net::TcpStream::connect(addr).unwrap();
    let mut buf = [0u8; 1];
    let _ = stalled_tls.set_read_timeout(Some(Duration::from_secs(7)));
    let _ = std::io::Read::read(&mut &stalled_tls, &mut buf);
    let tls_elapsed = start.elapsed();
    assert!(
        tls_elapsed >= Duration::from_secs(4) && tls_elapsed < Duration::from_secs(7),
        "TLS deadline {tls_elapsed:?}"
    );

    let connector = TlsConnector::from(ids["fl-a"].identity_client_config().unwrap());
    let start = Instant::now();
    let mut conn = smol::block_on(async {
        let io = Async::<std::net::TcpStream>::connect(addr).await.unwrap();
        session::connect_identity_tls(io, &connector, LOCALHOST, TD, "fl-b")
            .await
            .unwrap()
    });
    let _ = smol::block_on(conn.recv());
    let hello_elapsed = start.elapsed();
    assert!(
        hello_elapsed >= Duration::from_secs(2) && hello_elapsed < Duration::from_secs(5),
        "Hello deadline {hello_elapsed:?}"
    );
    let _ = net;
    let _ = std::fs::remove_dir_all(dir);
}

const EXACT: u32 = 1;
const EXACT_NODES: [&str; 3] = ["fl-a", "fl-b", "fl-c"];

fn exact_ref(r: &pb::ReplicaRef) -> ReplicaRef {
    let node = EXACT_NODES.iter().position(|n| *n == r.node).unwrap();
    ReplicaRef::new(
        node as NodeId,
        flaminio_node::replica::parse_uuid(&r.device_uuid).unwrap(),
    )
}

fn exact_pb(r: ReplicaRef) -> pb::ReplicaRef {
    pb::ReplicaRef {
        node: EXACT_NODES[r.node as usize].into(),
        device_uuid: Uuid(r.store).to_string(),
    }
}

fn exact_chunk(m: &IdentityMetadata, chunk: u32) -> pb::ChunkMeta {
    let c = &m.volume(EXACT).unwrap().chunks[chunk as usize];
    let refs = |refs: &[ReplicaRef]| refs.iter().copied().map(exact_pb).collect::<Vec<_>>();
    let moving = c.moving_to.is_some();
    pb::ChunkMeta {
        isr_ver: c.isr_ver,
        replica_refs: refs(&c.replica_refs),
        isr_refs: refs(&c.isr_refs),
        moving_from_ref: c.moving_from.map(exact_pb),
        moving_to_ref: c.moving_to.map(exact_pb),
        released_refs: refs(&c.released),
        move_operation: if moving {
            c.move_operation.to_vec()
        } else {
            Vec::new()
        },
        move_kind: match (moving, c.replacement) {
            (false, _) => 0,
            (true, false) => pb::MoveKind::Move as i32,
            (true, true) => pb::MoveKind::Replacement as i32,
        },
        identity_schema: 2,
        initial_pending_refs: refs(&c.initial_pending),
        initial_operation: c.initial_operation.to_vec(),
        ..Default::default()
    }
}

fn exact_call(m: &mut Model, call: &Call) -> Option<Answer> {
    let exact = m.exact.as_mut()?;
    let refused = |why: &str| Answer::Failed {
        code: flaminio_metaclient::Code::FailedPrecondition,
        message: why.into(),
    };
    Some(match call {
        Call::RegisterNode(r) => {
            let n = r.node.as_ref().unwrap();
            let store = exact_ref(&pb::ReplicaRef {
                node: n.id.clone(),
                device_uuid: n.store_uuid.clone(),
            });
            exact.register_store(store.node, store.store).unwrap();
            m.stores.insert(n.id.clone(), n.store_uuid.clone());
            m.nodes.insert(n.id.clone(), n.address.clone());
            Answer::RegisterNode(pb::RegisterNodeResponse {})
        }
        Call::ListNodes(_) => Answer::ListNodes(pb::ListNodesResponse {
            nodes: (0..)
                .zip(EXACT_NODES)
                .filter_map(|(i, id)| {
                    Some(pb::Node {
                        id: id.into(),
                        address: m.nodes.get(id)?.clone(),
                        store_uuid: m.stores[id].clone(),
                        store_generation: exact.lifetime(i)?.generation,
                        ..Default::default()
                    })
                })
                .collect(),
        }),
        Call::GetVolume(_) => {
            let v = exact.volume(EXACT)?;
            Answer::GetVolume(pb::GetVolumeResponse {
                volume: Some(pb::Volume {
                    epoch: v.epoch,
                    first_epoch: v.first_epoch,
                    target: EXACT_NODES[v.target.unwrap_or(0) as usize].into(),
                    maintenance: v.hold == Hold::Maintenance,
                    min_isr: v.min_isr as u32,
                    identity_schema: 2,
                    chunks: (0..v.chunks.len() as u32)
                        .map(|i| exact_chunk(exact, i))
                        .collect(),
                    ..volume_on(v.chunks.len() as u64, &["fl-a", "fl-b"], "fl-a", v.epoch)
                }),
            })
        }
        Call::ChangeIsr(r) => {
            let refs = |refs: &[pb::ReplicaRef]| refs.iter().map(exact_ref).collect::<Vec<_>>();
            let changes: Vec<Change> = (r.changes.iter())
                .map(|c| Change {
                    chunk: c.chunk,
                    expected_ver: c.expected_ver,
                    isr: refs(&c.new_isr_refs),
                    replicas: c.change_replicas.then(|| refs(&c.new_replica_refs)),
                    operation: c.expected_move_operation.as_slice().try_into().ok(),
                })
                .collect();
            Answer::ChangeIsr(pb::ChangeIsrResponse {
                applied: exact.change_isr(EXACT, r.epoch, &changes),
                epoch: exact.volume(EXACT)?.epoch,
                chunks: changes
                    .iter()
                    .map(|c| exact_chunk(exact, c.chunk))
                    .collect(),
            })
        }
        Call::ReplaceReplicaStore(r) => {
            let done = exact.replace_store(ReplaceRequest {
                vol: EXACT,
                chunk: r.chunk,
                old: exact_ref(r.old_ref.as_ref().unwrap()),
                new: exact_ref(r.new_ref.as_ref().unwrap()),
                expected_ver: r.expected_ver,
                expected_generation: r.expected_store_generation,
                operation: r.operation.as_slice().try_into().unwrap(),
                profile: Profile::Ordinary,
            });
            Answer::ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse {
                applied: done.is_ok(),
                chunk: Some(exact_chunk(exact, r.chunk)),
                reason: done.err().unwrap_or_default().into(),
            })
        }
        Call::ListMaintenance(r) => {
            let node = EXACT_NODES.iter().position(|n| *n == r.node)? as NodeId;
            let named = exact
                .volume(EXACT)
                .filter(|v| v.hold == Hold::Maintenance && v.target == Some(node));
            Answer::ListMaintenance(pb::ListMaintenanceResponse {
                entries: Vec::from_iter(named.map(|v| pb::MaintenanceEntry {
                    volume: "v".into(),
                    epoch: v.epoch,
                })),
            })
        }
        Call::StartMaintenance(r) => {
            let node = EXACT_NODES.iter().position(|n| *n == r.node)? as NodeId;
            match exact.transition(EXACT, node, Transition::StartMaintenance) {
                Err(why) => refused(why),
                Ok(v) => {
                    let signer = m.signer.as_ref()?;
                    let token = token(signer, "v", v.epoch, &r.node);
                    Answer::StartMaintenance(pb::StartMaintenanceResponse {
                        volume: Some(pb::Volume {
                            maintenance: true,
                            ..volume_on(v.chunks.len() as u64, &[], &r.node, v.epoch)
                        }),
                        target_handoff: handoff(signer, &token),
                        token,
                    })
                }
            }
        }
        Call::EndMaintenance(r) => {
            let node = EXACT_NODES.iter().position(|n| *n == r.node)? as NodeId;
            let end = Transition::EndMaintenance { epoch: r.epoch };
            Answer::EndMaintenance(pb::EndMaintenanceResponse {
                applied: exact.transition(EXACT, node, end).is_ok(),
            })
        }
        // What `OpenReplicaGrant` and `FinishReplicaGrant` compare (meta/service/grant.go).
        Call::OpenReplicaGrant(r) => {
            let node = EXACT_NODES.iter().position(|n| *n == r.node)? as NodeId;
            let store = flaminio_node::replica::parse_uuid(&r.store_uuid);
            let life = exact.lifetime(node).unwrap();
            let current = exact.volume(EXACT).is_some_and(|v| {
                (v.epoch, v.first_epoch) == (r.epoch, r.first_epoch)
                    && (life.last_uuid, life.generation) == (store, r.store_generation)
            });
            if current {
                let opened = m.opened.entry(r.node.clone()).or_default();
                opened.push(r.chunks.clone());
                return None;
            }
            *m.refused.entry(r.node.clone()).or_default() += 1;
            refused("grant incarnation or epoch")
        }
        Call::FinishReplicaGrant(r) => {
            let open = m.grants.get(&r.grant)?;
            if exact.volume(EXACT)?.epoch == open.epoch {
                return None;
            }
            Answer::Failed {
                code: flaminio_metaclient::Code::Aborted,
                message: "grant authority changed".into(),
            }
        }
        Call::ListReleases(r) => {
            let store = exact_ref(r.r#ref.as_ref().unwrap());
            let listed = exact.volume(EXACT).map(|v| pb::VolumeReleases {
                volume: "v".into(),
                first_epoch: v.first_epoch,
                epoch: v.epoch,
                chunks: (0..)
                    .zip(&v.chunks)
                    .filter(|(i, c)| {
                        c.released.contains(&store) || *i == 0 && m.faulty == Some(store)
                    })
                    .map(|(chunk, c)| pb::ChunkRelease {
                        chunk,
                        revision: c.revision as i64,
                    })
                    .collect(),
                ..Default::default()
            });
            m.listings += 1;
            Answer::ListReleases(pb::ListReleasesResponse {
                volumes: listed
                    .filter(|v| !v.chunks.is_empty())
                    .into_iter()
                    .collect(),
                next_cursor: match m.sweeping {
                    true => m.listings.to_string(),
                    false => String::new(),
                },
            })
        }
        Call::ConfirmRelease(r) => {
            let store = exact_ref(r.r#ref.as_ref().unwrap());
            let done = (r.chunks.iter())
                .all(|c| exact.confirm_release(EXACT, c.chunk, store, c.revision as u64));
            match done {
                true => Answer::ConfirmRelease(pb::ConfirmReleaseResponse {}),
                false => refused("release"),
            }
        }
        Call::ReadReplicaGrantPage(r) => {
            let open = m.grants.get(&r.grant)?;
            let store = exact_ref(&pb::ReplicaRef {
                node: open.node.clone(),
                device_uuid: open.store_uuid.clone(),
            });
            let rows: Result<Vec<_>, _> = (open.chunks.iter())
                .map(|&chunk| {
                    let row = exact.select_role(EXACT, chunk, store)?;
                    let earned = !row.role.creates_empty();
                    Ok::<_, &'static str>(pb::SessionAssignment {
                        chunk,
                        role: row.role as i32,
                        r#ref: Some(exact_pb(store)),
                        operation: if earned {
                            Vec::new()
                        } else {
                            row.operation.to_vec()
                        },
                        chunk_version: row.chunk_version,
                        pending_initial_count: row.pending_initial_count,
                        ..Default::default()
                    })
                })
                .collect();
            match rows {
                Err(why) => refused(why),
                Ok(rows) => {
                    let start = (r.cursor as usize).min(rows.len());
                    let end = (start + 256).min(rows.len());
                    Answer::ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse {
                        assignments: rows[start..end].to_vec(),
                        next_cursor: end as u32,
                        complete: end == rows.len(),
                        request_digest: vec![2; 32],
                    })
                }
            }
        }
        Call::CompleteInitialReplicas(r) => {
            let rows: Vec<_> = (r.rows.iter())
                .map(|row| (row.chunk, row.expected_version))
                .collect();
            let operation = r.initial_operation.as_slice().try_into().unwrap();
            let store = exact_ref(r.r#ref.as_ref().unwrap());
            match exact.complete_initial(EXACT, store, operation, &rows, true) {
                Err("version") => Answer::Failed {
                    code: flaminio_metaclient::Code::Aborted,
                    message: "chunk version".into(),
                },
                Err(why) => refused(why),
                Ok(_) => Answer::CompleteInitialReplicas(Default::default()),
            }
        }
        _ => return None,
    })
}

/// A new volume of more chunks than one completion request may name opens on both its nodes,
/// although each completion changes the versions the other node's session read.
#[test]
fn a_new_volume_of_many_chunks_opens() {
    const CHUNKS: usize = 300;
    let dir = std::env::temp_dir().join(format!("flaminio-many-initial-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[92; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model {
        exact: Some(IdentityMetadata::default()),
        ..Default::default()
    }));
    let start = |name: &str| {
        // The timing of a real node: with the short one, a slow machine (the sanitizers on a
        // small CI runner) loses the lease while it opens so many chunks.
        start_node_timed(
            TcpListener::bind((LOCALHOST, 0)).unwrap(),
            [1; 16],
            name,
            &ids[name],
            key.clone(),
            model.clone(),
            store_of_size(8 * LARGE_STORE),
            Timing::default(),
        )
    };
    let (a, _b) = (start("fl-a"), start("fl-b"));
    wait_model(&model, "two registered nodes", |m| m.nodes.len() == 2);
    let refs = [0, 1].map(|n| ReplicaRef::new(n, [1; 16]));
    {
        let mut m = model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        exact
            .create_volume(
                EXACT,
                1,
                1,
                Profile::Ordinary,
                vec![refs.to_vec(); CHUNKS],
                [7; 16],
            )
            .unwrap();
        exact.attach(EXACT, 0).unwrap();
    }
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    a.io(
        1,
        Io::Write {
            offset: (CHUNKS as u64 - 1) * CHUNK,
            data: vec![9; 4096].into(),
        },
    );
    wait_model(&model, "every grant to be given back", |m| {
        m.grants.is_empty()
    });
    let m = model.lock().unwrap();
    let chunks = &m.exact.as_ref().unwrap().volume(EXACT).unwrap().chunks;
    assert_eq!(chunks.len(), CHUNKS);
    assert!(
        chunks
            .iter()
            .all(|c| c.initial_pending.is_empty() && c.isr_refs.len() == 2),
        "a copy is missing, or left the ISR"
    );
    drop(m);
    std::fs::remove_dir_all(dir).unwrap();
}

/// A node comes back with an empty store: every chunk is copied to it whole, holes and blocks
/// written before and after the loss, and the lost store is released. Then a move: its
/// destination creates its copy although the target made it a replica first.
#[test]
fn a_lost_store_is_rebuilt_and_a_replica_moves() {
    let dir = std::env::temp_dir().join(format!("flaminio-lost-store-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[90; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model {
        exact: Some(IdentityMetadata::default()),
        ..Default::default()
    }));
    let start = |name: &str| start_node(name, &ids[name], key.clone(), model.clone());
    let (a, b, c) = (start("fl-a"), start("fl-b"), start("fl-c"));
    wait_model(&model, "three registered nodes", |m| m.nodes.len() == 3);
    let [on_a, on_b, on_c] = [0, 1, 2].map(|n| ReplicaRef::new(n, [1; 16]));
    {
        let mut m = model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        exact
            .create_volume(
                EXACT,
                1,
                1,
                Profile::Ordinary,
                vec![vec![on_a, on_b]; 4],
                [7; 16],
            )
            .unwrap();
        exact.attach(EXACT, 0).unwrap();
    }
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    let write = |op: u64, chunk: u64, byte: u8| {
        let io = Io::Write {
            offset: chunk * CHUNK + 4096,
            data: vec![byte; 4096].into(),
        };
        a.io(op, io);
    };
    write(1, 0, 10);
    write(2, 1, 11);
    let chunks = |m: &Model| {
        m.exact
            .as_ref()
            .unwrap()
            .volume(EXACT)
            .unwrap()
            .chunks
            .clone()
    };
    // Losing the only member of an ISR would lose the chunk.
    wait_model(&model, "both nodes in sync", |m| {
        chunks(m).iter().all(|c| c.isr_refs == [on_a, on_b])
    });
    let address = model.lock().unwrap().nodes["fl-b"].clone();
    drop(b);
    // The last chunk stays unwritten.
    write(3, 1, 21);
    write(4, 2, 22);

    let new_b = ReplicaRef::new(1, [9; 16]);
    let b = start_node_at(
        TcpListener::bind(&address).unwrap(),
        new_b.store,
        "fl-b",
        &ids["fl-b"],
        key.clone(),
        model.clone(),
        store_with_uuid(256 * MIB, new_b.store),
    );
    wait_model(&model, "the lost store to be replaced", |m| {
        chunks(m).iter().all(|c| {
            c.moving_to.is_none()
                && c.replica_refs == [on_a, new_b]
                && c.isr_refs == [on_a, new_b]
                && c.released == [on_b]
        })
    });
    let expect = |node: &Node, chunk: u64, byte: u8| {
        let mut bytes = vec![0; 12288];
        bytes[4096..8192].fill(byte);
        assert_eq!(node.inspect(chunk * CHUNK, 12288), bytes, "chunk {chunk}");
    };
    for (chunk, byte) in [(0, 10), (1, 21), (2, 22), (3, 0)] {
        expect(&b, chunk, byte);
    }

    model
        .lock()
        .unwrap()
        .exact
        .as_mut()
        .unwrap()
        .begin_move(EXACT, 0, new_b, on_c, [8; 16])
        .unwrap();
    wait_model(&model, "the move", |m| {
        let c = &chunks(m)[0];
        c.moving_to.is_none() && c.isr_refs == [on_a, on_c]
    });
    expect(&c, 0, 10);
    write(5, 0, 30);
    expect(&c, 0, 30);
    drop((a, b, c));
    std::fs::remove_dir_all(dir).unwrap();
}

/// A volume whose client is gone, with a move from fl-b to fl-c: fl-c's maintenance target
/// carries it out, ends, and ends the record's maintenance. The next client reads what the last
/// one wrote.
#[test]
fn a_maintenance_target_moves_a_copy_then_ends() {
    let dir = std::env::temp_dir().join(format!("flaminio-maintenance-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[89; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model {
        exact: Some(IdentityMetadata::default()),
        signer: Some(Ed25519KeyPair::from_seed_unchecked(&[89; 32]).unwrap()),
        ..Default::default()
    }));
    let start = |name: &str| start_node(name, &ids[name], key.clone(), model.clone());
    let (a, b) = (start("fl-a"), start("fl-b"));
    wait_model(&model, "two registered nodes", |m| m.nodes.len() == 2);
    let [on_a, on_b, on_c] = [0, 1, 2].map(|n| ReplicaRef::new(n, [1; 16]));
    {
        let mut m = model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        let replicas = vec![vec![on_a, on_b]; 2];
        exact
            .create_volume(EXACT, 1, 1, Profile::Ordinary, replicas, [7; 16])
            .unwrap();
        exact.attach(EXACT, 0).unwrap();
    }
    let attached = attach_result(&a, &signer, token(&signer, "v", 2, "fl-a"));
    assert_eq!(attached, Ok(2));
    a.io(
        1,
        Io::Write {
            offset: 4096,
            data: vec![10; 4096].into(),
        },
    );
    let volume = |m: &Model| m.exact.as_ref().unwrap().volume(EXACT).unwrap().clone();
    wait_model(&model, "both nodes in sync", |m| {
        (volume(m).chunks.iter())
            .all(|c| c.isr_refs == [on_a, on_b] && c.initial_pending.is_empty())
    });
    a.inputs
        .send(Input::Detach {
            volume: "v".into(),
            generation: 1,
        })
        .unwrap();
    a.wait("detach", |o| matches!(o, Output::Detached { .. }));
    {
        let mut m = model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        exact.transition(EXACT, 0, Transition::Unhold).unwrap();
        exact.begin_move(EXACT, 0, on_b, on_c, [8; 16]).unwrap();
        exact
            .transition(EXACT, 2, Transition::AttachMaintenance)
            .unwrap();
    }

    let c = start("fl-c");
    let maintain = c.wait("the start", |o| matches!(o, Output::Maintain { .. }));
    let Output::Maintain {
        epoch,
        token: capability,
        handoff,
        ..
    } = maintain
    else {
        unreachable!()
    };
    assert_eq!(epoch, 4);
    let normal = flaminio_net::handoff::Purpose::Normal;
    let proof = key
        .verify_handoff(&capability.0, &handoff.0, &NONCE, normal)
        .unwrap();
    c.inputs
        .send(Input::Attach {
            volume: "v".into(),
            proof,
            generation: 1,
            kind: Kind::Maintenance,
        })
        .unwrap();
    c.wait("the target", |o| {
        matches!(o, Output::Attached { epoch: 4, .. })
    });
    c.wait("its end", |o| matches!(o, Output::Detached { .. }));
    wait_model(&model, "the end of the record's maintenance", |m| {
        volume(m).hold == Hold::Unheld
    });
    {
        let mut m = model.lock().unwrap();
        let v = volume(&m);
        assert_eq!((v.epoch, v.target), (4, Some(2)));
        let moved = &v.chunks[0];
        assert!(moved.moving_to.is_none());
        assert_eq!(moved.isr_refs, [on_a, on_c]);
        assert_eq!(moved.released, [on_b]);
        assert_eq!(v.chunks[1].isr_refs, [on_a, on_b]);
        m.exact.as_mut().unwrap().attach(EXACT, 2).unwrap();
    }
    let attached = attach_result(&c, &signer, token(&signer, "v", 5, "fl-c"));
    assert_eq!(attached, Ok(5));
    let read = Io::Read {
        offset: 0,
        len: 8192,
    };
    let mut bytes = vec![0; 8192];
    bytes[4096..].fill(10);
    assert_eq!(c.io(2, read), Some(bytes.clone()));
    assert_eq!(c.inspect(0, 8192), bytes);
    drop((a, b, c));
    std::fs::remove_dir_all(dir).unwrap();
}

/// fl-a attached to a volume of two chunks. Both replicas are in chunk 1's ISR, and with
/// `silent` only fl-a in chunk 0's, for fl-b does not answer from the start. The calls that
/// change an ISR are lost.
fn without_isr_changes(
    name: &str,
    silent: bool,
) -> (
    std::path::PathBuf,
    Ed25519KeyPair,
    Arc<Mutex<Model>>,
    [Node; 2],
) {
    let dir = std::env::temp_dir().join(format!("flaminio-{name}-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[84; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node("fl-a", &ids["fl-a"], key.clone(), model.clone());
    let b = start_node("fl-b", &ids["fl-b"], key, model.clone());
    both_registered(&model);
    let mut v = volume(&["fl-a", "fl-b"], 2);
    if silent {
        v.chunks[0].isr = vec!["fl-a".into()];
        deafen(&b, Duration::from_secs(60));
    }
    {
        let mut m = model.lock().unwrap();
        m.volume = Some(v);
        m.lose_isr_calls = true;
    }
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    (dir, signer, model, [a, b])
}

fn deafen(node: &Node, time: Duration) {
    node.inputs
        .send(Input::Deafen {
            until: Instant::now() + time,
        })
        .unwrap();
}

fn submit(node: &Node, op: u64, io: Io) {
    node.inputs
        .send(Input::Io {
            generation: 1,
            volume: "v".into(),
            op,
            io,
        })
        .unwrap();
}

/// Waits until `node`'s own replica holds `data`.
fn landed(node: &Node, offset: u64, data: &[u8]) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while node.inspect(offset, data.len() as u64) != data {
        assert!(Instant::now() < deadline, "the local copy");
        thread::sleep(Duration::from_millis(5));
    }
}

/// Fails if `op` is answered within `time`.
fn unanswered(node: &Node, op: u64, time: Duration) {
    let deadline = Instant::now() + time;
    while let Ok(o) = node
        .outputs
        .recv_timeout(deadline.saturating_duration_since(Instant::now()))
    {
        assert!(!matches!(o, Output::Done { op: d, .. } if d == op), "{o:?}");
    }
}

/// A write of one block in each chunk whose second piece fails. Its first piece is durable.
fn fail_second_piece(a: &Node, model: &Arc<Mutex<Model>>) {
    submit(
        a,
        1,
        Io::Write {
            offset: CHUNK - 4096,
            data: pattern(1, 8192).into(),
        },
    );
    wait_model(model, "the removal of fl-b", |m| m.lost_isr_calls > 0);
    landed(a, CHUNK - 4096, &pattern(1, 8192)[..4096]);
    unanswered(a, 1, Duration::from_millis(200));
    a.inputs
        .send(Input::Detach {
            volume: "v".into(),
            generation: 1,
        })
        .unwrap();
    match a.wait("the write", |o| matches!(o, Output::Done { op: 1, .. })) {
        Output::Done { result, permit, .. } => {
            assert!(result.is_err() && permit.is_none(), "{result:?}")
        }
        _ => unreachable!(),
    }
    model.lock().unwrap().lose_isr_calls = false;
}

/// A write is answered once, and with an error if any of its pieces failed, also when another
/// piece is durable (issue #84, S4).
#[test]
fn cross_chunk_error_never_reports_success() {
    let (dir, _signer, model, [a, b]) = without_isr_changes("cross-chunk", true);
    fail_second_piece(&a, &model);
    unanswered(&a, 1, Duration::from_millis(300));
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

/// The retry of a write that failed after one of its pieces landed succeeds, and is on every
/// replica (issue #84, S2).
#[test]
fn retry_after_partial_completion() {
    let (dir, signer, model, [a, b]) = without_isr_changes("retry-partial", true);
    fail_second_piece(&a, &model);
    deafen(&b, Duration::ZERO);
    model.lock().unwrap().volume.as_mut().unwrap().epoch = 3;
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 3, "fl-a")),
        Ok(3)
    );
    let (offset, len) = (CHUNK - 4096, 8192);
    let data = pattern(1, len);
    a.io(
        2,
        Io::Write {
            offset,
            data: data.clone().into(),
        },
    );
    assert!(a.io(3, Io::Read { offset, len }) == Some(data.clone()));
    wait_model(&model, "fl-b in both ISRs", |m| {
        let chunks = &m.volume.as_ref().unwrap().chunks;
        chunks.iter().all(|c| c.isr.len() == 2)
    });
    assert!(b.inspect(offset, len) == data);
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

/// A write, which is what the frontend makes of a FUA write too, is not answered while it is
/// durable on fl-a alone and fl-b's removal from the ISR is not committed. It is once the
/// removal is, although the service's reply to it is lost (issue #84, S2 and S3).
#[test]
fn fua_waits_for_effective_isr() {
    let (dir, _signer, model, [a, b]) = without_isr_changes("fua", false);
    a.io(
        9,
        Io::Write {
            offset: CHUNK,
            data: pattern(6, 4096).into(),
        },
    );
    deafen(&b, Duration::from_secs(60));
    let data = pattern(7, 4096);
    submit(
        &a,
        1,
        Io::Write {
            offset: CHUNK,
            data: data.clone().into(),
        },
    );
    wait_model(&model, "the removal of fl-b", |m| m.lost_isr_calls > 0);
    landed(&a, CHUNK, &data);
    // Longer than fl-a takes to ask again and to read the volume again.
    unanswered(&a, 1, Duration::from_millis(2500));
    assert_eq!(isr(&model)[1].len(), 2);
    {
        // The change is committed now; its replies go nowhere.
        let mut m = model.lock().unwrap();
        m.lose_isr_calls = false;
        m.hold_isr_replies = true;
    }
    match a.wait("the write", |o| matches!(o, Output::Done { op: 1, .. })) {
        Output::Done { result, .. } => assert_eq!(result, Ok(None)),
        _ => unreachable!(),
    }
    assert_eq!(isr(&model)[1], ["fl-a"]);
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

/// One operation on one block, between two instants: the value it wrote (each only once) or
/// read; 0 is the block's first content.
#[derive(Clone, Copy, Debug)]
struct BlockOp {
    write: bool,
    value: u64,
    start: u64,
    end: u64,
}

/// Whether one block's history is linearizable. With every value written once (Gibbons and
/// Korach, 1997): from the first end to the last start of the operations on one value, no other
/// value's such span overlaps, and none of the values whose operations all overlap one another
/// lies wholly inside such a span.
fn linearizable(ops: &[BlockOp]) -> bool {
    // value -> (first end, last start, start of its write)
    let mut values: BTreeMap<u64, (u64, u64, Option<u64>)> = BTreeMap::new();
    values.insert(0, (0, 0, Some(0)));
    for o in ops {
        let v = values.entry(o.value).or_insert((u64::MAX, 0, None));
        v.0 = v.0.min(o.end);
        v.1 = v.1.max(o.start);
        if o.write {
            v.2 = Some(o.start);
        }
    }
    // Nothing reads a value never written, or before its write starts.
    if ops
        .iter()
        .any(|o| values[&o.value].2.is_none_or(|w| o.end < w))
    {
        return false;
    }
    let spans: Vec<_> = values
        .values()
        .map(|&(end, start, _)| (end, start))
        .collect();
    spans.iter().enumerate().all(|(i, &(end, start))| {
        end >= start
            || spans
                .iter()
                .enumerate()
                .all(|(j, &(e, s))| i == j || s < end || start < e)
    })
}

#[test]
fn the_history_check_refuses_stale_and_torn_orders() {
    let op = |write, value, start, end| BlockOp {
        write,
        value,
        start,
        end,
    };
    let (w1, w2) = (op(true, 1, 1, 2), op(true, 2, 3, 4));
    assert!(linearizable(&[w1, w2, op(false, 2, 5, 6)]));
    assert!(linearizable(&[w1, w2, op(false, 1, 3, 5)]), "overlaps w2");
    assert!(!linearizable(&[w1, w2, op(false, 1, 5, 6)]), "stale");
    assert!(!linearizable(&[w1, op(false, 0, 3, 4)]), "lost");
    assert!(
        !linearizable(&[op(false, 1, 1, 2), op(true, 1, 3, 4)]),
        "early"
    );
    assert!(!linearizable(&[op(false, 9, 1, 2)]), "never written");
    // Two concurrent writes are seen in one order by every reader.
    let (x, y) = (op(true, 1, 1, 9), op(true, 2, 1, 9));
    let r = |v, t| op(false, v, t, t + 1);
    assert!(linearizable(&[x, y, r(1, 10), r(1, 12)]));
    assert!(!linearizable(&[x, y, r(1, 10), r(2, 12), r(1, 14)]));
}

/// Reads and writes that overlap across a chunk boundary, several at a time as from several
/// queues, through a replica's failure and return: each block's history is linearizable (issue
/// #84, S4). Nothing is promised about the blocks of one request together.
#[test]
fn overlapping_queue_history_is_per_block_linearizable() {
    const OPS: u64 = 300;
    const DEPTH: usize = 8;
    const BLOCKS: u64 = 6;
    const FIRST: u64 = CHUNK - 3 * 4096;
    let dir = std::env::temp_dir().join(format!("flaminio-history-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ids = identities(&dir);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[85; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let model = Arc::new(Mutex::new(Model::default()));
    let a = start_node("fl-a", &ids["fl-a"], key.clone(), model.clone());
    let b = start_node("fl-b", &ids["fl-b"], key, model.clone());
    both_registered(&model);
    model.lock().unwrap().volume = Some(volume(&["fl-a", "fl-b"], 2));
    assert_eq!(
        attach_result(&a, &signer, token(&signer, "v", 2, "fl-a")),
        Ok(2)
    );
    let mut state = 0x9e37_79b9_7f4a_7c15u64;
    let mut random = |n: u64| {
        state ^= state << 13;
        state ^= state >> 7;
        state ^= state << 17;
        state % n
    };
    let block = |value: u64| value.to_le_bytes().repeat(512);
    let mut history = vec![Vec::new(); BLOCKS as usize];
    let mut open = BTreeMap::new();
    let (mut now, mut next) = (0, 1);
    let deadline = Instant::now() + Duration::from_secs(30);
    // The operations end this many after fl-b has left both chunks' ISRs and is in both again.
    let mut last = None;
    loop {
        if last.is_none() {
            let m = model.lock().unwrap();
            let chunks = &m.volume.as_ref().unwrap().chunks;
            if chunks.iter().all(|c| c.isr_ver >= 2 && c.isr.len() == 2) {
                last = Some(next + OPS);
            }
        }
        let more = last.is_none_or(|l| next <= l);
        if !more && open.is_empty() {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "fl-b did not leave the ISRs and come back"
        );
        while more && open.len() < DEPTH {
            if next == OPS / 3 {
                deafen(&b, Duration::from_millis(800));
            }
            let first = random(BLOCKS);
            let count = 1 + random(BLOCKS - first);
            let write = random(2) == 0;
            now += 1;
            open.insert(next, (write, first, count, now));
            let (offset, len) = (FIRST + first * 4096, count * 4096);
            let io = if write {
                Io::Write {
                    offset,
                    data: block(next).repeat(count as usize).into(),
                }
            } else {
                Io::Read { offset, len }
            };
            submit(&a, next, io);
            next += 1;
        }
        let Output::Done { op, result, .. } =
            a.wait("an operation", |o| matches!(o, Output::Done { .. }))
        else {
            unreachable!()
        };
        now += 1;
        let (write, first, count, start) = open.remove(&op).expect("answered once");
        let data = result.unwrap_or_else(|e| panic!("op {op}: {e}"));
        for i in 0..count {
            let value = match &data {
                None => op,
                Some(d) => {
                    let got = &d[i as usize * 4096..][..4096];
                    let value = u64::from_le_bytes(got[..8].try_into().unwrap());
                    assert!(got == block(value), "a torn block");
                    value
                }
            };
            history[(first + i) as usize].push(BlockOp {
                write,
                value,
                start,
                end: now,
            });
        }
    }
    for (i, ops) in history.iter().enumerate() {
        assert!(linearizable(ops), "block {i}: {ops:?}");
    }
    drop((a, b));
    std::fs::remove_dir_all(dir).unwrap();
}

/// A session opened before a renewal of both nodes goes on; the ones opened after it present the
/// new certificates, each way.
#[test]
fn a_session_outlives_a_renewal() {
    use flaminio_net::frame::{ALPN_V4, Frame};
    use flaminio_net::session;
    use futures_rustls::{TlsAcceptor, TlsConnector, rustls::pki_types::CertificateDer};
    use smol::Async;
    use std::net::TcpStream;

    let dir = std::env::temp_dir().join(format!("flaminio-renewal-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let ca = test_ca(&dir);
    let ids = issue(&dir, &ca);
    let signer = Ed25519KeyPair::from_seed_unchecked(&[86; 32]).unwrap();
    let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
    let pairs = ["fl-a", "fl-b"].map(|node| ids[node].pair().unwrap());
    let [a, b] = &pairs;
    let spawn = |node: &str, pair: &Arc<flaminio_net::tls::Pair>, clock, listener| {
        let (tx, events) = mpsc::channel();
        let net = net::spawn(
            NetConfig {
                clock,
                trust_domain: TD.into(),
                local_node: node.into(),
                opened_store: [1; 16],
                store_generation: Arc::new(std::sync::atomic::AtomicU64::new(1)),
                server: Some(ServerSide {
                    listener,
                    tls: pair.server_config(&[ALPN_V4]).unwrap(),
                    token_key: key.clone(),
                }),
                client: Some(pair.client_config(&[ALPN_V4]).unwrap()),
            },
            Arc::new(move |event| {
                let _ = tx.send(event);
            }),
        );
        (net.unwrap(), events)
    };
    let listen = || TcpListener::bind((LOCALHOST, 0)).unwrap();
    let listener = listen();
    let addr = listener.local_addr().unwrap();
    let clock_a = clock();
    let (_net_b, events) = spawn("fl-b", b, clock(), listener);
    let (net_a, _events_a) = spawn("fl-a", a, clock_a.clone(), listen());

    // fl-b's data plane, as a peer that connects sees it: its certificate and an open session.
    let connector = TlsConnector::from(a.client_config(&[ALPN_V4]).unwrap());
    let open = |volume: &str| {
        let token = identity_token(&signer, volume, 4);
        let hello = identity_hello(volume, token, [1; 16]);
        let conn = smol::block_on(async {
            let io = Async::<TcpStream>::connect(addr).await.unwrap();
            session::connect_identity(io, &connector, LOCALHOST, TD, "fl-b", &hello, || true)
                .await
                .unwrap()
        });
        match events.recv_timeout(Duration::from_secs(5)).unwrap() {
            net::NetEvent::Opened { replies, .. } => (conn, replies),
            _ => panic!("the session of {volume} was not opened"),
        }
    };
    // fl-a's data plane, as a peer it connects to sees it: its certificate.
    let fake = listen();
    let fake_addr = fake.local_addr().unwrap();
    let acceptor = TlsAcceptor::from(b.server_config(&[ALPN_V4]).unwrap());
    let presented_by_a = |key: u64| -> CertificateDer<'static> {
        net_a.send(net::NetCommand::Connect {
            generation: clock_a.admit(clock_a.observer().sample().unwrap()).unwrap(),
            key,
            addr: fake_addr,
            node: "fl-b".into(),
            hello: Box::new(identity_hello("out", vec![], [1; 16])),
        });
        let (io, _) = fake.accept().unwrap();
        let tls = smol::block_on(acceptor.accept(Async::new(io).unwrap())).unwrap();
        tls.get_ref().1.peer_certificates().unwrap()[0].clone()
    };
    let read = |node: &str| {
        use futures_rustls::rustls::pki_types::pem::PemObject;
        CertificateDer::from_pem_file(&ids[node].cert).unwrap()
    };

    let (mut old, replies) = open("before");
    let (first_a, first_b) = (read("fl-a"), read("fl-b"));
    assert!(presented_by_a(1) == first_a);

    issue(&dir, &ca);
    for pair in &pairs {
        let events = pair.reload(std::time::SystemTime::now());
        assert!(
            matches!(events.as_slice(), [flaminio_net::tls::Event::PickedUp(_)]),
            "{events:?}"
        );
    }

    // The open session goes on, both ways, and was not closed.
    replies
        .try_send(flaminio_node::replica::Reply::Send(Frame::FencedIdentity {
            req: 1,
            actual_device_uuid: [1; 16],
            actual_store_generation: 1,
            epoch: 4,
            session: 1,
            uncertain: vec![],
        }))
        .unwrap();
    smol::block_on(async {
        assert!(matches!(
            old.recv().await.unwrap(),
            Frame::FencedIdentity { .. }
        ));
        old.send(&Frame::Heartbeat { req: 2 }).await.unwrap();
    });
    match events.recv_timeout(Duration::from_secs(5)).unwrap() {
        net::NetEvent::Request { frame, .. } => assert_eq!(frame, Frame::Heartbeat { req: 2 }),
        _ => panic!("the session did not go on"),
    }

    let (new, _replies) = open("after");
    let tls = new.into_inner();
    let presented_by_b = &tls.get_ref().1.peer_certificates().unwrap()[0];
    assert!(*presented_by_b == read("fl-b") && *presented_by_b != first_b);
    let renewed = presented_by_a(2);
    assert!(renewed == read("fl-a") && renewed != first_a);
    drop(replies);
    let _ = std::fs::remove_dir_all(dir);
}

/// Volume "v" of `chunks` chunks on fl-a and fl-b, attached on fl-a, and fl-c beside them.
struct ThreeNodes {
    dir: std::path::PathBuf,
    ids: BTreeMap<&'static str, Files>,
    signer: Ed25519KeyPair,
    key: TokenKey,
    model: Arc<Mutex<Model>>,
    a: Node,
    b: Option<Node>,
    c: Node,
    /// What fl-a has logged.
    log: std::cell::RefCell<Vec<String>>,
}

const ON: [ReplicaRef; 3] = [
    ReplicaRef {
        node: 0,
        store: [1; 16],
    },
    ReplicaRef {
        node: 1,
        store: [1; 16],
    },
    ReplicaRef {
        node: 2,
        store: [1; 16],
    },
];

fn exact_volume(m: &Model) -> flaminio_repl::meta::IdentityVolume {
    m.exact.as_ref().unwrap().volume(EXACT).unwrap().clone()
}

impl ThreeNodes {
    fn new(name: &str, seed: u8, chunks: usize) -> Self {
        Self::timed(name, seed, chunks, short())
    }

    /// With the timing of fl-a.
    fn timed(name: &str, seed: u8, chunks: usize, timing: Timing) -> Self {
        let dir = std::env::temp_dir().join(format!("flaminio-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let ids = identities(&dir);
        let signer = Ed25519KeyPair::from_seed_unchecked(&[seed; 32]).unwrap();
        let key = TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
        let model = Arc::new(Mutex::new(Model {
            exact: Some(IdentityMetadata::default()),
            sweeping: true,
            ..Default::default()
        }));
        let start = |name: &str| start_node(name, &ids[name], key.clone(), model.clone());
        let a = start_node_timed(
            TcpListener::bind((LOCALHOST, 0)).unwrap(),
            [1; 16],
            "fl-a",
            &ids["fl-a"],
            key.clone(),
            model.clone(),
            store(),
            timing,
        );
        let (b, c) = (start("fl-b"), start("fl-c"));
        wait_model(&model, "three registered nodes", |m| m.nodes.len() == 3);
        {
            let mut m = model.lock().unwrap();
            let exact = m.exact.as_mut().unwrap();
            let replicas = vec![vec![ON[0], ON[1]]; chunks];
            exact
                .create_volume(EXACT, 1, 1, Profile::Ordinary, replicas, [7; 16])
                .unwrap();
            exact.attach(EXACT, 0).unwrap();
        }
        let attached = attach_result(&a, &signer, token(&signer, "v", 2, "fl-a"));
        assert_eq!(attached, Ok(2));
        wait_model(&model, "both nodes in sync", |m| {
            (exact_volume(m).chunks.iter())
                .all(|c| c.isr_refs == [ON[0], ON[1]] && c.initial_pending.is_empty())
        });
        Self {
            dir,
            ids,
            signer,
            key,
            model,
            a,
            b: Some(b),
            c,
            log: Default::default(),
        }
    }

    /// Moves chunk 0 from fl-b to fl-c.
    fn move_chunk_0(&self) {
        let mut m = self.model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        exact.begin_move(EXACT, 0, ON[1], ON[2], [8; 16]).unwrap();
    }

    /// fl-b's sweep has deleted its copy of chunk 0 and confirmed.
    fn wait_deleted(&self) {
        wait_model(&self.model, "the move's end", |m| {
            exact_volume(m).chunks[0].replica_refs == [ON[0], ON[2]]
        });
        wait_model(&self.model, "the deletion of the released copy", |m| {
            exact_volume(m).chunks[0].released.is_empty()
        });
    }

    /// Restarts fl-b's engine on its store, at the same address.
    fn restart_b(&mut self) {
        let store = self.b.take().unwrap().stop();
        let listener = TcpListener::bind(&self.model.lock().unwrap().nodes["fl-b"]).unwrap();
        self.b = Some(start_node_at(
            listener,
            [1; 16],
            "fl-b",
            &self.ids["fl-b"],
            self.key.clone(),
            self.model.clone(),
            store,
        ));
    }

    fn b(&self) -> &Node {
        self.b.as_ref().unwrap()
    }

    /// A target on `node` that opens a session to fl-b, naming chunk 0: its connection and the
    /// chunks that the reply lists, or why it was refused.
    fn hello(&self, node: &str, epoch: u64) -> Result<(RawConn, Vec<u32>), String> {
        use flaminio_net::frame::Frame;
        let connector =
            futures_rustls::TlsConnector::from(self.ids[node].identity_client_config().unwrap());
        let mut hello = identity_hello("v", token(&self.signer, "v", epoch, node), [1; 16]);
        if let Frame::HelloIdentity { epoch: e, size, .. } = &mut hello {
            *e = epoch;
            *size = CHUNK;
        }
        let addr: std::net::SocketAddr =
            (self.model.lock().unwrap().nodes["fl-b"].parse()).unwrap();
        let ask = async {
            let io = smol::Async::<std::net::TcpStream>::connect(addr)
                .await
                .unwrap();
            let mut conn = flaminio_net::session::connect_identity(
                io,
                &connector,
                LOCALHOST,
                TD,
                "fl-b",
                &hello,
                || true,
            )
            .await
            .map_err(|e| e.to_string())?;
            match conn.recv().await.map_err(|e| e.to_string())? {
                Frame::FencedIdentity { uncertain, .. } => {
                    Ok((conn, uncertain.iter().map(|&(chunk, _)| chunk).collect()))
                }
                Frame::Refused { reason } => Err(reason),
                other => Err(format!("{other:?}")),
            }
        };
        smol::block_on(futures_lite::future::or(ask, async {
            smol::Timer::after(Duration::from_secs(3)).await;
            Err("no answer".into())
        }))
    }
}

type RawConn = flaminio_net::session::Conn<
    futures_rustls::client::TlsStream<smol::Async<std::net::TcpStream>>,
>;

fn copies(node: &Node) -> Vec<(u64, u64)> {
    let (reply, copies) = mpsc::channel();
    let volume = Some("v".into());
    node.inputs
        .send(Input::ListCopies { volume, reply })
        .unwrap();
    let copies = copies.recv_timeout(Duration::from_secs(10)).unwrap();
    copies.iter().map(|c| (c.index, c.fence)).collect()
}

/// What S10's fence-only record was for (docs/issues/13, decisions, "Settled before
/// implementation"): a node that deleted its last chunk of a volume, and restarted, has no fence.
/// An older target gets no session there all the same: every session needs a grant read then, and
/// the service gives none at an epoch that is not the volume's.
#[test]
fn an_older_target_is_refused_after_the_last_copy_and_its_fence_are_gone() {
    use flaminio_net::frame::Frame;
    let mut n = ThreeNodes::new("fence-gone", 77, 1);
    n.a.inputs
        .send(Input::Detach {
            volume: "v".into(),
            generation: 1,
        })
        .unwrap();
    n.a.wait("detach", |o| matches!(o, Output::Detached { .. }));
    {
        let mut m = n.model.lock().unwrap();
        m.exact.as_mut().unwrap().attach(EXACT, 2).unwrap();
    }
    let attached = attach_result(&n.c, &n.signer, token(&n.signer, "v", 3, "fl-c"));
    assert_eq!(attached, Ok(3));
    n.move_chunk_0();
    n.wait_deleted();

    // Until it restarts, the fence in memory refuses the older target before any grant. (One of
    // fl-a's own Hellos may have been refused while it detached.)
    let refused = |n: &ThreeNodes| n.model.lock().unwrap().refused.get("fl-b").copied();
    let before = refused(&n);
    assert!(n.hello("fl-a", 2).is_err());
    assert_eq!(refused(&n), before);

    n.restart_b();
    wait_model(&n.model, "another sweep", {
        let before = n.model.lock().unwrap().listings;
        move |m| m.listings > before + 3
    });
    assert_eq!(copies(n.b()), [], "a copy, or a fence, is left");
    let why = n.hello("fl-a", 2).err().expect("an older target's session");
    assert!(why.contains("grant"), "{why}");
    let by_service = Some(before.unwrap_or(0) + 1);
    assert_eq!(refused(&n), by_service, "not the service's refusal");
    assert_eq!(copies(n.b()), []);

    // The current target's session opens, though it names the chunk, and gives it nothing.
    let (mut conn, rows) = n.hello("fl-c", 3).unwrap();
    assert!(rows.is_empty(), "{rows:?}");
    let answer = smol::block_on(async {
        let read = Frame::Read {
            req: 2,
            chunk: 0,
            ext: flaminio_repl::extent::Extent::new(0, 1),
        };
        conn.send(&read).await.unwrap();
        futures_lite::future::or(async { conn.recv().await.unwrap() }, async {
            smol::Timer::after(Duration::from_secs(10)).await;
            panic!("the read of a chunk not held got no answer")
        })
        .await
    });
    let Frame::NotHeld {
        req,
        chunk,
        epoch,
        isr_ver,
        replicas,
        ..
    } = answer
    else {
        panic!("{answer:?}");
    };
    let record = exact_volume(&n.model.lock().unwrap()).chunks[0].clone();
    assert_eq!((req, chunk, epoch, isr_ver), (2, 0, 3, record.isr_ver));
    let nodes: Vec<_> = replicas.iter().map(|r| r.node.as_str()).collect();
    assert_eq!(nodes, ["fl-a", "fl-c"]);
    assert_eq!(copies(n.b()), [], "a session created a copy");
    drop(conn);

    // Without the service no target gets a session.
    n.model.lock().unwrap().cut_off = Some("fl-b".into());
    let before = n.model.lock().unwrap().opened["fl-b"].len();
    for (node, epoch) in [("fl-a", 2), ("fl-c", 3)] {
        assert!(n.hello(node, epoch).is_err(), "{node}: a session");
    }
    assert_eq!(n.model.lock().unwrap().opened["fl-b"].len(), before);
    n.restart_b();
    thread::sleep(Duration::from_millis(300));
    for (node, epoch) in [("fl-a", 2), ("fl-c", 3)] {
        assert!(n.hello(node, epoch).is_err(), "{node}: not registered yet");
    }
    let dir = n.dir.clone();
    drop(n);
    std::fs::remove_dir_all(dir).unwrap();
}

impl ThreeNodes {
    /// Moves chunk 0 to fl-c with fl-a's last change's answer lost: fl-b has deleted its copy,
    /// while fl-a, which reaches the service no more, still counts on it.
    fn cut_off_proposer(name: &str, seed: u8) -> Self {
        let n = Self::new(name, seed, 2);
        n.a.io(
            1,
            Io::Write {
                offset: 0,
                data: pattern(1, 4096).into(),
            },
        );
        n.a.io(
            2,
            Io::Write {
                offset: CHUNK,
                data: pattern(2, 4096).into(),
            },
        );
        n.model.lock().unwrap().cut_after_drop = Some(ON[1]);
        n.move_chunk_0();
        n.wait_deleted();
        assert_eq!(n.model.lock().unwrap().cut_off.as_deref(), Some("fl-a"));
        assert_eq!(copies(n.b()), [(1, 2)]);
        n
    }

    /// The lines of fl-a's log that say `what`.
    fn logged(&self, what: &str) -> usize {
        let mut log = self.log.borrow_mut();
        log.extend(self.a.log.try_iter());
        log.iter().filter(|line| line.contains(what)).count()
    }

    fn end(self) {
        let dir = self.dir.clone();
        drop(self);
        std::fs::remove_dir_all(dir).unwrap();
    }
}

const ADOPTED: &str = "v: chunk 0: fl-b says that it no longer holds it: adopted its drop";

/// S18: fl-b says that it no longer holds the chunk, and the writes go on without the service.
/// Its other chunk stays in sync: a write of it completes only with fl-b, as fl-a cannot change
/// the in-sync set.
fn writes_go_on(n: &ThreeNodes) {
    n.a.io(
        3,
        Io::Write {
            offset: 0,
            data: pattern(3, 4096).into(),
        },
    );
    assert_eq!(n.logged(ADOPTED), 1, "{:?}", n.log.borrow());
    n.a.io(
        4,
        Io::Write {
            offset: CHUNK,
            data: pattern(4, 4096).into(),
        },
    );
    assert_eq!(
        n.a.io(
            5,
            Io::Read {
                offset: 0,
                len: 4096
            }
        ),
        Some(pattern(3, 4096))
    );
    assert_eq!(n.c.inspect(0, 4096), pattern(3, 4096));
    assert_eq!(n.b().inspect(CHUNK, 4096), pattern(4, 4096));
    assert_eq!(copies(n.b()), [(1, 2)], "the chunk was created again");
}

/// Once the service confirms the drop, a new session names what is left to fl-b.
fn confirmed(n: &ThreeNodes) {
    let named = |m: &Model| m.opened["fl-b"].last().cloned();
    assert_eq!(named(&n.model.lock().unwrap()), Some(vec![0, 1]));
    let version = exact_volume(&n.model.lock().unwrap()).chunks[0].isr_ver;
    {
        // The answer to the drop sent again settles it, not a refresh.
        let mut m = n.model.lock().unwrap();
        (m.unread, m.cut_off) = (m.cut_off.take(), None);
    }
    wait_model(&n.model, "a session for chunk 1", |m| {
        named(m) == Some(vec![1])
    });
    let data = pattern(6, 4096);
    let write = Io::Write {
        offset: CHUNK,
        data: data.clone().into(),
    };
    n.a.io(6, write);
    assert_eq!(n.b().inspect(CHUNK, 4096), data);
    let record = exact_volume(&n.model.lock().unwrap()).chunks[0].clone();
    assert_eq!(record.isr_ver, version, "the drop was applied twice");
    assert_eq!(n.logged(TOO_EARLY), 0);
}

const TOO_EARLY: &str = "v: chunk 0: fl-b: it said that it was dropped before it was";

/// fl-b deletes its copy and quotes its drop, which never got to the service. fl-a goes on
/// without it, has the drop made when it reaches the service again, and the chunk can still
/// change: it moves back.
#[test]
fn a_drop_quoted_too_early_is_made_when_sent_again() {
    let n = ThreeNodes::new("too-early", 81, 2);
    {
        let mut m = n.model.lock().unwrap();
        m.lose_drop = Some(ON[1]);
        let forge: Forge = |c, _| {
            if c.replica_refs.iter().any(|r| r.node == "fl-b") {
                c.isr_ver += 1;
                c.replica_refs = [ON[0], ON[2]].map(exact_pb).into();
                c.isr_refs = c.replica_refs.clone();
                (c.moving_from_ref, c.moving_to_ref) = (None, None);
                c.move_operation.clear();
                c.move_kind = 0;
            }
        };
        m.forged = Some(("fl-b".into(), forge));
    }
    n.move_chunk_0();
    let deadline = Instant::now() + Duration::from_secs(30);
    while copies(n.b()) != [(1, 2)] {
        assert!(Instant::now() < deadline, "fl-b kept its copy");
        thread::sleep(Duration::from_millis(10));
    }
    let data = pattern(3, 4096);
    let write = Io::Write {
        offset: 0,
        data: data.clone().into(),
    };
    n.a.io(1, write);
    assert_eq!(n.logged(ADOPTED), 1, "{:?}", n.log.borrow());
    let before = exact_volume(&n.model.lock().unwrap()).chunks[0].clone();
    assert!(before.isr_refs.contains(&ON[1]), "the service has the drop");

    {
        let mut m = n.model.lock().unwrap();
        (m.cut_off, m.faulty, m.forged) = (None, None, None);
    }
    n.wait_deleted();
    let after = exact_volume(&n.model.lock().unwrap()).chunks[0].clone();
    assert_eq!(after.isr_ver, before.isr_ver + 1);
    let mut m = n.model.lock().unwrap();
    let exact = m.exact.as_mut().unwrap();
    exact.begin_move(EXACT, 0, ON[2], ON[1], [9; 16]).unwrap();
    drop(m);
    wait_model(&n.model, "the move back", |m| {
        let c = &exact_volume(m).chunks[0];
        c.replica_refs == [ON[0], ON[1]] && c.isr_refs == c.replica_refs
    });
    assert_eq!(n.logged(TOO_EARLY), 1, "{:?}", n.log.borrow());
    assert_eq!(n.b().inspect(0, 4096), data);
    n.end();
}

/// Docs/issues/45, S13 and S14: fl-b stops, leaves the ISRs and is declared failed. A move off it
/// completes without it. Back, and still failed, its session opens: it is resynced where the
/// records place it, and dropped there by the next move. It deletes both copies.
#[test]
fn a_failed_node_that_returns_is_resynced_then_dropped() {
    use flaminio_repl::node_state::{NodeState, NodeTransition};
    let mut n = ThreeNodes::new("failed-node", 82, 2);
    let write = |n: &ThreeNodes, op: u64, chunk: u64| {
        let offset = chunk * CHUNK;
        let data = pattern(op as u8, 4096).into();
        n.a.io(op, Io::Write { offset, data });
    };
    let address = n.model.lock().unwrap().nodes["fl-b"].clone();
    let store = n.b.take().unwrap().stop();
    write(&n, 1, 0);
    write(&n, 2, 1);
    {
        let mut m = n.model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        let status = exact.node_transition(1, NodeTransition::Fail).unwrap();
        assert_eq!(status.state, NodeState::Failed);
    }
    n.move_chunk_0();
    wait_model(&n.model, "the move off the stopped node", |m| {
        let c = &exact_volume(m).chunks[0];
        c.replica_refs == [ON[0], ON[2]] && c.isr_refs == c.replica_refs
    });
    assert_eq!(n.c.inspect(0, 4096), pattern(1, 4096));
    let volume = exact_volume(&n.model.lock().unwrap());
    assert_eq!(volume.chunks[1].isr_refs, [ON[0]]);

    n.b = Some(start_node_at(
        TcpListener::bind(&address).unwrap(),
        [1; 16],
        "fl-b",
        &n.ids["fl-b"],
        n.key.clone(),
        n.model.clone(),
        store,
    ));
    wait_model(&n.model, "fl-b back in chunk 1's ISR", |m| {
        exact_volume(m).chunks[1].isr_refs == [ON[0], ON[1]]
    });
    assert_eq!(n.b().inspect(CHUNK, 4096), pattern(2, 4096));
    {
        let mut m = n.model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        assert_eq!(exact.node_status(1).state, NodeState::Failed);
        exact.begin_move(EXACT, 1, ON[1], ON[2], [9; 16]).unwrap();
    }
    wait_model(&n.model, "both copies dropped and deleted", |m| {
        exact_volume(m).chunks.iter().all(|c| {
            c.isr_refs == [ON[0], ON[2]] && c.replica_refs == c.isr_refs && c.released.is_empty()
        })
    });
    assert_eq!(copies(n.b()), []);
    write(&n, 3, 1);
    assert_eq!(n.c.inspect(CHUNK, 4096), pattern(3, 4096));
    n.end();
}

#[test]
fn a_cut_off_proposer_adopts_its_change_from_the_deleted_copys_node() {
    let n = ThreeNodes::cut_off_proposer("cut-off", 78);
    writes_go_on(&n);
    confirmed(&n);
    n.end();
}

/// Neither a refresh nor a timeout helps the target.
fn patient() -> Timing {
    let hour = 3_600_000_000;
    Timing {
        meta_timeout: hour,
        request_timeout: hour,
        ..short()
    }
}

/// The same of the target's own copy, whose replica answers a write on the session that it has.
#[test]
fn a_target_adopts_the_drop_of_its_own_copy() {
    let n = ThreeNodes::timed("own-copy", 82, 2, patient());
    {
        let mut m = n.model.lock().unwrap();
        m.cut_after_drop = Some(ON[0]);
        let exact = m.exact.as_mut().unwrap();
        exact.begin_move(EXACT, 0, ON[0], ON[2], [8; 16]).unwrap();
    }
    wait_model(&n.model, "the deletion of fl-a's copy", |m| {
        let c = &exact_volume(m).chunks[0];
        !c.replica_refs.contains(&ON[0]) && c.released.is_empty()
    });
    wait_model(&n.model, "a refresh without an answer", |m| {
        m.cut_after_drop.is_none() && m.unread_once.is_none()
    });
    assert_eq!(copies(&n.a), [(1, 2)]);
    let sessions = || n.model.lock().unwrap().opened["fl-a"].len();
    let before = sessions();
    let data = pattern(1, 4096);
    let write = Io::Write {
        offset: 0,
        data: data.clone().into(),
    };
    n.a.io(1, write);
    let adopted = "v: chunk 0: fl-a says that it no longer holds it: adopted its drop";
    assert_eq!(n.logged(adopted), 1, "{:?}", n.log.borrow());
    assert_eq!(sessions(), before, "saved by a new session");
    let read = Io::Read {
        offset: 0,
        len: 4096,
    };
    assert_eq!(n.a.io(2, read), Some(data.clone()));
    assert_eq!(n.b().inspect(0, 4096), data);
    n.end();
}

/// A direct read of the target's own copy, deleted under it: the replica's answer is no change of
/// the target's, so the session fails at once, and the read goes to another member.
#[test]
fn a_direct_read_of_a_deleted_copy_goes_to_another_member() {
    let n = ThreeNodes::timed("direct-read", 83, 2, patient());
    let data = pattern(1, 4096);
    let write = Io::Write {
        offset: 0,
        data: data.clone().into(),
    };
    n.a.io(1, write);
    n.model.lock().unwrap().unread_once = Some("fl-a".into());
    wait_model(&n.model, "a refresh without an answer", |m| {
        m.unread_once.is_none()
    });
    {
        let mut m = n.model.lock().unwrap();
        let forge: Forge = |c, _| {
            c.isr_ver += 1;
            c.replica_refs = [ON[1], ON[2]].map(exact_pb).into();
            c.isr_refs = c.replica_refs.clone();
        };
        (m.faulty, m.forged) = (Some(ON[0]), Some(("fl-a".into(), forge)));
    }
    let deadline = Instant::now() + Duration::from_secs(30);
    while copies(&n.a) != [(1, 2)] {
        assert!(Instant::now() < deadline, "fl-a kept its copy");
        thread::sleep(Duration::from_millis(10));
    }
    let io = Io::ReadDirect {
        offset: 0,
        len: 4096,
    };
    let read = Input::Io {
        generation: 1,
        volume: "v".into(),
        op: 2,
        io,
    };
    n.a.inputs.send(read).unwrap();
    n.a.wait("the direct read", |o| {
        assert!(!matches!(o, Output::LocalRead(_)), "read a deleted copy");
        matches!(o, Output::Done { op: 2, result, .. } if result.is_ok())
    });
    let adopted = n.logged("adopted its drop");
    assert_eq!(adopted, 0, "{:?}", n.log.borrow());
    n.end();
}

/// fl-a's Hello names the chunk that fl-b deleted: its session opens, for the other chunk.
#[test]
fn a_reconnect_that_names_a_deleted_chunk_opens_its_session() {
    let mut n = ThreeNodes::cut_off_proposer("cut-off-restart", 79);
    n.restart_b();
    writes_go_on(&n);
    confirmed(&n);
    n.end();
}

/// A record that is no change of fl-a's fails the session, and nothing of it is adopted.
#[test]
fn a_record_that_the_target_did_not_propose_is_not_adopted() {
    let n = ThreeNodes::cut_off_proposer("forged", 80);
    let forges: [Forge; 5] = [
        |c, _| c.isr_ver -= 1,
        |c, _| c.isr_ver += 1,
        |_, epoch| *epoch += 1,
        |c, _| c.replica_refs[1].device_uuid = Uuid([9; 16]).to_string(),
        |c, _| {
            for refs in [&mut c.replica_refs, &mut c.isr_refs] {
                let moved = refs.iter_mut().find(|r| r.node == "fl-c");
                moved.unwrap().node = "fl-z".into();
            }
        },
    ];
    // fl-b opens a grant for each session that fl-a asks for once one has failed.
    let sessions = || n.model.lock().unwrap().opened["fl-b"].len();
    let write = Io::Write {
        offset: 0,
        data: pattern(3, 4096).into(),
    };
    n.model.lock().unwrap().forged = Some(("fl-b".into(), forges[0]));
    n.a.inputs
        .send(Input::Io {
            generation: 1,
            volume: "v".into(),
            op: 9,
            io: write,
        })
        .unwrap();
    for (i, forge) in forges.into_iter().enumerate() {
        n.model.lock().unwrap().forged = Some(("fl-b".into(), forge));
        // What fl-b cached of the last one is over.
        thread::sleep(Duration::from_millis(3100));
        let before = sessions();
        let deadline = Instant::now() + Duration::from_secs(20);
        while sessions() < before + 2 {
            assert!(Instant::now() < deadline, "forgery {i} did not fail it");
            thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(n.logged(ADOPTED), 0, "forgery {i} was adopted");
    }
    n.model.lock().unwrap().forged = None;
    let done = |o: &Output| matches!(o, Output::Done { op: 9, result, .. } if result.is_ok());
    n.a.wait("the write", done);
    writes_go_on(&n);
    n.end();
}
