use std::fmt;

use serde::Deserialize;

/// Whether the thing you asked for happened.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Executed {
    /// It did not happen.
    No,
    /// It happened.
    Yes,
    /// Nobody can say. The connection broke after the request was sent.
    #[default]
    #[serde(other)]
    Unknown,
}

/// Whether trying again makes sense.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Retry {
    /// Repeat the same call with the same id. The host does not do it twice.
    SameId,
    /// Change something first, such as a path or a permission.
    AfterChange,
    /// Do not repeat this call.
    #[default]
    #[serde(other)]
    Never,
}

/// Why a call failed, what is known about its effect, and whether to retry.
///
/// Section 6 of the protocol lists the codes.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[non_exhaustive]
pub struct Error {
    /// A stable name for the reason, such as `not_found` or `connection_lost`.
    pub code: String,
    /// An explanation for people. Control characters from the host are removed.
    #[serde(default)]
    pub message: String,
    /// Whether it happened. After a lost connection this is never `No`, unless
    /// the request did not leave this machine.
    #[serde(default)]
    pub executed: Executed,
    /// Whether to try again.
    #[serde(default)]
    pub retry: Retry,
    /// The job this is about, if there is one. It may be running.
    #[serde(default)]
    pub job: Option<String>,
}

impl Error {
    pub(crate) fn new(code: &str, message: impl Into<String>, executed: Executed, retry: Retry) -> Error {
        Error { code: code.into(), message: message.into(), executed, retry, job: None }
    }

    /// An error for a request that never left this machine.
    pub(crate) fn refuse(code: &str, message: impl Into<String>) -> Error {
        Error::new(code, message, Executed::No, Retry::AfterChange)
    }

    /// Makes text from the host safe to print.
    pub(crate) fn clean(mut self) -> Error {
        self.code = printable(&self.code, 64);
        self.message = printable(&self.message, 4096);
        self
    }

    /// Tells whether the error has this code.
    pub fn is(&self, code: &str) -> bool {
        self.code == code
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}

impl std::error::Error for Error {}

/// Drops control characters, which a terminal would act on, and cuts long text.
pub(crate) fn printable(s: &str, max: usize) -> String {
    s.chars().filter(|c| !c.is_control()).take(max).collect()
}

/// Why one attempt failed, for the code that decides about the next one.
#[derive(Debug, Clone)]
pub(crate) enum Fault {
    /// An answer, or a verdict that another attempt would not change.
    Final(Error),
    /// The host did not take our early data. It never saw the request.
    Rejected,
    /// Only this stream broke.
    Reset(String),
    /// The connection is gone.
    Lost(String),
    /// The host broke the protocol.
    Bad(String),
}

impl fmt::Display for Fault {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Fault::Final(e) => e.fmt(f),
            Fault::Rejected => f.write_str("early data was rejected"),
            Fault::Reset(s) | Fault::Lost(s) | Fault::Bad(s) => f.write_str(s),
        }
    }
}

pub(crate) fn bad<T>(what: &str) -> Result<T, Fault> {
    Err(Fault::Bad(what.into()))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unknown_words_are_the_careful_answer() {
        let e: Error = serde_json::from_str(r#"{"code":"x","executed":"perhaps","retry":"some_day","new":1}"#).unwrap();
        assert_eq!((e.executed, e.retry), (Executed::Unknown, Retry::Never));
        let e: Error = serde_json::from_str(r#"{"code":"x","executed":"no","retry":"same_id"}"#).unwrap();
        assert_eq!((e.executed, e.retry), (Executed::No, Retry::SameId));
        let e: Error = serde_json::from_str(r#"{"code":"x\u001b[31m","message":"a\u009bb\nc"}"#).unwrap();
        let e = e.clean();
        assert_eq!((e.code.as_str(), e.message.as_str(), e.executed), ("x[31m", "abc", Executed::Unknown));
    }
}
