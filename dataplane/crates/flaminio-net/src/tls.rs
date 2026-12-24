//! TLS 1.3 configurations with client certificates required both ways, and the peer's
//! identity.
//!
//! A [`Pair`] follows its files (ADR 0013): a renewer replaces them, and the next handshake
//! presents the new certificate. No configuration resumes a session: a resumed handshake sends
//! no certificate, and rustls does not check the expiry of the one it remembers.

use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, RwLock};
use std::thread;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use rustls::client::{ResolvesClientCert, Resumption};
use rustls::server::danger::ClientCertVerifier;
use rustls::server::{
    ClientHello, NoServerSessionStorage, ResolvesServerCert, WebPkiClientVerifier,
};
use rustls::sign::CertifiedKey;
pub use rustls::{ClientConfig, ServerConfig};
use rustls::{RootCertStore, SignatureScheme};
use rustls_pki_types::pem::PemObject;
use rustls_pki_types::{CertificateDer, PrivateKeyDer};
use x509_parser::prelude::{FromDer, X509Certificate};

use crate::identity::{self, IdError, Identity};

/// How often a watched pair's files are read.
pub const RELOAD_INTERVAL: Duration = Duration::from_secs(15);

/// The *ring* crypto provider. rustls 0.23.48 deprecates it because it has no post-quantum key
/// exchange; moving to another provider is a separate decision, so the deprecation is allowed
/// here, in one place.
#[allow(deprecated)]
fn provider() -> rustls::crypto::CryptoProvider {
    rustls::crypto::ring::default_provider()
}

/// A certificate chain, its key, and the CA bundle that verifies peers.
#[derive(Debug, Clone)]
pub struct Files {
    pub cert: PathBuf,
    pub key: PathBuf,
    pub ca: PathBuf,
}

#[derive(Debug, thiserror::Error)]
pub enum TlsError {
    #[error("{0}: {1}")]
    Pem(PathBuf, String),
    #[error("TLS configuration: {0}")]
    Config(#[from] rustls::Error),
    #[error("client verifier: {0}")]
    Verifier(String),
}

fn pem_error(path: &Path, e: impl fmt::Display) -> TlsError {
    TlsError::Pem(path.into(), e.to_string())
}

fn certs(path: &Path, pem: &[u8]) -> Result<Vec<CertificateDer<'static>>, TlsError> {
    let v = CertificateDer::pem_slice_iter(pem)
        .collect::<Result<Vec<_>, _>>()
        .map_err(|e| pem_error(path, e))?;
    if v.is_empty() {
        return Err(pem_error(path, "no certificates"));
    }
    Ok(v)
}

/// Whether nothing but blanks follows the last PEM block: else `pem` was cut inside the marker
/// of a next one, which the parser takes for text.
fn whole(pem: &[u8]) -> bool {
    const END: &[u8] = b"-----END ";
    let Some(last) = pem.windows(END.len()).rposition(|w| w == END) else {
        return false;
    };
    let label = &pem[last + END.len()..];
    label
        .windows(5)
        .position(|w| w == b"-----")
        .is_some_and(|end| label[end + 5..].trim_ascii().is_empty())
}

/// What a read of the certificate and of the key found: the digest of each file, or None for
/// one that could not be read. It tells two reads apart without keeping another copy of the key.
type Contents = [Option<Vec<u8>>; 2];

/// What the reload rule and the log need of a leaf certificate.
struct Leaf {
    /// Its URI SANs, sorted.
    identity: Vec<String>,
    /// In hex.
    serial: String,
    /// Seconds since the epoch, as `not_after`.
    not_before: i64,
    not_after: i64,
}

/// A certificate and its key, as read from their files.
struct Loaded {
    key: CertifiedKey,
    leaf: Leaf,
    /// See [`whole`]. Not required at start.
    whole: bool,
}

impl Leaf {
    fn parse(der: &[u8]) -> Result<Leaf, IdError> {
        let bad = |e: String| IdError::BadCert(e);
        let (_, cert) = X509Certificate::from_der(der).map_err(|e| bad(e.to_string()))?;
        let mut identity: Vec<String> = identity::uri_sans(&cert)?
            .into_iter()
            .map(String::from)
            .collect();
        identity.sort();
        let validity = cert.validity();
        Ok(Leaf {
            identity,
            serial: format!("{:x}", cert.serial),
            not_before: validity.not_before.timestamp(),
            not_after: validity.not_after.timestamp(),
        })
    }

