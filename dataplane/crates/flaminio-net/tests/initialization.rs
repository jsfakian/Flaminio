//! Independent frozen-ABI and authenticated-parser checks. Signed fixtures stay in memory
//! or in the opt-in Go issuer's transient file, never in the repository.
use std::collections::BTreeSet;
use std::io::Read;

use flaminio_net::handoff::Purpose;
use flaminio_net::initialization::{Claims, Error, MAX_LEN};
use flaminio_net::token::TokenKey;
use flaminio_repl::initialization::Profile;
use ring::digest::{SHA256, digest};
use ring::signature::{Ed25519KeyPair, KeyPair};

const BODY: &str = "464c43490100087076632d30623163000000000000000100000000000000070004666c2d6200112233445546778899aabbccddeeff02";
const OP: &str = "00112233-4455-4677-8899-aabbccddeeff";
const HANDOFF_NAMES: [&str; 18] = [
    "init",
    "purpose_0",
    "purpose_1",
    "purpose_3",
    "purpose_255",
    "expected_normal",
    "other_process",
    "zero_nonce",
    "signed_digest",
    "signature",
    "magic",
    "version",
    "short",
    "trailing",
    "legacy",
    "invalid_flct",
    "exact_capability",
    "flci_operand",
];

fn signer() -> Ed25519KeyPair {
    Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap()
}
fn verification_key(kp: &Ed25519KeyPair) -> TokenKey {
    TokenKey::from_raw(kp.public_key().as_ref()).unwrap()
}
fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}
fn unhex(text: &str) -> Result<Vec<u8>, &'static str> {
    if text.len() > 8192 || !text.len().is_multiple_of(2) {
        return Err("hex bounds");
    }
    let nibble = |b| match b {
        b'0'..=b'9' => Ok(b - b'0'),
        b'a'..=b'f' => Ok(b - b'a' + 10),
        _ => Err("hex character"),
    };
    text.as_bytes()
        .chunks_exact(2)
        .map(|p| Ok(nibble(p[0])? * 16 + nibble(p[1])?))
        .collect()
}
fn signed(kp: &Ed25519KeyPair, body: &[u8]) -> Vec<u8> {
    let mut out = body.to_vec();
    out.extend_from_slice(kp.sign(body).as_ref());
    out
}
fn golden_claims() -> Claims {
    Claims {
        volume: "pvc-0b1c".into(),
        first_epoch: 1,
        epoch: 7,
        node: "fl-b".into(),
        operation: OP.into(),
        profile: Profile::Ext4,
    }
}
fn body(c: &Claims) -> Vec<u8> {
    let mut b = b"FLCI\x01".to_vec();
    b.extend_from_slice(&(c.volume.len() as u16).to_be_bytes());
    b.extend_from_slice(c.volume.as_bytes());
    b.extend_from_slice(&c.first_epoch.to_be_bytes());
    b.extend_from_slice(&c.epoch.to_be_bytes());
    b.extend_from_slice(&(c.node.len() as u16).to_be_bytes());
    b.extend_from_slice(c.node.as_bytes());
    b.extend_from_slice(&unhex(&c.operation.replace('-', "")).unwrap());
    b.push(2);
    b
}
fn changed_byte(cases: &mut Vec<(String, Vec<u8>)>, name: String, offset: usize, value: u8) {
    let mut b = unhex(BODY).unwrap();
    b[offset] = value;
    cases.push((name, b));
}
fn malformed_bodies() -> Vec<(String, Vec<u8>)> {
    let golden = unhex(BODY).unwrap();
    let mut cases = vec![];
    changed_byte(&mut cases, "magic".into(), 0, b'X');
    for v in [0, 2, 255] {
        changed_byte(&mut cases, format!("version_{v}"), 4, v);
    }
    for (field, offset) in [("volume", 5), ("node", 31)] {
        for n in [0u16, 129, 65535] {
            let mut b = golden.clone();
            b[offset..offset + 2].copy_from_slice(&n.to_be_bytes());
            cases.push((format!("{field}_len_{n}"), b));
        }
        let mut b = golden.clone();
        b.swap(offset, offset + 1);
        cases.push((format!("{field}_len_le"), b));
    }
    for (name, offset, value) in [
        ("volume_leading_dash", 7, b'-'),
        ("volume_path", 8, b'/'),
        ("volume_non_ascii", 7, 255),
        ("volume_nul", 8, 0),
        ("node_leading_dot", 33, b'.'),
        ("node_path", 34, b'/'),
        ("node_non_ascii", 33, 255),
        ("node_newline", 34, b'\n'),
    ] {
        changed_byte(&mut cases, name.into(), offset, value);
    }
    for n in [0u64, 7, 8, u64::MAX] {
        let mut b = golden.clone();
        b[15..23].copy_from_slice(&n.to_be_bytes());
        cases.push((format!("first_{n}"), b));
    }
    for n in [0u64, 1] {
        let mut b = golden.clone();
        b[23..31].copy_from_slice(&n.to_be_bytes());
        cases.push((format!("epoch_{n}"), b));
    }
    for n in [0, 1, 5] {
        changed_byte(&mut cases, format!("uuid_version_{n}"), 43, n << 4 | 7);
    }
    for n in [0, 12, 15] {
        changed_byte(&mut cases, format!("uuid_variant_{n}"), 45, n << 4 | 8);
    }
    for n in [0, 1, 3, 255] {
        changed_byte(&mut cases, format!("profile_{n}"), 53, n);
    }
    let mut b = golden.clone();
    b.push(0);
    cases.push(("trailing_body".into(), b));
    for field in ["volume", "node"] {
        let mut c = golden_claims();
        if field == "volume" {
            c.volume = "v".repeat(129);
        } else {
            c.node = "n".repeat(129);
        }
        cases.push((format!("{field}_129"), body(&c)));
    }
    assert_eq!(cases.len(), 39);
    cases
}
fn valid_claims() -> Vec<(String, Claims)> {
    let mut out = vec![("golden".into(), golden_claims())];
    out.push((
        "minimum".into(),
        Claims {
            volume: "v".into(),
            node: "n".into(),
            first_epoch: 1,
            epoch: 2,
            operation: "00000000-0000-4000-8000-000000000000".into(),
            profile: Profile::Ext4,
        },
    ));
    out.push((
        "maximum".into(),
        Claims {
            volume: "v".repeat(128),
            node: "n".repeat(128),
            first_epoch: u64::MAX - 1,
            epoch: u64::MAX,
            operation: OP.into(),
            profile: Profile::Ext4,
        },
    ));
    out.push((
        "punctuation".into(),
        Claims {
            volume: "A0._-9".into(),
            node: "9._-a".into(),
            ..golden_claims()
        },
    ));
    for variant in ['9', 'a', 'b'] {
        let mut c = golden_claims();
        c.operation.replace_range(19..20, &variant.to_string());
        out.push((format!("uuid_variant_{variant}"), c));
    }
    out
}
fn expected_inventory() -> BTreeSet<String> {
    let mut set: BTreeSet<_> = valid_claims()
        .iter()
        .map(|(n, _)| format!("ticket:{n}"))
        .collect();
    set.extend(
        malformed_bodies()
            .iter()
            .map(|(n, _)| format!("ticket:{n}")),
    );
    set.extend((0..54).map(|n| format!("ticket:prefix_{n:03}")));
    set.extend(
        [
            "empty",
            "signature_bit",
            "body_bit",
            "truncated_signature",
            "trailing_token",
            "oversized_363",
            "oversized_4096",
            "wrong_flct",
            "wrong_flch",
        ]
        .iter()
        .map(|n| format!("ticket:{n}")),
    );
    assert_eq!(set.len(), 109);
    set.extend(HANDOFF_NAMES.iter().map(|n| format!("handoff:{n}")));
    assert_eq!(set.len(), 127);
    set
}

