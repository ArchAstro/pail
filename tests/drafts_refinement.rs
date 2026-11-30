//! The real drafts (`pail::draft`) and gc (`pail::gc`), checked against the Quint model of
//! drafts (`verify/drafts/drafts.qnt`, scenarios in `verify/drafts/drafts_scenarios.qnt`).
//!
//! Every client is its own `Repo` over one `file://` bucket, as separate processes would be.
//! Each model action is one step of the real code:
//!
//! - `edit(c, path, blob)`: `Edit::new` and `Edit::lease` (blob 0: a delete); `upload`,
//!   `read`, `write`: `Edit::upload`, `read`, `write`.
//! - `publish(c)`: `Publish::new`; `pubRead`, `pubSeal`, `pubCommit`, `pubMoved`,
//!   `pubReseal`, `pubFinish`, `pubUnseal`: one `Publish::step`, which must be at that phase.
//! - `discard(c)`, `discWrite(c)`: `Discard::read`, `Discard::write`.
//! - `crash(c)`: the client's operation is dropped (an edit's lease released, as it would
//!   expire).
//! - `other(path, blob)`: another writer's `Repo::commit` of the blob.
//! - `grace`: the grace period passes. gc judges ages by a cutoff the harness keeps
//!   (objects written after it are young); the harness waits across a second boundary on
//!   each side, as stores give ages in seconds.
//! - `gcLease`: `Lease::exclusive` started (it waits for writers' leases to go); `gcMark`:
//!   that lease held, then `gc::mark` and `gc::doomed` of `packs/`; `gcDelete(b)`:
//!   `gc::delete` of blob `b`'s pack; `gcDone`: the other kinds swept, the lease released.
//!
//! After each action the snapshot is the model's whole state, read from the bucket (the
//! draft, the branch's commits and trees, which packs exist and their ages) and from the
//! clients' operations (their phase, outcome and lease). A blob is a file whose bytes the
//! harness knows: blob `b` is one pack, the same pack whoever uploads it.

#[path = "drafts_refinement/generated.rs"]
mod generated;

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet};

use bytes::Bytes;
use pail::draft::{
    Discard, DiscardPhase, Draft, DraftDoc, DraftState, Edit, EditPhase, MARKER_META, NotOpenError,
    PubPhase, Publish, Rebase, RebasePhase,
};
use pail::gc::{self, GcReport, Live};
use pail::hash::Hash;
use pail::lease::Lease;
use pail::manifest::{Kind, Loc};
use pail::repo::{CommitFields, CommitRequest, ConflictError, FileInput, Repo};
use pail::store::{ObjInfo, Store};
use quint_refinements::{NormalizedRuntimeEvidence, RuntimeValue};

#[test]
fn drafts_refine_the_model() {
    let results = generated::refine_all::<Harness>().unwrap_or_else(|e| panic!("{e}"));
    for r in &results {
        eprintln!(
            "{} refined {} obligations",
            r.scenario, r.evaluated_obligations
        );
    }
    assert_eq!(
        results.len(),
        13,
        "every scenario in verify/drafts/drafts_scenarios.qnt ran"
    );
}

const BRANCH: &str = "main";
const ID: &str = "ws";
const CLIENTS: [&str; 3] = ["alice", "bob", "carol"];
const BLOBS: [i64; 3] = [1, 2, 3];
/// gc's grace period: anything written after the harness's cutoff is younger than this.
const GRACE: i64 = 1_000_000;

// ---------- values ----------

fn int(i: i64) -> RuntimeValue {
    RuntimeValue::Int(i)
}

fn text(s: &str) -> RuntimeValue {
    RuntimeValue::Text(s.to_owned())
}

fn bool_(b: bool) -> RuntimeValue {
    RuntimeValue::Bool(b)
}

fn variant(tag: &str, value: RuntimeValue) -> RuntimeValue {
    RuntimeValue::Variant {
        tag: tag.into(),
        value: Box::new(value),
    }
}

