//! Format 1, pinned: `format/v1/bucket` is a small bucket, kept as it was first written, and
//! `format/v1/files.json` what its branch holds. Every later pail reads it, and writes the same
//! bytes for the same content (docs/format.md). `go/format_golden_test.go` checks the same.
//!
//! If a test here fails, the stored format changed. Do not regenerate the bucket to make it
//! pass: that is a new format, with a number and a golden bucket of its own.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use bytes::Bytes;
use pail::draft::{Draft, DraftDoc};
use pail::format::{UnsupportedFormat, decode};
use pail::fsck::fsck;
use pail::gc::gc;
use pail::hash::Hash;
use pail::manifest::{
    Entry, Kind, Loc, build_leaves, build_upper, decode_page, encode_page, leaf_child,
};
use pail::objects::{Commit, RefValue, Rewrite};
use pail::pack::chunk_spans;
use pail::repo::{CommitRequest, Delta, FileInput, Repo, RewriteRequest};
use pail::store::Store;

fn golden() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("format/v1")
}

fn open(dir: &Path) -> Repo {
    Repo::with_store(
        Store::open(&format!("file://{}", dir.display())).unwrap(),
        None,
    )
}

/// The golden bucket's objects, by key.
fn objects() -> BTreeMap<String, Vec<u8>> {
    fn walk(dir: &Path, root: &Path, out: &mut BTreeMap<String, Vec<u8>>) {
        for e in std::fs::read_dir(dir).unwrap() {
            let p = e.unwrap().path();
            if p.is_dir() {
                walk(&p, root, out);
            } else {
                let key = p.strip_prefix(root).unwrap().to_str().unwrap().to_string();
                out.insert(key, std::fs::read(&p).unwrap());
            }
        }
    }
    let root = golden().join("bucket");
    let mut out = BTreeMap::new();
    walk(&root, &root, &mut out);
    out
}

/// A copy of the golden bucket to write to.
fn copy() -> (tempfile::TempDir, Repo) {
    let dir = tempfile::tempdir().unwrap();
    for (k, data) in objects() {
        let p = dir.path().join(k);
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(p, data).unwrap();
    }
    let repo = open(dir.path());
    (dir, repo)
}

/// Bytes that look random but are always the same.
fn noise(n: usize, seed: u64) -> Vec<u8> {
    let mut x = seed | 1;
    (0..n)
        .map(|_| {
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            x as u8
        })
        .collect()
}

/// Files of every kind and place.
fn files() -> Vec<FileInput> {
    let file = |path: &str, kind, data: Vec<u8>| FileInput {
        path: path.into(),
        kind,
        data: data.into(),
    };
    // Two letters at random: cut like any data, but an eighth of the size as stored.
    let big = noise(2_500_000, 7)
        .into_iter()
        .map(|b| b'a' + (b & 1))
        .collect();
    let mut out = vec![
        file("empty", Kind::File, vec![]),
        file("inline-64", Kind::File, noise(64, 1)),
        file("packed-65", Kind::File, noise(65, 2)),
        file("packed-zstd", Kind::Exec, b"pail ".repeat(2000)),
        file("link", Kind::Symlink, b"packed-65".to_vec()),
        file("chunked", Kind::File, big),
        file(
            "odd/\u{e9}\u{2028}<&>\"\\\n.txt",
            Kind::File,
            b"odd".to_vec(),
        ),
    ];
    // Enough for several leaves, and a page above them.
    out.extend((0..1500).map(|i| file(&format!("dir/{i:04}"), Kind::File, vec![i as u8])));
    out
}

fn request(base: Option<Hash>, delta: Delta, message: &str) -> CommitRequest {
    CommitRequest {
        branch: "main".into(),
        base,
        delta,
        author: "Ada \u{e9} <ada@example.com>".into(),
        author_date: "1700000000 +0100".into(),
        committer: "Bo <bo@example.com>".into(),
        committer_date: "1700000001 +0000".into(),
        message: message.into(),
        meta: BTreeMap::from([("k".into(), "v<&>\u{2028}".into())]),
    }
}

