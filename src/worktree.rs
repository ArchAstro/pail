//! A checked-out working copy: `.pail/` state, the Git-style stage, and the stat cache.
//! Its repository (store, caches, indexes; see `local`) is `.pail/` itself, or for a linked
//! working copy the one `.pail/repo` names.
//!
//! ```text
//! .pail/HEAD.json       {"branch": "...", "base": "<commit>", "epoch": n, "rewrite": "<id>"}
//! .pail/stage.json      staged delta only: path → put|del (size O(changes), not O(repo))
//! .pail/pending/<hash>  staged file contents, snapshotted at `add` time
//! .pail/statcache.bin   path → (mtime, size, inode, hash) — a cache, safe to delete
//! .pail/repo            linked working copies: path of the shared repository
//! .pail/lock            held (flock) by the command that is changing any of this or the files
//! .pail/ORIG_HEAD       the base before the last switch, sync or replayed commit
//! .pail/COMMIT_EDITMSG  the message of the last commit, as handed to commit-msg
//! ```

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::Ordering::Relaxed;

use anyhow::{Context, Result, bail};
use bytes::Bytes;
use serde::{Deserialize, Serialize};

use crate::blobs::{Blobs, CloneStats, clone_path};
use crate::hash::Hash;
use crate::hooks::{self, Hooks};
use crate::local::{LocalRepo, check_path};
use crate::manifest::{Change, Entry, Kind, Loc};
use crate::objects::now_date;
use crate::repo::{CommitRequest, Delta, FileInput, Repo};

pub const DOT: &str = crate::local::DOT;

#[derive(Serialize, Deserialize, Clone)]
pub struct Head {
    pub branch: String,
    pub base: Option<Hash>,
    /// The branch ref as last seen at `base` (its version and recent landings), so the next
    /// commit can swap without reading the ref first. Stale is harmless: the swap just fails.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub known: Option<KnownRef>,
    /// The branch's lineage at `base`: a ref from a later epoch was rewritten since.
    #[serde(flatten)]
    pub lineage: crate::objects::Lineage,
}

/// The branch was rewritten after this working copy's base: what moved where.
#[derive(Debug, Clone)]
pub struct Rewritten {
    pub branch: String,
    pub from: crate::objects::Lineage,
    pub to: crate::objects::Lineage,
    /// The old base.
    pub base: Option<Hash>,
    /// The old base's place in the new history (None: nothing of it survived).
    pub successor: Option<Hash>,
    /// Who rewrote it last, and how.
    pub by: String,
    pub op: String,
}

#[derive(Serialize, Deserialize, Clone, Debug)]
pub struct KnownRef {
    pub version: crate::store::Version,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent: Vec<crate::objects::Landed>,
}

impl Head {
    fn at(
        branch: &str,
        r: Option<(crate::objects::RefValue, crate::store::Version)>,
        at: Option<Hash>,
    ) -> Head {
        match (r, at) {
            (Some((r, version)), None) => Head {
                branch: branch.to_string(),
                base: Some(r.commit),
                known: Some(KnownRef {
                    version,
                    recent: r.recent,
                }),
                lineage: r.lineage,
            },
            (_, at) => Head {
                branch: branch.to_string(),
                base: at,
                known: None,
                lineage: Default::default(),
            },
        }
    }
}

#[derive(Serialize, Deserialize, Clone, Debug, PartialEq)]
#[serde(tag = "op", rename_all = "lowercase")]
pub enum Staged {
    Put {
        kind: KindName,
        size: u64,
        hash: Hash,
    },
    Del,
}

#[derive(Serialize, Deserialize, Clone, Copy, Debug, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum KindName {
    File,
    Exec,
    Symlink,
}

impl From<Kind> for KindName {
    fn from(k: Kind) -> Self {
        match k {
            Kind::File => KindName::File,
            Kind::Exec => KindName::Exec,
            Kind::Symlink => KindName::Symlink,
        }
    }
}

impl From<KindName> for Kind {
    fn from(k: KindName) -> Self {
        match k {
            KindName::File => Kind::File,
            KindName::Exec => Kind::Exec,
            KindName::Symlink => Kind::Symlink,
        }
    }
}

#[derive(Clone, Debug)]
struct StatEntry {
    mtime: i64,
    mtime_ns: i64,
    size: u64,
    ino: u64,
    kind: KindName,
    hash: Hash,
}

impl StatEntry {
    /// `md` must be no newer than the content it is recorded for: taken before reading it, or
    /// right after writing it. An edit in between then shows as one.
    fn new(md: &std::fs::Metadata, kind: Kind, hash: Hash) -> StatEntry {
        StatEntry {
            mtime: md.mtime(),
            mtime_ns: md.mtime_nsec(),
            size: md.size(),
            ino: md.ino(),
            kind: kind.into(),
            hash,
        }
    }
}

/// What a path looks like on disk.
#[derive(Clone, Debug, PartialEq)]
pub struct DiskFile {
    pub kind: Kind,
    pub size: u64,
    pub hash: Hash,
}

/// The view of one path across base, stage and disk.
#[derive(Default, Debug)]
pub struct Status {
    pub staged: Vec<(String, char)>,
    pub unstaged: Vec<(String, char)>,
    pub untracked: Vec<String>,
    /// Untracked files that can't be added, since their names are not UTF-8 (shown lossily).
    pub unnameable: Vec<String>,
}

/// What a scan of the disk found.
struct Scan {
    files: BTreeMap<String, DiskFile>,
    unnameable: Vec<String>,
}

impl Status {
    pub fn is_clean(&self) -> bool {
        self.staged.is_empty() && self.unstaged.is_empty()
    }
}

pub struct Worktree {
    pub root: PathBuf,
    pub repo: Repo,
    /// The repository this working copy belongs to.
    pub local: LocalRepo,
    pub head: Head,
    pub stage: BTreeMap<String, Staged>,
    /// Set by `commit` and `sync` when the branch turned out to have been rewritten since the
    /// base.
    pub rewritten: Option<Rewritten>,
    /// Set by `commit` when it published but could not bring the files others changed into
    /// this working copy, which then stays at its old base: why.
    pub stayed: Option<String>,
}

fn dot(root: &Path) -> PathBuf {
    root.join(DOT)
}

fn read_json<T: for<'a> Deserialize<'a>>(p: &Path) -> Result<T> {
    let b = std::fs::read(p).with_context(|| format!("reading {}", p.display()))?;
    serde_json::from_slice(&b).with_context(|| format!("{} is damaged", p.display()))
}

fn write_json<T: Serialize>(p: &Path, v: &T) -> Result<()> {
    replace(p, &serde_json::to_vec_pretty(v)?)
}

/// Replace a file in one step. The name written first is this process's own: two `status`es
/// save the stat cache at once.
fn replace(p: &Path, data: &[u8]) -> Result<()> {
    let tmp = p.with_extension(format!("tmp{}", std::process::id()));
    let done = std::fs::write(&tmp, data).and_then(|()| std::fs::rename(&tmp, p));
    if done.is_err() {
        let _ = std::fs::remove_file(&tmp);
    }
    done.with_context(|| format!("writing {}", p.display()))
}

/// How long a command waits for another one in the same working copy.
const LOCK_WAIT: std::time::Duration = std::time::Duration::from_secs(10);

/// The staged snapshot of content `h`, None if it is missing or damaged.
fn read_pending(pending: &Path, h: &Hash) -> Option<Vec<u8>> {
    std::fs::read(pending.join(h.hex()))
        .ok()
        .filter(|data| Hash::of(data) == *h)
}

/// Content and kind of a path on disk (symlinks yield their target).
pub fn read_disk(path: &Path) -> Result<Option<(Kind, Vec<u8>)>> {
    let md = match std::fs::symlink_metadata(path) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(e.into()),
    };
    if md.file_type().is_symlink() {
        let t = std::fs::read_link(path)?;
        return Ok(Some((
            Kind::Symlink,
            t.as_os_str().as_encoded_bytes().to_vec(),
        )));
    }
    if !md.is_file() {
        return Ok(None);
    }
    let kind = if md.permissions().mode() & 0o111 != 0 {
        Kind::Exec
    } else {
        Kind::File
    };
    Ok(Some((kind, std::fs::read(path)?)))
}

/// The lstat of `rel` under `root`, None if it isn't there. A path that leads through a symlink
/// or a file is not there: it names something outside the working copy, or nothing.
fn lstat_in(root: &Path, rel: &str) -> Result<Option<std::fs::Metadata>> {
    let mut p = root.to_path_buf();
    let mut segs = rel.split('/').peekable();
    while let Some(seg) = segs.next() {
        p.push(seg);
        let md = match std::fs::symlink_metadata(&p) {
            Ok(md) => md,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(e) => return Err(e).with_context(|| format!("reading {}", p.display())),
        };
        if segs.peek().is_none() {
            return Ok(Some(md));
        }
        if !md.is_dir() {
            return Ok(None);
        }
    }
    Ok(None)
}

