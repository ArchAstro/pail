//! Drafts: unpublished changes to a branch, kept in the store so that any process can read
//! and extend them, then published onto the branch as one commit. The protocol and its
//! properties are `verify/drafts/drafts.qnt`; `tests/drafts_refinement.rs` runs this code
//! against its scenarios.
//!
//! ```text
//! drafts/<branch>/<id>   the draft: base commit, change list, state, written only by
//!                        compare-and-swap (`rev` counts the writes, so no two are alike)
//! packs/, chunks/        what an edit's files hold, uploaded create-only before the draft
//!                        write that names them
//! ```
//!
//! - **Edit**: take the shared write lease, upload the files, read the draft, write it with
//!   the change applied (re-read on a lost swap), release. The lease keeps gc from deleting
//!   an upload that reused an old object before the draft names it; gc then keeps what an
//!   open or sealed draft names ([`live_entries`]). No draft yet (or a discarded one): the
//!   write starts one on the branch's head, under a fresh nonce.
//! - **Publish**: seal the draft (`Sealed`: edits are refused from here), commit its change
//!   list onto its base only ([`CommitOptions::exact_base`]) with the marker
//!   `pail.draft = <branch>/<id>#<nonce>.<seal>`, then mark it `Published`. The head moved:
//!   the marker between the base and the head means the seal landed; else a path of the
//!   change list changed since the base is a conflict (the draft is opened again); else
//!   reseal onto the head and commit again. A publish that finds a sealed draft resumes it,
//!   so a crashed publish is finished by the next one; one whose seal is no longer the
//!   draft's (resealed, reopened or published by another) starts over. Landing only onto the
//!   base makes each seal land at most once: the ref's compare-and-swap is the fence. A seal
//!   is named by the draft's nonce and its count, so it is unique across incarnations.
//! - **Rebase**: move an open draft's base to the branch's head. After a conflict the person
//!   fixes the files (edits) and rebases: the change list then applies to the head.
//! - **Discard**: write an open draft `Discarded` (stores have no conditional delete). A
//!   sealed one cannot be: its publish may still commit what it names. An edit after a
//!   discard or a publish starts a new draft (a new nonce) under the same id.

use std::collections::{BTreeMap, HashMap};

use anyhow::{Context, Result, bail};
use bytes::Bytes;
use serde::{Deserialize, Serialize};

use crate::hash::Hash;
use crate::lease::Writing;
use crate::manifest::{Entry, Kind};
use crate::objects::FileState;
use crate::repo::{
    CommitFields, CommitOptions, CommitRequest, ConflictError, Delta, FileInput, HeadMovedError,
    Repo,
};
use crate::store::{Cas, Version};

/// The commit meta key naming the draft seal a commit published.
pub const MARKER_META: &str = "pail.draft";

pub fn draft_key(branch: &str, id: &str) -> String {
    format!("drafts/{branch}/{id}")
}

/// A path in a draft: relative, `/`-separated, no empty, `.` or `..` segment, not in a
/// `.pail` or `.git`.
pub fn validate_path(path: &str) -> Result<()> {
    match crate::repo::bad_path(path) {
        Some(why) => bail!("invalid path {path:?}: it {why}"),
        None => Ok(()),
    }
}

/// A draft id is one path segment of letters, digits, `.`, `_` and `-`.
pub fn validate_id(id: &str) -> Result<()> {
    anyhow::ensure!(
        !id.is_empty()
            && id != "."
            && id != ".."
            && id
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || "._-".contains(c)),
        "invalid draft id {id:?}: use letters, digits, '.', '_' and '-'"
    );
    Ok(())
}

#[derive(Serialize, Deserialize, Clone, Debug, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "lowercase")]
pub enum DraftState {
    Open,
    /// Being published under seal `seal`: edits are refused.
    Sealed {
        seal: u64,
    },
    Published {
        seal: u64,
        commit: Hash,
    },
    Discarded,
}

