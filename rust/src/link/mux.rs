//! Streams and datagrams over one TLS connection on TCP or any byte pipe. Each
//! record is type(1) stream(4) length(4) payload.

use std::collections::{HashMap, VecDeque};
use std::process::Stdio;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, Weak};
use std::time::{Duration, Instant};

use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, BufReader, ReadHalf, WriteHalf};
use tokio::sync::{Notify, OwnedSemaphorePermit, Semaphore, mpsc, watch};
use tokio::time::timeout;

use super::{Receiver, SendIo, Wire, lock};
use crate::error::{Error, Fault, bad};
use crate::ident::Peer;

const OPEN: u8 = 1;
const DATA: u8 = 2;
const FIN: u8 = 3;
const RESET: u8 = 4;
const STOP: u8 = 5;
const WINDOW: u8 = 6;
const GRAM: u8 = 7;
const PING: u8 = 8;
const PONG: u8 = 9;

const WINDOW_SIZE: usize = 1 << 20;
const MAX_RECORD: usize = 16 << 10; // small, so streams interleave fairly
const MAX_PUSHED: usize = 512; // streams of the host that wait to be picked up
const MAX_STREAMS: usize = 1024;
const QUEUED: usize = 16; // data records that wait for the socket
const PING_EVERY: Duration = Duration::from_secs(5);
const SILENCE: Duration = Duration::from_secs(30);

/// Connects with TLS over TCP.
pub(crate) async fn dial_tcp(
    host: &str,
    port: u16,
    tls: (rustls::ClientConfig, Arc<Peer>),
) -> Result<super::Conn, Fault> {
    let lost = |e: std::io::Error| Fault::Lost(format!("{host}: {e}"));
    let tcp = tokio::net::TcpStream::connect((host, port)).await.map_err(lost)?;
    tcp.set_nodelay(true).ok();
    secure(tcp, tls, None).await
}

/// Connects over the input and output of a command, such as `ssh robot access pipe`.
pub(crate) async fn dial_command(
    argv: &[String],
    tls: (rustls::ClientConfig, Arc<Peer>),
) -> Result<super::Conn, Fault> {
    let wrong = |e: &dyn std::fmt::Display| Fault::Final(Error::refuse("bad_via", format!("{}: {e}", argv.join(" "))));
    let (program, args) = argv.split_first().ok_or_else(|| wrong(&"no command"))?;
    let mut cmd = tokio::process::Command::new(program);
    cmd.args(args).stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::null()).kill_on_drop(true);
    let mut child = cmd.spawn().map_err(|e| wrong(&e))?;
    let (Some(rx), Some(tx)) = (child.stdout.take(), child.stdin.take()) else { return Err(wrong(&"no pipes")) };
    secure(tokio::io::join(rx, tx), tls, Some(child)).await
}

async fn secure<T>(
    io: T,
    (tls, peer): (rustls::ClientConfig, Arc<Peer>),
    child: Option<tokio::process::Child>,
) -> Result<super::Conn, Fault>
where
    T: AsyncRead + AsyncWrite + Unpin + Send + 'static,
{
    let name = "access".try_into().or_else(|_| bad("server name"))?;
    let io = tokio_rustls::TlsConnector::from(Arc::new(tls)).connect(name, io).await;
    let io = io.map_err(|e| Fault::Lost(e.to_string()))?;
    let secret = io.get_ref().1.export_keying_material([0; 32], super::EXPORTER, None).ok();
    Ok(super::Conn::new(Wire::Tcp(Mux::start(io, secret, child)), peer, true))
}

/// The multiplexer. It ends with `close`, which its owner must call.
#[derive(Clone)]
pub(crate) struct Mux(Arc<Shared>);