/// The directories above `path`, outermost first.
fn ancestors(path: &str) -> impl Iterator<Item = &str> {
    path.match_indices('/').map(|(i, _)| &path[..i])
}

/// The paths in `map` under the directory `dir`.
fn under<'a, V>(map: &'a BTreeMap<String, V>, dir: &str) -> impl Iterator<Item = &'a String> {
    let prefix = format!("{dir}/");
    map.range(prefix.clone()..)
        .map(|(k, _)| k)
        .take_while(move |k| k.starts_with(&prefix))
}

/// Make way for a new file at `path`: create parent directories (removing files that sit where
/// a directory must go) and remove whatever is at the path itself.
fn prepare_path(root: &Path, path: &str) -> Result<PathBuf> {
    let full = root.join(path);
    if let Some(parent) = full.parent() {
        let mut p = parent.to_path_buf();
        let mut blockers = vec![];
        while p.starts_with(root) && p != root {
            if std::fs::symlink_metadata(&p)
                .map(|m| !m.is_dir())
                .unwrap_or(false)
            {
                blockers.push(p.clone());
            }
            p.pop();
        }
        for b in blockers {
            std::fs::remove_file(&b)?;
        }
        std::fs::create_dir_all(parent)?;
    }
    if let Ok(md) = std::fs::symlink_metadata(&full) {
        if md.is_dir() {
            std::fs::remove_dir_all(&full)?;
        } else {
            std::fs::remove_file(&full)?;
        }
    }
    Ok(full)
}

/// Every file (anything but a directory) under the directory `dir`, ignored or not.
fn files_under(root: &Path, dir: &str) -> Result<Vec<String>> {
    let mut out = vec![];
    let mut stack = vec![dir.to_string()];
    while let Some(d) = stack.pop() {
        for ent in std::fs::read_dir(root.join(&d)).with_context(|| format!("reading {d}"))? {
            let ent = ent?;
            let rel = format!("{d}/{}", ent.file_name().to_string_lossy());
            if ent.file_type()?.is_dir() {
                stack.push(rel);
            } else {
                out.push(rel);
            }
        }
    }
    Ok(out)
}

fn set_mode(full: &Path, kind: Kind) -> Result<()> {
    let mode = if kind == Kind::Exec { 0o755 } else { 0o644 };
    Ok(std::fs::set_permissions(
        full,
        std::fs::Permissions::from_mode(mode),
    )?)
}

/// Set a file's mtime (and atime) to `t`, or to now.
fn set_mtime(full: &Path, t: Option<std::time::SystemTime>) -> Result<()> {
    let c = std::ffi::CString::new(full.as_os_str().as_encoded_bytes())?;
    let ts = t.map(|t| {
        let d = t.duration_since(std::time::UNIX_EPOCH).unwrap_or_default();
        let s = libc::timespec {
            tv_sec: d.as_secs() as _,
            tv_nsec: d.subsec_nanos() as _,
        };
        [s, s]
    });
    let ptr = ts.as_ref().map_or(std::ptr::null(), |a| a.as_ptr());
    if unsafe { libc::utimensat(libc::AT_FDCWD, c.as_ptr(), ptr, 0) } != 0 {
        return Err(std::io::Error::last_os_error())
            .with_context(|| format!("setting mtime of {}", full.display()));
    }
    Ok(())
}

/// Write one file (or symlink) into a directory tree, replacing whatever is there.
pub fn write_disk(root: &Path, path: &str, kind: Kind, data: &[u8]) -> Result<()> {
    let full = prepare_path(root, path)?;
    match kind {
        Kind::Symlink => {
            use std::os::unix::ffi::OsStrExt;
            std::os::unix::fs::symlink(std::ffi::OsStr::from_bytes(data), &full)?;
        }
        Kind::File | Kind::Exec => {
            std::fs::write(&full, data).map_err(|e| cut_short(&full, e))?;
            set_mode(&full, kind)?;
        }
    }
    Ok(())
}

/// Remove a file that could not be written whole: the next sync would take it for the user's.
fn cut_short(full: &Path, e: std::io::Error) -> anyhow::Error {
    let _ = std::fs::remove_file(full);
    anyhow::Error::from(e).context(format!("writing {}", full.display()))
}

/// Fail if `changes` put a file at an unsafe path. One may go: that is how a branch is mended.
fn check_changes(changes: &[Change]) -> Result<()> {
    for c in changes.iter().filter(|c| c.new.is_some()) {
        check_path(&c.path).context("refusing to check out the commit")?;
    }
    Ok(())
}

/// Remove a file and any directories it leaves empty. A path that isn't there, is a directory
/// or leads out of the tree through a symlink is left alone.
pub fn remove_disk(root: &Path, path: &str) -> Result<()> {
    if lstat_in(root, path)?.is_none_or(|md| md.is_dir()) {
        return Ok(());
    }
    let full = root.join(path);
    match std::fs::remove_file(&full) {
        Ok(()) => {}
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(e.into()),
    }
    let mut p = full.parent().map(Path::to_path_buf);
    while let Some(dir) = p {
        if dir == root || std::fs::remove_dir(&dir).is_err() {
            break;
        }
        p = dir.parent().map(Path::to_path_buf);
    }
    Ok(())
}

/// How to put file contents on disk.
#[derive(Default)]
pub struct Checkout {
    /// Clone from this machine-local store instead of writing bytes (None: write directly).
    pub blobs: Option<Blobs>,
    /// A sibling directory whose identical files lend their mtimes, so build tools that compare
    /// source and artifact mtimes (cargo, make) see seeded build output as up to date.
    pub donor: Option<PathBuf>,
    pub stats: CloneStats,
    /// The lstat of each path as it was written.
    pub placed: Placed,
}

pub type Placed = Arc<std::sync::Mutex<HashMap<String, std::fs::Metadata>>>;

/// Note what the file just written to `path` looks like.
fn place(placed: &Placed, root: &Path, path: &str) -> Result<()> {
    let md = std::fs::symlink_metadata(root.join(path))?;
    placed.lock().unwrap().insert(path.to_string(), md);
    Ok(())
}

impl Checkout {
    /// Put the files written for `entries` in the stat cache.
    fn record(&self, cache: &mut HashMap<String, StatEntry>, entries: &[Entry]) {
        let placed = self.placed.lock().unwrap();
        for e in entries {
            if let Some(md) = placed.get(&e.path) {
                cache.insert(e.path.clone(), StatEntry::new(md, e.kind, e.hash));
            }
        }
    }

    /// Clone from the repository's content store.
    pub fn for_repo(repo: &Repo) -> Checkout {
        Checkout {
            blobs: repo.blobs.clone(),
            ..Default::default()
        }
    }

    /// The donor's mtime for `path` if the donor holds the same content.
    fn donor_mtime(&self, e: &Entry) -> Option<std::time::SystemTime> {
        donor_mtime(self.donor.as_deref(), e)
    }