#[test]
fn exact_abi_bounds_signature_and_full_operation_binding() {
    let kp = signer();
    let key = verification_key(&kp);
    assert_eq!(MAX_LEN, 362);
    assert_eq!(unhex(BODY).unwrap().len(), 54);
    for (name, c) in valid_claims() {
        let b = body(&c);
        let ticket = signed(&kp, &b);
        assert_eq!(ticket.len(), 106 + c.volume.len() + c.node.len());
        if name == "golden" {
            assert_eq!(hex(&b), BODY);
            assert_eq!(ticket.len(), 118);
        }
        if name == "minimum" {
            assert_eq!(ticket.len(), 108);
        }
        if name == "maximum" {
            assert_eq!(ticket.len(), 362);
        }
        let proof = key
            .verify_initialization(&ticket)
            .expect("valid independently encoded ticket");
        assert_eq!(proof.claims(), &c);
        let matches =
            |v: &str, f, e, n: &str, o: &str, p| proof.matches_operation(v, f, e, n, o, p);
        assert!(matches(
            &c.volume,
            c.first_epoch,
            c.epoch,
            &c.node,
            &c.operation,
            Profile::Ext4
        ));
        assert!(!matches(
            "other",
            c.first_epoch,
            c.epoch,
            &c.node,
            &c.operation,
            Profile::Ext4
        ));
        assert!(!matches(
            &c.volume,
            c.first_epoch.saturating_sub(1),
            c.epoch,
            &c.node,
            &c.operation,
            Profile::Ext4
        ));
        assert!(!matches(
            &c.volume,
            c.first_epoch,
            c.epoch - 1,
            &c.node,
            &c.operation,
            Profile::Ext4
        ));
        assert!(!matches(
            &c.volume,
            c.first_epoch,
            c.epoch,
            "other",
            &c.operation,
            Profile::Ext4
        ));
        assert!(!matches(
            &c.volume,
            c.first_epoch,
            c.epoch,
            &c.node,
            "11112233-4455-4677-8899-aabbccddeeff",
            Profile::Ext4
        ));
        for p in [Profile::Unknown, Profile::Raw] {
            assert!(!matches(
                &c.volume,
                c.first_epoch,
                c.epoch,
                &c.node,
                &c.operation,
                p
            ));
        }
        let debug = format!("{proof:?}");
        assert!(!debug.contains(&hex(&ticket)));
        assert!(!debug.contains("ticket:"));
        assert!(!debug.contains("signature:"));
        assert!(
            key.verify(&ticket).is_err(),
            "FLCI must never be replica capability"
        );
    }
}

