//! Against the Go metadata service: run with `make meta-interop`, which starts one and sets
//! `FLAMINIO_META_INTEROP` (its address) and `FLAMINIO_META_INTEROP_DIR` (certificates). The
//! script has registered fl-a and fl-b, created volume `v` (2 chunks, RF 2) and attached it to
//! fl-a. A separate `bounded-isr` volume has 129 chunks, and `q` has limits. These tests are fl-a's data plane.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::mpsc;
use std::time::Duration;

use flaminio_metaclient::{Answer, Call, Config, MetaClient, call_blocking, pb};
use flaminio_net::tls::Files;
use flaminio_repl::meta::{
    ChunkMeta, Hold, MAX_CHANGES_PER_REQUEST, MetaReply, MetaRequest, VolumeMeta,
};
use flaminio_repl::replica::Replica;
use flaminio_repl::target::{Output, Target};
use flaminio_repl::types::{NodeId, Timing, Value};
use hyper_util::rt::TokioIo;
use prost::Message;
use tokio_rustls::TlsConnector;
use tokio_rustls::rustls::ClientConfig;
use tonic::transport::{Channel, Endpoint};

// Test-only admin methods are outside the data-plane client's normal RPC subset.
// Tags mirror api/proto/flaminio/meta/v1/meta.proto; Volume is the production decoder.
#[derive(Clone, PartialEq, Message)]
struct GeometryCreate {
    #[prost(string, tag = "1")]
    id: String,
    #[prost(uint64, tag = "2")]
    size_bytes: u64,
    #[prost(uint64, tag = "3")]
    chunk_bytes: u64,
    #[prost(uint32, tag = "4")]
    replicas: u32,
    #[prost(uint32, tag = "5")]
    min_isr: u32,
    #[prost(string, tag = "6")]
    prefer_node: String,
    #[prost(string, tag = "7")]
    failure_domain: String,
    #[prost(string, tag = "8")]
    failure_domain_policy: String,
    #[prost(int32, tag = "9")]
    use_profile: i32,
}

#[derive(Clone, PartialEq, Message)]
struct GeometryVolumeResponse {
    #[prost(message, optional, tag = "1")]
    volume: Option<pb::Volume>,
    #[prost(bool, tag = "2")]
    legacy_identity: bool,
}

#[derive(Clone, PartialEq, Message)]
struct GeometryCheck {
    #[prost(message, optional, tag = "1")]
    desired: Option<GeometryCreate>,
    #[prost(int64, tag = "2")]
    required_bytes: i64,
    #[prost(int64, tag = "3")]
    limit_bytes: i64,
}

