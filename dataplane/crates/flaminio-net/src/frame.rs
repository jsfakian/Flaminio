//! Frames: `[u32 body length][u8 type][body]`, little-endian.
//!
//! A connection carries one session (see [`crate::session`]): `Hello` names the volume, the
//! epoch and the session once, and later requests carry only a request id.
//!
//! Identity sessions use the composed version-4 profile: `HelloIdentity` (`0x32`) and
//! `FencedIdentity` (`0x51`). Legacy `Hello`/`Fenced` never alias those messages.

use bytes::Bytes;
use flaminio_repl::extent::Extent;
use flaminio_repl::msg::{MAX_DIGEST_BLOCKS, MAX_MAPPED_BLOCKS};
use flaminio_repl::replica::UNCERTAINTY_BUDGET;
use flaminio_repl::types::Version;

use crate::BLOCK;

/// Most blocks in one write, read or copy: 1 MiB.
pub const MAX_BLOCKS: u32 = 256;
/// Largest body accepted: a full-size write and its header.
pub const MAX_BODY: usize = MAX_BLOCKS as usize * BLOCK + 128;
/// Most extents in one `Fenced` reply.
pub const MAX_UNCERTAIN: usize = 1 << 16;
/// Most chunks of one volume on one node, as listed in `Hello` or `Fenced`.
pub const MAX_CHUNKS: usize = 1 << 16;
/// Identity Hello version.
pub const IDENTITY_VERSION: u16 = 4;
/// Most chunks in a root-profile identity Hello. Roots refuse until that profile exists.
pub const MAX_ROOT_CHUNKS: usize = 4096;
/// Largest identity Hello token, including a future root ticket.
pub const MAX_IDENTITY_TOKEN: usize = crate::token::MAX_IDENTITY_LEN;
/// Most stores in each list of a `NotHeld` record.
pub const MAX_RECORD_REFS: usize = 16;
/// ALPN required by every identity session.
pub const ALPN_V4: &[u8] = b"flaminio-repl/4";

const _: () = assert!(MAX_UNCERTAIN == UNCERTAINTY_BUDGET as usize);
const _: () = assert!(MAX_CHUNKS == UNCERTAINTY_BUDGET as usize);

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Frame {
    // Requests, target → replica.
    /// Opens the session. Besides the token, it carries the volume's geometry and the chunks
    /// the metadata service placed on this node, so the replica can create them (and make the
    /// fence durable) before any I/O. The token's holder controls the volume, so trusting its
    /// geometry grants it nothing more.
    Hello {
        req: u64,
        epoch: u64,
        session: u64,
        volume: String,
        token: Vec<u8>,
        size: u64,
        chunk_size: u64,
        chunks: Vec<u32>,
    },
    /// Version-4 identity Hello. The token remains opaque to the codec.
    HelloIdentity {
        version: u16,
        profile: u8,
        mode: u8,
        req: u64,
        epoch: u64,
        session: u64,
        first_epoch: u64,
        volume: String,
        receiver_node: String,
        expected_device_uuid: [u8; 16],
        expected_store_generation: u64,
        token: Vec<u8>,
        size: u64,
        chunk_size: u64,
        chunks: Vec<u32>,
    },
    Heartbeat {
        req: u64,
    },
    Write {
        req: u64,
        chunk: u32,
        ext: Extent,
        version: Version,
        prune: Option<Version>,
        /// Shared: the same bytes go to every replica, and to the local store, without a copy.
        data: Bytes,
    },
    Read {
        req: u64,
        chunk: u32,
        ext: Extent,
    },
    BeginResync {
        req: u64,
        chunk: u32,
    },
    Settle {
        req: u64,
        chunk: u32,
        below: Version,
    },
    Copy {
        req: u64,
        chunk: u32,
        ext: Extent,
        data: Bytes,
    },
    Digest {
        req: u64,
        chunk: u32,
        ext: Extent,
    },
    Mapped {
        req: u64,
        chunk: u32,
        ext: Extent,
    },
    Discard {
        req: u64,
        chunk: u32,
        ext: Extent,
    },
    // Replies, replica → target.
    Fenced {
        req: u64,
        uncertain: Vec<(u32, Vec<Extent>)>,
    },
    /// Version-4 identity Fenced reply, bound to the exact opened store.
    FencedIdentity {
        req: u64,
        actual_device_uuid: [u8; 16],
        actual_store_generation: u64,
        epoch: u64,
        session: u64,
        uncertain: Vec<(u32, Vec<Extent>)>,
    },
    Ok {
        req: u64,
    },
    Data {
        req: u64,
        data: Vec<u8>,
    },
    /// One optional CRC-32C per block of the digest request's extent.
    Digests {
        req: u64,
        sums: Vec<Option<u32>>,
    },
    /// Sub-extents of a `Mapped` request that hold data.
    Mappings {
        req: u64,
        exts: Vec<Extent>,
    },
    Stale {
        req: u64,
        fenced: u64,
    },
    /// This store does not hold the request's chunk, and the chunk's record, given here as the
    /// metadata service has it, does not name it (docs/issues/13, S17).
    NotHeld {
        req: u64,
        chunk: u32,
        epoch: u64,
        isr_ver: u64,
        replicas: Vec<RecordRef>,
        isr: Vec<RecordRef>,
    },
    /// The connection is refused (authentication or protocol error) and will be closed.
    Refused {
        reason: String,
    },
}

/// A replica's store in a [`Frame::NotHeld`] record.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RecordRef {
    pub node: String,
    pub store: [u8; 16],
}

