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
