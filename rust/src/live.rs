//! Live terminals: the newest screen of a program on the host, and input that
//! arrives exactly once.

use std::collections::{BTreeMap, VecDeque};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant, SystemTime};

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use tokio::sync::{mpsc, watch};
use tokio::time::{MissedTickBehavior, interval, sleep, timeout};

use crate::client::{Client, Transport, settle};
use crate::command::{Command, JobResult};
use crate::error::{Error, Executed, Fault, Retry, bad, printable};
use crate::link::{Conn, Inbox, Receiver, Sender, Task, lock};
use crate::screen::{self, Row, Screen};
use crate::wire;

const PING_EVERY: Duration = Duration::from_millis(1500);
const PROBE_EVERY: Duration = Duration::from_millis(50); // while an answer is overdue
const PROBE_LATER: Duration = Duration::from_millis(200);
const PROBE_FAST: Duration = Duration::from_secs(10); // how long to probe that often
const MAX_PROBE: usize = 900; // bytes of input in one probe
const DEAD_AFTER: Duration = Duration::from_millis(1200); // silence that makes us try a new connection
const DEAD_TCP: Duration = Duration::from_millis(3500); // the same over TCP, which may be busy repeating
const JOIN_LIMIT: Duration = Duration::from_secs(3); // how long a new connection gets to answer
const LAST_FRAME: Duration = Duration::from_secs(2);

// What a host may make this side hold in memory.
const MAX_STATES: usize = 40; // screens the host may still build on
const MAX_FRESH: usize = 2_000_000; // cells in them
const MAX_HISTORY: usize = 1_000_000; // cells of scrolled-off lines not yet taken
const MAX_EVENTS: usize = 32;
const MAX_FAULTS: u32 = 5; // malformed messages in a row before giving up
const MAX_INPUT: usize = 8 << 20;

/// The size of a terminal window.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
pub struct Size {
    /// Columns.
    pub cols: u16,
    /// Rows.
    pub rows: u16,
    /// The width of a cell in pixels, so that programs can size images. 0 means
    /// unknown.
    #[serde(rename = "cell_w")]
    pub cell_width: u16,
    /// The height of a cell in pixels. 0 means unknown.
    #[serde(rename = "cell_h")]
    pub cell_height: u16,
}

impl Size {
    /// A window of this many columns and rows.
    pub fn new(cols: u16, rows: u16) -> Size {
        Size { cols, rows, cell_width: 0, cell_height: 0 }
    }
}

/// Something that a program asks of the person at the terminal. The host may be
/// hostile, so treat it as a request and not as an order.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub enum TerminalEvent {
    /// Put this on the clipboard.
    Clipboard(Vec<u8>),
    /// Show this message. Say which host it came from.
    Notify(String),
    /// Open this file on the host, or this link. Ask before you do, and never
    /// execute what you open.
    Show(String),
}

/// Lines that left the top of the screen.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
#[non_exhaustive]
pub struct History {
    /// The lines, the oldest first. Their widths may differ.
    pub lines: Vec<Row>,
    /// How many lines before these are missing, because the connection could not
    /// keep up or nobody took them.
    pub skipped: u64,
}

/// The state of the connection behind a terminal.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub struct Status {
    /// False while the host does not answer. The terminal then reconnects.
    pub online: bool,
    /// How long ago the host last said something.
    pub silence: Option<Duration>,
    /// The round-trip time.
    pub rtt: Option<Duration>,
    /// What carries the connection.
    pub transport: Option<Transport>,
    /// How many bytes were typed so far.
    pub typed: u64,
    /// How many of them the screen reflects. The host counts a byte once the
    /// program had a moment to react to it.
    pub echoed: u64,
}

/// A program's terminal, which runs on the host.
///
/// It does not fail when the network does. It reconnects by whatever path works,
/// until the program ends or the host refuses. Clones show the same terminal.
/// When the last one is dropped, this window closes and the program goes on. Use
/// [`Client::join_terminal`] to come back.
#[derive(Clone, Debug)]
pub struct Terminal {
    shared: Arc<Shared>,
    seen: watch::Receiver<u64>,
    _task: Arc<Task>,
}

struct Shared {
    client: Client,
    /// Names this window. The same across reconnects.
    viewer: String,
    job: String,
    /// The request that starts the program, sent on every join.
    start: Option<(String, Box<RawValue>)>,
    m: Mutex<State>,
    /// Counts what an application may want to look at.
    changed: watch::Sender<u64>,
    /// Tells the links that there is something to send.
    kick: watch::Sender<()>,
}

