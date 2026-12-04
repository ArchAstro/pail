//! `pail fsck`: check that everything the branches, rewrite records and drafts reach is stored
//! and is what its name says.
//!
//! Always: every commit and page is read back from the store (no cache) and checked against its
//! hash, the counts and keys a parent records against its child, what a ref records about its
//! commit, and every pack and chunk for being there, with the ranges files name inside it. Also
//! paths that no checkout writes, and at the branches' heads a file and a directory of one name.
//! With `contents`, every pack and chunk is read too, and every file checked against its hash.
//!
//! It writes nothing and takes no lease, so a reader can run it. Roots are read before the
//! objects are listed, and writers store objects before they name them, so commits landing
//! meanwhile are no problem; a branch deleted and collected meanwhile may look like one.

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};

use anyhow::{Context, Result, ensure};

use crate::draft::DraftDoc;
use crate::format::decode;
use crate::hash::Hash;
use crate::manifest::{Entry, Loc, Page, build_page, decode_stored_page};
use crate::objects::{Commit, RefValue, Rewrite, commit_key, page_key};
use crate::pack::{chunk_key, decode_blob, pack_key};
use crate::repo::{PARALLELISM, Repo, bad_path, dirs_of, run_unordered};
use crate::rev::{STORE_HEAD_KEY, StoreHead};
use crate::store::Store;

#[derive(Debug, Default)]
pub struct Report {
    pub refs: usize,
    pub commits: usize,
    pub pages: usize,
    pub packs: usize,
    pub chunks: usize,
    /// Bytes of packs and chunks read (with `contents`).
    pub bytes_read: u64,
    pub problems: Vec<String>,
}

impl Report {
    fn note(&mut self, what: &str, r: Result<()>) {
        if let Err(e) = r {
            self.problems.push(format!("{what}: {e:#}"));
        }
    }
}

/// What a commit says that others can be checked against.
struct CommitFacts {
    parent: Option<Hash>,
    root: Hash,
    generation: u64,
    files: u64,
    bytes: u64,
}

/// What a page holds, as a parent records it.
#[derive(Default)]
struct PageFacts {
    level: u8,
    key: String,
    files: u64,
    bytes: u64,
    children: Vec<(String, Hash, u64, u64)>,
}

/// The part of a pack one file is: offset, stored length, size, content hash.
type Blob = (u64, u64, u64, Hash);

