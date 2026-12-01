//! Drafts through a `pail serve` proxy that enforces the repository's branch policy: the
//! shape a multi-user web app runs, one process holding a store handle per person. A draft
//! of a branch is that branch's writers': a person may draft, publish and discard on the
//! branches they may write, read everyone's drafts, and nothing else.

use std::collections::BTreeMap;
use std::path::Path;
use std::process::Command;
use std::sync::Arc;

use anyhow::Result;
use bytes::Bytes;
use pail::creds::{Credential, CredentialSource};
use pail::draft::{Draft, DraftState, file};
use pail::repo::{CommitFields, Repo};
use pail::store::{OpenOptions, Store};

/// One person's token, as the host would hand it to the store.
#[derive(Debug)]
struct Token(&'static str);

#[async_trait::async_trait]
impl CredentialSource for Token {
    async fn credential(&self) -> Result<Credential> {
        Ok(Credential {
            token: Some(self.0.into()),
            aws: None,
            expires_at: u64::MAX,
        })
    }

    /// A fixed token: nothing new to ask the host for.
    fn invalidate(&self) -> bool {
        false
    }
}

fn person(store: &str, token: &'static str) -> Repo {
    let opts = OpenOptions {
        credentials: Some(Arc::new(Token(token)) as Arc<dyn CredentialSource>),
        ..Default::default()
    };
    Repo::with_store(Store::open_with(store, opts).unwrap(), None)
}

fn pail_cli(dir: &Path, args: &[&str]) {
    let out = Command::new(env!("CARGO_BIN_EXE_pail"))
        .args(args)
        .current_dir(dir)
        .env("PAIL_AUTHOR", "Owner <owner@example.com>")
        .env("PAIL_CONFIG_GLOBAL", dir.join("global-config"))
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "pail {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

struct Child(std::process::Child);
impl Drop for Child {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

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

#[tokio::test(flavor = "multi_thread")]
async fn drafts_follow_the_branch_policy_through_the_proxy() {
    // Setup: a bucket whose policy protects main (only the lander writes it) and opens
    // `alice/*` to alice, seeded by its owner, behind a `pail serve` that names callers by
    // token.
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bucket = format!("file://{}", t.join("bucket").display());
    let direct = format!("{bucket}/app");
    pail_cli(&t, &["init", &direct]);
    std::fs::write(
        t.join("policy.json"),
        r#"{"version":1,"admins":["role:admin"],"branches":{"_policy":{"writers":["role:admin"]},"main":{"writers":["lander"]},"alice/*":{"writers":["user:alice"]}}}"#,
    )
    .unwrap();
    pail_cli(
        &t,
        &[
            "--store",
            &direct,
            "policy",
            "set",
            &t.join("policy.json").to_string_lossy(),
        ],
    );
    let auth = t.join("auth.sh");
    std::fs::write(
        &auth,
        "#!/bin/sh\ncase \"$PAIL_AUTH_TOKEN\" in\n  tok-alice) echo user:alice;;\n  tok-lander) echo lander;;\n  *) exit 1;;\nesac\n",
    )
    .unwrap();
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&auth, std::fs::Permissions::from_mode(0o755)).unwrap();
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let _server = Child(
        Command::new(env!("CARGO_BIN_EXE_pail"))
            .args([
                "serve",
                "--store",
                &bucket,
                "--addr",
                &format!("127.0.0.1:{port}"),
                "--auth-command",
                &auth.to_string_lossy(),
            ])
            .env("PAIL_CONFIG_GLOBAL", t.join("global-config"))
            .stderr(std::process::Stdio::null())
            .spawn()
            .unwrap(),
    );
    for _ in 0..200 {
        if std::net::TcpStream::connect(("127.0.0.1", port)).is_ok() {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    let store = format!("http://127.0.0.1:{port}/app");
    let alice = person(&store, "tok-alice");
    let lander = person(&store, "tok-lander");

    // alice drafts on her own branch and publishes it, every request through the proxy.
    let mine = Draft::new(&alice, "alice/notes", "ws-1").unwrap();
    mine.edit(vec![file("notes.md", text("alice's notes"))], vec![])
        .await
        .expect("alice drafts on alice/notes");
    let landed = mine
        .publish(fields("alice's notes"))
        .await
        .expect("alice publishes her draft");
    let (head, _) = alice.read_ref("alice/notes").await.unwrap().unwrap();
    assert_eq!(head, landed.commit);

    // She may not draft on main: the proxy refuses the draft write, and no draft of main
    // exists afterwards.
    let theirs = Draft::new(&alice, "main", "ws-2").unwrap();
    let refused = theirs
        .edit(vec![file("README.md", text("alice was here"))], vec![])
        .await
        .expect_err("alice may not draft on main");
    let msg = format!("{refused:#}");
    assert!(msg.contains("403") && msg.contains("protected"), "{msg}");
    assert!(theirs.load().await.unwrap().is_none());

    // The lander drafts on main and publishes; alice reads that draft (readers read
    // drafts) but may not discard it.
    let landers = Draft::new(&lander, "main", "ws-2").unwrap();
    landers
        .edit(vec![file("README.md", text("hello"))], vec![])
        .await
        .expect("the lander drafts on main");
    let (doc, _) = theirs.load().await.unwrap().expect("alice reads it");
    assert_eq!(doc.changes.keys().collect::<Vec<_>>(), ["README.md"]);
    theirs
        .discard()
        .await
        .expect_err("alice may not discard a draft of main");
    let landed = landers
        .publish(fields("readme"))
        .await
        .expect("the lander publishes");
    let (doc, _) = theirs.load().await.unwrap().unwrap();
    assert!(matches!(doc.state, DraftState::Published { commit, .. } if commit == landed.commit));
}
