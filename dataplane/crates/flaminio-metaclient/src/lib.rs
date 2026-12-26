//! The data plane's client of the metadata service: gRPC over mutual TLS, authenticated as the
//! node's data plane (`.../node/<node>/io`).
//!
//! The data plane's engine is a single synchronous thread, so the client runs on a thread of
//! its own with a small tokio runtime. [`MetaClient::call`] queues a call; its answer comes to
//! the callback given at start, on the client's thread. Calls go to the endpoints in turn until
//! one answers: any instance of the service will do.

pub mod pb;

/// The status code of a failed call, for callers that build or match [`Answer::Failed`].
pub use tonic::Code;

use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc;
use std::sync::{Arc, Condvar, Mutex};
use std::task::{Context, Poll};
use std::thread;
use std::time::{Duration, Instant};

use flaminio_net::tls::peer_identity;
use hyper_util::rt::TokioIo;
use tokio::net::TcpStream;
use tokio_rustls::client::TlsStream;
use tokio_rustls::rustls::ClientConfig;
use tokio_rustls::rustls::pki_types::ServerName;
use tonic::codegen::http::Uri;
use tonic::codegen::http::uri::PathAndQuery;
use tonic::codegen::{BoxFuture, Service, StdError};
use tonic::transport::{Channel, Endpoint};

/// Where the metadata service is, and how to authenticate to it.
#[derive(Debug, Clone)]
pub struct Config {
    /// `ip:port` of each instance.
    pub endpoints: Vec<String>,
    /// Presents the certificate of this node's data plane, verifies the server against the CA
    /// bundle, and offers ALPN `h2`.
    pub tls: Arc<ClientConfig>,
    /// The server must be some node's metadata service (`.../node/<n>/meta`) in it.
    pub trust_domain: String,
    /// Deadline of one call on one endpoint.
    pub timeout: Duration,
}

/// Control-class queue depth. Heartbeats, registration, ISR and initial completion share it.
pub const CONTROL_QUEUE: usize = 128;
/// Bootstrap-class queue depth. Grant open/page/finish/cancel share it.
pub const BOOTSTRAP_QUEUE: usize = 128;
/// One metadata RPC, including endpoint attempts, stays within this bound.
pub const RPC_BUDGET: Duration = Duration::from_secs(6);

/// A call to the metadata service.
#[derive(Debug, Clone)]
pub enum Call {
    GetVolume(pb::GetVolumeRequest),
    ChangeIsr(pb::ChangeIsrRequest),
    RegisterNode(pb::RegisterNodeRequest),
    NodeHeartbeat(pb::NodeHeartbeatRequest),
    ListNodes(pb::ListNodesRequest),
    OpenReplicaGrant(pb::OpenReplicaGrantRequest),
    ReadReplicaGrantPage(pb::ReadReplicaGrantPageRequest),
    FinishReplicaGrant(pb::FinishReplicaGrantRequest),
    CancelReplicaGrant(pb::CancelReplicaGrantRequest),
    CompleteInitialReplicas(pb::CompleteInitialReplicasRequest),
    ReadIdentityVolumePage(pb::ReadIdentityVolumePageRequest),
    AttachIdentityVolume(pb::AttachIdentityVolumeRequest),
    ObserveEnrollmentStore(pb::ObserveEnrollmentStoreRequest),
    ListTombstones(pb::ListTombstonesRequest),
    ConfirmDeletion(pb::ConfirmDeletionRequest),
    ListReleases(pb::ListReleasesRequest),
    ConfirmRelease(pb::ConfirmReleaseRequest),
    ReplaceReplicaStore(pb::ReplaceReplicaStoreRequest),
    ListMaintenance(pb::ListMaintenanceRequest),
    StartMaintenance(pb::StartMaintenanceRequest),
    EndMaintenance(pb::EndMaintenanceRequest),
}

