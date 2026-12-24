//! The fuzz harnesses, one function per target (docs/issues/4/design.md). Each
//! `fuzz_targets/<target>.rs` only calls its function, and the regression test below replays the
//! committed inputs of `regressions/<target>/` through the same function, on the stable toolchain.
//!
//! Nothing here may refer to `libfuzzer_sys`: that keeps libFuzzer out of the test binary.

use flaminio_format::checksum::crc32c;
use flaminio_format::consts::{BATCH_MAGIC, BLOCK_SIZE, GIB, MIB, SUPERBLOCK_MAGIC};
use flaminio_format::journal::{JournalPosition, JournalScanner};
use flaminio_format::layout::{Layout, LayoutParams};
use flaminio_format::meta::{
    BitmapKind, BitmapPage, CheckpointHeader, ChunkHeader, MapPage, PageTable,
};
use flaminio_format::page::{PAGE_PAYLOAD_LEN, PageType, new_page, payload_mut, seal};
use flaminio_format::superblock::Superblock;
use flaminio_net::frame::Frame;
use flaminio_net::token::{MAX_LEN as TOKEN_MAX_LEN, TokenKey};
use ring::signature::{Ed25519KeyPair, KeyPair};
use std::sync::LazyLock;

const NONCE: u64 = 1;
/// An Ed25519 signature's length, at the end of a capability token.
const SIGNATURE_LEN: usize = 64;

// What every input shares is built once, not per input.
static PAGES_LAYOUT: LazyLock<Layout> =
    LazyLock::new(|| Layout::compute(4 * GIB, LayoutParams::default()).unwrap());
static JOURNAL_LAYOUT: LazyLock<Layout> = LazyLock::new(|| {
    Layout::compute(
        GIB,
        LayoutParams {
            journal_size: Some(4 * MIB),
            ..Default::default()
        },
    )
    .unwrap()
});
static TOKEN_SIGNER: LazyLock<Ed25519KeyPair> =
    LazyLock::new(|| Ed25519KeyPair::from_seed_unchecked(&[7; 32]).expect("signing key"));
static TOKEN_KEY: LazyLock<TokenKey> =
    LazyLock::new(|| TokenKey::from_raw(TOKEN_SIGNER.public_key().as_ref()).expect("key"));

/// Superblock decoding. The input is used as a superblock with a repaired magic and CRC, so
/// mutations reach the field validation instead of dying at the checksum.
pub fn superblock(data: &[u8]) {
    let mut b = vec![0u8; BLOCK_SIZE];
    let n = data.len().min(BLOCK_SIZE);
    b[..n].copy_from_slice(&data[..n]);
    let _ = Superblock::decode(&b);
    b[0..8].copy_from_slice(&SUPERBLOCK_MAGIC);
    let crc = crc32c(&b[..BLOCK_SIZE - 4]);
    b[BLOCK_SIZE - 4..].copy_from_slice(&crc.to_le_bytes());
    let _ = Superblock::decode(&b);
}

/// Every metadata page decoder, with fuzzer-controlled payloads behind a valid header and CRC.
/// The first byte picks the decoder from eight fixed slots (`selector % 8`): a new decoder takes a
/// free slot, so a committed regression input keeps reaching the decoder it was saved for. The free
/// slots, 6 and 7, do nothing.
pub fn metadata_pages(data: &[u8]) {
    type Decode = fn(&[u8], u64, &Layout);
    let Some((&selector, rest)) = data.split_first() else {
        return;
    };
    // One table from slot to page type and decoder, so the two cannot get out of step.
    let (page_type, decode): (PageType, Decode) = match selector % 8 {
        0 => (PageType::Checkpoint, |b, offset, layout| {
            drop(CheckpointHeader::decode(b, NONCE, offset, layout))
        }),
        1 => (PageType::DataBitmap, |b, offset, _| {
            drop(BitmapPage::decode(b, BitmapKind::Data, NONCE, offset, 0))
        }),
        2 => (PageType::ChunkHeader, |b, offset, layout| {
            drop(ChunkHeader::decode(b, NONCE, offset, layout))
        }),
        3 => (PageType::PageTable, |b, offset, layout| {
            drop(PageTable::decode(b, NONCE, offset, layout, 0, 0))
        }),
        4 => (PageType::Map, |b, offset, layout| {
            drop(MapPage::decode(b, NONCE, offset, layout, 0, 0))
        }),
        5 => (PageType::PoolBitmap, |b, offset, _| {
            drop(BitmapPage::decode(b, BitmapKind::Pool, NONCE, offset, 0))
        }),
        _ => return,
    };
    let layout = &*PAGES_LAYOUT;
    let offset = layout.pool_pair_offset(0);
    let mut page = new_page();
    let n = rest.len().min(PAGE_PAYLOAD_LEN);
    payload_mut(&mut page)[..n].copy_from_slice(&rest[..n]);
    seal(&mut page, page_type, NONCE, 1, offset);
    decode(&page[..], offset, layout);
}

