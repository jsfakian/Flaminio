//! The client's certificate across a renewal, and the server's identity (docs/issues/16).

use std::convert::Infallible;
use std::net::SocketAddr;
use std::sync::{Arc, Mutex, mpsc};
use std::time::{Duration, SystemTime};

use flaminio_metaclient::{Answer, Call, MetaClient, call_blocking, pb};
use flaminio_net::tls::{Event, Files};
use tokio::io::AsyncReadExt;
use tokio_rustls::rustls::pki_types::pem::PemObject;
use tokio_rustls::rustls::pki_types::{CertificateDer, PrivateKeyDer};
use tokio_rustls::rustls::server::WebPkiClientVerifier;
use tokio_rustls::rustls::{HandshakeKind, RootCertStore, ServerConfig, crypto};
use tonic::transport::Server;

mod common;
use common::{Ca, IO, META};

const TIMEOUT: Duration = Duration::from_secs(5);

/// A server with rustls's defaults: it keeps sessions and sends tickets, so only the client's
/// own setting stops a resumption.
fn resuming_server(files: &Files) -> Arc<ServerConfig> {
    #[allow(deprecated)] // as flaminio-net's
    let provider = Arc::new(crypto::ring::default_provider());
    let mut roots = RootCertStore::empty();
    roots
        .add(CertificateDer::from_pem_file(&files.ca).unwrap())
        .unwrap();
    let verifier = WebPkiClientVerifier::builder_with_provider(roots.into(), provider.clone())
        .build()
        .unwrap();
    let mut cfg = ServerConfig::builder_with_provider(provider)
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_client_cert_verifier(verifier)
        .with_single_cert(
            vec![CertificateDer::from_pem_file(&files.cert).unwrap()],
            PrivateKeyDer::from_pem_file(&files.key).unwrap(),
        )
        .unwrap();
    cfg.alpn_protocols = vec![b"h2".to_vec()];
    Arc::new(cfg)
}

type Handshakes = Arc<Mutex<Vec<(CertificateDer<'static>, HandshakeKind)>>>;

/// Serves heartbeats at `addr` until the runtime is dropped, which closes its connections.
fn serve(
    addr: SocketAddr,
    tls: Arc<ServerConfig>,
    seen: Handshakes,
) -> (SocketAddr, tokio::runtime::Runtime) {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()
        .unwrap();
    let listener = rt.block_on(tokio::net::TcpListener::bind(addr)).unwrap();
    let addr = listener.local_addr().unwrap();
    rt.spawn(async move {
        let incoming = common::incoming(listener, tls, move |tls| {
            let session = tls.get_ref().1;
            let leaf = session.peer_certificates().unwrap()[0].clone().into_owned();
            let kind = session.handshake_kind().unwrap();
            seen.lock().unwrap().push((leaf, kind));
        });
        let heartbeat = tower::service_fn(|req: http::Request<tonic::body::Body>| async {
            // The scheme and authority of the endpoint, as with tonic's own TLS.
            assert_eq!(req.uri().scheme_str(), Some("https"));
            assert!(matches!(req.uri().host(), Some("127.0.0.1" | "[::1]")));
            let codec = tonic_prost::ProstCodec::<
                pb::NodeHeartbeatResponse,
                pb::NodeHeartbeatRequest,
            >::default();
            let answer = tower::service_fn(|_: tonic::Request<pb::NodeHeartbeatRequest>| async {
                Ok::<_, tonic::Status>(tonic::Response::new(pb::NodeHeartbeatResponse {
                    ttl_seconds: 10,
                }))
            });
            Ok::<_, Infallible>(tonic::server::Grpc::new(codec).unary(answer, req).await)
        });
        Server::builder()
            .serve_with_incoming(heartbeat, incoming)
            .await
            .unwrap();
    });
    (addr, rt)
}

#[test]
fn a_reconnection_presents_the_renewed_pair() {
    let ca = Ca::new();
    let tls = resuming_server(&ca.issue("server", META, 1));
    let seen = Handshakes::default();
    let any = SocketAddr::from(([127, 0, 0, 1], 0));
    let (addr, server) = serve(any, tls.clone(), seen.clone());

    let pair = ca.issue("client", IO, 0xa1).pair().unwrap();
    let mut cfg = common::config(&ca.issue("unused", IO, 9), vec![addr.to_string()], TIMEOUT);
    cfg.tls = pair.client_config(&[b"h2"]).unwrap();
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(cfg, move |_, answer| tx.send(answer).unwrap()).unwrap();
    // Enough calls at once for every worker to connect, so that each has a session to resume.
    let heartbeats = || {
        for id in 0..32 {
            client.call(id, Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()));
        }
        (0..32)
            .map(|_| rx.recv_timeout(Duration::from_secs(20)).unwrap())
            .collect::<Vec<_>>()
    };
    let answered = |a: &Answer| matches!(a, Answer::NodeHeartbeat(_));
    let first = heartbeats();
    assert!(first.iter().all(answered), "{first:?}");
    let before = std::mem::take(&mut *seen.lock().unwrap());
    assert!(!before.is_empty());

    // A renewal alone opens and closes no connection.
    let old = before[0].0.clone();
    let renewed = ca.issue("client", IO, 0xa2);
    assert!(matches!(
        pair.reload(SystemTime::now()).as_slice(),
        [Event::PickedUp(p)] if p.serial == "a2"
    ));
    let new = CertificateDer::from_pem_file(&renewed.cert).unwrap();
    assert_ne!(old, new);
    assert!(before.iter().all(|(leaf, _)| *leaf == old));

    // The server restarts: its connections close, and it still knows their sessions.
    server.shutdown_timeout(Duration::from_secs(5));
    let (_, _server) = serve(addr, tls, seen.clone());
    // A call on a connection that just closed may fail.
    let deadline = std::time::Instant::now() + Duration::from_secs(20);
    while !heartbeats().iter().any(answered) {
        assert!(std::time::Instant::now() < deadline, "never reconnected");
    }
    let after = seen.lock().unwrap();
    assert!(!after.is_empty());
    for (leaf, kind) in after.iter() {
        assert!(*leaf == new, "a reconnection presented the old certificate");
        assert_eq!(*kind, HandshakeKind::Full);
    }
}