/// A variant without a value, as the evaluator gives it.
fn tag(t: &str) -> RuntimeValue {
    text(t)
}

fn record<const N: usize>(fields: [(&str, RuntimeValue); N]) -> RuntimeValue {
    RuntimeValue::Record(fields.map(|(k, v)| (k.to_owned(), v)).into_iter().collect())
}

fn as_int(v: &RuntimeValue) -> Result<i64, String> {
    match v {
        RuntimeValue::Int(i) => Ok(*i),
        other => Err(format!("expected an integer, got {other:?}")),
    }
}

fn as_str(v: &RuntimeValue) -> Result<String, String> {
    match v {
        RuntimeValue::Text(s) => Ok(s.clone()),
        other => Err(format!("expected a string, got {other:?}")),
    }
}

fn arg(arguments: &[RuntimeValue], i: usize) -> Result<&RuntimeValue, String> {
    arguments.get(i).ok_or(format!("missing argument {i}"))
}

fn client_arg(a: &[RuntimeValue]) -> Result<&'static str, String> {
    let c = as_str(arg(a, 0)?)?;
    CLIENTS
        .iter()
        .find(|n| **n == c)
        .copied()
        .ok_or(format!("unknown client {c}"))
}

fn block<T>(f: impl std::future::Future<Output = T>) -> T {
    RT.with(|rt| rt.block_on(f))
}

thread_local! {
    static RT: tokio::runtime::Runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
}

fn blob_bytes(b: i64) -> Bytes {
    Bytes::from(format!("blob {b}\n{}", "x".repeat(100)))
}

fn file(path: &str, b: i64) -> FileInput {
    FileInput {
        path: path.into(),
        kind: Kind::File,
        data: blob_bytes(b),
    }
}

fn fields() -> CommitFields {
    CommitFields {
        author: "T <t@example.com>".into(),
        author_date: "0 +0000".into(),
        committer: "T <t@example.com>".into(),
        committer_date: "0 +0000".into(),
        message: "draft".into(),
        meta: BTreeMap::new(),
    }
}

fn now_secs() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as i64
}

// ---------- the harness ----------

