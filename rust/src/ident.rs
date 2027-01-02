//! Keys, addresses, certificates and the files in `~/.access`.

use std::collections::BTreeMap;
use std::fmt;
use std::io::{ErrorKind, Write};
use std::path::{Path, PathBuf};
use std::str::FromStr;
use std::sync::{Arc, OnceLock};

use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use aws_lc_rs::signature::{Ed25519KeyPair, KeyPair};
use base64::Engine;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::crypto::{CryptoProvider, verify_tls13_signature};
use rustls::pki_types::pem::PemObject;
use rustls::pki_types::{CertificateDer, PrivatePkcs8KeyDer, ServerName, UnixTime};
use rustls::{CertificateError, DigitallySignedStruct, SignatureScheme};
use serde::Deserialize;

use crate::error::{Error, Executed, Retry};
use crate::wire;

const KEY_PREFIX: &str = "ed25519:";
/// What comes before the 32 bytes of an Ed25519 key in its DER form.
const SPKI: &[u8] = &[0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00];
const PKCS8: &[u8] = &[0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04, 0x20];

/// The public key of a machine, written `ed25519:` and base64url.
#[derive(Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct PublicKey([u8; 32]);

impl PublicKey {
    /// Wraps the 32 bytes of an Ed25519 public key.
    pub fn from_bytes(b: [u8; 32]) -> PublicKey {
        PublicKey(b)
    }

    /// Returns the 32 bytes of the key.
    pub fn as_bytes(&self) -> &[u8; 32] {
        &self.0
    }

    fn of(cert: &CertificateDer<'_>) -> Result<PublicKey, rustls::Error> {
        let spki = rustls::server::ParsedCertificate::try_from(cert)?.subject_public_key_info();
        let key = spki.strip_prefix(SPKI).and_then(|k| k.try_into().ok());
        key.map(PublicKey).ok_or(rustls::Error::InvalidCertificate(CertificateError::BadEncoding))
    }
}

impl fmt::Display for PublicKey {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{KEY_PREFIX}{}", URL_SAFE_NO_PAD.encode(self.0))
    }
}

impl fmt::Debug for PublicKey {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        fmt::Display::fmt(self, f)
    }
}

impl FromStr for PublicKey {
    type Err = Error;
    fn from_str(s: &str) -> Result<PublicKey, Error> {
        let raw = s.strip_prefix(KEY_PREFIX).and_then(|b| URL_SAFE_NO_PAD.decode(b).ok());
        let key = raw.and_then(|b| b.try_into().ok());
        key.map(PublicKey)
            .ok_or_else(|| Error::refuse("bad_request", "a key must be ed25519: and 43 characters of base64url"))
    }
}

/// This machine's key pair. Hosts recognize a client by its public key.
#[derive(Clone)]
pub struct Identity(Arc<Keys>);

struct Keys {
    public: PublicKey,
    pkcs8: PrivatePkcs8KeyDer<'static>,
    cert: CertificateDer<'static>,
}

impl fmt::Debug for Identity {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "Identity({})", self.0.public) // never the private key
    }
}

impl Identity {
    /// Makes a new random key pair that exists only in memory.
    pub fn generate() -> Result<Identity, Error> {
        let mut seed = [0; 32];
        SystemRandom::new()
            .fill(&mut seed)
            .map_err(|_| Error::refuse("internal", "the system has no random numbers"))?;
        Identity::from_pkcs8([PKCS8, &seed].concat().into())
    }

