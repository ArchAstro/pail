//! Garbage collection: take the exclusive lease (waiting for writers to finish; see
//! `lease`), mark everything reachable from refs (and reflog entries) and what open or
//! sealed drafts name (`draft`), then delete
//! unreferenced immutable objects older than a grace period. The lease keeps commits from
//! running meanwhile: one can reuse an old stored object without rewriting it, so no age
//! tells gc that an in-flight commit needs it (`verify/gc.qnt`). The grace period spares
//! objects written outside any lease.
//! Packs are deleted only when no live entry points into them (no repacking: entry
//! locations are part of page hashes).

use std::collections::HashSet;

use anyhow::{Context, Result};

use crate::hash::Hash;
use crate::lease::Lease;
use crate::manifest::{Loc, Page};
use crate::repo::Repo;

#[derive(Debug, Default)]
pub struct GcReport {
    pub live_commits: usize,
    pub live_pages: usize,
    pub live_packs: usize,
    pub live_chunks: usize,
    pub deleted: Vec<String>,
    pub bytes_freed: u64,
    pub kept_young: usize,
}

pub struct GcOptions {
    pub grace_secs: i64,
    /// Report what would go, deleting nothing (and taking no lease).
    pub dry_run: bool,
    /// How long to wait for writers to finish.
    pub wait: std::time::Duration,
    /// The time, in unix seconds, that object ages are measured from (default: now).
    pub now: Option<i64>,
}

pub async fn gc(repo: &Repo, grace_secs: i64, dry_run: bool) -> Result<GcReport> {
    gc_with(
        repo,
        &GcOptions {
            grace_secs,
            dry_run,
            wait: std::time::Duration::from_secs(600),
            now: None,
        },
    )
    .await
}

pub async fn gc_with(repo: &Repo, opts: &GcOptions) -> Result<GcReport> {
    if opts.dry_run {
        return sweep(repo, opts, None).await;
    }
    let lease = Lease::exclusive(&repo.store, opts.wait).await?;
    let report = gc_under(repo, opts, &lease).await;
    let released = lease.release().await;
    let report = report?;
    released?;
    Ok(report)
}

/// [`gc_with`] under a lease the caller took (`Lease::exclusive`) and will release.
pub async fn gc_under(repo: &Repo, opts: &GcOptions, lease: &Lease) -> Result<GcReport> {
    sweep(repo, opts, Some(lease)).await
}

/// What gc keeps: everything the refs, the reflog and the live drafts reach.
#[derive(Debug, Default)]
pub struct Live {
    pub commits: HashSet<String>,
    pub pages: HashSet<String>,
    pub packs: HashSet<String>,
    pub chunks: HashSet<String>,
}

impl Live {
    fn of(&self, prefix: &str) -> &HashSet<String> {
        match prefix {
            "commits/" => &self.commits,
            "pages/" => &self.pages,
            "packs/" => &self.packs,
            _ => &self.chunks,
        }
    }

    fn add_loc(&mut self, loc: &Loc) {
        match loc {
            Loc::Pack { pack, .. } => {
                self.packs.insert(pack.hex());
            }
            Loc::Chunks(cs) => self.chunks.extend(cs.iter().map(|c| c.hash.hex())),
            Loc::Inline(_) | Loc::Unresolved => {}
        }
    }
}

/// The kinds of object gc sweeps, in the order it sweeps them.
pub const SWEPT: [&str; 4] = ["commits/", "pages/", "packs/", "chunks/"];

