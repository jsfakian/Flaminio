//! Same schedules as the independent model, through actual mTLS Attach CAS, both signatures,
//! the daemon's socket handler and Engine. Only device publication/completion is a fake sink.
use super::*;
use std::collections::HashMap;

struct BridgeNode {
    node: Arc<Node<MemDevice>>,
    inputs: Mutex<mpsc::Receiver<Input>>,
    clock: Arc<Clock>,
}

impl BridgeNode {
    /// One step of an I/O wait. A new volume serves I/O once a periodic metadata refresh (2 s on
    /// this clock) shows every initial copy earned, so the clock must move.
    fn wait_step(&self) {
        self.clock.ns.fetch_add(5_000_000, Ordering::SeqCst);
        thread::sleep(Duration::from_millis(1));
    }
}
use crate::test_support::{Clock, signer, token_key};
use flaminio_format::{layout::LayoutParams, mkfs::FormatOptions};
use flaminio_metaclient::{Config, MetaClient};
use flaminio_net::tls::Files;
use flaminio_node::clock::{ClockDomain, ClockQualification};
use flaminio_node::engine::{Engine, EngineConfig};
use flaminio_node::net::{self, NetConfig, ServerSide};
use flaminio_node::replica::ReplicaService;
use flaminio_repl::sim::process_handoff::{Actor, Step, nonce_bytes, parse_schedules};
use flaminio_repl::types::Timing;
use flaminio_store::MemDevice;
use std::io::{BufRead, BufReader, Write};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::process::Command;

use crate::test_support::b64;
fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}
fn rawurl(bytes: &[u8]) -> String {
    b64(bytes)
        .trim_end_matches('=')
        .replace('+', "-")
        .replace('/', "_")
}
/// The store UUID the fixture places a node's replicas on (clock-handoff-interop/main.go).
fn store_id(node: &str) -> [u8; 16] {
    let name = format!("flaminio-test-store:{node}");
    ring::digest::digest(&ring::digest::SHA256, name.as_bytes()).as_ref()[..16]
        .try_into()
        .unwrap()
}
fn make_engine(
    dir: &Path,
    node: &str,
    nonce: [u8; 32],
    image: Option<MemDevice>,
) -> (Arc<BridgeNode>, Arc<Clock>) {
    let clock = Arc::new(Clock::default());
    let domain = Arc::new(
        ClockDomain::new(clock.clone(), ClockQualification::new(1, 1, 1000).unwrap()).unwrap(),
    );
    let device = image.unwrap_or_else(|| {
        let d = MemDevice::new(256 << 20);
        Store::format(
            &d,
            &FormatOptions {
                disk_uuid: Uuid(store_id(node)),
                cluster_uuid: Uuid::NIL,
                format_nonce: 1,
                created_unix_secs: 0,
                layout: LayoutParams {
                    journal_size: Some(16 << 20),
                    ..Default::default()
                },
                label: String::new(),
            },
        )
        .unwrap();
        d
    });
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap().to_string();
    let (tx, rx) = mpsc::channel();
    let sink = Mutex::new(tx.clone());
    let files = Files {
        cert: dir.join(format!("{node}.crt")),
        key: dir.join(format!("{node}.key")),
        ca: dir.join("ca.crt"),
    };
    let net = net::spawn(
        NetConfig {
            clock: domain.clone(),
            trust_domain: "lab".into(),
            local_node: node.into(),
            opened_store: store_id(node),
            store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
            server: Some(ServerSide {
                listener,
                tls: files.identity_server_config().unwrap(),
                token_key: token_key(),
            }),
            client: Some(files.identity_client_config().unwrap()),
        },
        Arc::new(move |e| {
            let _ = sink.lock().unwrap().send(Input::Net(e));
        }),
    )
    .unwrap();
    let meta_sink = Mutex::new(tx.clone());
    let mut observer = domain.observer();
    let read = |name: &str| std::fs::read_to_string(dir.join(name)).unwrap();
    let meta = MetaClient::spawn_guarded(
        Config {
            endpoints: vec![read("addr").trim().into()],
            tls: files.pair().unwrap().client_config(&[b"h2"]).unwrap(),
            trust_domain: "lab".into(),
            timeout: Duration::from_millis(500),
        },
        move |id, answer| {
            let _ = meta_sink.lock().unwrap().send(Input::Meta { id, answer });
        },
        move || {
            let Ok(sample) = observer.sample() else {
                return false;
            };
            observer.domain().admit(sample).is_ok()
        },
    )
    .unwrap();
    let engine = Engine::new(
        EngineConfig {
            node: node.into(),
            address,
            timing: Timing::default(),
            max_io: 64,
            heartbeat: None,
            max_maintenance: 0,
            latency: None,
        },
        ReplicaService::new(Store::open(device, StoreConfig::default()).unwrap()),
        net,
        Box::new(meta),
        domain,
        nonce,
    )
    .unwrap();
    let eventfd = Arc::new(EventFd::new().unwrap());
    let wake: Arc<dyn Fn() + Send + Sync> = {
        let fd = eventfd.clone();
        Arc::new(move || fd.signal())
    };
    let runtime = Runtime::new(
        engine.clock_domain().clone(),
        tx,
        wake,
        "01234567-89ab-cdef-0123-456789abcdef".into(),
        1,
        node.into(),
        8,
        Default::default(),
        0,
    );
    let core = Arc::new(Node::new(engine, runtime.clone(), eventfd));
    let access = core.clone() as Arc<dyn crate::runtime::EngineAccess>;
    runtime.access.set(Arc::downgrade(&access)).ok().unwrap();
    let bridge = Arc::new(BridgeNode {
        node: core,
        inputs: Mutex::new(rx),
        clock: clock.clone(),
    });
    // The engine registers the store it opened. Until it learns that store's lifetime, it
    // refuses every session.
    let deadline = Instant::now() + Duration::from_secs(5);
    let registered = |b: &BridgeNode| b.node.core.lock().unwrap().service().store_generation() != 0;
    while !registered(&bridge) {
        assert!(Instant::now() < deadline, "{node} never registered");
        let _ = pump(&bridge);
        thread::sleep(Duration::from_millis(1));
    }
    (bridge, clock)
}

