//! Bounded, inert control/identity/persistence decoders shared with fuzzing. Decoded values
//! carry no verified handoff, device ownership, clock qualification or admission authority.

pub use flaminio_repl::initialization::valid_operation;

pub fn valid_volume(volume: &str) -> bool {
    let b = volume.as_bytes();
    (1..=128).contains(&b.len())
        && b[0].is_ascii_alphanumeric()
        && b.iter()
            .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(c))
}

pub const MAX_ID: u32 = 1_048_575;

pub fn parse_id(s: &str) -> Option<u32> {
    if s.is_empty()
        || s.len() > 7
        || (s.len() > 1 && s.starts_with('0'))
        || !s.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    s.parse().ok().filter(|id| *id <= MAX_ID)
}

pub fn nonzero(s: &str) -> Option<u64> {
    if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    s.parse().ok().filter(|v| *v != 0)
}

/// Canonical decimal u64, including the single digit 0 used by FE0 lifetimes.
pub fn decimal_u64(s: &str) -> Option<u64> {
    if s.is_empty() || (s.len() > 1 && s.starts_with('0')) || !s.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    s.parse().ok()
}

pub fn parse_lid(s: &str) -> Option<[u8; 16]> {
    if !canonical_boot(s) {
        return None;
    }
    let mut out = [0u8; 16];
    let hex = |b: u8| match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        _ => None,
    };
    let digits: Vec<u8> = s.bytes().filter(|b| *b != b'-').collect();
    if digits.len() != 32 {
        return None;
    }
    for (i, pair) in digits.chunks(2).enumerate() {
        out[i] = (hex(pair[0])? << 4) | hex(pair[1])?;
    }
    (out != [0; 16]).then_some(out)
}

pub fn format_lid(lid: [u8; 16]) -> String {
    format!(
        "{:02x}{:02x}{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}{:02x}{:02x}{:02x}{:02x}",
        lid[0],
        lid[1],
        lid[2],
        lid[3],
        lid[4],
        lid[5],
        lid[6],
        lid[7],
        lid[8],
        lid[9],
        lid[10],
        lid[11],
        lid[12],
        lid[13],
        lid[14],
        lid[15]
    )
}

