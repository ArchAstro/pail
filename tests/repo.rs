use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;

use bytes::Bytes;
use pail::hash::Hash;
use pail::manifest::{Entry, Kind, Loc, Page, encode_page};
use pail::pack::CHUNK_THRESHOLD;
use pail::repo::{CommitOptions, CommitRequest, ConflictError, Delta, FileInput, KnownHead, Repo};
use pail::store::Store;
use rand::rngs::StdRng;
use rand::{Rng, SeedableRng};

fn temp_repo() -> (tempfile::TempDir, Repo) {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    let repo = Repo::with_store(Store::open(&url).unwrap(), None);
    (dir, repo)
}

fn fake_entry(path: &str, v: u64) -> Entry {
    let mut h = [0u8; 32];
    h[..8].copy_from_slice(&v.to_le_bytes());
    Entry {
        path: path.into(),
        kind: Kind::File,
        size: v,
        hash: Hash(h),
        loc: Loc::Inline(vec![]),
    }
}

fn random_path(rng: &mut StdRng) -> String {
    let dirs = ["src", "src/a", "src/b/c", "docs", "lib/x", "z"];
    format!(
        "{}/f{:05}.rs",
        dirs[rng.random_range(0..dirs.len())],
        rng.random_range(0..40_000)
    )
}

/// Incremental `apply_delta` must produce exactly the tree a from-scratch build produces,
/// and `diff` must report exactly the changes applied.
#[tokio::test]
async fn incremental_tree_is_canonical() {
    let (_d, repo) = temp_repo();
    let empty = repo.root_of(None).await.unwrap();
    let mut rng = StdRng::seed_from_u64(7);
    let mut model: BTreeMap<String, Entry> = BTreeMap::new();
    for i in 0..12_000 {
        let p = random_path(&mut rng);
        model.insert(p.clone(), fake_entry(&p, i));
    }
    let full: Delta = model
        .iter()
        .map(|(k, v)| (k.clone(), Some(v.clone())))
        .collect();
    let t = repo.apply_delta(empty, &full).await.unwrap();
    for p in &t.pages {
        repo.store
            .put_new(&format!("pages/{}", p.hash.hex()), p.data.clone())
            .await
            .unwrap();
    }
    let mut root = t.root;

    for round in 0..60 {
        let mut delta: Delta = BTreeMap::new();
        let n = rng.random_range(1..300);
        let keys: Vec<String> = model.keys().cloned().collect();
        for _ in 0..n {
            match rng.random_range(0..3) {
                0 => {
                    let p = random_path(&mut rng);
                    delta.insert(p.clone(), Some(fake_entry(&p, rng.random())));
                }
                1 if !keys.is_empty() => {
                    let p = &keys[rng.random_range(0..keys.len())];
                    delta.insert(p.clone(), Some(fake_entry(p, rng.random())));
                }
                _ if !keys.is_empty() => {
                    let p = &keys[rng.random_range(0..keys.len())];
                    delta.insert(p.clone(), None);
                }
                _ => {}
            }
        }
        // Occasionally delete a large contiguous block to force page merges.
        if round % 10 == 9 {
            for k in keys
                .iter()
                .skip(rng.random_range(0..keys.len()))
                .take(2_000)
            {
                delta.insert(k.clone(), None);
            }
        }
        let before = model.clone();
        for (k, v) in &delta {
            match v {
                Some(e) => {
                    model.insert(k.clone(), e.clone());
                }
                None => {
                    model.remove(k);
                }
            }
        }
        let inc = repo.apply_delta(root, &delta).await.unwrap();
        for p in &inc.pages {
            repo.store
                .put_new(&format!("pages/{}", p.hash.hex()), p.data.clone())
                .await
                .unwrap();
        }
        let scratch_delta: Delta = model
            .iter()
            .map(|(k, v)| (k.clone(), Some(v.clone())))
            .collect();
        let scratch = repo.apply_delta(empty, &scratch_delta).await.unwrap();
        assert_eq!(
            inc.root, scratch.root,
            "round {round}: incremental root differs from scratch build"
        );
        assert_eq!(inc.files as usize, model.len());

        let got: Vec<Entry> = repo.entries(inc.root).await.unwrap();
        assert_eq!(got, model.values().cloned().collect::<Vec<_>>());

        let changes = repo.diff(root, inc.root).await.unwrap();
        let expected: Vec<String> = delta
            .iter()
            .filter(|(k, v)| match (before.get(*k), v) {
                (None, None) => false,
                (Some(a), Some(b)) => !a.same_content(b),
                _ => true,
            })
            .map(|(k, _)| k.clone())
            .collect();
        assert_eq!(
            changes.iter().map(|c| c.path.clone()).collect::<Vec<_>>(),
            expected,
            "round {round}"
        );
        root = inc.root;
    }
}

#[tokio::test]
async fn files_roundtrip_all_storage_classes() {
    let (_d, repo) = temp_repo();
    let mut rng = StdRng::seed_from_u64(1);
    let big: Vec<u8> = (0..3_500_000).map(|_| rng.random::<u8>() % 16).collect();
    let inputs = vec![
        FileInput {
            path: "a/empty".into(),
            kind: Kind::File,
            data: Bytes::new(),
        },
        FileInput {
            path: "a/link".into(),
            kind: Kind::Symlink,
            data: Bytes::from_static(b"../target"),
        },
        FileInput {
            path: "a/small.txt".into(),
            kind: Kind::File,
            data: Bytes::from(vec![b'x'; 5000]),
        },
        FileInput {
            path: "a/dup.txt".into(),
            kind: Kind::Exec,
            data: Bytes::from(vec![b'x'; 5000]),
        },
        FileInput {
            path: "b/big.bin".into(),
            kind: Kind::File,
            data: Bytes::from(big),
        },
    ];
    let entries = repo.write_files(&inputs, &HashMap::new()).await.unwrap();
    assert!(matches!(entries[0].loc, Loc::Inline(_)));
    assert!(matches!(entries[2].loc, Loc::Pack { .. }));
    assert_eq!(
        entries[2].loc, entries[3].loc,
        "duplicate content stored once"
    );
    assert!(matches!(&entries[4].loc, Loc::Chunks(c) if c.len() > 1));
    let back = repo.read_files(&entries).await.unwrap();
    for (i, b) in inputs.iter().zip(back) {
        assert_eq!(i.data, b, "{}", i.path);
    }
}

