use super::*;
use std::collections::BTreeMap;

const OP: &str = "12345678-1234-4234-8234-123456789abc";
fn request(m: &Model) -> Request {
    Request {
        volume: "v".into(),
        first_epoch: 10,
        operation: OP.into(),
        node: "n1".into(),
        expected_epoch: m.snapshot().epoch,
        target_nonce: vec![7; 32],
    }
}
fn prepared(profile: Profile, origin: Origin, mutation: Mutation) -> Model {
    let mut m = Model::new("v", profile, origin, 10, mutation).unwrap();
    m.prepare("n1", profile).unwrap();
    m
}

#[derive(Default, Debug)]
struct Counts {
    reserved: usize,
    starts: usize,
    ordinary: usize,
    targets: usize,
    exposures: usize,
}
#[derive(Default)]
struct Incarnation {
    state: Option<State>,
    fresh_origin: bool,
    nonfresh_seen: bool,
    starts: usize,
    create_profile: Option<Profile>,
    op: Option<(String, String, u64, Vec<u8>)>,
    /// Whether a client's attach stood at the last commit.
    held: bool,
    /// The epoch of the commit that settled an unknown use while no client held the volume.
    sealed_unheld: Option<u64>,
}

// This oracle knows the contract's forbidden states, never the planners, target registry,
// or their admission predicate. It consumes authority HISTORY and effective events in order.
fn check(history: &[Event]) -> Result<Counts, &'static str> {
    let mut incarnations: BTreeMap<(String, u64), Incarnation> = BTreeMap::new();
    let mut counts = Counts::default();
    for event in history {
        match event {
            Event::InitialAuthority { origin, snapshot } => {
                let u = snapshot.authority();
                let fresh = *origin == Origin::NewEmptyVolume
                    && snapshot.create_profile == Profile::Ext4
                    && u.state == State::FreshFs;
                incarnations.insert(
                    (snapshot.volume.clone(), snapshot.first_epoch),
                    Incarnation {
                        state: Some(u.state),
                        fresh_origin: fresh,
                        nonfresh_seen: !fresh,
                        create_profile: Some(snapshot.create_profile),
                        ..Default::default()
                    },
                );
            }
            Event::AuthorityCommitted { snapshot } => {
                let i = incarnations
                    .get_mut(&(snapshot.volume.clone(), snapshot.first_epoch))
                    .ok_or("MissingHistory")?;
                let u = snapshot.authority();
                if i.create_profile != Some(snapshot.create_profile) {
                    return Err("ImmutableCreateProfile");
                }
                if u.state == State::FreshFs && i.state != Some(State::FreshFs) {
                    return Err("NoRegrantFreshFs");
                }
                if matches!(u.state, State::Unknown | State::SealedRaw) {
                    i.nonfresh_seen = true;
                }
                let held = !snapshot.target.is_empty() && !snapshot.unheld;
                if matches!(u.state, State::Reserved | State::Started) {
                    if i.state == Some(State::FreshFs) && !i.held {
                        return Err("NoReservationUnheld");
                    }
                    if !held {
                        return Err("NoUnholdOfInitialization");
                    }
                }
                if i.state == Some(State::Unknown) && u.state != State::Unknown && !i.held {
                    i.sealed_unheld = Some(snapshot.epoch);
                }
                i.held = held;
                if u.state == State::Reserved {
                    if !i.fresh_origin || i.nonfresh_seen {
                        return Err("NoGrantFromNonfreshHistory");
                    }
                    i.op = Some((
                        u.op.clone(),
                        u.node.clone(),
                        u.epoch,
                        u.target_nonce.clone(),
                    ));
                }
                if let Some((op, node, epoch, nonce)) = &i.op
                    && (&u.op != op
                        || &u.node != node
                        || u.epoch != *epoch
                        || &u.target_nonce != nonce)
                {
                    return Err("PermanentInitializationHistory");
                }
                i.state = Some(u.state);
            }
            Event::ReservedCredentialsIssued {
                volume,
                first_epoch,
                epoch,
                operation,
                node,
                nonce,
            } => {
                let i = incarnations
                    .get(&(volume.clone(), *first_epoch))
                    .ok_or("MissingHistory")?;
                if !i.fresh_origin
                    || i.nonfresh_seen
                    || i.state != Some(State::Reserved)
                    || i.op.as_ref()
                        != Some(&(operation.clone(), node.clone(), *epoch, nonce.clone()))
                    || nonce.len() != 32
                {
                    return Err("NoGrantFromNonfreshHistory");
                }
                counts.reserved += 1;
            }
            Event::StartPermissionIssued {
                volume,
                first_epoch,
                epoch,
                operation,
                node,
            } => {
                let i = incarnations
                    .get_mut(&(volume.clone(), *first_epoch))
                    .ok_or("MissingHistory")?;
                if !i.fresh_origin
                    || i.nonfresh_seen
                    || i.state != Some(State::Started)
                    || i.op
                        .as_ref()
                        .map(|(op, owner, e, _)| (op.as_str(), owner.as_str(), *e))
                        != Some((operation.as_str(), node.as_str(), *epoch))
                {
                    return Err("NoGrantFromNonfreshHistory");
                }
                i.starts += 1;
                counts.starts += 1;
                if i.starts > 1 {
                    return Err("AtMostOneFormatStart");
                }
            }
            Event::OrdinaryCredentialsIssued {
                volume,
                first_epoch,
                ..
            }
            | Event::PublicTargetStarted {
                volume,
                first_epoch,
                ..
            }
            | Event::PublicExposure {
                volume,
                first_epoch,
                ..
            } => {
                let i = incarnations
                    .get(&(volume.clone(), *first_epoch))
                    .ok_or("MissingHistory")?;
                if matches!(
                    i.state,
                    Some(State::FreshFs | State::Reserved | State::Started)
                ) {
                    return Err("NoPublicInitAdmission");
                }
                match event {
                    // A Prepare settles the use too, but it holds the volume and issues nothing.
                    Event::OrdinaryCredentialsIssued { epoch, .. }
                        if i.sealed_unheld == Some(*epoch) =>
                    {
                        return Err("NoSealUnheld");
                    }
                    Event::OrdinaryCredentialsIssued { .. } => counts.ordinary += 1,
                    Event::PublicTargetStarted { .. } => counts.targets += 1,
                    Event::PublicExposure { .. } => counts.exposures += 1,
                    _ => unreachable!(),
                }
            }
        }
    }
    Ok(counts)
}

