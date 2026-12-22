//! Sessions over mutual TLS: one connection, one session.
//!
//! **Accepting** (the replica side):
//! 1. The TLS handshake verifies the target's certificate against the CA.
//! 2. The peer must be a node's data plane (`.../node/<node>/io`).
//! 3. The first frame must be a `Hello`, and its capability token must:
//!    - verify under the metadata service's key;
//!    - name the `Hello`'s volume and epoch, and the peer's own node.
//!
//!    A valid node certificate alone grants nothing.
//! 4. Any later `Hello` on the connection is refused.
//!
//! Fencing (refusing an epoch older than the volume's) is the replica core's job.
//!
//! **Connecting** (the target side): the server must prove it is the data plane of the node
//! the target meant to reach.

use std::collections::{HashMap, VecDeque};
use std::net::IpAddr;
use std::sync::Mutex;
use std::time::Duration;

use futures_lite::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use futures_rustls::{TlsAcceptor, TlsConnector};
use rustls_pki_types::ServerName;

use crate::frame::{DecodeError, EncodeError, Frame};
use crate::identity::{IdError, Identity};
use crate::tls::{identity_alpn_ok, peer_identity};
use crate::token::{Claims, IdentityClaims, TokenKey};
use flaminio_repl::types::{Profile, StoreGeneration, StoreId};