struct State {
    size: Size,
    resized: u64, // how often
    screen: Arc<Screen>,
    echoed: u64,
    lines: VecDeque<Row>,
    cells: usize, // in lines
    next_line: Option<u64>,
    skipped: u64,
    events: VecDeque<TerminalEvent>,
    input: VecDeque<u8>, // typed, not yet confirmed
    base: u64,           // offset of input[0]
    online: bool,
    conn: Option<Conn>,
    /// A join reached the host at some time.
    joined: bool,
    sent: u32,   // joins that may have reached it
    why: String, // the last failure
    end: Option<Result<JobResult, Error>>,
}

impl std::fmt::Debug for Shared {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{:?} {}", self.client, self.job)
    }
}

impl Client {
    /// Starts a program in a new terminal and returns once it runs.
    pub async fn terminal(&self, cmd: &Command, size: Size) -> Result<Terminal, Error> {
        let id = cmd.take_id()?;
        if cmd.stdin.is_some() {
            return Err(Error::refuse("bad_request", "a terminal has no piped input; use Terminal::send"));
        }
        let start = wire::raw(&cmd.in_terminal(size))?;
        let job = wire::job_id(&self.public_key().to_string(), &id);
        self.show(job, Some((id, start)), size).await
    }

    /// Shows the terminal of a job that already runs. Other windows may show it
    /// too. The one where someone typed last sets its size.
    pub async fn join_terminal(&self, job: &str, size: Size) -> Result<Terminal, Error> {
        self.show(job.into(), None, size).await
    }

    async fn show(&self, job: String, start: Option<(String, Box<RawValue>)>, size: Size) -> Result<Terminal, Error> {
        let m = Mutex::new(State {
            size,
            resized: 0,
            screen: Arc::new(Screen::blank(size.cols.max(1), size.rows.max(1))),
            echoed: 0,
            lines: VecDeque::new(),
            cells: 0,
            next_line: None,
            skipped: 0,
            events: VecDeque::new(),
            input: VecDeque::new(),
            base: 0,
            online: false,
            conn: None,
            joined: false,
            sent: 0,
            why: "no connection".into(),
            end: None,
        });
        let shared = Shared {
            client: self.clone(),
            viewer: wire::new_id(),
            job,
            start,
            m,
            changed: watch::channel(0).0,
            kick: watch::channel(()).0,
        };
        let shared = Arc::new(shared);
        let seen = shared.changed.subscribe();
        let task = Arc::new(Task(tokio::spawn(shared.clone().live()).abort_handle()));
        let mut t = Terminal { shared, seen, _task: task };
        let first = async {
            while !t.shared.settled()? {
                t.seen.changed().await.ok();
            }
            Ok(())
        };
        match timeout(self.0.opts.retry_for, first).await {
            Ok(r) => r?,
            Err(_) => return Err(t.shared.unreached()),
        }
        t.seen.mark_changed(); // the first screen is news
        Ok(t)
    }
}

impl Terminal {
    /// Returns the name of the job, which works in all calls about jobs.
    pub fn job(&self) -> &str {
        &self.shared.job
    }

    /// Waits until there is something new since the last call on this clone: a
    /// screen, history, an event or a change of the connection. The first call
    /// returns at once. It is safe to cancel this.
    ///
    /// Returns false when the program has ended and everything was seen. Several
    /// changes may count as one, so a slow application skips screens and always
    /// gets the newest.
    pub async fn changed(&mut self) -> bool {
        let over = lock(&self.shared.m).end.is_some();
        if over && !self.seen.has_changed().unwrap_or(false) {
            return false;
        }
        self.seen.changed().await.is_ok()
    }

    /// Returns the newest screen.
    pub fn screen(&self) -> Arc<Screen> {
        lock(&self.shared.m).screen.clone()
    }

    /// Types bytes, as a terminal would send them. Returns how many bytes were
    /// typed so far. The screen reflects these once [`Status::echoed`] is at
    /// least that.
    ///
    /// Each byte reaches the program exactly once and in order, however often the
    /// connection breaks. If the program does not read for a long time, this
    /// fails with `not_reading` and none of the bytes are typed.
    pub fn send(&self, data: &[u8]) -> Result<u64, Error> {
        let mut m = lock(&self.shared.m);
        if m.end.is_some() {
            return Err(Error::refuse("not_running", "the program has ended"));
        }
        if m.input.len() + data.len() > MAX_INPUT {
            return Err(Error::new(
                "not_reading",
                "too much input is waiting already",
                Executed::No,
                Retry::AfterChange,
            ));
        }
        m.input.extend(data);
        self.shared.kick.send_replace(());
        Ok(m.typed())
    }

