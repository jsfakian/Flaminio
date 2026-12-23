//! The ublk frontend: each volume has its own queues over the node's shared engine and store.
//!
//! Each ublk tag has an async task that waits for the kernel to deliver a request.
//!
//! - **Reads** are handled by the tag task itself, fully asynchronously: the store plans the
//!   device reads, the task queues them on the same io_uring as ublk, and verifies the
//!   checksums when they complete. Meanwhile the event loop keeps accepting requests, so the
//!   device queue stays full.
//! - **Writes, flushes and discards** go to the driver task. Every round of the event loop, it
//!   takes all of them as one batch: one group commit. Writes are acknowledged only once
//!   durable, so the device advertises no volatile write cache and flushes are no-ops.

use std::cell::{Cell, RefCell};
use std::os::fd::{AsRawFd, RawFd};
use std::rc::Rc;

use flaminio_format::Uuid;
use flaminio_format::consts::GIB;
use flaminio_store::{BlockDevice, Store, StoreConfig};
use flaminio_uring::UringDevice;
use io_uring::{opcode, types};
use libublk::ctrl::{UblkCtrl, UblkCtrlBuilder};
use libublk::helpers::IoBuf;
use libublk::io::{UblkDev, UblkQueue};
use libublk::{BufDesc, UblkError, UblkFlags, sys};

use std::time::Duration;

use crate::cli::{format_if_asked, parse_size, volume_uuid};
use crate::volume::{Op, Request, Volume, VolumeLayout};

const USAGE: &str = "\
usage:
  flaminio-io serve --device PATH --size SIZE [options]
      --chunk-size SIZE   chunk size (default 1G); SIZE must be a multiple of it
      --volume NAME       volume name (default vol0)
      --epoch N           epoch for all I/O (default 1)
      --depth N           ublk queue depth (default 128)
      --io-buf SIZE       largest single I/O (default 512K)
      --id N              ublk device id (default: first free)
      --format            format the device first (refuses an existing Flaminio disk
                          unless --force)
      --force             allow --format to destroy an existing Flaminio disk
      --buffered          use the page cache instead of O_DIRECT
      --replica ADDR      mirror writes to a remote replica (flaminio-io replica) at ADDR
      --replica-timeout S give up on an unresponsive replica after S seconds (default 5)
  flaminio-io del --id N      stop and remove ublk device N
  flaminio-io cleanup         remove only recorded, dead and matching leftover devices

Runs in the foreground; stop it with `flaminio-io del --id N` from another shell.";

#[derive(Clone)]
struct Config {
    device: String,
    size: u64,
    chunk_size: u64,
    volume: Uuid,
    epoch: u64,
    depth: u16,
    io_buf: u32,
    id: i32,
    format: bool,
    force: bool,
    buffered: bool,
    replica: Option<String>,
    replica_timeout: Duration,
}

impl Config {
    fn layout(&self) -> VolumeLayout {
        VolumeLayout {
            volume: self.volume,
            size: self.size,
            chunk_size: self.chunk_size,
        }
    }
}

pub fn main(args: Vec<String>) -> Result<(), String> {
    let (cmd, rest) = args.split_first().ok_or(USAGE)?;
    let mut c = Config {
        device: String::new(),
        size: 0,
        chunk_size: GIB,
        volume: volume_uuid("vol0")?,
        epoch: 1,
        depth: 128,
        io_buf: 512 << 10,
        id: -1,
        format: false,
        force: false,
        buffered: false,
        replica: None,
        replica_timeout: Duration::from_secs(5),
    };
    let mut it = rest.iter();
    while let Some(flag) = it.next() {
        let mut value = || {
            it.next()
                .cloned()
                .ok_or_else(|| format!("{flag} needs a value"))
        };
        match flag.as_str() {
            "--device" => c.device = value()?,
            "--size" => c.size = parse_size(&value()?)?,
            "--chunk-size" => c.chunk_size = parse_size(&value()?)?,
            "--volume" => c.volume = volume_uuid(&value()?)?,
            "--epoch" => c.epoch = value()?.parse().map_err(|_| "invalid --epoch")?,
            "--depth" => c.depth = value()?.parse().map_err(|_| "invalid --depth")?,
            "--io-buf" => {
                c.io_buf =
                    u32::try_from(parse_size(&value()?)?).map_err(|_| "--io-buf too large")?
            }
            "--id" => c.id = value()?.parse().map_err(|_| "invalid --id")?,
            "--format" => c.format = true,
            "--force" => c.force = true,
            "--buffered" => c.buffered = true,
            "--replica" => c.replica = Some(value()?),
            "--replica-timeout" => {
                c.replica_timeout =
                    Duration::from_secs(value()?.parse().map_err(|_| "invalid --replica-timeout")?)
            }
            _ => return Err(format!("unknown argument {flag}\n\n{USAGE}")),
        }
    }
    match cmd.as_str() {
        "serve" => serve(c),
        "cleanup" if rest.is_empty() => {
            let records = Arc::new(Records::open(std::path::Path::new(devices::RECORDS))?);
            devices::cleanup(records, devices::deletion_policy(), true)
        }
        "del" => {
            let id = u32::try_from(c.id)
                .ok()
                .filter(|id| *id <= devices::MAX_ID)
                .ok_or("del needs --id 0 to 1048575")?;
            let ctrl = devices::existing(id, devices::deletion_policy())
                .map_err(|e| format!("ublk device {}: {e}", c.id))?;
            let _ = ctrl.kill_dev();
            ctrl.del_dev()
                .map_err(|e| format!("delete ublk device {}: {e}", c.id))?;
            println!("deleted ublk device {}", c.id);
            Ok(())
        }
        _ => Err(USAGE.into()),
    }
}

fn open_device(c: &Config) -> Result<UringDevice, String> {
    UringDevice::open(&c.device, !c.buffered).map_err(|e| format!("open {}: {e}", c.device))
}

/// Formats if asked, then opens the store and the volume once, in this thread, so that
/// configuration errors are reported before a ublk device is created.
fn prepare(c: &Config) -> Result<(), String> {
    if c.device.is_empty() || c.size == 0 {
        return Err(USAGE.into());
    }
    let dev = open_device(c)?;
    format_if_asked(&dev, &c.device, c.format, c.force)?;
    let store = Store::open(dev, StoreConfig::default()).map_err(|e| format!("open store: {e}"))?;
    let volume =
        Volume::open(store, c.layout(), c.epoch).map_err(|e| format!("open volume: {e}"))?;
    let stats = volume.store().stats();
    eprintln!(
        "volume ready: {} GiB in {} chunks; disk {} of {} clusters used",
        c.size >> 30,
        c.layout().chunks(),
        stats.data_used,
        stats.data_clusters
    );
    Ok(())
}

fn refuse_legacy_target() -> Result<(), String> {
    Err("legacy serve cannot authorize a target; use node --clock-contract PATH and an authorized agent/admin Attach challenge handoff".into())
}

fn serve(c: Config) -> Result<(), String> {
    refuse_legacy_target()?;
    prepare(&c)?;
    let ctrl = UblkCtrlBuilder::default()
        .name("flaminio")
        .id(c.id)
        .depth(c.depth)
        .nr_queues(1)
        .io_buf_bytes(c.io_buf)
        .dev_flags(UblkFlags::UBLK_DEV_F_ADD_DEV)
        .build()
        .map_err(|e| format!("create ublk device (is ublk_drv loaded, and are we root?): {e}"))?;

    let (size, chunk) = (c.size, c.chunk_size);
    let tgt_init = move |dev: &mut UblkDev| {
        let max = dev.dev_info.max_io_buf_bytes;
        dev.tgt.dev_size = size;
        dev.tgt.params = sys::ublk_params {
            types: sys::UBLK_PARAM_TYPE_BASIC | sys::UBLK_PARAM_TYPE_DISCARD,
            basic: sys::ublk_param_basic {
                // No volatile cache: a completed write is durable.
                attrs: 0,
                logical_bs_shift: 12,
                physical_bs_shift: 12,
                io_min_shift: 12,
                io_opt_shift: 16,
                max_sectors: max >> 9,
                dev_sectors: size >> 9,
                ..Default::default()
            },
            discard: sys::ublk_param_discard {
                discard_granularity: 64 << 10,
                max_discard_sectors: u32::try_from(chunk >> 9).unwrap_or(u32::MAX),
                max_discard_segments: 1,
                ..Default::default()
            },
            ..Default::default()
        };
        Ok(())
    };
    let qc = c.clone();
    let queue = move |qid: u16, dev: &UblkDev| {
        if let Err(e) = serve_queue(qid, dev, &qc) {
            eprintln!("flaminio-io: queue {qid} stopped: {e}");
        }
    };
    let ready = move |ctrl: &UblkCtrl| {
        println!(
            "flaminio-io: serving volume of {} GiB at {} (ublk id {})",
            size >> 30,
            ctrl.get_bdev_path(),
            ctrl.dev_info().dev_id
        );
    };
    ctrl.run_target(tgt_init, queue, ready)
        .map_err(|e| format!("ublk: {e}"))?;
    Ok(())
}

/// Work for the driver: a request from a tag task, or a tick for background replica work.
enum Job {
    Io {
        tag: u16,
        done: smol::channel::Sender<i32>,
    },
    Tick,
}

fn serve_queue(qid: u16, dev: &UblkDev, c: &Config) -> Result<(), String> {
    let store = Store::open(open_device(c)?, StoreConfig::default())
        .map_err(|e| format!("open store: {e}"))?;
    let volume = RefCell::new(
        Volume::open(store, c.layout(), c.epoch).map_err(|e| format!("open volume: {e}"))?,
    );
    if let Some(addr) = &c.replica {
        eprintln!("mirroring writes to replica {addr}");
        volume
            .borrow_mut()
            .attach_remote(addr.clone(), c.replica_timeout);
    }
    let q = Rc::new(UblkQueue::new(qid, dev).map_err(|e| format!("ublk queue: {e}"))?);
    let depth = dev.dev_info.queue_depth;
    let buf_bytes = dev.dev_info.max_io_buf_bytes as usize;
    let bufs: Rc<Vec<RefCell<IoBuf<u8>>>> = Rc::new(
        (0..depth)
            .map(|_| RefCell::new(IoBuf::<u8>::new(buf_bytes)))
            .collect(),
    );
    let exe = Rc::new(smol::LocalExecutor::new());
    let (tx, rx) = smol::channel::unbounded::<Job>();

    let fd = volume.borrow().store().device().as_raw_fd();
    let volume = &volume;
    let mut tasks = Vec::with_capacity(depth as usize);
    for tag in 0..depth {
        let (q, bufs, tx) = (q.clone(), bufs.clone(), tx.clone());
        tasks.push(exe.spawn(async move {
            match io_task(&q, tag, &bufs, tx, volume, fd).await {
                Ok(()) | Err(UblkError::QueueIsDown) => {}
                Err(e) => eprintln!("flaminio-io: tag {tag}: {e}"),
            }
        }));
    }
    // Background replica work runs on ticks: a 50 ms io_uring timeout on the queue's own ring,
    // so the event loop wakes up for it even when the device is idle.
    let _ticker = c.replica.is_some().then(|| {
        let (q, tx) = (q.clone(), tx.clone());
        exe.spawn(async move {
            let ts = types::Timespec::new().nsec(50_000_000);
            loop {
                let _ = q.ublk_submit_sqe(opcode::Timeout::new(&ts).build()).await;
                if tx.send(Job::Tick).await.is_err() {
                    break;
                }
            }
        })
    });
    drop(tx);
    let driver = {
        let (q, bufs) = (q.clone(), bufs.clone());
        exe.spawn(async move { drive(&q, &bufs, rx, volume).await })
    };

    let ticker = exe.clone();
    let result = smol::block_on(exe.run(async move {
        let run_ops = || while ticker.try_tick() {};
        let is_done = || tasks.iter().all(|t| t.is_finished());
        libublk::wait_and_handle_io_events(&q, Some(20), run_ops, is_done).await
    }));
    drop(driver);
    result.map_err(|e| format!("event loop: {e}"))
}

/// One tag: fetch a request, serve it (reads here, the rest through the driver), commit its
/// result, repeat.
///
/// The tag's buffer stays borrowed across the prep and commit awaits on purpose: while those
/// commands are outstanding the buffer is lent to the kernel, which fills it with the next
/// write's data. Holding the borrow makes any other access panic instead of racing the kernel.
#[allow(clippy::await_holding_refcell_ref)]
async fn io_task(
    q: &UblkQueue<'_>,
    tag: u16,
    bufs: &[RefCell<IoBuf<u8>>],
    tx: smol::channel::Sender<Job>,
    volume: &RefCell<Volume<UringDevice>>,
    fd: RawFd,
) -> Result<(), UblkError> {
    let (done_tx, done_rx) = smol::channel::bounded(1);
    {
        let buf = bufs[tag as usize].borrow();
        q.submit_io_prep_cmd(tag, BufDesc::Slice(buf.as_slice()), 0, Some(&*buf))
            .await?;
    }
    loop {
        let (op, offset, len) = {
            let iod = q.get_iod(tag);
            (
                iod.op_flags & 0xff,
                iod.start_sector << 9,
                u64::from(iod.nr_sectors) << 9,
            )
        };
        let res = if op == sys::UBLK_IO_OP_READ {
            read(q, &bufs[tag as usize], volume, fd, offset, len).await
        } else {
            if tx
                .send(Job::Io {
                    tag,
                    done: done_tx.clone(),
                })
                .await
                .is_err()
            {
                return Ok(());
            }
            done_rx.recv().await.unwrap_or(-libc::EIO)
        };
        // The buffer stays borrowed until the kernel delivers this tag's next request; the
        // driver only touches a tag's buffer while it holds that tag's request.
        let buf = bufs[tag as usize].borrow();
        q.submit_io_commit_cmd(tag, BufDesc::Slice(buf.as_slice()), res)
            .await?;
    }
}

/// Serves one read: plan it, queue its device reads on the ublk io_uring (so they run while the
/// event loop keeps accepting requests), then verify. A checksum mismatch can come from a write
/// that changed the range while the read was in flight; it is planned and read once more, and
/// only a second mismatch is an error.
async fn read(
    q: &UblkQueue<'_>,
    buf: &RefCell<IoBuf<u8>>,
    volume: &RefCell<Volume<UringDevice>>,
    fd: RawFd,
    offset: u64,
    len: u64,
) -> i32 {
    let n = len as usize;
    if n > buf.borrow().len() {
        return -libc::EINVAL;
    }
    for _attempt in 0..2 {
        let plans = match volume
            .borrow()
            .plan_read(offset, &mut buf.borrow_mut()[..n])
        {
            Ok(plans) => plans,
            Err(errno) => return errno,
        };
        // The kernel writes into this tag's buffer. Nothing else touches it until the request
        // is committed, and every read queued here is awaited before the buffer is used.
        let base = buf.borrow_mut().as_mut_ptr();
        let mut pending = Vec::new();
        for (piece, plan) in &plans {
            for r in plan.reads() {
                let dst = base.wrapping_add(piece + r.buf_offset);
                let sqe = opcode::Read::new(types::Fd(fd), dst, r.len as u32)
                    .offset(r.device_offset)
                    .build();
                pending.push((q.ublk_submit_sqe(sqe), r.len as i32));
            }
        }
        let mut io_ok = true;
        for (completion, expected) in pending {
            let completed = completion.await == expected;
            io_ok &= completed;
        }
        let verified = io_ok && {
            let data = buf.borrow();
            plans
                .iter()
                .all(|(piece, plan)| plan.verify(&data[*piece..]).is_ok())
        };
        volume.borrow().finish_read(plans);
        if !io_ok {
            return -libc::EIO;
        }
        if verified {
            return len as i32;
        }
    }
    -libc::EIO
}

