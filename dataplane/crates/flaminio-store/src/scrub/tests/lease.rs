//! Tests of the lab's lease, and of its pin beside the scrub's.

use super::*;

fn refusal(s: &mut Store<MemDevice>, chunk: u64, block: u64) -> String {
    s.lease_block(key(chunk), block).unwrap_err().to_string()
}

#[test]
fn a_lease_is_refused_for_anything_but_a_stored_block() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let last = CHUNK / BLOCK - 1;
    for (chunk, block, why) in [
        (1, 0, "no such chunk"),
        (0, 16, "is not stored"),
        (0, last, "is not stored"),
        (0, last + 1, "is outside the chunk"),
        (0, u64::MAX, "is outside the chunk"),
    ] {
        let text = refusal(&mut s, chunk, block);
        assert!(text.contains(why), "{chunk}/{block}: {text}");
        assert_eq!(s.lease(), None);
    }
    s.discard(key(0), 0, 16 * BLOCK, 1).unwrap();
    assert!(refusal(&mut s, 0, 0).contains("is not stored"));

    // One at a time, whatever the block.
    write(&mut s, 0, 0, 32, 2);
    s.lease_block(key(0), 0).unwrap();
    for block in [0, 16] {
        assert!(refusal(&mut s, 0, block).contains("held already"));
    }
    assert_eq!(s.release_lease(1), Some(false));

    // A snapshot keeps the block's old bytes: neither layer's block will do.
    s.snapshot(key(0), 1, 1).unwrap();
    assert!(refusal(&mut s, 0, 0).contains("more than one layer"));
    write(&mut s, 0, 0, 16, 3);
    assert!(refusal(&mut s, 0, 0).contains("more than one layer"));
}

/// A failed store gives no lease. One that is held can still be asked about and ended.
#[test]
fn a_failed_store_gives_no_lease_and_keeps_the_one_it_gave() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let (id, _) = s.lease_block(key(0), 0).unwrap();
    // The journal batch and its flush succeed; the write in place does not.
    s.device().fail_after(Some(2));
    s.write(key(0), 0, &data(2, 1), 2, 1).unwrap_err();
    assert_eq!(s.lease_changed(id), Some(true));
    assert_eq!(s.release_lease(id), Some(true));
    let again = s.lease_block(key(0), 0);
    assert!(matches!(again, Err(StoreError::Poisoned)), "{again:?}");
}

#[test]
fn a_lease_names_the_block_on_the_device_and_ends_once() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 16, 32, 1);
    assert_eq!((s.lease(), s.lease_changed(0)), (None, None));
    let (id, offset) = s.lease_block(key(0), 37).unwrap();
    assert_eq!((id, offset), (1, offset_of(&s, 0, 2, 5)));
    let mut block = vec![0; BLOCK_SIZE];
    s.device().read_at(offset, &mut block).unwrap();
    assert_eq!(block, data(1, 32)[21 * BLOCK_SIZE..][..BLOCK_SIZE]);
    assert_eq!((s.lease(), s.lease_changed(1)), (Some(1), Some(false)));
    for other in [0, 2, u64::MAX] {
        assert_eq!(s.lease_changed(other), None);
        assert_eq!(s.release_lease(other), None);
    }
    assert_eq!(s.release_lease(1), Some(false));
    assert_eq!((s.lease(), s.release_lease(1)), (None, None));
    assert_eq!(s.lease_block(key(0), 16).unwrap().0, 2);
    assert_eq!(s.lease_changed(1), None, "the first one's number");
}