/// Journal replay over a fuzzer-controlled journal region. The first block is repaired into a
/// valid batch header for sequence 1, so mutations reach payload and record parsing.
pub fn journal(data: &[u8]) {
    let layout = &*JOURNAL_LAYOUT;
    // A fresh, zeroed image for every input: no input can leak into the next one.
    let mut dev = vec![0u8; (layout.journal_offset + layout.journal_size) as usize];
    let j = layout.journal_offset as usize;
    let n = data.len().min(layout.journal_size as usize);
    dev[j..j + n].copy_from_slice(&data[..n]);
    if n >= 64 {
        let h = &mut dev[j..j + 64];
        h[0..4].copy_from_slice(&BATCH_MAGIC);
        h[4..6].copy_from_slice(&1u16.to_le_bytes());
        h[8..16].copy_from_slice(&NONCE.to_le_bytes());
        h[16..24].copy_from_slice(&1u64.to_le_bytes());
        h[24..32].copy_from_slice(&0u64.to_le_bytes());
        let total = u32::from_le_bytes(h[32..36].try_into().unwrap());
        let payload_len = u32::from_le_bytes(h[36..40].try_into().unwrap()) as usize;
        if (total as usize) <= n && payload_len + 64 <= total as usize {
            let crc = crc32c(&dev[j + 64..j + 64 + payload_len]);
            dev[j + 44..j + 48].copy_from_slice(&crc.to_le_bytes());
        }
        let crc = crc32c(&dev[j..j + 60]);
        dev[j + 60..j + 64].copy_from_slice(&crc.to_le_bytes());
    }
    let scan = JournalScanner::new(&dev, layout, NONCE, JournalPosition { offset: 0, seq: 1 });
    for batch in scan.flatten() {
        for record in batch.records() {
            let _ = record;
        }
    }
}

/// Replication frames come from the network: decoding must never panic. Valid frames encode
/// canonically; Hello may decode structurally and then fail bounded semantic validation.
pub fn repl_frame(data: &[u8]) {
    // The length-prefix gate runs before body allocation in Conn::recv. Exercise it
    // independently without changing the existing body-input corpus grammar.
    if let Some(prefix) = data.get(..4) {
        let _ = Frame::body_len(prefix.try_into().expect("four-byte prefix"));
    }
    if let Ok(f) = Frame::decode(data)
        && !matches!(f, Frame::Refused { .. })
    {
        // Hello's wire decoder is structural; scalar and session-set validation happen
        // before accepting it. Hostile but structurally valid input need not be sendable.
        // Keep the stronger round trip for every semantically valid Hello and other frame.
        let valid = match &f {
            Frame::Hello {
                size,
                chunk_size,
                chunks,
                token,
                ..
            } => {
                let chunk_ok =
                    (1 << 20..=1 << 30).contains(chunk_size) && chunk_size.is_power_of_two();
                chunk_ok
                    && *size > 0
                    && size.is_multiple_of(*chunk_size)
                    && size / chunk_size <= 65_536
                    && token.len() <= TOKEN_MAX_LEN
                    && chunks.iter().all(|&c| u64::from(c) < size / chunk_size)
                    && chunks
                        .iter()
                        .collect::<std::collections::BTreeSet<_>>()
                        .len()
                        == chunks.len()
            }
            _ => true,
        };
        let encoded = f.encode_checked();
        if !valid {
            assert!(encoded.is_err(), "invalid Hello must be refused");
            return;
        }
        let b = encoded.expect("valid decoded frames must pass checked encoding");
        assert_eq!(&b[4..], data);
    }
    if let Ok(f) = Frame::decode_v4(data)
        && !matches!(f, Frame::Refused { .. })
    {
        let encoded = f.encode_checked();
        let b = encoded.expect("accepted v4 frames must pass checked encoding");
        assert_eq!(&b[4..], data);
    }
}

