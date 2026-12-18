//! A path-style S3 view of files at a revision, not the backing object's namespace.
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use anyhow::{Result, ensure};
use bytes::Bytes;
use futures::{StreamExt, TryStreamExt};
use hyper::StatusCode;
use hyper_util::rt::TokioIo;
use pail::gitdate::GitDate;
use pail::hash::Hash;
use pail::manifest::{Entry, Kind};
use pail::objects::{ref_key, validate_branch};
use pail::policy::{self, Identity, Op, Policy};
use pail::repo::{ConflictError, InvalidChangeError};
use pail::rev::Ctx;
use pail::snapshot::Snapshot;
use s3s::access::{S3Access, S3AccessContext};
use s3s::auth::SimpleAuth;
use s3s::config::{S3Config, StaticConfigProvider};
use s3s::dto::*;
use s3s::service::S3ServiceBuilder;
use s3s::{S3, S3Request, S3Response, S3Result, s3_error};
use sync_wrapper::SyncStream;

const BUCKET: &str = "pail";
// Single signed PUTs only. Multipart uploads have a separate protocol.
const MAX_PUT: u64 = 5 << 30;
// Keep hot snapshots between requests, not the whole history of the branch.
const METADATA_ENTRIES: usize = 256;

#[derive(clap::Args)]
#[group(id = "source", required = true, multiple = false)]
struct Source {
    /// Follow this existing branch.
    #[arg(long)]
    branch: Option<String>,
    /// Serve exactly this full Pail commit ID, read-only.
    #[arg(long)]
    commit: Option<String>,
}

#[derive(clap::Args)]
pub struct Args {
    #[command(flatten)]
    source: Source,
    /// Allow PUT and DELETE on the selected branch.
    #[arg(long, conflicts_with = "commit")]
    write: bool,
    /// The local principal to check against repository policy.
    #[arg(long = "as")]
    principal: Option<String>,
    /// IPv4 loopback port; 0 picks a free port.
    #[arg(long, default_value_t = 9000)]
    port: u16,
}

struct Gateway {
    ctx: Ctx,
    branch: Option<String>,
    pinned: Option<Hash>,
    identity: Option<Identity>,
    writable: bool,
    uploads: tokio::sync::Semaphore,
    publication: tokio::sync::Mutex<()>,
}

pub async fn serve(ctx: Ctx, args: Args) -> Result<()> {
    let secret = std::env::var("PAIL_S3_SECRET").unwrap_or_default();
    ensure!(
        secret.len() >= 32,
        "set PAIL_S3_SECRET to a separate random secret of at least 32 bytes"
    );
    if let Some(b) = &args.source.branch {
        validate_branch(b)?;
        ensure!(b != policy::BRANCH, "reserved branch");
    }
    if args.write {
        ctx.config.identity("author")?;
        ctx.config.identity("committer")?;
    }
    let gateway = Gateway {
        ctx,
        branch: args.source.branch,
        pinned: args
            .source
            .commit
            .as_deref()
            .map(Hash::from_hex)
            .transpose()?,
        identity: args.principal.map(|p| Identity::new(&p, &[])),
        writable: args.write,
        uploads: tokio::sync::Semaphore::new(4),
        publication: tokio::sync::Mutex::new(()),
    };
    gateway.view(BUCKET, args.write).await?;
    let mut builder = S3ServiceBuilder::new(gateway);
    builder.set_auth(SimpleAuth::from_single(BUCKET, secret));
    builder.set_access(HeaderAuth);
    let mut config = S3Config::default();
    config.allow_presigned_url = false;
    config.allow_post_signature = false;
    config.expected_region = Some("us-east-1".parse()?);
    config.presigned_url_max_skew_time_secs = 300;
    config.put_object_max_size = Some(MAX_PUT);
    config.normalize_forward_slash_path = false;
    builder.set_config(Arc::new(StaticConfigProvider::new(Arc::new(config))));
    let service = builder.build();
    let listener =
        tokio::net::TcpListener::bind((std::net::Ipv4Addr::LOCALHOST, args.port)).await?;
    println!("http://{}", listener.local_addr()?);
    let connections = Arc::new(tokio::sync::Semaphore::new(128));
    loop {
        let permit = connections.clone().acquire_owned().await?;
        let (socket, _) = listener.accept().await?;
        let service = service.clone();
        tokio::spawn(async move {
            let _permit = permit;
            let mut http = hyper::server::conn::http1::Builder::new();
            http.timer(hyper_util::rt::TokioTimer::new())
                .header_read_timeout(Duration::from_secs(10));
            let _ = http.serve_connection(TokioIo::new(socket), service).await;
        });
    }
}