    /// Reads a PKCS#8 PEM key file. Creates it if it is missing.
    ///
    /// On Unix it refuses a file that other users can read.
    pub fn load_or_create(path: impl AsRef<Path>) -> Result<Identity, Error> {
        let path = path.as_ref();
        let fail = |what: &dyn fmt::Display| Error::refuse("bad_identity", format!("{}: {what}", path.display()));
        let pem = match std::fs::read(path) {
            Ok(b) => b,
            Err(e) if e.kind() == ErrorKind::NotFound => {
                let id = Identity::generate()?;
                if let Some(dir) = path.parent() {
                    private_dir(dir).map_err(|e| fail(&e))?;
                }
                return match create_private(path, id.pem().as_bytes()) {
                    Ok(()) => Ok(id),
                    // Another process won the race.
                    Err(e) if e.kind() == ErrorKind::AlreadyExists => Identity::load_or_create(path),
                    Err(e) => Err(fail(&e)),
                };
            }
            Err(e) => return Err(fail(&e)),
        };
        #[cfg(unix)] // Windows has no mode bits. There the profile folder protects the key.
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(path).map_err(|e| fail(&e))?.permissions().mode();
            if mode & 0o077 != 0 {
                return Err(fail(&"other users can read this key; run chmod 600"));
            }
        }
        let der = PrivatePkcs8KeyDer::from_pem_slice(&pem).map_err(|_| fail(&"not a PKCS#8 PEM file"))?;
        Identity::from_pkcs8(der).map_err(|e| fail(&e.message))
    }

    fn from_pkcs8(pkcs8: PrivatePkcs8KeyDer<'static>) -> Result<Identity, Error> {
        let pair = Ed25519KeyPair::from_pkcs8_maybe_unchecked(pkcs8.secret_pkcs8_der());
        let pair = pair.map_err(|_| Error::refuse("bad_identity", "not an Ed25519 key"))?;
        let mut public = [0; 32];
        public.copy_from_slice(pair.public_key().as_ref());
        let cert = self_signed(&pair, &public).into();
        Ok(Identity(Arc::new(Keys { public: PublicKey(public), pkcs8, cert })))
    }

    fn pem(&self) -> String {
        // 48 bytes make exactly one line.
        let b = STANDARD.encode(self.0.pkcs8.secret_pkcs8_der());
        format!("-----BEGIN PRIVATE KEY-----\n{b}\n-----END PRIVATE KEY-----\n")
    }

    #[cfg(test)]
    pub(crate) fn certificate(&self) -> (CertificateDer<'static>, PrivatePkcs8KeyDer<'static>) {
        (self.0.cert.clone(), self.0.pkcs8.clone_key())
    }

    /// Returns the public key, which hosts must list.
    pub fn public_key(&self) -> PublicKey {
        self.0.public
    }

    /// Settings for a connection to the host with this key, or to any host while
    /// pairing. The host's real key ends up in the second value.
    pub(crate) fn tls(
        &self,
        pin: Option<PublicKey>,
        tickets: Option<&Tickets>,
    ) -> Result<(rustls::ClientConfig, Arc<Peer>), Error> {
        let peer = Arc::new(Peer { want: pin, got: OnceLock::new() });
        let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
        let verifier = Pin { peer: peer.clone(), provider: provider.clone() };
        let chain = vec![self.0.cert.clone()];
        let conf = rustls::ClientConfig::builder_with_provider(provider)
            .with_protocol_versions(&[&rustls::version::TLS13])
            .map(|b| b.dangerous().with_custom_certificate_verifier(Arc::new(verifier)))
            .and_then(|b| b.with_client_auth_cert(chain, self.0.pkcs8.clone_key().into()));
        let mut conf = conf.map_err(|e| Error::refuse("bad_identity", e.to_string()))?;
        conf.alpn_protocols = vec![wire::ALPN.to_vec()];
        conf.enable_early_data = tickets.is_some();
        conf.resumption = tickets.map_or_else(rustls::client::Resumption::disabled, |t| t.0.clone());
        Ok((conf, peer))
    }
}

/// The session tickets of one client for one host. Sharing them any wider would
/// let a ticket stand in for the check of a different key.
pub(crate) struct Tickets(rustls::client::Resumption);

impl Tickets {
    pub(crate) fn new() -> Tickets {
        Tickets(rustls::client::Resumption::in_memory_sessions(4))
    }
}

/// The key that the other side must have, and the one that it presented. After a
/// resumed session there is none, because the ticket already proves the key.
#[derive(Debug)]
pub(crate) struct Peer {
    want: Option<PublicKey>,
    got: OnceLock<PublicKey>,
}

impl Peer {
    pub(crate) fn key(&self) -> Option<PublicKey> {
        self.got.get().copied()
    }

    /// Tells a wrong key, which is final, from a connection that failed.
    pub(crate) fn mismatch(&self) -> Option<Error> {
        let (want, got) = (self.want?, self.key()?);
        let what = format!("the address says {want}, but the host has {got}");
        (want != got).then(|| Error::new("host_key_mismatch", what, Executed::No, Retry::Never))
    }
}

/// Replaces the usual checks of names and issuers with a comparison of keys. The
/// signature over the handshake, which proves the key, is checked as always.
#[derive(Debug)]
struct Pin {
    peer: Arc<Peer>,
    provider: Arc<CryptoProvider>,
}