/// Capability tokens come from the network: verification must never panic. The input is verified
/// as it is (the length and signature checks), then signed as a token body, so mutations also
/// reach the claims parser behind the signature check, as the CRC repairs do for the on-disk
/// targets. The body is also signed as version 2 (the version byte set, docs/issues/30), so the
/// first epoch's rules are reached from every input without an unverified production API.
pub fn capability_token(data: &[u8]) {
    let _ = TOKEN_KEY.verify(data);
    // A body too long for any token is refused before its signature: not worth signing.
    if data.len() + SIGNATURE_LEN <= TOKEN_MAX_LEN {
        let mut token = data.to_vec();
        token.extend_from_slice(TOKEN_SIGNER.sign(data).as_ref());
        let _ = TOKEN_KEY.verify(&token);
        if data.len() > 4 {
            let mut v2 = data.to_vec();
            v2[4] = 2;
            v2.extend_from_slice(TOKEN_SIGNER.sign(&v2).as_ref());
            let _ = TOKEN_KEY.verify(&v2);
        }
    }
}

/// Pure bounded profile decoder; never probes or admits the fuzzing host.
pub fn clock_contract(data: &[u8]) {
    let _ = flaminio_io::clock::decode_contract(data);
}

/// Layout nonce32, FLCH134, exact FLCT. Repair both signatures and digest so
/// mutations reach authenticated fields and the nested capability decoder.
pub fn target_handoff(data: &[u8]) {
    use flaminio_net::handoff::{LEN, Purpose};
    if data.len() < 32 + LEN {
        return;
    }
    let nonce: &[u8; 32] = data[..32].try_into().unwrap();
    let handoff = &data[32..32 + LEN];
    let token = &data[32 + LEN..];
    for purpose in [Purpose::Normal, Purpose::Initialization] {
        let _ = TOKEN_KEY.verify_handoff(token, handoff, nonce, purpose);
        if token.len() < 64 || token.len() > TOKEN_MAX_LEN {
            continue;
        }
        let mut token = token[..token.len() - 64].to_vec();
        token.extend_from_slice(TOKEN_SIGNER.sign(&token).as_ref());
        let mut body = handoff[..LEN - 64].to_vec();
        body[38..70].copy_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
        body.extend_from_slice(TOKEN_SIGNER.sign(&body).as_ref());
        if let Ok(proof) = TOKEN_KEY.verify_handoff(&token, &body, nonce, purpose) {
            assert_eq!(proof.capability(), token);
            assert!(proof.is_current(nonce, purpose));
            assert_ne!(proof.claims().first_epoch, 0);
        }
    }
}

/// Verify raw tickets, then sign bounded arbitrary bodies so mutations reach every
/// authenticated FLCI claim. A valid ticket must never become an I/O capability.
pub fn initialization_ticket(data: &[u8]) {
    use flaminio_net::initialization::MAX_LEN;

    let _ = TOKEN_KEY.verify_initialization(data);
    if data.len() > MAX_LEN - SIGNATURE_LEN {
        return;
    }
    let mut ticket = data.to_vec();
    ticket.extend_from_slice(TOKEN_SIGNER.sign(data).as_ref());
    if let Ok(proof) = TOKEN_KEY.verify_initialization(&ticket) {
        let claims = proof.claims();
        assert!(proof.matches_operation(
            &claims.volume,
            claims.first_epoch,
            claims.epoch,
            &claims.node,
            &claims.operation,
            claims.profile,
        ));
        assert!(TOKEN_KEY.verify(&ticket).is_err());
    }
}

