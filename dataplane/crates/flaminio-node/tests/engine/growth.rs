//! Volumes that grew (docs/issues/70), on whole nodes: what the running target takes of a growth,
//! and what the next one serves, with room for the new chunks and without.

use super::*;
use flaminio_store::ChunkKey;

/// The chunks that the volume is created with, on fl-a and fl-b.
const PREFIX: usize = 2;
const FILLER: &str = "filler";

/// Fills a store with another volume's chunks, but for `free` slots.
fn full_store(free: u64) -> Store<MemDevice> {
    let mut store = store();
    let count = store.superblock().layout.chunk_slots - free;
    let volume = flaminio_node::volume_uuid(FILLER);
    for index in 0..count {
        let key = ChunkKey { volume, index };
        store.create_chunk(key, CHUNK, count * CHUNK, 1).unwrap();
    }
    store
}

struct Grown {
    dir: std::path::PathBuf,
    ids: BTreeMap<&'static str, Files>,
    signer: Ed25519KeyPair,
    model: Arc<Mutex<Model>>,
    nodes: Vec<Node>,
    epoch: u64,
    op: u64,
}

impl Grown {
    /// A node for each store, and the volume, not attached yet.
    fn new(name: &str, seed: u8, stores: Vec<Store<MemDevice>>) -> Self {
        let dir = std::env::temp_dir().join(format!("flaminio-{name}-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let ids = identities(&dir);
        let mut exact = IdentityMetadata::default();
        for (node, _) in (0..).zip(&stores) {
            exact.register_store(node, [1; 16]).unwrap();
        }
        let replicas = vec![ON[..2].to_vec(); PREFIX];
        exact
            .create_volume(EXACT, 1, 1, Profile::Ordinary, replicas, [7; 16])
            .unwrap();
        let mut g = Self {
            dir,
            ids,
            signer: Ed25519KeyPair::from_seed_unchecked(&[seed; 32]).unwrap(),
            model: Arc::new(Mutex::new(Model {
                exact: Some(exact),
                ..Default::default()
            })),
            nodes: Vec::new(),
            epoch: 1,
            op: 0,
        };
        g.start(stores);
        g
    }

    fn start(&mut self, stores: Vec<Store<MemDevice>>) {
        let key = TokenKey::from_raw(self.signer.public_key().as_ref()).unwrap();
        self.model.lock().unwrap().calls.clear();
        for (name, store) in EXACT_NODES.into_iter().zip(stores) {
            // The timing of a real node: a slow machine keeps its leases and sessions.
            self.nodes.push(start_node_timed(
                TcpListener::bind((LOCALHOST, 0)).unwrap(),
                [1; 16],
                name,
                &self.ids[name],
                key.clone(),
                self.model.clone(),
                store,
                Timing::default(),
            ));
        }
        // Until a node has read its own registration back, it refuses every session. The answer
        // is in its queue once the call is recorded, so before the question that `copies` asks.
        for (node, name) in self.nodes.iter().zip(EXACT_NODES) {
            wait_model(&self.model, "the registration's answer", |m| {
                (m.calls.iter()).any(|(n, call)| n == name && matches!(call, Call::ListNodes(_)))
            });
            copies(node);
        }
    }

    fn restart(&mut self) {
        let stores = self.nodes.drain(..).map(Node::stop).collect();
        self.start(stores);
    }

    /// One growth step, under an operation of its own: a chunk on `nodes`.
    fn grow(&self, nodes: [usize; 2], operation: u8) {
        let mut m = self.model.lock().unwrap();
        let placement = vec![nodes.map(|n| ON[n]).to_vec()];
        let exact = m.exact.as_mut().unwrap();
        exact.grow(EXACT, placement, [operation; 16]).unwrap();
    }

    /// Attaches the volume on fl-a, at the size that its record has now.
    fn attach(&mut self) {
        self.epoch += 1;
        let chunks = {
            let mut m = self.model.lock().unwrap();
            m.exact.as_mut().unwrap().attach(EXACT, 0).unwrap();
            let v = exact_volume(&m);
            assert_eq!(v.epoch, self.epoch);
            v.chunks.len() as u64
        };
        let input = Input::Attach {
            kind: Kind::Client,
            generation: 1,
            volume: "v".into(),
            proof: proof(&self.signer, token(&self.signer, "v", self.epoch, "fl-a")).unwrap(),
        };
        self.nodes[0].inputs.send(input).unwrap();
        let attached = self.nodes[0].wait("attach", |o| {
            matches!(o, Output::Attached { .. } | Output::AttachFailed { .. })
        });
        let Output::Attached { epoch, size, .. } = attached else {
            panic!("{attached:?}");
        };
        assert_eq!((epoch, size), (self.epoch, chunks * CHUNK));
    }

    fn detach(&self) {
        let input = Input::Detach {
            volume: "v".into(),
            generation: 1,
        };
        self.nodes[0].inputs.send(input).unwrap();
        self.nodes[0].wait("detach", |o| matches!(o, Output::Detached { .. }));
    }

    /// Sends a write of a block of `chunk`.
    fn send_write(&mut self, chunk: u64, seed: u8) -> u64 {
        self.op += 1;
        let io = Io::Write {
            offset: chunk * CHUNK,
            data: pattern(seed, 4096).into(),
        };
        submit(&self.nodes[0], self.op, io);
        self.op
    }

    fn done(&self, op: u64) -> bool {
        let o = self.nodes[0].wait(
            "I/O",
            |o| matches!(o, Output::Done { op: d, .. } if *d == op),
        );
        matches!(o, Output::Done { result: Ok(_), .. })
    }

    fn write(&mut self, chunk: u64, seed: u8) {
        let op = self.send_write(chunk, seed);
        assert!(self.done(op), "write of chunk {chunk}");
    }

    fn reads(&mut self, chunk: u64, seed: u8) {
        self.op += 1;
        let read = Io::Read {
            offset: chunk * CHUNK,
            len: 4096,
        };
        let data = self.nodes[0].io(self.op, read);
        assert_eq!(data, Some(pattern(seed, 4096)), "chunk {chunk}");
    }

    fn all_earned(&self) {
        wait_model(&self.model, "every copy, in sync", |m| {
            (exact_volume(m).chunks.iter())
                .all(|c| c.initial_pending.is_empty() && c.isr_refs == c.replica_refs)
        });
    }

    fn end(self) {
        let dir = self.dir.clone();
        drop(self);
        std::fs::remove_dir_all(dir).unwrap();
    }
}

/// The volume grows while it is attached and again while it is not. The running target keeps its
/// size; the next one, on the same engines or after a restart of both, serves old and new data.
#[test]
fn an_attach_after_a_growth_serves_old_and_new_data() {
    for (restart, seed) in [(false, 101), (true, 102)] {
        let mut g = Grown::new("grown-attach", seed, vec![store(), store()]);
        g.attach();
        g.write(0, 10);
        g.write(1, 11);
        g.grow([0, 1], 8);
        g.write(1, 21);
        let beyond = g.send_write(2, 99);
        assert!(!g.done(beyond), "the running target serves a new chunk");
        g.detach();
        g.grow([0, 1], 9);
        if restart {
            g.restart();
        }
        g.attach();
        g.reads(0, 10);
        g.reads(1, 21);
        g.write(2, 12);
        g.write(3, 13);
        g.reads(3, 13);
        g.all_earned();
        g.detach();
        // Each store has chunks that recorded different sizes now.
        if restart {
            g.restart();
        }
        g.attach();
        for (chunk, seed) in [(0, 10), (1, 21), (2, 12), (3, 13)] {
            g.reads(chunk, seed);
        }
        g.end();
    }
}

/// The initial copies are of three operations.
#[test]
fn a_volume_that_grew_before_its_first_attach_serves() {
    let mut g = Grown::new("grown-first", 103, vec![store(), store()]);
    g.grow([0, 1], 8);
    g.grow([1, 0], 9);
    g.attach();
    for chunk in 0..4 {
        g.write(chunk, chunk as u8);
        g.reads(chunk, chunk as u8);
    }
    g.all_earned();
    g.end();
}

/// The running target learns of a move of its own chunk from a view that has a new chunk too. The
/// destination holds a copy of both, and gets a session for the first alone.
#[test]
fn a_running_target_carries_out_a_move_after_a_growth() {
    let mut g = Grown::new("grown-move", 104, vec![store(), store(), store()]);
    g.attach();
    g.write(0, 10);
    g.all_earned();
    g.grow([0, 2], 8);
    {
        let mut m = g.model.lock().unwrap();
        let exact = m.exact.as_mut().unwrap();
        exact.begin_move(EXACT, 0, ON[1], ON[2], [8; 16]).unwrap();
    }
    wait_model(&g.model, "the move", |m| {
        let c = &exact_volume(m).chunks[0];
        c.moving_to.is_none() && c.isr_refs == [ON[0], ON[2]]
    });
    let named = g.model.lock().unwrap().opened["fl-c"].clone();
    assert!(named.iter().all(|chunks| chunks == &[0]), "{named:?}");
    g.write(0, 20);
    assert_eq!(g.nodes[2].inspect(0, 4096), pattern(20, 4096));
    g.detach();
    g.attach();
    g.reads(0, 20);
    g.write(2, 12);
    g.end();
}

/// The nodes `full` have no slot for the new chunk at the attach. The attach succeeds all the
/// same, and the old chunks are served by the other node, if it has room. The new chunk waits
/// for every one of its copies, so until each full node has a slot.
fn without_a_slot(name: &str, seed: u8, full: &[usize]) {
    let stores = (0..2).map(|n| match full.contains(&n) {
        true => full_store(PREFIX as u64),
        false => store(),
    });
    let mut g = Grown::new(name, seed, stores.collect());
    g.attach();
    g.write(0, 10);
    g.write(1, 11);
    g.all_earned();
    g.detach();
    g.grow([0, 1], 8);
    g.attach();

    let new = g.send_write(2, 12);
    let mut old = None;
    if let &[full] = full {
        g.write(0, 20);
        g.reads(1, 11);
        let isr = exact_volume(&g.model.lock().unwrap()).chunks[0]
            .isr_refs
            .clone();
        assert_eq!(isr, [ON[1 - full]], "acknowledged without a member");
    } else {
        old = Some(g.send_write(0, 20));
    }
    // The full nodes are asked again and again, and refuse before their fence moves.
    let asked = |m: &Model| -> Vec<_> {
        let opened = full.iter().map(|&n| m.opened[EXACT_NODES[n]].len());
        opened.collect()
    };
    let before = asked(&g.model.lock().unwrap());
    wait_model(&g.model, "two more Hellos", |m| {
        asked(m)
            .iter()
            .zip(&before)
            .all(|(now, then)| *now >= then + 2)
    });
    for &n in full {
        assert_eq!(copies(&g.nodes[n]), [(0, 2), (1, 2)]);
        let pending = exact_volume(&g.model.lock().unwrap()).chunks[2]
            .initial_pending
            .clone();
        assert!(pending.contains(&ON[n]), "{pending:?}");
    }
    for op in old.into_iter().chain([new]) {
        unanswered(&g.nodes[0], op, Duration::ZERO);
    }

    for &n in full {
        let (reply, deleted) = mpsc::channel();
        let input = Input::DeleteReplicas {
            volume: FILLER.into(),
            reply: reply.into(),
        };
        g.nodes[n].inputs.send(input).unwrap();
        let deleted = deleted.recv_timeout(Duration::from_secs(30)).unwrap();
        assert!(deleted.unwrap() > 0);
    }
    let mut waiting: BTreeSet<u64> = old.into_iter().chain([new]).collect();
    while !waiting.is_empty() {
        let o = g.nodes[0].wait("the I/O that waited", |o| matches!(o, Output::Done { .. }));
        if let Output::Done { op, result, .. } = o {
            assert!(result.is_ok(), "op {op}: {result:?}");
            waiting.remove(&op);
        }
    }
    g.all_earned();
    for node in &g.nodes {
        for (chunk, seed) in [(0, 20), (1, 11), (2, 12)] {
            landed(node, chunk * CHUNK, &pattern(seed, 4096));
        }
    }
    g.end();
}

#[test]
fn an_attach_succeeds_although_the_targets_node_is_full() {
    without_a_slot("grown-full-local", 105, &[0]);
}

#[test]
fn a_suffix_chunk_without_a_slot_waits() {
    without_a_slot("grown-full-remote", 106, &[1]);
}

#[test]
fn a_volume_whose_nodes_are_all_full_waits() {
    without_a_slot("grown-full-both", 107, &[0, 1]);
}