pub async fn fsck(store: &Store, contents: bool) -> Result<Report> {
    let mut out = Report::default();
    for (key, _) in store.list("locks/").await? {
        crate::format::check_marker(&key)?;
    }
    if let Some((data, _)) = store.get_opt(STORE_HEAD_KEY).await? {
        let head = decode::<StoreHead>(STORE_HEAD_KEY, &data);
        out.note(STORE_HEAD_KEY, head.map(|_| ()));
    }

    // Roots.
    let mut refs: Vec<(String, RefValue)> = vec![];
    let mut roots: Vec<(String, Hash)> = vec![];
    let mut entries: Vec<(String, Entry)> = vec![];
    for (key, data) in read_all(store, &["refs/"]).await? {
        match decode::<RefValue>(&key, &data) {
            Ok(r) => {
                roots.push((key.clone(), r.commit));
                refs.push((key, r));
            }
            Err(e) => out.note(&key, Err(e)),
        }
    }
    out.refs = refs.len();
    for (key, data) in read_all(store, &["reflog/", "drafts/"]).await? {
        if key.starts_with("reflog/") {
            match decode::<Rewrite>(&key, &data) {
                Ok(r) => roots.extend([(key.clone(), r.old), (key, r.new)]),
                Err(e) => out.note(&key, Err(e)),
            }
            continue;
        }
        match decode::<DraftDoc>(&key, &data) {
            Ok(d) if d.is_live() => entries.extend(
                d.delta()
                    .into_values()
                    .flatten()
                    .map(|e| (format!("{key}: {}", e.path), e)),
            ),
            Ok(_) => {}
            Err(e) => out.note(&key, Err(e)),
        }
    }

    // Commits: all of them at once, rather than one round trip after another down a history.
    let listed = store.list("commits/").await?;
    let read = run_unordered(
        listed
            .iter()
            .filter_map(|(k, _)| Hash::from_hex(k.strip_prefix("commits/")?).ok())
            .map(|h| async move { Ok((h, commit_facts(store, h).await)) })
            .collect(),
        PARALLELISM,
    )
    .await?;
    let mut commits: HashMap<Hash, Result<CommitFacts>> = read.into_iter().collect();
    let mut live: HashMap<Hash, CommitFacts> = HashMap::new();
    let mut seen = HashSet::new();
    let mut trees: Vec<(String, Hash)> = vec![];
    for (from, root) in roots {
        let mut from = from;
        let mut at = Some(root);
        while let Some(h) = at.filter(|h| seen.insert(*h)) {
            let facts = commits
                .remove(&h)
                .unwrap_or_else(|| Err(anyhow::anyhow!("not stored")));
            match facts {
                Ok(c) => {
                    from = commit_key(&h);
                    trees.push((from.clone(), c.root));
                    at = c.parent;
                    live.insert(h, c);
                }
                Err(e) => {
                    out.note(&format!("{} (named by {from})", commit_key(&h)), Err(e));
                    at = None;
                }
            }
        }
    }
    out.commits = live.len();
    for (h, c) in &live {
        let want = match c.parent {
            None => Some(0),
            Some(p) => live.get(&p).map(|p| p.generation + 1),
        };
        if want.is_some_and(|w| w != c.generation) {
            out.problems
                .push(format!("{}: wrong generation", commit_key(h)));
        }
    }
    for (key, r) in &refs {
        let Some(c) = live.get(&r.commit) else {
            continue;
        };
        if r.root.is_some_and(|x| x != c.root) || r.generation.is_some_and(|g| g != c.generation) {
            out.problems
                .push(format!("{key}: its root or generation is not its commit's"));
        }
    }

    // Pages, a level at a time.
    let mut pages: HashMap<Hash, PageFacts> = HashMap::new();
    let mut asked = HashSet::new();
    let mut wave = trees;
    while !wave.is_empty() {
        wave.retain(|(_, h)| asked.insert(*h));
        let read = run_unordered(
            std::mem::take(&mut wave)
                .into_iter()
                .map(|(from, h)| async move { Ok((from, h, read_page(store, h).await)) })
                .collect(),
            PARALLELISM,
        )
        .await?;
        for (from, h, page) in read {
            let key = page_key(&h);
            match page {
                Ok((facts, es)) => {
                    wave.extend(facts.children.iter().map(|c| (key.clone(), c.1)));
                    entries.extend(es.into_iter().map(|e| (format!("{key}: {}", e.path), e)));
                    pages.insert(h, facts);
                }
                Err(e) => out.note(&format!("{key} (named by {from})"), Err(e)),
            }
        }
    }
    out.pages = pages.len();
    for (h, p) in &pages {
        for (key, child, files, bytes) in &p.children {
            let Some(c) = pages.get(child) else { continue };
            if (key, *files, *bytes, p.level) != (&c.key, c.files, c.bytes, c.level + 1) {
                out.problems.push(format!(
                    "{}: what it says of {} is wrong",
                    page_key(h),
                    page_key(child)
                ));
            }
        }
    }
    for (h, c) in &live {
        if let Some(p) = pages.get(&c.root)
            && (p.files, p.bytes) != (c.files, c.bytes)
        {
            out.problems
                .push(format!("{}: wrong file or byte count", commit_key(h)));
        }
    }

    for (what, e) in &entries {
        if let Some(why) = bad_path(&e.path) {
            out.problems.push(format!("{what}: the path {why}"));
        }
    }
    let repo = Repo::with_store(store.clone(), None);
    let mut heads = HashSet::new();
    for (key, r) in &refs {
        let Some(c) = live.get(&r.commit).filter(|c| heads.insert(c.root)) else {
            continue;
        };
        // One that does not read is reported above.
        let Ok(tree) = repo.entries(c.root).await else {
            continue;
        };
        let files: HashSet<&str> = tree.iter().map(|e| e.path.as_str()).collect();
        let clashes: BTreeSet<&str> = tree
            .iter()
            .flat_map(|e| dirs_of(&e.path))
            .filter(|d| files.contains(d))
            .collect();
        for path in clashes {
            out.problems
                .push(format!("{key}: {path} is both a file and a directory"));
        }
    }

    // What files name.
    let mut sizes: HashMap<String, u64> = HashMap::new();
    for prefix in ["packs/", "chunks/"] {
        sizes.extend(store.list(prefix).await?);
    }
    let mut packs: BTreeMap<Hash, HashSet<Blob>> = BTreeMap::new();
    let mut chunks: HashSet<Hash> = HashSet::new();
    let mut chunked: HashMap<Hash, Entry> = HashMap::new();
    let mut missing: BTreeMap<String, String> = BTreeMap::new();
    for (what, e) in entries {
        match &e.loc {
            Loc::Inline(b) => out.note(&what, check_bytes(b, e.size, &e.hash)),
            Loc::Pack { pack, off, len } => {
                let key = pack_key(pack);
                match sizes.get(&key) {
                    None => {
                        missing.entry(key).or_insert(what);
                    }
                    Some(size) if off.checked_add(*len).is_none_or(|end| end > *size) => out
                        .problems
                        .push(format!("{what}: its range is outside {key}")),
                    Some(_) => {
                        packs
                            .entry(*pack)
                            .or_default()
                            .insert((*off, *len, e.size, e.hash));
                    }
                }
            }
            Loc::Chunks(cs) => {
                let mut whole = true;
                for c in cs {
                    let key = chunk_key(&c.hash);
                    if sizes.contains_key(&key) {
                        chunks.insert(c.hash);
                    } else {
                        whole = false;
                        missing.entry(key).or_insert(what.clone());
                    }
                }
                if cs.iter().map(|c| c.len as u128).sum::<u128>() != e.size as u128 {
                    out.problems
                        .push(format!("{what}: its chunks are not its size"));
                } else if whole {
                    chunked.insert(e.hash, e);
                }
            }
            Loc::Unresolved => out.problems.push(format!("{what}: names no location")),
        }
    }
    for (key, what) in missing {
        out.problems
            .push(format!("{key} (named by {what}): not stored"));
    }
    out.packs = packs.len();
    out.chunks = chunks.len();
    if !contents {
        return Ok(out);
    }

    // Contents. Few at a time: a pack is up to 64 MiB.
    let checked = run_unordered(
        packs
            .into_iter()
            .map(|(h, blobs)| async move { Ok(check_pack(store, h, blobs).await) })
            .collect(),
        4,
    )
    .await?;
    for (bytes, problems) in checked {
        out.bytes_read += bytes;
        out.problems.extend(problems);
    }
    for e in chunked.into_values() {
        out.bytes_read += e.size;
        out.note(
            &format!("file {} ({})", e.path, e.hash),
            repo.read_files(std::slice::from_ref(&e)).await.map(|_| ()),
        );
    }
    Ok(out)
}