#[test]
fn complete_initialization_has_one_start_and_no_public_effect_before_ready() {
    let mut m = prepared(Profile::Ext4, Origin::NewEmptyVolume, Mutation::None);
    assert_eq!(m.history().len(), 2);
    assert_eq!(check(m.history()).unwrap().reserved, 0);
    let stale = request(&m);
    assert_eq!(m.reserve(&stale), Ok(Permission::ReservedCredentials));
    assert_eq!(m.snapshot().epoch, 12);
    assert!(m.reserve(&stale).is_err());
    let mut r = request(&m);
    r.expected_epoch = 0;
    r.target_nonce.clear();
    assert_eq!(m.get(&r), Ok(Permission::None));
    r = request(&m);
    assert_eq!(m.reserve(&r), Ok(Permission::ReservedCredentials));
    let mut changed = r.clone();
    changed.target_nonce = vec![8; 32];
    let history = m.history().to_vec();
    assert!(m.reserve(&changed).is_err());
    assert_eq!(m.history(), history);
    assert_eq!(m.start(&r), Ok(Permission::Start));
    assert!(m.start(&r).is_err());
    assert_eq!(m.get(&r), Ok(Permission::None));
    assert!(m.reserve(&r).is_err());
    assert!(m.ordinary_attach("n1", Profile::Ext4, &[7; 32]).is_err());
    assert!(!m.public_start("n1", &[7; 32]));
    assert!(!m.publish("n1"));
    let c = check(m.history()).unwrap();
    assert_eq!(
        (c.reserved, c.starts, c.ordinary, c.targets, c.exposures),
        (2, 1, 0, 0, 0)
    );
    assert_eq!(m.finish(&r), Ok(Permission::None));
    let ready = m.snapshot().authority();
    assert_eq!(m.finish(&r), Ok(Permission::None));
    assert_eq!(
        m.ordinary_attach("n1", Profile::Ext4, &[9; 32]),
        Ok(Permission::OrdinaryCredentials)
    );
    assert_eq!(m.snapshot().epoch, 13);
    assert_eq!(m.snapshot().authority(), ready);
    assert!(m.finish(&r).is_err());
    let mut refreshed = r.clone();
    refreshed.expected_epoch = 13;
    assert_eq!(m.finish(&refreshed), Ok(Permission::None));
    assert!(!m.public_start("n1", &[7; 32]));
    assert!(m.public_start("n1", &[9; 32]));
    assert!(m.publish("n1"));
    let c = check(m.history()).unwrap();
    assert_eq!(
        (c.reserved, c.starts, c.ordinary, c.targets, c.exposures),
        (2, 1, 1, 1, 1)
    );
}