impl Call {
    /// Grant paging is bootstrap work; completion and ordinary metadata stay control.
    pub fn bootstrap(&self) -> bool {
        matches!(
            self,
            Self::OpenReplicaGrant(_)
                | Self::ReadReplicaGrantPage(_)
                | Self::FinishReplicaGrant(_)
                | Self::CancelReplicaGrant(_)
        )
    }

    /// Whose work the call is, for taking turns: its volume or grant, or the node's own.
    fn lane(&self) -> &[u8] {
        match self {
            Self::GetVolume(r) => r.id.as_bytes(),
            Self::ChangeIsr(r) => r.volume.as_bytes(),
            Self::OpenReplicaGrant(r) => r.volume.as_bytes(),
            Self::ReadReplicaGrantPage(r) => &r.grant,
            Self::FinishReplicaGrant(r) => &r.grant,
            Self::CancelReplicaGrant(r) => &r.grant,
            Self::CompleteInitialReplicas(r) => r.volume.as_bytes(),
            Self::ReadIdentityVolumePage(r) => r.volume.as_bytes(),
            Self::AttachIdentityVolume(r) => r.volume.as_bytes(),
            Self::ConfirmDeletion(r) => r.volume.as_bytes(),
            Self::ConfirmRelease(r) => r.volume.as_bytes(),
            Self::ReplaceReplicaStore(r) => r.volume.as_bytes(),
            Self::StartMaintenance(r) => r.volume.as_bytes(),
            Self::EndMaintenance(r) => r.volume.as_bytes(),
            Self::RegisterNode(_)
            | Self::NodeHeartbeat(_)
            | Self::ListNodes(_)
            | Self::ObserveEnrollmentStore(_)
            | Self::ListTombstones(_)
            | Self::ListReleases(_)
            | Self::ListMaintenance(_) => &[],
        }
    }
}

/// The answer to a call.
///
/// Identity fields enlarge `Volume`; boxing would change every existing caller.
#[allow(clippy::large_enum_variant)]
#[derive(Debug, Clone)]
pub enum Answer {
    GetVolume(pb::GetVolumeResponse),
    ChangeIsr(pb::ChangeIsrResponse),
    RegisterNode(pb::RegisterNodeResponse),
    NodeHeartbeat(pb::NodeHeartbeatResponse),
    ListNodes(pb::ListNodesResponse),
    OpenReplicaGrant(pb::OpenReplicaGrantResponse),
    ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse),
    FinishReplicaGrant(pb::FinishReplicaGrantResponse),
    CancelReplicaGrant(pb::CancelReplicaGrantResponse),
    CompleteInitialReplicas(pb::CompleteInitialReplicasResponse),
    ReadIdentityVolumePage(pb::ReadIdentityVolumePageResponse),
    AttachIdentityVolume(pb::AttachIdentityVolumeResponse),
    ObserveEnrollmentStore(pb::ObserveEnrollmentStoreResponse),
    ListTombstones(pb::ListTombstonesResponse),
    ConfirmDeletion(pb::ConfirmDeletionResponse),
    ListReleases(pb::ListReleasesResponse),
    ConfirmRelease(pb::ConfirmReleaseResponse),
    ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse),
    ListMaintenance(pb::ListMaintenanceResponse),
    StartMaintenance(pb::StartMaintenanceResponse),
    EndMaintenance(pb::EndMaintenanceResponse),
    /// The service refused the call, or no endpoint answered.
    Failed {
        code: tonic::Code,
        message: String,
    },
}

