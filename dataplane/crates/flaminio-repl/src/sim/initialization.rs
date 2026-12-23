//! Initialization authority simulator adapter. The history records committed authority
//! separately from actual credential issuance and public effects. Independent safety
//! oracles must consume this history, rather than calling a planner's admission predicate.
//! Mutations affect the implementation path only; observations are never filtered by it.

use crate::initialization::{
    self as model, Authority, Error, Origin, Permission, Profile, Request,
};
use crate::initialization::{Plan, Snapshot, State};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Mutation {
    None,
    RegrantFreshFs,
    ReuseStart,
    BypassPublicInitAdmission,
    /// Reserves the first format of a volume that no client holds.
    ReserveUnheld,
    /// Seals the unknown use of a volume that no client holds, by its target's own attach.
    SealUnheld,
}

/// Historical observations, not assertions about whether a target was accepted. In
/// particular OrdinaryCredentialsIssued is emitted at issuance, before any engine check.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum Event {
    InitialAuthority {
        origin: Origin,
        snapshot: Snapshot,
    },
    AuthorityCommitted {
        snapshot: Snapshot,
    },
    ReservedCredentialsIssued {
        volume: String,
        first_epoch: u64,
        epoch: u64,
        operation: String,
        node: String,
        nonce: Vec<u8>,
    },
    StartPermissionIssued {
        volume: String,
        first_epoch: u64,
        epoch: u64,
        operation: String,
        node: String,
    },
    OrdinaryCredentialsIssued {
        volume: String,
        first_epoch: u64,
        epoch: u64,
        node: String,
        nonce: Vec<u8>,
    },
    PublicTargetStarted {
        volume: String,
        first_epoch: u64,
        epoch: u64,
        node: String,
    },
    PublicExposure {
        volume: String,
        first_epoch: u64,
        epoch: u64,
        node: String,
    },
}

/// This deliberately small adapter has no local profile cache or replica fence from which
/// it could infer fresh bytes. Tests can erase local state without changing the authority.
#[derive(Debug, Clone)]
pub struct Model {
    snapshot: Snapshot,
    history: Vec<Event>,
    mutation: Mutation,
    ordinary: Option<(u64, String, Vec<u8>)>,
    public: Option<(u64, String)>,
}

impl Model {
    pub fn new(
        volume: &str,
        profile: Profile,
        origin: Origin,
        first_epoch: u64,
        mutation: Mutation,
    ) -> Result<Self, Error> {
        let authority = Authority::initial(profile, origin);
        let snapshot = Snapshot {
            volume: volume.into(),
            create_profile: profile,
            first_epoch,
            epoch: first_epoch,
            target: String::new(),
            unheld: false,
            revision: 1,
            creating: false,
            deleting: false,
            tombstoned: false,
            authority: Some(authority),
        };
        snapshot.validate()?;
        Ok(Self {
            history: vec![Event::InitialAuthority {
                origin,
                snapshot: snapshot.clone(),
            }],
            snapshot,
            mutation,
            ordinary: None,
            public: None,
        })
    }

    pub fn snapshot(&self) -> &Snapshot {
        &self.snapshot
    }

    pub fn history(&self) -> &[Event] {
        &self.history
    }

    fn commit(&mut self, mut plan: Plan) -> Result<Permission, Error> {
        if self.snapshot != plan.before {
            return Err(Error::SnapshotChanged);
        }
        if plan.changed {
            plan.after.revision = self
                .snapshot
                .revision
                .checked_add(1)
                .ok_or(Error::Conflict("revision exhausted"))?;
            self.snapshot = plan.after;
            self.history.push(Event::AuthorityCommitted {
                snapshot: self.snapshot.clone(),
            });
        }
        let u = self.snapshot.authority();
        match plan.permission {
            Permission::ReservedCredentials => {
                self.history.push(Event::ReservedCredentialsIssued {
                    volume: self.snapshot.volume.clone(),
                    first_epoch: self.snapshot.first_epoch,
                    epoch: self.snapshot.epoch,
                    operation: u.op,
                    node: u.node,
                    nonce: u.target_nonce,
                })
            }
            Permission::Start => self.history.push(Event::StartPermissionIssued {
                volume: self.snapshot.volume.clone(),
                first_epoch: self.snapshot.first_epoch,
                epoch: self.snapshot.epoch,
                operation: u.op,
                node: u.node,
            }),
            Permission::None | Permission::OrdinaryCredentials => {}
        }
        Ok(plan.permission)
    }

    pub fn prepare(&mut self, node: &str, profile: Profile) -> Result<Permission, Error> {
        self.commit(model::prepare_use(
            &self.snapshot,
            &self.snapshot,
            node,
            profile,
        )?)
    }

    pub fn unhold(&mut self, node: &str) -> Result<Permission, Error> {
        self.commit(model::unhold(&self.snapshot, &self.snapshot, node)?)
    }

    pub fn attach_maintenance(&mut self, node: &str) -> Result<Permission, Error> {
        self.commit(model::attach_maintenance(
            &self.snapshot,
            &self.snapshot,
            node,
        )?)
    }

