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