struct Shared {
    m: Mutex<State>,
    out: mpsc::UnboundedSender<Item>,
    /// Bounds the data records in `out`. The other kinds are few and small.
    room: Arc<Semaphore>,
    /// Why the connection ended.
    end: watch::Sender<Option<String>>,
    rtt: AtomicU64, // microseconds
    secret: Option<[u8; 32]>,
    pushed: tokio::sync::Mutex<mpsc::Receiver<Arc<Stream>>>,
    grams: tokio::sync::Mutex<mpsc::Receiver<Vec<u8>>>,
}

#[derive(Default)]
struct State {
    streams: HashMap<u32, Arc<Stream>>,
    next: u32,
    last: u32, // highest stream the host opened
    pong: Option<Vec<u8>>,
}

enum Item {
    Record(Vec<u8>, Option<OwnedSemaphorePermit>),
    /// Answers the newest ping. At most one is queued, so pings are cheap.
    Pong,
}

struct Stream {
    id: u32,
    m: Mutex<Flow>,
    readable: Notify,
    writable: Notify,
}

#[derive(Default)]
struct Flow {
    buf: VecDeque<Vec<u8>>,
    at: usize,       // read of buf[0]
    allowed: usize,  // bytes the host may still send
    consumed: usize, // read since we last allowed more
    fin: bool,
    reset: bool,
    unread: bool, // nobody reads any more
    credit: usize,
    stop: bool,  // the host reads no more
    ended: bool, // our side is over
    dead: Option<String>,
}

fn record(kind: u8, id: u32, p: &[u8]) -> Vec<u8> {
    let mut b = Vec::with_capacity(9 + p.len());
    b.push(kind);
    b.extend_from_slice(&id.to_be_bytes());
    b.extend_from_slice(&(p.len() as u32).to_be_bytes());
    b.extend_from_slice(p);
    b
}

impl Mux {
    fn start<T>(io: T, secret: Option<[u8; 32]>, child: Option<tokio::process::Child>) -> Mux
    where
        T: AsyncRead + AsyncWrite + Unpin + Send + 'static,
    {
        let (out, queue) = mpsc::unbounded_channel();
        let (push, pushed) = mpsc::channel(MAX_PUSHED);
        let (gram, grams) = mpsc::channel(64);
        let shared = Arc::new(Shared {
            m: Mutex::new(State { next: 1, ..State::default() }),
            out,
            room: Arc::new(Semaphore::new(QUEUED)),
            end: watch::channel(None).0,
            rtt: AtomicU64::new(0),
            secret,
            pushed: pushed.into(),
            grams: grams.into(),
        });
        let (rx, tx) = tokio::io::split(io);
        let mux = Mux(shared);
        let (weak, mut end) = (Arc::downgrade(&mux.0), mux.0.end.subscribe());
        tokio::spawn(async move {
            let _child = child; // killed when this task ends
            let started = Instant::now();
            let why = tokio::select! {
                e = receive(rx, started, weak.clone(), push, gram) => e,
                e = transmit(tx, started, queue, weak.clone()) => e,
                _ = end.wait_for(|e| e.is_some()) => return,
            };
            if let Some(s) = weak.upgrade() {
                Mux(s).close(&why);
            }
        });
        mux
    }

    fn send(&self, kind: u8, id: u32, p: &[u8]) {
        self.0.out.send(Item::Record(record(kind, id, p), None)).ok();
    }

    pub(super) fn open(&self) -> Result<(SendIo, Receiver), Fault> {
        let mut m = lock(&self.0.m);
        if let Some(why) = &*self.0.end.borrow() {
            return Err(Fault::Lost(why.clone()));
        }
        let id = m.next;
        let next = id.checked_add(2).ok_or_else(|| Fault::Lost("the connection is used up".into()))?;
        m.next = next;
        let s = m.add(id);
        self.send(OPEN, id, &[]); // under the lock, so that ids arrive in order
        Ok((
            SendIo::Tcp(Sending { mux: self.clone(), s: s.clone() }),
            Receiver::Tcp(Receiving { mux: self.clone(), s }),
        ))
    }

    pub(super) async fn pushed(&self) -> Option<Receiver> {
        let s = self.0.pushed.lock().await.recv().await?;
        Some(Receiver::Tcp(Receiving { mux: self.clone(), s }))
    }