#[derive(Debug, thiserror::Error)]
pub enum ClientError {
    #[error("no endpoints")]
    NoEndpoints,
    #[error("endpoint {0}: {1}")]
    Endpoint(String, String),
    #[error("cannot start the client thread: {0}")]
    Thread(#[from] std::io::Error),
}

const CONTROL_WORKERS: usize = 4;
const BOOTSTRAP_WORKERS: usize = 2;
const MAX_ENDPOINT_ATTEMPTS: usize = 2;
const RETRY_BACKOFF: [Duration; 2] = [Duration::from_millis(100), Duration::from_millis(200)];

/// How often a worker with nothing queued delivers Busy answers and checks its admission again:
/// one that waited for a call would hold both until the next one.
const IDLE_CHECK: Duration = Duration::from_millis(50);

/// Why a queue gave no call.
enum Empty {
    Idle,
    Closed,
}

/// Queued calls. Lanes take turns, so one volume's calls do not hold up another's; a lane's
/// own calls keep their order.
#[derive(Default)]
struct Lanes {
    lanes: VecDeque<VecDeque<(u64, Call)>>,
    len: usize,
}

impl Lanes {
    fn push(&mut self, item: (u64, Call)) {
        self.len += 1;
        let lane = (self.lanes.iter_mut()).find(|l| l[0].1.lane() == item.1.lane());
        match lane {
            Some(lane) => lane.push_back(item),
            None => self.lanes.push_back(VecDeque::from([item])),
        }
    }

    fn pop(&mut self) -> Option<(u64, Call)> {
        let mut lane = self.lanes.pop_front()?;
        let item = lane.pop_front()?;
        self.len -= 1;
        if !lane.is_empty() {
            self.lanes.push_back(lane);
        }
        Some(item)
    }
}

struct ClassQueue {
    items: Mutex<Lanes>,
    cv: Condvar,
    cap: usize,
    closed: AtomicBool,
}

impl ClassQueue {
    fn new(cap: usize) -> Self {
        Self {
            items: Mutex::new(Lanes::default()),
            cv: Condvar::new(),
            cap,
            closed: AtomicBool::new(false),
        }
    }

    fn try_push(&self, item: (u64, Call)) -> bool {
        let mut items = self.items.lock().unwrap_or_else(|e| e.into_inner());
        if self.closed.load(Ordering::Acquire) || items.len >= self.cap {
            return false;
        }
        items.push(item);
        self.cv.notify_one();
        true
    }

    /// The next call, or `Idle` after `IDLE_CHECK` without one.
    fn pop(&self) -> Result<(u64, Call), Empty> {
        let mut items = self.items.lock().unwrap_or_else(|e| e.into_inner());
        if items.len == 0 && !self.closed.load(Ordering::Acquire) {
            (items, _) = self
                .cv
                .wait_timeout(items, IDLE_CHECK)
                .unwrap_or_else(|e| e.into_inner());
        }
        match items.pop() {
            Some(item) => Ok(item),
            None if self.closed.load(Ordering::Acquire) => Err(Empty::Closed),
            None => Err(Empty::Idle),
        }
    }

    fn close(&self) {
        self.closed.store(true, Ordering::Release);
        self.cv.notify_all();
    }
}

/// A running client. Dropping it stops its workers once queued calls are done.
pub struct MetaClient {
    control: Arc<ClassQueue>,
    bootstrap: Arc<ClassQueue>,
    busy: mpsc::Sender<(u64, Answer)>,
}

impl Drop for MetaClient {
    fn drop(&mut self) {
        self.control.close();
        self.bootstrap.close();
    }
}

/// Opens the connections to one endpoint. tonic's own TLS fixes the client certificate at start
/// and checks no identity of the server.
#[derive(Clone)]
struct Connector {
    address: String,
    name: ServerName<'static>,
    tls: tokio_rustls::TlsConnector,
    trust_domain: String,
    timeout: Duration,
}

impl Connector {
    /// TCP, the TLS handshake, and the check that the server is the metadata service.
    async fn connect(&self) -> Result<TlsStream<TcpStream>, StdError> {
        let tcp = TcpStream::connect(&self.address).await?;
        tcp.set_nodelay(true)?;
        let tls = self.tls.connect(self.name.clone(), tcp).await?;
        let session = tls.get_ref().1;
        if session.alpn_protocol() != Some(b"h2") {
            return Err("the server did not negotiate HTTP/2".into());
        }
        let id = peer_identity(session.peer_certificates(), &self.trust_domain)?;
        if id.node_with("meta").is_none() {
            return Err(format!("{id} is not the metadata service").into());
        }
        Ok(tls)
    }
}

impl Service<Uri> for Connector {
    type Response = TokioIo<TlsStream<TcpStream>>;
    type Error = StdError;
    type Future = BoxFuture<Self::Response, Self::Error>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, _: Uri) -> Self::Future {
        let c = self.clone();
        Box::pin(async move {
            // Bounded here, not by `Endpoint::connect_timeout`: around a connector of ours that
            // one fails a call with `Unknown`, which does not go on to the next endpoint. An
            // error from here is `Unavailable`.
            match tokio::time::timeout(c.timeout, c.connect()).await {
                Ok(r) => r.map(TokioIo::new),
                Err(_) => Err(format!("no connection within {:?}", c.timeout).into()),
            }
        })
    }
}

