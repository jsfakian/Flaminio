//! Permanent per-incarnation use authority, without I/O, credentials or authorization.
//! Plans become permissions only after a caller commits the complete snapshot CAS.
//! The Go metadata service commits the corresponding plans before credential issuance.

use serde::{Deserialize, Serialize};
use std::fmt;

pub const MAX_AUTHORITY_BYTES: usize = 1024;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[repr(u8)]
pub enum Profile {
    Unknown = 0,
    Raw = 1,
    Ext4 = 2,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[repr(u8)]
pub enum State {
    Unknown = 0,
    SealedRaw = 1,
    FreshFs = 2,
    Reserved = 3,
    Started = 4,
    ReadyFs = 5,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub enum Origin {
    NewEmptyVolume,
    ImportedVolume,
    RestoredVolume,
    ClonedVolume,
    LegacyVolume,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Error {
    Invalid(&'static str),
    Conflict(&'static str),
    SnapshotChanged,
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Invalid(reason) => write!(f, "invalid use authority: {reason}"),
            Self::Conflict(reason) => write!(f, "use authority precondition failed: {reason}"),
            Self::SnapshotChanged => f.write_str("use authority snapshot changed"),
        }
    }
}

impl std::error::Error for Error {}

pub fn valid_id(id: &str) -> bool {
    let bytes = id.as_bytes();
    (1..=128).contains(&bytes.len())
        && bytes[0].is_ascii_alphanumeric()
        && bytes
            .iter()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
}

pub fn valid_operation(operation: &str) -> bool {
    let bytes = operation.as_bytes();
    bytes.len() == 36
        && bytes.iter().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => *b == b'-',
            14 => *b == b'4',
            19 => matches!(b, b'8' | b'9' | b'a' | b'b'),
            _ => b.is_ascii_digit() || matches!(b, b'a'..=b'f'),
        })
}

pub fn valid_nonce(nonce: &[u8]) -> bool {
    nonce.len() == 32 && nonce.iter().any(|b| *b != 0)
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Authority {
    pub schema: u8,
    pub profile: Profile,
    pub state: State,
    pub op: String,
    pub node: String,
    pub epoch: u64,
    pub target_nonce: Vec<u8>,
}

impl Authority {
    /// Only the initial hidden creating transaction may use this constructor. Nonfresh
    /// sources force Unknown even when a caller requests an explicit filesystem mode.
    pub fn initial(profile: Profile, origin: Origin) -> Self {
        let profile = if origin == Origin::NewEmptyVolume {
            profile
        } else {
            Profile::Unknown
        };
        Self {
            schema: 1,
            profile,
            state: match profile {
                Profile::Unknown => State::Unknown,
                Profile::Raw => State::SealedRaw,
                Profile::Ext4 => State::FreshFs,
            },
            op: String::new(),
            node: String::new(),
            epoch: 0,
            target_nonce: Vec::new(),
        }
    }

    pub fn validate(&self, first_epoch: u64, current_epoch: u64) -> Result<(), Error> {
        if self.schema != 1 {
            return Err(Error::Invalid("unsupported schema"));
        }
        let history = !self.op.is_empty()
            || !self.node.is_empty()
            || self.epoch != 0
            || !self.target_nonce.is_empty();
        let valid = match self.state {
            State::Unknown => self.profile == Profile::Unknown && !history,
            State::SealedRaw => self.profile == Profile::Raw && !history,
            State::FreshFs => self.profile == Profile::Ext4 && !history,
            State::Reserved | State::Started | State::ReadyFs => {
                self.profile == Profile::Ext4
                    && ((self.state == State::ReadyFs && !history)
                        || (valid_operation(&self.op)
                            && valid_id(&self.node)
                            && valid_nonce(&self.target_nonce)
                            && first_epoch != 0
                            && self.epoch > first_epoch
                            && self.epoch <= current_epoch))
            }
        };
        if !valid {
            return Err(Error::Invalid("incomplete or inconsistent history"));
        }
        if matches!(self.state, State::Reserved | State::Started) && self.epoch != current_epoch {
            return Err(Error::Conflict("initialization epoch changed"));
        }
        let bytes = serde_json::to_vec(self).map_err(|_| Error::Invalid("authority encoding"))?;
        if bytes.len() > MAX_AUTHORITY_BYTES {
            return Err(Error::Invalid("authority exceeds byte bound"));
        }
        Ok(())
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Snapshot {
    pub volume: String,
    pub create_profile: Profile,
    pub first_epoch: u64,
    pub epoch: u64,
    pub target: String,
    /// The record says that no client holds the volume, whatever its target: that was unheld, or
    /// is for maintenance (docs/issues/17).
    pub unheld: bool,
    /// Server-internal storage revision, never an RPC field or a local intent field.
    pub revision: i64,
    pub creating: bool,
    pub deleting: bool,
    pub tombstoned: bool,
    pub authority: Option<Authority>,
}

impl Snapshot {
    pub fn authority(&self) -> Authority {
        self.authority
            .clone()
            .unwrap_or_else(|| Authority::initial(Profile::Unknown, Origin::LegacyVolume))
    }

    /// A client's attach stands.
    pub fn held(&self) -> bool {
        !self.target.is_empty() && !self.unheld
    }

    pub fn validate(&self) -> Result<(), Error> {
        if !valid_id(&self.volume) || (!self.target.is_empty() && !valid_id(&self.target)) {
            return Err(Error::Invalid("snapshot identity"));
        }
        if self.first_epoch == 0
            || self.epoch < self.first_epoch
            || self.revision <= 0
            || self.creating
            || self.deleting
            || self.tombstoned
        {
            return Err(Error::Conflict("unavailable incarnation"));
        }
        let u = self.authority();
        u.validate(self.first_epoch, self.epoch)?;
        if matches!(u.state, State::Reserved | State::Started) && !self.held() {
            return Err(Error::Conflict(
                "initialization of a volume that is not held",
            ));
        }
        // Nonfresh origins retain their desired create profile while effective use starts
        // Unknown. Only positive initialization state/history requires an explicit Ext4 create.
        let initialization = matches!(u.state, State::FreshFs | State::Reserved | State::Started)
            || (u.state == State::ReadyFs && !u.op.is_empty());
        if (initialization && self.create_profile != Profile::Ext4)
            || (matches!(u.state, State::Reserved | State::Started) && self.target != u.node)
        {
            return Err(Error::Conflict("inconsistent create/use/target identity"));
        }
        Ok(())
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub enum Permission {
    None,
    OrdinaryCredentials,
    ReservedCredentials,
    Start,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Plan {
    pub before: Snapshot,
    pub after: Snapshot,
    pub permission: Permission,
    pub changed: bool,
}

impl Plan {
    fn new(current: &Snapshot, expected: &Snapshot) -> Result<Self, Error> {
        if current != expected {
            return Err(Error::SnapshotChanged);
        }
        current.validate()?;
        Ok(Self {
            before: current.clone(),
            after: current.clone(),
            permission: Permission::None,
            changed: false,
        })
    }

    fn advance(&mut self, node: &str) -> Result<(), Error> {
        self.after.epoch = self
            .after
            .epoch
            .checked_add(1)
            .ok_or(Error::Conflict("epoch exhausted"))?;
        self.after.target = node.into();
        self.after.unheld = false;
        self.changed = true;
        Ok(())
    }

    fn admit_ordinary(&mut self, profile: Profile) -> Result<(), Error> {
        let profile = if profile == Profile::Unknown {
            Profile::Raw
        } else {
            profile
        };
        let mut u = self.after.authority();
        match u.state {
            State::Unknown => {
                u.profile = profile;
                u.state = if profile == Profile::Raw {
                    State::SealedRaw
                } else {
                    State::ReadyFs
                };
                self.changed = true;
            }
            State::SealedRaw | State::ReadyFs if profile == u.profile => {}
            _ => {
                return Err(Error::Conflict(
                    "incompatible or private initialization use",
                ));
            }
        }
        self.after.authority = Some(u);
        Ok(())
    }
}

/// Admit the existing ordinary target of a held volume without an epoch advance or any credentials.
/// Private initialization always refuses; Unknown may need a sealing CAS at any epoch.
pub fn ordinary_admission(
    current: &Snapshot,
    expected: &Snapshot,
    node: &str,
    profile: Profile,
) -> Result<Plan, Error> {
    if !valid_id(node) {
        return Err(Error::Invalid("requested node"));
    }
    let mut plan = Plan::new(current, expected)?;
    if plan.after.target != node || !plan.after.held() {
        return Err(Error::Conflict("ordinary target changed"));
    }
    plan.admit_ordinary(profile)?;
    Ok(plan)
}

/// Unknown's first ordinary use seals its effective profile before token issuance.
/// Ext4 admission promises a recognized existing filesystem; it never grants formatting.
pub fn ordinary_use(
    current: &Snapshot,
    expected: &Snapshot,
    node: &str,
    profile: Profile,
) -> Result<Plan, Error> {
    if !valid_id(node) {
        return Err(Error::Invalid("requested node"));
    }
    let mut plan = Plan::new(current, expected)?;
    plan.admit_ordinary(profile)?;
    plan.advance(node)?;
    plan.permission = Permission::OrdinaryCredentials;
    Ok(plan)
}

/// The target's own node attaches again. It does not seal Unknown, which is for good, unless a
/// client holds the volume (docs/issues/17).
pub fn restart_use(
    current: &Snapshot,
    expected: &Snapshot,
    node: &str,
    profile: Profile,
) -> Result<Plan, Error> {
    if !current.held() && current.authority().state == State::Unknown {
        return Err(Error::Conflict(
            "no client holds the volume, and its use is not settled",
        ));
    }
    ordinary_use(current, expected, node, profile)
}

/// The client's attach on `node` has ended. A private initialization belongs to its epoch, which
/// the next attach would change: its volume stays held until it finishes.
pub fn unhold(current: &Snapshot, expected: &Snapshot, node: &str) -> Result<Plan, Error> {
    let mut plan = Plan::new(current, expected)?;
    if !current.held()
        || current.target != node
        || matches!(current.authority().state, State::Reserved | State::Started)
    {
        return Err(Error::Conflict("no hold of the node to end"));
    }
    plan.after.unheld = true;
    plan.changed = true;
    Ok(plan)
}

/// Makes `node` the maintenance target of a volume that no client holds, whatever its use.
pub fn attach_maintenance(
    current: &Snapshot,
    expected: &Snapshot,
    node: &str,
) -> Result<Plan, Error> {
    if !valid_id(node) {
        return Err(Error::Invalid("requested node"));
    }
    let mut plan = Plan::new(current, expected)?;
    if current.held() {
        return Err(Error::Conflict("a client holds the volume"));
    }
    plan.advance(node)?;
    plan.after.unheld = true;
    Ok(plan)
}

/// Fresh filesystem Prepare places a target under a new epoch without credentials.
/// Same-target admission of a held volume preserves the epoch; Unknown may still need a sealing CAS.
/// Every Prepare result is credential-free, including ordinary mode preparation.
pub fn prepare_use(
    current: &Snapshot,
    expected: &Snapshot,
    node: &str,
    profile: Profile,
) -> Result<Plan, Error> {
    if !valid_id(node) {
        return Err(Error::Invalid("requested node"));
    }
    let mut plan = Plan::new(current, expected)?;
    let u = current.authority();
    match u.state {
        State::FreshFs | State::Reserved | State::Started => {
            if profile != Profile::Ext4 {
                return Err(Error::Conflict("initialization profile"));
            }
            if current.target == node && current.held() {
                return Ok(plan);
            }
            if u.state != State::FreshFs {
                return Err(Error::Conflict("initialization target is fixed"));
            }
            plan.advance(node)?;
            Ok(plan)
        }
        _ => {
            plan.admit_ordinary(profile)?;
            if plan.after.target != node || !plan.after.held() {
                plan.advance(node)?;
            }
            Ok(plan)
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Request {
    pub volume: String,
    pub first_epoch: u64,
    pub operation: String,
    pub node: String,
    pub expected_epoch: u64,
    pub target_nonce: Vec<u8>,
}

impl Request {
    /// RPC adapters must call this before metadata reads. Only Get allows epoch0 and no nonce.
    pub fn validate(&self, read_only: bool) -> Result<(), Error> {
        if !valid_id(&self.volume)
            || !valid_id(&self.node)
            || !valid_operation(&self.operation)
            || self.first_epoch == 0
        {
            return Err(Error::Invalid("initialization identity"));
        }
        if (!read_only && (self.expected_epoch == 0 || !valid_nonce(&self.target_nonce)))
            || (read_only && !self.target_nonce.is_empty() && !valid_nonce(&self.target_nonce))
        {
            return Err(Error::Invalid("initialization epoch or nonce"));
        }
        Ok(())
    }

    fn plan(
        &self,
        current: &Snapshot,
        expected: &Snapshot,
        read_only: bool,
    ) -> Result<Plan, Error> {
        self.validate(read_only)?;
        let plan = Plan::new(current, expected)?;
        if self.volume != current.volume
            || self.first_epoch != current.first_epoch
            || self.node != current.target
            || (self.expected_epoch != 0 && self.expected_epoch != current.epoch)
        {
            return Err(Error::Conflict("initialization incarnation/target/epoch"));
        }
        Ok(plan)
    }

    fn matches(&self, u: &Authority) -> bool {
        self.operation == u.op
            && self.node == u.node
            && (self.target_nonce.is_empty() || self.target_nonce == u.target_nonce)
    }
}

pub fn reserve(current: &Snapshot, expected: &Snapshot, request: &Request) -> Result<Plan, Error> {
    let mut plan = request.plan(current, expected, false)?;
    let mut u = current.authority();
    if u.state == State::Reserved && request.matches(&u) {
        plan.permission = Permission::ReservedCredentials;
        return Ok(plan);
    }
    if u.state != State::FreshFs {
        return Err(Error::Conflict(
            "initialization already reserved or unavailable",
        ));
    }
    // A reservation is for good, and a node may be the target without a client: Prepare holds the
    // volume first.
    if !current.held() {
        return Err(Error::Conflict("no client holds the volume"));
    }
    plan.advance(&request.node)?;
    u.state = State::Reserved;
    u.op.clone_from(&request.operation);
    u.node.clone_from(&request.node);
    u.epoch = plan.after.epoch;
    u.target_nonce.clone_from(&request.target_nonce);
    plan.after.authority = Some(u);
    plan.permission = Permission::ReservedCredentials;
    Ok(plan)
}

/// Exact-operation recovery; never returns credentials, including Reserved.
pub fn get(current: &Snapshot, expected: &Snapshot, request: &Request) -> Result<Plan, Error> {
    let plan = request.plan(current, expected, true)?;
    if !request.matches(&current.authority()) {
        return Err(Error::Conflict("initialization operation"));
    }
    Ok(plan)
}

/// One-shot Reserved -> Started permission, which no duplicate Start can recover.
pub fn start(current: &Snapshot, expected: &Snapshot, request: &Request) -> Result<Plan, Error> {
    let mut plan = request.plan(current, expected, false)?;
    let mut u = current.authority();
    if u.state != State::Reserved || !request.matches(&u) {
        return Err(Error::Conflict(
            "initialization unavailable or already started",
        ));
    }
    u.state = State::Started;
    plan.after.authority = Some(u);
    plan.changed = true;
    plan.permission = Permission::Start;
    Ok(plan)
}

/// The caller must have a durable successful tool result. History is permanent and an
/// exact ReadyFs retry succeeds without another permission or resetting initialization.
pub fn finish(current: &Snapshot, expected: &Snapshot, request: &Request) -> Result<Plan, Error> {
    let mut plan = request.plan(current, expected, false)?;
    let mut u = current.authority();
    if !request.matches(&u) || !matches!(u.state, State::Started | State::ReadyFs) {
        return Err(Error::Conflict("initialization finish operation/state"));
    }
    if u.state == State::Started {
        u.state = State::ReadyFs;
        plan.after.authority = Some(u);
        plan.changed = true;
    }
    Ok(plan)
}
