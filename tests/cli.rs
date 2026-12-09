use std::path::Path;
use std::process::Command;

/// A global config file private to this test process (never the user's).
fn global_config() -> std::path::PathBuf {
    static DIR: std::sync::OnceLock<tempfile::TempDir> = std::sync::OnceLock::new();
    DIR.get_or_init(|| tempfile::tempdir().unwrap())
        .path()
        .join("config")
}

fn cmd(dir: &Path, args: &[&str]) -> Command {
    let mut c = Command::new(env!("CARGO_BIN_EXE_pail"));
    c.args(args)
        .current_dir(dir)
        .env("PAIL_AUTHOR", "Tester <t@example.com>")
        .env_remove("PAIL_CLONE")
        .env_remove("PAIL_STORE")
        .env_remove("PAIL_DIR")
        .env("PAIL_CONFIG_GLOBAL", global_config());
    c
}

fn pail(dir: &Path, args: &[&str]) -> String {
    let out = cmd(dir, args).output().unwrap();
    let s = format!(
        "{}{}",
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr)
    );
    assert!(out.status.success(), "pail {args:?} failed:\n{s}");
    s
}

fn pail_fails(dir: &Path, args: &[&str]) -> String {
    let out = cmd(dir, args).output().unwrap();
    assert!(!out.status.success(), "pail {args:?} should fail");
    String::from_utf8_lossy(&out.stderr).to_string()
}

fn write(p: &Path, s: &str) {
    std::fs::create_dir_all(p.parent().unwrap()).unwrap();
    std::fs::write(p, s).unwrap();
}

#[test]
fn end_to_end_workflow() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "alice"]);
    pail(&t, &["clone", &store, "bob"]);
    let (a, b) = (t.join("alice"), t.join("bob"));

    // Stage semantics: edits after `add` are not committed until re-added.
    write(&a.join("src/lib.rs"), "v1");
    write(&a.join("README.md"), "hello");
    pail(&a, &["add", "src"]);
    write(&a.join("src/lib.rs"), "v2-unstaged");
    let st = pail(&a, &["status"]);
    assert!(st.contains("staged:\n  A src/lib.rs"), "{st}");
    assert!(st.contains("not staged:\n  M src/lib.rs"), "{st}");
    assert!(st.contains("? README.md"), "{st}");
    pail(&a, &["commit", "-m", "add lib"]);
    assert_eq!(pail(&a, &["cat", "src/lib.rs"]), "v1");
    pail_fails(&a, &["commit", "-m", "empty"]);

    // Bob commits from a stale base on a disjoint path: replayed, not rejected.
    write(&b.join("bob.txt"), "bob");
    pail(&b, &["add", "-A"]);
    let out = pail(&b, &["commit", "-m", "bob"]);
    assert!(out.contains("[main"), "{out}");
    assert_eq!(
        std::fs::read_to_string(b.join("src/lib.rs")).unwrap(),
        "v1",
        "bob picked up alice's file"
    );

    // Alice syncs, then both edit the same file: the stale one conflicts.
    pail(&a, &["restore", "src/lib.rs"]);
    pail(&a, &["sync"]);
    assert_eq!(std::fs::read_to_string(a.join("bob.txt")).unwrap(), "bob");
    write(&a.join("bob.txt"), "alice was here");
    pail(&a, &["commit", "-a", "-m", "alice edits bob.txt"]);
    write(&b.join("bob.txt"), "bob again");
    let err = pail_fails(&b, &["commit", "-a", "-m", "bob edits"]);
    assert!(err.contains("conflict") && err.contains("bob.txt"), "{err}");

    // Branch, switch, land.
    pail(&a, &["switch", "-c", "feature"]);
    write(&a.join("feature.txt"), "f");
    std::fs::remove_file(a.join("README.md")).ok();
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "feature work"]);
    pail(&a, &["switch", "main"]);
    assert!(!a.join("feature.txt").exists());
    pail(&a, &["land", "feature", "--onto", "main"]);
    pail(&a, &["sync"]);
    assert_eq!(std::fs::read_to_string(a.join("feature.txt")).unwrap(), "f");
    let log = pail(&a, &["log", "--oneline"]);
    assert!(
        log.lines().next().unwrap().contains("Land feature"),
        "{log}"
    );
    let branches = pail(&a, &["branch"]);
    assert!(
        branches.contains("* main") && branches.contains("feature"),
        "{branches}"
    );

    // Symlinks and exec bits survive a fresh clone.
    std::os::unix::fs::symlink("feature.txt", a.join("link")).unwrap();
    write(&a.join("run.sh"), "#!/bin/sh\n");
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(a.join("run.sh"), std::fs::Permissions::from_mode(0o755)).unwrap();
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "link + exec"]);
    pail(&t, &["clone", &store, "carol"]);
    let c = t.join("carol");
    assert_eq!(
        std::fs::read_link(c.join("link"))
            .unwrap()
            .to_str()
            .unwrap(),
        "feature.txt"
    );
    assert_eq!(
        std::fs::metadata(c.join("run.sh"))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o755
    );
    assert!(pail(&c, &["status"]).contains("clean"));
}

/// A working copy whose base was on a branch that is deleted, created again and collected
/// since still has the base's tree cached. A commit that copies a file of it must not name
/// the content where it was: it stores it again.
#[test]
fn content_of_a_collected_base_is_stored_again() {
    for (kind, content) in [
        ("packs", "p".repeat(5000)),
        ("chunks", "c".repeat(pail::pack::CHUNK_THRESHOLD)),
    ] {
        // An intent pending on the new branch sends the commit straight to combining.
        for pending in [false, true] {
            let tmp = tempfile::tempdir().unwrap();
            let t = std::fs::canonicalize(tmp.path()).unwrap();
            let store = format!("file://{}", t.join("bucket").display());
            pail(&t, &["init", &store]);
            pail(&t, &["clone", &store, "a"]);
            pail(&t, &["clone", &store, "b"]);
            let (a, b) = (t.join("a"), t.join("b"));
            pail(&a, &["switch", "-c", "topic"]);
            write(&a.join("f"), &content);
            pail(&a, &["add", "f"]);
            pail(&a, &["commit", "-m", "f"]);

            pail(&b, &["branch", "-d", "topic"]);
            pail(&b, &["switch", "-c", "topic"]);
            write(&b.join("other"), "o");
            pail(&b, &["add", "other"]);
            pail(&b, &["commit", "-m", "other"]);
            pail(&b, &["gc", "--grace-hours", "0"]);
            let objects = std::fs::read_dir(t.join("bucket").join(kind));
            assert_eq!(objects.map_or(0, |d| d.count()), 0, "gc left {kind}");

            if pending {
                let made = std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap();
                let id = format!("{:020}-deadbeef", made.as_nanos());
                write(
                    &t.join(format!("bucket/intents/topic/{id}.json")),
                    "not an intent",
                );
            }
            write(&a.join("g"), &content);
            pail(&a, &["add", "g"]);
            pail(&a, &["commit", "-m", "copy"]);

            pail(&t, &["clone", "-b", "topic", &store, "c"]);
            let read = std::fs::read_to_string(t.join("c/g")).unwrap();
            assert!(read == content, "{kind}, pending {pending}: g reads back");
            assert!(!t.join("c/f").exists());
        }
    }
}

#[test]
fn gc_removes_only_unreachable() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "w"]);
    let w = t.join("w");
    write(&w.join("keep.txt"), &"k".repeat(500));
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "keep"]);
    pail(&w, &["switch", "-c", "doomed"]);
    write(&w.join("doomed.txt"), &"d".repeat(500));
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "doomed"]);
    pail(&w, &["switch", "main"]);
    // Young garbage survives the grace period; nothing reachable is ever deleted.
    pail(&w, &["branch", "--delete", "doomed"]);
    let out = pail(&w, &["gc"]);
    assert!(out.contains("deleted 0 object(s)"), "{out}");
    let out = pail(&w, &["gc", "--grace-hours", "0"]);
    assert!(!out.contains("deleted 0 object(s)"), "{out}");
    pail(&t, &["clone", &store, "after"]);
    assert_eq!(
        std::fs::read_to_string(t.join("after/keep.txt")).unwrap(),
        "k".repeat(500)
    );
    assert!(!t.join("after/doomed.txt").exists());
}

/// Where a repository keeps a file's contents.
fn blob_path(repo: &Path, content: &[u8]) -> std::path::PathBuf {
    let hex = pail::hash::Hash::of(content).hex();
    repo.join("blobs").join(&hex[..2]).join(hex)
}

fn mtime(p: &Path) -> std::time::SystemTime {
    std::fs::symlink_metadata(p).unwrap().modified().unwrap()
}

#[test]
fn worktrees_share_content_and_build_output() {
    use std::io::{Seek, Write};
    use std::os::unix::fs::PermissionsExt;
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "a"]);
    let a = t.join("a");

    let lib = "pub fn f() {}\n".repeat(100);
    let big: Vec<u8> = (0..3u32 << 20)
        .map(|i| (i.wrapping_mul(2654435761) >> 13) as u8)
        .collect();
    write(&a.join("src/lib.rs"), &lib);
    write(&a.join("README.md"), &"readme ".repeat(20));
    write(&a.join("tiny"), "inline");
    std::fs::write(a.join("big.bin"), &big).unwrap();
    write(
        &a.join("run.sh"),
        &format!("#!/bin/sh\n{}", "echo hi\n".repeat(20)),
    );
    std::fs::set_permissions(a.join("run.sh"), std::fs::Permissions::from_mode(0o755)).unwrap();
    std::os::unix::fs::symlink("src/lib.rs", a.join("link")).unwrap();
    write(&a.join(".gitignore"), "target/\n.env\nscratch/\n");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "base"]);
    // Ignored build output and env file, as a build would leave them.
    write(&a.join("target/debug/app"), &"binary".repeat(1000));
    write(&a.join(".env"), "SECRET=1");
    write(&a.join("scratch/huge.log"), "ignored but not build output");
    // Build tools compare mtimes: sources older than outputs mean "up to date".
    let old = std::time::SystemTime::UNIX_EPOCH + std::time::Duration::from_secs(1_700_000_000);
    std::fs::File::options()
        .write(true)
        .open(a.join("src/lib.rs"))
        .unwrap()
        .set_modified(old)
        .unwrap();
    // An unstaged edit in the donor: the new worktree gets the base version with a fresh mtime.
    write(&a.join("README.md"), "edited in a");
    let started = std::time::SystemTime::now() - std::time::Duration::from_secs(2);

    let out = pail(&a, &["worktree", "add", "../b", "-b", "feat"]);
    assert!(
        out.contains("seeded 2 ignored path(s)") && out.contains(".env") && out.contains("target"),
        "{out}"
    );
    let b = t.join("b");
    assert_eq!(std::fs::read_to_string(b.join("src/lib.rs")).unwrap(), lib);
    assert_eq!(std::fs::read(b.join("big.bin")).unwrap(), big);
    assert_eq!(
        std::fs::read_to_string(b.join("README.md")).unwrap(),
        "readme ".repeat(20)
    );
    assert_eq!(
        std::fs::read_link(b.join("link"))
            .unwrap()
            .to_str()
            .unwrap(),
        "src/lib.rs"
    );
    assert_eq!(
        std::fs::metadata(b.join("run.sh"))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o755
    );
    assert_eq!(
        std::fs::metadata(b.join("src/lib.rs"))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o644
    );
    assert_eq!(
        std::fs::read_to_string(b.join("target/debug/app")).unwrap(),
        "binary".repeat(1000)
    );
    assert_eq!(std::fs::read_to_string(b.join(".env")).unwrap(), "SECRET=1");
    assert!(
        !b.join("scratch").exists(),
        "only build output and env files are seeded by default"
    );
    assert_eq!(
        mtime(&b.join("src/lib.rs")),
        old,
        "identical file keeps the donor's mtime"
    );
    assert!(
        mtime(&b.join("README.md")) >= started,
        "differing file gets a fresh mtime"
    );
    let repo = a.join(".pail");
    assert!(blob_path(&repo, lib.as_bytes()).exists() && blob_path(&repo, &big).exists());
    assert_eq!(
        std::fs::read_to_string(b.join(".pail/repo")).unwrap(),
        repo.to_str().unwrap(),
        "linked to a's repository"
    );
    if cfg!(target_vendor = "apple") {
        assert!(out.contains("MB cloned"), "APFS should clone: {out}");
    }
    let st = pail(&b, &["status"]);
    assert!(st.contains("on feat") && st.contains("clean"), "{st}");

    // Editing a clone in place touches neither the blob store nor the donor.
    let mut f = std::fs::File::options()
        .write(true)
        .open(b.join("src/lib.rs"))
        .unwrap();
    f.seek(std::io::SeekFrom::Start(0)).unwrap();
    f.write_all(b"XXXX").unwrap();
    drop(f);
    let mut f = std::fs::File::options()
        .write(true)
        .open(b.join("target/debug/app"))
        .unwrap();
    f.write_all(b"REBUILT").unwrap();
    drop(f);
    assert_eq!(std::fs::read_to_string(a.join("src/lib.rs")).unwrap(), lib);
    assert_eq!(
        std::fs::read_to_string(a.join("target/debug/app")).unwrap(),
        "binary".repeat(1000)
    );
    let stored = blob_path(&repo, lib.as_bytes());
    assert_eq!(
        pail::hash::Hash::of(&std::fs::read(&stored).unwrap()),
        pail::hash::Hash::of(lib.as_bytes())
    );
    assert!(pail(&b, &["status"]).contains("M src/lib.rs"));

    // Committed content goes into the blob store for the next worktree to clone.
    write(&b.join("new.txt"), &"fresh content ".repeat(10));
    pail(&b, &["add", "new.txt"]);
    pail(&b, &["commit", "-m", "new"]);
    assert!(blob_path(&repo, "fresh content ".repeat(10).as_bytes()).exists());

    // Without clone support, the same result by copying.
    let out = cmd(&a, &["worktree", "add", "../c", "--branch", "feat"])
        .env("PAIL_CLONE", "off")
        .output()
        .unwrap();
    let out = String::from_utf8_lossy(&out.stdout).to_string();
    assert!(
        out.contains("0 KB cloned") && out.contains("0 cloned, 2 copied"),
        "{out}"
    );
    let c = t.join("c");
    assert_eq!(
        std::fs::read_to_string(c.join("new.txt")).unwrap(),
        "fresh content ".repeat(10)
    );
    assert_eq!(std::fs::read(c.join("big.bin")).unwrap(), big);
    assert_eq!(
        std::fs::read_to_string(c.join("target/debug/app")).unwrap(),
        "binary".repeat(1000)
    );

    let list = pail(&a, &["worktree", "list"]);
    assert!(list.contains(&format!("* {}", a.display())), "{list}");
    assert!(
        list.contains("feat") && list.contains(&c.display().to_string()),
        "{list}"
    );
    let err = pail_fails(&a, &["worktree", "remove", "../b"]);
    assert!(err.contains("uncommitted"), "{err}");
    pail(&a, &["worktree", "remove", "../b", "--force"]);
    pail(&a, &["worktree", "remove", "../c"]);
    assert!(!b.exists() && !c.exists());
    let list = pail(&a, &["worktree", "list"]);
    assert!(!list.contains(&c.display().to_string()), "{list}");
}

/// Read commands work on a bare store (a plain directory path) and inside a working copy,
/// with Git's log/show/ls-tree/rev-parse interfaces.
#[test]
fn bare_store_inspection() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bare = t.join("bare.pail");
    let bare_s = bare.to_str().unwrap();
    pail(&t, &["init", bare_s, "--branch", "trunk"]);
    pail(&t, &["clone", bare_s, "w", "--branch", "trunk"]);
    let w = t.join("w");
    write(&w.join("src/lib.rs"), "fn a() {}\n");
    write(&w.join("README.md"), "hello\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "first\n\nbody line"]);
    write(&w.join("src/lib.rs"), "fn a() {}\nfn b() {}\n");
    write(&w.join("src/util/mod.rs"), "pub mod x;\n");
    pail(&w, &["commit", "-a", "-m", "second"]);
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "third: util"]);

    let bare_cmd = |args: &[&str]| -> String {
        let mut full = vec!["--store", bare_s];
        full.extend_from_slice(args);
        pail(&t, &full)
    };
    // Bare HEAD is the store's default branch.
    let subjects = bare_cmd(&["log", "--format=%s"]);
    assert_eq!(
        subjects,
        "third: util\nsecond\nfirst\nInitial empty commit\n"
    );
    assert_eq!(
        pail(&w, &["log", "--format=%s", "-2"]),
        "third: util\nsecond\n"
    );
    let medium = bare_cmd(&["log", "-1", "--skip=2"]);
    assert!(
        medium.starts_with("commit ")
            && medium.contains("Author: Tester <t@example.com>\nDate:   "),
        "{medium}"
    );
    assert!(
        medium.ends_with("\n\n    first\n    \n    body line\n"),
        "{medium:?}"
    );
    assert_eq!(
        bare_cmd(&["log", "--format=%s", "--", "src/util"]),
        "third: util\n"
    );
    let ns = bare_cmd(&["log", "--format=%s", "--name-status", "-1", "HEAD~1"]);
    assert_eq!(ns, "second\n\nM\tsrc/lib.rs\n");
    let patch = bare_cmd(&["show", "--format=%s", "HEAD~1"]);
    assert!(
        patch.contains("@@ -1 +1,2 @@\n fn a() {}\n+fn b() {}\n"),
        "{patch}"
    );
    // Git object ids computed from pail content.
    assert_eq!(
        bare_cmd(&["rev-parse", "HEAD:README.md"]).trim(),
        "ce013625030ba8dba906f756967f9e9ca394464a"
    );
    let tree = bare_cmd(&["ls-tree", "HEAD"]);
    assert_eq!(tree.lines().count(), 2, "{tree}");
    assert!(
        tree.starts_with(
            "100644 blob ce013625030ba8dba906f756967f9e9ca394464a\tREADME.md\n040000 tree "
        ),
        "{tree}"
    );
    assert_eq!(
        bare_cmd(&["cat-file", "-p", "HEAD:src/util/mod.rs"]),
        "pub mod x;\n"
    );
    assert_eq!(bare_cmd(&["cat-file", "-t", "HEAD:src"]), "tree\n");
    // Filesystem-shaped listing and reads.
    assert_eq!(bare_cmd(&["ls", "HEAD:src"]), "lib.rs\nutil/\n");
    assert_eq!(bare_cmd(&["ls", "-r", "HEAD~2"]), "README.md\nsrc/lib.rs\n");
    assert_eq!(bare_cmd(&["cat", "HEAD~2:src/lib.rs"]), "fn a() {}\n");
    // Git-style failures.
    let err = pail_fails(&t, &["--store", bare_s, "log", "nope"]);
    assert!(err.starts_with("fatal: ambiguous argument 'nope'"), "{err}");
}