    pub(super) fn datagram(&self, b: Vec<u8>) -> bool {
        self.send(GRAM, 0, &b);
        true
    }

    pub(super) async fn next_datagram(&self) -> Option<Vec<u8>> {
        self.0.grams.lock().await.recv().await
    }

    pub(super) fn close(&self, why: &str) {
        let first = self.0.end.send_if_modified(|e| e.is_none() && e.replace(why.to_owned()).is_none());
        if !first {
            return;
        }
        for s in std::mem::take(&mut lock(&self.0.m).streams).into_values() {
            lock(&s.m).dead = Some(why.to_owned());
            s.wake();
        }
        self.0.room.close();
    }

    pub(super) fn is_open(&self) -> bool {
        self.0.end.borrow().is_none()
    }

    pub(super) async fn closed(&self) {
        self.0.end.subscribe().wait_for(|e| e.is_some()).await.ok();
    }

    pub(super) fn rtt(&self) -> Duration {
        Duration::from_micros(self.0.rtt.load(Ordering::Relaxed))
    }

    pub(super) fn exporter(&self) -> Option<[u8; 32]> {
        self.0.secret
    }

    /// Acts on one record from the host.
    fn handle(&self, kind: u8, id: u32, p: Vec<u8>, push: &mpsc::Sender<Arc<Stream>>) -> Result<(), &'static str> {
        let mut m = lock(&self.0.m);
        match kind {
            PING if p.len() != 8 => return Err("bad ping"),
            PING => {
                if m.pong.replace(p).is_none() {
                    self.0.out.send(Item::Pong).ok();
                }
                return Ok(());
            }
            _ => {}
        }
        let Some(s) = m.streams.get(&id).cloned() else {
            if kind != OPEN {
                return Ok(()); // a late record for a finished stream
            }
            if id % 2 == 1 || id <= m.last {
                return Err("bad stream number");
            }
            if m.streams.len() >= MAX_STREAMS {
                return Err("too many streams");
            }
            m.last = id;
            let s = m.add(id);
            lock(&s.m).ended = true; // one-way
            return push.try_send(s).map_err(|_| "too many streams that wait");
        };
        let mut f = lock(&s.m);
        match kind {
            DATA if f.fin || f.reset => return Err("data after the end of a stream"),
            DATA => {
                f.allowed = f.allowed.checked_sub(p.len()).ok_or("the host ignored flow control")?;
                if !f.unread && !p.is_empty() {
                    f.buf.push_back(p);
                }
            }
            FIN => f.fin = true,
            RESET => f.reset = true,
            STOP => f.stop = true,
            WINDOW => {
                let more = <[u8; 4]>::try_from(p.as_slice()).map_err(|_| "bad window record")?;
                f.credit = f.credit.saturating_add(u32::from_be_bytes(more) as usize);
            }
            _ => return Err("unknown record"),
        }
        if f.over() {
            m.streams.remove(&id);
        }
        drop(f);
        s.wake();
        Ok(())
    }

    /// Forgets a stream once both directions are over.
    fn reap(&self, s: &Stream) {
        let mut m = lock(&self.0.m);
        if lock(&s.m).over() {
            m.streams.remove(&s.id);
        }
    }
}

impl State {
    fn add(&mut self, id: u32) -> Arc<Stream> {
        let flow = Flow { allowed: WINDOW_SIZE, credit: WINDOW_SIZE, ..Flow::default() };
        let s = Arc::new(Stream { id, m: Mutex::new(flow), readable: Notify::new(), writable: Notify::new() });
        self.streams.insert(id, s.clone());
        s
    }
}

impl Stream {
    fn wake(&self) {
        self.readable.notify_one();
        self.writable.notify_one();
    }
}

impl Flow {
    fn over(&self) -> bool {
        self.ended && (self.fin || self.reset || self.unread)
    }
}