fn pump(node: &BridgeNode) -> Vec<Output> {
    let mut e = node.node.core.lock().unwrap();
    while let Ok(i) = node.inputs.lock().unwrap().try_recv() {
        e.handle(i);
    }
    e.turn();
    let mut out = e.take_output();
    drop(e);
    for output in &out {
        if let Output::MarkEpoch {
            volume,
            generation,
            epoch,
        } = output
        {
            // Private fake durability/device sink; no real target is published.
            node.node
                .runtime
                .registry
                .lock()
                .unwrap()
                .marks
                .insert(volume.clone(), *epoch);
            node.node.core.lock().unwrap().handle(Input::Marked {
                volume: volume.clone(),
                generation: *generation,
            });
        }
    }
    out.extend(node.node.core.lock().unwrap().take_output());
    out
}
fn socket_command(
    line: &str,
    node: &Arc<BridgeNode>,
    peer: &Arc<BridgeNode>,
    nonce: [u8; 32],
) -> String {
    socket_command_reply(line, node, peer, nonce, true)
}
fn socket_command_reply(
    line: &str,
    node: &Arc<BridgeNode>,
    peer: &Arc<BridgeNode>,
    nonce: [u8; 32],
    observe_reply: bool,
) -> String {
    let (mut client, server) = UnixStream::pair().unwrap();
    client
        .set_read_timeout(Some(Duration::from_secs(3)))
        .unwrap();
    let (ctl, requests) = mpsc::channel();
    let clock = crate::control::ClockControl {
        domain: node.node.core.lock().unwrap().clock_domain().clone(),
        nonce,
        key: token_key(),
    };
    let runtime = node.node.runtime.clone();
    let worker = thread::spawn(move || crate::control::serve(server, &ctl, &runtime, &clock));
    writeln!(client, "{line}").unwrap();
    let mut pending = None;
    for _ in 0..1000 {
        if let Ok(Control::Attach {
            mut reservation,
            reply,
            ..
        }) = requests.try_recv()
        {
            reservation.begun = true;
            let entry = reservation.entry.clone();
            node.node
                .core
                .lock()
                .unwrap()
                .handle(if entry.authority.operation().is_none() {
                    Input::Attach {
                        kind: flaminio_node::engine::Kind::Client,
                        generation: entry.generation,
                        volume: entry.volume.clone(),
                        proof: entry.proof.clone(),
                    }
                } else {
                    Input::AttachOperation {
                        generation: entry.generation,
                        volume: entry.volume.clone(),
                        proof: entry.proof.clone(),
                        authority: entry.authority.clone(),
                    }
                });
            pending = Some((entry, reply));
        }
        let _ = pump(peer);
        for output in pump(node) {
            match output {
                Output::Attached { volume, .. } => {
                    let (entry, reply) = pending
                        .take()
                        .expect("attach output without socket request");
                    assert_eq!(entry.volume, volume);
                    entry.data.lock().unwrap().id = Some(83);
                    // Fake device sink only; authorization and publication use production Node.
                    let held = devices::HeldDevice {
                        _file: std::fs::File::open("/dev/null").unwrap(),
                        rdev: devices::Rdev {
                            major: 259,
                            minor: 83,
                        },
                        diskseq: 83,
                    };
                    node.node.running(&entry, held, true).unwrap().consume();
                    reply.send("ok /dev/ublkb83".into()).unwrap();
                }
                Output::AttachFailed { why, .. } => {
                    if let Some((entry, reply)) = pending.take() {
                        node.node.runtime.remove(&entry);
                        reply
                            .send(format!("error: {}: {why}", entry.volume))
                            .unwrap();
                    }
                }
                _ => {}
            }
        }
        if worker.is_finished() {
            break;
        }
        thread::sleep(Duration::from_millis(1));
    }
    if !observe_reply {
        // The committed reply is deliberately never consumed by this client.
        worker.join().unwrap();
        return String::new();
    }
    let mut answer = String::new();
    BufReader::new(&mut client).read_line(&mut answer).unwrap();
    worker.join().unwrap();
    answer.trim().into()
}
fn reconciled_io(node: &BridgeNode, peer: &BridgeNode, volume: &str, previously_written: bool) {
    let generation = node
        .node
        .core
        .lock()
        .unwrap()
        .attachment_generation(volume)
        .unwrap();
    node.node.core.lock().unwrap().handle(Input::Io {
        generation,
        volume: volume.into(),
        op: 9001,
        io: Io::Read {
            offset: 0,
            len: 4096,
        },
    });
    let mut read = false;
    for _ in 0..2000 {
        let _ = pump(peer);
        for output in pump(node) {
            if let Output::Done {
                generation: _,
                op: 9001,
                result,
                permit,
            } = output
            {
                let bytes = result.unwrap().unwrap();
                assert_eq!(bytes, vec![if previously_written { 0x55 } else { 0 }; 4096]);
                permit.expect("read needs final permit").consume();
                read = true;
            }
        }
        if read {
            break;
        }
        node.wait_step();
    }
    assert!(
        read,
        "ordinary full-ISR fencing/reconciliation never served read"
    );
    let generation = node
        .node
        .core
        .lock()
        .unwrap()
        .attachment_generation(volume)
        .unwrap();
    node.node.core.lock().unwrap().handle(Input::Io {
        generation,
        volume: volume.into(),
        op: 9002,
        io: Io::Write {
            offset: 0,
            data: vec![0x55; 4096].into(),
        },
    });
    let mut written = false;
    for _ in 0..2000 {
        let _ = pump(peer);
        for output in pump(node) {
            if let Output::Done {
                generation: _,
                op: 9002,
                result,
                permit,
            } = output
            {
                assert!(result.is_ok());
                permit.expect("durable write needs permit").consume();
                written = true;
            }
        }
        if written {
            break;
        }
        node.wait_step();
    }
    assert!(written, "write never became durable on ISR");
}

