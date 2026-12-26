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
use tonic::transport::Server;
use tower::Service;

mod common;
use common::{Ca, IO, META};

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
            // A sweep's call and a lookup: nothing answers them.
            if path.ends_with("/ListTombstones") || path.ends_with("/GetVolume") {
                std::future::pending::<()>().await;
            }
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

fn spawn_server(ca: &Ca, hang_grant: bool, attempts: Arc<AtomicUsize>) -> SocketAddr {
    let tls = ca.issue("server", META, 1).pair().unwrap();
    let tls = tls.server_config(&[b"h2"]).unwrap();
    let (addr_tx, addr_rx) = mpsc::channel();
    std::thread::spawn(move || {
        let rt = tokio::runtime::Builder::new_multi_thread()
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async move {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            addr_tx.send(listener.local_addr().unwrap()).unwrap();
            Server::builder()
                .serve_with_incoming(
                    MetaSvc {
                        hang_grant,
                        attempts,
                    },
                    common::incoming(listener, tls, |_| {}),
                )
                .await
                .expect("meta test server");
        });
    });
    addr_rx.recv().unwrap()
}

fn client_cfg(ca: &Ca, endpoints: Vec<String>, timeout: Duration) -> Config {
    common::config(&ca.issue("client", IO, 2), endpoints, timeout)
}

/// The client's own limit on a reply, which tonic applies before it decodes one.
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

/// A node has one call of its sweeps and one lookup at the service at most: with both stalled, a
/// worker is still free for a `ChangeIsr`, of the volume looked up too.
#[test]
fn a_stalled_sweep_and_lookup_do_not_delay_a_change_isr() {
    let ca = Ca::new();
    let addr = spawn_server(&ca, false, Arc::new(AtomicUsize::new(0)));
    let (tx, rx) = mpsc::channel();
    let client = MetaClient::spawn(
        client_cfg(&ca, vec![addr.to_string()], Duration::from_secs(8)),
        move |id, answer| {
            let _ = tx.send((id, answer));
        },
    )
    .unwrap();
    client.call(1, Call::ListTombstones(Default::default()));
    client.call(
        2,
        Call::GetVolume(pb::GetVolumeRequest {
            id: "v".into(),
            ..Default::default()
        }),
    );
    let change = pb::ChangeIsrRequest {
        volume: "v".into(),
        ..Default::default()
    };
    client.call(3, Call::ChangeIsr(change));
    let first = rx.recv_timeout(Duration::from_secs(3));
    assert!(
        matches!(first, Ok((3, Answer::ChangeIsr(_)))),
        "waited behind the stalled calls: {first:?}"
    );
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

/// Whatever stalls, TCP, TLS or the call, an endpoint that does not answer is left for the next
/// one. A connection attempt also stops when its worker has nothing to do, and runs out of time
/// as the worker's next call begins.
#[test]
fn a_connection_that_times_out_is_unavailable() {
    let ca = Ca::new();
    let silent = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let endpoints = vec![silent.local_addr().unwrap().to_string()];
    let (tx, rx) = mpsc::channel();
    let timeout = Duration::from_millis(200);
    let client = MetaClient::spawn(client_cfg(&ca, endpoints, timeout), move |_, answer| {
        let _ = tx.send(answer);
    })
    .unwrap();
    let mut late = 0;
    for id in 0..12 {
        client.call(id, Call::NodeHeartbeat(pb::NodeHeartbeatRequest::default()));
        let Answer::Failed { code, message } = rx.recv_timeout(Duration::from_secs(8)).unwrap()
        else {
            panic!("a silent endpoint answered");
        };
        use flaminio_metaclient::Code;
        assert!(
            matches!(
                code,
                Code::Unavailable | Code::DeadlineExceeded | Code::Cancelled
            ),
            "{code:?}: {message}"
        );
        late += u32::from(message.contains("no connection within"));
        std::thread::sleep(Duration::from_millis(20));
    }
    assert!(late > 0, "no call met the connection's own timeout");
}