/// Mark: walk the refs and reflog records to every commit, page, pack and chunk they reach,
/// and add the contents an open or sealed draft names (`verify/drafts/drafts.qnt`: a draft's
/// uploads are named by no commit until it is published).
pub async fn mark(repo: &Repo) -> Result<Live> {
    let mut roots: Vec<Hash> = repo
        .list_refs()
        .await?
        .into_iter()
        .map(|(_, h)| h)
        .collect();
    for o in repo.store.list_meta("reflog/").await? {
        // A record gc cannot read stops it, as a ref or a draft does: skipping one would
        // delete the history it keeps.
        let (branch, id) = o
            .key
            .strip_prefix("reflog/")
            .and_then(|k| k.rsplit_once('/'))
            .with_context(|| format!("{} is not a rewrite record", o.key))?;
        let r = repo.read_rewrite(branch, id).await?;
        roots.extend([r.old, r.new]);
    }

    let mut commits = HashSet::new();
    let mut tree_roots = vec![];
    for r in roots {
        let mut cur = Some(r);
        while let Some(h) = cur {
            if !commits.insert(h) {
                break;
            }
            let c = repo.commit_obj(&h).await?;
            tree_roots.push(c.root);
            cur = c.parent;
        }
    }

    let mut live = Live::default();
    let mut pages = HashSet::new();
    let mut stack = tree_roots;
    while let Some(h) = stack.pop() {
        if !pages.insert(h) {
            continue;
        }
        match &*repo.page(&h).await? {
            Page::Node { children, .. } => stack.extend(children.iter().map(|c| c.hash)),
            Page::Leaf(entries) => {
                for e in entries {
                    live.add_loc(&e.loc);
                }
            }
        }
    }
    for e in crate::draft::live_entries(repo).await? {
        live.add_loc(&e.loc);
    }
    live.commits = commits.iter().map(|h| h.hex()).collect();
    live.pages = pages.iter().map(|h| h.hex()).collect();
    Ok(live)
}

/// The objects under `prefix` (one of [`SWEPT`]) that `live` does not keep and that are
/// older than the grace period at `now`.
pub async fn doomed(
    repo: &Repo,
    prefix: &str,
    live: &Live,
    now: i64,
    grace_secs: i64,
    report: &mut GcReport,
) -> Result<Vec<crate::store::ObjInfo>> {
    let keep = live.of(prefix);
    let mut out = vec![];
    for o in repo.store.list_meta(prefix).await? {
        // Anything but pail's own objects (64 hex digits, and `.pack` on a pack) is not gc's
        // to judge: it cannot have marked it.
        let name = o.key.strip_prefix(prefix);
        let name = match prefix {
            "packs/" => name.and_then(|n| n.strip_suffix(".pack")),
            _ => name,
        };
        let Some(name) = name.filter(|n| Hash::from_hex(n).is_ok_and(|h| h.hex() == **n)) else {
            continue;
        };
        if keep.contains(name) {
            continue;
        }
        if now - o.modified < grace_secs {
            report.kept_young += 1;
            continue;
        }
        out.push(o);
    }
    Ok(out)
}

/// Delete one doomed object, checking the lease first (see [`sweep`]).
pub async fn delete(repo: &Repo, lease: Option<&Lease>, key: &str) -> Result<()> {
    if let Some(lease) = lease {
        lease.check()?;
    }
    repo.store.delete(key).await
}

/// The time gc judges ages by.
pub fn now_of(opts: &GcOptions) -> Result<i64> {
    Ok(match opts.now {
        Some(now) => now,
        None => std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)?
            .as_secs() as i64,
    })
}

/// Mark, then delete. Under a `lease`, each delete first checks it ([`Lease::check`]): a gc
/// that stalled (a long pause, a slow listing) may have lost its lease without knowing it,
/// if the others stopped seeing it, took shared ones and reused objects it had marked
/// unreachable. Its marks are stale then, so it deletes nothing more
/// (`verify/gc.qnt`, `staleGcRefusesToDeleteRun`).
async fn sweep(repo: &Repo, opts: &GcOptions, lease: Option<&Lease>) -> Result<GcReport> {
    let (grace_secs, dry_run) = (opts.grace_secs, opts.dry_run);
    let live = mark(repo).await?;
    let now = now_of(opts)?;
    let mut report = GcReport {
        live_commits: live.commits.len(),
        live_pages: live.pages.len(),
        live_packs: live.packs.len(),
        live_chunks: live.chunks.len(),
        ..Default::default()
    };
    // Each kind is listed, then its doomed objects deleted, before the next is listed.
    for prefix in SWEPT {
        for o in doomed(repo, prefix, &live, now, grace_secs, &mut report).await? {
            if !dry_run {
                delete(repo, lease, &o.key).await?;
            }
            report.bytes_freed += o.size;
            report.deleted.push(o.key);
        }
    }
    Ok(report)
}
