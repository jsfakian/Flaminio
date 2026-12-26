use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::Duration;

use flaminio_format::Uuid;
use flaminio_node::scrub::{ScrubReport, ScrubTotals};
use flaminio_store::{ChunkKey, ScrubFinding};

use super::*;

const BLOCK: usize = BLOCK_SIZE;

/// A wake that counts, and a channel for the answers.
fn sink() -> (
    mpsc::Sender<Input>,
    Wake,
    mpsc::Receiver<Input>,
    Arc<AtomicUsize>,
) {
    let (tx, rx) = mpsc::channel();
    let wakes = Arc::new(AtomicUsize::new(0));
    let count = wakes.clone();
    let wake: Wake = Arc::new(move || {
        count.fetch_add(1, Ordering::SeqCst);
    });
    (tx, wake, rx, wakes)
}

fn answer(rx: &mpsc::Receiver<Input>) -> (u64, io::Result<Vec<u32>>) {
    match rx.recv_timeout(Duration::from_secs(10)) {
        Ok(Input::ScrubDone { id, result }) => (id, result),
        other => panic!("no answer: {}", other.is_ok()),
    }
}

fn read(id: u64, offset: u64, len: usize) -> ScrubRead {
    ScrubRead { id, offset, len }
}

/// The reader on a duplicate of a device's descriptor, as the node starts it.
#[cfg(target_os = "linux")]
#[test]
fn the_reader_answers_checksums_or_an_error() {
    use flaminio_store::BlockDevice;
    use flaminio_uring::UringDevice;
    let path = std::env::temp_dir().join(format!("flaminio-scrub-io-{}", std::process::id()));
    File::create(&path)
        .and_then(|f| f.set_len(1 << 20))
        .unwrap();
    let dev = match UringDevice::open(&path, true) {
        Ok(dev) => dev,
        Err(e) => {
            std::fs::remove_file(&path).unwrap();
            eprintln!("skipped, no direct I/O here: {e}");
            return;
        }
    };
    let mut data = AlignedBuf::zeroed(MAX_READ);
    for (i, b) in data.iter_mut().enumerate() {
        *b = (i / BLOCK + i % 251) as u8;
    }
    dev.write_at(128 << 10, &data).unwrap();
    let medium = File::from(dev.try_clone_fd().unwrap());
    let (tx, wake, rx, wakes) = sink();
    let reader = Reader::spawn(medium, tx, wake).unwrap();

    reader.submit(read(7, 128 << 10, MAX_READ));
    let (id, crcs) = answer(&rx);
    assert_eq!((id, crcs.unwrap()), (7, block_checksums(&data)));
    // A shorter read after a longer one has nothing of it.
    reader.submit(read(8, (128 << 10) + BLOCK_SIZE_U64, BLOCK));
    let want = block_checksums(&data[BLOCK..2 * BLOCK]);
    assert_eq!(answer(&rx).1.unwrap(), want);

    // Past the end: an error, not the checksums of what there is.
    for (offset, len) in [((1 << 20) - BLOCK_SIZE_U64, 2 * BLOCK), (1 << 20, BLOCK)] {
        reader.submit(read(9, offset, len));
        let (id, result) = answer(&rx);
        assert_eq!(id, 9);
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::UnexpectedEof);
    }
    // Not whole blocks, nothing, or too much: refused before a read.
    for (offset, len) in [
        (512, BLOCK),
        (0, 512),
        (0, BLOCK + 1),
        (0, 0),
        (0, MAX_READ + BLOCK),
    ] {
        reader.submit(read(10, offset, len));
        let e = answer(&rx).1.unwrap_err();
        assert_eq!(e.kind(), io::ErrorKind::InvalidInput, "{offset} {len}");
    }
    reader.submit(read(11, 0, BLOCK));
    assert_eq!(answer(&rx).1.unwrap(), block_checksums(&[0; BLOCK]));
    drop(reader);
    // Each answer wakes the engine, after it is in the channel. The thread ends with the reader.
    assert!(matches!(
        rx.recv_timeout(Duration::from_secs(10)),
        Err(mpsc::RecvTimeoutError::Disconnected)
    ));
    assert_eq!(wakes.load(Ordering::SeqCst), 10);
    std::fs::remove_file(path).unwrap();
}

#[test]
fn a_panic_and_a_lost_thread_are_answered() {
    let (tx, wake, rx, wakes) = sink();
    let reader = Reader::start(
        |r| {
            assert_ne!(r.id, 1, "test panic");
            Ok(vec![r.id as u32])
        },
        tx.clone(),
        wake.clone(),
    )
    .unwrap();
    reader.submit(read(1, 0, BLOCK));
    let (id, result) = answer(&rx);
    assert_eq!((id, result.is_err()), (1, true));
    // The thread goes on.
    reader.submit(read(2, 0, BLOCK));
    assert_eq!(answer(&rx).1.unwrap(), [2]);

    let gone = Reader {
        reads: mpsc::channel().0,
        answers: Answers { inputs: tx, wake },
    };
    let before = wakes.load(Ordering::SeqCst);
    gone.submit(read(3, 0, BLOCK));
    let (id, result) = answer(&rx);
    assert_eq!((id, result.is_err()), (3, true));
    assert!(wakes.load(Ordering::SeqCst) > before);
}

