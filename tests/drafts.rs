//! Drafts through the library: two people editing one draft, publishing it, a publish that
//! dies after its commit landed and is finished by the next, a conflicting publish, and gc
//! keeping what a draft names. The protocol is `verify/drafts/drafts.qnt`; its scenarios
//! run against this code in `tests/drafts_refinement.rs`.

use std::collections::BTreeMap;

use bytes::Bytes;
use pail::draft::{Draft, DraftState, PubPhase, Publish, file};
use pail::gc::{GcOptions, gc_with};
use pail::repo::{CommitFields, CommitRequest, ConflictError, FileInput, Repo};
use pail::store::Store;

fn fields(msg: &str) -> CommitFields {
    CommitFields {
        author: "Web App <app@example.com>".into(),
        author_date: "0 +0000".into(),
        committer: "Web App <app@example.com>".into(),
        committer_date: "0 +0000".into(),
        message: msg.into(),
        meta: BTreeMap::new(),
    }
}

/// Bigger than an inline file, so it lives in a pack.
fn text(s: &str) -> Bytes {
    Bytes::from(format!("{s}\n{}", "x".repeat(100)))
}

async fn commit_main(repo: &Repo, path: &str, data: Bytes) {
    let base = repo.read_ref("main").await.unwrap().map(|(h, _)| h);
    let entries = repo
        .write_files(
            &[FileInput {
                path: path.into(),
                kind: pail::manifest::Kind::File,
                data,
            }],
            &Default::default(),
        )
        .await
        .unwrap();
    let f = fields(&format!("{path} on main"));
    repo.commit(CommitRequest {
        branch: "main".into(),
        base,
        delta: entries
            .into_iter()
            .map(|e| (e.path.clone(), Some(e)))
            .collect(),
        author: f.author,
        author_date: f.author_date,
        committer: f.committer,
        committer_date: f.committer_date,
        message: f.message,
        meta: f.meta,
    })
    .await
    .unwrap();
}

fn bucket() -> (tempfile::TempDir, String) {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    (dir, url)
}

/// Each person is their own process: their own `Repo` over the same bucket.
fn person(url: &str) -> Repo {
    Repo::with_store(Store::open(url).unwrap(), None)
}

#[tokio::test]
async fn two_people_edit_one_draft_and_publish_it() {
    let (_d, url) = bucket();
    let (alice, bob) = (person(&url), person(&url));
    commit_main(&alice, "README.md", text("hello")).await;

    // Both edit the same draft; neither overwrites the other.
    let da = Draft::new(&alice, "main", "ws-1").unwrap();
    let db = Draft::new(&bob, "main", "ws-1").unwrap();
    let (a, b) = tokio::join!(
        da.edit(vec![file("src/a.rs", text("alice"))], vec![]),
        db.edit(
            vec![file("src/b.rs", text("bob"))],
            vec!["README.md".into()]
        ),
    );
    a.unwrap();
    b.unwrap();
    let (doc, _) = da.load().await.unwrap().unwrap();
    assert_eq!(
        doc.changes.keys().collect::<Vec<_>>(),
        ["README.md", "src/a.rs", "src/b.rs"]
    );
    // The draft reads as the base with its changes on top.
    assert_eq!(
        da.read_file(&doc, "src/a.rs").await.unwrap(),
        Some(text("alice"))
    );
    assert_eq!(da.read_file(&doc, "README.md").await.unwrap(), None);

    // Publish: one commit on main carrying the marker; the draft is published.
    let p = db.publish(fields("workspace 1")).await.unwrap();
    let (head, _) = alice.read_ref("main").await.unwrap().unwrap();
    assert_eq!(head, p.commit);
    let c = alice.commit_obj(&head).await.unwrap();
    assert!(c.meta.get("pail.draft").unwrap().starts_with("main/ws-1#"));
    let root = alice.root_of(Some(head)).await.unwrap();
    assert!(alice.get_entry(root, "README.md").await.unwrap().is_none());
    assert!(alice.get_entry(root, "src/b.rs").await.unwrap().is_some());

    // Publishing again is the same landing.
    assert_eq!(da.publish(fields("again")).await.unwrap(), p);
    // The next edit starts a new draft under the same id, on the new head.
    let next = da
        .edit(vec![file("late.txt", text("late"))], vec![])
        .await
        .unwrap();
    assert_eq!(next.base, Some(p.commit));
    assert_ne!(next.nonce, doc.nonce);
    assert_eq!(next.changes.keys().collect::<Vec<_>>(), ["late.txt"]);
}

