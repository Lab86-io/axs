use std::future::Future;
use std::pin::pin;
use std::sync::{Arc, Weak};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use serde_json::value::RawValue;
use tokio::sync::Mutex;
use tokio::time::{sleep, timeout};

use crate::error::{Error, Executed, Fault, Retry, bad};
use crate::ident::{Address, Home, Identity, Peer, PublicKey, Tickets};
use crate::link::{self, Conn, Receiver, Sender};
use crate::wire;

const HEDGE: Duration = Duration::from_millis(900); // silence on UDP before TCP is tried too
const TCP_MEMORY: Duration = Duration::from_secs(600);
const DIAL_LIMIT: Duration = Duration::from_secs(8);

/// Which way to reach a host.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
#[non_exhaustive]
pub enum Transport {
    /// QUIC, and TLS over TCP where UDP does not get through.
    #[default]
    Auto,
    /// Only QUIC.
    Quic,
    /// Only TLS over TCP.
    Tcp,
}

/// Settings of a [`Client`]. The defaults suit most programs.
///
/// End with `..Options::default()`, because there may be new fields.
#[derive(Debug, Clone)]
pub struct Options {
    /// Which way to reach the host.
    pub transport: Transport,
    /// A command whose input and output reach the host, such as
    /// `ssh robot access pipe`. If it is set, nothing else is tried.
    pub via: Vec<String>,
    /// Permissions that another key lent to this one.
    pub grant: Option<String>,
    /// Whether a new connection may carry the first request at once. This saves
    /// a round trip, but that request has no forward secrecy.
    pub early_data: bool,
    /// How long to keep trying to reach the host with one request. The time that
    /// it takes to notice a lost connection comes on top.
    pub retry_for: Duration,
    /// How long a command or tunnel that was running tries to come back after
    /// the connection is lost. Terminals never give up.
    pub resume_for: Duration,
    /// How long a silent QUIC connection counts as alive. A command that runs
    /// continues on a new connection after that. Terminals do not wait for it.
    pub idle_timeout: Duration,
}

impl Default for Options {
    fn default() -> Options {
        Options {
            transport: Transport::Auto,
            via: Vec::new(),
            grant: None,
            early_data: true,
            retry_for: Duration::from_secs(10),
            resume_for: Duration::from_secs(300),
            // A tunnel or an elevator should not cost a new connection.
            idle_timeout: Duration::from_secs(90),
        }
    }
}

/// Talks to one host.
///
/// A client connects when it is first used, and again whenever the connection
/// breaks. Clones share the connection. It needs a running Tokio runtime with
/// I/O and time enabled.
#[derive(Clone, Debug)]
pub struct Client(pub(crate) Arc<Inner>);

pub(crate) struct Inner {
    pub(crate) id: Identity,
    pub(crate) host: Target,
    pub(crate) opts: Options,
    tickets: Option<Tickets>,
    /// Held while dialling, so that callers share one attempt.
    slot: Mutex<Slot>,
}

pub(crate) struct Target {
    pub(crate) host: String,
    pub(crate) port: u16,
    /// None only while pairing.
    pub(crate) key: Option<PublicKey>,
}

#[derive(Default)]
struct Slot {
    conn: Option<Conn>,
    /// UDP did not work a moment ago.
    tcp_until: Option<Instant>,
}

impl std::fmt::Debug for Inner {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}:{}", self.host.host, self.host.port)
    }
}

impl Client {
    /// Makes a client for a saved host or an `access://` address, with this user's
    /// key from `~/.access`. It does not connect yet.
    pub fn open(name: &str) -> Result<Client, Error> {
        let home = Home::user()?;
        let host = home.host(name)?;
        Ok(Client::new(home.identity()?, host.address, Options { via: host.via, ..Options::default() }))
    }

    /// Makes a client from its parts. It does not connect yet.
    pub fn new(identity: Identity, address: Address, options: Options) -> Client {
        let host = Target { host: address.host().into(), port: address.port(), key: Some(address.key()) };
        Client::to(identity, host, options)
    }

    pub(crate) fn to(id: Identity, host: Target, opts: Options) -> Client {
        let tickets = (opts.early_data && host.key.is_some()).then(Tickets::new);
        Client(Arc::new(Inner { id, host, opts, tickets, slot: Mutex::default() }))
    }