#[derive(Debug, thiserror::Error)]
pub enum SessionError {
    #[error("i/o: {0}")]
    Io(#[from] std::io::Error),
    #[error("decode: {0}")]
    Decode(#[from] DecodeError),
    #[error("encode: {0}")]
    Encode(#[from] EncodeError),
    #[error("peer identity: {0}")]
    Identity(#[from] IdError),
    #[error("refused: {0}")]
    Refused(String),
}

/// A framed stream.
pub struct Conn<S> {
    stream: S,
    v4: bool,
}

impl<S> Conn<S> {
    /// Frames over `stream`. It may be one direction only (a half of a split stream): sending
    /// needs `AsyncWrite`, receiving `AsyncRead`.
    pub fn new(stream: S) -> Self {
        Self { stream, v4: false }
    }

    /// Frames of a version-4 identity session.
    pub fn identity(stream: S) -> Self {
        Self { stream, v4: true }
    }

    pub fn into_inner(self) -> S {
        self.stream
    }
}

impl<S: AsyncWrite + Unpin> Conn<S> {
    pub async fn send(&mut self, f: &Frame) -> Result<(), SessionError> {
        let bytes = f.encode_checked()?;
        self.stream.write_all(&bytes).await?;
        self.stream.flush().await?;
        Ok(())
    }

    /// Sends a refusal, best effort, and returns the error to report.
    async fn refuse(&mut self, why: String) -> SessionError {
        let _ = self
            .send(&Frame::Refused {
                reason: why.clone(),
            })
            .await;
        SessionError::Refused(why)
    }
}

impl<S: AsyncRead + Unpin> Conn<S> {
    pub async fn recv(&mut self) -> Result<Frame, SessionError> {
        let mut prefix = [0u8; 4];
        self.stream.read_exact(&mut prefix).await?;
        let n = Frame::body_len(prefix)?;
        let mut body = Vec::new();
        body.try_reserve_exact(n)
            .map_err(|_| DecodeError::Invalid("frame allocation failed"))?;
        body.resize(n, 0);
        self.stream.read_exact(&mut body).await?;
        if self.v4 {
            Ok(Frame::decode_v4(&body)?)
        } else {
            Ok(Frame::decode(&body)?)
        }
    }
}

/// An accepted session: who the peer is and what its token grants.
#[derive(Debug, Clone)]
pub struct Accepted {
    pub peer_node: String,
    /// The `Hello`'s request id, to answer it.
    pub req: u64,
    pub epoch: u64,
    pub session: u64,
    pub claims: Claims,
    /// The volume's geometry, and the chunks placed on this node, as the `Hello` stated them.
    pub size: u64,
    pub chunk_size: u64,
    pub chunks: Vec<u32>,
}

/// Accepts a session on an incoming connection (see the module documentation).
pub async fn accept<IO>(
    io: IO,
    acceptor: &TlsAcceptor,
    trust_domain: &str,
    key: &TokenKey,
) -> Result<(Accepted, Conn<futures_rustls::server::TlsStream<IO>>), SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let tls = acceptor.accept(io).await?;
    let peer = peer_identity(tls.get_ref().1.peer_certificates(), trust_domain);
    let mut conn = Conn::new(tls);
    let peer_node = match peer {
        Ok(id) => match id.node_with("io") {
            Some(n) => n.to_string(),
            None => {
                return Err(conn
                    .refuse(format!("{id} is not a node's data plane"))
                    .await);
            }
        },
        Err(e) => return Err(conn.refuse(e.to_string()).await),
    };
    let Frame::Hello {
        req,
        epoch,
        session,
        volume,
        token,
        size,
        chunk_size,
        chunks,
    } = conn.recv().await?
    else {
        return Err(conn.refuse("the first frame must be Hello".into()).await);
    };
    let claims = match key.verify(&token) {
        Ok(c) => c,
        Err(e) => return Err(conn.refuse(e.to_string()).await),
    };
    if claims.node != peer_node || claims.volume != volume || claims.epoch != epoch {
        let why = format!(
            "token grants {} epoch {} to {}, not {volume} epoch {epoch} to {peer_node}",
            claims.volume, claims.epoch, claims.node
        );
        return Err(conn.refuse(why).await);
    }
    Ok((
        Accepted {
            peer_node,
            req,
            epoch,
            session,
            claims,
            size,
            chunk_size,
            chunks,
        },
        conn,
    ))
}

/// Refuses requests that cannot appear after the session's `Hello`.
pub fn check_request(f: &Frame) -> Result<(), &'static str> {
    match f {
        Frame::Heartbeat { .. }
        | Frame::Write { .. }
        | Frame::Read { .. }
        | Frame::Digest { .. }
        | Frame::Mapped { .. }
        | Frame::Discard { .. }
        | Frame::BeginResync { .. }
        | Frame::Settle { .. }
        | Frame::Copy { .. } => Ok(()),
        Frame::Hello { .. } => Err("one session per connection"),
        _ => Err("not a request"),
    }
}

/// Connects to the data plane of node `node` at `ip` and opens a session with `hello`.
pub async fn connect<IO>(
    io: IO,
    connector: &TlsConnector,
    ip: IpAddr,
    trust_domain: &str,
    node: &str,
    hello: &Frame,
) -> Result<Conn<futures_rustls::client::TlsStream<IO>>, SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    connect_with_admission(io, connector, ip, trust_domain, node, hello, || true).await
}

/// Like `connect`, with a final process admission check after the TLS handshake and
/// immediately before sending the lease-bearing Hello. Transport users supply their gate.
#[allow(clippy::too_many_arguments)]
pub async fn connect_with_admission<IO>(
    io: IO,
    connector: &TlsConnector,
    ip: IpAddr,
    trust_domain: &str,
    node: &str,
    hello: &Frame,
    admit: impl FnOnce() -> bool,
) -> Result<Conn<futures_rustls::client::TlsStream<IO>>, SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let tls = connector
        .connect(ServerName::IpAddress(ip.into()), io)
        .await?;
    let id: Identity = peer_identity(tls.get_ref().1.peer_certificates(), trust_domain)?;
    if id.node_with("io") != Some(node) {
        return Err(SessionError::Refused(format!(
            "expected the data plane of {node}, reached {id}"
        )));
    }
    let mut conn = Conn::new(tls);
    if !admit() {
        return Err(SessionError::Refused(
            "clock quarantined; operator restart required".into(),
        ));
    }
    conn.send(hello).await?;
    Ok(conn)
}