/// Collects every request delivered in this round and processes them as one batch (one group
/// commit for the writes). A tick runs one step of background replica work.
async fn drive(
    q: &UblkQueue<'_>,
    bufs: &[RefCell<IoBuf<u8>>],
    rx: smol::channel::Receiver<Job>,
    volume: &RefCell<Volume<UringDevice>>,
) {
    while let Ok(first) = rx.recv().await {
        // Let the other tag tasks woken in this round queue their requests too.
        smol::future::yield_now().await;
        let mut jobs = vec![first];
        while let Ok(j) = rx.try_recv() {
            jobs.push(j);
        }
        let mut batch = Vec::with_capacity(jobs.len());
        let mut tick = false;
        for j in jobs {
            match j {
                Job::Io { tag, done } => batch.push((tag, done)),
                Job::Tick => tick = true,
            }
        }
        if !batch.is_empty() {
            let mut results = vec![0i32; batch.len()];
            {
                let mut guards: Vec<_> = batch
                    .iter()
                    .map(|(tag, _)| bufs[*tag as usize].borrow_mut())
                    .collect();
                let mut reqs = Vec::with_capacity(batch.len());
                let mut index = Vec::with_capacity(batch.len());
                for (i, ((tag, _), g)) in batch.iter().zip(guards.iter_mut()).enumerate() {
                    let iod = q.get_iod(*tag);
                    let op = match iod.op_flags & 0xff {
                        sys::UBLK_IO_OP_READ => Op::Read,
                        sys::UBLK_IO_OP_WRITE => Op::Write,
                        sys::UBLK_IO_OP_FLUSH => Op::Flush,
                        sys::UBLK_IO_OP_DISCARD => Op::Discard,
                        _ => {
                            results[i] = -libc::EOPNOTSUPP;
                            continue;
                        }
                    };
                    reqs.push(Request {
                        op,
                        offset: iod.start_sector << 9,
                        len: u64::from(iod.nr_sectors) << 9,
                        buf: &mut g[..],
                    });
                    index.push(i);
                }
                let rs = volume.borrow_mut().process(&mut reqs);
                for (r, i) in rs.into_iter().zip(index) {
                    results[i] = r;
                }
            }
            for ((_, done), r) in batch.into_iter().zip(results) {
                let _ = done.send(r).await;
            }
        }
        if tick {
            volume.borrow_mut().maintain();
        }
    }
}

// --- Phase 1: a volume served by the node engine after the authorized control handshake -----

use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Instant;

use flaminio_node::clock::{ClockObserver, SuccessPermit};
use flaminio_node::engine::{Input, Io, IoError, LocalRead, Output};
use flaminio_uring::{AlignedBuf, EventFd, Staging};

use crate::devices::{self, Record, Records};
use crate::node::{NodeConfig, Parts};
use crate::runtime::{Core, Entry, Frontend, Node, Reservation, Runtime};

/// What a tag task waits for while the engine serves its request.
pub(crate) enum Event {
    /// A piece to read from the local store, into the tag's buffer.
    Local(LocalRead),
    /// A piece that came from another replica.
    Piece {
        at: usize,
        data: bytes::Bytes,
    },
    Done(Result<Option<Vec<u8>>, IoError>),
}

pub(crate) type Waiter = smol::channel::Sender<Event>;

/// What every queue thread of a device shares: the engine, and the completions its tag tasks
/// wait for. Locks are held only between awaits: admission, planning, completion.
struct Shared<D: BlockDevice = UringDevice> {
    node: Arc<Node<D>>,
    fd: RawFd,
    device: String,
    staged: AtomicBool,
    live: Arc<AtomicBool>,
    volume: String,
    /// The device's advertised size and largest request, in bytes.
    size: u64,
    max_io: u32,
    generation: u64,
    verify: bool,
    poll: Duration,
    defer_taskrun: bool,
    wakes: Vec<Arc<EventFd>>,
    holding: bool,
    cluster_size: u64,
    arrivals: Arc<AtomicUsize>,
    stop: AtomicBool,
    exit_count: Mutex<usize>,
    exit_changed: std::sync::Condvar,
    queue_stop: mpsc::Sender<()>,
    staging: Vec<Mutex<Option<Staging>>>,
    /// A read-only frontend (issue #79): every request but a read is refused with `EPERM`,
    /// never submitted, beneath the kernel's own read-only disk.
    readonly: bool,
}
struct QueueExit<D: BlockDevice>(Arc<Shared<D>>);
impl<D: BlockDevice> Drop for QueueExit<D> {
    fn drop(&mut self) {
        let _ = self.0.queue_stop.send(());
        let mut count = self.0.exit_count.lock().expect("queue exits");
        *count += 1;
        self.0.exit_changed.notify_all();
    }
}

/// A large write being copied in (docs/issues/10, S4): counted in the device's arrivals while it
/// lives, so that a commit waiting for writes to gather waits for it too. Dropped when the
/// write is handed to the engine, or its copy failed, or its task stops.
struct Arrival<'a>(&'a AtomicUsize);

impl<'a> Arrival<'a> {
    fn new(arrivals: &'a AtomicUsize) -> Self {
        arrivals.fetch_add(1, Ordering::Relaxed);
        Self(arrivals)
    }
}

impl Drop for Arrival<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

/// A queue thread's handle on the shared engine.
struct EngineCtx<D: BlockDevice = UringDevice> {
    observer: RefCell<ClockObserver>,
    shared: Arc<Shared<D>>,
    qid: u16,
    /// Requests were submitted since the last pump. The event loop pumps once per round, after
    /// running the tag tasks, so that the writes of a round reach the store together and share
    /// one group commit.
    due: Cell<bool>,
    /// Writes whose data is still being copied into the staging area (zero copy). The pump
    /// waits for them, so that they join the same group commit as the writes before them.
    /// Large writes, while the engine holds groups, are not counted here but in arrivals: they
    /// go to the engine one by one (docs/issues/10, S3).
    staging: Cell<u32>,
}

impl<D: BlockDevice> EngineCtx<D> {
    fn observe(&self) -> bool {
        let healthy = self.observer.borrow_mut().sample().is_ok();
        if !healthy {
            self.shared.live.store(false, Ordering::SeqCst);
            self.shared.wakes[0].signal();
        }
        healthy
    }

    fn noop_permit(&self) -> Option<SuccessPermit> {
        let mut observer = self.observer.borrow_mut();
        let sample = observer.sample().ok()?;
        observer.success_permit(sample).ok()
    }

    fn engine(&self) -> std::sync::MutexGuard<'_, Core<D>> {
        self.shared.node.core.lock().expect("engine")
    }

    /// Queue threads flush their own submissions. Only the engine thread receives inputs.
    fn pump(&self) {
        self.due.set(false);
        let _ = self.observe();
        self.shared
            .node
            .pump(Some(self.shared.wakes[self.qid as usize].as_raw_fd()));
    }

    /// Pumps if requests were submitted since the last pump and no write is still being
    /// staged. Returns whether it did.
    fn pump_if_due(&self) -> bool {
        let due = self.due.get() && self.staging.get() == 0;
        if due {
            self.pump();
        }
        due
    }

    fn submit(&self, io: Io, waiter: Waiter) {
        self.engine().submit_from(
            self.shared.readonly,
            self.shared.generation,
            self.shared.volume.clone(),
            io,
            waiter,
            self.shared.wakes[self.qid as usize].clone(),
        );
        // Pumped at the end of the event loop's round: see `due`.
        self.due.set(true);
    }
}

/// The real tag loop and deterministic completion tests share this submission boundary.
/// A returned future owns the submission until its CQE; plans stay in the caller meanwhile.
trait QueueIo {
    fn submit(&self, sqe: io_uring::squeue::Entry) -> impl std::future::Future<Output = i32>;
    fn commit_copy(
        &self,
        tag: u16,
        bytes: &[u8],
        result: i32,
    ) -> impl std::future::Future<Output = Result<i32, UblkError>>;
    fn commit_zc(
        &self,
        tag: u16,
        result: i32,
    ) -> impl std::future::Future<Output = Result<i32, UblkError>>;
}
impl QueueIo for UblkQueue<'_> {
    fn submit(&self, sqe: io_uring::squeue::Entry) -> impl std::future::Future<Output = i32> {
        self.ublk_submit_sqe(sqe)
    }
    async fn commit_copy(&self, tag: u16, bytes: &[u8], result: i32) -> Result<i32, UblkError> {
        self.submit_io_commit_cmd(tag, BufDesc::Slice(bytes), result)
            .await
    }
    async fn commit_zc(&self, tag: u16, result: i32) -> Result<i32, UblkError> {
        let reg = sys::ublk_auto_buf_reg {
            index: tag,
            ..Default::default()
        };
        self.submit_io_commit_cmd(tag, BufDesc::AutoReg(reg), result)
            .await
    }
}

/// Attach metadata phases are serialized on the main worker; device lifetimes are independent.
pub(crate) enum Control {
    Attach {
        reservation: Reservation,
        reply: mpsc::Sender<String>,
        deadline: Instant,
    },
    /// Start a maintenance target, without a device (docs/issues/17).
    Maintain(crate::runtime::Start),
    /// Serve a read-only frontend over a live attachment (issue #79): no metadata phase.
    AttachReadonly {
        frontend: Arc<Frontend>,
        size: u64,
        reply: mpsc::Sender<String>,
        deadline: Instant,
    },
}
pub(crate) const METADATA_LIMIT: Duration = Duration::from_secs(30);
pub(crate) const ADD_DEVICE_LIMIT: Duration = Duration::from_secs(10);
pub(crate) const START_LIMIT: Duration = Duration::from_secs(10);

pub(crate) fn serve_node(
    c: &NodeConfig,
    parts: Parts<UringDevice>,
    efd: Arc<EventFd>,
    nonce: [u8; 32],
) -> Result<(), String> {
    let records = Arc::new(Records::open(std::path::Path::new(devices::RECORDS))?);
    // Compute the floor before cleanup, including malformed but canonically named records.
    let first_id = records.first_id(std::path::Path::new("/sys/class/ublk-char"), c.id)?;
    let asynchronous = devices::deletion_policy();
    devices::cleanup(records.clone(), asynchronous, false)?;
    let Parts {
        mut engine,
        inputs,
        sender,
        mut marks,
    } = parts;
    engine
        .device()
        .notify_commits(efd.as_raw_fd())
        .map_err(|e| format!("commit notifications: {e}"))?;
    if let Some(us) = c.gather_us {
        engine.set_commit_gather(Duration::from_micros(us));
    }
    if let Some(mib) = c.commit_target_mib {
        engine.set_commit_target_bytes(mib << 20);
    }
    let mut random = [0u8; 8];
    use ring::rand::SecureRandom;
    let rng = ring::rand::SystemRandom::new();
    let instance = loop {
        rng.fill(&mut random).map_err(|_| "random node instance")?;
        let n = u64::from_ne_bytes(random);
        if n != 0 {
            break n;
        }
    };
    let wake: Arc<dyn Fn() + Send + Sync> = {
        let efd = efd.clone();
        Arc::new(move || efd.signal())
    };
    let runtime = Runtime::new(
        engine.clock_domain().clone(),
        sender,
        wake,
        devices::boot_uuid()?,
        instance,
        c.node.clone(),
        c.max_volumes,
        marks.snapshot(),
        first_id,
    );
    let node = Arc::new(Node::new(engine, runtime.clone(), efd));
    let access = node.clone() as Arc<dyn crate::runtime::EngineAccess>;
    let _ = runtime.access.set(Arc::downgrade(&access));
    let key = flaminio_net::token::TokenKey::from_pem(
        &std::fs::read_to_string(c.pki.join("token.pub")).map_err(|e| e.to_string())?,
    )
    .map_err(|e| e.to_string())?;
    let clock = crate::control::ClockControl {
        domain: runtime.clock.clone(),
        nonce,
        key: key.clone(),
    };
    let (ctl_tx, ctl_rx) = mpsc::channel();
    runtime.serve_maintenance(c.max_maintenance, ctl_tx.clone());
    node.clone()
        .engine_thread(inputs)
        .map_err(|e| format!("engine thread: {e}"))?;
    crate::control::spawn(&c.control, ctl_tx, runtime.clone(), clock)?;
    eprintln!(
        "flaminio-io: serving replicas; control socket {}; volume limit {}",
        c.control.display(),
        c.max_volumes
    );
    // Read-only frontends have no metadata phase: they start at once, never queued behind
    // an attach waiting for the metadata service.
    let (attach_tx, attach_rx) = mpsc::channel();
    {
        let (c, node, records) = (c.clone(), node.clone(), records.clone());
        thread::Builder::new()
            .name("flaminio-control-route".into())
            .spawn(move || {
                for control in ctl_rx {
                    match control {
                        Control::AttachReadonly {
                            frontend,
                            size,
                            reply,
                            deadline,
                        } => spawn_readonly_device(
                            &c,
                            &node,
                            frontend,
                            size,
                            records.clone(),
                            asynchronous,
                            reply,
                            deadline,
                        ),
                        attach @ (Control::Attach { .. } | Control::Maintain(_)) => {
                            if attach_tx.send(attach).is_err() {
                                break;
                            }
                        }
                    }
                }
            })
            .map_err(|e| format!("control route thread: {e}"))?;
    }
    while let Ok(control) = attach_rx.recv() {
        let (mut reservation, reply, deadline) = match control {
            Control::Attach {
                reservation,
                reply,
                deadline,
            } => (reservation, reply, deadline),
            Control::Maintain(start) => {
                runtime.start_maintenance(start, &key, &nonce, &mut marks);
                continue;
            }
            Control::AttachReadonly { .. } => break, // the route thread serves these
        };
        let entry = reservation.entry.clone();
        let Some(steps_by) = begin_attachment(&mut reservation, &reply, deadline) else {
            continue; // the unbegun guard releases its starting slot
        };
        let result = prepare_attachment(&node, &entry, &mut marks, steps_by);
        match result {
            Ok(size) => {
                let (node, c, records, entry) =
                    (node.clone(), c.clone(), records.clone(), entry.clone());
                let failed_entry = entry.clone();
                let failed_node = node.clone();
                let failed_reply = reply.clone();
                if let Err(e) = thread::Builder::new()
                    .name(format!("flaminio-device-{}", entry.generation))
                    .spawn(move || {
                        if let Err(e) = run_device(
                            &c,
                            &node,
                            &entry,
                            size,
                            records,
                            asynchronous,
                            &reply,
                            steps_by,
                        ) {
                            eprintln!("flaminio-io: {}: {e}", entry.volume);
                            let _ = reply.send(format!("error: {}: {e}", entry.volume));
                            node.runtime.send(Input::Detach {
                                volume: entry.volume.clone(),
                                generation: entry.generation,
                            });
                            node.runtime.remove(&entry);
                        }
                    })
                {
                    failed_node.runtime.send(Input::Detach {
                        volume: failed_entry.volume.clone(),
                        generation: failed_entry.generation,
                    });
                    failed_node.runtime.remove(&failed_entry);
                    let _ = failed_reply.send(format!(
                        "error: {}: device thread: {e}",
                        failed_entry.volume
                    ));
                }
            }
            Err(why) => {
                let _ = reply.send(format!("error: {}: {why}", entry.volume));
            }
        }
    }
    runtime.report();
    // Do not wait on a device worker blocked in STOP_DEV or an old kernel's DEL_DEV.
    std::process::exit(0);
}

