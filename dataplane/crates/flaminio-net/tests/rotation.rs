//! A pair renewed under its configurations, over real TLS on loopback (docs/issues/16, ADR 0013).

use std::net::{IpAddr, Ipv4Addr, Shutdown, TcpListener, TcpStream};
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use flaminio_net::frame::Frame;
use flaminio_net::session::{self, Conn, SessionError};
use flaminio_net::tls::{Event, Files, Pair};
use flaminio_net::token::TokenKey;
use futures_lite::{AsyncReadExt, FutureExt};
use futures_rustls::{TlsAcceptor, TlsConnector};
use rcgen::{
    BasicConstraints, CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType,
};
use ring::signature::{Ed25519KeyPair, KeyPair as _};
use rustls::server::WebPkiClientVerifier;
use rustls::{ClientConfig, CommonState, HandshakeKind, RootCertStore, ServerConfig};
use rustls_pki_types::pem::PemObject;
use rustls_pki_types::{CertificateDer, PrivateKeyDer};
use smol::Async;

const TD: &str = "lab";
const LOCALHOST: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);
const A: &str = "spiffe://lab/flaminio/node/fl-a/io";
const B: &str = "spiffe://lab/flaminio/node/fl-b/io";
const HOUR: i64 = 3600;

struct Ca {
    params: CertificateParams,
    key: KeyPair,
    dir: PathBuf,
}