#[test]
#[ignore = "production mTLS/CAS fixture: scripts/dev/clock-handoff-interop.sh"]
fn native_handoff_fixture() {
    let dir = std::path::PathBuf::from(std::env::var("FLAMINIO_CLOCK_INTEROP_DIR").unwrap());
    let address = std::fs::read_to_string(dir.join("addr")).unwrap();
    let file = parse_schedules(include_str!(
        "../../../../../meta/testdata/lease-clock-handoff.json"
    ))
    .unwrap();
    let expected_steps: usize = file.schedules.iter().map(|s| s.steps.len()).sum();
    let mut executed = 0;
    for schedule in file.schedules {
        let volume = format!("clock-{}", schedule.name);
        let mut nonce = nonce_bytes(1);
        let (mut node, mut clock) = make_engine(&dir, "fl-a", nonce, None);
        let (peer, _) = make_engine(&dir, "fl-b", [83; 32], None);
        let mut slots: HashMap<String, (Vec<u8>, Vec<u8>)> = HashMap::new();
        let mut previously_written = false;
        for step in schedule.steps {
            executed += 1;
            match step {
                Step::Challenge { nonce: n } => {
                    nonce = nonce_bytes(n);
                    drop(node);
                    (node, clock) = make_engine(&dir, "fl-a", nonce, None);
                    assert_eq!(
                        socket_command("attach-challenge", &node, &peer, nonce),
                        format!("ok {}", hex(&nonce))
                    );
                }
                Step::Restart { nonce: n } => {
                    let image = node.node.core.lock().unwrap().device().crash(0);
                    drop(node);
                    nonce = nonce_bytes(n);
                    (node, clock) = make_engine(&dir, "fl-a", nonce, Some(image));
                }
                Step::ClockFault => {
                    clock.failed.store(true, Ordering::SeqCst);
                    let _ = pump(&node);
                    assert!(
                        !node
                            .node
                            .core
                            .lock()
                            .unwrap()
                            .clock_domain()
                            .status()
                            .is_healthy()
                    );
                    let status: serde_json::Value =
                        serde_json::from_str(&socket_command("clock-status", &node, &peer, nonce))
                            .unwrap();
                    assert_eq!(status["state"], "quarantined");
                    assert_eq!(status["generation"], 1);
                    assert_eq!(status["reason"], "sample_failed");
                    assert!(
                        socket_command("attach-challenge", &node, &peer, nonce)
                            .contains("operator restart required")
                    );
                    assert!(
                        socket_command(&format!("delete {volume}"), &node, &peer, nonce)
                            .contains("operator restart required")
                    );
                    assert!(socket_command("status", &node, &peer, nonce).starts_with("ok "));
                }
                Step::MetadataAvailable { available } => {
                    std::fs::write(dir.join("available"), if available { "1" } else { "0" })
                        .unwrap()
                }
                Step::AuthorizedAttach {
                    actor,
                    only_if_target,
                    unless_target,
                    nonce: n,
                    slot,
                    expect_issued,
                    expect_epoch,
                    expect_target,
                    expect_mutation,
                } => {
                    let actor = match actor {
                        Actor::Admin => "admin",
                        Actor::OwnAgent => "own_agent",
                        Actor::OtherAgent => "other_agent",
                        Actor::Io => "io",
                        Actor::Node => "node",
                        Actor::Reader => "reader",
                        Actor::Anonymous => "anonymous",
                    };
                    let before: serde_json::Value =
                        serde_json::from_slice(&std::fs::read(dir.join("state.json")).unwrap())
                            .unwrap();
                    let request = serde_json::json!({"volume":volume,"node":"fl-a","only_if_target":only_if_target,"unless_target":unless_target,"target_nonce":b64(&nonce_bytes(n))});
                    let out = Command::new(dir.join("fixture"))
                        .args([
                            "--dir",
                            dir.to_str().unwrap(),
                            "--addr",
                            address.trim(),
                            "--actor",
                            actor,
                            "--call",
                            &request.to_string(),
                        ])
                        .output()
                        .unwrap();
                    assert_eq!(
                        out.status.success(),
                        expect_issued,
                        "{} actor{actor}: {}",
                        schedule.name,
                        String::from_utf8_lossy(&out.stderr)
                    );
                    if expect_issued {
                        let v: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
                        let token =
                            crate::node::base64_decode(v["token"].as_str().unwrap()).unwrap();
                        let handoff =
                            crate::node::base64_decode(v["targetHandoff"].as_str().unwrap())
                                .unwrap();
                        assert_eq!(handoff.len(), 134);
                        assert!(
                            token_key()
                                .verify_handoff(
                                    &token,
                                    &handoff,
                                    &nonce_bytes(n),
                                    flaminio_net::handoff::Purpose::Normal
                                )
                                .is_ok()
                        );
                        slots.insert(slot, (token, handoff));
                    }
                    let after: serde_json::Value =
                        serde_json::from_slice(&std::fs::read(dir.join("state.json")).unwrap())
                            .unwrap();
                    assert_eq!(after[&volume]["epoch"].as_u64(), Some(expect_epoch));
                    assert_eq!(
                        after[&volume]["target"],
                        if expect_target == 0 { "fl-a" } else { "fl-b" }
                    );
                    assert_eq!(before[&volume] != after[&volume], expect_mutation);
                }
                Step::TargetStart {
                    slot,
                    expect_started,
                } => {
                    let (token, handoff) = slots.get(&slot).unwrap();
                    let before = node
                        .node
                        .core
                        .lock()
                        .unwrap()
                        .service()
                        .store()
                        .stats()
                        .chunks;
                    let answer = socket_command(
                        &format!("attach {volume} {} {} 1000", b64(token), rawurl(handoff)),
                        &node,
                        &peer,
                        nonce,
                    );
                    assert_eq!(
                        answer.starts_with("ok /dev/ublkb83"),
                        expect_started,
                        "{}: {answer}",
                        schedule.name
                    );
                    if !expect_started {
                        assert_eq!(
                            node.node
                                .core
                                .lock()
                                .unwrap()
                                .service()
                                .store()
                                .stats()
                                .chunks,
                            before
                        );
                    } else {
                        reconciled_io(&node, &peer, &volume, previously_written);
                        previously_written = true;
                    }
                    if !schedule.local_replica {
                        assert!(
                            node.node
                                .core
                                .lock()
                                .unwrap()
                                .service()
                                .store()
                                .chunks()
                                .is_empty()
                        );
                    }
                }
                Step::StopTarget => {
                    let entry = node
                        .node
                        .runtime
                        .registry
                        .lock()
                        .unwrap()
                        .entries
                        .get(&volume)
                        .cloned()
                        .unwrap();
                    node.node.core.lock().unwrap().handle(Input::Detach {
                        generation: entry.generation,
                        volume: volume.clone(),
                    });
                    node.node.runtime.remove(&entry);
                }
                Step::TamperCapability { slot, field, value } => {
                    let (token, _) = slots.get_mut(&slot).unwrap();
                    let mut claims = token_key().verify(token).unwrap();
                    match field.as_str() {
                        "volume" => claims.volume = format!("clock-other{value}"),
                        "node" => claims.node = "fl-b".into(),
                        "epoch" => claims.epoch = value,
                        "incarnation" => claims.first_epoch = value,
                        _ => panic!("unknown fixture field"),
                    };
                    let (t, _) = crate::test_support::credentials(
                        &claims.volume,
                        &claims.node,
                        claims.epoch,
                        claims.first_epoch,
                        &nonce,
                    );
                    *token = t;
                }
                Step::TamperProof { slot, field, value } => {
                    let (_, handoff) = slots.get_mut(&slot).unwrap();
                    match field.as_str() {
                        "signature" => {
                            handoff[133] ^= 1;
                            continue;
                        }
                        "nonce" => handoff[6..38].copy_from_slice(&nonce_bytes(value)),
                        "purpose" => handoff[5] = value as u8,
                        "digest" => handoff[38] ^= 1,
                        _ => panic!("unknown fixture field"),
                    };
                    let signature = signer().sign(&handoff[..70]);
                    handoff[70..].copy_from_slice(signature.as_ref());
                }
            }
        }
        std::fs::write(dir.join("available"), "1").unwrap();
    }
    // The actual administrator CLI places its nonce flag before attach, and retains the
    // exact new proof while a live older lifetime retires by normal metadata deposition.
    let volume = "clock-same_epoch_issuance_before_any_start";
    let nonce = nonce_bytes(303);
    let (node, clock) = make_engine(&dir, "fl-a", nonce, None);
    let (peer, peer_clock) = make_engine(&dir, "fl-b", [83; 32], None);
    let issue = || {
        let output = Command::new(dir.join("flaminio-meta"))
            .args([
                "--server",
                address.trim(),
                "--cert",
                dir.join("own_agent.crt").to_str().unwrap(),
                "--key",
                dir.join("own_agent.key").to_str().unwrap(),
                "--ca",
                dir.join("ca.crt").to_str().unwrap(),
                "--target-nonce",
                &hex(&nonce),
                "attach",
                volume,
                "fl-a",
                "only-if-target",
            ])
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let value: serde_json::Value = serde_json::from_slice(&output.stdout).unwrap();
        (
            crate::node::base64_decode(value["token"].as_str().unwrap()).unwrap(),
            crate::node::base64_decode(value["targetHandoff"].as_str().unwrap()).unwrap(),
        )
    };
    let (first_token, first_handoff) = issue();
    assert!(
        socket_command(
            &format!(
                "attach {volume} {} {} 1000",
                b64(&first_token),
                rawurl(&first_handoff)
            ),
            &node,
            &peer,
            nonce
        )
        .starts_with("ok ")
    );
    reconciled_io(&node, &peer, volume, false);
    std::fs::write(dir.join("available"), "0").unwrap();
    reconciled_io(&node, &peer, volume, true);
    std::fs::write(dir.join("available"), "1").unwrap();
    let (retained_token, retained_handoff) = issue();
    let retained_command = format!(
        "attach {volume} {} {} 1000",
        b64(&retained_token),
        rawurl(&retained_handoff)
    );
    assert!(socket_command(&retained_command, &node, &peer, nonce).contains("is running here"));
    // A busy response cannot return/adopt the older device for a newer epoch.
    assert_eq!(
        node.node
            .runtime
            .registry
            .lock()
            .unwrap()
            .entries
            .get(volume)
            .unwrap()
            .proof
            .capability(),
        first_token
    );
    clock.ns.fetch_add(3_000_000_000, Ordering::SeqCst);
    peer_clock.ns.fetch_add(3_000_000_000, Ordering::SeqCst);
    let mut deposed = false;
    for _ in 0..1000 {
        let _ = pump(&peer);
        for output in pump(&node) {
            if matches!(output, Output::Deposed { .. }) {
                deposed = true;
            }
        }
        if deposed {
            break;
        }
        thread::sleep(Duration::from_millis(1));
    }
    assert!(deposed, "higher metadata epoch did not depose old target");
    let entry = node
        .node
        .runtime
        .registry
        .lock()
        .unwrap()
        .entries
        .get(volume)
        .cloned()
        .unwrap();
    node.node.device_ended(&entry, true);
    node.node.runtime.remove(&entry); // fake device stop/drain sink
    assert!(socket_command(&retained_command, &node, &peer, nonce).starts_with("ok "));
    let before = std::fs::read(dir.join("state.json")).unwrap();
    let refused = Command::new(dir.join("flaminio-meta"))
        .args([
            "--target-nonce",
            &"A".repeat(64),
            "attach",
            volume,
            "fl-a",
            "only-if-target",
        ])
        .output()
        .unwrap();
    assert!(!refused.status.success());
    assert_eq!(std::fs::read(dir.join("state.json")).unwrap(), before);
    assert_eq!(
        executed, expected_steps,
        "every fixture action must execute"
    );
    eprintln!("native handoff replay: {executed} steps, real mTLS/CAS/FLCT/FLCH/control/Engine");
}