#[derive(Clone, PartialEq, Message)]
struct GeometryAttach {
    #[prost(string, tag = "1")]
    volume: String,
    #[prost(string, tag = "2")]
    node: String,
    #[prost(int32, tag = "5")]
    use_profile: i32,
    #[prost(bytes, tag = "6")]
    target_nonce: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct GeometryAttachResponse {
    #[prost(message, optional, tag = "1")]
    volume: Option<pb::Volume>,
    #[prost(bytes, tag = "2")]
    token: Vec<u8>,
    #[prost(bytes, tag = "3")]
    target_handoff: Vec<u8>,
}

/// The store-identity reply envelope of docs/issues/90/budgets.md, written out here so that the
/// test does not depend on the admission code it checks.
fn identity_bound(chunks: u64, rf: u32) -> usize {
    (32_768 + chunks * (704 + 352 * (u64::from(rf) + 1))) as usize
}

fn nodes(refs: &[pb::ReplicaRef]) -> Vec<&str> {
    refs.iter().map(|r| r.node.as_str()).collect()
}

/// After activation a reply names exact stores only, never bare nodes.
fn assert_refs_only(c: &pb::ChunkMeta) {
    assert!(c.replicas.is_empty() && c.isr.is_empty());
    assert!(c.moving_from.is_empty() && c.moving_to.is_empty());
    for r in &c.replica_refs {
        assert_eq!(r.device_uuid.len(), 36);
    }
}

#[test]
#[ignore = "needs the production geometry fixture: make meta-interop"]
fn maximum_future_move_views_use_normal_four_mib_limits() {
    let addr = std::env::var("FLAMINIO_GEOMETRY_INTEROP").expect("set by make meta-interop");
    let cfg = config(vec![addr.clone()]);
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let channel = channel_of(&rt, "admin", &addr);
    let node = |i: u32| {
        let prefix = format!("n{i}-");
        format!("{prefix}{}", "x".repeat(128 - prefix.len()))
    };
    for (rf, count) in (1..=5).zip([2955, 2364, 1970, 1688, 1477]) {
        let prefix = format!("geometry-r{rf}-");
        let id = format!("{prefix}{}", "x".repeat(128 - prefix.len()));
        let budget = identity_bound(count, rf);
        let Answer::GetVolume(get) = call_blocking(
            &cfg,
            Call::GetVolume(pb::GetVolumeRequest {
                id: id.clone(),
                ..Default::default()
            }),
        )
        .unwrap() else {
            panic!("GetVolume RF{rf} failed")
        };
        assert!(get.encoded_len() <= budget);
        assert!(budget <= 4 << 20);
        let volume = get.volume.unwrap();
        assert_eq!(volume.chunks.len(), count as usize);
        assert_eq!(
            (volume.size_bytes, volume.chunk_bytes),
            (count << 30, 1 << 30)
        );
        assert_eq!((volume.replicas, volume.min_isr), (rf, rf));
        assert_eq!(volume.epoch, u64::MAX - 1);
        for chunk in &volume.chunks {
            assert_refs_only(chunk);
            assert_eq!(
                nodes(&chunk.replica_refs),
                (0..=rf).map(node).collect::<Vec<_>>()
            );
            assert_eq!(chunk.isr_refs, chunk.replica_refs);
            assert_eq!(chunk.isr_ver, u64::MAX);
            assert_eq!(
                (&chunk.moving_from_ref, &chunk.moving_to_ref),
                (
                    &Some(chunk.replica_refs[0].clone()),
                    &Some(chunk.replica_refs[rf as usize].clone())
                )
            );
        }
        let desired = GeometryCreate {
            id: id.clone(),
            size_bytes: volume.size_bytes,
            chunk_bytes: volume.chunk_bytes,
            replicas: rf,
            min_isr: rf,
            ..Default::default()
        };
        let created: GeometryVolumeResponse = rt.block_on(geometry_unary(
            channel.clone(),
            "CreateVolume",
            desired.clone(),
        ));
        assert!(created.encoded_len() <= budget);
        assert_eq!(created.volume.as_ref(), Some(&volume));
        let checked: GeometryVolumeResponse = rt.block_on(geometry_unary(
            channel.clone(),
            "CheckCreateVolume",
            GeometryCheck {
                desired: Some(desired),
                required_bytes: volume.size_bytes as i64,
                limit_bytes: volume.size_bytes as i64,
            },
        ));
        assert!(!checked.legacy_identity);
        assert_eq!(checked.volume.as_ref(), Some(&volume));
        assert!(checked.encoded_len() <= budget);
        let attached: GeometryAttachResponse = rt.block_on(geometry_unary(
            channel.clone(),
            "Attach",
            GeometryAttach {
                volume: id.clone(),
                node: node(0),
                target_nonce: vec![1; 32],
                use_profile: 0,
            },
        ));
        assert!(attached.encoded_len() <= budget);
        assert!(!attached.token.is_empty());
        assert_eq!(attached.target_handoff.len(), 134);
        assert_eq!(&attached.target_handoff[..6], b"FLCH\x01\x01");
        assert_eq!(&attached.target_handoff[6..38], &[1; 32]);
        let mut expected = volume;
        expected.epoch = u64::MAX;
        // The omitted ordinary profile seals the old Unknown fixture as Raw atomically.
        let initialization = expected.initialization.as_mut().unwrap();
        initialization.state = 1;
        initialization.effective_profile = 1;
        assert!(
            attached.volume.as_ref() == Some(&expected),
            "RF{rf} Attach view mismatch"
        );
        let Answer::GetVolume(after) = call_blocking(
            &cfg,
            Call::GetVolume(pb::GetVolumeRequest {
                id,
                ..Default::default()
            }),
        )
        .unwrap() else {
            panic!("GetVolume after Attach RF{rf}")
        };
        assert_eq!(after.volume, Some(expected));
        eprintln!(
            "geometry interop RF{rf}: N={count}, encoded Attach={}, B={budget}, limit={}",
            attached.encoded_len(),
            4 << 20
        );
    }
}

async fn geometry_unary<Req, Resp>(
    channel: tonic::transport::Channel,
    method: &'static str,
    request: Req,
) -> Resp
where
    Req: Message + Send + Sync + 'static,
    Resp: Message + Default + Send + Sync + 'static,
{
    // Exercise all wrappers with the same explicit production limit; never raise the
    // receive limit just to make the maximum fixture fit.
    let mut grpc = tonic::client::Grpc::new(channel)
        .max_decoding_message_size(4 << 20)
        .max_encoding_message_size(4 << 20);
    grpc.ready().await.unwrap();
    let path = format!("/flaminio.meta.v1.MetadataService/{method}")
        .parse()
        .unwrap();
    grpc.unary(
        tonic::Request::new(request),
        path,
        tonic_prost::ProstCodec::default(),
    )
    .await
    .unwrap()
    .into_inner()
}

#[test]
#[ignore = "needs the production geometry fixture: make meta-interop"]
fn maximum_initialization_replies_use_real_service_and_normal_limits() {
    let addr = std::env::var("FLAMINIO_GEOMETRY_INTEROP").unwrap();
    let cfg = config(vec![addr.clone()]);
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let admin = channel_of(&rt, "admin", &addr);
    let agent = channel_of(&rt, "geometry-agent", &addr);
    let node = format!("n0-{}", "x".repeat(125));
    let operation = "12345678-1234-4234-8234-123456789abc";
    for (rf, count) in (1..=5).zip([2955, 2364, 1970, 1688, 1477]) {
        let prefix = format!("initialization-r{rf}-");
        let id = format!("{prefix}{}", "x".repeat(128 - prefix.len()));
        let budget = identity_bound(count, rf);
        let check_size = |size| {
            assert!(size <= budget);
            assert!(size <= 4 << 20);
        };
        let assert_view = |v: &pb::Volume, state, epoch, history| {
            assert_eq!(v.id, id);
            assert_eq!(v.id.len(), 128);
            assert_eq!(v.target, node);
            assert_eq!(v.epoch, epoch);
            assert_eq!(v.use_profile, 2);
            assert_eq!(v.chunks.len(), count as usize);
            let i = v.initialization.as_ref().unwrap();
            assert_eq!(
                (i.state, i.first_epoch, i.effective_profile, i.epoch),
                (state, u64::MAX - 3, 2, history)
            );
            if history != 0 {
                assert_eq!(i.operation, operation);
                assert_eq!(i.node, node);
            }
            for c in &v.chunks {
                assert_refs_only(c);
                assert_eq!(c.replica_refs.len(), rf as usize + 1);
                assert_eq!(c.isr_refs, c.replica_refs);
                assert_eq!(c.isr_ver, u64::MAX);
                assert_eq!(c.moving_from_ref.as_ref().unwrap().node.len(), 128);
                assert_eq!(c.moving_to_ref.as_ref().unwrap().node.len(), 128);
                for r in &c.replica_refs {
                    assert_eq!(r.node.len(), 128);
                }
            }
        };
        let desired = GeometryCreate {
            id: id.clone(),
            size_bytes: count << 30,
            chunk_bytes: 1 << 30,
            replicas: rf,
            min_isr: rf,
            prefer_node: node.clone(),
            failure_domain: "zone".into(),
            failure_domain_policy: "bestEffort".into(),
            use_profile: 2,
        };
        let created: GeometryVolumeResponse = rt.block_on(geometry_unary(
            admin.clone(),
            "CreateVolume",
            desired.clone(),
        ));
        check_size(created.encoded_len());
        assert_view(created.volume.as_ref().unwrap(), 2, u64::MAX - 2, 0);
        let checked: GeometryVolumeResponse = rt.block_on(geometry_unary(
            admin.clone(),
            "CheckCreateVolume",
            GeometryCheck {
                desired: Some(desired),
                required_bytes: (count << 30) as i64,
                limit_bytes: (count << 30) as i64,
            },
        ));
        check_size(checked.encoded_len());
        assert_view(checked.volume.as_ref().unwrap(), 2, u64::MAX - 2, 0);
        let prepared: pb::VolumeResponse = rt.block_on(geometry_unary(
            admin.clone(),
            "PrepareVolumeUse",
            pb::PrepareVolumeUseRequest {
                volume: id.clone(),
                node: node.clone(),
                first_epoch: u64::MAX - 3,
                profile: 2,
            },
        ));
        check_size(prepared.encoded_len());
        assert_view(prepared.volume.as_ref().unwrap(), 2, u64::MAX - 2, 0);
        let mut request = pb::InitializationRequest {
            volume: id.clone(),
            node: node.clone(),
            first_epoch: u64::MAX - 3,
            expected_epoch: u64::MAX - 2,
            operation: operation.into(),
            target_nonce: vec![7; 32],
        };
        let reserved: pb::InitializationResponse = rt.block_on(geometry_unary(
            agent.clone(),
            "ReserveInitialization",
            request.clone(),
        ));
        check_size(reserved.encoded_len());
        assert_view(
            reserved.volume.as_ref().unwrap(),
            3,
            u64::MAX - 1,
            u64::MAX - 1,
        );
        assert_eq!(reserved.operation, operation);
        assert_eq!(reserved.epoch, u64::MAX - 1);
        let credentials = reserved.credentials.as_ref().unwrap();
        assert_eq!(
            (
                credentials.replica_token.len(),
                credentials.initializer_ticket.len(),
                credentials.target_handoff.len()
            ),
            (353, 362, 134)
        );
        assert_eq!(&credentials.replica_token[..5], b"FLCT\x02");
        assert_eq!(&credentials.initializer_ticket[..5], b"FLCI\x01");
        assert_eq!(&credentials.target_handoff[..6], b"FLCH\x01\x02");
        assert_eq!(&credentials.target_handoff[6..38], &[7; 32]);
        request.expected_epoch = u64::MAX - 1;
        let mut read = request.clone();
        read.expected_epoch = 0;
        read.target_nonce.clear();
        let get: pb::InitializationResponse =
            rt.block_on(geometry_unary(agent.clone(), "GetInitialization", read));
        check_size(get.encoded_len());
        assert!(get.credentials.is_none());
        assert_view(get.volume.as_ref().unwrap(), 3, u64::MAX - 1, u64::MAX - 1);
        let started: pb::InitializationResponse = rt.block_on(geometry_unary(
            agent.clone(),
            "StartInitialization",
            request.clone(),
        ));
        check_size(started.encoded_len());
        assert!(started.credentials.is_none());
        assert_view(
            started.volume.as_ref().unwrap(),
            4,
            u64::MAX - 1,
            u64::MAX - 1,
        );
        let finished: pb::VolumeResponse = rt.block_on(geometry_unary(
            agent.clone(),
            "FinishInitialization",
            request,
        ));
        check_size(finished.encoded_len());
        assert_view(
            finished.volume.as_ref().unwrap(),
            5,
            u64::MAX - 1,
            u64::MAX - 1,
        );
        let attached: GeometryAttachResponse = rt.block_on(geometry_unary(
            admin.clone(),
            "Attach",
            GeometryAttach {
                volume: id.clone(),
                node: node.clone(),
                use_profile: 2,
                target_nonce: vec![8; 32],
            },
        ));
        check_size(attached.encoded_len());
        assert_view(attached.volume.as_ref().unwrap(), 5, u64::MAX, u64::MAX - 1);
        assert_eq!(
            (attached.token.len(), attached.target_handoff.len()),
            (353, 134)
        );
        assert_eq!(&attached.target_handoff[..6], b"FLCH\x01\x01");
        let Answer::GetVolume(after) = call_blocking(
            &cfg,
            Call::GetVolume(pb::GetVolumeRequest {
                id,
                ..Default::default()
            }),
        )
        .unwrap() else {
            panic!("production GetVolume")
        };
        check_size(after.encoded_len());
        assert_eq!(after.volume, attached.volume);
        eprintln!(
            "initialization interop RF{rf} N{count} Reserve={} Attach={} B={budget} cap={}",
            reserved.encoded_len(),
            attached.encoded_len(),
            4 << 20
        );
    }
}

/// Held by the tests that name both nodes' stores: one of them replaces a store.
static STORES: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn config(endpoints: Vec<String>) -> Config {
    config_of("fl-a", endpoints)
}

/// Presents `name`'s certificate.
fn tls_of(name: &str) -> std::sync::Arc<ClientConfig> {
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").expect("set by make meta-interop");
    let dir = std::path::Path::new(&dir);
    let files = Files {
        cert: dir.join(format!("{name}.crt")),
        key: dir.join(format!("{name}.key")),
        ca: dir.join("ca/ca.crt"),
    };
    files.pair().unwrap().client_config(&[b"h2"]).unwrap()
}

/// A channel for the methods the data plane's client does not have.
fn channel_of(rt: &tokio::runtime::Runtime, name: &str, addr: &str) -> Channel {
    let (tls, to) = (TlsConnector::from(tls_of(name)), addr.to_string());
    let connector = tower::service_fn(move |_| {
        let (tls, to) = (tls.clone(), to.clone());
        async move {
            let tcp = tokio::net::TcpStream::connect(to).await?;
            let tls = tls.connect("127.0.0.1".try_into().unwrap(), tcp).await?;
            std::io::Result::Ok(TokioIo::new(tls))
        }
    });
    let endpoint = Endpoint::from_shared(format!("https://{addr}")).unwrap();
    rt.block_on(endpoint.connect_with_connector(connector))
        .unwrap()
}

fn config_of(node: &str, endpoints: Vec<String>) -> Config {
    Config {
        endpoints,
        tls: tls_of(node),
        trust_domain: "lab".into(),
        timeout: Duration::from_secs(3),
    }
}

#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn interop_with_the_go_service() {
    let _stores = STORES.lock().unwrap_or_else(|e| e.into_inner());
    let addr = std::env::var("FLAMINIO_META_INTEROP").expect("set by make meta-interop");
    // Two dead endpoints first: one that never answers (a partition: the connection is accepted
    // by the kernel, then nothing) and one that refuses. A call tries at most two endpoints
    // (docs/issues/90), so the first fails and the client's next one reaches the live service.
    let silent = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(
        config(vec![
            silent.local_addr().unwrap().to_string(),
            "127.0.0.1:1".into(),
            addr.clone(),
        ]),
        move |_, answer| {
            let _ = tx.send(answer);
        },
    )
    .unwrap();
    let get = |id| {
        client.call(
            id,
            Call::GetVolume(pb::GetVolumeRequest {
                id: "v".into(),
                ..Default::default()
            }),
        );
        rx.recv_timeout(Duration::from_secs(10)).unwrap()
    };
    assert!(matches!(get(1), Answer::Failed { .. }));
    let cfg = config(vec![addr]);
    let Answer::GetVolume(r) = get(2) else {
        panic!("GetVolume failed");
    };
    let v = r.volume.unwrap();
    // Attached once: the epoch after its first, the revision of its claim, which the in-memory
    // store starts at the clock (docs/issues/30).
    let epoch = v.epoch;
    assert!(epoch > 1, "epoch {epoch}");
    assert_eq!((v.target.as_str(), v.chunks.len()), ("fl-a", 2));
    assert_eq!(
        (v.size_bytes, v.chunk_bytes, v.replicas, v.min_isr),
        (2 << 20, 1 << 20, 2, 1)
    );
    let c0 = v.chunks[0].clone();
    assert_refs_only(&c0);
    assert_eq!(nodes(&c0.isr_refs), ["fl-a", "fl-b"]);

