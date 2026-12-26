//! `flaminio-io node`: a phase-1 data-plane node (docs/phase1-plan.md, step 4).
//!
//! **Every node** serves replicas of its local store to the volume targets of other nodes
//! (and its own), over mutual TLS. It registers with the metadata service and sends liveness
//! heartbeats.
//!
//! A root-only control socket accepts targets only with an authorized agent/admin Attach
//! handoff bound to the healthy daemon's current unpredictable challenge.
//!
//! One shared engine owns the store and every state machine. Its dedicated input thread runs
//! with or without devices; queue threads submit and flush I/O under the same engine mutex.
//! Network, metadata and commit events wake the input thread through its node-wide eventfd.

use std::fs::File;
use std::net::{SocketAddr, TcpListener};
use std::path::PathBuf;
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use flaminio_metaclient::MetaClient;
use flaminio_net::frame::ALPN_V4;
use flaminio_net::tls::{ClientConfig, Files, Pair, RELOAD_INTERVAL, ServerConfig};
use flaminio_net::token::TokenKey;
use flaminio_node::engine::{Engine, EngineConfig, Input, Output};
use flaminio_node::net::{self, NetConfig, ServerSide};
use flaminio_node::replica::ReplicaService;
use flaminio_node::scrub::ScrubConfig;
use flaminio_repl::latency::LatencyConfig;
use flaminio_repl::types::Timing;
use flaminio_store::{Allocation, BlockDevice, Store, StoreConfig};

use crate::cli::{format_if_asked, parse_size};

const USAGE: &str = "\
usage: flaminio-io node --device PATH --node NAME --listen IP:PORT --meta IP:PORT[,IP:PORT...]
                        --pki DIR --trust-domain TD [options]
      --clock-contract PATH root-owned physical-boottime-v1 deployment attestation (required)
      --state-dir DIR      durable per-volume run marks (default /var/lib/flaminio)
      --advertise IP:PORT  replication address registered for this node (default: --listen)
      --format             format the device first (refuses an existing Flaminio disk
                           unless --force). Format writes a new store UUID; the new store
                           does not inherit the old UUID's earned membership
      --force              allow --format to destroy an existing Flaminio disk
      --buffered           use the page cache instead of O_DIRECT
      --attach/--token     legacy startup flags refused; use the authorized control handshake
      --depth N            ublk queue depth (default 128)
      --io-buf SIZE        largest single I/O, at most 1M (default 512K)
      --poll-us N          after any completion, a queue thread checks its ring without sleeping
                           for N microseconds before it blocks (default 0: never). Spends CPU
                           under load to save the wake-ups of low queue depths
      --queues N           ublk queues, each served by a thread of its own (default 1). The
                           kernel maps each submitting CPU to one queue: more queues serve more
                           submitting threads at once. One per CPU lowers latency at low queue
                           depth, as each CPU's requests stay on it; but a single deep submitter
                           then shares its CPU with its queue's thread, and loses throughput.
                           With several queues the kernel gives the device no I/O scheduler.
                           Each queue has its own buffers (docs/issues/9)
      --no-verify          EXPERIMENT ONLY: skip the checksum check of local reads (to measure
                           what verification costs)
      --zero-copy          local reads go straight from the disk into the request's pages
                           (ublk auto buffer registration): no copy, and so no checksum
                           verification of those reads. For measuring; see docs/performance-plan.md
      --gather-us N        after a commit, the next waits up to N microseconds for the writes
                           just acknowledged to come back, so that they commit together
                           (default 300; 0: never waits)
      --commit-target-mib N
                           a commit of large writes starts once it holds N MiB, or the client's
                           writes outstanding at the last commit (default 8). Its staged group
                           is held meanwhile, its data written at once (docs/issues/10). 0: gather
                           by count and time only, as before
      --flush-coalesce N   up to N commits share one fdatasync (0/1: off; 2: partner with
                           staged early data; needs --commit-target-mib 0). Default 0
      --sync-commits       commits block the queue thread until durable (as before commits
                           went asynchronous): for comparing
      --pipelined-commits  up to 4 commits in flight (spec §6.2): for measuring. Off by
                           default; opening with this sets the on-disk feature. A disk that
                           already has it still recovers by its rules without this flag
      --defer-taskrun      EXPERIMENT: queue rings with IORING_SETUP_SINGLE_ISSUER and
                           DEFER_TASKRUN (completion work runs only when the queue thread asks
                           for events). Not with --poll-us
      --first-fit          new data goes to the lowest free clusters, reusing freed space,
                           instead of continuing from the last allocation: for comparing
      --id N               floor for monotone ublk ids (default: above all present/recorded ids)
      --max-volumes N      attached/starting/stopping devices, 1 to 16 (default 8). Each costs
                          depth × --io-buf per queue (64 MiB by default), virtual until touched
      --max-maintenance N  maintenance targets at a time, 0 to 16 (default 2; 0: none): a drain's
                          moves of volumes that no client holds, without a device
      --scrub-rate-mib N   a scrub pass reads and checks every stored block of the disk, at no
                           more than N MiB/s, 1 to 1024 (default 32). A --buffered node runs none
      --scrub-period-hours N|off
                           a pass starts by itself N hours after the start, and N hours after
                           each pass ended, 1 to 87600 (default 336); off: on request only
      --control PATH       control socket for attach and detach (default /run/flaminio/node.sock)
      --enroll-operation UUID
                           maintenance: observe the opened store for this enrollment and exit.
                           Create, attach and replica service refuse until identity mode is ACTIVE