async fn bounded_closure<F: std::future::Future>(future: F) -> F::Output {
    futures_lite::future::or(future, async {
        smol::Timer::after(Duration::from_secs(2)).await;
        panic!("quarantine did not close the live network session");
    })
    .await
}

fn initialization_rpc(
    dir: &Path,
    actor: &str,
    rpc: &str,
    request: serde_json::Value,
) -> Result<serde_json::Value, String> {
    let address = std::fs::read_to_string(dir.join("addr")).unwrap();
    let out = Command::new(dir.join("fixture"))
        .args([
            "--dir",
            dir.to_str().unwrap(),
            "--addr",
            address.trim(),
            "--actor",
            actor,
            "--rpc",
            rpc,
            "--call",
            &request.to_string(),
        ])
        .output()
        .unwrap();
    if !out.status.success() {
        return Err(String::from_utf8_lossy(&out.stderr).into_owned());
    }
    Ok(serde_json::from_slice(&out.stdout).unwrap())
}
fn rpc_epoch(value: &serde_json::Value) -> u64 {
    value
        .as_u64()
        .unwrap_or_else(|| value.as_str().unwrap().parse().unwrap())
}
fn initialization_command(volume: &str, operation: &str, response: &serde_json::Value) -> String {
    let c = &response["credentials"];
    let decode = |field: &str| crate::node::base64_decode(c[field].as_str().unwrap()).unwrap();
    format!(
        "attach-init {volume} {operation} {} {} {}",
        rawurl(&decode("initializerTicket")),
        rawurl(&decode("replicaToken")),
        rawurl(&decode("targetHandoff"))
    )
}
fn assert_no_ordinary_issuance(dir: &Path, volume: &str, expected_state: u64) {
    let events = std::fs::read_to_string(dir.join("issuance.jsonl")).unwrap();
    let events: Vec<serde_json::Value> = events
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .filter(|v: &serde_json::Value| v["volume"] == volume && v["state"] == expected_state)
        .collect();
    assert!(
        !events.is_empty(),
        "required actual service observation absent"
    );
    for event in events {
        assert_eq!(
            event["issued"], false,
            "ordinary issuance violated authoritative private state"
        );
    }
}
fn detach_private_fixture(
    node: &Arc<BridgeNode>,
    peer: &Arc<BridgeNode>,
    volume: &str,
    operation: &str,
    nonce: [u8; 32],
) {
    let status = socket_command(
        &format!("initialization-status {volume} {operation}"),
        node,
        peer,
        nonce,
    );
    let words: Vec<_> = status.split(' ').collect();
    assert_eq!(words.len(), 13);
    assert_eq!(words[5], "running");
    let tuple = format!(
        "{} {} {} {} {} {}",
        words[6], words[7], words[8], words[9], words[11], words[12]
    );
    let entry = node.node.runtime.registry.lock().unwrap().entries[volume].clone();
    node.node.core.lock().unwrap().handle(Input::Detach {
        volume: volume.into(),
        generation: entry.generation,
    });
    node.node.device_ended(&entry, true); // fake kernel completion; retains held cleanup identity
    assert!(
        socket_command(
            &format!("initialization-status {volume} {operation}"),
            node,
            peer,
            nonce
        )
        .contains(" stopping ")
    );
    assert_eq!(
        socket_command(
            &format!("detach-device {volume} {tuple}"),
            node,
            peer,
            nonce
        ),
        "ok detached"
    );
    assert_eq!(
        socket_command(
            &format!("detach-device {volume} {tuple}"),
            node,
            peer,
            nonce
        ),
        "ok absent"
    );
}

