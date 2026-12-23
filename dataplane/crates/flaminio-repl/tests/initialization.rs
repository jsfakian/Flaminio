use flaminio_repl::initialization::{self as m, Authority, Origin, Permission, Profile, State};
#[path = "support/initialization_vectors.rs"]
mod vectors;

#[test]
fn shared_vectors() {
    let file: vectors::File = serde_json::from_str(include_str!(
        "../../../../meta/testdata/initialization-v1.json"
    ))
    .unwrap();
    assert_eq!(
        file,
        vectors::generate(),
        "regenerate initialization vectors"
    );
    assert_eq!(file.version, 1);
    assert_eq!(file.initial.len(), 15);
    for c in &file.initial {
        let expected_profile = if c.origin == 0 { c.profile } else { 0 };
        let expected_state = match expected_profile {
            1 => 1,
            2 => 2,
            _ => 0,
        };
        assert_eq!(
            (c.after.profile, c.after.state),
            (expected_profile, expected_state)
        );
        assert!(
            c.after.op.is_empty() && c.after.node.is_empty() && c.after.target_nonce.is_empty()
        );
        assert_eq!(c.after.epoch, 0);
    }
    let mut families = std::collections::BTreeMap::new();
    for c in &file.cases {
        *families.entry(c.family.as_str()).or_insert(0) += 1;
        assert_nonfresh_prepare_vector(c);
        if c.family == "ordinary_admission" {
            let state = c.before.authority.as_ref().unwrap().state;
            let mode = if c.profile == 0 { 1 } else { c.profile };
            let want = c.node == c.before.target
                && (state == 0 || state == 1 && mode == 1 || state == 5 && mode == 2);
            assert_eq!(
                c.ok, want,
                "{} independent ordinary admission table",
                c.name
            );
            assert_eq!(c.permission, 0);
            assert_eq!(c.changed, want && state == 0);
            assert_eq!(c.after.epoch, c.before.epoch);
            assert_eq!(c.after.target, c.before.target);
            assert_eq!(c.after.create_profile, c.before.create_profile);
        }
        if c.family == "hold" {
            assert_hold_vector(c);
        }
        if c.name.starts_with("reject_") {
            assert!(!c.ok, "{} unexpectedly accepted", c.name);
            assert!(
                !c.changed && c.permission == 0,
                "{} returned authority",
                c.name
            );
            assert_eq!(c.before, c.after, "{} mutated refusal", c.name);
        }
        if c.op == "prepare" || c.op == "get" || c.op == "finish" {
            assert_eq!(c.permission, 0, "{} credential-free", c.name);
        }
        if c.family == "mode" {
            let state = c.before.authority.as_ref().unwrap().state;
            let requested = if c.profile == 0 { 1 } else { c.profile };
            let expected_ok = match state {
                0 => true,
                1 => requested == 1,
                5 => requested == 2,
                _ => c.op == "prepare" && c.profile == 2,
            };
            assert_eq!(c.ok, expected_ok, "{} independent mode table", c.name);
            if c.ok {
                assert_eq!(c.before.create_profile, c.after.create_profile);
            }
        }
    }
    for family in [
        "mode", "missing", "sequence", "replay", "snapshot", "cas", "binding", "bounds", "target",
    ] {
        assert!(families[family] >= 3, "missing {family} cases");
    }
    assert_eq!(families["nonfresh"], 204);
    assert_eq!(families["prepare_retry"], 108);
    assert_eq!(families["ordinary_admission"], 108);
    assert_eq!(families["hold"], 70);
    for (name, permission, state, epoch, changed) in [
        ("reserve_wins", 2, 3, 12, true),
        ("reserve_recovers", 2, 3, 12, false),
        ("start_wins", 3, 4, 12, true),
        ("finish_wins", 0, 5, 12, true),
        ("finish_replay", 0, 5, 12, false),
        ("finish_refreshed_header_epoch", 0, 5, 13, false),
    ] {
        let c = file.cases.iter().find(|c| c.name == name).unwrap();
        assert!(c.ok, "{name}");
        assert_eq!(
            (
                c.permission,
                c.after.authority.as_ref().unwrap().state,
                c.after.epoch,
                c.changed
            ),
            (permission, state, epoch, changed),
            "{name}"
        );
    }
}