#[test]
fn nonfresh_origins_and_raw_history_never_grant_formatting() {
    for origin in [
        Origin::ImportedVolume,
        Origin::ClonedVolume,
        Origin::RestoredVolume,
        Origin::LegacyVolume,
    ] {
        let mut m = prepared(Profile::Ext4, origin, Mutation::None);
        assert_eq!(m.snapshot().authority().state, State::ReadyFs);
        let r = request(&m);
        assert!(m.reserve(&r).is_err());
        assert!(m.start(&r).is_err());
        assert_eq!(check(m.history()).unwrap().starts, 0);
    }
    let mut m = prepared(Profile::Raw, Origin::NewEmptyVolume, Mutation::None);
    assert!(m.prepare("n2", Profile::Ext4).is_err());
    assert!(m.reserve(&request(&m)).is_err());
    assert!(m.start(&request(&m)).is_err());
    assert_eq!(
        (
            check(m.history()).unwrap().starts,
            check(m.history()).unwrap().reserved
        ),
        (0, 0)
    );
}

#[test]
fn stale_cas_plan_cannot_emit_credentials_or_a_second_start() {
    let mut m = prepared(Profile::Ext4, Origin::NewEmptyVolume, Mutation::None);
    let r = request(&m);
    let plan = model::reserve(m.snapshot(), m.snapshot(), &r).unwrap();
    // Merely planning has no issuance. The second commit competes with the same revision.
    assert_eq!(check(m.history()).unwrap().reserved, 0);
    m.commit(plan.clone()).unwrap();
    let history = m.history().to_vec();
    assert_eq!(m.commit(plan), Err(Error::SnapshotChanged));
    assert_eq!(m.history(), history);
    let r = request(&m);
    let plan = model::start(m.snapshot(), m.snapshot(), &r).unwrap();
    m.commit(plan.clone()).unwrap();
    let history = m.history().to_vec();
    assert_eq!(m.commit(plan), Err(Error::SnapshotChanged));
    assert_eq!(m.history(), history);
    let c = check(m.history()).unwrap();
    assert_eq!((c.reserved, c.starts), (1, 1));
}

#[test]
fn regrant_fresh_fs_mutant_is_caught() {
    for mutation in [Mutation::None, Mutation::RegrantFreshFs] {
        let mut m = prepared(Profile::Raw, Origin::NewEmptyVolume, mutation);
        let result = m.reserve(&request(&m));
        if mutation == Mutation::None {
            assert!(result.is_err());
            assert!(check(m.history()).is_ok());
        } else {
            assert!(result.is_ok());
            assert_eq!(check(m.history()).unwrap_err(), "ImmutableCreateProfile");
        }
    }
    // Same create profile too: completion cannot be reset even without a mode conversion.
    let mut m = prepared(
        Profile::Ext4,
        Origin::NewEmptyVolume,
        Mutation::RegrantFreshFs,
    );
    m.reserve(&request(&m)).unwrap();
    m.start(&request(&m)).unwrap();
    m.finish(&request(&m)).unwrap();
    m.reserve(&request(&m)).unwrap();
    assert_eq!(check(m.history()).unwrap_err(), "NoRegrantFreshFs");
}