    /// Write the given entries' contents to disk. What the store lacks is fetched in a
    /// stream and each piece is stored and cloned into place while later requests are still
    /// in flight, so memory stays bounded (see `Repo::read_stream`) and the disk works while
    /// the network does.
    pub async fn materialize(&self, repo: &Repo, root: &Path, entries: &[Entry]) -> Result<()> {
        for e in entries {
            check_path(&e.path).context("refusing to check out the commit")?;
        }
        let Some(blobs) = &self.blobs else {
            return self.write_direct(repo, root, entries).await;
        };
        use futures::StreamExt;
        // Symlinks and inline files carry their bytes in the manifest; nothing to share.
        let (direct, shared): (Vec<Entry>, Vec<Entry>) = entries
            .iter()
            .cloned()
            .partition(|e| e.kind == Kind::Symlink || matches!(e.loc, Loc::Inline(_)));
        self.write_direct(repo, root, &direct).await?;
        // Entries by content: one fetch and one blob per distinct hash, cloned to every path.
        let mut groups: HashMap<Hash, Vec<Entry>> = HashMap::new();
        for e in shared {
            groups.entry(e.hash).or_default().push(e);
        }
        let (cached, missing): (Vec<_>, Vec<_>) = groups
            .into_iter()
            .partition(|(h, v)| blobs.has_whole(h, v[0].size));
        let threads = std::thread::available_parallelism()
            .map_or(4, |n| n.get())
            .min(16);
        let sink = Arc::new(Sink {
            root: root.to_path_buf(),
            blobs: blobs.clone(),
            donor: self.donor.clone(),
            stats: CloneStats::default(),
            placed: self.placed.clone(),
            dirs: Default::default(),
        });
        let mut work = futures::stream::FuturesUnordered::new();
        // Contents already on this machine are cloned while the rest is fetched.
        let cached: Vec<Entry> = cached.into_iter().flat_map(|(_, v)| v).collect();
        for chunk in cached.chunks(cached.len().div_ceil(threads).max(1)) {
            let (sink, chunk) = (sink.clone(), chunk.to_vec());
            work.push(tokio::task::spawn_blocking(move || {
                chunk.iter().try_for_each(|e| sink.checkout(e))
            }));
        }
        let mut by_hash: HashMap<Hash, Vec<Entry>> = HashMap::new();
        let mut reps: Vec<Entry> = vec![];
        for (h, v) in missing {
            reps.push(v[0].clone());
            by_hash.insert(h, v);
        }
        let by_hash = Arc::new(by_hash);
        let rep_hashes: Arc<Vec<Hash>> = Arc::new(reps.iter().map(|e| e.hash).collect());
        let mut stream = std::pin::pin!(repo.read_stream(&reps));
        let mut fetched = Ok(());
        while let Some(batch) = stream.next().await {
            let batch = match batch {
                Ok(b) => b,
                Err(e) => {
                    fetched = Err(e);
                    break;
                }
            };
            // Let the writers catch up before taking more: held batches are the memory.
            while work.len() >= threads * 2 {
                work.next().await.expect("nonempty")??;
            }
            let (sink, by_hash, rep_hashes) = (sink.clone(), by_hash.clone(), rep_hashes.clone());
            work.push(tokio::task::spawn_blocking(move || {
                for (i, data, _) in &batch.items {
                    let h = &rep_hashes[*i];
                    let (first, rest) = by_hash[h].split_first().expect("a group has an entry");
                    sink.install(first, data)?;
                    for e in rest {
                        sink.checkout(e)?;
                    }
                }
                drop(batch);
                Ok(())
            }));
        }
        while let Some(r) = work.next().await {
            r??;
        }
        fetched?;
        self.stats
            .cloned
            .fetch_add(sink.stats.cloned.load(Relaxed), Relaxed);
        self.stats
            .cloned_bytes
            .fetch_add(sink.stats.cloned_bytes.load(Relaxed), Relaxed);
        self.stats
            .copied
            .fetch_add(sink.stats.copied.load(Relaxed), Relaxed);
        self.stats
            .copied_bytes
            .fetch_add(sink.stats.copied_bytes.load(Relaxed), Relaxed);
        Ok(())
    }

    async fn write_direct(&self, repo: &Repo, root: &Path, entries: &[Entry]) -> Result<()> {
        for batch in batches(entries) {
            for (e, d) in batch.iter().zip(repo.read_files(batch).await?) {
                write_disk(root, &e.path, e.kind, &d)?;
                if e.kind != Kind::Symlink {
                    if let Some(t) = self.donor_mtime(e) {
                        set_mtime(&root.join(&e.path), Some(t))?;
                    }
                }
                place(&self.placed, root, &e.path)?;
                self.stats.add(false, e.size);
            }
        }
        Ok(())
    }
}

fn donor_mtime(donor: Option<&Path>, e: &Entry) -> Option<std::time::SystemTime> {
    let full = donor?.join(&e.path);
    let md = std::fs::symlink_metadata(&full).ok()?;
    if !md.is_file() || md.len() != e.size {
        return None;
    }
    (Hash::of(&std::fs::read(&full).ok()?) == e.hash)
        .then(|| md.modified().ok())
        .flatten()
}

/// What a materialize worker thread needs to put one entry in place.
struct Sink {
    root: PathBuf,
    blobs: Blobs,
    donor: Option<PathBuf>,
    stats: CloneStats,
    placed: Placed,
    /// Directories already made (and checked for files in the way) by this run.
    dirs: std::sync::Mutex<HashSet<PathBuf>>,
}

impl Sink {
    /// The path for `e`, free of anything in the way, with its directories made.
    fn path_for(&self, e: &Entry) -> Result<PathBuf> {
        let full = self.root.join(&e.path);
        let parent = full.parent().map(Path::to_path_buf);
        if let Some(p) = &parent
            && self.dirs.lock().unwrap().contains(p)
        {
            if std::fs::symlink_metadata(&full).is_ok() {
                return prepare_path(&self.root, &e.path);
            }
            return Ok(full);
        }
        let full = prepare_path(&self.root, &e.path)?;
        let mut known = self.dirs.lock().unwrap();
        let mut p = parent;
        while let Some(d) = p.filter(|d| d.starts_with(&self.root) && *d != self.root) {
            if !known.insert(d.clone()) {
                break;
            }
            p = d.parent().map(Path::to_path_buf);
        }
        Ok(full)
    }

    /// Clone the (already stored) blob of `e` to its path.
    fn checkout(&self, e: &Entry) -> Result<()> {
        let full = self.path_for(e)?;
        self.blobs.checkout(&e.hash, &full, &self.stats)?;
        set_mode(&full, e.kind)?;
        set_mtime(&full, donor_mtime(self.donor.as_deref(), e))?;
        place(&self.placed, &self.root, &e.path)
    }

    /// Write freshly fetched content to the path of `e` and make the blob cache share its
    /// blocks (two directory entries per file rather than a store write plus a clone).
    fn install(&self, e: &Entry, data: &[u8]) -> Result<()> {
        use std::io::Write;
        use std::os::unix::fs::OpenOptionsExt;
        let full = self.path_for(e)?;
        let mode = if e.kind == Kind::Exec { 0o755 } else { 0o644 };
        let mut f = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(mode)
            .open(&full)
            .with_context(|| format!("creating {}", full.display()))?;
        f.write_all(data).map_err(|e| cut_short(&full, e))?;
        drop(f);
        // The umask may have narrowed the mode; a checkout always has exactly 0644 / 0755.
        if std::fs::metadata(&full)?.permissions().mode() & 0o777 != mode {
            set_mode(&full, e.kind)?;
        }
        if let Some(t) = donor_mtime(self.donor.as_deref(), e) {
            set_mtime(&full, Some(t))?;
        }
        place(&self.placed, &self.root, &e.path)?;
        self.stats.add(false, e.size);
        self.blobs.store_clone(&e.hash, &full, data)
    }
}

/// Split entries into runs of about 256MB of content.
fn batches(entries: &[Entry]) -> Vec<&[Entry]> {
    let mut out = vec![];
    let mut start = 0;
    while start < entries.len() {
        let mut end = start;
        let mut bytes = 0u64;
        while end < entries.len() && (end == start || bytes < 256 << 20) {
            bytes += entries[end].size;
            end += 1;
        }
        out.push(&entries[start..end]);
        start = end;
    }
    out
}

/// What `seed_ignored` brought over.
#[derive(Default, Debug)]
pub struct Seeded {
    pub paths: Vec<String>,
    pub cloned: usize,
    pub copied: usize,
}

/// What `seed_ignored` clones when the donor has no `.pailseed`: build output, dependency
/// directories and local env files. Other ignored paths (scratch space, nested checkouts, logs)
/// are left behind: they can hold millions of files, and each cloned file still costs an inode.
pub const DEFAULT_SEED: &str = "target/\nnode_modules/\n_build/\ndeps/\n.next/\n.turbo/\ndist/\nbuild/\n.venv/\n__pycache__/\n.gradle/\n.env\n.env.*\n";

/// Seed rules (gitignore syntax): the donor's `.pailseed`, else `DEFAULT_SEED`.
fn seed_rules(donor: &Path) -> Result<ignore::gitignore::Gitignore> {
    let text = std::fs::read_to_string(donor.join(".pailseed"))
        .unwrap_or_else(|_| DEFAULT_SEED.to_string());
    let mut b = ignore::gitignore::GitignoreBuilder::new(donor);
    for line in text.lines() {
        b.add_line(None, line)?;
    }
    Ok(b.build()?)
}

/// Clone the ignored paths of `donor` that match the seed rules into `dst`, skipping paths that
/// already exist. Directories are cloned whole, so a new working copy starts with a warm build
/// that shares the donor's blocks until either side rebuilds.
pub fn seed_ignored(donor: &Path, dst: &Path) -> Result<Seeded> {
    let rules = seed_rules(donor)?;
    let kept: HashSet<PathBuf> = ignore_walker(donor)
        .flatten()
        .filter_map(|e| e.path().strip_prefix(donor).ok().map(Path::to_path_buf))
        .collect();
    let mut out = Seeded::default();
    let mut stack = vec![PathBuf::new()];
    while let Some(rel) = stack.pop() {
        for ent in std::fs::read_dir(donor.join(&rel))? {
            let ent = ent?;
            let name = ent.file_name();
            if name == DOT || name == ".git" {
                continue;
            }
            let child = rel.join(&name);
            if kept.contains(&child) {
                if ent.file_type()?.is_dir() {
                    stack.push(child);
                }
                continue;
            }
            let is_dir = ent.file_type()?.is_dir();
            if !rules.matched(&child, is_dir).is_ignore() {
                continue;
            }
            let to = dst.join(&child);
            if std::fs::symlink_metadata(&to).is_ok() {
                continue;
            }
            std::fs::create_dir_all(to.parent().unwrap())?;
            if clone_path(&ent.path(), &to)? {
                out.cloned += 1;
            } else {
                copy_tree(&ent.path(), &to)?;
                out.copied += 1;
            }
            out.paths.push(child.to_string_lossy().into_owned());
        }
    }
    out.paths.sort();
    Ok(out)
}