#[test]
fn signed_malformed_bodies_and_envelopes_fail_without_partial_proof() {
    let kp = signer();
    let key = verification_key(&kp);
    let good = unhex(BODY).unwrap();
    let ticket = signed(&kp, &good);
    for (name, b) in malformed_bodies() {
        assert!(
            matches!(
                key.verify_initialization(&signed(&kp, &b)),
                Err(Error::Invalid)
            ),
            "signed malformed {name}"
        );
    }
    for n in 0..good.len() {
        assert!(
            matches!(
                key.verify_initialization(&signed(&kp, &good[..n])),
                Err(Error::Invalid)
            ),
            "signed prefix{n}"
        );
    }
    for n in 0..ticket.len() {
        assert!(
            matches!(key.verify_initialization(&ticket[..n]), Err(Error::Invalid)),
            "ticket prefix{n}"
        );
    }
    for offset in [0, 4, 8, 54, 117] {
        let mut b = ticket.clone();
        b[offset] ^= 1;
        assert!(key.verify_initialization(&b).is_err());
    }
    let mut trailing = ticket.clone();
    trailing.push(0);
    assert!(key.verify_initialization(&trailing).is_err());
    for len in [363, 4096] {
        assert!(key.verify_initialization(&vec![0; len]).is_err());
    }
    let other = Ed25519KeyPair::from_seed_unchecked(&[8; 32]).unwrap();
    assert!(
        verification_key(&other)
            .verify_initialization(&ticket)
            .is_err()
    );
    assert_eq!(Error::Invalid.to_string(), "invalid initialization ticket");
}

