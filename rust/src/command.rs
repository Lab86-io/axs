use std::collections::BTreeMap;
use std::ops::Range;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Deserializer, Serialize};
use tokio::sync::mpsc;

use crate::client::{Client, Tries, both};
use crate::error::{Error, Executed, Fault, Retry, printable};
use crate::link::{Conn, Sender, Task};
use crate::live::Size;
use crate::wire;

/// A program to run on the host.
///
/// The arguments reach the program as they are. No shell looks at them. For
/// shell syntax, use [`Command::script`].
#[derive(Debug, Clone)]
pub struct Command {
    params: Params,
    pub(crate) stdin: Option<Vec<u8>>,
    id: Option<String>,
}

/// Mirrors the parameters of `exec`. Whatever is not set is left out.
#[derive(Debug, Clone, Default, Serialize)]
pub(crate) struct Params {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    argv: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    script: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    cwd: Option<String>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    env: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    stdin: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pty: Option<Size>,
    #[serde(skip_serializing_if = "Option::is_none")]
    timeout_ms: Option<u64>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    stream: bool,
    #[serde(flatten)]
    view: View,
}

/// How much of a job's result to return.
#[derive(Debug, Clone, Default, Serialize)]
struct View {
    #[serde(skip_serializing_if = "Option::is_none")]
    wait_ms: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    head: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tail: Option<usize>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    clean: bool,
}

/// 0 would mean no limit at all.
fn ms(d: Duration) -> Option<u64> {
    Some(d.as_millis().clamp(1, i64::MAX as u128) as u64)
}

impl Command {
    fn from(params: Params) -> Command {
        Command { params, stdin: None, id: None }
    }

    /// Runs a program. The host looks for it in the user's usual `PATH`.
    pub fn new(program: impl Into<String>) -> Command {
        Command::from(Params { argv: vec![program.into()], ..Params::default() })
    }

    /// Runs text with the user's login shell, or with PowerShell on Windows.
    pub fn script(text: impl Into<String>) -> Command {
        Command::from(Params { script: Some(text.into()), ..Params::default() })
    }

    /// Runs the user's login shell. This only works in a terminal.
    pub fn login_shell() -> Command {
        Command::from(Params::default())
    }

    /// Adds one argument. A script does not take any.
    pub fn arg(mut self, arg: impl Into<String>) -> Command {
        self.params.argv.push(arg.into());
        self
    }

    /// Adds several arguments.
    pub fn args(mut self, args: impl IntoIterator<Item = impl Into<String>>) -> Command {
        self.params.argv.extend(args.into_iter().map(Into::into));
        self
    }

    /// Sets the folder to run in. It is absolute or starts with `~/`. Without
    /// this, it is the home folder.
    pub fn cwd(mut self, dir: impl Into<String>) -> Command {
        self.params.cwd = Some(dir.into());
        self
    }

    /// Sets an environment variable, on top of those of a login shell.
    pub fn env(mut self, name: impl Into<String>, value: impl Into<String>) -> Command {
        self.params.env.insert(name.into(), value.into());
        self
    }

    /// Gives the program this input, and then the end of input. Without it, the
    /// program reads from `/dev/null`.
    pub fn stdin(mut self, data: impl Into<Vec<u8>>) -> Command {
        self.stdin = Some(data.into());
        self
    }

    /// Stops the program after this long.
    pub fn timeout(mut self, after: Duration) -> Command {
        self.params.timeout_ms = ms(after);
        self
    }

    /// Makes [`Client::exec`] return after this long even if the program still
    /// runs. The result then says [`JobState::Running`].
    pub fn wait(mut self, at_most: Duration) -> Command {
        self.params.view.wait_ms = ms(at_most);
        self
    }

    /// Sets how many bytes from the start and the end of each output are part of
    /// the result. The default is 8192 each. The host caps the sum at 65536.
    /// This does not affect [`Client::run`], which returns everything.
    pub fn limits(mut self, head: usize, tail: usize) -> Command {
        (self.params.view.head, self.params.view.tail) = (Some(head), Some(tail));
        self
    }