/// Hard identity-session caps from the composed budget. Timers bound resources only.
pub const MAX_PREHELLO: usize = 64;
pub const MAX_PREHELLO_PER_PEER: usize = 8;
pub const TLS_DEADLINE: Duration = Duration::from_secs(5);
pub const HELLO_DEADLINE: Duration = Duration::from_secs(3);
pub const MAX_PENDING: usize = 128;
pub const MAX_PENDING_PER_PEER_VOLUME: usize = 2;
pub const MAX_ACTIVE: usize = 1024;
pub const MAX_ACTIVE_PER_PEER: usize = 16;
pub const MAX_ACTIVE_PER_VOLUME: usize = 64;
pub const MAX_ASSIGNMENT_BYTES: usize = 64 << 20;
pub const PRE_READY_ENTRIES: usize = 4;
pub const PRE_READY_BYTES: usize = 512 << 10;

/// An accepted identity session: the captured store tuple and verified token.
#[derive(Debug, Clone)]
pub struct AcceptedIdentity {
    pub peer_node: String,
    pub req: u64,
    pub epoch: u64,
    pub session: u64,
    pub first_epoch: u64,
    pub profile: Profile,
    pub mode: u8,
    pub claims: IdentityClaims,
    pub size: u64,
    pub chunk_size: u64,
    pub chunks: Vec<u32>,
    pub receiver_node: String,
    pub store: StoreId,
    pub store_generation: StoreGeneration,
    pub volume: String,
    /// Raw capability token, required by OpenReplicaGrant. Never a bearer grant.
    pub token: Vec<u8>,
}

/// Checks a HelloIdentity against the local opened store and authenticated peers.
pub fn check_hello_identity(
    hello: &Frame,
    claims: &IdentityClaims,
    peer_node: &str,
    local_node: &str,
    opened_store: StoreId,
    opened_generation: StoreGeneration,
) -> Result<(), &'static str> {
    let Frame::HelloIdentity {
        profile,
        epoch,
        session,
        first_epoch,
        volume,
        receiver_node,
        expected_device_uuid,
        expected_store_generation,
        ..
    } = hello
    else {
        return Err("the first frame must be HelloIdentity");
    };
    let Some(profile) = Profile::from_wire(u32::from(*profile)) else {
        return Err("unknown identity profile");
    };
    if !profile.supported() {
        return Err("unsupported identity profile");
    }
    if *epoch == 0 || *session == 0 {
        return Err("identity epoch or session is zero");
    }
    if receiver_node != local_node {
        return Err("HelloIdentity receiver is not this node");
    }
    if *expected_device_uuid != opened_store || *expected_store_generation != opened_generation {
        return Err("HelloIdentity store identity does not match the opened store");
    }
    if claims.node != peer_node || claims.volume != *volume || claims.epoch != *epoch {
        return Err("token grants another target, volume or epoch");
    }
    if claims.first_epoch != *first_epoch {
        return Err("token first_epoch does not match HelloIdentity");
    }
    if profile.legacy() {
        if claims.version != 3 || claims.legacy_incarnation == [0; 16] || *first_epoch != 0 {
            return Err("legacy identity requires a signed FLCTv3 incarnation");
        }
    } else if claims.version != 2 || *first_epoch == 0 || claims.legacy_incarnation != [0; 16] {
        return Err("ordinary identity requires FLCTv2 and a positive first_epoch");
    }
    Ok(())
}

/// Accepts a version-4 identity session. TLS, ALPN, token and store checks precede any
/// store action. Unsupported snapshot/root profiles refuse here.
#[allow(clippy::too_many_arguments)]
pub async fn accept_identity<IO>(
    io: IO,
    acceptor: &TlsAcceptor,
    trust_domain: &str,
    key: &TokenKey,
    local_node: &str,
    opened_store: StoreId,
    opened_generation: StoreGeneration,
) -> Result<
    (
        AcceptedIdentity,
        Conn<futures_rustls::server::TlsStream<IO>>,
    ),
    SessionError,
>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let (mut conn, peer_node) = accept_identity_tls(io, acceptor, trust_domain).await?;
    let accepted = finish_accept_identity(
        &mut conn,
        key,
        local_node,
        opened_store,
        opened_generation,
        peer_node,
    )
    .await?;
    Ok((accepted, conn))
}