#[test]
#[ignore = "real mTLS/service/crypto/control/engine with injected clocks and fake device sink: make clock-interop"]
fn native_handoff_fixture_initialization_authority_and_operation_recovery() {
    use crate::test_support::{OP, OTHER_OP};
    let dir = std::path::PathBuf::from(std::env::var("FLAMINIO_CLOCK_INTEROP_DIR").unwrap());
    std::fs::write(dir.join("available"), "1").unwrap();
    let volume = "init-u4-complete";
    let nonce = [91; 32];
    let (node, _) = make_engine(&dir, "fl-a", nonce, None);
    let (peer, _) = make_engine(&dir, "fl-b", [92; 32], None);
    let normal = |volume: &str, node: &str, nonce: [u8; 32]| serde_json::json!({"volume":volume,"node":node,"only_if_target":true,"use_profile":2,"target_nonce":b64(&nonce)});
    // Issuance is observed at the actual service boundary before any Rust engine gate.
    assert!(
        initialization_rpc(&dir, "own_agent", "attach", normal(volume, "fl-a", nonce)).is_err()
    );
    assert_no_ordinary_issuance(&dir, volume, 2);
    let prepare = initialization_rpc(
        &dir,
        "admin",
        "prepare",
        serde_json::json!({"volume":volume,"node":"fl-a","first_epoch":1,"profile":2}),
    )
    .unwrap();
    let mut request = serde_json::json!({"volume":volume,"node":"fl-a","first_epoch":1,"operation":OP,"expected_epoch":rpc_epoch(&prepare["volume"]["epoch"]),"target_nonce":b64(&nonce)});
    let reserve = initialization_rpc(&dir, "own_agent", "reserve", request.clone()).unwrap();
    let epoch = rpc_epoch(&reserve["epoch"]);
    request["expected_epoch"] = epoch.into();
    let command = initialization_command(volume, OP, &reserve);
    assert!(initialization_rpc(&dir, "other_agent", "reserve", request.clone()).is_err());
    assert!(initialization_rpc(&dir, "io", "reserve", request.clone()).is_err());
    assert!(
        initialization_rpc(&dir, "own_agent", "attach", normal(volume, "fl-a", nonce)).is_err()
    );
    assert_no_ordinary_issuance(&dir, volume, 3);
    assert_eq!(
        socket_command(
            &format!("initialization-status {volume} {OP}"),
            &node,
            &peer,
            nonce
        ),
        "ok none"
    );
    // Both successful attach and status replies can be lost. Their absence cannot change authority.
    socket_command_reply(&command, &node, &peer, nonce, false);
    socket_command_reply(
        &format!("initialization-status {volume} {OP}"),
        &node,
        &peer,
        nonce,
        false,
    );
    let bound = socket_command(
        &format!("initialization-status {volume} {OP}"),
        &node,
        &peer,
        nonce,
    );
    assert!(bound.starts_with(&format!("ok bound {OP} {epoch} {volume} running ")));
    assert_eq!(bound.split(' ').count(), 13);
    let entry = node.node.runtime.registry.lock().unwrap().entries[volume].clone();
    let generation = entry.generation;
    let marks = node.node.runtime.registry.lock().unwrap().marks.clone();
    let issued_at = entry.proof.claims().issued_at;
    // Recover through the actual issuer after attach. Bounded RPC polling crosses its Unix
    // second boundary without a clock hook or delay; each FLCH must bind its own new FLCT.
    let deadline = Instant::now() + Duration::from_secs(3);
    let recovered = loop {
        let recovered = initialization_rpc(&dir, "own_agent", "reserve", request.clone()).unwrap();
        assert_eq!(rpc_epoch(&recovered["epoch"]), epoch);
        assert_eq!(recovered["operation"], OP);
        let c = &recovered["credentials"];
        let token = crate::node::base64_decode(c["replicaToken"].as_str().unwrap()).unwrap();
        let handoff = crate::node::base64_decode(c["targetHandoff"].as_str().unwrap()).unwrap();
        let proof = token_key()
            .verify_handoff(
                &token,
                &handoff,
                &nonce,
                flaminio_net::handoff::Purpose::Initialization,
            )
            .unwrap();
        assert_eq!(proof.claims().epoch, epoch);
        assert_eq!(proof.claims().first_epoch, 1);
        assert_eq!(proof.claims().volume, volume);
        assert_eq!(proof.claims().node, "fl-a");
        if proof.claims().issued_at != issued_at {
            break recovered;
        }
        assert!(
            Instant::now() < deadline,
            "Reserve did not refresh the signed issue time within the bound"
        );
    };
    let command = initialization_command(volume, OP, &recovered);
    assert_eq!(
        socket_command(&command, &node, &peer, nonce),
        "ok /dev/ublkb83"
    );
    assert_eq!(
        node.node.runtime.registry.lock().unwrap().entries[volume].generation,
        generation
    );
    assert!(Arc::ptr_eq(
        &entry,
        &node.node.runtime.registry.lock().unwrap().entries[volume]
    ));
    assert_eq!(node.node.runtime.registry.lock().unwrap().marks, marks);
    assert_eq!(entry.proof.claims().issued_at, issued_at);
    assert_eq!(
        socket_command(
            &format!("initialization-status {volume} {OP}"),
            &node,
            &peer,
            nonce
        ),
        bound
    );
    assert!(
        socket_command(
            &format!("initialization-status {volume} {OTHER_OP}"),
            &node,
            &peer,
            nonce
        )
        .starts_with("error:")
    );
    assert!(
        socket_command(
            &format!("attachment-status {volume} {OP}"),
            &node,
            &peer,
            nonce
        )
        .starts_with("error:")
    );
    assert!(
        socket_command(&format!("device-info {volume}"), &node, &peer, nonce).starts_with("error:")
    );
    assert_eq!(socket_command("status", &node, &peer, nonce), "ok none");
    let started = initialization_rpc(&dir, "own_agent", "start", request.clone()).unwrap();
    assert!(started.get("credentials").is_none());
    assert!(initialization_rpc(&dir, "own_agent", "start", request.clone()).is_err());
    assert!(initialization_rpc(&dir, "own_agent", "reserve", request.clone()).is_err());
    assert!(
        initialization_rpc(&dir, "own_agent", "get", request.clone())
            .unwrap()
            .get("credentials")
            .is_none()
    );
    assert!(
        initialization_rpc(&dir, "own_agent", "attach", normal(volume, "fl-a", nonce)).is_err()
    );
    assert_no_ordinary_issuance(&dir, volume, 4); // mandatory BEFORE the independent engine check below
    assert_eq!(socket_command("status", &node, &peer, nonce), "ok none");
    assert!(
        node.node
            .core
            .lock()
            .unwrap()
            .service()
            .store()
            .chunks()
            .is_empty(),
        "no local replica fence may mask process binding"
    );
    let (bypass, _) = make_engine(&dir, "fl-a", nonce, None);
    let (token, handoff) = crate::test_support::credentials(volume, "fl-a", epoch, 1, &nonce);
    assert!(
        socket_command(
            &format!(
                "attach-operation {volume} {OTHER_OP} {} {}",
                rawurl(&token),
                rawurl(&handoff)
            ),
            &bypass,
            &peer,
            nonce
        )
        .starts_with("error:")
    );
    assert!(
        bypass
            .node
            .runtime
            .registry
            .lock()
            .unwrap()
            .marks
            .is_empty()
    );
    assert!(
        bypass
            .node
            .runtime
            .registry
            .lock()
            .unwrap()
            .entries
            .is_empty()
    );
    assert!(
        bypass
            .node
            .core
            .lock()
            .unwrap()
            .attachment_generation(volume)
            .is_none()
    );
    assert_eq!(socket_command("status", &bypass, &peer, nonce), "ok none");
    assert_eq!(
        socket_command(&command, &node, &peer, nonce),
        "ok /dev/ublkb83",
        "Started can recover only its existing exact live entry"
    );
    // Successful completion permission is a test input here; no formatting tool runs.
    let _lost_finish = initialization_rpc(&dir, "own_agent", "finish", request.clone()).unwrap();
    let get = initialization_rpc(&dir, "own_agent", "get", request.clone()).unwrap();
    assert_eq!(
        get["volume"]["initialization"]["state"],
        "INITIALIZATION_PHASE_READY_FS"
    );
    detach_private_fixture(&node, &peer, volume, OP, nonce);
    assert!(
        socket_command(&command, &node, &peer, nonce).starts_with("error:"),
        "consumed initializer epoch cannot create another session"
    );
    let attached =
        initialization_rpc(&dir, "own_agent", "attach", normal(volume, "fl-a", nonce)).unwrap();
    let normal_epoch = rpc_epoch(&attached["volume"]["epoch"]);
    assert!(normal_epoch > epoch);
    let normal_token = crate::node::base64_decode(attached["token"].as_str().unwrap()).unwrap();
    let normal_handoff =
        crate::node::base64_decode(attached["targetHandoff"].as_str().unwrap()).unwrap();
    assert_eq!(
        socket_command(
            &format!(
                "attach-operation {volume} {OTHER_OP} {} {}",
                rawurl(&normal_token),
                rawurl(&normal_handoff)
            ),
            &node,
            &peer,
            nonce
        ),
        "ok /dev/ublkb83"
    );
    assert!(
        socket_command(
            &format!("attachment-status {volume} {OTHER_OP}"),
            &node,
            &peer,
            nonce
        )
        .starts_with(&format!("ok bound {OTHER_OP} {normal_epoch} "))
    );
    // Move to B under a new epoch. ReadyFs retains initialization node A/epoch, which is historical.
    let moved=initialization_rpc(&dir,"admin","attach",serde_json::json!({"volume":volume,"node":"fl-b","use_profile":2,"target_nonce":b64(&[92;32])})).unwrap();
    assert!(rpc_epoch(&moved["volume"]["epoch"]) > normal_epoch);
    assert_eq!(moved["volume"]["initialization"]["node"], "fl-a");
    let token = crate::node::base64_decode(moved["token"].as_str().unwrap()).unwrap();
    let handoff = crate::node::base64_decode(moved["targetHandoff"].as_str().unwrap()).unwrap();
    assert_eq!(
        socket_command(
            &format!(
                "attach-operation {volume} {OTHER_OP} {} {}",
                rawurl(&token),
                rawurl(&handoff)
            ),
            &peer,
            &node,
            [92; 32]
        ),
        "ok /dev/ublkb83"
    );
    for (volume, start) in [
        ("init-u4-reserved-restart", false),
        ("init-u4-started-restart", true),
    ] {
        let nonce = [93; 32];
        let (old, _) = make_engine(&dir, "fl-a", nonce, None);
        let p = initialization_rpc(
            &dir,
            "admin",
            "prepare",
            serde_json::json!({"volume":volume,"node":"fl-a","first_epoch":1,"profile":2}),
        )
        .unwrap();
        let mut r = serde_json::json!({"volume":volume,"node":"fl-a","first_epoch":1,"operation":OP,"expected_epoch":rpc_epoch(&p["volume"]["epoch"]),"target_nonce":b64(&nonce)});
        let reserved = initialization_rpc(&dir, "own_agent", "reserve", r.clone()).unwrap();
        r["expected_epoch"] = rpc_epoch(&reserved["epoch"]).into();
        let command = initialization_command(volume, OP, &reserved);
        assert_eq!(
            socket_command(&command, &old, &peer, nonce),
            "ok /dev/ublkb83"
        );
        if start {
            initialization_rpc(&dir, "own_agent", "start", r.clone()).unwrap();
        }
        assert!(
            old.node
                .core
                .lock()
                .unwrap()
                .service()
                .store()
                .chunks()
                .is_empty()
        );
        let image = old.node.core.lock().unwrap().device().crash(0);
        drop(old);
        let (restarted, _) = make_engine(&dir, "fl-a", [94; 32], Some(image));
        assert!(socket_command(&command, &restarted, &peer, [94; 32]).starts_with("error:"));
        assert!(
            restarted
                .node
                .runtime
                .registry
                .lock()
                .unwrap()
                .entries
                .is_empty()
        );
        r["target_nonce"] = b64(&[94; 32]).into();
        assert!(initialization_rpc(&dir, "own_agent", "reserve", r.clone()).is_err());
        assert!(initialization_rpc(&dir, "own_agent", "get", r.clone()).is_err());
        r["target_nonce"] = "".into(); // Read-only recovery may omit nonce, never obtain credentials.
        assert!(
            initialization_rpc(&dir, "own_agent", "get", r)
                .unwrap()
                .get("credentials")
                .is_none()
        );
        assert_eq!(
            socket_command("status", &restarted, &peer, [94; 32]),
            "ok none"
        );
        assert!(
            restarted
                .node
                .runtime
                .registry
                .lock()
                .unwrap()
                .marks
                .is_empty()
        );
    }
    eprintln!(
        "U4 native initialization: actual mTLS/service/FLCT/FLCI/FLCH/control/engine; seeded use authority, injected clocks, MemDevice and fake device completion; no mkfs/mount/kernel/physical-host qualification"
    );
}
fn assert_closed(result: std::io::Result<usize>) {
    match result {
        Ok(0) => {}
        Err(e)
            if matches!(
                e.kind(),
                std::io::ErrorKind::ConnectionReset
                    | std::io::ErrorKind::ConnectionAborted
                    | std::io::ErrorKind::BrokenPipe
                    | std::io::ErrorKind::UnexpectedEof
                    | std::io::ErrorKind::NotConnected
            ) => {}
        other => panic!("expected EOF/reset, not a timeout or data: {other:?}"),
    }
}
fn assert_listener_closed(addr: std::net::SocketAddr) {
    let deadline = Instant::now() + Duration::from_secs(2);
    loop {
        match std::net::TcpStream::connect_timeout(&addr, Duration::from_millis(50)) {
            Err(e) if e.kind() == std::io::ErrorKind::ConnectionRefused => return,
            // Shutdown can race a connect already queued in the listener backlog.
            // These outcomes are not closure evidence; retry until refusal or the bound.
            Err(e)
                if matches!(
                    e.kind(),
                    std::io::ErrorKind::ConnectionReset
                        | std::io::ErrorKind::ConnectionAborted
                        | std::io::ErrorKind::TimedOut
                        | std::io::ErrorKind::WouldBlock
                ) => {}
            Err(e) => panic!("listener closure was not proven: {e}"),
            Ok(stream) => drop(stream),
        }
        assert!(
            Instant::now() < deadline,
            "quarantined listener still accepts connections"
        );
        thread::sleep(Duration::from_millis(1));
    }
}