async fn receive<T: AsyncRead>(
    rx: ReadHalf<T>,
    started: Instant,
    mux: Weak<Shared>,
    push: mpsc::Sender<Arc<Stream>>,
    gram: mpsc::Sender<Vec<u8>>,
) -> String {
    let mut rx = BufReader::with_capacity(64 << 10, rx);
    loop {
        let mut h = [0; 9];
        let step = async {
            rx.read_exact(&mut h).await?;
            let n = u32::from_be_bytes([h[5], h[6], h[7], h[8]]) as usize;
            if n > MAX_RECORD {
                return Err(std::io::Error::other("oversized record"));
            }
            let mut p = vec![0; n];
            rx.read_exact(&mut p).await?;
            Ok(p)
        };
        let p = match timeout(SILENCE, step).await {
            Ok(Ok(p)) => p,
            Ok(Err(e)) => return e.to_string(),
            Err(_) => return "the host fell silent".into(),
        };
        let Some(mux) = mux.upgrade().map(Mux) else { return String::new() };
        match h[0] {
            GRAM => drop(gram.try_send(p)), // a full queue drops, as UDP would
            PONG => {
                if let Ok(t) = <[u8; 8]>::try_from(p.as_slice()) {
                    let rtt = (started.elapsed().as_micros() as u64).saturating_sub(u64::from_be_bytes(t));
                    mux.0.rtt.store(rtt.min(60_000_000), Ordering::Relaxed);
                }
            }
            kind => {
                if let Err(e) = mux.handle(kind, u32::from_be_bytes([h[1], h[2], h[3], h[4]]), p, &push) {
                    return e.into();
                }
            }
        }
    }
}

/// Writes the queued records. Only this task touches the socket, so a caller
/// that gives up midway cannot leave half a record behind.
async fn transmit<T: AsyncWrite>(
    mut tx: WriteHalf<T>,
    started: Instant,
    mut queue: mpsc::UnboundedReceiver<Item>,
    mux: Weak<Shared>,
) -> String {
    let mut ping = tokio::time::interval(PING_EVERY);
    loop {
        let (b, _permit) = tokio::select! {
            _ = ping.tick() => (record(PING, 0, &(started.elapsed().as_micros() as u64).to_be_bytes()), None),
            item = queue.recv() => match item {
                Some(Item::Record(b, permit)) => (b, permit),
                Some(Item::Pong) => {
                    let p = mux.upgrade().and_then(|m| lock(&m.m).pong.take());
                    (record(PONG, 0, &p.unwrap_or_default()), None)
                }
                None => return String::new(),
            },
        };
        let flush = queue.is_empty();
        let write = async {
            tx.write_all(&b).await?;
            if flush { tx.flush().await } else { Ok(()) }
        };
        match timeout(SILENCE, write).await {
            Ok(Ok(())) => {}
            Ok(Err(e)) => return e.to_string(),
            Err(_) => return "the host takes no more data".into(),
        }
    }
}

/// Our side of a stream.
pub(crate) struct Sending {
    mux: Mux,
    s: Arc<Stream>,
}

impl Sending {
    pub(super) async fn write(&mut self, mut b: &[u8]) -> Result<(), Fault> {
        let mut permit = None;
        while !b.is_empty() {
            let n = {
                let mut f = lock(&self.s.m);
                if let Some(why) = &f.dead {
                    return Err(Fault::Lost(why.clone()));
                }
                if f.stop || f.ended {
                    return Err(Fault::Reset("the host stopped reading".into()));
                }
                let n = b.len().min(f.credit).min(MAX_RECORD);
                if permit.is_some() {
                    f.credit -= n; // nothing after this can be cancelled
                }
                n
            };
            if n == 0 {
                self.s.writable.notified().await;
            } else if permit.is_none() {
                // Only now, or streams that wait for credit would hold up the others.
                permit = self.mux.0.room.clone().acquire_owned().await.ok();
            } else {
                self.mux.0.out.send(Item::Record(record(DATA, self.s.id, &b[..n]), permit.take())).ok();
                b = &b[n..];
            }
        }
        Ok(())
    }

