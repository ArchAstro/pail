//! Branch policy: who may read, write and delete what in a repository, in one format that
//! every enforcement point uses.
//!
//! ```json
//! {
//!   "version": 1,
//!   "readers": ["*"],
//!   "admins": ["role:admin"],
//!   "gc": ["role:gc"],
//!   "branches": {
//!     "main":      {"writers": ["lander"], "approvals": 1, "required_checks": ["test"]},
//!     "release/*": {"writers": ["lander"], "approvals": 2},
//!     "_policy":   {"writers": ["role:admin"]},
//!     "*":         {"writers": ["*"]}
//!   }
//! }
//! ```
//!
//! It lives on the repository's `_policy` branch as `policy.json`, so it is versioned and
//! protected by its own rule. Identities are strings (`user:…`, `group:…`, `role:…`, any
//! name such as `lander`, or `*` for everyone); a caller has a principal and groups.
//!
//! Branch globs are exact names or end in `*`; the most specific rule (an exact name, then the
//! longest prefix) decides. A branch no rule names is writable by nobody.
//!
//! What a write to each object needs:
//!
//! ```text
//! refs/<b>, intents/<b>/…, reflog/<b>/…   a writer of <b> (combining stays among <b>'s writers)
//! drafts/<b>/…                            a writer of <b> (who could publish the draft)
//! commits/ pages/ packs/ chunks/          create: a writer of any branch; delete/overwrite: gc
//! locks/shared-…                          a writer of any branch (its lease while it writes)
//! locks/exclusive-…                       gc (its lease while it deletes)
//! HEAD                                    an admin
//! anything, read                          a reader
//! ```
//!
//! Enforcement points: `pail serve` checks every request ([`Policy::decide`]); a broker mints
//! tokens whose GCS access boundary encodes the same rules ([`Policy::gcs_boundary`],
//! `pail policy token`); a lander reads a branch's merge requirements ([`BranchRule`]).

use std::collections::BTreeMap;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

pub const BRANCH: &str = "_policy";
pub const FILE: &str = "policy.json";

const CONTENT: &[&str] = &["commits/", "pages/", "packs/", "chunks/"];
/// Objects that belong to one branch, written by its writers.
const BRANCH_KINDS: [&str; 4] = ["refs/", "intents/", "reflog/", "drafts/"];
/// Longest condition put in one access-boundary rule (STS accepted 664, rejected 856).
const CONDITION_BUDGET: usize = 600;
/// GCS's limit on rules in one Credential Access Boundary.
const MAX_BOUNDARY_RULES: usize = 10;

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
pub struct BranchRule {
    #[serde(default)]
    pub writers: Vec<String>,
    /// Approvals from people other than the author before a lander moves the branch.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub approvals: Option<u32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub required_checks: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
pub struct Policy {
    pub version: u32,
    #[serde(default = "everyone")]
    pub readers: Vec<String>,
    #[serde(default)]
    pub admins: Vec<String>,
    #[serde(default)]
    pub gc: Vec<String>,
    #[serde(default)]
    pub branches: BTreeMap<String, BranchRule>,
}

fn everyone() -> Vec<String> {
    vec!["*".into()]
}

/// Who is asking: a principal and the groups or roles it holds.
#[derive(Clone, Debug, Default)]
pub struct Identity {
    pub principal: String,
    pub groups: Vec<String>,
}

impl Identity {
    pub fn new(principal: &str, groups: &[String]) -> Identity {
        Identity {
            principal: principal.to_string(),
            groups: groups.to_vec(),
        }
    }