/// Bare reads keep a local content cache (as a bare Git repository keeps its objects):
/// `fetch` fills it, reads are served from it, and `cache prune` trims it.
#[test]
fn content_cache_serves_bare_reads() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bare = t.join("bare");
    let bare_s = bare.to_str().unwrap();
    pail(&t, &["init", bare_s]);
    pail(&t, &["clone", bare_s, "w"]);
    let w = t.join("w");
    write(&w.join("a.txt"), &"alpha ".repeat(100));
    write(&w.join("b.txt"), &"beta ".repeat(100));
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "one"]);
    write(&w.join("a.txt"), &"alpha two ".repeat(100));
    pail(&w, &["commit", "-a", "-m", "two"]);

    // A bare repository holds the local copies; nothing is cached anywhere else.
    pail(&t, &["clone", "--bare", bare_s, "r.pail"]);
    let r = t.join("r.pail");
    let run = |args: &[&str]| -> std::process::Output {
        let mut full = vec!["--repo", r.to_str().unwrap()];
        full.extend_from_slice(args);
        cmd(&t, &full).output().unwrap()
    };
    let out = run(&["fetch", "--history"]);
    let s = String::from_utf8_lossy(&out.stdout);
    assert!(
        out.status.success() && s.starts_with("fetched 3 file version(s)"),
        "{s}{}",
        String::from_utf8_lossy(&out.stderr)
    );
    // With the store's packs gone, contents still come from the cache.
    std::fs::remove_dir_all(bare.join("packs")).unwrap();
    let out = run(&["log", "-p", "--format=%s"]);
    let s = String::from_utf8_lossy(&out.stdout);
    assert!(
        out.status.success() && s.contains("+alpha two alpha two") && s.contains("+beta beta"),
        "{s}{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(
        String::from_utf8_lossy(&run(&["cat", "HEAD~1:a.txt"]).stdout),
        "alpha ".repeat(100)
    );
    let out = run(&["cache", "prune", "--max-size", "0"]);
    assert!(
        String::from_utf8_lossy(&out.stdout).starts_with("removed 3 file(s)"),
        "{}",
        String::from_utf8_lossy(&out.stdout)
    );
    assert!(
        !run(&["cat", "a.txt"]).status.success(),
        "pruned content must be refetched, and the packs are gone"
    );
    // Direct store reads keep nothing locally.
    let out = cmd(&t, &["--store", bare_s, "fetch"]).output().unwrap();
    assert!(!out.status.success(), "fetch needs a local repository");
}

/// With the commit graph on, history reads print exactly what they print without it, and
/// commits made after the graph was built are picked up.
#[test]
fn commit_graph_matches_uncached_reads() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bare = t.join("bare");
    let bare_s = bare.to_str().unwrap();
    pail(&t, &["init", bare_s]);
    pail(&t, &["clone", bare_s, "w"]);
    let w = t.join("w");
    let commit = |i: usize| {
        write(&w.join(format!("f{}.txt", i % 4)), &format!("v{i}\n"));
        pail(&w, &["add", "-A"]);
        pail(&w, &["commit", "-m", &format!("c{i}\n\nbody {i}")]);
    };
    for i in 0..6 {
        commit(i);
    }
    pail(&t, &["clone", "--bare", bare_s, "r.pail"]);
    let r = t.join("r.pail");
    // Through the bare repository (commit graph, caches) vs straight from the store.
    let read = |local: bool, args: &[&str]| -> String {
        let mut full = if local {
            vec!["--repo", r.to_str().unwrap()]
        } else {
            vec!["--store", bare_s]
        };
        full.extend_from_slice(args);
        let out = cmd(&t, &full).output().unwrap();
        assert!(
            out.status.success(),
            "{args:?}: {}",
            String::from_utf8_lossy(&out.stderr)
        );
        String::from_utf8_lossy(&out.stdout).into_owned()
    };
    let cases: [&[&str]; 4] = [
        &["log"],
        &["log", "--oneline", "--name-status"],
        &["log", "-p", "-3", "HEAD~1"],
        &["log", "--format=%h %p %s", "--", "f1.txt"],
    ];
    for args in cases {
        assert_eq!(read(true, args), read(false, args), "{args:?}");
    }
    assert!(
        r.join("graph/commits2.idx").exists(),
        "the repository's commit graph was built"
    );
    // New commits after the graph exists.
    commit(6);
    commit(7);
    for args in cases {
        assert_eq!(
            read(true, args),
            read(false, args),
            "{args:?} after new commits"
        );
    }
    // Abbreviated ids resolve through the graph.
    let short = read(true, &["log", "-1", "--format=%h", "HEAD~3"]);
    assert_eq!(
        read(true, &["log", "-1", "--format=%s", short.trim()]),
        "c4\n"
    );
}

/// Working copies attach to a repository: a bare one, or the first clone's `.pail/`.
#[test]
fn worktrees_attach_to_a_repository() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = t.join("store");
    let store_s = store.to_str().unwrap();
    pail(&t, &["init", store_s]);
    pail(&t, &["clone", store_s, "w"]);
    write(&t.join("w/a.txt"), &"aaaa".repeat(50));
    pail(&t.join("w"), &["add", "-A"]);
    pail(&t.join("w"), &["commit", "-m", "a"]);

    // Bare repository with a linked working copy.
    pail(&t, &["clone", "--bare", store_s, "r.pail"]);
    let r = t.join("r.pail");
    pail(&r, &["worktree", "add", "../from-bare"]);
    assert_eq!(
        std::fs::read_to_string(t.join("from-bare/a.txt")).unwrap(),
        "aaaa".repeat(50)
    );
    assert_eq!(
        std::fs::read_to_string(t.join("from-bare/.pail/repo")).unwrap(),
        r.to_str().unwrap()
    );
    assert!(
        blob_path(&r, "aaaa".repeat(50).as_bytes()).exists(),
        "contents live in the bare repository"
    );
    let list = pail(&r, &["worktree", "list"]);
    assert!(
        list.contains("(bare)") && list.contains("from-bare"),
        "{list}"
    );
    // Commands inside the linked copy use the shared repository.
    assert!(pail(&t.join("from-bare"), &["log", "--format=%s"]).starts_with("a\n"));

    // The first clone holds the repository its linked copies use: it can't go first.
    pail(&t.join("w"), &["worktree", "add", "../linked"]);
    let err = pail_fails(&t, &["worktree", "remove", "w"]);
    assert!(err.contains("holds the repository"), "{err}");
    pail(&t.join("w"), &["worktree", "remove", "../linked"]);
    pail(&r, &["worktree", "remove", "../from-bare"]);
    assert!(!pail(&r, &["worktree", "list"]).contains("from-bare"));
}

/// A stack of commits on a branch lands on main commit by commit: a fast-forward when main
/// hasn't moved, a replay on the new head when it has, and nothing at all on a conflict.
#[test]
fn stacked_commits_land_on_main() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = t.join("store");
    let s = store.to_str().unwrap();
    pail(&t, &["init", s]);
    pail(&t, &["clone", s, "a"]);
    pail(&t, &["clone", s, "b"]);
    let (a, b) = (t.join("a"), t.join("b"));
    let read = |args: &[&str]| -> String {
        let mut full = vec!["--store", s];
        full.extend_from_slice(args);
        pail(&t, &full)
    };
    let commit = |dir: &Path, msg: &str| {
        pail(dir, &["add", "-A"]);
        pail(dir, &["commit", "-m", msg]);
    };
    write(&a.join("x.txt"), "x0\n");
    write(&a.join("y.txt"), "y0\n");
    commit(&a, "base");

    // 1. A stack on a branch while main stays put: landing fast-forwards (same commit ids).
    pail(&a, &["switch", "-c", "feature"]);
    write(&a.join("f1.txt"), "one\n");
    commit(&a, "s1: add f1");
    write(&a.join("f1.txt"), "one\ntwo\n");
    commit(&a, "s2: extend f1");
    write(&a.join("f2.txt"), "f2\n");
    std::fs::remove_file(a.join("y.txt")).unwrap();
    commit(&a, "s3: add f2, drop y");
    let stack_ids = read(&["log", "--format=%H", "-3", "feature"]);
    let out = pail(&a, &["land", "feature", "--stack"]);
    assert!(
        out.contains("landed 3 commit(s)") && out.contains("fast-forward"),
        "{out}"
    );
    assert_eq!(
        read(&["log", "--format=%H", "-3", "main"]),
        stack_ids,
        "the stack's own commits"
    );
    assert_eq!(
        read(&["log", "--format=%s", "main"]),
        "s3: add f2, drop y\ns2: extend f1\ns1: add f1\nbase\nInitial empty commit\n"
    );

    // 2. Main moves meanwhile (disjoint paths): the stack is replayed on the new head.
    pail(&a, &["switch", "main"]);
    pail(&a, &["sync"]);
    pail(&a, &["switch", "-c", "feature2"]);
    write(&a.join("g.txt"), "g1\n");
    commit(&a, "t1: add g");
    write(&a.join("g.txt"), "g1\ng2\n");
    commit(&a, "t2: extend g");
    let before = read(&["log", "--format=%s|%an|%ad", "-2", "feature2"]);
    let diffs_before = read(&["log", "--format=%s", "--name-status", "-2", "feature2"]);
    pail(&b, &["sync"]);
    write(&b.join("other.txt"), "theirs\n");
    commit(&b, "main moved");
    let out = pail(&a, &["land", "feature2", "--stack"]);
    assert!(
        out.contains("landed 2 commit(s)") && out.contains("replayed"),
        "{out}"
    );
    assert_eq!(
        read(&["log", "--format=%s", "-4", "main"]),
        "t2: extend g\nt1: add g\nmain moved\ns3: add f2, drop y\n"
    );
    assert_eq!(
        read(&["log", "--format=%s|%an|%ad", "-2", "main"]),
        before,
        "authors, dates and messages kept"
    );
    assert_eq!(
        read(&["log", "--format=%s", "--name-status", "-2", "main"]),
        diffs_before,
        "each commit changes what it changed"
    );
    assert_eq!(read(&["cat", "main:g.txt"]), "g1\ng2\n");
    assert_eq!(read(&["cat", "main:other.txt"]), "theirs\n");
    // Landing again is a no-op; a commit added to the stack later lands alone, on top.
    let out = pail(&a, &["land", "feature2", "--stack"]);
    assert!(out.contains("nothing to land"), "{out}");
    write(&a.join("g.txt"), "g1\ng2\ng3\n");
    commit(&a, "t3: extend g again");
    let out = pail(&a, &["land", "feature2", "--stack"]);
    assert!(out.contains("landed 1 commit(s)"), "{out}");
    assert_eq!(
        read(&["log", "--format=%s", "-4", "main"]),
        "t3: extend g again\nt2: extend g\nt1: add g\nmain moved\n"
    );
    assert_eq!(read(&["cat", "main:g.txt"]), "g1\ng2\ng3\n");

    // 3. A stack touching a path main changed meanwhile: conflict, and main doesn't move.
    pail(&a, &["switch", "main"]);
    pail(&a, &["sync"]);
    pail(&a, &["switch", "-c", "feature3"]);
    write(&a.join("h.txt"), "h\n");
    commit(&a, "u1: add h");
    write(&a.join("x.txt"), "x mine\n");
    commit(&a, "u2: edit x");
    pail(&b, &["sync"]);
    write(&b.join("x.txt"), "x theirs\n");
    commit(&b, "main edits x");
    let main_before = read(&["log", "--format=%H", "-1", "main"]);
    let err = pail_fails(&a, &["land", "feature3", "--stack"]);
    assert!(err.contains("conflict") && err.contains("x.txt"), "{err}");
    assert_eq!(
        read(&["log", "--format=%H", "-1", "main"]),
        main_before,
        "nothing landed"
    );
    assert!(
        !read(&["ls", "-r", "main"]).contains("h.txt"),
        "not even the commits before the conflicting one"
    );
}

/// Git-style config: identity from config (required), local over global, and the default
/// branch from `init.defaultBranch` / the store's HEAD instead of an assumed `main`.
#[test]
fn config_identity_and_default_branch() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let global = t.join("global-config");
    let run = |dir: &Path, args: &[&str]| -> std::process::Output {
        cmd(dir, args)
            .env_remove("PAIL_AUTHOR")
            .env("PAIL_CONFIG_GLOBAL", &global)
            .output()
            .unwrap()
    };
    let ok = |dir: &Path, args: &[&str]| -> String {
        let o = run(dir, args);
        assert!(
            o.status.success(),
            "{args:?}: {}",
            String::from_utf8_lossy(&o.stderr)
        );
        String::from_utf8_lossy(&o.stdout).into_owned()
    };
    let store = t.join("store");
    let s = store.to_str().unwrap();
    // No identity: refuse, as Git does.
    let o = run(&t, &["init", s]);
    assert!(
        !o.status.success()
            && String::from_utf8_lossy(&o.stderr).contains("Please tell me who you are")
    );
    ok(&t, &["config", "--global", "user.name", "Ada Lovelace"]);
    ok(&t, &["config", "--global", "user.email", "ada@example.com"]);
    ok(&t, &["config", "--global", "init.defaultBranch", "trunk"]);
    assert_eq!(ok(&t, &["config", "user.name"]), "Ada Lovelace\n");
    assert!(
        std::fs::read_to_string(&global).unwrap().contains("[user]"),
        "Git-format file"
    );

    // init.defaultBranch names the first branch; clone checks out the store's default.
    let out = ok(&t, &["init", s]);
    assert!(out.contains("(trunk @"), "{out}");
    ok(&t, &["clone", s, "w"]);
    let w = t.join("w");
    assert!(ok(&w, &["status"]).starts_with("on trunk"));
    assert_eq!(ok(&w, &["branch", "--default"]), "trunk\n");
    // Local identity overrides global; commits carry it.
    ok(&w, &["config", "user.name", "Grace Hopper"]);
    assert!(
        ok(&w, &["config", "--list", "--show-scope"]).contains("local\tuser.name=Grace Hopper")
    );
    write(&w.join("a.txt"), "a\n");
    ok(&w, &["add", "-A"]);
    ok(&w, &["commit", "-m", "a"]);
    assert_eq!(
        ok(&w, &["log", "-1", "--format=%an <%ae>|%cn"]),
        "Grace Hopper <ada@example.com>|Grace Hopper\n"
    );
    // land defaults onto the store's default branch.
    ok(&w, &["switch", "-c", "feature"]);
    write(&w.join("b.txt"), "b\n");
    ok(&w, &["add", "-A"]);
    ok(&w, &["commit", "-m", "b"]);
    let out = ok(&w, &["land", "feature", "--stack"]);
    assert!(out.contains("onto trunk"), "{out}");
    // A new default branch is what later clones check out.
    ok(&w, &["branch", "--default", "feature"]);
    ok(&t, &["clone", s, "w2"]);
    assert!(ok(&t.join("w2"), &["status"]).starts_with("on feature"));
    // log options from config, overridden by flags.
    ok(&w, &["config", "log.date", "short"]);
    let d = ok(&w, &["log", "-1", "--format=%ad"]);
    assert!(d.trim().len() == 10 && d.contains('-'), "{d}");
    assert!(
        ok(&w, &["log", "-1", "--format=%ad", "--date=unix"])
            .trim()
            .parse::<u64>()
            .is_ok()
    );
    assert!(ok(&w, &["config", "--unset", "log.date"]).is_empty());
    assert!(!run(&w, &["config", "log.date"]).status.success());
}

/// `pail inspect` serves the object graph's API: overview, commits, pages, files with the
/// physical path to their bytes, and packs.
#[test]
fn inspect_serves_the_object_graph() {
    use std::io::{Read, Write};
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = t.join("store");
    let s = store.to_str().unwrap();
    pail(&t, &["init", s]);
    pail(&t, &["clone", s, "w"]);
    let w = t.join("w");
    write(&w.join("src/lib.rs"), &"fn a() {}\n".repeat(30));
    write(&w.join("tiny"), "x");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "files"]);
    let port = 20000 + (std::process::id() % 20000) as u16;
    let addr = format!("127.0.0.1:{port}");
    let mut child = cmd(&w, &["inspect", "--no-open", "--addr", &addr])
        .spawn()
        .unwrap();
    let get = |path: &str| -> serde_json::Value {
        for _ in 0..100 {
            if let Ok(mut c) = std::net::TcpStream::connect(&addr) {
                write!(c, "GET {path} HTTP/1.0\r\nHost: x\r\n\r\n").unwrap();
                let mut body = String::new();
                c.read_to_string(&mut body).unwrap();
                let json = body.split("\r\n\r\n").nth(1).unwrap_or("").to_string();
                return serde_json::from_str(&json).unwrap_or(serde_json::Value::String(body));
            }
            std::thread::sleep(std::time::Duration::from_millis(50));
        }
        panic!("inspect did not start");
    };
    let o = get("/api/overview");
    assert_eq!(o["default_branch"], "main");
    let tip = o["refs"][0]["commit"].as_str().unwrap().to_string();
    let c = get(&format!("/api/commit/{tip}"));
    assert_eq!(c["changes"].as_array().unwrap().len(), 2);
    let f = get("/api/file?path=src/lib.rs");
    assert_eq!(f["entry"]["loc"]["type"], "pack");
    assert_eq!(
        f["spine"].as_array().unwrap().last().unwrap()["level"],
        0,
        "the descent ends at a leaf page"
    );
    assert!(f["preview"].as_str().unwrap().starts_with("fn a()"));
    let pack = f["entry"]["loc"]["pack"].as_str().unwrap();
    let p = get(&format!("/api/pack/{pack}"));
    assert!(
        p["blobs"]
            .as_array()
            .unwrap()
            .iter()
            .any(|b| b["paths"][0] == "src/lib.rs")
    );
    assert_eq!(get("/api/file?path=tiny")["entry"]["loc"]["type"], "inline");
    // Logical → physical: the pages and packs behind a folder.
    let cover = get("/api/cover?path=src");
    assert_eq!(cover["files"], 1);
    assert!(
        cover["storage"]
            .as_array()
            .unwrap()
            .iter()
            .any(|s| s["kind"] == "pack")
    );
    assert_eq!(
        cover["pages"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|p| p["level"] == 0)
            .count(),
        1
    );
    let page = get(&format!("/api/page/{}", c["root"].as_str().unwrap()));
    assert!(page["entries"].is_array() || page["children"].is_array());
    child.kill().unwrap();
}

fn hook(dir: &Path, name: &str, body: &str) {
    use std::os::unix::fs::PermissionsExt;
    let p = dir.join(name);
    write(&p, &format!("#!/bin/bash\nset -euo pipefail\n{body}\n"));
    std::fs::set_permissions(&p, std::fs::Permissions::from_mode(0o755)).unwrap();
}