enum Op {
    Idle,
    Edit {
        edit: Edit<'static>,
        path: String,
        blob: i64,
    },
    Publish(Publish<'static>),
    Discard(Discard<'static>),
    Rebase(Rebase<'static>),
}

#[derive(Clone, Copy, PartialEq)]
enum Res {
    None,
    Acked,
    Refused,
    Conflicted(i64),
}

struct Client {
    repo: &'static Repo,
    op: Op,
    res: Res,
}

#[allow(clippy::large_enum_variant)] // one per harness
enum Gc {
    Idle,
    Draining(tokio::task::JoinHandle<anyhow::Result<Lease>>),
    Sweeping {
        lease: Lease,
        live: Live,
        doomed: Vec<ObjInfo>,
    },
}

struct Harness {
    _dir: tempfile::TempDir,
    store: Store,
    clients: BTreeMap<&'static str, Client>,
    other: &'static Repo,
    gc_repo: &'static Repo,
    gc: Gc,
    /// Objects modified after this (unix seconds) are young.
    cutoff: i64,
    /// Blob → its pack key, and content hash → blob.
    packs: BTreeMap<i64, String>,
    by_hash: BTreeMap<Hash, i64>,
    /// Seals in the order they appeared: (nonce, seal) → the model's seal (index + 1).
    seals: RefCell<Vec<(String, u64)>>,
}

fn leak(url: &str) -> &'static Repo {
    Box::leak(Box::new(Repo::with_store(Store::open(url).unwrap(), None)))
}

impl Harness {
    fn new() -> Harness {
        let dir = tempfile::tempdir().unwrap();
        let url = format!("file://{}", dir.path().join("bucket").display());
        let clients = CLIENTS
            .iter()
            .map(|c| {
                (
                    *c,
                    Client {
                        repo: leak(&url),
                        op: Op::Idle,
                        res: Res::None,
                    },
                )
            })
            .collect();
        let other = leak(&url);
        let mut packs = BTreeMap::new();
        let mut by_hash = BTreeMap::new();
        for b in BLOBS {
            let (entries, uploads) = other.prepare_files(&[file("x", b)], &Default::default());
            let Loc::Pack { pack, .. } = entries[0].loc else {
                panic!("blob {b} is not in a pack");
            };
            assert_eq!(uploads.len(), 1, "blob {b} is one pack");
            packs.insert(b, format!("packs/{}.pack", pack.hex()));
            by_hash.insert(entries[0].hash, b);
        }
        let mut h = Harness {
            store: other.store.clone(),
            _dir: dir,
            clients,
            other,
            gc_repo: leak(&url),
            gc: Gc::Idle,
            cutoff: 0,
            packs,
            by_hash,
            seals: RefCell::new(vec![]),
        };
        // The model's start: `a` holds blob 1 on the branch, and it is old.
        block(h.commit_other("a", 1));
        h.grace();
        h
    }

    async fn commit_other(&self, path: &str, b: i64) {
        let base = self.other.read_ref(BRANCH).await.unwrap().map(|(h, _)| h);
        let entries = self
            .other
            .write_files(&[file(path, b)], &Default::default())
            .await
            .unwrap();
        let f = fields();
        self.other
            .commit(CommitRequest {
                branch: BRANCH.into(),
                base,
                delta: entries
                    .into_iter()
                    .map(|e| (e.path.clone(), Some(e)))
                    .collect(),
                author: f.author,
                author_date: f.author_date,
                committer: f.committer,
                committer_date: f.committer_date,
                message: "other".into(),
                meta: f.meta,
            })
            .await
            .unwrap();
    }

    fn grace(&mut self) {
        std::thread::sleep(std::time::Duration::from_millis(1100));
        self.cutoff = now_secs();
        std::thread::sleep(std::time::Duration::from_millis(1100));
    }

    fn draft(&self, c: &str) -> Draft<'static> {
        Draft::new(self.clients[c].repo, BRANCH, ID).unwrap()
    }

    fn client(&mut self, c: &str) -> &mut Client {
        self.clients.get_mut(c).unwrap()
    }

    fn finish(&mut self, c: &str, res: Res) {
        let cl = self.client(c);
        cl.op = Op::Idle;
        cl.res = res;
    }

    /// The model's seal for this draft incarnation's `seal`.
    fn seal_of(&self, nonce: &str, seal: u64) -> i64 {
        if seal == 0 {
            return 0;
        }
        let mut seals = self.seals.borrow_mut();
        let i = match seals.iter().position(|(n, s)| n == nonce && *s == seal) {
            Some(i) => i,
            None => {
                seals.push((nonce.to_string(), seal));
                seals.len() - 1
            }
        };
        i as i64 + 1
    }

    // ---------- edits ----------

    fn edit(&mut self, c: &'static str, path: String, blob: i64) -> Result<(), String> {
        let (files, deletes) = if blob == 0 {
            (vec![], vec![path.clone()])
        } else {
            (vec![file(&path, blob)], vec![])
        };
        let mut edit = Edit::new(self.draft(c), files, deletes).map_err(|e| e.to_string())?;
        block(edit.lease()).map_err(|e| e.to_string())?;
        let cl = self.client(c);
        cl.op = Op::Edit { edit, path, blob };
        cl.res = Res::None;
        Ok(())
    }

    fn edit_op(&mut self, c: &str) -> Result<&mut Edit<'static>, String> {
        match &mut self.client(c).op {
            Op::Edit { edit, .. } => Ok(edit),
            _ => Err(format!("{c} is not editing")),
        }
    }