impl ServerCertVerifier for Pin {
    fn verify_server_cert(
        &self,
        cert: &CertificateDer<'_>,
        _: &[CertificateDer<'_>],
        _: &ServerName<'_>,
        _: &[u8],
        _: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        let got = PublicKey::of(cert)?;
        self.peer.got.get_or_init(|| got);
        if self.peer.mismatch().is_some() {
            return Err(rustls::Error::InvalidCertificate(CertificateError::ApplicationVerificationFailure));
        }
        Ok(ServerCertVerified::assertion())
    }

    fn verify_tls12_signature(
        &self,
        _: &[u8],
        _: &CertificateDer<'_>,
        _: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        Err(rustls::Error::General("Access needs TLS 1.3".into()))
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        verify_tls13_signature(message, cert, dss, &self.provider.signature_verification_algorithms)
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        vec![SignatureScheme::ED25519]
    }
}

/// Builds the certificate that carries our key. Names and dates in it mean
/// nothing, so it is the same few fields every time.
fn self_signed(pair: &Ed25519KeyPair, public: &[u8; 32]) -> Vec<u8> {
    const ED25519: &[u8] = &[0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70];
    const NAME: &[u8] = b"\x30\x0e\x31\x0c\x30\x0a\x06\x03\x55\x04\x03\x0c\x03axs"; // CN=axs
    const DATES: &[u8] = b"\x30\x20\x17\x0d200101000000Z\x18\x0f21200101000000Z";
    const HEAD: &[u8] = &[0xa0, 0x03, 0x02, 0x01, 0x02, 0x02, 0x01, 0x01]; // version 3, serial 1
    let sequence = |parts: &[&[u8]]| {
        let body = parts.concat();
        let n = body.len();
        let head = if n < 128 { vec![0x30, n as u8] } else { vec![0x30, 0x81, n as u8] }; // all of it is 204 bytes
        [head, body].concat()
    };
    let signed = sequence(&[HEAD, ED25519, NAME, DATES, NAME, SPKI, public]);
    let signature = pair.sign(&signed);
    sequence(&[&signed, ED25519, &[0x03, 0x41, 0x00], signature.as_ref()])
}

/// Where a host is and which key it has: `access://KEY@host:port`.
///
/// The key is part of the address, so there is never a question whether to trust
/// a host on first contact.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct Address {
    key: PublicKey,
    host: String,
    port: u16,
}

impl Address {
    /// Joins a key and a place. `at` is `host`, `host:port` or `[ipv6]:port`.
    pub fn new(key: PublicKey, at: &str) -> Result<Address, Error> {
        let (host, port) = split_host_port(at)?;
        Ok(Address { key, host, port })
    }

    /// Returns the key that the host must have.
    pub fn key(&self) -> PublicKey {
        self.key
    }

    /// Returns the host name or IP address, without brackets.
    pub fn host(&self) -> &str {
        &self.host
    }

    /// Returns the port, used for both UDP and TCP.
    pub fn port(&self) -> u16 {
        self.port
    }
}

impl fmt::Display for Address {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let key = URL_SAFE_NO_PAD.encode(self.key.0);
        if self.host.contains(':') {
            write!(f, "access://{key}@[{}]:{}", self.host.replace('%', "%25"), self.port)
        } else {
            write!(f, "access://{key}@{}:{}", self.host, self.port)
        }
    }
}

impl FromStr for Address {
    type Err = Error;
    fn from_str(s: &str) -> Result<Address, Error> {
        let shape = || Error::refuse("bad_request", "an address looks like access://KEY@host:port");
        let (key, at) = s
            .strip_prefix("access://")
            .or_else(|| s.strip_prefix("axs://"))
            .and_then(|s| s.split_once('@'))
            .ok_or_else(shape)?;
        let at = at.split(['/', '?', '#']).next().unwrap_or(at);
        Address::new(format!("{KEY_PREFIX}{key}").parse()?, at)
    }
}