/// The hook patterns firstlanding's archdev workflow relies on, in pail's model: a checked-in
/// hooks dir (core.hooksPath), a formatting pre-commit that restages what it formats, a
/// refusing pre-commit, commit-msg trailers, pre-publish seeing the exact commit before it is
/// published, post-checkout/post-sync with ORIG_HEAD, post-rewrite on replays and landings,
/// --no-verify, exit code 3 and the trace file.
#[test]
fn hooks_follow_the_commit_and_publish_flow() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "alice"]);
    let a = t.join("alice");
    let log = t.join("hooks.log");
    let trace = t.join("trace.jsonl");
    let hooks = a.join(".pailhooks");
    let l = log.display();
    // A formatter: upper-cases staged files and restages them, refuses `bad.txt`.
    hook(
        &hooks,
        "pre-commit",
        &format!(
            r#"
echo "pre-commit $PAIL_HOOK $PAIL_HOOK_BRANCH dir=${{PAIL_DIR:-unset}} cwd=$(pwd)" >> {l}
while IFS= read -r -d '' f; do
  [[ "$f" == bad.txt ]] && {{ echo "bad.txt is not allowed" >&2; exit 1; }}
  tr a-z A-Z < "$f" > "$f.tmp" && mv "$f.tmp" "$f"
  pail add "$f"
done < <(pail diff --staged --name-only -z --diff-filter=AM)"#
        ),
    );
    hook(
        &hooks,
        "commit-msg",
        &format!("echo commit-msg >> {l}\nprintf '\\nHook-Checked: yes\\n' >> \"$1\""),
    );
    hook(
        &hooks,
        "pre-publish",
        &format!(
            r#"read -r branch old new; echo "pre-publish $1 $2 $branch $old $new" >> {l}
[[ "${{BLOCK_PUBLISH:-0}}" != 1 ]]"#
        ),
    );
    hook(&hooks, "post-commit", &format!("echo post-commit >> {l}"));
    hook(
        &hooks,
        "post-checkout",
        &format!(
            "echo \"post-checkout $1 $2 $3 orig=$(pail rev-parse ORIG_HEAD 2>/dev/null || echo none)\" >> {l}"
        ),
    );
    hook(
        &hooks,
        "post-sync",
        &format!("echo \"post-sync $1 $2\" >> {l}"),
    );
    hook(
        &hooks,
        "post-rewrite",
        &format!("echo \"post-rewrite $1 $(cat | tr '\\n' ';')\" >> {l}"),
    );
    hook(&hooks, "_helper", "exit 1"); // not a hook name: never run
    pail(&a, &["config", "core.hooksPath", ".pailhooks"]);
    // Checked in, like firstlanding's .githooks.
    pail(&a, &["add", ".pailhooks"]);
    pail(&a, &["commit", "--no-verify", "-m", "hooks"]);
    std::fs::write(&log, "").unwrap();
    let read_log = || std::fs::read_to_string(&log).unwrap_or_default();
    let clear_log = || std::fs::write(&log, "").unwrap();

    // 1. pre-commit formats and restages; commit-msg adds a trailer; pre-publish sees the
    //    exact commit that is then published.
    write(&a.join("src/a.txt"), "hello");
    pail(&a, &["add", "src"]);
    let out = cmd(&a, &["commit", "-m", "add a"])
        .env("PAIL_TRACE_HOOKS", &trace)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(pail(&a, &["cat", "src/a.txt"]), "HELLO");
    assert_eq!(
        std::fs::read_to_string(a.join("src/a.txt")).unwrap(),
        "HELLO"
    );
    assert!(pail(&a, &["status"]).contains("nothing to commit"));
    let msg = pail(&a, &["log", "-1", "--format=%B"]);
    assert!(msg.contains("add a\n\nHook-Checked: yes"), "{msg}");
    let head = pail(&a, &["rev-parse", "HEAD"]).trim().to_string();
    let h = read_log();
    assert!(
        h.contains(&format!(
            "pre-commit pre-commit main dir=unset cwd={}",
            a.display()
        )),
        "{h}"
    );
    assert!(
        h.contains(&format!(
            "pre-publish main commit main {} {head}",
            "0".repeat(64)
        )) || h.contains(&format!("{head}\n")),
        "{h}"
    );
    let order: Vec<&str> = h.lines().map(|l| l.split(' ').next().unwrap()).collect();
    assert_eq!(
        order,
        ["pre-commit", "commit-msg", "pre-publish", "post-commit"],
        "{h}"
    );
    let tr = std::fs::read_to_string(&trace).unwrap();
    assert!(
        tr.lines()
            .any(|l| l.contains(r#""hook":"pre-commit""#) && l.contains(r#""exit":0"#)),
        "{tr}"
    );

    // 2. A refusing pre-commit: exit code 3, nothing published, the stage kept.
    write(&a.join("bad.txt"), "x");
    pail(&a, &["add", "bad.txt"]);
    let out = cmd(&a, &["commit", "-m", "bad"]).output().unwrap();
    assert_eq!(out.status.code(), Some(3));
    assert!(String::from_utf8_lossy(&out.stderr).contains("bad.txt is not allowed"));
    assert!(String::from_utf8_lossy(&out.stderr).contains("pre-commit hook refused (exit 1)"));
    assert_eq!(pail(&a, &["rev-parse", "HEAD"]).trim(), head);
    assert!(pail(&a, &["status"]).contains("A bad.txt"));

    // 3. A refusing pre-publish: the commit was written but never published.
    pail(&a, &["unstage", "bad.txt"]);
    std::fs::remove_file(a.join("bad.txt")).unwrap();
    write(&a.join("src/b.txt"), "b");
    pail(&a, &["add", "src/b.txt"]);
    clear_log();
    let out = cmd(&a, &["commit", "-m", "b"])
        .env("BLOCK_PUBLISH", "1")
        .output()
        .unwrap();
    assert_eq!(
        out.status.code(),
        Some(3),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(pail(&a, &["rev-parse", "main"]).trim(), head);
    assert!(!read_log().contains("post-commit"));

    // 4. --no-verify skips pre-commit, commit-msg and pre-publish (post-commit still runs).
    clear_log();
    let out = cmd(&a, &["commit", "-n", "-m", "b unchecked"])
        .env("BLOCK_PUBLISH", "1")
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    // Formatted and restaged by the pre-commit of the refused attempt above.
    assert_eq!(pail(&a, &["cat", "src/b.txt"]), "B");
    assert_eq!(read_log(), "post-commit\n");
    let head2 = pail(&a, &["rev-parse", "HEAD"]).trim().to_string();

    // 5. post-checkout on switch (with ORIG_HEAD), then on clone and worktree add.
    pail(&a, &["switch", "-c", "feature"]);
    write(&a.join("src/f.txt"), "f");
    pail(&a, &["add", "src/f.txt"]);
    pail(&a, &["commit", "-n", "-m", "f"]);
    let feature = pail(&a, &["rev-parse", "HEAD"]).trim().to_string();
    clear_log();
    pail(&a, &["switch", "main"]);
    assert_eq!(
        read_log(),
        format!("post-checkout {feature} {head2} 1 orig={feature}\n")
    );

    // 6. Another writer moves main: bob's commit is replayed (post-rewrite replay), and
    //    alice's sync reports post-sync with the old and new base.
    pail(&t, &["clone", &store, "bob"]);
    let b = t.join("bob");
    write(&b.join("other.txt"), "o");
    pail(&b, &["add", "other.txt"]);
    pail(&b, &["commit", "-m", "other"]);
    let bob_head = pail(&b, &["rev-parse", "HEAD"]).trim().to_string();
    write(&a.join("src/c.txt"), "c");
    pail(&a, &["add", "src/c.txt"]);
    clear_log();
    pail(&a, &["commit", "-m", "c on a stale base"]);
    let published = pail(&a, &["rev-parse", "HEAD"]).trim().to_string();
    let h = read_log();
    // The commit is built on bob's head before it is checked, so pre-publish saw exactly
    // what was published and nothing was rewritten (a race after the check is covered in
    // tests/repo.rs).
    assert!(
        h.contains(&format!(
            "pre-publish main commit main {bob_head} {published}"
        )),
        "{h}"
    );
    assert!(!h.contains("post-rewrite"), "{h}");
    assert_eq!(pail(&a, &["rev-parse", "ORIG_HEAD"]).trim(), head2);
    write(&b.join("other2.txt"), "o2");
    pail(&b, &["add", "other2.txt"]);
    pail(&b, &["commit", "-m", "other2"]);
    let tip = pail(&b, &["rev-parse", "HEAD"]).trim().to_string();
    clear_log();
    pail(&a, &["sync"]);
    assert_eq!(read_log(), format!("post-sync {published} {tip}\n"));

    // 7. land --stack runs pre-publish (mode land) once and reports the rewrite.
    clear_log();
    pail(&a, &["land", "feature", "--stack", "--onto", "main"]);
    let h = read_log();
    assert!(
        h.contains(&format!("pre-publish main land main {tip} ")),
        "{h}"
    );
    assert!(h.contains(&format!("post-rewrite land {feature} ")), "{h}");
    // A squash land is guarded the same way.
    pail(&a, &["switch", "-c", "squash"]);
    write(&a.join("src/s.txt"), "s");
    pail(&a, &["add", "src/s.txt"]);
    pail(&a, &["commit", "-n", "-m", "s"]);
    let main_tip = pail(&a, &["rev-parse", "main"]).trim().to_string();
    let out = cmd(&a, &["land", "squash", "--onto", "main"])
        .env("BLOCK_PUBLISH", "1")
        .output()
        .unwrap();
    assert_eq!(
        out.status.code(),
        Some(3),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(pail(&a, &["rev-parse", "main"]).trim(), main_tip);
    pail(&a, &["land", "squash", "--onto", "main", "--no-verify"]);
    pail(&a, &["switch", "main"]);

    // 8. Hooks off: an empty core.hooksPath.
    pail(&a, &["config", "core.hooksPath", ""]);
    write(&a.join("bad.txt"), "x");
    pail(&a, &["add", "bad.txt"]);
    pail(&a, &["commit", "-m", "hooks off"]);
}

/// Help, the agent skill, shell completion (with live branch names) and exit codes.
#[test]
fn help_skill_completion_and_exit_codes() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "a"]);
    let a = t.join("a");
    pail(&a, &["branch", "feature-x"]);

    let top = pail(&t, &["--help"]);
    assert!(
        top.contains("Branches and landing") && top.contains("Exit codes:"),
        "{top}"
    );
    assert_eq!(pail(&t, &[]), top, "bare `pail` prints the help");
    let land = pail(&t, &["land", "--help"]);
    assert!(
        land.contains("Examples:") && land.contains("pail land feature --stack"),
        "{land}"
    );
    assert!(pail(&t, &["help", "worktree", "add"]).contains("Usage: pail worktree add"));
    assert!(pail(&a, &["log", "--help"]).contains("Usage: pail log"));
    let bare_group = cmd(&t, &["worktree"]).output().unwrap();
    assert!(String::from_utf8_lossy(&bare_group.stderr).contains("Commands:"));

    let skill = pail(&t, &["--skill"]);
    assert!(
        skill.starts_with("---\nname: pail\ndescription: "),
        "{skill}"
    );
    assert!(skill.contains("Commit = publish"));

    for sh in ["bash", "zsh", "fish", "elvish", "powershell"] {
        assert!(pail(&t, &["completion", sh]).contains("COMPLETE"), "{sh}");
    }
    // What the registered script runs on <TAB>: live branch names with their commits.
    let out = cmd(&a, &["--", "pail", "switch", "fea"])
        .env("COMPLETE", "bash")
        .env("_CLAP_COMPLETE_INDEX", "2")
        .env("_CLAP_IFS", "\n")
        .output()
        .unwrap();
    assert_eq!(String::from_utf8_lossy(&out.stdout).trim(), "feature-x");
    let out = cmd(&a, &["--", "pail", "config", "core.ho"])
        .env("COMPLETE", "bash")
        .env("_CLAP_COMPLETE_INDEX", "2")
        .env("_CLAP_IFS", "\n")
        .output()
        .unwrap();
    assert_eq!(
        String::from_utf8_lossy(&out.stdout).trim(),
        "core.hooksPath"
    );

    // Exit code 4: another writer changed the same path since our base.
    pail(&t, &["clone", &store, "b"]);
    let b = t.join("b");
    write(&a.join("f.txt"), "a");
    pail(&a, &["add", "f.txt"]);
    pail(&a, &["commit", "-m", "a"]);
    write(&b.join("f.txt"), "b");
    pail(&b, &["add", "f.txt"]);
    let out = cmd(&b, &["commit", "-m", "b"]).output().unwrap();
    assert_eq!(out.status.code(), Some(4));
    assert!(String::from_utf8_lossy(&out.stderr).contains("pail sync"));
}

/// Kills the child on drop.
struct Child(std::process::Child);
impl Drop for Child {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

/// People without bucket credentials: a `pail serve` proxy in front of the store, a credential
/// helper handing the client a bearer token, and an auth command deciding per repository and
/// operation. Writes and reads go through; a read-only token cannot publish; unknown tokens
/// cannot read; the helper's answer is cached until it expires.
#[test]
fn proxy_store_with_a_credential_helper() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let auth = t.join("auth.sh");
    write(
        &auth,
        "#!/bin/sh\ncase \"$PAIL_AUTH_TOKEN:$PAIL_AUTH_REPO:$PAIL_AUTH_OP\" in\n  tok-alice:team/app:*) echo alice;;\n  tok-bob:team/app:read) echo bob;;\n  tok-bob:*) exit 3;;\n  *) exit 1;;\nesac\n",
    );
    let calls = t.join("helper-calls");
    // The company's provider, shipped as an extension: `describe`, and `get` answering with
    // the token the user holds (TOK stands in for their login).
    let helper = t.join("pail-credential-acme");
    write(
        &helper,
        &format!(
            "#!/bin/sh\n[ \"$1\" = describe ] && {{ echo acme sso; exit 0; }}\nread req\necho \"$req\" >> {}\necho \"{{\\\"token\\\":\\\"$TOK\\\",\\\"expires_at\\\":4102444800}}\"\n",
            calls.display()
        ),
    );
    for f in [&auth, &helper] {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(f, std::fs::Permissions::from_mode(0o755)).unwrap();
    }
    let _server = Child(
        cmd(
            &t,
            &[
                "serve",
                "--store",
                &format!("file://{}", t.join("bucket").display()),
                "--addr",
                &format!("127.0.0.1:{port}"),
                "--auth-command",
                &auth.to_string_lossy(),
            ],
        )
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap(),
    );
    let base = format!("http://127.0.0.1:{port}");
    for _ in 0..100 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    let store = format!("{base}/team/app");
    let ext = t.join("extensions");
    let as_user = |dir: &Path, token: &str, args: &[&str]| {
        let mut c = cmd(dir, args);
        c.env("TOK", token)
            .env("XDG_CACHE_HOME", t.join(format!("cache-{token}")))
            .env("PAIL_EXTENSIONS_DIR", &ext);
        c.output().unwrap()
    };
    let ok = |o: std::process::Output| {
        assert!(o.status.success(), "{}", String::from_utf8_lossy(&o.stderr));
        String::from_utf8_lossy(&o.stdout).to_string()
    };

    // Install the provider and point the proxy's URL at it.
    let out = ok(as_user(
        &t,
        "tok-alice",
        &["auth", "install", &helper.to_string_lossy()],
    ));
    assert!(
        out.contains("installed acme") && out.contains("acme sso"),
        "{out}"
    );
    assert!(ok(as_user(&t, "tok-alice", &["auth", "list"])).contains("acme             acme sso"));
    ok(as_user(
        &t,
        "tok-alice",
        &["auth", "use", "acme", "--for", &base, "--global"],
    ));
    ok(as_user(&t, "tok-alice", &["init", &store]));
    ok(as_user(&t, "tok-alice", &["clone", &store, "a"]));
    let a = t.join("a");
    write(&a.join("src/lib.rs"), "fn main() {}");
    ok(as_user(&a, "tok-alice", &["add", "-A"]));
    ok(as_user(
        &a,
        "tok-alice",
        &["commit", "-m", "through the proxy"],
    ));
    assert!(
        t.join("bucket/team/app/refs/main").is_file(),
        "objects land in the backing store"
    );
    let status = ok(as_user(&a, "tok-alice", &["auth", "status"]));
    assert!(status.contains("access    ok"), "{status}");

    // Read-only: clone and log work, publishing does not.
    ok(as_user(&t, "tok-bob", &["clone", &store, "b"]));
    let b = t.join("b");
    assert!(ok(as_user(&b, "tok-bob", &["log", "--oneline"])).contains("through the proxy"));
    write(&b.join("x.txt"), "x");
    ok(as_user(&b, "tok-bob", &["add", "-A"]));
    let out = as_user(&b, "tok-bob", &["commit", "-m", "nope"]);
    assert!(!out.status.success());
    assert!(
        String::from_utf8_lossy(&out.stderr).contains("403"),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );

    // Unknown token: nothing.
    let out = as_user(&t, "tok-eve", &["clone", &store, "e"]);
    assert!(!out.status.success());
    assert!(
        String::from_utf8_lossy(&out.stderr).contains("401"),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );

    // The helper got the pail-credential/1 request, and its answer was reused from the cache.
    let reqs = std::fs::read_to_string(&calls).unwrap();
    assert!(
        reqs.contains(r#""protocol":"pail-credential/1""#) && reqs.contains(&store),
        "{reqs}"
    );
    let alice_calls = reqs.lines().count();
    ok(as_user(&a, "tok-alice", &["log", "-1"]));
    assert_eq!(
        std::fs::read_to_string(&calls).unwrap().lines().count(),
        alice_calls,
        "cached"
    );
    assert!(ok(as_user(&a, "tok-alice", &["auth", "logout"])).contains("forgot"));

    // A provider whose cached token the store stops accepting (it claimed a far expiry):
    // the 401 drops the cache, the provider is asked again, and the command succeeds.
    let calls = t.join("rot-calls");
    let rot = t.join("pail-credential-rot");
    write(
        &rot,
        &format!(
            "#!/bin/sh\ncat >/dev/null\necho x >> {c}\nif [ $(wc -l < {c}) -eq 1 ]; then T=tok-stale; else T=tok-alice; fi\necho \"{{\\\"token\\\":\\\"$T\\\",\\\"expires_at\\\":4102444800}}\"\n",
            c = calls.display()
        ),
    );
    ok(as_user(
        &t,
        "tok-alice",
        &["auth", "install", &rot.to_string_lossy()],
    ));
    let out = cmd(&a, &["sync"])
        .env("PAIL_EXTENSIONS_DIR", &ext)
        .env("PAIL_CREDENTIAL_PROVIDER", "rot")
        .env("XDG_CACHE_HOME", t.join("cache-rot"))
        .output()
        .unwrap();
    assert!(ok(out).contains("main @"));
    assert_eq!(
        std::fs::read_to_string(&calls).unwrap().lines().count(),
        2,
        "asked once more after the 401"
    );
}

/// Concurrent writers through the CLI, each in its own working copy, committing in a loop on
/// one branch: every commit any of them reported is on main (none lost to a swap from a
/// remembered head, none landed twice), whether it landed directly or in a combined batch.
#[test]
fn concurrent_cli_writers_lose_nothing() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    let (writers, per) = (8usize, 10usize);
    for w in 0..writers {
        pail(&t, &["clone", &store, &format!("w{w}")]);
    }
    let handles: Vec<_> = (0..writers)
        .map(|w| {
            let dir = t.join(format!("w{w}"));
            std::thread::spawn(move || {
                for i in 0..per {
                    write(&dir.join(format!("w{w}/f{i}.txt")), &format!("{w}-{i}"));
                    pail(&dir, &["add", "-A"]);
                    pail(&dir, &["commit", "-m", &format!("w{w} c{i}")]);
                }
            })
        })
        .collect();
    for h in handles {
        h.join().unwrap();
    }
    pail(&t, &["clone", &store, "check"]);
    let log = pail(&t.join("check"), &["log", "--format=%s"]);
    let subjects: Vec<&str> = log.lines().collect();
    for w in 0..writers {
        for i in 0..per {
            let want = format!("w{w} c{i}");
            assert_eq!(
                subjects.iter().filter(|s| **s == want).count(),
                1,
                "{want} must be on main exactly once"
            );
        }
    }
    let files = pail(&t.join("check"), &["ls", "-r"]);
    assert_eq!(
        files.lines().filter(|l| l.contains("/f")).count(),
        writers * per
    );
}