pub fn canonical_boot(s: &str) -> bool {
    s.len() == 36
        && s.bytes().enumerate().all(|(i, b)| {
            if [8, 13, 18, 23].contains(&i) {
                b == b'-'
            } else {
                b.is_ascii_digit() || (b'a'..=b'f').contains(&b)
            }
        })
        && s.bytes().any(|b| b != b'0' && b != b'-')
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Rdev {
    pub major: u32,
    pub minor: u32,
}
impl std::fmt::Display for Rdev {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}:{}", self.major, self.minor)
    }
}
impl Rdev {
    pub fn parse(s: &str) -> Option<Self> {
        let (major, minor) = s.split_once(':')?;
        let decimal = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
        if !decimal(major) || !decimal(minor) {
            return None;
        }
        Some(Self {
            major: major.parse().ok()?,
            minor: minor.parse().ok()?,
        })
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct RecordedInfo {
    pub id: u32,
    pub queues: u16,
    pub depth: u16,
    pub bytes: u32,
    pub flags: u64,
    pub uid: u32,
    pub gid: u32,
}
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Record {
    pub volume: String,
    pub instance: u64,
    pub generation: u64,
    pub info: Option<RecordedInfo>,
}
impl Record {
    // Fixed line grammar: VOLUME INSTANCE GEN [ID QUEUES DEPTH BYTES FLAGS UID GID]\n.
    pub fn encode(&self) -> String {
        let mut s = format!("{} {} {}", self.volume, self.instance, self.generation);
        if let Some(i) = &self.info {
            s.push_str(&format!(
                " {} {} {} {} {} {} {}",
                i.id, i.queues, i.depth, i.bytes, i.flags, i.uid, i.gid
            ));
        }
        s.push('\n');
        s
    }
    pub fn decode(bytes: &[u8], id: u32) -> Option<Self> {
        if bytes.len() > 4096 || !bytes.ends_with(b"\n") {
            return None;
        }
        let s = std::str::from_utf8(&bytes[..bytes.len() - 1]).ok()?;
        let v: Vec<&str> = s.split(' ').collect();
        if ![3, 10].contains(&v.len()) || !valid_volume(v[0]) {
            return None;
        }
        let mut r = Self {
            volume: v[0].into(),
            instance: nonzero(v[1])?,
            generation: nonzero(v[2])?,
            info: None,
        };
        if v.len() == 10 {
            let decimal = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
            if !v[3..].iter().all(|s| decimal(s)) || parse_id(v[3])? != id {
                return None;
            }
            r.info = Some(RecordedInfo {
                id,
                queues: v[4].parse().ok()?,
                depth: v[5].parse().ok()?,
                bytes: v[6].parse().ok()?,
                flags: v[7].parse().ok()?,
                uid: v[8].parse().ok()?,
                gid: v[9].parse().ok()?,
            });
            let i = r.info.as_ref()?;
            if i.queues == 0 || i.depth == 0 || i.bytes == 0 {
                return None;
            }
        }
        Some(r)
    }
}

#[derive(Debug, Eq, PartialEq)]
pub struct Identity {
    pub boot: String,
    pub instance: u64,
    pub generation: u64,
    pub first_epoch: u64,
    pub rdev: Rdev,
    pub diskseq: u64,
}
impl Identity {
    pub fn parse(words: &[&str]) -> Option<Self> {
        if words.len() != 6 || !canonical_boot(words[0]) {
            return None;
        }
        Some(Self {
            boot: words[0].into(),
            instance: nonzero(words[1])?,
            generation: nonzero(words[2])?,
            first_epoch: nonzero(words[3])?,
            rdev: Rdev::parse(words[4])?,
            diskseq: nonzero(words[5])?,
        })
    }
}

#[derive(Debug, Eq, PartialEq)]
pub struct IdentityV2 {
    pub boot: String,
    pub instance: u64,
    pub generation: u64,
    pub first_epoch: u64,
    pub lid: Option<[u8; 16]>,
    pub rdev: Rdev,
    pub diskseq: u64,
}
impl IdentityV2 {
    pub fn parse(words: &[&str]) -> Option<Self> {
        if words.len() != 7 || !canonical_boot(words[0]) {
            return None;
        }
        let first_epoch = decimal_u64(words[3])?;
        let lid = if first_epoch == 0 {
            Some(parse_lid(words[4])?)
        } else if words[4] == "-" {
            None
        } else {
            return None;
        };
        Some(Self {
            boot: words[0].into(),
            instance: nonzero(words[1])?,
            generation: nonzero(words[2])?,
            first_epoch,
            lid,
            rdev: Rdev::parse(words[5])?,
            diskseq: nonzero(words[6])?,
        })
    }

    pub fn lid_text(&self) -> String {
        self.lid.map(format_lid).unwrap_or_else(|| "-".into())
    }
}

/// A readonly device key (issue #79): exactly 32 lowercase hex digits, the plugin's 128-bit
/// random per-publication nonce.
pub fn valid_readonly_key(key: &str) -> bool {
    key.len() == 32
        && key
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

pub fn decode_epoch(bytes: &[u8]) -> Option<u64> {
    if bytes.len() as u64 > 21 {
        return None;
    }
    let digits = bytes.strip_suffix(b"\n").unwrap_or(bytes);
    if digits.is_empty() || digits[0] == b'0' || !digits.iter().all(u8::is_ascii_digit) {
        return None;
    }
    std::str::from_utf8(digits).ok()?.parse().ok()
}

/// Canonical unpadded base64url for new operation credentials. This is bounded inert
/// decoding only: accepting bytes supplies no signature, process or attachment authority.
pub fn decode_base64url(text: &str) -> Option<Vec<u8>> {
    if text.is_empty() || text.len() > 4096 || text.len() % 4 == 1 {
        return None;
    }
    let digit = |byte: u8| match byte {
        b'A'..=b'Z' => Some(byte - b'A'),
        b'a'..=b'z' => Some(byte - b'a' + 26),
        b'0'..=b'9' => Some(byte - b'0' + 52),
        b'-' => Some(62),
        b'_' => Some(63),
        _ => None,
    };
    let mut decoded = Vec::with_capacity(text.len() * 3 / 4);
    for group in text.as_bytes().chunks(4) {
        let mut bits = 0u32;
        for (index, &byte) in group.iter().enumerate() {
            bits |= u32::from(digit(byte)?) << (18 - index * 6);
        }
        if (group.len() == 2 && bits & 0xffff != 0) || (group.len() == 3 && bits & 0xff != 0) {
            return None;
        }
        decoded.extend_from_slice(&bits.to_be_bytes()[1..group.len()]);
    }
    Some(decoded)
}

/// A lease of the lab's fixture: the process's instance, in 16 hex digits as `scrub status` prints
/// it, and the lease's number in that process.
#[cfg(feature = "lab-tools")]
pub fn parse_lease(s: &str) -> Option<(u64, u64)> {
    let (instance, number) = s.split_once('-')?;
    let hex = |b: u8| b.is_ascii_digit() || (b'a'..=b'f').contains(&b);
    if instance.len() != 16 || !instance.bytes().all(hex) {
        return None;
    }
    Some((
        u64::from_str_radix(instance, 16).ok()?,
        decimal_u64(number)?,
    ))
}

/// Decode one bounded socket command. This validates text and arity only; attach proof
/// verification, fresh clock observations and registry admission remain with the caller.
pub fn decode_control(bytes: &[u8]) -> Result<Vec<&str>, String> {
    let v2 = bytes
        .split(|b| *b == b' ')
        .next()
        .is_some_and(|cmd| cmd.ends_with(b"-v2"));
    if bytes.len() > if v2 { 1024 } else { 64 << 10 } {
        return Err("oversized command".into());
    }
    let line = std::str::from_utf8(bytes).map_err(|_| "non-UTF8 command")?;
    let words: Vec<_> = line.split_whitespace().collect();
    let command = words.first().copied().unwrap_or_default();
    let operation_command = [
        "attach-operation",
        "attachment-status",
        "attachment-status-v2",
        "attach-init",
        "initialization-status",
    ]
    .contains(&command);
    let names_volume = [
        "attach",
        "attach-operation",
        "attachment-status",
        "attachment-status-v2",
        "attach-init",
        "initialization-status",
        "detach",
        "detach-device",
        "detach-device-v2",
        "delete",
        "device-info",
        "device-info-v2",
        "attach-readonly",
        "readonly-device-info",
        "detach-readonly",
    ]
    .contains(&command)
        || (["status", "copies"].contains(&command) && words.len() > 1);
    // Malformed operation operands may contain credentials in shifted positions. Never
    // echo an unverified operand or an unknown command when reporting parser errors.
    let error = |message: &str| match words.get(1) {
        Some(volume) if names_volume && !operation_command && valid_volume(volume) => {
            format!("{volume}: {message}")
        }
        _ => message.to_string(),
    };
    if !bytes.ends_with(b"\n") {
        return Err(error("unterminated or oversized command"));
    }
    if line[..line.len() - 1].contains(['\n', '\r', '\0'])
        || (operation_command
            && !bytes[..bytes.len() - 1]
                .iter()
                .all(|byte| (b' '..=b'~').contains(byte)))
    {
        return Err(error("invalid command bytes"));
    }
    if command.is_empty() {
        return Err("empty command".into());
    }
    if names_volume && words.get(1).is_some_and(|v| !valid_volume(v)) {
        return Err(error("invalid volume name"));
    }
    if let ["maintenance", "end", volume, ..] = words.as_slice()
        && !valid_volume(volume)
    {
        return Err("invalid volume name".into());
    }
    let valid = match words.as_slice() {
        ["clock-status" | "attach-challenge" | "list" | "status" | "maintenance" | "copies"]
        | ["maintenance", "end", _]
        | ["scrub", "start" | "stop" | "status"] => true,
        [
            "detach" | "delete" | "device-info" | "device-info-v2" | "status" | "copies",
            _,
        ] => true,
        [
            "attachment-status" | "attachment-status-v2" | "initialization-status",
            _,
            operation,
        ] => valid_operation(operation),
        ["attach-operation", _, operation, token, handoff] => {
            valid_operation(operation)
                && [token, handoff]
                    .iter()
                    .all(|text| decode_base64url(text).is_some())
        }
        ["attach-init", _, operation, ticket, token, handoff] => {
            valid_operation(operation)
                && [ticket, token, handoff]
                    .iter()
                    .all(|text| decode_base64url(text).is_some())
        }
        ["detach-device" | "detach-readonly", _, identity @ ..] => {
            Identity::parse(identity).is_some()
        }
        ["detach-device-v2", _, identity @ ..] => IdentityV2::parse(identity).is_some(),
        ["attach-readonly", _, b, i, g, f, r, d, key] => {
            Identity::parse(&[*b, *i, *g, *f, *r, *d]).is_some() && valid_readonly_key(key)
        }
        ["readonly-device-info", _, rdev] => Rdev::parse(rdev).is_some(),
        ["attach", _, token, handoff, within @ ..] if within.len() <= 1 => {
            token.len() <= 4096
                && handoff.len() == 179
                && within.first().is_none_or(|s| {
                    !s.is_empty()
                        && s.bytes().all(|b| b.is_ascii_digit())
                        && s.parse::<u64>().is_ok()
                })
        }
        // A build without the fixture refuses these lines as it does any unknown one: the lab
        // tells the two builds apart by that.
        #[cfg(feature = "lab-tools")]
        ["fixture", "status"] => true,
        #[cfg(feature = "lab-tools")]
        ["fixture", "pin", volume, chunk, block] => {
            valid_volume(volume) && decimal_u64(chunk).is_some() && decimal_u64(block).is_some()
        }
        #[cfg(feature = "lab-tools")]
        ["fixture", "check" | "release", lease] => parse_lease(lease).is_some(),
        _ => false,
    };
    if !valid {
        if ["detach-device", "detach-readonly"].contains(&command)
            && let Some(volume) = words.get(1)
        {
            return Err(format!("{volume}: identity: invalid attachment identity"));
        }
        return Err(error("invalid command arguments"));
    }
    Ok(words)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde::Deserialize;
    #[derive(Deserialize)]
    struct Case {
        value: String,
        valid: bool,
    }
    #[derive(Deserialize)]
    struct Lifetime {
        words: Vec<String>,
        valid: bool,
    }
    #[derive(Deserialize)]
    struct Vectors {
        ids: Vec<Case>,
        ublk_ids: Vec<Case>,
        lifetimes: Vec<Lifetime>,
        operations: Vec<Case>,
        credentials: Vec<Case>,
        operation_commands: Vec<Case>,
        readonly_keys: Vec<Case>,
        readonly_commands: Vec<Case>,
    }

    #[test]
    fn versioned_commands_are_exact_and_bounded() {
        const BOOT: &str = "01234567-89ab-cdef-0123-456789abcdef";
        const LID: &str = "01010101-0101-0101-0101-010101010101";
        const OP: &str = "00112233-4455-4677-8899-aabbccddeeff";
        let detach = |first: &str, lid: &str| {
            format!("detach-device-v2 v {BOOT} 7 1 {first} {lid} 259:83 12\n")
        };
        let max = u64::MAX.to_string();
        for line in [
            "device-info-v2 v\n".into(),
            format!("attachment-status-v2 v {OP}\n"),
            detach("0", LID),
            detach("9", "-"),
            detach(&max, "-"),
        ] {
            assert!(decode_control(line.as_bytes()).is_ok(), "{line}");
        }
        for line in [
            "device-info-v2\n".into(),
            "device-info-v2 v v\n".into(),
            "device-info-v2 v".into(),
            "device-info-v3 v\n".into(),
            "attachment-status-v2 v\n".into(),
            format!("attachment-status-v2 v {OP} {LID}\n"),
            format!("attachment-status-v2 v {}\n", OP.to_uppercase()),
            format!("detach-device v {BOOT} 7 1 0 259:83 12\n"),
            detach("0", "-"),
            detach("0", "00000000-0000-0000-0000-000000000000"),
            detach("0", &LID.replace("01", "0A")),
            detach("0", &LID.replace('-', "")),
            detach("00", LID),
            detach("+0", LID),
            detach("9", LID),
            detach("09", "-"),
            detach(&format!("{max}0"), "-"),
            detach("9", "- -"),
        ] {
            let valid = decode_control(line.as_bytes()).is_ok_and(|words| {
                // The daemon's dispatch refuses the names it does not know.
                words[0] != "device-info-v3"
            });
            assert!(!valid, "{line}");
        }
        let padded = |len: usize| format!("device-info-v2 {}v\n", " ".repeat(len - 17));
        assert_eq!(padded(1024).len(), 1024);
        assert!(decode_control(padded(1024).as_bytes()).is_ok());
        let long = decode_control(padded(1025).as_bytes()).unwrap_err();
        assert_eq!(long, "oversized command");
    }

    #[test]
    fn scrub_lines_are_exact() {
        for word in ["start", "stop", "status"] {
            let line = format!("scrub {word}\n");
            assert_eq!(decode_control(line.as_bytes()), Ok(vec!["scrub", word]));
        }
        for line in [
            "scrub",
            "scrub begin",
            "scrub START",
            "scrub start 1",
            "scrub start v",
            "scrub stop 1",
            "scrub status v",
            "scrub status status",
            "scrubstart",
            "Scrub start",
        ] {
            let error = decode_control(format!("{line}\n").as_bytes()).unwrap_err();
            assert_eq!(error, "invalid command arguments", "{line}");
        }
    }

    #[test]
    fn fixture_lines_are_of_the_labs_build_alone() {
        let max = u64::MAX;
        for line in [
            "fixture status".to_string(),
            "fixture pin scrub-1-0123abcd 0 0".into(),
            format!("fixture pin v {max} {max}"),
            "fixture check 00000000000000a7-1".into(),
            format!("fixture release ffffffffffffffff-{max}"),
        ] {
            let bytes = format!("{line}\n");
            let got = decode_control(bytes.as_bytes());
            if cfg!(feature = "lab-tools") {
                assert_eq!(got, Ok(line.split(' ').collect()), "{line}");
            } else {
                assert_eq!(got, Err("invalid command arguments".into()), "{line}");
            }
        }
        for line in [
            "fixture".to_string(),
            "fixture status 1".into(),
            "fixture Status".into(),
            "fixture pin".into(),
            "fixture pin v 0".into(),
            "fixture pin v 0 0 0".into(),
            "fixture pin ../v 0 0".into(),
            "fixture pin v -1 0".into(),
            "fixture pin v 0 +1".into(),
            "fixture pin v 00 0".into(),
            "fixture pin v 0x1 0".into(),
            format!("fixture pin v 0 {max}0"),
            "fixture check".into(),
            "fixture check 1".into(),
            "fixture check 00000000000000a7".into(),
            "fixture check 00000000000000a7-".into(),
            "fixture check 00000000000000a7-1-1".into(),
            "fixture check 00000000000000A7-1".into(),
            "fixture check 0000000000000a7-1".into(),
            "fixture check +0000000000000a7-1".into(),
            "fixture check 00000000000000a7-+1".into(),
            "fixture check 00000000000000a7-1 1".into(),
            "fixture release".into(),
            "fixture release x-1".into(),
        ] {
            let error = decode_control(format!("{line}\n").as_bytes()).unwrap_err();
            assert_eq!(error, "invalid command arguments", "{line}");
        }
    }

    #[test]
    fn shared_metadata_ids_device_ids_and_lifetime_vectors() {
        let vectors: Vectors = serde_json::from_str(include_str!(
            "../../../../control/csi/testdata/control-text-vectors.json"
        ))
        .unwrap();
        for case in vectors.ids {
            assert_eq!(valid_volume(&case.value), case.valid, "{:?}", case.value);
        }
        for case in vectors.ublk_ids {
            assert_eq!(
                parse_id(&case.value).is_some(),
                case.valid,
                "{:?}",
                case.value
            );
        }
        for case in vectors.lifetimes {
            let words: Vec<_> = case.words.iter().map(String::as_str).collect();
            assert_eq!(
                Identity::parse(&words).is_some(),
                case.valid,
                "{:?}",
                case.words
            );
        }
        for case in vectors.operations {
            assert_eq!(
                valid_operation(&case.value),
                case.valid,
                "operation {:?}",
                case.value
            );
        }
        for case in vectors.credentials {
            assert_eq!(
                decode_base64url(&case.value).is_some(),
                case.valid,
                "rawurl length {}",
                case.value.len()
            );
        }
        for case in vectors.operation_commands {
            assert_eq!(
                decode_control(case.value.as_bytes()).is_ok(),
                case.valid,
                "{:?}",
                case.value
            );
        }
        for case in vectors.readonly_keys {
            assert_eq!(
                valid_readonly_key(&case.value),
                case.valid,
                "key {:?}",
                case.value
            );
        }
        for case in vectors.readonly_commands {
            assert_eq!(
                decode_control(case.value.as_bytes()).is_ok(),
                case.valid,
                "{:?}",
                case.value
            );
        }
    }

    #[test]
    fn operation_text_framing_and_each_credential_boundary_are_strict() {
        let op = "00112233-4455-4677-8899-aabbccddeeff";
        let valid = format!("attach-init v {op} AA AAA AAAA\n");
        for bytes in [
            valid.replace(' ', "\t").into_bytes(),
            valid.replace(' ', "\u{a0}").into_bytes(),
            valid.replace("AA AAA", "AA\0 AAA").into_bytes(),
            valid.replace("AA AAA", "AA\r AAA").into_bytes(),
            valid.replace("AA AAA", "AA\n AAA").into_bytes(),
            valid.trim_end().as_bytes().to_vec(),
            vec![255, b'\n'],
            vec![b'A'; (64 << 10) + 1],
        ] {
            assert!(decode_control(&bytes).is_err());
        }
        for command in ["attach-operation", "attach-init"] {
            let count = if command == "attach-init" { 3 } else { 2 };
            for position in 0..count {
                for (operand, valid) in [
                    ("A".repeat(4096), true),
                    ("A".repeat(4097), false),
                    ("AB".into(), false),
                    ("AAB".into(), false),
                    ("AA=".into(), false),
                    ("AA+".into(), false),
                    ("AA/".into(), false),
                ] {
                    let mut operands = vec!["AA".to_string(); count];
                    operands[position] = operand;
                    let line = format!("{command} v {op} {}\n", operands.join(" "));
                    assert_eq!(
                        decode_control(line.as_bytes()).is_ok(),
                        valid,
                        "{command} position{position}"
                    );
                }
            }
        }
    }
}
