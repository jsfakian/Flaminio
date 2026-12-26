//! The scrub pass (docs/issues/46): a walk over every stored block of the disk that checks it
//! against the checksum the map holds. It only reads. The store plans each read and decides what
//! it means; the caller does the device read, at its own pace and off the store's thread.
//!
//! A read races writes, in place and redirected. What tells damage from a race is the watch on
//! the blocks being read: [`State::apply`], the one point where the map and the medium change,
//! marks the blocks a record covers, and a marked block is never reported.

use std::collections::VecDeque;
use std::fmt;
use std::io;

use flaminio_format::consts::{BLOCK_SIZE, BLOCK_SIZE_U64};
use flaminio_format::meta::Phys;
use flaminio_format::record::Record;

use crate::device::BlockDevice;
use crate::error::StoreError;
use crate::state::{ChunkKey, State};
use crate::store::Store;

/// Most blocks in one read: 64 KiB. [`Watch::marks`] has a bit for each.
const TICKET_BLOCKS: usize = 16;

/// Most map entries one [`Store::next_scrub`] looks at, so that a sparse map does not hold the
/// store's thread.
const SCAN_LIMIT: usize = 4096;

/// A chunk replica as it was when the pass started. The same slot under another incarnation is
/// another chunk, even with the same key.
#[derive(Clone, Copy)]
pub(crate) struct ChunkRef {
    pub slot: u32,
    pub incarnation: u64,
    pub key: ChunkKey,
}

/// A mapped cluster of one layer. Layers are only ever added, so the index names the layer.
#[derive(Clone, Copy)]
pub(crate) struct ClusterRef {
    pub chunk: ChunkRef,
    pub layer: usize,
    pub cluster: u64,
    pub phys: u64,
}

/// Blocks of one cluster being read outside the store. While it exists, its physical cluster is
/// not reused.
pub(crate) struct Watch {
    pub at: ClusterRef,
    first_block: usize,
    blocks: usize,
    /// Bit `i`: a record covered block `first_block + i` since the watch was set.
    marks: u16,
}

impl Watch {
    /// Marks the watched blocks that `rec` covers. `top`: the watched layer is the chunk's top
    /// one, the only one that writes and discards change.
    pub(crate) fn mark(&mut self, rec: &Record<'_>, cluster_size: u64, top: bool) {
        let (slot, cluster) = (self.at.chunk.slot, self.at.cluster);
        let covered = match rec {
            Record::ChunkDelete { slot: s } if *s == slot => 0..usize::MAX,
            Record::MapUpdate {
                slot: s,
                first_cluster,
                count,
                ..
            }
            | Record::Discard {
                slot: s,
                first_cluster,
                count,
            } if top && *s == slot => {
                let first = u64::from(*first_cluster);
                if !(first..first + u64::from(*count)).contains(&cluster) {
                    return;
                }
                0..usize::MAX
            }
            Record::DeferredWrite {
                slot: s,
                offset,
                csums,
                ..
            } if top && *s == slot && u64::from(*offset) / cluster_size == cluster => {
                let first = (u64::from(*offset) % cluster_size / BLOCK_SIZE_U64) as usize;
                first..first + csums.len()
            }
            _ => return,
        };
        for i in 0..self.blocks {
            if covered.contains(&(self.first_block + i)) {
                self.marks |= 1 << i;
            }
        }
    }
}

/// Why a ticket's blocks are read.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Attempt {
    First,
    /// Alone, after a larger read failed.
    AfterFailure,
    /// Alone, after a read that did not match.
    AfterMismatch,
}

/// A block to read again, if the map still holds what its last read was checked against.
struct Retry {
    at: ClusterRef,
    block: usize,
    csum: u32,
    attempt: Attempt,
}

/// Where a pass is ([`Store::start_scrub`]). In memory only: a pass is not resumed.
pub struct ScrubCursor {
    /// The chunks still to walk, each with its number of layers when the pass started.
    chunks: VecDeque<(ChunkRef, usize)>,
    // The next position in the first of them.
    layer: usize,
    cluster: u64,
    block: usize,
    /// Read before the walk goes on, so at most one ticket's blocks.
    retries: VecDeque<Retry>,
    blocks_left: u64,
    #[cfg(test)]
    bug: Option<tests::Bug>,
}

impl ScrubCursor {
    /// An estimate of the blocks the pass has yet to read: those stored when it started, less
    /// those it has read. Blocks deleted meanwhile still count, until the pass is done. Blocks
    /// written meanwhile do not, so it can be 0 before the pass is done.
    pub fn blocks_left(&self) -> u64 {
        self.blocks_left
    }

