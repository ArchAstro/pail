//! The bucket. Immutable content-addressed objects plus compare-and-swap on refs.
//!
//! Remote stores (S3, GCS) go through `object_store` and use native conditional writes:
//! S3 `If-Match`/`If-None-Match`, GCS `ifGenerationMatch`. The local `file://` store
//! implements the same CAS contract with a lock file so tests and laptops behave identically.

use std::ops::Range;
use std::path::{Path as FsPath, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};

use anyhow::{Context, Result, anyhow, bail};
use bytes::Bytes;
use futures::TryStreamExt;
use object_store::aws::{AmazonS3Builder, S3ConditionalPut};
use object_store::gcp::GoogleCloudStorageBuilder;
use object_store::local::LocalFileSystem;
use object_store::path::Path;
use object_store::{
    GetOptions, ObjectStore, ObjectStoreExt, PutMode, PutOptions, PutPayload, UpdateVersion,
};
use serde::{Deserialize, Serialize};

/// Opaque version token of a mutable object (S3 ETag, GCS generation, local content hash).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Version {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub etag: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub version: Option<String>,
}

pub struct ObjInfo {
    pub key: String,
    pub size: u64,
    pub modified: i64,
    /// Changes whenever the object is written: the GCS generation, the S3 version id or
    /// ETag, a local file's inode, mtime and size.
    pub version: String,
}

/// An object's version token from its metadata (see [`ObjInfo::version`]).
fn version_token(m: &object_store::ObjectMeta) -> String {
    m.version
        .clone()
        .or_else(|| m.e_tag.clone())
        .unwrap_or_else(|| format!("{}-{}", m.size, m.last_modified.timestamp_millis()))
}

pub enum Cas {
    Ok(Version),
    /// The object was not at the expected version. Usually another writer's doing, but it can
    /// be this swap's own: the cloud SDK sends a conditional write again after a 5xx, and if
    /// the first one was done, the second finds the version moved. A caller that would report
    /// a failure looks for its own write first.
    Conflict,
}

/// An object that a read needs is not in the store.
#[derive(Debug, thiserror::Error)]
#[error("object not found: {0}")]
pub struct NotStoredError(pub String);

/// Request counters, so callers can report cost (requests drive object-store cost).
#[derive(Default, Debug)]
pub struct Stats {
    pub gets: AtomicU64,
    pub puts: AtomicU64,
    /// Compare-and-swap writes (ref updates).
    pub cas: AtomicU64,
    pub bytes_down: AtomicU64,
    pub bytes_up: AtomicU64,
}

impl Stats {
    pub fn snapshot(&self) -> (u64, u64, u64, u64) {
        (
            self.gets.load(Ordering::Relaxed),
            self.puts.load(Ordering::Relaxed),
            self.bytes_down.load(Ordering::Relaxed),
            self.bytes_up.load(Ordering::Relaxed),
        )
    }
}

/// What [`Store::open_with`] needs besides the URL.
#[derive(Clone, Debug, Default)]
pub struct OpenOptions {
    /// The credentials to send; `None` uses the cloud SDK's ambient chain.
    pub credentials: Option<Arc<dyn crate::creds::CredentialSource>>,
    /// A GCS emulator's base URL (tests).
    pub gcs_base: Option<String>,
}

#[derive(Clone)]
pub struct Store {
    inner: Arc<dyn ObjectStore>,
    prefix: String,
    /// Set for `file://` stores; CAS is implemented locally.
    local_root: Option<PathBuf>,
    pub url: String,
    pub stats: Arc<Stats>,
    /// The credential provider's cache, dropped when the store answers 401 so the next request
    /// fetches a fresh credential (a provider's idea of expiry can be wrong).
    creds: Option<Arc<dyn crate::creds::CredentialSource>>,
    /// The time leases are judged by (`lease`); the system's unless a test moves its own.
    clock: Arc<dyn crate::clock::Clock>,
}

impl Store {
    /// Open `file:///abs/dir`, `s3://bucket/prefix`, `gs://bucket/prefix` or a pail proxy at
    /// `https://host/repo`, with credentials from the user's config (see `creds`).
    pub fn open(url: &str) -> Result<Store> {
        Store::open_in(url, None)
    }

