//! Carries streams over QUIC, or over TLS on TCP where UDP is blocked. Both give
//! the same guarantees: independent streams, and a lost connection is never
//! mistaken for a clean end.

mod mux;
mod quic;

use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError, Weak};
use std::time::{Duration, Instant};

use serde::Serialize;
use tokio::sync::{mpsc, watch};
use tokio::task::{AbortHandle, JoinSet};

use crate::error::{Fault, bad};
use crate::ident::{Peer, PublicKey};
use crate::wire;

pub(crate) use mux::{dial_command, dial_tcp};
pub(crate) use quic::dial_quic;

/// Bytes of screen frames that one terminal may have on their way to it.
const MAX_INBOX: usize = 48 << 20;
const EXPORTER: &[u8] = b"EXPORTER-access-pair";

/// A panic in one task must not take the rest down with it.
pub(crate) fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Stops a task when dropped.
#[derive(Debug)]
pub(crate) struct Task(pub AbortHandle);

impl Drop for Task {
    fn drop(&mut self) {
        self.0.abort();
    }
}

/// One connection to a host. Clones share it, and it closes with the last one.
#[derive(Clone)]
pub(crate) struct Conn(Arc<Inner>);

struct Inner {
    wire: Wire,
    peer: Arc<Peer>,
    /// False while early data is under way and nobody has answered yet.
    confirmed: watch::Sender<bool>,
    /// Set when something better was found. New requests then go elsewhere.
    stale: AtomicBool,
    heard: Mutex<Instant>,
    inboxes: Mutex<HashMap<u64, Arc<Slot>>>,
    pump: Mutex<Option<Task>>,
}

#[derive(Clone)]
enum Wire {
    Quic(quic::Conn),
    Tcp(mux::Mux),
}

impl Conn {
    fn new(wire: Wire, peer: Arc<Peer>, confirmed: bool) -> Conn {
        let conn = Conn(Arc::new(Inner {
            wire: wire.clone(),
            peer,
            confirmed: watch::channel(confirmed).0,
            stale: AtomicBool::new(false),
            heard: Mutex::new(Instant::now()),
            inboxes: Mutex::default(),
            pump: Mutex::default(),
        }));
        let task = tokio::spawn(pump(wire, Arc::downgrade(&conn.0)));
        *lock(&conn.0.pump) = Some(Task(task.abort_handle()));
        conn
    }

    pub(crate) async fn open(&self) -> Result<(Sender, Receiver), Fault> {
        let (tx, rx) = match &self.0.wire {
            Wire::Quic(c) => c.open().await?,
            Wire::Tcp(c) => c.open()?,
        };
        Ok((Sender { io: tx, over: false }, rx))
    }

    /// Sends a datagram, which may get lost. False means that they do not work.
    pub(crate) fn datagram(&self, b: Vec<u8>) -> bool {
        match &self.0.wire {
            Wire::Quic(c) => c.datagram(b),
            Wire::Tcp(c) => c.datagram(b),
        }
    }

    /// Collects the screen frames marked with `tag`.
    pub(crate) fn inbox(&self, tag: u64) -> Inbox {
        let (tx, rx) = mpsc::unbounded_channel();
        let shared = Arc::new(Slot { tx, bytes: AtomicUsize::new(0) });
        lock(&self.0.inboxes).insert(tag, shared.clone());
        Inbox { conn: self.clone(), tag, shared, rx }
    }

    pub(crate) fn close(&self) {
        match &self.0.wire {
            Wire::Quic(c) => c.close(),
            Wire::Tcp(c) => c.close("closed"),
        }
    }

    /// Closes the connection and gives the news a moment to leave.
    pub(crate) async fn close_gently(&self) {
        self.close();
        if let Wire::Quic(c) = &self.0.wire {
            c.idle().await;
        }
    }

    pub(crate) fn usable(&self) -> bool {
        let open = match &self.0.wire {
            Wire::Quic(c) => c.is_open(),
            Wire::Tcp(c) => c.is_open(),
        };
        open && !self.0.stale.load(Ordering::Relaxed)
    }

    /// Sends new requests elsewhere, or takes that back. Whoever uses this
    /// connection keeps it.
    pub(crate) fn retire(&self, yes: bool) {
        self.0.stale.store(yes, Ordering::Relaxed);
    }

    pub(crate) async fn closed(&self) {
        match &self.0.wire {
            Wire::Quic(c) => c.closed().await,
            Wire::Tcp(c) => c.closed().await,
        }
    }

    pub(crate) fn is_confirmed(&self) -> bool {
        *self.0.confirmed.borrow()
    }

