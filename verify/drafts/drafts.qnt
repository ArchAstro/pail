// -*- mode: Bluespec; -*-
/// Drafts (`pail::draft`): a person's unpublished changes to a branch, kept in the bucket so
/// that any server process can read and extend them, then published onto the branch as one
/// commit. `drafts_sim.qnt` simulates random interleavings; `tests/drafts_refinement.rs` runs
/// the real code against `drafts_scenarios.qnt`.
///
/// ```text
/// drafts/<branch>/<id>   {"base", "changes": {path: put <blob> | del}, "state", "seq"}
///                        the only mutable object of a draft, written by compare-and-swap
/// packs/, chunks/        the contents an edit names, uploaded create-only before the draft
///                        write that names them
/// ```
///
/// One draft and one branch. A client is a call of the library: an edit, a publish or a
/// discard, each a few store requests, one per step:
///
///   edit      lease (shared) ─▶ upload the blob ─▶ read the draft ─▶ write it (CAS) ─▶ release
///             (no draft yet: the write creates it, based on the branch's head)
///   publish   read ─▶ seal (CAS: Open → Sealed(seal), on the draft's base)
///             ─▶ commit the changes with the marker `pail.draft = <seal>`, only onto the base
///             ─▶ finish (CAS: Sealed → Published)
///             the head moved: its marker between the base and the head means it landed
///             (finish); else a path of the change list changed since the base is a conflict
///             (unseal, CAS: Sealed → Open); else reseal onto the head (CAS, a new seal) and
///             commit again
///             a publish that reads a sealed draft resumes it from the commit; one whose seal
///             is no longer the draft's (resealed, unsealed, published by another) starts over
///   rebase    read ─▶ move an open draft's base to the head (CAS): how a person who saw a
///             conflict and fixed the files says the change list now applies to the head
///   discard   read ─▶ write an open draft discarded (CAS; stores have no conditional
///             delete, so a discarded draft is a tombstone). Not a sealed one: a publish may
///             still be committing what it names, and gc would no longer keep it
///             (`branchIsComplete` finds that at once). An edit after a discard or a publish
///             starts a new draft under the same key.
///
/// A seal is unique for ever (the real marker is the draft's creation nonce and its seal
/// count), so a marker found on the branch is this sealing's own landing.
///
/// The commit is `Repo::commit` as one step: its own lease, retries and lost replies are
/// `pail.qnt`'s. It holds the shared lease, so it waits while gc holds the exclusive one.
/// Landing only onto the base is `Repo::commit` without its replay onto a moved head
/// (`EXACT`): the ref's compare-and-swap then lands each seal at most once. With replay it
/// lands when no path of the change list differs between the base and the head, as
/// `check_disjoint` decides. A client may crash between any two steps; its lease then
/// expires (the lease protocol itself, expiry and refresh, is `pail.qnt`'s).
///
/// gc (`gc::gc`) as in `gc.qnt`, reduced to what drafts need: the exclusive lease, then mark
/// what the branch and the drafts name, then delete stored blobs that are unmarked and
/// older than the grace period.
module drafts {
  // ---------- the world ----------

  pure val CLIENTS: Set[str] = Set("alice", "bob", "carol")
  pure val PATHS: Set[str] = Set("a", "b")
  /// Contents, by name. 0 is no blob.
  pure val BLOBS: Set[int] = Set(1, 2, 3)

  // The design choices. Each `true` is the design; `npm run mutate:drafts` flips each to
  // `false` in a scratch copy and expects `drafts_sim.qnt` to find a violation.
  /// Draft writes are compare-and-swap on the version read (else a blind put).
  pure val CAS = true
  /// Publishing seals the draft before committing (else it commits what it read, then
  /// writes the draft published).
  pure val SEAL = true
  /// A publish whose head moved looks for its marker on the branch before anything else.
  pure val FIND = true
  /// A draft's commit lands only onto the base it was sealed on (else `Repo::commit`'s
  /// replay onto a moved head).
  pure val EXACT = true
  /// An edit holds the shared lease from its upload to its draft write.
  pure val LEASE = true
  /// gc marks the blobs a live draft names.
  pure val ROOTS = true