pub(crate) fn split_host_port(at: &str) -> Result<(String, u16), Error> {
    let wrong = || Error::refuse("bad_request", format!("{at:?} is not host, host:port or [ipv6]:port"));
    let (host, port) = if let Some(rest) = at.strip_prefix('[') {
        let (host, port) = rest.split_once(']').ok_or_else(wrong)?;
        (host.replace("%25", "%"), port.strip_prefix(':').or(port.is_empty().then_some("")).ok_or_else(wrong)?)
    } else if at.matches(':').count() > 1 {
        (at.to_owned(), "") // an IPv6 address on its own
    } else {
        let (host, port) = at.split_once(':').unwrap_or((at, ""));
        (host.to_owned(), port)
    };
    if host.is_empty() || host.contains(|c: char| c.is_control() || c.is_whitespace() || c == '@') {
        return Err(wrong());
    }
    let port = if port.is_empty() { wire::DEFAULT_PORT } else { port.parse().map_err(|_| wrong())? };
    Ok((host, port))
}

/// A machine that was saved under a name, as `access host add` and `access pair` do.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub struct SavedHost {
    /// Where it is and which key it has.
    pub address: Address,
    /// A command whose input and output reach the host, such as
    /// `ssh robot access pipe`. Empty if it is reached directly.
    pub via: Vec<String>,
}

/// The folder with this machine's key and saved hosts, usually `~/.access`.
#[derive(Debug, Clone)]
pub struct Home(PathBuf);

impl Home {
    /// The folder that the `access` command uses: `$ACCESS_HOME`, legacy `$AXS_HOME`, an existing `~/.axs` or `~/.access`.
    pub fn user() -> Result<Home, Error> {
        if let Some(h) =
            std::env::var_os("ACCESS_HOME").or_else(|| std::env::var_os("AXS_HOME")).filter(|h| !h.is_empty())
        {
            return Ok(Home(h.into()));
        }
        let home = std::env::home_dir().filter(|h| !h.as_os_str().is_empty());
        let home = home.ok_or_else(|| Error::refuse("bad_identity", "this user has no home folder"))?;
        let old = home.join(".axs");
        if matches!(old.symlink_metadata(), Err(e) if e.kind() == std::io::ErrorKind::NotFound) {
            Ok(Home(home.join(".access")))
        } else {
            Ok(Home(old))
        }
    }

    /// Uses another folder.
    pub fn at(path: impl Into<PathBuf>) -> Home {
        Home(path.into())
    }

    /// Reads this machine's key. Creates it on first use.
    pub fn identity(&self) -> Result<Identity, Error> {
        Identity::load_or_create(self.0.join("id_ed25519"))
    }

    /// Lists the saved hosts by name. An entry that makes no sense is left out.
    pub fn hosts(&self) -> Result<BTreeMap<String, SavedHost>, Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Entry {
            Address(String), // as early versions wrote it
            Full {
                addr: String,
                #[serde(default)]
                via: Option<Vec<String>>,
            },
        }
        let path = self.0.join("hosts.json");
        let fail = |e: &dyn fmt::Display| Error::refuse("bad_hosts_file", format!("{}: {e}", path.display()));
        let raw = match std::fs::read(&path) {
            Ok(b) => b,
            Err(e) if e.kind() == ErrorKind::NotFound => return Ok(BTreeMap::new()),
            Err(e) => return Err(fail(&e)),
        };
        let all: BTreeMap<String, serde_json::Value> = serde_json::from_slice(&raw).map_err(|e| fail(&e))?;
        let read = |v| {
            let (addr, via) = match serde_json::from_value(v).ok()? {
                Entry::Address(a) => (a, None),
                Entry::Full { addr, via } => (addr, via),
            };
            Some(SavedHost { address: addr.parse().ok()?, via: via.unwrap_or_default() })
        };
        Ok(all.into_iter().filter_map(|(name, v)| Some((name, read(v)?))).collect())
    }

    /// Finds a host by its saved name or its `access://` address.
    pub fn host(&self, name: &str) -> Result<SavedHost, Error> {
        if name.starts_with("access://") || name.starts_with("axs://") {
            return Ok(SavedHost { address: name.parse()?, via: Vec::new() });
        }
        let found = self.hosts()?.remove(name);
        found.ok_or_else(|| Error::refuse("unknown_host", format!("no host is saved as {name:?}")))
    }
}

fn private_dir(dir: &Path) -> std::io::Result<()> {
    let mut b = std::fs::DirBuilder::new();
    b.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut b, 0o700);
    b.create(dir)
}

fn create_private(path: &Path, body: &[u8]) -> std::io::Result<()> {
    let mut o = std::fs::OpenOptions::new();
    o.write(true).create_new(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut o, 0o600);
    let mut f = o.open(path)?;
    f.write_all(body)?;
    f.sync_all()
}