/// A pass whose every number is as long as it can be.
pub(crate) fn longest(ended: bool) -> ScrubPass {
    let now = Instant::now();
    ScrubPass {
        id: u64::MAX,
        started: now,
        ended: ended.then_some((now, ScrubEnd::Poisoned)),
        checked: u64::MAX,
        skipped: u64::MAX,
        blocks_left: u64::MAX,
        mismatches: u64::MAX,
        unreadable: u64::MAX,
        findings: vec![
            ScrubFinding {
                key: ChunkKey {
                    volume: Uuid([0xFF; 16]),
                    index: u64::MAX,
                },
                layer: usize::MAX,
                block: u64::MAX,
                kind: ScrubFindingKind::Unreadable,
            };
            MAX_FINDINGS
        ],
    }
}

/// A status with two full lists of the longest findings.
pub(crate) fn longest_status() -> ScrubStatus {
    ScrubStatus {
        disk: Uuid([0xFF; 16]),
        scrub: Some(ScrubReport {
            rate: u64::MAX,
            next_start: Some(Instant::now()),
            running: Some(longest(false)),
            last: Some(longest(true)),
            totals: ScrubTotals {
                passes: u64::MAX,
                checked: u64::MAX,
                mismatches: u64::MAX,
                unreadable: u64::MAX,
            },
        }),
    }
}

#[test]
fn the_status_is_one_line_of_fixed_words() {
    let now = Instant::now() + Duration::from_secs(1000);
    let wall = SystemTime::UNIX_EPOCH + Duration::from_secs(1_800_000_000);
    let ago = |s| now - Duration::from_secs(s);
    let volume = Uuid([0xAB; 16]);
    let finding = |block, kind| ScrubFinding {
        key: ChunkKey { volume, index: 3 },
        layer: 1,
        block,
        kind,
    };
    let last = ScrubPass {
        id: 1,
        started: ago(500),
        ended: Some((ago(100), ScrubEnd::Complete)),
        checked: 90,
        skipped: 2,
        blocks_left: 0,
        mismatches: 2,
        unreadable: 1,
        findings: vec![
            finding(7, ScrubFindingKind::Mismatch),
            finding(9, ScrubFindingKind::Unreadable),
        ],
    };
    let mut report = ScrubReport {
        rate: 32 << 20,
        next_start: Some(now + Duration::from_secs(3600)),
        running: None,
        last: Some(last.clone()),
        totals: ScrubTotals {
            passes: 1,
            checked: 90,
            mismatches: 2,
            unreadable: 1,
        },
    };
    let json = |scrub: Option<&ScrubReport>| {
        let status = ScrubStatus {
            disk: Uuid([0x11; 16]),
            scrub: scrub.cloned(),
        };
        status_json(&status, 0xA1, now, wall).unwrap()
    };
    let expected = concat!(
        r#"{"disk":"11111111-1111-1111-1111-111111111111","generation":"00000000000000a1","#,
        r#""state":"idle","reason":null,"rate_mib":32,"next_start":1800003600,"running":null,"#,
        r#""last":{"pass":1,"start":1799999500,"end":1799999900,"result":"complete","#,
        r#""reason":null,"checked_blocks":90,"skipped_blocks":2,"estimated_remaining":0,"#,
        r#""mismatches":2,"unreadable":1,"omitted_findings":1,"findings":["#,
        r#"{"volume":"abababab-abab-abab-abab-abababababab","chunk":3,"layer":1,"block":7,"#,
        r#""kind":"mismatch"},"#,
        r#"{"volume":"abababab-abab-abab-abab-abababababab","chunk":3,"layer":1,"block":9,"#,
        r#""kind":"unreadable"}]},"#,
        r#""since_start":{"passes":1,"checked_blocks":90,"mismatches":2,"unreadable":1}}"#,
    );
    assert_eq!(json(Some(&report)), expected);

    for (how, result, reason) in [
        (ScrubEnd::Operator, "stopped", "operator"),
        (ScrubEnd::Shutdown, "stopped", "shutdown"),
        (ScrubEnd::Poisoned, "failed", "poisoned"),
    ] {
        report.last.as_mut().unwrap().ended = Some((now, how));
        let v: serde_json::Value = serde_json::from_str(&json(Some(&report))).unwrap();
        assert_eq!(v["last"]["result"], result);
        assert_eq!(v["last"]["reason"], reason);
    }
    report.next_start = None;
    report.running = Some(ScrubPass {
        ended: None,
        ..last
    });
    let v: serde_json::Value = serde_json::from_str(&json(Some(&report))).unwrap();
    assert_eq!(v["state"], "running");
    assert!(v["next_start"].is_null() && v["running"]["end"].is_null());
    assert!(v["running"]["result"].is_null());

    let unavailable = concat!(
        r#"{"disk":"11111111-1111-1111-1111-111111111111","generation":"00000000000000a1","#,
        r#""state":"unavailable","reason":"buffered","rate_mib":null,"next_start":null,"#,
        r#""running":null,"last":null,"since_start":null}"#,
    );
    assert_eq!(json(None), unavailable);
}