    /// Drops escape sequences and overwritten progress lines from the result.
    pub fn clean(mut self) -> Command {
        self.params.view.clean = true;
        self
    }

    /// Names this run, with 16 to 64 characters of `A-Z a-z 0-9 _ -`.
    ///
    /// The host runs one id at most once, and answers a repeat with what
    /// happened the first time. Save the id before the call, and a program that
    /// crashed can find out later. Without this, each call has a new id, which is
    /// enough to survive lost connections.
    pub fn id(mut self, id: impl Into<String>) -> Command {
        self.id = Some(id.into());
        self
    }

    pub(crate) fn in_terminal(&self, size: Size) -> Params {
        Params { pty: Some(size), ..self.params.clone() }
    }

    pub(crate) fn take_id(&self) -> Result<String, Error> {
        let id = self.id.clone().unwrap_or_else(wire::new_id);
        if wire::valid_id(&id) { Ok(id) } else { Err(wire::bad_id()) }
    }
}

/// What a job is doing.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
#[non_exhaustive]
pub enum JobState {
    /// It still runs.
    Running,
    /// It ended by itself. See the exit code.
    Exited,
    /// A signal ended it.
    Signaled,
    /// The host lost track of it, for example because it restarted.
    #[serde(other)]
    Unknown,
}

/// What is known about a job.
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[non_exhaustive]
pub struct JobResult {
    /// The name of the job on this host.
    pub job: String,
    /// What it is doing.
    pub state: JobState,
    /// The exit code, if it exited.
    #[serde(default)]
    pub exit_code: Option<i64>,
    /// The signal that ended it, such as `SIGTERM`.
    #[serde(default, deserialize_with = "safe")]
    pub signal: String,
    /// Why the host stopped it: `timeout`, `killed`, `stdin_aborted`,
    /// `output_limit`, `abandoned` or `server_restarted`. Else empty.
    #[serde(default, deserialize_with = "safe")]
    pub reason: String,
    /// The program and its arguments, where the host repeats them. They may
    /// contain any character.
    #[serde(default)]
    pub argv: Vec<String>,
    /// When it started, by the clock of the host.
    #[serde(default = "epoch", deserialize_with = "time")]
    pub started_at: SystemTime,
    /// How long it ran, or has been running.
    #[serde(default, rename = "duration_ms", deserialize_with = "millis")]
    pub duration: Duration,
    /// True if this request id had run before. This is its first outcome.
    #[serde(default)]
    pub replayed: bool,
    /// Whether it runs in a terminal.
    #[serde(default)]
    pub pty: bool,
    /// Whether [`Client::join_terminal`] can show it.
    #[serde(default)]
    pub screen: bool,
    /// How many windows show it now.
    #[serde(default)]
    pub viewers: u32,
    /// The title of its terminal.
    #[serde(default, deserialize_with = "safe")]
    pub title: String,
    /// What it wrote to stdout. Only [`Client::exec`] and [`Client::wait_job`]
    /// set this. A terminal has one output, which is here.
    #[serde(default)]
    pub stdout: Option<Output>,
    /// What it wrote to stderr.
    #[serde(default)]
    pub stderr: Option<Output>,
}

impl JobResult {
    /// True if the program ended by itself with exit code 0, and nothing stopped
    /// it or cut off its input.
    pub fn success(&self) -> bool {
        self.state == JobState::Exited && self.exit_code == Some(0) && self.reason.is_empty()
    }
}

/// The start and the end of what a program wrote.
#[derive(Debug, Clone, PartialEq, Eq, Default, Deserialize)]
#[serde(try_from = "PackedOutput")]
#[non_exhaustive]
pub struct Output {
    /// How many bytes it wrote in total.
    pub size: u64,
    /// All of it, or only the start if `omitted` is set.
    pub data: Vec<u8>,
    /// The end, if something was left out.
    pub tail: Vec<u8>,
    /// The bytes left out. [`Client::read_output`] can fetch them.
    pub omitted: Option<Range<u64>>,
}

#[derive(Deserialize)]
struct PackedOutput {
    size: u64,
    #[serde(default)]
    data: String,
    #[serde(default)]
    tail: String,
    #[serde(default)]
    omitted: Option<(u64, u64)>,
    #[serde(default)]
    encoding: String,
}