    // As the target, shrink chunk 0's ISR.
    let change = |expected_ver: u64, new_isr_refs: Vec<pb::ReplicaRef>| {
        Call::ChangeIsr(pb::ChangeIsrRequest {
            volume: "v".into(),
            epoch,
            changes: vec![pb::IsrChange {
                chunk: 0,
                expected_ver,
                new_isr_refs,
                ..Default::default()
            }],
        })
    };
    let Answer::ChangeIsr(r) =
        call_blocking(&cfg, change(0, vec![c0.replica_refs[0].clone()])).unwrap()
    else {
        panic!("ChangeIsr failed");
    };
    assert!(r.applied);
    assert_eq!(
        (r.epoch, r.chunks[0].isr_ver, r.chunks[0].isr_refs.len()),
        (epoch, 1, 1)
    );
    // A retry is refused and shows the result.
    let Answer::ChangeIsr(r) =
        call_blocking(&cfg, change(0, vec![c0.replica_refs[0].clone()])).unwrap()
    else {
        panic!("ChangeIsr failed");
    };
    assert!(!r.applied);
    assert_eq!(r.chunks[0].isr_ver, 1);

    let Answer::ListNodes(l) =
        call_blocking(&cfg, Call::ListNodes(pb::ListNodesRequest {})).unwrap()
    else {
        panic!("ListNodes failed");
    };
    // fl-a heartbeats itself, naming the store it opened, and may not heartbeat fl-b.
    let own = l.nodes.iter().find(|n| n.id == "fl-a").unwrap();
    assert_eq!(own.store_uuid, c0.replica_refs[0].device_uuid);
    let hb = |node: &str, store_uuid: &str, store_generation| {
        let request = pb::NodeHeartbeatRequest {
            node: node.into(),
            store_uuid: store_uuid.into(),
            store_generation,
            capacity: Some(REPORT),
        };
        call_blocking(&cfg, Call::NodeHeartbeat(request)).unwrap()
    };
    let (uuid, generation) = (own.store_uuid.as_str(), own.store_generation);
    assert!(
        matches!(hb("fl-a", uuid, generation), Answer::NodeHeartbeat(h) if h.ttl_seconds == 10)
    );
    for (answer, want) in [
        (hb("fl-a", "", 0), tonic::Code::InvalidArgument),
        (
            hb("fl-a", uuid, generation + 1),
            tonic::Code::FailedPrecondition,
        ),
        (hb("fl-b", uuid, generation), tonic::Code::PermissionDenied),
    ] {
        assert!(matches!(answer, Answer::Failed { code, .. } if code == want));
    }
    let Answer::ListNodes(after) =
        call_blocking(&cfg, Call::ListNodes(pb::ListNodesRequest {})).unwrap()
    else {
        panic!("ListNodes failed");
    };
    let own = after.nodes.iter().find(|n| n.id == "fl-a").unwrap();
    let capacity = own.capacity.expect("a node's capacity");
    assert_eq!(capacity.report, Some(REPORT));
    assert!(capacity.ledger, "{capacity:?}");
    let mut nodes: Vec<(String, String)> = l.nodes.into_iter().map(|n| (n.id, n.address)).collect();
    nodes.sort();
    assert_eq!(
        nodes,
        vec![
            ("fl-a".into(), "fl-a:7410".into()),
            ("fl-b".into(), "fl-b:7410".into())
        ]
    );
    eprintln!("interop: GetVolume, ChangeIsr (applied, then refused), heartbeats, ListNodes: ok");
}

