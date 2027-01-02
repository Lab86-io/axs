//! A client for Access, a remote shell for programs. It runs commands, shows
//! terminals, moves files and opens connections on other machines. All of it
//! survives lost connections, and nothing runs twice.
//!
//! ```no_run
//! use access_client::{Client, Command};
//!
//! # async fn example() -> Result<(), access_client::Error> {
//! let robot = Client::open("robot")?; // a name from ~/.access/hosts.json, or access://KEY@host:port
//! let result = robot.exec(&Command::new("uname").arg("-a")).await?;
//! println!("{}", result.stdout.unwrap_or_default().text());
//!
//! let mut run = robot.run(&Command::script("make 2>&1").cwd("~/src")).await?;
//! while let Some(chunk) = run.next().await? {
//!     print!("{}", String::from_utf8_lossy(&chunk.data));
//! }
//! assert!(run.wait().await?.success());
//! # Ok(())
//! # }
//! ```
//!
//! # Errors
//!
//! Every [`Error`] says whether the thing happened and whether to try again. If
//! the connection breaks and does not come back, [`Error::executed`] is
//! [`Executed::Unknown`], and never a guess. The client repeats requests by
//! itself for a while, always under the same id, so a host does not perform them
//! twice.
//!
//! # What comes from a host is not trusted
//!
//! Screens, messages, names and titles have no control characters. The output of
//! commands and the content of files are passed on as they are.

#![forbid(unsafe_code)]
#![warn(missing_docs)]

#[cfg(doctest)]
#[doc = include_str!("../README.md")]
struct Readme;

mod client;
mod command;
mod error;
mod files;
mod ident;
mod link;
mod live;
mod pair;
mod screen;
#[cfg(test)]
mod testing;
mod tunnel;
mod who;
mod wire;

pub use client::{Client, Options, Transport};
pub use command::{Caps, Chunk, Command, Info, JobResult, JobShare, JobState, Output, Run, Stdin, Stream};
pub use error::{Error, Executed, Retry};
pub use files::{EditOptions, Entry, FileInfo, FileKind, IfMatch, Listing, WriteOptions};
pub use ident::{Address, Home, Identity, PublicKey, SavedHost};
pub use live::{History, Size, Status, Terminal, TerminalEvent};
pub use pair::{Paired, pair};
pub use screen::{Cell, Color, Cursor, Image, Modes, Row, Screen, Style, Underline};
pub use tunnel::Tunnel;
pub use who::{Found, who};
