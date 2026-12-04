//! What keeps a bucket whole when names, replies, clocks, caches and stored bytes are not what
//! pail expects: each test is a way the branch, or what it reaches, was lost.

use std::collections::{BTreeMap, HashMap};
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use bytes::Bytes;
use futures::StreamExt;
use futures::stream::BoxStream;
use object_store::memory::InMemory;
use object_store::path::Path;
use object_store::{
    CopyOptions, GetOptions, GetResult, ListResult, MultipartUpload, ObjectMeta, ObjectStore,
    PutMode, PutMultipartOptions, PutOptions, PutPayload, PutResult, Result as StoreResult,
};
use pail::gc::{GcOptions, GcReport, gc_with};
use pail::hash::Hash;
use pail::lease::Lease;
use pail::manifest::{Entry, Kind, Loc, Page, encode_page};
use pail::repo::{
    CommitFields, CommitOptions, CommitRequest, ConflictError, Delta, FileInput, Repo,
};
use pail::store::Store;

fn bucket() -> (tempfile::TempDir, String) {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    (dir, url)
}

fn client(url: &str) -> Repo {
    Repo::with_store(Store::open(url).unwrap(), None)
}

fn fields(msg: &str) -> CommitFields {
    CommitFields {
        author: "T <t@example.com>".into(),
        author_date: "0 +0000".into(),
        committer: "T <t@example.com>".into(),
        committer_date: "0 +0000".into(),
        message: msg.into(),
        meta: BTreeMap::new(),
    }
}

fn req(branch: &str, base: Option<Hash>, delta: Delta, msg: &str) -> CommitRequest {
    let f = fields(msg);
    CommitRequest {
        branch: branch.into(),
        base,
        delta,
        author: f.author,
        author_date: f.author_date,
        committer: f.committer,
        committer_date: f.committer_date,
        message: f.message,
        meta: f.meta,
    }
}

/// Content big enough to live in a pack.
fn big(s: &str) -> String {
    format!("{s} {}", "x".repeat(200))
}

async fn put(repo: &Repo, files: &[(&str, &str)]) -> Delta {
    let inputs: Vec<FileInput> = files
        .iter()
        .map(|(p, c)| FileInput {
            path: p.to_string(),
            kind: Kind::File,
            data: Bytes::from(c.to_string()),
        })
        .collect();
    repo.write_files(&inputs, &HashMap::new())
        .await
        .unwrap()
        .into_iter()
        .map(|e| (e.path.clone(), Some(e)))
        .collect()
}

async fn commit(repo: &Repo, branch: &str, base: Option<Hash>, files: &[(&str, &str)]) -> Hash {
    let d = put(repo, files).await;
    repo.commit(req(branch, base, d, "c")).await.unwrap().commit
}

/// gc with every object past its grace period.
async fn collect(repo: &Repo) -> anyhow::Result<GcReport> {
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)?
        .as_secs() as i64;
    gc_with(
        repo,
        &GcOptions {
            grace_secs: 1,
            dry_run: false,
            wait: Duration::ZERO,
            now: Some(now + 1000),
        },
    )
    .await
}

/// Every file at `branch`'s head and in its history, read back from the store alone.
async fn read_back(store: &Store, branch: &str) -> anyhow::Result<Vec<String>> {
    let repo = Repo::with_store(store.clone(), None);
    let (tip, _) = repo
        .read_ref(branch)
        .await?
        .ok_or_else(|| anyhow::anyhow!("no branch {branch}"))?;
    let mut paths = vec![];
    for (i, (_, c)) in repo.log(tip, usize::MAX).await?.into_iter().enumerate() {
        let entries = repo.entries(c.root).await?;
        repo.read_files(&entries).await?;
        if i == 0 {
            paths = entries.into_iter().map(|e| e.path).collect();
        }
    }
    Ok(paths)
}

// ---------- a bucket that misbehaves ----------

#[derive(Clone, Copy, Debug, PartialEq)]
enum Act {
    Pass,
    /// Do the write, then answer that its condition failed: what a client sees when the
    /// cloud SDK retries a conditional write whose first reply was a 5xx.
    DoneButRefused,
    /// Answer "not found" instead.
    NotFound,
    /// Answer "forbidden" instead.
    Forbidden,
    /// Never answer a put.
    Hang,
}

type Rule = Box<dyn Fn(&str, &str) -> Act + Send + Sync>;

/// An in-memory bucket whose answers `rule(op, key)` picks; ops are `put`, `cas` (a
/// conditional put), `get`, `list`, `delete`.
struct Faulty {
    inner: Arc<InMemory>,
    rule: Rule,
}

impl std::fmt::Debug for Faulty {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Faulty")
    }
}
impl std::fmt::Display for Faulty {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Faulty")
    }
}

fn refused(act: Act, key: &str) -> Option<object_store::Error> {
    let path = key.to_string();
    let source = "a fault".into();
    match act {
        Act::Pass | Act::Hang => None,
        Act::DoneButRefused => Some(object_store::Error::Precondition { path, source }),
        Act::NotFound => Some(object_store::Error::NotFound { path, source }),
        Act::Forbidden => Some(object_store::Error::PermissionDenied { path, source }),
    }
}

