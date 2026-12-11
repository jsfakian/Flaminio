use flaminio_metaclient::pb::*;
use prost::Message;
fn wire<M: Message + Default + PartialEq + std::fmt::Debug>(message: M, expected: &[u8]) {
    assert_eq!(message.encode_to_vec(), expected);
    assert_eq!(M::decode(expected).unwrap(), message);
}

#[test]
fn additive_initialization_field_numbers_match_go_contract() {
    wire(
        CreateVolumeRequest {
            use_profile: 2,
            ..Default::default()
        },
        &[72, 2],
    );
    wire(
        Volume {
            use_profile: 2,
            initialization: Some(InitializationState::default()),
            ..Default::default()
        },
        &[72, 2, 82, 0],
    );
    wire(
        AttachRequest {
            use_profile: 2,
            target_nonce: vec![7],
            ..Default::default()
        },
        &[40, 2, 50, 1, 7],
    );
    wire(
        AttachResponse {
            target_handoff: vec![7],
            ..Default::default()
        },
        &[26, 1, 7],
    );
    wire(
        InitializationState {
            state: 3,
            operation: "o".into(),
            node: "n".into(),
            epoch: 300,
            first_epoch: 10,
            effective_profile: 2,
        },
        &[8, 3, 18, 1, b'o', 26, 1, b'n', 32, 172, 2, 40, 10, 48, 2],
    );
    wire(
        PrepareVolumeUseRequest {
            volume: "v".into(),
            node: "n".into(),
            first_epoch: 10,
            profile: 2,
        },
        &[10, 1, b'v', 18, 1, b'n', 24, 10, 32, 2],
    );
    wire(
        VolumeResponse {
            volume: Some(Volume::default()),
        },
        &[10, 0],
    );
    wire(
        InitializationRequest {
            volume: "v".into(),
            first_epoch: 10,
            operation: "o".into(),
            node: "n".into(),
            expected_epoch: 300,
            target_nonce: vec![7],
        },
        &[
            10, 1, b'v', 16, 10, 26, 1, b'o', 34, 1, b'n', 40, 172, 2, 50, 1, 7,
        ],
    );
    wire(
        InitializationResponse {
            volume: Some(Volume::default()),
            operation: "o".into(),
            epoch: 300,
            credentials: Some(InitializationCredentials::default()),
        },
        &[10, 0, 18, 1, b'o', 24, 172, 2, 34, 0],
    );
    wire(
        InitializationCredentials {
            replica_token: vec![1],
            initializer_ticket: vec![2],
            target_handoff: vec![3],
        },
        &[10, 1, 1, 18, 1, 2, 26, 1, 3],
    );
}

#[test]
fn additive_defaults_never_invent_authority() {
    assert_eq!(
        [
            UseProfile::Unknown as i32,
            UseProfile::Raw as i32,
            UseProfile::Ext4 as i32
        ],
        [0, 1, 2]
    );
    assert_eq!(
        [
            InitializationPhase::Unknown as i32,
            InitializationPhase::SealedRaw as i32,
            InitializationPhase::FreshFs as i32,
            InitializationPhase::Reserved as i32,
            InitializationPhase::Started as i32,
            InitializationPhase::ReadyFs as i32
        ],
        [0, 1, 2, 3, 4, 5]
    );
    assert_eq!(CreateVolumeRequest::default().use_profile, 0);
    assert_eq!(AttachRequest::default().use_profile, 0);
    let volume = Volume::default();
    assert_eq!(volume.use_profile, 0);
    assert!(volume.initialization.is_none());
    let state = InitializationState::default();
    assert_eq!((state.state, state.effective_profile), (0, 0));
    assert!(InitializationResponse::default().credentials.is_none());
    assert!(VolumeResponse::default().volume.is_none());
    // Unknown wire enum values must survive transport for later explicit admission refusal.
    let decoded = Volume::decode(&[72, 99][..]).unwrap();
    assert_eq!(decoded.use_profile, 99);
}