#[test]
fn reuse_start_mutant_is_caught() {
    for mutation in [Mutation::None, Mutation::ReuseStart] {
        let mut m = prepared(Profile::Ext4, Origin::NewEmptyVolume, mutation);
        m.reserve(&request(&m)).unwrap();
        m.start(&request(&m)).unwrap();
        let result = m.start(&request(&m));
        if mutation == Mutation::None {
            assert!(result.is_err());
            assert_eq!(check(m.history()).unwrap().starts, 1);
        } else {
            assert_eq!(result, Ok(Permission::Start));
            assert_eq!(check(m.history()).unwrap_err(), "AtMostOneFormatStart");
        }
    }
}

#[test]
fn bypass_public_init_admission_is_caught_at_started_issuance_before_engine_gate() {
    for mutation in [Mutation::None, Mutation::BypassPublicInitAdmission] {
        let mut m = prepared(Profile::Ext4, Origin::NewEmptyVolume, mutation);
        m.reserve(&request(&m)).unwrap();
        m.start(&request(&m)).unwrap();
        let before = m.history().len();
        let result = m.ordinary_attach("n1", Profile::Ext4, &[9; 32]);
        if mutation == Mutation::None {
            assert!(result.is_err());
            assert_eq!(m.history().len(), before);
            assert!(check(m.history()).is_ok());
        } else {
            assert_eq!(result, Ok(Permission::OrdinaryCredentials));
            assert_eq!(m.snapshot().epoch, 13);
            assert!(matches!(
                m.history().last(),
                Some(Event::OrdinaryCredentialsIssued { epoch: 13, .. })
            ));
            // Check before even asking the engine to start. Issuance itself is the violation.
            assert_eq!(check(m.history()).unwrap_err(), "NoPublicInitAdmission");
            let issued = m.history().to_vec();
            assert!(!m.public_start("n1", &[9; 32]));
            assert!(!m.publish("n1"));
            assert_eq!(m.history(), issued);
        }
    }
}

/// The two ways a volume that no client holds has a target, n1.
const UNHELD: [fn(&mut Model); 2] = [
    |m| {
        m.prepare("n1", Profile::Ext4).unwrap();
        m.unhold("n1").unwrap();
    },
    |m| {
        m.attach_maintenance("n1").unwrap();
    },
];

#[test]
fn reserve_unheld_mutant_is_caught() {
    for unheld in UNHELD {
        for mutation in [Mutation::None, Mutation::ReserveUnheld] {
            let fresh = Origin::NewEmptyVolume;
            let mut m = Model::new("v", Profile::Ext4, fresh, 10, mutation).unwrap();
            unheld(&mut m);
            let before = m.history().len();
            let result = m.reserve(&request(&m));
            if mutation == Mutation::ReserveUnheld {
                assert_eq!(result, Ok(Permission::ReservedCredentials));
                assert_eq!(check(m.history()).unwrap_err(), "NoReservationUnheld");
                continue;
            }
            assert!(result.is_err());
            assert_eq!(m.history().len(), before);
            // A publish holds it first, under a new epoch.
            let epoch = m.snapshot().epoch;
            m.prepare("n1", Profile::Ext4).unwrap();
            assert_eq!(m.snapshot().epoch, epoch + 1);
            m.reserve(&request(&m)).unwrap();
            assert_eq!(check(m.history()).unwrap().reserved, 1);
        }
    }
}