// S3Service verifies the signature. Narrow its default protocol to authenticated
// SigV4 requests with a signed body and no unsigned write preconditions.
struct HeaderAuth;
#[async_trait::async_trait]
impl S3Access for HeaderAuth {
    async fn check(&self, cx: &mut S3AccessContext<'_>) -> S3Result<()> {
        let hs = cx.headers();
        let auth = hs
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s3s_sigv4::AuthorizationV4::parse(s).ok())
            .ok_or_else(|| s3_error!(AccessDenied))?;
        if cx.credentials().is_none()
            || auth.credential.aws_service != "s3"
            || !hs
                .get("x-amz-content-sha256")
                .is_some_and(|s| s.len() == 64)
        {
            return Err(s3_error!(AccessDenied));
        }
        for name in ["if-match", "if-none-match"] {
            if hs.contains_key(name)
                && (!auth.signed_headers.contains(&name) || hs.get_all(name).iter().count() > 1)
            {
                return Err(s3_error!(AccessDenied));
            }
        }
        // Never silently serve the current revision for an unsupported versionId.
        let listing = cx.s3_op().name() == "ListObjectsV2";
        for (name, _) in
            url::form_urlencoded::parse(cx.uri().query().unwrap_or_default().as_bytes())
        {
            if name != "x-id"
                && !(listing
                    && matches!(
                        name.as_ref(),
                        "prefix"
                            | "delimiter"
                            | "list-type"
                            | "encoding-type"
                            | "max-keys"
                            | "continuation-token"
                    ))
            {
                return Err(s3_error!(NotImplemented));
            }
        }
        if hs.keys().any(|k| {
            let name = k.as_str();
            name.starts_with("x-amz-grant-")
                || name.starts_with("x-amz-meta-")
                || name.starts_with("x-amz-server-side-encryption")
                || matches!(name, "x-amz-acl" | "x-amz-tagging" | "x-amz-copy-source")
        }) {
            return Err(s3_error!(NotImplemented));
        }
        Ok(())
    }
}

fn storage(_: anyhow::Error) -> s3s::S3Error {
    s3_error!(ServiceUnavailable)
}
fn valid(key: &str) -> bool {
    key.len() <= 1024 && !key.contains(['\\', '\r', '\n']) && pail::local::check_path(key).is_ok()
}
fn etag(e: &Entry) -> ETag {
    ETag::Strong(e.hash.hex())
}
fn precondition(e: Option<&Entry>, condition: Option<&ETagCondition>, none: bool) -> S3Result<()> {
    if none && condition.is_some() {
        return Err(s3_error!(InvalidArgument));
    }
    if none && e.is_some()
        || condition
            .is_some_and(|c| !e.is_some_and(|e| c.is_any() || c.as_etag() == Some(&etag(e))))
    {
        return Err(s3_error!(PreconditionFailed));
    }
    Ok(())
}

impl Gateway {
    async fn authorize(&self, write: bool) -> S3Result<()> {
        if write && (!self.writable || self.branch.is_none()) {
            return Err(s3_error!(AccessDenied));
        }
        let repo = &self.ctx.repo;
        if let Some(policy) = Policy::load(repo).await.map_err(storage)? {
            let id = self
                .identity
                .as_ref()
                .ok_or_else(|| s3_error!(AccessDenied))?;
            let key = ref_key(self.branch.as_deref().unwrap_or_default());
            if !policy.decide(id, Op::Read, &key).allow
                || write && !policy.decide(id, Op::Write, &key).allow
            {
                return Err(s3_error!(AccessDenied));
            }
        }
        Ok(())
    }