/// The exact socket text decoder, including conditional-detach lifetime fields. It performs
/// no registry access or proof verification and cannot qualify the fuzzing host.
pub fn control_request(data: &[u8]) {
    use flaminio_io::text::{Identity, decode_control};
    if let Ok(words) = decode_control(data) {
        let canonical = format!("{}\n", words.join(" "));
        assert_eq!(decode_control(canonical.as_bytes()).unwrap(), words);
        match words.as_slice() {
            ["attach-operation", volume, operation, token, handoff] => {
                assert!(flaminio_io::text::valid_volume(volume));
                assert!(flaminio_io::text::valid_operation(operation));
                for operand in [token, handoff] {
                    assert!(flaminio_io::text::decode_base64url(operand).is_some());
                }
            }
            ["attach-init", volume, operation, ticket, token, handoff] => {
                assert!(flaminio_io::text::valid_volume(volume));
                assert!(flaminio_io::text::valid_operation(operation));
                for operand in [ticket, token, handoff] {
                    assert!(flaminio_io::text::decode_base64url(operand).is_some());
                }
            }
            [
                "attachment-status" | "initialization-status",
                volume,
                operation,
            ] => {
                assert!(flaminio_io::text::valid_volume(volume));
                assert!(flaminio_io::text::valid_operation(operation));
            }
            _ => {}
        }
        if let ["detach-device", _, identity @ ..] = words.as_slice() {
            let decoded = Identity::parse(identity).expect("validated detach identity");
            assert_ne!(decoded.first_epoch, 0);
            assert_ne!(decoded.generation, 0);
            assert_ne!(decoded.diskseq, 0);
        }
    }
}

/// Trusted cleanup files are still bounded untrusted bytes on recovery. Exercise both the
/// filename-ID match and structural decoder, and round-trip every accepted field.
pub fn device_record(data: &[u8]) {
    use flaminio_io::text::{Record, parse_id};
    let mut ids = vec![1];
    if data.len() <= 4096
        && let Ok(text) = std::str::from_utf8(data)
        && let Some(id) = text.split(' ').nth(3).and_then(parse_id)
    {
        ids.push(id);
    }
    for id in ids {
        if let Some(record) = Record::decode(data, id) {
            assert_eq!(Record::decode(record.encode().as_bytes(), id), Some(record));
        }
    }
}

/// The persistent epoch codec is independent of files and grants no admission authority.
pub fn run_mark(data: &[u8]) {
    use flaminio_io::text::decode_epoch;
    if let Some(epoch) = decode_epoch(data) {
        assert_ne!(epoch, 0);
        assert_eq!(decode_epoch(format!("{epoch}\n").as_bytes()), Some(epoch));
    }
}

/// Replays every committed regression input (docs/issues/4/spec.md, S4 and S6).
#[cfg(test)]
mod regressions {
    use std::collections::BTreeSet;
    use std::ffi::OsStr;
    use std::io::Write;
    use std::path::{Path, PathBuf};
    use std::sync::mpsc::{self, RecvTimeoutError};
    use std::time::Duration;

    type Harness = fn(&[u8]);

    /// Every harness, by target name: the name of its function, so the two cannot be mismatched.
    macro_rules! targets {
        ($($f:ident),* $(,)?) => { &[$((stringify!($f), super::$f as Harness)),*] };
    }
    const TARGETS: &[(&str, Harness)] = targets![
        superblock,
        metadata_pages,
        journal,
        repl_frame,
        capability_token,
        target_handoff,
        initialization_ticket,
        clock_contract,
        control_request,
        device_record,
        run_mark,
    ];
    /// Time and stack for one input: stricter than the fuzzer's (10 s, `-timeout=10` in
    /// scripts/dev/fuzz.sh, and an 8 MiB main thread) on purpose. This build runs faster and with
    /// smaller frames than the fuzzer's instrumented one, so equal limits would let an input that
    /// times out or overflows there pass here. 5 s keeps a margin for a busy shared runner.
    const LIMIT: Duration = Duration::from_secs(5);
    const STACK: usize = 2 << 20;

    fn path(sub: &str) -> PathBuf {
        Path::new(env!("CARGO_MANIFEST_DIR")).join(sub)
    }

    /// The entries of `dir`, sorted.
    fn entries(dir: &Path) -> Vec<PathBuf> {
        let mut paths: Vec<PathBuf> = std::fs::read_dir(dir)
            .unwrap_or_else(|e| panic!("{}: {e}", dir.display()))
            .map(|e| e.expect("directory entry").path())
            .collect();
        paths.sort();
        paths
    }

    /// The target names that `keep` finds among the entries of `dir`. A name that is not UTF-8 is
    /// kept, lossily, so that it shows up as a mismatch instead of vanishing.
    fn names(dir: &Path, keep: impl Fn(&Path) -> Option<&OsStr>) -> BTreeSet<String> {
        entries(dir)
            .iter()
            .filter_map(|p| keep(p).map(|n| n.to_string_lossy().into_owned()))
            .collect()
    }

