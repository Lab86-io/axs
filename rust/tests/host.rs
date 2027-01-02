//! Tests against a real server, over paths that fail.

mod common;

use std::time::{Duration, Instant};

use access_client::*;
use common::{Host, Proxy, Relay, echo, impatient, sink, until};
use tokio::io::{AsyncReadExt, AsyncWriteExt};

const BOTH: [Transport; 2] = [Transport::Quic, Transport::Tcp];

type Res = Result<(), Box<dyn std::error::Error>>;

macro_rules! host {
    () => {
        match Host::start() {
            Some(h) => h,
            None => return Ok(()),
        }
    };
}

/// The basics again, with commands that also work on a Windows host.
#[tokio::test(flavor = "multi_thread")]
async fn on_any_system() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let (count, sort, sum) = if cfg!(windows) {
        ("1..30 | % { \"line $_\"; sleep -m 100 }; exit 7", r"C:\Windows\System32\sort.exe", "echo \"got $(40+2)\"\r")
    } else {
        ("for i in $(seq 1 30); do echo line $i; sleep 0.1; done; exit 7", "sort", "echo \"got $((40+2))\"\r")
    };
    let mut run = c.run(&Command::script(count)).await?;
    let mut out = Vec::new();
    let r = while_cutting(&relay, Duration::from_millis(1000), async {
        while let Some(x) = run.next().await? {
            out.extend(x.data);
        }
        run.wait().await
    })
    .await?;
    assert_eq!(r.exit_code, Some(7));
    let want: Vec<String> = (1..=30).map(|i| format!("line {i}")).collect();
    assert_eq!(String::from_utf8(out)?.lines().collect::<Vec<_>>(), want, "each line once and in order");

    let r = c.exec(&Command::new(sort).stdin("b\r\na\r\n")).await?;
    assert_eq!(text(r.stdout.as_ref()).split_whitespace().collect::<Vec<_>>(), ["a", "b"]);

    let mut t = c.terminal(&Command::login_shell(), Size::new(80, 24)).await?;
    t.send(sum.as_bytes())?;
    shows(&mut t, "the sum", |s| s.to_string().contains("got 42")).await;
    relay.cut();
    t.send(b"exit 5\r")?;
    assert_eq!(t.wait().await?.exit_code, Some(5));
    Ok(())
}