    pub(super) fn end(&mut self, clean: bool) {
        lock(&self.s.m).ended = true;
        self.mux.send(if clean { FIN } else { RESET }, self.s.id, &[]);
        self.mux.reap(&self.s);
    }
}

/// The host's side of a stream.
pub(crate) struct Receiving {
    mux: Mux,
    s: Arc<Stream>,
}

impl Receiving {
    pub(super) async fn read(&mut self, b: &mut [u8]) -> Result<usize, Fault> {
        loop {
            {
                let f = &mut *lock(&self.s.m);
                if let Some(first) = f.buf.front() {
                    let n = b.len().min(first.len() - f.at);
                    b[..n].copy_from_slice(&first[f.at..f.at + n]);
                    f.at += n;
                    if f.at == first.len() {
                        f.buf.pop_front();
                        f.at = 0;
                    }
                    f.consumed += n;
                    if f.consumed >= WINDOW_SIZE / 2 && !f.fin {
                        let more = std::mem::take(&mut f.consumed);
                        f.allowed += more;
                        self.mux.send(WINDOW, self.s.id, &(more as u32).to_be_bytes());
                    }
                    return Ok(n);
                }
                // Checked in this order, so a finished stream stays finished.
                if f.fin {
                    return Ok(0);
                } else if f.reset {
                    return Err(Fault::Reset("the host abandoned the stream".into()));
                } else if let Some(why) = &f.dead {
                    return Err(Fault::Lost(why.clone()));
                }
            }
            self.s.readable.notified().await;
        }
    }
}

impl Drop for Receiving {
    fn drop(&mut self) {
        let mut f = lock(&self.s.m);
        f.unread = true;
        f.buf.clear();
        let over = f.fin || f.reset || f.dead.is_some();
        drop(f);
        if !over {
            self.mux.send(STOP, self.s.id, &[]);
        }
        self.mux.reap(&self.s);
    }
}

#[cfg(test)]
mod tests {
    use tokio::io::{DuplexStream, duplex};

    use super::*;

    fn pair() -> (super::super::Conn, DuplexStream) {
        let (near, far) = duplex(1 << 20);
        let peer = crate::Identity::generate().unwrap().tls(None, None).unwrap().1;
        (super::super::Conn::new(Wire::Tcp(Mux::start(near, None, None)), peer, true), far)
    }

    /// Reads one record that is not a ping.
    async fn next(far: &mut DuplexStream) -> (u8, u32, Vec<u8>) {
        loop {
            let mut h = [0; 9];
            far.read_exact(&mut h).await.unwrap();
            let mut p = vec![0; u32::from_be_bytes([h[5], h[6], h[7], h[8]]) as usize];
            far.read_exact(&mut p).await.unwrap();
            if h[0] != PING {
                return (h[0], u32::from_be_bytes([h[1], h[2], h[3], h[4]]), p);
            }
        }
    }

    #[tokio::test]
    async fn flow_control() {
        let (conn, mut far) = pair();
        let (mut tx, _rx) = conn.open().await.unwrap();
        let (mut other, _rx2) = conn.open().await.unwrap();
        let big = tokio::spawn(async move {
            for _ in 0..3 {
                tx.frame(crate::wire::DATA, &[&vec![7; 700 << 10]]).await.unwrap();
            }
            tx.finish();
        });
        assert_eq!((next(&mut far).await.0, next(&mut far).await.0), (OPEN, OPEN));
        let mut got = 0;
        while got < WINDOW_SIZE {
            let (kind, id, p) = next(&mut far).await;
            assert_eq!((kind, id), (DATA, 1));
            assert!(p.len() <= MAX_RECORD);
            got += p.len();
        }
        assert_eq!(got, WINDOW_SIZE, "not a byte more than allowed");
        // A stream that waits must not hold up the others.
        other.frame(crate::wire::DATA, &[b"hi"]).await.unwrap();
        assert_eq!(next(&mut far).await, (DATA, 3, b"\x07\0\0\0\x02hi".to_vec()));
        far.write_all(&record(WINDOW, 1, &(4u32 << 20).to_be_bytes())).await.unwrap();
        loop {
            match next(&mut far).await {
                (DATA, 1, p) => got += p.len(),
                (kind, id, _) => {
                    assert_eq!((kind, id), (FIN, 1));
                    break;
                }
            }
        }
        assert_eq!(got, 3 * ((700 << 10) + 5));
        big.await.unwrap();
        // An unfinished stream is reset, and an unread one is stopped.
        drop(other);
        drop(_rx2);
        assert_eq!((next(&mut far).await.0, next(&mut far).await.0), (RESET, STOP));
    }

