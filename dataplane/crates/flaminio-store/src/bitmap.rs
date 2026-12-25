//! In-memory allocation bitmap with dirty tracking per on-disk bitmap page.

use std::collections::BTreeSet;

use flaminio_format::consts::BITS_PER_BITMAP_PAGE;
use flaminio_format::meta::BitmapPage;

pub(crate) struct Bitmap {
    words: Vec<u64>,
    /// Free bits that must not be allocated yet (quarantined or pinned). Never persisted.
    blocked: Vec<u64>,
    blocked_count: u64,
    /// The blocked bits that are quarantined, pinned or not.
    quarantined: u64,
    len: u64,
    ones: u64,
    dirty: BTreeSet<u64>,
    cursor: u64,
    first_fit: bool,
}

impl Bitmap {
    pub(crate) fn new(len: u64) -> Self {
        Self {
            words: vec![0; len.div_ceil(64) as usize],
            blocked: vec![0; len.div_ceil(64) as usize],
            blocked_count: 0,
            quarantined: 0,
            len,
            ones: 0,
            dirty: BTreeSet::new(),
            cursor: 0,
            first_fit: false,
        }
    }

    /// Always allocate the lowest free bits instead of continuing from a rotating cursor.
    pub(crate) fn set_first_fit(&mut self, first_fit: bool) {
        self.first_fit = first_fit;
    }

    /// Loads the bits of on-disk page `page_index` without marking anything dirty.
    pub(crate) fn load_page(&mut self, page_index: u64, page: &BitmapPage) {
        let first = page_index * BITS_PER_BITMAP_PAGE;
        let count = BITS_PER_BITMAP_PAGE.min(self.len.saturating_sub(first));
        for i in 0..count {
            if page.get(i) {
                let bit = first + i;
                self.words[(bit / 64) as usize] |= 1 << (bit % 64);
            }
        }
        self.ones = self.words.iter().map(|w| u64::from(w.count_ones())).sum();
    }

    pub(crate) fn len(&self) -> u64 {
        self.len
    }

    pub(crate) fn ones(&self) -> u64 {
        self.ones
    }

    /// Bits that can be allocated now.
    pub(crate) fn free(&self) -> u64 {
        self.len - self.ones - self.blocked_count
    }

    /// Keeps the free bit `i` from being allocated until [`unblock_all`](Self::unblock_all).
    /// `quarantine`: not only because it is pinned.
    pub(crate) fn block(&mut self, i: u64, quarantine: bool) {
        let (w, m) = ((i / 64) as usize, 1 << (i % 64));
        if self.blocked[w] & m == 0 {
            self.blocked[w] |= m;
            self.blocked_count += 1;
            self.quarantined += u64::from(quarantine);
        }
    }

    /// Blocked bits, without those that only a pin blocks.
    pub(crate) fn quarantined(&self) -> u64 {
        self.quarantined
    }

    /// Ends the quarantine: unblocks every bit but those in `pinned`. Called at every change of
    /// the store, so it returns at once while nothing else is blocked.
    pub(crate) fn unblock_all<const N: usize>(&mut self, mut pinned: [Option<u64>; N]) {
        self.quarantined = 0;
        for i in 0..N {
            // A bit pinned twice is blocked once.
            pinned[i] = pinned[i].filter(|&p| {
                self.blocked[(p / 64) as usize] & (1 << (p % 64)) != 0
                    && !pinned[..i].contains(&Some(p))
            });
        }
        if self.blocked_count == pinned.iter().flatten().count() as u64 {
            return;
        }
        self.blocked.fill(0);
        self.blocked_count = 0;
        for p in pinned.into_iter().flatten() {
            self.block(p, false);
        }
    }

    fn taken(&self, i: u64) -> bool {
        let (w, m) = ((i / 64) as usize, 1 << (i % 64));
        (self.words[w] | self.blocked[w]) & m != 0
    }

    pub(crate) fn get(&self, i: u64) -> bool {
        i < self.len && self.words[(i / 64) as usize] & (1 << (i % 64)) != 0
    }

    pub(crate) fn set(&mut self, i: u64, value: bool) {
        assert!(i < self.len, "bit {i} out of range");
        let word = &mut self.words[(i / 64) as usize];
        let mask = 1 << (i % 64);
        if (*word & mask != 0) != value {
            *word ^= mask;
            if value {
                self.ones += 1;
            } else {
                self.ones -= 1;
            }
            self.dirty.insert(i / BITS_PER_BITMAP_PAGE);
        }
    }

    /// Allocates up to `max` consecutive free bits, searching from a rotating cursor (or from 0
    /// with first-fit). Returns the first bit and how many were allocated.
    pub(crate) fn alloc_run(&mut self, max: u64) -> Option<(u64, u64)> {
        if max == 0 || self.ones + self.blocked_count == self.len {
            return None;
        }
        let from = if self.first_fit { 0 } else { self.cursor };
        let start = self.find_free(from).or_else(|| self.find_free(0))?;
        let mut n = 0;
        while n < max && start + n < self.len && !self.taken(start + n) {
            self.set(start + n, true);
            n += 1;
        }
        self.cursor = (start + n) % self.len;
        Some((start, n))
    }