const SERVICE: &str = "/flaminio.meta.v1.MetadataService/";

impl MetaClient {
    /// Starts the client workers. `on_answer(id, answer)` may run on any worker thread.
    pub fn spawn(
        cfg: Config,
        on_answer: impl Fn(u64, Answer) + Send + Sync + 'static,
    ) -> Result<Self, ClientError> {
        Self::spawn_guarded(cfg, on_answer, || true)
    }

    /// Production workers revalidate their process admission before each queued call,
    /// endpoint attempt and callback. A request already dispatched may have committed;
    /// this gate cannot undo it and must never infer a new epoch from cancellation.
    pub fn spawn_guarded(
        cfg: Config,
        on_answer: impl Fn(u64, Answer) + Send + Sync + 'static,
        admit: impl FnMut() -> bool + Send + 'static,
    ) -> Result<Self, ClientError> {
        if cfg.endpoints.is_empty() {
            return Err(ClientError::NoEndpoints);
        }
        let mut endpoints = Vec::new();
        for e in &cfg.endpoints {
            let host = e.rsplit_once(':').map_or(e.as_str(), |(h, _)| h);
            let host = host.trim_matches(['[', ']']); // of an IPv6 address
            let bad = |why: String| ClientError::Endpoint(e.clone(), why);
            let ep = Endpoint::from_shared(format!("https://{e}"))
                .map_err(|err| bad(err.to_string()))?
                .timeout(cfg.timeout);
            let connector = Connector {
                address: e.clone(),
                name: ServerName::try_from(host.to_string()).map_err(|err| bad(err.to_string()))?,
                tls: cfg.tls.clone().into(),
                trust_domain: cfg.trust_domain.clone(),
                timeout: cfg.timeout,
            };
            endpoints.push((ep, connector));
        }
        let endpoints = Arc::new(endpoints);
        let control = Arc::new(ClassQueue::new(CONTROL_QUEUE));
        let bootstrap = Arc::new(ClassQueue::new(BOOTSTRAP_QUEUE));
        let (busy, busy_rx) = mpsc::channel::<(u64, Answer)>();
        let busy_rx = Arc::new(Mutex::new(busy_rx));
        let on_answer = Arc::new(on_answer);
        let admit = Arc::new(Mutex::new(admit));
        let preferred = Arc::new(AtomicUsize::new(0));
        let timeout = cfg.timeout;
        for (class, workers, queue) in [
            ("control", CONTROL_WORKERS, control.clone()),
            ("bootstrap", BOOTSTRAP_WORKERS, bootstrap.clone()),
        ] {
            for i in 0..workers {
                let queue = queue.clone();
                let busy_rx = busy_rx.clone();
                let on_answer = on_answer.clone();
                let admit = admit.clone();
                let preferred = preferred.clone();
                let endpoints = endpoints.clone();
                thread::Builder::new()
                    .name(format!("flaminio-meta-{class}-{i}"))
                    .spawn(move || {
                        let rt = tokio::runtime::Builder::new_current_thread()
                            .enable_all()
                            .build()
                            .expect("tokio runtime");
                        // Lazy connections belong to this worker's runtime, as the
                        // original single worker created them on its own runtime.
                        let chans: Vec<Channel> = rt.block_on(async {
                            endpoints
                                .iter()
                                .map(|(e, c)| e.connect_with_connector_lazy(c.clone()))
                                .collect()
                        });
                        loop {
                            loop {
                                // Not held while the answer is delivered.
                                let next =
                                    busy_rx.lock().unwrap_or_else(|e| e.into_inner()).try_recv();
                                let Ok((id, answer)) = next else { break };
                                on_answer(id, answer);
                            }
                            if !admit.lock().unwrap_or_else(|e| e.into_inner())() {
                                break;
                            }
                            let (id, call) = match queue.pop() {
                                Ok(item) => item,
                                Err(Empty::Idle) => continue,
                                Err(Empty::Closed) => break,
                            };
                            let mut admit_call =
                                || admit.lock().unwrap_or_else(|e| e.into_inner())();
                            let answer = rt.block_on(call_any(
                                &chans,
                                &preferred,
                                timeout,
                                call,
                                &mut admit_call,
                            ));
                            if !admit.lock().unwrap_or_else(|e| e.into_inner())() {
                                break;
                            }
                            on_answer(id, answer);
                        }
                    })?;
            }
        }
        Ok(Self {
            control,
            bootstrap,
            busy,
        })
    }

