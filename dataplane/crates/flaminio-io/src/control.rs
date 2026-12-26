//! The node's control socket: attach and detach volumes while the node runs. One command per
//! connection, one line each way:
//!
//! ```text
//! attach VOLUME TOKEN-BASE64 HANDOFF-BASE64URL [MS] ->  ok /dev/ublkbN   (or: error ...)
//! detach VOLUME                ->  ok
//! status                       ->  ok VOLUME /dev/ublkbN | ok none
//! attach-readonly VOLUME BOOT INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ KEY ->  ok /dev/ublkbM
//! readonly-device-info VOLUME MAJ:MIN  ->  ok VOLUME running BOOT INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ | ok none
//! detach-readonly VOLUME BOOT INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ  ->  ok detached | ok absent
//! copies [VOLUME]              ->  ok [HASH:INDEX:FENCE ...]   (or: error ...)
//! maintenance                  ->  ok limit N [VOLUME STATE EPOCH ...]
//! maintenance end VOLUME       ->  ok   (or: error ...)
//! scrub start                  ->  ok started PASS | ok already-running PASS
//! scrub stop                   ->  ok stopping PASS | ok idle
//! scrub status                 ->  ok JSON   (`scrub_io::status_json`)
//! ```
//!
//! A read-only device (issue #79) is a second, read-only ublk device over a live writable
//! attachment, named by that attachment's whole identity and the publication's key; it mints no
//! token, makes no metadata round trip and advances no epoch or generation.
//!
//! A maintenance target (docs/issues/17) has no device: only the `maintenance` commands show it.
//!
//! `copies` lists the chunk copies on this node's store, or those of one volume: HASH is the
//! volume's id in the store (`flaminio_node::volume_uuid`), FENCE the epoch the copy is fenced at.
//!
//! `scrub` (docs/issues/46) drives the pass that checks the node's own disk, also under a
//! quarantined clock: a pass needs no epoch. On a buffered store, start and stop answer
//! `error: scrub unavailable`. A start or stop that is not answered in time may still happen.
//!
//! The lab's build alone has the `fixture` lines (docs/issues/46, S11), described at `fixture`
//! below. Any other build refuses them as unknown.
//!
//! The socket is root-only (mode 0600): an attach hands out the volume. This is what the CSI
//! node plugin will drive.

use std::io::{BufRead, BufReader, Read, Write};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::Path;
use std::sync::Arc;
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use flaminio_net::handoff::{Purpose, VerifiedHandoff};
use flaminio_net::token::TokenKey;
use flaminio_node::clock::ClockDomain;
use flaminio_node::engine::{AttachmentAuthority, Input};
use flaminio_node::scrub::ScrubAnswer;

use crate::devices::Rdev;
use crate::node::base64_decode;
use crate::runtime::{Identity, ReadonlyStart, Runtime};
use crate::scrub_io::{STATUS_BYTES, status_json};
use crate::ublk::{ADD_DEVICE_LIMIT, Control, METADATA_LIMIT, START_LIMIT};

/// How long an attach may take before the socket answers without it: the sum of its steps
/// (docs/issues/6). The CSI node plugin waits longer (`DefaultControlTimeout` in
/// control/csi/dataplane.go), so this answer reaches it.
pub(crate) const ATTACH_LIMIT: Duration = METADATA_LIMIT
    .saturating_add(ADD_DEVICE_LIMIT)
    .saturating_add(START_LIMIT);
/// How long a delete may take: below the CSI node plugin's limit, like an attach.
const DELETE_LIMIT: Duration = Duration::from_secs(50);
/// How long listing the copies may take: the engine answers from memory, between its other work.
const COPIES_LIMIT: Duration = Duration::from_secs(10);
/// The longest list of copies: that of a volume with the most chunks fits.
const COPIES_BYTES: usize = flaminio_repl::geometry::MAX_CHUNKS as usize * 64;
/// How long a `scrub` command may take: the engine answers from memory, as for the copies.
const SCRUB_LIMIT: Duration = Duration::from_secs(10);
/// How long serving a read-only device may take: adding and starting it, no metadata phase.
pub(crate) const READONLY_LIMIT: Duration = ADD_DEVICE_LIMIT.saturating_add(START_LIMIT);

pub struct ClockControl {
    pub domain: Arc<ClockDomain>,
    pub nonce: [u8; 32],
    pub key: TokenKey,
}

pub fn spawn(
    path: &Path,
    ctl: mpsc::Sender<Control>,
    runtime: Arc<Runtime>,
    clock: ClockControl,
) -> Result<(), String> {
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|e| format!("{}: {e}", dir.display()))?;
    }
    let _ = std::fs::remove_file(path);
    let listener = UnixListener::bind(path).map_err(|e| format!("{}: {e}", path.display()))?;
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600))
        .map_err(|e| format!("{}: {e}", path.display()))?;
    let clock = Arc::new(clock);
    thread::Builder::new()
        .name("flaminio-control".into())
        .spawn(move || {
            for conn in listener.incoming().flatten() {
                let (ctl, runtime) = (ctl.clone(), runtime.clone());
                // Attaches take a while; one thread per command keeps a detach possible.
                let clock = clock.clone();
                thread::spawn(move || serve(conn, &ctl, &runtime, &clock));
            }
        })
        .map_err(|e| format!("control thread: {e}"))?;
    Ok(())
}