/// Completes TLS and ALPN, returning the authenticated IO peer. Hello is a later deadline.
pub async fn accept_identity_tls<IO>(
    io: IO,
    acceptor: &TlsAcceptor,
    trust_domain: &str,
) -> Result<(Conn<futures_rustls::server::TlsStream<IO>>, String), SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let tls = acceptor.accept(io).await?;
    if !identity_alpn_ok(tls.get_ref().1.alpn_protocol()) {
        return Err(SessionError::Refused(
            "identity session requires ALPN flaminio-repl/4".into(),
        ));
    }
    let peer = peer_identity(tls.get_ref().1.peer_certificates(), trust_domain);
    let mut conn = Conn::identity(tls);
    let peer_node = match peer {
        Ok(id) => match id.node_with("io") {
            Some(n) => n.to_string(),
            None => {
                return Err(conn
                    .refuse(format!("{id} is not a node's data plane"))
                    .await);
            }
        },
        Err(e) => return Err(conn.refuse(e.to_string()).await),
    };
    Ok((conn, peer_node))
}

/// Reads and checks HelloIdentity after TLS. The caller applies the 3s Hello deadline.
pub async fn finish_accept_identity<IO>(
    conn: &mut Conn<IO>,
    key: &TokenKey,
    local_node: &str,
    opened_store: StoreId,
    opened_generation: StoreGeneration,
    peer_node: String,
) -> Result<AcceptedIdentity, SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let hello = conn.recv().await?;
    let Frame::HelloIdentity {
        req,
        epoch,
        session,
        first_epoch,
        profile,
        mode,
        volume,
        receiver_node,
        expected_device_uuid,
        expected_store_generation,
        token,
        size,
        chunk_size,
        chunks,
        ..
    } = hello.clone()
    else {
        return Err(conn
            .refuse("the first frame must be HelloIdentity".into())
            .await);
    };
    let claims = match key.verify_identity(&token) {
        Ok(c) => c,
        Err(e) => return Err(conn.refuse(e.to_string()).await),
    };
    if let Err(why) = check_hello_identity(
        &hello,
        &claims,
        &peer_node,
        local_node,
        opened_store,
        opened_generation,
    ) {
        return Err(conn.refuse(why.into()).await);
    }
    let Some(profile) = Profile::from_wire(u32::from(profile)) else {
        return Err(conn.refuse("unknown identity profile".into()).await);
    };
    Ok(AcceptedIdentity {
        peer_node,
        req,
        epoch,
        session,
        first_epoch,
        profile,
        mode,
        claims,
        size,
        chunk_size,
        chunks,
        receiver_node,
        store: expected_device_uuid,
        store_generation: expected_store_generation,
        volume,
        token,
    })
}

/// Connects to a replica and opens a version-4 identity session.
#[allow(clippy::too_many_arguments)]
pub async fn connect_identity<IO>(
    io: IO,
    connector: &TlsConnector,
    ip: IpAddr,
    trust_domain: &str,
    node: &str,
    hello: &Frame,
    admit: impl FnOnce() -> bool,
) -> Result<Conn<futures_rustls::client::TlsStream<IO>>, SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    if !matches!(hello, Frame::HelloIdentity { receiver_node, .. } if receiver_node == node) {
        return Err(SessionError::Refused(
            "HelloIdentity receiver must name the replica node".into(),
        ));
    }
    let mut conn = connect_identity_tls(io, connector, ip, trust_domain, node).await?;
    finish_connect_identity(&mut conn, hello, node, admit).await?;
    Ok(conn)
}