fn text(o: Option<&Output>) -> String {
    o.unwrap().text()
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn commands() -> Res {
    let host = host!();
    for t in BOTH {
        let c = host.client(t);
        let r = c.exec(&Command::new("printf").args(["%s|", "a b", "$HOME", "*"])).await?;
        assert!(r.success());
        assert_eq!((text(r.stdout.as_ref()).as_str(), text(r.stderr.as_ref()).as_str()), ("a b|$HOME|*|", ""));
        assert_eq!(c.transport().await, Some(t));

        let r = c.exec(&Command::script("cat; echo $X >&2; pwd; exit 3").stdin("in").env("X", "y").cwd("/")).await?;
        assert_eq!(
            (r.exit_code, r.success(), text(r.stdout.as_ref()), text(r.stderr.as_ref())),
            (Some(3), false, "in/\n".into(), "y\n".into())
        );

        let r = c.exec(&Command::new("true").stdin(vec![0; 5_000_000])).await?;
        assert!(r.success(), "a program need not read its input");

        let r = c.exec(&Command::script("seq 1 100000").limits(4, 7)).await?;
        let out = r.stdout.unwrap();
        assert_eq!(
            (out.data.as_slice(), out.tail.as_slice(), out.omitted.clone()),
            (&b"1\n2\n"[..], &b"100000\n"[..], Some(4..588_888))
        );
        assert_eq!(c.read_output(&r.job, Stream::Stdout, 4, 6).await?, b"3\n4\n5\n");

        let r = c.exec(&Command::new("sleep").arg("20").timeout(Duration::from_millis(200))).await?;
        assert_eq!((r.state, r.reason.as_str(), r.success()), (JobState::Signaled, "timeout", false));

        let r = c.exec(&Command::new("sleep").arg("20").wait(Duration::from_millis(50))).await?;
        assert_eq!((r.state, r.exit_code), (JobState::Running, None));
        assert!(c.jobs().await?.iter().any(|j| j.job == r.job && j.argv == ["sleep", "20"]));
        c.signal(&r.job, "TERM").await?;
        let r = c.wait_job(&r.job, None).await?;
        assert_eq!((r.state, r.reason.as_str()), (JobState::Signaled, "killed"));

        let e = c.exec(&Command::new("no-such-program")).await.unwrap_err();
        assert_eq!((e.code.as_str(), e.executed), ("not_found", Executed::No));
        let e = c.exec(&Command::new("true").cwd("/nowhere")).await.unwrap_err();
        assert_eq!((e.code.as_str(), e.executed), ("bad_cwd", Executed::No));

        let info = c.info().await?;
        assert!(info.version.starts_with("access/") && info.caps[0].ops == ["*"]);
        c.close().await;
        assert_eq!(c.transport().await, None);
        assert!(c.exec(&Command::new("true")).await?.success(), "it connects again");
    }
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn the_same_id_runs_once() -> Res {
    let host = host!();
    let c = host.client(Transport::Quic);
    let cmd = Command::script("echo ran >> count; cat count").id("my-own-id-0123456789");
    let first = c.exec(&cmd).await?;
    let second = c.exec(&cmd).await?;
    assert_eq!((first.replayed, second.replayed), (false, true));
    assert_eq!((first.job, first.stdout), (second.job, second.stdout));
    let e = c.exec(&Command::new("true").id("my-own-id-0123456789")).await.unwrap_err();
    assert!(e.is("id_conflict"));
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn streams() -> Res {
    let host = host!();
    for t in BOTH {
        let c = host.client(t);
        let mut run = c.run(&Command::script("echo a; echo b >&2; cat; exit 4").stdin(vec![b'x'; 3_000_000])).await?;
        let (mut out, mut err) = (Vec::new(), Vec::new());
        while let Some(c) = run.next().await? {
            if c.stream == Stream::Stdout { out.extend(c.data) } else { err.extend(c.data) }
        }
        assert_eq!((out.len(), &out[..3], err.as_slice()), (3_000_002, &b"a\nx"[..], &b"b\n"[..]));
        assert_eq!(run.wait().await?.exit_code, Some(4));
        assert_eq!(run.next().await?, None);

        // Input that depends on output.
        let (mut run, mut stdin) = c.run_with_stdin(&Command::new("cat")).await?;
        for i in 0..5 {
            stdin.write(format!("{i}\n").as_bytes()).await?;
            assert_eq!(run.next().await?.unwrap().data, format!("{i}\n").as_bytes());
        }
        stdin.finish();
        assert!(run.wait().await?.success());

        // Input that breaks off must not look complete.
        let (mut run, mut stdin) = c.run_with_stdin(&Command::script("cat > cut; echo done")).await?;
        stdin.write(b"half").await?;
        drop(stdin);
        let r = run.wait().await?;
        assert_eq!((r.success(), r.reason.as_str()), (false, "stdin_aborted"));

        let (mut run, mut stdin) = c.run_with_stdin(&Command::new("true")).await?;
        assert!(run.wait().await?.success());
        let e = loop {
            if let Err(e) = stdin.write(b"is anyone there?").await {
                break e;
            }
        };
        assert_eq!(e.code, "not_reading");

        let mut run = c.run(&Command::new("sleep").arg("20")).await?;
        run.signal("INT").await?;
        assert_eq!(run.wait().await?.state, JobState::Signaled);

        assert_eq!(c.run(&Command::new("no-such-program")).await.unwrap_err().code, "not_found");
        assert_eq!(c.attach("j00000000000000000000").await.unwrap_err().code, "no_such_job");
    }
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn files() -> Res {
    let host = host!();
    let dir = host.dir.join("files");
    let at = |name: &str| dir.join(name).to_str().unwrap().to_owned();
    for t in BOTH {
        let c = host.client(t);
        let big: Vec<u8> = (0..5_000_000u32).flat_map(|i| [(i * 7) as u8]).collect();
        let options = WriteOptions { mkdirs: true, if_match: IfMatch::Absent, mode: Some(0o600) };
        let w = c.write_file(&at("sub/big"), &big, &options).await?;
        assert_eq!(std::fs::read(at("sub/big"))?, big);
        let e = c.write_file(&at("sub/big"), b"x", &options).await.unwrap_err();
        assert_eq!((e.code.as_str(), e.executed), ("precondition_failed", Executed::No));
        let (info, data) = c.read_file(&at("sub/big")).await?;
        assert!(data == big && info.sha256 == w.sha256 && info.size == 5_000_000);
        let (_, part) = c.read_part(&at("sub/big"), 4_999_990, 100).await?;
        assert_eq!(part, &big[4_999_990..]);

        c.write_file("~/files/text", b"one two two", &WriteOptions::default()).await?;
        let e = c.edit_file(&at("text"), "two", "2", &EditOptions::default()).await.unwrap_err();
        assert_eq!((e.code.as_str(), e.retry), ("ambiguous", Retry::AfterChange));
        let r = c.edit_file(&at("text"), "two", "2", &EditOptions { all: true, ..EditOptions::default() }).await?;
        let old = EditOptions { if_match: IfMatch::Sha256("0".repeat(64)), ..EditOptions::default() };
        assert!(c.edit_file(&at("text"), "one", "1", &old).await.unwrap_err().is("precondition_failed"));
        let now = EditOptions { if_match: IfMatch::Sha256(r.sha256.unwrap()), ..EditOptions::default() };
        assert_eq!((r.replaced, c.edit_file(&at("text"), "one", "1", &now).await?.replaced), (2, 1));
        assert_eq!(c.read_file(&at("text")).await?.1, b"1 2 2");

        let s = c.stat(&at("text")).await?;
        assert_eq!((s.kind, s.size, s.modified.is_some()), (FileKind::File, 5, true));
        assert!(c.stat(&at("nothing")).await.unwrap_err().is("not_found"));
        let list = c.list_dir(dir.to_str().unwrap()).await?;
        assert_eq!(
            list.entries.iter().map(|e| (e.name.as_str(), e.kind)).collect::<Vec<_>>(),
            [("sub", FileKind::Dir), ("text", FileKind::File)]
        );
        std::fs::remove_dir_all(&dir)?;
    }
    let c = host.client(Transport::Quic);
    std::fs::create_dir(&dir)?;
    (0..2345).for_each(|i| std::fs::write(at(&format!("{i:04}")), "").unwrap());
    let list = c.list_dir(dir.to_str().unwrap()).await?;
    let old = c.info().await?.version.starts_with("access/0.3");
    assert_eq!((list.entries.len(), list.more), if old { (1000, 1345) } else { (2345, 0) });
    Ok(())
}

/// Runs `work` while the path to the host dies again and again.
async fn while_cutting<T>(relay: &Relay, every: Duration, work: impl Future<Output = T>) -> T {
    let cut = async {
        loop {
            tokio::time::sleep(every).await;
            relay.cut();
        }
    };
    tokio::select! {
        r = work => r,
        never = cut => never,
    }
}

fn quic() -> Options {
    Options { transport: Transport::Quic, ..impatient() }
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn a_command_outlives_its_connection() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let script =
        "echo start >> starts; for i in $(seq 1 50); do echo line $i; echo err $i >&2; sleep 0.1; done; exit 7";
    let mut run = c.run(&Command::script(script)).await?;
    let (mut out, mut err) = (String::new(), String::new());
    let r = while_cutting(&relay, Duration::from_millis(1000), async {
        while let Some(c) = run.next().await? {
            let to = if c.stream == Stream::Stdout { &mut out } else { &mut err };
            to.push_str(std::str::from_utf8(&c.data).unwrap());
        }
        run.wait().await
    })
    .await?;
    assert_eq!(r.exit_code, Some(7));
    let lines = |what: &str| (1..=50).map(|i| format!("{what} {i}\n")).collect::<String>();
    assert_eq!((out, err), (lines("line"), lines("err")), "each line once and in order");
    assert_eq!(std::fs::read_to_string(host.dir.join("starts"))?, "start\n");
    assert!(relay.flows() >= 3, "only {} connections", relay.flows());
    Ok(())
}

/// The connection breaks while input still goes out and the application reads
/// slowly, so that output waits at every place where it can.
#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn no_output_is_lost_when_input_breaks_off() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let data = numbers(12_000_000);
    let (mut run, mut stdin) = c.run_with_stdin(&Command::new("cat")).await?;
    let input = data.clone();
    tokio::spawn(async move {
        stdin.write(&input).await.ok();
        std::future::pending::<()>().await; // it never ends by itself, however fast it goes
    });
    let mut all = Vec::new();
    while let Some(x) = run.next().await? {
        if all.is_empty() {
            tokio::time::sleep(Duration::from_millis(500)).await;
            relay.cut();
            tokio::time::sleep(Duration::from_millis(2500)).await;
        }
        all.extend(x.data);
    }
    assert_eq!(run.wait().await?.reason, "stdin_aborted");
    let size = c.wait_job(run.job(), None).await?.stdout.unwrap().size;
    assert!(size > 1_000_000 && size <= data.len() as u64, "{size}");
    assert!(all.len() as u64 == size && data.starts_with(&all), "{} of {size} bytes", all.len());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn a_result_outlives_its_connection() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    // The command takes longer than the client keeps trying to reach the host.
    let c = host.client_at(relay.port, hasty());
    let r = while_cutting(&relay, Duration::from_millis(700), async {
        c.exec(&Command::script("echo start >> once; sleep 3; echo done")).await
    });
    assert_eq!(text(r.await?.stdout.as_ref()), "done\n");
    assert_eq!(std::fs::read_to_string(host.dir.join("once"))?, "start\n");
    assert!(relay.flows() >= 2);
    Ok(())
}

fn hasty() -> Options {
    Options { retry_for: Duration::from_millis(700), resume_for: Duration::from_millis(700), ..quic() }
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn nobody_knows_what_happened() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, hasty());
    // The request got there, and then nothing came back.
    let cmd = Command::script("echo ran > ran; sleep 1; echo end");
    let gone = async {
        until("the command runs", || host.dir.join("ran").exists()).await;
        relay.block(true);
    };
    let (r, ()) = tokio::join!(c.exec(&cmd), gone);
    let lost = r.unwrap_err();
    assert_eq!((lost.code.as_str(), lost.executed, lost.retry), ("connection_lost", Executed::Unknown, Retry::SameId));
    // Nothing gets there at all.
    let e = c.exec(&cmd).await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed, e.job), ("unreachable", Executed::No, None));
    // The error names the job, so the outcome can still be found.
    relay.block(false);
    assert_eq!(text(c.wait_job(&lost.job.unwrap(), None).await?.stdout.as_ref()), "end\n");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn a_lost_command_still_runs() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, hasty());
    let mut run = c.run(&Command::script("echo hello; sleep 4; echo end")).await?;
    assert_eq!(run.next().await?.unwrap().data, b"hello\n");
    relay.block(true);
    let e = run.wait().await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed, e.job.as_deref()), ("connection_lost", Executed::Yes, Some(run.job())));
    relay.block(false);
    let mut again = c.attach(run.job()).await?;
    let mut all = Vec::new();
    while let Some(x) = again.next().await? {
        all.extend(x.data);
    }
    assert_eq!(all, b"hello\nend\n");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn a_revoked_key_says_nothing_about_the_past() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let gone = async {
        until("the command runs", || host.dir.join("ran").exists()).await;
        host.access(&["revoke", &c.public_key().to_string()]);
        relay.cut();
    };
    let cmd = Command::script("echo ran > ran; sleep 5");
    let (r, ()) = tokio::join!(c.exec(&cmd), gone);
    let e = r.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed, e.job.is_some()), ("unauthorized", Executed::Unknown, true));
    // Without a past, the same refusal is a clear no.
    let e = c.exec(&cmd).await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed), ("unauthorized", Executed::No));
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn the_wrong_host_gets_nothing() -> Res {
    let (host, other) = (host!(), host!());
    for (transport, early_data) in [(Transport::Quic, true), (Transport::Tcp, true), (Transport::Auto, false)] {
        let id = Identity::generate()?;
        for h in [&host, &other] {
            h.access(&["authorize", &id.public_key().to_string()]);
        }
        // The other host answers where we look for this one.
        let address = Address::new(host.address.key(), &other.at().to_string())?;
        let c = Client::new(id, address, Options { transport, early_data, ..impatient() });
        let start = Instant::now();
        let e = c.exec(&Command::script("echo ran > ran")).await.unwrap_err();
        assert_eq!((e.code.as_str(), e.executed, e.retry), ("host_key_mismatch", Executed::No, Retry::Never));
        assert!(e.message.contains(&other.address.key().to_string()));
        assert!(start.elapsed() < Duration::from_secs(3));
        let e = c.terminal(&Command::login_shell(), Size::new(80, 24)).await.unwrap_err();
        assert!(e.is("host_key_mismatch"));
    }
    assert!(!other.dir.join("ran").exists());
    Ok(())
}