    fn shown(&self) -> Shown {
        Shown {
            identity: self.identity.join(","),
            serial: self.serial.clone(),
            not_after: rfc3339(self.not_after),
        }
    }
}

/// Seconds since the epoch, as `2026-12-23T10:00:00Z`.
fn rfc3339(seconds: i64) -> String {
    match x509_parser::time::ASN1Time::from_timestamp(seconds) {
        Ok(t) => {
            let t = t.to_datetime();
            let (y, mo, d) = (t.year(), u8::from(t.month()), t.day());
            let (h, mi, s) = (t.hour(), t.minute(), t.second());
            format!("{y:04}-{mo:02}-{d:02}T{h:02}:{mi:02}:{s:02}Z")
        }
        Err(_) => seconds.to_string(),
    }
}

impl Files {
    /// Reads the certificate and the key, which must match.
    fn read_pair(&self) -> (Contents, Result<Loaded, TlsError>) {
        let read = |path: &Path| std::fs::read(path).map_err(|e| pem_error(path, e));
        let (cert, key) = (read(&self.cert), read(&self.key));
        let digest = |b: &Result<Vec<u8>, TlsError>| {
            let b = b.as_ref().ok()?;
            Some(
                ring::digest::digest(&ring::digest::SHA256, b)
                    .as_ref()
                    .to_vec(),
            )
        };
        let contents = [digest(&cert), digest(&key)];
        let pair = || {
            let cert = cert?;
            let chain = certs(&self.cert, &cert)?;
            let key = PrivateKeyDer::from_pem_slice(&key?).map_err(|e| pem_error(&self.key, e))?;
            let leaf = Leaf::parse(&chain[0]).map_err(|e| pem_error(&self.cert, e))?;
            Ok(Loaded {
                key: CertifiedKey::from_der(chain, key, &provider())?,
                leaf,
                whole: whole(&cert),
            })
        };
        (contents, pair())
    }

    /// Loads the certificate and key, which must be readable and match, and the CA bundle.
    /// Its configurations present what [`Pair::reload`] last picked up.
    pub fn pair(&self) -> Result<Arc<Pair>, TlsError> {
        let (contents, pair) = self.read_pair();
        let Loaded { key, leaf, .. } = pair?;
        let ca = std::fs::read(&self.ca).map_err(|e| pem_error(&self.ca, e))?;
        let mut roots = RootCertStore::empty();
        for c in certs(&self.ca, &ca)? {
            roots.add(c).map_err(|e| pem_error(&self.ca, e))?;
        }
        let roots = Arc::new(roots);
        let verifier =
            WebPkiClientVerifier::builder_with_provider(roots.clone(), Arc::new(provider()))
                .build()
                .map_err(|e| TlsError::Verifier(e.to_string()))?;
        Ok(Arc::new(Pair {
            files: self.clone(),
            roots,
            verifier,
            key: RwLock::new(Arc::new(key)),
            watched: Mutex::new(Watched {
                in_use: contents.clone(),
                leaf,
                last: contents,
                reported: None,
                warned: FIRST_WARNING,
                expired: false,
            }),
        }))
    }

    /// Server side: TLS 1.3 only, client certificates required and verified.
    pub fn server_config(&self) -> Result<Arc<ServerConfig>, TlsError> {
        self.pair()?.server_config(&[])
    }

    /// Client side: TLS 1.3 only, presenting our certificate.
    pub fn client_config(&self) -> Result<Arc<ClientConfig>, TlsError> {
        self.pair()?.client_config(&[])
    }

    /// Identity server: TLS 1.3, client certificates, and exact ALPN `flaminio-repl/4`.
    pub fn identity_server_config(&self) -> Result<Arc<ServerConfig>, TlsError> {
        self.pair()?.server_config(&[crate::frame::ALPN_V4])
    }

    /// Identity client: TLS 1.3, presenting our certificate, and exact ALPN `flaminio-repl/4`.
    pub fn identity_client_config(&self) -> Result<Arc<ClientConfig>, TlsError> {
        self.pair()?.client_config(&[crate::frame::ALPN_V4])
    }
}

/// What the log says of a pair in use.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Shown {
    pub identity: String,
    /// In hex.
    pub serial: String,
    pub not_after: String,
}

impl fmt::Display for Shown {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "identity={} serial={} not_after={}",
            self.identity, self.serial, self.not_after
        )
    }
}