/// The stored draft.
#[derive(Serialize, Deserialize, Clone, Debug, PartialEq, Eq)]
pub struct DraftDoc {
    /// Random per incarnation: a draft discarded and started again under the same id never
    /// reuses a marker of the one before.
    pub nonce: String,
    /// Writes so far.
    pub rev: u64,
    /// The commit the change list was made against (None: the branch had no commit).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<Hash>,
    /// Path → the file it becomes (None: deleted).
    pub changes: BTreeMap<String, Option<FileState>>,
    #[serde(flatten)]
    pub state: DraftState,
    /// Seals issued so far in this incarnation.
    pub seals: u64,
}

impl DraftDoc {
    pub fn delta(&self) -> Delta {
        self.changes
            .iter()
            .map(|(p, f)| (p.clone(), f.as_ref().map(|f| f.entry(p))))
            .collect()
    }

    pub fn marker(&self, branch: &str, id: &str, seal: u64) -> String {
        format!("{branch}/{id}#{}.{seal}", self.nonce)
    }

    /// Whether gc must keep what it names: open or sealed.
    pub fn is_live(&self) -> bool {
        matches!(self.state, DraftState::Open | DraftState::Sealed { .. })
    }

    /// Discarded, published, or never written: an edit starts a new draft.
    fn is_none(d: &Option<(DraftDoc, Version)>) -> bool {
        d.as_ref().is_none_or(|(d, _)| {
            matches!(
                d.state,
                DraftState::Discarded | DraftState::Published { .. }
            )
        })
    }

    /// Sealed under `seal` of incarnation `nonce`: the publish holding that seal is still
    /// the draft's.
    fn sealed_as(d: &Option<(DraftDoc, Version)>, nonce: &str, seal: u64) -> bool {
        matches!(d, Some((d, _)) if d.nonce == nonce && d.state == DraftState::Sealed { seal })
    }

    fn encode(&self) -> Bytes {
        Bytes::from(serde_json::to_vec(self).expect("a draft serializes"))
    }
}

/// Refused: the draft is not in a state that allows the operation.
#[derive(Debug, thiserror::Error)]
#[error("draft {id} is {state}")]
pub struct NotOpenError {
    pub id: String,
    pub state: String,
}

fn state_name(d: &Option<(DraftDoc, Version)>) -> String {
    match d {
        None => "not there".into(),
        Some((d, _)) => match d.state {
            DraftState::Open => "open".into(),
            DraftState::Sealed { .. } => "being published".into(),
            DraftState::Published { .. } => "published".into(),
            DraftState::Discarded => "discarded".into(),
        },
    }
}

/// A draft of a branch.
#[derive(Clone)]
pub struct Draft<'r> {
    pub repo: &'r Repo,
    pub branch: String,
    pub id: String,
}