    fn confirm(&self) {
        self.0.confirmed.send_replace(true);
    }

    /// Waits until the host has answered at least once.
    pub(crate) async fn confirmed(&self) {
        self.0.confirmed.subscribe().wait_for(|c| *c).await.ok();
    }

    /// The key the host presented. None after a resumed session.
    pub(crate) fn peer(&self) -> Option<PublicKey> {
        self.0.peer.key()
    }

    /// Whether this connection failed because the wrong host answered. Early data
    /// may have been sent before, but that host could not read it.
    pub(crate) fn mismatch(&self) -> Option<Fault> {
        self.0.peer.mismatch().map(Fault::Final)
    }

    pub(crate) fn rtt(&self) -> Duration {
        match &self.0.wire {
            Wire::Quic(c) => c.rtt(),
            Wire::Tcp(c) => c.rtt(),
        }
    }

    pub(crate) fn is_quic(&self) -> bool {
        matches!(self.0.wire, Wire::Quic(_))
    }

    /// Notes that the host said something.
    pub(crate) fn touch(&self) {
        *lock(&self.0.heard) = Instant::now();
    }

    pub(crate) fn heard(&self) -> Instant {
        *lock(&self.0.heard)
    }

    /// A secret that only the two ends of this connection share, for pairing.
    pub(crate) fn exporter(&self) -> Option<[u8; 32]> {
        match &self.0.wire {
            Wire::Quic(c) => c.exporter(),
            Wire::Tcp(c) => c.exporter(),
        }
    }
}

impl Drop for Inner {
    fn drop(&mut self) {
        match &self.wire {
            Wire::Quic(c) => c.close(),
            Wire::Tcp(c) => c.close("closed"),
        }
    }
}

/// Sorts what the host sends on its own: screen frames, each on its own stream,
/// and datagrams. Several terminals can share a connection, so frames go by tag.
async fn pump(wire: Wire, conn: Weak<Inner>) {
    let mut frames = JoinSet::new();
    loop {
        tokio::select! {
            stream = async { match &wire { Wire::Quic(c) => c.pushed().await, Wire::Tcp(c) => c.pushed().await } } => {
                let Some(stream) = stream else { return };
                frames.spawn(deliver(stream, conn.clone()));
            }
            gram = async { match &wire { Wire::Quic(c) => c.next_datagram().await, Wire::Tcp(c) => c.next_datagram().await } } => {
                let (Some(gram), Some(inner)) = (gram, conn.upgrade()) else { return };
                if gram.first() == Some(&wire::PONG) {
                    Conn(inner).touch();
                }
            }
            Some(_) = frames.join_next() => {}
        }
    }
}

async fn deliver(mut stream: Receiver, conn: Weak<Inner>) {
    let mut tag = [0; 8];
    if stream.fill(&mut tag).await.is_err() {
        return;
    }
    let to = conn.upgrade().and_then(|c| lock(&c.inboxes).get(&u64::from_be_bytes(tag)).cloned());
    let Some(to) = to else { return }; // for a terminal that is gone
    let mut held = Held { to: &to, n: 0 };
    let mut frame = Vec::new();
    let mut part = vec![0; 16 << 10];
    loop {
        match stream.read(&mut part).await {
            Ok(0) => break,
            Ok(n) => frame.extend_from_slice(&part[..n]),
            Err(_) => return, // abandoned by the host, or the connection is gone
        }
        let more = frame.len() - held.n;
        held.n = frame.len();
        if to.bytes.fetch_add(more, Ordering::Relaxed) + more > MAX_INBOX {
            to.tx.send(None).ok();
            return;
        }
    }
    if let Some(c) = conn.upgrade() {
        Conn(c).touch();
    }
    held.n = 0; // now counted until it is taken out
    to.tx.send(Some(frame)).ok();
}

/// Gives back the room of a frame that did not arrive.
struct Held<'a> {
    to: &'a Slot,
    n: usize,
}

impl Drop for Held<'_> {
    fn drop(&mut self) {
        self.to.bytes.fetch_sub(self.n, Ordering::Relaxed);
    }
}

struct Slot {
    tx: mpsc::UnboundedSender<Option<Vec<u8>>>, // None: the host sent too much at once
    bytes: AtomicUsize,
}

/// The screen frames of one terminal on one connection.
pub(crate) struct Inbox {
    conn: Conn,
    tag: u64,
    shared: Arc<Slot>,
    rx: mpsc::UnboundedReceiver<Option<Vec<u8>>>,
}

