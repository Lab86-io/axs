use std::collections::HashMap;
use std::io;
use std::net::SocketAddr;
use std::time::Duration;

use serde::Deserialize;
use tokio::net::UdpSocket;
use tokio::time::{Instant, sleep_until, timeout_at};

use crate::command::safe;
use crate::error::Error;
use crate::ident::PublicKey;
use crate::wire;

const ASK: &[u8] = b"\x00access who 0\n";
const ANSWER: &[u8] = b"\x01access who 0\n";
/// An answer is never longer than the question, so that nobody can use hosts to
/// flood someone else.
const SIZE: usize = 512;
/// When to ask, in milliseconds. Packets get lost, and phones sleep.
const TIMES: [u64; 6] = [0, 150, 350, 700, 1200, 2000];

/// A host that answered [`who`].
///
/// This proves nothing. Anyone on the network can answer with any name and any
/// key. Do not trust the key unless a person confirmed it, or the network itself
/// proves who has the address, as a tailnet does.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[non_exhaustive]
pub struct Found {
    /// The name that the host gives itself.
    #[serde(default, deserialize_with = "safe")]
    pub name: String,
    /// The key that it claims to have.
    #[serde(deserialize_with = "key")]
    pub key: PublicKey,
    /// Its software, such as `access/0.7.0`.
    #[serde(default, deserialize_with = "safe")]
    pub software: String,
    /// Whether it waits for a pairing code now. See [`pair`](crate::pair).
    #[serde(default)]
    pub pairing: bool,
    /// Where the answer came from.
    #[serde(skip, default = "nowhere")]
    pub at: SocketAddr,
}

fn key<'a, D: serde::Deserializer<'a>>(d: D) -> Result<PublicKey, D::Error> {
    String::deserialize(d)?.parse().map_err(serde::de::Error::custom)
}

fn nowhere() -> SocketAddr {
    ([0, 0, 0, 0], 0).into()
}

/// Asks at these addresses which hosts are there, for the given time.
///
/// An address may be a broadcast address, such as `192.168.1.255:7422`. One that
/// cannot be reached is skipped. Returns one answer per address, sorted by name.
pub async fn who(at: &[SocketAddr], wait: Duration) -> Result<Vec<Found>, Error> {
    let failed = |e: io::Error| Error::refuse("unreachable", e.to_string());
    let (v4, v6): (Vec<_>, Vec<_>) = at.iter().partition(|a| a.is_ipv4());
    let (a, b) = tokio::join!(ask("0.0.0.0:0", v4, wait), ask("[::]:0", v6, wait));
    let mut found = a.map_err(failed)?;
    found.extend(b.map_err(failed)?);
    let mut found: Vec<Found> = found.into_values().collect();
    found.sort_by(|a, b| (&a.name, a.at).cmp(&(&b.name, b.at)));
    Ok(found)
}

async fn ask(from: &str, to: Vec<SocketAddr>, wait: Duration) -> io::Result<HashMap<SocketAddr, Found>> {
    let mut found = HashMap::new();
    if to.is_empty() {
        return Ok(found);
    }
    let socket = UdpSocket::bind(from).await?;
    socket.set_broadcast(true).ok();
    let nonce = wire::random::<8>();
    let mut question = [ASK, &nonce].concat();
    question.resize(SIZE, 0);
    let expect = [ANSWER, &nonce].concat();
    let start = Instant::now();
    let asking = async {
        for ms in TIMES {
            sleep_until(start + Duration::from_millis(ms)).await;
            for a in &to {
                socket.send_to(&question, a).await.ok(); // there may be no way to this one
            }
        }
        std::future::pending::<()>().await;
    };
    let listening = async {
        let mut b = [0; 2048];
        loop {
            // Some systems report an unreachable address here. Others may answer.
            let Ok((n, at)) = socket.recv_from(&mut b).await else { continue };
            if let Some(f) = read(&b[..n], &expect, at) {
                found.entry(at).or_insert(f);
            }
        }
    };
    timeout_at(start + wait, async { tokio::join!(asking, listening) }).await.ok();
    Ok(found)
}

fn read(b: &[u8], expect: &[u8], at: SocketAddr) -> Option<Found> {
    let json = b.strip_prefix(expect).filter(|_| b.len() <= SIZE)?;
    Some(Found { at, ..serde_json::from_slice(json).ok()? })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn answers() {
        let key = crate::Identity::generate().unwrap().public_key();
        let answer = |nonce: &str, json: &str| [b"\x01access who 0\n", nonce.as_bytes(), json.as_bytes()].concat();
        let json = format!(r#"{{"name":"ro\u001bbot","key":"{key}","software":"access/9","pairing":true,"new":1}}"#);
        let expect = answer("12345678", "");
        let f = read(&answer("12345678", &json), &expect, nowhere()).unwrap();
        assert_eq!((f.name.as_str(), f.key, f.pairing), ("robot", key, true));
        assert!(read(&answer("12345679", &json), &expect, nowhere()).is_none(), "an answer to someone else");
        assert!(read(&answer("12345678", r#"{"name":"x","key":"y"}"#), &expect, nowhere()).is_none());
        assert!(
            read(&answer("12345678", &format!("{json}{}", " ".repeat(512))), &expect, nowhere()).is_none(),
            "too long"
        );
    }
}