    fn find_free(&self, from: u64) -> Option<u64> {
        let mut i = from;
        while i < self.len {
            let w = self.words[(i / 64) as usize] | self.blocked[(i / 64) as usize];
            if w == u64::MAX {
                i = (i / 64 + 1) * 64;
                continue;
            }
            if w & (1 << (i % 64)) == 0 {
                return Some(i);
            }
            i += 1;
        }
        None
    }

    /// The on-disk form of page `page_index`.
    pub(crate) fn to_page(&self, page_index: u64) -> BitmapPage {
        let first = page_index * BITS_PER_BITMAP_PAGE;
        let mut page = BitmapPage::new(first);
        let count = BITS_PER_BITMAP_PAGE.min(self.len.saturating_sub(first));
        for i in 0..count {
            if self.get(first + i) {
                page.set(i, true);
            }
        }
        page
    }

    pub(crate) fn take_dirty(&mut self) -> Vec<u64> {
        std::mem::take(&mut self.dirty).into_iter().collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn allocates_runs_and_wraps() {
        let mut b = Bitmap::new(200);
        assert_eq!(b.alloc_run(10), Some((0, 10)));
        b.set(15, true);
        assert_eq!(
            b.alloc_run(10),
            Some((10, 5)),
            "run stops at an allocated bit"
        );
        assert_eq!(b.alloc_run(1000), Some((16, 184)), "run stops at the end");
        assert_eq!(b.alloc_run(1), None);
        b.set(3, false);
        assert_eq!(b.alloc_run(5), Some((3, 1)), "search wraps to the start");
        assert_eq!(b.ones(), 200);
    }

    #[test]
    fn blocked_bits_are_free_but_not_allocatable() {
        let mut b = Bitmap::new(8);
        b.block(0, true);
        b.block(1, true);
        assert_eq!(b.free(), 6);
        assert_eq!(b.alloc_run(8), Some((2, 6)));
        assert_eq!(b.alloc_run(1), None);
        assert!(!b.get(0), "blocked bits stay free in the persisted bitmap");
        b.unblock_all([None]);
        assert_eq!(b.alloc_run(8), Some((0, 2)));
    }

    #[test]
    fn a_pinned_bit_stays_blocked() {
        let mut b = Bitmap::new(8);
        b.block(0, true);
        b.block(3, true);
        assert_eq!((b.quarantined(), b.free()), (2, 6), "3 is both");
        b.unblock_all([Some(3)]);
        assert_eq!((b.quarantined(), b.free()), (0, 7), "3 is only pinned");
        assert_eq!(b.alloc_run(8), Some((0, 3)));
        assert_eq!(b.alloc_run(8), Some((4, 4)));
        assert_eq!(b.alloc_run(1), None);
        b.unblock_all([Some(3)]);
        assert_eq!(b.blocked_count, 1);
        b.unblock_all([Some(5)]);
        assert_eq!(b.blocked_count, 0, "a pin blocks nothing by itself");
        assert_eq!(b.alloc_run(8), Some((3, 1)));
    }

    #[test]
    fn two_pins_block_their_bits_and_count_one_bit_once() {
        let mut b = Bitmap::new(8);
        for i in [1, 3, 6] {
            b.block(i, true);
        }
        b.unblock_all([Some(3), Some(6)]);
        assert_eq!((b.quarantined(), b.free()), (0, 6));
        b.unblock_all([Some(3), Some(3)]);
        assert_eq!(b.free(), 7);
        b.unblock_all([Some(3), Some(3)]);
        assert_eq!(b.free(), 7, "nor does it add up");
        b.block(5, true);
        b.unblock_all([Some(3), Some(3)]);
        assert_eq!(b.free(), 7, "5 is back");
        b.unblock_all([None, Some(3)]);
        assert_eq!(b.free(), 7, "either pin holds it");
        b.unblock_all([None, None]);
        assert_eq!(b.free(), 8);
    }

    #[test]
    fn page_roundtrip_and_dirty_tracking() {
        let len = 2 * BITS_PER_BITMAP_PAGE + 5;
        let mut b = Bitmap::new(len);
        b.set(1, true);
        b.set(len - 1, true);
        assert_eq!(b.take_dirty(), vec![0, 2]);
        let mut c = Bitmap::new(len);
        for p in 0..3 {
            c.load_page(p, &b.to_page(p));
        }
        assert!(c.get(1) && c.get(len - 1) && !c.get(2));
        assert_eq!(c.ones(), 2);
        assert!(c.take_dirty().is_empty());
    }
}