    /// Tells the program the new size of the window.
    pub fn resize(&self, size: Size) {
        let mut m = lock(&self.shared.m);
        m.size = size;
        m.resized += 1;
        self.shared.kick.send_replace(());
    }

    /// Takes the lines that left the top of the screen since the last call on any
    /// clone. After joining, they start with some recent ones.
    pub fn take_history(&self) -> History {
        let mut m = lock(&self.shared.m);
        m.cells = 0;
        History { lines: std::mem::take(&mut m.lines).into(), skipped: std::mem::take(&mut m.skipped) }
    }

    /// Takes what programs asked for since the last call on any clone.
    pub fn take_events(&self) -> Vec<TerminalEvent> {
        std::mem::take(&mut lock(&self.shared.m).events).into()
    }

    /// Returns the state of the connection.
    pub fn status(&self) -> Status {
        let m = lock(&self.shared.m);
        let conn = m.conn.as_ref();
        Status {
            online: m.online,
            silence: conn.map(|c| c.heard().elapsed()),
            rtt: conn.map(Conn::rtt),
            transport: conn.map(|c| if c.is_quic() { Transport::Quic } else { Transport::Tcp }),
            typed: m.typed(),
            echoed: m.echoed,
        }
    }

    /// Waits until the program ends and returns its result. The error says why
    /// the terminal cannot be shown any longer. The program may then still run.
    pub async fn wait(&self) -> Result<JobResult, Error> {
        let mut seen = self.shared.changed.subscribe();
        loop {
            if let Some(end) = &lock(&self.shared.m).end {
                return end.clone();
            }
            if seen.changed().await.is_err() {
                return Err(self.shared.unreached());
            }
        }
    }
}

impl State {
    fn typed(&self) -> u64 {
        self.base + self.input.len() as u64
    }

    /// Forgets input that the host has.
    fn confirm(&mut self, n: u64) {
        let d = n.saturating_sub(self.base);
        if d > 0 && d <= self.input.len() as u64 {
            self.input.drain(..d as usize);
            self.base = n;
        }
    }

    /// The input from `at` on, at most `max` bytes.
    fn input_from(&self, at: u64, max: usize) -> Vec<u8> {
        let i = (at.saturating_sub(self.base) as usize).min(self.input.len());
        self.input.range(i..).take(max).copied().collect()
    }

    fn scrolled(&mut self, mut start: u64, mut rows: Vec<Row>) {
        match self.next_line {
            Some(next) if start > next => self.skipped = self.skipped.saturating_add(start - next),
            Some(next) => {
                rows.drain(..rows.len().min((next - start) as usize)); // we have these
                start = next;
            }
            None => {}
        }
        if rows.is_empty() {
            return;
        }
        self.next_line = Some(start + rows.len() as u64);
        self.cells += rows.iter().map(|r| r.cells().len() + 1).sum::<usize>();
        self.lines.extend(rows);
        while self.cells > MAX_HISTORY {
            let Some(r) = self.lines.pop_front() else { return };
            self.cells -= r.cells().len() + 1;
            self.skipped = self.skipped.saturating_add(1);
        }
    }
}

/// One attempt to show the terminal over one connection.
struct Link {
    tag: u64,
    path: Arc<Path>,
    born: Instant,
    up: Option<Instant>,
    _task: Task,
}

enum Note {
    Up,
    Over(Box<Result<JobResult, Fault>>),
}

type Notes = mpsc::UnboundedSender<(u64, Note)>;

/// The connection of a link, and how long it has been silent.
#[derive(Default)]
struct Path {
    conn: OnceLock<Conn>,
    /// Since when an answer is due.
    asked: Mutex<Option<Instant>>,
}

impl Path {
    fn expect(&self) {
        lock(&self.asked).get_or_insert_with(Instant::now);
    }

    /// How long the host has left a question unanswered.
    fn silence(&self) -> Duration {
        let mut asked = lock(&self.asked);
        if let Some(conn) = self.conn.get() {
            *asked = asked.filter(|at| conn.heard() < *at);
        }
        asked.map_or(Duration::ZERO, |at| at.elapsed())
    }

    /// How long an answer may take before something must be wrong.
    fn patience(&self) -> Duration {
        2 * self.conn.get().map_or(Duration::ZERO, Conn::rtt) + Duration::from_millis(100)
    }

    fn is_quic(&self) -> bool {
        self.conn.get().is_some_and(Conn::is_quic)
    }