/// What a watched pair reports. Displayed as the log has it, `<message>: key=value ...`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Event {
    /// At start, and at each renewal.
    PickedUp(Shown),
    /// The files hold a pair that cannot be used; the one in use is kept.
    Refused { cert: PathBuf, reason: String },
    /// Less than a third of the life of the pair in use is left; then at every twelfth.
    ExpiresSoon(Shown),
    /// The pair in use expired: peers refuse it.
    Expired(Shown),
}

impl fmt::Display for Event {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Event::PickedUp(pair) => write!(f, "certificate picked up: {pair}"),
            Event::Refused { cert, reason } => write!(
                f,
                "certificate refused: cert={} reason={reason}",
                cert.display()
            ),
            Event::ExpiresSoon(pair) => write!(f, "certificate expires soon: {pair}"),
            Event::Expired(pair) => write!(f, "certificate expired: {pair}"),
        }
    }
}

/// Twelfths of the life left below which the pair in use is warned about: a third.
const FIRST_WARNING: i64 = 4;

/// A certificate and its key, renewed by replacing their files (ADR 0013). The identity and the
/// CA bundle are those of the start. A pair that cannot be used is refused, and the one in use
/// kept.
pub struct Pair {
    files: Files,
    roots: Arc<RootCertStore>,
    verifier: Arc<dyn ClientCertVerifier>,
    /// What handshakes present. Locked by handshakes and `reload` only, never for I/O.
    key: RwLock<Arc<CertifiedKey>>,
    watched: Mutex<Watched>,
}

/// The state of the reload rule. No handshake takes its lock.
struct Watched {
    in_use: Contents,
    /// Of the pair in use.
    leaf: Leaf,
    /// What the previous read found.
    last: Contents,
    /// The last refusal reported, until a read finds nothing to refuse.
    reported: Option<(Contents, String)>,
    /// Twelfths of the life left at the last warning.
    warned: i64,
    expired: bool,
}

impl fmt::Debug for Pair {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Pair")
            .field("files", &self.files)
            .finish_non_exhaustive()
    }
}

impl ResolvesServerCert for Pair {
    fn resolve(&self, _: ClientHello<'_>) -> Option<Arc<CertifiedKey>> {
        Some(self.key())
    }
}

impl ResolvesClientCert for Pair {
    fn resolve(&self, _: &[&[u8]], _: &[SignatureScheme]) -> Option<Arc<CertifiedKey>> {
        Some(self.key())
    }

    fn has_certs(&self) -> bool {
        true
    }
}

impl Pair {
    fn key(&self) -> Arc<CertifiedKey> {
        self.key.read().unwrap_or_else(|e| e.into_inner()).clone()
    }

    /// Server side: TLS 1.3 only, client certificates required and verified, no resumption.
    /// With `alpn`, only a client that offers one of these protocols, or none, is answered.
    pub fn server_config(self: &Arc<Self>, alpn: &[&[u8]]) -> Result<Arc<ServerConfig>, TlsError> {
        let mut cfg = ServerConfig::builder_with_provider(Arc::new(provider()))
            .with_protocol_versions(&[&rustls::version::TLS13])?
            .with_client_cert_verifier(self.verifier.clone())
            .with_cert_resolver(self.clone());
        cfg.alpn_protocols = alpn.iter().map(|p| p.to_vec()).collect();
        cfg.session_storage = Arc::new(NoServerSessionStorage {});
        cfg.send_tls13_tickets = 0;
        Ok(Arc::new(cfg))
    }

    /// Client side: TLS 1.3 only, presenting our certificate, no resumption.
    pub fn client_config(self: &Arc<Self>, alpn: &[&[u8]]) -> Result<Arc<ClientConfig>, TlsError> {
        let mut cfg = ClientConfig::builder_with_provider(Arc::new(provider()))
            .with_protocol_versions(&[&rustls::version::TLS13])?
            .with_root_certificates(self.roots.clone())
            .with_client_cert_resolver(self.clone());
        cfg.alpn_protocols = alpn.iter().map(|p| p.to_vec()).collect();
        cfg.resumption = Resumption::disabled();
        Ok(Arc::new(cfg))
    }

