# pail for Go

`github.com/ArchAstro/pail/go` reads and writes pail repositories from Go. It writes
the formats the Rust pail writes, byte for byte where it matters (commit ids, page hashes,
chunk boundaries), so a Go service and the `pail` CLI can read what the other wrote. Writing
from Go to a bucket that Rust also writes or runs gc on is not safe yet: see "Not ported yet"
below.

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

Not ported yet: write leases and intents (so a Go writer must not share a bucket with a
running Rust gc or with Rust writers that publish intents), rewrites, gc and drafts. The Go
commit path is not checked against the Quint models yet.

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

## How it is checked

- **Store contract.** `store/store_refinement_test.go` runs every backend through the
  scenarios of `verify/store_spec.qnt`, the model the Rust backends are checked against:
  the same objects, versions and replies after every call. It runs memory and file stores
  always, `gs://` against `pail-gcs-emulator` (`PAIL_GCS_EMULATOR`), and any URLs in
  `PAIL_TEST_STORES` (CI: S3 on moto).
- **Branch policy.** `policy/policy_refinement_test.go` runs `Parse`, `Decide` and
  `RequestOp` through `verify/policy_scenarios.qnt`, as `tests/policy_refinement.rs` does
  for Rust.
- **Rust and Go on one bucket.** `interop_test.go` has the `pail` CLI (`PAIL_BIN`) write
  every kind of file and checks that Go reads each back and re-encodes every page and commit
  to the same hash; then Go writes a commit with packs, chunks and a change list and
  `pail cat`, `log` and `show` read it. `commit_test.go` has the CLI read, log, show and
  clone a commit that `CommitChanges` wrote.

The generated files (`*_gen_test.go`, `*-refinements.json`) come from `verify/`
(`npm run compile`); do not edit them.

```sh
cargo build --release --bin pail --bin pail-gcs-emulator
cd go && PAIL_BIN=../target/release/pail PAIL_GCS_EMULATOR=../target/release/pail-gcs-emulator go test ./...
```

In CI (`CI` set), a test whose binary or store is missing fails instead of skipping.