#[test]
#[ignore = "isolated loopback fixture: scripts/dev/clock-handoff-interop.sh"]
fn native_handoff_fixture_cancels_idle_sessions_writers_and_metadata() {
    use flaminio_net::{frame::Frame, session};
    use flaminio_node::net::{NetCommand, NetEvent};
    use flaminio_node::replica::Reply;
    use futures_rustls::TlsConnector;
    use std::io::Read;
    let dir = std::path::PathBuf::from(std::env::var("FLAMINIO_CLOCK_INTEROP_DIR").unwrap());
    let files = |node: &str| Files {
        cert: dir.join(format!("{node}.crt")),
        key: dir.join(format!("{node}.key")),
        ca: dir.join("ca.crt"),
    };
    // A TCP peer stalled before TLS and an authenticated peer stalled before Hello both close.
    for authenticated in [false, true] {
        let clock = Arc::new(Clock::default());
        let domain = Arc::new(
            ClockDomain::new(clock, ClockQualification::new(1, 1, 1000).unwrap()).unwrap(),
        );
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let n = net::spawn(
            NetConfig {
                clock: domain.clone(),
                trust_domain: "lab".into(),
                local_node: "fl-b".into(),
                opened_store: [1; 16],
                store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
                server: Some(ServerSide {
                    listener,
                    tls: files("fl-b").identity_server_config().unwrap(),
                    token_key: token_key(),
                }),
                client: None,
            },
            Arc::new(|_| panic!("no Hello/session may be admitted")),
        )
        .unwrap();
        if authenticated {
            let mut stream = smol::block_on(async {
                TlsConnector::from(files("fl-a").identity_client_config().unwrap())
                    .connect(
                        addr.ip().into(),
                        smol::Async::<std::net::TcpStream>::connect(addr)
                            .await
                            .unwrap(),
                    )
                    .await
                    .unwrap()
            });
            domain.quarantine(flaminio_node::clock::ClockFault::SampleFailed);
            use futures_lite::io::AsyncReadExt;
            assert_closed(smol::block_on(bounded_closure(stream.read(&mut [0; 1]))));
        } else {
            let mut stream = std::net::TcpStream::connect(addr).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(1)))
                .unwrap();
            domain.quarantine(flaminio_node::clock::ClockFault::SampleFailed);
            assert_closed(stream.read(&mut [0; 1]));
        }
        assert_listener_closed(addr);
        drop(n);
    }
    // Both accepted writer queues and outgoing sessions are cancelled, including an idle TLS handshake.
    let clock = Arc::new(Clock::default());
    let domain =
        Arc::new(ClockDomain::new(clock, ClockQualification::new(1, 1, 1000).unwrap()).unwrap());
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap();
    let (tx, rx) = mpsc::channel();
    let n = net::spawn(
        NetConfig {
            clock: domain.clone(),
            trust_domain: "lab".into(),
            local_node: "fl-b".into(),
            opened_store: [1; 16],
            store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(1)),
            server: Some(ServerSide {
                listener,
                tls: files("fl-b").identity_server_config().unwrap(),
                token_key: token_key(),
            }),
            client: None,
        },
        Arc::new(move |e| {
            let _ = tx.send(e);
        }),
    )
    .unwrap();
    let (token, _) = crate::test_support::credentials("v", "fl-a", 5, 1, &[83; 32]);
    let hello = Frame::HelloIdentity {
        version: 4,
        profile: 0,
        mode: 0,
        req: 1,
        epoch: 5,
        session: 1,
        first_epoch: 1,
        volume: "v".into(),
        receiver_node: "fl-b".into(),
        expected_device_uuid: [1; 16],
        expected_store_generation: 1,
        token,
        size: 1 << 20,
        chunk_size: 1 << 20,
        chunks: vec![0],
    };
    let mut client = smol::block_on(async {
        session::connect_identity(
            smol::Async::<std::net::TcpStream>::connect(addr)
                .await
                .unwrap(),
            &TlsConnector::from(files("fl-a").identity_client_config().unwrap()),
            addr.ip(),
            "lab",
            "fl-b",
            &hello,
            || true,
        )
        .await
        .unwrap()
    });
    let replies = match rx.recv_timeout(Duration::from_secs(1)).unwrap() {
        NetEvent::Opened { replies, .. } => replies,
        _ => panic!("expected authenticated session"),
    };
    replies.try_send(Reply::Send(Frame::Ok { req: 1 })).unwrap();
    domain.quarantine(flaminio_node::clock::ClockFault::SampleFailed);
    let _ = replies.try_send(Reply::Send(Frame::Ok { req: 2 }));
    let mut received = 0;
    loop {
        match smol::block_on(bounded_closure(client.recv())) {
            Ok(frame) => {
                assert!(matches!(frame, Frame::Ok { req: 1 }));
                received += 1;
                assert!(received <= 1, "postfault writer admitted queued frame");
            }
            Err(session::SessionError::Io(e)) => {
                assert_closed(Err(e));
                break;
            }
            Err(e) => panic!("session did not close cleanly: {e}"),
        }
    }
    assert_listener_closed(addr);
    drop(n);
    let clock = Arc::new(Clock::default());
    let domain =
        Arc::new(ClockDomain::new(clock, ClockQualification::new(1, 1, 1000).unwrap()).unwrap());
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap();
    let n = net::spawn(
        NetConfig {
            clock: domain.clone(),
            trust_domain: "lab".into(),
            local_node: "fl-a".into(),
            opened_store: [1; 16],
            store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
            server: None,
            client: Some(files("fl-a").identity_client_config().unwrap()),
        },
        Arc::new(|_| {}),
    )
    .unwrap();
    let generation = domain.admit(domain.observer().sample().unwrap()).unwrap();
    n.send(NetCommand::Connect {
        generation,
        key: 1,
        addr,
        node: "fl-b".into(),
        hello: Box::new(hello),
    });
    let (mut raw, _) = listener.accept().unwrap();
    raw.set_read_timeout(Some(Duration::from_secs(1))).unwrap();
    domain.quarantine(flaminio_node::clock::ClockFault::SampleFailed);
    loop {
        match raw.read(&mut [0; 4096]) {
            Ok(0) => break,
            Err(e) => {
                assert_closed(Err(e));
                break;
            }
            Ok(_) => {}
        }
    }
    drop(n);
    // Persistent worker guard stops endpoint fallback, a queued second request and late callbacks.
    for fallback in [false, true] {
        std::fs::write(dir.join("available"), if fallback { "0" } else { "1" }).unwrap();
        let spare = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        spare.set_nonblocking(true).unwrap();
        let clock = Arc::new(Clock::default());
        let domain = Arc::new(
            ClockDomain::new(clock.clone(), ClockQualification::new(1, 1, 1000).unwrap()).unwrap(),
        );
        let mut observer = domain.observer();
        let attempts = Arc::new(AtomicUsize::new(0));
        let count = attempts.clone();
        let (tx, answers) = mpsc::channel();
        let read = |name: &str| std::fs::read_to_string(dir.join(name)).unwrap();
        let worker = MetaClient::spawn_guarded(
            Config {
                endpoints: vec![
                    read("addr").trim().into(),
                    spare.local_addr().unwrap().to_string(),
                ],
                tls: files("fl-a")
                    .pair()
                    .unwrap()
                    .client_config(&[b"h2"])
                    .unwrap(),
                trust_domain: "lab".into(),
                timeout: Duration::from_millis(500),
            },
            move |id, answer| {
                tx.send((id, answer)).unwrap();
            },
            move || {
                if count.fetch_add(1, Ordering::SeqCst) == 2 {
                    clock.failed.store(true, Ordering::SeqCst);
                }
                let Ok(sample) = observer.sample() else {
                    return false;
                };
                observer.domain().admit(sample).is_ok()
            },
        )
        .unwrap();
        for id in [1, 2] {
            worker.call(
                id,
                flaminio_metaclient::Call::GetVolume(flaminio_metaclient::pb::GetVolumeRequest {
                    id: "clock-fresh_epoch_recovery_and_live_retry".into(),
                    ..Default::default()
                }),
            );
        }
        // The callback owns the only sender. Disconnection proves the worker completed
        // the faulting guard and cannot publish a late answer.
        assert!(
            matches!(
                answers.recv_timeout(Duration::from_secs(2)),
                Err(mpsc::RecvTimeoutError::Disconnected)
            ),
            "guarded metadata worker did not stop without a callback"
        );
        assert!(attempts.load(Ordering::SeqCst) >= 3);
        assert!(!domain.status().is_healthy());
        assert!(
            spare.accept().is_err(),
            "quarantined endpoint fallback contacted another server"
        );
    }
    std::fs::write(dir.join("available"), "1").unwrap();
}
