use std::time::Duration;

use argon2::{Algorithm, Argon2, Params, Version};
use aws_lc_rs::hmac;
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use serde::{Deserialize, Serialize};
use tokio::time::timeout;

use crate::client::{Client, Options, Target, Tries};
use crate::error::{Error, Executed, Fault, Retry};
use crate::ident::{Address, Identity, PublicKey, split_host_port};
use crate::link::Conn;
use crate::wire;

const LETTERS: &str = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"; // without the ones that look alike
const LENGTH: usize = 8;
const PLATE: usize = 4; // what may follow it is for a relay
const PATIENCE: Duration = Duration::from_secs(30); // a small machine needs a while to check a code

/// A host that this client was introduced to.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub struct Paired {
    /// The address with the proven key. Save it.
    pub address: Address,
    /// The name that the host gives itself, with only letters, digits, `-` and
    /// `_`.
    pub name: String,
}

/// Introduces this client to a host with the code that `access pair` shows there.
///
/// `at` is `host` or `host:port`, and `name` is what the host should call this
/// client. If this succeeds, both sides know each other's keys, and nobody in the
/// middle could have changed them. After `connection_lost`, call it again with
/// the same code. The host then accepts it a second time from this identity.
pub async fn pair(identity: &Identity, at: &str, code: &str, name: &str) -> Result<Paired, Error> {
    let code = parse(code).ok_or_else(|| Error::refuse("bad_request", "a pairing code looks like ABCD-2345"))?;
    let (host, port) = split_host_port(at)?;
    // No early data: the proof needs a complete handshake.
    let options = Options { early_data: false, ..Options::default() };
    let target = Target { host, port, key: None };
    let client = Client::to(identity.clone(), target, options);
    let mut tries = Tries::new(client.0.opts.retry_for);
    let r = loop {
        let (fault, conn) = match client.connect().await {
            Ok(conn) => match attempt(&client, &conn, &code, name, &mut tries).await {
                Ok(done) => break done,
                Err(f) => (f, Some(conn)),
            },
            Err(f) => (f, None),
        };
        tries.after(fault, conn.as_ref()).await?;
    };
    client.close().await;
    Ok(Paired { address: Address::new(r.0, at)?, name: r.1 })
}

/// Reads a code the way people type it. Anything else is an error, because
/// leaving out strange characters could turn a typo into a wasted attempt. The
/// end that helps a relay to find the machine is dropped.
fn parse(s: &str) -> Option<String> {
    let s: String = s.chars().filter(|c| !matches!(c, '-' | ' ')).map(|c| c.to_ascii_uppercase()).collect();
    let fits = s.len() == LENGTH || s.len() == LENGTH + PLATE;
    (fits && s.chars().all(|c| LETTERS.contains(c))).then(|| s[..LENGTH].to_owned())
}

/// What the ends of one connection send to prove that they know the code.
/// Someone in the middle has two connections, and so two different salts.
struct Proof {
    key: hmac::Key,
    keys: String,
}

impl Proof {
    fn new(code: &str, salt: &[u8; 32], host: &PublicKey, client: &PublicKey) -> Option<Proof> {
        let mut key = [0; 32];
        // The code has only 40 bits, so each guess must be expensive.
        let argon = Argon2::new(Algorithm::Argon2id, Version::V0x13, Params::new(64 << 10, 3, 4, Some(32)).ok()?);
        argon.hash_password_into(code.as_bytes(), salt, &mut key).ok()?;
        Some(Proof { key: hmac::Key::new(hmac::HMAC_SHA256, &key), keys: format!("{host}\n{client}") })
    }

    fn text(&self, who: &str) -> String {
        format!("access pair {who}\n{}", self.keys)
    }

    fn of(&self, who: &str) -> String {
        URL_SAFE_NO_PAD.encode(hmac::sign(&self.key, self.text(who).as_bytes()))
    }

    /// Compares in constant time.
    fn check(&self, who: &str, proof: &str) -> bool {
        URL_SAFE_NO_PAD.decode(proof).is_ok_and(|p| hmac::verify(&self.key, self.text(who).as_bytes(), &p).is_ok())
    }
}

#[derive(Serialize, Deserialize)]
struct Message {
    proof: String,
    #[serde(default)]
    name: String,
}