fn begin_attachment(
    reservation: &mut crate::runtime::Reservation,
    reply: &mpsc::Sender<String>,
    deadline: Instant,
) -> Option<Instant> {
    let steps_by = deadline.checked_sub(START_LIMIT).unwrap_or(deadline);
    if Instant::now() >= steps_by {
        let _ = reply.send(format!(
            "error: {}: its caller's time ran out before it could begin",
            reservation.entry.volume
        ));
        None
    } else {
        reservation.begun = true;
        Some(steps_by)
    }
}

pub(crate) fn prepare_attachment<D: BlockDevice, F: crate::epochs::MarkFs>(
    node: &Node<D>,
    entry: &Arc<Entry>,
    marks: &mut crate::epochs::RunMarks<F>,
    steps_by: Instant,
) -> Result<u64, String> {
    let result = prepare_attachment_inner(node, entry, marks, steps_by);
    if result.is_err() {
        node.runtime.send(Input::Detach {
            volume: entry.volume.clone(),
            generation: entry.generation,
        });
        node.runtime.remove(entry);
    }
    result
}
fn prepare_attachment_inner<D: BlockDevice, F: crate::epochs::MarkFs>(
    node: &Node<D>,
    entry: &Entry,
    marks: &mut crate::epochs::RunMarks<F>,
    steps_by: Instant,
) -> Result<u64, String> {
    let input = if entry.authority.operation().is_some() {
        Input::AttachOperation {
            volume: entry.volume.clone(),
            generation: entry.generation,
            proof: entry.proof.clone(),
            authority: entry.authority.clone(),
        }
    } else {
        Input::Attach {
            kind: flaminio_node::engine::Kind::Client,
            volume: entry.volume.clone(),
            generation: entry.generation,
            proof: entry.proof.clone(),
        }
    };
    node.runtime.send(input);
    let deadline = (Instant::now() + METADATA_LIMIT).min(steps_by);
    loop {
        let output = entry
            .answers
            .lock()
            .expect("attach answers")
            .recv_timeout(deadline.saturating_duration_since(Instant::now()))
            .map_err(|_| "no answer from the metadata service before the attach deadline")?;
        match output {
            Output::MarkEpoch { epoch, .. } => {
                // No registry/engine lock is held during the durability boundary.
                marks.persist(&entry.volume, epoch)?;
                node.runtime
                    .registry
                    .lock()
                    .expect("registry")
                    .marks
                    .insert(entry.volume.clone(), epoch);
                node.runtime.send(Input::Marked {
                    volume: entry.volume.clone(),
                    generation: entry.generation,
                });
            }
            Output::Attached { size, .. } => return Ok(size),
            Output::AttachFailed { why, .. } => return Err(why),
            Output::TargetFailed { .. } => {
                return Err(flaminio_node::engine::IoError::StoreFailed.to_string());
            }
            _ => {}
        }
    }
}

/// Adds one ublk device of `volume`'s attachment `generation`, with its `/run` record: the
/// writable device, or a read-only frontend (recorded the same way, issue #79).
#[allow(clippy::too_many_arguments)]
fn add_device(
    c: &NodeConfig,
    runtime: &Runtime,
    records: &Arc<Records>,
    volume: &str,
    generation: u64,
    zero_copy: bool,
    by: Instant,
    asynchronous: bool,
) -> Result<UblkCtrl, String> {
    let mut observer = runtime.clock.observer();
    let deadline = (Instant::now() + ADD_DEVICE_LIMIT).min(by);
    let ctrl_flags = if zero_copy {
        (sys::UBLK_F_AUTO_BUF_REG | sys::UBLK_F_SUPPORT_ZERO_COPY) as u64
    } else {
        0
    };
    paced_add(
        || runtime.take_id(),
        |id| {
            let mut record = Record {
                volume: volume.into(),
                instance: runtime.instance,
                generation,
                info: None,
            };
            match records.create(id, &record) {
                Ok(()) => {}
                Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {
                    return AddAttempt::Recorded;
                }
                Err(e) => return AddAttempt::Fatal(format!("create ublk record {id}: {e}")),
            }
            let admitted = observer
                .sample()
                .and_then(|sample| runtime.clock.admit(sample));
            if let Err(e) = admitted {
                let _ = records.remove(id);
                return AddAttempt::Fatal(e.to_string());
            }
            let flags = UblkFlags::UBLK_DEV_F_ADD_DEV
                | if asynchronous {
                    UblkFlags::UBLK_DEV_F_DEL_DEV_ASYNC
                } else {
                    UblkFlags::empty()
                };
            match UblkCtrlBuilder::default()
                .name("flaminio")
                .id(id as i32)
                .depth(c.depth)
                .nr_queues(c.queues)
                .io_buf_bytes(c.io_buf)
                .ctrl_flags(ctrl_flags)
                .dev_flags(flags)
                .build()
            {
                Ok(ctrl) => {
                    ctrl.disown();
                    record.info = Some(crate::devices::recorded_info(ctrl.dev_info()));
                    if let Err(e) = records.update(id, &record) {
                        devices::delete(ctrl, records.clone(), asynchronous);
                        return AddAttempt::Fatal(format!("record returned ublk identity: {e}"));
                    }
                    AddAttempt::Added(ctrl)
                }
                Err(error) => {
                    let _ = records.remove(id);
                    AddAttempt::Failed(format!(
                        "create ublk device (is ublk_drv loaded, and are we root?): {error}"
                    ))
                }
            }
        },
        |id| devices::existing(id, false).is_ok(),
        Instant::now,
        thread::sleep,
        deadline,
    )
}

/// The production allocation walk, with only its kernel/record/clock operations injected.
/// Errno never decides ownership. Choosing the next id precedes ceiling, deadline and wait.
enum AddAttempt<T> {
    Added(T),
    Recorded,
    Failed(String),
    Fatal(String),
}
fn paced_add<T>(
    mut next: impl FnMut() -> Result<u32, String>,
    mut add: impl FnMut(u32) -> AddAttempt<T>,
    mut held: impl FnMut(u32) -> bool,
    mut now: impl FnMut() -> Instant,
    mut wait: impl FnMut(Duration),
    deadline: Instant,
) -> Result<T, String> {
    let mut id = next()?;
    let mut attempts = 0;
    loop {
        let error = match add(id) {
            AddAttempt::Added(ctrl) => return Ok(ctrl),
            AddAttempt::Recorded => {
                id = next()?;
                continue;
            }
            AddAttempt::Fatal(error) => return Err(error),
            AddAttempt::Failed(error) => error,
        };
        attempts += 1;
        if held(id) {
            id = next()?;
        }
        if id > devices::MAX_ID {
            return Err("limit: no ublk id left in this run; restart the node".into());
        }
        if now() >= deadline || attempts >= 41 {
            return Err(error);
        }
        wait(Duration::from_millis(250));
    }
}