/// The script made `q` with these limits, through `flaminio-meta create`.
#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn volume_limits_with_the_go_service() {
    let addr = std::env::var("FLAMINIO_META_INTEROP").expect("set by make meta-interop");
    let cfg = config(vec![addr.clone()]);
    let get = |enforces_qos| {
        let id = "q".into();
        call_blocking(
            &cfg,
            Call::GetVolume(pb::GetVolumeRequest { id, enforces_qos }),
        )
        .unwrap()
    };
    let refused = get(false);
    let text = "volume q has a QoS policy and this data plane does not enforce it";
    assert!(
        matches!(
            &refused,
            Answer::Failed { code: tonic::Code::FailedPrecondition, message } if message == text
        ),
        "{refused:?}"
    );
    let answer = get(true);
    let Answer::GetVolume(r) = answer else {
        panic!("GetVolume failed: {answer:?}");
    };
    let qos = Some(pb::QosPolicy {
        iops: 101,
        bytes_per_second: 2 << 20,
        burst_iops: 303,
        burst_bytes: 4 << 20,
    });
    assert_eq!(r.volume.unwrap().qos, qos);

    // The same create again is answered only if the service reads the same limits in it.
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let again: GeometryVolumeResponse = rt.block_on(geometry_unary(
        channel_of(&rt, "admin", &addr),
        "CreateVolume",
        pb::CreateVolumeRequest {
            id: "q".into(),
            size_bytes: 2 << 20,
            chunk_bytes: 1 << 20,
            replicas: 2,
            min_isr: 1,
            qos,
            ..Default::default()
        },
    ));
    assert_eq!(again.volume.unwrap().qos, qos);
    eprintln!("interop: a limited volume, refused without enforces_qos: ok");
}

const BATCH_VOLUME: &str = "bounded-isr";
const CORE_VOLUME: u32 = 1;

fn node_id(node: &str) -> NodeId {
    match node {
        "fl-a" => 0,
        "fl-b" => 1,
        _ => panic!("unexpected fixture node {node}"),
    }
}

fn chunk_meta(chunk: &pb::ChunkMeta) -> ChunkMeta {
    ChunkMeta {
        replicas: chunk
            .replica_refs
            .iter()
            .map(|r| node_id(&r.node))
            .collect(),
        isr: chunk.isr_refs.iter().map(|r| node_id(&r.node)).collect(),
        isr_ver: chunk.isr_ver,
        moving: chunk
            .moving_from_ref
            .as_ref()
            .zip(chunk.moving_to_ref.as_ref())
            .map(|(from, to)| (node_id(&from.node), node_id(&to.node))),
    }
}

fn volume_meta(volume: &pb::Volume) -> VolumeMeta {
    VolumeMeta {
        epoch: volume.epoch,
        target: Some(node_id(&volume.target)),
        hold: Hold::Unmarked,
        min_isr: volume.min_isr as usize,
        blocks_per_chunk: u32::try_from(volume.chunk_bytes / 4096).unwrap(),
        chunks: volume.chunks.iter().map(chunk_meta).collect(),
    }
}

fn batch_volume(cfg: &Config) -> pb::Volume {
    let Answer::GetVolume(reply) = call_blocking(
        cfg,
        Call::GetVolume(pb::GetVolumeRequest {
            id: BATCH_VOLUME.into(),
            ..Default::default()
        }),
    )
    .unwrap() else {
        panic!("GetVolume failed for batching fixture");
    };
    reply.volume.unwrap()
}

fn change_isr(cfg: &Config, request: pb::ChangeIsrRequest) -> pb::ChangeIsrResponse {
    let Answer::ChangeIsr(reply) = call_blocking(cfg, Call::ChangeIsr(request)).unwrap() else {
        panic!("bounded ChangeIsr failed");
    };
    reply
}

struct BatchRecovery {
    cfg: Config,
    target: Target<Vec<Value>>,
    stores: BTreeMap<NodeId, pb::ReplicaRef>,
    replicas: [Replica; 2],
    live: [bool; 2],
    view: VolumeMeta,
    now: u64,
    sizes: Vec<usize>,
    hide_first: bool,
    hidden: Option<(u64, MetaReply)>,
    refusals: usize,
    hold: bool,
    held: Option<(u64, MetaRequest)>,
}

