//! A byte connection that outlives the link that carries it. Each side holds what
//! the other has not confirmed and sends it again after a reconnect, so the two
//! programs never notice.

use std::collections::VecDeque;
use std::io;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll, Waker};
use std::time::{Duration, Instant};

use serde::Serialize;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::sync::{Notify, oneshot};
use tokio::time::{sleep, timeout_at};

use crate::client::{Client, Tries};
use crate::error::{Error, Executed, Fault, Retry, bad};
use crate::link::{Conn, Receiver, Sender, lock};
use crate::wire;

const HOLD: usize = 4 << 20; // bytes kept in memory per direction
const ACK_EVERY: u64 = 256 << 10;
const ACK_DELAY: Duration = Duration::from_millis(50);
const LINGER: Duration = Duration::from_secs(30); // to deliver the rest after a drop

/// A TCP connection from the host to some address, for reading and writing.
///
/// If the connection to the host breaks, it continues at the same byte. Neither
/// end notices anything but a pause.
///
/// `shutdown` ends the direction to the other side, and returns once the host has
/// everything. The other direction stays open. Dropping the tunnel also delivers
/// what was written, in the background, and then closes both directions. Call
/// `shutdown` first if the program is about to end.
#[derive(Debug)]
pub struct Tunnel(Arc<Shared>);

#[derive(Debug, Default)]
struct Shared {
    m: Mutex<Pipe>,
    /// There is something to send.
    work: Notify,
    /// There is room for more input.
    room: Notify,
    /// The program let go of the tunnel.
    gone: Notify,
}

/// Offsets count bytes from the start. The end of a direction counts as one more
/// byte, so it is confirmed and repeated like any other.
#[derive(Debug, Default)]
struct Pipe {
    out: VecDeque<u8>, // written, not yet confirmed
    base: u64,         // offset of out[0]
    ended: bool,       // nothing will be written any more
    end_confirmed: bool,
    input: VecDeque<u8>, // received, not yet read
    recv: u64,
    finished: bool, // the other side has ended
    /// Why nothing more will come or go.
    dead: Option<Error>,
    dropped: bool,
    reader: Option<Waker>,
    writer: Option<Waker>,
}

impl Client {
    /// Connects from the host to `address`, which is `name:port` as the host sees
    /// it. Returns once the connection is open.
    pub async fn connect_tcp(&self, address: &str) -> Result<Tunnel, Error> {
        let shared = Arc::new(Shared::default());
        let (tell, opened) = oneshot::channel();
        let carrier = Carrier {
            client: self.clone(),
            name: wire::new_id(),
            address: Some(address.into()),
            shared: shared.clone(),
            tell: Some(tell),
        };
        // Not tied to the tunnel, because what was written must still arrive.
        tokio::spawn(carrier.run());
        let tunnel = Tunnel(shared);
        match opened.await {
            Ok(()) => Ok(tunnel),
            Err(_) => Err(lock(&tunnel.0.m).dead.clone().unwrap_or_else(|| {
                Error::new("internal", "the runtime is shutting down", Executed::Unknown, Retry::Never)
            })),
        }
    }
}

fn broken(e: &Error) -> io::Error {
    let kind = match e.code.as_str() {
        "reset" => io::ErrorKind::ConnectionReset,
        "unreachable" | "connection_lost" => io::ErrorKind::TimedOut,
        _ => io::ErrorKind::ConnectionAborted,
    };
    io::Error::new(kind, e.clone())
}

impl AsyncRead for Tunnel {
    fn poll_read(self: Pin<&mut Self>, cx: &mut Context<'_>, buf: &mut ReadBuf<'_>) -> Poll<io::Result<()>> {
        let p = &mut *lock(&self.0.m);
        if !p.input.is_empty() {
            let part = p.input.as_slices().0;
            let n = part.len().min(buf.remaining());
            buf.put_slice(&part[..n]);
            p.input.drain(..n);
            self.0.room.notify_one();
            return Poll::Ready(Ok(()));
        }
        if p.finished {
            return Poll::Ready(Ok(()));
        }
        if let Some(e) = &p.dead {
            return Poll::Ready(Err(broken(e)));
        }
        p.reader = Some(cx.waker().clone());
        Poll::Pending
    }
}