#[async_trait]
impl ObjectStore for Faulty {
    async fn put_opts(
        &self,
        at: &Path,
        data: PutPayload,
        opts: PutOptions,
    ) -> StoreResult<PutResult> {
        let act = match opts.mode {
            PutMode::Overwrite => (self.rule)("put", at.as_ref()),
            _ => (self.rule)("cas", at.as_ref()),
        };
        if act == Act::Hang {
            std::future::pending::<()>().await;
        }
        if act == Act::DoneButRefused {
            self.inner.put_opts(at, data, opts).await?;
            return Err(refused(act, at.as_ref()).unwrap());
        }
        match refused(act, at.as_ref()) {
            Some(e) => Err(e),
            None => self.inner.put_opts(at, data, opts).await,
        }
    }
    async fn put_multipart_opts(
        &self,
        at: &Path,
        o: PutMultipartOptions,
    ) -> StoreResult<Box<dyn MultipartUpload>> {
        self.inner.put_multipart_opts(at, o).await
    }
    async fn get_opts(&self, at: &Path, o: GetOptions) -> StoreResult<GetResult> {
        match refused((self.rule)("get", at.as_ref()), at.as_ref()) {
            Some(e) => Err(e),
            None => self.inner.get_opts(at, o).await,
        }
    }
    fn delete_stream(
        &self,
        ps: BoxStream<'static, StoreResult<Path>>,
    ) -> BoxStream<'static, StoreResult<Path>> {
        let inner = self.inner.clone();
        // The rule is asked when the request is made: each delete is a stream of one.
        let act = (self.rule)("delete", "");
        ps.then(move |p| {
            let inner = inner.clone();
            async move {
                let p = p?;
                match refused(act, p.as_ref()) {
                    Some(e) => Err(e),
                    None => {
                        let one = futures::stream::once(async { Ok(p) }).boxed();
                        inner.delete_stream(one).next().await.unwrap()
                    }
                }
            }
        })
        .boxed()
    }
    fn list(&self, p: Option<&Path>) -> BoxStream<'static, StoreResult<ObjectMeta>> {
        let key = p.map(|p| p.to_string()).unwrap_or_default();
        match refused((self.rule)("list", &key), &key) {
            Some(e) => futures::stream::once(async { Err(e) }).boxed(),
            None => self.inner.list(p),
        }
    }
    async fn list_with_delimiter(&self, p: Option<&Path>) -> StoreResult<ListResult> {
        self.inner.list_with_delimiter(p).await
    }
    async fn copy_opts(&self, a: &Path, b: &Path, o: CopyOptions) -> StoreResult<()> {
        self.inner.copy_opts(a, b, o).await
    }
}

fn faulty(
    inner: &Arc<InMemory>,
    rule: impl Fn(&str, &str) -> Act + Send + Sync + 'static,
) -> Store {
    Store::from_object_store(
        "memory://faulty",
        Arc::new(Faulty {
            inner: inner.clone(),
            rule: Box::new(rule),
        }),
    )
}

// ---------- names ----------

/// Give `from` another name, as an older pail could have made it.
async fn rename(repo: &Repo, from: &str, to: &str) {
    let b = repo.store.get(from).await.unwrap();
    repo.store.put(to, b).await.unwrap();
    repo.store.delete(from).await.unwrap();
}

/// gc marks from every branch, whatever a valid branch name looks like. A name with `.tmp` in
/// it was taken for a temporary file, and one that starts with `refs/` lost that part, so
/// neither was a root: gc deleted their commits and files.
#[tokio::test]
async fn gc_keeps_branches_with_awkward_names() {
    for name in [
        "site.tmpl",
        "fix.tmp",
        "fix.tmp12",
        "fix.tmp12-x1",
        "refs/topic",
        "refs/refs/x",
        "a.tmp/b",
    ] {
        let (_d, url) = bucket();
        let repo = client(&url);
        commit(&repo, "main", None, &[("seed", &big("seed"))]).await;
        let c = commit(&repo, "plain", None, &[("mine", &big(name))]).await;
        rename(&repo, "refs/plain", &format!("refs/{name}")).await;
        let listed: Vec<String> = repo
            .list_refs()
            .await
            .unwrap()
            .into_iter()
            .map(|r| r.0)
            .collect();
        assert!(listed.contains(&name.to_string()), "{name}: {listed:?}");
        collect(&client(&url)).await.unwrap();
        read_back(&repo.store, name)
            .await
            .unwrap_or_else(|e| panic!("{name} was collected: {e:#}"));
        commit(&repo, name, Some(c), &[("more", "m")]).await;
    }
}

/// So are drafts, whatever their id.
#[tokio::test]
async fn gc_keeps_drafts_with_awkward_names() {
    let (_d, url) = bucket();
    let repo = client(&url);
    commit(&repo, "main", None, &[("seed", "s")]).await;
    let draft = pail::draft::Draft::new(&repo, "main", "page").unwrap();
    let data = big("unpublished");
    draft
        .edit(vec![pail::draft::file("a", data.clone())], vec![])
        .await
        .unwrap();
    rename(&repo, "drafts/main/page", "drafts/main/page.tmpl").await;
    collect(&client(&url)).await.unwrap();
    let reader = client(&url);
    let draft = pail::draft::Draft::new(&reader, "main", "page.tmpl").unwrap();
    let doc = draft.load().await.unwrap().unwrap().0;
    let got = draft.read_file(&doc, "a").await.unwrap().unwrap();
    assert_eq!(got, data.as_bytes());
    let more = vec![pail::draft::file("b", "b")];
    draft.edit(more, vec![]).await.expect("it can be edited");
}

