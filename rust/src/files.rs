use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::client::Client;
use crate::command::{epoch, time};
use crate::error::Error;
use crate::wire;

/// The most that [`Client::read_file`] returns.
const WHOLE: usize = 256 << 20;
/// Entries in one listing, over all pages. More would only fill the memory.
const ENTRIES: usize = 1_000_000;

/// What must be true of a file before it is changed. If it is not, the call
/// fails with `precondition_failed` and changes nothing.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub enum IfMatch {
    /// Anything goes.
    #[default]
    Any,
    /// There is no such file yet.
    Absent,
    /// The content has this SHA-256 hash, in hexadecimal.
    Sha256(String),
}

/// How to write a file. End with `..WriteOptions::default()`, because there may
/// be new fields.
#[derive(Debug, Clone, Default)]
pub struct WriteOptions {
    /// What must be true of the old file.
    pub if_match: IfMatch,
    /// The permission bits, such as `0o644`. Without them, an old file keeps its
    /// bits and a new one gets `0o644`.
    pub mode: Option<u32>,
    /// Whether to create missing folders.
    pub mkdirs: bool,
}

/// How to edit a file. End with `..EditOptions::default()`, because there may be
/// new fields.
#[derive(Debug, Clone, Default)]
pub struct EditOptions {
    /// What must be true of the old file.
    pub if_match: IfMatch,
    /// Whether to replace every place where the text occurs. Without this, more
    /// than one is the error `ambiguous`.
    pub all: bool,
}

/// The kind of thing at a path.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Deserialize)]
#[serde(rename_all = "lowercase")]
#[non_exhaustive]
pub enum FileKind {
    /// A regular file.
    File,
    /// A folder.
    Dir,
    /// A symbolic link.
    Symlink,
    /// Something else, such as a device or a socket.
    #[default]
    #[serde(other)]
    Other,
}

/// What is known about a file.
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[non_exhaustive]
pub struct FileInfo {
    /// The full path.
    pub path: String,
    /// What it is.
    #[serde(default)]
    pub kind: FileKind,
    /// The size in bytes.
    #[serde(default)]
    pub size: u64,
    /// The time of the last change. None if the call does not report it.
    #[serde(default, rename = "mtime", deserialize_with = "maybe_time")]
    pub modified: Option<SystemTime>,
    /// The hash of the whole content, in hexadecimal. A host leaves it out for
    /// files over 32 MiB, and `stat` never has it.
    #[serde(default)]
    pub sha256: Option<String>,
    /// How many places an edit changed.
    #[serde(default)]
    pub replaced: u64,
}

fn maybe_time<'a, D: serde::Deserializer<'a>>(d: D) -> Result<Option<SystemTime>, D::Error> {
    time(d).map(Some)
}

/// One name in a folder.
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[non_exhaustive]
pub struct Entry {
    /// The name, without the folder. It may contain any character except `/`.
    pub name: String,
    /// What it is.
    #[serde(default)]
    pub kind: FileKind,
    /// The size in bytes.
    #[serde(default)]
    pub size: u64,
    /// The time of the last change.
    #[serde(default = "epoch", rename = "mtime", deserialize_with = "time")]
    pub modified: SystemTime,
}

/// The content of a folder.
#[derive(Debug, Clone, PartialEq, Default, Deserialize)]
#[non_exhaustive]
pub struct Listing {
    /// The entries, sorted by name.
    #[serde(default)]
    pub entries: Vec<Entry>,
    /// How many more there are. Only hosts before version 0.4 leave any out,
    /// after the first 1000.
    #[serde(default)]
    pub more: u64,
}

#[derive(Default, Serialize)]
struct Params<'a> {
    path: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    offset: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    limit: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    size: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    sha256: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    if_match: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    mode: Option<u32>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    mkdirs: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    old: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    new: Option<&'a str>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    all: bool,
}

impl<'a> Params<'a> {
    fn of(path: &'a str) -> Params<'a> {
        Params { path, ..Params::default() }
    }
}

impl IfMatch {
    fn param(&self) -> Option<&str> {
        match self {
            IfMatch::Any => None,
            IfMatch::Absent => Some("absent"),
            IfMatch::Sha256(h) => Some(h),
        }
    }
}

/// Paths are absolute or start with `~/`.
impl Client {
    /// Reads a whole file of up to 256 MiB. For more, use [`Client::read_part`].
    pub async fn read_file(&self, path: &str) -> Result<(FileInfo, Vec<u8>), Error> {
        self.fetch(&Params::of(path), WHOLE).await
    }

    /// Reads at most `limit` bytes from `offset`. Less means the end of the file.
    ///
    /// If you need several parts of one version of a file, compare the size and
    /// the time of the last change.
    pub async fn read_part(&self, path: &str, offset: u64, limit: usize) -> Result<(FileInfo, Vec<u8>), Error> {
        if limit == 0 {
            return Err(Error::refuse("bad_request", "the limit is 0"));
        }
        self.fetch(&Params { offset: Some(offset), limit: Some(limit as u64), ..Params::of(path) }, limit).await
    }

    async fn fetch(&self, params: &Params<'_>, limit: usize) -> Result<(FileInfo, Vec<u8>), Error> {
        let (ev, data) = self.call("fs.read", None, &wire::raw(params)?, None, limit).await?;
        let info = ev.read().map_err(|f| Error::refuse("bad_response", f.to_string()))?;
        Ok((info, data))
    }

    /// Replaces a file, or creates it. Other programs see either the old content
    /// or the new one, and never a part.
    pub async fn write_file(&self, path: &str, data: &[u8], options: &WriteOptions) -> Result<FileInfo, Error> {
        let params = Params {
            size: Some(data.len() as u64),
            sha256: Some(wire::sha256(data)),
            if_match: options.if_match.param(),
            mode: options.mode,
            mkdirs: options.mkdirs,
            ..Params::of(path)
        };
        self.ask("fs.write", None, &params, Some((wire::DATA, data))).await
    }

    /// Replaces exact text in a file. The old text must occur once, unless the
    /// options say otherwise.
    pub async fn edit_file(&self, path: &str, old: &str, new: &str, options: &EditOptions) -> Result<FileInfo, Error> {
        let params = Params {
            old: Some(old),
            new: Some(new),
            all: options.all,
            if_match: options.if_match.param(),
            ..Params::of(path)
        };
        self.ask("fs.edit", None, &params, None).await
    }

    /// Describes what is at a path. It does not follow a symbolic link.
    pub async fn stat(&self, path: &str) -> Result<FileInfo, Error> {
        self.ask("fs.stat", None, &Params::of(path), None).await
    }

    /// Lists a folder.
    pub async fn list_dir(&self, path: &str) -> Result<Listing, Error> {
        let mut all: Listing = self.ask("fs.list", None, &Params::of(path), None).await?;
        while all.more > 0 && !all.entries.is_empty() && all.entries.len() < ENTRIES {
            let params = Params { offset: Some(all.entries.len() as u64), ..Params::of(path) };
            let next: Listing = self.ask("fs.list", None, &params, None).await?;
            // A host that does not know the offset starts again with the first name.
            if next.entries.first().is_none_or(|e| all.entries.last().is_some_and(|last| e.name <= last.name)) {
                break;
            }
            all.more = next.more;
            all.entries.extend(next.entries);
        }
        Ok(all)
    }
}