fn copy_tree(src: &Path, dst: &Path) -> Result<()> {
    let md = std::fs::symlink_metadata(src)?;
    if md.file_type().is_symlink() {
        std::os::unix::fs::symlink(std::fs::read_link(src)?, dst)?;
    } else if md.is_dir() {
        std::fs::create_dir(dst)?;
        for ent in std::fs::read_dir(src)? {
            let ent = ent?;
            copy_tree(&ent.path(), &dst.join(ent.file_name()))?;
        }
    } else {
        std::fs::copy(src, dst)?;
        let _ = std::fs::File::options()
            .write(true)
            .open(dst)
            .and_then(|f| f.set_modified(md.modified()?));
    }
    Ok(())
}

/// Walks the non-ignored files of a tree, with pail's ignore rules.
fn ignore_walker(root: &Path) -> ignore::Walk {
    ignore_walker_builder(root).build()
}

fn ignore_walker_builder(root: &Path) -> ignore::WalkBuilder {
    let mut b = ignore::WalkBuilder::new(root);
    b.hidden(false)
        .require_git(false)
        // The rules are the working copy's own: a .gitignore above it (a home directory kept
        // in Git with `*`) is about another repository.
        .parents(false)
        .add_custom_ignore_filename(".pailignore")
        .filter_entry(|e| e.file_name() != DOT && e.file_name() != ".git");
    b
}

const STATCACHE_MAGIC: &[u8] = b"PAILSC1\n";

fn decode_statcache(b: &[u8]) -> Option<HashMap<String, StatEntry>> {
    let mut b = b.strip_prefix(STATCACHE_MAGIC)?;
    let mut out = HashMap::with_capacity(b.len() / 110);
    let take = |b: &mut &[u8], n: usize| -> Option<Vec<u8>> {
        if b.len() < n {
            return None;
        }
        let (h, t) = b.split_at(n);
        *b = t;
        Some(h.to_vec())
    };
    let n8 = |v: Vec<u8>| -> [u8; 8] { v.try_into().unwrap() };
    while !b.is_empty() {
        let len = u16::from_le_bytes(take(&mut b, 2)?.try_into().ok()?) as usize;
        let path = String::from_utf8(take(&mut b, len)?).ok()?;
        let mtime = i64::from_le_bytes(n8(take(&mut b, 8)?));
        let mtime_ns = i64::from_le_bytes(n8(take(&mut b, 8)?));
        let size = u64::from_le_bytes(n8(take(&mut b, 8)?));
        let ino = u64::from_le_bytes(n8(take(&mut b, 8)?));
        let kind = Kind::from_u8(take(&mut b, 1)?[0]).ok()?;
        let hash = Hash(take(&mut b, 32)?.try_into().ok()?);
        out.insert(
            path,
            StatEntry {
                mtime,
                mtime_ns,
                size,
                ino,
                kind: kind.into(),
                hash,
            },
        );
    }
    Some(out)
}

fn read_stage(root: &Path) -> Result<BTreeMap<String, Staged>> {
    let p = dot(root).join("stage.json");
    if p.exists() {
        read_json(&p)
    } else {
        Ok(BTreeMap::new())
    }
}

pub fn find_root(start: &Path) -> Result<PathBuf> {
    let mut p = start.to_path_buf();
    loop {
        if dot(&p).join("HEAD.json").exists() {
            return Ok(p);
        }
        if !p.pop() {
            bail!("not inside a pail working copy (no {DOT}/ found)");
        }
    }
}

/// Fail unless `dir` is free for a new working copy.
pub fn check_vacant(dir: &Path) -> Result<()> {
    if dir.exists() && std::fs::read_dir(dir)?.next().is_some() {
        bail!("{} exists and is not empty", dir.display());
    }
    Ok(())
}

impl Worktree {
    pub fn open(start: &Path) -> Result<Worktree> {
        let root = find_root(start)?;
        let local = LocalRepo::for_worktree(&dot(&root))?;
        let head: Head = read_json(&dot(&root).join("HEAD.json"))?;
        let stage = read_stage(&root)?;
        Ok(Worktree {
            root,
            repo: local.repo()?,
            local,
            head,
            stage,
            rewritten: None,
            stayed: None,
        })
    }

    /// Check out `branch` (at its head, or at commit `at`) into a new directory. With
    /// `shared`, the working copy attaches to that repository (a linked worktree); otherwise
    /// its `.pail/` becomes a new repository for `store`.
    pub async fn clone(
        store: &str,
        shared: Option<&LocalRepo>,
        dir: &Path,
        branch: &str,
        at: Option<Hash>,
        co: &mut Checkout,
    ) -> Result<Worktree> {
        check_vacant(dir)?;
        let existed = dir.exists();
        let done = Worktree::clone_into(store, shared, dir, branch, at, co).await;
        if done.is_err() {
            // Nothing was here before, so all of it is half a checkout: a retry needs it gone.
            if existed {
                for ent in std::fs::read_dir(dir).into_iter().flatten().flatten() {
                    let p = ent.path();
                    let _ = std::fs::remove_dir_all(&p).or_else(|_| std::fs::remove_file(&p));
                }
            } else {
                let _ = std::fs::remove_dir_all(dir);
            }
        }
        done
    }

    async fn clone_into(
        store: &str,
        shared: Option<&LocalRepo>,
        dir: &Path,
        branch: &str,
        at: Option<Hash>,
        co: &mut Checkout,
    ) -> Result<Worktree> {
        std::fs::create_dir_all(dot(dir).join("pending"))?;
        let root = std::fs::canonicalize(dir)?;
        let local = match shared {
            Some(r) => {
                std::fs::write(dot(&root).join("repo"), r.dir.to_string_lossy().as_bytes())?;
                r.clone()
            }
            None => LocalRepo::create(&dot(&root), store, false)?,
        };
        let repo = local.repo()?;
        let head = match at {
            Some(h) => Head::at(branch, None, Some(h)),
            None => {
                let r = repo
                    .read_ref_value(branch)
                    .await?
                    .with_context(|| format!("branch {branch} not found"))?;
                Head::at(branch, Some(r), None)
            }
        };
        let commit = head.base.expect("set above");
        if co.blobs.is_none() {
            co.blobs = repo.blobs.clone();
        }
        let c = repo.commit_obj(&commit).await?;
        let entries = repo.entries(c.root).await?;
        co.materialize(&repo, &root, &entries).await?;
        write_json(&dot(&root).join("HEAD.json"), &head)?;
        local.attach(&root)?;
        let wt = Worktree {
            root,
            repo,
            local,
            head,
            stage: BTreeMap::new(),
            rewritten: None,
            stayed: None,
        };
        let mut cache = HashMap::new();
        co.record(&mut cache, &entries);
        wt.save_statcache(&cache)?;
        Ok(wt)
    }

    /// Take the working copy for this command, waiting a little for another to finish, and
    /// read its state again: that one may have changed it. Held until the file is dropped,
    /// which must happen before any hook that may run `pail` itself.
    fn lock(&mut self) -> Result<std::fs::File> {
        use fs2::FileExt;
        let path = dot(&self.root).join("lock");
        let f = std::fs::File::options()
            .create(true)
            .truncate(false)
            .write(true)
            .open(&path)
            .with_context(|| format!("opening {}", path.display()))?;
        let started = std::time::Instant::now();
        while let Err(e) = f.try_lock_exclusive() {
            if e.kind() != std::io::ErrorKind::WouldBlock {
                return Err(e).with_context(|| format!("locking {}", path.display()));
            }
            if started.elapsed() > LOCK_WAIT {
                bail!(
                    "another pail command is changing {}; try again when it is done",
                    self.root.display()
                );
            }
            std::thread::sleep(std::time::Duration::from_millis(20));
        }
        self.head = read_json(&dot(&self.root).join("HEAD.json"))?;
        self.stage = read_stage(&self.root)?;
        Ok(f)
    }

    fn save_head(&self) -> Result<()> {
        write_json(&dot(&self.root).join("HEAD.json"), &self.head)
    }

    fn save_stage(&self) -> Result<()> {
        write_json(&dot(&self.root).join("stage.json"), &self.stage)
    }

    fn statcache_path(&self) -> PathBuf {
        dot(&self.root).join("statcache.bin")
    }

