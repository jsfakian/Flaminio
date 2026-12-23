//! A certificate authority, and TLS servers for the client on loopback.
#![allow(dead_code)] // each test file uses some of it

use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicU32, Ordering};
use std::time::Duration;

use flaminio_metaclient::Config;
use flaminio_net::tls::Files;
use rcgen::{
    BasicConstraints, CertificateParams, ExtendedKeyUsagePurpose, IsCa, Issuer, KeyPair, SanType,
};
use tokio::net::{TcpListener, TcpStream};
use tokio_rustls::TlsAcceptor;
use tokio_rustls::rustls::ServerConfig;
use tokio_rustls::server::TlsStream;
use tokio_stream::wrappers::ReceiverStream;

pub const TD: &str = "lab";
pub const META: &str = "spiffe://lab/flaminio/node/m/meta";
pub const IO: &str = "spiffe://lab/flaminio/node/fl-a/io";

pub struct Ca {
    params: CertificateParams,
    key: KeyPair,
    dir: PathBuf,
}

impl Drop for Ca {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

impl Ca {
    pub fn new() -> Self {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let n = NEXT.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("flaminio-meta-{}-{n}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let mut params = CertificateParams::new(Vec::<String>::new()).unwrap();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        let key = KeyPair::generate().unwrap();
        let pem = params.self_signed(&key).unwrap().pem();
        std::fs::write(dir.join("ca.crt"), pem).unwrap();
        Self { params, key, dir }
    }

    /// Issues a pair for `uri` at 127.0.0.1 and ::1 to `name`'s files, with a given serial.
    pub fn issue(&self, name: &str, uri: &str, serial: u64) -> Files {
        let mut params = CertificateParams::new(Vec::<String>::new()).unwrap();
        params.serial_number = Some(serial.into());
        params.subject_alt_names = vec![
            SanType::URI(uri.try_into().unwrap()),
            SanType::IpAddress(std::net::Ipv4Addr::LOCALHOST.into()),
            SanType::IpAddress(std::net::Ipv6Addr::LOCALHOST.into()),
        ];
        params.extended_key_usages = vec![
            ExtendedKeyUsagePurpose::ServerAuth,
            ExtendedKeyUsagePurpose::ClientAuth,
        ];
        let key = KeyPair::generate().unwrap();
        let cert = params
            .signed_by(&key, &Issuer::from_params(&self.params, &self.key))
            .unwrap();
        let files = Files {
            cert: self.dir.join(format!("{name}.crt")),
            key: self.dir.join(format!("{name}.key")),
            ca: self.dir.join("ca.crt"),
        };
        std::fs::write(&files.cert, cert.pem()).unwrap();
        std::fs::write(&files.key, key.serialize_pem()).unwrap();
        files
    }
}

pub fn config(client: &Files, endpoints: Vec<String>, timeout: Duration) -> Config {
    Config {
        endpoints,
        tls: client.pair().unwrap().client_config(&[b"h2"]).unwrap(),
        trust_domain: TD.into(),
        timeout,
    }
}

/// Accepts connections and handshakes, each on its own task, for `serve_with_incoming`. `seen`
/// is told of each finished handshake.
pub fn incoming(
    listener: TcpListener,
    tls: Arc<ServerConfig>,
    seen: impl Fn(&TlsStream<TcpStream>) + Send + Sync + 'static,
) -> ReceiverStream<std::io::Result<TlsStream<TcpStream>>> {
    let (tx, rx) = tokio::sync::mpsc::channel(16);
    let (acceptor, seen) = (TlsAcceptor::from(tls), Arc::new(seen));
    tokio::spawn(async move {
        while let Ok((tcp, _)) = listener.accept().await {
            let (tx, acceptor, seen) = (tx.clone(), acceptor.clone(), seen.clone());
            tokio::spawn(async move {
                if let Ok(tls) = acceptor.accept(tcp).await {
                    seen(&tls);
                    let _ = tx.send(Ok(tls)).await;
                }
            });
        }
    });
    ReceiverStream::new(rx)
}
