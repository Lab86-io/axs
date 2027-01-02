# access-client

A Rust library for [Access](https://github.com/Lab86-io/access), a remote shell for
programs. It runs commands, shows terminals, moves files and opens TCP
connections on other machines, so that an app does not have to start `ssh`.

If the network drops, everything goes on where it stopped. A command does not run
twice, a key is not typed twice, and an open tunnel does not notice.

The other machine needs an Access server, version 0.3 or later. Older axs hosts support the original operations. Check optional features before use.

```sh
cargo add access-client --path /path/to/access/rust   # run in your Rust app
```

```rust,no_run
use access_client::{Client, Command, Size};

#[tokio::main]
async fn main() -> Result<(), access_client::Error> {
    let robot = Client::open("robot")?; // saved with `access host add`, or access://KEY@host:port
    let r = robot.exec(&Command::new("git").args(["status", "--short"]).cwd("~/app")).await?;
    println!("{:?}: {}", r.exit_code, r.stdout.unwrap_or_default().text());

    let mut top = robot.terminal(&Command::new("top"), Size::new(80, 24)).await?;
    top.send(b"q")?;
    while top.changed().await {
        println!("{}", top.screen()); // or .rows, with colors and styles
    }
    Ok(())
}
```

There are two longer [examples](https://github.com/Lab86-io/access/tree/main/rust/examples):
`cargo run --example run -- HOST COMMAND` and `cargo run --example terminal -- HOST`.

## What it does

| | |
|---|---|
| `exec`, `run`, `run_with_stdin` | One result, or output as it arrives, with input |
| `attach`, `jobs`, `wait_job`, `read_output`, `signal` | Commands that already run |
| `share_job`, `observe_job`, `unshare_job` | Read-only recovery on another machine with a separate authorized key |
| `terminal`, `join_terminal` | The newest screen as cells, history, input, resize |
| `read_file`, `read_part`, `write_file`, `edit_file`, `stat`, `list_dir` | Files. Writes are atomic and can depend on the old content |
| `connect_tcp` | A connection from the host to an address, as `AsyncRead + AsyncWrite` |
| `who`, `pair` | Find hosts on the network, and exchange keys with a short code |

It uses QUIC, and TLS over TCP where UDP is blocked. The key of the host is part of
its address and is checked on every connection.

It does not use [relays](https://github.com/Lab86-io/access#from-anywhere) yet. It reaches
a machine at home, on a tailnet or at a public address, and leaves out the ones that
only a relay can reach.

It uses the same identities and pins as the CLI. It checks `ACCESS_HOME`, then `AXS_HOME`, then an existing `~/.axs` or a new `~/.access`. It also accepts saved `axs://` addresses. An app can also bring its own `Identity` and `Address`.

## Monitor a job from another machine

Check `client.info().await?.features` for `job.observe`. Authorize the reader on the worker with `access authorize READER_KEY --op job.observe`. These clients use their own identities. Send the worker name and returned job ID to the backup. A new share replaces the previous reader.

```rust,no_run
use access_client::{Client, Error, PublicKey};
use std::time::Duration;

async fn handoff(owner: &Client, job: &str, key: PublicKey) -> Result<(), Error> {
    let share = owner.share_job(job, key, Duration::from_secs(1800)).await?;
    println!("{} until {:?}", share.job, share.expires_at);
    Ok(())
}

async fn check(reader: &Client, job: &str) -> Result<(), Error> {
    let snapshot = reader.observe_job(job).await?;
    println!("{:?} {:?}", snapshot.state, snapshot.exit_code);
    Ok(())
}
```

Use `owner.unshare_job(job, key).await?` to stop sharing early. The observer gets a bounded snapshot on each call. It cannot control the job through this grant.

## Errors

Every error has a `code`, says whether the thing was `executed` (`No`, `Yes` or
`Unknown`), and whether a `retry` makes sense. `Unknown` means that the connection
broke after the request was sent. If the command has a job, the error names it, and
`wait_job` can tell what became of it later.

## Good to know

- The output of commands and the content of files are passed on as they are. They
  may contain escape sequences. Screens, titles and messages never do.
- A lost QUIC connection is noticed after `Options::idle_timeout`, which is 90
  seconds. A command waits that long before it continues on a new connection.
  Terminals look for a new one after about a second.
- The first request on a new connection may travel as TLS early data, which has no
  forward secrecy. `Options::early_data` turns that off. Session tickets stay in
  memory, so the first connection of a process never uses it.
- `aws-lc-rs` does the cryptography, as is usual with rustls. It needs a C compiler.

## Not covered

- Listening on the host (`tcp.listen`) and its list of ports (`tcp.ports`)
- `job.screen`, `job.input` and `job.image`. Images on a screen have a position and
  an id, but there is no call to fetch the picture
- Asking to be let in on a tailnet (section 11.2 of the protocol)
- Making grants. Using one works
- Saving hosts to `hosts.json`
- Predicted typing (section 8.7)
- Terminals without a screen on the host (`raw`)

It is tested on Linux, macOS and Windows against version 0.5 of the server, and also
works with 0.3.

## Tests

`cargo test` builds a server from the repository with Go, or takes the one in
`$ACCESS_BIN`. Without either, it skips the tests that need one. They use temporary
folders and free ports of this machine, and do not touch `~/.access`.

The protocol is described in
[SPEC.md](https://github.com/Lab86-io/access/blob/main/SPEC.md).

License: MIT