    /// [`Store::open`] with a local repository's config layered over the user's.
    ///
    /// S3 honours the standard `AWS_*` env vars (`AWS_ENDPOINT`, `AWS_ALLOW_HTTP`, ...).
    /// GCS honours `GOOGLE_*` env vars; `PAIL_GCS_TOKEN` supplies an OAuth token (e.g. from
    /// `gcloud auth print-access-token`); `PAIL_GCS_BASE_URL` points it at an emulator.
    pub fn open_in(url: &str, repo_dir: Option<&FsPath>) -> Result<Store> {
        Store::open_with_gcs_base(url, repo_dir, std::env::var("PAIL_GCS_BASE_URL").ok())
    }

    /// [`Store::open_in`] with the GCS emulator base URL given instead of read from
    /// `PAIL_GCS_BASE_URL` (tests running an emulator in-process must not touch the env).
    pub fn open_with_gcs_base(
        url: &str,
        repo_dir: Option<&FsPath>,
        gcs_base: Option<String>,
    ) -> Result<Store> {
        let cfg = crate::config::Config::load(repo_dir);
        let choice = crate::creds::choose(url, &cfg)?;
        let mut credentials = crate::creds::Source::new(&choice.provider, url)
            .map(|s| s as Arc<dyn crate::creds::CredentialSource>);
        let is_gcs = url::Url::parse(url).is_ok_and(|u| u.scheme() == "gs");
        if credentials.is_none() && gcs_base.is_none() && is_gcs {
            // e.g. `PAIL_GCS_TOKEN=$(gcloud auth print-access-token)`
            if let Ok(token) = std::env::var("PAIL_GCS_TOKEN") {
                credentials = Some(Arc::new(crate::creds::Credential {
                    token: Some(token),
                    aws: None,
                    expires_at: u64::MAX,
                }));
            }
        }
        Store::open_with(
            url,
            OpenOptions {
                credentials,
                gcs_base,
            },
        )
    }

    /// Open a store with the credentials the caller gives, reading no pail config, no
    /// `PAIL_*` credential variables and running no provider: for a process that serves many
    /// people, each with their own store handle. Without `credentials`, S3 and GCS use the
    /// cloud SDK's ambient chain (`AWS_*`, `GOOGLE_*`, gcloud ADC) and `https://` stores send
    /// no token. Non-credential S3 and GCS settings (endpoint, region) still come from the
    /// SDK's environment variables.
    pub fn open_with(url: &str, opts: OpenOptions) -> Result<Store> {
        let OpenOptions {
            credentials,
            gcs_base,
        } = opts;
        let parsed = url::Url::parse(url).with_context(|| format!("invalid store url {url}"))?;
        let prefix = parsed.path().trim_matches('/').to_string();
        let stats = Arc::new(Stats::default());
        match parsed.scheme() {
            "file" => {
                let root = PathBuf::from(parsed.path());
                std::fs::create_dir_all(&root)?;
                // Durable before it is named, as in a bucket: otherwise a power cut can leave a
                // ref to objects that are empty, and create-only puts never replace those.
                let fs = LocalFileSystem::new_with_prefix(&root)?.with_fsync(true);
                Ok(Store {
                    inner: Arc::new(fs),
                    prefix: String::new(),
                    local_root: Some(root),
                    url: url.to_string(),
                    stats,
                    creds: None,
                    clock: crate::clock::system(),
                })
            }
            "s3" => {
                let bucket = parsed.host_str().ok_or_else(|| anyhow!("missing bucket"))?;
                let mut b = AmazonS3Builder::from_env()
                    .with_bucket_name(bucket)
                    .with_conditional_put(S3ConditionalPut::ETagMatch);
                if let Some(src) = credentials.clone() {
                    b = b.with_credentials(Arc::new(crate::creds::AwsProvider(src)));
                }
                let s3 = b.build()?;
                Ok(Store {
                    inner: Arc::new(s3),
                    prefix,
                    local_root: None,
                    url: url.to_string(),
                    stats,
                    creds: credentials,
                    clock: crate::clock::system(),
                })
            }
            "gs" => {
                let bucket = parsed.host_str().ok_or_else(|| anyhow!("missing bucket"))?;
                let mut b = GoogleCloudStorageBuilder::from_env().with_bucket_name(bucket);
                let mut creds = credentials;
                if let Some(base) = gcs_base {
                    b = b.with_base_url(&base).with_bearer_token("emulator");
                    creds = None;
                } else if let Some(src) = creds.clone() {
                    b = b.with_credentials(Arc::new(crate::creds::GcsProvider(src)));
                }
                Ok(Store {
                    inner: Arc::new(b.build()?),
                    prefix,
                    local_root: None,
                    url: url.to_string(),
                    stats,
                    creds,
                    clock: crate::clock::system(),
                })
            }
            "https" | "http" => {
                // A pail proxy: the whole URL is the repository; keys are relative to it.
                let auth = credentials
                    .clone()
                    .map(|src| Arc::new(crate::creds::BearerProvider(src)));
                let http = crate::httpstore::HttpStore::new(url, auth)?;
                Ok(Store {
                    inner: Arc::new(http),
                    prefix: String::new(),
                    local_root: None,
                    url: url.to_string(),
                    stats,
                    creds: credentials,
                    clock: crate::clock::system(),
                })
            }
            s => bail!("unsupported store scheme {s}:// (use file://, s3://, gs:// or https://)"),
        }
    }