impl<'r> Draft<'r> {
    pub fn new(repo: &'r Repo, branch: &str, id: &str) -> Result<Draft<'r>> {
        crate::objects::validate_branch(branch)?;
        validate_id(id)?;
        Ok(Draft {
            repo,
            branch: branch.to_string(),
            id: id.to_string(),
        })
    }

    pub fn key(&self) -> String {
        draft_key(&self.branch, &self.id)
    }

    /// The draft as stored, with its version.
    pub async fn load(&self) -> Result<Option<(DraftDoc, Version)>> {
        match self.repo.store.get_opt(&self.key()).await? {
            None => Ok(None),
            Some((b, v)) => Ok(Some((
                crate::format::decode(&self.key(), &b)
                    .with_context(|| format!("reading {}", self.key()))?,
                v,
            ))),
        }
    }

    async fn swap(&self, doc: &DraftDoc, expected: Option<&Version>) -> Result<Option<Version>> {
        Ok(
            match self
                .repo
                .store
                .cas(&self.key(), doc.encode(), expected)
                .await?
            {
                Cas::Ok(v) => Some(v),
                Cas::Conflict => None,
            },
        )
    }

    /// The draft's file at `path`: its change, else the base's file. None: not there.
    pub async fn entry(&self, doc: &DraftDoc, path: &str) -> Result<Option<Entry>> {
        match doc.changes.get(path) {
            Some(f) => Ok(f.as_ref().map(|f| f.entry(path))),
            None => {
                let root = self.repo.root_of(doc.base).await?;
                self.repo.get_entry(root, path).await
            }
        }
    }

    pub async fn read_file(&self, doc: &DraftDoc, path: &str) -> Result<Option<Bytes>> {
        match self.entry(doc, path).await? {
            None => Ok(None),
            Some(e) => Ok(self.repo.read_files(&[e]).await?.pop()),
        }
    }

    /// Put `files` and delete `deletes`, as one write of the draft.
    pub async fn edit(&self, files: Vec<FileInput>, deletes: Vec<String>) -> Result<DraftDoc> {
        let mut e = Edit::new(self.clone(), files, deletes)?;
        e.lease().await?;
        e.upload().await?;
        loop {
            e.read().await?;
            if let Some(doc) = e.write().await? {
                return Ok(doc);
            }
        }
    }

    /// Publish the draft onto its branch: the commit it landed, or a [`ConflictError`].
    pub async fn publish(&self, fields: CommitFields) -> Result<Published> {
        let mut p = Publish::new(self.clone(), fields);
        loop {
            if let Some(out) = p.step().await? {
                return out;
            }
        }
    }

    /// Move an open draft's base to the branch's head, keeping its change list.
    pub async fn rebase(&self) -> Result<DraftDoc> {
        let mut r = Rebase::new(self.clone());
        r.read().await?;
        r.write().await
    }

    /// Give the draft up. A sealed draft cannot be: its publish is under way.
    pub async fn discard(&self) -> Result<()> {
        let mut d = Discard::new(self.clone());
        d.read().await?;
        d.write().await
    }
}

// ---------- edit ----------

/// Where an [`Edit`] is: the step it takes next.
#[derive(Debug, Clone, PartialEq)]
pub enum EditPhase {
    Lease,
    Upload,
    Read,
    Write { seen: Option<(DraftDoc, Version)> },
    Done,
}

/// One edit of a draft, a store request (or a few made together) per step.
pub struct Edit<'r> {
    pub draft: Draft<'r>,
    files: Vec<FileInput>,
    deletes: Vec<String>,
    entries: Vec<Entry>,
    lease: Option<Writing>,
    pub phase: EditPhase,
}