impl Inbox {
    pub(crate) async fn next(&mut self) -> Result<Vec<u8>, Fault> {
        match self.rx.recv().await {
            Some(Some(frame)) => {
                self.shared.bytes.fetch_sub(frame.len(), Ordering::Relaxed);
                Ok(frame)
            }
            _ => bad("too many screen frames at once"),
        }
    }
}

impl Drop for Inbox {
    fn drop(&mut self) {
        lock(&self.conn.0.inboxes).remove(&self.tag);
    }
}

/// Our side of a stream. Dropping it unfinished resets the stream, so that data
/// cut off by a failure never looks complete.
pub(crate) struct Sender {
    io: SendIo,
    over: bool,
}

enum SendIo {
    Quic(quinn::SendStream),
    Tcp(mux::Sending),
}

impl Sender {
    /// Sends one frame made of the given parts. If this is cancelled midway, the
    /// stream can only be dropped.
    pub(crate) async fn frame(&mut self, kind: u8, parts: &[&[u8]]) -> Result<(), Fault> {
        let n: usize = parts.iter().map(|p| p.len()).sum();
        debug_assert!(n <= wire::MAX_FRAME);
        let mut b = Vec::with_capacity(5 + n);
        b.push(kind);
        b.extend_from_slice(&(n as u32).to_be_bytes());
        parts.iter().for_each(|p| b.extend_from_slice(p));
        match &mut self.io {
            SendIo::Quic(s) => quic::write(s, &b).await,
            SendIo::Tcp(s) => s.write(&b).await,
        }
    }

    pub(crate) async fn json(&mut self, kind: u8, v: &impl Serialize) -> Result<(), Fault> {
        let b = serde_json::to_vec(v).or_else(|e| bad(&e.to_string()))?;
        self.frame(kind, &[&b]).await
    }

    /// Ends our side cleanly.
    pub(crate) fn finish(&mut self) {
        self.over = true;
        match &mut self.io {
            SendIo::Quic(s) => drop(s.finish()),
            SendIo::Tcp(s) => s.end(true),
        }
    }
}

impl std::fmt::Debug for Sender {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Sender")
    }
}

impl Drop for Sender {
    fn drop(&mut self) {
        if !self.over {
            match &mut self.io {
                // Quinn would finish the stream here, which claims that all is well.
                SendIo::Quic(s) => drop(s.reset(1u32.into())),
                SendIo::Tcp(s) => s.end(false),
            }
        }
    }
}

/// The host's side of a stream. Dropping it tells the host to stop sending.
pub(crate) enum Receiver {
    Quic(quinn::RecvStream),
    Tcp(mux::Receiving),
}

impl Receiver {
    /// Reads some bytes. 0 is the clean end.
    async fn read(&mut self, b: &mut [u8]) -> Result<usize, Fault> {
        match self {
            Receiver::Quic(s) => quic::read(s, b).await,
            Receiver::Tcp(s) => s.read(b).await,
        }
    }

    /// Fills `b`. False means that the stream ended before the first byte.
    async fn fill(&mut self, b: &mut [u8]) -> Result<bool, Fault> {
        let mut n = 0;
        while n < b.len() {
            match self.read(&mut b[n..]).await? {
                0 if n == 0 => return Ok(false),
                0 => return Err(Fault::Reset("the stream ended inside a message".into())),
                k => n += k,
            }
        }
        Ok(true)
    }

    /// Reads one frame. None means that the stream ended cleanly between frames.
    pub(crate) async fn frame(&mut self) -> Result<Option<(u8, Vec<u8>)>, Fault> {
        let mut head = [0; 5];
        if !self.fill(&mut head).await? {
            return Ok(None);
        }
        let n = u32::from_be_bytes([head[1], head[2], head[3], head[4]]) as usize;
        if n > wire::MAX_FRAME {
            return bad(&format!("a frame of {n} bytes is over the limit"));
        }
        let mut body = vec![0; n];
        if n > 0 && !self.fill(&mut body).await? {
            return Err(Fault::Reset("the stream ended inside a message".into()));
        }
        Ok(Some((head[0], body)))
    }

    /// Reads a frame where the stream may not end yet.
    pub(crate) async fn next(&mut self) -> Result<(u8, Vec<u8>), Fault> {
        self.frame().await?.ok_or_else(|| Fault::Reset("the host ended the stream early".into()))
    }

    /// Reads the event that answers a request.
    pub(crate) async fn event(&mut self) -> Result<wire::Event, Fault> {
        match self.next().await? {
            (wire::EVENT, b) => wire::Event::parse(&b),
            (kind, _) => bad(&format!("unexpected frame type {kind}")),
        }
    }
}