fn target_detach(node: &Node<UringDevice>, entry: &Entry) {
    node.runtime.send(Input::Detach {
        volume: entry.volume.clone(),
        generation: entry.generation,
    });
    // Acknowledge the captured generation before stopping FETCHes: pending ops fail first.
    while let Ok(output) = entry.answers.lock().expect("detach answers").recv() {
        if matches!(output, Output::Detached { .. }) {
            break;
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn run_device(
    c: &NodeConfig,
    node: &Arc<Node<UringDevice>>,
    entry: &Arc<Entry>,
    size: u64,
    records: Arc<Records>,
    asynchronous: bool,
    reply: &mpsc::Sender<String>,
    add_by: Instant,
) -> Result<(), String> {
    let ctrl = add_device(
        c,
        &node.runtime,
        &records,
        &entry.volume,
        entry.generation,
        c.zero_copy,
        add_by,
        asynchronous,
    )?;
    entry.data.lock().expect("entry").id = Some(ctrl.dev_info().dev_id);
    let result = run_device_target(c, node, entry, size, &ctrl, reply);
    target_detach(node, entry);
    node.purge(entry.generation);
    // This is the owning device thread. Older kernels delete on a separate outside-lock worker.
    devices::delete(ctrl, records, asynchronous);
    let was_running = entry.data.lock().expect("entry").held.is_some();
    node.device_ended(entry, was_running);
    node.runtime.report();
    result
}

fn run_device_target(
    c: &NodeConfig,
    node: &Arc<Node<UringDevice>>,
    entry: &Arc<Entry>,
    size: u64,
    ctrl: &UblkCtrl,
    reply: &mpsc::Sender<String>,
) -> Result<(), String> {
    let info = ctrl.dev_info();
    let mut wakes = Vec::new();
    let mut staging = Vec::new();
    // Fallible allocation belongs before run_target, including AUTO_BUF_REG staging.
    for _ in 0..info.nr_hw_queues {
        wakes.push(Arc::new(
            EventFd::new().map_err(|e| format!("queue eventfd: {e}"))?,
        ));
        staging.push(Mutex::new(if c.zero_copy {
            Some(
                Staging::new(info.queue_depth as usize, info.max_io_buf_bytes as usize)
                    .map_err(|e| format!("staging: {e}"))?,
            )
        } else {
            None
        }));
    }
    let arrivals = Arc::new(AtomicUsize::new(0));
    let (fd, holding, cluster_size) = {
        let mut core = node.core.lock().expect("engine");
        core.add_arrivals(entry.generation, arrivals.clone());
        (
            core.device().as_raw_fd(),
            !c.sync_commits && core.service().holding(),
            core.cluster_size(),
        )
    };
    let shared = Arc::new(Shared {
        node: node.clone(),
        fd,
        device: c.device.clone(),
        staged: AtomicBool::new(false),
        live: entry.live.clone(),
        volume: entry.volume.clone(),
        size,
        max_io: info.max_io_buf_bytes,
        generation: entry.generation,
        verify: !c.no_verify,
        poll: Duration::from_micros(c.poll_us),
        defer_taskrun: c.defer_taskrun,
        wakes,
        holding,
        cluster_size,
        arrivals,
        stop: AtomicBool::new(false),
        exit_count: Mutex::new(0),
        exit_changed: std::sync::Condvar::new(),
        queue_stop: entry.stop.clone(),
        staging,
        readonly: false,
    });
    let initialized = Arc::new(AtomicBool::new(false));
    let init = initialized.clone();
    let tgt_init = move |dev: &mut UblkDev| {
        let max = dev.dev_info.max_io_buf_bytes;
        dev.tgt.dev_size = size;
        dev.tgt.params = node_params(size, max);
        init.store(true, Ordering::SeqCst);
        Ok(())
    };
    let (qshared, zero_copy) = (shared.clone(), c.zero_copy);
    let queue = move |qid: u16, dev: &UblkDev| {
        let _exit = QueueExit(qshared.clone());
        let observer = qshared.node.runtime.clock.observer();
        let ctx = EngineCtx {
            observer: RefCell::new(observer),
            shared: qshared.clone(),
            qid,
            due: Cell::new(false),
            staging: Cell::new(0),
        };
        if let Err(e) = serve_with(qid, dev, &ctx, zero_copy) {
            // start_dev must learn about task-ring/UblkQueue setup failures in both modes.
            dev.notify_buffer_registration_complete(true);
            eprintln!("flaminio-io: {} queue {qid} stopped: {e}", qshared.volume);
        }
    };
    let (ready_shared, ready_node, ready_entry, ready_reply, sync_commits) = (
        shared.clone(),
        node.clone(),
        entry.clone(),
        Mutex::new(reply.clone()),
        c.sync_commits,
    );
    let ready = move |ctrl: &UblkCtrl| {
        let path = ctrl.get_bdev_path();
        let id = ctrl.dev_info().dev_id;
        let deadline = Instant::now() + START_LIMIT;
        let held = loop {
            match devices::HeldDevice::open(
                std::path::Path::new(&path),
                std::path::Path::new("/sys/class/block"),
                id,
            ) {
                Ok(held) => break Ok(held),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound && Instant::now() < deadline => {
                    thread::sleep(Duration::from_millis(10))
                }
                Err(e) => break Err(format!("open held ublk identity: {e}")),
            }
        };
        let ready = held.and_then(|held| {
            ready_node
                .running(&ready_entry, held, sync_commits)
                .ok_or_else(|| "target lost authority while starting device".to_string())
        });
        match ready {
            Ok(permit) => {
                permit.consume();
                let _ = ready_reply
                    .lock()
                    .expect("reply")
                    .send(format!("ok {path}"));
                eprintln!(
                    "flaminio-io: serving {} MiB at {path}, generation {}",
                    size >> 20,
                    ready_entry.generation
                );
                let _ = ready_entry.stops.lock().expect("device stop").recv();
                {
                    let mut data = ready_entry.data.lock().expect("entry");
                    Entry::stopping(&mut data);
                    ready_entry.live.store(false, Ordering::SeqCst);
                }
            }
            Err(e) => {
                let _ = ready_reply
                    .lock()
                    .expect("reply")
                    .send(format!("error: {}: {e}", ready_entry.volume));
            }
        }
        target_detach(&ready_node, &ready_entry);
        if let Err(e) = ctrl.kill_dev() {
            eprintln!("flaminio-io: stop ublk {id}: {e}");
        }
        // Normal shutdown lets tag futures drain actual CQEs and release plans as before.
        for wake in &ready_shared.wakes {
            wake.signal();
        }
    };
    let result = ctrl
        .run_target(tgt_init, queue, ready)
        .map_err(|e| format!("ublk: {e}"));
    if result.is_err() {
        target_detach(node, entry);
        // run_target loses its JoinHandles on start_dev failure. Every actual queue closure
        // reports its exit after dropping its executor/ring work, before deletion is allowed.
        let expected = if initialized.load(Ordering::SeqCst) {
            usize::from(info.nr_hw_queues) * usize::from(ctrl.io_threads_per_queue())
        } else {
            0
        };
        stop_failed_queues(&shared, expected, || {
            let _ = ctrl.kill_dev();
        });
    }
    result.map(|_| ())
}

/// The exported volume device's parameters, in both buffer modes (issue #84): 4 KiB blocks, no
/// volatile cache (a write is durable when acknowledged, so the kernel itself completes flushes
/// and drops FUA), and neither discard nor write-zeroes.
fn node_params(size: u64, max_io: u32) -> sys::ublk_params {
    sys::ublk_params {
        types: sys::UBLK_PARAM_TYPE_BASIC,
        basic: sys::ublk_param_basic {
            attrs: 0,
            logical_bs_shift: 12,
            physical_bs_shift: 12,
            io_min_shift: 12,
            io_opt_shift: 16,
            max_sectors: max_io >> 9,
            dev_sectors: size >> 9,
            ..Default::default()
        },
        ..Default::default()
    }
}

/// A request's descriptor, as the kernel wrote it.
#[derive(Clone, Copy)]
struct Descriptor {
    op_flags: u32,
    start_sector: u64,
    nr_sectors: u32,
}

/// What a node task does with a request; offsets and lengths in bytes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum NodeRequest {
    Read { offset: u64, len: u64 },
    Write { offset: u64, len: u64 },
    Flush,
    DiscardHint,
    Refuse(i32),
}

/// The request flags that change nothing here. FUA asks for what every write already gets.
const ACCEPTED_FLAGS: u32 = sys::UBLK_IO_F_FAILFAST_DEV
    | sys::UBLK_IO_F_FAILFAST_TRANSPORT
    | sys::UBLK_IO_F_FAILFAST_DRIVER
    | sys::UBLK_IO_F_META
    | sys::UBLK_IO_F_FUA
    | sys::UBLK_IO_F_SWAP;

/// The only reader of a node request's descriptor (docs/issues/84/design.md): the first rule
/// that matches decides. Unknown flags are refused, never ignored.
fn classify_node_request(d: Descriptor, size: u64, max_io: u32) -> NodeRequest {
    use NodeRequest::*;
    if d.op_flags & sys::UBLK_IO_F_NEED_REG_BUF != 0 {
        // The kernel could not register the request's pages.
        return Refuse(libc::EIO);
    }
    if d.op_flags & !0xff & !ACCEPTED_FLAGS != 0 {
        return Refuse(libc::EOPNOTSUPP);
    }
    let op = d.op_flags & 0xff;
    match op {
        sys::UBLK_IO_OP_FLUSH => return Flush,
        sys::UBLK_IO_OP_DISCARD => return DiscardHint,
        sys::UBLK_IO_OP_READ | sys::UBLK_IO_OP_WRITE => {}
        _ => return Refuse(libc::EOPNOTSUPP),
    }
    let len = u64::from(d.nr_sectors) << 9;
    if len == 0 || len > u64::from(max_io) || d.start_sector > u64::MAX >> 9 {
        return Refuse(libc::EINVAL);
    }
    let offset = d.start_sector << 9;
    if !(offset | len).is_multiple_of(4096) || offset.checked_add(len).is_none_or(|end| end > size)
    {
        return Refuse(libc::EINVAL);
    }
    if op == sys::UBLK_IO_OP_READ {
        Read { offset, len }
    } else {
        Write { offset, len }
    }
}

/// The read-only frontend's parameters (issue #79): the volume's size, 4 KiB blocks, the kernel's
/// read-only disk attribute, and no discard.
fn readonly_params(size: u64, max_io_buf_bytes: u32) -> sys::ublk_params {
    sys::ublk_params {
        types: sys::UBLK_PARAM_TYPE_BASIC,
        basic: sys::ublk_param_basic {
            attrs: sys::UBLK_ATTR_READ_ONLY,
            logical_bs_shift: 12,
            physical_bs_shift: 12,
            io_min_shift: 12,
            io_opt_shift: 16,
            max_sectors: max_io_buf_bytes >> 9,
            dev_sectors: size >> 9,
            ..Default::default()
        },
        ..Default::default()
    }
}

#[allow(clippy::too_many_arguments)]
fn spawn_readonly_device(
    c: &NodeConfig,
    node: &Arc<Node<UringDevice>>,
    frontend: Arc<Frontend>,
    size: u64,
    records: Arc<Records>,
    asynchronous: bool,
    reply: mpsc::Sender<String>,
    deadline: Instant,
) {
    let add_by = deadline.checked_sub(START_LIMIT).unwrap_or(deadline);
    let (c, thread_node, thread_frontend, thread_reply) =
        (c.clone(), node.clone(), frontend.clone(), reply.clone());
    if let Err(e) = thread::Builder::new()
        .name(format!("flaminio-readonly-{}", frontend.generation))
        .spawn(move || {
            if let Err(e) = run_readonly_device(
                &c,
                &thread_node,
                &thread_frontend,
                size,
                records,
                asynchronous,
                &thread_reply,
                add_by,
            ) {
                eprintln!(
                    "flaminio-io: {}: read-only device: {e}",
                    thread_frontend.volume
                );
                let _ = thread_reply.send(format!("error: {}: {e}", thread_frontend.volume));
            }
        })
    {
        node.runtime.remove_readonly(&frontend);
        let _ = reply.send(format!(
            "error: {}: read-only device thread: {e}",
            frontend.volume
        ));
    }
}

/// Serves one read-only frontend over the live attachment it was registered on (issue #79):
/// its own ublk device and `/run` record, reading the same engine target. It attaches no
/// target, marks no epoch and advances no generation; it ends at `detach-readonly`, at the
/// detach of its generation, or when its queues end, and never detaches the attachment.
#[allow(clippy::too_many_arguments)]
fn run_readonly_device(
    c: &NodeConfig,
    node: &Arc<Node<UringDevice>>,
    frontend: &Arc<Frontend>,
    size: u64,
    records: Arc<Records>,
    asynchronous: bool,
    reply: &mpsc::Sender<String>,
    add_by: Instant,
) -> Result<(), String> {
    let result = match add_device(
        c,
        &node.runtime,
        &records,
        &frontend.volume,
        frontend.generation,
        false,
        add_by,
        asynchronous,
    ) {
        Ok(ctrl) => {
            frontend.data.lock().expect("frontend").id = Some(ctrl.dev_info().dev_id);
            let result = run_readonly_target(c, node, frontend, size, &ctrl, reply);
            devices::delete(ctrl, records, asynchronous);
            result
        }
        Err(e) => Err(e),
    };
    node.runtime.remove_readonly(frontend);
    result
}

fn run_readonly_target(
    c: &NodeConfig,
    node: &Arc<Node<UringDevice>>,
    frontend: &Arc<Frontend>,
    size: u64,
    ctrl: &UblkCtrl,
    reply: &mpsc::Sender<String>,
) -> Result<(), String> {
    let info = ctrl.dev_info();
    let mut wakes = Vec::new();
    let mut staging = Vec::new();
    for _ in 0..info.nr_hw_queues {
        wakes.push(Arc::new(
            EventFd::new().map_err(|e| format!("queue eventfd: {e}"))?,
        ));
        staging.push(Mutex::new(None));
    }
    let (fd, cluster_size) = {
        let core = node.core.lock().expect("engine");
        (core.device().as_raw_fd(), core.cluster_size())
    };
    let shared = Arc::new(Shared {
        node: node.clone(),
        fd,
        device: c.device.clone(),
        staged: AtomicBool::new(false),
        // Its own: a clock fault seen here does not touch the writable entry's flag.
        live: Arc::new(AtomicBool::new(true)),
        volume: frontend.volume.clone(),
        size,
        max_io: info.max_io_buf_bytes,
        generation: frontend.generation,
        verify: !c.no_verify,
        poll: Duration::from_micros(c.poll_us),
        defer_taskrun: c.defer_taskrun,
        wakes,
        holding: false,
        cluster_size,
        // Never registered with the engine: it has no writes to count.
        arrivals: Arc::new(AtomicUsize::new(0)),
        stop: AtomicBool::new(false),
        exit_count: Mutex::new(0),
        exit_changed: std::sync::Condvar::new(),
        queue_stop: frontend.stop.clone(),
        staging,
        readonly: true,
    });
    let initialized = Arc::new(AtomicBool::new(false));
    let init = initialized.clone();
    let tgt_init = move |dev: &mut UblkDev| {
        dev.tgt.dev_size = size;
        dev.tgt.params = readonly_params(size, dev.dev_info.max_io_buf_bytes);
        init.store(true, Ordering::SeqCst);
        Ok(())
    };
    let qshared = shared.clone();
    let queue = move |qid: u16, dev: &UblkDev| {
        let _exit = QueueExit(qshared.clone());
        let observer = qshared.node.runtime.clock.observer();
        let ctx = EngineCtx {
            observer: RefCell::new(observer),
            shared: qshared.clone(),
            qid,
            due: Cell::new(false),
            staging: Cell::new(0),
        };
        if let Err(e) = serve_with(qid, dev, &ctx, false) {
            dev.notify_buffer_registration_complete(true);
            eprintln!(
                "flaminio-io: {} read-only queue {qid} stopped: {e}",
                qshared.volume
            );
        }
    };
    let (ready_shared, ready_node, ready_frontend, ready_reply) = (
        shared.clone(),
        node.clone(),
        frontend.clone(),
        Mutex::new(reply.clone()),
    );
    let ready = move |ctrl: &UblkCtrl| {
        let path = ctrl.get_bdev_path();
        let id = ctrl.dev_info().dev_id;
        let reply = ready_reply.lock().expect("reply").clone();
        if readonly_ready(
            &ready_node.runtime,
            &ready_frontend,
            &path,
            id,
            std::path::Path::new("/sys/class/block"),
            devices::HeldDevice::open,
            &reply,
        ) {
            let _ = ready_frontend.stops.lock().expect("device stop").recv();
            ready_frontend.data.lock().expect("frontend").state = crate::runtime::State::Stopping;
        }
        if let Err(e) = ctrl.kill_dev() {
            eprintln!("flaminio-io: stop read-only ublk {id}: {e}");
        }
        for wake in &ready_shared.wakes {
            wake.signal();
        }
    };
    let result = ctrl
        .run_target(tgt_init, queue, ready)
        .map_err(|e| format!("ublk: {e}"));
    if result.is_err() {
        let expected = if initialized.load(Ordering::SeqCst) {
            usize::from(info.nr_hw_queues) * usize::from(ctrl.io_threads_per_queue())
        } else {
            0
        };
        stop_failed_queues(&shared, expected, || {
            let _ = ctrl.kill_dev();
        });
    }
    result.map(|_| ())
}

/// The read-only device is up at `path`: hold it (`open`, given the path, the sysfs root and
/// the id), check that the kernel made its disk read-only, and run the frontend. Replies `ok
/// PATH` and returns true only then; otherwise replies the error, drops the held device and
/// forgets the frontend (R3, R6).
pub(crate) fn readonly_ready(
    runtime: &Runtime,
    frontend: &Arc<Frontend>,
    path: &str,
    id: u32,
    sysfs: &std::path::Path,
    open: impl Fn(&std::path::Path, &std::path::Path, u32) -> std::io::Result<devices::HeldDevice>,
    reply: &mpsc::Sender<String>,
) -> bool {
    let deadline = Instant::now() + START_LIMIT;
    // Opened O_RDONLY; a device without a disk sequence fails here (R6).
    let held = loop {
        match open(std::path::Path::new(path), sysfs, id) {
            Ok(held) => break Ok(held),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound && Instant::now() < deadline => {
                thread::sleep(Duration::from_millis(10))
            }
            Err(e) => break Err(format!("open held ublk identity: {e}")),
        }
    };
    let ready = held.and_then(|held| {
        // The kernel must have made the disk read-only before it is exposed (R3, R6).
        if let Err(e) = devices::read_only_disk(sysfs, id) {
            drop(held);
            return Err(format!("no read-only ublk facility: {e}"));
        }
        runtime.readonly_running(frontend, held).map_err(|held| {
            drop(held);
            "attachment ended while starting the read-only device".to_string()
        })
    });
    match ready {
        Ok(()) => {
            let _ = reply.send(format!("ok {path}"));
            eprintln!(
                "flaminio-io: serving {} read-only at {path}, generation {}",
                frontend.volume, frontend.generation
            );
            true
        }
        Err(e) => {
            runtime.remove_readonly(frontend);
            let _ = reply.send(format!("error: {}: {e}", frontend.volume));
            false
        }
    }
}

fn stop_failed_queues<D: BlockDevice>(shared: &Shared<D>, expected: usize, kill: impl FnOnce()) {
    shared.stop.store(true, Ordering::SeqCst);
    for wake in &shared.wakes {
        wake.signal();
    }
    kill();
    let count = shared.exit_count.lock().expect("queue exits");
    drop(
        shared
            .exit_changed
            .wait_while(count, |count| *count < expected)
            .expect("queue exit wait"),
    );
}

/// Serves one ublk queue on this thread: its tag tasks and its own completion wake-ups.
fn serve_with(qid: u16, dev: &UblkDev, ctx: &EngineCtx, zero_copy: bool) -> Result<(), String> {
    if ctx.shared.defer_taskrun {
        // The queue's ring, as libublk would build it (its sizes), plus SINGLE_ISSUER and
        // DEFER_TASKRUN: completion work runs only when this thread asks for events, instead
        // of interrupting it.
        let (sq, cq) = (u32::from(dev.tgt.sq_depth), u32::from(dev.tgt.cq_depth));
        libublk::ublk_init_task_ring(|cell| {
            if cell.get().is_none() {
                let ring = io_uring::IoUring::builder()
                    .setup_cqsize(cq)
                    .setup_coop_taskrun()
                    .setup_single_issuer()
                    .setup_defer_taskrun()
                    .build(sq)
                    .map_err(UblkError::IOError)?;
                cell.set(RefCell::new(ring))
                    .map_err(|_| UblkError::OtherError(-libc::EEXIST))?;
            }
            Ok(())
        })
        .map_err(|e| format!("queue ring: {e}"))?;
    }
    let q = Rc::new(UblkQueue::new(qid, dev).map_err(|e| format!("ublk queue: {e}"))?);
    let depth = dev.dev_info.queue_depth;
    let buf_bytes = dev.dev_info.max_io_buf_bytes as usize;
    let exe = Rc::new(smol::LocalExecutor::new());
    let mut tasks = Vec::with_capacity(depth as usize);
    if zero_copy {
        eprintln!(
            "flaminio-io: zero copy: local reads go straight into the requests, not verified"
        );
        let staging = Rc::new(
            ctx.shared.staging[qid as usize]
                .lock()
                .expect("staging")
                .take()
                .ok_or("queue staging already taken")?,
        );
        for tag in 0..depth {
            let (q, staging) = (q.clone(), staging.clone());
            tasks.push(exe.spawn(async move {
                match engine_io_task_zc(&q, tag, &staging, ctx).await {
                    Ok(()) | Err(UblkError::QueueIsDown) => {}
                    Err(e) => eprintln!("flaminio-io: tag {tag}: {e}"),
                }
            }));
        }
    } else {
        let bufs: Rc<Vec<RefCell<IoBuf<u8>>>> = Rc::new(
            (0..depth)
                .map(|_| RefCell::new(IoBuf::<u8>::new(buf_bytes)))
                .collect(),
        );
        for tag in 0..depth {
            let (q, bufs) = (q.clone(), bufs.clone());
            tasks.push(exe.spawn(async move {
                match engine_io_task(&q, tag, &bufs, ctx).await {
                    Ok(()) | Err(UblkError::QueueIsDown) => {}
                    Err(e) => eprintln!("flaminio-io: tag {tag}: {e}"),
                }
            }));
        }
    }
    if zero_copy {
        // The vendored libublk waits in AUTO_BUF_REG mode too. All fallible setup is done.
        dev.notify_buffer_registration_complete(false);
    }
    // Completions of this queue's operations that another thread
    // delivered: wait for the queue's eventfd to become readable on this ring.
    let efd = ctx.shared.wakes[qid as usize].clone();
    let _waker = {
        let q = q.clone();
        let fd = efd.as_raw_fd();
        exe.spawn(async move {
            loop {
                let sqe = opcode::PollAdd::new(types::Fd(fd), libc::POLLIN as u32).build();
                let _ = q.ublk_submit_sqe(sqe).await;
                efd.drain();
                ctx.pump();
            }
        })
    };
    let runner = exe.clone();
    let result = smol::block_on(exe.run(async move {
        // Run the tasks until they wait, then pump what they submitted, which can wake them.
        let run_ops = || loop {
            while runner.try_tick() {}
            if !ctx.pump_if_due() {
                break;
            }
        };
        let is_done = || tasks.iter().all(|t| t.is_finished());
        event_loop(&q, ctx.shared.poll, run_ops, is_done, || {
            ctx.shared.stop.load(Ordering::SeqCst)
        })
        .await
    }));
    result.map_err(|e| format!("event loop: {e}"))
}

/// One tag: fetch a request, hand it to the engine, commit the result, repeat. The buffer
/// discipline is `io_task`'s: see there.
#[allow(clippy::await_holding_refcell_ref)]
async fn engine_io_task(
    q: &UblkQueue<'_>,
    tag: u16,
    bufs: &[RefCell<IoBuf<u8>>],
    ctx: &EngineCtx,
) -> Result<(), UblkError> {
    let events = smol::channel::unbounded();
    {
        let buf = bufs[tag as usize].borrow();
        q.submit_io_prep_cmd(tag, BufDesc::Slice(buf.as_slice()), 0, Some(&*buf))
            .await?;
    }
    loop {
        let request = descriptor(q, tag);
        serve_copy_request(q, tag, bufs, ctx, request, &events).await?;
    }
}

fn descriptor(q: &UblkQueue<'_>, tag: u16) -> Descriptor {
    let iod = q.get_iod(tag);
    Descriptor {
        op_flags: iod.op_flags,
        start_sector: iod.start_sector,
        nr_sectors: iod.nr_sectors,
    }
}

#[allow(clippy::await_holding_refcell_ref)]
async fn serve_copy_request<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    tag: u16,
    bufs: &[RefCell<IoBuf<u8>>],
    ctx: &EngineCtx<D>,
    request: Descriptor,
    events: &(Waiter, smol::channel::Receiver<Event>),
) -> Result<(), UblkError> {
    let (done_tx, done_rx) = events;
    let admitted = ctx.observe();
    let res = if !admitted {
        -libc::EIO
    } else if ctx.shared.readonly && request.op_flags & 0xff != sys::UBLK_IO_OP_READ {
        // Defence in depth above the kernel's read-only disk: no write, flush, discard or
        // write-zeroes of a read-only frontend reaches the engine.
        -libc::EPERM
    } else {
        match classify_node_request(request, ctx.shared.size, ctx.shared.max_io) {
            // Reads land in the tag's buffer directly: pieces from the local replica are read
            // here, on this ring, as the engine admits them; other pieces are copied.
            NodeRequest::Read { offset, len }
                if fast_read_copy(q, &bufs[tag as usize], ctx, offset, len).await =>
            {
                len as i32
            }
            NodeRequest::Read { offset, len } => {
                ctx.submit(Io::ReadDirect { offset, len }, done_tx.clone());
                loop {
                    match done_rx.recv().await {
                        Ok(Event::Local(lr)) => local_read(q, &bufs[tag as usize], ctx, lr).await,
                        Ok(Event::Piece { at, data }) => {
                            bufs[tag as usize].borrow_mut()[at..at + data.len()]
                                .copy_from_slice(&data);
                        }
                        Ok(Event::Done(Ok(_))) => break len as i32,
                        Ok(Event::Done(Err(IoError::Invalid))) => break -libc::EINVAL,
                        _ => break -libc::EIO,
                    }
                }
            }
            NodeRequest::Write { offset, len } => {
                // One copy, into an aligned shared buffer: the store and the replicas take
                // slices of it.
                let data = AlignedBuf::shared_copy_of(&bufs[tag as usize].borrow()[..len as usize]);
                ctx.submit(Io::Write { offset, data }, done_tx.clone());
                match done_rx.recv().await {
                    Ok(Event::Done(Ok(_))) => len as i32,
                    Ok(Event::Done(Err(IoError::Invalid))) => -libc::EINVAL,
                    _ => -libc::EIO,
                }
            }
            // Writes are durable when acknowledged; the protocol has no discard yet, and a
            // discard is only a hint.
            NodeRequest::Flush | NodeRequest::DiscardHint => match ctx.noop_permit() {
                Some(p) => {
                    p.consume();
                    0
                }
                None => -libc::EIO,
            },
            NodeRequest::Refuse(e) => -e,
        }
    };
    let buf = bufs[tag as usize].borrow();
    q.commit_copy(tag, buf.as_slice(), res).await?;
    let _ = ctx.observe();
    Ok(())
}

/// Reads one piece from the local store into the tag's buffer, on this ring, as the MVP's
/// reads did: the engine plans it, the device reads run while the event loop keeps going, and
/// the checksums are verified at the end. A mismatch is planned and read once more before the
/// read counts as failed, which makes the target read it from another ISR member (docs/issues/5).
async fn local_read<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    buf: &RefCell<IoBuf<u8>>,
    ctx: &EngineCtx<D>,
    lr: LocalRead,
) {
    let (at, n) = (lr.at, lr.len);
    for attempt in 0..2 {
        let plan = {
            let mut b = buf.borrow_mut();
            match ctx.engine().plan_local_read(&lr, &mut b[at..at + n]) {
                Ok(p) => p,
                Err(_) => break,
            }
        };
        // The kernel gave us this tag's buffer; nothing else touches it until the request is
        // committed, and every read queued here is awaited before it is used.
        let base = buf.borrow_mut().as_mut_ptr().wrapping_add(at);
        let mut pending = Vec::new();
        for r in plan.reads() {
            let sqe = opcode::Read::new(
                types::Fd(ctx.shared.fd),
                base.wrapping_add(r.buf_offset),
                r.len as u32,
            )
            .offset(r.device_offset)
            .build();
            pending.push((q.submit(sqe), r.len as i32));
        }
        let mut io_ok = true;
        for (completion, expected) in pending {
            let completed = completion.await == expected;
            let healthy = ctx.observe();
            io_ok &= completed && healthy;
        }
        let verified =
            io_ok && (!ctx.shared.verify || plan.verify(&buf.borrow()[at..at + n]).is_ok());
        if io_ok && !verified {
            eprintln!(
                "flaminio-io: {}: checksum mismatch on a local read (attempt {})",
                ctx.shared.volume,
                attempt + 1
            );
        }
        if verified || !io_ok || attempt == 1 {
            ctx.engine().local_read_done(&lr, Some(plan), verified);
            ctx.pump();
            return;
        }
        ctx.engine().finish_plan(plan);
    }
    ctx.engine().local_read_done(&lr, None, false);
    ctx.pump();
}