/// Whether a `NotHeld` may carry this list.
pub fn valid_record_refs(refs: &[RecordRef]) -> bool {
    refs.len() <= MAX_RECORD_REFS
        && (refs.iter().enumerate()).all(|(i, r)| {
            valid_identity_id(&r.node) && nonzero_uuid(&r.store) && !refs[..i].contains(r)
        })
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum DecodeError {
    #[error("frame truncated")]
    Truncated,
    #[error("frame of {0} bytes exceeds the limit")]
    TooLarge(usize),
    #[error("unknown frame type {0}")]
    UnknownType(u8),
    #[error("invalid frame: {0}")]
    Invalid(&'static str),
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum EncodeError {
    #[error("invalid frame: {0}")]
    Invalid(&'static str),
    #[error("frame of {0} bytes exceeds the limit")]
    TooLarge(usize),
}

/// Volume and node IDs on the identity wire: metadata grammar, 1..128 bytes.
pub fn valid_identity_id(s: &str) -> bool {
    let b = s.as_bytes();
    !b.is_empty()
        && b.len() <= 128
        && b[0].is_ascii_alphanumeric()
        && b.iter()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'.' | b'_' | b'-'))
}

fn identity_chunk_limit(profile: u8) -> Option<usize> {
    match profile {
        0 | 1 | 3 | 4 => Some(MAX_CHUNKS),
        2 => Some(MAX_ROOT_CHUNKS),
        _ => None,
    }
}

fn identity_mode_ok(profile: u8, mode: u8) -> bool {
    match profile {
        0 | 1 | 3 | 4 => mode == 0,
        2 => matches!(mode, 1..=3),
        _ => false,
    }
}

fn identity_first_epoch_ok(profile: u8, first_epoch: u64) -> bool {
    match profile {
        0..=2 => first_epoch != 0,
        3 | 4 => first_epoch == 0,
        _ => false,
    }
}

fn nonzero_uuid(uuid: &[u8; 16]) -> bool {
    uuid.iter().any(|&b| b != 0)
}

/// Checked HelloIdentity body length, including the tag.
pub fn hello_identity_body_len(
    volume: usize,
    receiver: usize,
    token: usize,
    chunks: usize,
) -> Result<usize, EncodeError> {
    chunks
        .checked_mul(4)
        .and_then(|bytes| bytes.checked_add(volume))
        .and_then(|bytes| bytes.checked_add(receiver))
        .and_then(|bytes| bytes.checked_add(token))
        .and_then(|bytes| bytes.checked_add(87))
        .ok_or(EncodeError::Invalid("HelloIdentity body length overflow"))
}

/// The Fenced body length, excluding its prefix. Count limits are checked by the caller.
fn fenced_body_len(chunks: usize, extents: usize) -> Result<usize, EncodeError> {
    let body = chunks
        .checked_mul(8)
        .and_then(|rows| {
            extents
                .checked_mul(8)
                .and_then(|exts| rows.checked_add(exts))
        })
        .and_then(|bytes| bytes.checked_add(13))
        .ok_or(EncodeError::Invalid("Fenced body length overflow"))?;
    if body > MAX_BODY {
        return Err(EncodeError::TooLarge(body));
    }
    Ok(body)
}

/// The FencedIdentity body length, including the tag.
fn fenced_identity_body_len(chunks: usize, extents: usize) -> Result<usize, EncodeError> {
    let body = chunks
        .checked_mul(8)
        .and_then(|rows| {
            extents
                .checked_mul(8)
                .and_then(|exts| rows.checked_add(exts))
        })
        .and_then(|bytes| bytes.checked_add(53))
        .ok_or(EncodeError::Invalid("FencedIdentity body length overflow"))?;
    if body > MAX_BODY {
        return Err(EncodeError::TooLarge(body));
    }
    Ok(body)
}

fn check_uncertain(uncertain: &[(u32, Vec<Extent>)]) -> Result<usize, EncodeError> {
    if uncertain.len() > MAX_CHUNKS {
        return Err(EncodeError::Invalid("too many uncertain chunks"));
    }
    let mut total = 0usize;
    let mut previous_chunk = None;
    for (chunk, exts) in uncertain {
        if previous_chunk.is_some_and(|previous| previous >= *chunk) {
            return Err(EncodeError::Invalid("uncertain chunks are not ordered"));
        }
        previous_chunk = Some(*chunk);
        total = total
            .checked_add(exts.len())
            .ok_or(EncodeError::Invalid("uncertain extent count overflow"))?;
        if total > MAX_UNCERTAIN {
            return Err(EncodeError::Invalid("too many uncertain extents"));
        }
        let mut previous_end = None;
        for ext in exts {
            let end = ext
                .start
                .checked_add(ext.len)
                .filter(|_| ext.len != 0)
                .ok_or(EncodeError::Invalid("uncertain extent"))?;
            if previous_end.is_some_and(|previous| previous > ext.start) {
                return Err(EncodeError::Invalid(
                    "uncertain extents overlap or are unordered",
                ));
            }
            previous_end = Some(end);
        }
    }
    Ok(total)
}

#[allow(clippy::too_many_arguments)]
fn check_hello_identity(
    version: u16,
    profile: u8,
    mode: u8,
    epoch: u64,
    session: u64,
    first_epoch: u64,
    volume: &str,
    receiver_node: &str,
    expected_device_uuid: &[u8; 16],
    expected_store_generation: u64,
    token: &[u8],
    size: u64,
    chunk_size: u64,
    chunks: &[u32],
) -> Result<usize, EncodeError> {
    if version != IDENTITY_VERSION {
        return Err(EncodeError::Invalid("HelloIdentity version"));
    }
    let Some(limit) = identity_chunk_limit(profile) else {
        return Err(EncodeError::Invalid("HelloIdentity profile"));
    };
    if !identity_mode_ok(profile, mode) {
        return Err(EncodeError::Invalid("HelloIdentity mode"));
    }
    if epoch == 0 || session == 0 || expected_store_generation == 0 {
        return Err(EncodeError::Invalid("HelloIdentity identity is zero"));
    }
    if !identity_first_epoch_ok(profile, first_epoch) {
        return Err(EncodeError::Invalid("HelloIdentity first_epoch"));
    }
    if !valid_identity_id(volume) || !valid_identity_id(receiver_node) {
        return Err(EncodeError::Invalid("HelloIdentity id"));
    }
    if !nonzero_uuid(expected_device_uuid) {
        return Err(EncodeError::Invalid("HelloIdentity store UUID"));
    }
    if token.len() > MAX_IDENTITY_TOKEN {
        return Err(EncodeError::Invalid("HelloIdentity token is too long"));
    }
    if chunks.len() > limit {
        return Err(EncodeError::Invalid("too many chunks in HelloIdentity"));
    }
    let geometry = flaminio_repl::geometry::validate_scalar(size, chunk_size)
        .map_err(|e| EncodeError::Invalid(e.0))?;
    if chunks.windows(2).any(|pair| pair[0] >= pair[1])
        || chunks.iter().any(|&chunk| chunk >= geometry.chunks)
    {
        return Err(EncodeError::Invalid(
            "HelloIdentity chunks must be unique, ascending and in range",
        ));
    }
    let body =
        hello_identity_body_len(volume.len(), receiver_node.len(), token.len(), chunks.len())?;
    if body > MAX_BODY {
        return Err(EncodeError::TooLarge(body));
    }
    Ok(body)
}

/// Count loop visits and requested capacity, independently of elapsed time or allocator size.
#[cfg(test)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct FencedDecodeWork {
    rows: usize,
    extents: usize,
    row_slots: usize,
    extent_slots: usize,
    reserves: usize,
}

#[cfg(test)]
std::thread_local! {
    static FENCED_DECODE_WORK: std::cell::Cell<FencedDecodeWork> = const {
        std::cell::Cell::new(FencedDecodeWork {
            rows: 0, extents: 0, row_slots: 0, extent_slots: 0, reserves: 0,
        })
    };
}

#[cfg(test)]
fn count_fenced_decode(count: impl FnOnce(&mut FencedDecodeWork)) {
    FENCED_DECODE_WORK.with(|cell| {
        let mut work = cell.get();
        count(&mut work);
        cell.set(work);
    });
}

mod tag {
    pub const HELLO: u8 = 1;
    pub const HELLO_V2: u8 = 0x10;
    pub const HELLO_ROOT: u8 = 0x20;
    pub const HELLO_IDENTITY: u8 = 0x32;
    pub const HEARTBEAT: u8 = 2;
    pub const WRITE: u8 = 3;
    pub const READ: u8 = 4;
    pub const BEGIN_RESYNC: u8 = 5;
    pub const COPY: u8 = 6;
    pub const SETTLE: u8 = 7;
    pub const DIGEST: u8 = 8;
    pub const MAPPED: u8 = 9;
    pub const DISCARD: u8 = 10;
    pub const FENCED: u8 = 64;
    pub const FENCED_IDENTITY: u8 = 0x51;
    pub const OK: u8 = 65;
    pub const DATA: u8 = 66;
    pub const STALE: u8 = 67;
    pub const REFUSED: u8 = 68;
    pub const DIGESTS: u8 = 69;
    pub const MAPPINGS: u8 = 70;
    pub const NOT_HELD: u8 = 71;
}

struct W(Vec<u8>);

impl W {
    fn u8(&mut self, v: u8) {
        self.0.push(v);
    }
    fn u16(&mut self, v: u16) {
        self.0.extend_from_slice(&v.to_le_bytes());
    }
    fn u32(&mut self, v: u32) {
        self.0.extend_from_slice(&v.to_le_bytes());
    }
    fn u64(&mut self, v: u64) {
        self.0.extend_from_slice(&v.to_le_bytes());
    }
    fn ext(&mut self, x: &Extent) {
        self.u32(x.start);
        self.u32(x.len);
    }
    fn version(&mut self, v: &Version) {
        self.u64(v.epoch);
        self.u64(v.seq);
    }
    fn short_bytes(&mut self, b: &[u8]) {
        self.u16(b.len() as u16);
        self.0.extend_from_slice(b);
    }
    fn record_refs(&mut self, refs: &[RecordRef]) {
        assert!(valid_record_refs(refs), "invalid NotHeld record");
        self.u8(refs.len() as u8);
        for r in refs {
            self.short_bytes(r.node.as_bytes());
            self.0.extend_from_slice(&r.store);
        }
    }
}

impl Frame {
    /// Encodes the frame, checking Hello, Fenced and NotHeld before allocating the encoded body or
    /// sending any bytes. Other frame types use the existing trusted encoder.
    pub fn encode_checked(&self) -> Result<Vec<u8>, EncodeError> {
        if let Frame::Hello {
            req,
            epoch,
            session,
            volume,
            token,
            size,
            chunk_size,
            chunks,
        } = self
        {
            if chunks.len() > MAX_CHUNKS {
                return Err(EncodeError::Invalid("too many chunks in Hello"));
            }
            if volume.len() > u16::MAX as usize || token.len() > u16::MAX as usize {
                return Err(EncodeError::Invalid("Hello short field is too long"));
            }
            if token.len() > crate::token::MAX_LEN {
                return Err(EncodeError::Invalid("Hello token is too long"));
            }
            let geometry = flaminio_repl::geometry::validate_scalar(*size, *chunk_size)
                .map_err(|e| EncodeError::Invalid(e.0))?;
            let body = chunks
                .len()
                .checked_mul(4)
                .and_then(|bytes| bytes.checked_add(volume.len()))
                .and_then(|bytes| bytes.checked_add(token.len()))
                .and_then(|bytes| bytes.checked_add(49))
                .ok_or(EncodeError::Invalid("Hello body length overflow"))?;
            if body > MAX_BODY {
                return Err(EncodeError::TooLarge(body));
            }
            let mut seen = std::collections::HashSet::new();
            seen.try_reserve(chunks.len())
                .map_err(|_| EncodeError::Invalid("Hello allocation failed"))?;
            for &chunk in chunks {
                if chunk >= geometry.chunks || !seen.insert(chunk) {
                    return Err(EncodeError::Invalid(
                        "Hello chunks must be unique and in range",
                    ));
                }
            }
            let len = body
                .checked_add(4)
                .ok_or(EncodeError::Invalid("Hello frame length overflow"))?;
            let mut bytes = Vec::new();
            bytes
                .try_reserve_exact(len)
                .map_err(|_| EncodeError::Invalid("Hello allocation failed"))?;
            bytes.extend_from_slice(&(body as u32).to_le_bytes());
            let mut w = W(bytes);
            w.u8(tag::HELLO);
            w.u64(*req);
            w.u64(*epoch);
            w.u64(*session);
            w.short_bytes(volume.as_bytes());
            w.short_bytes(token);
            w.u64(*size);
            w.u64(*chunk_size);
            w.u32(chunks.len() as u32);
            for &chunk in chunks {
                w.u32(chunk);
            }
            return Ok(w.0);
        }
        if let Frame::HelloIdentity {
            version,
            profile,
            mode,
            req,
            epoch,
            session,
            first_epoch,
            volume,
            receiver_node,
            expected_device_uuid,
            expected_store_generation,
            token,
            size,
            chunk_size,
            chunks,
        } = self
        {
            let body = check_hello_identity(
                *version,
                *profile,
                *mode,
                *epoch,
                *session,
                *first_epoch,
                volume,
                receiver_node,
                expected_device_uuid,
                *expected_store_generation,
                token,
                *size,
                *chunk_size,
                chunks,
            )?;
            let len = body
                .checked_add(4)
                .ok_or(EncodeError::Invalid("HelloIdentity frame length overflow"))?;
            let mut bytes = Vec::new();
            bytes
                .try_reserve_exact(len)
                .map_err(|_| EncodeError::Invalid("HelloIdentity allocation failed"))?;
            bytes.extend_from_slice(&(body as u32).to_le_bytes());
            let mut w = W(bytes);
            w.u8(tag::HELLO_IDENTITY);
            w.u16(*version);
            w.u8(*profile);
            w.u8(*mode);
            w.u64(*req);
            w.u64(*epoch);
            w.u64(*session);
            w.u64(*first_epoch);
            w.short_bytes(volume.as_bytes());
            w.short_bytes(receiver_node.as_bytes());
            w.0.extend_from_slice(expected_device_uuid);
            w.u64(*expected_store_generation);
            w.short_bytes(token);
            w.u64(*size);
            w.u64(*chunk_size);
            w.u32(chunks.len() as u32);
            for &chunk in chunks {
                w.u32(chunk);
            }
            return Ok(w.0);
        }
        if let Frame::FencedIdentity {
            req,
            actual_device_uuid,
            actual_store_generation,
            epoch,
            session,
            uncertain,
        } = self
        {
            if *actual_store_generation == 0 || *epoch == 0 || *session == 0 {
                return Err(EncodeError::Invalid("FencedIdentity identity is zero"));
            }
            if !nonzero_uuid(actual_device_uuid) {
                return Err(EncodeError::Invalid("FencedIdentity store UUID"));
            }
            let total = check_uncertain(uncertain)?;
            let body = fenced_identity_body_len(uncertain.len(), total)?;
            let len = body
                .checked_add(4)
                .ok_or(EncodeError::Invalid("FencedIdentity frame length overflow"))?;
            let mut bytes = Vec::new();
            bytes
                .try_reserve_exact(len)
                .map_err(|_| EncodeError::Invalid("FencedIdentity allocation failed"))?;
            bytes.extend_from_slice(&(body as u32).to_le_bytes());
            let mut w = W(bytes);
            w.u8(tag::FENCED_IDENTITY);
            w.u64(*req);
            w.0.extend_from_slice(actual_device_uuid);
            w.u64(*actual_store_generation);
            w.u64(*epoch);
            w.u64(*session);
            w.u32(uncertain.len() as u32);
            for (chunk, exts) in uncertain {
                w.u32(*chunk);
                w.u32(exts.len() as u32);
                for ext in exts {
                    w.ext(ext);
                }
            }
            return Ok(w.0);
        }
        if let Frame::NotHeld { replicas, isr, .. } = self
            && !(valid_record_refs(replicas) && valid_record_refs(isr))
        {
            return Err(EncodeError::Invalid("NotHeld record"));
        }
        let Frame::Fenced { req, uncertain } = self else {
            return Ok(self.encode());
        };
        let total = check_uncertain(uncertain)?;
        let body = fenced_body_len(uncertain.len(), total)?;
        let len = body
            .checked_add(4)
            .ok_or(EncodeError::Invalid("Fenced frame length overflow"))?;
        let mut bytes = Vec::new();
        bytes
            .try_reserve_exact(len)
            .map_err(|_| EncodeError::Invalid("Fenced allocation failed"))?;
        bytes.extend_from_slice(&(body as u32).to_le_bytes());
        let mut w = W(bytes);
        w.u8(tag::FENCED);
        w.u64(*req);
        w.u32(uncertain.len() as u32);
        for (chunk, exts) in uncertain {
            w.u32(*chunk);
            w.u32(exts.len() as u32);
            for ext in exts {
                w.ext(ext);
            }
        }
        Ok(w.0)
    }

    /// Encodes the frame, with its length prefix.
    ///
    /// Panics if the frame breaks a limit that `decode` enforces, which is a bug in the caller.
    pub fn encode(&self) -> Vec<u8> {
        let mut w = W(vec![0; 4]);
        match self {
            Frame::Hello {
                req,
                epoch,
                session,
                volume,
                token,
                size,
                chunk_size,
                chunks,
            } => {
                assert!(chunks.len() <= MAX_CHUNKS, "too many chunks in Hello");
                w.u8(tag::HELLO);
                w.u64(*req);
                w.u64(*epoch);
                w.u64(*session);
                w.short_bytes(volume.as_bytes());
                w.short_bytes(token);
                w.u64(*size);
                w.u64(*chunk_size);
                w.u32(chunks.len() as u32);
                for c in chunks {
                    w.u32(*c);
                }
            }
            Frame::HelloIdentity {
                version,
                profile,
                mode,
                req,
                epoch,
                session,
                first_epoch,
                volume,
                receiver_node,
                expected_device_uuid,
                expected_store_generation,
                token,
                size,
                chunk_size,
                chunks,
            } => {
                assert!(
                    check_hello_identity(
                        *version,
                        *profile,
                        *mode,
                        *epoch,
                        *session,
                        *first_epoch,
                        volume,
                        receiver_node,
                        expected_device_uuid,
                        *expected_store_generation,
                        token,
                        *size,
                        *chunk_size,
                        chunks,
                    )
                    .is_ok(),
                    "invalid HelloIdentity"
                );
                w.u8(tag::HELLO_IDENTITY);
                w.u16(*version);
                w.u8(*profile);
                w.u8(*mode);
                w.u64(*req);
                w.u64(*epoch);
                w.u64(*session);
                w.u64(*first_epoch);
                w.short_bytes(volume.as_bytes());
                w.short_bytes(receiver_node.as_bytes());
                w.0.extend_from_slice(expected_device_uuid);
                w.u64(*expected_store_generation);
                w.short_bytes(token);
                w.u64(*size);
                w.u64(*chunk_size);
                w.u32(chunks.len() as u32);
                for c in chunks {
                    w.u32(*c);
                }
            }
            Frame::Heartbeat { req } => {
                w.u8(tag::HEARTBEAT);
                w.u64(*req);
            }
            Frame::Write {
                req,
                chunk,
                ext,
                version,
                prune,
                data,
            } => {
                assert_eq!(data.len(), ext.len as usize * BLOCK, "write payload size");
                w.u8(tag::WRITE);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
                w.version(version);
                match prune {
                    Some(p) => {
                        w.u8(1);
                        w.version(p);
                    }
                    None => w.u8(0),
                }
                w.0.extend_from_slice(data);
            }
            Frame::Read { req, chunk, ext } => {
                w.u8(tag::READ);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
            }
            Frame::BeginResync { req, chunk } => {
                w.u8(tag::BEGIN_RESYNC);
                w.u64(*req);
                w.u32(*chunk);
            }
            Frame::Settle { req, chunk, below } => {
                w.u8(tag::SETTLE);
                w.u64(*req);
                w.u32(*chunk);
                w.version(below);
            }
            Frame::Copy {
                req,
                chunk,
                ext,
                data,
            } => {
                assert_eq!(data.len(), ext.len as usize * BLOCK, "copy payload size");
                w.u8(tag::COPY);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
                w.0.extend_from_slice(data);
            }
            Frame::Digest { req, chunk, ext } => {
                w.u8(tag::DIGEST);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
            }
            Frame::Mapped { req, chunk, ext } => {
                w.u8(tag::MAPPED);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
            }
            Frame::Discard { req, chunk, ext } => {
                w.u8(tag::DISCARD);
                w.u64(*req);
                w.u32(*chunk);
                w.ext(ext);
            }
            Frame::Fenced { req, uncertain } => {
                w.u8(tag::FENCED);
                w.u64(*req);
                w.u32(uncertain.len() as u32);
                for (chunk, exts) in uncertain {
                    w.u32(*chunk);
                    w.u32(exts.len() as u32);
                    for x in exts {
                        w.ext(x);
                    }
                }
            }
            Frame::FencedIdentity {
                req,
                actual_device_uuid,
                actual_store_generation,
                epoch,
                session,
                uncertain,
            } => {
                assert!(
                    *actual_store_generation != 0 && *epoch != 0 && *session != 0,
                    "FencedIdentity identity is zero"
                );
                assert!(
                    nonzero_uuid(actual_device_uuid),
                    "FencedIdentity store UUID"
                );
                assert!(
                    check_uncertain(uncertain).is_ok(),
                    "invalid FencedIdentity rows"
                );
                w.u8(tag::FENCED_IDENTITY);
                w.u64(*req);
                w.0.extend_from_slice(actual_device_uuid);
                w.u64(*actual_store_generation);
                w.u64(*epoch);
                w.u64(*session);
                w.u32(uncertain.len() as u32);
                for (chunk, exts) in uncertain {
                    w.u32(*chunk);
                    w.u32(exts.len() as u32);
                    for x in exts {
                        w.ext(x);
                    }
                }
            }
            Frame::Ok { req } => {
                w.u8(tag::OK);
                w.u64(*req);
            }
            Frame::Data { req, data } => {
                w.u8(tag::DATA);
                w.u64(*req);
                w.0.extend_from_slice(data);
            }
            Frame::Digests { req, sums } => {
                assert!(sums.len() <= MAX_DIGEST_BLOCKS as usize, "too many digests");
                w.u8(tag::DIGESTS);
                w.u64(*req);
                w.u32(sums.len() as u32);
                for s in sums {
                    match s {
                        None => w.u8(0),
                        Some(c) => {
                            w.u8(1);
                            w.u32(*c);
                        }
                    }
                }
            }
            Frame::Mappings { req, exts } => {
                assert!(exts.len() <= MAX_UNCERTAIN, "too many mapped extents");
                w.u8(tag::MAPPINGS);
                w.u64(*req);
                w.u32(exts.len() as u32);
                for x in exts {
                    w.ext(x);
                }
            }
            Frame::Stale { req, fenced } => {
                w.u8(tag::STALE);
                w.u64(*req);
                w.u64(*fenced);
            }
            Frame::NotHeld {
                req,
                chunk,
                epoch,
                isr_ver,
                replicas,
                isr,
            } => {
                w.u8(tag::NOT_HELD);
                w.u64(*req);
                w.u32(*chunk);
                w.u64(*epoch);
                w.u64(*isr_ver);
                w.record_refs(replicas);
                w.record_refs(isr);
            }
            Frame::Refused { reason } => {
                w.u8(tag::REFUSED);
                let r = &reason.as_bytes()[..reason.len().min(1024)];
                w.short_bytes(r);
            }
        }
        let body = w.0.len() - 4;
        assert!(body <= MAX_BODY, "frame body of {body} bytes");
        w.0[..4].copy_from_slice(&(body as u32).to_le_bytes());
        w.0
    }

    /// Reads the body length from a 4-byte prefix, refusing oversized frames before any
    /// allocation.
    pub fn body_len(prefix: [u8; 4]) -> Result<usize, DecodeError> {
        let n = u32::from_le_bytes(prefix) as usize;
        if n > MAX_BODY {
            return Err(DecodeError::TooLarge(n));
        }
        if n == 0 {
            return Err(DecodeError::Truncated);
        }
        Ok(n)
    }

    /// Decodes a frame body (without the length prefix).
    pub fn decode(body: &[u8]) -> Result<Frame, DecodeError> {
        if body.len() > MAX_BODY {
            return Err(DecodeError::TooLarge(body.len()));
        }
        let mut r = R(body);
        let t = r.u8()?;
        let f = match t {
            tag::HELLO => {
                let req = r.u64()?;
                let epoch = r.u64()?;
                let session = r.u64()?;
                let volume = String::from_utf8(r.short_bytes()?.to_vec())
                    .map_err(|_| DecodeError::Invalid("volume id is not UTF-8"))?;
                let token = r.short_bytes()?.to_vec();
                let size = r.u64()?;
                let chunk_size = r.u64()?;
                let n = r.u32()? as usize;
                if n > MAX_CHUNKS {
                    return Err(DecodeError::Invalid("too many chunks"));
                }
                let mut chunks = Vec::with_capacity(n.min(r.0.len() / 4));
                for _ in 0..n {
                    chunks.push(r.u32()?);
                }
                Frame::Hello {
                    req,
                    epoch,
                    session,
                    volume,
                    token,
                    size,
                    chunk_size,
                    chunks,
                }
            }
            tag::HEARTBEAT => Frame::Heartbeat { req: r.u64()? },
            tag::WRITE => {
                let req = r.u64()?;
                let chunk = r.u32()?;
                let ext = r.ext()?;
                let version = r.version()?;
                let prune = match r.u8()? {
                    0 => None,
                    1 => Some(r.version()?),
                    _ => return Err(DecodeError::Invalid("prune flag")),
                };
                let data = Bytes::from(r.data(ext)?);
                Frame::Write {
                    req,
                    chunk,
                    ext,
                    version,
                    prune,
                    data,
                }
            }
            tag::READ => Frame::Read {
                req: r.u64()?,
                chunk: r.u32()?,
                ext: r.ext()?,
            },
            tag::BEGIN_RESYNC => Frame::BeginResync {
                req: r.u64()?,
                chunk: r.u32()?,
            },
            tag::SETTLE => Frame::Settle {
                req: r.u64()?,
                chunk: r.u32()?,
                below: r.version()?,
            },
            tag::COPY => {
                let req = r.u64()?;
                let chunk = r.u32()?;
                let ext = r.ext()?;
                let data = Bytes::from(r.data(ext)?);
                Frame::Copy {
                    req,
                    chunk,
                    ext,
                    data,
                }
            }
            tag::DIGEST => {
                let (req, chunk) = (r.u64()?, r.u32()?);
                let ext = r.any_ext()?;
                if ext.len > MAX_DIGEST_BLOCKS {
                    return Err(DecodeError::Invalid("digest extent too long"));
                }
                Frame::Digest { req, chunk, ext }
            }
            tag::MAPPED => {
                let (req, chunk) = (r.u64()?, r.u32()?);
                // A probe carries no data: it may cover a whole chunk, up to its own limit.
                let ext = r.any_ext()?;
                if ext.len > MAX_MAPPED_BLOCKS {
                    return Err(DecodeError::Invalid("mapped extent too long"));
                }
                Frame::Mapped { req, chunk, ext }
            }
            tag::DISCARD => Frame::Discard {
                req: r.u64()?,
                chunk: r.u32()?,
                ext: r.ext()?,
            },
            tag::FENCED => {
                let req = r.u64()?;
                let n = r.u32()? as usize;
                if n > MAX_CHUNKS {
                    return Err(DecodeError::Invalid("too many uncertain chunks"));
                }
                // Every row needs its chunk id and extent count, even if it is empty.
                if n > r.0.len() / 8 {
                    return Err(DecodeError::Truncated);
                }
                let mut uncertain = Vec::new();
                #[cfg(test)]
                count_fenced_decode(|work| {
                    work.row_slots += n;
                    work.reserves += 1;
                });
                uncertain
                    .try_reserve_exact(n)
                    .map_err(|_| DecodeError::Invalid("Fenced allocation failed"))?;
                let mut total = 0usize;
                let mut previous_chunk = None;
                for _ in 0..n {
                    #[cfg(test)]
                    count_fenced_decode(|work| work.rows += 1);
                    let chunk = r.u32()?;
                    if previous_chunk.is_some_and(|previous| previous >= chunk) {
                        return Err(DecodeError::Invalid("uncertain chunks are not ordered"));
                    }
                    previous_chunk = Some(chunk);
                    let m = r.u32()? as usize;
                    total = total
                        .checked_add(m)
                        .ok_or(DecodeError::Invalid("uncertain extent count overflow"))?;
                    if total > MAX_UNCERTAIN {
                        return Err(DecodeError::Invalid("too many uncertain extents"));
                    }
                    if m > r.0.len() / 8 {
                        return Err(DecodeError::Truncated);
                    }
                    let mut exts = Vec::new();
                    #[cfg(test)]
                    count_fenced_decode(|work| {
                        work.extent_slots += m;
                        work.reserves += 1;
                    });
                    exts.try_reserve_exact(m)
                        .map_err(|_| DecodeError::Invalid("Fenced allocation failed"))?;
                    let mut previous_end = None;
                    for _ in 0..m {
                        #[cfg(test)]
                        count_fenced_decode(|work| work.extents += 1);
                        let ext = r.any_ext()?;
                        if previous_end.is_some_and(|previous| previous > ext.start) {
                            return Err(DecodeError::Invalid(
                                "uncertain extents overlap or are unordered",
                            ));
                        }
                        previous_end = Some(ext.start + ext.len);
                        exts.push(ext);
                    }
                    uncertain.push((chunk, exts));
                }
                Frame::Fenced { req, uncertain }
            }
            tag::OK => Frame::Ok { req: r.u64()? },
            tag::DATA => {
                let req = r.u64()?;
                let data = r.rest();
                // Whole blocks, at least one: a read is never empty. The target also checks the
                // size against the extent it asked for.
                if data.is_empty()
                    || data.len() % BLOCK != 0
                    || data.len() > MAX_BLOCKS as usize * BLOCK
                {
                    return Err(DecodeError::Invalid("data size"));
                }
                Frame::Data {
                    req,
                    data: data.to_vec(),
                }
            }
            tag::DIGESTS => {
                let req = r.u64()?;
                let n = r.u32()? as usize;
                if n == 0 || n > MAX_DIGEST_BLOCKS as usize {
                    return Err(DecodeError::Invalid("digest count"));
                }
                let mut sums = Vec::with_capacity(n);
                for _ in 0..n {
                    match r.u8()? {
                        0 => sums.push(None),
                        1 => sums.push(Some(r.u32()?)),
                        _ => return Err(DecodeError::Invalid("digest flag")),
                    }
                }
                Frame::Digests { req, sums }
            }
            tag::MAPPINGS => {
                let req = r.u64()?;
                let n = r.u32()? as usize;
                if n > MAX_UNCERTAIN {
                    return Err(DecodeError::Invalid("too many mapped extents"));
                }
                let mut exts = Vec::with_capacity(n.min(r.0.len() / 8));
                for _ in 0..n {
                    exts.push(r.any_ext()?);
                }
                Frame::Mappings { req, exts }
            }
            tag::STALE => Frame::Stale {
                req: r.u64()?,
                fenced: r.u64()?,
            },
            tag::NOT_HELD => Frame::NotHeld {
                req: r.u64()?,
                chunk: r.u32()?,
                epoch: r.u64()?,
                isr_ver: r.u64()?,
                replicas: r.record_refs()?,
                isr: r.record_refs()?,
            },
            tag::REFUSED => Frame::Refused {
                reason: String::from_utf8_lossy(r.short_bytes()?).into_owned(),
            },
            other => return Err(DecodeError::UnknownType(other)),
        };
        if !r.0.is_empty() {
            return Err(DecodeError::Invalid("trailing bytes"));
        }
        Ok(f)
    }

    /// Decodes a version-4 identity session body. Legacy Hello/Fenced never alias the new
    /// messages. Snapshot and root payload tags stay unknown until those profiles exist.
    pub fn decode_v4(body: &[u8]) -> Result<Frame, DecodeError> {
        if body.len() > MAX_BODY {
            return Err(DecodeError::TooLarge(body.len()));
        }
        let Some(&t) = body.first() else {
            return Err(DecodeError::Truncated);
        };
        match t {
            tag::HELLO | tag::HELLO_V2 | tag::HELLO_ROOT | tag::FENCED => {
                Err(DecodeError::Invalid("legacy Hello/Fenced is forbidden"))
            }
            tag::HELLO_IDENTITY => decode_hello_identity(body),
            tag::FENCED_IDENTITY => decode_fenced_identity(body),
            _ => Frame::decode(body),
        }
    }
}

fn decode_hello_identity(body: &[u8]) -> Result<Frame, DecodeError> {
    let mut r = R(body);
    let t = r.u8()?;
    if t != tag::HELLO_IDENTITY {
        return Err(DecodeError::Invalid("HelloIdentity tag"));
    }
    let version = r.u16()?;
    let profile = r.u8()?;
    let mode = r.u8()?;
    let req = r.u64()?;
    let epoch = r.u64()?;
    let session = r.u64()?;
    let first_epoch = r.u64()?;
    let volume = String::from_utf8(r.short_bytes()?.to_vec())
        .map_err(|_| DecodeError::Invalid("volume id is not UTF-8"))?;
    let receiver_node = String::from_utf8(r.short_bytes()?.to_vec())
        .map_err(|_| DecodeError::Invalid("receiver id is not UTF-8"))?;
    let mut expected_device_uuid = [0; 16];
    expected_device_uuid.copy_from_slice(r.take(16)?);
    let expected_store_generation = r.u64()?;
    let token_bytes = r.short_bytes()?;
    if token_bytes.len() > MAX_IDENTITY_TOKEN {
        return Err(DecodeError::Invalid("HelloIdentity token is too long"));
    }
    let token = token_bytes.to_vec();
    let size = r.u64()?;
    let chunk_size = r.u64()?;
    let n = r.u32()? as usize;
    let Some(limit) = identity_chunk_limit(profile) else {
        return Err(DecodeError::Invalid("HelloIdentity profile"));
    };
    if n > limit {
        return Err(DecodeError::Invalid("too many chunks"));
    }
    if n > r.0.len() / 4 {
        return Err(DecodeError::Truncated);
    }
    let mut chunks = Vec::new();
    chunks
        .try_reserve_exact(n)
        .map_err(|_| DecodeError::Invalid("HelloIdentity allocation failed"))?;
    for _ in 0..n {
        chunks.push(r.u32()?);
    }
    if !r.0.is_empty() {
        return Err(DecodeError::Invalid("trailing bytes"));
    }
    check_hello_identity(
        version,
        profile,
        mode,
        epoch,
        session,
        first_epoch,
        &volume,
        &receiver_node,
        &expected_device_uuid,
        expected_store_generation,
        &token,
        size,
        chunk_size,
        &chunks,
    )
    .map_err(|e| match e {
        EncodeError::Invalid(why) => DecodeError::Invalid(why),
        EncodeError::TooLarge(n) => DecodeError::TooLarge(n),
    })?;
    Ok(Frame::HelloIdentity {
        version,
        profile,
        mode,
        req,
        epoch,
        session,
        first_epoch,
        volume,
        receiver_node,
        expected_device_uuid,
        expected_store_generation,
        token,
        size,
        chunk_size,
        chunks,
    })
}

fn decode_uncertain_rows(r: &mut R<'_>) -> Result<Vec<(u32, Vec<Extent>)>, DecodeError> {
    let n = r.u32()? as usize;
    if n > MAX_CHUNKS {
        return Err(DecodeError::Invalid("too many uncertain chunks"));
    }
    if n > r.0.len() / 8 {
        return Err(DecodeError::Truncated);
    }
    let mut uncertain = Vec::new();
    uncertain
        .try_reserve_exact(n)
        .map_err(|_| DecodeError::Invalid("Fenced allocation failed"))?;
    let mut total = 0usize;
    let mut previous_chunk = None;
    for _ in 0..n {
        let chunk = r.u32()?;
        if previous_chunk.is_some_and(|previous| previous >= chunk) {
            return Err(DecodeError::Invalid("uncertain chunks are not ordered"));
        }
        previous_chunk = Some(chunk);
        let m = r.u32()? as usize;
        total = total
            .checked_add(m)
            .ok_or(DecodeError::Invalid("uncertain extent count overflow"))?;
        if total > MAX_UNCERTAIN {
            return Err(DecodeError::Invalid("too many uncertain extents"));
        }
        if m > r.0.len() / 8 {
            return Err(DecodeError::Truncated);
        }
        let mut exts = Vec::new();
        exts.try_reserve_exact(m)
            .map_err(|_| DecodeError::Invalid("Fenced allocation failed"))?;
        let mut previous_end = None;
        for _ in 0..m {
            let ext = r.any_ext()?;
            if previous_end.is_some_and(|previous| previous > ext.start) {
                return Err(DecodeError::Invalid(
                    "uncertain extents overlap or are unordered",
                ));
            }
            previous_end = Some(ext.start + ext.len);
            exts.push(ext);
        }
        uncertain.push((chunk, exts));
    }
    Ok(uncertain)
}

fn decode_fenced_identity(body: &[u8]) -> Result<Frame, DecodeError> {
    let mut r = R(body);
    let t = r.u8()?;
    if t != tag::FENCED_IDENTITY {
        return Err(DecodeError::Invalid("FencedIdentity tag"));
    }
    let req = r.u64()?;
    let mut actual_device_uuid = [0; 16];
    actual_device_uuid.copy_from_slice(r.take(16)?);
    let actual_store_generation = r.u64()?;
    let epoch = r.u64()?;
    let session = r.u64()?;
    if actual_store_generation == 0 || epoch == 0 || session == 0 {
        return Err(DecodeError::Invalid("FencedIdentity identity is zero"));
    }
    if !nonzero_uuid(&actual_device_uuid) {
        return Err(DecodeError::Invalid("FencedIdentity store UUID"));
    }
    let uncertain = decode_uncertain_rows(&mut r)?;
    if !r.0.is_empty() {
        return Err(DecodeError::Invalid("trailing bytes"));
    }
    let extents = uncertain.iter().map(|(_, exts)| exts.len()).sum();
    let expected = fenced_identity_body_len(uncertain.len(), extents).map_err(|e| match e {
        EncodeError::Invalid(why) => DecodeError::Invalid(why),
        EncodeError::TooLarge(n) => DecodeError::TooLarge(n),
    })?;
    if body.len() != expected {
        return Err(DecodeError::Invalid("FencedIdentity body length"));
    }
    Ok(Frame::FencedIdentity {
        req,
        actual_device_uuid,
        actual_store_generation,
        epoch,
        session,
        uncertain,
    })
}

struct R<'a>(&'a [u8]);

