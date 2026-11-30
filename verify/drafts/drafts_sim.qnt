// -*- mode: Bluespec; -*-
/// `drafts.qnt` under random interleavings, with a ghost remembering the edits that were
/// acknowledged, for the property that needs history: an acknowledged edit is kept until it
/// is published or the draft is discarded. (The refinement cannot see ghosts, so they stay
/// out of `drafts.qnt`'s state.) `npm run simulate:drafts` checks `simSafety` here;
/// `npm run mutate:drafts` flips each design switch of `drafts.qnt` and expects a violation.
module draftsSim {
  import drafts.* from "./drafts"

  type Ghost = {
    // Acknowledged edits not yet published or discarded: the latest change of each path.
    pending: str -> Change,
    // Witnesses.
    resumed: bool,
    deleted: bool,
    refusedEdit: bool,
  }

  var ghost: Ghost

  pure val GHOST0: Ghost = { pending: Map(), resumed: false, deleted: false, refusedEdit: false }

  /// What client `c`'s step from `s` to `t` did to the ghost.
  pure def ghostAfter(g: Ghost, s: State, c: str, t: State): Ghost = {
    val g1 = match phaseOf(s, c) {
      | EditWrite(e) =>
        if (phaseOf(t, c) == Idle and t.clients.get(c).res == Acked) { ...g, pending: g.pending.put(e.path, e.change) }
        else g
      | EditRead(_) =>
        if (phaseOf(t, c) == Idle and t.clients.get(c).res == Refused) { ...g, refusedEdit: true } else g
      | PubCommit(x) =>
        if (t.branch.ver > s.branch.ver) {
          ...g,
          pending: g.pending.keys()
            .filter(p => not(x.changes.keys().contains(p) and x.changes.get(p) == g.pending.get(p)))
            .mapBy(p => g.pending.get(p)),
        } else g
      | PubMoved(_) => match phaseOf(t, c) { | PubFinish(_) => { ...g, resumed: true } | _ => g }
      | DiscWrite(_) => if (isNone(t.draft) and not(isNone(s.draft))) { ...g, pending: Map() } else g
      | _ => g
    }
    g1
  }

  action simInit = all { state' = INITIAL, ghost' = GHOST0 }

  /// A client's next step: whichever of its steps is enabled.
  action clientStep(c: str): bool = {
    val t = if (uploadCan(state, c)) uploadNext(state, c)
      else if (readCan(state, c)) readNext(state, c)
      else if (writeCan(state, c)) writeNext(state, c)
      else if (pubReadCan(state, c)) pubReadNext(state, c)
      else if (pubSealCan(state, c)) pubSealNext(state, c)
      else if (pubCommitCan(state, c)) pubCommitNext(state, c)
      else if (pubMovedCan(state, c)) pubMovedNext(state, c)
      else if (pubResealCan(state, c)) pubResealNext(state, c)
      else if (pubFinishCan(state, c)) pubFinishNext(state, c)
      else if (pubUnsealCan(state, c)) pubUnsealNext(state, c)
      else if (discWriteCan(state, c)) discWriteNext(state, c)
      else if (rebWriteCan(state, c)) rebWriteNext(state, c)
      else state
    all {
      phaseOf(state, c) != Idle,
      state' = t,
      ghost' = ghostAfter(ghost, state, c, t),
    }
  }

  action simBegin(c: str, path: str, blob: int, kind: int): bool = any {
    all { kind <= 3, editCan(state, c), state' = editNext(state, c, path, blob), ghost' = ghost },
    all { kind == 4, publishCan(state, c), state' = publishNext(state, c), ghost' = ghost },
    all { kind == 6, rebaseCan(state, c), state' = rebaseNext(state, c), ghost' = ghost },
    all {
      kind == 5, discardCan(state, c),
      state' = discardNext(state, c),
      // Discarding no draft is acknowledged at once.
      ghost' = if (isNone(state.draft)) { ...ghost, pending: Map() } else ghost,
    },
  }

  action simWorld(c: str, path: str, blob: int, b: int, kind: int): bool = any {
    all { kind == 1, crashCan(state, c), state' = crashNext(state, c), ghost' = ghost },
    all { kind == 2, otherCan(state), state' = otherNext(state, path, blob), ghost' = ghost },
    all { kind == 3, state' = graceNext(state), ghost' = ghost },
    all { kind == 4, gcLeaseCan(state), state' = gcLeaseNext(state), ghost' = ghost },
    all { kind == 5, gcMarkCan(state), state' = gcMarkNext(state), ghost' = ghost },
    all { kind == 6, gcDeleteCan(state, b), state' = gcDeleteNext(state, b), ghost' = { ...ghost, deleted: true } },
    all { kind == 7, gcDoneCan(state), state' = gcDoneNext(state), ghost' = ghost },
  }

  /// Client steps are likelier than beginnings and the world, so that calls get to finish.
  action simStep = {
    nondet c = CLIENTS.oneOf()
    nondet path = PATHS.oneOf()
    nondet blob = Set(0, 1, 2, 3).oneOf()
    nondet b = BLOBS.oneOf()
    nondet kind = 1.to(7).oneOf()
    nondet n = 1.to(10).oneOf()
    any {
      all { n <= 5, clientStep(c) },
      all { n >= 6 and n <= 7, simBegin(c, path, blob, kind) },
      all { n >= 8, simWorld(c, path, if (blob == 0) 1 else blob, b, kind) },
    }
  }

  // ---------- properties that need the ghost ----------

  /// Every acknowledged edit not yet published or discarded is in the draft, open or sealed.
  val editsAreKept: bool = ghost.pending.keys().forall(p => match state.draft {
    | Some(d) => d.state != DPublished(d.seq) and d.changes.keys().contains(p) and d.changes.get(p) == ghost.pending.get(p)
      and match d.state { | DPublished(_) => false | _ => true }
    | NoDraft => false
  })

  val simSafety: bool = all { safety, editsAreKept }

  // ---------- witnesses: each is violated by a run that reaches the case ----------

  val neverPublished: bool = match state.draft {
    | Some(d) => match d.state { | DPublished(_) => false | _ => true }
    | NoDraft => true
  }
  val neverConflicted: bool = CLIENTS.forall(c => match state.clients.get(c).res { | Conflicted(_) => false | _ => true })
  val neverResumed: bool = not(ghost.resumed)
  val neverGcDeletes: bool = not(ghost.deleted)
  val neverRefusedEdit: bool = not(ghost.refusedEdit)
}
