# The stored format

What a pail repository looks like in its bucket, and how to change it. This is **format 1**. The Rust pail (`src/`) and the Go library (`go/`) both read and write it, and a small bucket in it is kept in [`format/v1`](../format/v1): tests in both languages fail if a change alters what they read from it or write for the same content.

## Objects

Keys are relative to the repository's prefix. Hashes are BLAKE3-256, written as 64 lowercase hex digits.

| Key | Body | Changes |
|---|---|---|
| `HEAD` | JSON: the default branch | overwritten |
| `refs/<branch>` | JSON: the commit a branch is at | compare-and-swap |
| `commits/<hash>` | JSON: a commit | never |
| `pages/<hash>` | zstd of a manifest page | never |
| `packs/<hash>.pack` | files of 65 bytes to 1 MiB, back to back | never |
| `chunks/<hash>` | a piece of a larger file | never |
| `reflog/<branch>/<id>` | JSON: a rewrite of a branch | never |
| `intents/<branch>/<id>.json` | JSON: a commit waiting to be landed | deleted when landed |
| `drafts/<branch>/<id>` | JSON: unpublished changes | compare-and-swap |
| `locks/shared-<nanos>-<rand>`, `locks/exclusive-<nanos>-<rand>` | JSON: a writer's lease, gc's lease | rewritten to refresh |
| `locks/format-<n>` | the bucket's format, if not 1 | never |

A `file://` store also keeps a `.lock` file at its root, which is not an object.

Branch names are ASCII letters, digits and `-_./`, with no empty, `.` or `..` segment. No new branch or draft has `.tmp` in its name, and no new branch starts with `refs/`: `pail gc` up to 0.1.1 does not see them, and deletes what only they reach.

Paths are UTF-8, relative, with `/` between segments, no NUL, and no segment that is empty, `.`, `..`, or (in any case) `.git` or `.pail`. Trees from before that was checked can have one, so a reader must not write it to disk, and a writer may change or delete it but not add one. A tree never has a file at `a` and another below `a/`.

Objects that never change are written create-if-absent before anything names them. `gc` deletes the ones nothing reaches. It starts from `refs/`, `reflog/` and the open and sealed `drafts/`, and sweeps `commits/`, `pages/`, `packs/` and `chunks/`.

## Checksums

| What | Named by the hash of | Checked |
|---|---|---|
| Commit | its stored bytes | on every read from the bucket |
| Page | the page before compression | on every read from the bucket |
| Chunk | the piece before compression | on every read |
| File | its bytes (in its manifest entry) | on every read |
| Pack | the whole object | by `pail fsck --contents`; a normal read takes a range, and checks the file in it |
| `HEAD`, refs, rewrite records, intents, drafts, leases | no hash | a ref's copy of its commit's `root` and `generation` by `pail fsck` |

So a commit's id covers its whole tree and all its history. The objects that change have no checksum of their own.

## Manifest pages

A commit's tree is a list of entries sorted by path (by UTF-8 bytes), cut into pages. Numbers are LEB128 varints, unsigned and at most 64 bits; `bytes` is a varint length and that many bytes.

```text
page     = "PG" version:u8(1) level:u8 body
leaf     (level 0)   npacks:varint  pack-hash[32]*  n:varint  entry*
entry    = shared:varint suffix:bytes  kind:u8  size:varint  hash[32]  loc
kind     = 0 file | 1 executable | 2 symlink (its content is the target)
loc      = 0 content:bytes
         | 1 pack-index:varint offset:varint stored-length:varint
         | 2 n:varint (chunk-hash[32] length:varint)*
node     (level ≥ 1)  n:varint  child*
child    = shared:varint suffix:bytes  hash[32]  files:varint  bytes:varint
```

`shared` is how many bytes a path or key has in common with the one before it on the page. A child's key is the last path under it. The pack table lists packs in the order entries first name them.

**Where pages end.** A page ends after a key `k` at level `l` if the first four bytes of `BLAKE3(l:u8 ‖ k)`, as a little-endian `u32`, are less than `(2³²−1) / target` (integer division). The target is 512 at level 0 and 256 above. Levels are added until one page is left. The same entries therefore always make the same pages and the same root. The empty tree is one empty leaf, which need not be stored: every reader knows its hash.

**What a writer must write, and a reader may meet.** There is one encoding of a page: shortest varints, the longest shared prefix, only packs that are used, entries in order and once each, nothing after the last. Both languages refuse entries out of order, and Go also refuses trailing bytes. Not every reader checks every rule, so a writer must not rely on it.

## File contents

A symlink or a file of at most 64 bytes is stored in its entry. A file under 1 MiB goes into a pack, and a larger one into chunks. A stored blob is `codec:u8` (0 raw, 1 zstd) then the data.

