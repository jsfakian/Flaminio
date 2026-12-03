//! Independent append-only durability/target-lifetime observations. The checker reconstructs
//! expected disk state from acknowledged writes, never from the recovered implementation map.
use std::collections::{BTreeMap, BTreeSet};

#[derive(Debug, Clone)]
pub enum Event {
    Persist {
        node: u32,
        volume: u32,
        epoch: u64,
    },
    Start {
        node: u32,
        volume: u32,
        process: u64,
        epoch: u64,
    },
    Recover {
        node: u32,
        marks: BTreeMap<u32, u64>,
    },
}

pub fn check_history(history: &[Event]) -> Result<(), String> {
    let mut disk = BTreeMap::new();
    let mut started = BTreeSet::new();
    for event in history {
        match event {
            Event::Persist {
                node,
                volume,
                epoch,
            } => {
                let old = disk.entry((*node, *volume)).or_insert(0);
                if *epoch <= *old {
                    return Err("RunMarkDurability: non-increasing durable write".into());
                }
                *old = *epoch;
            }
            Event::Start {
                node,
                volume,
                process,
                epoch,
            } => {
                if disk.get(&(*node, *volume)) != Some(epoch) {
                    return Err("RunMarkDurability: target output before durable mark".into());
                }
                if !started.insert((*node, *volume, *epoch)) {
                    return Err(format!(
                        "RunMarkLifetime: duplicate epoch {epoch} in process {process}"
                    ));
                }
            }
            Event::Recover { node, marks } => {
                let expected: BTreeMap<_, _> = disk
                    .iter()
                    .filter_map(|(&(n, v), &e)| (n == *node).then_some((v, e)))
                    .collect();
                if *marks != expected {
                    return Err("RunMarkDurability: acknowledged mark lost across crash".into());
                }
            }
        }
    }
    Ok(())
}