impl<'r> Edit<'r> {
    pub fn new(draft: Draft<'r>, files: Vec<FileInput>, deletes: Vec<String>) -> Result<Edit<'r>> {
        anyhow::ensure!(!files.is_empty() || !deletes.is_empty(), "nothing to edit");
        // Any path may be deleted: a tree can have one from before they were checked.
        for f in &files {
            validate_path(&f.path)?;
        }
        Ok(Edit {
            draft,
            files,
            deletes,
            entries: vec![],
            lease: None,
            phase: EditPhase::Lease,
        })
    }

    /// Take the shared write lease: gc does not mark while an edit holds it.
    pub async fn lease(&mut self) -> Result<()> {
        anyhow::ensure!(
            self.phase == EditPhase::Lease,
            "lease: edit is at {:?}",
            self.phase
        );
        self.lease = Some(self.draft.repo.writing().await?);
        self.phase = if self.files.is_empty() {
            EditPhase::Read
        } else {
            EditPhase::Upload
        };
        Ok(())
    }

    /// Upload the files, create-only.
    pub async fn upload(&mut self) -> Result<()> {
        if self.phase != EditPhase::Upload {
            return Ok(());
        }
        let (entries, uploads) = self.draft.repo.prepare_files(&self.files, &HashMap::new());
        self.draft.repo.upload(uploads).await?;
        self.entries = entries;
        self.phase = EditPhase::Read;
        Ok(())
    }

    /// Read the draft: open (or none, or discarded) goes on to the write; else refused.
    pub async fn read(&mut self) -> Result<()> {
        anyhow::ensure!(
            self.phase == EditPhase::Read,
            "read: edit is at {:?}",
            self.phase
        );
        let seen = self.draft.load().await?;
        let open = matches!(&seen, Some((d, _)) if d.state == DraftState::Open);
        if !open && !DraftDoc::is_none(&seen) {
            self.release().await;
            return Err(NotOpenError {
                id: self.draft.id.clone(),
                state: state_name(&seen),
            }
            .into());
        }
        self.phase = EditPhase::Write { seen };
        Ok(())
    }

    /// Write the draft read, with this edit applied. None: it changed since; read again.
    pub async fn write(&mut self) -> Result<Option<DraftDoc>> {
        let EditPhase::Write { seen } = &self.phase else {
            bail!("write: edit is at {:?}", self.phase);
        };
        let mut doc = if DraftDoc::is_none(seen) {
            // As for a new branch (`validate_new_branch`).
            anyhow::ensure!(
                !self.draft.id.contains(".tmp"),
                "invalid id for a new draft {:?}: older pail versions take names with '.tmp' \
                 for temporary files and would delete its files",
                self.draft.id
            );
            DraftDoc {
                nonce: hex::encode(rand::random::<[u8; 12]>()),
                rev: seen.as_ref().map_or(0, |(d, _)| d.rev),
                base: self
                    .draft
                    .repo
                    .read_ref(&self.draft.branch)
                    .await?
                    .map(|(h, _)| h),
                changes: BTreeMap::new(),
                state: DraftState::Open,
                seals: 0,
            }
        } else {
            seen.as_ref().expect("open").0.clone()
        };
        doc.rev += 1;
        for e in &self.entries {
            doc.changes
                .insert(e.path.clone(), Some(FileState::of(e, true)));
        }
        for p in &self.deletes {
            doc.changes.insert(p.clone(), None);
        }
        let expected = seen.as_ref().map(|(_, v)| v.clone());
        // As before a ref swap: if the lease went stale, gc may have deleted the files.
        self.draft.repo.check_lease()?;
        match self.draft.swap(&doc, expected.as_ref()).await? {
            Some(_) => {
                self.release().await;
                self.phase = EditPhase::Done;
                Ok(Some(doc))
            }
            None => {
                self.phase = EditPhase::Read;
                Ok(None)
            }
        }
    }

    async fn release(&mut self) {
        if let Some(l) = self.lease.take() {
            // A lease left behind only expires.
            let _ = l.done().await;
        }
    }

    /// Stop here, as a process that dies would (its lease expires).
    pub async fn abandon(mut self) {
        self.release().await;
    }
}

// ---------- publish ----------

/// A published draft: the seal and the commit that landed it.
#[derive(Debug, Clone, PartialEq)]
pub struct Published {
    pub seal: u64,
    pub commit: Hash,
}

/// Where a [`Publish`] is: the step it takes next.
#[derive(Debug, Clone)]
pub enum PubPhase {
    Read,
    Seal {
        seen: DraftDoc,
        version: Version,
    },
    Commit {
        seal: u64,
        seen: DraftDoc,
        version: Version,
    },
    Moved {
        seal: u64,
        seen: DraftDoc,
        version: Version,
    },
    Reseal {
        seal: u64,
        onto: Option<Hash>,
        seen: DraftDoc,
        version: Version,
    },
    Finish {
        seal: u64,
        nonce: String,
        commit: Hash,
    },
    Unseal {
        seal: u64,
        nonce: String,
        conflict: Vec<String>,
    },
}

pub struct Publish<'r> {
    pub draft: Draft<'r>,
    fields: CommitFields,
    pub phase: PubPhase,
}

