//! Metadata RPC isolation and the 6s / two-endpoint budget.

use std::convert::Infallible;
use std::future::Future;
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc;
use std::task::{Context, Poll};
use std::time::{Duration, Instant};

use flaminio_metaclient::{
    Answer, Call, Config, MetaClient, RPC_BUDGET, VOLUME_PAGE_BYTES, call_blocking, pb,
    volume_page_encoded_len,
};
use rcgen::{
    BasicConstraints, CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType,
};
use tonic::transport::{Certificate, Identity, Server, ServerTlsConfig};
use tower::Service;

const TD: &str = "lab";

struct Issued {
    cert: String,
    key: String,
}

struct Ca {
    params: CertificateParams,
    key: KeyPair,
    pem: String,
}

impl Ca {
    fn new() -> Self {
        let mut params = CertificateParams::new(Vec::<String>::new()).unwrap();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        let key = KeyPair::generate().unwrap();
        let pem = params.self_signed(&key).unwrap().pem();
        Self { params, key, pem }
    }

    fn issue(&self, uri: &str) -> Issued {
        let mut params = CertificateParams::new(Vec::<String>::new()).unwrap();
        params.subject_alt_names = vec![
            SanType::URI(uri.try_into().unwrap()),
            SanType::IpAddress(std::net::IpAddr::from([127, 0, 0, 1])),
        ];
        params.extended_key_usages = vec![
            ExtendedKeyUsagePurpose::ServerAuth,
            ExtendedKeyUsagePurpose::ClientAuth,
        ];
        let key = KeyPair::generate().unwrap();
        let cert = params
            .signed_by(&key, &Issuer::from_params(&self.params, &self.key))
            .unwrap();
        Issued {
            cert: cert.pem(),
            key: key.serialize_pem(),
        }
    }
}

#[derive(Clone)]
struct MetaSvc {
    hang_grant: bool,
    attempts: Arc<AtomicUsize>,
}

impl Service<http::Request<tonic::body::Body>> for MetaSvc {
    type Response = http::Response<tonic::body::Body>;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Self::Response, Self::Error>> + Send>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, req: http::Request<tonic::body::Body>) -> Self::Future {
        self.attempts.fetch_add(1, Ordering::SeqCst);
        let hang_grant = self.hang_grant;
        Box::pin(async move {
            let path = req.uri().path().to_string();
            if path.ends_with("/OpenReplicaGrant") {
                if hang_grant {
                    std::future::pending::<()>().await;
                }
                let mut grpc = tonic::server::Grpc::new(tonic_prost::ProstCodec::<
                    pb::OpenReplicaGrantResponse,
                    pb::OpenReplicaGrantRequest,
                >::default());
                return Ok(grpc.unary(OpenGrant, req).await);
            }
            if path.ends_with("/ReadIdentityVolumePage") {
                let mut grpc = tonic::server::Grpc::new(tonic_prost::ProstCodec::<
                    pb::ReadIdentityVolumePageResponse,
                    pb::ReadIdentityVolumePageRequest,
                >::default());
                return Ok(grpc.unary(PageOfSize, req).await);
            }
            let mut grpc = tonic::server::Grpc::new(tonic_prost::ProstCodec::<
                pb::NodeHeartbeatResponse,
                pb::NodeHeartbeatRequest,
            >::default());
            Ok(grpc.unary(Heartbeat, req).await)
        })
    }
}

#[derive(Clone)]
struct Heartbeat;
impl tonic::server::UnaryService<pb::NodeHeartbeatRequest> for Heartbeat {
    type Response = pb::NodeHeartbeatResponse;
    type Future = Pin<
        Box<dyn Future<Output = Result<tonic::Response<Self::Response>, tonic::Status>> + Send>,
    >;
    fn call(&mut self, _: tonic::Request<pb::NodeHeartbeatRequest>) -> Self::Future {
        Box::pin(async {
            Ok(tonic::Response::new(pb::NodeHeartbeatResponse {
                ttl_seconds: 10,
            }))
        })
    }
}