/// Completes TLS and ALPN to the named replica. Hello is a later deadline.
pub async fn connect_identity_tls<IO>(
    io: IO,
    connector: &TlsConnector,
    ip: IpAddr,
    trust_domain: &str,
    node: &str,
) -> Result<Conn<futures_rustls::client::TlsStream<IO>>, SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    let tls = connector
        .connect(ServerName::IpAddress(ip.into()), io)
        .await?;
    if !identity_alpn_ok(tls.get_ref().1.alpn_protocol()) {
        return Err(SessionError::Refused(
            "identity session requires ALPN flaminio-repl/4".into(),
        ));
    }
    let id: Identity = peer_identity(tls.get_ref().1.peer_certificates(), trust_domain)?;
    if id.node_with("io") != Some(node) {
        return Err(SessionError::Refused(format!(
            "expected the data plane of {node}, reached {id}"
        )));
    }
    Ok(Conn::identity(tls))
}

/// Sends HelloIdentity after TLS. The caller applies the 3s Hello deadline.
pub async fn finish_connect_identity<IO>(
    conn: &mut Conn<IO>,
    hello: &Frame,
    node: &str,
    admit: impl FnOnce() -> bool,
) -> Result<(), SessionError>
where
    IO: AsyncRead + AsyncWrite + Unpin,
{
    if !matches!(hello, Frame::HelloIdentity { receiver_node, .. } if receiver_node == node) {
        return Err(SessionError::Refused(
            "HelloIdentity receiver must name the replica node".into(),
        ));
    }
    if !admit() {
        return Err(SessionError::Refused(
            "clock quarantined; operator restart required".into(),
        ));
    }
    conn.send(hello).await
}

/// Refuses requests that cannot appear after an identity Hello.
pub fn check_request_identity(profile: Profile, f: &Frame) -> Result<(), &'static str> {
    if !profile.supported() {
        return Err("unsupported identity profile");
    }
    match f {
        Frame::Heartbeat { .. }
        | Frame::Write { .. }
        | Frame::Read { .. }
        | Frame::Digest { .. }
        | Frame::Mapped { .. }
        | Frame::Discard { .. }
        | Frame::BeginResync { .. }
        | Frame::Settle { .. }
        | Frame::Copy { .. } => Ok(()),
        Frame::Hello { .. } | Frame::HelloIdentity { .. } => Err("one session per connection"),
        Frame::Fenced { .. } | Frame::FencedIdentity { .. } => Err("not a request"),
        _ => Err("not a request"),
    }
}

/// A FencedIdentity reply must carry the captured session tuple.
pub fn check_fenced_identity(
    accepted: &AcceptedIdentity,
    frame: &Frame,
) -> Result<(), &'static str> {
    match frame {
        Frame::FencedIdentity {
            req,
            actual_device_uuid,
            actual_store_generation,
            epoch,
            session,
            ..
        } if *req == accepted.req
            && *actual_device_uuid == accepted.store
            && *actual_store_generation == accepted.store_generation
            && *epoch == accepted.epoch
            && *session == accepted.session =>
        {
            Ok(())
        }
        Frame::Stale { .. } => Ok(()),
        _ => Err("FencedIdentity does not match the captured session"),
    }
}

#[derive(Default)]
struct AdmissionState {
    prehello: usize,
    prehello_peer: HashMap<String, usize>,
    pending: usize,
    pending_peer_volume: HashMap<(String, String), usize>,
    active: usize,
    active_peer: HashMap<String, usize>,
    active_volume: HashMap<String, usize>,
    assignment_bytes: usize,
}

/// Per-node identity admission. Caps are enforced before queueing.
#[derive(Default)]
pub struct Admission {
    state: Mutex<AdmissionState>,
}

impl Admission {
    pub fn new() -> Self {
        Self::default()
    }