    fn is_dead(&self) -> bool {
        self.silence() > if self.is_quic() { DEAD_AFTER.max(2 * self.patience()) } else { DEAD_TCP }
    }

    /// How long to wait before the next probe, if one is due at all.
    ///
    /// A host that has not answered for longer than it should is asked again and
    /// again, in packets so small that the first one through ends the wait.
    /// QUIC's own timers take longer, because they double each time.
    fn overdue(&self) -> Option<Duration> {
        let silence = self.silence();
        if silence.is_zero() || !self.is_quic() {
            return None; // TCP repeats by itself, and in order
        }
        Some(match self.patience().checked_sub(silence) {
            Some(left) if !left.is_zero() => left,
            _ if silence < PROBE_FAST => PROBE_EVERY,
            _ => PROBE_LATER,
        })
    }
}

#[derive(Serialize)]
struct Join<'a> {
    viewer: &'a str,
    tag: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    start_id: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    start: Option<&'a RawValue>,
    #[serde(skip_serializing_if = "Option::is_none")]
    job: Option<&'a str>,
    size: Size,
    hist: i64,
    from: u64,
}

#[derive(Deserialize)]
struct Joined {
    #[serde(default)]
    input: u64,
}

#[derive(Deserialize)]
struct Exit {
    #[serde(default)]
    seq: u64,
    result: JobResult,
}

#[derive(Deserialize, Default)]
struct Asked {
    #[serde(default)]
    text: String,
    #[serde(default)]
    data: String,
}

impl Shared {
    /// Tells the application to look again. Call it with the state locked, so
    /// that nobody sees the news before the change.
    fn news(&self) {
        self.changed.send_modify(|n| *n = n.wrapping_add(1));
    }

    fn settled(&self) -> Result<bool, Error> {
        let m = lock(&self.m);
        match &m.end {
            Some(Err(e)) => Err(e.clone()),
            Some(Ok(_)) => Ok(true),
            None => Ok(m.joined),
        }
    }

    fn unreached(&self) -> Error {
        let m = lock(&self.m);
        let (code, executed) =
            if m.sent > 0 { ("connection_lost", Executed::Unknown) } else { ("unreachable", Executed::No) };
        let mut e = Error::new(code, m.why.clone(), executed, Retry::SameId);
        e.job = (m.sent > 0).then(|| self.job.clone());
        e
    }

    async fn live(self: Arc<Self>) {
        let end = self.keep_up().await;
        let mut m = lock(&self.m);
        let end = end.map_err(|e| {
            let mut e = settle(e, m.sent > 1, Some(&self.job));
            if m.joined {
                (e.executed, e.job) = (Executed::Yes, Some(self.job.clone()));
            }
            e
        });
        (m.end, m.online, m.conn) = (Some(end), false, None);
        self.news();
    }

    fn attach(self: &Arc<Self>, notes: &Notes) -> Link {
        let (tag, path) = (u64::from_be_bytes(wire::random()) | 1, Arc::<Path>::default());
        let (me, to, notes) = (self.clone(), path.clone(), notes.clone());
        let task = tokio::spawn(async move {
            let r = me.connect_and_join(tag, &to, &notes).await;
            notes.send((tag, Note::Over(Box::new(r)))).ok();
        });
        Link { tag, path, born: Instant::now(), up: None, _task: Task(task.abort_handle()) }
    }