    fn upload(&mut self, c: &str) -> Result<(), String> {
        let e = self.edit_op(c)?;
        if e.phase != EditPhase::Upload {
            return Err(format!("{c}'s edit is at {:?}, not its upload", e.phase));
        }
        block(e.upload()).map_err(|e| e.to_string())
    }

    fn read(&mut self, c: &str) -> Result<(), String> {
        match block(self.edit_op(c)?.read()) {
            Ok(()) => Ok(()),
            Err(e) if e.downcast_ref::<NotOpenError>().is_some() => {
                self.finish(c, Res::Refused);
                Ok(())
            }
            Err(e) => Err(format!("{e:#}")),
        }
    }

    fn write(&mut self, c: &str) -> Result<(), String> {
        if block(self.edit_op(c)?.write())
            .map_err(|e| format!("{e:#}"))?
            .is_some()
        {
            self.finish(c, Res::Acked);
        }
        Ok(())
    }

    // ---------- publish ----------

    fn publish(&mut self, c: &str) {
        let p = Publish::new(self.draft(c), fields());
        let cl = self.client(c);
        cl.op = Op::Publish(p);
        cl.res = Res::None;
    }

    /// One `Publish::step`, which must be at `phase`.
    fn pub_step(&mut self, c: &str, phase: &str) -> Result<(), String> {
        let Op::Publish(publish) = &mut self.client(c).op else {
            return Err(format!("{c} is not publishing"));
        };
        let at = pub_phase_name(&publish.phase);
        if at != phase {
            return Err(format!("{c}'s publish is at {at}, not {phase}"));
        }
        let unseal = match &publish.phase {
            PubPhase::Unseal { seal, nonce, .. } => Some((nonce.clone(), *seal)),
            _ => None,
        };
        let out = block(publish.step()).map_err(|e| format!("{e:#}"))?;
        match out {
            None => Ok(()),
            Some(Ok(_)) => {
                self.finish(c, Res::Acked);
                Ok(())
            }
            Some(Err(e)) if e.downcast_ref::<NotOpenError>().is_some() => {
                self.finish(c, Res::Refused);
                Ok(())
            }
            Some(Err(e)) if e.downcast_ref::<ConflictError>().is_some() => {
                let (nonce, seal) = unseal.ok_or("a conflict outside an unseal")?;
                let q = self.seal_of(&nonce, seal);
                self.finish(c, Res::Conflicted(q));
                Ok(())
            }
            Some(Err(e)) => Err(format!("{e:#}")),
        }
    }

    // ---------- discard ----------

    fn discard(&mut self, c: &str) {
        let mut d = Discard::new(self.draft(c));
        match block(d.read()) {
            Ok(()) => match d.phase {
                DiscardPhase::Write { .. } => {
                    let cl = self.client(c);
                    cl.op = Op::Discard(d);
                    cl.res = Res::None;
                }
                _ => self.finish(c, Res::Acked),
            },
            Err(_) => self.finish(c, Res::Refused),
        }
    }

    fn disc_write(&mut self, c: &str) -> Result<(), String> {
        let Op::Discard(d) = &mut self.client(c).op else {
            return Err(format!("{c} is not discarding"));
        };
        let res = match block(d.write()) {
            Ok(()) => Res::Acked,
            Err(_) => Res::Refused,
        };
        self.finish(c, res);
        Ok(())
    }

    // ---------- rebase ----------

    fn rebase(&mut self, c: &str) {
        let mut r = Rebase::new(self.draft(c));
        match block(r.read()) {
            Ok(()) => {
                let cl = self.client(c);
                cl.op = Op::Rebase(r);
                cl.res = Res::None;
            }
            Err(_) => self.finish(c, Res::Refused),
        }
    }

    fn reb_write(&mut self, c: &str) -> Result<(), String> {
        let Op::Rebase(r) = &mut self.client(c).op else {
            return Err(format!("{c} is not rebasing"));
        };
        let res = match block(r.write()) {
            Ok(_) => Res::Acked,
            Err(_) => Res::Refused,
        };
        self.finish(c, res);
        Ok(())
    }