#[tokio::test]
async fn streamed_writes_match_buffered_files_and_propagate_late_errors() {
    use futures::{TryStreamExt, stream};
    let (_dir, repo) = temp_repo();
    let mut data = vec![0; 10 << 20];
    StdRng::seed_from_u64(11).fill(&mut data[..]);
    let data = Bytes::from(data);
    for size in [0, 64, 65, CHUNK_THRESHOLD - 1, CHUNK_THRESHOLD, data.len()] {
        let input = FileInput {
            path: "file".into(),
            kind: Kind::Exec,
            data: data.slice(..size),
        };
        let (expected, _) = repo.prepare_files(std::slice::from_ref(&input), &HashMap::new());
        let frames = input
            .data
            .chunks(8317)
            .map(|part| Ok::<_, std::io::Error>(part));
        let before = repo.store.stats.snapshot().1;
        let (actual, uploads) = repo
            .prepare_stream(
                input.path.clone(),
                input.kind,
                stream::iter(frames).into_async_read(),
            )
            .await
            .unwrap();
        assert_eq!(actual, expected[0]);
        if size < CHUNK_THRESHOLD {
            assert_eq!(repo.store.stats.snapshot().1, before);
            assert_eq!(
                uploads.len(),
                usize::from(matches!(actual.loc, Loc::Pack { .. }))
            );
        } else {
            assert!(uploads.is_empty());
        }
        repo.upload(uploads).await.unwrap();
        assert_eq!(repo.read_files(&[actual]).await.unwrap()[0], input.data);
    }
    let frames = stream::iter([
        Ok(data),
        Err(std::io::Error::from(std::io::ErrorKind::InvalidData)),
    ]);
    assert!(
        repo.prepare_stream("broken".into(), Kind::File, frames.into_async_read())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn ranges_fetch_only_overlapping_chunks_and_check_their_hashes() {
    use futures::TryStreamExt;
    let (_dir, repo) = temp_repo();
    let mut data = vec![0; 10 << 20];
    StdRng::seed_from_u64(17).fill(&mut data[..]);
    let input = FileInput {
        path: "large".into(),
        kind: Kind::File,
        data: data.into(),
    };
    let files = repo
        .write_files(std::slice::from_ref(&input), &HashMap::new())
        .await
        .unwrap();
    let e = &files[0];
    let Loc::Chunks(chunks) = &e.loc else {
        panic!("expected chunks")
    };
    let boundary = chunks[0].len;
    let before = repo.store.stats.snapshot().0;
    let parts = repo
        .file_stream(e, boundary - 7..boundary + 7)
        .await
        .unwrap()
        .try_collect::<Vec<_>>()
        .await
        .unwrap();
    assert_eq!(repo.store.stats.snapshot().0 - before, 2);
    assert_eq!(
        parts.concat(),
        input.data[boundary as usize - 7..boundary as usize + 7]
    );

    let mut wrong = e.clone();
    wrong.hash = Hash::default();
    assert!(
        repo.file_stream(&wrong, 0..wrong.size)
            .await
            .unwrap()
            .try_collect::<Vec<_>>()
            .await
            .is_err()
    );
    repo.store
        .delete(&pail::pack::chunk_key(&chunks.last().unwrap().hash))
        .await
        .unwrap();
    let first = repo
        .file_stream(e, 0..1)
        .await
        .unwrap()
        .try_next()
        .await
        .unwrap()
        .unwrap();
    assert_eq!(first, input.data.slice(..1));
    assert!(repo.read_files(&files).await.is_err());
}

fn req(branch: &str, base: Option<Hash>, delta: Delta, msg: &str) -> CommitRequest {
    CommitRequest {
        branch: branch.into(),
        base,
        delta,
        author: "T <t@example.com>".into(),
        author_date: "0 +0000".into(),
        committer: "T <t@example.com>".into(),
        committer_date: "0 +0000".into(),
        message: msg.into(),
        meta: BTreeMap::new(),
    }
}

async fn put_files(repo: &Repo, files: &[(&str, &str)]) -> Delta {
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

#[tokio::test]
async fn trimming_metadata_refetches_only_stored_data() {
    let (_dir, repo) = temp_repo();
    let files = put_files(&repo, &[("example", "old")]).await;
    let old = repo
        .commit(req("main", None, files, "base"))
        .await
        .unwrap()
        .commit;
    let files = put_files(&repo, &[("example", "new")]).await;
    let new = repo
        .commit(req("main", Some(old), files, "edit"))
        .await
        .unwrap()
        .commit;
    let original = pail::snapshot::Snapshot::open(&repo, old).await.unwrap();
    assert_eq!(original.read("example").await.unwrap(), "old");
    let before = repo.store.stats.snapshot().0;
    repo.trim_metadata_cache(256);
    repo.commit_obj(&old).await.unwrap();
    assert_eq!(repo.store.stats.snapshot().0, before);
    repo.trim_metadata_cache(1);
    assert_eq!(original.read("example").await.unwrap(), "old");
    repo.commit_obj(&old).await.unwrap();
    assert!(repo.store.stats.snapshot().0 >= before + 2);
    let current = pail::snapshot::Snapshot::open(&repo, new).await.unwrap();
    assert_eq!(current.read("example").await.unwrap(), "new");
}

#[tokio::test]
async fn concurrent_commits_replay_or_conflict() {
    let (_d, repo) = temp_repo();
    let repo = Arc::new(repo);
    let d0 = put_files(&repo, &[("shared.txt", "v0"), ("x.txt", "x")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "init"))
        .await
        .unwrap()
        .commit;

    // 16 writers, disjoint paths, same base: all must land via CAS retry + replay.
    let mut tasks = vec![];
    for i in 0..16 {
        let repo = repo.clone();
        tasks.push(tokio::spawn(async move {
            let d = put_files(&repo, &[(&format!("w/{i}.txt"), &format!("writer {i}"))]).await;
            repo.commit(req("main", Some(c0), d, &format!("w{i}")))
                .await
                .unwrap()
        }));
    }
    let mut max_attempts = 0;
    for t in tasks {
        max_attempts = max_attempts.max(t.await.unwrap().attempts);
    }
    assert!(max_attempts > 1, "expected some CAS contention");
    let (head, _) = repo.read_ref("main").await.unwrap().unwrap();
    let c = repo.commit_obj(&head).await.unwrap();
    assert_eq!(c.files, 18);
    assert_eq!(c.generation, 16);

    // Overlapping path from a stale base must be a conflict, not a silent overwrite.
    let d = put_files(&repo, &[("shared.txt", "mine")]).await;
    repo.commit(req("main", Some(c0), d, "ok")).await.unwrap();
    let d = put_files(&repo, &[("shared.txt", "theirs")]).await;
    let err = repo
        .commit(req("main", Some(c0), d, "stale"))
        .await
        .unwrap_err();
    let conflict = err.downcast_ref::<ConflictError>().expect("conflict error");
    assert_eq!(conflict.paths, vec!["shared.txt".to_string()]);
}

/// Every commit's change list is exactly the manifest diff from the parent it landed on,
/// including commits replayed onto a newer head and edits that change nothing.
#[tokio::test]
async fn change_lists_match_manifest_diffs() {
    let (_d, repo) = temp_repo();
    let repo = Arc::new(repo);
    let d0 = put_files(
        &repo,
        &[("a.txt", "a0"), ("b.txt", "b0"), ("dir/c.txt", "c0")],
    )
    .await;
    let c0 = repo
        .commit(req("main", None, d0, "init"))
        .await
        .unwrap()
        .commit;
    // Concurrent writers from the same base: most land by replay onto someone else's commit.
    let mut tasks = vec![];
    for i in 0..8 {
        let repo = repo.clone();
        tasks.push(tokio::spawn(async move {
            let d = put_files(&repo, &[(&format!("w/{i}.txt"), &format!("writer {i}"))]).await;
            repo.commit(req("main", Some(c0), d, &format!("w{i}")))
                .await
                .unwrap()
        }));
    }
    for t in tasks {
        t.await.unwrap();
    }
    // A modification, a deletion, and a no-op rewrite of b.txt in one commit.
    let (head, _) = repo.read_ref("main").await.unwrap().unwrap();
    let mut d = put_files(&repo, &[("a.txt", "a1"), ("b.txt", "b0")]).await;
    d.insert("dir/c.txt".into(), None);
    repo.commit(req("main", Some(head), d, "edit"))
        .await
        .unwrap();

    let (mut cur, _) = repo.read_ref("main").await.unwrap().unwrap();
    let mut checked = 0;
    loop {
        let c = repo.commit_obj(&cur).await.unwrap();
        let listed = c.change_list().expect("new commits record their changes");
        let actual = repo
            .diff(repo.root_of(c.parent).await.unwrap(), c.root)
            .await
            .unwrap();
        let key = |cs: &[pail::manifest::Change]| -> Vec<(String, Option<Hash>, Option<Hash>)> {
            cs.iter()
                .map(|c| {
                    (
                        c.path.clone(),
                        c.old.as_ref().map(|e| e.hash),
                        c.new.as_ref().map(|e| e.hash),
                    )
                })
                .collect()
        };
        assert_eq!(key(&listed), key(&actual), "commit {}", c.message);
        for (l, a) in listed.iter().zip(&actual) {
            assert_eq!(
                l.new.as_ref().map(|e| &e.loc),
                a.new.as_ref().map(|e| &e.loc),
                "new side must locate the bytes"
            );
        }
        if c.message == "edit" {
            assert_eq!(
                listed.len(),
                2,
                "the no-op rewrite of b.txt is not a change"
            );
        }
        checked += 1;
        match c.parent {
            Some(p) => cur = p,
            None => break,
        }
    }
    assert_eq!(checked, 10);
}

/// Landing a stack races other writers on main: it retries until it lands in one piece, in
/// order and contiguous, and nobody's commit is lost.
#[tokio::test]
async fn stack_lands_atomically_under_contention() {
    let (_d, repo) = temp_repo();
    let repo = Arc::new(repo);
    let d0 = put_files(&repo, &[("base.txt", "b")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    repo.create_branch("stack", c0).await.unwrap();
    let mut tip = c0;
    for i in 0..5 {
        let d = put_files(&repo, &[(&format!("s/{i}.txt"), &format!("stack {i}"))]).await;
        tip = repo
            .commit(req("stack", Some(tip), d, &format!("s{i}")))
            .await
            .unwrap()
            .commit;
    }
    // Writers on main and the lander, all at once.
    let mut tasks = vec![];
    for i in 0..8 {
        let repo = repo.clone();
        tasks.push(tokio::spawn(async move {
            let d = put_files(&repo, &[(&format!("w/{i}.txt"), &format!("writer {i}"))]).await;
            repo.commit(req("main", Some(c0), d, &format!("w{i}")))
                .await
                .unwrap();
        }));
    }
    let lander = {
        let repo = repo.clone();
        tokio::spawn(async move {
            repo.land_stack("stack", "main", "Lander <l@x>", "1 +0000")
                .await
                .unwrap()
        })
    };
    for t in tasks {
        t.await.unwrap();
    }
    let out = lander.await.unwrap();
    assert_eq!(out.landed.len(), 5);
    // Walk main: 8 writers + 5 stack commits + base, the stack contiguous and in order.
    let (head, _) = repo.read_ref("main").await.unwrap().unwrap();
    let mut subjects = vec![];
    let mut cur = Some(head);
    while let Some(h) = cur {
        let c = repo.commit_obj(&h).await.unwrap();
        let listed = c.change_list().unwrap();
        let actual = repo
            .diff(repo.root_of(c.parent).await.unwrap(), c.root)
            .await
            .unwrap();
        assert_eq!(
            listed.iter().map(|x| &x.path).collect::<Vec<_>>(),
            actual.iter().map(|x| &x.path).collect::<Vec<_>>()
        );
        subjects.push(c.message.clone());
        cur = c.parent;
    }
    subjects.reverse();
    assert_eq!(subjects.len(), 14, "{subjects:?}");
    let s0 = subjects.iter().position(|s| s == "s0").unwrap();
    assert_eq!(
        &subjects[s0..s0 + 5],
        ["s0", "s1", "s2", "s3", "s4"],
        "{subjects:?}"
    );
    for i in 0..8 {
        assert!(
            subjects.contains(&format!("w{i}")),
            "writer {i} lost: {subjects:?}"
        );
    }
    let c = repo.commit_obj(&head).await.unwrap();
    assert_eq!(c.files, 1 + 5 + 8);
}

/// Landing a stack writes exactly one ref, once: `onto`. Commits are content-addressed
/// create-only puts; the branch and the reflog are untouched.
#[tokio::test]
async fn landing_a_stack_is_one_cas() {
    use std::sync::atomic::Ordering::Relaxed;
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("base.txt", "b")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    repo.create_branch("stack", c0).await.unwrap();
    let mut tip = c0;
    for i in 0..4 {
        let d = put_files(&repo, &[(&format!("s/{i}.txt"), &format!("stack {i}"))]).await;
        tip = repo
            .commit(req("stack", Some(tip), d, &format!("s{i}")))
            .await
            .unwrap()
            .commit;
    }
    let d = put_files(&repo, &[("other.txt", "theirs")]).await;
    repo.commit(req("main", Some(c0), d, "main moved"))
        .await
        .unwrap();
    for case in ["replay", "no-op"] {
        let before = repo.store.stats.cas.load(Relaxed);
        let out = repo
            .land_stack("stack", "main", "L <l@x>", "1 +0000")
            .await
            .unwrap();
        let cas = repo.store.stats.cas.load(Relaxed) - before;
        match case {
            "replay" => assert_eq!((out.landed.len(), cas), (4, 1), "{case}"),
            _ => assert_eq!((out.landed.len(), cas), (0, 0), "{case}"),
        }
    }
    assert_eq!(
        repo.read_ref("stack").await.unwrap().unwrap().0,
        tip,
        "the branch is untouched"
    );
    assert!(
        repo.store.list("reflog/").await.unwrap().is_empty(),
        "no reflog writes"
    );
    // Fast-forward: a fresh stack on the new main tip.
    let (main_tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    repo.create_branch("ff", main_tip).await.unwrap();
    let d = put_files(&repo, &[("ff.txt", "ff")]).await;
    let ff_tip = repo
        .commit(req("ff", Some(main_tip), d, "ff1"))
        .await
        .unwrap()
        .commit;
    let before = repo.store.stats.cas.load(Relaxed);
    let out = repo
        .land_stack("ff", "main", "L <l@x>", "1 +0000")
        .await
        .unwrap();
    assert!(out.fast_forward && out.tip == ff_tip);
    assert_eq!(repo.store.stats.cas.load(Relaxed) - before, 1);
}

/// The publish check sees the first fully written commit; when another writer lands between
/// the check and the CAS, the change is replayed without asking again and the outcome names
/// the checked commit (what `post-rewrite replay` reports). A failing check publishes nothing.
#[tokio::test(flavor = "multi_thread")]
async fn publish_check_runs_once_before_the_cas() {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    let repo = Repo::with_store(Store::open(&url).unwrap(), None);
    let d0 = put_files(&repo, &[("a.txt", "a")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "init"))
        .await
        .unwrap()
        .commit;

    // A refusing check: nothing published.
    let refuse = |_: &pail::repo::Publish| -> anyhow::Result<()> { anyhow::bail!("no") };
    let d = put_files(&repo, &[("b.txt", "b")]).await;
    assert!(
        repo.commit_with(req("main", Some(c0), d.clone(), "b"), Some(&refuse))
            .await
            .is_err()
    );
    assert_eq!(repo.read_ref("main").await.unwrap().unwrap().0, c0);

    // A check during which another writer lands on main.
    let seen = std::sync::Mutex::new(vec![]);
    let race = |p: &pail::repo::Publish| -> anyhow::Result<()> {
        seen.lock().unwrap().push(p.clone());
        let url = url.clone();
        std::thread::spawn(move || {
            tokio::runtime::Runtime::new().unwrap().block_on(async {
                let other = Repo::with_store(Store::open(&url).unwrap(), None);
                let d = put_files(&other, &[("c.txt", "c")]).await;
                other.commit(req("main", Some(c0), d, "c")).await.unwrap();
            })
        })
        .join()
        .unwrap();
        Ok(())
    };
    let out = repo
        .commit_with(req("main", Some(c0), d, "b"), Some(&race))
        .await
        .unwrap();
    let seen = seen.into_inner().unwrap();
    assert_eq!(seen.len(), 1, "checked once, not per attempt");
    assert_eq!(seen[0].old, Some(c0));
    assert_eq!(out.replayed_from, Some(seen[0].new));
    assert_ne!(out.commit, seen[0].new);
    assert_eq!(out.attempts, 2);
    let files: Vec<String> = repo
        .entries(repo.commit_obj(&out.commit).await.unwrap().root)
        .await
        .unwrap()
        .into_iter()
        .map(|e| e.path)
        .collect();
    assert_eq!(files, ["a.txt", "b.txt", "c.txt"]);
}

/// Many writers on one branch, each committing on the head its last publish left it: every
/// commit lands (no give-ups, nothing lost or landed twice), history stays linear, and
/// contended writers are landed in batches by whoever wins the swap.
#[tokio::test(flavor = "multi_thread", worker_threads = 8)]
async fn contended_writers_all_land_by_combining() {
    // A wrong known head only shows when its writer commits again before the ref moves on,
    // which a round may not reach (it is a race): run several.
    for _ in 0..8 {
        contend_on_one_branch().await;
    }
}

async fn contend_on_one_branch() {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    let repo = Arc::new(Repo::with_store(Store::open(&url).unwrap(), None));
    let d0 = put_files(&repo, &[("seed.txt", "s")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "init"))
        .await
        .unwrap()
        .commit;
    let (writers, per) = (24usize, 15usize);
    let mut tasks = vec![];
    for w in 0..writers {
        let repo = repo.clone();
        tasks.push(tokio::spawn(async move {
            let mut head = Some(c0);
            // As `Worktree::commit` keeps it: the head a publish left, only when the commit
            // is the ref's tip then. A known head pairing a version with the wrong commit
            // would swap past a landed change, and the checks below would miss it.
            let mut known: Option<KnownHead> = None;
            let mut combined = 0;
            for i in 0..per {
                let d = put_files(
                    &repo,
                    &[(&format!("w{w:02}/f{i:02}.txt"), &format!("{w}-{i}"))],
                )
                .await;
                let out = repo
                    .commit_opts(
                        req("main", head, d, &format!("w{w}-{i}")),
                        CommitOptions {
                            known_head: known.take(),
                            ..Default::default()
                        },
                    )
                    .await
                    .unwrap();
                if out.attempts > 2 {
                    combined += 1;
                }
                head = Some(out.commit);
                known = (out.head == out.commit).then(|| KnownHead {
                    commit: out.commit,
                    version: out.version.clone(),
                    recent: out.recent.clone(),
                    lineage: out.lineage.clone(),
                });
            }
            combined
        }));
    }
    let mut combined = 0;
    for t in tasks {
        combined += t.await.unwrap();
    }
    // Every change is on main exactly once, in a linear history.
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    let mut messages = vec![];
    let mut cur = Some(tip);
    while let Some(h) = cur {
        let c = repo.commit_obj(&h).await.unwrap();
        messages.push(c.message.clone());
        cur = c.parent;
    }
    assert_eq!(
        messages.len(),
        writers * per + 1,
        "one commit per change, plus init"
    );
    let unique: std::collections::BTreeSet<&String> = messages.iter().collect();
    assert_eq!(unique.len(), messages.len(), "no change landed twice");
    let files = repo
        .entries(repo.commit_obj(&tip).await.unwrap().root)
        .await
        .unwrap();
    assert_eq!(files.len(), writers * per + 1);
    // Pending intents are cleaned up once landed.
    assert!(
        repo.store.list("intents/").await.unwrap().is_empty(),
        "intents left behind"
    );
    eprintln!(
        "{combined} of {} commits landed by combining",
        writers * per
    );
}

/// A combined intent whose paths another writer changed is not landed; its writer gets the
/// conflict and withdraws the intent.
#[tokio::test(flavor = "multi_thread", worker_threads = 8)]
async fn combining_never_lands_a_conflicting_intent() {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    let repo = Arc::new(Repo::with_store(Store::open(&url).unwrap(), None));
    let d0 = put_files(&repo, &[("shared.txt", "seed")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "init"))
        .await
        .unwrap()
        .commit;
    // Everyone edits the same file from the same base (each to new content: an edit that
    // leaves the file unchanged is a no-op and conflicts with nothing): exactly one may win.
    let mut tasks = vec![];
    for w in 0..12 {
        let repo = repo.clone();
        tasks.push(tokio::spawn(async move {
            let d = put_files(&repo, &[("shared.txt", &format!("{w}"))]).await;
            repo.commit(req("main", Some(c0), d, &format!("w{w}")))
                .await
        }));
    }
    let mut ok = 0;
    for t in tasks {
        match t.await.unwrap() {
            Ok(_) => ok += 1,
            Err(e) => assert!(e.downcast_ref::<ConflictError>().is_some(), "{e:#}"),
        }
    }
    assert_eq!(ok, 1);
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    assert_eq!(repo.commit_obj(&tip).await.unwrap().generation, 1);
    assert!(
        repo.store.list("intents/").await.unwrap().is_empty(),
        "intents left behind"
    );
}

/// Leave `delta` on `base` as a writer that died while combining does: an intent on `branch`
/// that nobody withdraws. Returns its key.
async fn leave_intent(repo: &Repo, branch: &str, base: Option<Hash>, delta: &Delta) -> String {
    leave_intent_after(repo, branch, base, delta, std::time::Duration::ZERO).await
}

/// [`leave_intent`] by a writer whose clock is `ahead`: its intents sort after a live one's.
async fn leave_intent_after(
    repo: &Repo,
    branch: &str,
    base: Option<Hash>,
    delta: &Delta,
    ahead: std::time::Duration,
) -> String {
    let made = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        + ahead;
    let id = format!("{:020}-deadbeef", made.as_nanos());
    let puts = encode_page(&Page::Leaf(delta.values().flatten().cloned().collect()));
    let intent = serde_json::json!({
        "id": id, "base": base, "puts": hex::encode(puts), "deletes": [],
        "fields": {
            "author": "D", "author_date": "0 +0000", "committer": "D", "committer_date": "0 +0000",
            "message": "left behind", "meta": {},
        },
    });
    let key = format!("intents/{branch}/{id}.json");
    repo.store
        .put(&key, Bytes::from(intent.to_string()))
        .await
        .unwrap();
    key
}

/// The files at `branch`'s head, each read back from the store by a fresh client.
async fn read_back(url: &str, branch: &str) -> anyhow::Result<Vec<String>> {
    let repo = Repo::with_store(Store::open(url)?, None);
    let (tip, _) = repo.read_ref(branch).await?.unwrap();
    let entries = repo.entries(repo.commit_obj(&tip).await?.root).await?;
    repo.read_files(&entries).await?;
    Ok(entries.into_iter().map(|e| e.path).collect())
}

/// An intent can outlive its writer's lease, and then gc may delete what it names. Such an
/// intent does not land, and does not fail the writers that find it; one whose objects are
/// all there still lands.
#[tokio::test]
async fn an_intent_whose_objects_are_gone_does_not_land() {
    let packed = "p".repeat(5000);
    let chunked = "c".repeat(CHUNK_THRESHOLD);
    for (gone, content) in [
        ("nothing", packed.as_str()),
        ("packs/", &packed),
        ("chunks/", &chunked),
        ("commits/", "small"),
        ("pages/", "small"),
        ("damaged commits/", "small"),
        ("damaged pages/", "small"),
    ] {
        let dir = tempfile::tempdir().unwrap();
        let url = format!("file://{}", dir.path().join("bucket").display());
        let client = || Repo::with_store(Store::open(&url).unwrap(), None);
        let dead = client();
        let d0 = put_files(&dead, &[("seed.txt", "s")]).await;
        let c0 = dead.commit(req("main", None, d0, "init")).await.unwrap();
        // The dead writer's base is on no branch any more.
        let d1 = put_files(&dead, &[("side.txt", "s")]).await;
        dead.create_branch("side", c0.commit).await.unwrap();
        let base = dead
            .commit(req("side", Some(c0.commit), d1, "side"))
            .await
            .unwrap()
            .commit;
        dead.delete_branch("side").await.unwrap();
        let delta = put_files(&dead, &[("dead.txt", content)]).await;
        leave_intent(&dead, "main", Some(base), &delta).await;
        match gone {
            "nothing" => {}
            "commits/" | "pages/" | "damaged commits/" | "damaged pages/" => {
                let key = if gone.ends_with("commits/") {
                    format!("commits/{}", base.hex())
                } else {
                    format!("pages/{}", dead.commit_obj(&base).await.unwrap().root.hex())
                };
                if gone.starts_with("damaged") {
                    dead.store.put(&key, Bytes::from("junk")).await.unwrap();
                } else {
                    dead.store.delete(&key).await.unwrap();
                }
            }
            _ => {
                let (key, _) = dead.store.list(gone).await.unwrap().pop().unwrap();
                dead.store.delete(&key).await.unwrap();
            }
        }

        let alive = client();
        let d = put_files(&alive, &[("mine.txt", "m")]).await;
        alive
            .commit(req("main", Some(c0.commit), d, "mine"))
            .await
            .unwrap_or_else(|e| panic!("{gone} gone: the live writer failed: {e:#}"));

        let files = read_back(&url, "main")
            .await
            .unwrap_or_else(|e| panic!("{gone} gone: the branch does not read back: {e:#}"));
        let want: &[&str] = match gone {
            "nothing" => &["dead.txt", "mine.txt", "seed.txt"],
            _ => &["mine.txt", "seed.txt"],
        };
        assert_eq!(files, want, "{gone} gone");
    }
}

/// A writer whose intent landed among more than a ref remembers is told so, not of a conflict
/// with its own change.
#[tokio::test]
async fn a_landed_intent_is_remembered_however_many_are_pending() {
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("seed.txt", "s")]).await;
    let c0 = repo.commit(req("main", None, d0, "init")).await.unwrap();
    let ahead = std::time::Duration::from_secs(60);
    for i in 0..600 {
        let d = put_files(&repo, &[(&format!("f{i:03}"), "x")]).await;
        leave_intent_after(&repo, "main", Some(c0.commit), &d, ahead).await;
    }
    let d = put_files(&repo, &[("mine.txt", "m")]).await;
    let out = repo
        .commit(req("main", Some(c0.commit), d, "mine"))
        .await
        .unwrap();
    assert!(out.recent.iter().any(|l| l.commit == out.commit));
    assert!(
        out.recent.len() <= 256,
        "{} landed at once",
        out.recent.len()
    );
}

/// An intent that cannot be read is its writer's to report: it does not fail others.
#[tokio::test]
async fn an_unreadable_intent_does_not_fail_others() {
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("seed.txt", "s")]).await;
    let c0 = repo.commit(req("main", None, d0, "init")).await.unwrap();
    let key = leave_intent(&repo, "main", None, &Delta::new()).await;
    let (data, _) = repo.store.get_opt(&key).await.unwrap().unwrap();
    let mut intent: serde_json::Value = serde_json::from_slice(&data).unwrap();
    intent["puts"] = "00".into();
    repo.store
        .put(&key, Bytes::from(intent.to_string()))
        .await
        .unwrap();
    let d = put_files(&repo, &[("mine.txt", "m")]).await;
    repo.commit(req("main", Some(c0.commit), d, "mine"))
        .await
        .unwrap();
}

/// A writer whose combining fails withdraws its intent before its lease goes: after that
/// nothing keeps what the intent names from gc, and its caller was told that it failed.
#[tokio::test]
async fn a_failed_round_withdraws_its_intent() {
    let dir = tempfile::tempdir().unwrap();
    let bucket = dir.path().join("bucket");
    let url = format!("file://{}", bucket.display());
    let repo = Repo::with_store(Store::open(&url).unwrap(), None);
    let d0 = put_files(&repo, &[("seed.txt", "s")]).await;
    let c0 = repo.commit(req("main", None, d0, "init")).await.unwrap();
    // An older intent makes the writer join, and wait for that intent's writer to combine.
    let older = leave_intent(&repo, "main", None, &Delta::new()).await;
    let d = put_files(&repo, &[("mine.txt", "m")]).await;
    let observer = Store::open(&url).unwrap();
    let (result, ()) = tokio::join!(
        repo.commit(req("main", Some(c0.commit), d, "mine")),
        async {
            while observer.list("intents/").await.unwrap().len() < 2 {
                tokio::time::sleep(std::time::Duration::from_millis(5)).await;
            }
            // Its next poll fails.
            std::fs::write(bucket.join("refs/main"), "not a ref").unwrap();
        }
    );
    let err = result.unwrap_err();
    assert!(format!("{err:#}").contains("cannot read ref"), "{err:#}");
    let left: Vec<String> = observer
        .list("intents/")
        .await
        .unwrap()
        .into_iter()
        .map(|(k, _)| k)
        .collect();
    assert_eq!(left, [older], "only its own intent is gone");
}

/// Nobody can land the intents of a branch that does not exist, so they do not keep it from
/// being created again.
#[tokio::test]
async fn a_leftover_intent_does_not_block_creating_a_branch() {
    let (_d, repo) = temp_repo();
    let d = put_files(&repo, &[("a.txt", "a")]).await;
    let c = repo
        .commit(req("topic", None, d.clone(), "a"))
        .await
        .unwrap();
    leave_intent(&repo, "topic", Some(c.commit), &d).await;
    repo.delete_branch("topic").await.unwrap();
    let again = repo.commit(req("topic", None, d, "again")).await.unwrap();
    assert_eq!(again.attempts, 1);
}

/// `intents/main/` also lists the intents of `main/sub`, which are not pending on `main`.
#[tokio::test]
async fn intents_of_a_branch_below_do_not_count() {
    let (_d, repo) = temp_repo();
    let d = put_files(&repo, &[("a.txt", "a")]).await;
    let c = repo.commit(req("main", None, d, "a")).await.unwrap();
    let d = put_files(&repo, &[("b.txt", "b")]).await;
    leave_intent(&repo, "main/sub", Some(c.commit), &d).await;
    let out = repo
        .commit(req("main", Some(c.commit), d, "b"))
        .await
        .unwrap();
    assert_eq!(out.attempts, 1, "it swapped directly");
}

/// A linear branch `name` from `base`: one commit per (path, content), returning their ids.
async fn commits_on(repo: &Repo, name: &str, base: Hash, files: &[(&str, &str)]) -> Vec<Hash> {
    if repo.read_ref(name).await.unwrap().is_none() {
        repo.create_branch(name, base).await.unwrap();
    }
    let mut tip = repo.read_ref(name).await.unwrap().unwrap().0;
    let mut out = vec![];
    for (p, c) in files {
        let d = put_files(repo, &[(p, c)]).await;
        tip = repo
            .commit(req(name, Some(tip), d, &format!("{p}={c}")))
            .await
            .unwrap()
            .commit;
        out.push(tip);
    }
    out
}

async fn rebase(repo: &Repo, plan: &pail::rebase::Plan) -> pail::repo::RewriteOutcome {
    let built = pail::rebase::build(repo, plan, "R <r@x>", "2 +0000")
        .await
        .unwrap();
    pail::rebase::store(repo, &built).await.unwrap();
    repo.rewrite_ref(
        pail::repo::RewriteRequest {
            branch: plan.branch.clone(),
            expected: plan.expected,
            new: built.tip,
            op: "rebase".into(),
            committer: "R <r@x>".into(),
            date: "2 +0000".into(),
            map: built.map,
            since: None,
        },
        None,
    )
    .await
    .unwrap()
}

fn step(action: pail::rebase::Action, commit: Hash) -> pail::rebase::Step {
    pail::rebase::Step {
        action,
        commit,
        message: None,
    }
}

/// A rebase rewrites in memory and publishes once: the epoch goes up, the record maps every
/// old commit to its successor, rewritten commits name their originals, and fast-forwards
/// afterwards (direct, remembered-head and combined) keep the new lineage.
#[tokio::test]
async fn rebase_rewrites_in_one_publish_and_records_the_map() {
    use pail::rebase::Action::*;
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("base.txt", "b")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    let cs = commits_on(
        &repo,
        "f",
        c0,
        &[("a", "1"), ("b", "1"), ("c", "1"), ("a", "2")],
    )
    .await;
    let tip = cs[3];
    let plan = pail::rebase::Plan {
        branch: "f".into(),
        expected: tip,
        base: c0,
        onto: c0,
        steps: vec![
            step(Pick, cs[0]),
            step(Fixup, cs[3]),
            pail::rebase::Step {
                action: Reword,
                commit: cs[2],
                message: Some("C!\n".into()),
            },
            step(Drop, cs[1]),
        ],
    };
    let out = rebase(&repo, &plan).await;
    assert_eq!(out.lineage.epoch, 1);
    let m = &out.record.map;
    assert_eq!(m[&cs[1]], None, "dropped");
    assert_eq!(m[&cs[0]], m[&cs[3]], "fixup melds into its target");
    let new_a = m[&cs[0]].unwrap();
    let new_c = m[&cs[2]].unwrap();
    assert_eq!(out.new, new_c);
    let ca = repo.commit_obj(&new_a).await.unwrap();
    assert_eq!(ca.parent, Some(c0));
    assert_eq!(ca.message, "a=1");
    assert_eq!(
        ca.meta["rewritten.from"],
        format!("{} {}", cs[0].hex(), cs[3].hex())
    );
    assert_eq!(repo.commit_obj(&new_c).await.unwrap().message, "C!\n");
    let snap = |h| {
        let repo = &repo;
        async move {
            let root = repo.root_of(Some(h)).await.unwrap();
            let mut v: Vec<String> = repo
                .entries(root)
                .await
                .unwrap()
                .into_iter()
                .map(|e| e.path)
                .collect();
            v.sort();
            v
        }
    };
    assert_eq!(snap(new_c).await, vec!["a", "base.txt", "c"]);

    // Successors: every old commit finds its place, a dropped one its kept ancestor's; the
    // fixup melds down into a, but its history had c, so its place is c's.
    let (r, _) = repo.read_ref_value("f").await.unwrap().unwrap();
    let old = pail::objects::Lineage::default();
    for (c, want) in [(cs[0], new_a), (cs[1], new_a), (cs[3], new_c), (c0, c0)] {
        assert_eq!(
            repo.successor("f", c, &old, &r.lineage).await.unwrap(),
            Some(want)
        );
    }

    // Fast-forwards keep the lineage: a commit from a remembered head, then a plain one.
    let (_, version) = repo.read_ref("f").await.unwrap().unwrap();
    let d = put_files(&repo, &[("d", "1")]).await;
    let o = repo
        .commit_opts(
            req("f", Some(out.new), d, "d"),
            pail::repo::CommitOptions {
                known_head: Some(pail::repo::KnownHead {
                    commit: out.new,
                    version,
                    recent: vec![],
                    lineage: r.lineage.clone(),
                }),
                ..Default::default()
            },
        )
        .await
        .unwrap();
    assert_eq!(o.lineage, r.lineage);
    commits_on(&repo, "f", c0, &[("e", "1")]).await;
    assert_eq!(
        repo.read_ref_value("f").await.unwrap().unwrap().0.lineage,
        r.lineage
    );
}

/// Commits added on top of the planned tip are carried onto the new history; one that no
/// longer applies fails the rewrite with a conflict, and a branch rewritten meanwhile fails
/// it with `MovedError`. Either way nothing moves.
#[tokio::test]
async fn rewrite_carries_concurrent_commits_or_refuses() {
    use pail::rebase::Action::*;
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("base.txt", "b")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    let cs = commits_on(&repo, "f", c0, &[("a", "1"), ("b", "1")]).await;
    let plan = pail::rebase::Plan {
        branch: "f".into(),
        expected: cs[1],
        base: c0,
        onto: c0,
        steps: vec![step(Pick, cs[1]), step(Pick, cs[0])],
    };
    // Someone commits after the plan was made.
    let late = commits_on(&repo, "f", c0, &[("z", "1")]).await[0];
    let out = rebase(&repo, &plan).await;
    assert_eq!(out.carried.len(), 1);
    assert_eq!(out.carried[0].0, late);
    assert_eq!(out.new, out.carried[0].1);
    assert_eq!(out.record.map[&late], Some(out.new));

    // A late commit touching what the rewrite changed cannot be carried.
    let (tip, _) = repo.read_ref("f").await.unwrap().unwrap();
    let plan = pail::rebase::Plan {
        branch: "f".into(),
        expected: tip,
        base: c0,
        onto: c0,
        steps: vec![step(Pick, out.record.map[&cs[1]].unwrap())],
    };
    let built = pail::rebase::build(&repo, &plan, "R <r@x>", "2 +0000")
        .await
        .unwrap();
    pail::rebase::store(&repo, &built).await.unwrap();
    // The rewrite drops `a`; a late commit edits `a`.
    commits_on(&repo, "f", c0, &[("a", "late")]).await;
    let (before, _) = repo.read_ref_value("f").await.unwrap().unwrap();
    let rq = pail::repo::RewriteRequest {
        branch: "f".into(),
        expected: tip,
        new: built.tip,
        op: "rebase".into(),
        committer: "R <r@x>".into(),
        date: "2 +0000".into(),
        map: built.map.clone(),
        since: None,
    };
    let err = repo.rewrite_ref(rq.clone(), None).await.unwrap_err();
    assert_eq!(
        err.downcast_ref::<ConflictError>().expect("conflict").paths,
        vec!["a".to_string()]
    );
    let (after, _) = repo.read_ref_value("f").await.unwrap().unwrap();
    assert_eq!(
        (after.commit, &after.lineage),
        (before.commit, &before.lineage)
    );

    // Reset elsewhere: the planned tip is no longer in the branch's history.
    repo.force_ref("f", c0, "t <t@example.com>").await.unwrap();
    let err = repo.rewrite_ref(rq, None).await.unwrap_err();
    assert!(
        err.downcast_ref::<pail::repo::MovedError>().is_some(),
        "{err:#}"
    );
}

/// Reordering two commits that edit the same file is a conflict at build time: nothing is
/// stored or published. A commit whose change the new base already has is dropped as empty.
#[tokio::test]
async fn rebase_conflicts_publish_nothing_and_empty_commits_drop() {
    use pail::rebase::Action::*;
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("f.txt", "0")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    let cs = commits_on(&repo, "f", c0, &[("f.txt", "1"), ("f.txt", "2")]).await;
    let plan = pail::rebase::Plan {
        branch: "f".into(),
        expected: cs[1],
        base: c0,
        onto: c0,
        steps: vec![step(Pick, cs[1]), step(Pick, cs[0])],
    };
    let reflog_before = repo.store.list("reflog/").await.unwrap().len();
    let err = pail::rebase::build(&repo, &plan, "R <r@x>", "2 +0000")
        .await
        .err()
        .unwrap();
    assert_eq!(
        err.downcast_ref::<ConflictError>().expect("conflict").paths,
        vec!["f.txt".to_string()]
    );
    assert_eq!(repo.read_ref("f").await.unwrap().unwrap().0, cs[1]);
    assert_eq!(
        repo.store.list("reflog/").await.unwrap().len(),
        reflog_before
    );

    // main gets the same change as the first commit: replaying f onto main drops it.
    let m = commits_on(&repo, "main", c0, &[("f.txt", "1")]).await[0];
    let plan = pail::rebase::default_plan(&repo, "f", cs[1], c0, m)
        .await
        .unwrap();
    let out = rebase(&repo, &plan).await;
    assert_eq!(out.record.map[&cs[0]], None);
    let c = repo.commit_obj(&out.new).await.unwrap();
    assert_eq!(c.parent, Some(m));
    assert_eq!(c.message, "f.txt=2");
}

/// A branch built on another that was then rewritten lands only its own commits: onto the
/// rewritten branch (fork point from its rewrite records), and onto main once the rewritten
/// branch has landed there (copies of copies, by `rewritten.from`).
#[tokio::test]
async fn stacks_built_on_rewritten_history_land_only_their_own_commits() {
    use pail::rebase::Action::*;
    let (_d, repo) = temp_repo();
    let d0 = put_files(&repo, &[("base.txt", "b")]).await;
    let c0 = repo
        .commit(req("main", None, d0, "base"))
        .await
        .unwrap()
        .commit;
    let a = commits_on(&repo, "fa", c0, &[("a1", "1"), ("a2", "1")]).await;
    let b = commits_on(&repo, "fb", a[1], &[("b1", "1")]).await;
    // main moves, so landing later replays rather than fast-forwards.
    commits_on(&repo, "main", c0, &[("m", "1")]).await;
    // fa: reword a1 (both commits get new ids).
    let plan = pail::rebase::Plan {
        branch: "fa".into(),
        expected: a[1],
        base: c0,
        onto: c0,
        steps: vec![
            pail::rebase::Step {
                action: Reword,
                commit: a[0],
                message: Some("A1\n".into()),
            },
            step(Pick, a[1]),
        ],
    };
    rebase(&repo, &plan).await;
    assert_eq!(repo.fork_point(b[0], "fa").await.unwrap(), Some(a[1]));

    let out = repo
        .land_stack("fb", "fa", "L <l@x>", "3 +0000")
        .await
        .unwrap();
    assert_eq!(out.landed.len(), 1, "only b1");
    assert_eq!(
        repo.commit_obj(&out.landed[0]).await.unwrap().message,
        "b1=1"
    );

    // Another child of the old fa, landed onto main after fa itself landed there.
    let c = commits_on(&repo, "fc", a[1], &[("c1", "1")]).await;
    let out = repo
        .land_stack("fa", "main", "L <l@x>", "3 +0000")
        .await
        .unwrap();
    assert_eq!(out.landed.len(), 3, "a1', a2', b1'");
    let out = repo
        .land_stack("fc", "main", "L <l@x>", "3 +0000")
        .await
        .unwrap();
    assert_eq!(out.landed.len(), 1, "only c1");
    assert_eq!(
        repo.commit_obj(&out.landed[0]).await.unwrap().message,
        "c1=1"
    );
    let _ = c;
}

/// A commit that reuses a page an abandoned commit stored long ago must not lose it to gc:
/// `put_new` of an existing page writes nothing, so the page looks old and unreferenced
/// until the commit lands (`verify/gc.qnt`). gc waits for the writer's lease instead.
#[tokio::test]
async fn gc_waits_for_a_commit_reusing_an_old_page() {
    let dir = tempfile::tempdir().unwrap();
    let url = format!("file://{}", dir.path().join("bucket").display());
    let repo = Repo::with_store(Store::open(&url).unwrap(), None);
    let fields = |message: &str| pail::repo::CommitFields {
        author: "a".into(),
        author_date: "2026-01-01T00:00:00Z".into(),
        committer: "a".into(),
        committer_date: "2026-01-01T00:00:00Z".into(),
        message: message.into(),
        meta: Default::default(),
    };
    let delta: Delta = [("src/f.rs".to_string(), Some(fake_entry("src/f.rs", 1)))].into();
    // An abandoned commit: stored, never landed.
    repo.write_commit(None, &delta, &fields("abandoned"))
        .await
        .unwrap();
    tokio::time::sleep(std::time::Duration::from_millis(2100)).await;

    // A new commit with the same tree, between its upload and its ref swap when gc starts.
    let writing = repo.writing().await.unwrap();
    let fresh = repo
        .write_commit(None, &delta, &fields("fresh"))
        .await
        .unwrap();
    let collector = Repo::with_store(Store::open(&url).unwrap(), None);
    let gc = tokio::spawn(async move { pail::gc::gc(&collector, 1, false).await });
    tokio::time::sleep(std::time::Duration::from_millis(500)).await;
    assert!(!gc.is_finished(), "gc ran while a commit was in flight");
    repo.create_branch("main", fresh.commit).await.unwrap();
    writing.done().await.unwrap();
    let report = gc.await.unwrap().unwrap();
    assert!(
        report.deleted.iter().any(|k| k.starts_with("commits/")),
        "gc still collects the abandoned commit: {:?}",
        report.deleted
    );

    let reader = Repo::with_store(Store::open(&url).unwrap(), None);
    let root = reader.commit_obj(&fresh.commit).await.unwrap().root;
    reader
        .entries(root)
        .await
        .expect("the landed commit's tree is still stored");
}

fn content(i: usize) -> Vec<u8> {
    let mut rng = StdRng::seed_from_u64(i as u64);
    let n = 100 + rng.random_range(0..3000);
    (0..n).map(|_| rng.random::<u8>() % 32 + b'a').collect()
}

/// Files spread over several packs, read as a sparse subset: every wanted file arrives once,
/// verified, whatever the gaps between them.
#[tokio::test]
async fn read_stream_yields_each_wanted_file_once() {
    use futures::StreamExt;
    let (_d, repo) = temp_repo();
    let mut all = vec![];
    for batch in 0..4 {
        let inputs: Vec<FileInput> = (0..200)
            .map(|i| FileInput {
                path: format!("d{batch}/f{i:03}"),
                kind: Kind::File,
                data: Bytes::from(content(batch * 1000 + i)),
            })
            .collect();
        let entries = repo.write_files(&inputs, &HashMap::new()).await.unwrap();
        all.extend(inputs.into_iter().zip(entries));
    }
    let wanted: Vec<(FileInput, Entry)> = all
        .into_iter()
        .enumerate()
        .filter(|(i, _)| i % 3 != 1)
        .map(|(_, x)| x)
        .collect();
    let entries: Vec<Entry> = wanted.iter().map(|(_, e)| e.clone()).collect();
    let mut seen = vec![0; entries.len()];
    let mut s = std::pin::pin!(repo.read_stream(&entries));
    while let Some(b) = s.next().await {
        for (i, data, _) in b.unwrap().items {
            seen[i] += 1;
            assert_eq!(wanted[i].0.data, data, "{}", wanted[i].0.path);
        }
    }
    assert!(seen.iter().all(|&n| n == 1), "{seen:?}");
}

/// Streaming checkout writes every path (including duplicate contents and executables) and
/// leaves the blob cache populated, so a second checkout fetches nothing.
#[tokio::test]
async fn materialize_streams_to_disk_and_fills_the_cache() {
    let d = tempfile::tempdir().unwrap();
    let url = format!("file://{}", d.path().join("bucket").display());
    let repo = Repo::with_local(Store::open(&url).unwrap(), &d.path().join("repo"));
    let mut inputs: Vec<FileInput> = (0..300)
        .map(|i| FileInput {
            path: format!("src/m{}/f{i:03}.txt", i % 7),
            kind: if i % 50 == 0 { Kind::Exec } else { Kind::File },
            data: Bytes::from(content(i)),
        })
        .collect();
    inputs.push(FileInput {
        path: "copy/of/f001.txt".into(),
        kind: Kind::File,
        data: Bytes::from(content(1)),
    });
    let entries = repo.write_files(&inputs, &HashMap::new()).await.unwrap();
    let co = pail::worktree::Checkout::for_repo(&repo);
    let wt = d.path().join("wt");
    std::fs::create_dir_all(&wt).unwrap();
    co.materialize(&repo, &wt, &entries).await.unwrap();
    for f in &inputs {
        assert_eq!(
            std::fs::read(wt.join(&f.path)).unwrap(),
            f.data,
            "{}",
            f.path
        );
    }
    use std::os::unix::fs::PermissionsExt;
    let mode = |p: &str| std::fs::metadata(wt.join(p)).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode("src/m0/f000.txt"), 0o755);
    assert_eq!(mode("src/m1/f001.txt"), 0o644);
    assert_eq!(mode("copy/of/f001.txt"), 0o644);
    // The cache has everything: a second checkout elsewhere reads no bucket objects.
    let before = repo
        .store
        .stats
        .gets
        .load(std::sync::atomic::Ordering::Relaxed);
    let wt2 = d.path().join("wt2");
    std::fs::create_dir_all(&wt2).unwrap();
    co.materialize(&repo, &wt2, &entries).await.unwrap();
    assert_eq!(
        repo.store
            .stats
            .gets
            .load(std::sync::atomic::Ordering::Relaxed),
        before
    );
    assert_eq!(
        std::fs::read(wt2.join("copy/of/f001.txt")).unwrap(),
        content(1)
    );
}

/// Store a page as it is, without checks, as a hostile writer could.
async fn put_raw_page(repo: &Repo, page: pail::manifest::Page) -> Hash {
    let b = pail::manifest::build_page(page);
    repo.store
        .put_new(&pail::objects::page_key(&b.hash), b.data)
        .await
        .unwrap();
    b.hash
}

/// A node page with no children is a corrupt tree, not a panic.
#[tokio::test]
async fn a_node_with_no_children_is_corrupt() {
    let (_d, repo) = temp_repo();
    let root = put_raw_page(
        &repo,
        pail::manifest::Page::Node {
            level: 2,
            children: vec![],
        },
    )
    .await;
    let err = repo.entries(root).await.unwrap_err();
    assert!(format!("{err:#}").contains("corrupt manifest"), "{err:#}");
}

/// Two tiny pages that name each other thousands of times would make the walk build
/// millions of references; a level that names a page twice is refused instead.
#[tokio::test]
async fn a_tree_that_repeats_a_page_is_refused() {
    use pail::manifest::{Child, Page};
    let (_d, repo) = temp_repo();
    let leaf = put_raw_page(&repo, Page::Leaf(vec![fake_entry("a", 1)])).await;
    let child = |i: usize, hash: Hash| Child {
        key: format!("k{i:05}"),
        hash,
        files: 1,
        bytes: 1,
    };
    let mid = put_raw_page(
        &repo,
        Page::Node {
            level: 1,
            children: (0..3000).map(|i| child(i, leaf)).collect(),
        },
    )
    .await;
    let root = put_raw_page(
        &repo,
        Page::Node {
            level: 2,
            children: (0..3000).map(|i| child(i, mid)).collect(),
        },
    )
    .await;
    for top in [root, mid] {
        let err = repo.leaf_refs(top).await.unwrap_err();
        assert!(format!("{err:#}").contains("repeat or overlap"), "{err:#}");
    }
}