impl<'a> R<'a> {
    fn take(&mut self, n: usize) -> Result<&'a [u8], DecodeError> {
        if self.0.len() < n {
            return Err(DecodeError::Truncated);
        }
        let (a, b) = self.0.split_at(n);
        self.0 = b;
        Ok(a)
    }
    fn u8(&mut self) -> Result<u8, DecodeError> {
        Ok(self.take(1)?[0])
    }
    fn u16(&mut self) -> Result<u16, DecodeError> {
        Ok(u16::from_le_bytes(self.take(2)?.try_into().expect("2")))
    }
    fn u32(&mut self) -> Result<u32, DecodeError> {
        Ok(u32::from_le_bytes(self.take(4)?.try_into().expect("4")))
    }
    fn u64(&mut self) -> Result<u64, DecodeError> {
        Ok(u64::from_le_bytes(self.take(8)?.try_into().expect("8")))
    }
    /// An extent used for I/O: 1 to MAX_BLOCKS blocks, not wrapping.
    fn ext(&mut self) -> Result<Extent, DecodeError> {
        let x = self.any_ext()?;
        if x.len > MAX_BLOCKS {
            return Err(DecodeError::Invalid("extent too long"));
        }
        Ok(x)
    }
    /// An extent of any non-zero length, not wrapping.
    fn any_ext(&mut self) -> Result<Extent, DecodeError> {
        let start = self.u32()?;
        let len = self.u32()?;
        if len == 0 || start.checked_add(len).is_none() {
            return Err(DecodeError::Invalid("extent"));
        }
        Ok(Extent { start, len })
    }
    fn version(&mut self) -> Result<Version, DecodeError> {
        Ok(Version {
            epoch: self.u64()?,
            seq: self.u64()?,
        })
    }
    fn short_bytes(&mut self) -> Result<&'a [u8], DecodeError> {
        let n = self.u16()? as usize;
        self.take(n)
    }
    fn record_refs(&mut self) -> Result<Vec<RecordRef>, DecodeError> {
        let n = self.u8()? as usize;
        if n > MAX_RECORD_REFS {
            return Err(DecodeError::Invalid("too many stores in a record"));
        }
        let mut refs = Vec::with_capacity(n);
        for _ in 0..n {
            let node = std::str::from_utf8(self.short_bytes()?)
                .map_err(|_| DecodeError::Invalid("node id is not UTF-8"))?;
            if !valid_identity_id(node) {
                return Err(DecodeError::Invalid("node id of a record"));
            }
            let mut store = [0; 16];
            store.copy_from_slice(self.take(16)?);
            refs.push(RecordRef {
                node: node.to_string(),
                store,
            });
        }
        if !valid_record_refs(&refs) {
            return Err(DecodeError::Invalid("store of a record"));
        }
        Ok(refs)
    }
    /// Exactly the extent's payload, and nothing after it.
    fn data(&mut self, ext: Extent) -> Result<Vec<u8>, DecodeError> {
        let n = ext.len as usize * BLOCK;
        if self.0.len() != n {
            return Err(DecodeError::Invalid(
                "payload size does not match the extent",
            ));
        }
        Ok(self.take(n)?.to_vec())
    }
    fn rest(&mut self) -> &'a [u8] {
        std::mem::take(&mut self.0)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn samples() -> Vec<Frame> {
        let ext = Extent { start: 3, len: 2 };
        vec![
            Frame::Hello {
                req: 1,
                epoch: 7,
                session: 2,
                volume: "pvc-0b1c".into(),
                token: vec![9; 90],
                size: 64 << 30,
                chunk_size: 256 << 20,
                chunks: vec![0, 3, 255],
            },
            Frame::Heartbeat { req: 2 },
            Frame::Write {
                req: 3,
                chunk: 5,
                ext,
                version: Version { epoch: 7, seq: 40 },
                prune: Some(Version { epoch: 7, seq: 38 }),
                data: (0..2 * BLOCK).map(|i| i as u8).collect::<Vec<u8>>().into(),
            },
            Frame::Write {
                req: 4,
                chunk: 5,
                ext: Extent { start: 0, len: 1 },
                version: Version { epoch: 7, seq: 41 },
                prune: None,
                data: vec![1; BLOCK].into(),
            },
            Frame::Read {
                req: 5,
                chunk: 1,
                ext,
            },
            Frame::BeginResync { req: 6, chunk: 4 },
            Frame::Settle {
                req: 12,
                chunk: 4,
                below: Version { epoch: 7, seq: 90 },
            },
            Frame::Copy {
                req: 7,
                chunk: 4,
                ext,
                data: vec![2; 2 * BLOCK].into(),
            },
            Frame::Digest {
                req: 13,
                chunk: 1,
                ext: Extent {
                    start: 0,
                    len: MAX_DIGEST_BLOCKS,
                },
            },
            // A whole 256 MiB chunk: longer than an I/O, as resync probes are.
            Frame::Mapped {
                req: 15,
                chunk: 1,
                ext: Extent {
                    start: 0,
                    len: MAX_MAPPED_BLOCKS,
                },
            },
            Frame::Discard {
                req: 16,
                chunk: 1,
                ext,
            },
            Frame::Digests {
                req: 14,
                sums: vec![None, Some(0xdead_beef)],
            },
            Frame::Mappings {
                req: 17,
                exts: vec![ext, Extent { start: 4, len: 2 }],
            },
            Frame::Fenced {
                req: 8,
                uncertain: vec![
                    (0, vec![]),
                    (
                        3,
                        vec![
                            ext,
                            Extent {
                                start: 100,
                                len: 65_536,
                            },
                        ],
                    ),
                ],
            },
            Frame::Ok { req: 9 },
            Frame::Data {
                req: 10,
                data: vec![3; BLOCK],
            },
            Frame::Stale {
                req: 11,
                fenced: 12,
            },
            Frame::NotHeld {
                req: 18,
                chunk: 5,
                epoch: 7,
                isr_ver: 4,
                replicas: vec![record_ref("fl-a", 1), record_ref("fl-c", 1)],
                isr: vec![record_ref("fl-a", 1)],
            },
            Frame::Refused {
                reason: "token names another node".into(),
            },
        ]
    }

    fn record_ref(node: &str, store: u8) -> RecordRef {
        RecordRef {
            node: node.into(),
            store: [store; 16],
        }
    }

    /// Sixteen stores fit in each list; a record past a limit is neither sent nor accepted.
    #[test]
    fn not_held_limits() {
        let frame = |refs: Vec<RecordRef>| Frame::NotHeld {
            req: 1,
            chunk: 2,
            epoch: 3,
            isr_ver: 4,
            replicas: refs.clone(),
            isr: refs,
        };
        // As `encode`, without its checks.
        let raw = |refs: &[RecordRef]| {
            let mut w = W(vec![tag::NOT_HELD]);
            w.u64(1);
            w.u32(2);
            w.u64(3);
            w.u64(4);
            for _ in 0..2 {
                w.u8(refs.len() as u8);
                for r in refs {
                    w.short_bytes(r.node.as_bytes());
                    w.0.extend_from_slice(&r.store);
                }
            }
            w.0
        };
        // The count is refused before what it counts is read.
        let mut many = raw(&[]);
        many.truncate(many.len() - 2);
        many.push(17);
        let why = Err(DecodeError::Invalid("too many stores in a record"));
        assert_eq!(Frame::decode_v4(&many), why);
        let longest = "n".repeat(128);
        let full: Vec<_> = (1..=16).map(|i| record_ref(&longest, i)).collect();
        let sent = frame(full.clone()).encode_checked().unwrap();
        assert_eq!(sent[4..], raw(&full));
        assert_eq!(Frame::decode_v4(&sent[4..]), Ok(frame(full.clone())));
        // The same node may be named with two stores, during a replacement.
        assert!(valid_record_refs(&[
            record_ref("fl-b", 1),
            record_ref("fl-b", 2)
        ]));
        for bad in [
            [full.clone(), vec![record_ref("m", 1)]].concat(),
            vec![record_ref("", 1)],
            vec![record_ref(&"n".repeat(129), 1)],
            vec![record_ref("a b", 1)],
            vec![record_ref("fl-a", 0)],
            vec![record_ref("fl-a", 1), record_ref("fl-a", 1)],
        ] {
            assert!(Frame::decode_v4(&raw(&bad)).is_err(), "accepted {bad:?}");
            assert!(frame(bad).encode_checked().is_err());
        }
        let mut not_utf8 = raw(&[record_ref("fl-a", 1)]);
        not_utf8[1 + 8 + 4 + 8 + 8 + 1 + 2] = 0xff;
        assert!(Frame::decode_v4(&not_utf8).is_err());
        let trailing = [raw(&full), vec![0]].concat();
        assert!(Frame::decode_v4(&trailing).is_err());
    }

    #[test]
    fn not_held_is_no_request() {
        let frame = Frame::NotHeld {
            req: 1,
            chunk: 0,
            epoch: 1,
            isr_ver: 1,
            replicas: Vec::new(),
            isr: Vec::new(),
        };
        assert!(crate::session::check_request(&frame).is_err());
        let profile = flaminio_repl::types::Profile::Ordinary;
        assert!(crate::session::check_request_identity(profile, &frame).is_err());
    }

    #[test]
    fn round_trip() {
        for f in samples() {
            let b = f.encode_checked().unwrap();
            assert_eq!(b, f.encode(), "existing wire encoding changed");
            let n = Frame::body_len(b[..4].try_into().unwrap()).unwrap();
            assert_eq!(n, b.len() - 4);
            assert_eq!(Frame::decode(&b[4..]).unwrap(), f);
        }
    }

    fn fenced_header(rows: u32) -> Vec<u8> {
        let mut body = vec![tag::FENCED];
        body.extend_from_slice(&7u64.to_le_bytes());
        body.extend_from_slice(&rows.to_le_bytes());
        body
    }

    /// Construct untrusted wire bytes without invoking either encoder's validation.
    fn raw_fenced(rows: &[(u32, Vec<Extent>)]) -> Vec<u8> {
        let mut body = fenced_header(u32::try_from(rows.len()).unwrap());
        for (chunk, exts) in rows {
            body.extend_from_slice(&chunk.to_le_bytes());
            body.extend_from_slice(&u32::try_from(exts.len()).unwrap().to_le_bytes());
            for ext in exts {
                body.extend_from_slice(&ext.start.to_le_bytes());
                body.extend_from_slice(&ext.len.to_le_bytes());
            }
        }
        body
    }

    fn decode_work(body: &[u8]) -> (Result<Frame, DecodeError>, FencedDecodeWork) {
        FENCED_DECODE_WORK.with(|work| work.set(FencedDecodeWork::default()));
        let decoded = Frame::decode(body);
        (decoded, FENCED_DECODE_WORK.with(std::cell::Cell::get))
    }

    #[test]
    fn fenced_body_length_and_arithmetic_boundaries() {
        assert_eq!(fenced_body_len(0, 0), Ok(13));
        assert_eq!(fenced_body_len(MAX_CHUNKS, MAX_UNCERTAIN), Ok(1_048_589));
        assert_eq!(MAX_BODY - 1_048_589, 115);
        let words = (MAX_BODY - 13) / 8;
        assert_eq!(fenced_body_len(words, 0), Ok(13 + 8 * words));
        assert_eq!(
            fenced_body_len(words + 1, 0),
            Err(EncodeError::TooLarge(13 + 8 * (words + 1)))
        );
        for (rows, extents) in [
            (usize::MAX, 0),
            (0, usize::MAX),
            (usize::MAX / 8, usize::MAX / 8),
            (usize::MAX / 8, 0),
        ] {
            assert_eq!(
                fenced_body_len(rows, extents),
                Err(EncodeError::Invalid("Fenced body length overflow"))
            );
        }
    }

    #[test]
    fn fenced_maximum_shapes_roundtrip_with_linear_decode_work() {
        // Independently saturate rows and extents, then saturate both together. Empty held
        // rows count too; the last case is the exact N=T=B body-size proof.
        for (rows, extents) in [
            (MAX_CHUNKS, 0),
            (1, MAX_UNCERTAIN),
            (MAX_CHUNKS, MAX_UNCERTAIN),
        ] {
            let uncertain = if rows == 1 {
                vec![(
                    0,
                    (0..extents as u32).map(|i| Extent::new(i * 2, 1)).collect(),
                )]
            } else {
                (0..rows as u32)
                    .map(|chunk| {
                        (
                            chunk,
                            if extents == 0 {
                                vec![]
                            } else {
                                vec![Extent::new(0, 1)]
                            },
                        )
                    })
                    .collect()
            };
            let frame = Frame::Fenced { req: 7, uncertain };
            let encoded = frame.encode_checked().unwrap();
            assert_eq!(encoded.len() - 4, 13 + 8 * rows + 8 * extents);
            assert_eq!(
                Frame::body_len(encoded[..4].try_into().unwrap()),
                Ok(encoded.len() - 4)
            );
            let (decoded, work) = decode_work(&encoded[4..]);
            let decoded = decoded.unwrap();
            assert_eq!(decoded, frame);
            assert_eq!(decoded.encode_checked().unwrap(), encoded);
            assert_eq!(
                work,
                FencedDecodeWork {
                    rows,
                    extents,
                    row_slots: rows,
                    extent_slots: extents,
                    reserves: rows + 1,
                }
            );
        }
    }

    #[test]
    fn fenced_shape_is_checked_in_both_directions() {
        let invalid = [
            (
                "uncertain chunks are not ordered",
                vec![(4, vec![]), (4, vec![])],
            ),
            (
                "uncertain chunks are not ordered",
                vec![(4, vec![]), (3, vec![])],
            ),
            (
                "uncertain extent",
                vec![(0, vec![Extent { start: 0, len: 0 }])],
            ),
            (
                "uncertain extent",
                vec![(
                    0,
                    vec![Extent {
                        start: u32::MAX,
                        len: 1,
                    }],
                )],
            ),
            (
                "uncertain extent",
                vec![(
                    0,
                    vec![Extent {
                        start: u32::MAX - 1,
                        len: 2,
                    }],
                )],
            ),
            (
                "uncertain extents overlap or are unordered",
                vec![(0, vec![Extent::new(2, 4), Extent::new(4, 1)])],
            ),
            (
                "uncertain extents overlap or are unordered",
                vec![(0, vec![Extent::new(2, 1), Extent::new(2, 1)])],
            ),
            (
                "uncertain extents overlap or are unordered",
                vec![(0, vec![Extent::new(4, 1), Extent::new(2, 1)])],
            ),
        ];
        for (reason, uncertain) in invalid {
            let body = raw_fenced(&uncertain);
            let frame = Frame::Fenced { req: 7, uncertain };
            assert_eq!(frame.encode_checked(), Err(EncodeError::Invalid(reason)));
            let decode_reason = if reason == "uncertain extent" {
                "extent"
            } else {
                reason
            };
            assert_eq!(
                Frame::decode(&body),
                Err(DecodeError::Invalid(decode_reason))
            );
        }
    }

    #[test]
    fn fenced_whole_chunk_and_adjacent_extents_are_legal() {
        // Fenced ranges are independent of the 256-block I/O limit and chunk geometry.
        let frame = Frame::Fenced {
            req: 7,
            uncertain: vec![
                (0, vec![]),
                (1, vec![Extent::new(0, 262_144)]),
                (
                    2,
                    vec![Extent::new(2, 2), Extent::new(4, 1), Extent::new(100, 3)],
                ),
                (u32::MAX, vec![Extent::new(u32::MAX - 1, 1)]),
            ],
        };
        let encoded = frame.encode_checked().unwrap();
        assert_eq!(Frame::decode(&encoded[4..]), Ok(frame));
    }

    #[test]
    fn fenced_count_one_over_is_refused_in_both_directions() {
        for (reason, uncertain) in [
            (
                "too many uncertain chunks",
                (0..=MAX_CHUNKS as u32)
                    .map(|chunk| (chunk, vec![]))
                    .collect(),
            ),
            (
                "too many uncertain extents",
                vec![(
                    0,
                    (0..=MAX_UNCERTAIN as u32)
                        .map(|i| Extent::new(i * 2, 1))
                        .collect(),
                )],
            ),
            (
                "too many uncertain extents",
                vec![
                    (
                        0,
                        (0..MAX_UNCERTAIN as u32)
                            .map(|i| Extent::new(i * 2, 1))
                            .collect(),
                    ),
                    (1, vec![Extent::new(0, 1)]),
                ],
            ),
        ] {
            let body = raw_fenced(&uncertain);
            let frame = Frame::Fenced { req: 7, uncertain };
            assert_eq!(frame.encode_checked(), Err(EncodeError::Invalid(reason)));
            assert_eq!(Frame::decode(&body), Err(DecodeError::Invalid(reason)));
        }
    }

    #[test]
    fn fenced_decoder_bounds_counts_and_wire_before_reserving() {
        for rows in [MAX_CHUNKS as u32 + 1, u32::MAX] {
            let (decoded, work) = decode_work(&fenced_header(rows));
            assert_eq!(
                decoded,
                Err(DecodeError::Invalid("too many uncertain chunks"))
            );
            assert_eq!(work, FencedDecodeWork::default());
        }
        for rows in [1, MAX_CHUNKS as u32] {
            let (decoded, work) = decode_work(&fenced_header(rows));
            assert_eq!(decoded, Err(DecodeError::Truncated));
            assert_eq!(work, FencedDecodeWork::default());
        }
        for extents in [MAX_UNCERTAIN as u32, MAX_UNCERTAIN as u32 + 1, u32::MAX] {
            let mut body = fenced_header(1);
            body.extend_from_slice(&0u32.to_le_bytes());
            body.extend_from_slice(&extents.to_le_bytes());
            let (decoded, work) = decode_work(&body);
            let expected = if extents == MAX_UNCERTAIN as u32 {
                DecodeError::Truncated
            } else {
                DecodeError::Invalid("too many uncertain extents")
            };
            assert_eq!(decoded, Err(expected));
            assert_eq!(
                work,
                FencedDecodeWork {
                    rows: 1,
                    row_slots: 1,
                    reserves: 1,
                    ..Default::default()
                }
            );
        }
        // Aggregate one-over must stop before reserving the second row's extents, even
        // though the first row used the entire permitted extent budget.
        let mut body = raw_fenced(&[
            (
                0,
                (0..MAX_UNCERTAIN as u32)
                    .map(|i| Extent::new(i * 2, 1))
                    .collect(),
            ),
            (1, vec![Extent::new(0, 1)]),
        ]);
        body.truncate(body.len() - 8);
        let (decoded, work) = decode_work(&body);
        assert_eq!(
            decoded,
            Err(DecodeError::Invalid("too many uncertain extents"))
        );
        assert_eq!(
            work,
            FencedDecodeWork {
                rows: 2,
                extents: MAX_UNCERTAIN,
                row_slots: 2,
                extent_slots: MAX_UNCERTAIN,
                reserves: 2,
            }
        );
    }

    #[test]
    fn fenced_body_overflow_trailing_bytes_and_truncations_are_refused() {
        let (decoded, work) = decode_work(&vec![0; MAX_BODY + 1]);
        assert_eq!(decoded, Err(DecodeError::TooLarge(MAX_BODY + 1)));
        assert_eq!(work, FencedDecodeWork::default());
        assert_eq!(
            Frame::body_len(u32::MAX.to_le_bytes()),
            Err(DecodeError::TooLarge(u32::MAX as usize))
        );
        let mut body = raw_fenced(&[(0, vec![]), (3, vec![Extent::new(0, 262_144)])]);
        for cut in 0..body.len() {
            assert!(
                Frame::decode(&body[..cut]).is_err(),
                "accepted cut at {cut}"
            );
        }
        body.push(0);
        assert_eq!(
            Frame::decode(&body),
            Err(DecodeError::Invalid("trailing bytes"))
        );
    }

    #[test]
    fn retained_f09_real_core_workloads_roundtrip_conservatively() {
        use flaminio_repl::msg::{Request, Response, ToReplica};
        use flaminio_repl::replica::{Action, ReplicaCore, UNCERTAINTY_BUDGET};

        // Preserve the exact safe in-memory audit probes, including same-epoch reconnect:
        // docs/audits/2026-11-12/repro/fenced.rs.txt. No disk or large payload is needed.
        for (chunks, writes_per_chunk) in [(1, 65_537), (2, 65_543)] {
            let mut core = ReplicaCore::default();
            for chunk in 0..chunks {
                core.add_chunk(1, chunk, 262_144).unwrap();
            }
            let mut message = ToReplica {
                vol: 1,
                epoch: 1,
                session: 1,
                req: 1,
                body: Request::<()>::Hello {
                    chunks: (0..chunks).collect(),
                },
            };
            assert!(matches!(core.handle(&message), Action::Fence { .. }));
            for chunk in 0..chunks {
                for i in 0..writes_per_chunk {
                    message.req += 1;
                    message.body = Request::Write {
                        chunk,
                        ext: Extent::new(i * 2, 1),
                        data: (),
                        version: Version {
                            epoch: 1,
                            seq: message.req,
                        },
                        prune: None,
                    };
                    assert!(matches!(core.handle(&message), Action::Write { .. }));
                }
            }
            let stats = core.uncertainty_stats(1);
            assert!(stats.chunks + stats.records <= UNCERTAINTY_BUDGET as usize);
            message.session = 2;
            message.req += 1;
            message.body = Request::Hello {
                chunks: (0..chunks).collect(),
            };
            let Action::Fence {
                reply: Response::Fenced { uncertain },
                ..
            } = core.handle(&message)
            else {
                panic!("same-epoch reconnect did not return Fenced");
            };
            let frame = Frame::Fenced {
                req: message.req,
                uncertain,
            };
            let encoded = frame.encode_checked().unwrap();
            assert!(encoded.len() - 4 <= MAX_BODY);
            let decoded = Frame::decode(&encoded[4..]).unwrap();
            assert_eq!(decoded, frame);
            let Frame::Fenced { uncertain, .. } = decoded else {
                unreachable!()
            };
            assert_eq!(uncertain.len(), chunks as usize);
            assert!(uncertain.iter().map(|(_, exts)| exts.len()).sum::<usize>() <= MAX_UNCERTAIN);
            for (chunk, (reported_chunk, exts)) in (0..chunks).zip(&uncertain) {
                assert_eq!(*reported_chunk, chunk);
                assert_eq!(exts, &[Extent::new(0, 262_144)]);
                // Independent exact write shadow: every originally affected block remains
                // covered, including those retained after the first coarsening.
                for i in 0..writes_per_chunk {
                    let block = i * 2;
                    assert!(
                        exts.iter()
                            .any(|ext| ext.start <= block && block < ext.start + ext.len)
                    );
                }
            }
        }
    }

    /// Every truncation of every frame is refused without a panic.
    #[test]
    fn truncations_are_refused() {
        for f in samples() {
            let b = f.encode();
            for cut in 4..b.len() {
                assert!(
                    Frame::decode(&b[4..cut]).is_err(),
                    "frame {:?}... accepted when cut at {cut}",
                    &b[4..b.len().min(24)]
                );
            }
        }
    }

    #[test]
    fn malformed_frames_are_refused() {
        let bad: Vec<Vec<u8>> = vec![
            vec![200],                                                      // unknown type
            [vec![tag::OK], 1u64.to_le_bytes().to_vec(), vec![0]].concat(), // trailing byte
            // A write whose payload is one byte short of its extent.
            {
                let mut b = samples()[2].encode()[4..].to_vec();
                b.pop();
                b
            },
            // An empty extent, and one that wraps.
            [
                vec![tag::READ],
                1u64.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
            ]
            .concat(),
            [
                vec![tag::READ],
                1u64.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                u32::MAX.to_le_bytes().to_vec(),
                2u32.to_le_bytes().to_vec(),
            ]
            .concat(),
            // An extent longer than an I/O may be.
            [
                vec![tag::READ],
                1u64.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                (MAX_BLOCKS + 1).to_le_bytes().to_vec(),
            ]
            .concat(),
            // A probe and a digest request longer than their limits.
            [
                vec![tag::MAPPED],
                1u64.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                (MAX_MAPPED_BLOCKS + 1).to_le_bytes().to_vec(),
            ]
            .concat(),
            [
                vec![tag::DIGEST],
                1u64.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                (MAX_DIGEST_BLOCKS + 1).to_le_bytes().to_vec(),
            ]
            .concat(),
            // A bad prune flag.
            {
                let mut b = samples()[3].encode()[4..].to_vec();
                b[1 + 8 + 4 + 8 + 16] = 7;
                b
            },
            // Data that is not whole blocks.
            [vec![tag::DATA], 1u64.to_le_bytes().to_vec(), vec![0; 100]].concat(),
            // A Fenced reply claiming more extents than allowed.
            [
                vec![tag::FENCED],
                1u64.to_le_bytes().to_vec(),
                1u32.to_le_bytes().to_vec(),
                0u32.to_le_bytes().to_vec(),
                ((MAX_UNCERTAIN + 1) as u32).to_le_bytes().to_vec(),
            ]
            .concat(),
        ];
        for b in bad {
            assert!(
                Frame::decode(&b).is_err(),
                "accepted {:?}",
                &b[..b.len().min(24)]
            );
        }
        assert_eq!(
            Frame::body_len(((MAX_BODY + 1) as u32).to_le_bytes()),
            Err(DecodeError::TooLarge(MAX_BODY + 1))
        );
        assert_eq!(Frame::body_len([0; 4]), Err(DecodeError::Truncated));
    }

    fn hex(s: &str) -> Vec<u8> {
        (0..s.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&s[i..i + 2], 16).unwrap())
            .collect()
    }

    fn ordinary_hello() -> Frame {
        Frame::HelloIdentity {
            version: 4,
            profile: 0,
            mode: 0,
            req: 1,
            epoch: 2,
            session: 3,
            first_epoch: 1,
            volume: "v".into(),
            receiver_node: "n".into(),
            expected_device_uuid: {
                let mut u = [0; 16];
                u[15] = 1;
                u
            },
            expected_store_generation: 1,
            token: vec![0],
            size: 1 << 20,
            chunk_size: 1 << 20,
            chunks: vec![0],
        }
    }

    #[test]
    fn identity_v4_shared_vectors_round_trip_and_legacy_refuse() {
        let vectors = [
            (
                "5e0000003204000000010000000000000002000000000000000300000000000000010000000000000001007601006e000000000000000000000000000000010100000000000000010000000010000000000000001000000000000100000000000000",
                ordinary_hello(),
            ),
            (
                "5e0000003204000100010000000000000002000000000000000300000000000000010000000000000001007601006e000000000000000000000000000000010100000000000000010000000010000000000000001000000000000100000000000000",
                {
                    let mut f = ordinary_hello();
                    if let Frame::HelloIdentity { profile, .. } = &mut f {
                        *profile = 1;
                    }
                    f
                },
            ),
            (
                "5e0000003204000203010000000000000002000000000000000300000000000000010000000000000001007601006e000000000000000000000000000000010100000000000000010000000010000000000000001000000000000100000000000000",
                {
                    let mut f = ordinary_hello();
                    if let Frame::HelloIdentity { profile, mode, .. } = &mut f {
                        *profile = 2;
                        *mode = 3;
                    }
                    f
                },
            ),
            (
                "3d00000051010000000000000000000000000000000000000000000001010000000000000002000000000000000300000000000000010000000000000000000000",
                Frame::FencedIdentity {
                    req: 1,
                    actual_device_uuid: {
                        let mut u = [0; 16];
                        u[15] = 1;
                        u
                    },
                    actual_store_generation: 1,
                    epoch: 2,
                    session: 3,
                    uncertain: vec![(0, vec![])],
                },
            ),
        ];
        for (want, frame) in vectors {
            let encoded = frame.encode_checked().unwrap();
            assert_eq!(encoded, hex(want), "vector bytes");
            assert_eq!(Frame::decode_v4(&encoded[4..]).unwrap(), frame);
            assert!(
                Frame::decode(&encoded[4..]).is_err()
                    || matches!(
                        frame,
                        Frame::FencedIdentity { .. } | Frame::HelloIdentity { .. }
                    )
            );
        }
        let hello = samples()[0].encode();
        assert!(Frame::decode_v4(&hello[4..]).is_err(), "legacy Hello");
        let fenced = samples()
            .iter()
            .find(|f| matches!(f, Frame::Fenced { .. }))
            .unwrap()
            .encode();
        assert!(Frame::decode_v4(&fenced[4..]).is_err(), "legacy Fenced");
        let mut bad = ordinary_hello().encode_checked().unwrap();
        bad[5] = 3; // version 3
        assert!(Frame::decode_v4(&bad[4..]).is_err());
        let mut zero = ordinary_hello();
        if let Frame::HelloIdentity {
            expected_device_uuid,
            ..
        } = &mut zero
        {
            *expected_device_uuid = [0; 16];
        }
        assert!(zero.encode_checked().is_err());
        let mut trailing = ordinary_hello().encode_checked().unwrap();
        trailing.push(0);
        assert!(Frame::decode_v4(&trailing[4..]).is_err());
    }

    /// The string at `key` of the shared fixture, whose keys are unique.
    fn fixture<'a>(raw: &'a str, key: &str) -> &'a str {
        let needle = format!("\"{key}\": \"");
        let start = raw.find(&needle).unwrap_or_else(|| panic!("missing {key}")) + needle.len();
        &raw[start..start + raw[start..].find('"').unwrap()]
    }

    fn keys<'a>(raw: &'a str, section: &str) -> Vec<&'a str> {
        let start = raw.find(&format!("\"{section}\": {{")).unwrap();
        let body = &raw[start..start + raw[start..].find('}').unwrap()];
        body.lines()
            .skip(1)
            .filter_map(|l| l.trim().strip_prefix('"')?.split('"').next())
            .collect()
    }

    fn shared_fixture() -> String {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../api/testdata/replica-identity-v4.json");
        std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("{}: {e}", path.display()))
    }

    #[test]
    fn identity_v4_shared_json_vectors_match_codec() {
        let raw = shared_fixture();
        let vectors = keys(&raw, "vectors");
        assert_eq!(vectors.len(), 8);
        for key in vectors {
            let bytes = hex(fixture(&raw, key));
            let frame = Frame::decode_v4(&bytes[4..]).unwrap_or_else(|e| panic!("{key}: {e}"));
            assert_eq!(frame.encode_checked().unwrap(), bytes, "{key}");
            assert!(
                Frame::decode(&bytes[4..]).is_err(),
                "{key}: legacy decoder accepted identity bytes"
            );
        }
        let refused = keys(&raw, "refused");
        assert_eq!(refused.len(), 18);
        for key in refused {
            let bytes = hex(fixture(&raw, key));
            assert!(Frame::decode_v4(&bytes[4..]).is_err(), "{key} was accepted");
        }
    }

    #[test]
    fn identity_v4_shared_maximal_frames_match_codec() {
        let raw = shared_fixture();
        for (key, p, m, first, n) in [
            ("max_ordinary0", 0, 0, 1, MAX_CHUNKS),
            ("max_snapshot1", 1, 0, 1, MAX_CHUNKS),
            ("max_roots2", 2, 3, 1, MAX_ROOT_CHUNKS),
            ("max_legacy_ordinary3", 3, 0, 0, MAX_CHUNKS),
            ("max_legacy_snapshot4", 4, 0, 0, MAX_CHUNKS),
        ] {
            let mut frame = ordinary_hello();
            if let Frame::HelloIdentity {
                profile,
                mode,
                first_epoch,
                volume,
                receiver_node,
                token,
                size,
                chunks,
                ..
            } = &mut frame
            {
                *size = 1 << 36;
                (*profile, *mode, *first_epoch) = (p, m, first);
                (*volume, *receiver_node) = ("v".repeat(128), "n".repeat(128));
                *token = vec![7; MAX_IDENTITY_TOKEN];
                *chunks = (0..n as u32).collect();
            }
            let bytes = frame.encode_checked().unwrap();
            let sum: String = ring::digest::digest(&ring::digest::SHA256, &bytes)
                .as_ref()
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect();
            assert_eq!(
                fixture(&raw, key),
                format!("{}:{sum}", bytes.len()),
                "{key}"
            );
            assert_eq!(Frame::decode_v4(&bytes[4..]).unwrap(), frame, "{key}");
            if let Frame::HelloIdentity { chunks, .. } = &mut frame {
                chunks.push(n as u32);
            }
            assert!(frame.encode_checked().is_err(), "{key}: one chunk too many");
        }
    }

    #[test]
    fn identity_v4_shared_tokens_verify_by_version() {
        let raw = shared_fixture();
        let key = crate::token::TokenKey::from_raw(&hex(fixture(&raw, "public_key"))).unwrap();
        // (token, a legacy session accepts it, an identity session accepts it)
        for (name, legacy, identity) in [
            ("token_v1", true, false),
            ("token_v2", true, true),
            ("token_v3", false, true),
            ("token_v3_max", false, true),
            ("token_v3_zero_lid", false, false),
        ] {
            let token = hex(fixture(&raw, name));
            assert_eq!(key.verify(&token).is_ok(), legacy, "{name}");
            assert_eq!(key.verify_identity(&token).is_ok(), identity, "{name}");
            let mut forged = token.clone();
            forged[8] ^= 1;
            assert!(key.verify_identity(&forged).is_err(), "{name}: forged");
        }
        let largest = hex(fixture(&raw, "token_v3_max"));
        assert_eq!(largest.len(), crate::token::MAX_LEN_V3);
        assert_eq!(
            key.verify_identity(&largest).unwrap().legacy_incarnation,
            [5; 16]
        );
    }
}