#[tokio::test]
async fn a_publish_that_died_after_landing_is_finished_by_the_next() {
    let (_d, url) = bucket();
    let (alice, bob) = (person(&url), person(&url));
    commit_main(&alice, "a.txt", text("a0")).await;
    let da = Draft::new(&alice, "main", "ws").unwrap();
    da.edit(vec![file("a.txt", text("a1"))], vec![])
        .await
        .unwrap();

    // Alice's publish seals and commits, then dies before recording it.
    let mut p = Publish::new(da.clone(), fields("ws"));
    while !matches!(p.phase, PubPhase::Finish { .. }) {
        assert!(p.step().await.unwrap().is_none());
    }
    drop(p);
    // Someone else commits on top meanwhile.
    commit_main(&bob, "other.txt", text("o")).await;

    // Bob's publish finds the draft sealed, its commit not on the base any more, and its
    // marker on the branch: it records the landing instead of committing again.
    let db = Draft::new(&bob, "main", "ws").unwrap();
    let out = db.publish(fields("ws")).await.unwrap();
    let mut landings = 0;
    for (_, c) in bob
        .log(bob.read_ref("main").await.unwrap().unwrap().0, 10)
        .await
        .unwrap()
    {
        landings += c.meta.contains_key("pail.draft") as usize;
    }
    assert_eq!(landings, 1, "the draft landed once");
    let (doc, _) = db.load().await.unwrap().unwrap();
    assert_eq!(
        doc.state,
        DraftState::Published {
            seal: out.seal,
            commit: out.commit
        }
    );
}

#[tokio::test]
async fn a_conflicting_publish_opens_the_draft_again() {
    let (_d, url) = bucket();
    let (alice, bob) = (person(&url), person(&url));
    commit_main(&alice, "a.txt", text("a0")).await;
    let da = Draft::new(&alice, "main", "ws").unwrap();
    da.edit(vec![file("a.txt", text("mine"))], vec![])
        .await
        .unwrap();
    commit_main(&bob, "a.txt", text("theirs")).await;

    let err = da.publish(fields("ws")).await.unwrap_err();
    let c = err.downcast_ref::<ConflictError>().expect("a conflict");
    assert_eq!(c.paths, ["a.txt"]);
    let (doc, _) = da.load().await.unwrap().unwrap();
    assert_eq!(
        doc.state,
        DraftState::Open,
        "open again, for the person to resolve"
    );
    assert_eq!(
        da.read_file(&doc, "a.txt").await.unwrap(),
        Some(text("mine"))
    );

    // Publishing again without resolving conflicts again.
    assert!(da.publish(fields("ws")).await.is_err());
    // The person merges, then rebases onto the head: the next publish lands the merge.
    da.edit(vec![file("a.txt", text("merged"))], vec![])
        .await
        .unwrap();
    da.rebase().await.unwrap();
    let out = da.publish(fields("ws")).await.unwrap();
    let root = alice.root_of(Some(out.commit)).await.unwrap();
    let e = alice.get_entry(root, "a.txt").await.unwrap().unwrap();
    assert_eq!(alice.read_files(&[e]).await.unwrap()[0], text("merged"));
}

/// A writer that died while combining leaves its intent pending for minutes. A draft's
/// commit onto its base does not combine: it lands past the intent instead of finding the
/// head "moved" while it is still the base and resealing for ever.
#[tokio::test]
async fn a_pending_intent_does_not_hold_up_a_publish() {
    let (_d, url) = bucket();
    let repo = person(&url);
    commit_main(&repo, "a.txt", text("a0")).await;
    // An intent id is `<nanoseconds since the epoch, 20 digits>-<random>`: a fresh one.
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    repo.store
        .put(
            &format!("intents/main/{now:020}-deadbeef.json"),
            bytes::Bytes::from_static(b"{}"),
        )
        .await
        .unwrap();
    let d = Draft::new(&repo, "main", "ws").unwrap();
    d.edit(vec![file("b.txt", text("b"))], vec![])
        .await
        .unwrap();
    let out = tokio::time::timeout(std::time::Duration::from_secs(10), d.publish(fields("ws")))
        .await
        .expect("publish finishes")
        .unwrap();
    assert_eq!(out.seal, 1, "landed under its first seal");
}