impl BatchRecovery {
    fn new(cfg: Config, volume: &pb::Volume) -> Self {
        let view = volume_meta(volume);
        let timing = Timing {
            lease: 100,
            drift_ppm: 100_000,
            heartbeat: 10,
            request_timeout: 20,
            reconnect: 10,
            meta_timeout: 30,
            refresh: 1_000,
        };
        let mut replicas = std::array::from_fn(|_| Replica::with_chunk_size(view.blocks_per_chunk));
        for (chunk, meta) in view.chunks.iter().enumerate() {
            for node in &meta.replicas {
                replicas[*node as usize]
                    .create_chunk(CORE_VOLUME, chunk as u32, view.blocks_per_chunk)
                    .unwrap();
            }
        }
        let stores = volume.chunks[0]
            .replica_refs
            .iter()
            .map(|r| (node_id(&r.node), r.clone()))
            .collect();
        Self {
            cfg,
            stores,
            target: Target::new(0, CORE_VOLUME, &view, timing, 256, 0),
            replicas,
            live: [true, false],
            view,
            now: 0,
            sizes: Vec::new(),
            hide_first: true,
            hidden: None,
            refusals: 0,
            hold: false,
            held: None,
        }
    }

    fn metadata(&mut self, req: u64, body: MetaRequest) {
        let reply = match body {
            MetaRequest::Get { .. } => {
                self.view = volume_meta(&batch_volume(&self.cfg));
                MetaReply::Applied {
                    vol: CORE_VOLUME,
                    view: self.view.clone(),
                }
            }
            MetaRequest::ChangeIsr { epoch, changes, .. } => {
                let store = |n: &NodeId| self.stores[n].clone();
                assert!(!changes.is_empty());
                assert!(changes.len() <= MAX_CHANGES_PER_REQUEST);
                assert_eq!(
                    changes
                        .iter()
                        .map(|c| c.chunk)
                        .collect::<BTreeSet<_>>()
                        .len(),
                    changes.len()
                );
                self.sizes.push(changes.len());
                let wire = pb::ChangeIsrRequest {
                    volume: BATCH_VOLUME.into(),
                    epoch,
                    changes: changes
                        .iter()
                        .map(|change| pb::IsrChange {
                            chunk: change.chunk,
                            expected_ver: change.expected_ver,
                            new_isr_refs: change.new_isr.iter().map(store).collect(),
                            change_replicas: change.new_replicas.is_some(),
                            new_replica_refs: change
                                .new_replicas
                                .as_ref()
                                .map(|nodes| nodes.iter().map(store).collect())
                                .unwrap_or_default(),
                            ..Default::default()
                        })
                        .collect(),
                };
                let response = change_isr(&self.cfg, wire.clone());
                assert_eq!(response.chunks.len(), changes.len());
                let persisted = batch_volume(&self.cfg);
                for (named, change) in response.chunks.iter().zip(&changes) {
                    assert_eq!(named, &persisted.chunks[change.chunk as usize]);
                }
                if self.hide_first {
                    self.hide_first = false;
                    assert!(response.applied);
                    // Model an applied request whose answer was lost. Replaying that
                    // exact wire request is refused and cannot apply the transition twice.
                    let replay = change_isr(&self.cfg, wire);
                    assert!(!replay.applied);
                    assert_eq!(replay.chunks, response.chunks);
                    assert_eq!(batch_volume(&self.cfg), persisted);
                    self.hidden = Some((
                        req,
                        MetaReply::Rejected {
                            vol: CORE_VOLUME,
                            view: volume_meta(&persisted),
                        },
                    ));
                    return;
                }
                if let Some((old_req, old_reply)) = self.hidden.take() {
                    assert_ne!(old_req, req, "the hidden answer must have timed out");
                    self.target.on_meta(self.now, old_req, &old_reply);
                    assert!(self.target.accepts_meta_reply(req));
                }
                self.view.epoch = response.epoch;
                for (named, change) in response.chunks.iter().zip(&changes) {
                    self.view.chunks[change.chunk as usize] = chunk_meta(named);
                }
                if response.applied {
                    MetaReply::Applied {
                        vol: CORE_VOLUME,
                        view: self.view.clone(),
                    }
                } else {
                    self.refusals += 1;
                    MetaReply::Rejected {
                        vol: CORE_VOLUME,
                        view: self.view.clone(),
                    }
                }
            }
            _ => panic!("target emitted a non-recovery metadata request"),
        };
        self.target.on_meta(self.now, req, &reply);
    }

    fn pump(&mut self) {
        for _ in 0..10_000 {
            let outputs = self.target.take_output();
            if outputs.is_empty() {
                return;
            }
            for output in outputs {
                match output {
                    Output::Send { to, msg } => {
                        if self.live[to as usize]
                            && let Some(reply) = self.replicas[to as usize].handle(&msg)
                        {
                            self.target.on_reply(self.now, to, &reply);
                        }
                    }
                    Output::Meta { req, body }
                        if self.hold && matches!(body, MetaRequest::ChangeIsr { .. }) =>
                    {
                        assert!(self.held.replace((req, body)).is_none());
                    }
                    Output::Meta { req, body } => self.metadata(req, body),
                    Output::Done { .. } => panic!("no client I/O was submitted"),
                }
            }
        }
        panic!("recovery did not become quiet");
    }

    fn until(&mut self, description: &str, condition: impl Fn(&Self) -> bool) {
        self.pump();
        for _ in 0..1_000 {
            if condition(self) {
                return;
            }
            self.now += 10;
            self.target.tick(self.now);
            self.pump();
        }
        panic!("{description}: {}", self.target.describe());
    }
}