    fn bump(map: &mut HashMap<String, usize>, key: &str, cap: usize) -> Result<(), &'static str> {
        let n = map.entry(key.to_string()).or_insert(0);
        if *n >= cap {
            return Err("identity admission cap");
        }
        *n += 1;
        Ok(())
    }

    fn drop_count(map: &mut HashMap<String, usize>, key: &str) {
        if let Some(n) = map.get_mut(key) {
            *n = n.saturating_sub(1);
            if *n == 0 {
                map.remove(key);
            }
        }
    }

    /// Admit a TLS/pre-Hello connection. Unidentified peers share the global cap.
    pub fn begin_prehello(&self, peer: Option<&str>) -> Result<(), &'static str> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if state.prehello >= MAX_PREHELLO {
            return Err("too many pre-Hello connections");
        }
        if let Some(peer) = peer {
            Self::bump(&mut state.prehello_peer, peer, MAX_PREHELLO_PER_PEER)?;
        }
        state.prehello += 1;
        Ok(())
    }

    /// After TLS, charge the authenticated peer against the 8-per-peer pre-Hello cap.
    pub fn charge_prehello_peer(&self, peer: &str) -> Result<(), &'static str> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        Self::bump(&mut state.prehello_peer, peer, MAX_PREHELLO_PER_PEER)
    }

    pub fn end_prehello(&self, peer: Option<&str>) {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        state.prehello = state.prehello.saturating_sub(1);
        if let Some(peer) = peer {
            Self::drop_count(&mut state.prehello_peer, peer);
        }
    }

    pub fn begin_pending(&self, peer: &str, volume: &str) -> Result<(), &'static str> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if state.pending >= MAX_PENDING {
            return Err("too many pending identity attempts");
        }
        let key = (peer.to_string(), volume.to_string());
        let n = state.pending_peer_volume.entry(key).or_insert(0);
        if *n >= MAX_PENDING_PER_PEER_VOLUME {
            return Err("too many pending identity attempts for this peer and volume");
        }
        *n += 1;
        state.pending += 1;
        Ok(())
    }

    pub fn end_pending(&self, peer: &str, volume: &str) {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        state.pending = state.pending.saturating_sub(1);
        let key = (peer.to_string(), volume.to_string());
        if let Some(n) = state.pending_peer_volume.get_mut(&key) {
            *n = n.saturating_sub(1);
            if *n == 0 {
                state.pending_peer_volume.remove(&key);
            }
        }
    }

    pub fn activate(
        &self,
        peer: &str,
        volume: &str,
        assignment_bytes: usize,
    ) -> Result<(), &'static str> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if state.active >= MAX_ACTIVE {
            return Err("too many active identity sessions");
        }
        if state
            .assignment_bytes
            .checked_add(assignment_bytes)
            .is_none_or(|n| n > MAX_ASSIGNMENT_BYTES)
        {
            return Err("identity assignment storage exhausted");
        }
        Self::bump(&mut state.active_peer, peer, MAX_ACTIVE_PER_PEER)?;
        if let Err(why) = Self::bump(&mut state.active_volume, volume, MAX_ACTIVE_PER_VOLUME) {
            Self::drop_count(&mut state.active_peer, peer);
            return Err(why);
        }
        state.active += 1;
        state.assignment_bytes += assignment_bytes;
        Ok(())
    }

    pub fn close_active(&self, peer: &str, volume: &str, assignment_bytes: usize) {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        state.active = state.active.saturating_sub(1);
        state.assignment_bytes = state.assignment_bytes.saturating_sub(assignment_bytes);
        Self::drop_count(&mut state.active_peer, peer);
        Self::drop_count(&mut state.active_volume, volume);
    }

    pub fn pending_count(&self) -> usize {
        self.state.lock().unwrap_or_else(|e| e.into_inner()).pending
    }

    pub fn active_count(&self) -> usize {
        self.state.lock().unwrap_or_else(|e| e.into_inner()).active
    }

    pub fn prehello_peer_count(&self, peer: &str) -> usize {
        self.state
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .prehello_peer
            .get(peer)
            .copied()
            .unwrap_or(0)
    }
}

/// Grant-page and pending-authorization caps from the composed budget.
pub const MAX_GRANT_ROWS: usize = 256;
pub const MAX_GRANT_PAGE_BYTES: usize = 136 << 10;
pub const MAX_GRANT_BYTES: usize = 33 << 20;
pub const MAX_GRANT_BYTES_TOTAL: usize = 64 << 20;

/// Pending grant reservations charged before Open and released on Ready/cancel/expiry.
#[derive(Default)]
pub struct GrantReservations {
    total: Mutex<usize>,
}

