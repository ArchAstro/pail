// -*- mode: Bluespec; -*-
/// Interleavings the real drafts (`src/draft.rs`) and gc must follow (`drafts.qnt`), step by
/// step: `tests/drafts_refinement.rs` runs each against the real code over one bucket and
/// compares the whole state after every step. The branch starts with `a` holding blob 1,
/// old. Most runs begin with alice opening a draft with `a` = 2. The assertions spell out
/// what each run shows.
module draftsScenarios {
  import drafts.* from "./drafts"

  pure def draftOf(s: State): Draft = match s.draft {
    | Some(d) => d
    | NoDraft => { ver: 0, base: 0, changes: Map(), state: DDiscarded, seq: 0 }
  }

  /// Two people edit at once: both read no draft; the second write finds the first's
  /// draft, reads it and adds to it. Neither edit is lost.
  /// @conformance
  run concurrentEditsRun = init
    .then(edit("alice", "a", 2))
    .then(edit("bob", "b", 3))
    .then(upload("alice"))
    .then(upload("bob"))
    .then(read("alice"))
    .then(read("bob"))
    .then(write("alice"))
    .then(write("bob"))
    .then(read("bob"))
    .then(write("bob"))
    .then(all {
      assert(all {
        draftOf(state).changes == Map("a" -> Put(2), "b" -> Put(3)),
        draftOf(state).ver == 2,
        draftOf(state).base == 1,
        state.clients.get("alice").res == Acked,
        state.clients.get("bob").res == Acked,
        not(state.clients.get("bob").leased),
      }),
      state' = state,
    })

  /// An edit that read the draft open loses its write to the seal, reads it sealed and is
  /// refused: what is published is exactly what was sealed.
  /// @conformance
  run editRefusedOnceSealedRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(edit("bob", "b", 3))
    .then(upload("bob"))
    .then(read("bob"))
    .then(publish("carol"))
    .then(pubRead("carol"))
    .then(pubSeal("carol"))
    .then(write("bob"))
    .then(read("bob"))
    .then(pubCommit("carol"))
    .then(pubFinish("carol"))
    .then(all {
      assert(all {
        state.clients.get("bob").res == Refused,
        state.clients.get("carol").res == Acked,
        draftOf(state).state == DPublished(1),
        state.branch.files == Map("a" -> 2),
        state.branch.markers == [1],
      }),
      state' = state,
    })

  /// alice's publish lands its commit and dies before recording it; someone commits on
  /// top. bob's publish finds the draft sealed, its base no longer the head, and its marker
  /// on the branch: it records the landing instead of committing again.
  /// @conformance
  run resumeAfterCrashRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(publish("alice"))
    .then(pubRead("alice"))
    .then(pubSeal("alice"))
    .then(pubCommit("alice"))
    .then(crash("alice"))
    .then(other("b", 3))
    .then(publish("bob"))
    .then(pubRead("bob"))
    .then(pubCommit("bob"))
    .then(pubMoved("bob"))
    .then(pubFinish("bob"))
    .then(all {
      assert(all {
        state.branch.markers == [1, 0],
        state.clients.get("bob").res == Acked,
        draftOf(state).state == DPublished(1),
      }),
      state' = state,
    })

  /// Two publishes of one sealed draft at once (`drafts_sim` found the first design landing
  /// it twice): alice seals; bob reads it sealed and goes to commit; alice's commit lands;
  /// bob's finds the head moved and the seal's marker on it. One landing.
  /// @conformance
  run twoPublishesOfOneSealRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(publish("alice"))
    .then(pubRead("alice"))
    .then(pubSeal("alice"))
    .then(publish("bob"))
    .then(pubRead("bob"))
    .then(pubCommit("alice"))
    .then(pubCommit("bob"))
    .then(pubMoved("bob"))
    .then(pubFinish("bob"))
    .then(pubFinish("alice"))
    .then(all {
      assert(all {
        state.branch.markers == [1],
        state.clients.get("alice").res == Acked,
        state.clients.get("bob").res == Acked,
      }),
      state' = state,
    })

  /// Someone changed `a` on the branch since the draft's base: the publish reports the
  /// conflict and opens the draft again, unchanged.
  /// @conformance
  run conflictRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(other("a", 3))
    .then(publish("alice"))
    .then(pubRead("alice"))
    .then(pubSeal("alice"))
    .then(pubCommit("alice"))
    .then(pubMoved("alice"))
    .then(pubUnseal("alice"))
    .then(all {
      assert(all {
        state.clients.get("alice").res == Conflicted(1),
        draftOf(state).state == DOpen,
        draftOf(state).changes == Map("a" -> Put(2)),
        state.branch.markers == [0],
      }),
      state' = state,
    })

  /// The branch moved, but not under the draft's paths: the publish reseals onto the head
  /// under a new seal and lands that.
  /// @conformance
  run resealRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(other("b", 3))
    .then(publish("alice"))
    .then(pubRead("alice"))
    .then(pubSeal("alice"))
    .then(pubCommit("alice"))
    .then(pubMoved("alice"))
    .then(pubReseal("alice"))
    .then(pubCommit("alice"))
    .then(pubFinish("alice"))
    .then(all {
      assert(all {
        state.branch.markers == [0, 2],
        state.branch.files == Map("a" -> 2, "b" -> 3),
        draftOf(state).state == DPublished(2),
        draftOf(state).base == 2,
        state.seals == 2,
      }),
      state' = state,
    })