    /// The next read of the walk, planned against the map as it is now.
    fn walk(&mut self, state: &State) -> ScrubNext {
        for _ in 0..SCAN_LIMIT {
            let Some(&(chunk, layers)) = self.chunks.front() else {
                self.blocks_left = 0;
                return ScrubNext::Done;
            };
            let layer = state
                .incarnation(chunk.slot, chunk.incarnation)
                .and_then(|c| c.layers[..layers].get(self.layer));
            let Some(layer) = layer else {
                self.chunks.pop_front();
                (self.layer, self.cluster, self.block) = (0, 0, 0);
                continue;
            };
            let (page, entry) = (
                self.cluster as usize / state.epp,
                self.cluster as usize % state.epp,
            );
            let Some(map_page) = layer.table.as_ref().and_then(|t| t.map_pages.get(page)) else {
                self.layer += 1;
                (self.cluster, self.block) = (0, 0);
                continue;
            };
            let Some(map_page) = map_page else {
                (self.cluster, self.block) = (((page + 1) * state.epp) as u64, 0);
                continue;
            };
            let Phys::Cluster(phys) = map_page.page.phys(entry) else {
                (self.cluster, self.block) = (self.cluster + 1, 0);
                continue;
            };
            let first = self.block;
            let end = (first + TICKET_BLOCKS).min(state.cpc);
            let at = ClusterRef {
                chunk,
                layer: self.layer,
                cluster: self.cluster,
                phys,
            };
            if end == state.cpc {
                (self.cluster, self.block) = (self.cluster + 1, 0);
            } else {
                self.block = end;
            }
            self.blocks_left = self.blocks_left.saturating_sub((end - first) as u64);
            let csums = map_page.page.csums(entry)[first..end].to_vec();
            return ScrubNext::Read(ScrubTicket::new(state, at, first, csums, Attempt::First));
        }
        ScrubNext::Later
    }
}

/// One device read of a pass: `len` bytes at `device_offset`, whole 4 KiB blocks. The store keeps
/// the cluster from reuse until the ticket is back ([`Store::finish_scrub`]), also when the pass
/// was stopped meanwhile.
#[must_use = "pass the ticket to Store::finish_scrub when its read is done"]
pub struct ScrubTicket {
    /// Byte offset on the device.
    pub device_offset: u64,
    /// Length in bytes.
    pub len: usize,
    at: ClusterRef,
    first_block: usize,
    csums: Vec<u32>,
    attempt: Attempt,
}

impl ScrubTicket {
    fn new(
        state: &State,
        at: ClusterRef,
        first_block: usize,
        csums: Vec<u32>,
        attempt: Attempt,
    ) -> Self {
        Self {
            device_offset: state.layout.data_cluster_offset(at.phys)
                + (first_block * BLOCK_SIZE) as u64,
            len: csums.len() * BLOCK_SIZE,
            at,
            first_block,
            csums,
            attempt,
        }
    }
}

/// Without the checksums: they say something about the data.
impl fmt::Debug for ScrubTicket {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ScrubTicket")
            .field("device_offset", &self.device_offset)
            .field("len", &self.len)
            .finish_non_exhaustive()
    }
}

/// What a pass does next ([`Store::next_scrub`]).
#[derive(Debug)]
pub enum ScrubNext {
    /// Do this read, and pass its result to [`Store::finish_scrub`].
    Read(ScrubTicket),
    /// One block that was to be read again was rewritten, discarded or deleted before that: it
    /// counts as skipped, and nothing is read. Call again.
    Skipped,
    /// Nothing to read yet: the call looked at as much of the map as one call may, or a ticket
    /// is still out. Call again later.
    Later,
    /// Every block has been read: the pass is complete.
    Done,
}

/// What is wrong with a block.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum ScrubFindingKind {
    /// Two reads did not match the block's checksum, and nothing was written to it meanwhile.
    Mismatch,
    /// The device failed to read it.
    Unreadable,
}

/// A stored block whose medium does not hold what the map records.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct ScrubFinding {
    /// The chunk replica.
    pub key: ChunkKey,
    /// The layer that maps the block: 0 is the oldest.
    pub layer: usize,
    /// The 4 KiB block's index within the chunk.
    pub block: u64,
    /// What is wrong with it.
    pub kind: ScrubFindingKind,
}

/// What one read decided. Blocks that must be read again are in none of these yet.
#[derive(Debug, Default, PartialEq, Eq)]
pub struct ScrubResult {
    /// Blocks that match their checksum.
    pub checked: u64,
    /// Blocks rewritten, discarded or deleted during the read.
    pub skipped: u64,
    /// Blocks that are damaged or unreadable.
    pub findings: Vec<ScrubFinding>,
}

