//! Against the Go metadata service: run with `make meta-interop`, which starts one and sets
//! `FLAMINIO_META_INTEROP` (its address) and `FLAMINIO_META_INTEROP_DIR` (certificates). The
//! script has registered fl-a and fl-b, created volume `v` (2 chunks, RF 2) and attached it to
//! fl-a. A separate `bounded-isr` volume has 129 chunks. These tests are fl-a's data plane.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::mpsc;
use std::time::Duration;

use flaminio_metaclient::{Answer, Call, Config, MetaClient, call_blocking, pb};
use flaminio_repl::meta::{ChunkMeta, MAX_CHANGES_PER_REQUEST, MetaReply, MetaRequest, VolumeMeta};
use flaminio_repl::replica::Replica;
use flaminio_repl::target::{Output, Target};
use flaminio_repl::types::{NodeId, Timing, Value};
use prost::Message;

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
    use tonic::transport::{Certificate, ClientTlsConfig, Endpoint, Identity};

    let addr = std::env::var("FLAMINIO_GEOMETRY_INTEROP").expect("set by make meta-interop");
    let cfg = config(vec![addr.clone()]);
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").unwrap();
    let read = |file: &str| std::fs::read_to_string(format!("{dir}/{file}")).unwrap();
    let tls = ClientTlsConfig::new()
        .ca_certificate(Certificate::from_pem(&cfg.ca_pem))
        .identity(Identity::from_pem(read("admin.crt"), read("admin.key")))
        .domain_name("127.0.0.1");
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let channel = rt.block_on(async {
        Endpoint::from_shared(format!("https://{addr}"))
            .unwrap()
            .tls_config(tls)
            .unwrap()
            .connect()
            .await
            .unwrap()
    });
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
            Call::GetVolume(pb::GetVolumeRequest { id: id.clone() }),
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
        let Answer::GetVolume(after) =
            call_blocking(&cfg, Call::GetVolume(pb::GetVolumeRequest { id })).unwrap()
        else {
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
    use tonic::transport::{Certificate, ClientTlsConfig, Endpoint, Identity};
    let addr = std::env::var("FLAMINIO_GEOMETRY_INTEROP").unwrap();
    let cfg = config(vec![addr.clone()]);
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").unwrap();
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let connect = |name: &str| {
        let read =
            |extension: &str| std::fs::read_to_string(format!("{dir}/{name}.{extension}")).unwrap();
        let tls = ClientTlsConfig::new()
            .ca_certificate(Certificate::from_pem(&cfg.ca_pem))
            .identity(Identity::from_pem(read("crt"), read("key")))
            .domain_name("127.0.0.1");
        rt.block_on(async {
            Endpoint::from_shared(format!("https://{addr}"))
                .unwrap()
                .tls_config(tls)
                .unwrap()
                .connect()
                .await
                .unwrap()
        })
    };
    let admin = connect("admin");
    let agent = connect("geometry-agent");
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
        let Answer::GetVolume(after) =
            call_blocking(&cfg, Call::GetVolume(pb::GetVolumeRequest { id })).unwrap()
        else {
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

fn config(endpoints: Vec<String>) -> Config {
    let dir = std::env::var("FLAMINIO_META_INTEROP_DIR").expect("set by make meta-interop");
    let read = |f: &str| std::fs::read_to_string(format!("{dir}/{f}")).unwrap();
    Config {
        endpoints,
        cert_pem: read("fl-a.crt"),
        key_pem: read("fl-a.key"),
        ca_pem: read("ca/ca.crt"),
        timeout: Duration::from_secs(3),
    }
}

#[test]
#[ignore = "needs a metadata service: make meta-interop"]
fn interop_with_the_go_service() {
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
        client.call(id, Call::GetVolume(pb::GetVolumeRequest { id: "v".into() }));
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