    /// Reads the files once and applies the reload rule at `now`: a usable pair that differs
    /// from the one in use replaces it. Returns what to log.
    pub fn reload(&self, now: SystemTime) -> Vec<Event> {
        let now = now
            .duration_since(UNIX_EPOCH)
            .map_or(0, |d| i64::try_from(d.as_secs()).unwrap_or(i64::MAX));
        let mut w = self.watched.lock().unwrap_or_else(|e| e.into_inner());
        let mut events = Vec::new();
        let (found, pair) = self.files.read_pair();
        let again = found == w.last;
        w.last = found.clone();
        // The reason to refuse what was found, and whether to report it already.
        let refusal = if found == w.in_use && !matches!(pair, Ok(Loaded { whole: false, .. })) {
            None
        } else {
            match pair {
                // A read between the renewer's two renames finds one file of each pair.
                Err(e) => Some((e.to_string(), again)),
                // The pair in use since the start may be such a one: it is said, and kept.
                Ok(Loaded { whole: false, .. }) => {
                    Some((format!("{} is cut short", self.files.cert.display()), again))
                }
                Ok(Loaded { leaf, .. }) if leaf.identity != w.leaf.identity => {
                    let (new, own) = (leaf.identity.join(","), w.leaf.identity.join(","));
                    Some((format!("its identity is {new:?}, not {own:?}"), true))
                }
                Ok(Loaded { leaf, .. }) if now < leaf.not_before => Some((
                    format!("not valid before {}", rfc3339(leaf.not_before)),
                    true,
                )),
                Ok(Loaded { leaf, .. }) if now >= leaf.not_after => {
                    Some((format!("expired at {}", rfc3339(leaf.not_after)), true))
                }
                Ok(Loaded { key, leaf, .. }) => {
                    *self.key.write().unwrap_or_else(|e| e.into_inner()) = Arc::new(key);
                    events.push(Event::PickedUp(leaf.shown()));
                    w.leaf = leaf;
                    w.in_use = found.clone();
                    w.warned = FIRST_WARNING;
                    w.expired = false;
                    None
                }
            }
        };
        match refusal {
            None => w.reported = None,
            Some((reason, report)) => {
                let refused = Some((found, reason));
                if report && w.reported != refused {
                    events.extend(refused.iter().map(|(_, reason)| Event::Refused {
                        cert: self.files.cert.clone(),
                        reason: reason.clone(),
                    }));
                    w.reported = refused;
                }
            }
        }
        events.extend(w.expiry(now));
        events
    }

    /// Logs the pair in use, then reads its files at once and `every` so often on a thread of
    /// its own, which ends once the pair and its configurations are dropped.
    pub fn watch(
        self: &Arc<Self>,
        every: Duration,
        mut log: impl FnMut(Event) + Send + 'static,
    ) -> std::io::Result<()> {
        let shown = {
            let w = self.watched.lock().unwrap_or_else(|e| e.into_inner());
            w.leaf.shown()
        };
        log(Event::PickedUp(shown));
        let pair = Arc::downgrade(self);
        thread::Builder::new()
            .name("flaminio-certs".into())
            .spawn(move || {
                while let Some(p) = pair.upgrade() {
                    p.reload(SystemTime::now()).into_iter().for_each(&mut log);
                    drop(p);
                    thread::sleep(every);
                }
            })?;
        Ok(())
    }
}

impl Watched {
    /// The warning due at `now` about the pair in use, if any.
    fn expiry(&mut self, now: i64) -> Option<Event> {
        let left = self.leaf.not_after - now;
        if left <= 0 {
            let first = !std::mem::replace(&mut self.expired, true);
            return first.then(|| Event::Expired(self.leaf.shown()));
        }
        let life = (self.leaf.not_after - self.leaf.not_before).max(1);
        let twelfths = left.saturating_mul(12) / life;
        // More may be left than at the last warning, once a clock that ran ahead is corrected:
        // the warnings are then due again.
        self.expired = false;
        if twelfths >= self.warned {
            self.warned = twelfths.min(FIRST_WARNING);
            return None;
        }
        self.warned = twelfths;
        Some(Event::ExpiresSoon(self.leaf.shown()))
    }
}

/// The negotiated ALPN must be exactly `flaminio-repl/4`.
pub fn identity_alpn_ok(protocol: Option<&[u8]>) -> bool {
    protocol == Some(crate::frame::ALPN_V4)
}

/// The identity of a peer whose certificate chain the handshake verified, in `trust_domain`.
pub fn peer_identity(
    certs: Option<&[CertificateDer<'_>]>,
    trust_domain: &str,
) -> Result<Identity, IdError> {
    let leaf = certs
        .and_then(|c| c.first())
        .ok_or_else(|| IdError::BadCert("no peer certificate".into()))?;
    let id = identity::from_cert(leaf.as_ref())?;
    if id.trust_domain() != trust_domain {
        return Err(IdError::BadId(id.to_string()));
    }
    Ok(id)
}