impl AsyncWrite for Tunnel {
    fn poll_write(self: Pin<&mut Self>, cx: &mut Context<'_>, buf: &[u8]) -> Poll<io::Result<usize>> {
        let p = &mut *lock(&self.0.m);
        if let Some(e) = &p.dead {
            return Poll::Ready(Err(broken(e)));
        }
        if p.ended {
            return Poll::Ready(Err(io::ErrorKind::BrokenPipe.into()));
        }
        let n = buf.len().min(HOLD - p.out.len());
        if n == 0 && !buf.is_empty() {
            p.writer = Some(cx.waker().clone());
            return Poll::Pending;
        }
        p.out.extend(&buf[..n]);
        self.0.work.notify_one();
        Poll::Ready(Ok(n))
    }

    fn poll_flush(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(())) // nothing waits for a full buffer
    }

    fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        let p = &mut *lock(&self.0.m);
        if !p.ended {
            p.ended = true;
            self.0.work.notify_one();
        }
        if p.end_confirmed {
            return Poll::Ready(Ok(()));
        }
        if let Some(e) = &p.dead {
            return Poll::Ready(Err(broken(e)));
        }
        p.writer = Some(cx.waker().clone());
        Poll::Pending
    }
}

impl Drop for Tunnel {
    fn drop(&mut self) {
        let mut p = lock(&self.0.m);
        (p.dropped, p.ended) = (true, true);
        p.input = VecDeque::new();
        self.0.work.notify_one();
        self.0.room.notify_one();
        self.0.gone.notify_one();
    }
}

impl Pipe {
    fn wake(&mut self) {
        self.reader.take().into_iter().chain(self.writer.take()).for_each(Waker::wake);
    }

    fn end(&self) -> u64 {
        self.base + self.out.len() as u64
    }

    /// Drops what the other side has.
    fn confirm(&mut self, n: u64) -> Result<(), Fault> {
        if self.end_confirmed || n < self.base {
            return Ok(()); // an old confirmation
        }
        if n <= self.end() {
            self.out.drain(..(n - self.base) as usize);
        } else if n == self.end() + 1 && self.ended {
            self.out = VecDeque::new();
            self.end_confirmed = true;
        } else {
            return bad("the host confirms bytes that were never sent");
        }
        self.base = n;
        self.wake();
        Ok(())
    }

    fn receive(&mut self, offset: u64, b: &[u8]) -> Result<(), Fault> {
        let Some(skip) = self.recv.checked_sub(offset) else { return bad("bytes are missing in a tunnel") };
        if self.finished {
            return Ok(());
        }
        if b.is_empty() && skip == 0 {
            self.finished = true;
            self.recv += 1;
        } else if skip < b.len() as u64 {
            let b = &b[skip as usize..];
            if !self.dropped {
                self.input.extend(b);
            }
            self.recv += b.len() as u64;
        }
        self.wake();
        Ok(())
    }
}

/// Moves the bytes of one tunnel, over as many connections as it takes.
struct Carrier {
    client: Client,
    name: String,
    /// None once it is open. A host that lost the connection then says so,
    /// instead of making a second one.
    address: Option<String>,
    shared: Arc<Shared>,
    tell: Option<oneshot::Sender<()>>,
}

#[derive(Serialize)]
struct Params<'a> {
    conn: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    addr: Option<&'a str>,
    recv: u64,
    from: u64,
}

/// What to do next on the way out.
enum Step {
    Send(u8, u64, Vec<u8>),
    Wait(Option<Instant>),
    /// Both directions have ended.
    Done,
    /// The program is gone, but the other side still sends.
    Reset,
}

impl Carrier {
    async fn run(mut self) {
        let shared = self.shared.clone();
        let too_late = async {
            shared.gone.notified().await;
            sleep(LINGER).await;
        };
        let r = tokio::select! {
            r = self.persist() => r,
            () = too_late => Ok(()),
        };
        let mut p = lock(&self.shared.m);
        p.dead = r.err();
        p.wake();
    }

    async fn persist(&mut self) -> Result<(), Error> {
        let opts = &self.client.0.opts;
        let (window, mut tries) = (opts.resume_for, Tries::new(opts.retry_for));
        loop {
            let (fault, conn) = match self.client.connect().await {
                Ok(conn) => {
                    tries.sending();
                    let mut open = false;
                    let r = self.attempt(&conn, &mut open).await;
                    if open {
                        tries.progress(window);
                    }
                    match r {
                        Ok(()) => return Ok(()),
                        Err(f) => (f, Some(conn)),
                    }
                }
                Err(f) => (f, None),
            };
            tries.after(fault, conn.as_ref()).await?;
        }
    }