#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn bounded_isr_recovery_with_go_service() {
    let _stores = STORES.lock().unwrap_or_else(|e| e.into_inner());
    let addr = std::env::var("FLAMINIO_META_INTEROP").expect("set by make meta-interop");
    let cfg = config(vec![addr.clone()]);
    let initial = batch_volume(&cfg);
    assert_eq!(initial.chunks.len(), 129);
    assert_eq!(MAX_CHANGES_PER_REQUEST, 64);

    // Check the real service boundary independently of the producer, in reverse
    // request order. A legal no-op ISR update still advances each named version.
    let request = |count: usize, view: &pb::Volume| pb::ChangeIsrRequest {
        volume: BATCH_VOLUME.into(),
        epoch: view.epoch,
        changes: (0..count)
            .rev()
            .map(|chunk| pb::IsrChange {
                chunk: chunk as u32,
                expected_ver: view.chunks[chunk].isr_ver,
                new_isr_refs: view.chunks[chunk].isr_refs.clone(),
                ..Default::default()
            })
            .collect(),
    };
    let boundary = change_isr(&cfg, request(64, &initial));
    assert!(boundary.applied);
    let baseline = batch_volume(&cfg);
    for (index, named) in boundary.chunks.iter().enumerate() {
        assert_eq!(named, &baseline.chunks[63 - index]);
    }
    let oversized = call_blocking(&cfg, Call::ChangeIsr(request(65, &baseline))).unwrap();
    assert!(matches!(
        oversized,
        Answer::Failed {
            code: tonic::Code::InvalidArgument,
            ..
        }
    ));
    assert_eq!(
        batch_volume(&cfg),
        baseline,
        "oversized request wrote metadata"
    );

    let mut recovery = BatchRecovery::new(cfg, &baseline);
    recovery.until("all chunks shrink after losing fl-b", |r| {
        r.view.chunks.iter().all(|c| c.isr == BTreeSet::from([0]))
    });
    assert!(recovery.sizes.contains(&64));
    assert!(
        recovery.refusals > 0,
        "lost committed batch was never relearned"
    );
    assert!(recovery.hidden.is_none());
    let shrunk = batch_volume(&recovery.cfg);
    for (chunk, before) in shrunk.chunks.iter().zip(&baseline.chunks) {
        assert_eq!(nodes(&chunk.isr_refs), ["fl-a"]);
        assert_eq!(chunk.isr_ver, before.isr_ver + 1);
    }
    let shrink_batches = recovery.sizes.len();
    recovery.live[1] = true;
    recovery.until("all chunks rejoin after fl-b returns", |r| {
        r.target.is_settled() && r.view.chunks.iter().all(|c| c.isr.len() == 2)
    });
    assert!(recovery.sizes.len() >= shrink_batches + 3);
    let rejoined = batch_volume(&recovery.cfg);
    for (chunk, before) in rejoined.chunks.iter().zip(&baseline.chunks) {
        assert_eq!(nodes(&chunk.isr_refs), ["fl-a", "fl-b"]);
        assert_eq!(chunk.replica_refs, before.replica_refs);
        assert_eq!(chunk.isr_ver, before.isr_ver + 2);
    }

    // Hold an actual next proposal, then advance the epoch through the fixture's
    // administrator CLI. The old authenticated owner cannot commit another batch.
    recovery.live[1] = false;
    recovery.hold = true;
    recovery.until("old owner's next batch", |r| r.held.is_some());
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").unwrap();
    let attached = std::process::Command::new(format!("{dir}/flaminio-meta"))
        .args([
            "--server",
            &addr,
            "--cert",
            &format!("{dir}/admin.crt"),
            "--key",
            &format!("{dir}/admin.key"),
            "--ca",
            &format!("{dir}/ca/ca.crt"),
            "attach",
            BATCH_VOLUME,
            "fl-b",
        ])
        .output()
        .unwrap();
    assert!(
        attached.status.success(),
        "fixture takeover failed: {}",
        String::from_utf8_lossy(&attached.stderr)
    );
    let taken_over = batch_volume(&recovery.cfg);
    assert_eq!(taken_over.epoch, rejoined.epoch + 1);
    assert_eq!(taken_over.target, "fl-b");
    assert_eq!(taken_over.chunks, rejoined.chunks);
    let (req, body) = recovery.held.take().unwrap();
    recovery.metadata(req, body);
    assert!(recovery.target.is_deposed());
    assert_eq!(batch_volume(&recovery.cfg), taken_over);
}

/// A store with room for every volume of these tests.
const REPORT: pb::CapacityReport = pb::CapacityReport {
    data_bytes: 100 << 30,
    used_bytes: 3 << 30,
    quarantined_bytes: 1 << 30,
    slots: 3200,
    slots_used: 7,
};

/// One node's data plane, and the store it has open.
struct Io {
    cfg: Config,
    store: pb::ReplicaRef,
    generation: u64,
}

impl Io {
    fn new(node: &str, addr: &str) -> Self {
        let mut io = Self {
            cfg: config_of(node, vec![addr.into()]),
            store: pb::ReplicaRef {
                node: node.into(),
                device_uuid: String::new(),
            },
            generation: 0,
        };
        io.observe();
        io
    }

    fn call(&self, call: Call) -> Answer {
        call_blocking(&self.cfg, call).unwrap()
    }

    fn observe(&mut self) {
        let Answer::ListNodes(l) = self.call(Call::ListNodes(pb::ListNodesRequest {})) else {
            panic!("ListNodes failed");
        };
        let own = l.nodes.into_iter().find(|n| n.id == self.store.node);
        let own = own.expect("registered");
        self.store.device_uuid = own.store_uuid;
        self.generation = own.store_generation;
    }

    /// The node starts with store `uuid`.
    fn open_store(&mut self, uuid: &str) {
        let node = pb::Node {
            id: self.store.node.clone(),
            address: format!("{}:7410", self.store.node),
            store_uuid: uuid.into(),
            ..Default::default()
        };
        let call = Call::RegisterNode(pb::RegisterNodeRequest { node: Some(node) });
        let answer = self.call(call);
        assert!(matches!(answer, Answer::RegisterNode(_)), "{answer:?}");
        self.observe();
        assert_eq!(self.store.device_uuid, uuid);
        self.heartbeat();
    }

    /// With the open store's report, without which the node takes no new copy.
    fn heartbeat(&self) {
        let answer = self.call(Call::NodeHeartbeat(pb::NodeHeartbeatRequest {
            node: self.store.node.clone(),
            store_uuid: self.store.device_uuid.clone(),
            store_generation: self.generation,
            capacity: Some(REPORT),
        }));
        assert!(matches!(answer, Answer::NodeHeartbeat(_)), "{answer:?}");
    }

    fn volume(&self) -> pb::Volume {
        let id = "replaced".into();
        match self.call(Call::GetVolume(pb::GetVolumeRequest {
            id,
            ..Default::default()
        })) {
            Answer::GetVolume(r) => r.volume.unwrap(),
            other => panic!("{other:?}"),
        }
    }