  /// A discarded draft's blob grows old. carol's edit uploads the same content (the
  /// upload writes nothing: the blob stays old) and gc starts before her draft write. gc
  /// waits for her lease, then keeps what her draft names.
  /// @conformance
  run gcWaitsForAnEditRun = init
    .then(edit("alice", "b", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(discard("bob")).then(discWrite("bob"))
    .then(grace)
    .then(edit("carol", "b", 2))
    .then(upload("carol"))
    .then(gcLease)
    .then(read("carol"))
    .then(write("carol"))
    .then(gcMark)
    .then(gcDone)
    .then(all {
      assert(all {
        state.stored == Set(1, 2),
        draftOf(state).changes == Map("b" -> Put(2)),
        draftOf(state).state == DOpen,
      }),
      state' = state,
    })

  /// A discarded draft's blob, once old, is collected.
  /// @conformance
  run gcCollectsADiscardedDraftRun = init
    .then(edit("alice", "b", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(discard("bob")).then(discWrite("bob"))
    .then(grace)
    .then(gcLease)
    .then(gcMark)
    .then(gcDelete(2))
    .then(gcDone)
    .then(all {
      assert(all { state.stored == Set(1), draftOf(state).state == DDiscarded }),
      state' = state,
    })

  /// An edit after a discard starts a new draft on the head.
  /// @conformance
  run editAfterDiscardRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(discard("bob"))
    .then(discWrite("bob"))
    .then(edit("bob", "b", 3))
    .then(upload("bob"))
    .then(read("bob"))
    .then(write("bob"))
    .then(all {
      assert(all {
        draftOf(state).changes == Map("b" -> Put(3)),
        draftOf(state).ver == 3,
        draftOf(state).state == DOpen,
        draftOf(state).seq == 0,
      }),
      state' = state,
    })

  /// A publish stalled at its unseal while the draft was reopened, discarded and started
  /// again, and the new draft sealed under the same seal count. The stale unseal must not
  /// open the new draft (seals name their incarnation): it starts over and finds the new
  /// draft sealed, and the new publish lands.
  /// @conformance
  run staleUnsealAcrossIncarnationsRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(other("a", 3))
    .then(publish("bob")).then(pubRead("bob")).then(pubSeal("bob")).then(pubCommit("bob")).then(pubMoved("bob"))
    .then(publish("carol")).then(pubRead("carol")).then(pubCommit("carol")).then(pubMoved("carol")).then(pubUnseal("carol"))
    .then(discard("carol")).then(discWrite("carol"))
    .then(edit("alice", "b", 3)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(publish("carol")).then(pubRead("carol")).then(pubSeal("carol"))
    .then(pubUnseal("bob"))
    .then(pubCommit("carol")).then(pubFinish("carol"))
    .then(pubRead("bob"))
    .then(all {
      assert(all {
        state.clients.get("carol").res == Acked,
        state.clients.get("bob").res == Acked,
        draftOf(state).state == DPublished(2),
        state.branch.markers == [0, 2],
      }),
      state' = state,
    })

  /// bob sealed and stalled; carol resumed, resealed onto the moved head and published.
  /// bob's commit finds the head moved and his seal no longer the draft's: he starts over
  /// and finds it published, instead of reporting his own landed change as a conflict.
  /// @conformance
  run stalePublishAfterAnotherPublishedRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(publish("bob")).then(pubRead("bob")).then(pubSeal("bob"))
    .then(other("b", 3))
    .then(publish("carol")).then(pubRead("carol")).then(pubCommit("carol")).then(pubMoved("carol"))
    .then(pubReseal("carol")).then(pubCommit("carol")).then(pubFinish("carol"))
    .then(pubCommit("bob")).then(pubMoved("bob")).then(pubRead("bob"))
    .then(all {
      assert(all {
        state.clients.get("bob").res == Acked,
        state.clients.get("carol").res == Acked,
        state.branch.markers == [0, 2],
      }),
      state' = state,
    })

  /// A conflict is resolved: the person keeps their version and rebases the draft onto the
  /// head, and the next publish lands.
  /// @conformance
  run conflictResolvedByRebaseRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(other("a", 3))
    .then(publish("alice")).then(pubRead("alice")).then(pubSeal("alice")).then(pubCommit("alice"))
    .then(pubMoved("alice")).then(pubUnseal("alice"))
    .then(rebase("alice")).then(rebWrite("alice"))
    .then(publish("alice")).then(pubRead("alice")).then(pubSeal("alice")).then(pubCommit("alice")).then(pubFinish("alice"))
    .then(all {
      assert(all {
        state.clients.get("alice").res == Acked,
        state.branch.files == Map("a" -> 2),
        state.branch.markers == [0, 2],
      }),
      state' = state,
    })

  /// An edit after a publish starts a new draft on the head, under the same key.
  /// @conformance
  run editAfterPublishRun = init
    .then(edit("alice", "a", 2)).then(upload("alice")).then(read("alice")).then(write("alice"))
    .then(publish("alice")).then(pubRead("alice")).then(pubSeal("alice")).then(pubCommit("alice")).then(pubFinish("alice"))
    .then(edit("bob", "b", 3)).then(upload("bob")).then(read("bob")).then(write("bob"))
    .then(all {
      assert(all {
        draftOf(state).changes == Map("b" -> Put(3)),
        draftOf(state).state == DOpen,
        draftOf(state).base == 2,
        draftOf(state).seq == 0,
      }),
      state' = state,
    })
}