#[test]
fn initialization_input_grammar_and_authority_bounds() {
    for id in ["a".to_string(), "a".repeat(128), "A.b_c-0".into()] {
        assert!(m::valid_id(&id));
    }
    for id in [
        String::new(),
        "a".repeat(129),
        ".a".into(),
        "../v".into(),
        "v\n".into(),
        "é".into(),
        "v n".into(),
    ] {
        assert!(!m::valid_id(&id), "{id:?}");
    }
    for variant in ["8", "9", "a", "b"] {
        let op = vectors::OP.replacen("8234", &format!("{variant}234"), 1);
        assert!(m::valid_operation(&op));
    }
    for op in [
        vectors::OP.to_uppercase(),
        vectors::OP.replace("-4234-", "-5234-"),
        vectors::OP.replace("-8234-", "-c234-"),
        format!("{}x", vectors::OP),
    ] {
        assert!(!m::valid_operation(&op));
    }
    let s = vectors::snapshot(State::Reserved);
    let mut r = vectors::request(&s);
    r.expected_epoch = 0;
    r.target_nonce.clear();
    assert!(r.validate(true).is_ok());
    assert!(r.validate(false).is_err());
    for bad in ["volume", "node", "first_epoch"] {
        let mut r = vectors::request(&s);
        match bad {
            "volume" => r.volume = "v\n".into(),
            "node" => r.node = "n".repeat(129),
            "first_epoch" => r.first_epoch = 0,
            _ => unreachable!(),
        }
        assert!(r.validate(false).is_err());
        assert!(r.validate(true).is_err());
    }
    for n in [vec![], vec![0; 32], vec![1; 31], vec![1; 33]] {
        assert!(!m::valid_nonce(&n));
    }
    let mut nonce = vec![0; 32];
    nonce[31] = 1;
    assert!(m::valid_nonce(&nonce));
    let mut u = s.authority();
    u.node = "n".repeat(128);
    u.epoch = u64::MAX;
    u.target_nonce = vec![255; 32];
    assert!(u.validate(1, u64::MAX).is_ok());
    assert!(serde_json::to_vec(&u).unwrap().len() <= m::MAX_AUTHORITY_BYTES);
    for state in [State::Unknown, State::SealedRaw, State::FreshFs] {
        let mut u = vectors::snapshot(state).authority();
        u.op = vectors::OP.into();
        assert!(u.validate(10, 12).is_err());
    }
    let mut u = Authority::initial(Profile::Unknown, Origin::LegacyVolume);
    u.profile = Profile::Ext4;
    u.state = State::ReadyFs;
    assert!(u.validate(10, 12).is_ok());
    assert_eq!(u.epoch, 0);
}

#[test]
fn pure_plans_do_not_issue_and_preserve_inputs_and_create_identity() {
    let s = vectors::snapshot(State::FreshFs);
    let r = vectors::request(&s);
    let p = m::reserve(&s, &s, &r).unwrap();
    assert_eq!(s.authority().state, State::FreshFs);
    assert_eq!(p.permission, Permission::ReservedCredentials);
    assert_eq!(p.before, s);
    assert_eq!(p.after.create_profile, s.create_profile);
    let mut expected = s.clone();
    expected.revision -= 1;
    assert_eq!(
        m::reserve(&s, &expected, &r),
        Err(m::Error::SnapshotChanged)
    );
    let mut unknown = vectors::snapshot(State::Unknown);
    unknown.authority = None;
    let p = m::ordinary_use(&unknown, &unknown, "n1", Profile::Ext4).unwrap();
    assert_eq!(p.after.create_profile, Profile::Unknown);
    assert_eq!(
        (p.after.authority().state, p.after.authority().epoch),
        (State::ReadyFs, 0)
    );
    assert!(m::reserve(&p.after, &p.after, &vectors::request(&p.after)).is_err());
}

/// Which calls apply to a held volume and to one that is not, and what they leave.
fn assert_hold_vector(c: &vectors::Row) {
    let state = c.before.authority.as_ref().unwrap().state;
    let held = !c.before.unheld;
    let public = matches!(state, 0 | 1 | 5);
    let ok = match c.op.as_str() {
        "ordinary" => public,
        "restart" => public && (held || state != 0),
        "prepare" => true,
        "ordinary_admission" => public && held,
        "reserve" => matches!(state, 2 | 3) && held,
        "unhold" => held && !matches!(state, 3 | 4),
        "attach_maintenance" => !held,
        op => panic!("{op}"),
    };
    assert_eq!(c.ok, ok, "{} independent hold table", c.name);
    if ok {
        let unheld = matches!(c.op.as_str(), "unhold" | "attach_maintenance");
        assert_eq!(c.after.unheld, unheld, "{}", c.name);
        let advances = match c.op.as_str() {
            "unhold" | "ordinary_admission" => false,
            "prepare" => !held,
            "reserve" => state == 2,
            _ => true,
        };
        let epoch = c.before.epoch + u64::from(advances);
        assert_eq!(c.after.epoch, epoch, "{}", c.name);
    }
}