    /// Keeps one good link, and looks for another one as soon as it is silent for
    /// too long. Returns when the program ends or the host refuses.
    async fn keep_up(self: &Arc<Self>) -> Result<JobResult, Error> {
        let (notes, mut news) = mpsc::unbounded_channel();
        let (mut cur, mut next) = (None::<Link>, Some(self.attach(&notes)));
        let mut retry: Option<Instant> = None;
        let (mut fails, mut faults) = (0u32, 0u32);
        let mut tick = interval(Duration::from_millis(500));
        tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
        let mut wall = SystemTime::now(); // unlike Instant, it goes on while the machine sleeps
        loop {
            let pause = retry.map_or(Duration::MAX, |t| t.saturating_duration_since(Instant::now()));
            tokio::select! {
                Some((tag, note)) = news.recv() => {
                    let (is_cur, is_next) = (cur.as_ref().is_some_and(|l| l.tag == tag), next.as_ref().is_some_and(|l| l.tag == tag));
                    match note {
                        Note::Up if is_next => {
                            if let Some(old) = cur.take().filter(|old| old.path.is_dead()) {
                                // Others that wait on that connection should not wait any longer.
                                old.path.conn.get().inspect(|c| c.close());
                            }
                            cur = next.take();
                            (fails, retry) = (0, None);
                            if let Some(l) = &mut cur {
                                l.up = Some(Instant::now());
                                let mut m = lock(&self.m);
                                (m.conn, m.online, m.joined) = (l.path.conn.get().cloned(), true, true);
                                self.news();
                            }
                        }
                        Note::Over(r) if is_cur || is_next => {
                            let fault = match *r {
                                Ok(r) => return Ok(r),
                                Err(Fault::Final(e)) => return Err(e),
                                Err(f) => f,
                            };
                            let link = if is_cur { cur.take() } else { next.take() };
                            {
                                let mut m = lock(&self.m);
                                m.why = fault.to_string();
                                if is_cur {
                                    (m.online, m.conn) = (false, None);
                                    self.news();
                                }
                            }
                            let lasted = link.and_then(|l| l.up).map_or(Duration::ZERO, |t| t.elapsed());
                            if !matches!(fault, Fault::Bad(_)) || lasted > Duration::from_secs(30) {
                                faults = 0;
                            } else {
                                faults += 1;
                                if faults == MAX_FAULTS {
                                    return Err(Error::new("bad_response", format!("the host keeps breaking the protocol: {fault}"), Executed::Unknown, Retry::Never));
                                }
                            }
                            if cur.is_none() && next.is_none() {
                                let pause = Duration::from_millis(100 << fails.min(4)).min(Duration::from_secs(1));
                                retry = Some(Instant::now() + pause.max(Duration::from_millis((200 << faults) - 200)));
                                fails += 1;
                            }
                        }
                        _ => {} // from a link that is gone
                    }
                }
                () = sleep(pause), if retry.is_some() => {
                    retry = None;
                    next = Some(self.attach(&notes));
                }
                _ = tick.tick() => {
                    let now = SystemTime::now();
                    let slept = now.duration_since(wall).is_ok_and(|d| d > Duration::from_secs(5));
                    wall = now;
                    if let Some(c) = &cur {
                        let retire = |yes| c.path.conn.get().inspect(|conn| conn.retire(yes));
                        match &next {
                            None if slept || c.path.is_dead() => {
                                retire(true);
                                next = Some(self.attach(&notes));
                                self.set_online(false);
                            }
                            // The old path came back first.
                            Some(n) if c.path.silence() < Duration::from_millis(500) && n.born.elapsed() > Duration::from_secs(1) => {
                                retire(false);
                                next = None;
                                self.set_online(true);
                            }
                            _ => {}
                        }
                    }
                    if let Some(n) = next.as_ref().filter(|n| n.born.elapsed() > JOIN_LIMIT + Duration::from_secs(fails.min(5).into())) {
                        n.path.conn.get().inspect(|conn| conn.retire(true)); // it never said a word
                        fails += 1;
                        next = Some(self.attach(&notes));
                    }
                }
            }
        }
    }

    fn set_online(&self, on: bool) {
        lock(&self.m).online = on;
        self.news();
    }

    async fn connect_and_join(&self, tag: u64, path: &Path, notes: &Notes) -> Result<JobResult, Fault> {
        let conn = self.client.connect().await?;
        path.conn.set(conn.clone()).ok();
        loop {
            match self.join(tag, path, &conn, notes).await {
                Err(Fault::Rejected) => {} // the host restarted; it takes the request now
                Err(f @ Fault::Lost(_)) => {
                    conn.close();
                    return Err(conn.mismatch().unwrap_or(f));
                }
                r => return r,
            }
        }
    }

    async fn join(&self, tag: u64, path: &Path, conn: &Conn, notes: &Notes) -> Result<JobResult, Fault> {
        let mut inbox = conn.inbox(tag); // before the host can send anything to it
        let (params, resized, from) = {
            let mut m = lock(&self.m);
            let join = Join {
                viewer: &self.viewer,
                tag,
                start_id: self.start.as_ref().map(|s| s.0.as_str()),
                start: self.start.as_ref().map(|s| &*s.1),
                job: self.start.is_none().then_some(self.job.as_str()),
                size: m.size,
                hist: m.next_line.map_or(-1, |n| n as i64),
                from: m.base,
            };
            let params = wire::raw(&join).map_err(Fault::Final)?;
            m.sent += 1;
            (params, m.resized, m.base)
        };
        let (mut tx, mut rx) = self.client.request(conn, "job.live", &wire::new_id(), &params).await?;
        let (seq, ack) = (watch::channel(0).0, AtomicU64::new(0));
        tokio::select! {
            r = self.read(&mut rx, conn, tag, notes, &seq) => r,
            f = self.frames(&mut inbox, conn, tag, &seq, &ack) => Err(f),
            never = self.write(&mut tx, path, conn, tag, &ack, resized, from) => match never {},
        }
    }