impl GrantReservations {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn reserve(&self, bytes: usize) -> Result<(), &'static str> {
        if bytes > MAX_GRANT_BYTES {
            return Err("grant reservation exceeds 33MiB");
        }
        let mut total = self.total.lock().unwrap_or_else(|e| e.into_inner());
        let next = total
            .checked_add(bytes)
            .ok_or("grant reservation overflow")?;
        if next > MAX_GRANT_BYTES_TOTAL {
            return Err("grant reservation storage exhausted");
        }
        *total = next;
        Ok(())
    }

    pub fn release(&self, bytes: usize) {
        let mut total = self.total.lock().unwrap_or_else(|e| e.into_inner());
        *total = total.saturating_sub(bytes);
    }
}

/// Pre-Ready reply/event queue: 4 entries and 512 KiB. A full queue closes the attempt.
#[derive(Default)]
pub struct PreReadyQueue {
    entries: VecDeque<(Frame, usize)>,
    bytes: usize,
}

impl PreReadyQueue {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn try_push(&mut self, frame: Frame) -> Result<(), &'static str> {
        if matches!(
            frame,
            Frame::Write { .. } | Frame::Read { .. } | Frame::Copy { .. }
        ) {
            return Err("no data frames before Ready");
        }
        let encoded = frame
            .encode_checked()
            .map_err(|_| "pre-Ready frame is invalid")?;
        if self.entries.len() >= PRE_READY_ENTRIES
            || self.bytes.saturating_add(encoded.len()) > PRE_READY_BYTES
        {
            return Err("pre-Ready queue is full");
        }
        self.bytes += encoded.len();
        self.entries.push_back((frame, encoded.len()));
        Ok(())
    }

    pub fn pop(&mut self) -> Option<Frame> {
        let (frame, n) = self.entries.pop_front()?;
        self.bytes = self.bytes.saturating_sub(n);
        Some(frame)
    }

    pub fn clear(&mut self) {
        self.entries.clear();
        self.bytes = 0;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn ready_sessions_release_pending_while_pending_hellos_stay_capped() {
        let admission = Admission::new();
        for i in 0..MAX_PENDING {
            admission
                .begin_pending(&format!("p{}", i % 16), &format!("v{}", i % 64))
                .unwrap();
        }
        assert!(
            admission.begin_pending("overflow", "v").is_err(),
            "129th pending Hello must refuse"
        );
        for i in 0..MAX_PENDING {
            admission.end_pending(&format!("p{}", i % 16), &format!("v{}", i % 64));
        }
        for i in 0..129 {
            let peer = format!("ready-{}", i % 16);
            let volume = format!("vol-{}", i % 8);
            admission.begin_pending(&peer, &volume).unwrap();
            admission.end_pending(&peer, &volume);
            admission.activate(&peer, &volume, 64).unwrap();
        }
        assert_eq!(admission.pending_count(), 0);
        assert_eq!(admission.active_count(), 129);
    }

    #[test]
    fn authenticated_peer_cannot_fill_the_prehello_pool() {
        let admission = Admission::new();
        for _ in 0..MAX_PREHELLO_PER_PEER {
            admission.begin_prehello(None).unwrap();
            admission.charge_prehello_peer("fl-a").unwrap();
        }
        admission.begin_prehello(None).unwrap();
        assert!(admission.charge_prehello_peer("fl-a").is_err());
        assert_eq!(admission.prehello_peer_count("fl-a"), MAX_PREHELLO_PER_PEER);
        admission.end_prehello(None);
    }

    #[test]
    fn grant_reservation_refuses_over_caps() {
        let grants = GrantReservations::new();
        assert!(grants.reserve(MAX_GRANT_BYTES + 1).is_err());
        grants.reserve(MAX_GRANT_BYTES).unwrap();
        grants
            .reserve(MAX_GRANT_BYTES_TOTAL - MAX_GRANT_BYTES)
            .unwrap();
        assert!(grants.reserve(1).is_err());
        grants.release(MAX_GRANT_BYTES);
        grants.reserve(1).unwrap();
    }
}