    async fn view(&self, bucket: &str, write: bool) -> S3Result<Snapshot<'_>> {
        if bucket != BUCKET {
            return Err(s3_error!(NoSuchBucket));
        }
        // Readers can follow a branch moved by another process. Never wait
        // behind a publish, or evict pages it may not yet have stored.
        if let Ok(_idle) = self.publication.try_lock() {
            self.ctx.repo.trim_metadata_cache(METADATA_ENTRIES);
        }
        self.authorize(write).await?;
        let repo = &self.ctx.repo;
        let head = match self.pinned {
            Some(h) => h,
            None => {
                repo.read_ref(self.branch.as_deref().unwrap())
                    .await
                    .map_err(storage)?
                    .ok_or_else(|| s3_error!(NoSuchBucket))?
                    .0
            }
        };
        Snapshot::open(repo, head).await.map_err(storage)
    }

    async fn entry(
        &self,
        bucket: &str,
        key: &str,
        write: bool,
    ) -> S3Result<(Snapshot<'_>, Option<Entry>)> {
        if !valid(key) {
            return Err(s3_error!(InvalidArgument));
        }
        let snap = self.view(bucket, write).await?;
        let file = snap.file(key).await.map_err(storage)?;
        Ok((snap, file))
    }

    async fn publish(
        &self,
        base: Hash,
        path: String,
        entry: Option<Entry>,
        uploads: Vec<pail::repo::Upload>,
        writing: pail::lease::Writing,
    ) -> S3Result<Hash> {
        let method = if entry.is_some() { "PUT" } else { "DELETE" };
        let branch = self
            .branch
            .as_deref()
            .ok_or_else(|| s3_error!(AccessDenied))?;
        // A gateway follows one branch. Let uploads run together, but don't
        // race our own branch updates. Other processes still use the same CAS.
        let _turn = self.publication.lock().await;
        self.ctx.repo.trim_metadata_cache(METADATA_ENTRIES);
        // Permission can change while streaming or waiting. Keep the original
        // base so a conflicting change still fails, even after a queued write.
        self.authorize(true).await?;
        super::publish_put(
            &self.ctx,
            branch,
            Some(base),
            [(path.clone(), entry)].into(),
            &format!("s3: {method} {path}"),
            writing,
            uploads,
        )
        .await
        .map_err(|e| {
            if e.is::<ConflictError>() || e.is::<InvalidChangeError>() {
                s3_error!(ConditionalRequestConflict)
            } else {
                storage(e)
            }
        })
    }
}

async fn modified(s: &Snapshot<'_>) -> S3Result<Timestamp> {
    let c = s.repo.commit_obj(&s.commit).await.map_err(storage)?;
    let date = GitDate::parse(&c.committer_date).map_err(storage)?;
    let t =
        chrono::DateTime::from_timestamp(date.secs, 0).ok_or_else(|| s3_error!(InternalError))?;
    Ok(SystemTime::from(t).into())
}