    /// A store over any object store, such as an in-memory bucket or one wrapped to inject
    /// faults (the refinement tests do both).
    pub fn from_object_store(url: &str, inner: Arc<dyn ObjectStore>) -> Store {
        Store {
            inner,
            prefix: String::new(),
            local_root: None,
            url: url.to_string(),
            stats: Arc::new(Stats::default()),
            creds: None,
            clock: crate::clock::system(),
        }
    }

    /// This store judging leases by `clock` (see [`crate::clock`]).
    pub fn with_clock(mut self, clock: Arc<dyn crate::clock::Clock>) -> Store {
        self.clock = clock;
        self
    }

    pub fn clock(&self) -> &Arc<dyn crate::clock::Clock> {
        &self.clock
    }

    /// The shortest sustainable interval between writes to one object: GCS allows about one
    /// write per second to the same name; S3 and local stores have no per-key limit.
    /// `PAIL_SWAP_INTERVAL_MS` overrides.
    pub fn swap_interval(&self) -> std::time::Duration {
        if let Some(ms) = std::env::var("PAIL_SWAP_INTERVAL_MS")
            .ok()
            .and_then(|v| v.parse::<u64>().ok())
        {
            return std::time::Duration::from_millis(ms);
        }
        if self.url.starts_with("gs://") {
            std::time::Duration::from_millis(1000)
        } else {
            std::time::Duration::ZERO
        }
    }

    fn path(&self, key: &str) -> Path {
        if self.prefix.is_empty() {
            Path::from(key)
        } else {
            Path::from(format!("{}/{key}", self.prefix))
        }
    }

    pub async fn get(&self, key: &str) -> Result<Bytes> {
        self.get_opt(key)
            .await?
            .map(|(b, _)| b)
            .ok_or_else(|| NotStoredError(key.to_string()).into())
    }

    pub async fn get_owned(&self, key: String) -> Result<Bytes> {
        self.get(&key).await
    }