pub(crate) fn serve(
    conn: UnixStream,
    ctl: &mpsc::Sender<Control>,
    runtime: &Arc<Runtime>,
    clock: &ClockControl,
) {
    let mut line = String::new();
    let Ok(read) = conn.try_clone() else { return };
    if BufReader::new(read.take(64 << 10))
        .read_line(&mut line)
        .is_err()
    {
        return;
    }
    let words: Vec<&str> = line.split_whitespace().collect();
    let mut observer = clock.domain.observer();
    let mutation = words.first().is_some_and(|word| {
        [
            "attach",
            "attach-operation",
            "attach-init",
            "detach",
            "detach-device",
            "detach-device-v2",
            "delete",
            "attach-readonly",
            "detach-readonly",
        ]
        .contains(word)
    });
    let decoded = flaminio_io::text::decode_control(line.as_bytes());
    let mut answer = if mutation && observer.sample().is_err() {
        "error: clock quarantined; operator restart required".into()
    } else if let Err(error) = &decoded {
        format!("error: {error}")
    } else {
        let words = decoded.unwrap_or_default();
        match words.as_slice() {
        ["clock-status"] => crate::clock::status(&clock.domain),
        ["attach-challenge"] => match observer.sample().and_then(|sample| observer.success_permit(sample)) {
            Ok(permit) => { permit.consume(); format!("ok {}", clock.nonce.iter().map(|b| format!("{b:02x}")).collect::<String>()) }
            Err(_) => "error: clock quarantined; operator restart required".into(),
        },
        ["attach", volume, token, handoff, within @ ..] if within.len() <= 1 => {
            if token.len() > 4096 || handoff.len() != 179 { format!("error: {volume}: invalid bounded token or handoff") }
            else {
                let proof = base64_decode(token).and_then(|token| decode_handoff(handoff).and_then(|handoff| clock.key.verify_handoff(&token, &handoff, &clock.nonce, Purpose::Normal).ok()));
                match (proof, attach_limit(within.first().copied())) {
                    (None, _) => format!("error: {volume}: invalid current-process target handoff"),
                    (_, Err(e)) => format!("error: {volume}: {e}"),
                    (Some(proof), Ok(limit)) => {
                        if proof.claims().volume != *volume || proof.claims().node != runtime.node_name || (proof.claims().first_epoch == 0 && proof.claims().legacy_incarnation == [0; 16]) || (proof.claims().first_epoch != 0 && proof.claims().legacy_incarnation != [0; 16]) {
                            format!("error: {volume}: handoff volume, node or FirstEpoch mismatch")
                        } else if let Some(retry) = runtime.existing_retry(volume, &proof) {
                            match retry {
                                Ok(id) => format!("ok /dev/ublkb{id}"),
                                Err(e) if clock.domain.status().is_healthy() => format!("error: {e}"),
                                Err(_) => "error: clock quarantined; operator restart required".into(),
                            }
                        } else { attach(ctl, runtime, volume, proof, AttachmentAuthority::Normal, limit) }
                    }
                }
            }
        }
        ["attach-operation", volume, operation, token, handoff] =>
            attach_operation(ctl, runtime, clock, volume, operation, None, token, handoff),
        ["attach-init", volume, operation, ticket, token, handoff] =>
            attach_operation(ctl, runtime, clock, volume, operation, Some(ticket), token, handoff),
        ["attachment-status", volume, operation] => runtime.operation_status(volume, operation, Purpose::Normal),
        ["attachment-status-v2", volume, operation] => runtime.operation_status_v2(volume, operation),
        ["initialization-status", volume, operation] => runtime.operation_status(volume, operation, Purpose::Initialization),
        ["detach", volume] => runtime.detach(volume, None),
        ["detach-device", volume, identity @ ..] => match Identity::parse(identity) {
            Some(identity) => runtime.detach(volume, Some(&identity)),
            None => format!("error: {volume}: identity: invalid attachment identity"),
        },
        ["detach-device-v2", volume, identity @ ..] => match flaminio_io::text::IdentityV2::parse(identity) {
            Some(identity) => runtime.detach_v2(volume, &identity),
            None => format!("error: {volume}: identity: invalid attachment identity"),
        },
        ["attach-readonly", volume, b, i, g, f, r, d, key] => match Identity::parse(&[*b, *i, *g, *f, *r, *d]) {
            Some(identity) => attach_readonly(ctl, runtime, volume, &identity, key),
            None => format!("error: {volume}: identity: invalid attachment identity"),
        },
        ["readonly-device-info", volume, rdev] => match Rdev::parse(rdev) {
            Some(rdev) => runtime.readonly_device_info(volume, rdev),
            None => format!("error: {volume}: invalid readonly-device-info arguments"),
        },
        ["detach-readonly", volume, identity @ ..] => match Identity::parse(identity) {
            Some(identity) => runtime.detach_readonly(volume, &identity),
            None => format!("error: {volume}: identity: invalid attachment identity"),
        },
        ["delete", volume] => delete(runtime, volume),
        ["status"] => runtime.status(None),
        ["status", volume] => runtime.status(Some(volume)),
        ["device-info", volume] => runtime.device_info(volume),
        ["device-info-v2", volume] => runtime.device_info_v2(volume),
        ["list"] => runtime.list(),
        ["copies", volume @ ..] if volume.len() <= 1 => copies(runtime, volume.first().copied(), COPIES_BYTES),
        ["maintenance"] => runtime.maintenance_status(),
        ["maintenance", "end", volume] => runtime.maintenance_end(volume),
        ["scrub", "start"] => scrub(runtime, |reply| Input::ScrubStart { reply }, SCRUB_LIMIT),
        ["scrub", "stop"] => scrub(runtime, |reply| Input::ScrubStop { reply }, SCRUB_LIMIT),
        ["scrub", "status"] => scrub_status(runtime, SCRUB_LIMIT, STATUS_BYTES),
        #[cfg(feature = "lab-tools")]
        ["fixture", rest @ ..] => fixture(runtime, rest, SCRUB_LIMIT),
        [command, volume, ..] if ["attach", "detach", "detach-device", "detach-device-v2", "delete", "status", "copies", "device-info", "device-info-v2", "attach-readonly", "readonly-device-info", "detach-readonly"].contains(command) => format!("error: {volume}: invalid {command} arguments"),
        _ => "error: usage: attach VOLUME TOKEN HANDOFF [MS] | detach VOLUME | detach-device VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ | detach-device-v2 VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH LID MAJ:MIN DISKSEQ | delete VOLUME | status [VOLUME] | device-info VOLUME | device-info-v2 VOLUME | list | copies [VOLUME] | maintenance [end VOLUME] | scrub start|stop|status | clock-status | attach-challenge | attach-operation VOLUME OP REPLICA_TOKEN HANDOFF | attachment-status VOLUME OP | attachment-status-v2 VOLUME OP | attach-init VOLUME OP INITIALIZER_TICKET REPLICA_TOKEN HANDOFF | initialization-status VOLUME OP | attach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ KEY | readonly-device-info VOLUME MAJ:MIN | detach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ".into(),
    }
    };
    // The local profile's cap includes the newline. Valid replies are much shorter;
    // only a malformed argument or an arbitrarily long backend error can reach this bound.
    let v2 = words.first().is_some_and(|word| word.ends_with("-v2"));
    let cap = match words.first() {
        Some(&"copies") => COPIES_BYTES + 3,
        Some(&"scrub") => STATUS_BYTES + 3,
        _ if v2 => 1023,
        _ => 4095,
    };
    if answer.len() > cap {
        let mut end = cap;
        while !answer.is_char_boundary(end) {
            end -= 1;
        }
        answer.truncate(end);
    }
    let mut conn = conn;
    let _ = writeln!(conn, "{answer}");
}

fn decode_handoff(text: &str) -> Option<Vec<u8>> {
    if text.len() != 179
        || !text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
    {
        return None;
    }
    let standard = text.replace('-', "+").replace('_', "/");
    // 134 bytes leave four significant bits in the final base64 digit.
    let last = *standard.as_bytes().last()?;
    let digit = match last {
        b'A'..=b'Z' => last - b'A',
        b'a'..=b'z' => last - b'a' + 26,
        b'0'..=b'9' => last - b'0' + 52,
        b'+' => 62,
        b'/' => 63,
        _ => return None,
    };
    if digit & 3 != 0 {
        return None;
    }
    let bytes = base64_decode(&standard)?;
    (bytes.len() == flaminio_net::handoff::LEN).then_some(bytes)
}