/// No new branch or draft gets a name that the gc of an older pail does not see.
#[tokio::test]
async fn names_older_versions_collect_are_not_given() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c = commit(&repo, "main", None, &[("a", "a")]).await;
    for name in ["site.tmpl", "a.tmp/b", "refs/topic"] {
        repo.create_branch(name, c).await.expect_err(name);
        let d = put(&repo, &[("a", "a")]).await;
        repo.commit(req(name, None, d, "a")).await.expect_err(name);
        assert!(repo.read_ref(name).await.unwrap().is_none());
    }
    let draft = pail::draft::Draft::new(&repo, "main", "a.tmpl").unwrap();
    let files = vec![pail::draft::file("b", "b")];
    draft.edit(files, vec![]).await.expect_err("a.tmpl");
}

/// What a writer that died half-way through a `file://` ref write leaves is not a branch.
#[tokio::test]
async fn leftover_temporary_files_are_not_branches() {
    let (d, url) = bucket();
    let repo = client(&url);
    commit(&repo, "main", None, &[("a", "a")]).await;
    let refs = d.path().join("bucket/refs");
    for left in ["main.tmp41", "main.tmp41-k2j9", "main#0"] {
        std::fs::write(refs.join(left), "{\"comm").unwrap();
    }
    let names: Vec<String> = repo
        .list_refs()
        .await
        .unwrap()
        .into_iter()
        .map(|r| r.0)
        .collect();
    assert_eq!(names, ["main"]);
    collect(&repo).await.unwrap();
}

/// The same objects through a store URL written another way (`a//b`, escapes): listed keys are
/// still relative to it. They came back with the wrong number of characters cut off, so a
/// writer using such a URL did not see gc's lease, and no branch was listed.
#[tokio::test]
async fn listed_keys_do_not_depend_on_how_the_url_is_written() {
    let emulator = pail::gcs_emulator::GcsEmulator::start("127.0.0.1:0").unwrap();
    for url in ["gs://b/x//y", "gs://b/my%20repo", "gs://b/r%C3%A9po/"] {
        let store = Store::open_with_gcs_base(url, None, Some(emulator.url())).unwrap();
        let repo = Repo::with_store(store.clone(), None);
        commit(&repo, "main", None, &[("a", "a")]).await;
        let refs = store.list("refs/").await.unwrap();
        assert_eq!(refs[0].0, "refs/main", "{url}");
        let gc = Lease::exclusive(&store, Duration::ZERO).await.unwrap();
        assert!(
            Lease::shared(&store, Duration::ZERO).await.is_err(),
            "{url}: a writer ran under gc"
        );
        gc.release().await.unwrap();
    }
}

// ---------- gc's reads ----------

