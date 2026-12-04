//! The version of the stored format, and refusing what a newer pail wrote (`docs/format.md`).
//!
//! Two things say a version, and nothing in format 1 says one at all, so buckets made before
//! versions existed are format 1 as they are:
//!
//! - **Objects**: a JSON object may have a `format` field ([`decode`]); a page has a version
//!   byte, a blob a codec byte. This stops a reader from misreading one.
//! - **The bucket**: `locks/format-<n>` ([`check_marker`]). Every writer and gc lists `locks/`
//!   when it takes its lease, so this costs no request, and stops one that does not know the
//!   bucket's format from writing to it or deleting what it does not know is in use.

use anyhow::Result;
use serde::Deserialize;
use serde::de::DeserializeOwned;

/// The newest format this pail reads and the one it writes.
pub const FORMAT: u64 = 1;

/// The bucket's format marker is `locks/format-<n>`.
pub const MARKER: &str = "locks/format-";

/// Something a newer pail wrote.
#[derive(Debug, thiserror::Error)]
#[error(
    "{what} is in format {found}, and this pail knows up to {FORMAT}: \
     it was written by a newer pail; upgrade to use this repository"
)]
pub struct UnsupportedFormat {
    pub what: String,
    pub found: String,
}

impl UnsupportedFormat {
    pub fn new(what: impl Into<String>, found: impl ToString) -> UnsupportedFormat {
        UnsupportedFormat {
            what: what.into(),
            found: found.to_string(),
        }
    }
}

/// Decode a stored JSON object. Its format is looked at first, so that a newer one is
/// reported as that and not as corrupt.
pub fn decode<T: DeserializeOwned>(what: &str, data: &[u8]) -> Result<T> {
    #[derive(Deserialize)]
    struct Versioned {
        format: Option<serde_json::Value>,
    }
    if let Versioned { format: Some(v) } = serde_json::from_slice(data)?
        && !v.as_u64().is_some_and(|n| (1..=FORMAT).contains(&n))
    {
        return Err(UnsupportedFormat::new(what, v).into());
    }
    Ok(serde_json::from_slice(data)?)
}

/// Fail if `key`, from a listing of `locks/`, marks the bucket as a format this pail does not
/// know. A marker is not a lease: it never expires.
pub fn check_marker(key: &str) -> Result<()> {
    match key.strip_prefix(MARKER) {
        Some(n) if !n.parse::<u64>().is_ok_and(|n| n <= FORMAT) => {
            Err(UnsupportedFormat::new("the bucket", n).into())
        }
        _ => Ok(()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::objects::RefValue;

    #[test]
    fn only_known_formats_decode() {
        let commit = "00".repeat(32);
        for ok in ["", r#","format":1"#, r#","format":null"#, r#","later":{}"#] {
            let r: RefValue =
                decode("ref", format!(r#"{{"commit":"{commit}"{ok}}}"#).as_bytes()).unwrap();
            assert_eq!(r.commit.hex(), commit);
        }
        // Whatever else it has: a newer object need not have this one's fields.
        for newer in [
            r#"{"format":2}"#,
            r#"{"commit":7,"format":"x"}"#,
            r#"{"format":0}"#,
        ] {
            let e = decode::<RefValue>("ref", newer.as_bytes()).unwrap_err();
            assert!(e.is::<UnsupportedFormat>(), "{newer}: {e:#}");
        }
        assert!(
            !decode::<RefValue>("ref", b"{")
                .unwrap_err()
                .is::<UnsupportedFormat>()
        );
    }

    #[test]
    fn markers() {
        for ok in ["locks/format-1", "locks/shared-1", "locks/exclusive-1"] {
            check_marker(ok).unwrap();
        }
        for newer in ["locks/format-2", "locks/format-", "locks/format-x"] {
            assert!(check_marker(newer).unwrap_err().is::<UnsupportedFormat>());
        }
    }
}