#[allow(clippy::too_many_arguments)]
fn attach_operation(
    ctl: &mpsc::Sender<Control>,
    runtime: &Arc<Runtime>,
    clock: &ClockControl,
    volume: &str,
    operation: &str,
    ticket: Option<&str>,
    token: &str,
    handoff: &str,
) -> String {
    let credentials = || {
        let token = flaminio_io::text::decode_base64url(token)?;
        let handoff = flaminio_io::text::decode_base64url(handoff)?;
        let authority = match ticket {
            Some(ticket) => AttachmentAuthority::Initialization(
                clock
                    .key
                    .verify_initialization(&flaminio_io::text::decode_base64url(ticket)?)
                    .ok()?,
            ),
            None => AttachmentAuthority::Operation(operation.into()),
        };
        let proof = clock
            .key
            .verify_handoff(&token, &handoff, &clock.nonce, authority.purpose())
            .ok()?;
        if authority.operation() != Some(operation)
            || !authority.matches_proof(&proof)
            || !proof.matches_target(volume, &runtime.node_name, proof.claims().epoch)
        {
            return None;
        }
        Some((proof, authority))
    };
    let Some((proof, authority)) = credentials() else {
        return "error: invalid current-process operation credentials".into();
    };
    if ticket.is_some() && proof.claims().first_epoch == 0 {
        return format!(
            "error: {volume}: FirstEpoch 0 cannot start a fresh filesystem initialization"
        );
    }
    if let Some(retry) = runtime.existing_authorized_retry(volume, &proof, &authority) {
        return match retry {
            Ok(id) => format!("ok /dev/ublkb{id}"),
            Err(error) if clock.domain.status().is_healthy() => format!("error: {error}"),
            Err(_) => "error: clock quarantined; operator restart required".into(),
        };
    }
    attach(ctl, runtime, volume, proof, authority, ATTACH_LIMIT)
}

fn attach(
    ctl: &mpsc::Sender<Control>,
    runtime: &Arc<Runtime>,
    volume: &str,
    proof: VerifiedHandoff,
    authority: AttachmentAuthority,
    limit: Duration,
) -> String {
    let deadline = Instant::now() + limit;
    let reservation = match runtime.reserve_within(volume, proof, authority, limit) {
        Ok(reservation) => reservation,
        Err(e) => return format!("error: {e}"),
    };
    let (reply, answer) = mpsc::channel();
    if ctl
        .send(Control::Attach {
            reservation,
            reply,
            deadline,
        })
        .is_err()
    {
        return format!("error: {volume}: the node is shutting down");
    }
    (runtime.wake)();
    match answer.recv_timeout(deadline.saturating_duration_since(Instant::now())) {
        Ok(a) => a,
        // The request carries this deadline. Not begun yet, it never will be; begun, its steps
        // have ended by now, but starting the device, which is not bounded, may still bring
        // the device up (docs/issues/6, S2).
        Err(mpsc::RecvTimeoutError::Timeout) => {
            format!("error: {volume}: no answer within {}", seconds(limit))
        }
        Err(mpsc::RecvTimeoutError::Disconnected) => {
            format!("error: {volume}: the node dropped the attach without an answer (see its log)")
        }
    }
}

/// `attach-readonly`: the key's running read-only device, or a new one served over the live
/// attachment `identity` names. Nothing here reserves, attaches or marks an epoch.
fn attach_readonly(
    ctl: &mpsc::Sender<Control>,
    runtime: &Arc<Runtime>,
    volume: &str,
    identity: &Identity,
    key: &str,
) -> String {
    let (frontend, size) = match runtime.reserve_readonly(volume, identity, key) {
        Ok(ReadonlyStart::Running(id)) => return format!("ok /dev/ublkb{id}"),
        Ok(ReadonlyStart::New { frontend, size }) => (frontend, size),
        Err(e) => return format!("error: {e}"),
    };
    let (reply, answer) = mpsc::channel();
    if ctl
        .send(Control::AttachReadonly {
            frontend: frontend.clone(),
            size,
            reply,
            deadline: Instant::now() + READONLY_LIMIT,
        })
        .is_err()
    {
        runtime.remove_readonly(&frontend);
        return format!("error: {volume}: the node is shutting down");
    }
    match answer.recv_timeout(READONLY_LIMIT) {
        Ok(a) => a,
        // The device may still come up; a retry with the same key finds it.
        Err(mpsc::RecvTimeoutError::Timeout) => {
            format!(
                "error: {volume}: no answer within {}",
                seconds(READONLY_LIMIT)
            )
        }
        Err(mpsc::RecvTimeoutError::Disconnected) => format!(
            "error: {volume}: the node dropped the read-only device without an answer (see its log)"
        ),
    }
}

/// The limit on an attach: `ATTACH_LIMIT`, or less if the caller says it waits less (its
/// time left, in milliseconds), so that its answer reaches the caller (docs/issues/6).
fn attach_limit(within: Option<&str>) -> Result<Duration, String> {
    match within {
        None => Ok(ATTACH_LIMIT),
        Some(ms) => ms
            .parse()
            .map(|ms| Duration::from_millis(ms).min(ATTACH_LIMIT))
            .map_err(|_| format!("the time limit {ms:?} is not a number of milliseconds")),
    }
}

/// A limit as the socket's errors name it: seconds, with at most one decimal.
pub(crate) fn seconds(d: Duration) -> String {
    let tenths = (d.as_millis() + 50) / 100;
    match tenths % 10 {
        0 => format!("{} s", tenths / 10),
        t => format!("{}.{t} s", tenths / 10),
    }
}

/// Deletes this node's replicas of a volume deleted from the metadata service.
fn delete(runtime: &Runtime, volume: &str) -> String {
    let (reply, answer) = mpsc::channel();
    if let Err(why) = runtime.delete(volume, reply) {
        return format!("error: {volume}: {why}");
    }
    match answer.recv_timeout(DELETE_LIMIT) {
        Ok(Ok(n)) => format!("ok {n} replicas deleted"),
        Ok(Err(e)) => format!("error: {volume}: {e}"),
        Err(_) => format!(
            "error: {volume}: no answer within {}",
            seconds(DELETE_LIMIT)
        ),
    }
}

/// The chunk copies here, in at most `max` bytes: a list cut short would pass for a whole one.
fn copies(runtime: &Runtime, volume: Option<&str>, max: usize) -> String {
    let (reply, answer) = mpsc::channel();
    runtime.send(Input::ListCopies {
        volume: volume.map(Into::into),
        reply,
    });
    let copies = match answer.recv_timeout(COPIES_LIMIT) {
        Ok(copies) => copies,
        Err(_) => return format!("error: no answer within {}", seconds(COPIES_LIMIT)),
    };
    let mut line = String::from("ok");
    for c in copies {
        line += &format!(" {}:{}:{}", c.volume, c.index, c.fence);
        if line.len() > max + 2 {
            return format!("error: the copies take over {max} bytes: name a volume");
        }
    }
    line
}

/// Sends the engine a request about the scrub and waits for its answer.
fn ask_scrub<T>(
    runtime: &Runtime,
    input: impl FnOnce(mpsc::Sender<T>) -> Input,
    limit: Duration,
) -> Result<T, String> {
    let (reply, answer) = mpsc::channel();
    runtime.send(input(reply));
    answer
        .recv_timeout(limit)
        .map_err(|_| format!("error: no answer within {}", seconds(limit)))
}