impl<'r> Publish<'r> {
    pub fn new(draft: Draft<'r>, fields: CommitFields) -> Publish<'r> {
        Publish {
            draft,
            fields,
            phase: PubPhase::Read,
        }
    }

    fn refused(&self, seen: &Option<(DraftDoc, Version)>) -> Result<Published> {
        Err(NotOpenError {
            id: self.draft.id.clone(),
            state: state_name(seen),
        }
        .into())
    }

    /// Take the next step. Some: the publish is over, with its outcome.
    pub async fn step(&mut self) -> Result<Option<Result<Published>>> {
        let d = &self.draft;
        match self.phase.clone() {
            // Seal an open draft; resume a sealed one; a published one is done.
            PubPhase::Read => {
                let seen = d.load().await?;
                match &seen {
                    Some((doc, v)) => match &doc.state {
                        DraftState::Open => {
                            self.phase = PubPhase::Seal {
                                seen: doc.clone(),
                                version: v.clone(),
                            }
                        }
                        DraftState::Sealed { seal } => {
                            self.phase = PubPhase::Commit {
                                seal: *seal,
                                seen: doc.clone(),
                                version: v.clone(),
                            }
                        }
                        DraftState::Published { seal, commit } => {
                            return Ok(Some(Ok(Published {
                                seal: *seal,
                                commit: *commit,
                            })));
                        }
                        DraftState::Discarded => return Ok(Some(self.refused(&seen))),
                    },
                    None => return Ok(Some(self.refused(&seen))),
                }
            }
            PubPhase::Seal { seen, version } => {
                // A change the commit would refuse must not leave the draft sealed.
                let base_root = d.repo.root_of(seen.base).await?;
                let delta = seen.delta();
                d.repo.check_paths(base_root, &delta).await?;
                d.repo.check_tree(base_root, &delta).await?;
                let mut doc = seen;
                doc.rev += 1;
                doc.seals += 1;
                doc.state = DraftState::Sealed { seal: doc.seals };
                self.phase = match d.swap(&doc, Some(&version)).await? {
                    Some(v) => PubPhase::Commit {
                        seal: doc.seals,
                        seen: doc,
                        version: v,
                    },
                    None => PubPhase::Read,
                };
            }
            // Commit onto the base only, carrying the marker.
            PubPhase::Commit {
                seal,
                seen,
                version,
            } => {
                let mut meta = self.fields.meta.clone();
                meta.insert(MARKER_META.into(), seen.marker(&d.branch, &d.id, seal));
                let req = CommitRequest {
                    branch: d.branch.clone(),
                    base: seen.base,
                    delta: seen.delta(),
                    author: self.fields.author.clone(),
                    author_date: self.fields.author_date.clone(),
                    committer: self.fields.committer.clone(),
                    committer_date: self.fields.committer_date.clone(),
                    message: self.fields.message.clone(),
                    meta,
                };
                let opts = CommitOptions {
                    exact_base: true,
                    ..Default::default()
                };
                match d.repo.commit_opts(req, opts).await {
                    Ok(out) => {
                        self.phase = PubPhase::Finish {
                            seal,
                            nonce: seen.nonce.clone(),
                            commit: out.commit,
                        }
                    }
                    Err(e) if e.downcast_ref::<HeadMovedError>().is_some() => {
                        self.phase = PubPhase::Moved {
                            seal,
                            seen,
                            version,
                        }
                    }
                    Err(e) => return Err(e),
                }
            }
            // The head is not the base: landed, conflicting, or to move onto the head. A seal
            // that is no longer the draft's (another publish resealed, reopened or finished
            // it) starts over.
            PubPhase::Moved {
                seal,
                seen,
                version,
            } => {
                if !DraftDoc::sealed_as(&d.load().await?, &seen.nonce, seal) {
                    self.phase = PubPhase::Read;
                    return Ok(None);
                }
                let head = d.repo.read_ref(&d.branch).await?.map(|(h, _)| h);
                let marker = seen.marker(&d.branch, &d.id, seal);
                if let Some(commit) = self.find_marker(head, seen.base, &marker).await? {
                    self.phase = PubPhase::Finish {
                        seal,
                        nonce: seen.nonce.clone(),
                        commit,
                    };
                } else {
                    let base_root = d.repo.root_of(seen.base).await?;
                    match d
                        .repo
                        .check_disjoint(&d.branch, base_root, head, &seen.delta())
                        .await
                    {
                        Ok(()) => {
                            self.phase = PubPhase::Reseal {
                                seal,
                                onto: head,
                                seen,
                                version,
                            }
                        }
                        Err(e) => match e.downcast::<ConflictError>() {
                            Ok(c) => {
                                self.phase = PubPhase::Unseal {
                                    seal,
                                    nonce: seen.nonce.clone(),
                                    conflict: c.paths,
                                }
                            }
                            Err(e) => return Err(e),
                        },
                    }
                }
            }
            // Move the sealed draft onto the head under a new seal: a commit of the old one
            // still in flight was made onto the old base, which is no longer the head.
            PubPhase::Reseal {
                onto,
                seen,
                version,
                ..
            } => {
                let mut doc = seen;
                doc.rev += 1;
                doc.seals += 1;
                doc.base = onto;
                doc.state = DraftState::Sealed { seal: doc.seals };
                self.phase = match d.swap(&doc, Some(&version)).await? {
                    Some(v) => PubPhase::Commit {
                        seal: doc.seals,
                        seen: doc,
                        version: v,
                    },
                    None => PubPhase::Read,
                };
            }
            // Record the landing; someone else may have already.
            PubPhase::Finish {
                seal,
                nonce,
                commit,
            } => loop {
                let seen = d.load().await?;
                match &seen {
                    Some((doc, v)) if DraftDoc::sealed_as(&seen, &nonce, seal) => {
                        let mut next = doc.clone();
                        next.rev += 1;
                        next.state = DraftState::Published { seal, commit };
                        if d.swap(&next, Some(v)).await?.is_some() {
                            return Ok(Some(Ok(Published { seal, commit })));
                        }
                    }
                    Some((doc, _)) if doc.nonce == nonce => match doc.state {
                        DraftState::Published { seal: s, commit } if s == seal => {
                            return Ok(Some(Ok(Published { seal, commit })));
                        }
                        _ => return Ok(Some(self.refused(&seen))),
                    },
                    _ => return Ok(Some(self.refused(&seen))),
                }
            },
            // The commit conflicts: open the draft again, unchanged, for the person to fix
            // and rebase. A seal that is no longer the draft's starts over.
            PubPhase::Unseal {
                seal,
                nonce,
                conflict,
            } => loop {
                let seen = d.load().await?;
                match &seen {
                    Some((doc, v)) if DraftDoc::sealed_as(&seen, &nonce, seal) => {
                        let mut next = doc.clone();
                        next.rev += 1;
                        next.state = DraftState::Open;
                        if d.swap(&next, Some(v)).await?.is_some() {
                            return Ok(Some(Err(ConflictError {
                                branch: d.branch.clone(),
                                paths: conflict,
                            }
                            .into())));
                        }
                    }
                    _ => {
                        self.phase = PubPhase::Read;
                        return Ok(None);
                    }
                }
            },
        }
        Ok(None)
    }

    /// The commit between `base` (exclusive) and `head` that carries `marker`.
    async fn find_marker(
        &self,
        head: Option<Hash>,
        base: Option<Hash>,
        marker: &str,
    ) -> Result<Option<Hash>> {
        let repo = self.draft.repo;
        let floor = match base {
            Some(b) => Some(repo.commit_meta(&b).await?.generation),
            None => None,
        };
        let mut cur = head;
        while let Some(h) = cur {
            if Some(h) == base {
                break;
            }
            let c = repo.commit_meta(&h).await?;
            if floor.is_some_and(|f| c.generation <= f) {
                break;
            }
            if c.meta.get(MARKER_META).map(String::as_str) == Some(marker) {
                return Ok(Some(h));
            }
            cur = c.parent;
        }
        Ok(None)
    }
}

// ---------- rebase ----------

#[allow(clippy::large_enum_variant)] // one per operation, short-lived
pub enum RebasePhase {
    Read,
    Write {
        seen: DraftDoc,
        version: Version,
        onto: Option<Hash>,
    },
    Done,
}

/// Move an open draft's base to the branch's head.
pub struct Rebase<'r> {
    pub draft: Draft<'r>,
    pub phase: RebasePhase,
}