    /// Read an object with its version token, or `None` if it does not exist.
    pub async fn get_opt(&self, key: &str) -> Result<Option<(Bytes, Version)>> {
        let _trace = Trace::start("get", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        if let Some(root) = &self.local_root {
            let p = root.join(key);
            return match std::fs::read(&p) {
                Ok(b) => {
                    self.stats
                        .bytes_down
                        .fetch_add(b.len() as u64, Ordering::Relaxed);
                    let v = local_version(&b);
                    Ok(Some((Bytes::from(b), v)))
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
                Err(e) => Err(e.into()),
            };
        }
        let path = self.path(key);
        let got = self
            .retry(|| async {
                match self.inner.get_opts(&path, GetOptions::default()).await {
                    Ok(r) => {
                        let v = Version {
                            etag: r.meta.e_tag.clone(),
                            version: r.meta.version.clone(),
                        };
                        Ok(Some((r.bytes().await?, v)))
                    }
                    Err(object_store::Error::NotFound { .. }) => Ok(None),
                    Err(e) => Err(e),
                }
            })
            .await
            .with_context(|| format!("get {key}"))?;
        if let Some((b, _)) = &got {
            self.stats
                .bytes_down
                .fetch_add(b.len() as u64, Ordering::Relaxed);
        }
        Ok(got)
    }

    /// Requests worth keeping in flight at once when fetching many small objects. Remote
    /// object stores take hundreds of parallel requests (latency, not bandwidth, bounds a
    /// stream of small GETs); a local directory gains nothing past a few dozen.
    /// `PAIL_FETCH_CONCURRENCY` overrides.
    pub fn max_in_flight(&self) -> usize {
        if let Some(n) = std::env::var("PAIL_FETCH_CONCURRENCY")
            .ok()
            .and_then(|v| v.parse::<usize>().ok())
            .filter(|n| *n > 0)
        {
            return n;
        }
        match self.url.split(':').next().unwrap_or("") {
            "gs" | "s3" => 256,
            "https" | "http" => 128,
            _ => 64,
        }
    }

    /// One byte range of an object as a single request (no coalescing, no splitting).
    pub async fn get_range(&self, key: &str, range: Range<u64>) -> Result<Bytes> {
        let _trace = Trace::start("range1", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        let path = self.path(key);
        let out = self
            .retry(|| self.inner.get_range(&path, range.clone()))
            .await
            .with_context(|| format!("range read {key}"))?;
        self.stats
            .bytes_down
            .fetch_add(out.len() as u64, Ordering::Relaxed);
        Ok(out)
    }

    /// Fetch several byte ranges of one object; adjacent ranges are coalesced into one request.
    pub async fn get_ranges(&self, key: &str, ranges: &[Range<u64>]) -> Result<Vec<Bytes>> {
        let _trace = Trace::start("ranges", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        let path = self.path(key);
        let out = self
            .retry(|| self.inner.get_ranges(&path, ranges))
            .await
            .with_context(|| format!("range read {key}"))?;
        let n: usize = out.iter().map(|b| b.len()).sum();
        self.stats.bytes_down.fetch_add(n as u64, Ordering::Relaxed);
        Ok(out)
    }

    /// One byte range of an object with the object's total size, or None if it doesn't exist.
    pub async fn read_range(&self, key: &str, range: Range<u64>) -> Result<Option<(Bytes, u64)>> {
        let _trace = Trace::start("range", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        let path = self.path(key);
        let got = self
            .retry(|| async {
                let opts = GetOptions {
                    range: Some(range.clone().into()),
                    ..Default::default()
                };
                match self.inner.get_opts(&path, opts).await {
                    Ok(r) => {
                        let size = r.meta.size;
                        Ok(Some((r.bytes().await?, size)))
                    }
                    Err(object_store::Error::NotFound { .. }) => Ok(None),
                    Err(e) => Err(e),
                }
            })
            .await
            .with_context(|| format!("range read {key}"))?;
        if let Some((b, _)) = &got {
            self.stats
                .bytes_down
                .fetch_add(b.len() as u64, Ordering::Relaxed);
        }
        Ok(got)
    }

    /// Write an immutable object. Returns false if it already existed (which is fine:
    /// content addressing means the existing bytes are identical).
    pub async fn put_new(&self, key: &str, data: Bytes) -> Result<bool> {
        let _trace = Trace::start("put_new", key);
        self.stats.puts.fetch_add(1, Ordering::Relaxed);
        self.stats
            .bytes_up
            .fetch_add(data.len() as u64, Ordering::Relaxed);
        let path = self.path(key);
        // Safe to retry: content-addressed, so a retried create that finds the object
        // already written (by our earlier attempt) is a success.
        self.retry(|| async {
            let opts = PutOptions {
                mode: PutMode::Create,
                ..Default::default()
            };
            match self
                .inner
                .put_opts(&path, PutPayload::from(data.clone()), opts)
                .await
            {
                Ok(_) => Ok(true),
                // S3's "another write of this key is in flight, try again": nothing is stored
                // yet, and the other may fail. `retry` takes a generic error as transient.
                Err(e @ object_store::Error::AlreadyExists { .. }) if is_409(&e) => {
                    Err(object_store::Error::Generic {
                        store: "S3",
                        source: Box::new(e),
                    })
                }
                Err(object_store::Error::AlreadyExists { .. }) => Ok(false),
                // Some S3 implementations answer a lost If-None-Match race with 412.
                Err(object_store::Error::Precondition { .. }) => Ok(false),
                Err(e) => Err(e),
            }
        })
        .await
        .with_context(|| format!("put {key}"))
    }

    /// Unconditional write (used for best-effort side records like intents and reflogs).
    pub async fn put(&self, key: &str, data: Bytes) -> Result<()> {
        let _trace = Trace::start("put", key);
        self.stats.puts.fetch_add(1, Ordering::Relaxed);
        self.stats
            .bytes_up
            .fetch_add(data.len() as u64, Ordering::Relaxed);
        let path = self.path(key);
        self.retry(|| self.inner.put(&path, PutPayload::from(data.clone())))
            .await?;
        Ok(())
    }

    /// Compare-and-swap. `expected = None` means "create only if absent".
    pub async fn cas(&self, key: &str, data: Bytes, expected: Option<&Version>) -> Result<Cas> {
        let _trace = Trace::start("cas", key);
        self.stats.puts.fetch_add(1, Ordering::Relaxed);
        self.stats.cas.fetch_add(1, Ordering::Relaxed);
        self.stats
            .bytes_up
            .fetch_add(data.len() as u64, Ordering::Relaxed);
        if let Some(root) = &self.local_root {
            return local_cas(root, key, &data, expected);
        }
        let mode = match expected {
            None => PutMode::Create,
            Some(v) => PutMode::Update(UpdateVersion {
                e_tag: v.etag.clone(),
                version: v.version.clone(),
            }),
        };
        let opts = PutOptions {
            mode,
            ..Default::default()
        };
        // A refused credential means nothing was written, so asking again is safe. Nothing else
        // is tried again here (but see [`Cas::Conflict`] for what the SDK does).
        let path = self.path(key);
        let attempt = || {
            self.inner
                .put_opts(&path, PutPayload::from(data.clone()), opts.clone())
        };
        let mut result = match attempt().await {
            Err(object_store::Error::Unauthenticated { .. }) if self.drop_credentials() => {
                attempt().await
            }
            r => r,
        };
        // Nor did a 409 write anything, and it does not say that another write won.
        for wait in [50, 200, 800] {
            if !matches!(&result, Err(e) if is_409(e)) {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(wait)).await;
            result = attempt().await;
        }
        match result {
            Ok(r) => Ok(Cas::Ok(Version {
                etag: r.e_tag,
                version: r.version,
            })),
            Err(e) if is_409(&e) => Err(e).with_context(|| format!("cas {key}")),
            Err(object_store::Error::AlreadyExists { .. })
            | Err(object_store::Error::Precondition { .. }) => Ok(Cas::Conflict),
            Err(e) => Err(e).with_context(|| format!("cas {key}")),
        }
    }

    pub async fn delete(&self, key: &str) -> Result<()> {
        let _trace = Trace::start("delete", key);
        if let Some(root) = &self.local_root {
            return match std::fs::remove_file(root.join(key)) {
                Ok(()) => Ok(()),
                Err(e) => match e.kind() {
                    std::io::ErrorKind::NotFound | std::io::ErrorKind::NotADirectory => Ok(()),
                    _ => Err(e).with_context(|| format!("delete {key}")),
                },
            };
        }
        match self.inner.delete(&self.path(key)).await {
            Ok(()) | Err(object_store::Error::NotFound { .. }) => Ok(()),
            Err(e) => Err(e.into()),
        }
    }

    /// List keys under a prefix, relative to the store root, with sizes.
    pub async fn list(&self, prefix: &str) -> Result<Vec<(String, u64)>> {
        Ok(self
            .list_meta(prefix)
            .await?
            .into_iter()
            .map(|o| (o.key, o.size))
            .collect())
    }

    /// List keys under a prefix with size and last-modified time (unix seconds).
    /// An object's size, or None if it doesn't exist.
    pub async fn size(&self, key: &str) -> Result<Option<u64>> {
        let _trace = Trace::start("head", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        let p = self.path(key);
        match self.retry(|| self.inner.head(&p)).await {
            Ok(m) => Ok(Some(m.size)),
            Err(object_store::Error::NotFound { .. }) => Ok(None),
            Err(e) => Err(e.into()),
        }
    }

    /// An object's version token, or None if it doesn't exist. One `HEAD`: the object is not read.
    pub async fn object_version(&self, key: &str) -> Result<Option<String>> {
        let _trace = Trace::start("head", key);
        self.stats.gets.fetch_add(1, Ordering::Relaxed);
        let p = self.path(key);
        match self.retry(|| self.inner.head(&p)).await {
            Ok(m) => Ok(Some(version_token(&m))),
            Err(object_store::Error::NotFound { .. }) => Ok(None),
            Err(e) => Err(e.into()),
        }
    }

    pub async fn list_meta(&self, prefix: &str) -> Result<Vec<ObjInfo>> {
        let _trace = Trace::start("list", prefix);
        let p = self.path(prefix.trim_end_matches('/'));
        // What the store calls the prefix: not always how the URL wrote it (`a//b`, escapes).
        let strip = match Path::from(self.prefix.as_str()).as_ref().len() {
            0 => 0,
            n => n + 1,
        };
        // Every store lists an unused prefix as empty. "Not found" is something else (a missing
        // bucket, a proxy without the route), and never means that there is nothing: gc would
        // read that as no branches.
        let items: Vec<_> = self
            .retry(|| self.inner.list(Some(&p)).try_collect())
            .await
            .with_context(|| format!("list {prefix}"))?;
        let mut out: Vec<ObjInfo> = items
            .into_iter()
            .map(|m| ObjInfo {
                key: m.location.as_ref()[strip..].to_string(),
                size: m.size,
                modified: m.last_modified.timestamp(),
                version: version_token(&m),
            })
            .filter(|o| match &self.local_root {
                Some(root) => !is_local_only(root, &o.key),
                None => true,
            })
            .collect();
        out.sort_by(|a, b| a.key.cmp(&b.key));
        Ok(out)
    }
}

/// Whether the store answered 409, which `object_store` reports as "already exists", like a
/// failed `If-None-Match` (412). Its error keeps the status only in its text.
fn is_409(e: &object_store::Error) -> bool {
    let mut at: Option<&dyn std::error::Error> = Some(e);
    while let Some(e) = at {
        // Innermost: the outer ones' texts repeat it after the object's path.
        if e.source().is_none() {
            return e
                .to_string()
                .starts_with("Server returned non-2xx status code: 409");
        }
        at = e.source();
    }
    false
}

/// Files of a `file://` store that are not objects: its lock, and the temporary files of
/// clients that name them `<name>.tmp<pid>` (pail up to 0.1.1) or `<name>.tmp<pid>-<random>`
/// (the Go library). `local_cas` writes `<name>#0`, which is in no key and which
/// `object_store` leaves out. A branch or draft may have a name like the first ones too, and
/// hiding it would hide a root from gc, so a file so named is an object if it holds a whole
/// document: at worst a write that died before its rename is one more root.
fn is_local_only(root: &FsPath, key: &str) -> bool {
    if key == ".lock" {
        return true;
    }
    let name = key.rsplit('/').next().unwrap_or(key);
    let temp = name.rsplit_once(".tmp").is_some_and(|(_, id)| {
        let (pid, random) = id.split_once('-').unwrap_or((id, ""));
        !pid.is_empty()
            && pid.bytes().all(|b| b.is_ascii_digit())
            && random.bytes().all(|b| b.is_ascii_alphanumeric())
    });
    temp && match std::fs::read(root.join(key)) {
        Ok(b) => serde_json::from_slice::<serde::de::IgnoredAny>(&b).is_err(),
        // Renamed since it was listed; or not readable, which is for its reader to say.
        Err(e) => e.kind() == std::io::ErrorKind::NotFound,
    }
}

fn local_version(b: &[u8]) -> Version {
    Version {
        etag: Some(blake3::hash(b).to_hex()[..16].to_string()),
        version: None,
    }
}

fn local_cas(root: &FsPath, key: &str, data: &[u8], expected: Option<&Version>) -> Result<Cas> {
    use fs2::FileExt;
    use std::io::Write;
    let lock = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(root.join(".lock"))?;
    lock.lock_exclusive()?;
    let path = root.join(key);
    let current = match std::fs::read(&path) {
        Ok(b) => Some(local_version(&b)),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => None,
        Err(e) => return Err(e.into()),
    };
    let ok = match (expected, &current) {
        (None, None) => true,
        (Some(e), Some(c)) => e.etag == c.etag,
        _ => false,
    };
    if !ok {
        return Ok(Cas::Conflict);
    }
    let dir = path.parent().context("no directory for the object")?;
    // The deepest directory that is there already, whose entry for a new one must last too.
    let there = dir.ancestors().find(|d| d.is_dir()).unwrap_or(root);
    std::fs::create_dir_all(dir)?;
    // Beside the object, under a name that is never listed (`#` is in no key). The lock is
    // held, so no one else writes it.
    let mut tmp = path.clone().into_os_string();
    tmp.push("#0");
    let mut file = std::fs::File::create(&tmp)?;
    file.write_all(data)?;
    file.sync_all()?;
    std::fs::rename(&tmp, &path)?;
    for d in dir.ancestors() {
        std::fs::File::open(d)?.sync_all()?;
        if d == there {
            break;
        }
    }
    Ok(Cas::Ok(local_version(data)))
}

impl Store {
    /// Forget the cached credential so the next request gets a fresh one. False when there is
    /// no provider cache to drop (ambient credentials): retrying would not change anything.
    fn drop_credentials(&self) -> bool {
        match &self.creds {
            Some(c) => c.invalidate(),
            None => false,
        }
    }

    /// Retry transient failures of idempotent operations (connection resets, 5xx, throttling),
    /// and a refused credential once, with a fresh one. Definitive answers (not found, already
    /// exists, precondition failed) are returned at once.
    async fn retry<T, F, Fut>(&self, op: F) -> object_store::Result<T>
    where
        F: FnMut() -> Fut,
        Fut: std::future::Future<Output = object_store::Result<T>>,
    {
        retry(op, || self.drop_credentials()).await
    }
}

async fn retry<T, F, Fut>(mut op: F, mut refresh: impl FnMut() -> bool) -> object_store::Result<T>
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = object_store::Result<T>>,
{
    let mut attempt = 0u32;
    let mut refreshed = false;
    loop {
        match op().await {
            Ok(v) => return Ok(v),
            Err(object_store::Error::Unauthenticated { .. }) if !refreshed && refresh() => {
                refreshed = true
            }
            Err(e @ object_store::Error::NotFound { .. })
            | Err(e @ object_store::Error::AlreadyExists { .. })
            | Err(e @ object_store::Error::Precondition { .. })
            | Err(e @ object_store::Error::NotModified { .. })
            | Err(e @ object_store::Error::NotImplemented { .. })
            | Err(e @ object_store::Error::Unauthenticated { .. })
            | Err(e @ object_store::Error::PermissionDenied { .. }) => return Err(e),
            Err(e) if attempt >= 6 => return Err(e),
            Err(_) => {
                attempt += 1;
                let ms = (100u64 << attempt).min(5_000);
                tokio::time::sleep(std::time::Duration::from_millis(
                    ms / 2 + rand::random::<u64>() % (ms / 2),
                ))
                .await;
            }
        }
    }
}

/// `PAIL_TRACE_STORE=1`: one stderr line per store request (start offset, duration), to see
/// which requests sit on a command's critical path.
struct Trace {
    op: &'static str,
    key: String,
    start: std::time::Instant,
}

fn trace_enabled() -> bool {
    static ON: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *ON.get_or_init(|| std::env::var_os("PAIL_TRACE_STORE").is_some())
}

fn process_start() -> std::time::Instant {
    static START: std::sync::OnceLock<std::time::Instant> = std::sync::OnceLock::new();
    *START.get_or_init(std::time::Instant::now)
}

impl Trace {
    fn start(op: &'static str, key: &str) -> Option<Trace> {
        trace_enabled().then(|| {
            process_start();
            Trace {
                op,
                key: key.to_string(),
                start: std::time::Instant::now(),
            }
        })
    }
}

impl Drop for Trace {
    fn drop(&mut self) {
        let at = self.start.duration_since(process_start()).as_millis();
        eprintln!(
            "store {at:>6}ms +{:>4}ms {:8} {}",
            self.start.elapsed().as_millis(),
            self.op,
            self.key
        );
    }
}