    /// Returns the public key this client shows to the host.
    pub fn public_key(&self) -> PublicKey {
        self.0.id.public_key()
    }

    /// Tells which transport is in use now. None means there is no connection.
    pub async fn transport(&self) -> Option<Transport> {
        let slot = self.0.slot.lock().await;
        let conn = slot.conn.as_ref().filter(|c| c.usable())?;
        Some(if conn.is_quic() { Transport::Quic } else { Transport::Tcp })
    }

    /// Closes the connection and waits until the host was told. What still uses
    /// this client connects again.
    ///
    /// Dropping the last clone closes the connection too, but if the program
    /// ends at once, the host may only notice after a while.
    pub async fn close(&self) {
        let conn = self.0.slot.lock().await.conn.take();
        if let Some(c) = conn {
            c.close_gently().await;
        }
    }

    pub(crate) async fn connect(&self) -> Result<Conn, Fault> {
        let mut slot = self.0.slot.lock().await;
        if let Some(c) = slot.conn.as_ref().filter(|c| c.usable()) {
            return Ok(c.clone());
        }
        slot.conn = None;
        let conn = self.0.dial(&mut slot).await?;
        slot.conn = Some(conn.clone());
        if !conn.is_confirmed() {
            tokio::spawn(watch(Arc::downgrade(&self.0), conn.clone()));
        }
        Ok(conn)
    }

    /// Opens a stream and sends the request on it.
    pub(crate) async fn request(
        &self,
        conn: &Conn,
        op: &str,
        id: &str,
        params: &RawValue,
    ) -> Result<(Sender, Receiver), Fault> {
        let (mut tx, rx) = conn.open().await?;
        let ts = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_millis() as u64;
        let body = serde_json::to_vec(&wire::Request { v: 0, op, id, ts, grant: self.0.opts.grant.as_deref(), params });
        let body = body.map_err(|e| Fault::Final(Error::refuse("bad_request", e.to_string())))?;
        if body.len() > wire::MAX_FRAME {
            return Err(Fault::Final(Error::refuse(
                "too_large",
                format!("a request of {} bytes is over the limit", body.len()),
            )));
        }
        tx.frame(wire::REQUEST, &[&body]).await?;
        Ok((tx, rx))
    }

    /// Performs one request, again under the same id if the connection breaks.
    /// The body follows the request. Of the data after the answer, `limit` bytes
    /// are accepted.
    pub(crate) async fn call(
        &self,
        op: &str,
        id: Option<&str>,
        params: &RawValue,
        body: Option<(u8, &[u8])>,
        limit: usize,
    ) -> Result<(wire::Event, Vec<u8>), Error> {
        let id = id.map_or_else(wire::new_id, str::to_owned);
        if !wire::valid_id(&id) {
            return Err(wire::bad_id());
        }
        let mut tries = Tries::new(self.0.opts.retry_for);
        if op == "exec" {
            tries.job = Some(wire::job_id(&self.public_key().to_string(), &id));
        }
        loop {
            let conn = match self.connect().await {
                Ok(c) => c,
                Err(f) => {
                    tries.after(f, None).await?;
                    continue;
                }
            };
            tries.sending();
            let attempt = async {
                let (mut tx, mut rx) = self.request(&conn, op, &id, params).await?;
                let send = async {
                    if let Some((kind, b)) = body {
                        for part in b.chunks(wire::CHUNK) {
                            tx.frame(kind, &[part]).await?;
                        }
                    }
                    tx.finish();
                    Ok(())
                };
                both(send, answer(&mut rx, limit)).await
            };
            match attempt.await {
                Ok(r) => return Ok(r),
                Err(f) => tries.after(f, Some(&conn)).await?,
            }
        }
    }
}