impl<'r> Rebase<'r> {
    pub fn new(draft: Draft<'r>) -> Rebase<'r> {
        Rebase {
            draft,
            phase: RebasePhase::Read,
        }
    }

    /// Read the draft and the branch's head. Only an open draft is rebased.
    pub async fn read(&mut self) -> Result<()> {
        let seen = self.draft.load().await?;
        match &seen {
            Some((d, v)) if d.state == DraftState::Open => {
                let onto = self
                    .draft
                    .repo
                    .read_ref(&self.draft.branch)
                    .await?
                    .map(|(h, _)| h);
                self.phase = RebasePhase::Write {
                    seen: d.clone(),
                    version: v.clone(),
                    onto,
                };
                Ok(())
            }
            _ => Err(NotOpenError {
                id: self.draft.id.clone(),
                state: state_name(&seen),
            }
            .into()),
        }
    }

    /// Write the draft onto the head. A draft that changed since it was read is not moved.
    pub async fn write(&mut self) -> Result<DraftDoc> {
        let RebasePhase::Write {
            seen,
            version,
            onto,
        } = &self.phase
        else {
            bail!("rebase: nothing read");
        };
        let mut next = seen.clone();
        next.rev += 1;
        next.base = *onto;
        let swapped = self.draft.swap(&next, Some(version)).await?;
        self.phase = RebasePhase::Done;
        match swapped {
            Some(_) => Ok(next),
            None => bail!("draft {} changed while being rebased", self.draft.id),
        }
    }
}

// ---------- discard ----------

pub enum DiscardPhase {
    Read,
    Write { seen: DraftDoc, version: Version },
    Done,
}

pub struct Discard<'r> {
    pub draft: Draft<'r>,
    pub phase: DiscardPhase,
}