fn assert_nonfresh_prepare_vector(c: &vectors::Row) {
    if c.family != "nonfresh" && c.family != "prepare_retry" {
        return;
    }
    let u = c.before.authority.as_ref().unwrap();
    let requested = if c.profile == 0 { 1 } else { c.profile };
    let compatible = (u.state == 0 || u.profile == requested)
        && (!matches!(u.state, 3 | 4) || c.node == c.before.target);
    let ok = compatible
        && matches!(c.op.as_str(), "ordinary" | "prepare")
        && !(c.op == "prepare" && c.before.epoch == u64::MAX && c.node != c.before.target);
    assert_eq!(c.ok, ok, "{} independent admission", c.name);
    if !ok {
        return;
    }
    let advances = c.op == "ordinary" || c.node != c.before.target;
    assert_eq!(
        c.after.epoch,
        c.before.epoch + u64::from(advances),
        "{} epoch",
        c.name
    );
    assert_eq!(
        c.permission,
        u8::from(c.op == "ordinary"),
        "{} permission",
        c.name
    );
    assert_eq!(c.changed, advances || u.state == 0, "{} changed", c.name);
    assert_eq!(c.after.target, c.node);
    assert_eq!(c.after.create_profile, c.before.create_profile);
    let a = c.after.authority.as_ref().unwrap();
    if u.state == 0 {
        assert_eq!(
            (a.profile, a.state, a.epoch),
            (requested, if requested == 1 { 1 } else { 5 }, 0)
        );
        assert!(a.op.is_empty() && a.node.is_empty() && a.target_nonce.is_empty());
    } else {
        assert_eq!(a, u, "{} retained history", c.name);
    }
}

fn assert_no_nonfresh_initialization(s: &m::Snapshot) {
    let mut r = vectors::request(s);
    r.node.clone_from(&s.target);
    let before = s.clone();
    assert!(m::reserve(s, s, &r).is_err());
    assert!(m::start(s, s, &r).is_err());
    assert!(m::finish(s, s, &r).is_err());
    assert_eq!(s, &before);
}

#[test]
fn nonfresh_desired_profile_is_preserved_through_effective_seals() {
    for origin in [
        Origin::ImportedVolume,
        Origin::RestoredVolume,
        Origin::ClonedVolume,
        Origin::LegacyVolume,
    ] {
        for desired in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
            for missing in [false, true] {
                let mut s = vectors::snapshot(State::Unknown);
                s.create_profile = desired;
                s.authority = if missing {
                    None
                } else {
                    Some(Authority::initial(desired, origin))
                };
                s.validate().unwrap();
                assert_eq!(
                    (s.authority().state, s.authority().profile),
                    (State::Unknown, Profile::Unknown)
                );
                assert_no_nonfresh_initialization(&s);
                for requested in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
                    let effective = if requested == Profile::Unknown {
                        Profile::Raw
                    } else {
                        requested
                    };
                    for prepare in [false, true] {
                        let before = s.clone();
                        let p = if prepare {
                            m::prepare_use(&s, &s, "n1", requested)
                        } else {
                            m::ordinary_use(&s, &s, "n1", requested)
                        }
                        .unwrap();
                        assert_eq!(s, before, "planner changed input");
                        assert_eq!(p.after.create_profile, desired);
                        assert_eq!(p.after.epoch, s.epoch + u64::from(!prepare));
                        assert_eq!(p.after.target, "n1");
                        assert!(p.changed);
                        assert_eq!(
                            p.permission,
                            if prepare {
                                Permission::None
                            } else {
                                Permission::OrdinaryCredentials
                            }
                        );
                        let u = p.after.authority();
                        assert_eq!(u.profile, effective);
                        assert_eq!(
                            u.state,
                            if effective == Profile::Raw {
                                State::SealedRaw
                            } else {
                                State::ReadyFs
                            }
                        );
                        assert_eq!(u.epoch, 0);
                        assert!(u.op.is_empty() && u.node.is_empty() && u.target_nonce.is_empty());
                        p.after.validate().unwrap();
                        assert_no_nonfresh_initialization(&p.after);
                        let retry = m::prepare_use(&p.after, &p.after, "n1", requested).unwrap();
                        assert!(!retry.changed && retry.permission == Permission::None);
                        assert_eq!(retry.after, p.after);
                        let conflict = if effective == Profile::Raw {
                            Profile::Ext4
                        } else {
                            Profile::Raw
                        };
                        assert!(m::prepare_use(&p.after, &p.after, "n1", conflict).is_err());
                        assert!(m::ordinary_use(&p.after, &p.after, "n2", conflict).is_err());
                    }
                }
            }
        }
    }
    for desired in [Profile::Unknown, Profile::Raw] {
        for state in [
            State::FreshFs,
            State::Reserved,
            State::Started,
            State::ReadyFs,
        ] {
            let mut s = vectors::snapshot(state);
            s.create_profile = desired;
            assert!(
                s.validate().is_err(),
                "{desired:?} {state:?} positive initialization"
            );
        }
    }
}