#[async_trait::async_trait]
impl S3 for Gateway {
    async fn head_bucket(
        &self,
        r: S3Request<HeadBucketInput>,
    ) -> S3Result<S3Response<HeadBucketOutput>> {
        self.view(&r.input.bucket, false).await?;
        Ok(S3Response::new(HeadBucketOutput::default()))
    }
    async fn head_object(
        &self,
        r: S3Request<HeadObjectInput>,
    ) -> S3Result<S3Response<HeadObjectOutput>> {
        let i = r.input;
        let (s, file) = self.entry(&i.bucket, &i.key, false).await?;
        let e = file.ok_or_else(|| s3_error!(NoSuchKey))?;
        Ok(S3Response::new(HeadObjectOutput {
            content_length: Some(i64::try_from(e.size).map_err(|_| s3_error!(InvalidObjectState))?),
            content_type: Some("application/octet-stream".into()),
            e_tag: Some(etag(&e)),
            last_modified: Some(modified(&s).await?),
            metadata: Some([(String::from("pail-commit"), s.commit.hex())].into()),
            ..Default::default()
        }))
    }
    async fn get_object(
        &self,
        r: S3Request<GetObjectInput>,
    ) -> S3Result<S3Response<GetObjectOutput>> {
        let i = r.input;
        let (s, file) = self.entry(&i.bucket, &i.key, false).await?;
        let e = file.ok_or_else(|| s3_error!(NoSuchKey))?;
        precondition(Some(&e), i.if_match.as_ref(), false)?;
        if i.if_none_match
            .as_ref()
            .is_some_and(|cond| cond.is_any() || cond.as_etag() == Some(&etag(&e)))
        {
            return Err(s3_error!(NotModified));
        }
        let (range, status, content_range) = if let Some(want) = i.range {
            let range = want.check(e.size)?;
            if range.is_empty() {
                return Err(s3_error!(InvalidRange));
            }
            let header = format!("bytes {}-{}/{}", range.start, range.end - 1, e.size);
            (range, StatusCode::PARTIAL_CONTENT, Some(header))
        } else {
            (0..e.size, StatusCode::OK, None)
        };
        let len =
            i64::try_from(range.end - range.start).map_err(|_| s3_error!(InvalidObjectState))?;
        let stream = s
            .repo
            .file_stream(&e, range)
            .await
            .map_err(storage)?
            .map_err(std::io::Error::other);
        Ok(S3Response::with_status(
            GetObjectOutput {
                body: Some(StreamingBlob::wrap(SyncStream::new(stream))),
                content_length: Some(len),
                content_range,
                accept_ranges: Some("bytes".into()),
                content_type: Some("application/octet-stream".into()),
                e_tag: Some(etag(&e)),
                last_modified: Some(modified(&s).await?),
                metadata: Some([("pail-commit".into(), s.commit.hex())].into()),
                ..Default::default()
            },
            status,
        ))
    }
    async fn put_object(
        &self,
        r: S3Request<PutObjectInput>,
    ) -> S3Result<S3Response<PutObjectOutput>> {
        let i = r.input;
        let _permit = self
            .uploads
            .acquire()
            .await
            .map_err(|_| s3_error!(ServiceUnavailable))?;
        let (s, old) = self.entry(&i.bucket, &i.key, true).await?;
        if i.if_none_match.as_ref().is_some_and(|c| !c.is_any()) {
            return Err(s3_error!(InvalidArgument));
        }
        precondition(old.as_ref(), i.if_match.as_ref(), i.if_none_match.is_some())?;
        let kind = old.map_or(Kind::File, |e| e.kind);
        if kind == Kind::Symlink {
            return Err(s3_error!(InvalidObjectState));
        }
        let len = i
            .content_length
            .ok_or_else(|| s3_error!(MissingContentLength))?;
        if !(0..=MAX_PUT as i64).contains(&len) {
            return Err(s3_error!(EntityTooLarge));
        }
        let body = i
            .body
            .unwrap_or_else(|| StreamingBlob::from_bytes(Bytes::new()));
        let reader = body
            .map_err(|_: s3s::StdError| std::io::Error::from(std::io::ErrorKind::InvalidData))
            .boxed()
            .into_async_read();
        let writing = s.repo.writing().await.map_err(storage)?;
        // s3s checks the signed payload through EOF. Never move the branch
        // until the entire stream, including the final digest, has succeeded.
        let (file, uploads) = s
            .repo
            .prepare_stream(i.key.clone(), kind, reader)
            .await
            .map_err(|e| {
                if e.downcast_ref::<std::io::Error>()
                    .is_some_and(|io| io.kind() == std::io::ErrorKind::InvalidData)
                {
                    s3_error!(BadDigest)
                } else {
                    storage(e)
                }
            })?;
        if file.size != len as u64 {
            return Err(s3_error!(IncompleteBody));
        }
        let tag = etag(&file);
        let id = self
            .publish(s.commit, i.key, Some(file), uploads, writing)
            .await?;
        let mut res = S3Response::new(PutObjectOutput {
            e_tag: Some(tag),
            ..Default::default()
        });
        res.headers
            .insert("x-pail-commit", id.hex().parse().unwrap());
        Ok(res)
    }
    async fn delete_object(
        &self,
        r: S3Request<DeleteObjectInput>,
    ) -> S3Result<S3Response<DeleteObjectOutput>> {
        let i = r.input;
        let (s, old) = self.entry(&i.bucket, &i.key, true).await?;
        let none = r.headers.get("if-none-match");
        if none.is_some_and(|v| v != "*") {
            return Err(s3_error!(InvalidArgument));
        }
        precondition(old.as_ref(), i.if_match.as_ref(), none.is_some())?;
        let mut res = S3Response::new(DeleteObjectOutput::default());
        if old.is_some() {
            let writing = s.repo.writing().await.map_err(storage)?;
            let id = self
                .publish(s.commit, i.key, None, Vec::new(), writing)
                .await?;
            res.headers
                .insert("x-pail-commit", id.hex().parse().unwrap());
        }
        Ok(res)
    }
    async fn list_objects_v2(
        &self,
        r: S3Request<ListObjectsV2Input>,
    ) -> S3Result<S3Response<ListObjectsV2Output>> {
        let i = r.input;
        let s = self.view(&i.bucket, false).await?;
        let max = i.max_keys.unwrap_or(1000);
        if !(0..=1000).contains(&max)
            || i.encoding_type
                .as_ref()
                .is_some_and(|x| x.as_str() != "url")
        {
            return Err(s3_error!(InvalidArgument));
        }
        let prefix = i.prefix.unwrap_or_default();
        let delim = i.delimiter.unwrap_or_default();
        let entries = s.repo.entries(s.root).await.map_err(storage)?;
        let scope = Hash::of(format!("{}\0{prefix}\0{delim}", s.commit).as_bytes()).hex();
        let offset = match i.continuation_token.as_deref() {
            None => 0,
            Some(t) => t
                .strip_prefix(&scope)
                .and_then(|n| n.parse::<usize>().ok())
                .filter(|n| *n <= entries.len())
                .ok_or_else(|| s3_error!(InvalidToken))?,
        };
        let encode = |name: &str| {
            if i.encoding_type.is_some() {
                url::form_urlencoded::byte_serialize(name.as_bytes())
                    .collect::<String>()
                    .replace('+', "%20")
            } else {
                name.to_owned()
            }
        };
        let mut files = vec![];
        let mut dirs = vec![];
        let mut next = None;
        let mut last = None;
        let when = modified(&s).await?;
        for (idx, e) in entries.iter().enumerate().skip(offset) {
            if max == 0 {
                break;
            }
            let Some(rest) = e.path.strip_prefix(&prefix) else {
                continue;
            };
            if !valid(&e.path) {
                continue;
            }
            let dir = if delim.is_empty() {
                None
            } else {
                rest.split_once(&delim)
                    .map(|(p, _)| format!("{prefix}{p}{delim}"))
            };
            if dir.is_some() && last == dir {
                continue;
            }
            if files.len() + dirs.len() == max as usize {
                next = Some(format!("{scope}{idx}"));
                break;
            }
            if let Some(name) = &dir {
                dirs.push(CommonPrefix {
                    prefix: Some(encode(name)),
                });
                last = dir
            } else {
                files.push(Object {
                    key: Some(encode(&e.path)),
                    size: Some(e.size as i64),
                    e_tag: Some(etag(e)),
                    last_modified: Some(when.clone()),
                    ..Default::default()
                })
            }
        }
        Ok(S3Response::new(ListObjectsV2Output {
            name: Some(i.bucket),
            prefix: Some(encode(&prefix)),
            delimiter: (!delim.is_empty()).then(|| encode(&delim)),
            encoding_type: i.encoding_type,
            key_count: Some((files.len() + dirs.len()) as i32),
            max_keys: Some(max),
            is_truncated: Some(next.is_some()),
            continuation_token: i.continuation_token,
            next_continuation_token: next,
            contents: Some(files),
            common_prefixes: Some(dirs),
            ..Default::default()
        }))
    }
}