impl<'r> Discard<'r> {
    pub fn new(draft: Draft<'r>) -> Discard<'r> {
        Discard {
            draft,
            phase: DiscardPhase::Read,
        }
    }

    /// Read the draft: an open one goes on to the write; none (or discarded) is done.
    pub async fn read(&mut self) -> Result<()> {
        let seen = self.draft.load().await?;
        match &seen {
            Some((d, v)) if d.state == DraftState::Open => {
                self.phase = DiscardPhase::Write {
                    seen: d.clone(),
                    version: v.clone(),
                };
                Ok(())
            }
            _ if DraftDoc::is_none(&seen) => {
                self.phase = DiscardPhase::Done;
                Ok(())
            }
            _ => Err(NotOpenError {
                id: self.draft.id.clone(),
                state: state_name(&seen),
            }
            .into()),
        }
    }

    /// Write the draft discarded. A draft that changed since it was read is not discarded.
    pub async fn write(&mut self) -> Result<()> {
        let DiscardPhase::Write { seen, version } = &self.phase else {
            return Ok(());
        };
        let mut next = seen.clone();
        next.rev += 1;
        next.changes.clear();
        next.state = DraftState::Discarded;
        let swapped = self.draft.swap(&next, Some(version)).await?;
        self.phase = DiscardPhase::Done;
        match swapped {
            Some(_) => Ok(()),
            None => bail!("draft {} changed while being discarded", self.draft.id),
        }
    }
}

// ---------- gc ----------

/// Every entry an open or sealed draft names, in any branch: gc keeps their contents.
pub async fn live_entries(repo: &Repo) -> Result<Vec<Entry>> {
    let mut out = vec![];
    for o in repo.store.list_meta("drafts/").await? {
        // A draft gc cannot read stops it: skipping one could delete what it names.
        let Some((b, _)) = repo.store.get_opt(&o.key).await? else {
            continue;
        };
        let doc: DraftDoc =
            crate::format::decode(&o.key, &b).with_context(|| format!("reading {}", o.key))?;
        if doc.is_live() {
            out.extend(
                doc.changes
                    .iter()
                    .filter_map(|(p, f)| f.as_ref().map(|f| f.entry(p))),
            );
        }
    }
    Ok(out)
}

/// A file to put in a draft.
pub fn file(path: &str, data: impl Into<Bytes>) -> FileInput {
    FileInput {
        path: path.to_string(),
        kind: Kind::File,
        data: data.into(),
    }
}