impl TryFrom<PackedOutput> for Output {
    type Error = String;
    fn try_from(p: PackedOutput) -> Result<Output, String> {
        let unpack = |s| wire::unpack(s, &p.encoding);
        Ok(Output { size: p.size, data: unpack(p.data)?, tail: unpack(p.tail)?, omitted: p.omitted.map(|(a, b)| a..b) })
    }
}

impl Output {
    /// The output as text, with a note where something was left out. Bytes that
    /// are not UTF-8 become `U+FFFD`. It may contain escape sequences.
    pub fn text(&self) -> String {
        let mut s = String::from_utf8_lossy(&self.data).into_owned();
        if let Some(gap) = &self.omitted {
            s += &format!("\n[{} bytes left out]\n", gap.end.saturating_sub(gap.start));
            s += &String::from_utf8_lossy(&self.tail);
        }
        s
    }
}

pub(crate) fn safe<'a, D: Deserializer<'a>>(d: D) -> Result<String, D::Error> {
    Ok(printable(&String::deserialize(d)?, 1024))
}

pub(crate) fn epoch() -> SystemTime {
    UNIX_EPOCH
}

pub(crate) fn millis<'a, D: Deserializer<'a>>(d: D) -> Result<Duration, D::Error> {
    Ok(Duration::from_millis(i64::deserialize(d)?.max(0) as u64))
}

pub(crate) fn time<'a, D: Deserializer<'a>>(d: D) -> Result<SystemTime, D::Error> {
    Ok(UNIX_EPOCH.checked_add(millis(d)?).unwrap_or(UNIX_EPOCH))
}

/// What a host is, and what this client may do there.
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[non_exhaustive]
pub struct Info {
    /// The software of the server, such as `access/0.7.0`.
    #[serde(default, deserialize_with = "safe")]
    pub version: String,
    /// The name of the machine.
    #[serde(default, deserialize_with = "safe")]
    pub hostname: String,
    /// The system: `linux`, `darwin`, `windows` and so on.
    #[serde(default, deserialize_with = "safe")]
    pub os: String,
    /// The processor, such as `amd64` or `arm64`.
    #[serde(default, deserialize_with = "safe")]
    pub arch: String,
    /// The user that programs run as.
    #[serde(default, deserialize_with = "safe")]
    pub user: String,
    /// The home folder.
    #[serde(default, deserialize_with = "safe")]
    pub home: String,
    /// The login shell.
    #[serde(default, deserialize_with = "safe")]
    pub shell: String,
    /// The clock of the host.
    #[serde(default = "epoch", deserialize_with = "time")]
    pub time: SystemTime,
    /// The permissions of this key. Every entry must allow an action.
    #[serde(default)]
    pub caps: Vec<Caps>,
    /// Optional operations supported by this host, including `job.observe`.
    #[serde(default)]
    pub features: Vec<String>,
}

/// An acknowledgment from a job owner’s share or unshare request.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[non_exhaustive]
pub struct JobShare {
    /// Pair with a host name to identify the job on another client.
    pub job: String,
    /// Host clock deadline, or the Unix epoch for an unshare response.
    #[serde(deserialize_with = "time")]
    pub expires_at: SystemTime,
}

/// A set of permissions, as in section 11 of the protocol.
#[derive(Debug, Clone, PartialEq, Eq, Default, Deserialize)]
#[non_exhaustive]
pub struct Caps {
    /// The kinds of operations: `*`, `exec`, `fs.read`, `fs.write`, `net`.
    #[serde(default)]
    pub ops: Vec<String>,
    /// The allowed beginnings of commands. Empty means any.
    #[serde(default)]
    pub exec: Vec<Vec<String>>,
    /// The folders for files and working directories. Empty means any.
    #[serde(default)]
    pub paths: Vec<String>,
    /// The addresses that tunnels may reach. Empty means any.
    #[serde(default)]
    pub net: Vec<String>,
}

