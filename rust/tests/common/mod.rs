//! A real server on this machine, and network paths to it that can fail.

use std::collections::HashMap;
use std::io::{BufRead, BufReader};
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use access_client::{Address, Client, Identity, Options, Transport};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream, UdpSocket};

/// The server to test against: `$ACCESS_BIN`, or one built from the repository.
fn binary() -> Option<&'static Path> {
    static BIN: OnceLock<Option<PathBuf>> = OnceLock::new();
    let find = || {
        if let Some(p) = std::env::var_os("ACCESS_BIN") {
            let p = PathBuf::from(p);
            assert!(p.is_file(), "ACCESS_BIN is {}, which is not a file", p.display());
            return Some(p);
        }
        let repo = Path::new(env!("CARGO_MANIFEST_DIR")).parent()?;
        let out = Path::new(env!("CARGO_TARGET_TMPDIR")).join(if cfg!(windows) { "access.exe" } else { "access" });
        let built = Command::new("go").args(["build", "-o"]).arg(&out).arg("./cmd/access").current_dir(repo).status();
        built.is_ok_and(|s| s.success()).then_some(out)
    };
    BIN.get_or_init(find).as_deref()
}

/// A server with its own empty home folder. It stops when this is dropped.
pub struct Host {
    pub dir: PathBuf,
    child: Child,
    pub address: Address,
}