/// A branch deleted under a sealed draft: the publish reports a conflict and opens the draft
/// again, instead of failing and leaving it sealed (and so neither editable nor
/// discardable).
#[tokio::test]
async fn a_deleted_branch_opens_the_draft_again() {
    let (_d, url) = bucket();
    let repo = person(&url);
    commit_main(&repo, "a.txt", text("a0")).await;
    let d = Draft::new(&repo, "main", "ws").unwrap();
    d.edit(vec![file("a.txt", text("a1"))], vec![])
        .await
        .unwrap();
    repo.delete_branch("main").await.unwrap();
    let err = d.publish(fields("ws")).await.unwrap_err();
    assert!(err.downcast_ref::<ConflictError>().is_some(), "{err:#}");
    assert_eq!(d.load().await.unwrap().unwrap().0.state, DraftState::Open);
    d.discard().await.unwrap();
}

#[tokio::test]
async fn edits_refuse_paths_outside_the_tree() {
    let (_d, url) = bucket();
    let repo = person(&url);
    let d = Draft::new(&repo, "main", "ws").unwrap();
    for bad in ["", "/abs", "a/../b", "a//b", "dir/", "."] {
        assert!(
            d.edit(vec![file(bad, text("x"))], vec![]).await.is_err(),
            "{bad:?}"
        );
    }
}

#[tokio::test]
async fn a_publish_onto_a_moved_head_reseals_and_lands_once() {
    let (_d, url) = bucket();
    let (alice, bob) = (person(&url), person(&url));
    commit_main(&alice, "a.txt", text("a0")).await;
    let da = Draft::new(&alice, "main", "ws").unwrap();
    da.edit(vec![file("b.txt", text("b"))], vec![])
        .await
        .unwrap();
    commit_main(&bob, "c.txt", text("c")).await;

    let out = da.publish(fields("ws")).await.unwrap();
    assert_eq!(out.seal, 2, "sealed, then resealed onto the moved head");
    let head = alice.read_ref("main").await.unwrap().unwrap().0;
    assert_eq!(head, out.commit);
    let root = alice.root_of(Some(head)).await.unwrap();
    for p in ["a.txt", "b.txt", "c.txt"] {
        assert!(alice.get_entry(root, p).await.unwrap().is_some(), "{p}");
    }
}

#[tokio::test]
async fn gc_keeps_what_a_draft_names_and_frees_it_once_discarded() {
    let (_d, url) = bucket();
    let repo = person(&url);
    commit_main(&repo, "a.txt", text("a0")).await;
    let d = Draft::new(&repo, "main", "ws").unwrap();
    d.edit(vec![file("new.txt", text("only in the draft"))], vec![])
        .await
        .unwrap();
    let opts = |now| GcOptions {
        grace_secs: 0,
        dry_run: false,
        wait: std::time::Duration::from_secs(5),
        now: Some(now),
    };
    let later = 4_000_000_000;

    let report = gc_with(&repo, &opts(later)).await.unwrap();
    assert!(
        report.deleted.iter().all(|k| !k.starts_with("packs/")),
        "{:?}",
        report.deleted
    );
    let (doc, _) = d.load().await.unwrap().unwrap();
    assert_eq!(
        d.read_file(&doc, "new.txt").await.unwrap(),
        Some(text("only in the draft"))
    );

    d.discard().await.unwrap();
    let report = gc_with(&repo, &opts(later)).await.unwrap();
    assert_eq!(
        report
            .deleted
            .iter()
            .filter(|k| k.starts_with("packs/"))
            .count(),
        1,
        "the discarded draft's pack: {:?}",
        report.deleted
    );
}