/// One of the two outputs of a program.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Stream {
    /// The usual output, and all output of a terminal.
    Stdout,
    /// Errors and messages.
    Stderr,
}

/// A piece of output, as it arrived.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Chunk {
    /// Where the program wrote it.
    pub stream: Stream,
    /// The bytes. A character may be split between two chunks.
    pub data: Vec<u8>,
}

#[derive(Serialize)]
struct JobParams<'a> {
    job: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    signal: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    stream: Option<Stream>,
    #[serde(skip_serializing_if = "is_zero")]
    offset: u64,
    #[serde(skip_serializing_if = "is_zero")]
    limit: u64,
    #[serde(skip_serializing_if = "is_zero")]
    offset_out: u64,
    #[serde(skip_serializing_if = "is_zero")]
    offset_err: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    wait_ms: Option<u64>,
}

fn is_zero(n: &u64) -> bool {
    *n == 0
}

impl JobParams<'_> {
    fn of(job: &str) -> JobParams<'_> {
        JobParams { job, signal: None, stream: None, offset: 0, limit: 0, offset_out: 0, offset_err: 0, wait_ms: None }
    }
}

impl Client {
    /// Runs a command and returns its result, with the start and the end of what
    /// it wrote.
    ///
    /// If the connection breaks, the client asks again. The host does not run
    /// the command twice.
    pub async fn exec(&self, cmd: &Command) -> Result<JobResult, Error> {
        let id = cmd.take_id()?;
        let params = Params { stdin: cmd.stdin.is_some(), ..cmd.params.clone() };
        self.ask("exec", Some(&id), &params, cmd.stdin.as_deref().map(|b| (wire::STDIN, b))).await
    }

    /// Starts a command and returns as soon as it runs. Its output can then be
    /// read while it arrives.
    pub async fn run(&self, cmd: &Command) -> Result<Run, Error> {
        let input = cmd.stdin.clone().map_or(Input::None, Input::Bytes);
        Ok(self.start(cmd, input).await?.0)
    }

    /// Like [`Client::run`], for input that is not known yet.
    pub async fn run_with_stdin(&self, cmd: &Command) -> Result<(Run, Stdin), Error> {
        if cmd.stdin.is_some() {
            return Err(Error::refuse("bad_request", "the command already has its input"));
        }
        match self.start(cmd, Input::Later).await? {
            (run, Some(tx)) => Ok((run, Stdin(tx))),
            _ => Err(Error::new("internal", "the stream for input is missing", Executed::Yes, Retry::Never)),
        }
    }

    async fn start(&self, cmd: &Command, input: Input) -> Result<(Run, Option<Sender>), Error> {
        let id = cmd.take_id()?;
        let params =
            Params { stream: true, stdin: !matches!(input, Input::None), view: View::default(), ..cmd.params.clone() };
        let job = wire::job_id(&self.public_key().to_string(), &id);
        let first = Some((id, wire::raw(&params)?));
        self.follow(Follower { client: self.clone(), job, first, input, started: false, offsets: (0, 0) }).await
    }

    /// Follows a job that exists, from the first byte it wrote.
    pub async fn attach(&self, job: &str) -> Result<Run, Error> {
        let f = Follower {
            client: self.clone(),
            job: job.into(),
            first: None,
            input: Input::None,
            started: false,
            offsets: (0, 0),
        };
        Ok(self.follow(f).await?.0)
    }

    async fn follow(&self, f: Follower) -> Result<(Run, Option<Sender>), Error> {
        let (tx, rx) = mpsc::channel(16);
        let job = f.job.clone();
        let task = Task(tokio::spawn(f.run(tx)).abort_handle());
        let mut run = Run { client: self.clone(), job, news: rx, end: None, _task: task };
        match run.news.recv().await {
            Some(News::Started(stdin)) => Ok((run, stdin)),
            Some(News::End(r)) => Err((*r).err().unwrap_or_else(stopped)),
            _ => Err(stopped()),
        }
    }

    /// Lists the jobs that this key may see, the newest last.
    pub async fn jobs(&self) -> Result<Vec<JobResult>, Error> {
        Ok(self.ask::<Option<Vec<JobResult>>>("job.list", None, &Nothing {}, None).await?.unwrap_or_default())
    }