async fn attempt(
    client: &Client,
    conn: &Conn,
    code: &str,
    name: &str,
    tries: &mut Tries,
) -> Result<(PublicKey, String), Fault> {
    let internal = |what: &str| Fault::Final(Error::refuse("internal", what));
    let (Some(host), Some(salt)) = (conn.peer(), conn.exporter()) else {
        return Err(internal("this connection cannot be used to pair"));
    };
    let (own, code) = (client.public_key(), code.to_owned());
    // This takes a moment, on purpose, so it must not hold up other tasks.
    let proof = tokio::task::spawn_blocking(move || Proof::new(&code, &salt, &host, &own)).await;
    let proof = proof.ok().flatten().ok_or_else(|| internal("the proof cannot be computed"))?;
    let params = wire::raw(&Message { proof: proof.of("client"), name: name.into() }).map_err(Fault::Final)?;
    // The proof is different on every connection, so the id must be too.
    tries.sending();
    let exchange = async {
        let (mut tx, mut rx) = client.request(conn, "pair", &wire::new_id(), &params).await?;
        tx.finish();
        rx.event().await?.read::<Message>()
    };
    let answer = timeout(PATIENCE, exchange).await;
    // Not worth another try, which would only wait as long again.
    let silent = || Error::new("connection_lost", "the host does not answer", Executed::Unknown, Retry::SameId);
    let answer = answer.unwrap_or_else(|_| Err(Fault::Final(silent())))?;
    if !proof.check("host", &answer.proof) {
        let what = "that machine does not know the code, so it is not the one you want";
        return Err(Fault::Final(Error::new("pair_failed", what, Executed::Unknown, Retry::Never)));
    }
    Ok((host, short(&answer.name)))
}

/// Makes a machine's name safe to show, store and type.
fn short(s: &str) -> String {
    let first = s.split('.').next().unwrap_or_default();
    let s: String = first.chars().map(|c| if c.is_ascii_alphanumeric() || c == '_' { c } else { '-' }).collect();
    let s: String = s.trim_matches('-').chars().take(40).collect();
    if s.is_empty() { "machine".into() } else { s }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn codes() {
        assert_eq!(parse(" abcd-2345").unwrap(), "ABCD2345");
        assert_eq!(parse("abcd-2345-r4fw").unwrap(), "ABCD2345"); // the end is for a relay
        for bad in [
            "",
            "ABCD-234",
            "ABCD-23456",
            "ABCD-2345-R4",
            "ABCD-2345-R4444",
            "ABCD-2340",
            "ABCD_2345",
            "ABCD-234I",
            "ÀBCD-2345",
        ] {
            assert!(parse(bad).is_none(), "{bad}");
        }
    }

    #[test]
    fn names() {
        assert_eq!(short("robot.local"), "robot");
        assert_eq!(short("Zoë's\u{1b}[31m Mac"), "Zo--s--31m-Mac");
        assert_eq!(short(""), "machine");
        assert_eq!(short(&"x".repeat(99)).len(), 40);
    }

    /// Checked with another implementation:
    /// `openssl kdf -keylen 32 -kdfopt pass:ABCD2345 -kdfopt hexsalt:$(printf '07%.0s' {1..32}) -kdfopt iter:3
    /// -kdfopt memcost:65536 -kdfopt lanes:4 ARGON2ID`, then `openssl dgst -sha256 -mac HMAC`.
    #[test]
    fn proofs() {
        let (host, client) = (PublicKey::from_bytes([1; 32]), PublicKey::from_bytes([2; 32]));
        let p = Proof::new("ABCD2345", &[7; 32], &host, &client).unwrap();
        assert_eq!(p.of("client"), "YMHsIK4y5JaUY0rlB-mG_tqRWP9wZMCm459tprW3qMg");
        assert_eq!(p.of("host"), "NbLb2hLlE-bzfzmlMlOBPVExVENUvVINT2MSsK_tgdU");
        assert!(p.check("host", &p.of("host")));
        assert!(!p.check("host", &p.of("client")) && !p.check("host", "") && !p.check("host", "?"));
    }

    /// Someone who does not know the code can only send our own proof back. This
    /// one is also as slow as a small machine, which must not cause a second try.
    #[tokio::test]
    async fn a_slow_stranger_at_the_address() {
        let host = crate::testing::Fake::start(|mut a| async move {
            tokio::time::sleep(Duration::from_secs(11)).await;
            let answer = serde_json::json!({"type": "result", "result": {"proof": a.params["proof"], "name": "robot"}});
            a.frame(wire::EVENT, answer.to_string().as_bytes()).await;
            a.tx.finish().ok();
            a.tx.stopped().await.ok();
        });
        let at = format!("127.0.0.1:{}", host.address.port());
        let e = pair(&Identity::generate().unwrap(), &at, "ABCD-2345", "laptop").await.unwrap_err();
        assert_eq!((e.code.as_str(), e.retry), ("pair_failed", Retry::Never));
        assert_eq!(host.requests.load(std::sync::atomic::Ordering::SeqCst), 1);
    }
}