impl Host {
    /// Returns None, after saying why, if there is no server to test against.
    pub fn start() -> Option<Host> {
        static N: AtomicU32 = AtomicU32::new(0);
        let Some(_) = binary() else {
            eprintln!("SKIPPED: set ACCESS_BIN, or install Go to build the server from the repository");
            return None;
        };
        let dir = std::env::temp_dir().join(format!(
            "access-rust-{}-{}",
            std::process::id(),
            N.fetch_add(1, Ordering::Relaxed)
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let (child, address) = serve(&dir, "127.0.0.1:0");
        Some(Host { dir, child, address })
    }

    /// Kills the server, as a crash would, and starts it again on the same port.
    pub fn restart(&mut self) {
        self.child.kill().unwrap();
        self.child.wait().unwrap();
        (self.child, self.address) = serve(&self.dir, &format!("127.0.0.1:{}", self.address.port()));
    }

    /// Runs `access` as the owner of the host.
    pub fn access(&self, args: &[&str]) -> String {
        let out = command(&self.dir).args(args).output().unwrap();
        assert!(out.status.success(), "access {args:?}: {}", String::from_utf8_lossy(&out.stderr));
        String::from_utf8(out.stdout).unwrap()
    }

    /// Runs `access pair`, which shows a code for as long as it runs.
    pub fn show_code(&self) -> Shown {
        let mut child = command(&self.dir).arg("pair").stdout(Stdio::piped()).stderr(Stdio::null()).spawn().unwrap();
        let mut lines = BufReader::new(child.stdout.take().unwrap()).lines();
        let code = lines.find_map(|l| Some(l.unwrap().trim().strip_prefix("access pair ")?.to_owned())).unwrap();
        Shown { code, child, _out: lines }
    }

    pub fn at(&self) -> SocketAddr {
        SocketAddr::from(([127, 0, 0, 1], self.address.port()))
    }

    /// Makes a client that the host lets in, which reaches it through `port`.
    pub fn client_at(&self, port: u16, options: Options) -> Client {
        let id = Identity::generate().unwrap();
        self.access(&["authorize", &id.public_key().to_string()]);
        Client::new(id, Address::new(self.address.key(), &format!("127.0.0.1:{port}")).unwrap(), options)
    }

    pub fn client(&self, transport: Transport) -> Client {
        self.client_at(self.address.port(), Options { transport, ..impatient() })
    }
}

pub struct Shown {
    pub code: String,
    child: Child,
    _out: std::io::Lines<BufReader<std::process::ChildStdout>>, // open, or the program would fail to write
}

impl Shown {
    pub fn stop(&mut self) {
        self.child.kill().ok();
        self.child.wait().ok();
    }
}

impl Drop for Shown {
    fn drop(&mut self) {
        self.stop();
    }
}

impl Drop for Host {
    fn drop(&mut self) {
        self.child.kill().ok();
        self.child.wait().ok();
        std::fs::remove_dir_all(&self.dir).ok();
    }
}

/// Notices a dead connection soon, so that the tests are quick.
pub fn impatient() -> Options {
    Options { idle_timeout: Duration::from_millis(1500), ..Options::default() }
}

/// `access` with a home folder of its own, far away from the real one.
fn command(dir: &Path) -> Command {
    let mut c = Command::new(binary().unwrap());
    c.env("HOME", dir)
        .env("USERPROFILE", dir)
        .env("ACCESS_HOME", dir.join(".access"))
        .env("ACCESS_RELAY", "off")
        .env("SHELL", "/bin/sh")
        .stdin(Stdio::null())
        .current_dir(dir);
    c
}

fn serve(dir: &Path, listen: &str) -> (Child, Address) {
    let log = std::fs::File::create(dir.join("server.log")).unwrap();
    let mut child =
        command(dir).args(["serve", "--listen", listen]).stdout(Stdio::piped()).stderr(log).spawn().unwrap();
    let mut line = String::new();
    BufReader::new(child.stdout.take().unwrap()).read_line(&mut line).unwrap();
    let address = line.trim().parse().unwrap_or_else(|_| {
        panic!("the server says {line:?} and {:?}", std::fs::read_to_string(dir.join("server.log")));
    });
    (child, address)
}

/// Carries UDP packets to a server. One "flow" is what a client's socket sends
/// and receives, so a flow that was cut stays dead, and a new connection works.
pub struct Relay {
    pub port: u16,
    state: Arc<Flows>,
}

#[derive(Default)]
struct Flows {
    m: Mutex<HashMap<SocketAddr, Flow>>,
    blocked: AtomicBool,
    /// Drops one packet of this many, in each direction. 0 drops none.
    loss: AtomicU32,
    count: AtomicU32,
    /// From the server's first answer on, clients are not heard for this long.
    gap: Mutex<Duration>,
    answered: OnceLock<Instant>,
}

struct Flow {
    out: Arc<UdpSocket>,
    dead: Arc<AtomicBool>,
}

impl Relay {
    pub async fn to(server: SocketAddr) -> Relay {
        let near = Arc::new(UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let state = Arc::new(Flows::default());
        let relay = Relay { port: near.local_addr().unwrap().port(), state: state.clone() };
        tokio::spawn(async move {
            let mut b = vec![0; 2048];
            loop {
                let Ok((n, from)) = near.recv_from(&mut b).await else { continue };
                let known = state.m.lock().unwrap().get(&from).map(|f| (f.out.clone(), f.dead.clone()));
                let (out, dead) = if let Some(f) = known {
                    f
                } else {
                    let out = Arc::new(UdpSocket::bind("127.0.0.1:0").await.unwrap());
                    out.connect(server).await.unwrap();
                    let dead = Arc::new(AtomicBool::new(false));
                    state.m.lock().unwrap().insert(from, Flow { out: out.clone(), dead: dead.clone() });
                    let (near, back, state, gone) = (near.clone(), out.clone(), state.clone(), dead.clone());
                    tokio::spawn(async move {
                        let mut b = vec![0; 2048];
                        loop {
                            let Ok(n) = back.recv(&mut b).await else { continue };
                            state.answered.get_or_init(Instant::now);
                            if !state.drops() && !gone.load(Ordering::SeqCst) {
                                near.send_to(&b[..n], from).await.ok();
                            }
                        }
                    });
                    (out, dead)
                };
                if !state.drops() && !state.in_gap() && !dead.load(Ordering::SeqCst) {
                    out.send(&b[..n]).await.ok();
                }
            }
        });
        relay
    }

    /// Kills every path that exists now. New connections get through.
    pub fn cut(&self) {
        self.state.m.lock().unwrap().values().for_each(|f| f.dead.store(true, Ordering::SeqCst));
    }

    /// Lets nothing through, or everything again.
    pub fn block(&self, yes: bool) {
        self.state.blocked.store(yes, Ordering::SeqCst);
    }

    pub fn lose_one_in(&self, n: u32) {
        self.state.loss.store(n, Ordering::SeqCst);
    }

    /// Loses what clients send for a while, starting in the middle of the first
    /// handshake.
    pub fn interrupt_handshake(&self, gap: Duration) {
        *self.state.gap.lock().unwrap() = gap;
    }

    /// How many connections came through so far.
    pub fn flows(&self) -> usize {
        self.state.m.lock().unwrap().len()
    }
}

impl Flows {
    fn in_gap(&self) -> bool {
        self.answered.get().is_some_and(|a| a.elapsed() < *self.gap.lock().unwrap())
    }

    fn drops(&self) -> bool {
        let loss = self.loss.load(Ordering::SeqCst);
        self.blocked.load(Ordering::SeqCst)
            || loss > 0 && self.count.fetch_add(1, Ordering::SeqCst).is_multiple_of(loss)
    }
}

/// Carries TCP connections to a server.
pub struct Proxy {
    pub port: u16,
    cut: tokio::sync::watch::Sender<u32>,
}

impl Proxy {
    pub async fn to(server: SocketAddr) -> Proxy {
        Proxy::on(0, server).await
    }

    /// Listens on the port of a [`Relay`], so that a client can use both.
    pub async fn on(port: u16, server: SocketAddr) -> Proxy {
        let near = TcpListener::bind(("127.0.0.1", port)).await.unwrap();
        let (port, cut) = (near.local_addr().unwrap().port(), tokio::sync::watch::channel(0).0);
        let cuts = cut.clone();
        tokio::spawn(async move {
            while let Ok((mut a, _)) = near.accept().await {
                let mut cut = cuts.subscribe();
                tokio::spawn(async move {
                    let mut b = TcpStream::connect(server).await.unwrap();
                    a.set_nodelay(true).ok();
                    b.set_nodelay(true).ok();
                    tokio::select! {
                        r = tokio::io::copy_bidirectional(&mut a, &mut b) => drop(r),
                        _ = cut.changed() => {}
                    }
                });
            }
        });
        Proxy { port, cut }
    }

    /// Breaks every connection that exists now.
    pub fn cut(&self) {
        self.cut.send_modify(|n| *n += 1);
    }
}

/// A TCP server that sends back what it receives, and ends when the client does.
pub async fn echo() -> SocketAddr {
    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let at = l.local_addr().unwrap();
    tokio::spawn(async move {
        while let Ok((mut s, _)) = l.accept().await {
            tokio::spawn(async move {
                let (mut r, mut w) = s.split();
                tokio::io::copy(&mut r, &mut w).await.ok();
                w.shutdown().await.ok();
            });
        }
    });
    at
}

/// A TCP server that reads one connection to its end and returns what it got.
pub async fn sink() -> (SocketAddr, tokio::task::JoinHandle<std::io::Result<Vec<u8>>>) {
    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let at = l.local_addr().unwrap();
    let got = tokio::spawn(async move {
        let (mut s, _) = l.accept().await?;
        let mut all = Vec::new();
        s.read_to_end(&mut all).await?;
        Ok(all)
    });
    (at, got)
}

/// Waits until something is true.
pub async fn until(what: &str, mut is: impl FnMut() -> bool) {
    let start = Instant::now();
    while !is() {
        assert!(start.elapsed() < Duration::from_secs(20), "still waiting until {what}");
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
}