/// `put --expect PATH=ID` is a compare-and-swap on one path: it commits only if the path is as
/// the caller read it (exit 4 otherwise), and a change to other paths in between does not
/// matter.
#[test]
fn put_expect_is_a_cas() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    let put = |path: &str, body: &str, extra: &[&str]| {
        let src = t.join("src.json");
        write(&src, body);
        let mut args = vec![
            "--store".to_string(),
            store.clone(),
            "put".into(),
            "_meta".into(),
            "-m".into(),
            "m".into(),
            "--file".into(),
            format!("{path}={}", src.display()),
        ];
        args.extend(extra.iter().map(|s| s.to_string()));
        let args: Vec<&str> = args.iter().map(|s| s.as_str()).collect();
        cmd(&t, &args).output().unwrap().status.code()
    };
    let id_of = |path: &str| {
        let out = cmd(&t, &["--store", &store, "cat-file", "--batch-check"])
            .stdin(std::process::Stdio::piped())
            .stdout(std::process::Stdio::piped())
            .spawn()
            .unwrap();
        use std::io::Write;
        out.stdin
            .as_ref()
            .unwrap()
            .write_all(format!("_meta:{path}\n").as_bytes())
            .unwrap();
        let o = out.wait_with_output().unwrap();
        String::from_utf8_lossy(&o.stdout)
            .split_whitespace()
            .next()
            .unwrap()
            .to_string()
    };
    assert_eq!(
        put("prs/1.json", "v1", &["--expect", "prs/1.json=absent"]),
        Some(0)
    );
    assert_eq!(
        put("prs/1.json", "x", &["--expect", "prs/1.json=absent"]),
        Some(4)
    );
    let v1 = id_of("prs/1.json");
    // Another path changes: not a conflict.
    assert_eq!(put("prs/2.json", "other", &["--if-absent"]), Some(0));
    assert_eq!(
        put(
            "prs/1.json",
            "v2",
            &["--expect", &format!("prs/1.json={v1}")]
        ),
        Some(0)
    );
    // v1 is stale now.
    assert_eq!(
        put(
            "prs/1.json",
            "v3",
            &["--expect", &format!("prs/1.json={v1}")]
        ),
        Some(4)
    );
    assert_eq!(
        pail(&t, &["--store", &store, "cat", "_meta:prs/1.json"]),
        "v2"
    );
    // An expectation about a path the put does not write is a usage error.
    assert_eq!(
        put("prs/1.json", "v4", &["--expect", "prs/9.json=absent"]),
        Some(1)
    );
}

/// `land --stack --expect-tip C` lands only if the branch is at C (exit 4 if it moved).
#[test]
fn land_expect_tip() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "w"]);
    let w = t.join("w");
    write(&w.join("a"), "1");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "base"]);
    pail(&w, &["switch", "-c", "feat"]);
    write(&w.join("a"), "2");
    pail(&w, &["commit", "-am", "first"]);
    let judged = pail(&w, &["rev-parse", "feat"]).trim().to_string();
    write(&w.join("b"), "3");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "second"]);
    let err = pail_fails(&w, &["land", "feat", "--stack", "--expect-tip", &judged]);
    assert!(err.contains("not the expected"), "{err}");
    let code = cmd(&w, &["land", "feat", "--stack", "--expect-tip", &judged])
        .output()
        .unwrap()
        .status
        .code();
    assert_eq!(code, Some(4));
    assert!(!pail(&w, &["log", "--format=%s", "main"]).contains("first"));
    let tip = pail(&w, &["rev-parse", "feat"]).trim().to_string();
    pail(&w, &["land", "feat", "--stack", "--expect-tip", &tip]);
    assert!(pail(&w, &["log", "--format=%s", "main"]).contains("second"));
}

/// `pail put` commits to a branch without a working copy (creating it), `--if-absent` claims
/// a path once (exit 4 after), and `pail events` reports each ref change once.
#[test]
fn put_and_events() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    let mut events = cmd(
        &t,
        &[
            "--store",
            &store,
            "events",
            "--interval-ms",
            "100",
            "--branch",
            "_*",
        ],
    )
    .stdout(std::process::Stdio::piped())
    .spawn()
    .unwrap();
    std::thread::sleep(std::time::Duration::from_millis(400));
    write(&t.join("rec.json"), "{\"id\":1}");
    let src = format!("prs/1.json={}", t.join("rec.json").display());
    pail(
        &t,
        &[
            "--store",
            &store,
            "put",
            "_meta",
            "-m",
            "open",
            "--file",
            &src,
            "--if-absent",
        ],
    );
    let again = cmd(
        &t,
        &[
            "--store",
            &store,
            "put",
            "_meta",
            "-m",
            "again",
            "--file",
            &src,
            "--if-absent",
        ],
    )
    .output()
    .unwrap();
    assert_eq!(again.status.code(), Some(4));
    assert_eq!(
        pail(&t, &["--store", &store, "cat", "_meta:prs/1.json"]),
        "{\"id\":1}"
    );
    pail(
        &t,
        &[
            "--store",
            &store,
            "put",
            "_meta",
            "-m",
            "close",
            "--delete",
            "prs/1.json",
        ],
    );
    // main changes too, but only _* branches were asked for.
    pail(
        &t,
        &[
            "--store",
            &store,
            "put",
            "main",
            "-m",
            "x",
            "--file",
            &format!("x.txt={}", t.join("rec.json").display()),
        ],
    );
    std::thread::sleep(std::time::Duration::from_millis(600));
    events.kill().unwrap();
    let out = String::from_utf8(events.wait_with_output().unwrap().stdout).unwrap();
    let lines: Vec<serde_json::Value> = out
        .lines()
        .map(|l| serde_json::from_str(l).unwrap())
        .collect();
    assert!(
        !lines.is_empty() && lines.iter().all(|e| e["branch"] == "_meta"),
        "{out}"
    );
    let commits: std::collections::BTreeSet<String> =
        lines.iter().map(|e| e["commit"].to_string()).collect();
    assert_eq!(commits.len(), lines.len(), "no duplicate events: {out}");
}

/// The PR and CI extensions (Python, using only pail commands and conventions): CI builds
/// commits from ref events and records checks on _meta; a PR merges only with an approval
/// and its required checks passing, by landing its stack.
#[test]
fn pr_and_ci_extensions() {
    if Command::new("python3").arg("--version").output().is_err() {
        eprintln!("python3 not found; skipping");
        return;
    }
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    let ext = Path::new(env!("CARGO_MANIFEST_DIR")).join("extensions");
    let run = |dir: &Path, prog: &str, args: &[&str], author: &str| {
        let out = Command::new(ext.join(prog))
            .args(args)
            .current_dir(dir)
            .env("PAIL_BIN", env!("CARGO_BIN_EXE_pail"))
            .env("PAIL_STORE", &store)
            .env("PAIL_AUTHOR", author)
            .env("PAIL_CONFIG_GLOBAL", global_config())
            .output()
            .unwrap();
        (
            out.status.success(),
            format!(
                "{}{}",
                String::from_utf8_lossy(&out.stdout),
                String::from_utf8_lossy(&out.stderr)
            ),
        )
    };
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "w"]);
    let w = t.join("w");
    write(
        &w.join("pail.ci.json"),
        r#"{"checks":{"test":"grep -q hello hello.txt"},"required":["test"]}"#,
    );
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "ci config"]);
    let mut ci = Command::new(ext.join("pail-ci"))
        .args(["run", "--branch", "pr/*"])
        .env("XDG_STATE_HOME", t.join("state"))
        .env("PAIL_BIN", env!("CARGO_BIN_EXE_pail"))
        .env("PAIL_STORE", &store)
        .env("PAIL_AUTHOR", "CI <ci@x>")
        .env("PAIL_CONFIG_GLOBAL", global_config())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap();
    pail(&w, &["switch", "-c", "pr/hello"]);
    write(&w.join("hello.txt"), "hello");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "say hello"]);
    let (ok, out) = run(
        &w,
        "pail-pr",
        &["open", "pr/hello", "--title", "Say hello"],
        "Alice <a@x>",
    );
    assert!(ok, "{out}");
    // CI records the check from the ref event.
    let mut status = String::new();
    for _ in 0..100 {
        status = run(&w, "pail-ci", &["status", "pr/hello"], "Alice <a@x>").1;
        if status.contains("success") {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(200));
    }
    let _ = ci.kill();
    assert!(
        status.contains("test") && status.contains("success"),
        "{status}"
    );
    // No approval yet: refused. Self-approval does not count.
    run(&w, "pail-pr", &["review", "1", "--approve"], "Alice <a@x>");
    let (ok, out) = run(&w, "pail-pr", &["merge", "1"], "Alice <a@x>");
    assert!(!ok && out.contains("0 of 1 approvals"), "{out}");
    let (ok, out) = run(
        &w,
        "pail-pr",
        &["review", "1", "--approve", "-m", "lgtm"],
        "Bob <b@x>",
    );
    assert!(ok, "{out}");
    let (ok, out) = run(&w, "pail-pr", &["merge", "1"], "Alice <a@x>");
    assert!(ok, "{out}");
    assert_eq!(
        pail(&t, &["--store", &store, "cat", "main:hello.txt"]),
        "hello"
    );
    let (_, show) = run(&w, "pail-pr", &["show", "1"], "Alice <a@x>");
    assert!(show.contains("[merged]") && show.contains("Bob"), "{show}");
}

/// Branch policy enforced by `pail serve`: the auth command names the caller and its groups,
/// the repository's `_policy` branch says who may write what, and every request is checked.
#[test]
fn proxy_enforces_branch_policy() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let bucket = format!("file://{}", t.join("bucket").display());
    // Seed the repository and its policy directly in the bucket (as its owner would).
    let direct = format!("{bucket}/app");
    pail(&t, &["init", &direct]);
    write(
        &t.join("policy.json"),
        r#"{"version":1,"admins":["role:admin"],"branches":{"main":{"writers":["lander"],"approvals":1,"required_checks":["test"]},"_policy":{"writers":["role:admin"]},"*":{"writers":["*"]}}}"#,
    );
    pail(
        &t,
        &[
            "--store",
            &direct,
            "policy",
            "set",
            &t.join("policy.json").to_string_lossy(),
        ],
    );
    let check = cmd(
        &t,
        &[
            "--store",
            &direct,
            "policy",
            "check",
            "--as",
            "user:alice",
            "write",
            "main",
        ],
    )
    .output()
    .unwrap();
    assert_eq!(check.status.code(), Some(1));
    assert!(String::from_utf8_lossy(&check.stdout).contains("main is protected"));
    // A draft key is checked as the draft's branch, not read as a branch name.
    let check = cmd(
        &t,
        &[
            "--store",
            &direct,
            "policy",
            "check",
            "--as",
            "user:alice",
            "write",
            "drafts/main/ws-1",
        ],
    )
    .output()
    .unwrap();
    assert_eq!(check.status.code(), Some(1));
    assert!(
        String::from_utf8_lossy(&check.stdout).contains("main is protected"),
        "{}",
        String::from_utf8_lossy(&check.stdout)
    );
    let req = pail(&t, &["--store", &direct, "policy", "requirements", "main"]);
    assert!(
        req.contains("\"approvals\": 1") && req.contains("\"test\""),
        "{req}"
    );
    // Tokens name callers: tok-alice is alice; tok-lander is the lander.
    let auth = t.join("auth.sh");
    write(
        &auth,
        "#!/bin/sh\ncase \"$PAIL_AUTH_TOKEN\" in\n  tok-alice) echo user:alice; echo group:eng;;\n  tok-lander) echo lander;;\n  *) exit 1;;\nesac\n",
    );
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&auth, std::fs::Permissions::from_mode(0o755)).unwrap();
    let _server = Child(
        cmd(
            &t,
            &[
                "serve",
                "--store",
                &bucket,
                "--addr",
                &format!("127.0.0.1:{port}"),
                "--auth-command",
                &auth.to_string_lossy(),
            ],
        )
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap(),
    );
    for _ in 0..100 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    let store = format!("http://127.0.0.1:{port}/app");
    let as_who = |dir: &Path, token: &str, args: &[&str]| {
        cmd(dir, args)
            .env("PAIL_CREDENTIAL_HELPER", format!("echo {token} #"))
            .env("XDG_CACHE_HOME", t.join(format!("cache-{token}")))
            .output()
            .unwrap()
    };
    let ok = |o: std::process::Output| {
        assert!(o.status.success(), "{}", String::from_utf8_lossy(&o.stderr));
    };
    ok(as_who(&t, "tok-alice", &["clone", &store, "a"]));
    let a = t.join("a");
    write(&a.join("x.txt"), "x");
    ok(as_who(&a, "tok-alice", &["add", "-A"]));
    let denied = as_who(&a, "tok-alice", &["commit", "-m", "to main"]);
    assert!(!denied.status.success());
    let err = String::from_utf8_lossy(&denied.stderr);
    assert!(
        err.contains("permission denied") && err.contains("protected"),
        "{err}"
    );
    // Moving the change to a PR branch keeps it (the branch is at the same commit).
    ok(as_who(&a, "tok-alice", &["switch", "-c", "pr/x"]));
    ok(as_who(&a, "tok-alice", &["commit", "-m", "on a pr branch"]));
    // Alice cannot rewrite the policy; the lander can land.
    let open = t.join("open.json");
    write(&open, r#"{"version":1,"branches":{"*":{"writers":["*"]}}}"#);
    assert!(
        !as_who(
            &t,
            "tok-alice",
            &["--store", &store, "policy", "set", &open.to_string_lossy()]
        )
        .status
        .success()
    );
    ok(as_who(
        &t,
        "tok-lander",
        &[
            "--store", &store, "land", "pr/x", "--stack", "--onto", "main",
        ],
    ));
    assert_eq!(pail(&t, &["--store", &direct, "cat", "main:x.txt"]), "x");
}