  // ---------- the draft ----------

  type Change = Put(int) | Del

  type DState =
    | DOpen
    | DSealed(int)
    | DPublished(int)
    | DDiscarded

  /// `ver` counts the writes of the draft object (its `rev`: every write changes the bytes,
  /// so a store whose version hashes the bytes never gives a version back).
  type Draft = { ver: int, base: int, changes: str -> Change, state: DState, seq: int }

  type DraftOpt = NoDraft | Some(Draft)

  // ---------- the branch ----------

  /// `ver` is the head's generation; `history` the files at each generation; `markers` the
  /// seals landed, in order (0: a commit not from a draft); `named` every blob a commit of
  /// it names.
  type Branch = {
    ver: int,
    files: str -> int,
    history: int -> (str -> int),
    markers: List[int],
    named: Set[int],
  }

  // ---------- the clients ----------

  type Phase =
    | Idle
    | EditUpload({ path: str, blob: int })
    | EditRead({ path: str, change: Change })
    | EditWrite({ path: str, change: Change, seen: DraftOpt })
    | PubRead
    | PubSeal({ seen: Draft })
    | PubCommit({ seal: int, base: int, changes: str -> Change, seen: Draft })
    | PubMoved({ seal: int, base: int, changes: str -> Change, seen: Draft })
    | PubReseal({ seal: int, onto: int, seen: Draft })
    | PubFinish({ seal: int })
    | PubUnseal({ seal: int })
    | DiscWrite({ seen: Draft })
    | RebWrite({ seen: Draft, onto: int })

  /// `NoRes`: running, or never ran. `Conflicted(s)`: publish reported a conflict for seal `s`.
  type Res = NoRes | Acked | Refused | Conflicted(int)

  type Client = { phase: Phase, res: Res, leased: bool }

  type GcPhase =
    | GcIdle
    | GcDraining
    | GcSweeping({ live: Set[int], doomed: Set[int] })

  type State = {
    draft: DraftOpt,
    branch: Branch,
    // Blobs in `packs/`/`chunks/`, and those written within the grace period.
    stored: Set[int],
    young: Set[int],
    clients: str -> Client,
    gc: GcPhase,
    // Seals issued so far. A seal names one draft incarnation and one sealing of it (the
    // real marker is the draft's creation nonce and its seal count): a draft deleted and
    // created again under the same key never reuses a seal of the one before.
    seals: int,
  }

  pure val IDLE: Client = { phase: Idle, res: NoRes, leased: false }

  pure val INITIAL: State = {
    draft: NoDraft,
    branch: {
      ver: 1,
      files: Map("a" -> 1),
      history: Map(1 -> Map("a" -> 1)),
      markers: [],
      named: Set(1),
    },
    stored: Set(1),
    young: Set(),
    clients: CLIENTS.mapBy(c => IDLE),
    gc: GcIdle,
    seals: 0,
  }

  // ---------- helpers ----------

  pure def setClient(s: State, c: str, cl: Client): State = s.with("clients", s.clients.set(c, cl))

  pure def phaseOf(s: State, c: str): Phase = s.clients.get(c).phase

  pure def blobsOf(changes: str -> Change): Set[int] =
    changes.keys().fold(Set(), (acc, p) => match changes.get(p) {
      | Put(b) => acc.union(Set(b))
      | Del => acc
    })

  /// The blobs a draft keeps alive: an open or sealed one's changes.
  pure def draftBlobs(d: DraftOpt): Set[int] = match d {
    | Some(x) => match x.state {
      | DOpen => blobsOf(x.changes)
      | DSealed(_) => blobsOf(x.changes)
      | _ => Set()
    }
    | NoDraft => Set()
  }

  /// No draft, or a discarded or published one: an edit starts a new draft.
  pure def isNone(d: DraftOpt): bool = match d {
    | Some(x) => match x.state {
      | DDiscarded => true
      | DPublished(_) => true
      | _ => false
    }
    | NoDraft => true
  }