fn flct(kp: &Ed25519KeyPair, first: Option<u64>, issued: i64) -> Vec<u8> {
    let mut b = b"FLCT".to_vec();
    b.push(if first.is_some() { 2 } else { 1 });
    b.extend_from_slice(b"\x00\x08pvc-0b1c");
    b.extend_from_slice(&7u64.to_be_bytes());
    b.extend_from_slice(b"\x00\x04fl-b");
    b.extend_from_slice(&issued.to_be_bytes());
    if let Some(first) = first {
        b.extend_from_slice(&first.to_be_bytes());
    }
    signed(kp, &b)
}
fn handoff(kp: &Ed25519KeyPair, token: &[u8], nonce: &[u8; 32], purpose: u8) -> Vec<u8> {
    let mut b = b"FLCH\x01".to_vec();
    b.push(purpose);
    b.extend_from_slice(nonce);
    b.extend_from_slice(digest(&SHA256, token).as_ref());
    signed(kp, &b)
}
#[test]
fn initialization_handoff_has_exact_purpose_process_and_capability_binding() {
    let kp = signer();
    let key = verification_key(&kp);
    let nonce = [83; 32];
    let tok = flct(&kp, Some(1), 0);
    let h = handoff(&kp, &tok, &nonce, 2);
    assert_eq!(h.len(), 134);
    assert_eq!(&h[..6], b"FLCH\x01\x02");
    assert_eq!(&h[6..38], &nonce);
    assert_eq!(&h[38..70], digest(&SHA256, &tok).as_ref());
    let p = key
        .verify_handoff(&tok, &h, &nonce, Purpose::Initialization)
        .unwrap();
    assert!(p.is_current(&nonce, Purpose::Initialization));
    assert!(!p.is_current(&[84; 32], Purpose::Initialization));
    assert!(!p.is_current(&nonce, Purpose::Normal));
    assert!(p.matches_target("pvc-0b1c", "fl-b", 7));
    for purpose in [0, 1, 3, 255] {
        assert!(
            key.verify_handoff(
                &tok,
                &handoff(&kp, &tok, &nonce, purpose),
                &nonce,
                Purpose::Initialization
            )
            .is_err()
        );
    }
    assert!(
        key.verify_handoff(&tok, &h, &nonce, Purpose::Normal)
            .is_err()
    );
    assert!(
        key.verify_handoff(&tok, &h, &[84; 32], Purpose::Initialization)
            .is_err()
    );
    assert!(
        key.verify_handoff(&tok, &h, &[0; 32], Purpose::Initialization)
            .is_err()
    );
    assert!(
        key.verify_handoff(&flct(&kp, Some(1), 1), &h, &nonce, Purpose::Initialization)
            .is_err()
    );
    let mut digest_bad = h[..70].to_vec();
    digest_bad[38] ^= 1;
    assert!(
        key.verify_handoff(
            &tok,
            &signed(&kp, &digest_bad),
            &nonce,
            Purpose::Initialization
        )
        .is_err()
    );
    let mut broken = tok.clone();
    *broken.last_mut().unwrap() ^= 1;
    assert!(
        key.verify_handoff(
            &broken,
            &handoff(&kp, &broken, &nonce, 2),
            &nonce,
            Purpose::Initialization
        )
        .is_err()
    );
    let legacy = flct(&kp, None, 0);
    assert!(
        key.verify_handoff(
            &legacy,
            &handoff(&kp, &legacy, &nonce, 2),
            &nonce,
            Purpose::Initialization
        )
        .is_err()
    );
    let ticket = signed(&kp, &unhex(BODY).unwrap());
    assert!(
        key.verify_handoff(
            &ticket,
            &handoff(&kp, &ticket, &nonce, 2),
            &nonce,
            Purpose::Initialization
        )
        .is_err()
    );
    assert!(key.verify_initialization(&tok).is_err());
    assert!(key.verify_initialization(&h).is_err());
}