/// Reads the answer to a request and the data that belongs to it.
async fn answer(rx: &mut Receiver, limit: usize) -> Result<(wire::Event, Vec<u8>), Fault> {
    #[derive(serde::Deserialize)]
    struct Span {
        #[serde(default)]
        length: u64,
    }
    let ev = rx.event().await?;
    if limit == 0 {
        return Ok((ev, Vec::new()));
    }
    let length = ev.read::<Span>()?.length;
    if length > limit as u64 {
        let e = Error::refuse("too_large", format!("{length} bytes are more than the {limit} that fit"));
        return Err(Fault::Final(e));
    }
    let mut data = Vec::new(); // grows as data arrives, whatever the host announced
    loop {
        match rx.frame().await? {
            Some((wire::DATA, b)) if (data.len() + b.len()) as u64 <= length => data.extend_from_slice(&b),
            None if data.len() as u64 == length => return Ok((ev, data)),
            None => return Err(Fault::Reset("the data ended early".into())),
            Some(_) => return bad("unexpected frame in a body"),
        }
    }
}

/// Sends and receives at once. The host may answer before it has read
/// everything, so what counts is the answer, and not that it stopped reading.
pub(crate) async fn both<T>(
    send: impl Future<Output = Result<(), Fault>>,
    receive: impl Future<Output = Result<T, Fault>>,
) -> Result<T, Fault> {
    let (mut send, mut receive) = (pin!(send), pin!(receive));
    let mut sending = true;
    loop {
        tokio::select! {
            r = &mut receive => return r,
            r = &mut send, if sending => match r {
                Ok(()) | Err(Fault::Reset(_)) => sending = false,
                Err(f) => return Err(f),
            },
        }
    }
}

/// Keeps count of the attempts at one request, and of what is known about it.
pub(crate) struct Tries {
    window: Duration,
    until: Option<Instant>,
    n: u32,
    sent: Option<Instant>, // by the current attempt
    doubt: bool,           // an earlier attempt may have reached the host
    pub(crate) job: Option<String>,
}

/// Refusals that the host remembers for a request id. Only these say something
/// about an earlier attempt. The others only concern the last one.
const REMEMBERED: &[&str] = &[
    "spawn_failed",
    "unsafe_argument",
    "precondition_failed",
    "no_match",
    "ambiguous",
    "not_running",
    "connect_failed",
];

/// Corrects what a refusal claims if an earlier attempt may have been accepted.
pub(crate) fn settle(mut e: Error, doubt: bool, job: Option<&str>) -> Error {
    let known = REMEMBERED.contains(&e.code.as_str()) || job.is_some() && e.is("not_found"); // no such program
    if doubt && e.executed == Executed::No && !known {
        e.executed = Executed::Unknown;
    }
    if e.executed != Executed::No {
        e.job = e.job.or_else(|| job.map(str::to_owned));
    }
    e
}

impl Tries {
    pub(crate) fn new(window: Duration) -> Tries {
        Tries { window, until: None, n: 0, sent: None, doubt: false, job: None }
    }

    /// Call this right before a request leaves.
    pub(crate) fn sending(&mut self) {
        self.sent = Some(Instant::now());
    }

    /// Call this when the host answered. The next loss is a new one.
    pub(crate) fn progress(&mut self, window: Duration) {
        (self.window, self.until, self.n) = (window, None, 0);
    }

    /// Handles a failed attempt. Returns when it is time for the next one, or
    /// with the error to report.
    pub(crate) async fn after(&mut self, fault: Fault, conn: Option<&Conn>) -> Result<(), Error> {
        let sent = self.sent.take();
        let why = match conn.and_then(Conn::mismatch).unwrap_or(fault) {
            Fault::Final(e) => return Err(settle(e, self.doubt, self.job.as_deref())),
            Fault::Bad(why) => {
                let mut e = Error::new("bad_response", why, Executed::Unknown, Retry::SameId);
                e.job = self.job.clone();
                return Err(e);
            }
            Fault::Rejected => return Ok(()), // the host never saw it
            Fault::Reset(why) => why,
            Fault::Lost(why) => {
                if let Some(c) = conn {
                    c.close();
                }
                why
            }
        };
        self.doubt |= sent.is_some();
        let now = Instant::now();
        // A long wait for an answer is not a failure to reach the host.
        let waited = sent.is_some_and(|t| t.elapsed() > self.window) && conn.is_some_and(Conn::is_confirmed);
        let until = *self.until.insert(self.until.filter(|_| !waited).unwrap_or(now + self.window));
        if now >= until {
            let mut e = if self.doubt {
                Error::new("connection_lost", why, Executed::Unknown, Retry::SameId)
            } else {
                Error::new("unreachable", why, Executed::No, Retry::SameId)
            };
            e.job = self.job.clone().filter(|_| self.doubt);
            return Err(e);
        }
        let pause = Duration::from_millis(50 << self.n.min(6)).min(Duration::from_secs(2));
        self.n += 1;
        sleep(pause.min(until - now)).await;
        Ok(())
    }
}