#[cfg(test)]
mod tests {
    use super::*;

    const KEY: &str = "11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"; // RFC 8032, test 1

    #[test]
    fn addresses() {
        let show = |s: &str| s.parse::<Address>().map(|a| (a.host().to_owned(), a.port(), a.to_string()));
        let full = |at: &str| format!("access://{KEY}@{at}");
        for (at, host, port, back) in [
            ("robot", "robot", 7422, "robot:7422"),
            ("robot:1", "robot", 1, "robot:1"),
            ("[::1]:9", "::1", 9, "[::1]:9"),
            ("[::1]", "::1", 7422, "[::1]:7422"),
            ("[fe80::1%25en0]:9", "fe80::1%en0", 9, "[fe80::1%25en0]:9"),
            ("robot:1/", "robot", 1, "robot:1"),
        ] {
            assert_eq!(show(&full(at)).unwrap(), (host.to_owned(), port, full(back)), "{at}");
        }
        for at in ["", ":1", "robot:x", "robot:70000", "[::1", "[::1]9", "a b", "a@b"] {
            assert!(show(&full(at)).is_err(), "{at}");
        }
        assert!(show("https://x@y").is_err());
        assert!(show("access://robot:1").is_err());
        assert!(show(&format!("access://{}@robot", &KEY[1..])).is_err());
    }

    #[test]
    fn keys() {
        let k: PublicKey = format!("ed25519:{KEY}").parse().unwrap();
        assert_eq!(k.to_string(), format!("ed25519:{KEY}"));
        assert!(KEY.parse::<PublicKey>().is_err());
        assert!(format!("ed25519:{KEY}=").parse::<PublicKey>().is_err());
        // The last character has unused bits, which must be zero, or one key has several names.
        assert!(format!("ed25519:{}p", &KEY[..42]).parse::<PublicKey>().is_err());
    }

    #[test]
    fn certificate_carries_the_key() {
        let id = Identity::generate().unwrap();
        assert_eq!(PublicKey::of(&id.0.cert).unwrap(), id.public_key());
        assert!(PublicKey::of(&b"nonsense".to_vec().into()).is_err());
    }

    #[test]
    fn key_file() {
        let dir = crate::testing::Dir::new();
        let path = dir.path().join("new/id_ed25519");
        let id = Identity::load_or_create(&path).unwrap();
        assert_eq!(Identity::load_or_create(&path).unwrap().public_key(), id.public_key());
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = |p: &Path| std::fs::metadata(p).unwrap().permissions().mode() & 0o777;
            assert_eq!((mode(&path), mode(path.parent().unwrap())), (0o600, 0o700));
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o640)).unwrap();
            assert!(Identity::load_or_create(&path).unwrap_err().message.contains("chmod 600"));
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        }
        std::fs::write(&path, "nonsense").unwrap();
        assert!(Identity::load_or_create(&path).unwrap_err().is("bad_identity"));
    }

    #[test]
    fn hosts_file() {
        let dir = crate::testing::Dir::new();
        let home = Home::at(dir.path());
        assert!(home.hosts().unwrap().is_empty());
        assert!(home.host("robot").unwrap_err().is("unknown_host"));
        let json = format!(
            r#"{{"old":"axs://{KEY}@old:1", "robot":{{"addr":"access://{KEY}@robot:2","ssh":["robot"],"trust":true}},
                "far":{{"addr":"access://{KEY}@far:3","via":["ssh","far","access","pipe"]}}, "broken":{{"addr":"?"}}, "later":7}}"#
        );
        std::fs::write(dir.path().join("hosts.json"), json).unwrap();
        assert_eq!(home.hosts().unwrap().keys().collect::<Vec<_>>(), ["far", "old", "robot"]);
        assert_eq!(home.host("old").unwrap().address.port(), 1);
        assert_eq!(home.host("robot").unwrap().address.host(), "robot");
        assert_eq!(home.host("far").unwrap().via, ["ssh", "far", "access", "pipe"]);
        assert_eq!(home.host(&format!("access://{KEY}@x")).unwrap().address.port(), 7422);
        std::fs::write(dir.path().join("hosts.json"), "{").unwrap();
        assert!(home.hosts().unwrap_err().is("bad_hosts_file"));
    }
}