/// Answers with a page of `next_chunk` bytes.
#[derive(Clone)]
struct PageOfSize;
impl tonic::server::UnaryService<pb::ReadIdentityVolumePageRequest> for PageOfSize {
    type Response = pb::ReadIdentityVolumePageResponse;
    type Future = Pin<
        Box<dyn Future<Output = Result<tonic::Response<Self::Response>, tonic::Status>> + Send>,
    >;
    fn call(&mut self, r: tonic::Request<pb::ReadIdentityVolumePageRequest>) -> Self::Future {
        let want = r.into_inner().next_chunk as usize;
        let page = |id: usize| pb::ReadIdentityVolumePageResponse {
            header: Some(pb::Volume {
                id: "v".repeat(id),
                ..Default::default()
            }),
            ..Default::default()
        };
        // The lengths before the id take the same bytes at both sizes.
        let around = volume_page_encoded_len(&page(want - 64)) - (want - 64);
        let page = page(want - around);
        assert_eq!(volume_page_encoded_len(&page), want);
        Box::pin(async { Ok(tonic::Response::new(page)) })
    }
}

#[derive(Clone)]
struct OpenGrant;
impl tonic::server::UnaryService<pb::OpenReplicaGrantRequest> for OpenGrant {
    type Response = pb::OpenReplicaGrantResponse;
    type Future = Pin<
        Box<dyn Future<Output = Result<tonic::Response<Self::Response>, tonic::Status>> + Send>,
    >;
    fn call(&mut self, _: tonic::Request<pb::OpenReplicaGrantRequest>) -> Self::Future {
        Box::pin(async {
            Ok(tonic::Response::new(pb::OpenReplicaGrantResponse {
                grant: vec![1; 32],
                cursor: 0,
                request_digest: vec![2; 32],
                expires_in_ms: 30_000,
            }))
        })
    }
}

/// rustls 0.23.48 deprecates the ring provider; flaminio-net allows the same deprecation.
#[allow(deprecated)]
fn install_tls_provider() {
    let _ = rustls::crypto::ring::default_provider().install_default();
}

fn spawn_server(ca: &Ca, hang_grant: bool, attempts: Arc<AtomicUsize>) -> SocketAddr {
    let server = ca.issue(&format!("spiffe://{TD}/flaminio/meta"));
    let (addr_tx, addr_rx) = mpsc::channel();
    let ca_pem = ca.pem.clone();
    std::thread::spawn(move || {
        let rt = tokio::runtime::Builder::new_multi_thread()
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async move {
            install_tls_provider();
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            addr_tx.send(listener.local_addr().unwrap()).unwrap();
            let incoming = tokio_stream::wrappers::TcpListenerStream::new(listener);
            let tls = ServerTlsConfig::new()
                .identity(Identity::from_pem(server.cert, server.key))
                .client_ca_root(Certificate::from_pem(ca_pem));
            let server = Server::builder().tls_config(tls).expect("meta test tls");
            server
                .serve_with_incoming(
                    MetaSvc {
                        hang_grant,
                        attempts,
                    },
                    incoming,
                )
                .await
                .expect("meta test server");
        });
    });
    addr_rx.recv().unwrap()
}

fn client_cfg(ca: &Ca, endpoints: Vec<String>, timeout: Duration) -> Config {
    let client = ca.issue(&format!("spiffe://{TD}/flaminio/node/fl-a/io"));
    Config {
        endpoints,
        cert_pem: client.cert,
        key_pem: client.key,
        ca_pem: ca.pem.clone(),
        timeout,
    }
}

