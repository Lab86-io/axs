//! Numbers and messages of the protocol that several modules need.

use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use crate::error::{Error, Fault, bad};

pub(crate) const ALPN: &[u8] = b"access/0";
pub(crate) const DEFAULT_PORT: u16 = 7422;
pub(crate) const MAX_FRAME: usize = 1 << 20;
/// Bytes put into one frame when sending more than that.
pub(crate) const CHUNK: usize = 64 << 10;

/// Frame types.
pub(crate) const REQUEST: u8 = 1;
pub(crate) const EVENT: u8 = 2;
pub(crate) const STDOUT: u8 = 3;
pub(crate) const STDERR: u8 = 4;
pub(crate) const STDIN: u8 = 5;
pub(crate) const CONTROL: u8 = 6;
pub(crate) const DATA: u8 = 7;
pub(crate) const HISTORY: u8 = 8;
pub(crate) const ACK: u8 = 9;

/// Datagram kinds.
pub(crate) const PING: u8 = 1;
pub(crate) const PONG: u8 = 2;
pub(crate) const SEEN: u8 = 3;
pub(crate) const KEYS: u8 = 4;

#[derive(Serialize)]
pub(crate) struct Request<'a> {
    pub v: u8,
    pub op: &'a str,
    pub id: &'a str,
    pub ts: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub grant: Option<&'a str>,
    pub params: &'a RawValue,
}

/// A JSON message from the host. Errors are taken out of it on arrival.
#[derive(Deserialize)]
pub(crate) struct Event {
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(default)]
    pub result: Option<Box<RawValue>>,
    #[serde(default)]
    error: Option<Error>,
}

impl Event {
    pub(crate) fn parse(b: &[u8]) -> Result<Event, Fault> {
        let mut ev: Event = serde_json::from_slice(b).or_else(|e| bad(&format!("malformed event: {e}")))?;
        match ev.error.take() {
            Some(e) => Err(Fault::Final(e.clean())),
            None => Ok(ev),
        }
    }

    pub(crate) fn read<T: for<'a> Deserialize<'a>>(&self) -> Result<T, Fault> {
        let raw = self.result.as_ref().map_or("null", |r| r.get());
        serde_json::from_str(raw).or_else(|e| bad(&format!("malformed {} event: {e}", self.kind)))
    }
}

/// Turns parameters into JSON once, because a repeated request must be equal to
/// the first one down to the byte.
pub(crate) fn raw(v: &impl Serialize) -> Result<Box<RawValue>, Error> {
    serde_json::value::to_raw_value(v).map_err(|e| Error::refuse("bad_request", e.to_string()))
}

pub(crate) fn random<const N: usize>() -> [u8; N] {
    let mut b = [0; N];
    // Without random numbers nothing here is safe, starting with TLS.
    SystemRandom::new().fill(&mut b).expect("the system has no random numbers");
    b
}

pub(crate) fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

pub(crate) fn sha256(b: &[u8]) -> String {
    hex(aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, b).as_ref())
}

pub(crate) fn new_id() -> String {
    hex(&random::<16>())
}

pub(crate) fn valid_id(s: &str) -> bool {
    (16..=64).contains(&s.len()) && s.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'_' || c == b'-')
}

pub(crate) fn bad_id() -> Error {
    Error::refuse("bad_request", "an id has 16 to 64 characters of A-Z a-z 0-9 _ -")
}

/// The job that a request starts, known before the host answers.
pub(crate) fn job_id(key: &str, id: &str) -> String {
    let h = sha256(format!("access-job-v0\0{key}\0{id}").as_bytes());
    format!("j{}", &h[..20])
}

/// Bytes that JSON carries as text, or as base64 when they are not UTF-8.
pub(crate) fn unpack(text: String, encoding: &str) -> Result<Vec<u8>, String> {
    match encoding {
        "" => Ok(text.into_bytes()),
        "base64" => STANDARD.decode(text).map_err(|e| e.to_string()),
        other => Err(format!("unknown encoding {:?}", crate::error::printable(other, 32))),
    }
}

/// Reads a varint from the front of `b`.
pub(crate) fn varint(b: &mut &[u8]) -> Option<u64> {
    let mut v = 0u64;
    for i in 0..10 {
        let (&c, rest) = b.split_first()?;
        *b = rest;
        if i == 9 && c > 1 {
            return None; // over 64 bits
        }
        v |= u64::from(c & 0x7f) << (7 * i);
        if c < 0x80 {
            return Some(v);
        }
    }
    None
}

/// Reads 8 big-endian bytes from the front of `b`.
pub(crate) fn number(b: &mut &[u8]) -> Option<u64> {
    let (n, rest) = b.split_first_chunk::<8>()?;
    *b = rest;
    Some(u64::from_be_bytes(*n))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn varints() {
        let read = |b: &[u8]| {
            let mut b = b;
            varint(&mut b).map(|v| (v, b.len()))
        };
        assert_eq!(read(&[0x05, 9]), Some((5, 1)));
        assert_eq!(read(&[0x80, 0x01]), Some((128, 0)));
        assert_eq!(read(&[0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1]), Some((u64::MAX, 0)));
        assert_eq!(read(&[0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2]), None);
        assert_eq!(read(&[0x80; 11]), None);
        assert_eq!(read(&[0x80]), None);
        assert_eq!(read(&[]), None);
    }

    #[test]
    fn jobs_have_the_id_the_host_gives_them() {
        // printf 'access-job-v0\0ed25519:abc\0id' | shasum -a 256
        assert_eq!(job_id("ed25519:abc", "id"), "j67682f3a063d32241beb");
        assert!(valid_id(&new_id()) && !valid_id("short") && !valid_id("with space 123456"));
    }
}
