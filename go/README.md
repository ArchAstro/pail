# pail for Go

`github.com/ArchAstro/pail/go` reads and writes pail repositories from Go. A Go service and
the `pail` CLI can share one bucket: the library writes the formats the Rust pail writes,
byte for byte where it matters (commit ids, page hashes, chunk boundaries).

| Package | What it has |
|---|---|
| `store` | The bucket: `Open("gs://b/p" \| "s3://b/p" \| "file:///dir" \| "memory://")`, reads, ranged reads, create-only writes, compare-and-swap, delete, list. Per-caller credentials through `CredentialSource`. |
| `pail` | Hashes, blobs, packs, chunking, manifest pages, commits and refs; `Repo` reads refs, history, trees, diffs and files, checking every object against its hash. |
| `policy` | Branch policy: `Load` a repository's `policy.json`, `Decide` a request, `RequestOp` for a proxy. |

`Repo.CommitChanges` publishes a commit: it stores the files (inline, packed, or chunked, as
the Rust pail does), the pages and the commit, then swaps the branch ref. If the ref moved and
no changed path overlaps the commits in between, it replays the edits on the new head;
otherwise it returns a `*ConflictError` (`errors.Is(err, pail.ErrConflict)`). `Init`,
`CreateBranch`, `DeleteBranch` and `IsAncestor` cover the rest of a simple writer.

Go writers, Rust writers and `pail gc` can share a bucket. `CommitChanges` and `CreateBranch`
hold a write lease, so gc deletes nothing they use, and wait up to `Repo.LeaseWait` for a gc
that is already running (`ErrGCRunning`). Writers that contend for a branch publish intents,
and whoever wins the next swap lands everyone's, in either language.

`WalkWorkingCopy(root, fn)` lists a directory's files the way the CLI's `status` and `add -A`
see a working copy: it skips what `.pailignore`, `.ignore`, `.gitignore` and
`.git/info/exclude` ignore, and `.git` and `.pail`. A Go writer that commits a directory walks
it with this, so it commits what the CLI would. The one difference: the CLI also reads the
user's global Git excludes file, and Go reads none. The rules are in the README's "Ignored
files".

Not ported yet: rewrites, landing stacks, gc and drafts.

```go
repo, err := pail.Open(ctx, "gs://bucket/acme/app", store.Options{Credentials: creds})
ref, _, ok, err := repo.ReadRef(ctx, "main")
c, err := repo.Commit(ctx, ref.Commit)
e, ok, err := repo.Entry(ctx, c.Root, "README.md")
data, err := repo.ReadFile(ctx, e)

next, err := repo.CommitChanges(ctx, "main", ref.Commit,
	map[string]pail.FileEdit{"README.md": {Kind: pail.File, Data: []byte("hi\n")}},
	pail.CommitFields{Message: "Update README", Author: pail.Signature{Name: "Ada", Email: "ada@example.com"}})
```

`Repo.MaxObject` bounds every object a read fetches, for hosts that read repositories they
do not trust.

## Local S3 gateway

[`pail s3`](cmd/pail-s3/README.md) lets a path-style S3 client read one branch or commit
without a checkout. Run `go install ./cmd/pail-s3` here to install the optional command.
Writes are off by default; with `-write`, each PUT or DELETE commits to the chosen branch.

## How it is checked

- **Store contract.** `store/store_refinement_test.go` runs every backend through the
  scenarios of `verify/store_spec.qnt`, the model the Rust backends are checked against:
  the same objects, versions and replies after every call. It runs memory and file stores
  always, `gs://` against `pail-gcs-emulator` (`PAIL_GCS_EMULATOR`), and any URLs in
  `PAIL_TEST_STORES` (CI: S3 on moto).
- **Commits.** `pail_refinement_test.go` runs `CommitChanges` and `CreateBranch` through the
  scenarios of `verify/scenarios.qnt`, one store request at a time, and compares the bucket
  and every writer with the model after each step. The model plays what Go does not have (gc,
  rewrites, landing); `verify/README.md` ("The Go writer") lists what that leaves unchecked.
- **Ignored files.** `ignore_test.go` walks every case of `../tests/ignore_conformance.json`,
  which `tests/cli.rs` also runs through the CLI, and compares `WalkWorkingCopy` with the CLI
  (`PAIL_BIN`) on 200 random trees and rule files.
- **Branch policy.** `policy/policy_refinement_test.go` runs `Parse`, `Decide` and
  `RequestOp` through `verify/policy_scenarios.qnt`, as `tests/policy_refinement.rs` does
  for Rust.
- **Rust and Go on one bucket.** `interop_test.go` has the `pail` CLI (`PAIL_BIN`) write
  every kind of file and checks that Go reads each back and re-encodes every page and commit
  to the same hash; then Go writes a commit with packs, chunks and a change list and
  `pail cat`, `log` and `show` read it. `commit_test.go` has the CLI read, log, show and
  clone a commit that `CommitChanges` wrote. Go and Rust writers also commit to one branch at
  once, and a Rust gc meets a live Go lease.

The generated files (`*_gen_test.go`, `*-refinements.json`) come from `verify/`
(`npm run compile`); do not edit them.

```sh
cargo build --release --bin pail --bin pail-gcs-emulator
cd go && PAIL_BIN=../target/release/pail PAIL_GCS_EMULATOR=../target/release/pail-gcs-emulator go test ./...
```

In CI (`CI` set), a test whose binary or store is missing fails instead of skipping.