    /// Handles what comes over the request stream.
    async fn read(
        &self,
        rx: &mut Receiver,
        conn: &Conn,
        tag: u64,
        notes: &Notes,
        seq: &watch::Sender<u64>,
    ) -> Result<JobResult, Fault> {
        loop {
            let (kind, b) = rx.next().await?;
            conn.touch();
            if kind == wire::HISTORY {
                let b = &mut b.as_slice();
                let Some(start) = wire::varint(b).filter(|n| *n < 1 << 62) else {
                    return bad("a damaged history frame");
                };
                let rows = screen::lines(b)?;
                let mut m = lock(&self.m);
                m.scrolled(start, rows);
                self.news();
            }
            if kind != wire::EVENT {
                continue;
            }
            let ev = wire::Event::parse(&b)?;
            match ev.kind.as_str() {
                "started" => {
                    let j: Joined = ev.read()?;
                    lock(&self.m).confirm(j.input);
                    notes.send((tag, Note::Up)).ok();
                }
                "exit" => {
                    let x: Exit = ev.read()?;
                    // The last screen may still be on its way.
                    timeout(LAST_FRAME, seq.subscribe().wait_for(|n| *n >= x.seq)).await.ok();
                    return Ok(x.result);
                }
                kind => {
                    let a: Asked = ev.read().unwrap_or_default();
                    let event = match kind {
                        "clipboard" => TerminalEvent::Clipboard(wire::unpack(a.data, "base64").unwrap_or_default()),
                        "notify" => TerminalEvent::Notify(printable(&a.text, 1024)),
                        "show" => TerminalEvent::Show(printable(&a.text, 4096)),
                        _ => continue,
                    };
                    let mut m = lock(&self.m);
                    if m.events.len() < MAX_EVENTS {
                        m.events.push_back(event);
                        self.news();
                    }
                }
            }
        }
    }

    /// Decodes screens and confirms them, so that the host can build on them.
    async fn frames(
        &self,
        inbox: &mut Inbox,
        conn: &Conn,
        tag: u64,
        seq: &watch::Sender<u64>,
        unsent: &AtomicU64,
    ) -> Fault {
        let mut states = BTreeMap::from([(0, (Arc::new(Screen::blank(1, 1)), 0))]);
        loop {
            let done = match inbox.next().await {
                Ok(frame) => self.frame(&frame, *seq.borrow(), &mut states),
                Err(f) => return f,
            };
            let n = match done {
                Ok(Some(n)) => n,
                Ok(None) => continue,
                Err(f) => return f,
            };
            seq.send_replace(n);
            if !conn.datagram([&[wire::SEEN][..], &tag.to_be_bytes(), &n.to_be_bytes()].concat()) {
                unsent.store(n, Ordering::Relaxed);
                self.kick.send_replace(());
            }
        }
    }

    /// Applies one frame and returns its number, or None if it is an old one.
    fn frame(
        &self,
        frame: &[u8],
        newest: u64,
        states: &mut BTreeMap<u64, (Arc<Screen>, usize)>,
    ) -> Result<Option<u64>, Fault> {
        let b = &mut &frame[..];
        let (Some(seq), Some(base), Some(echo)) = (wire::varint(b), wire::varint(b), wire::varint(b)) else {
            return bad("a damaged screen frame");
        };
        if seq <= newest {
            return Ok(None);
        }
        // The host builds on this one until it hears of a newer one. It is not
        // coming back, so waiting would not help.
        let Some((from, _)) = states.get(&base) else { return bad("a screen frame builds on one that is gone") };
        let (screen, fresh) = from.apply(b)?;
        let screen = Arc::new(screen);
        *states = states.split_off(&base); // the host never refers to older ones again
        states.insert(seq, (screen.clone(), fresh));
        trim(states, base, seq);
        let mut m = lock(&self.m);
        m.confirm(echo);
        m.echoed = m.echoed.max(echo.min(m.typed()));
        m.screen = screen;
        self.news();
        Ok(Some(seq))
    }