    /// Waits until a job ends, or for the given time, and returns its result.
    pub async fn wait_job(&self, job: &str, at_most: Option<Duration>) -> Result<JobResult, Error> {
        self.ask("job.wait", None, &JobParams { wait_ms: at_most.and_then(ms), ..JobParams::of(job) }, None).await
    }

    /// Allow one authorized public key to observe a job. Replaces its previous observer.
    pub async fn share_job(&self, job: &str, reader: crate::PublicKey, ttl: Duration) -> Result<JobShare, Error> {
        if !(Duration::from_secs(1)..=Duration::from_secs(86400)).contains(&ttl) {
            return Err(Error::refuse("bad_request", "share duration must be between one second and one day"));
        }
        let params = serde_json::json!({"job": job, "reader": reader.to_string(), "ttl_ms": ttl.as_millis() as u64});
        self.ask("job.share", None, &params, None).await
    }

    /// Revoke this observer without disturbing a replacement or stopping the job.
    pub async fn unshare_job(&self, job: &str, reader: crate::PublicKey) -> Result<JobShare, Error> {
        let params = serde_json::json!({"job": job, "reader": reader.to_string()});
        self.ask("job.unshare", None, &params, None).await
    }

    /// Get a shared job’s current state and bounded output without acquiring control.
    pub async fn observe_job(&self, job: &str) -> Result<JobResult, Error> {
        self.ask("job.observe", None, &JobParams::of(job), None).await
    }

    /// Sends a signal to a job, such as `INT`, `TERM` or `KILL`.
    pub async fn signal(&self, job: &str, signal: &str) -> Result<JobResult, Error> {
        self.ask("job.signal", None, &JobParams { signal: Some(signal), ..JobParams::of(job) }, None).await
    }

    /// Reads a part of what a job wrote, at most `limit` bytes from `offset`.
    /// Less means that there is no more yet.
    pub async fn read_output(&self, job: &str, stream: Stream, offset: u64, limit: usize) -> Result<Vec<u8>, Error> {
        if limit == 0 {
            return Ok(Vec::new());
        }
        let params = JobParams { stream: Some(stream), offset, limit: limit as u64, ..JobParams::of(job) };
        Ok(self.call("job.read", None, &wire::raw(&params)?, None, limit).await?.1)
    }

    /// Asks what the host is and what this client may do there.
    pub async fn info(&self) -> Result<Info, Error> {
        self.ask("info", None, &Nothing {}, None).await
    }

    /// Performs a request that is answered with one message.
    pub(crate) async fn ask<T: for<'a> Deserialize<'a>>(
        &self,
        op: &str,
        id: Option<&str>,
        params: &impl Serialize,
        body: Option<(u8, &[u8])>,
    ) -> Result<T, Error> {
        let (ev, _) = self.call(op, id, &wire::raw(params)?, body, 0).await?;
        ev.read().map_err(|f| Error::new("bad_response", f.to_string(), Executed::Unknown, Retry::SameId))
    }
}

#[derive(Serialize)]
struct Nothing {}

fn stopped() -> Error {
    Error::new("internal", "the runtime is shutting down", Executed::Unknown, Retry::Never)
}

/// The input of a command that runs.
///
/// Call [`Stdin::finish`] at the end. If this is dropped before, or the
/// connection breaks, the host stops the command with the reason
/// `stdin_aborted`. A cut-off input must not look like a complete one.
#[derive(Debug)]
pub struct Stdin(Sender);

impl Stdin {
    /// Sends bytes. This waits while the program does not read. If it is
    /// cancelled, the input counts as broken off.
    pub async fn write(&mut self, data: &[u8]) -> Result<(), Error> {
        for part in data.chunks(wire::CHUNK) {
            self.0.frame(wire::STDIN, &[part]).await.map_err(|f| match f {
                Fault::Reset(_) => {
                    Error::new("not_reading", "the command takes no more input", Executed::Unknown, Retry::Never)
                }
                f => Error::new("connection_lost", f.to_string(), Executed::Unknown, Retry::Never),
            })?;
        }
        Ok(())
    }