/// A host that is replaced while the client holds a session ticket for it.
#[tokio::test(flavor = "multi_thread")]
async fn a_host_that_changes_its_key() -> Res {
    let mut host = host!();
    let c = host.client(Transport::Quic);
    c.exec(&Command::new("true")).await?;
    c.close().await;
    std::fs::remove_file(host.dir.join(".access/server/host_key"))?;
    host.restart();
    let e = c.exec(&Command::script("echo ran > ran")).await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed), ("host_key_mismatch", Executed::No));
    assert!(!host.dir.join("ran").exists());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn a_restarted_host() -> Res {
    let mut host = host!();
    let c = host.client(Transport::Quic);
    for i in 0..3 {
        // The ticket from the last run is worthless now, and so is early data.
        let r = c.exec(&Command::script("cat; echo x >> count").stdin(format!("{i}"))).await?;
        assert_eq!(text(r.stdout.as_ref()), format!("{i}"));
        host.restart();
        // Here the input only exists once.
        let (mut run, mut stdin) = c.run_with_stdin(&Command::new("cat")).await?;
        stdin.write(b"all of it").await?;
        stdin.finish();
        assert_eq!(run.next().await?.unwrap().data, b"all of it");
        assert!(run.wait().await?.success());
        host.restart();
    }
    assert_eq!(std::fs::read_to_string(host.dir.join("count"))?.len(), 6);
    // Nobody saw how this one ended, and the host says so.
    let mut run = c.run(&Command::script("echo hi; exec sleep 5")).await?;
    assert_eq!(run.next().await?.unwrap().data, b"hi\n");
    host.restart();
    let r = run.wait().await?;
    assert_eq!((r.state, r.reason.as_str(), r.success()), (JobState::Unknown, "server_restarted", false));
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn blocked_udp() -> Res {
    let host = host!();
    // TCP and UDP have separate ports, so a relay that swallows all UDP needs the
    // same number as a TCP proxy.
    let proxy = Proxy::to(host.at()).await;
    let _silent = std::net::UdpSocket::bind(("127.0.0.1", proxy.port))?;
    let c = host.client_at(proxy.port, impatient());
    let start = Instant::now();
    assert!(c.exec(&Command::new("true")).await?.success());
    assert_eq!(c.transport().await, Some(Transport::Tcp));
    assert!((Duration::from_millis(800)..Duration::from_secs(4)).contains(&start.elapsed()), "{:?}", start.elapsed());
    // Now it knows, and also survives a cut.
    let start = Instant::now();
    let mut run = c.run(&Command::script("for i in 1 2 3 4 5 6; do echo $i; sleep 0.1; done")).await?;
    let mut all = Vec::new();
    while let Some(x) = run.next().await? {
        if all.is_empty() {
            proxy.cut();
        }
        all.extend(x.data);
    }
    assert_eq!(all, b"1\n2\n3\n4\n5\n6\n");
    assert!(start.elapsed() < Duration::from_secs(3), "it tried UDP again");
    Ok(())
}

/// A network that lets UDP through at first. The client then has a session ticket
/// and sends its request into the silence.
#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn udp_that_stops_working() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let _proxy = Proxy::on(relay.port, host.at()).await;
    let c = host.client_at(relay.port, impatient());
    let cmd = Command::script("echo x >> count; cat").stdin("input");
    assert!(c.exec(&cmd).await?.success());
    assert_eq!(c.transport().await, Some(Transport::Quic));
    let mut t = c.terminal(&Command::script("read x; echo got $x; sleep 1"), Size::new(80, 24)).await?;
    assert_eq!(t.status().transport, Some(Transport::Quic));
    relay.block(true);
    t.send(b"it\r")?;
    shows(&mut t, "the answer", |s| s.to_string().contains("got it")).await;
    assert_eq!(t.status().transport, Some(Transport::Tcp));

    let c = host.client_at(relay.port, impatient());
    relay.block(false);
    c.exec(&Command::new("true")).await?;
    c.close().await;
    relay.block(true);
    let start = Instant::now();
    assert_eq!(text(c.exec(&cmd).await?.stdout.as_ref()), "input");
    assert_eq!(c.transport().await, Some(Transport::Tcp));
    assert!(start.elapsed() < Duration::from_secs(4), "{:?}", start.elapsed());
    assert_eq!(std::fs::read_to_string(host.dir.join("count"))?, "x\nx\n");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn through_another_command() -> Res {
    let host = host!();
    let bin = std::env::var("ACCESS_BIN").unwrap_or_else(|_| format!("{}/access", env!("CARGO_TARGET_TMPDIR")));
    let via = ["env", &format!("ACCESS_HOME={}", host.dir.join(".access").display()), &bin, "pipe"].map(str::to_owned);
    // Port 1 shows that only the command is used.
    let c = host.client_at(1, Options { via: via.into(), ..impatient() });
    assert_eq!(text(c.exec(&Command::new("echo").arg("hi")).await?.stdout.as_ref()), "hi\n");
    let c =
        host.client_at(1, Options { via: vec!["false".into()], retry_for: Duration::from_millis(100), ..impatient() });
    assert_eq!(c.info().await.unwrap_err().code, "unreachable");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn discovery() -> Res {
    let host = host!();
    let nobody = "127.0.0.1:1".parse()?;
    let found = who(&[host.at(), nobody], Duration::from_millis(500)).await?;
    assert_eq!(found.len(), 1);
    assert_eq!((found[0].key, found[0].at, found[0].pairing), (host.address.key(), host.at(), false));
    assert!(found[0].software.starts_with("access/") && !found[0].name.is_empty());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn pairing() -> Res {
    let host = host!();
    let (id, at) = (Identity::generate()?, host.at().to_string());
    let e = pair(&id, &at, "ABCD-2345", "laptop").await.unwrap_err();
    if e.is("unauthorized") {
        eprintln!("SKIPPED: this server is too old to pair");
        return Ok(());
    }
    assert_eq!((e.code.as_str(), e.executed), ("not_pairing", Executed::No));

    let mut shown = host.show_code();
    assert!(who(&[host.at()], Duration::from_millis(500)).await?[0].pairing);
    let wrong = if shown.code == "ABCD-2345" { "ABCD-2346" } else { "ABCD-2345" };
    let e = pair(&id, &at, wrong, "laptop").await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed), ("pair_failed", Executed::No));
    let e = Client::new(id.clone(), host.address.clone(), quic()).info().await.unwrap_err();
    assert!(e.is("unauthorized"), "a wrong code lets nobody in");

    let p = pair(&id, &at, &shown.code.to_lowercase(), "laptop").await?;
    assert_eq!((p.address.key(), p.address.port()), (host.address.key(), host.address.port()));
    assert!(!p.name.is_empty());
    assert!(Client::new(id, p.address, quic()).exec(&Command::new("true")).await?.success());
    let e = pair(&Identity::generate()?, &at, &shown.code, "thief").await.unwrap_err();
    assert!(e.is("not_pairing") || e.is("pair_failed"), "{e}: a code works for one client");
    shown.stop();
    Ok(())
}

/// Waits until the screen shows what we want, and returns it.
async fn shows(t: &mut Terminal, what: &str, is: impl Fn(&Screen) -> bool) -> std::sync::Arc<Screen> {
    let start = Instant::now();
    loop {
        let s = t.screen();
        if is(&s) {
            return s;
        }
        let more = tokio::time::timeout(Duration::from_secs(20).saturating_sub(start.elapsed()), t.changed()).await;
        assert!(more == Ok(true), "still waiting for {what} at:\n{s}\n{:?}", t.status());
    }
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn terminals() -> Res {
    let host = host!();
    for transport in BOTH {
        let c = host.client(transport);
        let script = r"printf 'hi \033[1;31mred\033[0m 漢|\033]0;a title\007'; read x; echo got $x; stty size; read x; stty size;
            printf '\033]52;c;aGk=\007\033]9;look\007'; read x; seq 1 100; exit 5";
        let mut t = c.terminal(&Command::script(script), Size::new(40, 10)).await?;
        let s = shows(&mut t, "a greeting", |s| s.rows[0].to_string() == "hi red 漢|" && s.title == "a title").await;
        let cells = s.rows[0].cells();
        assert_eq!((s.width, s.height, cells.len(), s.cursor.column, s.cursor.row), (40, 10, 40, 10, 0));
        assert!(cells[3].style.bold() && cells[3].style.foreground == Color::Indexed(1) && !cells[2].style.bold());
        assert_eq!((cells[7].text(), cells[7].width(), cells[8].width(), cells[9].text()), ("漢", 2, 0, "|"));

        let typed = t.send(b"abc\r")?;
        shows(&mut t, "an answer", |s| s.rows[1].to_string() == "got abc" && s.rows[2].to_string() == "10 40").await;
        until("the input is confirmed", || t.status().echoed == typed).await;
        // Someone else, who may see all jobs, joins from another machine.
        let mut other = host.client(transport).join_terminal(t.job(), Size::new(40, 10)).await?;
        shows(&mut other, "the same screen", |s| s.rows[1].to_string() == "got abc").await;

        t.resize(Size::new(50, 12));
        t.send(b"\r")?;
        shows(&mut t, "the new size", |s| s.width == 50 && s.to_string().contains("12 50")).await;
        let mut events = Vec::new();
        until("both events", || {
            events.extend(t.take_events());
            events.len() == 2
        })
        .await;
        for e in [TerminalEvent::Clipboard(b"hi".to_vec()), TerminalEvent::Notify("look".into())] {
            assert!(events.contains(&e), "{events:?}"); // hosts before 0.4 sent them in any order
        }

        other.send(b"\r")?;
        assert_eq!(t.wait().await?.exit_code, Some(5));
        assert_eq!(other.wait().await?.exit_code, Some(5));
        while t.changed().await {}
        assert!(!t.changed().await);
        let s = t.screen();
        let h = t.take_history();
        let all: Vec<String> =
            h.lines.iter().chain(&s.rows).map(Row::to_string).filter(|l| l.parse::<u32>().is_ok()).collect();
        assert_eq!(
            (all, h.skipped),
            ((1..=100).map(|i| i.to_string()).collect(), 0),
            "every line once, in the history or on the screen"
        );
        assert_eq!(s.scrolled as usize, h.lines.len());
        let e = t.send(b"x").unwrap_err();
        assert_eq!((e.code.as_str(), e.executed), ("not_running", Executed::No));
    }
    let c = host.client(Transport::Quic);
    let e = c.terminal(&Command::new("no-such-program"), Size::new(80, 24)).await.unwrap_err();
    assert_eq!((e.code.as_str(), e.executed), ("not_found", Executed::No));
    let t = c.terminal(&Command::login_shell(), Size::new(80, 24)).await?;
    t.send(b"exit 3\r")?;
    assert_eq!(t.wait().await?.exit_code, Some(3));
    Ok(())
}

/// Types numbers one by one and returns what the program read.
async fn typing(host: &Host, c: &Client, n: u32, pause: u64) -> Result<(String, Terminal), Box<dyn std::error::Error>> {
    let all: String = (0..n).map(|i| format!("{i},")).collect();
    let script =
        format!("stty raw -echo; echo ready; head -c {} | tee typed; stty sane; echo; echo DONE; sleep 1", all.len());
    let mut t = c.terminal(&Command::script(script), Size::new(80, 24)).await?;
    shows(&mut t, "the start", |s| s.to_string().contains("ready")).await;
    for i in 0..n {
        t.send(format!("{i},").as_bytes())?;
        tokio::time::sleep(Duration::from_millis(pause)).await;
    }
    shows(&mut t, "the end", |s| s.to_string().contains("DONE")).await;
    let got = std::fs::read_to_string(host.dir.join("typed"))?;
    assert_eq!(got, all, "each key once and in order");
    Ok((got, t))
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn typing_while_the_path_dies() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, Options { transport: Transport::Quic, ..Options::default() });
    let (_, t) = while_cutting(&relay, Duration::from_millis(2000), typing(&host, &c, 450, 10)).await?;
    assert!(relay.flows() >= 3, "only {} connections", relay.flows());
    assert!(t.wait().await?.success());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn typing_over_tcp_while_it_breaks() -> Res {
    let host = host!();
    let proxy = Proxy::to(host.at()).await;
    let c = host.client_at(proxy.port, Options { transport: Transport::Tcp, ..Options::default() });
    let work = typing(&host, &c, 300, 10);
    let cut = async {
        loop {
            tokio::time::sleep(Duration::from_millis(400)).await;
            proxy.cut();
        }
    };
    tokio::select! {
        r = work => drop(r?),
        () = cut => {}
    }
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn typing_with_loss() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    relay.lose_one_in(7);
    typing(&host, &c, 300, 5).await?;
    Ok(())
}

/// The server gives up on the handshake, which the client believes complete.
#[tokio::test(flavor = "multi_thread")]
async fn an_outage_during_the_handshake() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let gap = Duration::from_secs(7);
    relay.interrupt_handshake(gap);
    let start = Instant::now();
    host.client_at(relay.port, quic()).info().await?;
    assert!(start.elapsed() > gap && start.elapsed() < gap + Duration::from_secs(4), "{:?}", start.elapsed());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn typing_into_an_outage() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let mut t = c.terminal(&Command::script("read x; echo got $x; sleep 1"), Size::new(80, 24)).await?;
    relay.block(true);
    until("it notices", || !t.status().online).await;
    t.send(b"still ")?;
    tokio::time::sleep(Duration::from_millis(1500)).await;
    t.send(b"here\r")?;
    relay.block(false);
    let back = Instant::now();
    shows(&mut t, "the answer", |s| s.to_string().contains("got still here")).await;
    assert!(t.status().online && back.elapsed() < Duration::from_secs(3), "{:?}", back.elapsed());
    assert!(t.wait().await?.success());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn a_program_that_ends_during_an_outage() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let mut t = c.terminal(&Command::script("echo first; sleep 1; echo last; exit 3"), Size::new(80, 24)).await?;
    shows(&mut t, "the start", |s| s.to_string().contains("first")).await;
    relay.block(true);
    tokio::time::sleep(Duration::from_secs(3)).await;
    relay.block(false);
    assert_eq!(t.wait().await?.exit_code, Some(3));
    assert_eq!(t.screen().to_string().trim_end(), "first\nlast");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn a_terminal_whose_host_restarts() -> Res {
    let mut host = host!();
    let c = host.client(Transport::Quic);
    let t = c.terminal(&Command::script("echo x >> count; sleep 9"), Size::new(80, 24)).await?;
    until("it runs", || host.dir.join("count").exists()).await;
    host.restart();
    let e = tokio::time::timeout(Duration::from_secs(10), t.wait()).await?.unwrap_err();
    assert_eq!((e.executed, e.job.as_deref()), (Executed::Yes, Some(t.job())), "{e}");
    assert_eq!(std::fs::read_to_string(host.dir.join("count"))?, "x\n", "it must not start again");
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
#[cfg_attr(windows, ignore = "runs Unix commands on the host")]
async fn many_terminals_share_a_connection() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let one = |i: usize| {
        let c = c.clone();
        async move {
            let mut t = c
                .terminal(
                    &Command::script(format!("echo terminal {i}; read x; echo $x {i}; sleep 1")),
                    Size::new(80, 24),
                )
                .await?;
            shows(&mut t, "its own text", |s| s.rows[0].to_string() == format!("terminal {i}")).await;
            tokio::time::sleep(Duration::from_millis(600)).await;
            t.send(b"bye\r")?;
            shows(&mut t, "its own answer", |s| s.to_string().contains(&format!("bye {i}"))).await;
            t.wait().await
        }
    };
    let cut = async {
        tokio::time::sleep(Duration::from_millis(700)).await;
        let before = relay.flows();
        relay.cut();
        before
    };
    let (a, b, d, before) = tokio::join!(one(1), one(2), one(3), cut);
    assert!(a?.success() && b?.success() && d?.success());
    assert_eq!(before, 1);
    Ok(())
}

fn numbers(n: u32) -> Vec<u8> {
    (0..n).flat_map(u32::to_be_bytes).collect()
}

#[tokio::test(flavor = "multi_thread")]
async fn tunnels() -> Res {
    let host = host!();
    let echo = echo().await.to_string();
    for t in BOTH {
        let c = host.client(t);
        let tunnel = c.connect_tcp(&echo).await?;
        let (mut r, mut w) = tokio::io::split(tunnel);
        let data = numbers(3_000_000); // more than both sides hold
        let (send, back) = (data.clone(), async {
            let mut all = Vec::new();
            r.read_to_end(&mut all).await.map(|_| all)
        });
        let send = async move {
            w.write_all(&send).await?;
            w.shutdown().await
        };
        let (sent, back) = tokio::join!(send, back);
        sent?;
        assert!(back? == data);

        // What was written before a drop still arrives, and then the end.
        let (at, got) = sink().await;
        let mut tunnel = c.connect_tcp(&at.to_string()).await?;
        tunnel.write_all(&data[..2_000_000]).await?;
        drop(tunnel);
        assert!(got.await?? == data[..2_000_000]);

        let e = c.connect_tcp("127.0.0.1:1").await.unwrap_err();
        assert_eq!((e.code.as_str(), e.executed), ("connect_failed", Executed::No));
    }
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn a_tunnel_outlives_its_connection() -> Res {
    let host = host!();
    let relay = Relay::to(host.at()).await;
    let c = host.client_at(relay.port, quic());
    let (mut r, mut w) = tokio::io::split(c.connect_tcp(&echo().await.to_string()).await?);
    let data = numbers(3_000_000);
    let send = async {
        for part in data.chunks(200_000) {
            w.write_all(part).await?;
            tokio::time::sleep(Duration::from_millis(60)).await;
        }
        w.shutdown().await
    };
    let receive = async {
        let mut all = Vec::new();
        r.read_to_end(&mut all).await.map(|_| all)
    };
    let (sent, back) = while_cutting(&relay, Duration::from_millis(900), async { tokio::join!(send, receive) }).await;
    sent?;
    assert!(back? == data, "every byte once and in order");
    assert!(relay.flows() >= 3, "only {} connections", relay.flows());
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn broken_tunnels() -> Res {
    let mut host = host!();
    let c = host.client(Transport::Quic);
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
    let at = l.local_addr()?.to_string();
    // The other end breaks. What it sent before still counts.
    let mut t = c.connect_tcp(&at).await?;
    let (mut s, _) = l.accept().await?;
    s.write_all(b"last words").await?;
    let mut b = [0; 10];
    t.read_exact(&mut b).await?;
    socket2::SockRef::from(&s).set_linger(Some(Duration::ZERO))?;
    drop(s);
    let e = t.read(&mut b).await.unwrap_err();
    assert_eq!((&b, e.kind()), (b"last words", std::io::ErrorKind::ConnectionReset));
    assert!(t.write(b"x").await.is_err());

    // The host forgets the connection. It must not make a second one.
    let mut t = c.connect_tcp(&at).await?;
    let (mut s, _) = l.accept().await?;
    host.restart();
    let e = tokio::time::timeout(Duration::from_secs(10), t.read(&mut b)).await?.unwrap_err();
    assert!(e.get_ref().unwrap().downcast_ref::<Error>().unwrap().is("no_such_conn"), "{e}");
    assert_eq!(s.read(&mut b).await.unwrap_or(0), 0);
    let again = tokio::time::timeout(Duration::from_millis(300), l.accept()).await;
    assert!(again.is_err(), "a second connection");
    Ok(())
}

/// Both clients use the same files.
#[tokio::test(flavor = "multi_thread")]
async fn files_shared_with_access() -> Res {
    let host = host!();
    let home = Home::at(host.dir.join(".access"));
    let ours = home.identity()?;
    assert_eq!(host.access(&["id"]).trim(), ours.public_key().to_string(), "access reads our key");
    std::fs::remove_file(host.dir.join(".access/id_ed25519"))?;
    let theirs = host.access(&["id"]);
    assert_eq!(home.identity()?.public_key().to_string(), theirs.trim(), "we read theirs");

    let address = host.address.to_string();
    host.access(&["host", "add", "robot", &address]);
    host.access(&["host", "add", "far", &address, "--", "ssh", "far", "access", "pipe"]);
    assert_eq!(home.host("robot")?.address, host.address);
    assert_eq!(home.host("far")?.via, ["ssh", "far", "access", "pipe"]);
    assert!(home.host("nobody").unwrap_err().is("unknown_host"));

    host.access(&["authorize", theirs.trim()]);
    let c = Client::new(home.identity()?, home.host("robot")?.address, quic());
    assert!(c.info().await?.version.starts_with("access/"));
    Ok(())
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn read_only_recovery() -> Res {
    let host = host!();
    let owner = host.client(Transport::Quic);
    let id = Identity::generate()?;
    let key = id.public_key();
    host.access(&["authorize", &key.to_string(), "--op", "job.observe"]);
    let reader = Client::new(id, host.address.clone(), Options { transport: Transport::Tcp, ..impatient() });
    assert!(reader.info().await?.features.iter().any(|f| f == "job.observe"));
    let job = owner.exec(&Command::script("echo hello")).await?.job;
    assert_eq!(reader.observe_job(&job).await.unwrap_err().code, "no_such_job");
    let grant = owner.share_job(&job, key, Duration::from_secs(60)).await?;
    assert_eq!(grant.job, job);
    assert_eq!(reader.observe_job(&job).await?.exit_code, Some(0));
    assert_eq!(reader.signal(&job, "TERM").await.unwrap_err().code, "forbidden");
    owner.unshare_job(&job, key).await?;
    assert_eq!(reader.observe_job(&job).await.unwrap_err().code, "no_such_job");
    Ok(())
}