    fn crash(&mut self, c: &str) {
        let op = std::mem::replace(&mut self.client(c).op, Op::Idle);
        if let Op::Edit { edit, .. } = op {
            block(edit.abandon());
        }
        self.client(c).res = Res::None;
    }

    // ---------- gc ----------

    fn gc_now(&self) -> i64 {
        self.cutoff + GRACE
    }

    fn gc_lease(&mut self) {
        let store = self.gc_repo.store.clone();
        let handle = RT.with(|rt| {
            rt.spawn(
                async move { Lease::exclusive(&store, std::time::Duration::from_secs(60)).await },
            )
        });
        self.gc = Gc::Draining(handle);
    }

    fn gc_mark(&mut self) -> Result<(), String> {
        let Gc::Draining(handle) = std::mem::replace(&mut self.gc, Gc::Idle) else {
            return Err("gc is not draining".into());
        };
        let lease = block(handle)
            .map_err(|e| e.to_string())?
            .map_err(|e| e.to_string())?;
        let live = block(gc::mark(self.gc_repo)).map_err(|e| format!("{e:#}"))?;
        let doomed = block(gc::doomed(
            self.gc_repo,
            "packs/",
            &live,
            self.gc_now(),
            GRACE,
            &mut GcReport::default(),
        ))
        .map_err(|e| format!("{e:#}"))?;
        self.gc = Gc::Sweeping {
            lease,
            live,
            doomed,
        };
        Ok(())
    }

    fn gc_delete(&mut self, b: i64) -> Result<(), String> {
        let key = self.packs[&b].clone();
        let Gc::Sweeping { lease, doomed, .. } = &mut self.gc else {
            return Err("gc is not sweeping".into());
        };
        let i = doomed
            .iter()
            .position(|o| o.key == key)
            .ok_or(format!("blob {b} is not doomed"))?;
        block(gc::delete(self.gc_repo, Some(lease), &key)).map_err(|e| format!("{e:#}"))?;
        doomed.remove(i);
        Ok(())
    }

    fn gc_done(&mut self) -> Result<(), String> {
        let Gc::Sweeping { lease, live, .. } = std::mem::replace(&mut self.gc, Gc::Idle) else {
            return Err("gc is not sweeping".into());
        };
        for prefix in ["commits/", "pages/", "chunks/"] {
            let doomed = block(gc::doomed(
                self.gc_repo,
                prefix,
                &live,
                self.gc_now(),
                GRACE,
                &mut GcReport::default(),
            ))
            .map_err(|e| format!("{e:#}"))?;
            for o in doomed {
                block(gc::delete(self.gc_repo, Some(&lease), &o.key))
                    .map_err(|e| format!("{e:#}"))?;
            }
        }
        block(lease.release()).map_err(|e| format!("{e:#}"))
    }

    // ---------- the snapshot ----------

    fn blob_of(&self, h: &Hash) -> i64 {
        *self.by_hash.get(h).unwrap_or(&-1)
    }

    fn change(&self, f: &Option<pail::objects::FileState>) -> RuntimeValue {
        match f {
            Some(f) => variant("Put", int(self.blob_of(&f.hash))),
            None => tag("Del"),
        }
    }

    /// A commit's model generation (`None`: no commit, the model's 0).
    fn ver_of(&self, h: &Option<Hash>) -> i64 {
        match h {
            None => 0,
            Some(h) => block(self.other.commit_meta(h)).unwrap().generation as i64 + 1,
        }
    }

