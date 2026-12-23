//! The attach transitions of both vector files: random ones, and their JSON.

use flaminio_repl::meta::{Hold, Transition};
use flaminio_repl::sim::Rng;
use flaminio_repl::types::{Epoch, NodeId};

/// Any transition, mostly for the target's node and at the current epoch, and half the time one
/// that leads to or from maintenance.
pub fn pick(
    r: &mut Rng,
    nodes: NodeId,
    epoch: Epoch,
    target: Option<NodeId>,
    hold: Hold,
) -> (Transition, NodeId) {
    let any = r.range(0, u64::from(nodes) - 1) as NodeId;
    let node = target.filter(|_| r.pct(70)).unwrap_or(any);
    let row = if r.pct(50) {
        r.range(0, 6)
    } else {
        match hold {
            Hold::Unmarked => 3,
            Hold::Unheld => 4,
            Hold::Maintenance => r.range(5, 6),
        }
    };
    let t = match row {
        0 => Transition::Attach,
        1 => Transition::Publish,
        2 => Transition::Restart,
        3 => Transition::Unhold,
        4 => Transition::AttachMaintenance,
        5 => Transition::StartMaintenance,
        _ => Transition::EndMaintenance {
            epoch: if r.pct(80) {
                epoch
            } else {
                r.range(0, epoch + 1)
            },
        },
    };
    (t, node)
}

/// The request's fields.
pub fn request(t: Transition, node: NodeId) -> String {
    let op = match t {
        Transition::Attach => "attach",
        Transition::Publish => "publish",
        Transition::Restart => "restart",
        Transition::Unhold => "unhold",
        Transition::AttachMaintenance => "attach_maintenance",
        Transition::StartMaintenance => "start_maintenance",
        Transition::EndMaintenance { epoch } => {
            return format!("\"op\":\"end_maintenance\",\"node\":\"n{node}\",\"epoch\":{epoch}");
        }
    };
    format!("\"op\":\"{op}\",\"node\":\"n{node}\"")
}

/// The record's fields that a transition changes.
pub fn record(epoch: Epoch, target: Option<NodeId>, hold: Hold) -> String {
    let target = target.map(|t| format!("n{t}")).unwrap_or_default();
    let hold = match hold {
        Hold::Unmarked => "",
        Hold::Unheld => "unheld",
        Hold::Maintenance => "maintenance",
    };
    format!("\"epoch\":{epoch},\"target\":\"{target}\",\"hold\":\"{hold}\"")
}