/// Writes the golden bucket. Run once for a format, never again for the same one:
/// `PAIL_WRITE_FORMAT=1 cargo test --test format write_golden -- --ignored`
#[tokio::test]
#[ignore]
async fn write_golden() {
    assert!(std::env::var_os("PAIL_WRITE_FORMAT").is_some());
    let bucket = golden().join("bucket");
    assert!(!bucket.exists(), "{} is there already", bucket.display());
    std::fs::create_dir_all(&bucket).unwrap();
    let repo = open(&bucket);
    repo.store
        .put("HEAD", Bytes::from_static(br#"{"branch":"main"}"#))
        .await
        .unwrap();
    let entries = repo
        .write_files(&files(), &Default::default())
        .await
        .unwrap();
    let delta = entries
        .into_iter()
        .map(|e| (e.path.clone(), Some(e)))
        .collect();
    let first = repo
        .commit(request(None, delta, "first\n\n\"quoted\"\t\u{1}\n"))
        .await
        .unwrap()
        .commit;
    let small = FileInput {
        path: "dir/0000".into(),
        kind: Kind::File,
        data: noise(100, 3).into(),
    };
    let mut delta: Delta = repo
        .write_files(&[small], &Default::default())
        .await
        .unwrap()
        .into_iter()
        .map(|e| (e.path.clone(), Some(e)))
        .collect();
    delta.insert("empty".into(), None);
    let second = repo
        .commit(request(Some(first), delta.clone(), "second"))
        .await
        .unwrap()
        .commit;
    let reworded = repo
        .write_commit(
            Some(first),
            &delta,
            &pail::repo::CommitFields {
                author: "Ada \u{e9} <ada@example.com>".into(),
                author_date: "1700000000 +0100".into(),
                committer: "Bo <bo@example.com>".into(),
                committer_date: "1700000002 +0000".into(),
                message: "reworded".into(),
                meta: BTreeMap::new(),
            },
        )
        .await
        .unwrap()
        .commit;
    repo.rewrite_ref(
        RewriteRequest {
            branch: "main".into(),
            expected: second,
            new: reworded,
            op: "rebase".into(),
            committer: "Bo <bo@example.com>".into(),
            date: "1700000002 +0000".into(),
            map: BTreeMap::from([(second, Some(reworded))]),
            since: None,
        },
        None,
    )
    .await
    .unwrap();
    let draft = Draft::new(&repo, "main", "d1").unwrap();
    let input = FileInput {
        path: "drafted".into(),
        kind: Kind::File,
        data: noise(200, 4).into(),
    };
    draft
        .edit(vec![input], vec!["inline-64".into()])
        .await
        .unwrap();
    let held: BTreeMap<String, (u8, u64, Hash)> = tip_entries(&repo)
        .await
        .into_iter()
        .map(|e| (e.path, (e.kind as u8, e.size, e.hash)))
        .collect();
    std::fs::write(
        golden().join("files.json"),
        serde_json::to_vec(&held).unwrap(),
    )
    .unwrap();
    // The directory store's own, not an object.
    std::fs::remove_file(bucket.join(".lock")).unwrap();
}

async fn tip_entries(repo: &Repo) -> Vec<Entry> {
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    repo.entries(repo.commit_obj(&tip).await.unwrap().root)
        .await
        .unwrap()
}

/// Every object reads, and what is read is written back as the same bytes.
#[tokio::test]
async fn golden_objects_keep_their_bytes() {
    let mut kinds: BTreeMap<String, usize> = BTreeMap::new();
    for (key, data) in objects() {
        let (kind, name) = key.split_once('/').unwrap_or((&key, ""));
        *kinds.entry(kind.into()).or_default() += 1;
        let same = match kind {
            "HEAD" => {
                serde_json::to_vec(&decode::<pail::rev::StoreHead>(&key, &data).unwrap()).unwrap()
            }
            "refs" => serde_json::to_vec(&decode::<RefValue>(&key, &data).unwrap()).unwrap(),
            "reflog" => serde_json::to_vec(&decode::<Rewrite>(&key, &data).unwrap()).unwrap(),
            "drafts" => serde_json::to_vec(&decode::<DraftDoc>(&key, &data).unwrap()).unwrap(),
            "commits" => {
                let (h, b) = Commit::decode(&Hash::from_hex(name).unwrap(), &data)
                    .unwrap()
                    .encode();
                assert_eq!(h.hex(), name);
                b.to_vec()
            }
            "pages" => {
                // Named by the hash of the page; how it is compressed may change.
                let raw = zstd::decode_all(&data[..]).unwrap();
                assert_eq!(Hash::of(&raw).hex(), name);
                assert!(encode_page(&decode_page(&raw).unwrap()) == raw, "{key}");
                continue;
            }
            // Checked by `fsck` below; compression may change how later ones are written.
            "packs" | "chunks" => continue,
            _ => panic!("{key}: no check for this kind of object"),
        };
        assert_eq!(
            String::from_utf8_lossy(&same),
            String::from_utf8_lossy(&data),
            "{key}"
        );
    }
    let kinds: Vec<&str> = kinds.keys().map(String::as_str).collect();
    assert_eq!(
        kinds,
        [
            "HEAD", "chunks", "commits", "drafts", "packs", "pages", "reflog", "refs"
        ]
    );
}

/// The branch holds what it did, in the same tree and chunks as the same files make now.
#[tokio::test]
async fn golden_files_make_the_same_tree() {
    let repo = open(&golden().join("bucket"));
    let held: BTreeMap<String, (u8, u64, Hash)> =
        serde_json::from_slice(&std::fs::read(golden().join("files.json")).unwrap()).unwrap();
    let entries = tip_entries(&repo).await;
    let now: BTreeMap<String, (u8, u64, Hash)> = entries
        .iter()
        .map(|e| (e.path.clone(), (e.kind as u8, e.size, e.hash)))
        .collect();
    assert_eq!(now, held);
    repo.read_files(&entries).await.unwrap();

    let leaves = build_leaves(entries.clone());
    assert!(leaves.len() > 1, "a tree of several leaves");
    let (root, _) = build_upper(leaves.iter().map(leaf_child).collect());
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    assert_eq!(root, repo.commit_obj(&tip).await.unwrap().root);

    let input = files().into_iter().find(|f| f.path == "chunked").unwrap();
    let stored = entries.iter().find(|e| e.path == "chunked").unwrap();
    let Loc::Chunks(chunks) = &stored.loc else {
        panic!("not chunked")
    };
    assert!(chunks.len() > 1, "several chunks");
    let cut: Vec<(Hash, u64)> = chunk_spans(&input.data)
        .into_iter()
        .map(|(off, len)| (Hash::of(&input.data[off..off + len]), len as u64))
        .collect();
    let have: Vec<(Hash, u64)> = chunks.iter().map(|c| (c.hash, c.len)).collect();
    assert_eq!(cut, have);
}

/// A later pail commits to a format 1 bucket, and gc keeps all it needs.
#[tokio::test]
async fn golden_bucket_is_usable() {
    let (_d, repo) = copy();
    assert_eq!(fsck(&repo.store, true).await.unwrap().problems, [""; 0]);
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    let delta = Delta::from([("link".into(), None)]);
    repo.commit(request(Some(tip), delta, "third"))
        .await
        .unwrap();
    gc(&repo, 0, false).await.unwrap();
    let r = fsck(&repo.store, true).await.unwrap();
    assert_eq!(r.problems, [""; 0]);
    assert!(
        r.commits == 4 && r.packs >= 3 && r.chunks > 1 && r.bytes_read > 0,
        "{r:?}"
    );
}

fn newer<T>(r: anyhow::Result<T>) {
    let e = r.err().expect("a newer format must be refused");
    assert!(e.chain().any(|c| c.is::<UnsupportedFormat>()), "{e:#}");
    assert!(format!("{e:#}").contains("upgrade"), "{e:#}");
}

/// A bucket marked as a later format is not written to, nor collected; and neither attempt
/// leaves a lease behind.
#[tokio::test]
async fn a_newer_bucket_is_left_alone() {
    let (_d, repo) = copy();
    let (tip, _) = repo.read_ref("main").await.unwrap().unwrap();
    repo.store
        .put("locks/format-2", Bytes::from_static(b"{}"))
        .await
        .unwrap();
    let before = repo.store.list("").await.unwrap();
    let delta = Delta::from([("link".into(), None)]);
    newer(repo.commit(request(Some(tip), delta, "x")).await);
    newer(repo.create_branch("b", tip).await);
    newer(gc(&repo, 0, false).await);
    assert_eq!(repo.store.list("").await.unwrap(), before);
    // Reading what it does understand is still fine.
    assert_eq!(tip_entries(&repo).await.len(), files().len() - 1);
}

/// One object of a later format stops whoever needs it, and gc, which would otherwise delete
/// what it names.
#[tokio::test]
async fn newer_objects_are_refused() {
    for key in ["refs/main", "refs/other", "reflog/main/1", "drafts/main/d2"] {
        let (_d, repo) = copy();
        repo.store
            .put(key, Bytes::from_static(br#"{"format":2}"#))
            .await
            .unwrap();
        let before = repo.store.list("").await.unwrap();
        newer(gc(&repo, 0, false).await);
        assert_eq!(repo.store.list("").await.unwrap(), before, "{key}");
        let r = fsck(&repo.store, false).await.unwrap();
        assert!(
            r.problems.len() == 1 && r.problems[0].starts_with(key),
            "{:?}",
            r.problems
        );
        if key == "refs/main" {
            newer(repo.read_ref("main").await);
            newer(repo.commit(request(None, Delta::new(), "x")).await);
        }
    }
}

/// fsck finds each kind of damage, and names the object.
#[tokio::test]
async fn fsck_finds_damage() {
    let bucket = objects();
    let first = |prefix: &str| bucket.keys().find(|k| k.starts_with(prefix)).unwrap();
    for prefix in ["commits/", "pages/", "packs/", "chunks/"] {
        let key = first(prefix).as_str();
        let (_d, repo) = copy();
        repo.store.delete(key).await.unwrap();
        let r = fsck(&repo.store, false).await.unwrap();
        assert!(
            r.problems
                .iter()
                .any(|p| p.starts_with(key) && p.contains("not")),
            "{key} missing: {:?}",
            r.problems
        );

        let (d, repo) = copy();
        let mut data = bucket[key].clone();
        let at = data.len() / 2;
        data[at] ^= 1;
        std::fs::write(d.path().join(key), data).unwrap();
        let r = fsck(&repo.store, true).await.unwrap();
        assert!(!r.problems.is_empty(), "{key} damaged");
        let r = fsck(&repo.store, false).await.unwrap();
        let metadata = matches!(prefix, "commits/" | "pages/");
        assert_eq!(!r.problems.is_empty(), metadata, "{key}: {:?}", r.problems);
    }
    // A ref's copy of its commit's root, which a writer builds the next commit on.
    let (d, repo) = copy();
    let mut r: RefValue = serde_json::from_slice(&bucket["refs/main"]).unwrap();
    r.root = Some(Hash::of(b"another"));
    std::fs::write(d.path().join("refs/main"), serde_json::to_vec(&r).unwrap()).unwrap();
    let r = fsck(&repo.store, false).await.unwrap();
    assert_eq!(r.problems.len(), 1, "{:?}", r.problems);
}