    /// The session's grant and rows, from open to finish.
    fn grant(&self, token: &[u8]) -> Result<(Vec<u8>, Vec<pb::SessionAssignment>), String> {
        let v = self.volume();
        let open = Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest {
            node: self.store.node.clone(),
            store_uuid: self.store.device_uuid.clone(),
            store_generation: self.generation,
            volume: v.id,
            first_epoch: v.first_epoch,
            epoch: v.epoch,
            session: 1,
            token: token.to_vec(),
            chunks: vec![0, 1],
            ..Default::default()
        });
        let open = match self.call(open) {
            Answer::OpenReplicaGrant(open) => open,
            Answer::Failed { message, .. } => return Err(message),
            other => panic!("{other:?}"),
        };
        let page = Call::ReadReplicaGrantPage(pb::ReadReplicaGrantPageRequest {
            grant: open.grant.clone(),
            cursor: 0,
        });
        let page = match self.call(page) {
            Answer::ReadReplicaGrantPage(page) => page,
            Answer::Failed { message, .. } => return Err(message),
            other => panic!("{other:?}"),
        };
        assert!(page.complete);
        assert_eq!(page.request_digest, open.request_digest);
        let finish = Call::FinishReplicaGrant(pb::FinishReplicaGrantRequest {
            grant: open.grant.clone(),
            request_digest: open.request_digest,
        });
        let Answer::FinishReplicaGrant(done) = self.call(finish) else {
            panic!("FinishReplicaGrant failed");
        };
        let proof = done.proof.unwrap();
        assert_eq!(
            (proof.floor_epoch, proof.store_generation),
            (v.epoch, self.generation)
        );
        Ok((open.grant, page.assignments))
    }

    /// What the replica proves once the chunk and its fence are durable.
    fn evidence(&self, v: &pb::Volume, row: &pb::SessionAssignment) -> Vec<u8> {
        let uuid = self.store.device_uuid.replace('-', "");
        let uuid = u128::from_str_radix(&uuid, 16).unwrap();
        let mut digest = ring::digest::Context::new(&ring::digest::SHA256);
        digest.update(b"FLINITIAL1");
        digest.update(&uuid.to_be_bytes());
        digest.update(&v.first_epoch.to_be_bytes());
        digest.update(&v.epoch.to_be_bytes());
        digest.update(&self.generation.to_be_bytes());
        digest.update(&row.operation);
        digest.update(&row.chunk.to_be_bytes());
        digest.update(&v.epoch.to_be_bytes());
        digest.finish().as_ref().to_vec()
    }

    fn roles(&self, token: &[u8]) -> Result<Vec<pb::Role>, String> {
        let (_, rows) = self.grant(token)?;
        Ok(rows.iter().map(|r| r.role()).collect())
    }

    fn change(&self, isr: &[&pb::ReplicaRef], replicas: &[&pb::ReplicaRef], op: &[u8]) -> bool {
        let refs = |refs: &[&pb::ReplicaRef]| refs.iter().map(|&r| r.clone()).collect::<Vec<_>>();
        let v = self.volume();
        let changes = (0..).zip(&v.chunks).map(|(chunk, c)| pb::IsrChange {
            chunk,
            expected_ver: c.isr_ver,
            new_isr_refs: refs(isr),
            change_replicas: !replicas.is_empty(),
            new_replica_refs: refs(replicas),
            expected_move_operation: op.to_vec(),
            ..Default::default()
        });
        let changes = changes.collect();
        let request = pb::ChangeIsrRequest {
            volume: v.id,
            epoch: v.epoch,
            changes,
        };
        match self.call(Call::ChangeIsr(request)) {
            Answer::ChangeIsr(r) => r.applied,
            other => panic!("{other:?}"),
        }
    }

    fn replace(&self, chunk: u32, old: &pb::ReplicaRef, new: &Io, op: &[u8]) -> bool {
        let v = self.volume();
        let request = pb::ReplaceReplicaStoreRequest {
            first_epoch: v.first_epoch,
            epoch: v.epoch,
            chunk,
            expected_ver: v.chunks[chunk as usize].isr_ver,
            old_ref: Some(old.clone()),
            new_ref: Some(new.store.clone()),
            expected_store_generation: new.generation,
            operation: op.to_vec(),
            volume: v.id,
            ..Default::default()
        };
        match self.call(Call::ReplaceReplicaStore(request)) {
            Answer::ReplaceReplicaStore(r) => r.applied,
            other => panic!("{other:?}"),
        }
    }

    fn releases(&self) -> Vec<pb::VolumeReleases> {
        let (mut volumes, mut cursor) = (Vec::new(), String::new());
        loop {
            let request = pb::ListReleasesRequest {
                r#ref: Some(self.store.clone()),
                observed_store_generation: self.generation,
                cursor,
            };
            let page = match self.call(Call::ListReleases(request)) {
                Answer::ListReleases(page) => page,
                other => panic!("{other:?}"),
            };
            volumes.extend(page.volumes);
            cursor = page.next_cursor;
            if cursor.is_empty() {
                return volumes;
            }
        }
    }
}

/// Initial replicas are earned, a store is lost and replaced, its released copies and a deleted
/// volume's are confirmed: every identity call of the engine, against the service.
#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn a_store_is_replaced_with_the_go_service() {
    use pb::Role::{Initial, Member, NotHeld, ReplacementDest};
    let _stores = STORES.lock().unwrap_or_else(|e| e.into_inner());
    let addr = std::env::var("FLAMINIO_META_INTEROP").expect("set by make meta-interop");
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").expect("set by make meta-interop");
    let token = std::fs::read(format!("{dir}/replaced.token")).unwrap();
    let a = Io::new("fl-a", &addr);
    let mut b = Io::new("fl-b", &addr);

    for io in [&a, &b] {
        let (grant, rows) = io.grant(&token).unwrap();
        assert!(rows.iter().all(|r| r.role() == Initial));
        let v = io.volume();
        let request = pb::CompleteInitialReplicasRequest {
            volume: v.id.clone(),
            first_epoch: v.first_epoch,
            epoch: v.epoch,
            r#ref: Some(io.store.clone()),
            store_generation: io.generation,
            grant,
            initial_operation: rows[0].operation.clone(),
            rows: (rows.iter())
                .map(|r| pb::InitialCompletion {
                    chunk: r.chunk,
                    expected_version: r.chunk_version,
                    durable_evidence: io.evidence(&v, r),
                })
                .collect(),
        };
        let answer = io.call(Call::CompleteInitialReplicas(request));
        let Answer::CompleteInitialReplicas(done) = answer else {
            panic!("CompleteInitialReplicas failed: {answer:?}");
        };
        assert_eq!(done.results.len(), 2);
        assert_eq!(io.roles(&token).unwrap(), [Member; 2]);
    }

    let old = b.store.clone();
    b.open_store("0b0b0b0b-0b0b-4b0b-8b0b-0b0b0b0b0b0b");
    let none = b.roles(&token).unwrap();
    assert_eq!(none, [NotHeld; 2], "a new store is no member");
    let op = [[5u8; 16], [6u8; 16]];
    assert!(!a.replace(0, &old, &b, &op[0]), "the ISR names the store");
    assert!(a.change(&[&a.store], &[], &[]));
    for chunk in [0, 1] {
        assert!(a.replace(chunk, &old, &b, &op[0]));
    }
    let (_, rows) = b.grant(&token).unwrap();
    for r in &rows {
        assert_eq!(
            (r.role(), r.operation.as_slice()),
            (ReplacementDest, &op[0][..])
        );
    }
    let all = [&a.store, &old, &b.store];
    assert!(!a.change(&[&a.store, &b.store], &all, &op[1]));
    assert!(a.change(&[&a.store, &b.store], &all, &op[0]));
    assert_eq!(b.roles(&token).unwrap(), [Member; 2]);
    assert!(a.change(&[&a.store, &b.store], &[&a.store, &b.store], &op[0]));
    for c in a.volume().chunks {
        assert_eq!(c.released_refs, std::slice::from_ref(&old));
        assert!(c.moving_to_ref.is_none() && c.replica_refs.contains(&b.store));
    }

    // The lost store turns up again: it deletes and confirms its own copies, and only those.
    assert!(b.releases().is_empty());
    let new = b.store.clone();
    b.open_store(&old.device_uuid);
    let released = b.releases();
    assert_eq!((released.len(), released[0].chunks.len()), (1, 2));
    let request = pb::ConfirmReleaseRequest {
        volume: released[0].volume.clone(),
        chunks: released[0].chunks.clone(),
        r#ref: Some(old.clone()),
        first_epoch: released[0].first_epoch,
        observed_store_generation: b.generation,
        legacy_incarnation: Vec::new(),
    };
    let answer = b.call(Call::ConfirmRelease(request));
    assert!(matches!(answer, Answer::ConfirmRelease(_)), "{answer:?}");
    assert!(b.releases().is_empty());

    let tombstones = |io: &Io| {
        let request = pb::ListTombstonesRequest {
            node: io.store.node.clone(),
            r#ref: Some(io.store.clone()),
            observed_store_generation: io.generation,
            limit: 32,
            cursor: Vec::new(),
        };
        match io.call(Call::ListTombstones(request)) {
            Answer::ListTombstones(r) => r.tombstones,
            other => panic!("{other:?}"),
        }
    };
    let pending = tombstones(&b);
    assert_eq!((pending.len(), pending[0].volume.as_str()), (1, "deleted"));
    let t = pending[0].clone();
    let request = pb::ConfirmDeletionRequest {
        volume: t.volume,
        node: "fl-b".into(),
        r#ref: t.r#ref,
        first_epoch: t.first_epoch,
        observed_store_generation: b.generation,
        expected_root_revision: t.root_revision,
        expected_ref_revision: t.ref_revision,
        deletion_operation: t.deletion_operation,
        legacy_incarnation: t.legacy_incarnation,
    };
    let answer = b.call(Call::ConfirmDeletion(request));
    assert!(matches!(answer, Answer::ConfirmDeletion(_)), "{answer:?}");
    assert!(tombstones(&b).is_empty());
    assert_eq!(tombstones(&a).len(), 1, "another store's row stays");
    b.open_store(&new.device_uuid);
    eprintln!("interop: grants, initial completion, replacement, releases, tombstones: ok");
}

