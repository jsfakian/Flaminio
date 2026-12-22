//! Sessions over real TLS on loopback: who may open one, and with what token.

use std::net::{IpAddr, Ipv4Addr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};

use flaminio_net::frame::{EncodeError, Frame, MAX_CHUNKS, MAX_UNCERTAIN};
use flaminio_net::session::{self, Conn, SessionError};
use flaminio_net::tls::Files;
use flaminio_net::token::TokenKey;
use flaminio_repl::extent::Extent;
use futures_rustls::{TlsAcceptor, TlsConnector};
use rcgen::{
    BasicConstraints, CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType,
};
use ring::signature::{Ed25519KeyPair, KeyPair as _};
use smol::Async;

const TD: &str = "lab";
const LOCALHOST: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);

struct Ca {
    params: CertificateParams,
    key: KeyPair,
    pem: String,
    dir: PathBuf,
}

impl Ca {
    fn new(name: &str) -> Ca {
        let dir = std::env::temp_dir().join(format!("flaminio-net-{}-{name}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let mut params = CertificateParams::new(vec![]).unwrap();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        let key = KeyPair::generate().unwrap();
        let pem = params.self_signed(&key).unwrap().pem();
        std::fs::write(dir.join("ca.pem"), &pem).unwrap();
        Ca {
            params,
            key,
            pem,
            dir,
        }
    }

    /// Issues `id` with an IP SAN for loopback; returns its files, verified by `trust` (a CA
    /// bundle path).
    fn issue(&self, name: &str, id: &str, trust: &Path) -> Files {
        let mut p = CertificateParams::new(vec![]).unwrap();
        p.subject_alt_names = vec![
            SanType::URI(id.try_into().unwrap()),
            SanType::IpAddress(LOCALHOST),
        ];
        p.extended_key_usages = vec![
            ExtendedKeyUsagePurpose::ServerAuth,
            ExtendedKeyUsagePurpose::ClientAuth,
        ];
        let key = KeyPair::generate().unwrap();
        let issuer = Issuer::from_params(&self.params, &self.key);
        let cert = p.signed_by(&key, &issuer).unwrap();
        let (c, k) = (
            self.dir.join(format!("{name}.crt")),
            self.dir.join(format!("{name}.key")),
        );
        std::fs::write(&c, cert.pem()).unwrap();
        std::fs::write(&k, key.serialize_pem()).unwrap();
        let _ = &self.pem;
        Files {
            cert: c,
            key: k,
            ca: trust.to_path_buf(),
        }
    }

    fn bundle(&self) -> PathBuf {
        self.dir.join("ca.pem")
    }
}

fn node_id(node: &str, component: &str) -> String {
    format!("spiffe://{TD}/flaminio/node/{node}/{component}")
}

/// A token as Go's pkg/captoken makes them.
fn token(key: &Ed25519KeyPair, volume: &str, epoch: u64, node: &str) -> Vec<u8> {
    let mut b = b"FLCT\x01".to_vec();
    b.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    b.extend_from_slice(volume.as_bytes());
    b.extend_from_slice(&epoch.to_be_bytes());
    b.extend_from_slice(&(node.len() as u16).to_be_bytes());
    b.extend_from_slice(node.as_bytes());
    b.extend_from_slice(&1_791_500_000i64.to_be_bytes());
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

fn hello(token: Vec<u8>, volume: &str, epoch: u64) -> Frame {
    Frame::Hello {
        req: 1,
        epoch,
        session: 3,
        volume: volume.into(),
        token,
        size: 4 << 30,
        chunk_size: 1 << 30,
        chunks: vec![0, 2],
    }
}

struct Setup {
    ca: Ca,
    server: Files,
    signer: Ed25519KeyPair,
}

fn setup(name: &str) -> Setup {
    let ca = Ca::new(name);
    let server = ca.issue("server", &node_id("fl-b", "io"), &ca.bundle());
    let signer = Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap();
    Setup { ca, server, signer }
}

/// Runs a server that accepts one session (answering a heartbeat), and a client that opens
/// one. Returns both outcomes.
fn run(
    s: &Setup,
    client: &Files,
    expect_node: &str,
    hello: Frame,
) -> (
    Result<session::Accepted, SessionError>,
    Result<Frame, SessionError>,
) {
    let key = TokenKey::from_raw(s.signer.public_key().as_ref()).unwrap();
    let acceptor = TlsAcceptor::from(s.server.server_config().unwrap());
    let connector = TlsConnector::from(client.client_config().unwrap());
    let listener = Async::<TcpListener>::bind(([127, 0, 0, 1], 0)).unwrap();
    let addr = listener.get_ref().local_addr().unwrap();
    smol::block_on(async {
        let server = smol::spawn(async move {
            let (io, _) = listener.accept().await?;
            let (accepted, mut conn) = session::accept(io, &acceptor, TD, &key).await?;
            conn.send(&Frame::Fenced {
                req: accepted.req,
                uncertain: vec![],
            })
            .await?;
            let f = conn.recv().await?;
            if let Err(why) = session::check_request(&f) {
                conn.send(&Frame::Refused { reason: why.into() }).await?;
                return Err(SessionError::Refused(why.into()));
            }
            conn.send(&Frame::Ok { req: 2 }).await?;
            Ok(accepted)
        });
        let client = async {
            let io = Async::<TcpStream>::connect(addr).await?;
            let mut conn =
                session::connect(io, &connector, LOCALHOST, TD, expect_node, &hello).await?;
            match conn.recv().await? {
                Frame::Fenced { .. } => {}
                other => return Ok(other),
            }
            conn.send(&Frame::Heartbeat { req: 2 }).await?;
            conn.recv().await
        };
        let c = client.await;
        let s = server.await;
        (s, c)
    })
}

fn refused<T: std::fmt::Debug>(r: &Result<T, SessionError>, what: &str) {
    match r {
        Err(SessionError::Refused(why)) => assert!(why.contains(what), "{why}"),
        other => panic!("expected a refusal about {what:?}, got {other:?}"),
    }
}

#[test]
fn a_valid_session() {
    let s = setup("valid");
    let client = s.ca.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    let (server, client) = run(
        &s,
        &client,
        "fl-b",
        hello(token(&s.signer, "pvc-1", 4, "fl-a"), "pvc-1", 4),
    );
    let a = server.unwrap();
    assert_eq!((a.peer_node.as_str(), a.epoch, a.session), ("fl-a", 4, 3));
    assert_eq!(a.claims.volume, "pvc-1");
    assert_eq!(
        (a.size, a.chunk_size, a.chunks.clone()),
        (4 << 30, 1 << 30, vec![0, 2])
    );
    assert_eq!(client.unwrap(), Frame::Ok { req: 2 });
}

#[test]
fn a_certificate_from_another_ca_is_refused() {
    let s = setup("foreign");
    let other = Ca::new("foreign-other");
    let client = other.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    let (server, client) = run(
        &s,
        &client,
        "fl-b",
        hello(token(&s.signer, "v", 1, "fl-a"), "v", 1),
    );
    assert!(server.is_err(), "server accepted a foreign certificate");
    assert!(client.is_err());
}

#[test]
fn only_a_node_data_plane_may_open_a_session() {
    let s = setup("component");
    let client =
        s.ca.issue("client", &node_id("fl-a", "meta"), &s.ca.bundle());
    let (server, client) = run(
        &s,
        &client,
        "fl-b",
        hello(token(&s.signer, "v", 1, "fl-a"), "v", 1),
    );
    refused(&server, "not a node's data plane");
    assert!(
        matches!(client, Ok(Frame::Refused { .. }) | Err(_)),
        "{client:?}"
    );
}

#[test]
fn the_token_must_name_this_node_volume_and_epoch() {
    let s = setup("token");
    let client = s.ca.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    for (tok, volume, epoch) in [
        (token(&s.signer, "v", 1, "fl-c"), "v", 1), // another node's token
        (token(&s.signer, "w", 1, "fl-a"), "v", 1), // another volume's
        (token(&s.signer, "v", 1, "fl-a"), "v", 2), // another epoch's
    ] {
        let (server, client) = run(&s, &client, "fl-b", hello(tok, volume, epoch));
        refused(&server, "token grants");
        assert!(matches!(client, Ok(Frame::Refused { .. })), "{client:?}");
    }
    let forger = Ed25519KeyPair::from_seed_unchecked(&[8; 32]).unwrap();
    let (server, _) = run(
        &s,
        &client,
        "fl-b",
        hello(token(&forger, "v", 1, "fl-a"), "v", 1),
    );
    refused(&server, "invalid capability token");
}

#[test]
fn the_client_checks_whom_it_reached() {
    let s = setup("server-id");
    let client = s.ca.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    let (_, client) = run(
        &s,
        &client,
        "fl-c",
        hello(token(&s.signer, "v", 1, "fl-a"), "v", 1),
    );
    refused(&client, "expected the data plane of fl-c");
}

#[test]
fn one_session_per_connection() {
    assert!(session::check_request(&hello(vec![], "v", 1)).is_err());
    assert!(session::check_request(&Frame::Ok { req: 1 }).is_err());
    assert!(session::check_request(&Frame::Heartbeat { req: 1 }).is_ok());
}

#[derive(Default)]
struct WriteEvents {
    bytes: Vec<u8>,
    writes: usize,
    flushes: usize,
}

#[derive(Default)]
struct ObservedWriter(std::rc::Rc<std::cell::RefCell<WriteEvents>>);

impl futures_lite::AsyncWrite for ObservedWriter {
    fn poll_write(
        self: std::pin::Pin<&mut Self>,
        _: &mut std::task::Context<'_>,
        bytes: &[u8],
    ) -> std::task::Poll<std::io::Result<usize>> {
        let mut events = self.0.borrow_mut();
        events.writes += 1;
        // Exercise write_all as well as framing: successful writes can be partial.
        let written = bytes.len().min(7);
        events.bytes.extend_from_slice(&bytes[..written]);
        std::task::Poll::Ready(Ok(written))
    }

    fn poll_flush(
        self: std::pin::Pin<&mut Self>,
        _: &mut std::task::Context<'_>,
    ) -> std::task::Poll<std::io::Result<()>> {
        self.0.borrow_mut().flushes += 1;
        std::task::Poll::Ready(Ok(()))
    }

    fn poll_close(
        self: std::pin::Pin<&mut Self>,
        _: &mut std::task::Context<'_>,
    ) -> std::task::Poll<std::io::Result<()>> {
        std::task::Poll::Ready(Ok(()))
    }
}

#[test]
fn checked_fenced_refusal_writes_nothing_and_next_send_is_intact() {
    let invalid = [
        (
            "too many uncertain chunks",
            (0..=MAX_CHUNKS as u32)
                .map(|chunk| (chunk, vec![]))
                .collect(),
        ),
        (
            "too many uncertain extents",
            vec![(0, vec![Extent::new(0, 1); MAX_UNCERTAIN + 1])],
        ),
        (
            "uncertain chunks are not ordered",
            vec![(0, vec![]), (0, vec![])],
        ),
        (
            "uncertain extent",
            vec![(0, vec![Extent { start: 1, len: 0 }])],
        ),
        (
            "uncertain extent",
            vec![(
                0,
                vec![Extent {
                    start: u32::MAX,
                    len: 1,
                }],
            )],
        ),
        (
            "uncertain extents overlap or are unordered",
            vec![(0, vec![Extent::new(0, 2), Extent::new(1, 1)])],
        ),
    ];
    for (reason, uncertain) in invalid {
        let stream = ObservedWriter::default();
        let events = std::rc::Rc::clone(&stream.0);
        let mut conn = Conn::new(stream);
        let error = smol::block_on(conn.send(&Frame::Fenced { req: 1, uncertain })).unwrap_err();
        assert!(matches!(error, SessionError::Encode(EncodeError::Invalid(why)) if why == reason));
        // No AsyncWrite method is called, so this also forbids a partial socket prefix or
        // flush. The same Conn must remain usable for the next successful frame.
        assert!(events.borrow().bytes.is_empty());
        assert_eq!((events.borrow().writes, events.borrow().flushes), (0, 0));
        let valid = Frame::Fenced {
            req: 2,
            uncertain: vec![(0, vec![]), (1, vec![Extent::new(0, 262_144)])],
        };
        smol::block_on(conn.send(&valid)).unwrap();
        let stream = events.borrow();
        assert_eq!(stream.bytes, valid.encode_checked().unwrap());
        assert!(stream.writes > 1);
        assert_eq!(stream.flushes, 1);
        assert_eq!(Frame::decode(&stream.bytes[4..]), Ok(valid));
    }
}

#[test]
fn checked_hello_bounds_round_trip_and_refusal_preserves_connection() {
    let legal = Frame::Hello {
        req: 1,
        epoch: u64::MAX,
        session: u64::MAX,
        volume: "v".repeat(u16::MAX as usize),
        token: vec![0; flaminio_net::token::MAX_LEN],
        size: (1u64 << 16) * (1 << 30),
        chunk_size: 1 << 30,
        chunks: (0..MAX_CHUNKS as u32).collect(),
    };
    let encoded = legal.encode_checked().unwrap();
    assert_eq!(Frame::decode(&encoded[4..]), Ok(legal.clone()));
    assert_eq!(
        encoded.len(),
        4 + 49 + u16::MAX as usize + flaminio_net::token::MAX_LEN + 4 * MAX_CHUNKS
    );
    assert!(encoded.len() - 4 <= flaminio_net::frame::MAX_BODY);

    for case in 0..10 {
        let mut invalid = legal.clone();
        let Frame::Hello {
            volume,
            token,
            size,
            chunk_size,
            chunks,
            ..
        } = &mut invalid
        else {
            unreachable!()
        };
        match case {
            0 => chunks.push(MAX_CHUNKS as u32),
            1 => volume.push('v'),
            2 => *token = vec![0; u16::MAX as usize + 1],
            3 => token.push(0),
            4 => *size = 0,
            5 => *chunk_size = 0,
            6 => *size += 4096,
            7 => *size += *chunk_size,
            8 => chunks[0] = MAX_CHUNKS as u32,
            _ => chunks[1] = chunks[0],
        }
        let stream = ObservedWriter::default();
        let events = std::rc::Rc::clone(&stream.0);
        let mut conn = Conn::new(stream);
        assert!(
            matches!(
                smol::block_on(conn.send(&invalid)),
                Err(SessionError::Encode(_))
            ),
            "case {case}"
        );
        assert!(events.borrow().bytes.is_empty(), "case {case}");
        assert_eq!((events.borrow().writes, events.borrow().flushes), (0, 0));
        smol::block_on(conn.send(&legal)).unwrap();
        assert_eq!(events.borrow().bytes, encoded, "case {case}");
        assert_eq!(events.borrow().flushes, 1);
    }
}

fn token_v2(key: &Ed25519KeyPair, volume: &str, epoch: u64, node: &str, first: u64) -> Vec<u8> {
    let mut b = b"FLCT\x02".to_vec();
    b.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    b.extend_from_slice(volume.as_bytes());
    b.extend_from_slice(&epoch.to_be_bytes());
    b.extend_from_slice(&(node.len() as u16).to_be_bytes());
    b.extend_from_slice(node.as_bytes());
    b.extend_from_slice(&1_791_500_000i64.to_be_bytes());
    b.extend_from_slice(&first.to_be_bytes());
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

fn hello_identity(token: Vec<u8>, store: [u8; 16], generation: u64) -> Frame {
    Frame::HelloIdentity {
        version: 4,
        profile: 0,
        mode: 0,
        req: 1,
        epoch: 4,
        session: 3,
        first_epoch: 1,
        volume: "pvc-1".into(),
        receiver_node: "fl-b".into(),
        expected_device_uuid: store,
        expected_store_generation: generation,
        token,
        size: 4 << 30,
        chunk_size: 1 << 30,
        chunks: vec![0, 2],
    }
}

fn run_identity(
    s: &Setup,
    client: &Files,
    hello: Frame,
    store: [u8; 16],
    generation: u64,
) -> Result<session::AcceptedIdentity, SessionError> {
    let key = TokenKey::from_raw(s.signer.public_key().as_ref()).unwrap();
    let acceptor = TlsAcceptor::from(s.server.identity_server_config().unwrap());
    let connector = TlsConnector::from(client.identity_client_config().unwrap());
    let listener = Async::<TcpListener>::bind(([127, 0, 0, 1], 0)).unwrap();
    let addr = listener.get_ref().local_addr().unwrap();
    smol::block_on(async {
        let server = smol::spawn(async move {
            let (io, _) = listener.accept().await?;
            let (accepted, mut conn) =
                session::accept_identity(io, &acceptor, TD, &key, "fl-b", store, generation)
                    .await?;
            conn.send(&Frame::FencedIdentity {
                req: accepted.req,
                actual_device_uuid: store,
                actual_store_generation: generation,
                epoch: accepted.epoch,
                session: accepted.session,
                uncertain: vec![],
            })
            .await?;
            Ok(accepted)
        });
        let client = async {
            let io = Async::<TcpStream>::connect(addr).await?;
            let mut conn =
                session::connect_identity(io, &connector, LOCALHOST, TD, "fl-b", &hello, || true)
                    .await?;
            let _ = conn.recv().await;
            Ok::<_, SessionError>(())
        };
        let _ = client.await;
        server.await
    })
}

#[test]
fn identity_tls_hello_accepts_exact_store_and_refuses_wrong_uuid_old_token_and_legacy() {
    let s = setup("identity");
    let client = s.ca.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    let store = {
        let mut u = [0; 16];
        u[15] = 1;
        u
    };
    let accepted = run_identity(
        &s,
        &client,
        hello_identity(token_v2(&s.signer, "pvc-1", 4, "fl-a", 1), store, 1),
        store,
        1,
    )
    .unwrap();
    assert_eq!(accepted.peer_node, "fl-a");
    assert_eq!(accepted.store, store);
    assert_eq!(accepted.store_generation, 1);

    let mut wrong = store;
    wrong[0] = 9;
    refused(
        &run_identity(
            &s,
            &client,
            hello_identity(token_v2(&s.signer, "pvc-1", 4, "fl-a", 1), wrong, 1),
            store,
            1,
        ),
        "store identity",
    );
    refused(
        &run_identity(
            &s,
            &client,
            hello_identity(token_v2(&s.signer, "pvc-1", 3, "fl-a", 1), store, 1),
            store,
            1,
        ),
        "token grants",
    );
    refused(
        &run_identity(
            &s,
            &client,
            hello_identity(token(&s.signer, "pvc-1", 4, "fl-a"), store, 1),
            store,
            1,
        ),
        "invalid capability token",
    );
    let mut snapshot = hello_identity(token_v2(&s.signer, "pvc-1", 4, "fl-a", 1), store, 1);
    if let Frame::HelloIdentity { profile, .. } = &mut snapshot {
        *profile = 1;
    }
    refused(
        &run_identity(&s, &client, snapshot, store, 1),
        "unsupported",
    );
}

fn token_v3(key: &Ed25519KeyPair, volume: &str, epoch: u64, node: &str, lid: [u8; 16]) -> Vec<u8> {
    let mut b = b"FLCT\x03".to_vec();
    b.extend_from_slice(&(volume.len() as u16).to_be_bytes());
    b.extend_from_slice(volume.as_bytes());
    b.extend_from_slice(&epoch.to_be_bytes());
    b.extend_from_slice(&(node.len() as u16).to_be_bytes());
    b.extend_from_slice(node.as_bytes());
    b.extend_from_slice(&1_791_500_000i64.to_be_bytes());
    b.extend_from_slice(&0u64.to_be_bytes());
    b.extend_from_slice(&lid);
    let sig = key.sign(&b);
    b.extend_from_slice(sig.as_ref());
    b
}

#[test]
fn remote_tls_fe0_hello_uses_profile_3_and_enrolled_lid() {
    let s = setup("identity-fe0");
    let client = s.ca.issue("client", &node_id("fl-a", "io"), &s.ca.bundle());
    let store = {
        let mut u = [0; 16];
        u[15] = 1;
        u
    };
    let lid = [7; 16];
    let mut hello = hello_identity(token_v3(&s.signer, "pvc-1", 4, "fl-a", lid), store, 1);
    if let Frame::HelloIdentity {
        profile,
        first_epoch,
        ..
    } = &mut hello
    {
        *profile = 3;
        *first_epoch = 0;
    }
    let accepted = run_identity(&s, &client, hello, store, 1).unwrap();
    assert_eq!(
        accepted.profile,
        flaminio_repl::types::Profile::LegacyOrdinary
    );
    assert_eq!(accepted.first_epoch, 0);
    assert_eq!(accepted.claims.legacy_incarnation, lid);
}