enum Record {
    Ticket {
        name: String,
        valid: bool,
        ticket: Vec<u8>,
        expected: Option<Claims>,
    },
    Handoff {
        name: String,
        valid: bool,
        token: Vec<u8>,
        handoff: Vec<u8>,
        nonce: [u8; 32],
        purpose: Purpose,
    },
}
impl Record {
    fn inventory_key(&self) -> String {
        match self {
            Self::Ticket { name, .. } => format!("ticket:{name}"),
            Self::Handoff { name, .. } => format!("handoff:{name}"),
        }
    }
}
fn number(s: &str) -> Result<u64, &'static str> {
    let n: u64 = s.parse().map_err(|_| "integer")?;
    if n.to_string() != s {
        return Err("noncanonical integer");
    }
    Ok(n)
}
fn parse_manifest(bytes: &[u8]) -> Result<(TokenKey, Vec<Record>), &'static str> {
    if bytes.len() > 1 << 20
        || !bytes.ends_with(b"\n")
        || bytes
            .iter()
            .any(|b| !matches!(b, b'\t' | b'\n' | b' '..=b'~'))
    {
        return Err("manifest bounds/encoding");
    }
    let text = std::str::from_utf8(bytes).map_err(|_| "utf8")?;
    let mut lines = text.lines();
    let header: Vec<_> = lines.next().ok_or("missing header")?.split('\t').collect();
    if header.len() != 2 || header[0] != "FLCI_TEST_V1" {
        return Err("manifest header");
    }
    let key = TokenKey::from_raw(&unhex(header[1])?).map_err(|_| "public key")?;
    let mut seen = BTreeSet::new();
    let mut records = vec![];
    for line in lines {
        if line.len() > 16384 || records.len() >= 256 {
            return Err("row bounds");
        }
        let f: Vec<_> = line.split('\t').collect();
        if f.len() < 2
            || f[1].is_empty()
            || f[1].len() > 64
            || !f[1]
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
        {
            return Err("row name");
        }
        let name = f[1].to_owned();
        let record = match f[0] {
            "ticket" if f.len() == 10 => {
                let valid = match f[2] {
                    "0" => false,
                    "1" => true,
                    _ => return Err("ticket bool"),
                };
                let ticket = unhex(f[3])?;
                let expected = if valid {
                    if f[4].len() > 128
                        || f[7].len() > 128
                        || f[8].len() != 36
                        || number(f[9])? != 2
                    {
                        return Err("claim bounds");
                    }
                    Some(Claims {
                        volume: f[4].into(),
                        first_epoch: number(f[5])?,
                        epoch: number(f[6])?,
                        node: f[7].into(),
                        operation: f[8].into(),
                        profile: Profile::Ext4,
                    })
                } else {
                    if f[4..] != ["-", "0", "0", "-", "-", "0"] {
                        return Err("rejected claims");
                    }
                    None
                };
                Record::Ticket {
                    name,
                    valid,
                    ticket,
                    expected,
                }
            }
            "handoff" if f.len() == 7 => {
                let valid = match f[2] {
                    "false" => false,
                    "true" => true,
                    _ => return Err("handoff bool"),
                };
                let nonce = unhex(f[5])?.try_into().map_err(|_| "nonce length")?;
                let purpose = match number(f[6])? {
                    1 => Purpose::Normal,
                    2 => Purpose::Initialization,
                    _ => return Err("purpose"),
                };
                Record::Handoff {
                    name,
                    valid,
                    token: unhex(f[3])?,
                    handoff: unhex(f[4])?,
                    nonce,
                    purpose,
                }
            }
            _ => return Err("unknown record or arity"),
        };
        let k = record.inventory_key();
        if !seen.insert(k) {
            return Err("duplicate record");
        }
        records.push(record);
    }
    if records.is_empty() {
        return Err("empty manifest");
    }
    Ok((key, records))
}
fn check_inventory(records: &[Record]) -> Result<(), &'static str> {
    let actual: BTreeSet<_> = records.iter().map(Record::inventory_key).collect();
    if actual.len() != records.len() || actual != expected_inventory() {
        return Err("unexpected case inventory");
    }
    Ok(())
}

#[test]
fn transient_manifest_is_strict_and_cannot_pass_with_missing_cases() {
    let kp = signer();
    let header = format!("FLCI_TEST_V1\t{}\n", hex(kp.public_key().as_ref()));
    let row = format!(
        "ticket\tgolden\t1\t{}\tpvc-0b1c\t1\t7\tfl-b\t{OP}\t2\n",
        hex(&signed(&kp, &unhex(BODY).unwrap()))
    );
    let valid = format!("{header}{row}");
    let (_, records) = parse_manifest(valid.as_bytes()).unwrap();
    assert!(check_inventory(&records).is_err());
    assert_eq!(expected_inventory().len(), 127);
    for b in [
        vec![],
        header.as_bytes().to_vec(),
        valid.as_bytes()[..valid.len() - 1].to_vec(),
        vec![b'a'; (1 << 20) + 1],
    ] {
        assert!(parse_manifest(&b).is_err());
    }
    for bad in [
        valid.replace("FLCI_TEST_V1", "FLCI_TEST_V2"),
        format!("{valid}{row}"),
        valid.replace("ticket\t", "unknown\t"),
        valid.replace("golden\t1", "golden\ttrue"),
        valid.replace("\t1\t7\t", "\t01\t7\t"),
        valid.replace("\t1\t7\t", "\t1\t18446744073709551616\t"),
        valid.replace("\t2\n", "\t255\n"),
        valid.replace("464c4349", "zz4c4349"),
        valid.replace("\t2\n", "\t2\textra\n"),
        valid.replace(&hex(&signed(&kp, &unhex(BODY).unwrap())), &"0".repeat(8194)),
        valid.replace("pvc-0b1c", &"v".repeat(16385)),
        format!("{valid}\n"),
        valid.replace('\n', "\r\n"),
        format!("{valid}handoff\tinit\ttrue\t00\t00\t00\t2\n"),
    ] {
        assert!(parse_manifest(bad.as_bytes()).is_err());
    }
    let mut excessive = header.clone();
    for i in 0..257 {
        excessive.push_str(&format!("ticket\tcase_{i:03}\t0\t\t-\t0\t0\t-\t-\t0\n"));
    }
    assert!(parse_manifest(excessive.as_bytes()).is_err());
    let unknown = valid.replace("golden\t1", "unknown_case\t1");
    let (_, records) = parse_manifest(unknown.as_bytes()).unwrap();
    assert!(check_inventory(&records).is_err());
}