#[test]
fn a_record_that_covers_the_block_changes_the_lease() {
    type Change = fn(&mut Store<MemDevice>);
    let cases: [(&str, bool, Change); 10] = [
        ("in place", true, |s| write(s, 0, 3, 1, 9)),
        ("in place, its neighbours", false, |s| {
            write(s, 0, 2, 1, 9);
            write(s, 0, 4, 1, 9);
        }),
        ("redirected", true, |s| write(s, 0, 0, 16, 9)),
        ("redirected, the next cluster", false, |s| {
            write(s, 0, 16, 16, 9)
        }),
        ("another chunk", false, |s| write(s, 1, 0, 16, 9)),
        ("discard", true, |s| {
            s.discard(key(0), 0, 16 * BLOCK, 1).unwrap()
        }),
        ("discard, the next cluster", false, |s| {
            s.discard(key(0), 16 * BLOCK, 16 * BLOCK, 1).unwrap()
        }),
        ("delete", true, |s| s.delete_chunk(key(0), 1).unwrap()),
        ("delete another chunk", false, |s| {
            s.delete_chunk(key(1), 1).unwrap()
        }),
        ("fence, checkpoint", false, |s| {
            s.fence(key(0).volume, 2).unwrap();
            s.checkpoint().unwrap();
        }),
    ];
    for (what, changed, change) in cases {
        let mut s = store(64 * KIB);
        s.create_chunk(key(1), CHUNK, CHUNK, 1).unwrap();
        write(&mut s, 0, 0, 32, 1);
        write(&mut s, 1, 0, 16, 2);
        let (id, _) = s.lease_block(key(0), 3).unwrap();
        change(&mut s);
        assert_eq!(s.lease_changed(id), Some(changed), "{what}");
        s.checkpoint().unwrap();
        assert_eq!(s.release_lease(id), Some(changed), "{what}");
    }
}

/// The cluster of the lease is also the one a pass reads: the ticket's end leaves it pinned.
#[test]
fn a_ticket_that_ends_leaves_the_leases_cluster_pinned() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let (id, offset) = s.lease_block(key(0), 0).unwrap();
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let [ticket_pin, lease_pin] = s.state.pinned();
    assert!(ticket_pin.is_some() && ticket_pin == lease_pin);
    let free = s.state.data.free();
    for round in 2..5 {
        free_first_cluster(&mut s, round);
        assert_eq!(s.state.data.free(), free - 1, "one cluster, counted once");
    }
    s.finish_scrub(&mut cursor, t, &Err(io::Error::other("stopped")))
        .unwrap();

    let pinned = lease_pin.unwrap();
    for round in 5..10 {
        free_first_cluster(&mut s, round);
        assert!(!s.state.data.get(pinned), "free on disk");
        assert_ne!(first_cluster(&s), pinned);
        assert_eq!(s.state.data.free(), free - 1);
        assert_eq!(s.stats().data_quarantined, 0, "as with a pass");
    }
    let mut block = vec![0; BLOCK_SIZE];
    s.device().read_at(offset, &mut block).unwrap();
    assert_eq!(block, data(1, 1), "no one else wrote there");
    assert_eq!(s.release_lease(id), Some(true));
    write(&mut s, 0, 0, 16, 10);
    assert_eq!(first_cluster(&s), pinned, "first fit");
}

/// The other way round, and with a cluster each.
#[test]
fn a_lease_that_ends_leaves_the_tickets_cluster_pinned() {
    for block in [0, 16] {
        let mut s = store(64 * KIB);
        write(&mut s, 0, 0, 32, 1);
        let (id, _) = s.lease_block(key(0), block).unwrap();
        let mut cursor = s.start_scrub().unwrap();
        let t = ticket(&mut s, &mut cursor);
        let [ticket_pin, lease_pin] = s.state.pinned().map(Option::unwrap);
        assert_eq!(ticket_pin == lease_pin, block == 0);
        let rewrite = |s: &mut Store<MemDevice>, id| {
            write(s, 0, 0, 32, id);
            s.checkpoint().unwrap();
            stored(s).into_values().map(|(q, _)| q).collect::<Vec<_>>()
        };
        for round in 2..5 {
            let used = rewrite(&mut s, round);
            assert!(!used.contains(&ticket_pin) && !used.contains(&lease_pin));
        }
        assert_eq!(s.release_lease(id), Some(true));
        let mut reused = false;
        for round in 5..8 {
            let used = rewrite(&mut s, round);
            assert!(!used.contains(&ticket_pin));
            reused |= used.contains(&lease_pin);
        }
        assert_eq!(reused, block == 16, "only a cluster of its own came back");
        s.finish_scrub(&mut cursor, t, &Err(io::Error::other("stopped")))
            .unwrap();
        assert!(rewrite(&mut s, 8).contains(&ticket_pin));
    }
}