PKI directory: io.crt and io.key (this node's data-plane identity), ca.crt (the CA bundle) and
token.pub (the metadata service's token key). Runs in the foreground.";

#[derive(Clone)]
pub(crate) struct NodeConfig {
    pub clock_contract: PathBuf,
    pub state_dir: PathBuf,
    pub device: String,
    pub format: bool,
    pub force: bool,
    pub buffered: bool,
    pub node: String,
    pub listen: Option<SocketAddr>,
    pub advertise: Option<SocketAddr>,
    pub meta: Vec<String>,
    pub pki: PathBuf,
    pub trust_domain: String,
    pub attach: Option<String>,
    pub token: Option<PathBuf>,
    pub depth: u16,
    pub io_buf: u32,
    pub id: i32,
    pub max_volumes: usize,
    pub max_maintenance: usize,
    pub control: PathBuf,
    pub scrub: ScrubConfig,
    pub zero_copy: bool,
    pub no_verify: bool,
    pub queues: u16,
    pub poll_us: u64,
    pub gather_us: Option<u64>,
    /// `None`: default (off); `Some(n)`: n MiB byte floor (0: same as off).
    pub commit_target_mib: Option<u64>,
    /// 0/1: off; 2: two commits share one fdatasync.
    pub flush_coalesce: u8,
    pub sync_commits: bool,
    pub pipelined_commits: bool,
    pub first_fit: bool,
    pub defer_taskrun: bool,
    pub enroll_operation: Option<[u8; 16]>,
}

fn parse(args: &[String]) -> Result<NodeConfig, String> {
    let mut c = NodeConfig {
        clock_contract: PathBuf::new(),
        state_dir: PathBuf::from("/var/lib/flaminio"),
        device: String::new(),
        format: false,
        force: false,
        buffered: false,
        node: String::new(),
        listen: None,
        advertise: None,
        meta: Vec::new(),
        pki: PathBuf::from("/etc/flaminio/pki"),
        trust_domain: String::new(),
        attach: None,
        token: None,
        depth: 128,
        io_buf: 512 << 10,
        id: -1,
        max_volumes: 8,
        max_maintenance: 2,
        control: PathBuf::from("/run/flaminio/node.sock"),
        scrub: ScrubConfig::default(),
        zero_copy: false,
        no_verify: false,
        queues: 1,
        poll_us: 0,
        gather_us: None,
        commit_target_mib: None,
        flush_coalesce: 0,
        sync_commits: false,
        pipelined_commits: false,
        first_fit: false,
        defer_taskrun: false,
        enroll_operation: None,
    };
    let (mut scrub_rate, mut scrub_period) = (32, Some(336));
    let mut it = args.iter();
    while let Some(flag) = it.next() {
        let mut value = || {
            it.next()
                .cloned()
                .ok_or_else(|| format!("{flag} needs a value"))
        };
        let addr = |s: String| s.parse::<SocketAddr>().map_err(|e| format!("{s}: {e}"));
        match flag.as_str() {
            "--clock-contract" => c.clock_contract = value()?.into(),
            "--state-dir" => c.state_dir = value()?.into(),
            "--device" => c.device = value()?,
            "--format" => c.format = true,
            "--force" => c.force = true,
            "--buffered" => c.buffered = true,
            "--node" => c.node = value()?,
            "--listen" => c.listen = Some(addr(value()?)?),
            "--advertise" => c.advertise = Some(addr(value()?)?),
            "--meta" => c.meta = value()?.split(',').map(str::to_string).collect(),
            "--pki" => c.pki = value()?.into(),
            "--trust-domain" => c.trust_domain = value()?,
            "--attach" | "--token" => return Err("legacy --attach/--token cannot start a target; start unattached with --clock-contract PATH, then use an authorized agent/admin Attach challenge handoff".into()),
            "--depth" => c.depth = value()?.parse().map_err(|_| "invalid --depth")?,
            "--io-buf" => {
                c.io_buf =
                    u32::try_from(parse_size(&value()?)?).map_err(|_| "--io-buf too large")?
            }
            "--id" => c.id = value()?.parse().map_err(|_| "invalid --id")?,
            "--max-volumes" => c.max_volumes = value()?.parse().map_err(|_| "invalid --max-volumes")?,
            "--max-maintenance" => {
                c.max_maintenance = value()?.parse().map_err(|_| "invalid --max-maintenance")?
            }
            "--control" => c.control = value()?.into(),
            "--scrub-rate-mib" => {
                scrub_rate = value()?.parse().map_err(|_| "invalid --scrub-rate-mib")?
            }
            "--scrub-period-hours" => {
                scrub_period = match value()?.as_str() {
                    "off" => None,
                    hours => Some(hours.parse().map_err(|_| "invalid --scrub-period-hours")?),
                }
            }
            "--zero-copy" => c.zero_copy = true,
            "--no-verify" => c.no_verify = true,
            "--poll-us" => c.poll_us = value()?.parse().map_err(|_| "invalid --poll-us")?,
            "--gather-us" => {
                c.gather_us = Some(value()?.parse().map_err(|_| "invalid --gather-us")?)
            }
            "--commit-target-mib" => {
                c.commit_target_mib = Some(
                    value()?
                        .parse()
                        .map_err(|_| "invalid --commit-target-mib")?,
                )
            }
            "--flush-coalesce" => {
                c.flush_coalesce = value()?.parse().map_err(|_| "invalid --flush-coalesce")?;
                if c.flush_coalesce > 2 {
                    return Err("--flush-coalesce must be 0, 1, or 2".into());
                }
            }
            "--sync-commits" => c.sync_commits = true,
            "--pipelined-commits" => c.pipelined_commits = true,
            "--first-fit" => c.first_fit = true,
            "--defer-taskrun" => c.defer_taskrun = true,
            "--enroll-operation" => {
                let text = value()?;
                if !flaminio_io::text::canonical_boot(&text) {
                    return Err("--enroll-operation must be a canonical nonzero UUID".into());
                }
                c.enroll_operation = flaminio_io::text::parse_lid(&text);
                if c.enroll_operation.is_none() {
                    return Err("--enroll-operation must be a canonical nonzero UUID".into());
                }
            }
            "--queues" => {
                c.queues = value()?.parse().map_err(|_| "invalid --queues")?;
                if c.queues == 0 || c.queues > 64 {
                    return Err("--queues must be 1 to 64".into());
                }
            }
            _ => return Err(format!("unknown argument {flag}\n\n{USAGE}")),
        }
    }
    if c.device.is_empty()
        || c.node.is_empty()
        || c.listen.is_none()
        || c.meta.is_empty()
        || c.trust_domain.is_empty()
    {
        return Err(USAGE.into());
    }
    if c.attach.is_some() || c.token.is_some() {
        return Err("legacy --attach/--token cannot start a target; start unattached with --clock-contract PATH, then use an authorized agent/admin Attach challenge handoff".into());
    }
    if c.clock_contract.as_os_str().is_empty() {
        return Err("node requires --clock-contract PATH".into());
    }
    if !(1..=16).contains(&c.max_volumes) {
        return Err("--max-volumes must be 1 to 16".into());
    }
    if c.max_maintenance > 16 {
        return Err("--max-maintenance must be 0 to 16".into());
    }
    c.scrub = ScrubConfig::new(scrub_rate, scrub_period)?;
    if c.id < -1 || c.id > 1048575 {
        return Err("--id must be -1 or 0 to 1048575".into());
    }
    // A write or read travels as one frame of at most 1 MiB of data.
    if c.io_buf == 0 || c.io_buf > (1 << 20) || !c.io_buf.is_multiple_of(4096) {
        return Err("--io-buf must be a multiple of 4K, at most 1M".into());
    }
    if c.flush_coalesce == 2 && c.commit_target_mib != Some(0) {
        // While staged groups are held, no partner is ever promoted: a commit's flush would
        // wait for one as long as writes keep coming.
        return Err("--flush-coalesce 2 needs --commit-target-mib 0".into());
    }
    if c.defer_taskrun && c.poll_us != 0 {
        // Polling checks the ring without entering the kernel, where deferred completion work
        // would run.
        return Err("--defer-taskrun does not work with --poll-us".into());
    }
    Ok(c)
}

/// What wakes the engine thread when another thread hands it an input.
pub(crate) type Wake = Arc<dyn Fn() + Send + Sync>;

/// The engine and the channel that feeds it.
pub(crate) struct Parts<D: BlockDevice> {
    pub engine: Engine<D>,
    pub inputs: mpsc::Receiver<Input>,
    pub sender: mpsc::Sender<Input>,
    pub marks: crate::epochs::RunMarks,
}

/// The node's data-plane certificate: replication and the metadata client present it.
fn io_pair(c: &NodeConfig) -> Result<Arc<Pair>, String> {
    let files = Files {
        cert: c.pki.join("io.crt"),
        key: c.pki.join("io.key"),
        ca: c.pki.join("ca.crt"),
    };
    files.pair().map_err(|e| e.to_string())
}

/// What the node's connections present and verify.
struct NodeTls {
    /// Replication, accepting and connecting.
    server: Arc<ServerConfig>,
    client: Arc<ClientConfig>,
    /// The metadata client.
    meta: Arc<ClientConfig>,
}

/// The configurations of the node's one pair, whose files are read `every` so often from now on,
/// and whose events go to `out`. A log that cannot be written stops nothing.
fn node_tls(
    c: &NodeConfig,
    every: Duration,
    mut out: impl std::io::Write + Send + 'static,
) -> Result<NodeTls, String> {
    let pair = io_pair(c)?;
    let tls = NodeTls {
        server: pair.server_config(&[ALPN_V4]).map_err(|e| e.to_string())?,
        client: pair.client_config(&[ALPN_V4]).map_err(|e| e.to_string())?,
        meta: pair.client_config(&[b"h2"]).map_err(|e| e.to_string())?,
    };
    pair.watch(every, move |event| {
        let _ = writeln!(out, "flaminio-io: {event}");
    })
    .map_err(|e| format!("certificate thread: {e}"))?;
    Ok(tls)
}

fn meta_config(c: &NodeConfig, tls: Arc<ClientConfig>) -> flaminio_metaclient::Config {
    flaminio_metaclient::Config {
        endpoints: c.meta.clone(),
        tls,
        trust_domain: c.trust_domain.clone(),
        timeout: Duration::from_secs(3),
    }
}

fn engine_config(c: &NodeConfig, listen: SocketAddr) -> EngineConfig {
    EngineConfig {
        node: c.node.clone(),
        address: c.advertise.unwrap_or(listen).to_string(),
        timing: Timing::default(),
        max_io: 256,
        heartbeat: Some(Duration::from_secs(3)),
        // Without the Linux driver, nothing answers a start.
        max_maintenance: if cfg!(target_os = "linux") {
            c.max_maintenance
        } else {
            0
        },
        latency: Some(LatencyConfig::default()),
    }
}

/// Starts everything but the engine's own thread: store, replica service, network thread,
/// metadata client and, given the store's `medium` to read from, the scrub's reader.
pub(crate) fn build<D: BlockDevice + 'static>(
    c: &NodeConfig,
    dev: D,
    wake: Wake,
    admission: &crate::clock::Admission,
    medium: Option<File>,
) -> Result<Parts<D>, String> {
    let marks = crate::epochs::RunMarks::open(&c.state_dir)?;
    format_if_asked(&dev, &c.device, c.format, c.force)?;
    let config = StoreConfig {
        allocation: if c.first_fit {
            Allocation::FirstFit
        } else {
            Allocation::NextFit
        },
        pipelined_commits: c.pipelined_commits,
        flush_coalesce: c.flush_coalesce,
        ..StoreConfig::default()
    };
    let store = Store::open(dev, config).map_err(|e| format!("open store: {e}"))?;
    let uuid = store.superblock().disk_uuid;
    if uuid.is_nil() {
        return Err("opened store has a nil disk UUID".into());
    }
    let stats = store.stats();
    eprintln!(
        "flaminio-io: store ready, uuid {uuid}, {} chunk replicas, {} of {} clusters used",
        stats.chunks, stats.data_used, stats.data_clusters
    );
    let service = ReplicaService::new(store);

    let tls = node_tls(c, RELOAD_INTERVAL, std::io::stderr())?;
    let token_pub = c.pki.join("token.pub");
    let token_key =
        std::fs::read_to_string(&token_pub).map_err(|e| format!("{}: {e}", token_pub.display()))?;
    let token_key = TokenKey::from_pem(&token_key).map_err(|e| format!("token.pub: {e}"))?;
    let listen = c.listen.expect("checked");
    let listener = TcpListener::bind(listen).map_err(|e| format!("listen on {listen}: {e}"))?;

    let (tx, rx) = mpsc::channel::<Input>();
    let (net_tx, net_wake) = (Mutex::new(tx.clone()), wake.clone());
    let net = net::spawn(
        NetConfig {
            clock: admission.domain.clone(),
            trust_domain: c.trust_domain.clone(),
            local_node: c.node.clone(),
            opened_store: service.store_id(),
            store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
            server: Some(ServerSide {
                listener,
                tls: tls.server,
                token_key,
            }),
            client: Some(tls.client),
        },
        Arc::new(move |e| {
            let _ = net_tx.lock().expect("sink").send(Input::Net(e));
            net_wake();
        }),
    )
    .map_err(|e| format!("network thread: {e}"))?;

    let (meta_tx, meta_wake) = (Mutex::new(tx.clone()), wake.clone());
    let mut meta_clock = admission.domain.observer();
    let meta = MetaClient::spawn_guarded(
        meta_config(c, tls.meta),
        move |id, answer| {
            let _ = meta_tx
                .lock()
                .expect("sink")
                .send(Input::Meta { id, answer });
            meta_wake();
        },
        move || {
            let Ok(sample) = meta_clock.sample() else {
                return false;
            };
            meta_clock.domain().admit(sample).is_ok()
        },
    )
    .map_err(|e| format!("metadata client: {e}"))?;

    let mut engine = Engine::new(
        engine_config(c, listen),
        service,
        net,
        Box::new(meta),
        admission.domain.clone(),
        admission.nonce,
    )?;
    engine.load_run_marks(marks.snapshot())?;
    match medium {
        Some(medium) => {
            let reader = crate::scrub_io::Reader::spawn(medium, tx.clone(), wake)
                .map_err(|e| format!("scrub thread: {e}"))?;
            engine.enable_scrub(Box::new(reader), c.scrub, Instant::now());
        }
        None => eprintln!("flaminio-io: no scrub: the store does not bypass the page cache"),
    }
    Ok(Parts {
        engine,
        inputs: rx,
        sender: tx,
        marks,
    })
}

pub(crate) fn log_output(o: &Output) {
    match o {
        Output::Attached {
            volume,
            epoch,
            size,
            ..
        } => {
            eprintln!(
                "flaminio-io: target of {volume} at epoch {epoch} ({} MiB)",
                size >> 20
            )
        }
        Output::AttachFailed { volume, why, .. } => {
            eprintln!("flaminio-io: attach {volume}: {why}")
        }
        Output::Deposed { volume, .. } => {
            eprintln!("flaminio-io: deposed as the target of {volume}: it moved to another node")
        }
        Output::Detached { volume, .. } => eprintln!("flaminio-io: detached {volume}"),
        Output::TargetFailed { volume, .. } => {
            eprintln!("flaminio-io: stopping {volume}: local store failed")
        }
        Output::Done { .. }
        | Output::LocalRead(_)
        | Output::Piece { .. }
        | Output::Maintain { .. }
        | Output::MarkEpoch { .. } => {}
    }
}

/// What a scrub pass reads: a duplicate of the store's descriptor, taken before the store has the
/// device. None for a buffered one: a pass checks the medium, not the page cache.
#[cfg(target_os = "linux")]
fn medium(dev: &flaminio_uring::UringDevice) -> Result<Option<File>, String> {
    if !dev.is_direct() {
        return Ok(None);
    }
    let fd = dev
        .try_clone_fd()
        .map_err(|e| format!("scrub descriptor: {e}"))?;
    Ok(Some(File::from(fd)))
}

pub fn main(args: &[String]) -> Result<(), String> {
    let c = parse(args)?;
    // Admission and CSPRNG challenge precede opening the storage device or any listener.
    let admission = crate::clock::admit(&c.clock_contract, &c.node)?;
    #[cfg(target_os = "linux")]
    {
        let dev = flaminio_uring::UringDevice::open(&c.device, !c.buffered)
            .map_err(|e| format!("open {}: {e}", c.device))?;
        let efd = Arc::new(flaminio_uring::EventFd::new().map_err(|e| format!("eventfd: {e}"))?);
        let wake: Wake = {
            let efd = efd.clone();
            Arc::new(move || efd.signal())
        };
        if c.enroll_operation.is_some() {
            return observe_enrollment(&c, dev);
        }
        let medium = medium(&dev)?;
        let parts = build(&c, dev, wake, &admission, medium)?;
        crate::ublk::serve_node(&c, parts, efd, admission.nonce)
    }
    #[cfg(not(target_os = "linux"))]
    {
        if c.attach.is_some() {
            return Err("--attach needs Linux (ublk)".into());
        }
        let dev = flaminio_store::FileDevice::open(&c.device)
            .map_err(|e| format!("open {}: {e}", c.device))?;
        if c.enroll_operation.is_some() {
            return observe_enrollment(&c, dev);
        }
        serve_replicas(build(&c, dev, Arc::new(|| {}), &admission, None)?)
    }
}

fn observe_enrollment<D: BlockDevice>(c: &NodeConfig, dev: D) -> Result<(), String> {
    format_if_asked(&dev, &c.device, c.format, c.force)?;
    let store = Store::open(dev, StoreConfig::default()).map_err(|e| format!("open store: {e}"))?;
    let uuid = store.superblock().disk_uuid;
    if uuid.is_nil() {
        return Err("opened store has a nil disk UUID".into());
    }
    let operation = c.enroll_operation.expect("checked");
    let mut challenge = [0u8; 32];
    std::fs::File::open("/dev/urandom")
        .and_then(|mut f| std::io::Read::read_exact(&mut f, &mut challenge))
        .map_err(|e| format!("enrollment challenge: {e}"))?;
    if challenge == [0; 32] {
        return Err("enrollment challenge is zero".into());
    }
    let tls = io_pair(c)?
        .client_config(&[b"h2"])
        .map_err(|e| e.to_string())?;
    let answer = flaminio_metaclient::call_blocking(
        &meta_config(c, tls),
        flaminio_metaclient::Call::ObserveEnrollmentStore(
            flaminio_metaclient::pb::ObserveEnrollmentStoreRequest {
                operation: operation.to_vec(),
                node: c.node.clone(),
                store_uuid: uuid.to_string(),
                challenge: challenge.to_vec(),
            },
        ),
    )
    .map_err(|e| format!("observe enrollment: {e}"))?;
    match answer {
        flaminio_metaclient::Answer::ObserveEnrollmentStore(r) => {
            eprintln!(
                "flaminio-io: enrollment observation recorded for store {uuid} revision {}",
                r.revision
            );
            Ok(())
        }
        flaminio_metaclient::Answer::Failed { code, message } => {
            Err(format!("observe enrollment refused: {code:?}: {message}"))
        }
        _ => Err("observe enrollment returned an unexpected answer".into()),
    }
}

/// A node without a volume target: the engine serves replicas until the process ends.
#[cfg_attr(target_os = "linux", allow(dead_code))]
fn serve_replicas<D: BlockDevice>(p: Parts<D>) -> Result<(), String> {
    eprintln!("flaminio-io: serving replicas");
    let Parts {
        engine,
        inputs,
        sender,
        marks: _,
    } = p;
    let _keep = sender;
    engine.run(inputs, |o| log_output(&o));
    Ok(())
}

#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
/// Decodes standard base64 (with or without padding), as the metadata service's JSON
/// carries tokens. None if it is not valid base64.
pub(crate) fn base64_decode(s: &str) -> Option<Vec<u8>> {
    fn val(c: u8) -> Option<u32> {
        Some(match c {
            b'A'..=b'Z' => c - b'A',
            b'a'..=b'z' => c - b'a' + 26,
            b'0'..=b'9' => c - b'0' + 52,
            b'+' => 62,
            b'/' => 63,
            _ => return None,
        } as u32)
    }
    let s = s.trim_end_matches('=').as_bytes();
    if s.len() % 4 == 1 {
        return None;
    }
    let mut out = Vec::with_capacity(s.len() * 3 / 4);
    for group in s.chunks(4) {
        let mut n = 0u32;
        for (i, &c) in group.iter().enumerate() {
            n |= val(c)? << (18 - 6 * i);
        }
        let bytes = n.to_be_bytes();
        out.extend_from_slice(&bytes[1..group.len()]);
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(extra: &[&str]) -> Vec<String> {
        let mut a = vec![
            "--clock-contract",
            "/not-opened-in-parse",
            "--device",
            "/dev/null",
            "--node",
            "n1",
            "--listen",
            "127.0.0.1:1",
            "--meta",
            "127.0.0.1:2",
            "--trust-domain",
            "td",
        ];
        a.extend_from_slice(extra);
        a.into_iter().map(String::from).collect()
    }

    /// Keeps what it is given, and fails as a standard error whose reader is gone.
    struct BrokenLog(Arc<Mutex<Vec<u8>>>);

    impl std::io::Write for BrokenLog {
        fn write(&mut self, b: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(b);
            Err(std::io::ErrorKind::BrokenPipe.into())
        }

        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    /// A handshake in memory: the leaf the server presented, the client's, and the protocol.
    fn handshake(
        server: &Arc<ServerConfig>,
        client: &Arc<ClientConfig>,
    ) -> (Vec<u8>, Vec<u8>, Vec<u8>) {
        use futures_rustls::rustls::{ClientConnection, ServerConnection};
        let mut s = ServerConnection::new(server.clone()).unwrap();
        let mut c = ClientConnection::new(client.clone(), "127.0.0.1".try_into().unwrap()).unwrap();
        while s.is_handshaking() || c.is_handshaking() {
            let (mut to_server, mut to_client) = (Vec::new(), Vec::new());
            while c.wants_write() {
                c.write_tls(&mut to_server).unwrap();
            }
            let mut bytes = &to_server[..];
            while !bytes.is_empty() {
                s.read_tls(&mut bytes).unwrap();
                s.process_new_packets().unwrap();
            }
            while s.wants_write() {
                s.write_tls(&mut to_client).unwrap();
            }
            let mut bytes = &to_client[..];
            while !bytes.is_empty() {
                c.read_tls(&mut bytes).unwrap();
                c.process_new_packets().unwrap();
            }
            assert!(to_server.len() + to_client.len() > 0, "stalled");
        }
        (
            c.peer_certificates().unwrap()[0].to_vec(),
            s.peer_certificates().unwrap()[0].to_vec(),
            c.alpn_protocol().unwrap_or_default().to_vec(),
        )
    }

    /// Makes a CA in `dir`. What it returns installs a pair at a name's files, and returns its
    /// certificate.
    fn pki(dir: &std::path::Path) -> impl Fn(&str) -> Vec<u8> + use<> {
        use rcgen::{CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType};
        let dir = dir.to_path_buf();
        let mut ca = CertificateParams::new(vec![]).unwrap();
        ca.is_ca = IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        let ca_key = KeyPair::generate().unwrap();
        std::fs::write(dir.join("ca.crt"), ca.self_signed(&ca_key).unwrap().pem()).unwrap();
        move |name: &str| {
            let mut p = CertificateParams::new(vec![]).unwrap();
            p.subject_alt_names = vec![
                SanType::URI("spiffe://td/flaminio/node/n1/io".try_into().unwrap()),
                SanType::IpAddress([127, 0, 0, 1].into()),
            ];
            p.extended_key_usages = vec![
                ExtendedKeyUsagePurpose::ServerAuth,
                ExtendedKeyUsagePurpose::ClientAuth,
            ];
            let key = KeyPair::generate().unwrap();
            let cert = p
                .signed_by(&key, &Issuer::from_params(&ca, &ca_key))
                .unwrap();
            std::fs::write(dir.join(format!("{name}.crt")), cert.pem()).unwrap();
            std::fs::write(dir.join(format!("{name}.key")), key.serialize_pem()).unwrap();
            cert.der().to_vec()
        }
    }

    /// Every configuration of the node presents a renewed pair, though its log is broken.
    #[test]
    fn the_node_presents_a_renewed_pair_everywhere() {
        let dir = std::env::temp_dir().join(format!("flaminio-node-tls-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let install = pki(&dir);
        let first = install("io");
        install("peer");
        let peer = Files {
            cert: dir.join("peer.crt"),
            key: dir.join("peer.key"),
            ca: dir.join("ca.crt"),
        };
        let peer = peer.pair().unwrap();
        let mut c = parse(&args(&[])).unwrap();
        c.pki = dir.clone();
        let log = Arc::new(Mutex::new(Vec::new()));
        let tls = node_tls(&c, Duration::from_millis(5), BrokenLog(log.clone())).unwrap();

        // The leaf each configuration presents to a peer that takes its protocol only.
        let presented = || {
            let server = handshake(&tls.server, &peer.client_config(&[ALPN_V4]).unwrap());
            let client = handshake(&peer.server_config(&[ALPN_V4]).unwrap(), &tls.client);
            let meta = handshake(&peer.server_config(&[b"h2"]).unwrap(), &tls.meta);
            assert_eq!([&server.2[..], &client.2], [ALPN_V4, ALPN_V4]);
            assert_eq!(meta.2, b"h2");
            [server.0, client.1, meta.1]
        };
        assert!(presented().iter().all(|leaf| *leaf == first));
        let renewed = install("io");
        let deadline = std::time::Instant::now() + Duration::from_secs(10);
        while !presented().iter().all(|leaf| *leaf == renewed) {
            assert!(
                std::time::Instant::now() < deadline,
                "a configuration keeps the first pair"
            );
            std::thread::sleep(Duration::from_millis(5));
        }
        let log = String::from_utf8(log.lock().unwrap().clone()).unwrap();
        assert!(log.contains("flaminio-io: "), "{log}");
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn flush_coalesce_needs_the_floor_off() {
        let e = parse(&args(&["--flush-coalesce", "2"]))
            .err()
            .expect("refused");
        assert!(e.contains("--commit-target-mib 0"), "{e}");
        assert!(
            parse(&args(&[
                "--flush-coalesce",
                "2",
                "--commit-target-mib",
                "8"
            ]))
            .is_err()
        );
        let c = parse(&args(&[
            "--flush-coalesce",
            "2",
            "--commit-target-mib",
            "0",
        ]))
        .expect("ok");
        assert_eq!((c.flush_coalesce, c.commit_target_mib), (2, Some(0)));
        assert!(parse(&args(&["--flush-coalesce", "1"])).is_ok());
    }

    #[test]
    fn volume_limit_is_bounded_before_startup_effects() {
        assert_eq!(parse(&args(&[])).unwrap().max_volumes, 8);
        for limit in ["1", "16"] {
            assert!(parse(&args(&["--max-volumes", limit])).is_ok());
        }
        for limit in ["0", "17", "18446744073709551616"] {
            assert!(parse(&args(&["--max-volumes", limit])).is_err());
        }
    }

    #[test]
    fn maintenance_limit_is_two_unless_given() {
        assert_eq!(parse(&args(&[])).unwrap().max_maintenance, 2);
        for limit in [0, 1, 16] {
            let c = parse(&args(&["--max-maintenance", &limit.to_string()])).unwrap();
            assert_eq!((c.max_maintenance, c.max_volumes), (limit, 8));
        }
        for limit in ["", "-1", "two", "18446744073709551616"] {
            let e = parse(&args(&["--max-maintenance", limit])).err().unwrap();
            assert_eq!(e, "invalid --max-maintenance");
        }
        let e = parse(&args(&["--max-maintenance", "17"])).err().unwrap();
        assert_eq!(e, "--max-maintenance must be 0 to 16");
        assert!(parse(&args(&["--max-maintenance"])).is_err());
    }

    #[test]
    fn scrub_flags_are_bounded() {
        let scrub = |extra: &[&str]| parse(&args(extra)).map(|c| c.scrub);
        assert_eq!(scrub(&[]), Ok(ScrubConfig::default()));
        for (rate, period, hours) in [
            ("1", "1", Some(1)),
            ("1024", "87600", Some(87_600)),
            ("7", "off", None),
        ] {
            let got = scrub(&["--scrub-rate-mib", rate, "--scrub-period-hours", period]);
            assert_eq!(
                got,
                Ok(ScrubConfig::new(rate.parse().unwrap(), hours).unwrap())
            );
        }
        // Each alone leaves the other's default.
        let got = scrub(&["--scrub-period-hours", "off"]);
        assert_eq!(got, Ok(ScrubConfig::new(32, None).unwrap()));
        for (flag, values) in [
            ("--scrub-rate-mib", ["0", "1025", "off", "-1", "", "1.5"]),
            (
                "--scrub-period-hours",
                ["0", "87601", "OFF", "-1", "", "14d"],
            ),
        ] {
            for value in values {
                assert!(scrub(&[flag, value]).is_err(), "{flag} {value:?}");
            }
            assert!(scrub(&[flag]).is_err());
            assert!(USAGE.contains(flag));
        }
    }

    /// `build` on a real file and the real engine thread. A pass finds the block that was damaged
    /// under the store, reading the medium; a buffered store has no scrub.
    #[cfg(target_os = "linux")]
    #[test]
    fn a_pass_reads_the_medium_and_a_buffered_store_has_none() {
        use crate::runtime::{Node, Runtime};
        use crate::test_support::{Clock, NONCE, token_key};
        use flaminio_node::clock::{ClockDomain, ClockQualification};
        use flaminio_store::ChunkKey;
        use flaminio_uring::{EventFd, UringDevice};
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixStream;

        let dir = std::env::temp_dir().join(format!("flaminio-node-scrub-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        pki(&dir)("io");
        let token = rcgen::KeyPair::generate_for(&rcgen::PKCS_ED25519).unwrap();
        std::fs::write(dir.join("token.pub"), token.public_key_pem()).unwrap();
        let disk = dir.join("disk");
        File::create(&disk)
            .and_then(|f| f.set_len(256 << 20))
            .unwrap();
        if let Err(e) = UringDevice::open(&disk, true) {
            std::fs::remove_dir_all(dir).unwrap();
            eprintln!("skipped, no direct I/O here: {e}");
            return;
        }
        let mut c = parse(&args(&[
            "--scrub-period-hours",
            "off",
            "--scrub-rate-mib",
            "64",
        ]))
        .unwrap();
        c.listen = Some("127.0.0.1:0".parse().unwrap());
        c.pki = dir.clone();
        c.state_dir = dir.join("state");
        c.device = disk.to_str().unwrap().into();

        // 64 stored blocks. The first one is then overwritten behind the store's back.
        let dev = UringDevice::open(&disk, true).unwrap();
        format_if_asked(&dev, &c.device, true, false).unwrap();
        let mut store = Store::open(dev, StoreConfig::default()).unwrap();
        let key = ChunkKey {
            volume: flaminio_node::volume_uuid("v"),
            index: 0,
        };
        store.create_chunk(key, 1 << 20, 1 << 20, 1).unwrap();
        store.write(key, 0, &[0x5A; 256 << 10], 1, 1).unwrap();
        // Else the recovery would find the damage, and drop the write.
        store.checkpoint().unwrap();
        drop(store);
        let dev = UringDevice::open(&disk, true).unwrap();
        let mut block = flaminio_uring::AlignedBuf::zeroed(4096);
        let at = (0..256 << 20)
            .step_by(4096)
            .find(|&at| {
                dev.read_at(at, &mut block).unwrap();
                block.iter().all(|&b| b == 0x5A)
            })
            .expect("the stored data");
        dev.write_at(at, &flaminio_uring::AlignedBuf::copy_of(&[1; 4096]))
            .unwrap();
        drop(dev);

        for buffered in [false, true] {
            let dev = UringDevice::open(&disk, !buffered).unwrap();
            let efd = Arc::new(EventFd::new().unwrap());
            let signal = efd.clone();
            let wake: Wake = Arc::new(move || signal.signal());
            let domain = ClockDomain::new(
                Arc::new(Clock::default()),
                ClockQualification::new(1, 1, 1000).unwrap(),
            );
            let admission = crate::clock::Admission {
                domain: Arc::new(domain.unwrap()),
                nonce: NONCE,
            };
            let medium = medium(&dev).unwrap();
            assert_eq!(medium.is_none(), buffered);
            let parts = build(&c, dev, wake.clone(), &admission, medium).unwrap();
            let runtime = Runtime::new(
                admission.domain.clone(),
                parts.sender,
                wake,
                "01234567-89ab-cdef-0123-456789abcdef".into(),
                1,
                "n1".into(),
                8,
                Default::default(),
                0,
            );
            let node = Arc::new(Node::new(parts.engine, runtime.clone(), efd));
            let engine = std::thread::spawn(move || node.drive(parts.inputs));
            let clock = crate::control::ClockControl {
                domain: admission.domain.clone(),
                nonce: NONCE,
                key: token_key(),
            };
            let ask = |line: &str| {
                let (mut client, server) = UnixStream::pair().unwrap();
                writeln!(client, "{line}").unwrap();
                crate::control::serve(server, &mpsc::channel().0, &runtime, &clock);
                let mut answer = String::new();
                BufReader::new(client).read_line(&mut answer).unwrap();
                answer.trim_end().to_string()
            };
            let status = || -> serde_json::Value {
                let answer = ask("scrub status");
                serde_json::from_str(answer.strip_prefix("ok ").unwrap()).unwrap()
            };
            if buffered {
                assert_eq!(status()["state"], "unavailable");
                assert_eq!(status()["reason"], "buffered");
                assert_eq!(ask("scrub start"), "error: scrub unavailable");
                assert_eq!(ask("scrub stop"), "error: scrub unavailable");
            } else {
                assert_eq!(status()["state"], "idle");
                // The flags, not the defaults.
                assert_eq!(status()["rate_mib"], 64);
                assert!(status()["next_start"].is_null());
                assert_eq!(ask("scrub start"), "ok started 1");
                let deadline = Instant::now() + Duration::from_secs(20);
                while status()["last"].is_null() {
                    assert!(Instant::now() < deadline, "the pass does not end");
                    std::thread::sleep(Duration::from_millis(5));
                }
                let last = &status()["last"];
                assert_eq!(last["result"], "complete");
                assert_eq!(
                    (&last["checked_blocks"], &last["mismatches"]),
                    (&63.into(), &1.into())
                );
                let finding = &last["findings"][0];
                assert_eq!(finding["volume"], key.volume.to_string());
                assert_eq!(
                    (&finding["chunk"], &finding["block"]),
                    (&0.into(), &0.into())
                );
                assert_eq!(finding["kind"], "mismatch");
            }
            runtime.send(Input::Stop);
            engine.join().unwrap().unwrap();
        }
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    #[ignore = "needs a metadata service that is enrolling: make meta-interop"]
    fn enrollment_observes_the_opened_store() {
        let meta = std::env::var("FLAMINIO_ENROLL_INTEROP").expect("make meta-interop");
        let certs = PathBuf::from(std::env::var("FLAMINIO_META_INTEROP_DIR").unwrap());
        let dir = certs.join("enroll");
        std::fs::create_dir_all(&dir).unwrap();
        for (from, to) in [
            ("fl-a.crt", "io.crt"),
            ("fl-a.key", "io.key"),
            ("ca/ca.crt", "ca.crt"),
        ] {
            std::fs::copy(certs.join(from), dir.join(to)).unwrap();
        }
        let disk = dir.join("disk");
        std::fs::File::create(&disk)
            .and_then(|f| f.set_len(256 << 20))
            .unwrap();
        let observe = |node: &str, operation: &str, format: bool| {
            let mut c = parse(&args(&["--enroll-operation", operation])).unwrap();
            c.node = node.into();
            c.meta = vec![meta.clone()];
            c.trust_domain = "lab".into();
            c.pki = dir.clone();
            c.device = disk.to_str().unwrap().into();
            c.format = format;
            let dev = flaminio_store::FileDevice::open(&disk).unwrap();
            observe_enrollment(&c, dev)
        };
        let on_disk = || {
            let dev = flaminio_store::FileDevice::open(&disk).unwrap();
            let store = Store::open(dev, StoreConfig::default()).unwrap();
            store.superblock().disk_uuid.to_string()
        };
        let recorded = || std::fs::read_to_string(certs.join("observed.uuid")).ok();
        let operation = "05050505-0505-0505-0505-050505050505";

        // Nothing is reported for a disk that holds no store.
        let e = observe("fl-a", operation, false).unwrap_err();
        assert!(e.contains("open store"), "{e}");
        assert_eq!(recorded(), None);
        observe("fl-a", operation, true).unwrap();
        let uuid = on_disk();
        assert_eq!(recorded(), Some(uuid.clone()));
        // Again, without formatting: the same store.
        std::fs::remove_file(certs.join("observed.uuid")).unwrap();
        observe("fl-a", operation, false).unwrap();
        assert_eq!((recorded(), on_disk()), (Some(uuid.clone()), uuid));
        // Another node's name, or another operation, is refused and changes nothing.
        std::fs::remove_file(certs.join("observed.uuid")).unwrap();
        for (node, operation) in [
            ("fl-b", operation),
            ("fl-a", "06060606-0606-0606-0606-060606060606"),
        ] {
            let e = observe(node, operation, false).unwrap_err();
            assert!(e.contains("refused"), "{e}");
            assert_eq!(recorded(), None);
        }
    }

    /// Docs/issues/47, S14: every volume's nodes are judged, by the defaults.
    #[test]
    fn the_daemon_judges_the_nodes_of_its_volumes() {
        let c = parse(&args(&[])).unwrap();
        let cfg = engine_config(&c, c.listen.unwrap());
        assert_eq!(cfg.latency, Some(LatencyConfig::default()));
        assert_eq!(LatencyConfig::default().validate(), Ok(()));
    }

    #[test]
    fn base64() {
        assert_eq!(base64_decode("").unwrap(), b"");
        assert_eq!(base64_decode("Zg==").unwrap(), b"f");
        assert_eq!(base64_decode("Zm8=").unwrap(), b"fo");
        assert_eq!(base64_decode("Zm9v").unwrap(), b"foo");
        assert_eq!(base64_decode("Zm9vYmFy").unwrap(), b"foobar");
        assert_eq!(base64_decode("Zm9vYg").unwrap(), b"foob");
        assert_eq!(base64_decode("/+8=").unwrap(), [0xff, 0xef]);
        assert!(base64_decode("Zm9v!").is_none());
        assert!(base64_decode("Z").is_none());
    }
}
