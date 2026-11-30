//! pail embedded in a multi-user server: one process holds a store handle per person, each
//! with the credentials the host gave it, in front of a real `pail serve` proxy that checks
//! every request against the repository's branch policy.

use std::collections::{BTreeMap, HashMap, VecDeque};
use std::path::Path;
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};

use anyhow::Result;
use bytes::Bytes;
use pail::creds::{Credential, CredentialSource};
use pail::hash::Hash;
use pail::manifest::Kind;
use pail::repo::{CommitRequest, FileInput, Repo};
use pail::store::{OpenOptions, Store};

/// The host's credentials for one person: hands out its tokens in order (the last one
/// repeats) and counts how often the store asked.
#[derive(Debug)]
struct HostTokens {
    tokens: Mutex<VecDeque<String>>,
    asked: AtomicUsize,
    refused: AtomicUsize,
}

impl HostTokens {
    fn new(tokens: &[&str]) -> Arc<HostTokens> {
        Arc::new(HostTokens {
            tokens: Mutex::new(tokens.iter().map(|t| t.to_string()).collect()),
            asked: AtomicUsize::new(0),
            refused: AtomicUsize::new(0),
        })
    }
}

#[async_trait::async_trait]
impl CredentialSource for HostTokens {
    async fn credential(&self) -> Result<Credential> {
        self.asked.fetch_add(1, Ordering::SeqCst);
        let tokens = self.tokens.lock().unwrap();
        Ok(Credential {
            token: tokens.front().cloned(),
            aws: None,
            expires_at: u64::MAX,
        })
    }

    fn invalidate(&self) -> bool {
        self.refused.fetch_add(1, Ordering::SeqCst);
        let mut tokens = self.tokens.lock().unwrap();
        if tokens.len() > 1 {
            tokens.pop_front();
        }
        true
    }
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

fn person(store: &str, tokens: &Arc<HostTokens>) -> Repo {
    let opts = OpenOptions {
        credentials: Some(tokens.clone() as Arc<dyn CredentialSource>),
        ..Default::default()
    };
    Repo::with_store(Store::open_with(store, opts).unwrap(), None)
}

async fn commit_file(
    repo: &Repo,
    branch: &str,
    base: Option<Hash>,
    path: &str,
    text: &str,
) -> Result<Hash> {
    let entries = repo
        .write_files(
            &[FileInput {
                path: path.into(),
                kind: Kind::File,
                data: Bytes::from(text.to_string()),
            }],
            &HashMap::new(),
        )
        .await?;
    let delta = entries
        .into_iter()
        .map(|e| (e.path.clone(), Some(e)))
        .collect();
    let out = repo
        .commit(CommitRequest {
            branch: branch.into(),
            base,
            delta,
            author: "Web App <app@example.com>".into(),
            author_date: "0 +0000".into(),
            committer: "Web App <app@example.com>".into(),
            committer_date: "0 +0000".into(),
            message: format!("{path} on {branch}"),
            meta: BTreeMap::new(),
        })
        .await?;
    Ok(out.commit)
}

/// Two people share one server process. Each store handle sends its own person's token, a
/// refused token is replaced through the host's source, and the proxy's policy sees two
/// different callers: each may write only their own branches, and either may read both.
#[tokio::test(flavor = "multi_thread")]
async fn one_process_serves_two_people_with_their_own_credentials() {
    // A credential helper in the environment is what the command line would use. Stores
    // opened with explicit credentials must not pick it up: if they did, every request
    // below would go out as alice. (Set before any thread reads the environment.)
    // SAFETY: the only test in this binary; set before the runtime starts other work.
    unsafe { std::env::set_var("PAIL_CREDENTIAL_HELPER", "echo tok-alice #") };

    // Setup: a bucket whose policy gives alice `alice/*` and bob `bob/*`, seeded directly by
    // its owner, and a `pail serve` process in front of it that names callers by token.
    let tmp = tempfile::tempdir().unwrap();
    let t = std::fs::canonicalize(tmp.path()).unwrap();
    let bucket = format!("file://{}", t.join("bucket").display());
    let direct = format!("{bucket}/app");
    pail_cli(&t, &["init", &direct]);
    std::fs::write(
        t.join("policy.json"),
        r#"{"version":1,"admins":["role:admin"],"branches":{"_policy":{"writers":["role:admin"]},"alice/*":{"writers":["user:alice"]},"bob/*":{"writers":["user:bob"]}}}"#,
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
        "#!/bin/sh\ncase \"$PAIL_AUTH_TOKEN\" in\n  tok-alice) echo user:alice;;\n  tok-bob) echo user:bob;;\n  *) exit 1;;\nesac\n",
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

    // The host's sources: alice's first token has expired, so the proxy refuses it and the
    // store must ask the host again rather than fail.
    let alice_tokens = HostTokens::new(&["tok-expired", "tok-alice"]);
    let bob_tokens = HostTokens::new(&["tok-bob"]);
    let alice = person(&store, &alice_tokens);
    let bob = person(&store, &bob_tokens);

    // Both people commit to their own branches at once, through the same process.
    let (a, b) = tokio::join!(
        commit_file(&alice, "alice/notes", None, "notes.md", "alice's notes"),
        commit_file(&bob, "bob/notes", None, "notes.md", "bob's notes"),
    );
    let alice_commit = a.expect("alice writes alice/notes");
    b.expect("bob writes bob/notes");
    assert!(
        alice_tokens.refused.load(Ordering::SeqCst) >= 1,
        "the expired token was refused"
    );
    assert_eq!(
        alice_tokens
            .tokens
            .lock()
            .unwrap()
            .front()
            .map(String::as_str),
        Some("tok-alice"),
        "the store asked the host for a new token"
    );
    assert!(bob_tokens.asked.load(Ordering::SeqCst) >= 1);
    assert_eq!(bob_tokens.refused.load(Ordering::SeqCst), 0);

    // The proxy saw bob, not alice: bob may not write alice's branch.
    let denied = commit_file(
        &bob,
        "alice/notes",
        Some(alice_commit),
        "notes.md",
        "bob was here",
    )
    .await
    .expect_err("bob may not write alice/notes");
    let msg = format!("{denied:#}");
    assert!(
        msg.contains("protected") || msg.to_lowercase().contains("permission"),
        "{msg}"
    );

    // Reads cross people: bob reads what alice committed, unchanged by his refused write.
    let (head, _) = bob.read_ref("alice/notes").await.unwrap().unwrap();
    assert_eq!(head, alice_commit);
    let root = bob.root_of(Some(head)).await.unwrap();
    let entry = bob.get_entry(root, "notes.md").await.unwrap().unwrap();
    let bytes = bob.read_files(&[entry]).await.unwrap();
    assert_eq!(&bytes[0][..], b"alice's notes");

    // A store opened with no credentials sends none, even with a helper in the environment.
    let anonymous = Repo::with_store(
        Store::open_with(&store, OpenOptions::default()).unwrap(),
        None,
    );
    let refused = commit_file(&anonymous, "alice/other", None, "x", "x")
        .await
        .expect_err("no token, no write");
    assert!(format!("{refused:#}").contains("401"), "{refused:#}");
}