#[test]
#[ignore = "requires actual Go-issued transient vectors; make initialization-interop"]
fn go_issued_initialization_credentials() {
    let path =
        std::env::var("FLAMINIO_INITIALIZATION_VECTORS").expect("test-only vector path required");
    let mut bytes = vec![];
    std::fs::File::open(path)
        .unwrap()
        .take((1 << 20) + 1)
        .read_to_end(&mut bytes)
        .unwrap();
    let (key, records) = parse_manifest(&bytes).expect("strict transient Go fixture");
    check_inventory(&records).expect("every expected Go case must appear exactly once");
    let (mut tickets, mut handoffs, mut accepted_tickets, mut accepted_handoffs) = (0, 0, 0, 0);
    for record in records {
        match record {
            Record::Ticket {
                name,
                valid,
                ticket,
                expected,
            } => {
                tickets += 1;
                let independent = valid_claims()
                    .into_iter()
                    .find(|(n, _)| n == &name)
                    .map(|(_, c)| c);
                assert_eq!(valid, independent.is_some(), "independent validity: {name}");
                assert_eq!(expected, independent, "independent expected claims: {name}");
                match key.verify_initialization(&ticket) {
                    Ok(proof) => {
                        assert!(valid, "Go invalid ticket accepted: {name}");
                        accepted_tickets += 1;
                        assert_eq!(Some(proof.claims()), expected.as_ref());
                        let c = proof.claims();
                        assert!(proof.matches_operation(
                            &c.volume,
                            c.first_epoch,
                            c.epoch,
                            &c.node,
                            &c.operation,
                            c.profile
                        ));
                        assert!(key.verify(&ticket).is_err());
                    }
                    Err(Error::Invalid) => assert!(!valid, "Go valid ticket rejected: {name}"),
                }
            }
            Record::Handoff {
                name,
                valid,
                token,
                handoff,
                nonce,
                purpose,
            } => {
                handoffs += 1;
                assert_eq!(
                    valid,
                    name == "init",
                    "independent handoff validity: {name}"
                );
                let expected_purpose = if name == "expected_normal" {
                    Purpose::Normal
                } else {
                    Purpose::Initialization
                };
                assert_eq!(purpose, expected_purpose);
                match key.verify_handoff(&token, &handoff, &nonce, purpose) {
                    Ok(proof) => {
                        assert!(valid, "Go invalid handoff accepted: {name}");
                        accepted_handoffs += 1;
                        let c = proof.claims();
                        assert_eq!(
                            (c.volume.as_str(), c.first_epoch, c.epoch, c.node.as_str()),
                            ("pvc-0b1c", 1, 7, "fl-b")
                        );
                        assert!(proof.is_current(&nonce, Purpose::Initialization));
                        assert!(!proof.is_current(&[84; 32], Purpose::Initialization));
                    }
                    Err(_) => assert!(!valid, "Go valid handoff rejected: {name}"),
                }
            }
        }
    }
    assert_eq!(
        (tickets, accepted_tickets, handoffs, accepted_handoffs),
        (109, 7, 18, 1)
    );
}
