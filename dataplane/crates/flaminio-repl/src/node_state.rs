//! The state of a data node (docs/issues/45): where replicas should be, never which data is good.
//!
//! [`crate::meta::IdentityMetadata::node_transition`] applies the table, which the Go service
//! follows (`isr-identity-vectors.jsonl`). Only a move, a creation and the forgetting of a node read
//! a state: sessions, I/O and ISR changes never do.

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum NodeState {
    /// Also a node that has not been alive since it registered.
    #[default]
    Active,
    /// Its liveness lapsed.
    Missing,
    /// Missing for longer than the wait, or declared so. It takes no new replica.
    Failed,
}

/// A node's state and its liveness, which are two records of the metadata service.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct NodeStatus {
    pub state: NodeState,
    /// Its last heartbeat has not lapsed.
    pub alive: bool,
    /// It was alive once: a node that never was is not missing.
    pub ever_alive: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum NodeTransition {
    /// The node's data plane heartbeats: a missing node is active again, a failed one stays so.
    Heartbeat,
    /// The liveness record ends. The state stays, until [`NodeTransition::Missing`] is recorded.
    Lapse,
    /// The observer saw the liveness lapsed.
    Missing,
    /// The node has been missing for longer than the wait. The caller counts the wait.
    Timeout,
    /// An administrator declares the node failed.
    Fail,
    /// An administrator takes the node back: active if it is alive, else missing.
    Admit,
}

impl NodeStatus {
    /// Applies the transition, or returns false and changes nothing: it is refused, or the node is
    /// there already.
    pub(crate) fn apply(&mut self, t: NodeTransition, forgotten: bool) -> bool {
        use NodeState::{Active, Failed, Missing};
        self.state = match (t, self.state) {
            (NodeTransition::Heartbeat, state) => {
                (self.alive, self.ever_alive) = (true, true);
                if state == Missing { Active } else { state }
            }
            (NodeTransition::Lapse, state) if self.alive => {
                self.alive = false;
                state
            }
            (NodeTransition::Missing, Active) if self.ever_alive && !self.alive => Missing,
            (NodeTransition::Timeout, Missing) if !self.alive => Failed,
            (NodeTransition::Fail, Active | Missing) => Failed,
            (NodeTransition::Admit, Failed) if !forgotten => {
                if self.alive {
                    Active
                } else {
                    Missing
                }
            }
            _ => return false,
        };
        true
    }
}

#[cfg(test)]
mod tests {
    use super::NodeState::{Active, Failed, Missing};
    use super::*;

    fn status(state: NodeState, alive: bool, ever_alive: bool) -> NodeStatus {
        NodeStatus {
            state,
            alive,
            ever_alive,
        }
    }

    /// Every transition from every status: the state after it, or none if nothing changes.
    #[test]
    fn transitions_follow_the_table() {
        use NodeTransition as T;
        let new = status(Active, false, false);
        let all = [
            T::Heartbeat,
            T::Lapse,
            T::Missing,
            T::Timeout,
            T::Fail,
            T::Admit,
        ];
        let table = [
            (new, [Some(Active), None, None, None, Some(Failed), None]),
            (
                status(Active, true, true),
                [Some(Active), Some(Active), None, None, Some(Failed), None],
            ),
            (
                status(Active, false, true),
                [Some(Active), None, Some(Missing), None, Some(Failed), None],
            ),
            (
                status(Missing, false, true),
                [Some(Active), None, None, Some(Failed), Some(Failed), None],
            ),
            (
                status(Failed, true, true),
                [Some(Failed), Some(Failed), None, None, None, Some(Active)],
            ),
            (
                status(Failed, false, true),
                [Some(Failed), None, None, None, None, Some(Missing)],
            ),
        ];
        for (before, after) in table {
            for (t, want) in all.into_iter().zip(after) {
                for forgotten in [false, true] {
                    let want = want.filter(|_| !(forgotten && t == T::Admit));
                    let mut s = before;
                    let applied = s.apply(t, forgotten);
                    assert_eq!(applied, want.is_some(), "{t:?} of {before:?}");
                    let alive = match t {
                        T::Heartbeat => true,
                        T::Lapse => false,
                        _ => before.alive,
                    };
                    let ever = before.ever_alive || t == T::Heartbeat;
                    let want = want.map_or(before, |state| status(state, alive, ever));
                    assert_eq!(s, want, "{t:?} of {before:?}");
                }
            }
        }
    }
}