impl Drop for Ca {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

fn now() -> i64 {
    let d = SystemTime::now().duration_since(UNIX_EPOCH).unwrap();
    d.as_secs() as i64
}

fn at(seconds: i64) -> SystemTime {
    UNIX_EPOCH + Duration::from_secs(seconds as u64)
}

impl Ca {
    fn new(name: &str) -> Ca {
        let dir = std::env::temp_dir().join(format!("flaminio-rot-{}-{name}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let mut params = CertificateParams::new(vec![]).unwrap();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        let key = KeyPair::generate().unwrap();
        let pem = params.self_signed(&key).unwrap().pem();
        std::fs::write(dir.join("ca.pem"), pem).unwrap();
        Ca { params, key, dir }
    }

    fn files(&self, name: &str) -> Files {
        Files {
            cert: self.dir.join(format!("{name}.crt")),
            key: self.dir.join(format!("{name}.key")),
            ca: self.dir.join("ca.pem"),
        }
    }

    /// Installs a pair at `name`'s files: `serial`, valid from `from` to `until` (seconds since
    /// the epoch).
    fn install(&self, name: &str, id: &str, serial: u64, from: i64, until: i64) -> Files {
        let epoch = rcgen::date_time_ymd(1970, 1, 1);
        let mut p = CertificateParams::new(vec![]).unwrap();
        p.serial_number = Some(serial.into());
        p.not_before = epoch + Duration::from_secs(from as u64);
        p.not_after = epoch + Duration::from_secs(until as u64);
        p.subject_alt_names = vec![
            SanType::URI(id.try_into().unwrap()),
            SanType::IpAddress(LOCALHOST),
        ];
        p.extended_key_usages = vec![
            ExtendedKeyUsagePurpose::ServerAuth,
            ExtendedKeyUsagePurpose::ClientAuth,
        ];
        let key = KeyPair::generate().unwrap();
        let issuer = Issuer::from_params(&self.params, &self.key);
        let cert = p.signed_by(&key, &issuer).unwrap();
        let files = self.files(name);
        std::fs::write(&files.cert, cert.pem()).unwrap();
        std::fs::write(&files.key, key.serialize_pem()).unwrap();
        files
    }

    /// Installs a pair valid now, for a day.
    fn issue(&self, name: &str, id: &str, serial: u64) -> Files {
        self.install(name, id, serial, now() - HOUR, now() + 23 * HOUR)
    }
}

fn signer() -> Ed25519KeyPair {
    Ed25519KeyPair::from_seed_unchecked(&[7; 32]).unwrap()
}

fn token_key() -> TokenKey {
    TokenKey::from_raw(signer().public_key().as_ref()).unwrap()
}

/// fl-a's first frame, with a token as Go's pkg/captoken makes them, for volume `granted`.
fn hello(granted: &str) -> Frame {
    let mut token = b"FLCT\x01".to_vec();
    token.extend_from_slice(&(granted.len() as u16).to_be_bytes());
    token.extend_from_slice(granted.as_bytes());
    token.extend_from_slice(&4u64.to_be_bytes());
    token.extend_from_slice(&4u16.to_be_bytes());
    token.extend_from_slice(b"fl-a");
    token.extend_from_slice(&1_791_500_000i64.to_be_bytes());
    let sig = signer().sign(&token);
    token.extend_from_slice(sig.as_ref());
    Frame::Hello {
        req: 1,
        epoch: 4,
        session: 3,
        volume: "pvc-1".into(),
        token,
        size: 4 << 30,
        chunk_size: 1 << 30,
        chunks: vec![0, 2],
    }
}

/// What one side saw of a handshake: the serial of the peer's certificate, and its kind.
type Seen = (u64, HandshakeKind);

fn seen(session: &CommonState) -> Seen {
    let leaf = &session.peer_certificates().unwrap()[0];
    (serial(leaf), session.handshake_kind().unwrap())
}

fn serial(leaf: &CertificateDer<'_>) -> u64 {
    use x509_parser::prelude::{FromDer, X509Certificate};
    let (_, cert) = X509Certificate::from_der(leaf).unwrap();
    cert.raw_serial()
        .iter()
        .fold(0, |n, b| (n << 8) | u64::from(*b))
}

type ServerConn = Conn<futures_rustls::server::TlsStream<Async<TcpStream>>>;
type ClientConn = Conn<futures_rustls::client::TlsStream<Async<TcpStream>>>;

/// fl-a connects to fl-b and opens a session; each side's connection, or its error. The client
/// reads fl-b's answer, and with it the tickets of a server that sends them.
fn open(
    server: &Arc<ServerConfig>,
    client: &Arc<ClientConfig>,
    hello: Frame,
) -> (
    Result<ServerConn, SessionError>,
    Result<ClientConn, SessionError>,
) {
    let acceptor = TlsAcceptor::from(server.clone());
    let connector = TlsConnector::from(client.clone());
    smol::block_on(async {
        let listener = Async::<TcpListener>::bind(([127, 0, 0, 1], 0)).unwrap();
        let addr = listener.get_ref().local_addr().unwrap();
        let server = smol::spawn(async move {
            let (io, _) = listener.accept().await?;
            let (accepted, mut conn) = session::accept(io, &acceptor, TD, &token_key()).await?;
            conn.send(&Frame::Ok { req: accepted.req }).await?;
            Ok(conn)
        });
        let client = async {
            let io = Async::<TcpStream>::connect(addr).await?;
            let mut conn = session::connect(io, &connector, LOCALHOST, TD, "fl-b", &hello).await?;
            match conn.recv().await? {
                Frame::Ok { .. } => Ok(conn),
                other => Err(SessionError::Refused(format!("{other:?}"))),
            }
        };
        let client = client.await;
        (server.await, client)
    })
}

/// Opens a session and closes it: what the server and the client saw.
fn handshake(server: &Arc<ServerConfig>, client: &Arc<ClientConfig>) -> (Seen, Seen) {
    let (s, c) = open(server, client, hello("pvc-1"));
    let (s, c) = (s.unwrap().into_inner(), c.unwrap().into_inner());
    (seen(s.get_ref().1), seen(c.get_ref().1))
}

fn full(serial: u64) -> Seen {
    (serial, HandshakeKind::Full)
}

fn configs(a: &Arc<Pair>, b: &Arc<Pair>) -> (Arc<ServerConfig>, Arc<ClientConfig>) {
    (b.server_config(&[]).unwrap(), a.client_config(&[]).unwrap())
}

fn picked_up(events: &[Event], serial: &str) -> bool {
    matches!(events, [Event::PickedUp(p)] if p.serial == serial)
}

#[test]
fn a_renewal_of_each_side() {
    let ca = Ca::new("each");
    let a = ca.issue("a", A, 0xa1).pair().unwrap();
    let b = ca.issue("b", B, 0xb1).pair().unwrap();
    let (server, client) = configs(&a, &b);
    let (s, c) = open(&server, &client, hello("pvc-1"));
    let (mut s, mut c) = (s.unwrap(), c.unwrap());

    ca.issue("b", B, 0xb2);
    // Not before the files are read, and then without a new configuration.
    assert_eq!(handshake(&server, &client), (full(0xa1), full(0xb1)));
    assert!(picked_up(&b.reload(SystemTime::now()), "b2"));
    assert_eq!(handshake(&server, &client), (full(0xa1), full(0xb2)));
    ca.issue("a", A, 0xa2);
    assert!(picked_up(&a.reload(SystemTime::now()), "a2"));
    assert_eq!(handshake(&server, &client), (full(0xa2), full(0xb2)));

    // The session opened before goes on.
    smol::block_on(async {
        c.send(&Frame::Heartbeat { req: 2 }).await.unwrap();
        assert_eq!(s.recv().await.unwrap(), Frame::Heartbeat { req: 2 });
        s.send(&Frame::Ok { req: 2 }).await.unwrap();
        assert_eq!(c.recv().await.unwrap(), Frame::Ok { req: 2 });
    });
}

#[test]
fn an_unusable_pair_keeps_the_old() {
    let ca = Ca::new("unusable");
    let a = ca.issue("a", A, 0xa1).pair().unwrap();
    let files = ca.issue("b", B, 0xb1);
    let b = files.pair().unwrap();
    let (server, client) = configs(&a, &b);
    let (t, day) = (now(), 24 * HOUR);
    let good = |serial| ca.issue("b", B, serial);
    let cut = |path: &PathBuf| {
        let whole = std::fs::read(path).unwrap();
        std::fs::write(path, &whole[..whole.len() / 2]).unwrap();
    };
    let mismatch = || {
        let key = std::fs::read(good(2).key).unwrap();
        good(3);
        std::fs::write(&files.key, key).unwrap();
    };
    // What is installed, the reason, and the read that reports it.
    let cases: [(&str, &dyn Fn(), &str, usize); 10] = [
        ("mismatch", &mismatch, "KeyMismatch", 1),
        (
            "no certificate",
            &|| std::fs::remove_file(good(2).cert).unwrap(),
            "b.crt: No such file",
            1,
        ),
        (
            "no key",
            &|| std::fs::remove_file(good(2).key).unwrap(),
            "b.key: No such file",
            1,
        ),
        ("cut certificate", &|| cut(&good(2).cert), "b.crt: ", 1),
        ("cut key", &|| cut(&good(2).key), "b.key: ", 1),
        (
            "chain cut in its last certificate",
            &|| {
                let f = good(2);
                let mut chain = std::fs::read(&f.cert).unwrap();
                chain.extend_from_within(..chain.len() / 2);
                std::fs::write(&f.cert, chain).unwrap();
            },
            "b.crt: ",
            1,
        ),
        (
            "chain cut inside a marker",
            &|| {
                let f = good(2);
                let mut chain = std::fs::read(&f.cert).unwrap();
                chain.extend_from_slice(b"-----BEG");
                std::fs::write(&f.cert, chain).unwrap();
            },
            "b.crt is cut short",
            1,
        ),
        (
            "not valid yet",
            &|| {
                ca.install("b", B, 2, t + HOUR, t + day);
            },
            "not valid before ",
            0,
        ),
        (
            "expired",
            &|| {
                ca.install("b", B, 2, t - day, t - HOUR);
            },
            "expired at ",
            0,
        ),
        (
            "another identity",
            &|| {
                ca.issue("b", A, 2);
            },
            "its identity is \"spiffe://lab/flaminio/node/fl-a/io\", not \
             \"spiffe://lab/flaminio/node/fl-b/io\"",
            0,
        ),
    ];
    let mut serial = 0xb1;
    for (what, install, reason, reported) in cases {
        install();
        for read in 0..4 {
            let events = b.reload(at(t));
            if read == reported {
                let [Event::Refused { cert, reason: why }] = events.as_slice() else {
                    panic!("{what}, read {read}: {events:?}");
                };
                assert_eq!(*cert, files.cert);
                assert!(why.contains(reason), "{what}: {why}");
            } else {
                assert_eq!(events, [], "{what}, read {read}");
            }
        }
        assert_eq!(handshake(&server, &client).1, full(serial), "{what}");
        // Then a usable one is taken.
        serial += 1;
        good(serial);
        assert!(picked_up(&b.reload(at(t)), &format!("{serial:x}")));
        assert_eq!(handshake(&server, &client).1, full(serial), "{what}");
    }
}

#[test]
fn checks_are_unchanged_by_a_reload() {
    let ca = Ca::new("checks");
    let other = Ca::new("checks-other");
    let a = ca.issue("a", A, 0xa1).pair().unwrap();
    let b = ca.issue("b", B, 0xb1).pair().unwrap();
    let (server, client) = configs(&a, &b);
    let stranger = Files {
        ca: ca.files("a").ca,
        ..other.issue("a", A, 5)
    };
    let stranger = stranger.client_config().unwrap();
    let mut anonymous = (*client).clone();
    anonymous.client_auth_cert_resolver = Arc::new(NoCert);
    let anonymous = Arc::new(anonymous);
    let distrustful = Files {
        ca: other.files("a").ca,
        ..ca.files("a")
    };
    let distrustful = distrustful.client_config().unwrap();
    let check = || {
        let refused = |client: &Arc<ClientConfig>, granted: &str| {
            let (s, _) = open(&server, client, hello(granted));
            s.err().expect("accepted").to_string()
        };
        assert_eq!(handshake(&server, &client).0, full(0xa1));
        let e = refused(&stranger, "pvc-1");
        assert!(e.contains("invalid peer certificate"), "{e}");
        let e = refused(&anonymous, "pvc-1");
        assert!(e.contains("peer sent no certificates"), "{e}");
        let e = refused(&client, "pvc-2");
        assert!(e.contains("token grants pvc-2"), "{e}");
        let (_, c) = open(&server, &distrustful, hello("pvc-1"));
        let e = c.err().expect("trusted").to_string();
        assert!(e.contains("invalid peer certificate"), "{e}");
    };
    check();
    ca.issue("b", B, 0xb2);
    assert!(picked_up(&b.reload(SystemTime::now()), "b2"));
    check();
    // After a refused reload too: no weaker mode.
    std::fs::remove_file(ca.files("b").key).unwrap();
    assert_eq!(b.reload(SystemTime::now()), []);
    assert!(matches!(
        b.reload(SystemTime::now()).as_slice(),
        [Event::Refused { .. }]
    ));
    check();
}

#[derive(Debug)]
struct NoCert;

impl rustls::client::ResolvesClientCert for NoCert {
    fn resolve(
        &self,
        _: &[&[u8]],
        _: &[rustls::SignatureScheme],
    ) -> Option<Arc<rustls::sign::CertifiedKey>> {
        None
    }

    fn has_certs(&self) -> bool {
        false
    }
}

#[test]
fn no_pair_at_start_is_an_error() {
    let ca = Ca::new("start");
    let missing = ca.files("a");
    assert!(missing.pair().is_err());
    let files = ca.issue("a", A, 1);
    std::fs::copy(ca.issue("b", B, 2).key, &files.key).unwrap();
    assert!(files.pair().is_err(), "a key of another certificate");
}

#[test]
fn a_watch_picks_up_a_renewal_and_ends_with_its_pair() {
    let ca = Ca::new("watch");
    let pair = ca.issue("a", A, 0xa1).pair().unwrap();
    let log = Arc::new(Mutex::new(Vec::new()));
    let sink = log.clone();
    pair.watch(Duration::from_millis(5), move |e| {
        sink.lock().unwrap().push(e)
    })
    .unwrap();
    assert!(picked_up(&std::mem::take(&mut *log.lock().unwrap()), "a1"));
    // A configuration keeps its pair watched.
    let client = pair.client_config(&[]).unwrap();
    drop(pair);
    ca.issue("a", A, 0xa2);
    let deadline = Instant::now() + Duration::from_secs(10);
    while !log
        .lock()
        .unwrap()
        .iter()
        .any(|e| matches!(e, Event::PickedUp(p) if p.serial == "a2"))
    {
        assert!(Instant::now() < deadline, "{:?}", log.lock().unwrap());
        std::thread::sleep(Duration::from_millis(5));
    }
    drop(client);
    // The thread drops its sink as it ends.
    while Arc::strong_count(&log) > 1 {
        assert!(Instant::now() < deadline, "the thread goes on");
        std::thread::sleep(Duration::from_millis(5));
    }
}

// Resumption: each side against a peer with rustls's defaults, which resumes. (A resumed
// handshake shows the certificate of the first one, without checking its expiry.)

fn roots(files: &Files) -> Arc<RootCertStore> {
    let mut roots = RootCertStore::empty();
    roots
        .add(CertificateDer::from_pem_file(&files.ca).unwrap())
        .unwrap();
    Arc::new(roots)
}

#[allow(deprecated)] // as in `tls`
fn provider() -> Arc<rustls::crypto::CryptoProvider> {
    Arc::new(rustls::crypto::ring::default_provider())
}

fn own(files: &Files) -> (Vec<CertificateDer<'static>>, PrivateKeyDer<'static>) {
    (
        vec![CertificateDer::from_pem_file(&files.cert).unwrap()],
        PrivateKeyDer::from_pem_file(&files.key).unwrap(),
    )
}

/// Keeps sessions and sends tickets.
fn resuming_server(files: &Files) -> Arc<ServerConfig> {
    let verifier = WebPkiClientVerifier::builder_with_provider(roots(files), provider())
        .build()
        .unwrap();
    let (chain, key) = own(files);
    let cfg = ServerConfig::builder_with_provider(provider())
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_client_cert_verifier(verifier)
        .with_single_cert(chain, key)
        .unwrap();
    Arc::new(cfg)
}

/// Resumes the sessions it has tickets for.
fn resuming_client(files: &Files) -> Arc<ClientConfig> {
    let (chain, key) = own(files);
    let cfg = ClientConfig::builder_with_provider(provider())
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_root_certificates(roots(files))
        .with_client_auth_cert(chain, key)
        .unwrap();
    Arc::new(cfg)
}

#[test]
fn reconnect_after_renewal_is_full() {
    let ca = Ca::new("full");
    // The peers do resume, with each other: else this test shows nothing.
    let (server, client) = (
        resuming_server(&ca.issue("b", B, 0xb0)),
        resuming_client(&ca.issue("a", A, 0xa0)),
    );
    handshake(&server, &client);
    let resumed = (0xa0, HandshakeKind::Resumed);
    assert_eq!(handshake(&server, &client).0, resumed);

    // The server under test.
    let b = ca.issue("b", B, 0xb1).pair().unwrap();
    let server = b.server_config(&[]).unwrap();
    let client = resuming_client(&ca.files("a"));
    assert_eq!(handshake(&server, &client), (full(0xa0), full(0xb1)));
    ca.issue("b", B, 0xb2);
    b.reload(SystemTime::now());
    assert_eq!(handshake(&server, &client), (full(0xa0), full(0xb2)));

    // The client under test.
    let a = ca.issue("a", A, 0xa1).pair().unwrap();
    let client = a.client_config(&[]).unwrap();
    let server = resuming_server(&ca.files("b"));
    assert_eq!(handshake(&server, &client), (full(0xa1), full(0xb2)));
    ca.issue("a", A, 0xa2);
    a.reload(SystemTime::now());
    assert_eq!(handshake(&server, &client), (full(0xa2), full(0xb2)));
}

/// The commands' configurations, and replication's, resume nothing either.
#[test]
fn no_configuration_resumes() {
    let ca = Ca::new("files");
    let (a, b) = (ca.issue("a", A, 0xa1), ca.issue("b", B, 0xb1));
    for server in [b.server_config(), b.identity_server_config()] {
        let (server, client) = (server.unwrap(), resuming_client(&a));
        handshake(&server, &client);
        assert_eq!(handshake(&server, &client), (full(0xa1), full(0xb1)));
    }
    for client in [a.client_config(), a.identity_client_config()] {
        let (server, client) = (resuming_server(&b), client.unwrap());
        handshake(&server, &client);
        assert_eq!(handshake(&server, &client), (full(0xa1), full(0xb1)));
    }
}

const EXPIRED: &str = "invalid peer certificate: certificate expired";
const ALERT: &str = "received fatal alert: CertificateExpired";

/// Waits until a certificate valid until `until` has expired.
fn expire(until: i64) {
    while now() <= until {
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// The server under test refuses a client whose certificate has expired since its first
/// connection, and accepts it again once renewed.
#[test]
fn a_server_refuses_a_reconnection_after_expiry() {
    let ca = Ca::new("expired-client");
    let b = ca.issue("b", B, 0xb1).pair().unwrap();
    let server = b.server_config(&[]).unwrap();
    let until = now() + 3;
    let files = ca.install("a", A, 0xa1, now() - HOUR, until);
    let client = resuming_client(&files);
    assert_eq!(handshake(&server, &client).0, full(0xa1));
    expire(until);

    let acceptor = TlsAcceptor::from(server.clone());
    let connector = TlsConnector::from(client);
    let (accepted, read) = smol::block_on(async {
        let listener = Async::<TcpListener>::bind(([127, 0, 0, 1], 0)).unwrap();
        let addr = listener.get_ref().local_addr().unwrap();
        // It sends nothing after its handshake, and reads. In TLS 1.3 the handshake succeeds for
        // a client before the server has seen its certificate: the alert comes on a read.
        let client = smol::spawn(async move {
            let io = Async::<TcpStream>::connect(addr).await?;
            let name = rustls_pki_types::ServerName::IpAddress(LOCALHOST.into());
            let mut tls = connector.connect(name, io).await?;
            tls.read(&mut [0; 1]).await
        });
        let (io, _) = listener.accept().await.unwrap();
        // The socket outlives `accept`: closed with some of the client's flight unread, it would
        // reset the connection, and the alert could be lost.
        let mut kept = Async::new(io.get_ref().try_clone().unwrap()).unwrap();
        let limit = || async {
            smol::Timer::after(Duration::from_secs(5)).await;
        };
        // Accepted, the client would leave `accept` waiting for a Hello.
        let key = token_key();
        let accept = async { Some(session::accept(io, &acceptor, TD, &key).await) };
        let accepted = accept.or(async {
            limit().await;
            None
        });
        let accepted = accepted.await.expect("the handshake succeeded");
        let _ = kept.get_ref().shutdown(Shutdown::Write);
        let drain = async { while matches!(kept.read(&mut [0; 4096]).await, Ok(1..)) {} };
        drain.or(limit()).await;
        drop(kept);
        (accepted.err(), client.await)
    });
    let e = accepted.expect("accepted an expired client").to_string();
    assert!(e.contains(EXPIRED), "{e}");
    let e = read.expect_err("no alert").to_string();
    assert!(e.contains(ALERT), "{e}");

    let client = ca.issue("a", A, 0xa2).client_config().unwrap();
    assert_eq!(handshake(&server, &client).0, full(0xa2));
}

/// The client under test refuses a server whose certificate has expired since its first
/// connection. The server, watched as well, recovers with a renewal, and not a restart.
#[test]
fn a_client_refuses_a_reconnection_after_expiry() {
    let ca = Ca::new("expired-server");
    let a = ca.issue("a", A, 0xa1).pair().unwrap();
    let client = a.client_config(&[]).unwrap();
    let until = now() + 3;
    let files = ca.install("b", B, 0xb1, now() - HOUR, until);
    let resuming = resuming_server(&files);
    let b = files.pair().unwrap();
    let watched = b.server_config(&[]).unwrap();
    assert_eq!(handshake(&resuming, &client).1, full(0xb1));
    assert_eq!(handshake(&watched, &client).1, full(0xb1));
    expire(until);
    for server in [&resuming, &watched] {
        let (s, c) = open(server, &client, hello("pvc-1"));
        let e = c.err().expect("accepted an expired server").to_string();
        assert!(e.contains(EXPIRED), "{e}");
        let e = s.err().expect("no alert").to_string();
        assert!(e.contains(ALERT), "{e}");
    }
    assert!(matches!(
        b.reload(SystemTime::now()).as_slice(),
        [Event::Expired(_)]
    ));
    ca.issue("b", B, 0xb2);
    assert!(picked_up(&b.reload(SystemTime::now()), "b2"));
    assert_eq!(handshake(&watched, &client).1, full(0xb2));
}

/// The lines of the log, word for word as `pkg/pki` has them.
#[test]
fn rotation_logs() {
    let ca = Ca::new("logs");
    let t = 1_800_000_000; // 2027-01-15T08:00:00Z
    let files = ca.install("b", B, 0xb1, t, t + 12 * HOUR);
    let pair = files.pair().unwrap();
    let lines = |seconds: i64| -> Vec<String> {
        let events = pair.reload(at(seconds));
        events.iter().map(|e| e.to_string()).collect()
    };
    let refused = |reason: &str| {
        let cert = files.cert.display();
        vec![format!("certificate refused: cert={cert} reason={reason}")]
    };
    let none = Vec::<String>::new();
    assert_eq!(lines(t), none);

    // One file of each, then whole: only the pick-up.
    let old_key = std::fs::read(&files.key).unwrap();
    ca.install("b", B, 0xb2, t, t + 12 * HOUR);
    let new_key = std::fs::read(&files.key).unwrap();
    std::fs::write(&files.key, &old_key).unwrap();
    assert_eq!(lines(t), none);
    std::fs::write(&files.key, &new_key).unwrap();
    let in_use = "identity=spiffe://lab/flaminio/node/fl-b/io serial=b2 \
                  not_after=2027-01-15T20:00:00Z";
    assert_eq!(lines(t), [format!("certificate picked up: {in_use}")]);

    // Refused: once, at the second read for a pair that may be half replaced.
    std::fs::write(&files.key, &old_key).unwrap();
    assert_eq!(lines(t), none);
    assert_eq!(lines(t).len(), 1);
    assert_eq!(lines(t), none);
    // Not valid yet, then expired: the same bytes, another reason.
    ca.install("b", B, 0xb3, t + HOUR, t + 2 * HOUR);
    assert_eq!(lines(t), refused("not valid before 2027-01-15T09:00:00Z"));
    assert_eq!(lines(t + 1), none);
    assert_eq!(
        lines(t + 2 * HOUR),
        refused("expired at 2027-01-15T10:00:00Z")
    );
    assert_eq!(lines(t + 2 * HOUR + 1), none);
    // Not valid yet, and taken once it is.
    ca.install("b", B, 0xb4, t + 3 * HOUR, t + 15 * HOUR);
    assert_eq!(
        lines(t + 3 * HOUR - 1),
        refused("not valid before 2027-01-15T11:00:00Z")
    );
    let in_use = "identity=spiffe://lab/flaminio/node/fl-b/io serial=b4 \
                  not_after=2027-01-15T23:00:00Z";
    assert_eq!(
        lines(t + 3 * HOUR),
        [format!("certificate picked up: {in_use}")]
    );

    // A third of the life left: a warning, and one each twelfth of it.
    let end = t + 15 * HOUR;
    let soon = [format!("certificate expires soon: {in_use}")];
    assert_eq!(lines(end - 4 * HOUR), none);
    for left in [4, 3, 2, 1] {
        assert_eq!(lines(end - left * HOUR + 1), soon);
        assert_eq!(lines(end - left * HOUR + 2), none);
        assert_eq!(lines(end - left * HOUR + HOUR - 1), none);
    }
    assert_eq!(lines(end), [format!("certificate expired: {in_use}")]);
    assert_eq!(lines(end + HOUR), none);
}

/// Text before and between the certificates, and blanks after the last, are no cut; and a start
/// refuses no more than it did.
#[test]
fn text_around_the_certificates_is_allowed() {
    let ca = Ca::new("text");
    let pair = ca.issue("a", A, 0xa1).pair().unwrap();
    let files = ca.issue("a", A, 0xa2);
    let leaf = std::fs::read_to_string(&files.cert).unwrap();
    let bundle = std::fs::read_to_string(&files.ca).unwrap();
    let text = format!("subject: fl-a\n{leaf}\nissuer: CA\n{bundle}\n \r\n");
    std::fs::write(&files.cert, &text).unwrap();
    assert!(picked_up(&pair.reload(SystemTime::now()), "a2"));
    std::fs::write(&files.cert, text + "after").unwrap();
    assert_eq!(pair.reload(SystemTime::now()), []);
    assert_eq!(pair.reload(SystemTime::now()).len(), 1);
    let started = files.pair().unwrap();
    // It says so once, and keeps the pair.
    let said: Vec<usize> = (0..3)
        .map(|_| started.reload(SystemTime::now()).len())
        .collect();
    assert_eq!(said.iter().sum::<usize>(), 1, "{said:?}");
}

/// A clock that ran far ahead and is corrected does not silence the warnings due later.
#[test]
fn a_corrected_clock_warns_again() {
    let ca = Ca::new("clock");
    let t = 1_800_000_000;
    let pair = ca.install("a", A, 0xa1, t, t + 12 * HOUR).pair().unwrap();
    // With `left` hours left, less a second: an expiry, a warning, or nothing.
    let said = |left: i64| match pair.reload(at(t + (12 - left) * HOUR + 1)).as_slice() {
        [] => "",
        [Event::ExpiresSoon(_)] => "soon",
        [Event::Expired(_)] => "expired",
        other => panic!("{other:?}"),
    };
    assert_eq!([said(0), said(0)], ["expired", ""]);
    // To the middle of the life, and on to the end.
    assert_eq!(
        [said(6), said(4), said(4), said(1)],
        ["", "soon", "", "soon"]
    );
    // To the last third: what was warned of before is not again, what comes later is.
    assert_eq!([said(3), said(3), said(2)], ["", "", "soon"]);
    assert_eq!([said(1), said(0), said(0)], ["soon", "expired", ""]);
    // Corrected to where it was warned of already: only the expiry is due again.
    assert_eq!([said(1), said(0)], ["", "expired"]);
}
