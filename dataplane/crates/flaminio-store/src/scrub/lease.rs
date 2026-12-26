//! The lab's corruption fixture (docs/issues/46, S11): a lease on one stored block, for a lab
//! check that damages it on the medium and puts it back. While it is held, the block's cluster is
//! not reused, and it knows whether a record covered the block. Only in the lab's build.

use super::*;

impl<D: BlockDevice> Store<D> {
    /// Takes the lease on block `block` of a chunk: its number, and the block's byte offset on
    /// the device. There is one lease at a time.
    pub fn lease_block(&mut self, key: ChunkKey, block: u64) -> Result<(u64, u64), StoreError> {
        if self.is_poisoned() {
            return Err(StoreError::Poisoned);
        }
        let state = &mut self.state;
        if state.lease.is_some() {
            return Err(StoreError::invalid("a lease is held already"));
        }
        let slot = state.slot_of(key)?;
        let chunk = state.chunk(slot);
        if block >= chunk.chunk_size / BLOCK_SIZE_U64 {
            return Err(StoreError::invalid(format!(
                "block {block} is outside the chunk"
            )));
        }
        // With a snapshot, a write to the block would leave the leased one as it is.
        if chunk.layers.len() != 1 {
            return Err(StoreError::invalid("the chunk has more than one layer"));
        }
        let cpc = state.cpc as u64;
        let (cluster, first_block) = (block / cpc, (block % cpc) as usize);
        let Phys::Cluster(phys) = chunk.top_phys(state.epp, cluster) else {
            return Err(StoreError::invalid(format!("block {block} is not stored")));
        };
        state.lease = Some(Watch {
            at: ClusterRef {
                chunk: ChunkRef {
                    slot,
                    incarnation: state.incarnations[slot as usize],
                    key,
                },
                layer: 0,
                cluster,
                phys,
            },
            first_block,
            blocks: 1,
            marks: 0,
        });
        state.leases += 1;
        let offset = state.layout.data_cluster_offset(phys) + (first_block * BLOCK_SIZE) as u64;
        Ok((state.leases, offset))
    }

    /// The number of the lease that is held.
    pub fn lease(&self) -> Option<u64> {
        self.state.lease.as_ref().map(|_| self.state.leases)
    }

    /// Whether a record covered the block since lease `id` was taken. None: it is not held.
    pub fn lease_changed(&self, id: u64) -> Option<bool> {
        let lease = self.state.lease.as_ref()?;
        (id == self.state.leases).then_some(lease.marks != 0)
    }

    /// Ends lease `id`, with the answer of [`Store::lease_changed`].
    pub fn release_lease(&mut self, id: u64) -> Option<bool> {
        let changed = self.lease_changed(id)?;
        self.state.lease = None;
        Some(changed)
    }
}