impl Inner {
    fn tls(&self, early: bool) -> Result<(rustls::ClientConfig, Arc<Peer>), Fault> {
        self.id.tls(self.host.key, self.tickets.as_ref().filter(|_| early)).map_err(Fault::Final)
    }

    async fn dial_quic(&self) -> Result<Conn, Fault> {
        let tls = self.tls(true)?;
        let peer = tls.1.clone();
        self.judge(&peer, link::dial_quic(&self.host.host, self.host.port, tls, self.opts.idle_timeout)).await
    }

    async fn dial_tcp(&self) -> Result<Conn, Fault> {
        let tls = self.tls(false)?;
        let peer = tls.1.clone();
        if !self.opts.via.is_empty() {
            return self.judge(&peer, link::dial_command(&self.opts.via, tls)).await;
        }
        self.judge(&peer, link::dial_tcp(&self.host.host, self.host.port, tls)).await
    }

    async fn judge(&self, peer: &Peer, dial: impl Future<Output = Result<Conn, Fault>>) -> Result<Conn, Fault> {
        let made = timeout(DIAL_LIMIT, dial).await;
        let made = made.unwrap_or_else(|_| Err(Fault::Lost(format!("{} does not answer", self.host.host))));
        made.map_err(|f| peer.mismatch().map_or(f, Fault::Final))
    }

    /// Tries UDP first, and TCP as well when UDP stays silent.
    async fn dial(&self, slot: &mut Slot) -> Result<Conn, Fault> {
        if self.opts.transport == Transport::Tcp || !self.opts.via.is_empty() {
            return self.dial_tcp().await;
        }
        if self.opts.transport == Transport::Quic {
            return self.dial_quic().await;
        }
        if slot.tcp_until.is_some_and(|t| Instant::now() < t) {
            match self.dial_tcp().await {
                Err(Fault::Lost(_)) => slot.tcp_until = None,
                r => return r,
            }
        }
        let (mut udp, mut hedge) = (pin!(self.dial_quic()), pin!(sleep(HEDGE)));
        let first = tokio::select! {
            r = &mut udp => match r {
                Err(Fault::Lost(why)) => Some(Fault::Lost(why)),
                r => return r,
            },
            () = &mut hedge => None,
        };
        let mut tcp = pin!(self.dial_tcp());
        let (r, by_tcp) = if let Some(first) = first {
            (tcp.await.map_err(|f| if matches!(f, Fault::Final(_)) { f } else { first }), true)
        } else {
            tokio::select! {
                r = &mut udp => match r {
                    Err(Fault::Lost(why)) => (tcp.await.map_err(|f| if matches!(f, Fault::Final(_)) { f } else { Fault::Lost(why) }), true),
                    r => (r, false),
                },
                r = &mut tcp => match r {
                    Err(Fault::Lost(_)) => (udp.await, false),
                    r => (r, true),
                },
            }
        };
        if by_tcp && r.is_ok() {
            slot.tcp_until = Some(Instant::now() + TCP_MEMORY);
        }
        r
    }
}