    /// The stat cache: one fixed-layout record per path. Anything unreadable is an empty
    /// cache (everything is re-hashed once), never an error.
    fn load_statcache(&self) -> HashMap<String, StatEntry> {
        let Ok(b) = std::fs::read(self.statcache_path()) else {
            return HashMap::new();
        };
        decode_statcache(&b).unwrap_or_default()
    }

    fn save_statcache(&self, c: &HashMap<String, StatEntry>) -> Result<()> {
        let mut b = Vec::with_capacity(16 + c.len() * 110);
        b.extend_from_slice(STATCACHE_MAGIC);
        for (p, e) in c {
            b.extend_from_slice(&(p.len() as u16).to_le_bytes());
            b.extend_from_slice(p.as_bytes());
            b.extend_from_slice(&e.mtime.to_le_bytes());
            b.extend_from_slice(&e.mtime_ns.to_le_bytes());
            b.extend_from_slice(&e.size.to_le_bytes());
            b.extend_from_slice(&e.ino.to_le_bytes());
            b.push(Kind::from(e.kind) as u8);
            b.extend_from_slice(&e.hash.0);
        }
        replace(&self.statcache_path(), &b)?;
        let _ = std::fs::remove_file(dot(&self.root).join("statcache.json")); // the old format
        Ok(())
    }

    pub async fn base_entries(&self) -> Result<BTreeMap<String, Entry>> {
        let root = self.repo.root_of(self.head.base).await?;
        Ok(self
            .repo
            .entries(root)
            .await?
            .into_iter()
            .map(|e| (e.path.clone(), e))
            .collect())
    }

    /// All non-ignored paths on disk with their lstat, plus tracked paths even if an ignore
    /// rule matches them. The walk runs on all cores and stats as it goes.
    fn disk_paths(
        &self,
        tracked: impl Iterator<Item = String>,
    ) -> Result<(HashMap<String, std::fs::Metadata>, Vec<String>)> {
        let (tx, rx) = std::sync::mpsc::channel::<Vec<(String, std::fs::Metadata)>>();
        let unnameable = std::sync::Mutex::new(vec![]);
        let root = self.root.clone();
        ignore_walker_builder(&self.root).build_parallel().run(|| {
            // Each walker thread batches its finds and sends them when it is done.
            struct Batch(
                Vec<(String, std::fs::Metadata)>,
                std::sync::mpsc::Sender<Vec<(String, std::fs::Metadata)>>,
            );
            impl Drop for Batch {
                fn drop(&mut self) {
                    let _ = self.1.send(std::mem::take(&mut self.0));
                }
            }
            let mut batch = Batch(vec![], tx.clone());
            let unnameable = &unnameable;
            let root = root.clone();
            Box::new(move |ent| {
                let Ok(ent) = ent else {
                    return ignore::WalkState::Continue;
                };
                if ent.file_type().is_none_or(|f| f.is_dir()) {
                    return ignore::WalkState::Continue;
                }
                if let (Ok(rel), Ok(md)) = (
                    ent.path().strip_prefix(&root),
                    ent.path().symlink_metadata(),
                ) {
                    match rel.to_str() {
                        Some(s) => batch.0.push((s.to_string(), md)),
                        None => unnameable
                            .lock()
                            .unwrap()
                            .push(rel.to_string_lossy().into_owned()),
                    }
                }
                ignore::WalkState::Continue
            })
        });
        drop(tx);
        let mut out: HashMap<String, std::fs::Metadata> = rx.into_iter().flatten().collect();
        for p in tracked {
            if !out.contains_key(&p) {
                // Not seeing a file is only a deletion if it is certainly not there: an
                // unreadable directory is an error.
                if let Some(md) = lstat_in(&self.root, &p)? {
                    out.insert(p, md);
                }
            }
        }
        let mut unnameable = unnameable.into_inner().unwrap();
        unnameable.sort();
        Ok((out, unnameable))
    }

    /// Hash everything on disk, reusing the stat cache for unchanged files.
    fn scan(&self, tracked: impl Iterator<Item = String>) -> Result<Scan> {
        let mut cache = self.load_statcache();
        let cache_written = std::fs::metadata(self.statcache_path())
            .map(|m| m.mtime())
            .unwrap_or(0);
        let started = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map_or(0, |d| d.as_secs() as i64);
        let mut out = BTreeMap::new();
        let mut dirty = false;
        let (found, unnameable) = self.disk_paths(tracked)?;
        for (p, md) in found {
            let full = self.root.join(&p);
            if let Some(c) = cache.get(&p) {
                // Files modified in the same second the cache was written are re-hashed (racy mtime).
                if c.mtime == md.mtime()
                    && c.mtime_ns == md.mtime_nsec()
                    && c.size == md.size()
                    && c.ino == md.ino()
                    && md.mtime() < cache_written
                {
                    let kind_now = if md.file_type().is_symlink() {
                        Kind::Symlink
                    } else if md.permissions().mode() & 0o111 != 0 {
                        Kind::Exec
                    } else {
                        Kind::File
                    };
                    if Kind::from(c.kind) == kind_now {
                        out.insert(
                            p,
                            DiskFile {
                                kind: kind_now,
                                size: c.size,
                                hash: c.hash,
                            },
                        );
                        continue;
                    }
                }
            }
            let Some((kind, data)) =
                read_disk(&full).with_context(|| format!("reading {}", full.display()))?
            else {
                continue;
            };
            let hash = Hash::of(&data);
            out.insert(
                p.clone(),
                DiskFile {
                    kind,
                    size: data.len() as u64,
                    hash,
                },
            );
            // Written as the scan began: it can change again within the same tick of its mtime,
            // and a slow scan would make the cache look newer than that.
            if md.mtime() < started {
                cache.insert(p, StatEntry::new(&md, kind, hash));
                dirty = true;
            } else if cache.remove(&p).is_some() {
                dirty = true;
            }
        }
        if dirty {
            cache.retain(|k, _| out.contains_key(k));
            self.save_statcache(&cache)?;
        }
        Ok(Scan {
            files: out,
            unnameable,
        })
    }

    /// Base with the stage applied: what `commit` would produce.
    fn index_view(&self, base: &BTreeMap<String, Entry>) -> BTreeMap<String, DiskFile> {
        let mut view: BTreeMap<String, DiskFile> = base
            .iter()
            .map(|(k, e)| {
                (
                    k.clone(),
                    DiskFile {
                        kind: e.kind,
                        size: e.size,
                        hash: e.hash,
                    },
                )
            })
            .collect();
        for (p, s) in &self.stage {
            match s {
                Staged::Put { kind, size, hash } => {
                    view.insert(
                        p.clone(),
                        DiskFile {
                            kind: (*kind).into(),
                            size: *size,
                            hash: *hash,
                        },
                    );
                }
                Staged::Del => {
                    view.remove(p);
                }
            }
        }
        view
    }

    pub async fn status(&self) -> Result<Status> {
        let base = self.base_entries().await?;
        let index = self.index_view(&base);
        let Scan {
            files: disk,
            unnameable,
        } = self.scan(index.keys().cloned())?;
        let mut st = Status {
            unnameable,
            ..Default::default()
        };
        for (p, s) in &self.stage {
            let code = match (s, base.contains_key(p)) {
                (Staged::Del, _) => 'D',
                (Staged::Put { .. }, true) => 'M',
                (Staged::Put { .. }, false) => 'A',
            };
            st.staged.push((p.clone(), code));
        }
        for (p, f) in &index {
            match disk.get(p) {
                None => st.unstaged.push((p.clone(), 'D')),
                Some(d) if d != f => st.unstaged.push((p.clone(), 'M')),
                _ => {}
            }
        }
        st.untracked = disk
            .keys()
            .filter(|p| !index.contains_key(*p))
            .cloned()
            .collect();
        Ok(st)
    }