    /// Types queued input, reports the window size, and pings. It never returns,
    /// because the other direction of the stream says why it broke.
    #[allow(clippy::too_many_arguments)]
    async fn write(
        &self,
        tx: &mut Sender,
        path: &Path,
        conn: &Conn,
        tag: u64,
        ack: &AtomicU64,
        mut resized: u64,
        mut pos: u64,
    ) -> std::convert::Infallible {
        #[derive(Serialize)]
        #[serde(rename_all = "lowercase")]
        enum Control {
            Resize(Size),
            Ack(u64),
        }
        let mut kicks = self.kick.subscribe();
        kicks.mark_changed(); // something may have come in before we subscribed
        let mut tick = interval(PING_EVERY);
        tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
        tick.reset();
        let broken = async {
            loop {
                let (typed, size) = {
                    let m = lock(&self.m);
                    pos = pos.max(m.base);
                    let size = (m.resized != std::mem::replace(&mut resized, m.resized)).then_some(m.size);
                    (m.input_from(pos, 32 << 10), size)
                };
                if let Some(size) = size {
                    tx.json(wire::CONTROL, &Control::Resize(size)).await?;
                }
                let seen = ack.swap(0, Ordering::Relaxed);
                if seen > 0 {
                    tx.json(wire::CONTROL, &Control::Ack(seen)).await?;
                }
                if !typed.is_empty() {
                    path.expect();
                    tx.frame(wire::STDIN, &[&pos.to_be_bytes(), &typed]).await?;
                    pos += typed.len() as u64;
                    continue;
                }
                let late = path.overdue();
                tokio::select! {
                    _ = kicks.changed() => {}
                    () = sleep(late.unwrap_or_default()), if late.is_some() => {
                        if path.silence() >= path.patience() {
                            let m = lock(&self.m);
                            conn.datagram([&[wire::KEYS][..], &tag.to_be_bytes(), &m.base.to_be_bytes(), &m.input_from(m.base, MAX_PROBE)].concat());
                        }
                    }
                    _ = tick.tick() => {
                        path.expect();
                        conn.datagram([&[wire::PING][..], &[0; 8]].concat());
                    }
                }
            }
        };
        let _: Result<(), Fault> = broken.await;
        std::future::pending().await
    }
}