    /// Queues a call. Its answer goes to the callback, with `id`. A full class queue
    /// answers Busy immediately so the engine never blocks on metadata.
    pub fn call(&self, id: u64, call: Call) {
        let queued = if call.bootstrap() {
            self.bootstrap.try_push((id, call))
        } else {
            self.control.try_push((id, call))
        };
        if !queued {
            let _ = self.busy.send((
                id,
                Answer::Failed {
                    code: tonic::Code::ResourceExhausted,
                    message: "metadata queue is full".into(),
                },
            ));
        }
    }
}

/// Tries at most two endpoints within the 6s RPC budget, with 100/200ms backoff. An endpoint
/// that fails stops being preferred, so later calls reach the endpoints this one did not try.
async fn call_any(
    chans: &[Channel],
    preferred: &AtomicUsize,
    timeout: Duration,
    call: Call,
    admit: &mut dyn FnMut() -> bool,
) -> Answer {
    let mut last = Answer::Failed {
        code: tonic::Code::Unavailable,
        message: "no endpoint answered".into(),
    };
    if chans.is_empty() {
        return last;
    }
    let start = Instant::now();
    let budget = RPC_BUDGET;
    let attempts = MAX_ENDPOINT_ATTEMPTS.min(chans.len());
    let first = preferred.load(Ordering::Relaxed);
    for attempt in 0..attempts {
        if !admit() {
            return Answer::Failed {
                code: tonic::Code::Cancelled,
                message: "process admission closed".into(),
            };
        }
        if attempt > 0 {
            let backoff = RETRY_BACKOFF[attempt - 1];
            if start.elapsed().saturating_add(backoff) >= budget {
                break;
            }
            tokio::time::sleep(backoff).await;
        }
        let remaining = budget.saturating_sub(start.elapsed());
        if remaining.is_zero() {
            break;
        }
        let slice = timeout.min(remaining);
        let i = (first + attempt) % chans.len();
        let answer = tokio::time::timeout(slice, call_one(chans[i].clone(), call.clone()))
            .await
            .unwrap_or_else(|_| Answer::Failed {
                code: tonic::Code::DeadlineExceeded,
                message: format!("no answer within {slice:?}"),
            });
        match answer {
            // tonic reports its own call and connect timeouts as Cancelled: an endpoint that
            // is unreachable without refusing (a partition) shows up as that.
            Answer::Failed { code, message }
                if matches!(
                    code,
                    tonic::Code::Unavailable
                        | tonic::Code::DeadlineExceeded
                        | tonic::Code::Cancelled
                ) =>
            {
                // Only if no other worker has moved the preference meanwhile.
                let _ = preferred.compare_exchange(
                    i,
                    (i + 1) % chans.len(),
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                );
                last = Answer::Failed { code, message };
            }
            a => {
                preferred.store(i, Ordering::Relaxed);
                return a;
            }
        }
    }
    last
}