    /// What is not committed yet, as changes from the base commit with every content they
    /// name, ready for a patch. `stage_only` compares the base with the stage (`diff
    /// --staged`); otherwise the base with the disk, staged or not (`git diff HEAD`), with
    /// untracked files as additions when `untracked` is set. Without `contents` only the
    /// changes come back (no reads), for path listings.
    pub async fn uncommitted(
        &self,
        stage_only: bool,
        untracked: bool,
        contents: bool,
    ) -> Result<(Vec<Change>, HashMap<Hash, Bytes>)> {
        let base = self.base_entries().await?;
        let pending = dot(&self.root).join("pending");
        let mut data: HashMap<Hash, Bytes> = HashMap::new();
        let mut changes = vec![];
        if stage_only {
            for (p, s) in &self.stage {
                let new = match s {
                    Staged::Del => None,
                    Staged::Put { kind, size, hash } => {
                        if contents {
                            let bytes = read_pending(&pending, hash).with_context(|| {
                                format!("{p}: staged content {} is missing", hash.short())
                            })?;
                            data.insert(*hash, Bytes::from(bytes));
                        }
                        Some(Entry {
                            path: p.clone(),
                            kind: (*kind).into(),
                            size: *size,
                            hash: *hash,
                            loc: Loc::Unresolved,
                        })
                    }
                };
                changes.push(Change {
                    path: p.clone(),
                    old: base.get(p).cloned(),
                    new,
                });
            }
        } else {
            let index = self.index_view(&base);
            let Scan { files: disk, .. } = self.scan(index.keys().cloned())?;
            let mut paths: BTreeSet<&String> = base.keys().chain(index.keys()).collect();
            if untracked {
                paths.extend(disk.keys());
            }
            for p in paths {
                let old = base.get(p);
                let new = match disk.get(p) {
                    Some(d) if old.is_some_and(|e| e.kind == d.kind && e.hash == d.hash) => {
                        continue;
                    }
                    Some(d) if !contents => Some(Entry {
                        path: p.clone(),
                        kind: d.kind,
                        size: d.size,
                        hash: d.hash,
                        loc: Loc::Unresolved,
                    }),
                    Some(_) => {
                        // Read once: a file being written while we look is shown as read.
                        match read_disk(&self.root.join(p))? {
                            Some((kind, bytes)) => {
                                let hash = Hash::of(&bytes);
                                let size = bytes.len() as u64;
                                data.insert(hash, Bytes::from(bytes));
                                Some(Entry {
                                    path: p.clone(),
                                    kind,
                                    size,
                                    hash,
                                    loc: Loc::Unresolved,
                                })
                            }
                            None => None,
                        }
                    }
                    None => None,
                };
                if old.is_none() && new.is_none() {
                    continue;
                }
                changes.push(Change {
                    path: p.clone(),
                    old: old.cloned(),
                    new,
                });
            }
        }
        if !contents {
            return Ok((changes, data));
        }
        let olds: Vec<Entry> = changes
            .iter()
            .filter_map(|c| c.old.clone())
            .filter(|e| !data.contains_key(&e.hash))
            .collect();
        let read = self.repo.read_files(&olds).await?;
        data.extend(olds.iter().map(|e| e.hash).zip(read));
        Ok((changes, data))
    }

    /// Repo-relative paths selected by user arguments (files or directory prefixes).
    pub fn resolve(&self, cwd: &Path, args: &[String]) -> Result<Vec<String>> {
        let mut out = vec![];
        for a in args {
            let abs = if Path::new(a).is_absolute() {
                PathBuf::from(a)
            } else {
                cwd.join(a)
            };
            let abs = normalize(&abs);
            let rel = abs
                .strip_prefix(&self.root)
                .with_context(|| format!("{a} is outside the working copy"))?;
            out.push(rel.to_string_lossy().trim_end_matches('/').to_string());
        }
        Ok(out)
    }

    fn matches(spec: &[String], path: &str) -> bool {
        spec.iter()
            .any(|s| s.is_empty() || path == s || path.starts_with(&format!("{s}/")))
    }