/// A volume that no client holds, maintained by fl-a as its engine does. The administrator's calls
/// are not the data plane's client's.
#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn maintenance_with_the_go_service() {
    #[derive(Clone, PartialEq, Message)]
    struct VolumeAndNode {
        #[prost(string, tag = "1")]
        volume: String,
        #[prost(string, tag = "2")]
        node: String,
    }
    #[derive(Clone, PartialEq, Message)]
    struct Applied {
        #[prost(bool, tag = "1")]
        applied: bool,
        #[prost(message, optional, tag = "2")]
        volume: Option<pb::Volume>,
    }

    let _stores = STORES.lock().unwrap_or_else(|e| e.into_inner());
    let addr = std::env::var("FLAMINIO_META_INTEROP").expect("set by make meta-interop");
    let a = Io::new("fl-a", &addr);
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let admin = channel_of(&rt, "admin", &addr);
    let named = || VolumeAndNode {
        volume: "maintained".into(),
        node: "fl-a".into(),
    };
    let asked = |method| -> Applied { rt.block_on(geometry_unary(admin.clone(), method, named())) };
    let io = |call| a.call(call);
    // Placement takes live nodes only, with a report.
    a.heartbeat();
    let get = || {
        let id = named().volume;
        match io(Call::GetVolume(pb::GetVolumeRequest {
            id,
            ..Default::default()
        })) {
            Answer::GetVolume(r) => r.volume.unwrap(),
            other => panic!("{other:?}"),
        }
    };
    let marks = |v: &pb::Volume| (v.held, v.maintenance);
    let listed = || {
        let node = named().node;
        match io(Call::ListMaintenance(pb::ListMaintenanceRequest { node })) {
            Answer::ListMaintenance(r) => r.entries,
            other => panic!("{other:?}"),
        }
    };
    let end = |epoch| {
        let VolumeAndNode { volume, node } = named();
        let request = pb::EndMaintenanceRequest {
            volume,
            node,
            epoch,
        };
        match io(Call::EndMaintenance(request)) {
            Answer::EndMaintenance(r) => r.applied,
            other => panic!("{other:?}"),
        }
    };
    let start = || {
        let VolumeAndNode { volume, node } = named();
        io(Call::StartMaintenance(pb::StartMaintenanceRequest {
            volume,
            node,
            target_nonce: vec![1; 32],
        }))
    };

    let _: GeometryVolumeResponse = rt.block_on(geometry_unary(
        admin.clone(),
        "CreateVolume",
        GeometryCreate {
            id: named().volume,
            size_bytes: 2 << 20,
            chunk_bytes: 1 << 20,
            replicas: 1,
            min_isr: 1,
            ..Default::default()
        },
    ));
    let _: GeometryAttachResponse = rt.block_on(geometry_unary(
        admin.clone(),
        "Attach",
        GeometryAttach {
            volume: named().volume,
            node: named().node,
            ..Default::default()
        },
    ));
    assert_eq!(marks(&get()), (true, false));
    assert!(!asked("AttachMaintenance").applied, "a client holds it");
    assert!(listed().is_empty());
    let refused = start();
    assert!(
        matches!(
            refused,
            Answer::Failed {
                code: tonic::Code::FailedPrecondition,
                ..
            }
        ),
        "{refused:?}"
    );

    assert!(asked("UnholdVolume").applied);
    assert_eq!(marks(&get()), (false, false));
    let attached = asked("AttachMaintenance");
    assert!(attached.applied);
    let epoch = attached.volume.unwrap().epoch;
    let entry = |epoch| pb::MaintenanceEntry {
        volume: named().volume,
        epoch,
    };
    assert_eq!(listed(), [entry(epoch)]);
    let answer = start();
    let Answer::StartMaintenance(started) = answer else {
        panic!("StartMaintenance failed: {answer:?}");
    };
    let v = started.volume.unwrap();
    assert_eq!(
        (v.epoch, v.chunks.len(), marks(&v)),
        (epoch + 1, 2, (false, true))
    );
    assert!(!started.token.is_empty());
    assert_eq!(&started.target_handoff[..6], b"FLCH\x01\x01");
    assert_eq!(&started.target_handoff[6..38], &[1; 32]);
    assert_eq!(get(), v);
    assert_eq!(listed(), [entry(epoch + 1)]);
    assert!(!end(epoch), "an earlier epoch");
    assert!(end(epoch + 1));
    assert!(!end(epoch + 1));
    assert!(listed().is_empty());
    assert_eq!(marks(&get()), (false, false));
    eprintln!("interop: ListMaintenance, StartMaintenance, EndMaintenance: ok");
}