/// Replaces a connection that carries early data into silence with TCP, if the
/// host answers there. Requests in flight fail and are sent again.
async fn watch(client: Weak<Inner>, conn: Conn) {
    tokio::select! {
        () = conn.confirmed() => return,
        () = conn.closed() => return,
        () = sleep(HEDGE) => {}
    }
    let Some(inner) = client.upgrade() else { return };
    let tcp = async {
        match inner.opts.transport {
            Transport::Auto => inner.dial_tcp().await.ok(),
            _ => None,
        }
    };
    let found = tokio::select! {
        () = conn.confirmed() => return,
        found = tcp => found,
    };
    if let Some(tcp) = found {
        let mut slot = inner.slot.lock().await;
        if conn.is_confirmed() {
            return;
        }
        slot.tcp_until = Some(Instant::now() + TCP_MEMORY);
        slot.conn = Some(tcp);
    } else if timeout(DIAL_LIMIT, conn.confirmed()).await.is_ok() {
        return;
    }
    conn.close();
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{Asked, Fake};
    use crate::{Command, WriteOptions};

    /// What a host that breaks the protocol says, and the error that follows.
    #[tokio::test]
    async fn hostile_answers() {
        let event = |s: &str| [&[wire::EVENT][..], &(s.len() as u32).to_be_bytes(), s.as_bytes()].concat();
        let result = r#"{"type":"result","result":{"job":"j1","state":"exited","length":4}}"#;
        let cases: Vec<(&str, Vec<u8>, &str)> = vec![
            ("a frame over the limit", vec![wire::EVENT, 0xff, 0xff, 0xff, 0xff], "bad_response"),
            ("not JSON", event("{"), "bad_response"),
            ("not an event", event("[]"), "bad_response"),
            ("the wrong type", event(r#"{"type":"result","result":{"job":7}}"#), "bad_response"),
            ("no result", event(r#"{"type":"result"}"#), "bad_response"),
            ("an unexpected frame", vec![wire::STDOUT, 0, 0, 0, 0], "bad_response"),
            (
                "a body that is too long",
                [event(result), vec![wire::DATA, 0, 0, 0, 5, 1, 2, 3, 4, 5]].concat(),
                "bad_response",
            ),
            ("a body that is too short", [event(result), vec![wire::DATA, 0, 0, 0, 1, 1]].concat(), "connection_lost"),
            ("a cut frame", vec![wire::EVENT, 0, 0, 0, 9, b'{'], "connection_lost"),
            ("nothing", vec![], "connection_lost"),
            ("a huge body", event(r#"{"type":"result","result":{"path":"x","length":99999999999999}}"#), "too_large"),
            (
                "an error with escapes",
                event("{\"type\":\"error\",\"error\":{\"code\":\"evil\",\"message\":\"\\u001b[2J\"}}"),
                "evil",
            ),
        ];
        for (what, bytes, code) in cases {
            let host = Fake::start(move |mut a: Asked| {
                let bytes = bytes.clone();
                async move {
                    a.tx.write_all(&bytes).await.ok();
                    a.tx.finish().ok();
                    a.rx.read_to_end(1 << 20).await.ok();
                }
            });
            let e = host.client().read_file("x").await.unwrap_err();
            assert_eq!(e.code, code, "{what}: {e}");
            assert!(!e.message.contains('\x1b'));
            if !what.contains("body") {
                let e = host.client().exec(&Command::new("x")).await.unwrap_err();
                assert_eq!((e.code.as_str(), e.executed), (code, Executed::Unknown), "{what}: {e}");
            }
        }
    }

    /// A stream that breaks again and again must not run anything twice, so all
    /// attempts carry the same id.
    #[tokio::test]
    async fn attempts_are_repeats() {
        let ids = Arc::new(std::sync::Mutex::new(Vec::new()));
        let seen = ids.clone();
        let host = Fake::start(move |mut a: Asked| {
            seen.lock().unwrap().push((a.op.clone(), a.params.to_string()));
            async move {
                let body = a.rx.read_to_end(1 << 20).await.unwrap();
                if a.n < 3 {
                    a.tx.reset(1u32.into()).ok();
                    return;
                }
                assert_eq!(body, [&[wire::DATA, 0, 0, 0, 5][..], b"hello"].concat());
                a.frame(wire::EVENT, br#"{"type":"result","result":{"path":"/x","size":5}}"#).await;
                a.tx.finish().ok();
                a.tx.stopped().await.ok();
            }
        });
        let c = host.client();
        assert_eq!(c.write_file("x", b"hello", &WriteOptions::default()).await.unwrap().size, 5);
        let ids = ids.lock().unwrap();
        assert!(ids.len() == 4 && ids.iter().all(|x| *x == ids[0]), "{ids:?}");
    }
}