/// The scrub pass. A pass has failed once one of these returns [`StoreError::Poisoned`].
impl<D: BlockDevice> Store<D> {
    /// Starts a pass over the chunk replicas and layers on the disk now, whatever their fence.
    pub fn start_scrub(&self) -> Result<ScrubCursor, StoreError> {
        if self.is_poisoned() {
            return Err(StoreError::Poisoned);
        }
        let state = &self.state;
        let chunks = state.chunks.iter().enumerate().filter_map(|(slot, c)| {
            let c = c.as_ref()?;
            let chunk = ChunkRef {
                slot: slot as u32,
                incarnation: state.incarnations[slot],
                key: c.key,
            };
            Some((chunk, c.layers.len()))
        });
        // An estimate, so no fault of the map may fail it: a damaged one can name a cluster twice.
        let clusters = (state.data.ones()).saturating_sub(state.pending_data.len() as u64);
        Ok(ScrubCursor {
            chunks: chunks.collect(),
            layer: 0,
            cluster: 0,
            block: 0,
            retries: VecDeque::new(),
            blocks_left: clusters * state.cpc as u64,
            #[cfg(test)]
            bug: None,
        })
    }

    /// Plans the pass's next read. The store has one ticket out at a time.
    pub fn next_scrub(&mut self, cursor: &mut ScrubCursor) -> Result<ScrubNext, StoreError> {
        if self.is_poisoned() {
            return Err(StoreError::Poisoned);
        }
        if self.state.watch.is_some() {
            return Ok(ScrubNext::Later);
        }
        let next = match cursor.retries.pop_front() {
            None => cursor.walk(&self.state),
            // No watch covers the time between two tickets: only the same entry says that the
            // block is still the one read before.
            Some(r) if self.state.block_entry(&r.at, r.block) != Some((r.at.phys, r.csum)) => {
                ScrubNext::Skipped
            }
            Some(r) => ScrubNext::Read(ScrubTicket::new(
                &self.state,
                r.at,
                r.block,
                vec![r.csum],
                r.attempt,
            )),
        };
        if let ScrubNext::Read(t) = &next {
            self.state.watch = Some(Watch {
                at: t.at,
                first_block: t.first_block,
                blocks: t.csums.len(),
                marks: 0,
            });
        }
        Ok(next)
    }

    /// Decides what a ticket's read means, and lets go of its cluster. `cursor` is the one that
    /// gave the ticket; `read` has the CRC-32C of each block read, in order. Any other number of
    /// them is a failed read, never a mismatch.
    pub fn finish_scrub(
        &mut self,
        cursor: &mut ScrubCursor,
        ticket: ScrubTicket,
        read: &io::Result<Vec<u32>>,
    ) -> Result<ScrubResult, StoreError> {
        let watch = self.state.watch.take();
        // First: a failed in-place write leaves the map ahead of the medium, which looks like
        // damage however often it is read.
        if self.is_poisoned() {
            return Err(StoreError::Poisoned);
        }
        let marks = watch.map_or(u16::MAX, |w| w.marks);
        let confirmed = ticket.attempt == Attempt::AfterMismatch;
        #[cfg(test)]
        let (marks, confirmed) = match cursor.bug {
            Some(tests::Bug::IgnoreMarks) => (0, confirmed),
            Some(tests::Bug::ReportFirstMismatch) => (marks, true),
            None => (marks, confirmed),
        };
        let crcs = read.as_ref().ok().filter(|c| c.len() == ticket.csums.len());

        let mut result = ScrubResult::default();
        for (i, &csum) in ticket.csums.iter().enumerate() {
            let block = ticket.first_block + i;
            let (kind, retry) = match crcs {
                _ if marks & (1 << i) != 0 => {
                    result.skipped += 1;
                    continue;
                }
                Some(crcs) if crcs[i] == csum => {
                    result.checked += 1;
                    continue;
                }
                Some(_) => (
                    ScrubFindingKind::Mismatch,
                    (!confirmed).then_some(Attempt::AfterMismatch),
                ),
                None => (
                    ScrubFindingKind::Unreadable,
                    (ticket.attempt == Attempt::First).then_some(Attempt::AfterFailure),
                ),
            };
            match retry {
                Some(attempt) => cursor.retries.push_back(Retry {
                    at: ticket.at,
                    block,
                    csum,
                    attempt,
                }),
                None => result.findings.push(ScrubFinding {
                    key: ticket.at.chunk.key,
                    layer: ticket.at.layer,
                    block: ticket.at.cluster * self.state.cpc as u64 + block as u64,
                    kind,
                }),
            }
        }
        Ok(result)
    }
}

#[cfg(feature = "lab-tools")]
mod lease;
#[cfg(test)]
mod tests;
