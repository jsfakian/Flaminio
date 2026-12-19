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

use std::sync::mpsc;
use std::thread;
use std::time::Duration;

use tonic::codegen::http::uri::PathAndQuery;
use tonic::transport::{Certificate, Channel, ClientTlsConfig, Endpoint, Identity};

/// Where the metadata service is, and how to authenticate to it.
#[derive(Debug, Clone)]
pub struct Config {
    /// `ip:port` of each instance.
    pub endpoints: Vec<String>,
    /// PEM certificate and key of this node's data plane, and the CA bundle.
    pub cert_pem: String,
    pub key_pem: String,
    pub ca_pem: String,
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
    ReplaceReplicaStore(pb::ReplaceReplicaStoreRequest),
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
    ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse),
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

/// A running client. Dropping it stops its thread once queued calls are done.
pub struct MetaClient {
    control: mpsc::SyncSender<(u64, Call)>,
    bootstrap: mpsc::SyncSender<(u64, Call)>,
    busy: mpsc::Sender<(u64, Answer)>,
}

const SERVICE: &str = "/flaminio.meta.v1.MetadataService/";

impl MetaClient {
    /// Starts the client thread. `on_answer(id, answer)` runs on that thread for each call.
    pub fn spawn(
        cfg: Config,
        on_answer: impl Fn(u64, Answer) + Send + 'static,
    ) -> Result<Self, ClientError> {
        Self::spawn_guarded(cfg, on_answer, || true)
    }