  /// The draft is sealed under `seal`: the publish holding that seal is still the draft's.
  pure def sealedAs(d: DraftOpt, seal: int): bool = match d {
    | Some(x) => x.state == DSealed(seal)
    | NoDraft => false
  }

  pure def isOpen(d: DraftOpt): bool = match d {
    | Some(x) => x.state == DOpen
    | NoDraft => false
  }

  pure def landed(b: Branch, seal: int): bool = b.markers.indices().exists(i => b.markers[i] == seal)

  pure def landedCount(b: Branch, seal: int): int =
    b.markers.foldl(0, (acc, m) => if (m == seal) acc + 1 else acc)

  pure def fileIn(files: str -> int, p: str): int = if (files.keys().contains(p)) files.get(p) else 0

  /// The paths of `changes` that differ between generation `base` and the head
  /// (`check_disjoint`: the diff of the two trees, not their history).
  pure def overlap(b: Branch, base: int, changes: str -> Change): Set[str] =
    changes.keys().filter(p => fileIn(b.history.get(base), p) != fileIn(b.files, p))

  /// Whether the commit lands: onto its base only, or (without `EXACT`) replayed onto the
  /// head when no path it changes differs there.
  pure def commitLands(b: Branch, base: int, changes: str -> Change): bool =
    b.ver == base or (not(EXACT) and overlap(b, base, changes) == Set())

  pure def applied(b: Branch, changes: str -> Change, seal: int): Branch = {
    val v = b.ver + 1
    val f2 = changes.keys().fold(b.files, (f, p) => match changes.get(p) {
      | Put(x) => f.put(p, x)
      | Del => f.keys().exclude(Set(p)).mapBy(q => f.get(q))
    })
    {
      ver: v,
      files: f2,
      history: b.history.put(v, f2),
      markers: b.markers.append(seal),
      named: b.named.union(blobsOf(changes)),
    }
  }

  /// The draft after an edit of `path`: created from the branch's head when there is none.
  pure def edited(s: State, d: DraftOpt, path: str, ch: Change): Draft = match d {
    | Some(x) =>
      if (isNone(d)) { ver: x.ver + 1, base: s.branch.ver, changes: Map(path -> ch), state: DOpen, seq: 0 }
      else { ...x, ver: x.ver + 1, changes: x.changes.put(path, ch) }
    | NoDraft => { ver: 1, base: s.branch.ver, changes: Map(path -> ch), state: DOpen, seq: 0 }
  }

  /// A compare-and-swap of the draft: does the store hold what the writer read?
  pure def matches(s: State, seen: DraftOpt): bool = not(CAS) or s.draft == seen

  pure def gcHolding(s: State): bool = s.gc != GcIdle

  pure def anyLeased(s: State): bool = CLIENTS.exists(c => s.clients.get(c).leased)

  pure def done(res: Res): Client = { phase: Idle, res: res, leased: false }

  // ---------- edits ----------

  /// Begin an edit: put `blob` at `path` (0: delete it). With `LEASE` it first takes the
  /// shared lease, which waits while gc holds its exclusive one.
  pure def editCan(s: State, c: str): bool =
    phaseOf(s, c) == Idle and (not(LEASE) or not(gcHolding(s)))

  pure def editNext(s: State, c: str, path: str, blob: int): State =
    if (blob == 0) setClient(s, c, { phase: EditRead({ path: path, change: Del }), res: NoRes, leased: LEASE })
    else setClient(s, c, { phase: EditUpload({ path: path, blob: blob }), res: NoRes, leased: LEASE })

  /// Upload the blob, create-only: a blob already stored is not written again, so it keeps
  /// its age.
  pure def uploadCan(s: State, c: str): bool = match phaseOf(s, c) {
    | EditUpload(_) => true
    | _ => false
  }

  pure def uploadNext(s: State, c: str): State = match phaseOf(s, c) {
    | EditUpload(e) =>
      val s2 = if (s.stored.contains(e.blob)) s
        else s.with("stored", s.stored.union(Set(e.blob))).with("young", s.young.union(Set(e.blob)))
      setClient(s2, c, { ...s.clients.get(c), phase: EditRead({ path: e.path, change: Put(e.blob) }) })
    | _ => s
  }