    fn draft_value(&self, d: &DraftDoc) -> RuntimeValue {
        let changes = d
            .changes
            .iter()
            .map(|(p, f)| (text(p), self.change(f)))
            .collect();
        let state = match &d.state {
            DraftState::Open => tag("DOpen"),
            DraftState::Discarded => tag("DDiscarded"),
            DraftState::Sealed { seal } => variant("DSealed", int(self.seal_of(&d.nonce, *seal))),
            DraftState::Published { seal, .. } => {
                variant("DPublished", int(self.seal_of(&d.nonce, *seal)))
            }
        };
        record([
            ("ver", int(d.rev as i64)),
            ("base", int(self.ver_of(&d.base))),
            ("changes", RuntimeValue::Map(changes)),
            ("state", state),
            ("seq", int(self.seal_of(&d.nonce, d.seals))),
        ])
    }

    fn draft_opt(&self, d: Option<&DraftDoc>) -> RuntimeValue {
        match d {
            Some(d) => variant("Some", self.draft_value(d)),
            None => tag("NoDraft"),
        }
    }

    fn files_at(&self, root: Hash) -> RuntimeValue {
        let entries = block(self.other.entries(root)).unwrap();
        RuntimeValue::Map(
            entries
                .iter()
                .map(|e| (text(&e.path), int(self.blob_of(&e.hash))))
                .collect(),
        )
    }

    fn branch(&self) -> RuntimeValue {
        let head = block(self.other.read_ref(BRANCH)).unwrap().map(|(h, _)| h);
        let mut chain = vec![];
        let mut cur = head;
        while let Some(h) = cur {
            let c = block(self.other.commit_obj(&h)).unwrap();
            cur = c.parent;
            chain.push(c);
        }
        chain.reverse();
        let mut history = BTreeMap::new();
        let mut named = BTreeSet::new();
        let mut markers = vec![];
        for (g, c) in chain.iter().enumerate() {
            let files = self.files_at(c.root);
            if let RuntimeValue::Map(m) = &files {
                named.extend(m.values().cloned());
            }
            history.insert(int(g as i64 + 1), files);
            if g > 0 {
                let m = c
                    .meta
                    .get(MARKER_META)
                    .and_then(|m| m.rsplit_once('#'))
                    .and_then(|(_, rest)| rest.rsplit_once('.'))
                    .map(|(nonce, seal)| self.seal_of(nonce, seal.parse().unwrap()))
                    .unwrap_or(0);
                markers.push(int(m));
            }
        }
        let ver = chain.len() as i64;
        record([
            ("ver", int(ver)),
            ("files", history[&int(ver)].clone()),
            ("history", RuntimeValue::Map(history)),
            ("markers", RuntimeValue::List(markers)),
            ("named", RuntimeValue::Set(named)),
        ])
    }