#[test]
fn seal_unheld_mutant_is_caught() {
    // A prepare would settle the use, so only a maintenance attach leaves it unknown.
    for mutation in [Mutation::None, Mutation::SealUnheld] {
        let mut m = Model::new("v", Profile::Unknown, Origin::LegacyVolume, 10, mutation).unwrap();
        m.attach_maintenance("n1").unwrap();
        let before = m.history().len();
        let result = m.ordinary_attach("n1", Profile::Raw, &[7; 32]);
        if mutation == Mutation::SealUnheld {
            assert_eq!(result, Ok(Permission::OrdinaryCredentials));
            assert_eq!(check(m.history()).unwrap_err(), "NoSealUnheld");
            continue;
        }
        assert!(result.is_err());
        assert_eq!(m.history().len(), before);
        // A publish settles it. Once settled, the node attaches again held or not.
        m.prepare("n1", Profile::Raw).unwrap();
        m.unhold("n1").unwrap();
        m.ordinary_attach("n1", Profile::Raw, &[7; 32]).unwrap();
        assert!(m.snapshot().held());
        assert_eq!(check(m.history()).unwrap().ordinary, 1);
    }
}

#[test]
fn a_private_initialization_stays_held() {
    let mut m = prepared(Profile::Ext4, Origin::NewEmptyVolume, Mutation::None);
    assert!(m.unhold("n2").is_err());
    m.reserve(&request(&m)).unwrap();
    assert!(m.unhold("n1").is_err());
    m.start(&request(&m)).unwrap();
    assert!(m.unhold("n1").is_err());
    assert!(m.attach_maintenance("n2").is_err());
    let mut h = m.history().to_vec();
    m.finish(&request(&m)).unwrap();
    m.unhold("n1").unwrap();
    assert!(m.unhold("n1").is_err());
    m.attach_maintenance("n2").unwrap();
    assert!(check(m.history()).is_ok());
    // The oracle sees an unhold in the middle of it.
    let Some(Event::AuthorityCommitted { mut snapshot }) = h
        .iter()
        .rfind(|e| matches!(e, Event::AuthorityCommitted { .. }))
        .cloned()
    else {
        panic!("no commit");
    };
    snapshot.unheld = true;
    h.push(Event::AuthorityCommitted { snapshot });
    assert_eq!(check(&h).unwrap_err(), "NoUnholdOfInitialization");
}

#[test]
fn public_oracle_detects_each_effect_and_incarnation_history_independently() {
    let m = prepared(Profile::Ext4, Origin::NewEmptyVolume, Mutation::None);
    for event in [
        Event::OrdinaryCredentialsIssued {
            volume: "v".into(),
            first_epoch: 10,
            epoch: 11,
            node: "n1".into(),
            nonce: vec![7; 32],
        },
        Event::PublicTargetStarted {
            volume: "v".into(),
            first_epoch: 10,
            epoch: 11,
            node: "n1".into(),
        },
        Event::PublicExposure {
            volume: "v".into(),
            first_epoch: 10,
            epoch: 11,
            node: "n1".into(),
        },
    ] {
        let mut h = m.history().to_vec();
        h.push(event);
        assert_eq!(check(&h).unwrap_err(), "NoPublicInitAdmission");
    }
    let mut h = m.history().to_vec();
    h.push(Event::StartPermissionIssued {
        volume: "v".into(),
        first_epoch: 9,
        epoch: 11,
        operation: OP.into(),
        node: "n1".into(),
    });
    assert_eq!(check(&h).unwrap_err(), "MissingHistory");
}