/// A fake GitHub REST API for `pail auth install`: routes → (status, body). Serves until
/// the test ends; returns its base URL and a log of the paths asked for.
fn fake_github(
    routes: std::sync::Arc<std::sync::Mutex<std::collections::HashMap<String, (u16, Vec<u8>)>>>,
) -> (String, std::sync::Arc<std::sync::Mutex<Vec<String>>>) {
    let server = tiny_http::Server::http("127.0.0.1:0").unwrap();
    let base = format!("http://{}", server.server_addr().to_ip().unwrap());
    let log = std::sync::Arc::new(std::sync::Mutex::new(vec![]));
    let l = log.clone();
    std::thread::spawn(move || {
        for req in server.incoming_requests() {
            let url = req.url().to_string();
            let auth = req.headers().iter().any(|h| h.field.equiv("Authorization"));
            l.lock()
                .unwrap()
                .push(format!("{url}{}", if auth { " (auth)" } else { "" }));
            let (code, body) = routes
                .lock()
                .unwrap()
                .get(&url)
                .cloned()
                .unwrap_or((404, br#"{"message":"Not Found"}"#.to_vec()));
            let _ = req.respond(tiny_http::Response::from_data(body).with_status_code(code));
        }
    });
    (base, log)
}

/// Providers live in their own repositories, like gh extensions: `pail auth install <name>`
/// reads ArchAstro/pail-credential-<name>'s manifest at its latest release and installs the
/// script it names; owner/repo@ref pins; binaries come from release assets; upgrade moves
/// unpinned installs to the newest release.
#[test]
fn auth_install_from_github() {
    use std::collections::HashMap;
    let tmp = tempfile::tempdir().unwrap();
    let t = tmp.path();
    let routes = std::sync::Arc::new(std::sync::Mutex::new(HashMap::new()));
    let (api, log) = fake_github(routes.clone());
    let script = |v: &str| {
        format!("#!/bin/sh\n[ \"$1\" = describe ] && echo 'demo {v}' && exit 0\necho tok-{v}\n")
            .into_bytes()
    };
    let set = |rs: &[(&str, u16, Vec<u8>)]| {
        let mut r = routes.lock().unwrap();
        for (k, c, b) in rs {
            r.insert(k.to_string(), (*c, b.clone()));
        }
    };
    let repo = "/repos/ArchAstro/pail-credential-demo";
    let manifest = br#"{"name":"demo","protocol":"pail-credential/1","description":"demo","script":"bin/demo.sh"}"#.to_vec();
    set(&[
        (repo, 200, br#"{"default_branch":"main"}"#.to_vec()),
        (
            &format!("{repo}/releases/latest"),
            200,
            br#"{"tag_name":"v1","assets":[]}"#.to_vec(),
        ),
        (&format!("{repo}/commits/v1"), 200, b"c1".to_vec()),
        (
            &format!("{repo}/contents/pail-extension.json?ref=c1"),
            200,
            manifest.clone(),
        ),
        (
            &format!("{repo}/contents/bin/demo.sh?ref=c1"),
            200,
            script("v1"),
        ),
    ]);
    let run = |args: &[&str]| {
        let o = cmd(t, args)
            .env("PAIL_GITHUB_API", &api)
            .env("PAIL_EXTENSIONS_DIR", t.join("ext"))
            .env("GH_TOKEN", "gh-test")
            .output()
            .unwrap();
        (
            o.status.success(),
            format!(
                "{}{}",
                String::from_utf8_lossy(&o.stdout),
                String::from_utf8_lossy(&o.stderr)
            ),
        )
    };
    let (ok, out) = run(&["auth", "install", "demo"]);
    assert!(ok, "{out}");
    assert!(
        out.contains(
            "installed demo from ArchAstro/pail-credential-demo@v1 (c1, script bin/demo.sh)"
        ),
        "{out}"
    );
    let exe = t.join("ext/pail-credential-demo/pail-credential-demo");
    assert_eq!(
        String::from_utf8(std::process::Command::new(&exe).output().unwrap().stdout).unwrap(),
        "tok-v1\n"
    );
    let m: serde_json::Value = serde_json::from_slice(
        &std::fs::read(t.join("ext/pail-credential-demo/manifest.json")).unwrap(),
    )
    .unwrap();
    assert_eq!(
        (m["commit"].as_str(), m["pinned"].as_bool()),
        (Some("c1"), Some(false))
    );
    assert!(
        log.lock().unwrap().iter().all(|l| l.ends_with("(auth)")),
        "GH_TOKEN is sent"
    );
    let (_, list) = run(&["auth", "list"]);
    assert!(
        list.contains("demo v1") && list.contains("ArchAstro/pail-credential-demo@v1"),
        "{list}"
    );
    // Already installed: refuse without --force.
    assert!(!run(&["auth", "install", "demo"]).0);

    // A new release: upgrade moves to it.
    set(&[
        (
            &format!("{repo}/releases/latest"),
            200,
            br#"{"tag_name":"v2","assets":[]}"#.to_vec(),
        ),
        (&format!("{repo}/commits/v2"), 200, b"c2".to_vec()),
        (
            &format!("{repo}/contents/pail-extension.json?ref=c2"),
            200,
            manifest.clone(),
        ),
        (
            &format!("{repo}/contents/bin/demo.sh?ref=c2"),
            200,
            script("v2"),
        ),
    ]);
    let (ok, out) = run(&["auth", "upgrade", "--all"]);
    assert!(ok && out.contains("demo             v1 -> v2"), "{out}");
    assert_eq!(
        String::from_utf8(std::process::Command::new(&exe).output().unwrap().stdout).unwrap(),
        "tok-v2\n"
    );
    assert!(run(&["auth", "upgrade", "demo"]).1.contains("up to date"));

    // Pinned to a tag: upgrade leaves it there.
    set(&[(
        &format!("{repo}/releases/tags/v1"),
        200,
        br#"{"tag_name":"v1","assets":[]}"#.to_vec(),
    )]);
    assert!(
        run(&[
            "auth",
            "install",
            "ArchAstro/pail-credential-demo@v1",
            "--force"
        ])
        .0
    );
    assert!(run(&["auth", "upgrade", "demo"]).1.contains("up to date"));
    assert_eq!(
        String::from_utf8(std::process::Command::new(&exe).output().unwrap().stdout).unwrap(),
        "tok-v1\n"
    );

    // A binary provider: no script, a release asset for this platform.
    let bin = "/repos/acme/pail-credential-sso";
    let os = if cfg!(target_os = "macos") {
        "darwin"
    } else {
        "linux"
    };
    let arch = if cfg!(target_arch = "aarch64") {
        "arm64"
    } else {
        "amd64"
    };
    let asset = format!("pail-credential-sso-{os}-{arch}");
    set(&[
        (bin, 200, br#"{"default_branch":"main"}"#.to_vec()),
        (
            &format!("{bin}/releases/latest"),
            200,
            format!(
                r#"{{"tag_name":"v3","assets":[{{"name":"{asset}","url":"{api}/assets/9"}}]}}"#
            )
            .into_bytes(),
        ),
        (&format!("{bin}/commits/v3"), 200, b"c3".to_vec()),
        ("/assets/9", 200, script("sso")),
    ]);
    let (ok, out) = run(&["auth", "install", "acme/pail-credential-sso"]);
    assert!(ok && out.contains(&format!("binary {asset}")), "{out}");
    // Wrong repository name, missing repository.
    assert!(
        run(&["auth", "install", "acme/sso"])
            .1
            .contains("pail-credential-<name>")
    );
    assert!(
        run(&["auth", "install", "nobody/pail-credential-x"])
            .1
            .contains("repository not found")
    );
    let (ok, out) = run(&["auth", "remove", "sso"]);
    assert!(ok && !t.join("ext/pail-credential-sso").exists(), "{out}");
}

/// Anonymous reads over https:// (public repositories): with no credential provider the client
/// sends no Authorization header; a store that needs sign-in gets a one-line hint, and a missing
/// (or private) repository says so.
#[test]
fn anonymous_https_store() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let _server = Child(
        cmd(
            &t,
            &[
                "serve",
                "--store",
                &format!("file://{}", t.join("bucket").display()),
                "--addr",
                &format!("127.0.0.1:{port}"),
                "--allow-anonymous",
            ],
        )
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap(),
    );
    for _ in 0..100 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    let store = format!("http://127.0.0.1:{port}/acme/app");
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "a"]);
    let a = t.join("a");
    write(&a.join("f.txt"), "hi");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "first"]);

    // A fresh anonymous clone and log work with no provider configured.
    pail(&t, &["clone", &store, "b"]);
    assert_eq!(std::fs::read_to_string(t.join("b/f.txt")).unwrap(), "hi");
    assert!(pail(&t.join("b"), &["log"]).contains("first"));

    // A repository that is not there (or is private: servers answer 404 on purpose).
    let err = pail_fails(
        &t,
        &["clone", &format!("http://127.0.0.1:{port}/acme/nope"), "c"],
    );
    assert!(
        err.contains("doesn't exist, or you don't have access"),
        "{err}"
    );
    assert!(!t.join("c").exists());

    // A store that wants sign-in: no Authorization sent, one-line hint.
    let server = tiny_http::Server::http("127.0.0.1:0").unwrap();
    let base = format!("http://{}", server.server_addr().to_ip().unwrap());
    let sent_auth = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
    let flag = sent_auth.clone();
    std::thread::spawn(move || {
        for req in server.incoming_requests() {
            if req.headers().iter().any(|h| h.field.equiv("Authorization")) {
                flag.store(true, std::sync::atomic::Ordering::SeqCst);
            }
            let _ = req.respond(tiny_http::Response::from_string("no").with_status_code(401));
        }
    });
    let err = pail_fails(&t, &["clone", &format!("{base}/acme/app"), "d"]);
    assert!(
        err.starts_with("error: ")
            && err.contains("needs sign-in (401)")
            && err.contains("pail auth install <provider>")
            && err.trim().lines().count() == 1,
        "{err}"
    );
    assert!(!sent_auth.load(std::sync::atomic::Ordering::SeqCst));
}

/// `pail rebase`: -i through a scripted sequence editor, --autosquash, a plan file, --undo;
/// a stale working copy is told its branch was rewritten; conflicts publish nothing (exit 4);
/// the default branch is refused; the hooks see `rebase`.
#[test]
fn rebase_rewrites_history_and_working_copies_follow() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "a"]);
    let a = t.join("a");
    write(&a.join("base.txt"), "base");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "base"]);
    pail(&a, &["switch", "-c", "feat"]);
    for (f, msg) in [("one", "one"), ("two", "two"), ("one", "fixup! one")] {
        write(&a.join(f), msg);
        pail(&a, &["add", "-A"]);
        pail(&a, &["commit", "-m", msg]);
    }
    pail(&t, &["clone", &store, "stale", "-b", "feat"]);
    let stale = t.join("stale");

    // The default branch is everyone's: refused without --rewrite-default.
    let err = pail_fails(&a, &["rebase", "-b", "main", "HEAD~1"]);
    assert!(err.contains("default branch"), "{err}");

    // --autosquash, dry run first: nothing moves.
    let tip = pail(&a, &["rev-parse", "feat"]);
    let out = pail(&a, &["rebase", "--autosquash", "--dry-run"]);
    assert!(out.contains("dry run") && out.contains("epoch 1"), "{out}");
    assert_eq!(pail(&a, &["rev-parse", "feat"]), tip);
    let out = pail(&a, &["rebase", "--autosquash"]);
    assert!(out.contains("epoch 1"), "{out}");
    let log = pail(&a, &["log", "--format=%s"]);
    assert_eq!(log, "two\none\nbase\nInitial empty commit\n");
    assert_eq!(
        std::fs::read_to_string(a.join("one")).unwrap(),
        "fixup! one"
    );

    // A stale working copy commits on top: replayed, and told.
    write(&stale.join("s.txt"), "s");
    pail(&stale, &["add", "-A"]);
    let out = pail(&stale, &["commit", "-m", "stale"]);
    assert!(out.contains("note: feat was rewritten"), "{out}");
    pail(&a, &["sync"]);

    // -i: reword through the todo text, reorder, drop.
    let editor = "sed -i.bak -e 's/^pick \\([0-9a-f]*\\) one$/reword \\1 ONE/' -e '/ two$/d'";
    let out = cmd(&a, &["rebase", "-i", "main"])
        .env("PAIL_SEQUENCE_EDITOR", editor)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let log = pail(&a, &["log", "--format=%s"]);
    assert_eq!(log, "stale\nONE\nbase\nInitial empty commit\n");
    assert!(!a.join("two").exists(), "the working copy followed");

    // --undo puts it back, and is itself a rewrite.
    let out = pail(&a, &["rebase", "--undo"]);
    assert!(out.contains("epoch 3"), "{out}");
    let log = pail(&a, &["log", "--format=%s"]);
    assert_eq!(log, "stale\ntwo\none\nbase\nInitial empty commit\n");

    // A plan file: swap two commits that edit the same file → conflict, nothing published.
    for v in ["1", "2"] {
        write(&a.join("one"), v);
        pail(&a, &["commit", "-a", "-m", &format!("one={v}")]);
    }
    let plan = pail(&a, &["rebase", "--print-plan"]);
    let mut p: serde_json::Value = serde_json::from_str(&plan).unwrap();
    let steps = p["steps"].as_array_mut().unwrap();
    let n = steps.len();
    steps.swap(n - 1, n - 2);
    let file = t.join("plan.json");
    std::fs::write(&file, p.to_string()).unwrap();
    let before = pail(&a, &["rev-parse", "feat"]);
    let out = cmd(&a, &["rebase", "--plan", file.to_str().unwrap()])
        .output()
        .unwrap();
    assert_eq!(out.status.code(), Some(4));
    let err = String::from_utf8_lossy(&out.stderr);
    assert!(err.contains("one=") && err.contains("one"), "{err}");
    assert_eq!(pail(&a, &["rev-parse", "feat"]), before);

    // The same plan with a squash instead: --json reports the map; hooks see `rebase`.
    let hooks = t.join("hooks");
    std::fs::create_dir_all(&hooks).unwrap();
    hook(&hooks, "pre-publish", "echo \"pre $@\" >> \"$HOOKLOG\"");
    hook(
        &hooks,
        "post-rewrite",
        "echo \"post $@\" >> \"$HOOKLOG\"; cat >> \"$HOOKLOG\"",
    );
    pail(&a, &["config", "core.hooksPath", hooks.to_str().unwrap()]);
    let mut p: serde_json::Value = serde_json::from_str(&plan).unwrap();
    let last = p["steps"].as_array().unwrap().len() - 1;
    let id = p["steps"][last]["pick"].clone();
    p["steps"][last] = serde_json::json!({"squash": id});
    std::fs::write(&file, p.to_string()).unwrap();
    let log_file = t.join("hook.log");
    let out = cmd(&a, &["rebase", "--plan", file.to_str().unwrap(), "--json"])
        .env("HOOKLOG", &log_file)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let first = String::from_utf8_lossy(&out.stdout);
    let v: serde_json::Value = serde_json::from_str(first.lines().next().unwrap()).unwrap();
    assert_eq!(v["epoch"], 4);
    assert_eq!(v["map"].as_object().unwrap().len(), 2);
    let hooklog = std::fs::read_to_string(&log_file).unwrap();
    assert!(
        hooklog.contains("pre feat rebase") && hooklog.contains("post rebase"),
        "{hooklog}"
    );
    let msg = pail(&a, &["log", "-1", "--format=%B"]);
    assert!(msg.contains("one=1") && msg.contains("one=2"), "{msg}");
}

/// `pail maintenance repack`: same files, same Git tree ids; a working copy at the old tip
/// syncs over it without touching a path.
#[test]
fn repack_changes_layout_not_content() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "alice"]);
    pail(&t, &["clone", &store, "bob"]);
    let (a, b) = (t.join("alice"), t.join("bob"));
    // A commit per file, each over the 64-byte inline limit: a pack per commit.
    for i in 0..6 {
        write(
            &a.join(format!("src/f{i}.txt")),
            &format!("file {i} {}\n", "x".repeat(200)),
        );
        pail(&a, &["add", "-A"]);
        pail(&a, &["commit", "-m", &format!("add {i}")]);
    }
    pail(&b, &["sync"]);
    let tree = pail(&a, &["rev-parse", "HEAD^{tree}"]);

    let dry = pail(&a, &["maintenance", "repack", "--dry-run"]);
    assert!(dry.contains("would move: 6 files"), "{dry}");
    assert!(dry.contains("6 -> 1"), "{dry}");
    assert_eq!(
        pail(&a, &["rev-parse", "HEAD"]),
        pail(&b, &["rev-parse", "HEAD"])
    );

    let out = pail(&a, &["maintenance", "repack"]);
    assert!(
        out.contains("moved: 6 files") && out.contains("committed"),
        "{out}"
    );
    // Alice's HEAD is her own commit until she syncs; so is bob's.
    assert!(pail(&a, &["sync"]).contains("(0 path(s) updated)"));
    assert!(pail(&b, &["sync"]).contains("(0 path(s) updated)"));
    assert_eq!(pail(&a, &["rev-parse", "HEAD^{tree}"]), tree);
    assert_eq!(pail(&b, &["rev-parse", "HEAD^{tree}"]), tree);
    assert_eq!(
        pail(&b, &["cat", "src/f3.txt"]),
        format!("file 3 {}\n", "x".repeat(200))
    );
    assert!(pail(&a, &["maintenance", "repack"]).contains("nothing to move"));

    // History hides the repack, unless asked.
    let log = pail(&a, &["log", "--oneline"]);
    assert!(!log.contains("repack") && log.lines().count() == 7, "{log}");
    assert!(pail(&a, &["log", "--oneline", "-1"]).contains("add 5"));
    let log = pail(&a, &["log", "--oneline", "--maintenance"]);
    assert!(
        log.lines()
            .next()
            .unwrap()
            .contains("pail maintenance: repack"),
        "{log}"
    );
    assert_eq!(log.lines().count(), 8, "{log}");

    let help = pail(&a, &["help", "maintenance", "repack"]);
    assert!(
        help.contains("--dry-run") && help.contains("--full"),
        "{help}"
    );
}

/// A clone whose tip is spread over many small packs says so, once; `status` repeats it at
/// most daily; `maintenance.warnSmallPacks` sets or silences it.
#[test]
fn small_packs_are_warned_about_once() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "alice"]);
    let a = t.join("alice");
    for i in 0..5 {
        write(
            &a.join(format!("f{i}.txt")),
            &format!("file {i} {}\n", "x".repeat(200)),
        );
        pail(&a, &["add", "-A"]);
        pail(&a, &["commit", "-m", &format!("add {i}")]);
    }
    let global = t.join("gconfig");
    std::fs::write(&global, "[maintenance]\n\twarnSmallPacks = 3\n").unwrap();
    let with = |dir: &Path, args: &[&str]| {
        let out = cmd(dir, args)
            .env("PAIL_CONFIG_GLOBAL", &global)
            .output()
            .unwrap();
        assert!(out.status.success(), "{args:?}");
        String::from_utf8_lossy(&out.stderr).to_string()
    };

    let err = with(&t, &["clone", &store, "carol"]);
    assert!(
        err.contains("warning: 5 of this tip's 5 packs") && err.contains("maintenance repack"),
        "{err}"
    );
    let c = t.join("carol");
    assert!(!with(&c, &["status"]).contains("warning"), "once per day");
    std::fs::remove_file(c.join(".pail/repack-advice")).unwrap();
    assert!(with(&c, &["status"]).contains("warning"));
    // Below the threshold, or switched off, it stays quiet.
    std::fs::write(&global, "[maintenance]\n\twarnSmallPacks = 0\n").unwrap();
    assert!(!with(&t, &["clone", &store, "dave"]).contains("warning"));
    pail(&a, &["maintenance", "repack"]);
    std::fs::write(&global, "[maintenance]\n\twarnSmallPacks = 3\n").unwrap();
    assert!(!with(&t, &["clone", &store, "erin"]).contains("warning"));
}

/// `log --json` and `branch --json`: what a UI needs that Git's output cannot carry.
#[test]
fn json_log_and_branches_for_browsers() {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "alice"]);
    let a = t.join("alice");
    for i in 0..3 {
        write(
            &a.join(format!("f{i}.txt")),
            &format!("file {i} {}\n", "x".repeat(200)),
        );
        pail(&a, &["add", "-A"]);
        pail(&a, &["commit", "-m", &format!("add {i}\n\nbody {i}")]);
    }
    pail(&a, &["maintenance", "repack"]);
    let lines = |args: &[&str]| -> Vec<serde_json::Value> {
        pail(&a, args)
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .collect()
    };
    // Maintenance commits are hidden unless asked for, and carry their meta key.
    let shown = lines(&["--store", &store, "log", "--json"]);
    assert_eq!(shown.len(), 4, "3 commits and the initial empty one");
    assert_eq!(shown[0]["message"], "add 2\n\nbody 2");
    assert_eq!(shown[0]["id"].as_str().unwrap().len(), 64);
    assert_eq!(shown[0]["parent"], shown[1]["id"]);
    assert!(shown[3]["parent"].is_null());
    let all = lines(&["--store", &store, "log", "--json", "--maintenance"]);
    assert_eq!(all.len(), 5);
    assert!(all[0]["meta"].get("pail.maintenance").is_some(), "{all:?}");
    let one = lines(&[
        "--store",
        &store,
        "log",
        "--json",
        "-1",
        "--maintenance",
        shown[1]["id"].as_str().unwrap(),
    ]);
    assert_eq!(one[0]["message"], "add 1\n\nbody 1");

    let out = pail(&a, &["--store", &store, "branch", "--json"]);
    let v: serde_json::Value = serde_json::from_str(&out).unwrap();
    assert_eq!(v["default"], "main");
    assert_eq!(v["branches"][0]["name"], "main");
    assert_eq!(v["branches"][0]["commit"], all[0]["id"]);
}