    fn phase(&self, cl: &Client) -> RuntimeValue {
        match &cl.op {
            Op::Idle => tag("Idle"),
            Op::Edit { edit, path, blob } => {
                let change = if *blob == 0 {
                    tag("Del")
                } else {
                    variant("Put", int(*blob))
                };
                match &edit.phase {
                    EditPhase::Upload => variant(
                        "EditUpload",
                        record([("path", text(path)), ("blob", int(*blob))]),
                    ),
                    EditPhase::Read => variant(
                        "EditRead",
                        record([("path", text(path)), ("change", change)]),
                    ),
                    EditPhase::Write { seen } => variant(
                        "EditWrite",
                        record([
                            ("path", text(path)),
                            ("change", change),
                            ("seen", self.draft_opt(seen.as_ref().map(|(d, _)| d))),
                        ]),
                    ),
                    other => text(&format!("{other:?}")),
                }
            }
            Op::Publish(publish) => match &publish.phase {
                PubPhase::Read => tag("PubRead"),
                PubPhase::Seal { seen, .. } => {
                    variant("PubSeal", record([("seen", self.draft_value(seen))]))
                }
                PubPhase::Commit { seal, seen, .. } | PubPhase::Moved { seal, seen, .. } => {
                    let d = self.draft_value(seen);
                    let RuntimeValue::Record(r) = &d else {
                        unreachable!()
                    };
                    variant(
                        pub_phase_name(&publish.phase),
                        record([
                            ("seal", int(self.seal_of(&seen.nonce, *seal))),
                            ("base", r["base"].clone()),
                            ("changes", r["changes"].clone()),
                            ("seen", d.clone()),
                        ]),
                    )
                }
                PubPhase::Reseal {
                    seal, onto, seen, ..
                } => variant(
                    "PubReseal",
                    record([
                        ("seal", int(self.seal_of(&seen.nonce, *seal))),
                        ("onto", int(self.ver_of(onto))),
                        ("seen", self.draft_value(seen)),
                    ]),
                ),
                PubPhase::Finish { seal, nonce, .. } => variant(
                    "PubFinish",
                    record([("seal", int(self.seal_of(nonce, *seal)))]),
                ),
                PubPhase::Unseal { seal, nonce, .. } => variant(
                    "PubUnseal",
                    record([("seal", int(self.seal_of(nonce, *seal)))]),
                ),
            },
            Op::Rebase(r) => match &r.phase {
                RebasePhase::Write { seen, onto, .. } => variant(
                    "RebWrite",
                    record([
                        ("seen", self.draft_value(seen)),
                        ("onto", int(self.ver_of(onto))),
                    ]),
                ),
                _ => tag("Idle"),
            },
            Op::Discard(d) => match &d.phase {
                DiscardPhase::Write { seen, .. } => {
                    variant("DiscWrite", record([("seen", self.draft_value(seen))]))
                }
                _ => tag("Idle"),
            },
        }
    }

    fn state(&self) -> RuntimeValue {
        let draft = block(Draft::new(self.other, BRANCH, ID).unwrap().load())
            .unwrap()
            .map(|(d, _)| d);
        let mut stored = BTreeSet::new();
        let mut young = BTreeSet::new();
        let listed = block(self.store.list_meta("packs/")).unwrap();
        for (b, key) in &self.packs {
            if let Some(o) = listed.iter().find(|o| &o.key == key) {
                stored.insert(int(*b));
                if o.modified > self.cutoff {
                    young.insert(int(*b));
                }
            }
        }
        let clients = self
            .clients
            .iter()
            .map(|(c, cl)| {
                // The client's own record of a lease it wrote to the store, not the edit's flag.
                let leased = cl.repo.lease_probe().is_some();
                let res = match cl.res {
                    Res::None => tag("NoRes"),
                    Res::Acked => tag("Acked"),
                    Res::Refused => tag("Refused"),
                    Res::Conflicted(q) => variant("Conflicted", int(q)),
                };
                (
                    text(c),
                    record([
                        ("phase", self.phase(cl)),
                        ("res", res),
                        ("leased", bool_(leased)),
                    ]),
                )
            })
            .collect();
        let blobs_of = |keys: &mut dyn Iterator<Item = String>| -> BTreeSet<RuntimeValue> {
            keys.filter_map(|k| {
                self.packs
                    .iter()
                    .find(|(_, p)| **p == k)
                    .map(|(b, _)| int(*b))
            })
            .collect()
        };
        let gc = match &self.gc {
            Gc::Idle => tag("GcIdle"),
            Gc::Draining(_) => tag("GcDraining"),
            Gc::Sweeping { live, doomed, .. } => variant(
                "GcSweeping",
                record([
                    (
                        "live",
                        RuntimeValue::Set(blobs_of(
                            &mut live.packs.iter().map(|p| format!("packs/{p}.pack")),
                        )),
                    ),
                    (
                        "doomed",
                        RuntimeValue::Set(blobs_of(&mut doomed.iter().map(|o| o.key.clone()))),
                    ),
                ]),
            ),
        };
        let draft = self.draft_opt(draft.as_ref());
        let branch = self.branch();
        let seals = self.seals.borrow().len() as i64;
        record([
            ("draft", draft),
            ("branch", branch),
            ("stored", RuntimeValue::Set(stored)),
            ("young", RuntimeValue::Set(young)),
            ("clients", RuntimeValue::Map(clients)),
            ("gc", gc),
            ("seals", int(seals)),
        ])
    }
}