    #[tokio::test]
    async fn the_end_of_a_stream() {
        let (conn, mut far) = pair();
        let (_tx, mut a) = conn.open().await.unwrap();
        let (_tx, mut b) = conn.open().await.unwrap();
        let (_tx, mut c) = conn.open().await.unwrap();
        let frame = [crate::wire::DATA, 0, 0, 0, 2, 1, 2];
        for r in [record(DATA, 1, &frame), record(FIN, 1, &[]), record(DATA, 3, &frame[..6]), record(FIN, 3, &[])] {
            far.write_all(&r).await.unwrap();
        }
        assert_eq!(a.frame().await.unwrap(), Some((crate::wire::DATA, vec![1, 2])));
        assert!(a.frame().await.unwrap().is_none(), "a clean end");
        assert!(matches!(b.frame().await, Err(Fault::Reset(_))), "an end inside a frame");
        drop(far);
        assert!(matches!(c.frame().await, Err(Fault::Lost(_))), "a lost connection is not an end");
        assert!(a.frame().await.unwrap().is_none(), "what is over stays over");
        assert!(!conn.usable() && conn.open().await.is_err());
    }

    #[tokio::test]
    async fn hostile_records() {
        let full = |id| record(DATA, id, &[0; MAX_RECORD]);
        let cases: Vec<(&str, Vec<u8>)> = vec![
            ("a record over the limit", [&[DATA][..], &1u32.to_be_bytes(), &u32::MAX.to_be_bytes()].concat()),
            ("more than allowed", (0..=WINDOW_SIZE / MAX_RECORD).flat_map(|_| full(1)).collect()),
            ("an unknown kind", record(99, 1, &[])),
            ("a stream with our number", record(OPEN, 7, &[])),
            ("the same stream twice", [record(OPEN, 2, &[]), record(FIN, 2, &[]), record(OPEN, 2, &[])].concat()),
            ("data after the end", [record(FIN, 1, &[]), record(DATA, 1, &[1])].concat()),
            ("a short window", record(WINDOW, 1, &[1])),
            ("a long ping", record(PING, 0, &[0; 99])),
            ("too many streams", (1..=2000).flat_map(|i| record(OPEN, 2 * i, &[])).collect()),
        ];
        for (what, bytes) in cases {
            let (conn, mut far) = pair();
            let (_tx, _rx) = conn.open().await.unwrap();
            far.write_all(&bytes).await.ok();
            timeout(Duration::from_secs(5), conn.closed()).await.expect(what);
        }
        // These are strange, and harmless.
        let (conn, mut far) = pair();
        let (_tx, _rx) = conn.open().await.unwrap();
        for r in [
            record(DATA, 77, &[1]),
            record(PONG, 0, &[1]),
            record(WINDOW, 1, &[0xff; 4]),
            record(WINDOW, 1, &[0xff; 4]),
        ] {
            far.write_all(&r).await.unwrap();
        }
        for _ in 0..1000 {
            far.write_all(&record(PING, 0, &[5; 8])).await.unwrap();
            far.write_all(&record(GRAM, 0, &[9])).await.unwrap();
        }
        while next(&mut far).await != (PONG, 0, vec![5; 8]) {}
        assert!(conn.usable());
    }
}
