//! Service admission precedes ReplicaCore, which intentionally permits equal fences.
//! Independent disk/delete history survives partial deletion and core reconstruction.
use super::Bugs;
use crate::msg::{Request, ToReplica};
use crate::replica::{Action, ReplicaCore, permanently_fenced};
use std::collections::BTreeMap;

struct DeleteModel {
    disk: BTreeMap<u32, u64>,
    core: ReplicaCore,
    deleted: bool,
    effects: usize,
    bugs: Bugs,
}
impl DeleteModel {
    fn new(bugs: Bugs) -> Self {
        let mut model = Self {
            disk: BTreeMap::from([(0, 4), (1, 4), (2, 4)]),
            core: ReplicaCore::default(),
            deleted: false,
            effects: 0,
            bugs,
        };
        model.restart();
        model
    }
    fn restart(&mut self) {
        self.core = ReplicaCore::default();
        for (&chunk, &fence) in &self.disk {
            self.core.recover_chunk(1, fence, chunk, 1).unwrap();
        }
    }
    fn begin_delete(&mut self) {
        // Ideal durable Delete/Fence event precedes forgetting any chunks.
        self.deleted = true;
        for fence in self.disk.values_mut() {
            *fence = u64::MAX;
        }
        self.core.remove_volume(1);
    }
    fn delete_step(&mut self) {
        if let Some(chunk) = self.disk.keys().next().copied() {
            self.disk.remove(&chunk);
        }
    }
    fn hello(&mut self, epoch: u64, first_epoch: u64) -> Result<bool, String> {
        let fence = self.disk.values().copied().max().unwrap_or(0);
        if !self.bugs.omit_permanent_admission_guard && permanently_fenced(fence) {
            return Ok(false);
        }
        // Service preflight and older-incarnation cleanup precede the core epoch check.
        self.effects += 1;
        if first_epoch > 1 {
            self.core.remove_volume(1);
        }
        let action: Action<()> = self.core.handle(&ToReplica {
            vol: 1,
            epoch,
            session: 1,
            req: 1,
            body: Request::Hello { chunks: vec![0] },
        });
        if self.deleted && !self.disk.is_empty() {
            return Err(
                "PermanentDeleteAdmission: deleted chunks reached preflight or core".into(),
            );
        }
        Ok(matches!(action, Action::Fence { .. }))
    }
}

fn scenario(bugs: Bugs) -> Result<(), String> {
    for deleted_chunks in 0..3 {
        for (epoch, first_epoch) in [(5, 1), (u64::MAX, 1), (u64::MAX, 5)] {
            let mut model = DeleteModel::new(bugs);
            model.begin_delete();
            for _ in 0..deleted_chunks {
                model.delete_step();
            }
            model.restart();
            assert!(model.disk.values().all(|&f| f == u64::MAX));
            assert!(!model.hello(epoch, first_epoch)?);
            assert_eq!(model.effects, 0);
            while !model.disk.is_empty() {
                model.delete_step();
            }
        }
    }
    Ok(())
}

#[test]
fn catches_omitted_permanent_admission_guard_before_preflight() {
    scenario(Bugs::default()).unwrap();
    let error = scenario(Bugs {
        omit_permanent_admission_guard: true,
        ..Bugs::default()
    })
    .unwrap_err();
    assert!(error.contains("PermanentDeleteAdmission"), "{error}");
}

#[test]
fn ordinary_equal_fence_still_opens_a_core_session() {
    let mut model = DeleteModel::new(Bugs::default());
    assert!(model.hello(4, 1).unwrap());
    assert_eq!(model.effects, 1);
    assert!(permanently_fenced(u64::MAX));
    assert!(!permanently_fenced(4));
}