    /// The `name` of every `[[bin]]` in the fuzz crate's Cargo.toml: what cargo-fuzz builds. Each
    /// must require the `fuzzing` feature, without which it cannot build (libfuzzer-sys is
    /// optional).
    fn bins() -> BTreeSet<String> {
        let manifest: toml::Table = std::fs::read_to_string(path("Cargo.toml"))
            .expect("Cargo.toml")
            .parse()
            .expect("Cargo.toml is TOML");
        manifest
            .get("bin")
            .and_then(|b| b.as_array())
            .into_iter()
            .flatten()
            .map(|b| {
                let name = b.get("name").and_then(|n| n.as_str());
                let name = name.expect("every [[bin]] has a name");
                let features = b.get("required-features").and_then(|f| f.as_array());
                assert!(
                    features.is_some_and(|f| f.iter().any(|v| v.as_str() == Some("fuzzing"))),
                    "[[bin]] {name}: needs required-features = [\"fuzzing\"]"
                );
                name.to_string()
            })
            .collect()
    }

    /// Whether `name` is the name of a regression input (docs/issues/4/spec.md, S3): `empty`,
    /// `seed-<what>`, or libFuzzer's `<kind>-<sha1>` (`minimized-from-` from `cargo fuzz tmin`).
    /// libFuzzer loads every file of the directory, so a file named otherwise (an editor backup, a
    /// stray file) would be replayed by the fuzzer and must not be ignored here. The one exception
    /// is Finder's `.DS_Store`, which is gitignored: it can never be committed, so never replayed by
    /// CI's fuzzer, and failing local tests on it would gain nothing.
    fn is_input_name(name: &str) -> bool {
        let sha1 = |h: &str| h.len() == 40 && h.bytes().all(|b| b.is_ascii_hexdigit());
        name == "empty"
            || name.strip_prefix("seed-").is_some_and(|w| !w.is_empty())
            || ["crash-", "timeout-", "oom-", "leak-", "minimized-from-"]
                .iter()
                .any(|kind| name.strip_prefix(kind).is_some_and(sha1))
    }

    #[test]
    fn not_held_seed_semantics() {
        for (name, accepted) in [
            ("seed-not-held", true),
            ("seed-not-held-too-many", false),
            ("seed-not-held-bad-id", false),
            ("seed-not-held-zero-store", false),
            ("seed-not-held-duplicate", false),
            ("seed-not-held-trailing", false),
            ("seed-not-held-truncated", false),
        ] {
            let bytes = std::fs::read(path("regressions/repl_frame").join(name)).unwrap();
            let decoded = super::Frame::decode(&bytes);
            assert_eq!(decoded.is_ok(), accepted, "{name}: {decoded:?}");
        }
    }

    #[test]
    fn operation_control_seed_semantics() {
        for (name, accepted) in [
            ("seed-operation-normal", true),
            ("seed-operation-init", true),
            ("seed-operation-status", true),
            ("seed-initialization-status", true),
            ("seed-operation-bad-version", false),
            ("seed-operation-bad-variant", false),
            ("seed-operation-uppercase", false),
            ("seed-operation-extra", false),
            ("seed-operation-oversized", false),
            ("seed-operation-padding", false),
            ("seed-operation-unused-bits", false),
            ("seed-operation-standard-base64", false),
            ("seed-operation-tab", false),
            ("seed-scrub-start", true),
            ("seed-scrub-stop", true),
            ("seed-scrub-status", true),
            ("seed-scrub-extra", false),
            ("seed-scrub-bare", false),
        ] {
            let bytes = std::fs::read(path("regressions/control_request").join(name)).unwrap();
            assert_eq!(
                flaminio_io::text::decode_control(&bytes).is_ok(),
                accepted,
                "{name}"
            );
            super::control_request(&bytes);
        }
    }