/// Copies `len` bytes at `at` from the tag's staging slot into the request's pages.
fn stage_to_request<Q: QueueIo>(
    q: &Q,
    st: &Staging,
    tag: u16,
    at: usize,
    len: usize,
) -> impl std::future::Future<Output = bool> {
    // The request's registered buffer is addressed by offset from its start.
    let sqe = opcode::ReadFixed::new(types::Fd(st.fd()), at as *mut u8, len as u32, tag)
        .offset(st.offset(tag as usize, at))
        .build();
    let done = q.submit(sqe);
    async move { done.await == len as i32 }
}

/// One tag, with zero copy: the request's pages are fixed buffer `tag` of this ring.
async fn engine_io_task_zc(
    q: &UblkQueue<'_>,
    tag: u16,
    st: &Staging,
    ctx: &EngineCtx,
) -> Result<(), UblkError> {
    let events = smol::channel::unbounded();
    let reg = sys::ublk_auto_buf_reg {
        index: tag,
        ..Default::default()
    };
    q.submit_io_prep_cmd(tag, BufDesc::AutoReg(reg), 0, None)
        .await?;
    loop {
        let request = descriptor(q, tag);
        serve_zc_request(q, tag, st, ctx, request, &events).await?;
    }
}

async fn serve_zc_request<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    tag: u16,
    st: &Staging,
    ctx: &EngineCtx<D>,
    request: Descriptor,
    events: &(Waiter, smol::channel::Receiver<Event>),
) -> Result<(), UblkError> {
    let (done_tx, done_rx) = events;
    let res = if !ctx.observe() {
        -libc::EIO
    } else if ctx.shared.readonly && request.op_flags & 0xff != sys::UBLK_IO_OP_READ {
        // As in `serve_copy_request`; read-only frontends are served without zero copy.
        -libc::EPERM
    } else {
        match classify_node_request(request, ctx.shared.size, ctx.shared.max_io) {
            NodeRequest::Read { offset, len }
                if fast_read_zc(q, tag, st, ctx, offset, len).await =>
            {
                len as i32
            }
            NodeRequest::Read { offset, len } => {
                ctx.submit(Io::ReadDirect { offset, len }, done_tx.clone());
                let mut failed = false;
                loop {
                    match done_rx.recv().await {
                        Ok(Event::Local(lr)) => local_read_zc(q, tag, st, ctx, lr).await,
                        Ok(Event::Piece { at, data }) => {
                            st.with_slot(tag as usize, |b| {
                                b[at..at + data.len()].copy_from_slice(&data)
                            });
                            let copied = stage_to_request(q, st, tag, at, data.len()).await;
                            let _ = ctx.observe();
                            failed |= !copied;
                        }
                        Ok(Event::Done(Ok(_))) if !failed => break len as i32,
                        Ok(Event::Done(Err(IoError::Invalid))) => break -libc::EINVAL,
                        _ => break -libc::EIO,
                    }
                }
            }
            NodeRequest::Write { offset, len } => {
                let n = len as usize;
                // A large write, while the engine holds groups, goes to it as soon as its
                // own data is copied in, and is counted in arrivals meanwhile. The others
                // wait for one another, which gathers them (docs/issues/10, S3).
                let large = ctx.shared.holding
                    && flaminio_store::large(ctx.shared.cluster_size, offset, len);
                // The write's data, from the request's pages into the staging slot.
                let sqe =
                    opcode::WriteFixed::new(types::Fd(st.fd()), std::ptr::null(), n as u32, tag)
                        .offset(st.offset(tag as usize, 0))
                        .build();
                let arrival = large.then(|| Arrival::new(&ctx.shared.arrivals));
                if !large {
                    ctx.staging.set(ctx.staging.get() + 1);
                }
                let copied = q.submit(sqe).await;
                let healthy = ctx.observe();
                if !large {
                    ctx.staging.set(ctx.staging.get() - 1);
                }
                if copied != n as i32 || !healthy {
                    drop(arrival);
                    // A wait for writes may have held for this one: the engine looks again.
                    ctx.due.set(true);
                    -libc::EIO
                } else {
                    // The one copy of the write's data in user space: into an aligned
                    // shared buffer, which the store writes as is and the replicas share.
                    let data = st.with_slot(tag as usize, |b| AlignedBuf::shared_copy_of(&b[..n]));
                    ctx.submit(Io::Write { offset, data }, done_tx.clone());
                    drop(arrival);
                    match done_rx.recv().await {
                        Ok(Event::Done(Ok(_))) => len as i32,
                        Ok(Event::Done(Err(IoError::Invalid))) => -libc::EINVAL,
                        _ => -libc::EIO,
                    }
                }
            }
            NodeRequest::Flush | NodeRequest::DiscardHint => match ctx.noop_permit() {
                Some(p) => {
                    p.consume();
                    0
                }
                None => -libc::EIO,
            },
            NodeRequest::Refuse(e) => -e,
        }
    };
    q.commit_zc(tag, res).await?;
    let _ = ctx.observe();
    Ok(())
}

/// A local read with zero copy: the device reads land in the request's pages, and the store's
/// zero-filled ranges (never written) are copied in from the staging slot. The checksums are
/// not verified: the data never passes through this process.
async fn local_read_zc<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    tag: u16,
    st: &Staging,
    ctx: &EngineCtx<D>,
    lr: LocalRead,
) {
    let (at, n) = (lr.at, lr.len);
    // The plan zero-fills the never-written ranges of the slot; they are copied in below.
    let plan = st.with_slot(tag as usize, |b| {
        ctx.engine().plan_local_read(&lr, &mut b[at..at + n])
    });
    let Ok(plan) = plan else {
        ctx.engine().local_read_done(&lr, None, false);
        ctx.pump();
        return;
    };
    let ok = zc_read_plan(q, tag, st, ctx, &plan, at, n).await;
    ctx.engine().local_read_done(&lr, Some(plan), ok);
    ctx.pump();
}

/// Carries out a planned read with zero copy: the device reads land in the request's pages at
/// `at`, and the plan's zero-filled ranges are copied in from the tag's staging slot. A device
/// read the disk refuses with EINVAL, because the request's pages are not aligned for direct
/// I/O on it, is done again through the staging slot (docs/issues/5, S1).
async fn zc_read_plan<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    tag: u16,
    st: &Staging,
    ctx: &EngineCtx<D>,
    plan: &flaminio_store::ReadPlan,
    at: usize,
    n: usize,
) -> bool {
    let mut pending = Vec::new();
    let mut zeros = Vec::new();
    let mut pos = 0;
    for r in plan.reads() {
        if r.buf_offset > pos {
            zeros.push((pos, r.buf_offset - pos));
        }
        // Where this read goes in the request, and in the slot if it is staged: one value for
        // both, so neither can lose a term.
        let to = at + r.buf_offset;
        let sqe =
            opcode::ReadFixed::new(types::Fd(ctx.shared.fd), to as *mut u8, r.len as u32, tag)
                .offset(r.device_offset)
                .build();
        pending.push((q.submit(sqe), to, r.len, r.device_offset));
        pos = r.buf_offset + r.len;
    }
    if pos < n {
        zeros.push((pos, n - pos));
    }
    let mut ok = true;
    for (start, len) in zeros {
        let copied = stage_to_request(q, st, tag, at + start, len).await;
        let healthy = ctx.observe();
        if !copied || !healthy {
            eprintln!("flaminio-io: local read: zero fill of {len} bytes at {start} failed");
            ok = false;
        }
    }
    let mut refused = Vec::new();
    for (completion, to, len, device_offset) in pending {
        let got = completion.await;
        let healthy = ctx.observe();
        ok &= healthy;
        if got == -libc::EINVAL {
            refused.push((to, len, device_offset));
        } else if got != len as i32 {
            eprintln!("flaminio-io: local read: device read returned {got}, not {len}");
            ok = false;
        }
    }
    // Once a read failed, the plan fails anyway: nothing is worth staging.
    for (to, len, device_offset) in refused {
        if !ok {
            break;
        }
        ok = stage_device_read(q, st, tag, ctx, to, len, device_offset).await;
        // Once a staged read worked: a load first, as every queue thread checks the flag.
        if ok
            && !ctx.shared.staged.load(Ordering::Relaxed)
            && !ctx.shared.staged.swap(true, Ordering::Relaxed)
        {
            eprintln!(
                "flaminio-io: {}: zero copy: a read's pages are not aligned for {} (its DMA \
                 alignment); such reads are copied through the staging area",
                ctx.shared.volume, ctx.shared.device
            );
        }
    }
    ok
}