/// A page is refused by its size as sent, before it is decoded, and not by what it decodes to.
#[test]
fn a_page_larger_than_the_service_sends_is_refused() {
    let ca = Ca::new();
    let addr = spawn_server(&ca, false, Arc::new(AtomicUsize::new(0)));
    let cfg = client_cfg(&ca, vec![addr.to_string()], Duration::from_secs(8));
    let read = |bytes: usize| {
        let r = pb::ReadIdentityVolumePageRequest {
            next_chunk: bytes as u32,
            ..Default::default()
        };
        call_blocking(&cfg, Call::ReadIdentityVolumePage(r)).unwrap()
    };
    let largest = read(VOLUME_PAGE_BYTES);
    assert!(matches!(largest, Answer::ReadIdentityVolumePage(_)));
    let Answer::Failed { code, .. } = read(VOLUME_PAGE_BYTES + 1) else {
        panic!("a page over the bound was decoded");
    };
    assert_eq!(code, flaminio_metaclient::Code::OutOfRange);
}

#[test]
fn stalled_bootstrap_does_not_delay_a_ready_heartbeat() {
    let ca = Ca::new();
    let attempts = Arc::new(AtomicUsize::new(0));
    let addr = spawn_server(&ca, true, attempts);
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(
        client_cfg(&ca, vec![addr.to_string()], Duration::from_secs(8)),
        move |id, answer| {
            let _ = tx.send((id, answer));
        },
    )
    .unwrap();
    client.call(
        1,
        Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()),
    );
    client.call(2, Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()));
    let deadline = Instant::now() + Duration::from_secs(2);
    let mut heartbeat = None;
    while Instant::now() < deadline {
        if let Ok((id, answer)) = rx.recv_timeout(Duration::from_millis(50))
            && id == 2
        {
            heartbeat = Some(answer);
            break;
        }
    }
    assert!(
        matches!(heartbeat, Some(Answer::NodeHeartbeat(_))),
        "ready heartbeat waited behind a stalled bootstrap RPC"
    );
}

#[test]
fn one_rpc_stays_within_six_seconds_and_two_endpoints() {
    let ca = Ca::new();
    let attempts = Arc::new(AtomicUsize::new(0));
    let endpoints: Vec<String> = (0..3)
        .map(|_| spawn_server(&ca, true, attempts.clone()).to_string())
        .collect();
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(
        client_cfg(&ca, endpoints, Duration::from_secs(3)),
        move |id, answer| {
            let _ = tx.send((id, answer));
        },
    )
    .unwrap();
    let start = Instant::now();
    client.call(
        1,
        Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()),
    );
    let answer = rx.recv_timeout(Duration::from_secs(8)).unwrap();
    let elapsed = start.elapsed();
    assert!(
        elapsed <= RPC_BUDGET + Duration::from_millis(500),
        "RPC ran {elapsed:?}"
    );
    assert!(matches!(answer.1, Answer::Failed { .. }));
    assert_eq!(
        attempts.load(Ordering::SeqCst),
        2,
        "RPC must try exactly two endpoints"
    );
}

#[test]
fn a_later_call_reaches_the_endpoint_after_two_dead_ones() {
    let ca = Ca::new();
    let live = spawn_server(&ca, false, Arc::new(AtomicUsize::new(0)));
    // Bound but never accepting TLS, and refusing: neither ever answers a call.
    let silent = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let endpoints = vec![
        silent.local_addr().unwrap().to_string(),
        "127.0.0.1:1".into(),
        live.to_string(),
    ];
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(
        client_cfg(&ca, endpoints, Duration::from_millis(500)),
        move |id, answer| {
            let _ = tx.send((id, answer));
        },
    )
    .unwrap();
    let heartbeat = |id| {
        client.call(id, Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()));
        rx.recv_timeout(Duration::from_secs(8)).unwrap().1
    };
    assert!(
        matches!(heartbeat(1), Answer::Failed { .. }),
        "the first call may try only the two dead endpoints"
    );
    assert!(
        matches!(heartbeat(2), Answer::NodeHeartbeat(_)),
        "the live third endpoint was never tried"
    );
}