#[test]
fn prepare_same_target_preserves_epoch_and_ordinary_attach_still_advances() {
    for state in [
        State::Unknown,
        State::SealedRaw,
        State::FreshFs,
        State::Reserved,
        State::Started,
        State::ReadyFs,
    ] {
        for maximum in [false, true] {
            for profile in [Profile::Unknown, Profile::Raw, Profile::Ext4] {
                for node in ["n1", "n2"] {
                    let mut s = vectors::snapshot(state);
                    if state == State::Unknown {
                        s.create_profile = Profile::Ext4;
                    }
                    if maximum {
                        s.epoch = u64::MAX;
                        if matches!(state, State::Reserved | State::Started) {
                            s.authority.as_mut().unwrap().epoch = u64::MAX;
                        }
                    }
                    let before = s.clone();
                    let requested = if profile == Profile::Unknown {
                        Profile::Raw
                    } else {
                        profile
                    };
                    let compatible = (state == State::Unknown
                        || s.authority().profile == requested)
                        && (!matches!(state, State::Reserved | State::Started) || node == s.target);
                    let ok = compatible && (!maximum || node == s.target);
                    let result = m::prepare_use(&s, &s, node, profile);
                    assert_eq!(
                        result.is_ok(),
                        ok,
                        "{state:?} max{maximum} {profile:?} {node}: {result:?}"
                    );
                    assert_eq!(s, before);
                    if !ok {
                        continue;
                    }
                    let p = result.unwrap();
                    assert_eq!(p.permission, Permission::None);
                    assert_eq!(p.after.epoch, s.epoch + u64::from(node != s.target));
                    assert_eq!(p.after.target, node);
                    assert_eq!(p.after.create_profile, s.create_profile);
                    assert_eq!(p.changed, state == State::Unknown || node != s.target);
                    p.after.validate().unwrap();
                    if state != State::Unknown {
                        assert_eq!(p.after.authority, s.authority);
                    }
                    if node == s.target && state != State::Unknown {
                        assert_eq!(p.after, s);
                    }
                    if matches!(state, State::Unknown | State::SealedRaw | State::ReadyFs) {
                        let ordinary = m::ordinary_use(&s, &s, node, profile);
                        if maximum {
                            assert!(ordinary.is_err());
                        } else {
                            let ordinary = ordinary.unwrap();
                            assert_eq!(ordinary.after.epoch, s.epoch + 1);
                            assert_eq!(ordinary.permission, Permission::OrdinaryCredentials);
                        }
                    }
                }
            }
        }
    }
}

#[test]
fn nonfresh_seal_compares_complete_expected_snapshot() {
    let mut s = vectors::snapshot(State::Unknown);
    s.create_profile = Profile::Ext4;
    type SnapshotChange = (&'static str, fn(&mut m::Snapshot));
    let changes: [SnapshotChange; 11] = [
        ("desired", |e| e.create_profile = Profile::Raw),
        ("revision", |e| e.revision += 1),
        ("incarnation", |e| e.first_epoch -= 1),
        ("epoch", |e| e.epoch += 1),
        ("target", |e| e.target = "n2".into()),
        ("hold", |e| e.unheld = true),
        ("creating", |e| e.creating = true),
        ("deleting", |e| e.deleting = true),
        ("tombstone", |e| e.tombstoned = true),
        ("effective", |e| {
            let u = e.authority.as_mut().unwrap();
            u.profile = Profile::Raw;
            u.state = State::SealedRaw;
        }),
        ("history", |e| {
            e.authority.as_mut().unwrap().op = vectors::OP.into()
        }),
    ];
    for (name, change) in changes {
        let mut expected = s.clone();
        change(&mut expected);
        assert_eq!(
            m::ordinary_use(&s, &expected, "n1", Profile::Ext4),
            Err(m::Error::SnapshotChanged),
            "{name}"
        );
        assert_eq!(
            m::prepare_use(&s, &expected, "n1", Profile::Ext4),
            Err(m::Error::SnapshotChanged),
            "{name}"
        );
    }
}