    /// Ends the input. Whether the program got all of it shows in its result.
    pub fn finish(mut self) {
        self.0.finish();
    }
}

/// A command that runs, or ran, on the host.
///
/// If the connection breaks, the output continues where it stopped. Dropping
/// this does not stop the command.
#[derive(Debug)]
pub struct Run {
    client: Client,
    job: String,
    news: mpsc::Receiver<News>,
    end: Option<Result<JobResult, Error>>,
    _task: Task,
}

enum News {
    Started(Option<Sender>),
    Output(Chunk),
    End(Box<Result<JobResult, Error>>),
}

impl Run {
    /// Returns the name of the job, which works in all calls about jobs.
    pub fn job(&self) -> &str {
        &self.job
    }

    /// Returns the next output, or None when the command has ended. It is safe
    /// to cancel this.
    ///
    /// While nobody calls this, the client holds a few chunks and then stops
    /// receiving. The command goes on, because the host keeps its output.
    pub async fn next(&mut self) -> Result<Option<Chunk>, Error> {
        while self.end.is_none() {
            match self.news.recv().await {
                Some(News::Output(c)) => return Ok(Some(c)),
                Some(News::Started(_)) => {}
                Some(News::End(r)) => self.end = Some(*r),
                None => self.end = Some(Err(stopped())),
            }
        }
        match &self.end {
            Some(Err(e)) => Err(e.clone()),
            _ => Ok(None),
        }
    }

    /// Waits for the end and returns the result. Output that was not read is
    /// dropped.
    pub async fn wait(&mut self) -> Result<JobResult, Error> {
        while self.next().await?.is_some() {}
        self.end.clone().unwrap_or_else(|| Err(stopped()))
    }

    /// Sends a signal, such as `INT`, `TERM` or `KILL`.
    pub async fn signal(&self, signal: &str) -> Result<(), Error> {
        self.client.signal(&self.job, signal).await.map(drop)
    }
}

enum Input {
    None,
    Bytes(Vec<u8>),
    /// The caller gets the stream once the command runs. Until then nothing was
    /// written that another attempt would have to repeat.
    Later,
}

/// Receives the output of one job, over as many connections as it takes.
struct Follower {
    client: Client,
    job: String,
    /// The request that starts the job. None once it runs.
    first: Option<(String, Box<serde_json::value::RawValue>)>,
    input: Input,
    started: bool,
    offsets: (u64, u64),
}

impl Follower {
    async fn run(mut self, news: mpsc::Sender<News>) {
        let r = self.persist(&news).await;
        news.send(News::End(Box::new(r))).await.ok();
    }

    async fn persist(&mut self, news: &mpsc::Sender<News>) -> Result<JobResult, Error> {
        let opts = &self.client.0.opts;
        let (window, mut tries) = (opts.resume_for, Tries::new(opts.retry_for));
        tries.job = Some(self.job.clone());
        loop {
            let before = self.offsets;
            let had_started = self.started;
            let (fault, conn) = match self.client.connect().await {
                Ok(conn) => {
                    tries.sending();
                    match self.attempt(&conn, news).await {
                        Ok(r) => return Ok(r),
                        Err(f) => (f, Some(conn)),
                    }
                }
                Err(f) => (f, None),
            };
            if self.started && !had_started || before != self.offsets {
                tries.progress(window);
            }
            tries.after(fault, conn.as_ref()).await.map_err(|e| self.explain(e))?;
        }
    }

    fn explain(&self, mut e: Error) -> Error {
        if self.started {
            (e.executed, e.job) = (Executed::Yes, Some(self.job.clone()));
            if e.is("unreachable") || e.is("connection_lost") {
                e.retry = Retry::Never;
                e.message = format!("the job is still on the host; attach to it to continue ({})", e.message);
            }
        }
        e
    }

