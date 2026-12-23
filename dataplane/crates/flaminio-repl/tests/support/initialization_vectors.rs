//! Neutral test DTOs: numeric enums and nonce arrays are fixture conventions, not storage JSON.
use flaminio_repl::initialization::{
    self as m, Authority, Origin, Permission, Profile, Request, Snapshot, State,
};
use serde::{Deserialize, Serialize};

pub const OP: &str = "12345678-1234-4234-8234-123456789abc";

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AuthorityDto {
    pub schema: u8,
    pub profile: u8,
    pub state: u8,
    pub op: String,
    pub node: String,
    pub epoch: u64,
    pub target_nonce: Vec<u8>,
}
impl From<Authority> for AuthorityDto {
    fn from(u: Authority) -> Self {
        Self {
            schema: u.schema,
            profile: u.profile as u8,
            state: u.state as u8,
            op: u.op,
            node: u.node,
            epoch: u.epoch,
            target_nonce: u.target_nonce,
        }
    }
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SnapshotDto {
    pub volume: String,
    pub create_profile: u8,
    pub first_epoch: u64,
    pub epoch: u64,
    pub target: String,
    /// Written only when set: no client holds the volume, for either reason.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub unheld: bool,
    pub revision: i64,
    pub creating: bool,
    pub deleting: bool,
    pub tombstoned: bool,
    pub authority: Option<AuthorityDto>,
}
impl From<Snapshot> for SnapshotDto {
    fn from(s: Snapshot) -> Self {
        Self {
            volume: s.volume,
            create_profile: s.create_profile as u8,
            first_epoch: s.first_epoch,
            epoch: s.epoch,
            target: s.target,
            unheld: s.unheld,
            revision: s.revision,
            creating: s.creating,
            deleting: s.deleting,
            tombstoned: s.tombstoned,
            authority: s.authority.map(Into::into),
        }
    }
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Initial {
    pub profile: u8,
    pub origin: u8,
    pub after: AuthorityDto,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Row {
    pub name: String,
    pub family: String,
    pub op: String,
    pub before: SnapshotDto,
    pub expected: SnapshotDto,
    pub node: String,
    pub profile: u8,
    pub request: Request,
    pub ok: bool,
    pub changed: bool,
    pub permission: u8,
    pub after: SnapshotDto,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct File {
    pub version: u8,
    pub initial: Vec<Initial>,
    pub cases: Vec<Row>,
}

pub fn snapshot(state: State) -> Snapshot {
    let profile = match state {
        State::Unknown => Profile::Unknown,
        State::SealedRaw => Profile::Raw,
        _ => Profile::Ext4,
    };
    let history = matches!(state, State::Reserved | State::Started | State::ReadyFs);
    Snapshot {
        volume: "v".into(),
        create_profile: profile,
        first_epoch: 10,
        epoch: if history { 12 } else { 11 },
        target: "n1".into(),
        unheld: false,
        revision: 3,
        creating: false,
        deleting: false,
        tombstoned: false,
        authority: Some(Authority {
            schema: 1,
            profile,
            state,
            op: if history { OP.into() } else { String::new() },
            node: if history { "n1".into() } else { String::new() },
            epoch: if history { 12 } else { 0 },
            target_nonce: if history { vec![7; 32] } else { vec![] },
        }),
    }
}
pub fn request(s: &Snapshot) -> Request {
    Request {
        volume: s.volume.clone(),
        first_epoch: s.first_epoch,
        operation: OP.into(),
        node: "n1".into(),
        expected_epoch: s.epoch,
        target_nonce: vec![7; 32],
    }
}
fn permission(p: Permission) -> u8 {
    match p {
        Permission::None => 0,
        Permission::OrdinaryCredentials => 1,
        Permission::ReservedCredentials => 2,
        Permission::Start => 3,
    }
}
#[allow(clippy::too_many_arguments)]
fn row(
    name: &str,
    family: &str,
    op: &str,
    s: Snapshot,
    e: Snapshot,
    node: &str,
    profile: Profile,
    r: Request,
) -> Row {
    let result = match op {
        "ordinary" => m::ordinary_use(&s, &e, node, profile),
        "ordinary_admission" => m::ordinary_admission(&s, &e, node, profile),
        "restart" => m::restart_use(&s, &e, node, profile),
        "unhold" => m::unhold(&s, &e, node),
        "attach_maintenance" => m::attach_maintenance(&s, &e, node),
        "prepare" => m::prepare_use(&s, &e, node, profile),
        "reserve" => m::reserve(&s, &e, &r),
        "get" => m::get(&s, &e, &r),
        "start" => m::start(&s, &e, &r),
        "finish" => m::finish(&s, &e, &r),
        _ => unreachable!(),
    };
    let (ok, changed, permission, after) = match result {
        Ok(p) => (true, p.changed, permission(p.permission), p.after),
        Err(_) => (false, false, 0, s.clone()),
    };
    Row {
        name: name.into(),
        family: family.into(),
        op: op.into(),
        before: s.into(),
        expected: e.into(),
        node: node.into(),
        profile: profile as u8,
        request: r,
        ok,
        changed,
        permission,
        after: after.into(),
    }
}
fn add(rows: &mut Vec<Row>, name: &str, family: &str, op: &str, s: Snapshot, r: Request) {
    rows.push(row(name, family, op, s.clone(), s, "n1", Profile::Ext4, r));
}

pub fn generate() -> File {
    let mut initial = vec![];
    for (i, origin) in [
        Origin::NewEmptyVolume,
        Origin::ImportedVolume,
        Origin::RestoredVolume,
        Origin::ClonedVolume,
        Origin::LegacyVolume,
    ]
    .into_iter()
    .enumerate()
    {
        for profile in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
            initial.push(Initial {
                profile: profile as u8,
                origin: i as u8,
                after: Authority::initial(profile, origin).into(),
            });
        }
    }
    let mut cases = vec![];
    for state in [
        State::Unknown,
        State::SealedRaw,
        State::FreshFs,
        State::Reserved,
        State::Started,
        State::ReadyFs,
    ] {
        for profile in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
            let s = snapshot(state);
            for op in ["ordinary", "prepare"] {
                cases.push(row(
                    &format!("{op}_{state:?}_{profile:?}"),
                    "mode",
                    op,
                    s.clone(),
                    s.clone(),
                    "n1",
                    profile,
                    request(&s),
                ));
            }
        }
    }
    for state in [State::FreshFs, State::Reserved, State::Started] {
        let s = snapshot(state);
        let prefix = if state == State::FreshFs {
            "prepare_retarget"
        } else {
            "reject_prepare_retarget"
        };
        cases.push(row(
            &format!("{prefix}_{state:?}"),
            "target",
            "prepare",
            s.clone(),
            s.clone(),
            "n2",
            Profile::Ext4,
            request(&s),
        ));
    }
    let mut missing = snapshot(State::Unknown);
    missing.authority = None;
    cases.push(row(
        "missing_raw_seals",
        "missing",
        "ordinary",
        missing.clone(),
        missing.clone(),
        "n1",
        Profile::Unknown,
        request(&missing),
    ));
    cases.push(row(
        "missing_ext4_never_fresh",
        "missing",
        "ordinary",
        missing.clone(),
        missing.clone(),
        "n1",
        Profile::Ext4,
        request(&missing),
    ));
    for op in ["reserve", "get", "start", "finish"] {
        add(
            &mut cases,
            &format!("reject_missing_{op}"),
            "missing",
            op,
            missing.clone(),
            request(&missing),
        );
    }
    let mut fresh = snapshot(State::FreshFs);
    fresh.target = String::new();
    fresh.epoch = 10;
    add(
        &mut cases,
        "prepare_places",
        "sequence",
        "prepare",
        fresh.clone(),
        request(&fresh),
    );
    add(
        &mut cases,
        "reject_reserve_unprepared",
        "sequence",
        "reserve",
        fresh.clone(),
        request(&fresh),
    );
    let prepared = snapshot(State::FreshFs);
    let reserved = snapshot(State::Reserved);
    let started = snapshot(State::Started);
    let ready = snapshot(State::ReadyFs);
    for (name, op, s) in [
        ("reserve_wins", "reserve", &prepared),
        ("reserve_recovers", "reserve", &reserved),
        ("start_wins", "start", &reserved),
        ("finish_wins", "finish", &started),
        ("finish_replay", "finish", &ready),
    ] {
        add(&mut cases, name, "sequence", op, s.clone(), request(s));
    }
    for state in [State::Reserved, State::Started, State::ReadyFs] {
        let s = snapshot(state);
        let mut r = request(&s);
        r.expected_epoch = 0;
        r.target_nonce.clear();
        add(
            &mut cases,
            &format!("get0_{state:?}"),
            "sequence",
            "get",
            s,
            r,
        );
    }
    let mut stale = request(&reserved);
    stale.expected_epoch = 11;
    add(
        &mut cases,
        "reject_reserve_lost_reply_stale",
        "replay",
        "reserve",
        reserved.clone(),
        stale,
    );
    add(
        &mut cases,
        "reject_start_replay",
        "replay",
        "start",
        started.clone(),
        request(&started),
    );
    add(
        &mut cases,
        "reject_reserve_started",
        "replay",
        "reserve",
        started.clone(),
        request(&started),
    );
    let mut moved = ready.clone();
    moved.epoch = 13;
    add(
        &mut cases,
        "reject_finish_old_header_epoch",
        "replay",
        "finish",
        moved.clone(),
        request(&ready),
    );
    add(
        &mut cases,
        "finish_refreshed_header_epoch",
        "replay",
        "finish",
        moved.clone(),
        request(&moved),
    );
    moved.target = "n2".into();
    add(
        &mut cases,
        "reject_finish_moved_target",
        "replay",
        "finish",
        moved.clone(),
        request(&moved),
    );
    for (op, state) in [
        ("reserve", State::FreshFs),
        ("get", State::Reserved),
        ("start", State::Reserved),
        ("finish", State::Started),
    ] {
        let base = snapshot(state);
        for bad in [
            "revision",
            "first_epoch",
            "creating",
            "deleting",
            "tombstoned",
            "target",
            "schema",
            "history",
        ] {
            let mut s = base.clone();
            match bad {
                "revision" => s.revision = 0,
                "first_epoch" => s.first_epoch = 0,
                "creating" => s.creating = true,
                "deleting" => s.deleting = true,
                "tombstoned" => s.tombstoned = true,
                "target" => s.target = "n2".into(),
                "schema" => s.authority.as_mut().unwrap().schema = 2,
                "history" => s.authority.as_mut().unwrap().node = "unexpected".into(),
                _ => unreachable!(),
            }
            add(
                &mut cases,
                &format!("reject_{op}_{bad}"),
                "snapshot",
                op,
                s,
                request(&base),
            );
        }
        let mut stale = base.clone();
        stale.revision -= 1;
        cases.push(row(
            &format!("reject_{op}_stale_revision"),
            "cas",
            op,
            base.clone(),
            stale,
            "n1",
            Profile::Ext4,
            request(&base),
        ));
        for bad in [
            "volume",
            "incarnation",
            "node",
            "epoch",
            "operation",
            "nonce",
            "epoch0",
        ] {
            let mut r = request(&base);
            match bad {
                "volume" => r.volume = "other".into(),
                "incarnation" => r.first_epoch = 9,
                "node" => r.node = "n2".into(),
                "epoch" => r.expected_epoch = 10,
                "operation" => r.operation = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee".into(),
                "nonce" => r.target_nonce = vec![8; 32],
                "epoch0" => r.expected_epoch = 0,
                _ => unreachable!(),
            }
            // FreshFs accepts any new valid operation/nonce; Get alone accepts epoch0.
            if (op == "reserve" && matches!(bad, "operation" | "nonce"))
                || (op == "get" && bad == "epoch0")
            {
                continue;
            }
            add(
                &mut cases,
                &format!("reject_{op}_request_{bad}"),
                "binding",
                op,
                base.clone(),
                r,
            );
        }
        for (i, nonce) in [vec![], vec![0; 32], vec![7; 31], vec![7; 33]]
            .into_iter()
            .enumerate()
        {
            let mut r = request(&base);
            r.target_nonce = nonce;
            if op == "get" && i == 0 {
                continue;
            }
            add(
                &mut cases,
                &format!("reject_{op}_nonce_{i}"),
                "bounds",
                op,
                base.clone(),
                r,
            );
        }
        for (i, operation) in [
            "",
            "12345678-1234-4234-8234-123456789abC",
            "12345678-1234-1234-8234-123456789abc",
            "12345678-1234-4234-c234-123456789abc",
        ]
        .into_iter()
        .enumerate()
        {
            let mut r = request(&base);
            r.operation = operation.into();
            add(
                &mut cases,
                &format!("reject_{op}_uuid_{i}"),
                "bounds",
                op,
                base.clone(),
                r,
            );
        }
    }
    for op in ["prepare", "ordinary", "reserve"] {
        let mut s = snapshot(if op == "ordinary" {
            State::Unknown
        } else {
            State::FreshFs
        });
        s.epoch = u64::MAX;
        if op == "prepare" {
            s.target.clear();
        }
        add(
            &mut cases,
            &format!("reject_{op}_epoch_exhausted"),
            "bounds",
            op,
            s.clone(),
            request(&s),
        );
    }
    nonfresh_and_prepare_cases(&mut cases);
    hold_cases(&mut cases);
    File {
        version: 1,
        initial,
        cases,
    }
}

/// Every use, held or not, under each call that reads or changes the hold.
fn hold_cases(cases: &mut Vec<Row>) {
    for state in [
        State::Unknown,
        State::SealedRaw,
        State::FreshFs,
        State::Reserved,
        State::Started,
        State::ReadyFs,
    ] {
        for unheld in [false, true] {
            // No record is so: a private initialization stays held.
            if unheld && matches!(state, State::Reserved | State::Started) {
                continue;
            }
            let mut s = snapshot(state);
            s.unheld = unheld;
            let profile = if state == State::SealedRaw {
                Profile::Raw
            } else {
                Profile::Ext4
            };
            for op in [
                "ordinary",
                "restart",
                "prepare",
                "ordinary_admission",
                "reserve",
                "unhold",
                "attach_maintenance",
            ] {
                cases.push(row(
                    &format!("hold_{op}_{state:?}_unheld{unheld}"),
                    "hold",
                    op,
                    s.clone(),
                    s.clone(),
                    "n1",
                    profile,
                    request(&s),
                ));
            }
        }
    }
}

fn nonfresh_and_prepare_cases(cases: &mut Vec<Row>) {
    for (i, origin) in [
        Origin::ImportedVolume,
        Origin::RestoredVolume,
        Origin::ClonedVolume,
        Origin::LegacyVolume,
    ]
    .into_iter()
    .enumerate()
    {
        for desired in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
            let mut s = snapshot(State::Unknown);
            s.create_profile = desired;
            s.authority = Some(Authority::initial(desired, origin));
            for requested in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
                for op in ["ordinary", "prepare"] {
                    cases.push(row(
                        &format!(
                            "{op}_nonfresh_o{}_d{}_p{}",
                            i + 1,
                            desired as u8,
                            requested as u8
                        ),
                        "nonfresh",
                        op,
                        s.clone(),
                        s.clone(),
                        "n1",
                        requested,
                        request(&s),
                    ));
                }
            }
            for op in ["reserve", "start", "finish"] {
                cases.push(row(
                    &format!("reject_nonfresh_{op}_o{}_d{}", i + 1, desired as u8),
                    "nonfresh",
                    op,
                    s.clone(),
                    s.clone(),
                    "n1",
                    Profile::Ext4,
                    request(&s),
                ));
            }
            for mode in [Profile::Raw, Profile::Ext4] {
                let mut sealed = s.clone();
                let u = sealed.authority.as_mut().unwrap();
                u.profile = mode;
                u.state = if mode == Profile::Raw {
                    State::SealedRaw
                } else {
                    State::ReadyFs
                };
                for op in ["reserve", "start"] {
                    cases.push(row(
                        &format!(
                            "reject_nonfresh_sealed_{op}_o{}_d{}_p{}",
                            i + 1,
                            desired as u8,
                            mode as u8
                        ),
                        "nonfresh",
                        op,
                        sealed.clone(),
                        sealed.clone(),
                        "n1",
                        mode,
                        request(&sealed),
                    ));
                }
                cases.push(row(
                    &format!(
                        "prepare_nonfresh_repeat_o{}_d{}_p{}",
                        i + 1,
                        desired as u8,
                        mode as u8
                    ),
                    "nonfresh",
                    "prepare",
                    sealed.clone(),
                    sealed.clone(),
                    "n1",
                    mode,
                    request(&sealed),
                ));
                let conflict = if mode == Profile::Raw {
                    Profile::Ext4
                } else {
                    Profile::Raw
                };
                cases.push(row(
                    &format!(
                        "reject_nonfresh_conflict_o{}_d{}_p{}",
                        i + 1,
                        desired as u8,
                        mode as u8
                    ),
                    "nonfresh",
                    "prepare",
                    sealed.clone(),
                    sealed.clone(),
                    "n1",
                    conflict,
                    request(&sealed),
                ));
            }
        }
    }
    let mut shapes = vec![];
    for state in [
        State::Unknown,
        State::SealedRaw,
        State::FreshFs,
        State::Reserved,
        State::Started,
        State::ReadyFs,
    ] {
        shapes.push((format!("state{}", state as u8), snapshot(state)));
    }
    for desired in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
        let mut s = snapshot(State::Unknown);
        s.create_profile = desired;
        let u = s.authority.as_mut().unwrap();
        u.profile = Profile::Ext4;
        u.state = State::ReadyFs;
        shapes.push((format!("sealedfs_d{}", desired as u8), s));
    }
    for (name, base) in shapes {
        for maximum in [false, true] {
            let mut s = base.clone();
            if maximum {
                s.epoch = u64::MAX;
                if matches!(s.authority().state, State::Reserved | State::Started) {
                    s.authority.as_mut().unwrap().epoch = u64::MAX;
                }
            }
            for profile in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
                for node in ["n1", "n2"] {
                    cases.push(row(
                        &format!(
                            "prepare_retry_{name}_max{maximum}_p{}_{node}",
                            profile as u8
                        ),
                        "prepare_retry",
                        "prepare",
                        s.clone(),
                        s.clone(),
                        node,
                        profile,
                        request(&s),
                    ));
                    cases.push(row(
                        &format!(
                            "ordinary_admission_{name}_max{maximum}_p{}_{node}",
                            profile as u8
                        ),
                        "ordinary_admission",
                        "ordinary_admission",
                        s.clone(),
                        s.clone(),
                        node,
                        profile,
                        request(&s),
                    ));
                }
            }
        }
    }
}