/// A rewrite record keeps what it names. One that gc cannot read stops it: skipping it
/// deleted the old history that `rebase --undo` goes back to.
#[tokio::test]
async fn gc_stops_at_a_rewrite_record_it_cannot_read() {
    let (d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    let c1 = commit(&repo, "main", Some(c0), &[("b", &big("b"))]).await;
    repo.force_ref("main", c0, "T <t@example.com>")
        .await
        .unwrap();
    let key = repo.store.list("reflog/").await.unwrap().remove(0).0;
    let file = d.path().join("bucket").join(&key);
    let good = std::fs::read(&file).unwrap();
    let mut newer: serde_json::Value = serde_json::from_slice(&good).unwrap();
    newer.as_object_mut().unwrap().remove("old");
    for bad in [&good[..good.len() / 2], newer.to_string().as_bytes()] {
        std::fs::write(&file, bad).unwrap();
        let err = collect(&client(&url)).await.expect_err("gc went on");
        let record = key.strip_prefix("reflog/").unwrap();
        assert!(format!("{err:#}").contains(record), "{err:#}");
        assert!(client(&url).commit_obj(&c1).await.is_ok());
    }
    std::fs::write(&file, &good).unwrap();
    collect(&client(&url)).await.unwrap();
    assert!(client(&url).commit_obj(&c1).await.is_ok());
}

/// gc deletes the objects it knows how to mark, and nothing else that lives beside them.
#[tokio::test]
async fn gc_leaves_objects_it_does_not_know() {
    let (_d, url) = bucket();
    let repo = client(&url);
    commit(&repo, "main", None, &[("a", &big("a"))]).await;
    let junk = Hash::of(b"junk").hex();
    let foreign = [
        format!("packs/{junk}.idx"),
        format!("packs/{junk}"),
        format!("commits/{junk}.sig"),
        "pages/README".to_string(),
        "chunks/v2/abc".to_string(),
    ];
    for k in &foreign {
        repo.store.put(k, Bytes::from_static(b"?")).await.unwrap();
    }
    let garbage = format!("chunks/{junk}");
    repo.store
        .put(&garbage, Bytes::from_static(b"?"))
        .await
        .unwrap();
    let report = collect(&repo).await.unwrap();
    assert_eq!(report.deleted, [garbage]);
}

/// A store that answers a listing with "not found" (a proxy or a gateway route that is down
/// for a moment, a bucket name that is wrong) has not said that there are no branches.
#[tokio::test]
async fn a_listing_not_found_is_not_an_empty_one() {
    let mem = Arc::new(InMemory::new());
    let good = faulty(&mem, |_, _| Act::Pass);
    let repo = Repo::with_store(good.clone(), None);
    commit(&repo, "main", None, &[("a", &big("a"))]).await;
    let flaky = faulty(&mem, |op, key| {
        if op == "list" && key == "refs" {
            Act::NotFound
        } else {
            Act::Pass
        }
    });
    let r = collect(&Repo::with_store(flaky, None)).await;
    read_back(&good, "main").await.expect("main was collected");
    r.expect_err("gc took a failed listing for an empty one");
}

/// A delete that failed is reported: gc said it had deleted objects that are still there, and
/// `pail branch -d` a branch.
#[tokio::test]
async fn a_failed_local_delete_is_an_error() {
    use std::os::unix::fs::PermissionsExt;
    let (d, url) = bucket();
    let repo = client(&url);
    commit(&repo, "main", None, &[("a", "a")]).await;
    let refs = d.path().join("bucket/refs");
    let mode = |m| std::fs::set_permissions(&refs, std::fs::Permissions::from_mode(m)).unwrap();
    mode(0o555);
    let root = std::fs::write(refs.join("probe"), "").is_ok();
    let r = repo.delete_branch("main").await;
    mode(0o755);
    if !root {
        r.expect_err("nothing was deleted");
    }
    repo.delete_branch("main").await.unwrap();
    repo.delete_branch("main").await.expect("gone is gone");
}

// ---------- leases and clocks ----------

/// A clock whose wall time is off, and whose monotonic time a test can move.
struct TestClock {
    wall_off: i64,
    passed: AtomicI64,
}

impl TestClock {
    fn new(wall_off: i64) -> Arc<TestClock> {
        Arc::new(TestClock {
            wall_off,
            passed: AtomicI64::new(0),
        })
    }
}

impl pail::clock::Clock for TestClock {
    fn instant(&self) -> Duration {
        Duration::from_secs(self.passed.load(Ordering::SeqCst) as u64)
    }
    fn unix_secs(&self) -> i64 {
        pail::clock::system().unix_secs() + self.wall_off + self.passed.load(Ordering::SeqCst)
    }
    fn sleep(&self, _: Duration) -> std::pin::Pin<Box<dyn Future<Output = ()> + Send>> {
        Box::pin(std::future::pending())
    }
}

/// A client whose clock runs an hour ahead of the store's still sees the leases others hold:
/// their age is measured against the store's own time. Judged by the local clock, every
/// lease was long dead, so gc deleted under writers and writers wrote under gc.
#[tokio::test]
async fn a_clock_that_is_ahead_does_not_expire_live_leases() {
    let (_d, url) = bucket();
    let right = Store::open(&url).unwrap();
    let ahead = Store::open(&url).unwrap().with_clock(TestClock::new(3600));
    let writer = Lease::shared(&right, Duration::ZERO).await.unwrap();
    assert!(
        Lease::exclusive(&ahead, Duration::ZERO).await.is_err(),
        "gc ran under a writer"
    );
    writer.release().await.unwrap();
    let gc = Lease::exclusive(&right, Duration::ZERO).await.unwrap();
    assert!(
        Lease::shared(&ahead, Duration::ZERO).await.is_err(),
        "a writer ran under gc"
    );
    gc.release().await.unwrap();
}

/// A writer that may not delete its lease is still kept out by gc's. The refused delete was
/// taken for a store that has no leases at all, so the writer went ahead under gc.
#[tokio::test]
async fn a_refused_lease_delete_does_not_let_a_writer_past_gc() {
    let mem = Arc::new(InMemory::new());
    let good = faulty(&mem, |_, _| Act::Pass);
    let repo = Repo::with_store(good.clone(), None);
    let c = commit(&repo, "main", None, &[("a", "a")]).await;
    let gc = Lease::exclusive(&good, Duration::ZERO).await.unwrap();
    let no_delete = faulty(&mem, |op, _| match op {
        "delete" => Act::Forbidden,
        _ => Act::Pass,
    });
    let mut writer = Repo::with_store(no_delete, None);
    writer.lease_wait = Duration::ZERO;
    writer
        .create_branch("b", c)
        .await
        .expect_err("wrote under gc");
    gc.release().await.unwrap();
}

/// An operation that is dropped half-way (a timeout around it, a cancelled request) lets go of
/// its lease. It stayed counted, so the process held and refreshed the lease for as long as
/// it lived, and gc could never run.
#[tokio::test]
async fn a_cancelled_write_lets_go_of_its_lease() {
    let mem = Arc::new(InMemory::new());
    let good = faulty(&mem, |_, _| Act::Pass);
    let repo = Repo::with_store(good.clone(), None);
    let c = commit(&repo, "main", None, &[("a", "a")]).await;
    commit(&repo, "main", Some(c), &[("b", "b")]).await;
    let repo = Repo::with_store(
        faulty(&mem, |op, key| match op {
            "cas" if key.starts_with("reflog/") => Act::Hang,
            _ => Act::Pass,
        }),
        None,
    );
    let rewrite = repo.force_ref("main", c, "T <t@example.com>");
    tokio::time::timeout(Duration::from_millis(100), rewrite)
        .await
        .expect_err("it hangs");
    for _ in 0..200 {
        if repo.lease_probe().is_none() && good.list("locks/").await.unwrap().is_empty() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("the lease is still held");
}

/// A draft edit that stalled past its lease does not write the draft: gc may have deleted what
/// it uploaded (or found already there) since.
#[tokio::test]
async fn a_stale_edit_does_not_write_the_draft() {
    let (_d, url) = bucket();
    let clock = TestClock::new(0);
    let repo = Repo::with_store(Store::open(&url).unwrap().with_clock(clock.clone()), None);
    commit(&repo, "main", None, &[("a", "a")]).await;
    let draft = pail::draft::Draft::new(&repo, "main", "d").unwrap();
    let files = vec![pail::draft::file("b", big("b"))];
    let mut edit = pail::draft::Edit::new(draft.clone(), files, vec![]).unwrap();
    edit.lease().await.unwrap();
    edit.upload().await.unwrap();
    edit.read().await.unwrap();
    clock.passed.fetch_add(3600, Ordering::SeqCst);
    collect(&client(&url)).await.ok();
    edit.write()
        .await
        .expect_err("a stale edit wrote the draft");
    assert!(draft.load().await.unwrap().is_none());
}

// ---------- replies ----------

/// Refuses the first swap of `refs/main` made while armed, though it was done.
fn refusing_once(mem: &Arc<InMemory>) -> (Store, Arc<AtomicBool>) {
    let armed = Arc::new(AtomicBool::new(false));
    let a = armed.clone();
    let store = faulty(mem, move |op, key| {
        if op == "cas" && key == "refs/main" && a.swap(false, Ordering::SeqCst) {
            Act::DoneButRefused
        } else {
            Act::Pass
        }
    });
    (store, armed)
}

/// The cloud SDK retries a conditional write that got a 5xx. If the first try was done, the
/// second finds the condition false: the swap that landed is reported lost. The commit is on
/// the branch, so its writer is told so, not that it conflicts (with itself).
#[tokio::test]
async fn a_swap_reported_lost_after_it_landed_is_published() {
    for direct in [true, false] {
        let mem = Arc::new(InMemory::new());
        let (store, armed) = refusing_once(&mem);
        let repo = Repo::with_store(store.clone(), None);
        let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
        let d = put(&repo, &[("a", "b")]).await;
        armed.store(true, Ordering::SeqCst);
        let out = repo
            .commit_opts(
                req("main", Some(c0), d, "b"),
                CommitOptions {
                    exact_base: direct,
                    ..Default::default()
                },
            )
            .await
            .expect("it is on the branch");
        let head = repo.read_ref("main").await.unwrap().unwrap().0;
        assert_eq!(out.commit, head);
        assert_eq!(repo.commit_obj(&head).await.unwrap().parent, Some(c0));
    }
}

/// The same for the commit that creates the branch.
#[tokio::test]
async fn a_create_reported_lost_after_it_landed_is_published() {
    let mem = Arc::new(InMemory::new());
    let (store, armed) = refusing_once(&mem);
    let repo = Repo::with_store(store, None);
    armed.store(true, Ordering::SeqCst);
    let d = put(&repo, &[("a", "a")]).await;
    let out = repo.commit(req("main", None, d, "a")).await.unwrap();
    assert_eq!(out.commit, repo.read_ref("main").await.unwrap().unwrap().0);
}

/// The same for a rewrite. One that moved the branch forward was carried onto itself: its own
/// commits landed twice.
#[tokio::test]
async fn a_rewrite_reported_lost_after_it_landed_is_done() {
    for forward in [false, true] {
        let mem = Arc::new(InMemory::new());
        let (store, armed) = refusing_once(&mem);
        let repo = Repo::with_store(store, None);
        let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
        let c1 = commit(&repo, "main", Some(c0), &[("b", "b")]).await;
        let to = if forward {
            let d = put(&repo, &[("c", "c")]).await;
            repo.write_commit(Some(c1), &d, &fields("c"))
                .await
                .unwrap()
                .commit
        } else {
            c0
        };
        armed.store(true, Ordering::SeqCst);
        repo.force_ref("main", to, "T <t@example.com>")
            .await
            .unwrap_or_else(|e| panic!("forward {forward}: {e:#}"));
        let (now, _) = repo.read_ref_value("main").await.unwrap().unwrap();
        assert_eq!(
            (now.commit, now.lineage.epoch),
            (to, 1),
            "forward {forward}"
        );
    }
}

/// S3 answers 409 to a create that met another in flight, and says to try again: the object
/// may not be there. Taking it for "already stored" let a commit name a missing object.
#[tokio::test(flavor = "multi_thread")]
async fn a_create_that_met_another_is_tried_again() {
    let server = tiny_http::Server::http("127.0.0.1:0").unwrap();
    let addr = server.server_addr().to_ip().unwrap();
    let stored: Arc<Mutex<Vec<String>>> = Arc::default();
    let log = stored.clone();
    std::thread::spawn(move || {
        let mut n = 0;
        for r in server.incoming_requests() {
            n += 1;
            let (code, body) = if n % 2 == 1 {
                (
                    409,
                    "<Error><Code>ConditionalRequestConflict</Code></Error>",
                )
            } else {
                log.lock().unwrap().push(r.url().to_string());
                (200, "")
            };
            let etag = tiny_http::Header::from_bytes("ETag", "\"1\"").unwrap();
            let _ = r.respond(
                tiny_http::Response::from_string(body)
                    .with_status_code(code)
                    .with_header(etag),
            );
        }
    });
    let s3 = object_store::aws::AmazonS3Builder::new()
        .with_endpoint(format!("http://{addr}"))
        .with_allow_http(true)
        .with_bucket_name("b")
        .with_region("us-east-1")
        .with_access_key_id("x")
        .with_secret_access_key("x")
        .build()
        .unwrap();
    let store = Store::from_object_store("s3://b", Arc::new(s3));
    store
        .put_new("pages/p", Bytes::from_static(b"page"))
        .await
        .unwrap();
    assert_eq!(stored.lock().unwrap().len(), 1, "the page was not stored");
    let made = store.cas("refs/b", Bytes::from_static(b"{}"), None).await;
    assert!(
        matches!(made, Ok(pail::store::Cas::Ok(_))),
        "a 409 is not another writer's branch"
    );
}

/// A client that dies while it sends an object to `pail serve` stores nothing. The part that
/// arrived was stored under the whole object's name, where no later upload replaces it.
#[tokio::test]
async fn the_proxy_does_not_store_part_of_an_upload() {
    use std::io::{Read, Write};
    let (d, root) = bucket();
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let addr = format!("127.0.0.1:{port}");
    let a = addr.clone();
    // Not on the test's runtime, which would wait for it to end.
    std::thread::spawn(move || {
        let rt = tokio::runtime::Runtime::new().unwrap();
        rt.block_on(pail::serve::serve(&root, &a, None, true))
    });
    let connect = || loop {
        match std::net::TcpStream::connect(&addr) {
            Ok(s) => break s,
            Err(_) => std::thread::sleep(Duration::from_millis(20)),
        }
    };
    let data = vec![b'p'; 5000];
    let key = format!("packs/{}.pack", Hash::of(&data).hex());
    let send = |part: &[u8], declared: usize, key: &str| {
        let mut s = connect();
        write!(
            s,
            "PUT /r/_o/{key} HTTP/1.1\r\nHost: x\r\nIf-None-Match: *\r\nContent-Length: {declared}\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
        s.write_all(part).unwrap();
        s.shutdown(std::net::Shutdown::Write).unwrap();
        let mut reply = String::new();
        let _ = s.read_to_string(&mut reply);
        reply
    };
    let file = d.path().join("bucket/r").join(&key);
    let reply = send(&data[..1000], data.len(), &key);
    assert!(!file.exists(), "stored part of it: {reply}");
    // Nor bytes that are not what the name says.
    let reply = send(&data[..1000], 1000, &key);
    assert!(!file.exists(), "stored other bytes: {reply}");
    let reply = send(&data, data.len(), &key);
    assert!(reply.starts_with("HTTP/1.1 200"), "{reply}");
    assert_eq!(std::fs::read(&file).unwrap(), data);
}

// ---------- local copies ----------

/// A damaged local copy (a full disk, a crash) is read again from the store and replaced.
#[tokio::test]
async fn damaged_local_copies_are_fetched_again() {
    let (d, url) = bucket();
    let local = d.path().join("local");
    let open = || Repo::with_local(Store::open(&url).unwrap(), &local);
    let repo = open();
    let c = commit(&repo, "main", None, &[("a", &big("a"))]).await;
    let root = repo.commit_obj(&c).await.unwrap().root;
    let entries = repo.entries(root).await.unwrap();
    repo.read_files(&entries).await.unwrap();
    let cached = |kind: &str, h: &Hash| local.join(kind).join(&h.hex()[..2]).join(h.hex());
    let copies = [
        cached("objects/commits", &c),
        cached("objects/pages", &root),
        cached("blobs", &entries[0].hash),
    ];
    for damage in [&b""[..], b"{}"] {
        for p in &copies {
            assert!(p.exists(), "{}", p.display());
            std::fs::remove_file(p).unwrap();
            std::fs::write(p, damage).unwrap();
        }
        let repo = open();
        let got = repo.commit_obj(&c).await.expect("the commit").root;
        let entries = repo.entries(got).await.expect("the page");
        let data = repo.read_files(&entries).await.expect("the file");
        assert_eq!(data[0], big("a").as_bytes());
        for p in &copies {
            assert_ne!(std::fs::read(p).unwrap(), damage, "{}", p.display());
        }
    }
}

/// Bytes from the store that are not the object named are not kept as its local copy.
#[tokio::test]
async fn bad_bytes_from_the_store_are_not_cached() {
    let (d, url) = bucket();
    let c = commit(&client(&url), "main", None, &[("a", "a")]).await;
    let object = d.path().join("bucket/commits").join(c.hex());
    let good = std::fs::read(&object).unwrap();
    std::fs::write(&object, &good[..good.len() / 2]).unwrap();
    let local = d.path().join("local");
    let open = || Repo::with_local(Store::open(&url).unwrap(), &local);
    assert!(open().commit_obj(&c).await.is_err());
    std::fs::write(&object, &good).unwrap();
    open()
        .commit_obj(&c)
        .await
        .expect("the store is whole again");
}

// ---------- trees ----------

/// One writer adds a file `a`, another `a/b`: no path in common, but no tree has both, and no
/// checkout of one that does succeeds. The second is a conflict, however it arrives.
#[tokio::test]
async fn a_file_and_a_directory_of_one_name_conflict() {
    for (first, second) in [("a", "a/b/c"), ("a/b/c", "a"), ("a/b", "a/b/c/d")] {
        let (_d, url) = bucket();
        let repo = client(&url);
        let c0 = commit(&repo, "main", None, &[("seed", "s"), ("a-z", "near")]).await;
        // Replayed on a moved head.
        commit(&repo, "main", Some(c0), &[(first, "1")]).await;
        let d = put(&repo, &[(second, "2")]).await;
        let err = repo
            .commit(req("main", Some(c0), d.clone(), "2"))
            .await
            .expect_err("both landed");
        assert!(err.downcast_ref::<ConflictError>().is_some(), "{err:#}");
        // Landed from a branch.
        repo.create_branch("topic", c0).await.unwrap();
        repo.commit(req("topic", Some(c0), d, "2")).await.unwrap();
        let err = repo
            .land_stack("topic", "main", "T <t@example.com>", "0 +0000")
            .await
            .expect_err("both landed");
        assert!(err.downcast_ref::<ConflictError>().is_some(), "{err:#}");
        // Rebased.
        let tip = repo.read_ref("topic").await.unwrap().unwrap().0;
        let onto = repo.read_ref("main").await.unwrap().unwrap().0;
        let plan = pail::rebase::default_plan(&repo, "topic", tip, c0, onto)
            .await
            .unwrap();
        let err = pail::rebase::build(&repo, &plan, "T <t@example.com>", "0 +0000")
            .await
            .err()
            .expect("both applied");
        assert!(err.downcast_ref::<ConflictError>().is_some(), "{err:#}");
        assert_eq!(read_back(&repo.store, "main").await.unwrap().len(), 3);
    }
}

/// Turning a file into a directory and back is an ordinary change, and a name that merely
/// starts like another is no collision.
#[tokio::test]
async fn a_file_may_become_a_directory() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let mut files: Vec<(String, &str)> = (0..1500).map(|i| (format!("d/{i:04}"), "x")).collect();
    files.push(("a".into(), "file"));
    files.push(("a.txt".into(), "file"));
    let files: Vec<(&str, &str)> = files.iter().map(|(p, c)| (p.as_str(), *c)).collect();
    let c0 = commit(&repo, "main", None, &files).await;
    let mut d = put(&repo, &[("a/b", "1"), ("a/c", "2"), ("d/0700x", "3")]).await;
    let alone = repo.commit(req("main", Some(c0), d.clone(), "no")).await;
    alone.expect_err("a and a/b in one tree");
    d.insert("a".into(), None);
    let c1 = repo.commit(req("main", Some(c0), d, "dir")).await.unwrap();
    let mut d = put(&repo, &[("a", "again")]).await;
    let alone = repo
        .commit(req("main", Some(c1.commit), d.clone(), "no"))
        .await;
    alone.expect_err("a and a/b in one tree");
    d.insert("a/b".into(), None);
    d.insert("a/c".into(), None);
    repo.commit(req("main", Some(c1.commit), d, "file"))
        .await
        .unwrap();
    assert_eq!(read_back(&repo.store, "main").await.unwrap().len(), 1503);
}

/// A tree from before paths were checked can be read, changed and rid of its bad ones, and
/// the commits that made it can be rewritten.
#[tokio::test]
async fn a_bad_path_that_is_there_can_be_dealt_with() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    let bad = "b/.git/config";
    let d = put(&repo, &[(bad, "x")]).await;
    let old = repo
        .write_commit(Some(c0), &d, &fields("old"))
        .await
        .unwrap()
        .commit;
    repo.create_branch("old", old).await.unwrap();
    let c = commit(&repo, "old", Some(old), &[("c", "c")]).await;
    read_back(&repo.store, "old").await.unwrap();
    // Made again on another parent.
    let onto = commit(&repo, "main", Some(c0), &[("m", "m")]).await;
    let plan = pail::rebase::default_plan(&repo, "old", c, c0, onto)
        .await
        .unwrap();
    pail::rebase::build(&repo, &plan, "T <t@example.com>", "0 +0000")
        .await
        .unwrap();
    // Changed, and deleted.
    let c = commit(&repo, "old", Some(c), &[(bad, "y")]).await;
    let d = Delta::from([(bad.to_string(), None)]);
    repo.commit(req("old", Some(c), d, "rid of it"))
        .await
        .unwrap();
    // It is not to be added again.
    let (now, _) = repo.read_ref("old").await.unwrap().unwrap();
    let d = put(&repo, &[(bad, "x")]).await;
    let r = repo.commit(req("old", Some(now), d, "again")).await;
    r.expect_err("added again");
}

/// Paths no working copy can hold, or that would write outside it or into `.pail/`, are never
/// stored.
#[tokio::test]
async fn paths_that_cannot_be_checked_out_are_refused() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    for bad in [
        "",
        "/etc/x",
        "../x",
        "b/../../x",
        "b//c",
        "b/",
        "./b",
        "b/.",
        "b\0c",
        ".pail",
        ".pail/hooks/pre-commit",
        "b/.pail/x",
        ".git/config",
        "b/.GIT/hooks/x",
        ".Pail/x",
    ] {
        let d = put(&repo, &[(bad, "x")]).await;
        let r = repo.commit(req("main", Some(c0), d, "bad")).await;
        assert!(r.is_err(), "{bad:?} was committed");
    }
    // An entry under another key than its path, and one with nowhere to read it from.
    let e = put(&repo, &[("z", "x")])
        .await
        .remove("z")
        .unwrap()
        .unwrap();
    let mut lost = e.clone();
    lost.loc = Loc::Unresolved;
    for (key, e) in [("y", e), ("z", lost)] {
        let d = Delta::from([(key.to_string(), Some(e))]);
        let r = repo.commit(req("main", Some(c0), d, "bad")).await;
        assert!(r.is_err(), "{key} was committed");
    }
    // One writer's bad intent is not landed, and does not fail the others.
    let d = put(&repo, &[("../../x", "x")]).await;
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let id = format!("{nanos:020}-deadbeef");
    let puts = encode_page(&Page::Leaf(d.into_values().flatten().collect()));
    let intent = serde_json::json!({
        "id": id, "base": c0, "puts": hex::encode(puts), "deletes": [],
        "fields": {"author": "D", "author_date": "0 +0000", "committer": "D",
            "committer_date": "0 +0000", "message": "bad", "meta": {}},
    });
    repo.store
        .put(
            &format!("intents/main/{id}.json"),
            Bytes::from(intent.to_string()),
        )
        .await
        .unwrap();
    commit(&repo, "main", Some(c0), &[("b", "b")]).await;
    assert_eq!(read_back(&repo.store, "main").await.unwrap(), ["a", "b"]);
}