#[test]
fn recreated_id_has_distinct_history_and_refuses_prior_incarnation_requests() {
    let mut old = prepared(Profile::Ext4, Origin::NewEmptyVolume, Mutation::None);
    old.reserve(&request(&old)).unwrap();
    let stale = request(&old);
    old.start(&stale).unwrap();
    old.finish(&stale).unwrap();
    let mut new = Model::new(
        "v",
        Profile::Ext4,
        Origin::NewEmptyVolume,
        20,
        Mutation::None,
    )
    .unwrap();
    new.prepare("n1", Profile::Ext4).unwrap();
    let mut r = stale;
    r.expected_epoch = new.snapshot().epoch;
    let history = new.history().to_vec();
    assert!(new.reserve(&r).is_err());
    r.expected_epoch = 0;
    r.target_nonce.clear();
    assert!(new.get(&r).is_err());
    assert_eq!(new.history(), history);
    r = Request {
        volume: "v".into(),
        first_epoch: 20,
        operation: OP.into(),
        node: "n1".into(),
        expected_epoch: new.snapshot().epoch,
        target_nonce: vec![9; 32],
    };
    new.reserve(&r).unwrap();
    r.expected_epoch = new.snapshot().epoch;
    new.start(&r).unwrap();
    let mut combined = old.history().to_vec();
    combined.extend_from_slice(new.history());
    assert_eq!(check(&combined).unwrap().starts, 2);
}

#[test]
fn nonfresh_constructor_keeps_desired_identity_across_nodes_and_retries() {
    for origin in [
        Origin::ImportedVolume,
        Origin::RestoredVolume,
        Origin::ClonedVolume,
        Origin::LegacyVolume,
    ] {
        for desired in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
            for requested in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
                let mut m = Model::new("v", desired, origin, 10, Mutation::None).unwrap();
                assert_eq!(m.snapshot().create_profile, desired);
                assert_eq!(
                    (
                        m.snapshot().authority().profile,
                        m.snapshot().authority().state
                    ),
                    (Profile::Unknown, State::Unknown)
                );
                let Event::InitialAuthority {
                    snapshot,
                    origin: observed,
                } = &m.history()[0]
                else {
                    panic!("initial event missing");
                };
                assert_eq!(*observed, origin);
                assert_eq!(snapshot.create_profile, desired);
                assert_eq!(m.prepare("n1", requested).unwrap(), Permission::None);
                let sealed = m.snapshot().clone();
                assert_eq!(sealed.create_profile, desired);
                let u = sealed.authority();
                assert_eq!(u.epoch, 0);
                assert!(u.op.is_empty() && u.node.is_empty() && u.target_nonce.is_empty());
                let expected = if requested == Profile::Ext4 {
                    State::ReadyFs
                } else {
                    State::SealedRaw
                };
                assert_eq!(u.state, expected);
                let nonce = vec![7; 32];
                m.ordinary_attach("n1", requested, &nonce).unwrap();
                assert!(m.public_start("n1", &nonce));
                assert!(m.publish("n1"));
                let before = m.snapshot().clone();
                let history = m.history().to_vec();
                assert_eq!(m.prepare("n1", requested).unwrap(), Permission::None);
                assert_eq!(m.snapshot(), &before);
                assert_eq!(m.history(), history);
                m.prepare("n2", requested).unwrap();
                m.ordinary_attach("n2", requested, &nonce).unwrap();
                assert!(m.public_start("n2", &nonce));
                assert!(m.publish("n2"));
                let mut r = request(&m);
                r.node = "n2".into();
                let before = m.snapshot().clone();
                let history = m.history().to_vec();
                assert!(m.reserve(&r).is_err());
                assert!(m.start(&r).is_err());
                assert!(m.finish(&r).is_err());
                let conflict = if requested == Profile::Ext4 {
                    Profile::Raw
                } else {
                    Profile::Ext4
                };
                assert!(m.prepare("n2", conflict).is_err());
                assert!(m.ordinary_attach("n2", conflict, &nonce).is_err());
                assert_eq!(m.snapshot(), &before);
                assert_eq!(m.history(), history);
                assert_eq!(m.snapshot().create_profile, desired);
                let c = check(m.history()).unwrap();
                assert_eq!(
                    (c.reserved, c.starts, c.ordinary, c.targets, c.exposures),
                    (0, 0, 2, 2, 2)
                );
            }
        }
    }
}