    /// Whether any of `who` names this identity.
    pub fn is_any(&self, who: &[String]) -> bool {
        who.iter()
            .any(|w| w == "*" || *w == self.principal || self.groups.iter().any(|g| g == w))
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Op {
    Read,
    /// Create a new object, or overwrite/compare-and-swap an existing ref.
    Write,
    /// Delete, or overwrite an immutable object.
    Delete,
}

/// The op a request to `key` is, as `pail serve` and the gateway check it: reads are GET and
/// HEAD; branch objects are written and deleted by their writers; immutable content may only
/// be created, so an unconditional write (no `If-None-Match: *`) or a delete of it counts as
/// rewriting history.
pub fn request_op(method: &str, key: &str, if_none_match: Option<&str>) -> Op {
    let content = CONTENT.iter().any(|p| key.starts_with(p));
    match method {
        "GET" | "HEAD" => Op::Read,
        "PUT" if content && if_none_match != Some("*") => Op::Delete,
        "DELETE" if content => Op::Delete,
        _ => Op::Write,
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Decision {
    pub allow: bool,
    pub reason: String,
}

fn allow(reason: impl Into<String>) -> Decision {
    Decision {
        allow: true,
        reason: reason.into(),
    }
}

fn deny(reason: impl Into<String>) -> Decision {
    Decision {
        allow: false,
        reason: reason.into(),
    }
}

impl Policy {
    pub fn parse(bytes: &[u8]) -> Result<Policy> {
        let p: Policy = serde_json::from_slice(bytes).context("invalid policy.json")?;
        if p.version != 1 {
            bail!(
                "unsupported policy version {} (this pail reads version 1)",
                p.version
            );
        }
        for glob in p.branches.keys() {
            if glob.is_empty() || glob.find('*').is_some_and(|i| i + 1 < glob.len()) {
                bail!("branch pattern {glob:?}: use an exact name or a single trailing *");
            }
        }
        Ok(p)
    }

    /// The policy on the repository's `_policy` branch, if there is one.
    pub async fn load(repo: &crate::repo::Repo) -> Result<Option<Policy>> {
        let Some((head, _)) = repo.read_ref(BRANCH).await? else {
            return Ok(None);
        };
        let root = repo.root_of(Some(head)).await?;
        let Some(entry) = repo.get_entry(root, FILE).await? else {
            return Ok(None);
        };
        let data = repo.read_files(&[entry]).await?.remove(0);
        Ok(Some(Policy::parse(&data)?))
    }

    /// The rule for `branch`, and the pattern that matched: exact first, then the longest
    /// trailing-`*` prefix.
    pub fn rule_for(&self, branch: &str) -> Option<(&str, &BranchRule)> {
        if let Some((k, r)) = self.branches.get_key_value(branch) {
            return Some((k.as_str(), r));
        }
        self.branches
            .iter()
            .filter(|(glob, _)| {
                glob.strip_suffix('*')
                    .is_some_and(|p| branch.starts_with(p))
            })
            .max_by_key(|(glob, _)| glob.len())
            .map(|(k, r)| (k.as_str(), r))
    }

    pub fn may_write_branch(&self, id: &Identity, branch: &str) -> bool {
        self.rule_for(branch)
            .is_some_and(|(_, r)| id.is_any(&r.writers))
    }

    /// Whether some identity outside the branch's writers exists, i.e. not everyone may write.
    pub fn is_protected(&self, branch: &str) -> bool {
        !self
            .rule_for(branch)
            .is_some_and(|(_, r)| r.writers.iter().any(|w| w == "*"))
    }

    /// Whether `id` may write at least one branch (and so create content).
    fn writes_anything(&self, id: &Identity) -> bool {
        self.branches.values().any(|r| id.is_any(&r.writers))
    }

    /// May `id` do `op` to the object `key` (relative to the repository)?
    pub fn decide(&self, id: &Identity, op: Op, key: &str) -> Decision {
        if op == Op::Read {
            return if id.is_any(&self.readers) {
                allow("reader")
            } else {
                deny("not a reader of this repository")
            };
        }
        let branch_key = BRANCH_KINDS
            .iter()
            .find_map(|p| key.strip_prefix(p).map(|rest| (*p, rest)));
        if let Some((kind, rest)) = branch_key {
            let branch = match kind {
                "refs/" => rest.to_string(),
                // intents/<branch>/<id>.json, reflog/<branch>/<ts> and drafts/<branch>/<id>: the
                // branch is all but the last segment.
                _ => rest
                    .rsplit_once('/')
                    .map(|(b, _)| b.to_string())
                    .unwrap_or_default(),
            };
            return match self.rule_for(&branch) {
                Some((glob, r)) if id.is_any(&r.writers) => {
                    allow(format!("writer of {branch} (rule {glob:?})"))
                }
                Some((glob, _)) => deny(format!(
                    "{branch} is protected (rule {glob:?}): its writers do not include {}",
                    id.principal
                )),
                None => deny(format!("no rule lets anyone write {branch}")),
            };
        }
        if let Some(name) = key.strip_prefix("locks/") {
            return if name.starts_with("shared-") {
                if self.writes_anything(id) {
                    allow("a writer's lease")
                } else {
                    deny("not a writer of any branch")
                }
            } else if name.starts_with("exclusive-") && id.is_any(&self.gc) {
                allow("gc's lease")
            } else {
                deny("only gc takes the exclusive lease")
            };
        }
        if CONTENT.iter().any(|p| key.starts_with(p)) {
            return match op {
                Op::Delete if id.is_any(&self.gc) => allow("gc"),
                Op::Delete => deny("history is create-only: only gc may delete or overwrite it"),
                _ if self.writes_anything(id) => allow("create-only content"),
                _ => deny("not a writer of any branch"),
            };
        }
        if key == "HEAD" {
            return if id.is_any(&self.admins) {
                allow("admin")
            } else {
                deny("only admins set the default branch")
            };
        }
        deny(format!("{key} is outside pail's layout"))
    }

    /// A Google Cloud Storage Credential Access Boundary giving `id` exactly what this policy
    /// allows in the repository at `gs://<bucket>/<prefix>`: read (with listing), create-only
    /// content, full access to the refs/intents/reflog/drafts of branches it may write (minus more
    /// specific protected ones), delete for gc. Errors when a prefix cannot be that narrow (see
    /// `docs/protecting-branches.md`) or the rules do not fit GCS's limits.
    pub fn gcs_boundary(&self, id: &Identity, bucket: &str, prefix: &str) -> Result<Value> {
        let prefix = prefix.trim_matches('/');
        let base = if prefix.is_empty() {
            format!("projects/_/buckets/{bucket}/objects/")
        } else {
            format!("projects/_/buckets/{bucket}/objects/{prefix}/")
        };
        let list_base = if prefix.is_empty() {
            String::new()
        } else {
            format!("{prefix}/")
        };
        let resource = format!("//storage.googleapis.com/projects/_/buckets/{bucket}");
        let rule = |role: &str, expr: String| json!({"availableResource": resource, "availablePermissions": [format!("inRole:roles/storage.{role}")], "availabilityCondition": {"expression": expr}});
        let mut rules = vec![];
        if id.is_any(&self.readers) {
            rules.push(rule(
                "objectViewer",
                format!("resource.name.startsWith('{base}') || api.getAttribute('storage.googleapis.com/objectListPrefix', '').startsWith('{list_base}')"),
            ));
        }
        if self.writes_anything(id) {
            let content: Vec<String> = CONTENT
                .iter()
                .map(|c| format!("resource.name.startsWith('{base}{c}')"))
                .collect();
            rules.push(rule("objectCreator", content.join(" || ")));
            // Branch objects: each writable pattern, minus more specific patterns it may not write.
            let mut grants = vec![];
            for (glob, r) in &self.branches {
                if !id.is_any(&r.writers) {
                    continue;
                }
                let lit = glob.trim_end_matches('*');
                let exact = !glob.ends_with('*');
                let mut excluded = vec![];
                for (other, o) in &self.branches {
                    let olit = other.trim_end_matches('*');
                    let more_specific = other != glob
                        && olit.starts_with(lit)
                        && (olit.len() > lit.len()
                            || (!other.ends_with('*') && glob.ends_with('*')));
                    if !exact && more_specific && !id.is_any(&o.writers) {
                        excluded.push((olit.to_string(), !other.ends_with('*')));
                    }
                }
                // An exact pattern's intents, reflog and drafts are granted by the prefix
                // `<kind><b>/`, which also covers every sub-branch `<b>/…`: leave out the
                // sub-branches other rules give to others. A condition cannot say "no further
                // `/`", so when the rule for an arbitrary `<b>/…` is not the caller's, no
                // token can be this narrow.
                // Likewise a pattern ending in `/` (`main/*`) is granted by `<kind>main/`, which
                // also covers `main`'s own intents, reflog and drafts (`<kind>main/<id>`).
                if let Some(parent) = lit.strip_suffix('/').filter(|_| !exact)
                    && let Some((other, o)) = self.rule_for(parent)
                    && !o.writers.is_empty()
                    && !id.is_any(&o.writers)
                {
                    bail!(
                        "{} writes {glob:?} but not {parent:?} (rule {other:?}): a GCS access boundary cannot grant {glob:?}'s intents, reflog and drafts without {parent:?}'s; let {} write {parent:?} too, or use pail serve",
                        id.principal,
                        id.principal
                    );
                }
                let mut sub_excluded = vec![];
                if exact {
                    let sub = format!("{lit}/");
                    for (other, o) in &self.branches {
                        let olit = other.trim_end_matches('*');
                        if !olit.starts_with(&sub) || id.is_any(&o.writers) {
                            continue;
                        }
                        if olit == sub {
                            bail!(
                                "{} writes {glob:?} but not {other:?}: a GCS access boundary cannot grant {glob:?}'s intents, reflog and drafts without its sub-branches'; let {} write {other:?} too, or use pail serve",
                                id.principal,
                                id.principal
                            );
                        }
                        sub_excluded.push((olit.to_string(), !other.ends_with('*')));
                    }
                    let fallback = self
                        .branches
                        .iter()
                        .filter(|(g, _)| {
                            g.strip_suffix('*')
                                .is_some_and(|l| sub.starts_with(l) && l != sub)
                        })
                        .max_by_key(|(g, _)| g.len());
                    if let Some((other, o)) = fallback
                        && !o.writers.is_empty()
                        && !id.is_any(&o.writers)
                    {
                        bail!(
                            "{} writes {glob:?}, but {other:?} gives its other sub-branches to others: a GCS access boundary cannot grant {glob:?}'s intents, reflog and drafts without theirs; add a rule \"{lit}/*\" that {} may write, or use pail serve",
                            id.principal,
                            id.principal
                        );
                    }
                }
                for kind in BRANCH_KINDS {
                    let mut cond = if exact && kind == "refs/" {
                        format!("resource.name == '{base}refs/{lit}'")
                    } else if exact {
                        format!("resource.name.startsWith('{base}{kind}{lit}/')")
                    } else {
                        format!("resource.name.startsWith('{base}{kind}{lit}')")
                    };
                    let excluded = if exact && kind != "refs/" {
                        &sub_excluded
                    } else {
                        &excluded
                    };
                    for (olit, oexact) in excluded {
                        let ex = if *oexact && kind == "refs/" {
                            format!("resource.name == '{base}refs/{olit}'")
                        } else if *oexact {
                            format!("resource.name.startsWith('{base}{kind}{olit}/')")
                        } else {
                            format!("resource.name.startsWith('{base}{kind}{olit}')")
                        };
                        cond = format!("{cond} && !({ex})");
                    }
                    grants.push(format!("({cond})"));
                }
            }
            // A writer's lease: written, refreshed and deleted while it writes.
            grants.push(format!("(resource.name.startsWith('{base}locks/shared-'))"));
            // STS rejects long conditions (measured 2026-10: 664 characters accepted, 856 not),
            // so pack the grants into as few rules as fit a conservative budget.
            let mut chunk = String::new();
            for g in grants {
                if !chunk.is_empty() && chunk.len() + 4 + g.len() > CONDITION_BUDGET {
                    rules.push(rule("objectAdmin", std::mem::take(&mut chunk)));
                }
                if g.len() > CONDITION_BUDGET {
                    bail!(
                        "a branch rule's condition is too long for a GCS access boundary ({} characters): use fewer protected patterns under one glob",
                        g.len()
                    );
                }
                chunk = if chunk.is_empty() {
                    g
                } else {
                    format!("{chunk} || {g}")
                };
            }
            if !chunk.is_empty() {
                rules.push(rule("objectAdmin", chunk));
            }
        }
        if id.is_any(&self.gc) {
            let content: Vec<String> = CONTENT
                .iter()
                .chain(&["locks/exclusive-"])
                .map(|c| format!("resource.name.startsWith('{base}{c}')"))
                .collect();
            rules.push(rule("objectAdmin", content.join(" || ")));
        }
        if id.is_any(&self.admins) {
            rules.push(rule(
                "objectAdmin",
                format!("resource.name == '{base}HEAD'"),
            ));
        }
        if rules.is_empty() {
            bail!("{} may not access this repository", id.principal);
        }
        if rules.len() > MAX_BOUNDARY_RULES {
            bail!(
                "this policy needs {} access-boundary rules for {}; GCS allows {MAX_BOUNDARY_RULES}",
                rules.len(),
                id.principal
            );
        }
        Ok(json!({"accessBoundary": {"accessBoundaryRules": rules}}))
    }
}

/// Exchange `source_token` (a credential with access to the bucket: the broker's) for one
/// limited by `boundary`, at Google's Security Token Service. Returns (token, expires_at).
pub async fn gcs_downscope(source_token: &str, boundary: &Value) -> Result<(String, u64)> {
    let form = url::form_urlencoded::Serializer::new(String::new())
        .append_pair(
            "grant_type",
            "urn:ietf:params:oauth:grant-type:token-exchange",
        )
        .append_pair(
            "subject_token_type",
            "urn:ietf:params:oauth:token-type:access_token",
        )
        .append_pair(
            "requested_token_type",
            "urn:ietf:params:oauth:token-type:access_token",
        )
        .append_pair("subject_token", source_token)
        .append_pair("options", &boundary.to_string())
        .finish();
    let resp = reqwest::Client::new()
        .post("https://sts.googleapis.com/v1/token")
        .header("content-type", "application/x-www-form-urlencoded")
        .body(form)
        .send()
        .await
        .context("calling Google STS")?;
    let status = resp.status();
    let body: Value = serde_json::from_slice(&resp.bytes().await?).unwrap_or_default();
    if !status.is_success() {
        bail!("STS refused the exchange ({status}): {body}");
    }
    let token = body["access_token"]
        .as_str()
        .context("STS returned no token")?
        .to_string();
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)?
        .as_secs();
    Ok((token, now + body["expires_in"].as_u64().unwrap_or(3600)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_pattern_has_one_star_at_its_end() {
        let parse = |glob: &str| {
            let doc = serde_json::json!({"version": 1, "branches": {glob: {"writers": ["x"]}}});
            Policy::parse(doc.to_string().as_bytes())
        };
        for good in ["main", "release/*", "*", "é", "é*"] {
            assert!(parse(good).is_ok(), "{good}");
        }
        for bad in ["", "a*b", "**", "*é"] {
            assert!(parse(bad).is_err(), "{bad}");
        }
    }

    fn policy() -> Policy {
        Policy::parse(
            br#"{"version":1,"admins":["role:admin"],"gc":["role:gc"],"branches":{
                "main":{"writers":["lander"],"approvals":1,"required_checks":["test"]},
                "release/*":{"writers":["lander"],"approvals":2},
                "_policy":{"writers":["role:admin"]},
                "*":{"writers":["*"]}}}"#,
        )
        .unwrap()
    }

    #[test]
    fn decisions() {
        let p = policy();
        let alice = Identity::new("user:alice", &[]);
        let lander = Identity::new("lander", &[]);
        let admin = Identity::new("user:root", &["role:admin".into()]);
        let w = |id: &Identity, key: &str| p.decide(id, Op::Write, key).allow;
        assert!(!w(&alice, "refs/main"));
        assert!(!w(&alice, "refs/release/2026"));
        assert!(
            !w(&alice, "intents/main/0001-ab.json"),
            "no combining into a protected branch"
        );
        assert!(!w(&alice, "refs/_policy"));
        assert!(
            w(&alice, "refs/pr/hello")
                && w(&alice, "intents/pr/hello/1.json")
                && w(&alice, "refs/alice/wip")
        );
        assert!(w(&alice, "commits/abc") && w(&alice, "packs/x.pack"));
        assert!(
            !w(&alice, "drafts/main/w1") && w(&lander, "drafts/main/w1"),
            "a draft of a branch is its writers'"
        );
        assert!(w(&alice, "drafts/pr/a/b/w1") && !w(&alice, "drafts/release/2026/w1"));
        assert!(!p.decide(&alice, Op::Delete, "packs/x.pack").allow);
        assert!(!p.decide(&lander, Op::Delete, "packs/x.pack").allow);
        assert!(
            p.decide(
                &Identity::new("svc", &["role:gc".into()]),
                Op::Delete,
                "packs/x.pack"
            )
            .allow
        );
        assert!(w(&lander, "refs/main") && w(&lander, "refs/release/2026"));
        assert!(w(&admin, "refs/_policy") && w(&admin, "HEAD") && !w(&alice, "HEAD"));
        assert!(p.decide(&alice, Op::Read, "refs/main").allow);
        assert!(p.is_protected("main") && p.is_protected("release/x") && !p.is_protected("pr/x"));
        assert_eq!(p.rule_for("release/2026").unwrap().0, "release/*");
        assert_eq!(p.rule_for("main").unwrap().1.required_checks, vec!["test"]);
        let strict =
            Policy::parse(br#"{"version":1,"branches":{"main":{"writers":["lander"]}}}"#).unwrap();
        assert!(
            !strict.decide(&alice, Op::Write, "refs/feature").allow,
            "unnamed branches are writable by nobody"
        );
        assert!(Policy::parse(br#"{"version":1,"branches":{"a*b":{"writers":["*"]}}}"#).is_err());
    }

    /// Sub-branches an exact pattern's prefix would cover are left out of its grant, and a
    /// policy a prefix cannot encode is refused with what to change.
    #[test]
    fn an_exact_pattern_does_not_grant_others_sub_branches() {
        let p = Policy::parse(
            br#"{"version":1,"branches":{"main":{"writers":["bob"]},"main/x":{"writers":["alice"]},"*":{"writers":["*"]}}}"#,
        )
        .unwrap();
        let b = p
            .gcs_boundary(&Identity::new("bob", &[]), "bkt", "app")
            .unwrap()
            .to_string();
        let base = "projects/_/buckets/bkt/objects/app/";
        assert!(b.contains(&format!(
            "resource.name.startsWith('{base}drafts/main/') && !(resource.name.startsWith('{base}drafts/main/x/'))"
        )));
        assert!(b.contains(&format!("resource.name == '{base}refs/main'")));
        // main/<anything else> is everyone's under `*`, so bob's grant may cover it; under a
        // `*` that is not bob's, it may not, and no prefix says "main but not main/…".
        let p = Policy::parse(
            br#"{"version":1,"branches":{"main":{"writers":["bob"]},"*":{"writers":["group:eng"]}}}"#,
        )
        .unwrap();
        let e = p
            .gcs_boundary(&Identity::new("bob", &[]), "bkt", "app")
            .unwrap_err()
            .to_string();
        assert!(
            e.contains(r#"add a rule "main/*" that bob may write"#),
            "{e}"
        );
        // `main/*`'s prefix covers main's own objects.
        let p = Policy::parse(
            br#"{"version":1,"branches":{"main":{"writers":["bob"]},"main/*":{"writers":["alice"]}}}"#,
        )
        .unwrap();
        let e = p
            .gcs_boundary(&Identity::new("alice", &[]), "bkt", "app")
            .unwrap_err()
            .to_string();
        assert!(e.contains(r#"let alice write "main" too"#), "{e}");
    }

    /// Evaluates a boundary condition as GCS would, for the subset `gcs_boundary` writes:
    /// `||`, `&&`, `!`, parentheses, `resource.name.startsWith('…')` and `resource.name == '…'`.
    /// Anything else (the listing attribute) is false.
    fn holds(expr: &str, name: &str) -> bool {
        fn or(s: &mut &str, name: &str) -> bool {
            let mut v = and(s, name);
            while let Some(rest) = s.trim_start().strip_prefix("||") {
                *s = rest;
                v |= and(s, name);
            }
            v
        }
        fn and(s: &mut &str, name: &str) -> bool {
            let mut v = unary(s, name);
            while let Some(rest) = s.trim_start().strip_prefix("&&") {
                *s = rest;
                v &= unary(s, name);
            }
            v
        }
        fn quoted(s: &mut &str) -> String {
            let (lit, rest) = s.split_once('\'').unwrap();
            *s = rest;
            lit.to_string()
        }
        fn unary(s: &mut &str, name: &str) -> bool {
            *s = s.trim_start();
            if let Some(rest) = s.strip_prefix('!') {
                *s = rest;
                return !unary(s, name);
            }
            if let Some(rest) = s.strip_prefix('(') {
                *s = rest;
                let v = or(s, name);
                *s = s.trim_start().strip_prefix(')').unwrap();
                return v;
            }
            if let Some(rest) = s.strip_prefix("resource.name.startsWith('") {
                *s = rest;
                let p = quoted(s);
                *s = s.strip_prefix(')').unwrap();
                return name.starts_with(&p);
            }
            if let Some(rest) = s.strip_prefix("resource.name == '") {
                *s = rest;
                return name == quoted(s);
            }
            // api.getAttribute('…', '').startsWith('…'): skip to the end of the call.
            let end = s.find(")').startsWith('").unwrap();
            *s = &s[end + 2..];
            *s = s.strip_prefix(".startsWith('").unwrap();
            quoted(s);
            *s = s.strip_prefix(')').unwrap();
            false
        }
        let mut s = expr;
        let v = or(&mut s, name);
        assert!(s.trim().is_empty(), "unparsed: {s:?} in {expr}");
        v
    }

    /// Across every policy over a few overlapping patterns, a token never lets its holder
    /// write a branch object (ref, intent, reflog entry, draft) of someone else's branch that
    /// `decide` refuses them.
    #[test]
    fn a_token_never_writes_a_branch_object_decide_refuses() {
        let patterns = [
            "main",
            "main/x",
            "main/*",
            "m*",
            "*",
            "release/*",
            "release/x",
        ];
        let branches = [
            "main",
            "main/x",
            "main/x/y",
            "main/y",
            "main/y/z",
            "m",
            "mx",
            "release",
            "release/x",
            "release/x/y",
            "release/y",
        ];
        let callers = [Identity::new("alice", &[]), Identity::new("bob", &[])];
        let base = "projects/_/buckets/b/objects/r/";
        let (mut minted, mut refused) = (0, 0);
        for choice in 0..4usize.pow(patterns.len() as u32) {
            // Each pattern: absent, alice's, bob's, or both's.
            let mut branches_rules = BTreeMap::new();
            let mut c = choice;
            for p in patterns {
                let writers = match c % 4 {
                    0 => None,
                    1 => Some(vec!["alice".to_string()]),
                    2 => Some(vec!["bob".to_string()]),
                    _ => Some(vec!["alice".to_string(), "bob".to_string()]),
                };
                c /= 4;
                if let Some(writers) = writers {
                    branches_rules.insert(
                        p.to_string(),
                        BranchRule {
                            writers,
                            ..Default::default()
                        },
                    );
                }
            }
            let p = Policy {
                version: 1,
                readers: everyone(),
                admins: vec![],
                gc: vec![],
                branches: branches_rules,
            };
            for id in &callers {
                let b = match p.gcs_boundary(id, "b", "r") {
                    Ok(b) => b,
                    Err(e) => {
                        let e = e.to_string();
                        assert!(
                            e.contains("cannot grant") || e.contains("may not access"),
                            "{e}"
                        );
                        refused += 1;
                        continue;
                    }
                };
                minted += 1;
                let writes: Vec<String> = b["accessBoundary"]["accessBoundaryRules"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .filter(|r| r["availablePermissions"][0] != "inRole:roles/storage.objectViewer")
                    .map(|r| {
                        r["availabilityCondition"]["expression"]
                            .as_str()
                            .unwrap()
                            .to_string()
                    })
                    .collect();
                for branch in branches {
                    for kind in BRANCH_KINDS {
                        let key = if kind == "refs/" {
                            format!("refs/{branch}")
                        } else {
                            format!("{kind}{branch}/w1")
                        };
                        let name = format!("{base}{key}");
                        // A branch nobody may write has nobody to mislead: no one publishes,
                        // combines or reads a reflog of it as theirs.
                        let someones = callers.iter().any(|o| p.decide(o, Op::Write, &key).allow);
                        if someones && writes.iter().any(|e| holds(e, &name)) {
                            assert!(
                                p.decide(id, Op::Write, &key).allow,
                                "{}'s token writes {key}, which decide refuses, under {:?}",
                                id.principal,
                                p.branches
                                    .iter()
                                    .map(|(g, r)| (g, &r.writers))
                                    .collect::<Vec<_>>()
                            );
                        }
                    }
                }
            }
        }
        // Refusals are the policies a prefix cannot encode (a caller sharing `main` and
        // `main/*` with someone else), or callers who may not even read.
        assert!(minted > 10_000, "minted {minted}, refused {refused}");
    }

    #[test]
    fn boundaries_encode_the_same_rules() {
        let p = policy();
        let b = p
            .gcs_boundary(&Identity::new("user:alice", &[]), "bkt", "team/app")
            .unwrap();
        let rules = b["accessBoundary"]["accessBoundaryRules"]
            .as_array()
            .unwrap();
        assert!(rules.len() >= 3 && rules.len() <= MAX_BOUNDARY_RULES);
        assert!(rules.iter().all(|r| {
            r["availabilityCondition"]["expression"]
                .as_str()
                .unwrap()
                .len()
                <= CONDITION_BUDGET
        }));
        let refs: String = rules[2..]
            .iter()
            .map(|r| {
                r["availabilityCondition"]["expression"]
                    .as_str()
                    .unwrap()
                    .to_string()
            })
            .collect::<Vec<_>>()
            .join(" || ");
        let base = "projects/_/buckets/bkt/objects/team/app/";
        assert!(refs.contains(&format!("resource.name.startsWith('{base}refs/')")));
        assert!(refs.contains(&format!("!(resource.name == '{base}refs/main')")));
        assert!(refs.contains(&format!(
            "!(resource.name.startsWith('{base}refs/release/'))"
        )));
        assert!(refs.contains(&format!(
            "!(resource.name.startsWith('{base}intents/main/'))"
        )));
        assert!(refs.contains(&format!("!(resource.name == '{base}refs/_policy')")));
        assert!(refs.contains(&format!("resource.name.startsWith('{base}drafts/')")));
        assert!(refs.contains(&format!(
            "!(resource.name.startsWith('{base}drafts/main/'))"
        )));
        let lander = p
            .gcs_boundary(&Identity::new("lander", &[]), "bkt", "team/app")
            .unwrap();
        let expr = lander["accessBoundary"]["accessBoundaryRules"].to_string();
        assert!(expr.contains(&format!("resource.name == '{base}refs/main'")));
        assert!(expr.contains(&format!("resource.name.startsWith('{base}drafts/main/')")));
        assert!(
            p.gcs_boundary(&Identity::new("user:mallory", &[]), "bkt", "x")
                .is_ok(),
            "readers include everyone here"
        );
    }
}
