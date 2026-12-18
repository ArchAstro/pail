# Comparing two Pail builds

`pail-bench` measures repository scenarios against Git. These checks answer a different question: can two released **executables** share one repository, and how expensive is the same work in each? The original CLI is Rust. The standalone Go gateway is only a reference for `pail s3`, which the original CLI did not have.

See the [measured baseline](regression-results.md) for the first paired S3 run, the 3,300,201-reference fixture and the longer local memory test. CI rebuilds both revisions on the same runner rather than using absolute times from a different host.

## Automatic check

The Linux test job builds the pull request base (or previous push) and candidate in separate target directories, on the same runner with the same compiler. No cloud account, network store or Go installation is needed for the comparison. The `binary-comparison` artifact holds per-operation samples and both executable hashes. A failed step blocks a green CI job; whether a green job is required to merge is a repository setting.

1. Run the signed client contract (`scripts/s3-compat.py`), including a 65 MiB upload and late corruption. A failed assertion stops the job.
2. Compare four pairs of CLI runs, alternating the order. Each starts with a fresh store and the same deterministic 2 MiB file, author and dates. Exclude one warm-up, then time 20 fresh checkouts, small edits, stages and commits. Check file bytes after each checkout. The other binary must read the result and write back a change, then the first must read both the new content and the old revision. Identical inputs must produce identical tip IDs.
3. Keep the gateway running across windows. Each client updates its own 32 KiB key, reads the entire change, and requests 4 KiB of a shared 6 MiB file. Verify both responses. Exclude two warm-up cycles per client. When the base provides `s3`, compare both native binaries. Otherwise run the new endpoint alone: a missing reference is **not** a performance comparison.

A correctness failure is always an error. The initial slowdown guard fails on any metric outside its limit in at least 75% of paired windows: p95 latency above 1.50× (whole cycle, GET and range GET) or 1.20× for PUT in native gateway pairs, CPU per operation or peak RSS above 1.30×, or throughput below 0.75×. More logical store calls per CLI edit in any pair, or missing traces, also fail. These are review thresholds for shared runners, not statistical confidence intervals or service objectives. If a check fails, inspect the paired samples and repeat on a quiet machine before attributing a cause. Do not use a noisy failure to silently move the baseline.

## Reproduce on Linux

Use Python 3.11+, boto3, GNU `time` and `timeout`. Set `before` and `after` to the paths of release binaries built with `cargo build --release --locked --bin pail` from their respective checkouts.

```sh
python3 scripts/regression.py "$before" "$after" --out regression.json
python3 scripts/s3-compat.py --pail "$after"
python3 scripts/gateway-bench.py "$after" --previous "$before" --out gateway.json
```

For a base without `s3`, omit `--previous`. For a separate Go executable pass `--oracle /path/to/pail-s3` instead. This reports differences, not a release gate between different implementations. A longer run uses `--clients 4 --rounds 10 --count 40` (1,600 verified cycles per server). Use `--rounds 6 --count 20` for the paired CLI run.

**Optional real S3:** append `--scratch-bucket NAME` to either benchmark, never the compatibility script. Only use a dedicated disposable bucket with scoped credentials. Each run creates a unique namespace under `upstream/` and `candidate/` for the CLI or `go/`, `previous/` and `rust/` for gateways. This incurs requests and storage charges. Benchmarks **do not delete** data; clean up all object versions after checking results. To measure backend traffic independently, enable S3 request metrics on those prefixes in advance and allow for delivery delay. CI does not provision infrastructure or run the multi-million-reference fixture.

## Units and limits

- CLI `ops_s` counts edit cycles per second of measured work (excludes verification and cleanup). CPU is user plus system time including launchers. Peak KiB is the largest single child measured by GNU time, not the sum across processes. `PAIL_TRACE_STORE` counts repository operations, not wire retries or pages of a paginated response.
- Gateway `ops_s` counts complete three-request cycles per wall second. `samples` are `[PUT, GET, range GET]` milliseconds. CPU and resident memory come from the server's Linux `/proc` counters, not the client. Peak is a process high-water mark since startup, not a per-window allocation. The two servers take turns, so distinguish active measurement time from process lifetime.
- The small default workload catches large, repeated changes; it is not a soak test. For capacity decisions repeat longer runs with production-like data, independent hosts and isolated storage. A small timing difference on a single machine is not a speed guarantee.