/// A device read the disk refused into the request's pages: from the disk into the tag's
/// staging slot, which is page-aligned, then from the slot into the request's pages at the same
/// place. True if both completed.
async fn stage_device_read<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    st: &Staging,
    tag: u16,
    ctx: &EngineCtx<D>,
    to: usize,
    len: usize,
    device_offset: u64,
) -> bool {
    // No `with_slot` runs on this tag's slot meanwhile: only this tag's task uses it, and it
    // awaits the read here. The zero fills used other ranges of it.
    let sqe = opcode::Read::new(
        types::Fd(ctx.shared.fd),
        st.addr(tag as usize, to, len),
        len as u32,
    )
    .offset(device_offset)
    .build();
    let got = q.submit(sqe).await;
    let healthy = ctx.observe();
    if got != len as i32 || !healthy {
        eprintln!("flaminio-io: local read: device read returned {got}, not {len} (staged)");
        return false;
    }
    let copied = stage_to_request(q, st, tag, to, len).await;
    let healthy = ctx.observe();
    if !copied || !healthy {
        eprintln!("flaminio-io: local read: copy of {len} staged bytes at {to} failed");
        return false;
    }
    true
}

/// The fast path, with zero copy. True if the read was served; false to take the slow path.
async fn fast_read_zc<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    tag: u16,
    st: &Staging,
    ctx: &EngineCtx<D>,
    offset: u64,
    len: u64,
) -> bool {
    let Some(fast) =
        ctx.engine()
            .try_fast_read(&ctx.shared.volume, ctx.shared.generation, offset, len)
    else {
        return false;
    };
    let mut ok = true;
    let pieces: Vec<(usize, usize)> = fast.pieces().collect();
    for (i, (at, n)) in pieces.into_iter().enumerate() {
        let plan = st.with_slot(tag as usize, |b| {
            ctx.engine().plan_fast_read(&fast, i, &mut b[at..at + n])
        });
        let Ok(plan) = plan else {
            ok = false;
            break;
        };
        ok &= zc_read_plan(q, tag, st, ctx, &plan, at, n).await;
        ctx.engine().finish_plan(plan);
        if !ok {
            break;
        }
    }
    let served = ctx
        .engine()
        .finish_fast_read(&ctx.shared.volume, ctx.shared.generation, fast, ok);
    ctx.pump();
    if let Some(permit) = served {
        permit.consume();
        true
    } else {
        false
    }
}

/// The fast path, into the tag's buffer: the pieces are planned, read and verified here,
/// without the engine's queue. True if the read was served; false to take the slow path.
async fn fast_read_copy<Q: QueueIo, D: BlockDevice>(
    q: &Q,
    buf: &RefCell<IoBuf<u8>>,
    ctx: &EngineCtx<D>,
    offset: u64,
    len: u64,
) -> bool {
    let Some(fast) =
        ctx.engine()
            .try_fast_read(&ctx.shared.volume, ctx.shared.generation, offset, len)
    else {
        return false;
    };
    let mut ok = true;
    let mut plans = Vec::new();
    for (i, (at, n)) in fast.pieces().enumerate() {
        let plan = {
            let mut b = buf.borrow_mut();
            ctx.engine().plan_fast_read(&fast, i, &mut b[at..at + n])
        };
        match plan {
            Ok(p) => plans.push((p, at, n)),
            Err(_) => {
                ok = false;
                break;
            }
        }
    }
    // The kernel gave us this tag's buffer; nothing else touches it until the request is
    // committed, and every read queued here is awaited before it is used.
    let base = buf.borrow_mut().as_mut_ptr();
    let mut pending = Vec::new();
    if ok {
        for (plan, at, _) in &plans {
            for r in plan.reads() {
                let sqe = opcode::Read::new(
                    types::Fd(ctx.shared.fd),
                    base.wrapping_add(at + r.buf_offset),
                    r.len as u32,
                )
                .offset(r.device_offset)
                .build();
                pending.push((q.submit(sqe), r.len as i32));
            }
        }
    }
    for (completion, expected) in pending {
        let completed = completion.await == expected;
        let healthy = ctx.observe();
        ok &= completed && healthy;
    }
    if ok && ctx.shared.verify {
        let b = buf.borrow();
        ok = plans
            .iter()
            .all(|(plan, at, n)| plan.verify(&b[*at..*at + *n]).is_ok());
        if !ok {
            // Served again by the slow path, which checks once more; logged even if that
            // succeeds, as integrity runs count these.
            eprintln!(
                "flaminio-io: {}: checksum mismatch on a fast read at {offset}+{len}; retrying",
                ctx.shared.volume
            );
        }
    }
    for (plan, _, _) in plans {
        ctx.engine().finish_plan(plan);
    }
    let served = ctx
        .engine()
        .finish_fast_read(&ctx.shared.volume, ctx.shared.generation, fast, ok);
    ctx.pump();
    if let Some(permit) = served {
        permit.consume();
        true
    } else {
        false
    }
}