/// What a server at the right address, certified for `id`, receives after the handshake of a
/// client's call, and how the call fails (the server never answers it).
fn call_to(id: &str, alpn: &[&[u8]]) -> (Vec<u8>, String) {
    let ca = Ca::new();
    let tls = ca.issue("server", id, 1).pair().unwrap();
    let tls = tls.server_config(alpn).unwrap();
    let rt = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(1)
        .enable_all()
        .build()
        .unwrap();
    let listener = rt.block_on(tokio::net::TcpListener::bind("127.0.0.1:0"));
    let listener = listener.unwrap();
    let addr = listener.local_addr().unwrap().to_string();
    let server = rt.spawn(async move {
        let (tcp, _) = listener.accept().await.unwrap();
        let acceptor = tokio_rustls::TlsAcceptor::from(tls);
        let mut tls = acceptor.accept(tcp).await.unwrap();
        let mut got = vec![0; 14];
        let mut n = 0;
        while n < got.len() {
            match tls.read(&mut got[n..]).await {
                Ok(0) | Err(_) => break,
                Ok(more) => n += more,
            }
        }
        got.truncate(n);
        got
    });
    let cfg = common::config(&ca.issue("client", IO, 2), vec![addr], TIMEOUT);
    let answer = call_blocking(
        &cfg,
        Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()),
    );
    let Answer::Failed { message, .. } = answer.unwrap() else {
        panic!("answered");
    };
    (rt.block_on(server).unwrap(), message)
}

#[test]
fn refuses_a_server_that_is_not_meta() {
    const PREFACE: &[u8] = b"PRI * HTTP/2.0";
    let (got, _) = call_to(META, &[b"h2"]);
    assert_eq!(got, PREFACE);
    for (id, why) in [
        (
            "spiffe://lab/flaminio/node/fl-b/io",
            "spiffe://lab/flaminio/node/fl-b/io is not the metadata service",
        ),
        (
            "spiffe://lab/flaminio/admin/meta",
            "spiffe://lab/flaminio/admin/meta is not the metadata service",
        ),
        (
            "spiffe://other/flaminio/node/m/meta",
            "spiffe://other/flaminio/node/m/meta",
        ),
    ] {
        let (got, message) = call_to(id, &[b"h2"]);
        assert!(got.is_empty(), "{id} was sent {got:?}");
        assert!(message.contains(why), "{id}: {message}");
    }
    let (got, message) = call_to(META, &[]);
    assert!(got.is_empty(), "HTTP/2 without its ALPN: {got:?}");
    assert!(message.contains("HTTP/2"), "{message}");
}

/// The call goes on to the next endpoint.
#[test]
fn a_refused_server_is_left_for_the_next_endpoint() {
    let ca = Ca::new();
    let any = SocketAddr::from(([127, 0, 0, 1], 0));
    let io = resuming_server(&ca.issue("io", "spiffe://lab/flaminio/node/m/io", 1));
    let meta = resuming_server(&ca.issue("meta", META, 2));
    let (io, _io) = serve(any, io, Handshakes::default());
    let (meta, _meta) = serve(any, meta, Handshakes::default());
    let endpoints = vec![io.to_string(), meta.to_string()];
    let cfg = common::config(&ca.issue("client", IO, 3), endpoints, TIMEOUT);
    let answer = call_blocking(
        &cfg,
        Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()),
    );
    assert!(matches!(answer, Ok(Answer::NodeHeartbeat(_))), "{answer:?}");
}

#[test]
fn an_ipv6_endpoint_is_reached() {
    let any = SocketAddr::from((std::net::Ipv6Addr::LOCALHOST, 0));
    if let Err(e) = std::net::TcpListener::bind(any) {
        eprintln!("skipped, no ::1 here: {e}");
        return;
    }
    let ca = Ca::new();
    let tls = resuming_server(&ca.issue("meta", META, 1));
    let (addr, _server) = serve(any, tls, Handshakes::default());
    let cfg = common::config(&ca.issue("client", IO, 2), vec![addr.to_string()], TIMEOUT);
    let answer = call_blocking(
        &cfg,
        Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()),
    );
    assert!(matches!(answer, Ok(Answer::NodeHeartbeat(_))), "{answer:?}");
}