  /// Read the draft. Only an open draft (or none) takes edits: a sealed one is being
  /// published, a published one is done.
  pure def readCan(s: State, c: str): bool = match phaseOf(s, c) {
    | EditRead(_) => true
    | _ => false
  }

  pure def readNext(s: State, c: str): State = match phaseOf(s, c) {
    | EditRead(e) => match s.draft {
      | NoDraft => setClient(s, c, { ...s.clients.get(c), phase: EditWrite({ path: e.path, change: e.change, seen: NoDraft }) })
      | Some(d) =>
        if (d.state == DOpen or isNone(s.draft))
          setClient(s, c, { ...s.clients.get(c), phase: EditWrite({ path: e.path, change: e.change, seen: s.draft }) })
        else setClient(s, c, done(Refused))
    }
    | _ => s
  }

  /// Write the draft, then release the lease. A changed draft is read again.
  pure def writeCan(s: State, c: str): bool = match phaseOf(s, c) {
    | EditWrite(_) => true
    | _ => false
  }

  pure def writeNext(s: State, c: str): State = match phaseOf(s, c) {
    | EditWrite(e) =>
      if (matches(s, e.seen))
        setClient(s.with("draft", Some(edited(s, e.seen, e.path, e.change))), c, done(Acked))
      else setClient(s, c, { ...s.clients.get(c), phase: EditRead({ path: e.path, change: e.change }) })
    | _ => s
  }

  // ---------- publish ----------

  pure def publishCan(s: State, c: str): bool = phaseOf(s, c) == Idle

  pure def publishNext(s: State, c: str): State =
    setClient(s, c, { phase: PubRead, res: NoRes, leased: false })

  /// Read the draft and decide: seal an open one; resume a sealed one; a published one is
  /// already done.
  pure def pubReadCan(s: State, c: str): bool = phaseOf(s, c) == PubRead

  pure def pubReadNext(s: State, c: str): State = match s.draft {
    | NoDraft => setClient(s, c, done(Refused))
    | Some(d) => match d.state {
      | DDiscarded => setClient(s, c, done(Refused))
      | DPublished(_) => setClient(s, c, done(Acked))
      | DOpen =>
        if (SEAL) setClient(s, c, { ...s.clients.get(c), phase: PubSeal({ seen: d }) })
        // Without a seal: commit what was read, marked with the version read.
        else setClient(s, c, { ...s.clients.get(c), phase: PubCommit({ seal: d.ver, base: d.base, changes: d.changes, seen: d }) })
      | DSealed(q) =>
        setClient(s, c, { ...s.clients.get(c), phase: PubCommit({ seal: q, base: d.base, changes: d.changes, seen: d }) })
    }
  }

  pure def pubSealCan(s: State, c: str): bool = match phaseOf(s, c) {
    | PubSeal(_) => true
    | _ => false
  }