/// `pail <name>` runs `pail-<name>` from PATH with the store and the pail binary in its
/// environment, forwards its exit code, and lists it in `pail help` and `pail --list`.
#[cfg(unix)]
#[test]
fn plugins_run_from_path() {
    use std::os::unix::fs::PermissionsExt;
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bin = t.join("bin");
    let script = bin.join("pail-hello");
    write(
        &script,
        "#!/bin/sh\necho \"args=$* store=$PAIL_STORE bin=$PAIL_BIN\"\nexit ${HELLO_EXIT:-0}\n",
    );
    std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();
    // Not executable, and a credential provider: neither is a plugin.
    write(&bin.join("pail-plain"), "#!/bin/sh\n");
    write(&bin.join("pail-credential-x"), "#!/bin/sh\n");
    std::fs::set_permissions(
        &bin.join("pail-credential-x"),
        std::fs::Permissions::from_mode(0o755),
    )
    .unwrap();
    let path = format!(
        "{}:{}",
        bin.display(),
        std::env::var("PATH").unwrap_or_default()
    );
    let store = format!("file://{}", t.join("bucket").display());
    let with_path = |args: &[&str]| {
        let mut c = cmd(&t, args);
        c.env("PATH", &path);
        c
    };
    pail(&t, &["init", &store]);

    // Arguments pass through (including flags pail itself would reject); the store is the
    // --store flag's, and PAIL_BIN is this binary.
    let out = with_path(&["--store", &store, "hello", "a", "--flag", "-m", "x y"])
        .output()
        .unwrap();
    assert!(out.status.success());
    let s = String::from_utf8_lossy(&out.stdout);
    assert!(s.contains("args=a --flag -m x y"), "{s}");
    assert!(s.contains(&format!("store={store}")), "{s}");
    assert!(s.contains(env!("CARGO_BIN_EXE_pail")), "{s}");

    // PAIL_STORE from the environment, and the store of the working copy we are in.
    let out = with_path(&["hello"])
        .env("PAIL_STORE", &store)
        .output()
        .unwrap();
    assert!(String::from_utf8_lossy(&out.stdout).contains(&format!("store={store}")));
    pail(&t, &["clone", &store, "w"]);
    let out = with_path(&["hello"])
        .current_dir(t.join("w"))
        .output()
        .unwrap();
    assert!(
        String::from_utf8_lossy(&out.stdout).contains(&format!("store={store}")),
        "{}",
        String::from_utf8_lossy(&out.stdout)
    );

    // The exit code is the plugin's.
    let out = with_path(&["hello"])
        .env("HELLO_EXIT", "7")
        .output()
        .unwrap();
    assert_eq!(out.status.code(), Some(7));

    // Listed, minus non-plugins.
    let help = String::from_utf8_lossy(&with_path(&[]).output().unwrap().stdout).to_string();
    assert!(
        help.contains("Plugins") && help.contains("pail-hello"),
        "{help}"
    );
    assert!(
        !help.contains("pail-plain") && !help.contains("credential-x"),
        "{help}"
    );
    let list =
        String::from_utf8_lossy(&with_path(&["--list"]).output().unwrap().stdout).to_string();
    assert!(
        list.starts_with("hello") && list.contains("pail-hello"),
        "{list}"
    );
    assert!(!list.contains("plain"), "{list}");

    // Built-ins win over a plugin of the same name; unknown names are still errors.
    write(&bin.join("pail-log"), "#!/bin/sh\necho shadowed\n");
    std::fs::set_permissions(
        &bin.join("pail-log"),
        std::fs::Permissions::from_mode(0o755),
    )
    .unwrap();
    let out = with_path(&["--store", &store, "log"]).output().unwrap();
    assert!(!String::from_utf8_lossy(&out.stdout).contains("shadowed"));
    let out = with_path(&["nosuchthing"]).output().unwrap();
    assert!(!out.status.success());
}

/// Line comments and threads in `pail pr`: anchors are checked, a reply takes its parent's
/// line, a push that changes the line marks the thread outdated, and an approval is of the
/// commit it was given on.
#[test]
fn pr_line_comments_and_stale_approvals() {
    if Command::new("python3").arg("--version").output().is_err() {
        eprintln!("python3 not found; skipping");
        return;
    }
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    let ext = Path::new(env!("CARGO_MANIFEST_DIR")).join("extensions");
    let path = format!(
        "{}:{}",
        ext.display(),
        std::env::var("PATH").unwrap_or_default()
    );
    let run = |dir: &Path, args: &[&str], author: &str| {
        let out = cmd(dir, args)
            .env("PATH", &path)
            .env("PAIL_AUTHOR", author)
            .output()
            .unwrap();
        (
            out.status.success(),
            String::from_utf8_lossy(&out.stdout).to_string(),
            String::from_utf8_lossy(&out.stderr).to_string(),
        )
    };
    let ok = |dir: &Path, args: &[&str], author: &str| {
        let (ok, o, e) = run(dir, args, author);
        assert!(ok, "pail {args:?} failed:\n{o}{e}");
        o
    };
    let alice = "Alice <a@x>";
    let bob = "Bob <b@x>";
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "w"]);
    let w = t.join("w");
    write(&w.join("a.txt"), "a\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "base"]);
    pail(&w, &["switch", "-c", "pr/feat"]);
    write(&w.join("b.txt"), "one\ntwo\nthree\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "Add b"]);
    ok(&w, &["pr", "create"], alice);
    let first = pail(&w, &["rev-parse", "pr/feat"]).trim().to_string();

    // Anchors the diff does not have are refused; nothing is written for them.
    for (args, why) in [
        (vec!["--path", "b.txt", "--line", "4"], "no line 4"),
        (vec!["--path", "a.txt", "--line", "1"], "not changed"),
        (
            vec!["--path", "b.txt", "--line", "1", "--side", "old"],
            "no line 1",
        ),
        (
            vec!["--path", "b.txt", "--line", "1", "--commit", "0000"],
            "not one of",
        ),
        (vec!["--reply-to", "0000000000001-Bob"], "no comment"),
    ] {
        let mut a = vec!["pr", "comment", "1", "-m", "x"];
        a.extend(args);
        let (good, _, err) = run(&w, &a, bob);
        assert!(!good && err.contains(why), "{why}: {err}");
    }
    let files = pail(&t, &["--store", &store, "ls", "-r", "_meta:"]);
    assert!(!files.contains("comments/"), "{files}");

    ok(
        &w,
        &[
            "pr", "comment", "1", "-m", "why one?", "--path", "b.txt", "--line", "1",
        ],
        bob,
    );
    ok(
        &w,
        &[
            "pr", "comment", "1", "-m", "why two?", "--path", "b.txt", "--line", "2",
        ],
        bob,
    );
    let view: serde_json::Value =
        serde_json::from_str(&ok(&w, &["pr", "view", "1", "--json"], alice)).unwrap();
    let root = view["comments"][0]["file"].as_str().unwrap().to_string();
    ok(
        &w,
        &["pr", "comment", "1", "-m", "because", "--reply-to", &root],
        alice,
    );
    let view: serde_json::Value =
        serde_json::from_str(&ok(&w, &["pr", "view", "1", "--json"], alice)).unwrap();
    let reply = &view["comments"][2];
    assert_eq!(reply["in_reply_to"], root.as_str());
    assert_eq!(
        (
            reply["path"].clone(),
            reply["line"].clone(),
            reply["commit"].clone()
        ),
        ("b.txt".into(), 1.into(), first.as_str().into())
    );
    assert_eq!(reply["thread"], root.as_str());
    assert!(
        view["comments"]
            .as_array()
            .unwrap()
            .iter()
            .all(|c| c["outdated"] == false)
    );

    // Bob approves the first commit; then a push changes line 1.
    ok(&w, &["pr", "review", "1", "--approve"], bob);
    write(&w.join("b.txt"), "ONE\ntwo\nthree\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "Shout"]);
    let view: serde_json::Value =
        serde_json::from_str(&ok(&w, &["pr", "view", "1", "--json"], alice)).unwrap();
    let outdated: Vec<bool> = view["comments"]
        .as_array()
        .unwrap()
        .iter()
        .map(|c| c["outdated"].as_bool().unwrap())
        .collect();
    assert_eq!(outdated, [true, false, true], "{view}");
    let text = ok(&w, &["pr", "view", "1"], alice);
    assert!(
        text.contains("b.txt:1 (new)  (outdated)") && text.contains("b.txt:2 (new)"),
        "{text}"
    );
    assert_eq!(view["reviews"][0]["stale"], true);

    // The approval was of the first commit: it does not count for the new head.
    let (good, _, err) = run(&w, &["pr", "merge", "1"], alice);
    assert!(
        !good && err.contains("0 of 1 approvals (1 on an older commit)"),
        "{err}"
    );
    ok(&w, &["pr", "review", "1", "--approve"], bob);
    ok(&w, &["pr", "merge", "1"], alice);
    // Merged: no more line comments, replies still fine.
    let (good, _, err) = run(
        &w,
        &[
            "pr", "comment", "1", "-m", "x", "--path", "b.txt", "--line", "1",
        ],
        bob,
    );
    assert!(!good && err.contains("not one of"), "{err}");
    ok(
        &w,
        &["pr", "comment", "1", "-m", "thanks", "--reply-to", &root],
        bob,
    );
}

/// `pail pr` end to end through plugin dispatch: create (title from the commit), draft,
/// comment, review, edit, close/reopen and merge, with the records as documented.
#[cfg(unix)]
#[test]
fn pr_plugin_commands() {
    if Command::new("python3").arg("--version").output().is_err() {
        eprintln!("python3 not found; skipping");
        return;
    }
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let store = format!("file://{}", t.join("bucket").display());
    let ext = Path::new(env!("CARGO_MANIFEST_DIR")).join("extensions");
    let path = format!(
        "{}:{}",
        ext.display(),
        std::env::var("PATH").unwrap_or_default()
    );
    let run = |dir: &Path, args: &[&str], author: &str| {
        let out = cmd(dir, args)
            .env("PATH", &path)
            .env("PAIL_AUTHOR", author)
            .output()
            .unwrap();
        (
            out.status.success(),
            String::from_utf8_lossy(&out.stdout).to_string(),
            String::from_utf8_lossy(&out.stderr).to_string(),
        )
    };
    let ok = |dir: &Path, args: &[&str], author: &str| {
        let (ok, o, e) = run(dir, args, author);
        assert!(ok, "pail {args:?} failed:\n{o}{e}");
        o
    };
    let alice = "Alice <a@x>";
    let bob = "Bob <b@x>";
    pail(&t, &["init", &store]);
    pail(&t, &["clone", &store, "w"]);
    let w = t.join("w");
    write(&w.join("a.txt"), "a\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "base"]);
    pail(&w, &["switch", "-c", "pr/feat"]);

    // Nothing to propose yet.
    let (good, _, err) = run(&w, &["pr", "create"], alice);
    assert!(!good && err.contains("no commits between"), "{err}");

    write(&w.join("b.txt"), "b\n");
    pail(&w, &["add", "-A"]);
    pail(&w, &["commit", "-m", "Add b\n\nBecause b is good."]);
    // Title and body default to the first commit; --draft is kept.
    let rec: serde_json::Value =
        serde_json::from_str(&ok(&w, &["pr", "create", "--draft", "--json"], alice)).unwrap();
    assert_eq!(rec["id"], 1);
    assert_eq!(rec["title"], "Add b");
    assert_eq!(rec["body"], "Because b is good.");
    assert_eq!(
        (rec["draft"].clone(), rec["base"].clone()),
        (true.into(), "main".into())
    );
    // The record is a plain file on _meta.
    let raw = pail(&t, &["--store", &store, "cat", "_meta:prs/1.json"]);
    assert!(raw.contains("\"head\": \"pr/feat\""), "{raw}");
    let (good, _, err) = run(&w, &["pr", "create"], alice);
    assert!(!good && err.contains("already open"), "{err}");

    ok(&w, &["pr", "comment", "1", "-m", "ping"], bob);
    ok(&w, &["pr", "review", "1", "--approve", "-m", "lgtm"], bob);
    let files = pail(&t, &["--store", &store, "ls", "-r", "_meta:prs"]);
    assert!(files.contains("prs/1/reviews/Bob.json"), "{files}");
    assert!(
        files.contains("-Bob.json") && files.contains("prs/1/comments/"),
        "{files}"
    );
    let view: serde_json::Value =
        serde_json::from_str(&ok(&w, &["pr", "view", "1", "--json"], alice)).unwrap();
    assert_eq!(view["comments"][0]["body"], "ping");
    assert_eq!(view["reviews"][0]["verdict"], "approve");

    // A draft does not merge, even with --force; ready, then policy (no CI file: approvals only).
    let (good, _, err) = run(&w, &["pr", "merge", "1", "--force"], alice);
    assert!(!good && err.contains("draft"), "{err}");
    ok(&w, &["pr", "ready", "1"], alice);
    ok(&w, &["pr", "edit", "1", "--title", "Add the b file"], alice);

    // Close, reopen, then merge.
    ok(&w, &["pr", "close", "1", "-m", "wait"], alice);
    assert!(ok(&w, &["pr", "list"], alice).trim().is_empty());
    assert!(ok(&w, &["pr", "list", "-s", "closed"], alice).contains("Add the b file"));
    let (good, _, err) = run(&w, &["pr", "merge", "1"], alice);
    assert!(!good && err.contains("is closed"), "{err}");
    ok(&w, &["pr", "reopen", "1"], alice);
    let diff = ok(&w, &["pr", "diff", "1"], alice);
    assert!(diff.contains("+++ b/b.txt"), "{diff}");
    ok(&w, &["pr", "merge", "1"], alice);
    assert_eq!(pail(&t, &["--store", &store, "cat", "main:b.txt"]), "b\n");
    let rec: serde_json::Value =
        serde_json::from_str(&pail(&t, &["--store", &store, "cat", "_meta:prs/1.json"])).unwrap();
    assert_eq!(rec["state"], "merged");
    assert!(rec["merged_commit"].is_string() && rec["merged_at"].is_number());
    assert!(rec["updated"].is_number() && rec["closed_at"].is_null());

    // checkout switches the working copy to the PR's branch.
    pail(&w, &["switch", "main"]);
    ok(&w, &["pr", "checkout", "1"], alice);
    assert!(pail(&w, &["status"]).contains("pr/feat"));
}

/// A store with two working copies of it, `a` and `b`.
fn pair(t: &Path) -> (String, std::path::PathBuf, std::path::PathBuf) {
    let store = format!("file://{}", t.join("bucket").display());
    pail(t, &["init", &store]);
    pail(t, &["clone", &store, "a"]);
    pail(t, &["clone", &store, "b"]);
    (store, t.join("a"), t.join("b"))
}

fn temp() -> (tempfile::TempDir, std::path::PathBuf) {
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    (tmp, t)
}

fn read(p: &Path) -> String {
    std::fs::read_to_string(p).unwrap_or_else(|e| panic!("{}: {e}", p.display()))
}

#[test]
fn sync_and_switch_never_overwrite_untracked_files() {
    let (_tmp, t) = temp();
    let (_, a, b) = pair(&t);
    write(&a.join("note"), "theirs");
    write(&a.join("build.log"), "theirs");
    write(&a.join("becomes-file"), "theirs");
    write(&a.join("becomes-dir/x"), "theirs");
    write(&a.join("same"), "same");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "add"]);

    write(&b.join(".gitignore"), "*.log\n");
    write(&b.join("same"), "same");
    for (mine, blocker) in [
        ("note", "note"),
        ("build.log", "build.log"), // ignored, still the only copy
        ("becomes-file/deep/mine", "becomes-file/deep/mine"),
        ("becomes-dir", "becomes-dir"),
    ] {
        write(&b.join(mine), "mine");
        let err = pail_fails(&b, &["sync"]);
        assert!(err.contains(blocker), "{err}");
        assert_eq!(read(&b.join(mine)), "mine");
        assert!(!pail(&b, &["ls", "-r"]).contains("note"), "base unmoved");
        let top = b.join(mine.split('/').next().unwrap());
        if top.is_dir() {
            std::fs::remove_dir_all(top).unwrap();
        } else {
            std::fs::remove_file(top).unwrap();
        }
    }
    pail(&b, &["sync"]);
    assert_eq!(read(&b.join("becomes-dir/x")), "theirs");

    // The same for switch.
    pail(&a, &["switch", "-c", "feature"]);
    write(&a.join("only-there"), "theirs");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "feature"]);
    write(&b.join("only-there"), "mine");
    let err = pail_fails(&b, &["switch", "feature"]);
    assert!(err.contains("only-there"), "{err}");
    assert_eq!(read(&b.join("only-there")), "mine");
    assert!(pail(&b, &["status"]).starts_with("on main"));
    std::fs::remove_file(b.join("only-there")).unwrap();
    pail(&b, &["switch", "feature"]);
    assert_eq!(read(&b.join("only-there")), "theirs");
}

/// A sync killed after it wrote some files: the next one finishes the job.
#[test]
fn an_interrupted_sync_is_finished_by_the_next() {
    let (_tmp, t) = temp();
    let (_, a, b) = pair(&t);
    for f in ["edited", "gone"] {
        write(&a.join(f), "1");
    }
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "1"]);
    pail(&b, &["sync"]);
    write(&a.join("edited"), "2");
    write(&a.join("new"), "2");
    std::fs::remove_file(a.join("gone")).unwrap();
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "2"]);
    // What the dead sync had done: everything but moving its base.
    write(&b.join("edited"), "2");
    write(&b.join("new"), "2");
    std::fs::remove_file(b.join("gone")).unwrap();
    pail(&b, &["sync"]);
    assert!(pail(&b, &["status"]).contains("clean"));
}

/// A file that a full disk cut short is not mistaken for the user's own by the next sync.
#[test]
fn a_sync_that_ran_out_of_space_can_be_repeated() {
    let (_tmp, t) = temp();
    let (_, a, b) = pair(&t);
    let big: String = (0..100_000).map(|i| format!("{i}\n")).collect();
    write(&a.join("big"), &big);
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "big"]);
    // A file size limit stands in for the full disk.
    let o = Command::new("sh")
        .args(["-c", "trap '' XFSZ; ulimit -f 200; exec \"$0\" sync"])
        .arg(env!("CARGO_BIN_EXE_pail"))
        .current_dir(&b)
        .env("PAIL_CONFIG_GLOBAL", global_config())
        .output()
        .unwrap();
    assert!(!o.status.success(), "{o:?}");
    assert!(String::from_utf8_lossy(&o.stderr).contains("big"), "{o:?}");
    pail(&b, &["sync"]);
    assert_eq!(read(&b.join("big")), big);
    assert!(pail(&b, &["status"]).contains("clean"));
}

/// A commit replayed onto others' work brings their files in, but not over local edits.
#[test]
fn a_replayed_commit_keeps_unstaged_edits() {
    let (_tmp, t) = temp();
    let (store, a, b) = pair(&t);
    write(&a.join("shared"), "v1");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "v1"]);
    pail(&b, &["sync"]);
    write(&a.join("shared"), "v2");
    write(&a.join("new"), "theirs");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "v2"]);

    write(&b.join("shared"), "my edit");
    write(&b.join("new"), "my file");
    write(&b.join("mine"), "committed");
    pail(&b, &["add", "mine"]);
    let out = pail(&b, &["commit", "-m", "mine"]);
    assert!(out.contains("published") && out.contains("shared"), "{out}");
    assert_eq!(read(&b.join("shared")), "my edit");
    assert_eq!(read(&b.join("new")), "my file");
    assert_eq!(pail(&t, &["--store", &store, "cat", "mine"]), "committed");
    // The edit is still one of v1: committing it must not undo v2 behind its author's back.
    let o = cmd(&b, &["commit", "-a", "-m", "stale"]).output().unwrap();
    assert_eq!(o.status.code(), Some(4));
    assert_eq!(pail(&t, &["--store", &store, "cat", "shared"]), "v2");
    // The way out the hint names.
    std::fs::remove_file(b.join("new")).unwrap();
    pail(&b, &["unstage"]);
    pail(&b, &["restore", "shared"]);
    pail(&b, &["sync"]);
    assert!(pail(&b, &["status"]).contains("clean"));
    assert_eq!(read(&b.join("shared")), "v2");
}