// ---------- what a ref may point at ----------

/// A branch is not created on a commit that gc has collected: its branch was deleted while a
/// working copy, or this client's memory, still had it.
#[tokio::test]
async fn no_branch_is_made_on_a_collected_commit() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    repo.create_branch("topic", c0).await.unwrap();
    let c1 = commit(&repo, "topic", Some(c0), &[("b", &big("b"))]).await;
    repo.delete_branch("topic").await.unwrap();
    collect(&client(&url)).await.unwrap();
    repo.create_branch("again", c1)
        .await
        .expect_err("made on a missing commit");
    collect(&client(&url)).await.expect("gc still runs");
}

/// Nor is a branch rewritten onto one: an interactive rebase onto a branch that was deleted,
/// and collected, while the editor was open.
#[tokio::test]
async fn no_branch_is_rewritten_onto_a_collected_commit() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    for b in ["upstream", "topic"] {
        repo.create_branch(b, c0).await.unwrap();
    }
    commit(&repo, "upstream", Some(c0), &[("u0", &big("u0"))]).await;
    let up = repo.read_ref("upstream").await.unwrap().unwrap().0;
    let up = commit(&repo, "upstream", Some(up), &[("u", &big("u"))]).await;
    let tip = commit(&repo, "topic", Some(c0), &[("t", &big("t"))]).await;
    let plan = pail::rebase::default_plan(&repo, "topic", tip, c0, up)
        .await
        .unwrap();
    let built = pail::rebase::build(&repo, &plan, "T <t@example.com>", "0 +0000")
        .await
        .unwrap();
    repo.delete_branch("upstream").await.unwrap();
    collect(&client(&url)).await.unwrap();

    let writing = repo.writing().await.unwrap();
    pail::rebase::store(&repo, &built).await.unwrap();
    let rewritten = repo
        .rewrite_ref(
            pail::repo::RewriteRequest {
                branch: "topic".into(),
                expected: tip,
                new: built.tip,
                op: "rebase".into(),
                committer: "T <t@example.com>".into(),
                date: "0 +0000".into(),
                map: built.map.clone(),
                since: None,
            },
            None,
        )
        .await;
    writing.done().await.unwrap();
    rewritten.expect_err("topic was moved onto missing commits");
    read_back(&repo.store, "topic").await.unwrap();
    // And what was there stays usable.
    let d = put(&repo, &[("t2", "t")]).await;
    repo.commit(req("topic", Some(tip), d, "t2")).await.unwrap();
    collect(&client(&url)).await.expect("gc still runs");
}

