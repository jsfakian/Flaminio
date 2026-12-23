//! The simulator's own record of who holds the volume (docs/issues/17). It takes each request the
//! metadata service applied as the rules S1 to S5 say, never from the service's mark.
use crate::meta::MetaRequest;
use crate::types::{Epoch, NodeId};

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum Holds {
    /// Never attached, or let go.
    #[default]
    Nobody,
    Client(NodeId),
    Maintenance(NodeId, Epoch),
}

impl Holds {
    pub fn held(self) -> bool {
        matches!(self, Holds::Client(_))
    }

    /// Whether an applied request may have been applied: maintenance never touches a client's
    /// volume.
    pub fn check(self, req: &MetaRequest) -> Result<(), String> {
        let maintains = matches!(
            req,
            MetaRequest::AttachMaintenance { .. }
                | MetaRequest::StartMaintenance { .. }
                | MetaRequest::EndMaintenance { .. }
        );
        if maintains && self.held() {
            return Err(format!("maintenance over a held record: {req:?}, {self:?}"));
        }
        Ok(())
    }

    /// Takes an applied request, which left the volume at `epoch`.
    pub fn apply(&mut self, req: &MetaRequest, epoch: Epoch) {
        *self = match *req {
            MetaRequest::Attach { node, .. }
            | MetaRequest::Publish { node, .. }
            | MetaRequest::Restart { node, .. } => Holds::Client(node),
            MetaRequest::Unhold { node, .. } if *self == Holds::Client(node) => Holds::Nobody,
            MetaRequest::AttachMaintenance { node, .. }
            | MetaRequest::StartMaintenance { node, .. } => Holds::Maintenance(node, epoch),
            MetaRequest::EndMaintenance { node, epoch, .. }
                if *self == Holds::Maintenance(node, epoch) =>
            {
                Holds::Nobody
            }
            _ => return,
        };
    }
}