    async fn attempt(&mut self, conn: &Conn, news: &mpsc::Sender<News>) -> Result<JobResult, Fault> {
        let (tx, mut rx) = match &self.first {
            Some((id, params)) => self.client.request(conn, "exec", id, params).await?,
            None => {
                let at =
                    JobParams { offset_out: self.offsets.0, offset_err: self.offsets.1, ..JobParams::of(&self.job) };
                self.client.request(conn, "job.attach", &wire::new_id(), &wire::raw(&at).map_err(Fault::Final)?).await?
            }
        };
        let (mut now, mut later) = (Some(tx), None);
        let bytes = match (&self.input, &self.first) {
            (Input::Bytes(b), Some(_)) => b.as_slice(),
            (Input::Later, Some(_)) => {
                later = now.take();
                &[]
            }
            _ => &[],
        };
        let send = async {
            if let Some(mut tx) = now {
                for part in bytes.chunks(wire::CHUNK) {
                    tx.frame(wire::STDIN, &[part]).await?;
                }
                tx.finish();
            }
            Ok(())
        };
        let (first, started, offsets) = (&mut self.first, &mut self.started, &mut self.offsets);
        // This may be cancelled at any `await`, when sending fails. Making room comes
        // first, so that nothing counts as received that was not passed on.
        let receive = async {
            loop {
                let (kind, data) = rx.next().await?;
                let room = news.reserve().await.map_err(|_| Fault::Final(stopped()))?;
                let (stream, offset) = match kind {
                    wire::STDOUT => (Stream::Stdout, &mut offsets.0),
                    wire::STDERR => (Stream::Stderr, &mut offsets.1),
                    wire::EVENT => {
                        let ev = wire::Event::parse(&data)?;
                        match ev.kind.as_str() {
                            "started" => {
                                *first = None;
                                if !std::mem::replace(started, true) {
                                    room.send(News::Started(later.take()));
                                }
                            }
                            "exit" => return ev.read(),
                            _ => {}
                        }
                        continue;
                    }
                    _ => continue,
                };
                *offset += data.len() as u64;
                room.send(News::Output(Chunk { stream, data }));
            }
        };
        both(send, receive).await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parameters() {
        let json = |c: Command| serde_json::to_string(&c.params).unwrap();
        assert_eq!(json(Command::new("ls").arg("-l").args(["a b", "$X"])), r#"{"argv":["ls","-l","a b","$X"]}"#);
        assert_eq!(json(Command::login_shell()), "{}");
        let c = Command::script("x")
            .cwd("~/y")
            .env("A", "B")
            .timeout(Duration::ZERO)
            .wait(Duration::from_secs(2))
            .limits(0, 9)
            .clean();
        assert_eq!(
            json(c),
            r#"{"script":"x","cwd":"~/y","env":{"A":"B"},"timeout_ms":1,"wait_ms":2000,"head":0,"tail":9,"clean":true}"#
        );
        assert!(Command::new("ls").id("short").take_id().unwrap_err().is("bad_request"));
    }

    #[test]
    fn results() {
        let read = |s: &str| serde_json::from_str::<JobResult>(s);
        let r = read(r#"{"job":"j1","state":"exited","exit_code":0,"duration_ms":-5,"started_at":9223372036854775807,"stdout":{"size":9,"data":"a","tail":"b","omitted":[1,8]},"stderr":{"size":1,"data":"/w==","encoding":"base64"},"new":{}}"#).unwrap();
        assert!(r.success());
        assert_eq!(r.duration, Duration::ZERO);
        let (out, err) = (r.stdout.unwrap(), r.stderr.unwrap());
        assert_eq!((out.text().as_str(), out.omitted), ("a\n[7 bytes left out]\nb", Some(1..8)));
        assert_eq!((err.data.as_slice(), err.omitted), (&[0xff][..], None));
        let r = read(r#"{"job":"j1","state":"exited","exit_code":0,"reason":"timeout"}"#).unwrap();
        assert!(!r.success(), "it was stopped, whatever its exit code says");
        let r = read(r#"{"job":"j1","state":"paused","title":"a\u001b]0;b"}"#).unwrap();
        assert_eq!((r.state, r.title.as_str()), (JobState::Unknown, "a]0;b"));
        assert!(read(r#"{"job":"j1","state":"exited","stdout":{"size":1,"data":"x","encoding":"rot13"}}"#).is_err());
    }
}
