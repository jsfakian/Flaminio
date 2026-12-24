//! The network thread: replication sessions in both directions.
//!
//! One thread runs one async executor. It does three jobs:
//! - **replica side:** it accepts TLS connections and opens their sessions (certificate and
//!   token checks in `flaminio_net::session`);
//! - **target side:** it opens sessions to other nodes' replicas when the engine asks;
//! - **both sides:** it moves frames between the connections and the engine.
//!
//! The engine never blocks on the network, and the network never touches the engine's state.

use std::cell::{Cell, RefCell};
use std::collections::HashMap;
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::rc::{Rc, Weak};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;

use flaminio_net::frame::Frame;
use flaminio_net::session::{
    self, AcceptedIdentity, Admission, GrantReservations, PreReadyQueue, SessionError,
};
use flaminio_net::token::TokenKey;
use flaminio_repl::types::StoreId;
use futures_rustls::rustls::{ClientConfig, ServerConfig};
use futures_rustls::{TlsAcceptor, TlsConnector};
use smol::channel;

use crate::clock::{ClockDomain, ClockGeneration, ClockObserver};
use crate::replica::Reply;

/// Identifies an accepted connection (replica side).
pub type ConnId = u64;
/// Identifies an outgoing session (target side), chosen by the engine.
pub type Key = u64;

/// From the network thread to the engine.
pub enum NetEvent {
    /// Replica side: a session passed its certificate, token and store checks. The engine
    /// answers on `replies`, in order, after identity bootstrap.
    Opened {
        conn: ConnId,
        accepted: Box<AcceptedIdentity>,
        replies: channel::Sender<Reply>,
    },
    /// Replica side: a request on an open session.
    Request { conn: ConnId, frame: Frame },
    /// Replica side: the connection is gone.
    Closed { conn: ConnId },
    /// Target side: a reply on an outgoing session.
    Reply { key: Key, frame: Frame },
    /// Target side: the outgoing session failed or was refused.
    Lost { key: Key, why: String },
}

/// From the engine to the network thread.
pub enum NetCommand {
    /// Cancel both directions and the listener permanently after the shared gate closes.
    Quarantine,
    /// Opens a session to the data plane of `node` at `addr`, starting with `hello`.
    Connect {
        generation: ClockGeneration,
        key: Key,
        addr: SocketAddr,
        node: String,
        hello: Box<Frame>,
    },
    /// Sends on an outgoing session. Frames sent before it is connected wait for it.
    Send {
        generation: ClockGeneration,
        key: Key,
        frame: Frame,
    },
    /// Closes an outgoing session.
    Close { key: Key },
}

/// Accepting sessions: where, with which certificate, and the token key.
pub struct ServerSide {
    pub listener: TcpListener,
    pub tls: Arc<ServerConfig>,
    pub token_key: TokenKey,
}

/// Settings of the network thread.
pub struct NetConfig {
    pub clock: Arc<ClockDomain>,
    pub trust_domain: String,
    /// This node's name, checked against HelloIdentity.receiver_node.
    pub local_node: String,
    /// Opened store UUID. Zero refuses identity sessions.
    pub opened_store: StoreId,
    /// Service-owned lifetime. The engine stores the registered generation here.
    pub store_generation: Arc<AtomicU64>,
    /// None: this node accepts no sessions.
    pub server: Option<ServerSide>,
    /// None: this node opens no sessions.
    pub client: Option<Arc<ClientConfig>>,
}

/// Where the network thread delivers events. It must not block.
pub type Sink = Arc<dyn Fn(NetEvent) + Send + Sync>;

/// The engine's handle on the network thread.
///
/// Cloning shares the command channel. When the last `Net` is dropped the command channel
/// closes and the worker thread is joined, so TLS/accept state is gone before ASan/LSan runs
/// (engine tests used to leak the thread past process teardown).
#[derive(Clone)]
pub struct Net {
    cmds: channel::Sender<NetCommand>,
    clock: Arc<ClockDomain>,
    admission: Arc<Admission>,
    grants: Arc<GrantReservations>,
    store_generation: Arc<AtomicU64>,
    /// Shared so every clone keeps the worker alive; the last drop joins it.
    #[allow(dead_code)] // held for Arc drop → NetWorker::drop → join
    worker: Arc<NetWorker>,
}

/// Owns the join handle; dropped only after every `Net` sender is gone.
struct NetWorker {
    join: Mutex<Option<thread::JoinHandle<()>>>,
}

impl Drop for NetWorker {
    fn drop(&mut self) {
        if let Some(h) = self.join.lock().unwrap_or_else(|e| e.into_inner()).take() {
            let _ = h.join();
        }
    }
}