fn pub_phase_name(p: &PubPhase) -> &'static str {
    match p {
        PubPhase::Read => "PubRead",
        PubPhase::Seal { .. } => "PubSeal",
        PubPhase::Commit { .. } => "PubCommit",
        PubPhase::Moved { .. } => "PubMoved",
        PubPhase::Reseal { .. } => "PubReseal",
        PubPhase::Finish { .. } => "PubFinish",
        PubPhase::Unseal { .. } => "PubUnseal",
    }
}

// ---------- evidence ----------

#[derive(Clone)]
struct Snapshot(RuntimeValue);

impl NormalizedRuntimeEvidence for Snapshot {
    fn resolve_name(&self, name: &str) -> Result<RuntimeValue, String> {
        match name {
            "state" => Ok(self.0.clone()),
            other => Err(format!("unknown model name {other}")),
        }
    }

    /// The obligations inline every operator they use.
    fn resolve_call(
        &self,
        _operator: &str,
        _arguments: &[RuntimeValue],
    ) -> Option<Result<RuntimeValue, String>> {
        None
    }
}

impl generated::Implementation for Harness {
    type Evidence = Snapshot;

    fn from_initial_state(_initial: &RuntimeValue) -> Result<Self, String> {
        Ok(Harness::new())
    }

    fn snapshot(&self) -> Snapshot {
        Snapshot(self.state())
    }

    fn edit(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        let c = client_arg(a)?;
        let path = as_str(arg(a, 1)?)?;
        let blob = as_int(arg(a, 2)?)?;
        Harness::edit(self, c, path, blob)
    }

    fn upload(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::upload(self, client_arg(a)?)
    }

    fn read(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::read(self, client_arg(a)?)
    }

    fn write(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::write(self, client_arg(a)?)
    }

    fn publish(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::publish(self, client_arg(a)?);
        Ok(())
    }

    fn pub_read(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubRead")
    }

    fn pub_seal(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubSeal")
    }

    fn pub_commit(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubCommit")
    }

    fn pub_moved(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubMoved")
    }

    fn pub_reseal(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubReseal")
    }

    fn pub_finish(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubFinish")
    }

    fn pub_unseal(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        self.pub_step(client_arg(a)?, "PubUnseal")
    }

    fn discard(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::discard(self, client_arg(a)?);
        Ok(())
    }

    fn disc_write(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::disc_write(self, client_arg(a)?)
    }

    fn rebase(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::rebase(self, client_arg(a)?);
        Ok(())
    }

    fn reb_write(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::reb_write(self, client_arg(a)?)
    }

    fn crash(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::crash(self, client_arg(a)?);
        Ok(())
    }

    fn other(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        let path = as_str(arg(a, 0)?)?;
        let b = as_int(arg(a, 1)?)?;
        block(self.commit_other(&path, b));
        Ok(())
    }

    fn grace(&mut self, _a: &[RuntimeValue]) -> Result<(), String> {
        Harness::grace(self);
        Ok(())
    }

    fn gc_lease(&mut self, _a: &[RuntimeValue]) -> Result<(), String> {
        Harness::gc_lease(self);
        Ok(())
    }

    fn gc_mark(&mut self, _a: &[RuntimeValue]) -> Result<(), String> {
        Harness::gc_mark(self)
    }

    fn gc_delete(&mut self, a: &[RuntimeValue]) -> Result<(), String> {
        Harness::gc_delete(self, as_int(arg(a, 0)?)?)
    }

    fn gc_done(&mut self, _a: &[RuntimeValue]) -> Result<(), String> {
        Harness::gc_done(self)
    }
}
