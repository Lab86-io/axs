//! Runs a command on a host and streams what it writes.
//!
//! `cargo run --example run -- robot make -j8`

use std::io::{Write, stderr, stdout};

use access_client::{Client, Command, Stream};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let (Some(host), Some(program)) = (args.next(), args.next()) else {
        return Err("usage: run HOST PROGRAM [ARG...]".into());
    };
    let client = Client::open(&host)?;
    let mut run = client.run(&Command::new(program).args(args)).await?;
    while let Some(chunk) = run.next().await? {
        match chunk.stream {
            Stream::Stdout => stdout().write_all(&chunk.data)?,
            Stream::Stderr => stderr().write_all(&chunk.data)?,
        }
        stdout().flush()?;
    }
    let result = run.wait().await?;
    client.close().await;
    if !result.reason.is_empty() {
        eprintln!("the host stopped it: {}", result.reason);
    }
    std::process::exit(result.exit_code.map_or(255, |code| code as i32));
}