impl Net {
    pub fn clock_domain(&self) -> &Arc<ClockDomain> {
        &self.clock
    }

    pub fn send(&self, c: NetCommand) {
        let _ = self.cmds.try_send(c);
    }

    pub fn admission(&self) -> &Admission {
        &self.admission
    }

    pub fn grants(&self) -> &GrantReservations {
        &self.grants
    }

    pub fn set_store_generation(&self, generation: u64) {
        self.store_generation.store(generation, Ordering::Release);
    }

    /// Inspect engine adapter commands without starting a network worker in unit tests.
    #[cfg(test)]
    pub(crate) fn test_channel(clock: Arc<ClockDomain>) -> (Self, channel::Receiver<NetCommand>) {
        let (cmds, receiver) = channel::unbounded();
        (
            Self {
                cmds,
                clock,
                admission: Arc::new(Admission::new()),
                grants: Arc::new(GrantReservations::new()),
                store_generation: Arc::new(AtomicU64::new(0)),
                worker: Arc::new(NetWorker {
                    join: Mutex::new(None),
                }),
            },
            receiver,
        )
    }
}

/// Starts the network thread.
pub fn spawn(cfg: NetConfig, sink: Sink) -> std::io::Result<Net> {
    let (cmds, rx) = channel::unbounded::<NetCommand>();
    let cancellation = cfg.clock.subscribe();
    let clock = cfg.clock.clone();
    let admission = Arc::new(Admission::new());
    let grants = Arc::new(GrantReservations::new());
    let store_generation = cfg.store_generation.clone();
    let admission_worker = admission.clone();
    let store_generation_worker = store_generation.clone();
    let listener = match &cfg.server {
        Some(s) => Some(smol::Async::new(s.listener.try_clone()?)?),
        None => None,
    };
    let join = thread::Builder::new()
        .name("flaminio-net".into())
        .spawn(move || {
            let ex = Rc::new(smol::LocalExecutor::new());
            let observer = Rc::new(RefCell::new(cfg.clock.observer()));
            smol::block_on(ex.run(futures_lite::future::or(
                async {
                    if let (Some(listener), Some(server)) = (listener, cfg.server.as_ref()) {
                        let acceptor = TlsAcceptor::from(server.tls.clone());
                        let (td, key) = (cfg.trust_domain.clone(), server.token_key.clone());
                        // Weak: a strong Rc in a task the executor holds is a cycle, and the
                        // executor, the listener and the TLS config would never be freed.
                        let identity = AcceptIdentity {
                            local_node: cfg.local_node.clone(),
                            opened_store: cfg.opened_store,
                            store_generation: store_generation_worker.clone(),
                            admission: admission_worker.clone(),
                        };
                        ex.spawn(accept_loop(
                            Rc::downgrade(&ex),
                            listener,
                            acceptor,
                            td,
                            key,
                            sink.clone(),
                            observer.clone(),
                            identity,
                        ))
                        .detach();
                    }
                    let connector = cfg.client.clone().map(TlsConnector::from);
                    let mut outgoing: HashMap<Key, (channel::Sender<Frame>, smol::Task<()>)> =
                        HashMap::new();
                    while let Ok(c) = rx.recv().await {
                        if !admit(&observer) {
                            break;
                        }
                        match c {
                            NetCommand::Quarantine => break,
                            NetCommand::Connect {
                                generation,
                                key,
                                addr,
                                node,
                                hello,
                            } => {
                                if cfg.clock.check_generation(generation).is_err() {
                                    continue;
                                }
                                let Some(connector) = connector.clone() else {
                                    sink(NetEvent::Lost {
                                        key,
                                        why: "this node opens no sessions".into(),
                                    });
                                    continue;
                                };
                                let (tx, frames) = channel::unbounded();
                                let task = ex.spawn(outgoing_session(
                                    key,
                                    addr,
                                    node,
                                    *hello,
                                    connector,
                                    cfg.trust_domain.clone(),
                                    frames,
                                    sink.clone(),
                                    observer.clone(),
                                ));
                                // Replacing an entry drops (cancels) the old session's task.
                                outgoing.insert(key, (tx, task));
                            }
                            NetCommand::Send {
                                generation,
                                key,
                                frame,
                            } => {
                                if cfg.clock.check_generation(generation).is_err() {
                                    continue;
                                }
                                if let Some((tx, _)) = outgoing.get(&key) {
                                    let _ = tx.try_send(frame);
                                }
                            }
                            NetCommand::Close { key } => {
                                outgoing.remove(&key);
                            }
                        }
                    }
                },
                async {
                    let _ = cancellation.recv().await;
                },
            )));
            // Dropping the executor drops its tasks: the accept loop with its listener, and
            // the sessions.
            drop(ex);
        })?;
    Ok(Net {
        cmds,
        clock,
        admission,
        grants,
        store_generation,
        worker: Arc::new(NetWorker {
            join: Mutex::new(Some(join)),
        }),
    })
}