/// The largest page of a volume: the service sends no larger one (`identityPageBound` in
/// meta/service), whatever the names and moves in it. A larger reply is refused before it is decoded:
/// a decoded message can hold more memory than its own encoding shows.
pub const VOLUME_PAGE_BYTES: usize = 393_216;

async fn unary<Req, Resp>(
    ch: Channel,
    method: &'static str,
    req: Req,
) -> Result<Resp, tonic::Status>
where
    Req: prost::Message + Send + Sync + 'static,
    Resp: prost::Message + Default + Send + Sync + 'static,
{
    unary_within(ch, method, req, 4 << 20).await
}

/// `unary`, with a reply of at most `max_reply` bytes.
async fn unary_within<Req, Resp>(
    ch: Channel,
    method: &'static str,
    req: Req,
    max_reply: usize,
) -> Result<Resp, tonic::Status>
where
    Req: prost::Message + Send + Sync + 'static,
    Resp: prost::Message + Default + Send + Sync + 'static,
{
    let mut grpc = tonic::client::Grpc::new(ch)
        .max_decoding_message_size(max_reply)
        .max_encoding_message_size(4 << 20);
    grpc.ready()
        .await
        .map_err(|e| tonic::Status::unavailable(e.to_string()))?;
    let path = PathAndQuery::from_maybe_shared(format!("{SERVICE}{method}"))
        .map_err(|e| tonic::Status::internal(e.to_string()))?;
    let codec = tonic_prost::ProstCodec::<Req, Resp>::default();
    grpc.unary(tonic::Request::new(req), path, codec)
        .await
        .map(|r| r.into_inner())
}

async fn call_one(ch: Channel, call: Call) -> Answer {
    let r = match call {
        Call::GetVolume(r) => unary(ch, "GetVolume", r).await.map(Answer::GetVolume),
        Call::ChangeIsr(r) => unary(ch, "ChangeIsr", r).await.map(Answer::ChangeIsr),
        Call::RegisterNode(r) => unary(ch, "RegisterNode", r).await.map(Answer::RegisterNode),
        Call::NodeHeartbeat(r) => unary(ch, "NodeHeartbeat", r)
            .await
            .map(Answer::NodeHeartbeat),
        Call::ListNodes(r) => unary(ch, "ListNodes", r).await.map(Answer::ListNodes),
        Call::OpenReplicaGrant(r) => unary(ch, "OpenReplicaGrant", r)
            .await
            .map(Answer::OpenReplicaGrant),
        Call::ReadReplicaGrantPage(r) => unary(ch, "ReadReplicaGrantPage", r)
            .await
            .map(Answer::ReadReplicaGrantPage),
        Call::FinishReplicaGrant(r) => unary(ch, "FinishReplicaGrant", r)
            .await
            .map(Answer::FinishReplicaGrant),
        Call::CancelReplicaGrant(r) => unary(ch, "CancelReplicaGrant", r)
            .await
            .map(Answer::CancelReplicaGrant),
        Call::CompleteInitialReplicas(r) => unary(ch, "CompleteInitialReplicas", r)
            .await
            .map(Answer::CompleteInitialReplicas),
        Call::ReadIdentityVolumePage(r) => {
            unary_within(ch, "ReadIdentityVolumePage", r, VOLUME_PAGE_BYTES)
                .await
                .map(Answer::ReadIdentityVolumePage)
        }
        Call::AttachIdentityVolume(r) => unary(ch, "AttachIdentityVolume", r)
            .await
            .map(Answer::AttachIdentityVolume),
        Call::ObserveEnrollmentStore(r) => unary(ch, "ObserveEnrollmentStore", r)
            .await
            .map(Answer::ObserveEnrollmentStore),
        Call::ListTombstones(r) => unary(ch, "ListTombstones", r)
            .await
            .map(Answer::ListTombstones),
        Call::ConfirmDeletion(r) => unary(ch, "ConfirmDeletion", r)
            .await
            .map(Answer::ConfirmDeletion),
        Call::ListReleases(r) => unary(ch, "ListReleases", r).await.map(Answer::ListReleases),
        Call::ConfirmRelease(r) => unary(ch, "ConfirmRelease", r)
            .await
            .map(Answer::ConfirmRelease),
        Call::ReplaceReplicaStore(r) => unary(ch, "ReplaceReplicaStore", r)
            .await
            .map(Answer::ReplaceReplicaStore),
        Call::ListMaintenance(r) => unary(ch, "ListMaintenance", r)
            .await
            .map(Answer::ListMaintenance),
        Call::StartMaintenance(r) => unary(ch, "StartMaintenance", r)
            .await
            .map(Answer::StartMaintenance),
        Call::EndMaintenance(r) => unary(ch, "EndMaintenance", r)
            .await
            .map(Answer::EndMaintenance),
    };
    r.unwrap_or_else(|s| Answer::Failed {
        code: s.code(),
        message: s.message().to_string(),
    })
}