/// The commit was published, then pail died before it noted so: `sync` sorts it out.
#[test]
fn a_commit_that_died_after_publishing_is_picked_up_by_sync() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join("f"), "1");
    pail(&a, &["add", "-A"]);
    let keep = t.join("state");
    std::fs::create_dir(&keep).unwrap();
    for f in ["HEAD.json", "stage.json"] {
        std::fs::copy(a.join(".pail").join(f), keep.join(f)).unwrap();
    }
    pail(&a, &["commit", "-m", "1"]);
    for f in ["HEAD.json", "stage.json"] {
        std::fs::copy(keep.join(f), a.join(".pail").join(f)).unwrap();
    }
    pail(&a, &["sync"]);
    assert!(pail(&a, &["status"]).contains("clean"));
}

/// A directory swapped for a symlink: its tracked files are gone, not whatever the link shows.
#[test]
fn a_symlink_in_a_tracked_path_leads_nowhere() {
    let (_tmp, t) = temp();
    let (store, a, b) = pair(&t);
    write(&a.join("d/x"), "same");
    write(&a.join("keep"), "k");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "d"]);
    pail(&b, &["sync"]);
    write(&t.join("outside/x"), "same");

    // Deleting d/x upstream must not delete outside/x through the link.
    std::fs::remove_dir_all(b.join("d")).unwrap();
    std::os::unix::fs::symlink("../outside", b.join("d")).unwrap();
    std::fs::remove_file(a.join("d/x")).unwrap();
    pail(&a, &["commit", "-a", "-m", "drop d/x"]);
    pail(&b, &["sync"]);
    assert_eq!(read(&t.join("outside/x")), "same");

    // Committing the swap stores the link and no file under it.
    write(&a.join("d/x"), "same");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "d again"]);
    std::fs::remove_dir_all(a.join("d")).unwrap();
    std::os::unix::fs::symlink("../outside", a.join("d")).unwrap();
    write(&t.join("outside/x"), "secret");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "link"]);
    assert_eq!(pail(&t, &["--store", &store, "ls", "-r"]), "d\nkeep\n");
}

/// A tracked file that can't be looked at is not a deleted one.
#[test]
fn an_unreadable_directory_is_not_a_deletion() {
    use std::os::unix::fs::PermissionsExt;
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    write(&a.join("d/x"), "x");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "x"]);
    let mode = |m| std::fs::set_permissions(a.join("d"), PermissionsExt::from_mode(m)).unwrap();
    mode(0o000);
    if std::fs::read_dir(a.join("d")).is_ok() {
        mode(0o755); // running as root: nothing is unreadable
        return;
    }
    let out = cmd(&a, &["add", "-A"]).output().unwrap();
    mode(0o755);
    assert!(!out.status.success());
    assert!(String::from_utf8_lossy(&out.stderr).contains("d/x"));
    assert_eq!(pail(&a, &["diff", "--staged"]), "");
    assert_eq!(pail(&t, &["--store", &store, "ls", "-r"]), "d/x\n");
}

/// Adding only `d/x` after the file `d` became a directory must not publish both.
#[test]
fn a_file_turned_directory_replaces_it_in_the_stage() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    write(&a.join("d"), "file");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "file"]);
    std::fs::remove_file(a.join("d")).unwrap();
    write(&a.join("d/x"), "in a dir");
    pail(&a, &["add", "d/x"]);
    pail(&a, &["commit", "-m", "dir"]);
    assert_eq!(pail(&t, &["--store", &store, "ls", "-r"]), "d/x\n");
    // And back.
    std::fs::remove_dir_all(a.join("d")).unwrap();
    write(&a.join("d"), "file");
    pail(&a, &["add", "d"]);
    pail(&a, &["commit", "-m", "file again"]);
    assert_eq!(pail(&t, &["--store", &store, "ls", "-r"]), "d\n");
    pail(&t, &["clone", &store, "fresh"]);
    assert_eq!(read(&t.join("fresh/d")), "file");
}

/// Commit `files` to main as a hostile writer of the bucket would: object by object, with none
/// of the library's checks.
fn plant(store: &str, files: &[(&str, pail::manifest::Kind, &str)], deletes: &[&str]) {
    use pail::repo::{FileInput, Repo};
    tokio::runtime::Runtime::new().unwrap().block_on(async {
        let repo = Repo::remote(store).unwrap();
        let inputs: Vec<FileInput> = files
            .iter()
            .map(|(p, kind, data)| FileInput {
                path: p.to_string(),
                kind: *kind,
                data: data.as_bytes().to_vec().into(),
            })
            .collect();
        let entries = repo
            .write_files(&inputs, &Default::default())
            .await
            .unwrap();
        let mut delta: pail::repo::Delta = entries
            .into_iter()
            .map(|e| (e.path.clone(), Some(e)))
            .collect();
        delta.extend(deletes.iter().map(|d| (d.to_string(), None)));
        let (head, version) = repo.read_ref_value("main").await.unwrap().unwrap();
        let root = repo.root_of(Some(head.commit)).await.unwrap();
        let tree = repo.apply_delta(root, &delta).await.unwrap();
        for p in &tree.pages {
            let key = pail::objects::page_key(&p.hash);
            repo.store.put_new(&key, p.data.clone()).await.unwrap();
        }
        let who = "Mallory <m@example.com>".to_string();
        let date = "1700000000 +0000".to_string();
        let parent = repo.commit_obj(&head.commit).await.unwrap();
        let (hash, data) = pail::objects::Commit {
            parent: Some(head.commit),
            root: tree.root,
            generation: parent.generation + 1,
            files: tree.files,
            bytes: tree.bytes,
            author: who.clone(),
            author_date: date.clone(),
            committer: who,
            committer_date: date,
            message: "innocent".into(),
            meta: Default::default(),
            changes: None,
        }
        .encode();
        let key = pail::objects::commit_key(&hash);
        repo.store.put_new(&key, data).await.unwrap();
        let next = pail::objects::RefValue {
            commit: hash,
            root: Some(tree.root),
            generation: Some(parent.generation + 1),
            ..head
        };
        let next = serde_json::to_vec(&next).unwrap().into();
        let swap = repo.store.cas("refs/main", next, Some(&version)).await;
        assert!(matches!(swap.unwrap(), pail::store::Cas::Ok(_)));
    });
}

#[test]
fn a_hostile_tree_cannot_leave_the_working_copy() {
    use pail::manifest::Kind::{Exec, File, Symlink};
    let big = "x".repeat(5000); // stored in a pack, so it takes the other checkout path
    let absolute = std::env::temp_dir().join(format!("pail-evil-{}", std::process::id()));
    let absolute = absolute.to_str().unwrap();
    for path in [
        "../evil",
        "d/../../evil",
        absolute,
        ".pail/hooks/post-checkout",
        ".PAIL/config",
        "sub/.pail/HEAD.json",
        ".git/hooks/pre-commit",
    ] {
        for body in ["small", big.as_str()] {
            let (_tmp, t) = temp();
            let (store, a, _) = pair(&t);
            write(&a.join("ok"), "ok");
            pail(&a, &["switch", "-c", "good"]);
            plant(&store, &[(path, Exec, body)], &[]);
            for args in [
                vec!["clone", store.as_str(), "fresh"],
                vec!["clone", store.as_str(), "deep/fresh"],
            ] {
                let err = pail_fails(&t, &args);
                assert!(err.contains("unsafe path"), "{path}: {err}");
            }
            let err = pail_fails(&t.join("b"), &["sync"]);
            assert!(err.contains("unsafe path"), "{path}: {err}");
            let err = pail_fails(&a, &["switch", "main"]);
            assert!(err.contains("unsafe path"), "{path}: {err}");
            let err = pail_fails(&a, &["worktree", "add", "../wt", "--branch", "main"]);
            assert!(err.contains("unsafe path"), "{path}: {err}");
            assert!(!t.join("evil").exists() && !Path::new(absolute).exists());
            assert!(!a.join(".pail/hooks/post-checkout").exists());
        }
    }

    // A symlink, and a file through it.
    let (_tmp, t) = temp();
    let (store, _, b) = pair(&t);
    write(&t.join("outside/keep"), "keep");
    let out = t.join("outside");
    let out = out.to_str().unwrap();
    plant(&store, &[("d", Symlink, out), ("d/x", File, &big)], &[]);
    let _ = cmd(&t, &["clone", &store, "fresh"]).output().unwrap();
    let _ = cmd(&b, &["sync"]).output().unwrap();
    plant(
        &store,
        &[("d", Symlink, out), ("d/keep", File, "keep")],
        &[],
    );
    let _ = cmd(&b, &["sync"]).output().unwrap();
    plant(&store, &[("d/new", File, &big)], &["d/keep", "d/x"]);
    let _ = cmd(&b, &["sync"]).output().unwrap();
    let left: Vec<_> = std::fs::read_dir(out).unwrap().flatten().collect();
    assert_eq!(left.len(), 1, "{left:?}");
    assert_eq!(read(&t.join("outside/keep")), "keep");
}

#[test]
fn fsck_reports_damage_and_trees_nobody_can_check_out() {
    use pail::manifest::Kind::File;
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    let big = "x".repeat(5000);
    write(&a.join("big"), &big);
    pail(&a, &["add", "big"]);
    pail(&a, &["commit", "-m", "big"]);
    pail(&a, &["fsck"]);
    pail(&t, &["fsck", &store, "--contents"]);

    let packs: Vec<_> = std::fs::read_dir(t.join("bucket/packs"))
        .unwrap()
        .map(|e| e.unwrap().path())
        .collect();
    let whole = std::fs::read(&packs[0]).unwrap();
    let mut damaged = whole.clone();
    damaged[10] ^= 1;
    let mut perm = std::fs::metadata(&packs[0]).unwrap().permissions();
    #[allow(clippy::permissions_set_readonly_false)]
    perm.set_readonly(false);
    std::fs::set_permissions(&packs[0], perm).unwrap();
    std::fs::write(&packs[0], damaged).unwrap();
    pail(&t, &["fsck", &store]); // reads no contents
    let o = cmd(&t, &["fsck", &store, "--contents"]).output().unwrap();
    assert!(!o.status.success());
    let said = String::from_utf8_lossy(&o.stdout) + String::from_utf8_lossy(&o.stderr);
    assert!(said.contains("does not match its hash"), "{said}");
    std::fs::write(&packs[0], whole).unwrap();

    plant(
        &store,
        &[("d", File, "x"), ("d/x", File, "x"), (".git/y", File, "x")],
        &[],
    );
    let o = cmd(&t, &["fsck", &store]).output().unwrap();
    assert!(!o.status.success());
    let said = String::from_utf8_lossy(&o.stdout) + String::from_utf8_lossy(&o.stderr);
    assert!(said.contains("d is both a file and a directory"), "{said}");
    assert!(said.contains(".git/y: the path is in a"), "{said}");
}

/// A working copy made before unsafe paths were refused can follow its branch once the path is
/// gone from it, and the file here is left alone.
#[test]
fn an_unsafe_path_can_leave_a_branch() {
    for path in [".git/x", ".pail/config", ".PAIL/x"] {
        let (_tmp, t) = temp();
        let (store, _, b) = pair(&t);
        plant(&store, &[(path, pail::manifest::Kind::File, "x")], &[]);
        // As if it had been checked out.
        let tip = pail(&t, &["--store", &store, "rev-parse", "main"]);
        let head = b.join(".pail/HEAD.json");
        let mut v: serde_json::Value = serde_json::from_str(&read(&head)).unwrap();
        v["base"] = tip.trim().into();
        write(&head, &v.to_string());
        if !b.join(path).exists() {
            write(&b.join(path), "mine");
        }
        let mine = read(&b.join(path));
        pail(
            &t,
            &[
                "--store", &store, "put", "main", "-m", "mend", "--delete", path,
            ],
        );
        pail(&b, &["sync"]);
        assert_eq!(read(&b.join(path)), mine, "{path}");
        pail(&t, &["clone", &store, "fresh"]);
    }
}

#[test]
fn put_refuses_trees_nobody_can_check_out() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    write(&t.join("src"), "x");
    let put = |files: &[&str], deletes: &[&str]| {
        let mut args = vec!["--store", store.as_str(), "put", "main", "-m", "put"];
        files.iter().for_each(|f| args.extend(["--file", f]));
        deletes.iter().for_each(|d| args.extend(["--delete", d]));
        let o = cmd(&t, &args).output().unwrap();
        (
            o.status.success(),
            String::from_utf8_lossy(&o.stderr).to_string(),
        )
    };
    assert!(put(&["d/x=src", "f=src"], &[]).0);
    for bad in [
        &["../up=src"][..],
        &["a//b=src"],
        &["./a=src"],
        &["=src"],
        &[".pail/config=src"],
        &["x/.git/config=src"],
        &["f/under=src"],
        &["d=src"],
        &["n=src", "n/m=src"],
        &["n=src", "n=src"],
    ] {
        let (ok, err) = put(bad, &[]);
        assert!(!ok, "put {bad:?} should fail");
        assert!(err.starts_with("error: "), "{err}");
    }
    assert!(!put(&["both=src"], &["both"]).0);
    // A file for a directory, when the directory goes in the same commit.
    assert!(put(&["d=src", "f/under=src"], &["d/x", "f"]).0);
    pail(&a, &["sync"]);
    assert_eq!(read(&a.join("f/under")), "x");
}

/// The content cache is a cache: a damaged copy is fetched again, never checked out.
#[test]
fn damaged_cached_content_is_fetched_again() {
    use std::os::unix::fs::PermissionsExt;
    let (_tmp, t) = temp();
    let (_, a, b) = pair(&t);
    let body = "line\n".repeat(2000);
    write(&a.join("big"), &body);
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "big"]);
    pail(&b, &["sync"]);
    let blob = blob_path(&b.join(".pail"), body.as_bytes());
    let damage = |data: &str| {
        std::fs::set_permissions(&blob, PermissionsExt::from_mode(0o644)).unwrap();
        std::fs::write(&blob, data).unwrap();
    };
    // An empty copy is what a process killed between creating and filling it left.
    damage("");
    pail(&b, &["worktree", "add", "../wt"]);
    assert_eq!(read(&t.join("wt/big")), body);
    damage("");
    std::fs::remove_file(b.join("big")).unwrap();
    pail(&b, &["restore", "big"]);
    assert_eq!(read(&b.join("big")), body);
    damage(&body.replace("line", "lime"));
    assert_eq!(pail(&b, &["cat", "big"]), body);
}

#[test]
fn damaged_staged_content_is_not_committed() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    write(&a.join("f"), "the whole content");
    pail(&a, &["add", "f"]);
    let snap = std::fs::read_dir(a.join(".pail/pending"))
        .unwrap()
        .next()
        .unwrap()
        .unwrap()
        .path();
    std::fs::write(&snap, "the who").unwrap();
    let err = pail_fails(&a, &["commit", "-m", "torn"]);
    assert!(err.contains("damaged"), "{err}");
    // Adding it again repairs the stage.
    pail(&a, &["add", "f"]);
    pail(&a, &["commit", "-m", "whole"]);
    assert_eq!(
        pail(&t, &["--store", &store, "cat", "f"]),
        "the whole content"
    );
}

/// `pail serve` for the buckets under `t`, and its port.
fn serve(t: &Path) -> (Child, u16) {
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let root = format!("file://{}", t.display());
    let addr = format!("127.0.0.1:{port}");
    let server = Child(
        cmd(
            t,
            &[
                "serve",
                "--store",
                &root,
                "--addr",
                &addr,
                "--allow-anonymous",
            ],
        )
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap(),
    );
    for _ in 0..500 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    (server, port)
}

/// A relay to a local port that holds back requests for packs for `delay`; its port.
fn slow_packs(to: u16, delay: std::time::Duration) -> u16 {
    use std::io::{Read, Write};
    let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let port = l.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for client in l.incoming().flatten() {
            let mut server = std::net::TcpStream::connect(("127.0.0.1", to)).unwrap();
            let (mut c, mut s) = (client.try_clone().unwrap(), server.try_clone().unwrap());
            std::thread::spawn(move || {
                let _ = std::io::copy(&mut s, &mut c);
                let _ = c.shutdown(std::net::Shutdown::Both);
            });
            let mut client = client;
            std::thread::spawn(move || {
                let mut buf = vec![0; 65536];
                while let Ok(n) = client.read(&mut buf) {
                    if n == 0 {
                        break;
                    }
                    if String::from_utf8_lossy(&buf[..n]).contains("/packs/") {
                        std::thread::sleep(delay);
                    }
                    if server.write_all(&buf[..n]).is_err() {
                        break;
                    }
                }
                let _ = server.shutdown(std::net::Shutdown::Both);
            });
        }
    });
    port
}

/// A file edited while the rest of its checkout is still arriving: the edit shows.
#[test]
fn an_edit_during_a_checkout_is_seen() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join("early"), "1111");
    write(&a.join("late"), &"late\n".repeat(1000));
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "files"]);
    let (_server, port) = serve(&t);
    let port = slow_packs(port, std::time::Duration::from_millis(2500));
    let store = format!("http://127.0.0.1:{port}/bucket");
    let clone = cmd(&t, &["clone", &store, "c"]).spawn().unwrap();
    let early = t.join("c/early");
    for _ in 0..1000 {
        if std::fs::read_to_string(&early).is_ok_and(|s| s == "1111") {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(5));
    }
    std::thread::sleep(std::time::Duration::from_millis(50));
    write(&early, "2222");
    assert!(clone.wait_with_output().unwrap().status.success());
    let st = pail(&t.join("c"), &["status"]);
    assert!(st.contains("M early"), "{st}");
}

/// Commands at once in one working copy: each does its work, none undoes another's.
#[test]
fn commands_at_once_in_one_working_copy() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    let n = 12;
    for i in 0..n {
        write(&a.join(format!("f{i}")), &format!("{i}"));
    }
    let running: Vec<_> = (0..n)
        .flat_map(|i| {
            [
                vec!["add".to_string(), format!("f{i}")],
                vec!["status".into()],
            ]
        })
        .map(|args| {
            let args: Vec<&str> = args.iter().map(String::as_str).collect();
            cmd(&a, &args)
                .stdout(std::process::Stdio::null())
                .stderr(std::process::Stdio::piped())
                .spawn()
                .unwrap()
        })
        .collect();
    for c in running {
        let o = c.wait_with_output().unwrap();
        assert!(o.status.success(), "{}", String::from_utf8_lossy(&o.stderr));
    }
    assert_eq!(
        pail(&a, &["diff", "--staged", "--name-status"])
            .lines()
            .count(),
        n
    );

    // Staged while a commit is under way: in that commit or still staged, not forgotten.
    let hooks = a.join(".pail/hooks");
    hook(&hooks, "pre-publish", "touch publishing; sleep 1");
    let commit = cmd(&a, &["commit", "-m", "slow"]).spawn().unwrap();
    while !a.join("publishing").exists() {
        std::thread::sleep(std::time::Duration::from_millis(5));
    }
    write(&a.join("later"), "staged meanwhile");
    pail(&a, &["add", "later"]);
    assert!(commit.wait_with_output().unwrap().status.success());
    assert_eq!(
        pail(&a, &["diff", "--staged", "--name-status"]),
        "A later\n"
    );
    assert!(!pail(&t, &["--store", &store, "ls", "-r"]).contains("later"));
}