```text
pack     = blob*  footer  footer-length:u32le  "PAILPK1\0"
footer   = n:varint (content-hash[32] offset:varint stored-length:varint size:varint)*
```

Chunks are cut with FastCDC (the 2020 version, 256 KiB minimum, 1 MiB average, 4 MiB maximum).

How something is compressed is not part of the format. The Rust and Go encoders make different bytes, so the same files packed by each get packs of different names, and so different page and commit ids. Trees of only inline and chunked files are the same from both. A chunk or page may be stored with either's bytes; the first one stays.

## JSON objects

Written without spaces, with keys in the order below, and fields marked `?` left out when empty. Strings are UTF-8 and escape only what JSON requires (`"`, `\` and control characters), so a commit's bytes, and its id, are the same from either language. A reader ignores fields it does not know, refuses a known field given twice, and refuses a missing one unless it is marked `?`. Null is written only where `|null` says so. Hex is lowercase.

```text
HEAD      {branch}
ref       {commit, root?, generation?, recent?: [{intent, commit}], epoch?, rewrite?}
commit    {parent|null, root, generation, files, bytes, author, author_date, committer,
           committer_date, message, meta?: {string: string}, changes?: {path: {old?: state, new?: state}}}
state     {k: "f"|"x"|"l", s: size, h: hash, l?: {i: hex} | {p: [pack, offset, length]} | {c: [[chunk, length], …]}}
rewrite   {old, new, epoch, prev?, op?, by?, date?, map?: {commit: commit|null}}
intent    {id, base|null, puts: hex of a leaf page, deletes: [path], reloc_from?, reloc_to?,
           fields: {author, author_date, committer, committer_date, message, meta}}
draft     {nonce, rev, base?, changes: {path: state|null}, state, seal?, commit?, seals}
lease     {kind: "shared"|"exclusive", pid}
```

- `generation` is the commit's depth: 0 for the first commit, its parent's plus 1 for the rest.
- `recent` keeps the last 512 intents landed on the branch, newest last, so that none lands twice.
- `epoch` counts rewrites of the branch, and `rewrite` names the latest record in `reflog/`. The oldest rewrite records have no `epoch`, which reads as 0.
- A date is `<unix seconds> <±hhmm>`.

What the leases, intents and rewrites mean is in [`verify/README.md`](../verify/README.md).

## Versions

A version is said in two places. Nothing in format 1 says one, so buckets made before this existed are format 1 as they are.

- **In an object**, so that it is never misread. Any JSON object may have `"format": n`. A page has its version byte. A pail that does not know the number stops with "written by a newer pail; upgrade". Go returns `ErrFormat`, and Rust `UnsupportedFormat`.
- **In the bucket**, so that an old pail does not write to it or collect it. `locks/format-<n>` marks the whole bucket. Every writer and `gc` already list `locks/` when they take a lease, so looking costs no request. The marker never expires.

`gc` also stops if any ref, rewrite record or draft is in a format it does not know: skipping one would delete what it names.

Pail binaries from before these checks (0.1.1 and earlier, and Go library versions without `ErrFormat`) look at neither. See step 5.

### What needs a new format

| Change | New format? |
|---|---|
| A field that old readers can ignore and old writers can drop | No |
| A field that must be kept, or that changes what others mean | Yes |
| A new kind of key that keeps objects alive (a new root for `gc`) | Yes, with the bucket marker |
| A new codec, location, file kind or page layout | Yes, with the bucket marker |
| Page or chunk boundaries, inline or pack sizes | Yes: the same files would get different names |
| Compression level or library | No |
| A new kind of immutable object | Yes, and under a prefix of its own: `gc` up to 0.1.1 deletes any key it does not know under `commits/`, `pages/`, `packs/` and `chunks/` |

An old writer drops fields it does not know when it moves a ref. Do not rely on a field surviving that without a new format.

### How to change it

1. Raise `FORMAT` in `src/format.rs` and `Format` in `go/format.go`. Keep reading every older format.
2. Write `"format": n` in each JSON object whose meaning changed, and raise the page version if pages did.
3. Add `format/v<n>` with a new golden bucket, and keep the old ones and their tests. Update this document.
4. Upgrade a bucket under gc's exclusive lease: wait until no writer holds a lease, write `locks/format-<n>`, then release. Every writer that starts later sees the marker, so no old writer is left running. Objects already there do not need rewriting. Branch policy lets nobody write the marker through `pail serve`, so this takes direct access to the bucket.
5. To keep out binaries from before these checks, also write refs that they cannot parse, for example without a top-level `commit`. They then stop with an error instead of writing or collecting.

Step 4 has no command yet, because there is no format 2 to upgrade to.