    /// Corpus bodies are unsigned. The same test signer used by the harness makes two
    /// known positive seeds reach the authenticated FLCI parser; the remaining named
    /// seeds exercise semantic rejection, rather than merely bad signatures.
    #[test]
    fn initialization_ticket_seed_semantics() {
        let expected: BTreeSet<_> = [
            "empty",
            "seed-valid",
            "seed-max-ids",
            "seed-bad-id",
            "seed-bad-profile",
            "seed-bad-uuid-variant",
            "seed-bad-uuid-version",
            "seed-bad-version",
            "seed-equal-epochs",
            "seed-trailing",
            "seed-truncated",
            "seed-zero-first",
        ]
        .into_iter()
        .map(str::to_owned)
        .collect();
        let inputs = entries(&path("regressions/initialization_ticket"));
        let actual: BTreeSet<_> = inputs
            .iter()
            .map(|p| p.file_name().unwrap().to_str().unwrap().to_owned())
            .collect();
        assert_eq!(
            actual, expected,
            "every committed initialization seed needs a semantic expectation"
        );
        for input in inputs {
            let name = input.file_name().unwrap().to_str().unwrap();
            let body = std::fs::read(&input).unwrap();
            assert!(body.len() <= 298, "corpus stores bounded unsigned bodies");
            let mut ticket = body.clone();
            ticket.extend_from_slice(super::TOKEN_SIGNER.sign(&body).as_ref());
            let result = super::TOKEN_KEY.verify_initialization(&ticket);
            let accepted = matches!(name, "seed-valid" | "seed-max-ids");
            assert_eq!(result.is_ok(), accepted, "seed {name}");
            if let Ok(proof) = result {
                let c = proof.claims();
                let epoch = if name == "seed-valid" { 3 } else { u64::MAX };
                assert_eq!((c.first_epoch, c.epoch), (1, epoch));
                assert_eq!(c.operation, "00000000-0000-4000-8000-000000000000");
                assert_eq!(c.profile as u8, 2);
                let length = if name == "seed-valid" { 1 } else { 128 };
                assert_eq!((c.volume.len(), c.node.len()), (length, length));
                assert_eq!(ticket.len(), 106 + 2 * length);
                assert!(super::TOKEN_KEY.verify(&ticket).is_err());
            }
            super::initialization_ticket(&body);
        }
    }

    /// The token harness's signed inputs get past the signature check: a well-formed body,
    /// signed as the harness signs, verifies, so mutations of it reach the claims parser.
    #[test]
    fn capability_token_signatures_verify() {
        let mut body = b"FLCT\x01".to_vec();
        for (field, value) in [(b"vol1".as_slice(), 7u64), (b"fl-a".as_slice(), 9)] {
            body.extend_from_slice(&(field.len() as u16).to_be_bytes());
            body.extend_from_slice(field);
            body.extend_from_slice(&value.to_be_bytes());
        }
        let mut token = body.clone();
        token.extend_from_slice(super::TOKEN_SIGNER.sign(&body).as_ref());
        let claims = super::TOKEN_KEY
            .verify(&token)
            .expect("a signed token verifies");
        assert_eq!((claims.volume.as_str(), claims.epoch), ("vol1", 7));

        // As version 2, with a first epoch below the epoch (docs/issues/30).
        body[4] = 2;
        body.extend_from_slice(&3u64.to_be_bytes());
        let mut token = body.clone();
        token.extend_from_slice(super::TOKEN_SIGNER.sign(&body).as_ref());
        let claims = super::TOKEN_KEY
            .verify(&token)
            .expect("a signed version 2 token verifies");
        assert_eq!((claims.epoch, claims.first_epoch), (7, 3));
    }

    /// fuzz/deny.toml copies the data plane's cargo-deny policy (plus the NCSA exception for
    /// libFuzzer): what it copies must not drift from the original.
    #[test]
    fn the_fuzz_deny_policy_follows_the_data_planes() {
        let read = |p: PathBuf| -> toml::Table {
            let text =
                std::fs::read_to_string(&p).unwrap_or_else(|e| panic!("{}: {e}", p.display()));
            text.parse().expect("deny.toml is TOML")
        };
        let ours = read(path("deny.toml"));
        let theirs = read(path("../deny.toml"));
        for section in ["graph", "bans", "sources"] {
            assert_eq!(
                ours.get(section),
                theirs.get(section),
                "[{section}] differs"
            );
        }
        let licenses = |t: &toml::Table, key: &str| t["licenses"].get(key).cloned();
        for key in ["allow", "confidence-threshold", "private"] {
            assert_eq!(
                licenses(&ours, key),
                licenses(&theirs, key),
                "[licenses] {key} differs"
            );
        }
    }