/// `scrub start` and `scrub stop`.
fn scrub(
    runtime: &Runtime,
    input: impl FnOnce(mpsc::Sender<ScrubAnswer>) -> Input,
    limit: Duration,
) -> String {
    match ask_scrub(runtime, input, limit) {
        Ok(ScrubAnswer::Started(pass)) => format!("ok started {pass}"),
        Ok(ScrubAnswer::AlreadyRunning(pass)) => format!("ok already-running {pass}"),
        Ok(ScrubAnswer::Stopping(pass)) => format!("ok stopping {pass}"),
        Ok(ScrubAnswer::Idle) => "ok idle".into(),
        Ok(ScrubAnswer::Unavailable) => "error: scrub unavailable".into(),
        Err(e) => e,
    }
}

/// `scrub status`, in at most `max` bytes of JSON: cut short, it would not be JSON.
fn scrub_status(runtime: &Runtime, limit: Duration, max: usize) -> String {
    let status = match ask_scrub(runtime, |reply| Input::ScrubStatus { reply }, limit) {
        Ok(status) => status,
        Err(e) => return e,
    };
    match status_json(&status, runtime.instance, Instant::now(), SystemTime::now()) {
        Ok(json) if json.len() <= max => format!("ok {json}"),
        Ok(_) => format!("error: the status takes over {max} bytes"),
        Err(e) => format!("error: status: {e}"),
    }
}