    /// Production workers revalidate their process admission before each queued call,
    /// endpoint attempt and callback. A request already dispatched may have committed;
    /// this gate cannot undo it and must never infer a new epoch from cancellation.
    pub fn spawn_guarded(
        cfg: Config,
        on_answer: impl Fn(u64, Answer) + Send + 'static,
        mut admit: impl FnMut() -> bool + Send + 'static,
    ) -> Result<Self, ClientError> {
        if cfg.endpoints.is_empty() {
            return Err(ClientError::NoEndpoints);
        }
        let tls = ClientTlsConfig::new()
            .ca_certificate(Certificate::from_pem(&cfg.ca_pem))
            .identity(Identity::from_pem(&cfg.cert_pem, &cfg.key_pem));
        let mut channels = Vec::new();
        for e in &cfg.endpoints {
            let host = e.rsplit_once(':').map_or(e.as_str(), |(h, _)| h);
            let ep = Endpoint::from_shared(format!("https://{e}"))
                .and_then(|ep| ep.tls_config(tls.clone().domain_name(host)))
                .map_err(|err| ClientError::Endpoint(e.clone(), err.to_string()))?
                .timeout(cfg.timeout)
                .connect_timeout(cfg.timeout);
            channels.push(ep);
        }
        let (control, control_rx) = mpsc::sync_channel::<(u64, Call)>(CONTROL_QUEUE);
        let (bootstrap, bootstrap_rx) = mpsc::sync_channel::<(u64, Call)>(BOOTSTRAP_QUEUE);
        let (busy, busy_rx) = mpsc::channel::<(u64, Answer)>();
        thread::Builder::new()
            .name("flaminio-meta".into())
            .spawn(move || {
                let rt = tokio::runtime::Builder::new_current_thread()
                    .enable_all()
                    .build()
                    .expect("tokio runtime");
                // Lazy connections: one per endpoint, kept for the client's life.
                let chans: Vec<Channel> =
                    rt.block_on(async { channels.into_iter().map(|e| e.connect_lazy()).collect() });
                let mut preferred = 0;
                let mut control_streak = 0u8;
                loop {
                    while let Ok((id, answer)) = busy_rx.try_recv() {
                        on_answer(id, answer);
                    }
                    if !admit() {
                        break;
                    }
                    let next = take_fair(&control_rx, &bootstrap_rx, &mut control_streak);
                    let Some((id, call)) = next else {
                        break;
                    };
                    let timeout = cfg.timeout.min(RPC_BUDGET);
                    let answer =
                        rt.block_on(call_any(&chans, &mut preferred, timeout, call, &mut admit));
                    if !admit() {
                        break;
                    }
                    on_answer(id, answer);
                }
            })?;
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
            self.bootstrap.try_send((id, call))
        } else {
            self.control.try_send((id, call))
        };
        if queued.is_err() {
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

/// Weighted 4 control : 1 bootstrap when both classes are ready. Control never waits
/// behind a full bootstrap drain.
fn take_fair(
    control: &mpsc::Receiver<(u64, Call)>,
    bootstrap: &mpsc::Receiver<(u64, Call)>,
    control_streak: &mut u8,
) -> Option<(u64, Call)> {
    loop {
        let prefer_control = *control_streak < 4;
        if prefer_control {
            if let Ok(item) = control.try_recv() {
                *control_streak = control_streak.saturating_add(1);
                return Some(item);
            }
            if let Ok(item) = bootstrap.try_recv() {
                *control_streak = 0;
                return Some(item);
            }
        } else if let Ok(item) = bootstrap.try_recv() {
            *control_streak = 0;
            return Some(item);
        } else if let Ok(item) = control.try_recv() {
            *control_streak = 1;
            return Some(item);
        }
        match control.recv_timeout(Duration::from_millis(5)) {
            Ok(item) => {
                *control_streak = control_streak.saturating_add(1);
                return Some(item);
            }
            Err(mpsc::RecvTimeoutError::Timeout) => {
                if let Ok(item) = bootstrap.try_recv() {
                    *control_streak = 0;
                    return Some(item);
                }
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                return bootstrap.try_recv().ok();
            }
        }
    }
}

/// Tries the preferred endpoint, then the others, until one answers. Each gets `timeout` for
/// the whole call: the channel's own timeouts cover connecting and the request, but not the
/// TLS handshake, which an endpoint that accepts connections and then hangs never finishes.
async fn call_any(
    chans: &[Channel],
    preferred: &mut usize,
    timeout: Duration,
    call: Call,
    admit: &mut dyn FnMut() -> bool,
) -> Answer {
    let mut last = Answer::Failed {
        code: tonic::Code::Unavailable,
        message: "no endpoint answered".into(),
    };
    for k in 0..chans.len() {
        if !admit() {
            return Answer::Failed {
                code: tonic::Code::Cancelled,
                message: "process admission closed".into(),
            };
        }
        let i = (*preferred + k) % chans.len();
        let answer = tokio::time::timeout(timeout, call_one(chans[i].clone(), call.clone()))
            .await
            .unwrap_or_else(|_| Answer::Failed {
                code: tonic::Code::DeadlineExceeded,
                message: format!("no answer within {timeout:?}"),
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
                last = Answer::Failed { code, message };
            }
            a => {
                *preferred = i;
                return a;
            }
        }
    }
    last
}

async fn unary<Req, Resp>(
    ch: Channel,
    method: &'static str,
    req: Req,
) -> Result<Resp, tonic::Status>
where
    Req: prost::Message + Send + Sync + 'static,
    Resp: prost::Message + Default + Send + Sync + 'static,
{
    let mut grpc = tonic::client::Grpc::new(ch)
        .max_decoding_message_size(4 << 20)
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
        Call::ReadIdentityVolumePage(r) => unary(ch, "ReadIdentityVolumePage", r)
            .await
            .map(Answer::ReadIdentityVolumePage),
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
        Call::ReplaceReplicaStore(r) => unary(ch, "ReplaceReplicaStore", r)
            .await
            .map(Answer::ReplaceReplicaStore),
    };
    r.unwrap_or_else(|s| Answer::Failed {
        code: s.code(),
        message: s.message().to_string(),
    })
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
    fn control_progress_is_reserved_under_a_bootstrap_flood() {
        let (control_tx, control_rx) = mpsc::sync_channel(CONTROL_QUEUE);
        let (bootstrap_tx, bootstrap_rx) = mpsc::sync_channel(BOOTSTRAP_QUEUE);
        for i in 0..BOOTSTRAP_QUEUE {
            bootstrap_tx
                .try_send((
                    i as u64,
                    Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()),
                ))
                .unwrap();
        }
        assert!(
            bootstrap_tx
                .try_send((
                    999,
                    Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default())
                ))
                .is_err(),
            "bootstrap queue accepted cap+1"
        );
        control_tx
            .try_send((
                10_000,
                Call::CompleteInitialReplicas(pb::CompleteInitialReplicasRequest::default()),
            ))
            .unwrap();
        let mut streak = 0;
        let first = take_fair(&control_rx, &bootstrap_rx, &mut streak).unwrap();
        assert_eq!(
            first.0, 10_000,
            "ready control call waited behind bootstrap"
        );
        let mut control = 1;
        let mut bootstrap = 0;
        for _ in 0..8 {
            let item = take_fair(&control_rx, &bootstrap_rx, &mut streak).unwrap();
            if item.0 == 10_000 {
                control += 1;
            } else {
                bootstrap += 1;
            }
        }
        assert!(bootstrap > 0, "bootstrap never dispatched");
        assert!(control >= 1);
        assert!(
            !Call::CompleteInitialReplicas(pb::CompleteInitialReplicasRequest::default())
                .bootstrap()
        );
        assert!(Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest::default()).bootstrap());
    }
}