    #[test]
    fn every_target_has_a_harness_and_a_regression_directory() {
        let harnesses: BTreeSet<String> = TARGETS.iter().map(|(n, _)| n.to_string()).collect();
        let sources = names(&path("fuzz_targets"), |p| {
            (p.extension()? == "rs").then(|| p.file_stem())?
        });
        // Hidden entries (a tool's .cache/, Finder's .DS_Store) are not targets: let them be.
        let regressions = names(&path("regressions"), |p| {
            let name = p.file_name()?;
            (p.is_dir() && !name.to_string_lossy().starts_with('.')).then_some(name)
        });
        assert_eq!(
            harnesses,
            bins(),
            "TARGETS against the [[bin]] entries of Cargo.toml"
        );
        assert_eq!(harnesses, sources, "TARGETS against fuzz_targets/*.rs");
        assert_eq!(harnesses, regressions, "TARGETS against regressions/*/");
        // Nothing but target directories in regressions/: an input left there directly would be
        // read by neither the replay nor the fuzzer. Hidden files (a Finder .DS_Store) are read
        // by nothing at this level and are let be.
        for entry in entries(&path("regressions")) {
            if entry
                .file_name()
                .is_some_and(|n| n.to_string_lossy().starts_with('.'))
            {
                continue;
            }
            assert!(
                entry.is_dir(),
                "{}: not in a target's directory, so never replayed",
                entry.display()
            );
        }
        // And each binary runs its own harness, so the fuzzer and the replay agree (S2): its one
        // `fuzz_target!` line calls `flaminio_fuzz::<name>` and nothing else.
        for name in &harnesses {
            let source = path("fuzz_targets").join(format!("{name}.rs"));
            let text = std::fs::read_to_string(&source).expect("fuzz target source");
            let lines: Vec<&str> = text
                .lines()
                .map(str::trim)
                .filter(|l| l.starts_with("fuzz_target!"))
                .collect();
            let expected = format!("fuzz_target!(|data: &[u8]| flaminio_fuzz::{name}(data));");
            assert!(
                lines == [expected.as_str()],
                "{}: its fuzz_target! line must be exactly `{expected}`",
                source.display()
            );
        }
    }

    #[test]
    fn regression_inputs_pass() {
        let inputs: Vec<(Harness, PathBuf)> = TARGETS
            .iter()
            .flat_map(|&(name, harness)| {
                entries(&path("regressions").join(name))
                    .into_iter()
                    .map(move |f| (harness, f))
            })
            .collect();
        let mut failed = Vec::new();
        // Finder's .DS_Store is gitignored, so it can never be a committed input: let it be.
        let inputs = inputs
            .into_iter()
            .filter(|(_, f)| f.file_name().is_none_or(|n| n != ".DS_Store"));
        let (inputs, strays): (Vec<_>, Vec<_>) = inputs.partition(|(_, f)| {
            f.is_file() && is_input_name(&f.file_name().unwrap_or_default().to_string_lossy())
        });
        for (_, stray) in &strays {
            failed.push(format!(
                "{}: not a regression input's name (docs/ci.md, Fuzzing): rename or remove it",
                stray.display()
            ));
        }
        for (i, (harness, file)) in inputs.iter().enumerate() {
            // Not captured by the test harness, so the log names the input even if it aborts.
            let _ =
                std::io::stderr().write_all(format!("replaying {}\n", file.display()).as_bytes());
            let data = std::fs::read(file).unwrap_or_else(|e| panic!("{}: {e}", file.display()));
            let (done, result) = mpsc::channel();
            let harness = *harness;
            std::thread::Builder::new()
                .stack_size(STACK)
                .spawn(move || {
                    let ok = std::panic::catch_unwind(|| harness(&data)).is_ok();
                    let _ = done.send(ok);
                })
                .expect("spawn the replay thread");
            match result.recv_timeout(LIMIT) {
                Ok(true) => {}
                Ok(false) => failed.push(format!("{}: panicked", file.display())),
                Err(RecvTimeoutError::Disconnected) => {
                    failed.push(format!("{}: ended without a result", file.display()))
                }
                Err(RecvTimeoutError::Timeout) => {
                    // The thread cannot be stopped: stop here, so at most one keeps running.
                    failed.push(format!("{}: still running after {LIMIT:?}", file.display()));
                    for (_, rest) in &inputs[i + 1..] {
                        failed.push(format!("{}: not run", rest.display()));
                    }
                    break;
                }
            }
        }
        assert!(
            failed.is_empty(),
            "regression inputs failed:\n{}",
            failed.join("\n")
        );
    }
}