    /// Fail if a selected path names nothing: a typo must not pass for work done.
    fn check_spec<'a>(
        &self,
        spec: &[String],
        known: impl Iterator<Item = &'a String> + Clone,
    ) -> Result<()> {
        for s in spec {
            if known
                .clone()
                .any(|p| Self::matches(std::slice::from_ref(s), p))
            {
                continue;
            }
            match lstat_in(&self.root, s)? {
                Some(md) if md.is_dir() => {}
                _ if s.is_empty() => {}
                Some(_) => bail!("{s} is not tracked (untracked or ignored)"),
                None => bail!("no file matches {s}"),
            }
        }
        Ok(())
    }

    /// Stage the current disk state of the selected paths (`""` selects everything).
    /// With `tracked_only`, new untracked files are skipped (as `commit -a` does).
    pub async fn add(&mut self, spec: &[String], tracked_only: bool) -> Result<usize> {
        let _lock = self.lock()?;
        let base = self.base_entries().await?;
        let index = self.index_view(&base);
        let Scan {
            files: disk,
            unnameable,
        } = self.scan(index.keys().cloned())?;
        if !tracked_only && let Some(p) = unnameable.iter().find(|p| Self::matches(spec, p)) {
            bail!("can't add {p}: its name is not UTF-8 (rename or ignore it)");
        }
        self.check_spec(spec, index.keys().chain(disk.keys()).chain(base.keys()))?;
        let candidates: BTreeSet<String> = index
            .keys()
            .chain(disk.keys())
            .filter(|p| Self::matches(spec, p))
            .cloned()
            .collect();
        let pending = dot(&self.root).join("pending");
        std::fs::create_dir_all(&pending)?;
        let mut n = 0;
        for p in candidates {
            if tracked_only && !index.contains_key(&p) {
                continue;
            }
            let before = self.stage.get(&p).cloned();
            match disk.get(&p) {
                Some(d) => {
                    if base
                        .get(&p)
                        .is_some_and(|e| e.kind == d.kind && e.hash == d.hash)
                    {
                        self.stage.remove(&p);
                    } else {
                        if index.get(&p) != Some(d) || read_pending(&pending, &d.hash).is_none() {
                            // Snapshot the bytes now: later edits are not part of this stage.
                            let (kind, data) =
                                read_disk(&self.root.join(&p))?.context("file vanished")?;
                            let h = Hash::of(&data);
                            std::fs::write(pending.join(h.hex()), &data)?;
                            self.stage.insert(
                                p.clone(),
                                Staged::Put {
                                    kind: kind.into(),
                                    size: data.len() as u64,
                                    hash: h,
                                },
                            );
                        }
                    }
                }
                None => {
                    if base.contains_key(&p) {
                        self.stage.insert(p.clone(), Staged::Del);
                    } else {
                        self.stage.remove(&p);
                    }
                }
            }
            if disk.contains_key(&p) {
                // A file became a directory or the reverse: what the disk has no room for goes,
                // even if only the new path was named.
                let clash: Vec<String> = ancestors(&p)
                    .filter(|a| index.contains_key(*a))
                    .map(str::to_string)
                    .chain(under(&index, &p).cloned())
                    .collect();
                for q in clash {
                    if base.contains_key(&q) {
                        self.stage.insert(q, Staged::Del);
                    } else {
                        self.stage.remove(&q);
                    }
                }
            }
            if self.stage.get(&p) != before.as_ref() {
                n += 1;
            }
        }
        self.save_stage()?;
        Ok(n)
    }

    pub fn unstage(&mut self, spec: &[String]) -> Result<usize> {
        let _lock = self.lock()?;
        let before = self.stage.len();
        self.stage.retain(|p, _| !Self::matches(spec, p));
        self.save_stage()?;
        Ok(before - self.stage.len())
    }

    /// The hooks for this working copy (see `hooks`).
    pub fn hooks(&self) -> Hooks {
        let cfg = crate::config::Config::load(Some(&self.local.dir));
        Hooks::new(&cfg, &self.local.dir, &self.root)
            .with_env("BRANCH", self.head.branch.clone())
            .with_env("WORKTREE", self.root.to_string_lossy().to_string())
    }

    fn set_orig_head(&self, h: Option<Hash>) -> Result<()> {
        let p = dot(&self.root).join("ORIG_HEAD");
        match h {
            Some(h) => std::fs::write(p, format!("{}\n", h.hex()))?,
            None => {
                let _ = std::fs::remove_file(p);
            }
        }
        Ok(())
    }

    /// Commit the stage, which publishes it. Hooks: pre-commit (may restage with `pail add`),
    /// commit-msg (may rewrite the message), pre-publish (sees the written commit before the
    /// CAS), then post-rewrite (when the commit was replayed onto a newer head) and
    /// post-commit. `no_verify` skips the three that can refuse. Returns the final message.
    pub async fn commit(
        &mut self,
        message: &str,
        no_verify: bool,
    ) -> Result<(crate::repo::CommitOutcome, String)> {
        if self.stage.is_empty() {
            bail!("nothing staged (use `pail add <path>` or `pail commit -a`)");
        }
        let hooks = self.hooks();
        let mut message = message.to_string();
        if !no_verify {
            hooks.run("pre-commit", &[], None)?;
            // The hook may have staged (formatted files) or unstaged paths.
            self.stage = read_stage(&self.root)?;
            if self.stage.is_empty() {
                bail!("nothing staged after the pre-commit hook");
            }
            if hooks.find("commit-msg").is_some() {
                let f = dot(&self.root).join("COMMIT_EDITMSG");
                std::fs::write(&f, format!("{message}\n"))?;
                hooks.run("commit-msg", &[&f.to_string_lossy()], None)?;
                let edited = std::fs::read_to_string(&f)?;
                message = edited.trim_end_matches('\n').to_string();
                if message.trim().is_empty() {
                    bail!("the commit-msg hook left an empty message");
                }
            }
        }
        // From here to the new base, nobody else stages: what they staged would be taken off
        // the stage below without being in the commit.
        let lock = self.lock()?;
        if self.stage.is_empty() {
            bail!("nothing staged (use `pail add <path>` or `pail commit -a`)");
        }
        let base = self.base_entries().await?;
        let pending = dot(&self.root).join("pending");
        let mut inputs = vec![];
        let mut delta: Delta = BTreeMap::new();
        for (p, s) in &self.stage {
            match s {
                Staged::Put { kind, hash, .. } => {
                    let data = read_pending(&pending, hash).with_context(|| {
                        format!(
                            "the staged content of {p} is missing or damaged; `pail add` it again"
                        )
                    })?;
                    inputs.push(FileInput {
                        path: p.clone(),
                        kind: (*kind).into(),
                        data: Bytes::from(data),
                    });
                }
                Staged::Del => {
                    delta.insert(p.clone(), None);
                }
            }
        }
        // Content already in the store (moves, reverts to the base version) is reused. The
        // files' objects are stored with the commit's own, in one wave.
        let mut reuse: HashMap<Hash, Loc> =
            base.values().map(|e| (e.hash, e.loc.clone())).collect();
        let cfg = crate::config::Config::load(Some(&self.local.dir));
        // Amortized compaction: when the base's files sit in many small packs, move a bounded
        // part of them into the pack this commit uploads anyway (clean local files only).
        let settings = crate::amortize::Settings::from_config(&cfg);
        let own: Vec<&str> = self.stage.keys().map(String::as_str).collect();
        let moving = if !settings.enabled {
            vec![]
        } else {
            let root = self.repo.root_of(self.head.base).await?;
            let leaves = crate::amortize::Leaves::of(&self.repo.leaf_refs(root).await?.0);
            let cands = crate::amortize::candidates(&settings, base.values(), &own, &leaves);
            if cands.is_empty() {
                vec![]
            } else {
                let budget = settings.budget(crate::amortize::new_bytes(
                    inputs.iter().map(|i| i.data.len() as u64),
                ));
                let touched = crate::amortize::touched_leaves(&leaves, own.iter().copied());
                let dir = self.root.clone();
                tokio::task::spawn_blocking(move || {
                    crate::amortize::gather(&dir, &cands, &leaves, budget, touched)
                })
                .await?
            }
        };
        let who = cfg.identity("author")?;
        let date = now_date();
        let pre_publish = |p: &crate::repo::Publish| -> Result<()> {
            let line = format!("{} {} {}\n", p.branch, hooks::id(p.old), p.new.hex());
            hooks
                .run("pre-publish", &[&p.branch, "commit"], Some(line.as_bytes()))
                .map(|_| ())
        };
        let check: Option<crate::repo::PublishCheck> =
            if !no_verify && hooks.find("pre-publish").is_some() {
                Some(&pre_publish)
            } else {
                None
            };
        let out = loop {
            let (entries, relocs, uploads) =
                self.repo.prepare_files_moving(&inputs, &reuse, &moving);
            for e in entries {
                delta.insert(e.path.clone(), Some(e));
            }
            let committed = self
                .repo
                .commit_opts(
                    CommitRequest {
                        branch: self.head.branch.clone(),
                        base: self.head.base,
                        delta: delta.clone(),
                        author: who.clone(),
                        author_date: date.clone(),
                        committer: cfg.identity("committer")?,
                        committer_date: date.clone(),
                        message: message.clone(),
                        meta: BTreeMap::new(),
                    },
                    crate::repo::CommitOptions {
                        exact_base: false,
                        relocs,
                        check,
                        uploads,
                        known_head: match (&self.head.known, self.head.base) {
                            (Some(k), Some(base)) => Some(crate::repo::KnownHead {
                                commit: base,
                                version: k.version.clone(),
                                recent: k.recent.clone(),
                                lineage: self.head.lineage.clone(),
                            }),
                            _ => None,
                        },
                    },
                )
                .await;
            match committed {
                // The base left its branch and was collected: store all the content again.
                Err(e) if !reuse.is_empty() && e.is::<crate::repo::ReusedGoneError>() => {
                    reuse.clear()
                }
                done => break done?,
            }
        };
        // The commit is published: nothing below may make it look as if it were not.
        if let Err(e) = self.follow_commit(&out).await {
            self.stayed = Some(format!("{e:#}"));
        }
        // The committed snapshots are now shared content: hand them to the blob store so other
        // working copies clone them instead of fetching.
        if let Some(blobs) = &self.repo.blobs {
            for s in self.stage.values() {
                if let Staged::Put { hash, .. } = s {
                    let f = pending.join(hash.hex());
                    if f.exists() {
                        let _ = blobs.adopt(hash, &f);
                    }
                }
            }
        }
        self.stage.clear();
        self.save_stage()?;
        let _ = std::fs::remove_dir_all(&pending);
        drop(lock);
        if let Some(from) = out.replayed_from {
            hooks.notify(
                "post-rewrite",
                &["replay"],
                Some(format!("{} {}\n", from.hex(), out.commit.hex()).as_bytes()),
            );
        }
        hooks.notify("post-commit", &[], None);
        Ok((out, message))
    }

    /// Move this working copy to the commit it just published, bringing in what others changed
    /// since its base. The files move first and the base last, so that dying in between leaves
    /// a `sync` to do and not files that look like edits undoing the others' work. If local
    /// files are in the way, nothing moves.
    async fn follow_commit(&mut self, out: &crate::repo::CommitOutcome) -> Result<()> {
        let old_base = self.head.base;
        let parent = self.repo.commit_obj(&out.commit).await?.parent;
        self.rewritten = self.rewritten_to(&out.lineage, parent).await?;
        if parent != old_base {
            let from = self.repo.root_of(old_base).await?;
            let to = self.repo.root_of(parent).await?;
            let mut theirs: Vec<Change> = self.repo.diff(from, to).await?;
            theirs.retain(|c| !self.stage.contains_key(&c.path));
            let blocked = self.in_the_way(&self.status().await?, &theirs)?;
            if !blocked.is_empty() {
                bail!(
                    "others changed {}, which you have here too",
                    blocked.join(", ")
                );
            }
            self.apply_changes(&theirs).await?;
        }
        self.head.base = Some(out.commit);
        self.head.lineage = out.lineage.clone();
        // The version belongs to the ref at `out.head`; it is only a known head for this base
        // when the commit is the tip (not the middle of a combined batch).
        self.head.known = (out.head == out.commit).then(|| KnownRef {
            version: out.version.clone(),
            recent: out.recent.clone(),
        });
        self.save_head()?;
        if parent != old_base {
            self.set_orig_head(old_base)?;
        }
        Ok(())
    }

    /// Apply tree changes to disk and the stat cache.
    async fn apply_changes(&self, changes: &[Change]) -> Result<()> {
        check_changes(changes)?;
        let mut cache = self.load_statcache();
        let writes: Vec<Entry> = changes.iter().filter_map(|c| c.new.clone()).collect();
        for c in changes.iter().filter(|c| c.new.is_none()) {
            // An unsafe path that goes is only forgotten: it may be our own `.pail/config`.
            if check_path(&c.path).is_ok() {
                remove_disk(&self.root, &c.path)?;
            }
            cache.remove(&c.path);
        }
        let co = Checkout::for_repo(&self.repo);
        co.materialize(&self.repo, &self.root, &writes).await?;
        co.record(&mut cache, &writes);
        self.save_statcache(&cache)
    }

    /// Whether the disk holds `path` as `want` has it (None: not at all).
    fn disk_is(&self, path: &str, want: Option<&Entry>) -> Result<bool> {
        let there = lstat_in(&self.root, path)?.is_some_and(|md| !md.is_dir());
        let Some(want) = want else { return Ok(!there) };
        Ok(there
            && read_disk(&self.root.join(path))?
                .is_some_and(|(kind, data)| kind == want.kind && Hash::of(&data) == want.hash))
    }

    /// Paths whose local content applying `changes` would destroy: staged or edited files the
    /// changes touch, and untracked files (ignored ones too) where they put something. A path
    /// that is already as the changes leave it is not in the way, so a sync that died half-way
    /// is finished by the next one.
    fn in_the_way(&self, st: &Status, changes: &[Change]) -> Result<Vec<String>> {
        // First, or an unsafe path would be reported as a file to move away.
        check_changes(changes)?;
        let unstaged: HashSet<&str> = st.unstaged.iter().map(|(p, _)| p.as_str()).collect();
        let touched: HashSet<&str> = changes.iter().map(|c| c.path.as_str()).collect();
        // Tracked, unedited files that go: what replaces them is free to.
        let going: HashSet<&str> = changes
            .iter()
            .filter(|c| c.new.is_none())
            .map(|c| c.path.as_str())
            .filter(|p| !unstaged.contains(p) && !self.stage.contains_key(*p))
            .collect();
        let mut out = BTreeSet::new();
        for c in changes {
            let p = c.path.as_str();
            if c.new.is_none() && check_path(p).is_err() {
                continue; // it is left alone
            }
            let staged = self.stage.get(p);
            let staged_same = staged.is_none_or(|s| match (s, &c.new) {
                (Staged::Del, None) => true,
                (Staged::Put { kind, hash, .. }, Some(e)) => {
                    Kind::from(*kind) == e.kind && *hash == e.hash
                }
                _ => false,
            });
            if !staged_same {
                out.insert(p.to_string());
                continue;
            }
            if staged.is_some() || unstaged.contains(p) {
                if !self.disk_is(p, c.new.as_ref())? {
                    out.insert(p.to_string());
                }
                continue;
            }
            let (Some(new), None) = (&c.new, &c.old) else {
                continue;
            };
            // A new path. Files staged where its directories go, or under it, can't coexist.
            let puts = |q: &str| {
                !touched.contains(q) && matches!(self.stage.get(q), Some(Staged::Put { .. }))
            };
            out.extend(ancestors(p).filter(|a| puts(a)).map(str::to_string));
            out.extend(under(&self.stage, p).filter(|q| puts(q)).cloned());
            for a in ancestors(p) {
                match lstat_in(&self.root, a)? {
                    Some(md) if md.is_dir() => {}
                    Some(_) if !going.contains(a) => {
                        out.insert(a.to_string());
                        break;
                    }
                    _ => break,
                }
            }
            match lstat_in(&self.root, p)? {
                None => {}
                Some(md) if md.is_dir() => {
                    for f in files_under(&self.root, p)? {
                        if !going.contains(f.as_str()) {
                            out.insert(f);
                        }
                    }
                }
                // On a case-insensitive disk a case-only rename finds the old file here.
                Some(_) if going.iter().any(|g| g.to_lowercase() == p.to_lowercase()) => {}
                Some(_) => {
                    if !self.disk_is(p, Some(new))? {
                        out.insert(p.to_string());
                    }
                }
            }
        }
        Ok(out.into_iter().collect())
    }

    /// Switch the working copy to another branch. Requires a clean working copy.
    pub async fn switch(&mut self, branch: &str) -> Result<usize> {
        let lock = self.lock()?;
        let r = self
            .repo
            .read_ref_value(branch)
            .await?
            .with_context(|| format!("branch {branch} not found"))?;
        // A branch at this working copy's base (`switch -c`, or a branch that has not moved)
        // changes no file, so local changes and the stage come along, as with Git.
        if Some(r.0.commit) == self.head.base {
            let prev = self.head.base;
            self.head = Head::at(branch, Some(r), None);
            self.save_head()?;
            self.set_orig_head(prev)?;
            return Ok(0);
        }
        let st = self.status().await?;
        let target = r.0.commit;
        let from = self.repo.root_of(self.head.base).await?;
        let to = self.repo.root_of(Some(target)).await?;
        let changes = self.repo.diff(from, to).await?;
        let blocked = self.in_the_way(&st, &changes)?;
        // Edits the branch has already are what an interrupted switch to it left.
        let touched: HashSet<&str> = changes.iter().map(|c| c.path.as_str()).collect();
        if !st.staged.is_empty()
            || st
                .unstaged
                .iter()
                .any(|(p, _)| !touched.contains(p.as_str()) || blocked.contains(p))
        {
            bail!("working copy has changes; commit them or `pail restore` first");
        }
        if !blocked.is_empty() {
            bail!(
                "switch would overwrite untracked files (move them away first): {}",
                blocked.join(", ")
            );
        }
        self.apply_changes(&changes).await?;
        let prev = self.head.base;
        self.head = Head::at(branch, Some(r), None);
        self.save_head()?;
        self.set_orig_head(prev)?;
        drop(lock);
        self.hooks().notify(
            "post-checkout",
            &[&hooks::id(prev), &target.hex(), "1"],
            None,
        );
        Ok(changes.len())
    }

    /// Whether the branch, now at `tip` with lineage `to`, was rewritten since this working
    /// copy's base: a later epoch whose history no longer contains the base.
    async fn rewritten_to(
        &self,
        to: &crate::objects::Lineage,
        tip: Option<Hash>,
    ) -> Result<Option<Rewritten>> {
        let (Some(base), Some(tip)) = (self.head.base, tip) else {
            return Ok(None);
        };
        if *to == self.head.lineage || self.repo.is_ancestor(base, tip).await? {
            return Ok(None);
        }
        let branch = &self.head.branch;
        let successor = self
            .repo
            .successor(branch, base, &self.head.lineage, to)
            .await?;
        let last = match &to.rewrite {
            Some(id) => self.repo.read_rewrite(branch, id).await.ok(),
            None => None,
        };
        Ok(Some(Rewritten {
            branch: branch.clone(),
            from: self.head.lineage.clone(),
            to: to.clone(),
            base: Some(base),
            successor,
            by: last.as_ref().map(|r| r.by.clone()).unwrap_or_default(),
            op: last.map(|r| r.op).unwrap_or_default(),
        }))
    }

    /// Fast-forward the base to the branch head, updating untouched files on disk. After a
    /// rewrite of the branch, the files move from the old base's tree to the new head's the
    /// same way (local changes come along, clashes refuse), and `rewritten` says so.
    pub async fn sync(&mut self) -> Result<usize> {
        let lock = self.lock()?;
        let r = self
            .repo
            .read_ref_value(&self.head.branch)
            .await?
            .with_context(|| format!("branch {} not found", self.head.branch))?;
        let head = r.0.commit;
        self.rewritten = self.rewritten_to(&r.0.lineage, Some(head)).await?;
        if Some(head) == self.head.base {
            self.head = Head::at(&self.head.branch.clone(), Some(r), None);
            self.save_head()?;
            return Ok(0);
        }
        let st = self.status().await?;
        let from = self.repo.root_of(self.head.base).await?;
        let to = self.repo.root_of(Some(head)).await?;
        let changes = self.repo.diff(from, to).await?;
        let clash = self.in_the_way(&st, &changes)?;
        if !clash.is_empty() {
            bail!(
                "sync would overwrite local changes in: {}",
                clash.join(", ")
            );
        }
        self.apply_changes(&changes).await?;
        let old = self.head.base;
        self.head.base = Some(head);
        self.head.known = Some(KnownRef {
            version: r.1,
            recent: r.0.recent,
        });
        self.head.lineage = r.0.lineage;
        self.save_head()?;
        // What was staged exactly as the new base has it is no change any more.
        let staged = self.stage.len();
        for c in &changes {
            self.stage.remove(&c.path);
        }
        if self.stage.len() != staged {
            self.save_stage()?;
        }
        self.set_orig_head(old)?;
        drop(lock);
        self.hooks()
            .notify("post-sync", &[&hooks::id(old), &head.hex()], None);
        Ok(changes.len())
    }

    /// Discard unstaged changes for the selected paths (restore from the stage or base).
    pub async fn restore(&mut self, spec: &[String]) -> Result<usize> {
        let _lock = self.lock()?;
        let base = self.base_entries().await?;
        let index = self.index_view(&base);
        let disk = self.scan(index.keys().cloned())?.files;
        self.check_spec(spec, index.keys().chain(base.keys()))?;
        let pending = dot(&self.root).join("pending");
        let mut fetch = vec![];
        let mut n = 0;
        for (p, f) in index.iter().filter(|(p, _)| Self::matches(spec, p)) {
            if disk.get(p) == Some(f) {
                continue;
            }
            n += 1;
            match self.stage.get(p) {
                Some(Staged::Put { kind, hash, .. }) => write_disk(
                    &self.root,
                    p,
                    (*kind).into(),
                    &read_pending(&pending, hash).with_context(|| {
                        format!(
                            "the staged content of {p} is missing or damaged; `pail unstage` it first"
                        )
                    })?,
                )?,
                _ => fetch.push(base[p].clone()),
            }
        }
        for p in disk
            .keys()
            .filter(|p| Self::matches(spec, p) && !index.contains_key(*p))
        {
            if base.contains_key(p) {
                remove_disk(&self.root, p)?; // staged deletion
                n += 1;
            }
        }
        Checkout::for_repo(&self.repo)
            .materialize(&self.repo, &self.root, &fetch)
            .await?;
        Ok(n)
    }
}

fn normalize(p: &Path) -> PathBuf {
    let mut out = PathBuf::new();
    for c in p.components() {
        match c {
            std::path::Component::ParentDir => {
                out.pop();
            }
            std::path::Component::CurDir => {}
            c => out.push(c),
        }
    }
    out
}