/// libublk's event loop, with polling: for `poll` after the last completion, the ring is
/// checked without sleeping, so that the next request or device completion costs no wake-up of
/// the thread (in a VM, a halted vCPU's wake-up costs microseconds). Then it blocks, as
/// libublk's own loop always does (`poll` zero).
async fn event_loop(
    q: &UblkQueue<'_>,
    poll: Duration,
    run_ops: impl Fn(),
    is_done: impl Fn() -> bool,
    stopped: impl Fn() -> bool,
) -> Result<(), UblkError> {
    use libublk::uring_async::{
        ublk_reap_io_events_with_update_queue, ublk_wake_task, uring_poll_io_fn,
    };
    if stopped() {
        return Ok(());
    }
    run_ops();
    let mut last = Instant::now();
    loop {
        if stopped() {
            break;
        }
        let spinning = !poll.is_zero() && last.elapsed() < poll;
        // Submit what the tasks queued; wait for a completion only when not spinning.
        let polled = if spinning {
            uring_poll_io_fn::<io_uring::squeue::Entry>(q, None, 0)
        } else {
            uring_poll_io_fn::<io_uring::squeue::Entry>(q, Some(types::Timespec::new().sec(20)), 1)
        };
        let (poll_timeout, failed) = match polled {
            Ok(t) => (t, false),
            Err(_) => (false, true),
        };
        let mut reaped = 0usize;
        let aborted = ublk_reap_io_events_with_update_queue(q, poll_timeout, None, |cqe| {
            reaped += 1;
            ublk_wake_task(cqe.user_data(), cqe)
        })?;
        run_ops();
        if reaped > 0 {
            last = Instant::now();
        } else if spinning {
            std::hint::spin_loop();
        }
        if stopped() || ((aborted || failed) && is_done()) {
            break;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[test]
    fn an_arrival_counts_while_it_lives() {
        let n = AtomicUsize::new(0);
        let a = Arrival::new(&n);
        let b = Arrival::new(&n);
        assert_eq!(n.load(Ordering::Relaxed), 2);
        drop(a);
        assert_eq!(n.load(Ordering::Relaxed), 1);
        // A task stopped mid-copy drops its arrival with it.
        let task = move || drop(b);
        task();
        assert_eq!(n.load(Ordering::Relaxed), 0);
        // An optional one, as the write path takes it.
        let none = false.then(|| Arrival::new(&n));
        assert!(none.is_none());
        assert_eq!(n.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn allocation_uses_kernel_ownership_paces_all_failures_and_burns_only_tried_ids() {
        for held in [false, true] {
            let fixture = crate::test_support::Fixture::new();
            let runtime = Runtime::new(
                fixture.engine.clock_domain().clone(),
                fixture.tx,
                Arc::new(|| {}),
                "01234567-89ab-cdef-0123-456789abcdef".into(),
                1,
                "fl-a".into(),
                8,
                Default::default(),
                10,
            );
            let base = Instant::now();
            let elapsed = Cell::new(Duration::ZERO);
            let attempts = RefCell::new(Vec::new());
            let result: Result<(), _> = paced_add(
                || runtime.take_id(),
                |id| {
                    attempts.borrow_mut().push((id, elapsed.get()));
                    AddAttempt::Failed(if held { "EOPNOTSUPP" } else { "EEXIST" }.into())
                },
                |_| held,
                || base + elapsed.get(),
                |d| elapsed.set(elapsed.get() + d),
                base + Duration::from_secs(10),
            );
            assert_eq!(
                result.unwrap_err(),
                if held { "EOPNOTSUPP" } else { "EEXIST" }
            );
            let attempts = attempts.borrow();
            assert_eq!(attempts.len(), 41);
            for (i, &(id, at)) in attempts.iter().enumerate() {
                assert_eq!(id, 10 + if held { i as u32 } else { 0 });
                assert_eq!(at, Duration::from_millis(250 * i as u64));
            }
            assert_eq!(runtime.take_id().unwrap(), if held { 52 } else { 11 });
        }
    }

    #[test]
    fn allocation_ceiling_precedes_deadline_and_wait_even_on_the_forty_first_add() {
        for (start, succeeds) in [
            (devices::MAX_ID, false),
            (devices::MAX_ID - 40, false),
            (devices::MAX_ID, true),
            (devices::MAX_ID + 1, false),
        ] {
            let fixture = crate::test_support::Fixture::new();
            let runtime = Runtime::new(
                fixture.engine.clock_domain().clone(),
                fixture.tx,
                Arc::new(|| {}),
                "01234567-89ab-cdef-0123-456789abcdef".into(),
                1,
                "fl-a".into(),
                8,
                Default::default(),
                start,
            );
            let base = Instant::now();
            let elapsed = Cell::new(Duration::ZERO);
            let attempts = RefCell::new(Vec::new());
            let result = paced_add(
                || runtime.take_id(),
                |id| {
                    attempts.borrow_mut().push(id);
                    if succeeds {
                        AddAttempt::Added(id)
                    } else {
                        AddAttempt::Failed("last add error".into())
                    }
                },
                |_| true,
                || base + elapsed.get(),
                |d| elapsed.set(elapsed.get() + d),
                base + Duration::from_secs(10),
            );
            if succeeds {
                assert_eq!(result.unwrap(), devices::MAX_ID);
            } else {
                assert!(result.unwrap_err().starts_with("limit: no ublk id left"));
            }
            assert!(attempts.borrow().iter().all(|id| *id <= devices::MAX_ID));
            assert_eq!(
                elapsed.get(),
                if start == devices::MAX_ID - 40 {
                    Duration::from_secs(10)
                } else {
                    Duration::ZERO
                }
            );
            for _ in 0..3 {
                assert!(
                    runtime
                        .take_id()
                        .unwrap_err()
                        .starts_with("limit: no ublk id left")
                );
            }
        }
    }

    #[test]
    fn allocation_skips_existing_records_and_never_asks_kernel_about_unattempted_adds() {
        let next = Cell::new(0u32);
        let adds = RefCell::new(Vec::new());
        let gets = RefCell::new(Vec::new());
        let base = Instant::now();
        let id = paced_add(
            || {
                let id = next.get();
                next.set(id + 1);
                Ok(id)
            },
            |id| {
                if id < 3 {
                    AddAttempt::Recorded
                } else {
                    adds.borrow_mut().push(id);
                    AddAttempt::Added(id)
                }
            },
            |id| {
                gets.borrow_mut().push(id);
                false
            },
            || base,
            |_| panic!("a record collision or successful add must not sleep"),
            base,
        )
        .unwrap();
        assert_eq!(id, 3);
        assert_eq!(*adds.borrow(), [3]);
        assert!(gets.borrow().is_empty());
    }

    #[test]
    fn a_never_begun_queued_attach_answers_and_releases_its_own_reservation() {
        let fixture = crate::test_support::Fixture::new();
        let runtime = Runtime::new(
            fixture.engine.clock_domain().clone(),
            fixture.tx,
            Arc::new(|| {}),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            1,
            "fl-a".into(),
            2,
            Default::default(),
            0,
        );
        let stalled = runtime.reserve("v", fixture.proof).unwrap();
        let mut queued = runtime
            .reserve(
                "w",
                crate::test_support::proof("w", 5, &crate::test_support::NONCE),
            )
            .unwrap();
        let (reply, answer) = mpsc::channel();
        assert!(begin_attachment(&mut queued, &reply, Instant::now()).is_none());
        assert_eq!(
            answer.try_recv().unwrap(),
            "error: w: its caller's time ran out before it could begin"
        );
        assert!(!queued.begun);
        drop(queued);
        assert_eq!(runtime.list(), "ok limit 2 v starting");
        assert!(
            fixture.rx.try_recv().is_err(),
            "expired request must never reach metadata/engine"
        );
        drop(stalled);
        assert_eq!(runtime.list(), "ok limit 2");
    }

    #[test]
    fn an_unheld_final_id_retries_until_deadline_then_all_later_attaches_refuse() {
        let next = Cell::new(devices::MAX_ID);
        let base = Instant::now();
        let elapsed = Cell::new(Duration::ZERO);
        let attempts = Cell::new(0);
        let take = || {
            let id = next.get();
            if id > devices::MAX_ID {
                Err("limit: no ublk id left in this run; restart the node".into())
            } else {
                next.set(id + 1);
                Ok(id)
            }
        };
        let result: Result<(), String> = paced_add(
            take,
            |id| {
                assert_eq!(id, devices::MAX_ID);
                attempts.set(attempts.get() + 1);
                AddAttempt::Failed("unheld failure".into())
            },
            |_| false,
            || base + elapsed.get(),
            |d| elapsed.set(elapsed.get() + d),
            base + Duration::from_secs(10),
        );
        assert_eq!(result.unwrap_err(), "unheld failure");
        assert_eq!(attempts.get(), 41);
        assert_eq!(elapsed.get(), Duration::from_secs(10));
        for _ in 0..3 {
            assert!(take().unwrap_err().starts_with("limit:"));
        }
    }
}

#[cfg(test)]
mod clock_acceptance {
    use super::*;
    use crate::test_support::{Clock, Fixture};
    use flaminio_store::MemDevice;
    use std::future::Future;
    use std::pin::Pin;
    use std::task::{Context, Poll, Waker};
    #[derive(Default)]
    struct Queue {
        pending: RefCell<Vec<smol::channel::Sender<i32>>>,
        offered: RefCell<Vec<i32>>,
        delivered: RefCell<Vec<i32>>,
        hold_commit: Cell<bool>,
        commit: RefCell<Option<smol::channel::Sender<()>>>,
    }
    impl QueueIo for Queue {
        fn submit(&self, _: io_uring::squeue::Entry) -> impl Future<Output = i32> {
            let (tx, rx) = smol::channel::bounded(1);
            self.pending.borrow_mut().push(tx);
            async move { rx.recv().await.unwrap() }
        }
        async fn commit_copy(&self, _: u16, _: &[u8], result: i32) -> Result<i32, UblkError> {
            self.commit_zc(0, result).await
        }
        async fn commit_zc(&self, _: u16, result: i32) -> Result<i32, UblkError> {
            self.offered.borrow_mut().push(result);
            if self.hold_commit.get() {
                let (tx, rx) = smol::channel::bounded(1);
                *self.commit.borrow_mut() = Some(tx);
                rx.recv().await.unwrap();
            }
            self.delivered.borrow_mut().push(result);
            Ok(0)
        }
    }
    impl Queue {
        fn complete(&self, result: i32) {
            for tx in self.pending.borrow_mut().drain(..) {
                tx.try_send(result).unwrap();
            }
        }
        fn deliver(&self) {
            self.commit
                .borrow_mut()
                .take()
                .unwrap()
                .try_send(())
                .unwrap();
        }
    }
    fn poll<F: Future + ?Sized>(f: Pin<&mut F>) -> Poll<F::Output> {
        f.poll(&mut Context::from_waker(Waker::noop()))
    }
    fn io(op_flags: u32, offset: u64, len: u64) -> Descriptor {
        Descriptor {
            op_flags,
            start_sector: offset >> 9,
            nr_sectors: (len >> 9) as u32,
        }
    }
    fn context() -> (EngineCtx<MemDevice>, Arc<Clock>) {
        context_with(false)
    }
    fn context_with(readonly: bool) -> (EngineCtx<MemDevice>, Arc<Clock>) {
        let f = Fixture::new();
        let domain = f.engine.clock_domain().clone();
        let observer = domain.observer();
        let arrivals = Arc::new(AtomicUsize::new(0));
        let eventfd = Arc::new(EventFd::new().unwrap());
        let runtime = Runtime::new(
            domain,
            f.tx,
            Arc::new(|| {}),
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            1,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        );
        let node = Arc::new(Node::new(f.engine, runtime, eventfd));
        let (queue_stop, _stops) = mpsc::channel();
        let shared = Arc::new(Shared {
            generation: 1,
            node,
            fd: -1,
            device: "memory".into(),
            staged: AtomicBool::new(false),
            live: Arc::new(AtomicBool::new(true)),
            volume: "v".into(),
            size: 2 << 20,
            max_io: 2 << 20,
            verify: true,
            poll: Duration::ZERO,
            defer_taskrun: false,
            wakes: vec![Arc::new(EventFd::new().unwrap())],
            holding: false,
            cluster_size: 65536,
            arrivals,
            stop: AtomicBool::new(false),
            exit_count: Mutex::new(0),
            exit_changed: std::sync::Condvar::new(),
            queue_stop,
            staging: Vec::new(),
            readonly,
        });
        (
            EngineCtx {
                observer: RefCell::new(observer),
                shared,
                qid: 0,
                due: Cell::new(false),
                staging: Cell::new(0),
            },
            f.clock,
        )
    }

    #[test]
    fn readonly_frontend_refuses_writes() {
        let (ctx, _clock) = context_with(true);
        let q = Queue::default();
        let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
        let events = smol::channel::unbounded();
        let before = ctx.engine().service().store().stats().journal_head;
        for op in [
            sys::UBLK_IO_OP_WRITE,
            sys::UBLK_IO_OP_FLUSH,
            sys::UBLK_IO_OP_DISCARD,
            sys::UBLK_IO_OP_WRITE_SAME,
            sys::UBLK_IO_OP_WRITE_ZEROES,
        ] {
            bufs[0].borrow_mut().fill(0xaa);
            let mut work = Box::pin(serve_copy_request(
                &q,
                0,
                &bufs,
                &ctx,
                io(op, 0, 4096),
                &events,
            ));
            assert!(poll(work.as_mut()).is_ready(), "op {op}: refused at once");
            assert!(!ctx.due.get(), "op {op}: submitted to the engine");
            assert_eq!(q.delivered.borrow().last(), Some(&-libc::EPERM), "op {op}");
        }
        ctx.pump();
        assert!(ctx.engine().no_routes());
        assert_eq!(before, ctx.engine().service().store().stats().journal_head);
        let (reply, local) = mpsc::channel();
        ctx.engine().handle(Input::InspectLocal {
            volume: "v".into(),
            offset: 0,
            len: 4096,
            reply,
        });
        assert_eq!(local.recv().unwrap(), Some(vec![0x55; 4096]));
        // A zero-copy request is refused the same way.
        let st = Staging::new(1, 4096).unwrap();
        let mut zc = Box::pin(serve_zc_request(
            &q,
            0,
            &st,
            &ctx,
            io(sys::UBLK_IO_OP_WRITE, 0, 4096),
            &events,
        ));
        assert!(poll(zc.as_mut()).is_ready(), "zero copy: refused at once");
        assert!(!ctx.due.get(), "zero copy: submitted to the engine");
        assert_eq!(q.delivered.borrow().last(), Some(&-libc::EPERM));
        // A read is served.
        bufs[0].borrow_mut().fill(0xaa);
        let mut read = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        assert!(poll(read.as_mut()).is_pending());
        // The device read lands bytes that are not the store's: the checksums refuse them, and
        // the read is planned again.
        let delivered = q.delivered.borrow().len();
        q.complete(4096);
        for _ in 0..128 {
            if !q.pending.borrow().is_empty() {
                break;
            }
            ctx.pump();
            assert!(poll(read.as_mut()).is_pending());
        }
        assert_eq!(q.pending.borrow().len(), 1, "read again");
        assert_eq!(q.delivered.borrow().len(), delivered);
        // The store's own data lands: it is served.
        bufs[0].borrow_mut().fill(0x55);
        q.complete(4096);
        drive(read.as_mut(), &ctx);
        assert_eq!(q.delivered.borrow().last(), Some(&4096));
    }

    #[test]
    fn readonly_read_after_detach_completes_despite_the_writable_purge() {
        let (ctx, _clock) = context_with(true);
        let q = Queue::default();
        let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
        let events = smol::channel::unbounded();
        ctx.engine().handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        // A read-only tag submits after the detach: the engine answers it NotAttached.
        let mut read = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        assert!(poll(read.as_mut()).is_pending());
        // Before that answer is routed, the writable device of the generation ends.
        ctx.shared.node.purge(1);
        drive(read.as_mut(), &ctx);
        assert_eq!(q.delivered.borrow().last(), Some(&-libc::EIO));
        assert!(ctx.engine().no_routes());
    }

    #[test]
    fn node_params_are_cacheless_4k_without_discard() {
        let p = node_params(2 << 30, 512 << 10);
        assert_eq!(p.types, sys::UBLK_PARAM_TYPE_BASIC, "no discard type");
        assert_eq!(p.basic.attrs, 0, "no volatile cache");
        assert_eq!(p.basic.logical_bs_shift, 12);
        assert_eq!(p.basic.physical_bs_shift, 12);
        assert_eq!(p.basic.io_min_shift, 12);
        assert_eq!(p.basic.io_opt_shift, 16);
        assert_eq!(p.basic.max_sectors, 1024);
        assert_eq!(p.basic.dev_sectors, 4 << 20);
        assert_eq!(p.discard.max_discard_sectors, 0);
        assert_eq!(p.discard.max_write_zeroes_sectors, 0);
    }

    #[test]
    fn classification_table() {
        use NodeRequest::*;
        const SIZE: u64 = 1 << 30;
        const MAX: u32 = 512 << 10;
        let classify = |op_flags, start_sector, nr_sectors| {
            let d = Descriptor {
                op_flags,
                start_sector,
                nr_sectors,
            };
            classify_node_request(d, SIZE, MAX)
        };
        const READ: u32 = sys::UBLK_IO_OP_READ;
        const WRITE: u32 = sys::UBLK_IO_OP_WRITE;
        let read = |offset, len| Read { offset, len };
        let write = |offset, len| Write { offset, len };
        // Every op, with valid sectors.
        for op in 0..=0xff {
            let want = match op {
                READ => read(4096, 8192),
                WRITE => write(4096, 8192),
                sys::UBLK_IO_OP_FLUSH => Flush,
                sys::UBLK_IO_OP_DISCARD => DiscardHint,
                _ => Refuse(libc::EOPNOTSUPP),
            };
            assert_eq!(classify(op, 8, 16), want, "op {op}");
            let unregistered = op | sys::UBLK_IO_F_NEED_REG_BUF;
            assert_eq!(classify(unregistered, 8, 16), Refuse(libc::EIO), "op {op}");
            // A registration failure is told first, whatever else is wrong.
            assert_eq!(classify(unregistered | 1 << 31, 1, 0), Refuse(libc::EIO));
        }
        // Every flag: the six that change nothing (FUA among them), and all others refused.
        for bit in 8..32 {
            let flag = 1u32 << bit;
            let accepted = [8, 9, 10, 11, 13, 16].contains(&bit);
            for (op, want) in [
                (READ, read(4096, 8192)),
                (WRITE, write(4096, 8192)),
                (sys::UBLK_IO_OP_FLUSH, Flush),
                (sys::UBLK_IO_OP_DISCARD, DiscardHint),
            ] {
                let want = match () {
                    _ if flag == sys::UBLK_IO_F_NEED_REG_BUF => Refuse(libc::EIO),
                    _ if accepted => want,
                    _ => Refuse(libc::EOPNOTSUPP),
                };
                assert_eq!(classify(op | flag, 8, 16), want, "op {op}, bit {bit}");
            }
        }
        // Ranges.
        let end = SIZE >> 9;
        let invalid = Refuse(libc::EINVAL);
        for (start, sectors, want) in [
            (0, 0, invalid),
            (0, 8, write(0, 4096)),
            (1, 8, invalid),
            (0, 7, invalid),
            (0, 9, invalid),
            (0, MAX >> 9, write(0, MAX.into())),
            (0, (MAX >> 9) + 8, invalid),
            (0, u32::MAX, invalid),
            (end - 8, 8, write(SIZE - 4096, 4096)),
            (end - 8, 16, invalid),
            (end, 8, invalid),
            // The end wraps around to 0.
            ((u64::MAX >> 9) - 7, 8, invalid),
            // The offset itself does not fit.
            ((u64::MAX >> 9) + 1, 8, invalid),
            (u64::MAX - 7, 8, invalid),
        ] {
            assert_eq!(classify(WRITE, start, sectors), want, "{start}+{sectors}");
        }
        // Flush and discard carry no range, so a wrong one is not looked at.
        assert_eq!(classify(sys::UBLK_IO_OP_FLUSH, u64::MAX, 3), Flush);
        assert_eq!(classify(sys::UBLK_IO_OP_DISCARD, u64::MAX, 3), DiscardHint);
    }

    /// Both adapters answer what the table says, with nothing submitted to the engine.
    #[test]
    fn both_adapters_answer_what_the_table_says() {
        let (ctx, _clock) = context();
        let q = Queue::default();
        let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
        let st = Staging::new(1, 4096).unwrap();
        let events = smol::channel::unbounded();
        for (request, want) in [
            (io(sys::UBLK_IO_OP_FLUSH, 0, 0), 0),
            (io(sys::UBLK_IO_OP_DISCARD, 0, 4096), 0),
            (io(sys::UBLK_IO_OP_WRITE_ZEROES, 0, 4096), -libc::EOPNOTSUPP),
            (
                io(sys::UBLK_IO_OP_WRITE | 1 << 31, 0, 4096),
                -libc::EOPNOTSUPP,
            ),
            (io(sys::UBLK_IO_OP_WRITE, 2 << 20, 4096), -libc::EINVAL),
            (io(sys::UBLK_IO_OP_READ, 512, 4096), -libc::EINVAL),
            (
                io(sys::UBLK_IO_OP_READ | sys::UBLK_IO_F_NEED_REG_BUF, 0, 4096),
                -libc::EIO,
            ),
        ] {
            let mut copy = Box::pin(serve_copy_request(&q, 0, &bufs, &ctx, request, &events));
            assert!(poll(copy.as_mut()).is_ready());
            let mut zc = Box::pin(serve_zc_request(&q, 0, &st, &ctx, request, &events));
            assert!(poll(zc.as_mut()).is_ready());
            assert_eq!(
                q.delivered.take(),
                [want, want],
                "op {:#x}",
                request.op_flags
            );
            assert!(!ctx.due.get() && q.pending.borrow().is_empty());
        }
    }

    #[test]
    fn readonly_create_without_facility_refuses() {
        let params = readonly_params(2 << 20, 512 << 10);
        assert_eq!(params.types, sys::UBLK_PARAM_TYPE_BASIC, "no discard");
        assert_eq!(params.basic.attrs, sys::UBLK_ATTR_READ_ONLY);
        assert_eq!(params.basic.dev_sectors, (2 << 20) >> 9);
        assert_eq!(params.basic.logical_bs_shift, 12);
        let sysfs = std::env::temp_dir().join(format!("flaminio-ro-{}", std::process::id()));
        std::fs::create_dir_all(sysfs.join("ublkb7")).unwrap();
        // No ro attribute, or a kernel that left the disk writable: the create refuses.
        assert!(devices::read_only_disk(&sysfs, 7).is_err());
        for (ro, ok) in [("0\n", false), ("1", false), ("11\n", false), ("1\n", true)] {
            std::fs::write(sysfs.join("ublkb7/ro"), ro).unwrap();
            assert_eq!(devices::read_only_disk(&sysfs, 7).is_ok(), ok, "{ro:?}");
        }
        assert!(devices::read_only_disk(&sysfs, 8).is_err());
        std::fs::remove_dir_all(sysfs).unwrap();
    }

    #[test]
    fn failed_queue_cleanup_stops_wakes_kills_then_waits_for_every_actual_exit_before_delete() {
        // This exercises the shared failure cleanup with real queue exit guards/threads.
        // Injecting libublk's pre-loop/set_params/start failures remains a kernel gate.
        for expected in [0, 2] {
            let (ctx, _clock) = context();
            let shared = ctx.shared.clone();
            let mut releases = Vec::new();
            let mut queues = Vec::new();
            let (ready, ready_rx) = mpsc::channel();
            for _ in 0..expected {
                let (release, rx) = mpsc::channel();
                releases.push(release);
                let shared = shared.clone();
                let ready = ready.clone();
                queues.push(thread::spawn(move || {
                    let _exit = QueueExit(shared);
                    ready.send(()).unwrap();
                    rx.recv().unwrap();
                }));
            }
            for _ in 0..expected {
                ready_rx.recv_timeout(Duration::from_secs(2)).unwrap();
            }
            let worker_shared = shared.clone();
            let (killed, kill_rx) = mpsc::channel();
            let (deleted, delete_rx) = mpsc::channel();
            let worker = thread::spawn(move || {
                stop_failed_queues(&worker_shared, expected, || {
                    assert!(worker_shared.stop.load(Ordering::SeqCst));
                    assert!(worker_shared.wakes[0].drain());
                    assert!(worker_shared.node.core.try_lock().is_ok());
                    assert!(worker_shared.node.runtime.registry.try_lock().is_ok());
                    killed.send(()).unwrap();
                });
                assert_eq!(*worker_shared.exit_count.lock().unwrap(), expected);
                deleted.send(()).unwrap();
            });
            kill_rx.recv_timeout(Duration::from_secs(2)).unwrap();
            if expected > 0 {
                assert!(delete_rx.try_recv().is_err());
                releases.remove(0).send(()).unwrap();
                queues.remove(0).join().unwrap();
                assert!(
                    delete_rx.try_recv().is_err(),
                    "one queue still owns its ring/buffers"
                );
                releases.remove(0).send(()).unwrap();
                queues.remove(0).join().unwrap();
            }
            delete_rx.recv_timeout(Duration::from_secs(2)).unwrap();
            worker.join().unwrap();
        }
    }
    fn drive<F: Future<Output = Result<(), UblkError>> + ?Sized>(
        mut f: Pin<&mut F>,
        ctx: &EngineCtx<MemDevice>,
    ) {
        for _ in 0..128 {
            ctx.pump();
            if let Poll::Ready(r) = poll(f.as_mut()) {
                r.unwrap();
                return;
            }
        }
        panic!("request made no progress");
    }
    #[test]
    fn clock_fault_between_io_admissions_completes_the_registered_frontend_waiter() {
        let (ctx, clock) = context();
        let (tx, rx) = smol::channel::unbounded();
        clock
            .fail_on_read
            .store(clock.reads.load(Ordering::SeqCst) + 2, Ordering::SeqCst);
        ctx.submit(
            Io::Read {
                offset: 0,
                len: 4096,
            },
            tx,
        );
        assert!(
            !ctx.shared
                .node
                .core
                .lock()
                .unwrap()
                .clock_domain()
                .status()
                .is_healthy()
        );
        ctx.pump();
        assert!(matches!(
            rx.try_recv(),
            Ok(Event::Done(Err(IoError::ClockQuarantined)))
        ));
        assert!(rx.try_recv().is_err(), "exactly one completion");
        assert!(ctx.shared.node.core.lock().unwrap().no_routes());
    }

    #[test]
    fn copied_and_registered_requests_terminate_when_submit_detects_the_fault() {
        for registered in [false, true] {
            let (ctx, clock) = context();
            let q = Queue::default();
            let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
            let st = Staging::new(1, 4096).unwrap();
            let events = smol::channel::unbounded();
            let mut work: Pin<Box<dyn Future<Output = Result<(), UblkError>>>> = if registered {
                Box::pin(serve_zc_request(
                    &q,
                    0,
                    &st,
                    &ctx,
                    io(sys::UBLK_IO_OP_WRITE, 0, 4096),
                    &events,
                ))
            } else {
                Box::pin(serve_copy_request(
                    &q,
                    0,
                    &bufs,
                    &ctx,
                    io(sys::UBLK_IO_OP_WRITE, 0, 4096),
                    &events,
                ))
            };
            if registered {
                assert!(poll(work.as_mut()).is_pending());
                q.complete(4096); // source-page copy ends before Engine submission.
            }
            clock
                .fail_on_read
                .store(clock.reads.load(Ordering::SeqCst) + 3, Ordering::SeqCst);
            assert!(poll(work.as_mut()).is_pending());
            assert!(
                !ctx.shared
                    .node
                    .core
                    .lock()
                    .unwrap()
                    .clock_domain()
                    .status()
                    .is_healthy()
            );
            drive(work.as_mut(), &ctx);
            assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
            assert!(ctx.shared.node.core.lock().unwrap().no_routes());
        }
    }

    #[test]
    fn copied_fast_read_retains_work_until_cqe_then_explicit_eio() {
        let (ctx, clock) = context();
        let q = Queue::default();
        let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
        bufs[0].borrow_mut().fill(0x55);
        let events = smol::channel::unbounded();
        let mut future = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        assert!(poll(future.as_mut()).is_pending());
        assert_eq!(q.pending.borrow().len(), 1);
        assert!(q.offered.borrow().is_empty());
        clock.failed.store(true, Ordering::SeqCst);
        ctx.pump();
        assert!(
            poll(future.as_mut()).is_pending(),
            "fault must not drop a submitted device read"
        );
        assert!(q.offered.borrow().is_empty());
        q.complete(4096);
        drive(future.as_mut(), &ctx);
        assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
        assert!(bufs[0].borrow().iter().all(|&b| b == 0x55));
    }
    #[test]
    fn registered_fast_read_retains_plan_until_cqe_then_explicit_eio() {
        let (ctx, clock) = context();
        let q = Queue::default();
        let st = Staging::new(1, 4096).unwrap();
        let events = smol::channel::unbounded();
        let mut future = Box::pin(serve_zc_request(
            &q,
            0,
            &st,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        assert!(poll(future.as_mut()).is_pending());
        assert_eq!(q.pending.borrow().len(), 1);
        clock.failed.store(true, Ordering::SeqCst);
        ctx.pump();
        assert!(poll(future.as_mut()).is_pending());
        assert!(q.offered.borrow().is_empty());
        q.complete(4096);
        drive(future.as_mut(), &ctx);
        assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
    }
    #[test]
    fn final_permit_can_deliver_after_fault_but_next_request_cannot_succeed() {
        let (ctx, clock) = context();
        let q = Queue::default();
        q.hold_commit.set(true);
        let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
        bufs[0].borrow_mut().fill(0x55);
        let events = smol::channel::unbounded();
        let mut future = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        assert!(poll(future.as_mut()).is_pending());
        q.complete(4096);
        assert!(poll(future.as_mut()).is_pending());
        assert_eq!(*q.offered.borrow(), [4096]);
        assert!(q.delivered.borrow().is_empty());
        clock.failed.store(true, Ordering::SeqCst);
        ctx.pump();
        q.deliver();
        drive(future.as_mut(), &ctx);
        drop(future);
        assert_eq!(*q.delivered.borrow(), [4096]);
        q.hold_commit.set(false);
        let mut next = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, 4096),
            &events,
        ));
        drive(next.as_mut(), &ctx);
        assert_eq!(*q.delivered.borrow(), [4096, -libc::EIO]);
    }
    #[test]
    fn staged_write_fault_at_cqe_never_reaches_replication() {
        let (ctx, clock) = context();
        let q = Queue::default();
        let st = Staging::new(1, 4096).unwrap();
        let events = smol::channel::unbounded();
        let before = ctx.engine().service().store().stats().journal_head;
        let mut future = Box::pin(serve_zc_request(
            &q,
            0,
            &st,
            &ctx,
            io(sys::UBLK_IO_OP_WRITE, 0, 4096),
            &events,
        ));
        assert!(poll(future.as_mut()).is_pending());
        assert_eq!(ctx.staging.get(), 1);
        clock.failed.store(true, Ordering::SeqCst);
        q.complete(4096);
        drive(future.as_mut(), &ctx);
        assert_eq!(ctx.staging.get(), 0);
        assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
        assert_eq!(before, ctx.engine().service().store().stats().journal_head);
    }
    #[test]
    fn slow_local_copy_and_registered_reads_wait_for_actual_device_completion() {
        for registered in [false, true] {
            let (ctx, clock) = context();
            let q = Queue::default();
            let bufs = [RefCell::new(IoBuf::<u8>::new(4096))];
            bufs[0].borrow_mut().fill(0x55);
            let st = Staging::new(1, 4096).unwrap();
            let (tx, rx) = smol::channel::unbounded();
            ctx.submit(
                Io::ReadDirect {
                    offset: 0,
                    len: 4096,
                },
                tx,
            );
            ctx.pump();
            let lr = match rx.try_recv().unwrap() {
                Event::Local(lr) => lr,
                _ => panic!("slow local read not dispatched"),
            };
            let mut work: Pin<Box<dyn Future<Output = ()>>> = if registered {
                Box::pin(local_read_zc(&q, 0, &st, &ctx, lr))
            } else {
                Box::pin(local_read(&q, &bufs[0], &ctx, lr))
            };
            assert!(poll(work.as_mut()).is_pending());
            assert_eq!(q.pending.borrow().len(), 1);
            clock.failed.store(true, Ordering::SeqCst);
            ctx.pump();
            assert!(poll(work.as_mut()).is_pending());
            q.complete(4096);
            assert!(poll(work.as_mut()).is_ready());
            assert!(matches!(
                rx.try_recv().unwrap(),
                Event::Done(Err(IoError::ClockQuarantined))
            ));
        }
    }
    #[test]
    fn registered_zero_fill_and_alignment_fallback_cqes_cannot_authorize_after_fault() {
        for zero_fill in [false, true] {
            let (ctx, clock) = context();
            let q = Queue::default();
            let st = Staging::new(1, 4096).unwrap();
            let events = smol::channel::unbounded();
            let mut work = Box::pin(serve_zc_request(
                &q,
                0,
                &st,
                &ctx,
                io(sys::UBLK_IO_OP_READ, if zero_fill { 4096 } else { 0 }, 4096),
                &events,
            ));
            assert!(poll(work.as_mut()).is_pending());
            if !zero_fill {
                q.complete(-libc::EINVAL);
                assert!(poll(work.as_mut()).is_pending());
                assert_eq!(
                    q.pending.borrow().len(),
                    1,
                    "fallback read must be in flight"
                );
            }
            clock.failed.store(true, Ordering::SeqCst);
            ctx.pump();
            assert!(poll(work.as_mut()).is_pending());
            assert!(q.offered.borrow().is_empty());
            q.complete(4096);
            drive(work.as_mut(), &ctx);
            assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
        }
    }
    #[test]
    fn pipelined_read_cqes_are_all_drained_after_the_first_fault() {
        let (ctx, clock) = context();
        {
            let mut e = ctx.engine();
            e.handle(Input::Io {
                generation: 1,
                volume: "v".into(),
                op: 101,
                io: Io::Write {
                    offset: 1 << 20,
                    data: vec![0x55; 4096].into(),
                },
            });
        }
        ctx.pump();
        let q = Queue::default();
        let bufs = [RefCell::new(IoBuf::<u8>::new((1 << 20) + 4096))];
        let events = smol::channel::unbounded();
        let mut work = Box::pin(serve_copy_request(
            &q,
            0,
            &bufs,
            &ctx,
            io(sys::UBLK_IO_OP_READ, 0, (1 << 20) + 4096),
            &events,
        ));
        assert!(poll(work.as_mut()).is_pending());
        assert_eq!(q.pending.borrow().len(), 2);
        clock.failed.store(true, Ordering::SeqCst);
        q.pending.borrow_mut().remove(0).try_send(4096).unwrap();
        assert!(poll(work.as_mut()).is_pending());
        assert_eq!(q.pending.borrow().len(), 1);
        assert!(q.offered.borrow().is_empty());
        q.complete(4096);
        drive(work.as_mut(), &ctx);
        assert_eq!(*q.delivered.borrow(), [-libc::EIO]);
    }
    #[test]
    fn fast_completion_revalidates_exact_lease_boundary_without_a_ticker() {
        for us in [4_999_999, 5_000_000, 5_000_001] {
            let mut f = Fixture::new();
            let fast = f.engine.try_fast_read("v", 1, 0, 4096).unwrap();
            f.clock.ns.store(us * 1000, Ordering::SeqCst);
            let permit = f.engine.finish_fast_read("v", 1, fast, true);
            assert_eq!(
                permit.is_some(),
                us < 5_000_000,
                "send-time lease boundary {us}"
            );
        }
    }
    #[test]
    fn quarantine_preserves_real_store_pins_until_the_planned_read_finishes() {
        let mut f = Fixture::new();
        let fast = f.engine.try_fast_read("v", 1, 0, 4096).unwrap();
        let mut bytes = vec![0; 4096];
        let plan = f.engine.plan_fast_read(&fast, 0, &mut bytes).unwrap();
        assert!(!plan.reads().is_empty());
        f.clock.failed.store(true, Ordering::SeqCst);
        f.engine.flush();
        // Move the closed engine's memory store into the test and force reclamation
        // pressure directly; this grants no client/session admission after quarantine.
        let mut store = f.engine.into_service().into_store();
        let key = store
            .chunks()
            .into_iter()
            .find(|c| c.key.index == 0)
            .unwrap()
            .key;
        store.write(key, 0, &vec![0x99; 65536], 999, 5).unwrap();
        store.checkpoint().unwrap();
        assert!(
            store.stats().data_quarantined > 0,
            "quarantine released an outstanding read pin"
        );
        for read in plan.reads() {
            store
                .device()
                .read_at(
                    read.device_offset,
                    &mut bytes[read.buf_offset..read.buf_offset + read.len],
                )
                .unwrap();
        }
        assert_eq!(bytes, vec![0x55; 4096]);
        assert!(plan.verify(&bytes).is_ok());
        store.finish_read(plan);
        store.checkpoint().unwrap();
        assert_eq!(
            store.stats().data_quarantined,
            0,
            "actual completion must release pin ownership"
        );
    }
    #[test]
    fn engine_entry_rejects_validly_signed_wrong_identity_nonce_and_stale_metadata() {
        use crate::test_support::{NONCE, credentials, token_key};
        use flaminio_net::handoff::Purpose;
        for (volume, node, nonce) in [
            ("other", "fl-a", NONCE),
            ("v", "fl-b", NONCE),
            ("v", "fl-a", [84; 32]),
            ("v", "fl-a", NONCE),
        ] {
            let mut f = Fixture::new();
            f.engine.handle(Input::Detach {
                generation: 1,
                volume: "v".into(),
            });
            f.drain();
            let before = f.engine.service().store().chunks();
            // Every envelope and nested capability has a valid signature/digest. Epoch6
            // is greater than this process's last start but mismatches current metadata5.
            let (token, handoff) = credentials(volume, node, 6, 1, &nonce);
            let proof = token_key()
                .verify_handoff(&token, &handoff, &nonce, Purpose::Normal)
                .unwrap();
            f.engine.handle(Input::Attach {
                kind: flaminio_node::engine::Kind::Client,
                generation: 1,
                volume: "v".into(),
                proof,
            });
            let outputs = f.drain();
            assert!(
                outputs
                    .iter()
                    .any(|o| matches!(o, Output::AttachFailed { .. }))
            );
            assert!(!outputs.iter().any(|o| matches!(o, Output::Attached { .. })));
            let after = f.engine.service().store().chunks();
            assert_eq!(after.len(), before.len());
            for (a, b) in after.iter().zip(before.iter()) {
                assert_eq!(
                    a.fenced_epoch, b.fenced_epoch,
                    "rejected proof reached Hello/fence effects"
                );
            }
        }
    }
}

#[cfg(test)]
mod native_handoff_tests;