/// Encoded size of one grant page, used to enforce the 136 KiB cap.
pub fn grant_page_encoded_len(page: &pb::ReadReplicaGrantPageResponse) -> usize {
    prost::Message::encoded_len(page)
}

/// Encoded size of one page of a volume, used to enforce [`VOLUME_PAGE_BYTES`].
pub fn volume_page_encoded_len(page: &pb::ReadIdentityVolumePageResponse) -> usize {
    prost::Message::encoded_len(page)
}

/// Makes one call and waits for its answer. For tools and tests, not the engine.
pub fn call_blocking(client_cfg: &Config, call: Call) -> Result<Answer, ClientError> {
    let (tx, rx) = mpsc::channel();
    let c = MetaClient::spawn(client_cfg.clone(), move |_, a| {
        let _ = tx.send(a);
    })?;
    c.call(0, call);
    drop(c);
    Ok(rx.recv().unwrap_or(Answer::Failed {
        code: tonic::Code::Unavailable,
        message: "client stopped".into(),
    }))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn volumes_take_turns_and_each_keeps_its_order() {
        let queue = ClassQueue::new(CONTROL_QUEUE);
        let refresh = |id: &str| {
            Call::GetVolume(pb::GetVolumeRequest {
                id: id.into(),
                ..Default::default()
            })
        };
        for id in 0..CONTROL_QUEUE as u64 - 2 {
            assert!(queue.try_push((id, refresh("busy"))));
        }
        assert!(queue.try_push((900, refresh("quiet"))));
        assert!(queue.try_push((901, Call::NodeHeartbeat(Default::default()))));
        assert!(!queue.try_push((902, refresh("quiet"))), "accepted cap+1");
        let order: Vec<u64> = std::iter::from_fn(|| queue.pop().ok().map(|(id, _)| id))
            .take(5)
            .collect();
        assert_eq!(order, [0, 900, 901, 1, 2]);
        assert!(queue.try_push((903, refresh("quiet"))));
    }

    #[test]
    fn control_progress_is_reserved_under_a_bootstrap_flood() {
        let bootstrap = ClassQueue::new(BOOTSTRAP_QUEUE);
        for i in 0..BOOTSTRAP_QUEUE {
            assert!(bootstrap.try_push((
                i as u64,
                Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()),
            )));
        }
        assert!(
            !bootstrap.try_push((
                999,
                Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default())
            )),
            "bootstrap queue accepted cap+1"
        );
        let control = ClassQueue::new(CONTROL_QUEUE);
        assert!(control.try_push((
            10_000,
            Call::CompleteInitialReplicas(pb::CompleteInitialReplicasRequest::default()),
        )));
        assert!(
            matches!(control.pop(), Ok((10_000, _))),
            "ready control call waited behind bootstrap"
        );
        assert!(
            !Call::CompleteInitialReplicas(pb::CompleteInitialReplicasRequest::default())
                .bootstrap()
        );
        assert!(Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()).bootstrap());
    }
}