// ---------- decoders ----------

fn entry(path: &str, loc: Loc) -> Entry {
    Entry {
        path: path.into(),
        kind: Kind::File,
        size: 1,
        hash: Hash::of(b"x"),
        loc,
    }
}

/// Stored bytes decide nothing about how much is allocated, and what they get wrong is an
/// error: not a panic, not a default.
#[test]
fn hostile_bytes_are_errors() {
    use pail::enc::Writer;
    use pail::manifest::{Child, decode_page};
    // A page that claims 2^60 entries, and one that claims as many children.
    for level in [0u8, 1] {
        let mut w = Writer::default();
        w.buf.extend_from_slice(b"PG");
        w.u8(1);
        w.u8(level);
        if level == 0 {
            w.varint(0);
        }
        w.varint(1 << 60);
        assert!(decode_page(&w.buf).is_err());
    }
    // A blob that claims to be huge.
    let blob = pail::pack::encode_blob(&[7u8; 10_000]);
    assert_eq!(blob[0], 1, "compressed");
    assert_eq!(
        pail::pack::decode_blob(&blob, 10_000).unwrap(),
        [7u8; 10_000]
    );
    for size in [u64::MAX, 1 << 50, 9_999] {
        if let Ok(b) = pail::pack::decode_blob(&blob, size) {
            assert_eq!(b, [7u8; 10_000]);
        }
    }
    // Entries out of order or twice: a search would miss a file that is there.
    let refused = |page: Page| {
        let built = pail::manifest::build_page(page);
        assert!(pail::manifest::decode_stored_page(&built.hash, &built.data).is_err());
    };
    let inline = || Loc::Inline(b"x".to_vec());
    for paths in [["b", "a"], ["a", "a"]] {
        let es = paths.iter().map(|p| entry(p, inline())).collect();
        refused(Page::Leaf(es));
        let children = paths
            .iter()
            .map(|p| Child {
                key: p.to_string(),
                hash: Hash::of(b"c"),
                files: 1,
                bytes: 1,
            })
            .collect();
        refused(Page::Node { level: 1, children });
    }
    // A range that wraps around.
    let wraps = Loc::Pack {
        pack: Hash::of(b"p"),
        off: u64::MAX,
        len: 2,
    };
    assert!(decode_page(&encode_page(&Page::Leaf(vec![entry("a", wraps)]))).is_err());
}

/// A change list whose inline bytes do not decode is not a change list of empty files: what
/// lands a commit again takes its tree instead.
#[tokio::test]
async fn bad_inline_bytes_in_a_change_list_are_not_empty_files() {
    let (_d, url) = bucket();
    let repo = client(&url);
    let c0 = commit(&repo, "main", None, &[("a", "a")]).await;
    let c1 = commit(&repo, "main", Some(c0), &[("b", "hello")]).await;
    let good = repo.store.get(&format!("commits/{}", c1.hex())).await;
    let text = String::from_utf8(good.unwrap().to_vec()).unwrap();
    let hex = hex::encode("hello");
    assert!(text.contains(&hex));
    let bad = Bytes::from(text.replace(&hex, "zz"));
    let h = Hash::of(&bad);
    repo.store
        .put_new(&format!("commits/{}", h.hex()), bad)
        .await
        .unwrap();
    let delta = repo.delta_of(&h).await.unwrap();
    let e = delta["b"].clone().unwrap();
    assert_eq!(e.loc, Loc::Inline(b"hello".to_vec()));
}