#[derive(Clone)]
struct AcceptIdentity {
    local_node: String,
    opened_store: StoreId,
    store_generation: Arc<AtomicU64>,
    admission: Arc<Admission>,
}

#[allow(clippy::too_many_arguments)]
async fn accept_loop(
    ex: Weak<smol::LocalExecutor<'_>>,
    listener: smol::Async<TcpListener>,
    acceptor: TlsAcceptor,
    trust_domain: String,
    key: TokenKey,
    sink: Sink,
    observer: Rc<RefCell<ClockObserver>>,
    identity: AcceptIdentity,
) {
    let mut next: ConnId = 1;
    loop {
        let (io, peer) = match listener.accept().await {
            Ok(c) => c,
            Err(e) => {
                eprintln!("flaminio-net: accept failed: {e}");
                continue;
            }
        };
        if !admit(&observer) {
            return;
        }
        if identity.admission.begin_prehello(None).is_err() {
            continue;
        }
        let _ = io.get_ref().set_nodelay(true);
        let conn = next;
        next += 1;
        let (acceptor, td, key, sink) = (
            acceptor.clone(),
            trust_domain.clone(),
            key.clone(),
            sink.clone(),
        );
        // The executor runs this task, so it is alive whenever this runs.
        let Some(ex) = ex.upgrade() else {
            identity.admission.end_prehello(None);
            return;
        };
        let observer = observer.clone();
        let identity = identity.clone();
        ex.spawn(async move {
            let result = serve_conn(
                conn,
                io,
                &acceptor,
                &td,
                &key,
                sink,
                observer,
                identity.clone(),
            )
            .await;
            if let Err(e) = result {
                eprintln!("flaminio-net: session from {peer}: {e}");
            }
        })
        .detach();
    }
}

#[allow(clippy::too_many_arguments)]
async fn serve_conn(
    conn: ConnId,
    io: smol::Async<TcpStream>,
    acceptor: &TlsAcceptor,
    trust_domain: &str,
    key: &TokenKey,
    sink: Sink,
    observer: Rc<RefCell<ClockObserver>>,
    identity: AcceptIdentity,
) -> Result<(), SessionError> {
    let generation = identity.store_generation.load(Ordering::Acquire);
    let tls = async { session::accept_identity_tls(io, acceptor, trust_domain).await };
    let tls_timed = async {
        smol::Timer::after(session::TLS_DEADLINE).await;
        Err(SessionError::Refused("identity TLS deadline".into()))
    };
    let (mut stream, peer_node) = match futures_lite::future::or(tls, tls_timed).await {
        Ok(pair) => pair,
        Err(e) => {
            identity.admission.end_prehello(None);
            return Err(e);
        }
    };
    if identity.admission.charge_prehello_peer(&peer_node).is_err() {
        identity.admission.end_prehello(None);
        return Err(SessionError::Refused(
            "too many pre-Hello connections from this peer".into(),
        ));
    }
    let hello = async {
        session::finish_accept_identity(
            &mut stream,
            key,
            &identity.local_node,
            identity.opened_store,
            generation,
            peer_node.clone(),
        )
        .await
    };
    let hello_timed = async {
        smol::Timer::after(session::HELLO_DEADLINE).await;
        Err(SessionError::Refused("identity Hello deadline".into()))
    };
    let accepted = futures_lite::future::or(hello, hello_timed).await;
    identity.admission.end_prehello(Some(&peer_node));
    let accepted = accepted?;
    require_admission(&observer)?;
    if identity
        .admission
        .begin_pending(&accepted.peer_node, &accepted.volume)
        .is_err()
    {
        return Err(SessionError::Refused(
            "too many pending identity attempts".into(),
        ));
    }
    // Pre-Ready replies stay bounded; after Fenced the session uses an unbounded queue so
    // ordinary I/O and resync cannot stall on a four-entry cap.
    let (tx, rx) = channel::unbounded();
    let peer = accepted.peer_node.clone();
    let volume = accepted.volume.clone();
    let profile = accepted.profile;
    sink(NetEvent::Opened {
        conn,
        accepted: Box::new(accepted),
        replies: tx,
    });
    let (reader, writer) = futures_lite::io::split(stream.into_inner());
    let mut reader = session::Conn::identity(reader);
    let mut writer = session::Conn::identity(writer);
    // Replies go out in the order the engine produced them. Whichever direction ends first
    // ends the connection.
    let pending = Rc::new(Cell::new(true));
    let pending_out = pending.clone();
    let admission_out = identity.admission.clone();
    let peer_out = peer.clone();
    let volume_out = volume.clone();
    let out = async {
        let mut ready = false;
        let mut pre = PreReadyQueue::new();
        while let Ok(reply) = rx.recv().await {
            require_admission(&observer)?;
            match reply {
                Reply::Send(f) => {
                    if !ready {
                        let becomes_ready =
                            matches!(f, Frame::FencedIdentity { .. } | Frame::Stale { .. });
                        if pre.try_push(f.clone()).is_err() {
                            return Err(SessionError::Refused("pre-Ready queue is full".into()));
                        }
                        ready = becomes_ready;
                        if becomes_ready && pending_out.replace(false) {
                            admission_out.end_pending(&peer_out, &volume_out);
                        }
                    }
                    writer.send(&f).await?;
                }
                Reply::Nothing | Reply::Lookup(_) => {}
                Reply::Close(reason) => {
                    writer.send(&Frame::Refused { reason }).await?;
                    return Err(SessionError::Refused("closed by the engine".into()));
                }
            }
        }
        Ok(())
    };
    let inp = async {
        loop {
            let frame = reader.recv().await?;
            require_admission(&observer)?;
            if let Err(why) = session::check_request_identity(profile, &frame) {
                return Err(SessionError::Refused(format!("{why} (from {peer})")));
            }
            sink(NetEvent::Request { conn, frame });
        }
    };
    let result = futures_lite::future::or(inp, out).await;
    if pending.get() {
        identity.admission.end_pending(&peer, &volume);
    }
    sink(NetEvent::Closed { conn });
    match result {
        Err(SessionError::Io(e)) if e.kind() == std::io::ErrorKind::UnexpectedEof => Ok(()),
        other => other,
    }
}