/// The lab's corruption fixture: one lease on a stored block, whose cluster is not reused
/// meanwhile. Under a quarantined clock, `pin` alone is refused.
///
/// ```text
/// fixture status                  ->  ok none | ok LEASE
/// fixture pin VOLUME CHUNK BLOCK  ->  ok LEASE DISK-UUID VOLUME-ID OFFSET   (or: error ...)
/// fixture check LEASE             ->  ok unchanged | ok changed | error: no such lease
/// fixture release LEASE           ->  the same, and the lease ends
/// ```
#[cfg(feature = "lab-tools")]
fn fixture(runtime: &Runtime, words: &[&str], limit: Duration) -> String {
    use flaminio_io::text::{decimal_u64, parse_lease};
    use flaminio_node::fixture::{FixtureAnswer, FixtureAsk};
    let ask = match words {
        ["status"] => Some(FixtureAsk::Status),
        ["pin", volume, chunk, block] => {
            decimal_u64(chunk)
                .zip(decimal_u64(block))
                .map(|(chunk, block)| FixtureAsk::Pin {
                    volume: volume.to_string(),
                    chunk,
                    block,
                })
        }
        [command, lease] => match parse_lease(lease) {
            // Of a process before this one: its number may be that of a lease held now.
            Some((instance, _)) if instance != runtime.instance => {
                return "error: no such lease".into();
            }
            Some((_, id)) if *command == "check" => Some(FixtureAsk::Check(id)),
            Some((_, id)) if *command == "release" => Some(FixtureAsk::Release(id)),
            _ => None,
        },
        _ => None,
    };
    // `decode_control` lets no such line through.
    let Some(ask) = ask else {
        return "error: invalid command arguments".into();
    };
    let lease = |id: u64| format!("{:016x}-{id}", runtime.instance);
    match ask_scrub(runtime, |reply| Input::Fixture { ask, reply }, limit) {
        Ok(Ok(FixtureAnswer::Held(None))) => "ok none".into(),
        Ok(Ok(FixtureAnswer::Held(Some(id)))) => format!("ok {}", lease(id)),
        Ok(Ok(FixtureAnswer::Pinned {
            lease: id,
            disk,
            volume,
            offset,
        })) => format!("ok {} {disk} {volume} {offset}", lease(id)),
        Ok(Ok(FixtureAnswer::Changed(false))) => "ok unchanged".into(),
        Ok(Ok(FixtureAnswer::Changed(true))) => "ok changed".into(),
        Ok(Err(why)) => format!("error: {why}"),
        Err(e) => e,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use flaminio_node::replica::ChunkCopy;
    use std::sync::atomic::Ordering;
    type Wake = Arc<dyn Fn() + Send + Sync>;

    fn runtime(domain: Arc<ClockDomain>, sender: mpsc::Sender<Input>, wake: Wake) -> Arc<Runtime> {
        Runtime::new(
            domain,
            sender,
            wake,
            "01234567-89ab-cdef-0123-456789abcdef".into(),
            1,
            "fl-a".into(),
            8,
            Default::default(),
            0,
        )
    }

    #[test]
    fn malformed_handoff_socket_commands_refuse_before_dispatch() {
        use crate::test_support::{Clock, NONCE, b64, credentials, signer, token_key};
        use flaminio_node::clock::ClockQualification;
        use std::sync::atomic::AtomicUsize;
        let (token, handoff) = credentials("v", "fl-a", 5, 1, &NONCE);
        let encoded_token = b64(&token);
        let rawurl = |bytes: &[u8]| {
            b64(bytes)
                .trim_end_matches('=')
                .replace('+', "-")
                .replace('/', "_")
        };
        let encoded_handoff = rawurl(&handoff);
        let mut noncanonical = encoded_handoff.as_bytes().to_vec();
        let alphabet = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
        let last = noncanonical.last_mut().unwrap();
        let digit = alphabet.iter().position(|b| b == last).unwrap();
        assert_eq!(digit & 3, 0);
        *last = alphabet[digit + 1]; // same decoded bytes, forbidden unused bits
        let noncanonical = String::from_utf8(noncanonical).unwrap();
        let mut unknown = handoff[..70].to_vec();
        unknown[4] = 2;
        unknown.extend_from_slice(signer().sign(&unknown).as_ref());
        let mut lines = vec![
            "attach".into(),
            "attach v".into(),
            format!("attach v {encoded_token}"),
            format!("attach v {} {encoded_handoff}", "A".repeat(4097)),
            format!("attach v {encoded_token} {}", "A".repeat(180)),
            format!("attach v {encoded_token} {}", "!".repeat(179)),
            format!("attach v {encoded_token} {encoded_handoff}="),
            format!("attach v {encoded_token} {noncanonical} 1"),
            format!("attach v {encoded_token} {}", rawurl(&unknown)),
            format!("attach v {encoded_token} {encoded_handoff} 1 extra"),
        ];
        let mut bad_token = token.clone();
        *bad_token.last_mut().unwrap() ^= 1;
        let mut bad_handoff = handoff.clone();
        *bad_handoff.last_mut().unwrap() ^= 1;
        lines.push(format!("attach v {} {encoded_handoff}", b64(&bad_token)));
        lines.push(format!("attach v {encoded_token} {}", rawurl(&bad_handoff)));
        for (volume, node, first, nonce) in [
            ("w", "fl-a", 1, NONCE),
            ("v", "fl-b", 1, NONCE),
            ("v", "fl-a", 0, NONCE),
            ("v", "fl-a", 1, [84; 32]),
        ] {
            let (token, handoff) = credentials(volume, node, 5, first, &nonce);
            lines.push(format!("attach v {} {}", b64(&token), rawurl(&handoff)));
        }
        let vectors: serde_json::Value = serde_json::from_str(include_str!(
            "../../../../control/csi/testdata/control-text-vectors.json"
        ))
        .unwrap();
        for case in vectors["ids"].as_array().unwrap() {
            let volume = case["value"].as_str().unwrap();
            // A newline terminates the first protocol command rather than belonging to a name.
            if case["valid"] == false && !volume.contains('\n') && !volume.is_empty() {
                for command in ["detach", "delete", "status", "device-info"] {
                    lines.push(format!("{command} {volume}"));
                }
                lines.push(format!("attach {volume} {encoded_token} {encoded_handoff}"));
                lines.push(format!(
                    "detach-device {volume} 12345678-1234-1234-1234-123456789abc 1 2 3 259:1 4"
                ));
            }
        }
        for case in vectors["lifetimes"].as_array().unwrap() {
            if case["valid"] == false {
                let words: Vec<_> = case["words"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|w| w.as_str().unwrap())
                    .collect();
                lines.push(format!("detach-device v {}", words.join(" ")));
            }
        }
        for command in [
            "detach v extra",
            "delete v extra",
            "status v extra",
            "device-info v extra",
            "detach-device v",
            "list extra",
        ] {
            lines.push(command.into());
        }
        let domain = Arc::new(
            ClockDomain::new(
                Arc::new(Clock::default()),
                ClockQualification::new(1, 1, 1000).unwrap(),
            )
            .unwrap(),
        );
        let clock = ClockControl {
            domain,
            nonce: NONCE,
            key: token_key(),
        };
        for (case, line) in lines.iter().enumerate() {
            let (ctl, requests) = mpsc::channel();
            let (engine, inputs) = mpsc::channel();
            let wakes = Arc::new(AtomicUsize::new(0));
            let count = wakes.clone();
            let wake: Wake = Arc::new(move || {
                count.fetch_add(1, Ordering::SeqCst);
            });
            let runtime = runtime(clock.domain.clone(), engine, wake);
            let (mut client, server) = UnixStream::pair().unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(1)))
                .unwrap();
            writeln!(client, "{line}").unwrap();
            serve(server, &ctl, &runtime, &clock);
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            assert!(answer.starts_with("error:"), "case {case}: {answer}");
            assert!(
                requests.try_recv().is_err(),
                "case {case}: attach dispatched"
            );
            assert!(inputs.try_recv().is_err(), "case {case}: engine mutated");
            assert_eq!(
                wakes.load(Ordering::SeqCst),
                0,
                "case {case}: engine awakened"
            );
            assert!(runtime.registry.lock().unwrap().entries.is_empty());
        }
    }

    #[test]
    fn operation_socket_rejects_malformed_and_mismatched_credentials_without_effects_or_secret_echo()
     {
        use crate::test_support::{
            Clock, NONCE, OP, OTHER_OP, credentials, initialization_credentials, proof, rawurl,
            token_key,
        };
        use flaminio_node::clock::ClockQualification;
        use std::sync::atomic::AtomicUsize;
        let (ticket, token, handoff) = initialization_credentials("v", "fl-a", 5, 1, OP, &NONCE);
        let (_, normal_handoff) = credentials("v", "fl-a", 5, 1, &NONCE);
        let valid_init = format!(
            "attach-init v {OP} {} {} {}",
            rawurl(&ticket),
            rawurl(&token),
            rawurl(&handoff)
        );
        let valid_normal = format!(
            "attach-operation v {OP} {} {}",
            rawurl(&token),
            rawurl(&normal_handoff)
        );
        let mut lines = vec![];
        for line in [&valid_init, &valid_normal] {
            let words: Vec<_> = line.split(' ').collect();
            for cut in 1..words.len() {
                lines.push(words[..cut].join(" "));
            }
            lines.push(format!("{line} 1"));
            for index in 1..words.len() {
                for bad in [
                    "CREDENTIALSENTINEL".to_owned(),
                    "A".repeat(4097),
                    "AB".into(),
                    "AA=".into(),
                    "AA+".into(),
                    "AA/".into(),
                ] {
                    let mut changed = words.iter().map(|s| s.to_string()).collect::<Vec<_>>();
                    changed[index] = bad;
                    lines.push(changed.join(" "));
                }
            }
        }
        lines.push(valid_init.replace(OP, OTHER_OP));
        lines.push(format!(
            "attach-init v {OP} {} {} {}",
            rawurl(&ticket),
            rawurl(&token),
            rawurl(&normal_handoff)
        ));
        lines.push(format!(
            "attach-operation v {OP} {} {}",
            rawurl(&token),
            rawurl(&handoff)
        ));
        lines.push(format!(
            "attach-operation v {OP} {} {}",
            rawurl(&ticket),
            rawurl(&normal_handoff)
        ));
        for position in 0..3 {
            let mut raw = [ticket.clone(), token.clone(), handoff.clone()];
            *raw[position].last_mut().unwrap() ^= 1;
            lines.push(format!(
                "attach-init v {OP} {} {} {}",
                rawurl(&raw[0]),
                rawurl(&raw[1]),
                rawurl(&raw[2])
            ));
        }
        for (volume, node, first, operation, nonce) in [
            ("w", "fl-a", 1, OP, NONCE),
            ("v", "fl-b", 1, OP, NONCE),
            ("v", "fl-a", 2, OP, NONCE),
            ("v", "fl-a", 1, OTHER_OP, NONCE),
            ("v", "fl-a", 1, OP, [84; 32]),
        ] {
            let (t, c, h) = initialization_credentials(volume, node, 5, first, operation, &nonce);
            // FirstEpoch2 by itself is valid; pair its ticket with the original FirstEpoch1 FLCT.
            let c = if first == 2 { token.clone() } else { c };
            lines.push(format!(
                "attach-init v {OP} {} {} {}",
                rawurl(&t),
                rawurl(&c),
                rawurl(&h)
            ));
        }
        for command in ["attachment-status", "initialization-status"] {
            lines.extend([
                format!("{command} v {OP} extra"),
                format!("{command} v {}", OP.to_uppercase()),
                format!("{command} /v {OP}"),
            ]);
        }
        for (case, line) in lines.iter().enumerate() {
            let clock = ClockControl {
                domain: Arc::new(
                    ClockDomain::new(
                        Arc::new(Clock::default()),
                        ClockQualification::new(1, 1, 1000).unwrap(),
                    )
                    .unwrap(),
                ),
                nonce: NONCE,
                key: token_key(),
            };
            let (ctl, requests) = mpsc::channel();
            let (engine, inputs) = mpsc::channel();
            let wakes = Arc::new(AtomicUsize::new(0));
            let count = wakes.clone();
            let runtime = runtime(
                clock.domain.clone(),
                engine,
                Arc::new(move || {
                    count.fetch_add(1, Ordering::SeqCst);
                }),
            );
            let (mut client, server) = UnixStream::pair().unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            writeln!(client, "{line}").unwrap();
            serve(server, &ctl, &runtime, &clock);
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            assert!(answer.starts_with("error:"), "case{case}: {answer}");
            for secret in [
                rawurl(&ticket),
                rawurl(&token),
                rawurl(&handoff),
                "CREDENTIALSENTINEL".into(),
            ] {
                assert!(!answer.contains(&secret), "case{case}: credential leaked");
            }
            assert!(
                requests.try_recv().is_err() && inputs.try_recv().is_err(),
                "case{case}: dispatched"
            );
            assert_eq!(wakes.load(Ordering::SeqCst), 0);
            assert!(runtime.registry.lock().unwrap().entries.is_empty());
            assert!(runtime.registry.lock().unwrap().marks.is_empty());
            assert_eq!(*runtime.next_id.lock().unwrap(), 0);
            let reservation = runtime.reserve("v", proof("v", 5, &NONCE)).unwrap();
            assert_eq!(
                reservation.entry.generation, 1,
                "case{case}: burned generation"
            );
        }
    }

    #[test]
    fn attach_readonly_and_detach_readonly_malformed_lines_refuse_before_any_effect() {
        use crate::test_support::{Clock, NONCE, token_key};
        use flaminio_node::clock::ClockQualification;
        use std::sync::atomic::AtomicUsize;
        const IDENTITY: &str = "01234567-89ab-cdef-0123-456789abcdef 1 1 1 259:83 12";
        const KEY: &str = "0123456789abcdef0123456789abcdef";
        const SENTINEL: &str = "READONLYKEYSENTINEL";
        let vectors: serde_json::Value = serde_json::from_str(include_str!(
            "../../../../control/csi/testdata/control-text-vectors.json"
        ))
        .unwrap();
        let mut lines: Vec<String> = vec![];
        for case in vectors["readonly_commands"].as_array().unwrap() {
            if case["valid"] == false {
                lines.push(case["value"].as_str().unwrap().trim_end().into());
            }
        }
        for case in vectors["readonly_keys"].as_array().unwrap() {
            let key = case["value"].as_str().unwrap();
            if case["valid"] == false && !key.is_empty() && !key.contains(' ') {
                lines.push(format!("attach-readonly v {IDENTITY} {key}"));
            }
        }
        for case in vectors["ids"].as_array().unwrap() {
            let volume = case["value"].as_str().unwrap();
            if case["valid"] == false && !volume.contains('\n') && !volume.is_empty() {
                lines.push(format!("attach-readonly {volume} {IDENTITY} {KEY}"));
                lines.push(format!("readonly-device-info {volume} 259:83"));
                lines.push(format!("detach-readonly {volume} {IDENTITY}"));
            }
        }
        for case in vectors["lifetimes"].as_array().unwrap() {
            if case["valid"] == false {
                let words: Vec<_> = case["words"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|w| w.as_str().unwrap())
                    .collect();
                lines.push(format!("attach-readonly v {} {KEY}", words.join(" ")));
                lines.push(format!("detach-readonly v {}", words.join(" ")));
            }
        }
        lines.extend([
            "attach-readonly".into(),
            "attach-readonly v".into(),
            format!("attach-readonly v {IDENTITY} {SENTINEL}"),
            format!("attach-readonly v {IDENTITY} {SENTINEL} {KEY}"),
            format!("attach-readonly v {SENTINEL} {IDENTITY} {KEY}"),
            "readonly-device-info v -1:3".into(),
            format!("readonly-device-info v {SENTINEL}"),
            "detach-readonly v".into(),
            format!("detach-readonly v {IDENTITY} {SENTINEL}"),
        ]);
        // Well-formed lines with no live attachment: refused or answered, still no effect.
        let answered = [
            (
                format!("attach-readonly v {IDENTITY} {KEY}"),
                "error: v: no writable attachment to serve read-only",
            ),
            ("readonly-device-info v 259:83".into(), "ok none"),
            (format!("detach-readonly v {IDENTITY}"), "ok absent"),
        ];
        let clock = ClockControl {
            domain: Arc::new(
                ClockDomain::new(
                    Arc::new(Clock::default()),
                    ClockQualification::new(1, 1, 1000).unwrap(),
                )
                .unwrap(),
            ),
            nonce: NONCE,
            key: token_key(),
        };
        let cases = lines
            .iter()
            .map(|line| (line.clone(), None))
            .chain(answered.iter().map(|(l, a)| (l.clone(), Some(*a))));
        for (case, (line, expected)) in cases.enumerate() {
            let (ctl, requests) = mpsc::channel();
            let (engine, inputs) = mpsc::channel();
            let wakes = Arc::new(AtomicUsize::new(0));
            let count = wakes.clone();
            let runtime = runtime(
                clock.domain.clone(),
                engine,
                Arc::new(move || {
                    count.fetch_add(1, Ordering::SeqCst);
                }),
            );
            let (mut client, server) = UnixStream::pair().unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            writeln!(client, "{line}").unwrap();
            serve(server, &ctl, &runtime, &clock);
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            let answer = answer.trim_end();
            match expected {
                Some(expected) => assert_eq!(answer, expected, "case {case}"),
                None => assert!(answer.starts_with("error:"), "case {case}: {answer}"),
            }
            assert!(!answer.contains(SENTINEL), "case {case}: operand echoed");
            assert!(!answer.contains(KEY), "case {case}: key echoed");
            assert!(requests.try_recv().is_err(), "case {case}: dispatched");
            assert!(inputs.try_recv().is_err(), "case {case}: engine mutated");
            assert_eq!(
                wakes.load(Ordering::SeqCst),
                0,
                "case {case}: engine awakened"
            );
            let registry = runtime.registry.lock().unwrap();
            assert!(registry.entries.is_empty() && registry.readonly.is_empty());
            drop(registry);
            assert_eq!(*runtime.next_id.lock().unwrap(), 0, "case {case}: id taken");
            let reservation = runtime
                .reserve("v", crate::test_support::proof("v", 5, &NONCE))
                .unwrap();
            assert_eq!(reservation.entry.generation, 1, "case {case}: generation");
        }
    }

    fn proof() -> VerifiedHandoff {
        fn hex(s: &str) -> Vec<u8> {
            s.as_bytes()
                .chunks_exact(2)
                .map(|b| u8::from_str_radix(std::str::from_utf8(b).unwrap(), 16).unwrap())
                .collect()
        }
        let key = TokenKey::from_raw(&hex(
            "f80cccdce4ae1c07ae208a2adf99a310ae4207e0306fa0236110b06827bbb8d0 ".trim(),
        ))
        .unwrap();
        key.verify_handoff(&hex("464c43540200017600000000000000070004666c2d6100000000000000000000000000000001e8a6fbb12562c66dbedd45c0b6381850b830a84206caae91f956af865481a307cab6d64e665cd3f89f4f9cbed328c028fb21c97ed3e5d91b111ee60a147ed701"), &hex("464c43480101535353535353535353535353535353535353535353535353535353535353535341b30ce88401383246cdf81d88bbce4c9783641c1ccd4fad99dbc536addd2d4ff04803810d0dca256f98003af248a1d4df145b68970cd403a336ce4746acf1bb3477bba1bca30625ca7ba0ec4d336ff3b83fecda13eca8851aa05eaf6900000e"), &[83;32], Purpose::Normal).unwrap()
    }

    #[test]
    fn an_attach_without_an_answer_times_out_at_its_deadline() {
        let (ctl, requests) = mpsc::channel();
        let wake: Wake = Arc::new(|| {});
        let domain = Arc::new(
            ClockDomain::new(
                Arc::new(crate::test_support::Clock::default()),
                flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
            )
            .unwrap(),
        );
        let (tx, _rx) = mpsc::channel();
        let runtime = runtime(domain, tx, wake);
        let sent = Instant::now();
        let answer = attach(
            &ctl,
            &runtime,
            "v",
            proof(),
            AttachmentAuthority::Normal,
            Duration::from_millis(100),
        );
        assert_eq!(answer, "error: v: no answer within 0.1 s");
        // The request carries the caller's deadline, passed now: the node will skip it.
        let Ok(Control::Attach { deadline, .. }) = requests.try_recv() else {
            panic!("no request sent");
        };
        assert!(deadline >= sent + Duration::from_millis(100));
        assert!(deadline <= Instant::now());
    }

    #[test]
    fn an_attach_takes_the_callers_shorter_limit() {
        assert_eq!(attach_limit(None), Ok(ATTACH_LIMIT));
        assert_eq!(attach_limit(Some("20000")), Ok(Duration::from_secs(20)));
        assert_eq!(attach_limit(Some("999999")), Ok(ATTACH_LIMIT));
        assert!(attach_limit(Some("soon")).is_err());
    }

    #[test]
    fn an_attach_dropped_without_an_answer_says_so() {
        let (ctl, requests) = mpsc::channel();
        let wake: Wake = Arc::new(|| {});
        // The node takes the request and drops its reply channel, as a panicking attach does.
        let node = thread::spawn(move || drop(requests.recv()));
        let domain = Arc::new(
            ClockDomain::new(
                Arc::new(crate::test_support::Clock::default()),
                flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
            )
            .unwrap(),
        );
        let (tx, _rx) = mpsc::channel();
        let runtime = runtime(domain, tx, wake);
        let answer = attach(
            &ctl,
            &runtime,
            "v",
            proof(),
            AttachmentAuthority::Normal,
            Duration::from_secs(5),
        );
        node.join().unwrap();
        assert!(answer.contains("dropped the attach"), "{answer}");
    }

    /// `line` on the socket, with an engine that holds `held`. The volumes that it was asked for.
    fn ask_copies(line: &str, held: Vec<ChunkCopy>) -> (String, Vec<Option<String>>) {
        use crate::test_support::{Clock, NONCE, token_key};
        let domain = ClockDomain::new(
            Arc::new(Clock::default()),
            flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
        );
        let clock = ClockControl {
            domain: Arc::new(domain.unwrap()),
            nonce: NONCE,
            key: token_key(),
        };
        let (engine, inputs) = mpsc::channel();
        let runtime = runtime(clock.domain.clone(), engine, Arc::new(|| {}));
        let node = thread::spawn(move || {
            let mut asked = Vec::new();
            while let Ok(input) = inputs.recv() {
                if let Input::ListCopies { volume, reply } = input {
                    asked.push(volume);
                    reply.send(held.clone()).unwrap();
                }
            }
            asked
        });
        let (mut client, server) = UnixStream::pair().unwrap();
        writeln!(client, "{line}").unwrap();
        let reader = thread::spawn(move || {
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            answer.trim_end().to_string()
        });
        let (ctl, _requests) = mpsc::channel();
        serve(server, &ctl, &runtime, &clock);
        drop(runtime);
        (reader.join().unwrap(), node.join().unwrap())
    }

    #[test]
    fn copies_formats_chunks_and_fences() {
        let volume = flaminio_node::volume_uuid("v");
        let held = |chunks: u64, fence| -> Vec<_> {
            (0..chunks)
                .map(|index| ChunkCopy {
                    volume,
                    index,
                    fence,
                })
                .collect()
        };
        let every = ask_copies("copies", held(2, 7));
        assert_eq!(every.0, format!("ok {volume}:0:7 {volume}:1:7"));
        assert_eq!(every.1, [None]);
        let one = ask_copies("copies v", Vec::new());
        assert_eq!(one, ("ok".into(), vec![Some("v".into())]));
        // The largest volume's list is whole; a longer one is refused, not cut.
        let most = flaminio_repl::geometry::MAX_CHUNKS;
        let (list, _) = ask_copies("copies v", held(most, u64::MAX));
        assert!(list.ends_with(&format!("{volume}:{}:{}", most - 1, u64::MAX)));
        let (over, _) = ask_copies("copies", held(most + 9000, u64::MAX));
        assert!(over.starts_with("error: the copies take over"), "{over}");
    }

    #[test]
    fn copies_refuses_a_bad_volume_id() {
        for line in ["copies ../v", "copies -v", "copies v w"] {
            let (answer, asked) = ask_copies(line, Vec::new());
            assert!(answer.starts_with("error: "), "{line}: {answer}");
            assert!(asked.is_empty(), "{line}: reached the engine");
        }
        let long = format!("copies {}", "v".repeat(129));
        assert!(ask_copies(&long, Vec::new()).0.starts_with("error: "));
    }

    /// `line` on the socket of a node whose engine answers with `engine`.
    fn ask_scrub_line(
        line: &str,
        engine: impl Fn(Input) + Send + 'static,
    ) -> (String, Vec<&'static str>) {
        use crate::test_support::{Clock, NONCE, token_key};
        let domain = ClockDomain::new(
            Arc::new(Clock::default()),
            flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
        );
        let clock = ClockControl {
            domain: Arc::new(domain.unwrap()),
            nonce: NONCE,
            key: token_key(),
        };
        let (inputs, requests) = mpsc::channel();
        let runtime = runtime(clock.domain.clone(), inputs, Arc::new(|| {}));
        let node = thread::spawn(move || {
            let mut asked = Vec::new();
            for input in requests {
                asked.push(match input {
                    Input::ScrubStart { .. } => "start",
                    Input::ScrubStop { .. } => "stop",
                    Input::ScrubStatus { .. } => "status",
                    #[cfg(feature = "lab-tools")]
                    Input::Fixture { .. } => "fixture",
                    _ => "other",
                });
                engine(input);
            }
            asked
        });
        let (mut client, server) = UnixStream::pair().unwrap();
        writeln!(client, "{line}").unwrap();
        let reader = thread::spawn(move || {
            let mut answer = String::new();
            BufReader::new(client).read_line(&mut answer).unwrap();
            answer.strip_suffix('\n').unwrap().to_string()
        });
        let (ctl, _requests) = mpsc::channel();
        serve(server, &ctl, &runtime, &clock);
        drop(runtime);
        (reader.join().unwrap(), node.join().unwrap())
    }

    #[test]
    fn scrub_answers_are_exact() {
        for (answer, expected) in [
            (ScrubAnswer::Started(3), "ok started 3"),
            (ScrubAnswer::AlreadyRunning(3), "ok already-running 3"),
            (ScrubAnswer::Stopping(3), "ok stopping 3"),
            (ScrubAnswer::Idle, "ok idle"),
            (ScrubAnswer::Unavailable, "error: scrub unavailable"),
        ] {
            for word in ["start", "stop"] {
                let engine = move |input| match input {
                    Input::ScrubStart { reply } | Input::ScrubStop { reply } => {
                        reply.send(answer).unwrap();
                    }
                    _ => {}
                };
                let got = ask_scrub_line(&format!("scrub {word}"), engine);
                assert_eq!(got, (expected.to_string(), vec![word]));
            }
        }
    }

    #[test]
    fn malformed_scrub_lines_reach_no_engine() {
        for line in [
            "scrub",
            "scrub start 1",
            "scrub stop v",
            "scrub status v",
            "scrub begin",
            "scrub Status",
            "fixture",
            "fixture status 1",
            "fixture pin scrub-1-0123abcd 0 x",
            "fixture check 1",
            "fixture drop 0000000000000001-1",
        ] {
            let (answer, asked) = ask_scrub_line(line, |_| {});
            assert_eq!(answer, "error: invalid command arguments", "{line}");
            assert!(asked.is_empty(), "{line}: {asked:?}");
        }
    }

    /// The lab tells a build without the fixture by this exact answer (docs/issues/46,
    /// decisions, 12).
    #[cfg(not(feature = "lab-tools"))]
    #[test]
    fn a_build_without_the_fixture_refuses_its_lines() {
        for line in [
            "fixture status",
            "fixture pin scrub-1-0123abcd 0 0",
            "fixture check 0000000000000001-1",
            "fixture release 0000000000000001-1",
        ] {
            let (answer, asked) = ask_scrub_line(line, |_| {});
            assert_eq!(answer, "error: invalid command arguments", "{line}");
            assert!(asked.is_empty(), "{line}: {asked:?}");
        }
    }

    #[cfg(feature = "lab-tools")]
    #[test]
    fn fixture_answers_are_exact() {
        use flaminio_format::Uuid;
        use flaminio_node::fixture::{FixtureAnswer::*, FixtureAsk};
        let pin = FixtureAsk::Pin {
            volume: "scrub-1-0123abcd".into(),
            chunk: 2,
            block: 3,
        };
        let pinned = Pinned {
            lease: 4,
            disk: Uuid([1; 16]),
            volume: Uuid([2; 16]),
            offset: 8192,
        };
        // The instance of the tests' runtime.
        const ID: &str = "0000000000000001";
        for (line, ask, answer, expected) in [
            (
                "status",
                FixtureAsk::Status,
                Ok(Held(None)),
                "ok none".to_string(),
            ),
            (
                "status",
                FixtureAsk::Status,
                Ok(Held(Some(4))),
                format!("ok {ID}-4"),
            ),
            (
                "pin scrub-1-0123abcd 2 3",
                pin.clone(),
                Ok(pinned),
                format!(
                    "ok {ID}-4 01010101-0101-0101-0101-010101010101 02020202-0202-0202-0202-020202020202 8192"
                ),
            ),
            (
                "pin scrub-1-0123abcd 2 3",
                pin,
                Err("why".into()),
                "error: why".into(),
            ),
            (
                "check 0000000000000001-4",
                FixtureAsk::Check(4),
                Ok(Changed(false)),
                "ok unchanged".into(),
            ),
            (
                "release 0000000000000001-4",
                FixtureAsk::Release(4),
                Ok(Changed(true)),
                "ok changed".into(),
            ),
        ] {
            let engine = move |input| {
                let Input::Fixture { ask: got, reply } = input else {
                    panic!("not the fixture's");
                };
                assert_eq!(got, ask);
                reply.send(answer.clone()).unwrap();
            };
            let got = ask_scrub_line(&format!("fixture {line}"), engine);
            assert_eq!(got, (expected, vec!["fixture"]), "{line}");
        }
        // A lease of another process, by a number that may be held here.
        for command in ["check", "release"] {
            let line = format!("fixture {command} 0000000000000002-4");
            let got = ask_scrub_line(&line, |_| {});
            assert_eq!(got, ("error: no such lease".into(), vec![]));
        }
    }

    #[test]
    fn a_status_with_two_full_lists_is_whole() {
        use crate::scrub_io::tests::longest_status;
        let engine = |input| {
            if let Input::ScrubStatus { reply } = input {
                reply.send(longest_status()).unwrap();
            }
        };
        let (answer, asked) = ask_scrub_line("scrub status", engine);
        assert_eq!(asked, ["status"]);
        let json: serde_json::Value =
            serde_json::from_str(answer.strip_prefix("ok ").unwrap()).unwrap();
        for pass in ["running", "last"] {
            let findings = json[pass]["findings"].as_array().unwrap();
            assert_eq!(findings.len(), flaminio_node::scrub::MAX_FINDINGS);
        }
        // Over the limit it is refused, not cut.
        let (inputs, requests) = mpsc::channel();
        let domain = ClockDomain::new(
            Arc::new(crate::test_support::Clock::default()),
            flaminio_node::clock::ClockQualification::new(1, 1, 1000).unwrap(),
        );
        let runtime = runtime(Arc::new(domain.unwrap()), inputs, Arc::new(|| {}));
        let node = thread::spawn(move || engine(requests.recv().unwrap()));
        let max = answer.len() - 4;
        assert_eq!(
            scrub_status(&runtime, SCRUB_LIMIT, max),
            format!("error: the status takes over {max} bytes")
        );
        node.join().unwrap();
        // Nobody answers.
        let limit = Duration::from_millis(100);
        let start = |reply| Input::ScrubStart { reply };
        assert_eq!(
            scrub(&runtime, start, limit),
            "error: no answer within 0.1 s"
        );
        assert_eq!(
            scrub_status(&runtime, limit, STATUS_BYTES),
            "error: no answer within 0.1 s"
        );
    }

    /// The CSI node plugin's limit, read from its source: the data plane's answers must come
    /// before it gives up, or kubelet sees no cause (docs/issues/6). Takes `N * time.Second` or
    /// `N * time.Minute`, in a const declaration or block, with or without a comment.
    fn csi_control_timeout() -> Duration {
        let go = include_str!("../../../../control/csi/dataplane.go");
        let value = go
            .lines()
            .map(|l| l.split("//").next().unwrap_or_default().trim())
            .find_map(|l| {
                let rest = l
                    .trim_start_matches("const ")
                    .strip_prefix("DefaultControlTimeout")?;
                Some(rest.trim_start().strip_prefix('=')?.trim().to_string())
            })
            .expect("DefaultControlTimeout in control/csi/dataplane.go");
        let (n, unit) = value
            .split_once('*')
            .map(|(n, u)| (n.trim(), u.trim()))
            .expect("DefaultControlTimeout as N * time.Unit: update this parser");
        let n: u64 = n.parse().expect("DefaultControlTimeout's N");
        match unit {
            "time.Second" => Duration::from_secs(n),
            "time.Minute" => Duration::from_secs(60 * n),
            other => panic!("DefaultControlTimeout in {other}: update this parser"),
        }
    }

    #[test]
    fn the_limits_are_their_steps_and_below_the_csi_limit() {
        assert_eq!(
            ATTACH_LIMIT,
            METADATA_LIMIT + ADD_DEVICE_LIMIT + START_LIMIT
        );
        let csi = csi_control_timeout();
        assert!(
            ATTACH_LIMIT < csi,
            "{ATTACH_LIMIT:?} against the CSI's {csi:?}"
        );
        assert!(
            DELETE_LIMIT < csi,
            "{DELETE_LIMIT:?} against the CSI's {csi:?}"
        );
        assert!(COPIES_LIMIT < csi);
        assert_eq!(seconds(SCRUB_LIMIT), "10 s");
        assert_eq!(seconds(ATTACH_LIMIT), "50 s");
    }
}