    /// Symbolic normal Attach after successful caller authentication and OnlyIfTarget
    /// validation. A valid current-process nonce and a real epoch CAS remain required in
    /// the named bypass mutant. The actual issuance is observable even if public_start
    /// subsequently refuses the independently guarded engine path.
    pub fn ordinary_attach(
        &mut self,
        node: &str,
        profile: Profile,
        nonce: &[u8],
    ) -> Result<Permission, Error> {
        if !model::valid_id(node) || !model::valid_nonce(nonce) {
            return Err(Error::Invalid("ordinary attachment node/nonce"));
        }
        if self.snapshot.target != node {
            return Err(Error::Conflict("not current target"));
        }
        let u = self.snapshot.authority();
        let plan = if self.mutation == Mutation::BypassPublicInitAdmission
            && matches!(u.state, State::FreshFs | State::Reserved | State::Started)
        {
            self.snapshot.validate()?;
            let mut after = self.snapshot.clone();
            after.epoch = after
                .epoch
                .checked_add(1)
                .ok_or(Error::Conflict("epoch exhausted"))?;
            Plan {
                before: self.snapshot.clone(),
                after,
                permission: Permission::OrdinaryCredentials,
                changed: true,
            }
        } else if self.mutation == Mutation::SealUnheld {
            model::ordinary_use(&self.snapshot, &self.snapshot, node, profile)?
        } else {
            model::restart_use(&self.snapshot, &self.snapshot, node, profile)?
        };
        let permission = self.commit(plan)?;
        if permission == Permission::OrdinaryCredentials {
            self.ordinary = Some((self.snapshot.epoch, node.into(), nonce.into()));
            self.history.push(Event::OrdinaryCredentialsIssued {
                volume: self.snapshot.volume.clone(),
                first_epoch: self.snapshot.first_epoch,
                epoch: self.snapshot.epoch,
                node: node.into(),
                nonce: nonce.into(),
            });
        }
        Ok(permission)
    }

    pub fn reserve(&mut self, request: &Request) -> Result<Permission, Error> {
        let plan = if self.mutation == Mutation::RegrantFreshFs
            && self.snapshot.authority().state != State::FreshFs
        {
            // Deliberately reset existing history. The committed change is observed before
            // the new grant so an independent oracle can reject the reset or the grant.
            request.validate(false)?;
            self.snapshot.validate()?;
            if self.snapshot.volume != request.volume
                || self.snapshot.first_epoch != request.first_epoch
                || self.snapshot.target != request.node
                || self.snapshot.epoch != request.expected_epoch
            {
                return Err(Error::Conflict("initialization incarnation/target/epoch"));
            }
            let before = self.snapshot.clone();
            let mut after = before.clone();
            after.create_profile = Profile::Ext4;
            after.authority = Some(Authority::initial(Profile::Ext4, Origin::NewEmptyVolume));
            self.commit(Plan {
                before,
                after,
                changed: true,
                permission: Permission::None,
            })?;
            model::reserve(&self.snapshot, &self.snapshot, request)?
        } else if self.mutation == Mutation::ReserveUnheld {
            let mut held = self.snapshot.clone();
            held.unheld = false;
            let mut plan = model::reserve(&held, &held, request)?;
            plan.before = self.snapshot.clone();
            plan
        } else {
            model::reserve(&self.snapshot, &self.snapshot, request)?
        };
        self.commit(plan)
    }

    pub fn get(&mut self, request: &Request) -> Result<Permission, Error> {
        self.commit(model::get(&self.snapshot, &self.snapshot, request)?)
    }

    pub fn start(&mut self, request: &Request) -> Result<Permission, Error> {
        let plan = if self.mutation == Mutation::ReuseStart
            && self.snapshot.authority().state == State::Started
        {
            request.validate(false)?;
            // Get's exact-operation/incarnation checks still apply; only one-shotness is
            // removed. This emits another real permission event with no state transition.
            let mut plan = model::get(&self.snapshot, &self.snapshot, request)?;
            plan.permission = Permission::Start;
            plan
        } else {
            model::start(&self.snapshot, &self.snapshot, request)?
        };
        self.commit(plan)
    }

    pub fn finish(&mut self, request: &Request) -> Result<Permission, Error> {
        self.commit(model::finish(&self.snapshot, &self.snapshot, request)?)
    }

    /// A separate engine gate. Its refusal never erases an ordinary issuance observation.
    pub fn public_start(&mut self, node: &str, process_nonce: &[u8]) -> bool {
        let state = self.snapshot.authority().state;
        let Some((epoch, owner, nonce)) = &self.ordinary else {
            return false;
        };
        if !matches!(state, State::SealedRaw | State::ReadyFs)
            || *epoch != self.snapshot.epoch
            || owner != node
            || self.snapshot.target != node
            || nonce != process_nonce
        {
            return false;
        }
        self.public = Some((*epoch, node.into()));
        self.history.push(Event::PublicTargetStarted {
            volume: self.snapshot.volume.clone(),
            first_epoch: self.snapshot.first_epoch,
            epoch: *epoch,
            node: node.into(),
        });
        true
    }

    pub fn publish(&mut self, node: &str) -> bool {
        if self.public.as_ref() != Some(&(self.snapshot.epoch, node.into()))
            || self.snapshot.target != node
            || !matches!(
                self.snapshot.authority().state,
                State::SealedRaw | State::ReadyFs
            )
        {
            return false;
        }
        self.history.push(Event::PublicExposure {
            volume: self.snapshot.volume.clone(),
            first_epoch: self.snapshot.first_epoch,
            epoch: self.snapshot.epoch,
            node: node.into(),
        });
        true
    }
}

#[cfg(test)]
#[path = "initialization_tests.rs"]
mod tests;