#[allow(clippy::too_many_arguments)]
async fn outgoing_session(
    key: Key,
    addr: SocketAddr,
    node: String,
    hello: Frame,
    connector: TlsConnector,
    trust_domain: String,
    frames: channel::Receiver<Frame>,
    sink: Sink,
    observer: Rc<RefCell<ClockObserver>>,
) {
    let result: Result<(), SessionError> = async {
        let connect = async {
            let io = smol::Async::<TcpStream>::connect(addr).await?;
            let _ = io.get_ref().set_nodelay(true);
            session::connect_identity_tls(io, &connector, addr.ip(), &trust_domain, &node).await
        };
        let tls_timed = async {
            smol::Timer::after(session::TLS_DEADLINE).await;
            Err(SessionError::Refused("identity TLS deadline".into()))
        };
        let mut conn = futures_lite::future::or(connect, tls_timed).await?;
        let hello_send =
            session::finish_connect_identity(&mut conn, &hello, &node, || admit(&observer));
        let hello_timed = async {
            smol::Timer::after(session::HELLO_DEADLINE).await;
            Err(SessionError::Refused("identity Hello deadline".into()))
        };
        futures_lite::future::or(hello_send, hello_timed).await?;
        let (reader, writer) = futures_lite::io::split(conn.into_inner());
        let mut reader = session::Conn::identity(reader);
        let mut writer = session::Conn::identity(writer);
        let out = async {
            while let Ok(f) = frames.recv().await {
                require_admission(&observer)?;
                writer.send(&f).await?;
            }
            Ok(())
        };
        let inp = async {
            loop {
                let frame = reader.recv().await?;
                require_admission(&observer)?;
                match frame {
                    Frame::Refused { reason } => return Err(SessionError::Refused(reason)),
                    frame => sink(NetEvent::Reply { key, frame }),
                }
            }
        };
        futures_lite::future::or(inp, out).await
    }
    .await;
    let why = match result {
        Ok(()) => "closed".to_string(),
        Err(e) => e.to_string(),
    };
    sink(NetEvent::Lost { key, why });
}

// Sampling and permit creation contain no await, so this executor's observer is never
// borrowed across a context switch. Every frame is ordered against domain quarantine.
fn admit(observer: &RefCell<ClockObserver>) -> bool {
    let mut observer = observer.borrow_mut();
    let Ok(sample) = observer.sample() else {
        return false;
    };
    match observer.success_permit(sample) {
        Ok(permit) => {
            permit.consume();
            true
        }
        Err(_) => false,
    }
}

fn require_admission(observer: &RefCell<ClockObserver>) -> Result<(), SessionError> {
    if admit(observer) {
        Ok(())
    } else {
        Err(SessionError::Refused(
            "clock quarantined; operator restart required".into(),
        ))
    }
}