    async fn attempt(&mut self, conn: &Conn, open: &mut bool) -> Result<(), Fault> {
        let (recv, from) = {
            let p = lock(&self.shared.m);
            (p.recv, p.base)
        };
        let params =
            wire::raw(&Params { conn: &self.name, addr: self.address.as_deref(), recv, from }).map_err(Fault::Final)?;
        let (mut tx, mut rx) = self.client.request(conn, "tcp", &wire::new_id(), &params).await?;
        let shared = self.shared.clone();
        let receive = async {
            rx.event().await?;
            *open = true;
            self.address = None;
            if let Some(tell) = self.tell.take() {
                tell.send(()).ok();
            }
            shared.receive(&mut rx).await
        };
        // What is left to send does not wait for the answer. That saves a round trip.
        tokio::select! {
            r = receive => r,
            r = shared.transmit(&mut tx, from) => r,
        }
    }
}

impl Shared {
    async fn receive(&self, rx: &mut Receiver) -> Result<(), Fault> {
        loop {
            let (kind, b) = rx.next().await?;
            let b = &mut b.as_slice();
            match kind {
                // The other end broke. What it sent before is still in `input`.
                wire::EVENT => drop(wire::Event::parse(b)?),
                wire::ACK | wire::DATA => {
                    let Some(n) = wire::number(b) else { return bad("a short frame in a tunnel") };
                    if kind == wire::ACK {
                        lock(&self.m).confirm(n)?;
                        self.work.notify_one();
                        continue;
                    }
                    while lock(&self.m).input.len() >= HOLD {
                        self.room.notified().await;
                    }
                    lock(&self.m).receive(n, b)?;
                    self.work.notify_one();
                }
                _ => return bad("an unexpected frame in a tunnel"),
            }
        }
    }

    /// Sends data and confirmations. Returns when both directions have ended.
    async fn transmit(&self, tx: &mut Sender, mut pos: u64) -> Result<(), Fault> {
        let (mut told, mut tell_at) = (None, None);
        loop {
            match self.step(&mut pos, &mut told, &mut tell_at) {
                Step::Send(kind, offset, b) => tx.frame(kind, &[&offset.to_be_bytes(), &b]).await?,
                Step::Wait(None) => self.work.notified().await,
                Step::Wait(Some(at)) => drop(timeout_at(at.into(), self.work.notified()).await),
                Step::Done => {
                    tx.finish();
                    return Ok(());
                }
                Step::Reset => {
                    tx.frame(wire::EVENT, &[br#"{"type":"error","error":{"code":"reset","message":"connection closed","executed":"no","retry":"never"}}"#]).await?;
                    tx.finish();
                    return Ok(());
                }
            }
        }
    }

    fn step(&self, pos: &mut u64, told: &mut Option<u64>, tell_at: &mut Option<Instant>) -> Step {
        let p = lock(&self.m);
        *pos = (*pos).max(p.base); // the host may have more than we knew
        let news = *told != Some(p.recv);
        if news
            && (p.finished
                || told.is_none_or(|t| p.recv - t >= ACK_EVERY)
                || tell_at.is_some_and(|t| t <= Instant::now()))
        {
            (*told, *tell_at) = (Some(p.recv), None);
            return Step::Send(wire::ACK, p.recv, Vec::new());
        }
        if p.end_confirmed && p.finished {
            return Step::Done;
        }
        if p.end_confirmed && p.dropped {
            return Step::Reset;
        }
        let at = *pos;
        if at < p.end() {
            let i = (at - p.base) as usize;
            let part: Vec<u8> = p.out.range(i..).take(wire::CHUNK).copied().collect();
            *pos += part.len() as u64;
            return Step::Send(wire::DATA, at, part);
        }
        if p.ended && at == p.end() && !p.end_confirmed {
            *pos += 1;
            return Step::Send(wire::DATA, at, Vec::new());
        }
        if news {
            tell_at.get_or_insert_with(|| Instant::now() + ACK_DELAY);
        }
        Step::Wait(*tell_at)
    }
}