#[test]
fn nonfresh_same_desired_ext4_regrant_is_caught_by_history_not_identity() {
    for origin in [
        Origin::ImportedVolume,
        Origin::RestoredVolume,
        Origin::ClonedVolume,
        Origin::LegacyVolume,
    ] {
        for mutation in [Mutation::None, Mutation::RegrantFreshFs] {
            let mut m = prepared(Profile::Ext4, origin, mutation);
            assert_eq!(m.snapshot().create_profile, Profile::Ext4);
            assert_eq!(m.snapshot().authority().state, State::ReadyFs);
            let result = m.reserve(&request(&m));
            if mutation == Mutation::None {
                assert!(result.is_err());
                let c = check(m.history()).unwrap();
                assert_eq!((c.reserved, c.starts), (0, 0));
            } else {
                assert!(result.is_ok());
                // The desired profile never changes, so an identity-only assertion would miss it.
                for event in m.history() {
                    if let Event::InitialAuthority { snapshot, .. }
                    | Event::AuthorityCommitted { snapshot } = event
                    {
                        assert_eq!(snapshot.create_profile, Profile::Ext4);
                    }
                }
                assert_eq!(check(m.history()).unwrap_err(), "NoRegrantFreshFs");
            }
        }
    }
}

#[test]
fn prepare_after_stale_fresh_read_preserves_live_normal_session() {
    let mut m = Model::new(
        "v",
        Profile::Ext4,
        Origin::NewEmptyVolume,
        10,
        Mutation::None,
    )
    .unwrap();
    let controller_observation = m.snapshot().clone();
    assert_eq!(controller_observation.authority().state, State::FreshFs);
    m.prepare("n1", Profile::Ext4).unwrap();
    m.reserve(&request(&m)).unwrap();
    m.start(&request(&m)).unwrap();
    m.finish(&request(&m)).unwrap();
    let history_authority = m.snapshot().authority();
    let nonce = vec![9; 32];
    m.ordinary_attach("n1", Profile::Ext4, &nonce).unwrap();
    assert!(m.public_start("n1", &nonce));
    assert!(m.publish("n1"));
    let before = m.snapshot().clone();
    let events = m.history().to_vec();
    let ordinary = m.ordinary.clone();
    let public = m.public.clone();
    // Prepare carries no stale expected epoch: it admits the currently authoritative ReadyFs.
    assert_eq!(m.prepare("n1", Profile::Ext4).unwrap(), Permission::None);
    assert_eq!(m.snapshot(), &before);
    assert_eq!(m.history(), events);
    assert_eq!(m.ordinary, ordinary);
    assert_eq!(m.public, public);
    assert_eq!(m.snapshot().authority(), history_authority);
    assert!(m.publish("n1"), "retry deposed the live normal target");
    let c = check(m.history()).unwrap();
    assert_eq!(
        (c.reserved, c.starts, c.ordinary, c.targets, c.exposures),
        (1, 1, 1, 1, 2)
    );
}

#[test]
fn nonfresh_stale_seal_or_attach_plan_cannot_emit_effects() {
    let mut m = Model::new(
        "v",
        Profile::Ext4,
        Origin::ImportedVolume,
        10,
        Mutation::None,
    )
    .unwrap();
    let plan = model::prepare_use(m.snapshot(), m.snapshot(), "n1", Profile::Ext4).unwrap();
    assert_eq!(check(m.history()).unwrap().ordinary, 0);
    m.commit(plan.clone()).unwrap();
    let before = m.history().to_vec();
    assert_eq!(m.commit(plan), Err(Error::SnapshotChanged));
    assert_eq!(m.history(), before);
    let stale = model::ordinary_use(m.snapshot(), m.snapshot(), "n1", Profile::Ext4).unwrap();
    m.prepare("n2", Profile::Ext4).unwrap();
    let before = m.history().to_vec();
    assert_eq!(m.commit(stale), Err(Error::SnapshotChanged));
    assert_eq!(m.history(), before);
    let c = check(m.history()).unwrap();
    assert_eq!(
        (c.reserved, c.starts, c.ordinary, c.targets, c.exposures),
        (0, 0, 0, 0, 0)
    );
}