#[test]
fn worktree_remove_keeps_untracked_files() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join(".gitignore"), "target/\n");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "ignore"]);
    pail(&a, &["worktree", "add", "../wt"]);
    write(&t.join("wt/target/out"), "build output");
    write(&t.join("wt/new-module"), "never added");
    let err = pail_fails(&a, &["worktree", "remove", "../wt"]);
    assert!(err.contains("new-module"), "{err}");
    assert_eq!(read(&t.join("wt/new-module")), "never added");
    std::fs::remove_file(t.join("wt/new-module")).unwrap();
    pail(&a, &["worktree", "remove", "../wt"]);
    assert!(!t.join("wt").exists());
}

/// A checkout that fails leaves nothing behind, locally or in the store.
#[test]
fn a_failed_checkout_can_be_retried() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    pail_fails(&t, &["clone", &store, "new", "--branch", "typo"]);
    assert!(!t.join("new").exists());
    std::fs::create_dir(t.join("empty")).unwrap();
    pail_fails(&t, &["clone", &store, "empty", "--branch", "typo"]);
    pail(&t, &["clone", &store, "empty"]);
    write(&t.join("full/f"), "f");
    pail_fails(&a, &["worktree", "add", "../full", "-b", "feature"]);
    assert_eq!(read(&t.join("full/f")), "f");
    assert!(!pail(&a, &["branch"]).contains("feature"));
    pail(&a, &["worktree", "add", "../wt", "-b", "feature"]);
}

/// A symlink's target is bytes: one that is not UTF-8 could be committed, and then nobody
/// could check the branch out.
#[test]
fn symlink_targets_need_not_be_utf8() {
    use std::os::unix::ffi::OsStrExt;
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    let target = std::ffi::OsStr::from_bytes(b"caf\xe9");
    std::os::unix::fs::symlink(target, a.join("l")).unwrap();
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "link"]);
    pail(&t, &["clone", &store, "c"]);
    assert_eq!(std::fs::read_link(t.join("c/l")).unwrap(), target);
}

/// Paths are UTF-8 in pail. A file whose name isn't must not be passed over in silence.
#[test]
fn files_with_names_that_are_not_utf8_are_reported() {
    use std::os::unix::ffi::OsStrExt;
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    let odd = std::ffi::OsStr::from_bytes(b"caf\xe9.txt");
    if std::fs::write(a.join(odd), "mine").is_err() {
        return; // APFS takes only UTF-8 names
    }
    let st = pail(&a, &["status"]);
    assert!(st.contains("not UTF-8") && !st.contains("clean"), "{st}");
    let err = pail_fails(&a, &["add", "-A"]);
    assert!(err.contains("not UTF-8"), "{err}");
    let o = cmd(&a, &["add"]).arg(odd).output().unwrap();
    assert_eq!(o.status.code(), Some(2), "{o:?}"); // a usage error, no panic
    // Others can still be added by name.
    write(&a.join("plain"), "p");
    pail(&a, &["add", "plain"]);
    pail(&a, &["commit", "-m", "plain"]);
}

#[test]
fn add_and_restore_refuse_paths_that_name_nothing() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join(".gitignore"), "*.log\n");
    write(&a.join("real"), "1");
    write(&a.join("x.log"), "ignored");
    std::fs::create_dir(a.join("empty")).unwrap();
    for bad in [
        &["add", "reel"][..],
        &["add", "x.log"],
        &["add", "real", "reel"],
    ] {
        assert!(pail_fails(&a, bad).starts_with("error: "));
        assert_eq!(pail(&a, &["diff", "--staged"]), "");
    }
    pail(&a, &["add", "empty", "real"]);
    pail(&a, &["add", "."]);
    pail(&a, &["commit", "-m", "real"]);
    std::fs::remove_file(a.join("real")).unwrap();
    pail_fails(&a, &["restore", "reel"]);
    // Staging a deletion twice is fine (hooks restage what is staged).
    pail(&a, &["add", "real"]);
    pail(&a, &["add", "real"]);
    pail(&a, &["unstage", "real"]);
    pail(&a, &["restore", "real"]);
    assert_eq!(read(&a.join("real")), "1");
}

#[test]
fn ignore_rules_above_the_working_copy_do_not_apply() {
    let (_tmp, t) = temp();
    write(&t.join(".gitignore"), "*\n");
    let (_, a, _) = pair(&t);
    write(&a.join("f"), "f");
    assert!(pail(&a, &["status"]).contains("? f"));
    pail(&a, &["add", "-A"]);
    assert_eq!(pail(&a, &["diff", "--staged", "--name-status"]), "A f\n");
}

/// `pail diff` with no revision shows the work not yet committed as a Git patch, line by line,
/// the way a pull request page does; `--staged`, `--untracked` and `<rev>` pick what to compare.
#[test]
fn diff_shows_uncommitted_work_line_by_line() {
    // A published commit with two files.
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join("a.txt"), "one\ntwo\nthree\n");
    write(&a.join("old.txt"), "gone soon\n");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "base"]);
    assert_eq!(pail(&a, &["diff"]), "", "a clean working copy has no diff");

    // Edit one file, delete one, create one: the patch shows the tracked changes, not the
    // untracked file (as `git diff`).
    write(&a.join("a.txt"), "one\nTWO\nthree\n");
    std::fs::remove_file(a.join("old.txt")).unwrap();
    write(&a.join("new.txt"), "brand new\n");
    let modified = "\
diff --git a/a.txt b/a.txt
index 4cb29ea..ddc897f 100644
--- a/a.txt
+++ b/a.txt
@@ -1,3 +1,3 @@
 one
-two
+TWO
 three
";
    let deleted = "\
diff --git a/old.txt b/old.txt
deleted file mode 100644
index 3d3f933..0000000
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-gone soon
";
    assert_eq!(pail(&a, &["diff"]), format!("{modified}{deleted}"));

    // --untracked adds what `add -A && commit` would also publish.
    let untracked = pail(&a, &["diff", "--untracked"]);
    assert!(
        untracked.contains("diff --git a/new.txt b/new.txt\nnew file mode 100644\n")
            && untracked.contains("--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+brand new\n"),
        "{untracked}"
    );
    assert_eq!(
        pail(&a, &["diff", "--untracked", "--name-status"]),
        "M a.txt\nA new.txt\nD old.txt\n"
    );

    // Stage the edit, then change the file again: --staged shows only what was added; the
    // plain diff shows the base against the disk, both edits.
    pail(&a, &["add", "a.txt"]);
    write(&a.join("a.txt"), "one\nTWO\nTHREE\n");
    let staged = pail(&a, &["diff", "--staged"]);
    assert!(staged.contains("-two\n+TWO\n three\n"), "{staged}");
    let all = pail(&a, &["diff"]);
    assert!(all.contains("-two\n-three\n+TWO\n+THREE\n"), "{all}");
    assert_eq!(pail(&a, &["diff", "--staged", "--name-only"]), "a.txt\n");

    // Once committed, the change is what `diff HEAD` shows: the commit against its parent.
    pail(&a, &["commit", "-a", "-m", "shout"]);
    assert_eq!(pail(&a, &["diff"]), "");
    let head = pail(&a, &["diff", "HEAD"]);
    assert!(
        head.contains("-two\n-three\n+TWO\n+THREE\n") && head.contains("deleted file mode"),
        "{head}"
    );
    assert_eq!(
        pail(&a, &["diff", "HEAD~1", "HEAD", "--name-status"]),
        "M a.txt\nD old.txt\n"
    );
}

/// What a working copy keeps, case by case from tests/ignore_conformance.json. go/ignore_test.go
/// checks the Go library's WalkWorkingCopy against the same cases, so the two cannot drift.
#[test]
fn ignore_rules_match_the_shared_conformance_cases() {
    let cases: serde_json::Value = serde_json::from_str(&read(
        &Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/ignore_conformance.json"),
    ))
    .unwrap();
    for case in cases["cases"].as_array().unwrap() {
        let name = case["name"].as_str().unwrap();
        let (_tmp, t) = temp();
        // No global excludes file (core.excludesFile): the cases are about the working copy's
        // own rules, and a Go host has no user to read one for.
        let home = t.join("home");
        std::fs::create_dir(&home).unwrap();
        let run = |dir: &Path, args: &[&str]| {
            let out = cmd(dir, args)
                .env("HOME", &home)
                .env("XDG_CONFIG_HOME", &home)
                .env("GIT_CONFIG_GLOBAL", home.join("gitconfig"))
                .output()
                .unwrap();
            let s = String::from_utf8_lossy(&out.stdout).to_string();
            assert!(
                out.status.success(),
                "{name}: pail {args:?}: {s}{}",
                String::from_utf8_lossy(&out.stderr)
            );
            s
        };
        let store = format!("file://{}", t.join("bucket").display());
        run(&t, &["init", &store]);
        run(&t, &["clone", &store, "wc"]);
        let wc = t.join("wc");
        for (p, data) in case["files"].as_object().unwrap() {
            write(&wc.join(p), data.as_str().unwrap());
        }
        for (p, target) in case["symlinks"].as_object().into_iter().flatten() {
            let link = wc.join(p);
            std::fs::create_dir_all(link.parent().unwrap()).unwrap();
            std::os::unix::fs::symlink(target.as_str().unwrap(), link).unwrap();
        }
        run(&wc, &["add", "-A"]);
        let staged = run(&wc, &["diff", "--staged", "--name-status"]);
        let mut kept: Vec<&str> = staged
            .lines()
            .map(|l| {
                l.strip_prefix("A ")
                    .unwrap_or_else(|| panic!("{name}: {l}"))
            })
            .collect();
        kept.sort();
        let want: Vec<&str> = case["keep"]
            .as_array()
            .unwrap()
            .iter()
            .map(|p| p.as_str().unwrap())
            .collect();
        assert_eq!(kept, want, "{name}");
    }
}

#[test]
fn init_leaves_an_existing_repository_alone() {
    let (_tmp, t) = temp();
    let (store, _, _) = pair(&t);
    let err = pail_fails(&t, &["init", &store, "--branch", "trunk"]);
    assert!(err.contains("main"), "{err}");
    assert_eq!(
        pail(&t, &["--store", &store, "branch", "--default"]),
        "main\n"
    );
    assert!(!pail(&t, &["--store", &store, "branch"]).contains("trunk"));

    // No identity: nothing is written.
    let o = cmd(&t, &["init", "other"])
        .env_remove("PAIL_AUTHOR")
        .env("PAIL_CONFIG_GLOBAL", t.join("none"))
        .output()
        .unwrap();
    assert!(!o.status.success());
    assert!(!t.join("other/HEAD").exists());
}

/// The default branch is remembered for reads. What writes by it must ask the store.
#[test]
fn a_changed_default_branch_is_respected_by_old_clones() {
    let (_tmp, t) = temp();
    let (store, a, b) = pair(&t);
    pail(&b, &["switch", "-c", "feature"]);
    write(&b.join("f"), "f");
    pail(&b, &["add", "-A"]);
    pail(&b, &["commit", "-m", "f"]);
    pail(&a, &["branch", "trunk"]);
    pail(&a, &["branch", "--default", "trunk"]);

    assert_eq!(pail(&b, &["branch", "--default"]), "trunk\n");
    let err = pail_fails(&b, &["branch", "-d", "trunk"]);
    assert!(err.contains("default branch"), "{err}");
    let out = pail(&b, &["land", "feature"]);
    assert!(out.contains("onto trunk"), "{out}");
    assert!(!pail(&t, &["--store", &store, "ls", "-r", "main"]).contains('f'));
}

#[test]
fn branch_delete_says_what_it_did() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    pail(&a, &["switch", "-c", "here"]);
    write(&a.join("f"), "f");
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "f"]);
    assert!(pail_fails(&a, &["branch", "-d", "here"]).contains("working copy"));
    assert!(pail_fails(&a, &["branch", "-d", "hree"]).contains("not found"));
    for odd in ["../HEAD", "here/../main", ""] {
        pail_fails(&a, &["branch", "-d", odd]);
    }
    let tip = pail(&a, &["rev-parse", "HEAD"]);
    pail(&a, &["switch", "main"]);
    let out = pail(&a, &["branch", "-d", "here"]);
    assert!(out.contains(tip.trim()), "{out}");
    pail(&t, &["clone", &store, "again"]);
}

/// `NaN` parsed as a grace period meant none, and gc then deleted what it exists to spare.
#[test]
fn odd_numbers_do_not_reach_gc_or_repack() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    pail(&a, &["switch", "-c", "gone"]);
    write(&a.join("f"), &"only here\n".repeat(50));
    pail(&a, &["add", "-A"]);
    pail(&a, &["commit", "-m", "f"]);
    pail(&a, &["switch", "main"]);
    pail(&a, &["branch", "-d", "gone"]);
    for grace in ["NaN", "-1", "-inf", "inf", "1e300"] {
        pail_fails(
            &a,
            &["gc", "--wait-secs", "5", &format!("--grace-hours={grace}")],
        );
        assert_eq!(
            std::fs::read_dir(t.join("bucket/packs")).unwrap().count(),
            1
        );
    }
    for mb in ["NaN", "-1", "0", "inf"] {
        let mb = format!("--target-mb={mb}");
        pail_fails(&a, &["maintenance", "repack", "--full", &mb]);
    }
}

/// Setting one key rewrites the file, so it must have been read whole.
#[test]
fn config_never_loses_what_it_cannot_read() {
    let (_tmp, t) = temp();
    let (store, a, _) = pair(&t);
    let file = a.join(".pail/config");
    let mut text = std::fs::read(&file).unwrap();
    text.extend_from_slice(b"[user]\n\tname = J\xf6rg\n");
    std::fs::write(&file, &text).unwrap();
    // Reading still works: an old editor's encoding must not lock anyone out.
    assert_eq!(pail(&a, &["config", "core.store"]), format!("{store}\n"));
    let err = pail_fails(&a, &["config", "log.date", "iso"]);
    assert!(err.contains("UTF-8"), "{err}");
    assert_eq!(std::fs::read(&file).unwrap(), text);

    // A config kept elsewhere stays a link to it.
    write(&t.join("dotfiles/pail"), "[user]\n\tname = Ada\n");
    let link = t.join("config");
    std::os::unix::fs::symlink("dotfiles/pail", &link).unwrap();
    let o = cmd(&t, &["config", "--global", "user.email", "a@x"])
        .env("PAIL_CONFIG_GLOBAL", &link)
        .output()
        .unwrap();
    assert!(o.status.success(), "{o:?}");
    assert!(std::fs::symlink_metadata(&link).unwrap().is_symlink());
    assert!(read(&t.join("dotfiles/pail")).contains("a@x"));
}

#[test]
fn unwritable_output_is_not_a_panic() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join("f"), "no newline");
    pail(&a, &["add", "-A"]);
    for args in [
        &["commit", "-m", "f"][..],
        &["status"],
        &["branch"],
        &["--help"],
    ] {
        // A pipe whose reader is gone.
        let (r, w) = std::io::pipe().unwrap();
        drop(r);
        let o = cmd(&a, args).stdout(w).output().unwrap();
        assert_eq!(o.status.code(), Some(0), "{args:?}: {o:?}");
        assert_eq!(String::from_utf8_lossy(&o.stderr), "", "{args:?}");
    }
    let Ok(full) = std::fs::File::options().write(true).open("/dev/full") else {
        return; // Linux only
    };
    for args in [&["status"][..], &["cat", "f"]] {
        let out = full.try_clone().unwrap();
        let o = cmd(&a, args).stdout(out).output().unwrap();
        assert_eq!(o.status.code(), Some(1), "{args:?}: {o:?}");
        assert!(String::from_utf8_lossy(&o.stderr).starts_with("error: "));
    }
}

#[test]
fn odd_revisions_and_date_formats_do_not_panic() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    for rev in ["HEAD~-1", "HEAD~x", "HEAD^-"] {
        let o = cmd(&a, &["rev-parse", rev]).output().unwrap();
        let err = String::from_utf8_lossy(&o.stderr);
        assert_eq!(o.status.code(), Some(128), "{rev}: {err}");
        assert!(err.contains("unknown revision"), "{rev}: {err}");
    }
    let log = pail(&a, &["log", "-1", "--format=%ad", "--date=format:%Y %Q"]);
    assert!(log.trim_end().ends_with(" %Q"), "{log}");
}

#[test]
fn auth_remove_stays_in_the_extensions_directory() {
    let (_tmp, t) = temp();
    write(
        &t.join("ext/pail-credential-a/pail-credential-a"),
        "#!/bin/sh\n",
    );
    write(&t.join("mine/file"), "keep");
    let o = cmd(&t, &["auth", "remove", "a/../../mine"])
        .env("PAIL_EXTENSIONS_DIR", t.join("ext"))
        .output()
        .unwrap();
    assert_eq!(read(&t.join("mine/file")), "keep");
    assert!(!o.status.success(), "{o:?}");
}

#[test]
fn store_paths_with_url_characters_are_different_stores() {
    let (_tmp, t) = temp();
    for dir in ["s#1", "s#2", "s?1"] {
        pail(&t, &["init", dir]);
        write(&t.join("f"), dir);
        pail(
            &t,
            &["--store", dir, "put", "main", "-m", "f", "--file", "f=f"],
        );
    }
    for dir in ["s#1", "s#2", "s?1"] {
        assert_eq!(pail(&t, &["--store", dir, "cat", "f"]), dir);
    }
    assert!(!t.join("s").exists(), "nothing was written to another path");
}

#[test]
fn damaged_state_files_are_named() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    write(&a.join("f"), "f");
    pail(&a, &["add", "f"]);
    for name in ["stage.json", "HEAD.json"] {
        let p = a.join(".pail").join(name);
        let whole = std::fs::read(&p).unwrap();
        std::fs::write(&p, &whole[..whole.len() / 2]).unwrap();
        let err = pail_fails(&a, &["status"]);
        assert!(err.contains(&format!(".pail/{name} is damaged")), "{err}");
        std::fs::write(&p, &whole).unwrap();
    }
    assert!(pail(&a, &["status"]).contains("A f"));
}

#[test]
fn a_damaged_commit_graph_is_rebuilt() {
    let (_tmp, t) = temp();
    let (_, a, _) = pair(&t);
    for m in ["one", "two", "three"] {
        write(&a.join("f"), m);
        pail(&a, &["add", "f"]);
        pail(&a, &["commit", "-m", m]);
    }
    let log = pail(&a, &["log", "--oneline"]);
    for (name, keep) in [
        ("commits2.idx", 100),
        ("commits2.idx", 0),
        ("commits2.dat", 700),
        ("commits2.dat", 0),
    ] {
        let p = a.join(".pail/graph").join(name);
        let len = std::fs::metadata(&p).unwrap().len();
        assert!(len > keep, "{name} has {len} bytes");
        let f = std::fs::File::options().write(true).open(&p).unwrap();
        f.set_len(keep).unwrap();
        drop(f);
        assert_eq!(pail(&a, &["log", "--oneline"]), log, "{name} cut to {keep}");
    }
}