async fn read_all(store: &Store, prefixes: &[&str]) -> Result<Vec<(String, bytes::Bytes)>> {
    let mut keys = vec![];
    for p in prefixes {
        keys.extend(store.list(p).await?);
    }
    let read = run_unordered(
        keys.into_iter()
            .map(|(k, _)| async move {
                // One deleted since the listing is no problem.
                Ok(store.get_opt(&k).await?.map(|(b, _)| (k, b)))
            })
            .collect(),
        PARALLELISM,
    )
    .await?;
    let mut read: Vec<_> = read.into_iter().flatten().collect();
    read.sort_by(|a, b| a.0.cmp(&b.0));
    Ok(read)
}

async fn commit_facts(store: &Store, h: Hash) -> Result<CommitFacts> {
    let c = Commit::decode(&h, &store.get(&commit_key(&h)).await?)?;
    Ok(CommitFacts {
        parent: c.parent,
        root: c.root,
        generation: c.generation,
        files: c.files,
        bytes: c.bytes,
    })
}

async fn read_page(store: &Store, h: Hash) -> Result<(PageFacts, Vec<Entry>)> {
    let empty = build_page(Page::Leaf(vec![]));
    let page = if h == empty.hash {
        empty.page // known, and not stored
    } else {
        decode_stored_page(&h, &store.get(&page_key(&h)).await?)?
    };
    let level = page.level();
    Ok(match page {
        Page::Leaf(es) => {
            ensure!(
                es.windows(2).all(|w| w[0].path < w[1].path),
                "its paths are not in order"
            );
            let facts = PageFacts {
                level,
                key: es.last().map(|e| e.path.clone()).unwrap_or_default(),
                files: es.len() as u64,
                bytes: es.iter().fold(0, |n, e| n.saturating_add(e.size)),
                children: vec![],
            };
            (facts, es)
        }
        Page::Node { children, .. } => {
            ensure!(
                !children.is_empty() && children.windows(2).all(|w| w[0].key < w[1].key),
                "its children are not in order"
            );
            let facts = PageFacts {
                level,
                key: children[children.len() - 1].key.clone(),
                files: children.iter().fold(0, |n, c| n.saturating_add(c.files)),
                bytes: children.iter().fold(0, |n, c| n.saturating_add(c.bytes)),
                children: children
                    .into_iter()
                    .map(|c| (c.key, c.hash, c.files, c.bytes))
                    .collect(),
            };
            (facts, vec![])
        }
    })
}

fn check_bytes(b: &[u8], size: u64, hash: &Hash) -> Result<()> {
    ensure!(
        b.len() as u64 == size && Hash::of(b) == *hash,
        "does not match its hash"
    );
    Ok(())
}

/// Read a whole pack: its own hash, then each file in it.
async fn check_pack(store: &Store, h: Hash, blobs: HashSet<Blob>) -> (u64, Vec<String>) {
    let key = pack_key(&h);
    let data = match store.get(&key).await {
        Ok(d) => d,
        Err(e) => return (0, vec![format!("{key}: {e:#}")]),
    };
    let mut problems = vec![];
    if Hash::of(&data) != h {
        problems.push(format!("{key}: does not match its hash"));
    }
    for (off, len, size, hash) in blobs {
        let r = data
            .get(off as usize..(off + len) as usize)
            .context("cut short")
            .and_then(|b| decode_blob(b, size))
            .and_then(|raw| check_bytes(&raw, size, &hash));
        if let Err(e) = r {
            problems.push(format!("{key}: file {hash} at {off}: {e:#}"));
        }
    }
    (data.len() as u64, problems)
}