  pure def pubSealNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubSeal(x) =>
      if (matches(s, Some(x.seen))) {
        val q = s.seals + 1
        val d = { ...x.seen, ver: x.seen.ver + 1, state: DSealed(q), seq: q }
        setClient(s.with("draft", Some(d)).with("seals", q), c, { ...s.clients.get(c), phase: PubCommit({ seal: q, base: d.base, changes: d.changes, seen: d }) })
      } else setClient(s, c, { ...s.clients.get(c), phase: PubRead })
    | _ => s
  }

  /// `Repo::commit` with the draft's base and changes, marked with the seal.
  pure def pubCommitCan(s: State, c: str): bool = not(gcHolding(s)) and match phaseOf(s, c) {
    | PubCommit(_) => true
    | _ => false
  }

  pure def pubCommitNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubCommit(x) =>
      if (commitLands(s.branch, x.base, x.changes))
        setClient(s.with("branch", applied(s.branch, x.changes, x.seal)), c,
          { ...s.clients.get(c), phase: PubFinish({ seal: x.seal }) })
      else setClient(s, c, { ...s.clients.get(c), phase: PubMoved(x) })
    | _ => s
  }

  /// The head is not the base: read the branch between them and decide.
  pure def pubMovedCan(s: State, c: str): bool = match phaseOf(s, c) {
    | PubMoved(_) => true
    | _ => false
  }

  pure def pubMovedNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubMoved(x) =>
      if (not(sealedAs(s.draft, x.seal)))
        setClient(s, c, { ...s.clients.get(c), phase: PubRead })
      else if (FIND and landed(s.branch, x.seal))
        setClient(s, c, { ...s.clients.get(c), phase: PubFinish({ seal: x.seal }) })
      else if (overlap(s.branch, x.base, x.changes) != Set())
        if (SEAL) setClient(s, c, { ...s.clients.get(c), phase: PubUnseal({ seal: x.seal }) })
        else setClient(s, c, done(Conflicted(x.seal)))
      else if (SEAL) setClient(s, c, { ...s.clients.get(c), phase: PubReseal({ seal: x.seal, onto: s.branch.ver, seen: x.seen }) })
      // Without a seal there is nothing to move: commit again from the head.
      else setClient(s, c, { ...s.clients.get(c), phase: PubCommit({ ...x, base: s.branch.ver }) })
    | _ => s
  }

  /// Move the sealed draft onto the head, under a new seal: a commit of the old seal still
  /// in flight was made onto the old base, which is no longer the head.
  pure def pubResealCan(s: State, c: str): bool = match phaseOf(s, c) {
    | PubReseal(_) => true
    | _ => false
  }

  pure def pubResealNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubReseal(x) =>
      if (matches(s, Some(x.seen))) {
        val q = s.seals + 1
        val d = { ...x.seen, ver: x.seen.ver + 1, base: x.onto, state: DSealed(q), seq: q }
        setClient(s.with("draft", Some(d)).with("seals", q), c,
          { ...s.clients.get(c), phase: PubCommit({ seal: q, base: x.onto, changes: d.changes, seen: d }) })
      } else setClient(s, c, { ...s.clients.get(c), phase: PubRead })
    | _ => s
  }

  /// Mark the draft published. Someone else may have finished it already.
  pure def pubFinishCan(s: State, c: str): bool = match phaseOf(s, c) {
    | PubFinish(_) => true
    | _ => false
  }

  pure def pubFinishNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubFinish(x) =>
      if (not(SEAL)) match s.draft {
        // Without a seal the draft is overwritten published, whatever it holds now.
        | Some(d) => setClient(s.with("draft", Some({ ...d, ver: d.ver + 1, state: DPublished(x.seal) })), c, done(Acked))
        | NoDraft => setClient(s, c, done(Acked))
      } else match s.draft {
        | Some(d) =>
          if (d.state == DSealed(x.seal))
            setClient(s.with("draft", Some({ ...d, ver: d.ver + 1, state: DPublished(x.seal) })), c, done(Acked))
          else if (d.state == DPublished(x.seal)) setClient(s, c, done(Acked))
          else setClient(s, c, done(Refused))
        | NoDraft => setClient(s, c, done(Refused))
      }
    | _ => s
  }

  /// The commit conflicted: open the draft again, unchanged, for the person to resolve.
  pure def pubUnsealCan(s: State, c: str): bool = match phaseOf(s, c) {
    | PubUnseal(_) => true
    | _ => false
  }

  pure def pubUnsealNext(s: State, c: str): State = match phaseOf(s, c) {
    | PubUnseal(x) => match s.draft {
      | Some(d) =>
        if (d.state == DSealed(x.seal))
          setClient(s.with("draft", Some({ ...d, ver: d.ver + 1, state: DOpen })), c, done(Conflicted(x.seal)))
        // No longer this publish's seal: start over.
        else setClient(s, c, { ...s.clients.get(c), phase: PubRead })
      | NoDraft => setClient(s, c, { ...s.clients.get(c), phase: PubRead })
    }
    | _ => s
  }

  // ---------- discard ----------

  /// Read an open draft, to delete it.
  pure def discardCan(s: State, c: str): bool = phaseOf(s, c) == Idle

  pure def discardNext(s: State, c: str): State = match s.draft {
    | Some(d) =>
      if (isNone(s.draft)) setClient(s, c, done(Acked))
      else if (d.state == DOpen) setClient(s, c, { phase: DiscWrite({ seen: d }), res: NoRes, leased: false })
      else setClient(s, c, done(Refused))
    | NoDraft => setClient(s, c, done(Acked))
  }

  pure def discWriteCan(s: State, c: str): bool = match phaseOf(s, c) {
    | DiscWrite(_) => true
    | _ => false
  }

  pure def discWriteNext(s: State, c: str): State = match phaseOf(s, c) {
    | DiscWrite(x) =>
      if (matches(s, Some(x.seen)))
        setClient(s.with("draft", Some({ ...x.seen, ver: x.seen.ver + 1, changes: Map(), state: DDiscarded })), c, done(Acked))
      else setClient(s, c, done(Refused))
    | _ => s
  }

  // ---------- rebase ----------

  /// Read an open draft, to move its base to the head.
  pure def rebaseCan(s: State, c: str): bool = phaseOf(s, c) == Idle

  pure def rebaseNext(s: State, c: str): State = match s.draft {
    | Some(d) =>
      if (d.state == DOpen) setClient(s, c, { phase: RebWrite({ seen: d, onto: s.branch.ver }), res: NoRes, leased: false })
      else setClient(s, c, done(Refused))
    | NoDraft => setClient(s, c, done(Refused))
  }

  pure def rebWriteCan(s: State, c: str): bool = match phaseOf(s, c) {
    | RebWrite(_) => true
    | _ => false
  }

  pure def rebWriteNext(s: State, c: str): State = match phaseOf(s, c) {
    | RebWrite(x) =>
      if (matches(s, Some(x.seen)))
        setClient(s.with("draft", Some({ ...x.seen, ver: x.seen.ver + 1, base: x.onto })), c, done(Acked))
      else setClient(s, c, done(Refused))
    | _ => s
  }

  // ---------- the rest of the world ----------

  /// A client stops between two steps (its process dies). Its lease expires.
  pure def crashCan(s: State, c: str): bool = phaseOf(s, c) != Idle

  pure def crashNext(s: State, c: str): State = setClient(s, c, IDLE)

  /// Someone commits `blob` at `path` on the branch, not through the draft.
  pure def otherCan(s: State): bool = s.branch.ver < 6 and not(gcHolding(s))

  pure def otherNext(s: State, path: str, blob: int): State = {
    val s2 = if (s.stored.contains(blob)) s
      else s.with("stored", s.stored.union(Set(blob))).with("young", s.young.union(Set(blob)))
    s2.with("branch", applied(s2.branch, Map(path -> Put(blob)), 0))
  }

  /// The grace period passes: every blob is old.
  pure def graceNext(s: State): State = s.with("young", Set())

  // ---------- gc ----------

  pure def gcLeaseCan(s: State): bool = s.gc == GcIdle

  pure def gcLeaseNext(s: State): State = s.with("gc", GcDraining)

  /// Once no edit holds the shared lease: mark what the branch and the draft name, and
  /// doom the rest that is old.
  pure def gcMarkCan(s: State): bool = s.gc == GcDraining and (not(LEASE) or not(anyLeased(s)))

  pure def gcMarkNext(s: State): State = {
    val live = s.branch.named.union(if (ROOTS) draftBlobs(s.draft) else Set())
    s.with("gc", GcSweeping({ live: live, doomed: s.stored.filter(b => not(live.contains(b)) and not(s.young.contains(b))) }))
  }

  pure def gcDeleteCan(s: State, b: int): bool = match s.gc {
    | GcSweeping(g) => g.doomed.contains(b)
    | _ => false
  }

  pure def gcDeleteNext(s: State, b: int): State = match s.gc {
    | GcSweeping(g) =>
      s.with("stored", s.stored.exclude(Set(b)))
       .with("gc", GcSweeping({ live: g.live, doomed: g.doomed.exclude(Set(b)) }))
    | _ => s
  }

  pure def gcDoneCan(s: State): bool = match s.gc {
    | GcSweeping(g) => g.doomed == Set()
    | _ => false
  }

  pure def gcDoneNext(s: State): State = s.with("gc", GcIdle)

  // ---------- actions ----------

  var state: State

  action init = state' = INITIAL

  action edit(c: str, path: str, blob: int): bool = all { editCan(state, c), state' = editNext(state, c, path, blob) }
  action upload(c: str): bool = all { uploadCan(state, c), state' = uploadNext(state, c) }
  action read(c: str): bool = all { readCan(state, c), state' = readNext(state, c) }
  action write(c: str): bool = all { writeCan(state, c), state' = writeNext(state, c) }
  action publish(c: str): bool = all { publishCan(state, c), state' = publishNext(state, c) }
  action pubRead(c: str): bool = all { pubReadCan(state, c), state' = pubReadNext(state, c) }
  action pubSeal(c: str): bool = all { pubSealCan(state, c), state' = pubSealNext(state, c) }
  action pubCommit(c: str): bool = all { pubCommitCan(state, c), state' = pubCommitNext(state, c) }
  action pubMoved(c: str): bool = all { pubMovedCan(state, c), state' = pubMovedNext(state, c) }
  action pubReseal(c: str): bool = all { pubResealCan(state, c), state' = pubResealNext(state, c) }
  action pubFinish(c: str): bool = all { pubFinishCan(state, c), state' = pubFinishNext(state, c) }
  action pubUnseal(c: str): bool = all { pubUnsealCan(state, c), state' = pubUnsealNext(state, c) }
  action discard(c: str): bool = all { discardCan(state, c), state' = discardNext(state, c) }
  action discWrite(c: str): bool = all { discWriteCan(state, c), state' = discWriteNext(state, c) }
  action rebase(c: str): bool = all { rebaseCan(state, c), state' = rebaseNext(state, c) }
  action rebWrite(c: str): bool = all { rebWriteCan(state, c), state' = rebWriteNext(state, c) }
  action crash(c: str): bool = all { crashCan(state, c), state' = crashNext(state, c) }
  action other(path: str, blob: int): bool = all { otherCan(state), state' = otherNext(state, path, blob) }
  action grace: bool = state' = graceNext(state)
  action gcLease: bool = all { gcLeaseCan(state), state' = gcLeaseNext(state) }
  action gcMark: bool = all { gcMarkCan(state), state' = gcMarkNext(state) }
  action gcDelete(b: int): bool = all { gcDeleteCan(state, b), state' = gcDeleteNext(state, b) }
  action gcDone: bool = all { gcDoneCan(state), state' = gcDoneNext(state) }

  // ---------- properties ----------

  /// Every blob an open or sealed draft names is stored: publishing it, or reading it, never
  /// finds content gone.
  val draftIsComplete: bool = draftBlobs(state.draft).forall(b => state.stored.contains(b))

  /// Every blob the branch names is stored.
  val branchIsComplete: bool = state.branch.named.forall(b => state.stored.contains(b))

  /// A seal lands at most once.
  val landsOnce: bool = state.branch.markers.foldl(true, (ok, m) => ok and (m == 0 or landedCount(state.branch, m) == 1))

  /// A publish told "conflict" landed nothing for its seal.
  val conflictedLandedNothing: bool = CLIENTS.forall(c => match state.clients.get(c).res {
    | Conflicted(q) => not(landed(state.branch, q))
    | _ => true
  })

  /// A published draft's seal is on the branch.
  val publishedIsLanded: bool = match state.draft {
    | Some(d) => match d.state {
      | DPublished(q) => landed(state.branch, q)
      | _ => true
    }
    | NoDraft => true
  }

  /// An open draft's seal (if it had one) is not on the branch: its changes were not
  /// published, so publishing it again is not a second landing.
  val openIsUnpublished: bool = match state.draft {
    | Some(d) => d.state != DOpen or d.seq == 0 or not(landed(state.branch, d.seq))
    | NoDraft => true
  }

  val safety: bool = all {
    draftIsComplete,
    branchIsComplete,
    landsOnce,
    conflictedLandedNothing,
    publishedIsLanded,
    openIsUnpublished,
  }
}