/// Forgets the oldest screens between `base` and the newest if there are too
/// many.
fn trim(states: &mut BTreeMap<u64, (Arc<Screen>, usize)>, base: u64, newest: u64) {
    let mut fresh: usize = states.values().map(|s| s.1).sum();
    while states.len() > MAX_STATES || fresh > MAX_FRESH {
        let Some(old) = states.keys().find(|n| **n != base && **n != newest).copied() else { return };
        fresh -= states.remove(&old).map_or(0, |s| s.1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::screen::tests::Enc;
    use crate::testing::{Asked, Fake};

    const STARTED: &[u8] = br#"{"type":"started","result":{"job":"j1","input":0}}"#;

    /// A frame that shows `text` on a screen of one row.
    fn shows(seq: u64, base: u64, text: &str) -> Vec<u8> {
        Enc::default().u(seq).u(base).u(0).b(&Enc::head(text.len() as u64, 1).run(0).s(text).0).0
    }

    /// Shows a good screen and then what the test wants, on every attachment.
    fn host(then: Vec<Vec<u8>>) -> Fake {
        Fake::start(move |mut a: Asked| {
            let then = then.clone();
            async move {
                a.frame(wire::EVENT, STARTED).await;
                a.push(&shows(1, 0, "good")).await;
                tokio::time::sleep(Duration::from_millis(50)).await;
                for f in &then {
                    a.push(f).await;
                }
                a.tx.stopped().await.ok(); // until the client goes away
            }
        })
    }

    async fn show(c: &Client) -> Terminal {
        c.terminal(&Command::new("x"), Size::new(4, 1)).await.unwrap()
    }

    #[tokio::test]
    async fn hostile_screens() {
        let on = |b: Vec<u8>| Enc::default().u(2).u(1).u(0).b(&b).0;
        let cases = [
            ("garbage", on(vec![0xff; 100])),
            ("an empty frame", vec![]),
            ("a screen that is too large", on(Enc::head(1000, 1000).u(1000 << 2).0)),
            ("an escape sequence", on(Enc::head(9, 1).run(0).s("\x1b[31mhi").0)),
            ("a base that never was", shows(9, 5, "evil")),
            (
                "a compression bomb",
                on([vec![1], miniz_oxide::deflate::compress_to_vec(&vec![0; 64 << 20], 1)].concat()),
            ),
        ];
        let all = cases.map(|(what, frame)| async move {
            let host = host(vec![frame]);
            let mut t = show(&host.client()).await;
            let e = timeout(Duration::from_secs(20), t.wait()).await.expect(what).unwrap_err();
            assert_eq!((e.code.as_str(), e.executed, e.job.is_some()), ("bad_response", Executed::Yes, true), "{what}");
            assert_eq!(t.screen().to_string(), "good", "{what}");
            assert_eq!(
                host.requests.load(Ordering::SeqCst),
                MAX_FAULTS as usize,
                "{what}: it tries again, but not forever"
            );
            while t.changed().await {}
        });
        let mut set = tokio::task::JoinSet::new();
        all.into_iter().for_each(|one| drop(set.spawn(one)));
        set.join_all().await;
    }

    #[tokio::test]
    async fn old_frames_and_strangers_are_ignored() {
        let host = host(vec![shows(5, 1, "five"), shows(3, 1, "three"), shows(5, 1, "again")]);
        let c = host.client();
        let (mut a, mut b) = (show(&c).await, show(&c).await); // on one connection
        for t in [&mut a, &mut b] {
            while t.screen().to_string() != "five" {
                assert!(t.changed().await);
            }
        }
        sleep(Duration::from_millis(200)).await;
        assert_eq!((a.screen().to_string(), b.screen().to_string()), ("five".into(), "five".into()));
    }

    /// The host may flood a terminal, and the client must hold on to only so much.
    #[tokio::test]
    async fn floods() {
        let rows = |n: u64| {
            let line = Enc::default().u(100).u(0).0;
            (0..n).fold(Enc(vec![0]).u(n), |e, _| e.u(line.len() as u64).b(&line)).0
        };
        let host = Fake::start(move |mut a: Asked| async move {
            a.frame(wire::EVENT, STARTED).await;
            for i in 0..20 {
                a.frame(wire::HISTORY, &Enc::default().u(1000 + i * 1000).b(&rows(1000)).0).await;
            }
            for _ in 0..100 {
                a.frame(wire::EVENT, br#"{"type":"notify","result":{"text":"a\u001b]0;b"}}"#).await;
                a.frame(wire::EVENT, br#"{"type":"something new","result":7}"#).await;
            }
            for i in 1..200 {
                a.push(&shows(i, 0, &format!("{i:04}"))).await;
            }
            a.frame(
                wire::EVENT,
                br#"{"type":"exit","result":{"seq":199,"result":{"job":"j1","state":"exited","exit_code":0}}}"#,
            )
            .await;
            a.tx.finish().ok();
            a.tx.stopped().await.ok();
        });
        let t = show(&host.client()).await;
        assert!(t.wait().await.unwrap().success());
        assert_eq!(t.screen().to_string(), "0199", "the last screen comes before the end");
        let events = t.take_events();
        assert_eq!((events.len(), &events[0]), (MAX_EVENTS, &TerminalEvent::Notify("a]0;b".into())));
        let h = t.take_history();
        assert_eq!(h.lines.len(), MAX_HISTORY / 101);
        assert_eq!(h.lines.len() as u64 + h.skipped, 20_000);
        assert_eq!(t.take_history(), History::default());
    }

    #[test]
    fn input_and_history_that_arrive_twice() {
        let state = || State {
            size: Size::new(1, 1),
            resized: 0,
            screen: Arc::new(Screen::blank(1, 1)),
            echoed: 0,
            lines: VecDeque::new(),
            cells: 0,
            next_line: None,
            skipped: 0,
            events: VecDeque::new(),
            input: b"hello".to_vec().into(),
            base: 10,
            online: false,
            conn: None,
            joined: false,
            sent: 0,
            why: String::new(),
            end: None,
        };
        let mut m = state();
        for (n, base, left) in [(9, 10, "hello"), (12, 12, "llo"), (12, 12, "llo"), (99, 12, "llo"), (15, 15, "")] {
            m.confirm(n);
            assert_eq!((m.base, m.input_from(0, 99)), (base, left.as_bytes().to_vec()), "{n}");
        }
        let row = |n: u64| Screen::blank(n as u16, 1).rows[0].clone(); // tells lines apart by their width
        let lines = |from: u64, to: u64| (from..to).map(row).collect::<Vec<_>>();
        let mut m = state();
        m.scrolled(5, lines(5, 8));
        m.scrolled(6, lines(6, 10)); // two of them again
        m.scrolled(3, lines(3, 5));
        m.scrolled(12, lines(12, 14)); // two are missing
        let got: Vec<_> = m.lines.iter().map(|r| r.cells().len()).collect();
        assert_eq!((got, m.skipped, m.next_line), (vec![5, 6, 7, 8, 9, 12, 13], 2, Some(14)));
    }
}
