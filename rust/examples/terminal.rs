//! Prints the live screen of a program as text, and types the lines you enter.
//!
//! `cargo run --example terminal -- robot htop`

use std::time::Duration;

use access_client::{Client, Command, Size};
use tokio::io::{AsyncBufReadExt, BufReader, stdin};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let Some(host) = args.next() else {
        return Err("usage: terminal HOST [PROGRAM [ARG...]]".into());
    };
    let command = args.next().map_or_else(Command::login_shell, |program| Command::new(program).args(args));
    let client = Client::open(&host)?;
    let mut terminal = client.terminal(&command, Size::new(80, 24)).await?;
    let (mut lines, mut typing) = (BufReader::new(stdin()).lines(), true);
    let mut shown = None;
    loop {
        tokio::select! {
            more = terminal.changed() => {
                let screen = terminal.screen();
                if shown.as_ref() != Some(&screen) {
                    println!("{}\n{}", "-".repeat(80), screen.to_string().trim_end());
                    shown = Some(screen);
                }
                if !more {
                    break;
                }
                tokio::time::sleep(Duration::from_millis(100)).await; // slow is fine, because screens are skipped
            }
            line = lines.next_line(), if typing => match line? {
                Some(line) => drop(terminal.send(format!("{line}\r").as_bytes())?),
                None => typing = false,
            }
        }
    }
    println!("{:?}", terminal.wait().await?.exit_code);
    client.close().await;
    Ok(())
}
