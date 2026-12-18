# Pail reference results: 18 December 2026

## Follow-up: reducing write latency

The [first comparison](#first-comparison) found slower PUTs in the native gateway. The follow-up reran **all three implementations on the same machine**: Go `78f00e4`, previous native `6b85f64` and revised native `cf5c4f7`. Use the concurrent controls below for the comparison, not the older absolute times. The preceding 3.3 million reference study was not repeated for this revision.

| Four-client workload | Go | Previous Rust | Revised Rust |
|---|---:|---:|---:|
| PUT p95, ms | 546.57 | 715.49 | **486.88** |
| Full GET p95, ms | 145.84 | **108.06** | 117.90 |
| Range GET p95, ms | 324.17 | 123.94 | **105.03** |
| Whole cycle p95, ms | 945.54 | 887.65 | **670.21** |
| Verified cycles/s | 5.06 | 5.58 | **6.86** |
| Server CPU ms/cycle | 92.29 | 25.68 | 12.39 |
| Peak resident MiB | 76.21 | 45.78 | 42.61 |

Each long-lived process served 1,600 timed cycles in ten windows after warm-up. Order rotated across windows; only one implementation was timed at a time. Each of four clients wrote 32 KiB to its own key on one branch, read that file and read 4 KiB of a shared 6 MiB file. All 4,800 cycles verified both reads. Fresh CLI processes also verified each final file. Linux x86-64, 12 vCPUs, 22 GiB allocated, Rust 1.100.1 locked release, Go 1.26.12, encrypted versioned S3. Guest CPU steal ranged from 0.2% to 10.5%. These are sample percentiles, not performance guarantees.

Revised PUT p95 fell 32% vs previous Rust and 11% vs Go. It beat the previous Rust build in 10/10 windows and Go in 9/10. **Full GET p95 increased 9% vs previous Rust.** The 550 ms aggregate write target did not hold in every window.

| PUT p95, ms | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Go | 509 | 533 | 514 | 582 | 517 | 552 | 558 | 506 | 667 | 494 |
| Previous Rust | 606 | 696 | 695 | 752 | 655 | 730 | 680 | 741 | 714 | 743 |
| Revised Rust | 458 | 488 | 462 | 449 | 449 | 461 | 461 | 490 | 472 | 567 |

### What changed and why

- A separate `PAIL_TRACE_STORE=1` run showed three reads of the branch per uncontended PUT. The post-upload permission check discarded a snapshot that took a mean 31.8 ms just to fetch the branch across 15 warm writes. Check permission again, but keep the original base. The commit path still reads the current branch and verifies conflicts.
- Previously, a small pack uploaded by itself (41.9 ms mean). Now it uploads with the manifest and commit, using `commit_opts`. Large chunks still stream under the write lease. These means are not additive explanations of a p95 difference.
- Reusing `KnownHead` reduced isolated reads but was inconsistent under contention: one four-window comparison showed PUT p95 increasing from 763 to 843 ms. The final gateway does not use this shortcut.
- Serialize publication in one gateway, not body transfer or read requests. Across eleven four-writer bursts, the previous gateway made 94 conditional branch update attempts for 44 changes. The revised one made 44, with two policy lookups per write in both runs. Logical store calls fell from 825 to 471 in these bursts; these are **not** wire-level request counts for the longer run. Other processes can still race, so conditional publication remains essential. A slow publication can delay the next writer.
- In a diagnostic local run, 2,000 changes left 2,001 pages, 1,991 commits and 2,001 head hints in memory. The server now drops a map once it reaches 256 entries at a safe maintenance point, never during publication. This is not a byte limit. In a separate local run of 10,000 cycles the revised server ended at 33.45 MiB (29.73 after 500; 32.89 after 5,000). The earlier 67.9 MiB result below was on a different run. Neither proves a permanent memory ceiling.

The signed contract now pauses an upload until a chunk is stored, then exercises a conflicting write and a permission withdrawal. Both prevented publication. New stage-specific regression checks caught the original PUT slowdown when replayed on the saved samples, even though total cycle latency improved. [Commands and limits](regression.md).

## First comparison

**The native gateway used less CPU and peak memory and read ranges faster. Writes were slower.** For the original CLI the six paired trials detected no change above the stated CI thresholds. The CLI is not measurably faster across all workloads. In particular, listing a large repository remains slow.

The existing CLI is already Rust. I built upstream `6de012b` and candidate `6b85f64` from source with Rust 1.100.1 and the same release profile, using each revision's lockfile. For the new endpoint I compared the standalone Go implementation at `78f00e4` (Go 1.26.12) to that same candidate. The subsequent benchmark commits did not change the executable.

One Linux x86-64 VM, 12 vCPUs and 20 GiB allocated, remote versioned S3 with SSE-KMS. Each pair ran on that machine, alternating order, with the same input bytes and edits. Times in ms are **p50 / p95 / p99**. No customer data. This is one synthetic baseline, not a general speed guarantee.

## Existing CLI: six paired runs

20 measured edits after one warm-up per run. Each edit cloned a 2 MiB file, changed a small counter and staged and committed it. Both binaries read, modified and reopened the other binary's history. The final commit IDs matched in all six pairs.

| Metric | Original Rust | Candidate Rust |
|---|---:|---:|
| Successful edits | 120 | 120 |
| Checkout through commit (ms) | 525.2 / 580.7 / 605.8 | 515.5 / 571.2 / 618.7 |
| Edits/s | 1.907 | 1.917 |
| CPU ms/edit | 107.71 | 107.34 |
| Largest single CLI process (MiB) | 23.59 | 24.00 |
| Logical store calls, measured edits only | 1,680 | 1,680 |
| S3 requests, whole run¹ | 1,686 | 1,686 |

## Scale: 3,300,201 names in 201 repositories

The fixture had 100 repositories × 11,001 references (1,000 branches with 10 aliases each, plus main), 100 × 20,001 (10,000 branches with one alias each, plus main) and one × 200,001 (100,000 branches with one alias each, plus main). One native main and one branch per repository; 3,299,799 additional names were create-only copies of native ref records. These were 1.2 million working branches, 2.1 million **mutable aliases**, and 201 mains, not millions of independent histories. Both clients used the same populated stores and separate branch names with the same starting commit. New edits used the real CLI. This tests namespace scale and shared physical storage, not independent cold buckets.

Fixture creation required 29,496 application retries and ended with zero unresolved names. This setup time and its requests are excluded from the comparison.

59 alternating workload pairs, 1/10/100 clients, fresh workspaces, a 32 KiB binary and a small text file. Read-only operations timed checkout. Each save included checkout, edit, stage and commit. The opposite build reopened **3,366/3,366** saved revisions by ID. All **1,683** matched changes produced identical IDs. Enumeration reconciled all names against creation receipts and changed tips, not a content fetch of every unchanged file.

| Metric | Original Rust | Candidate Rust |
|---|---:|---:|
| Read successes | 500 | 500 |
| Read (ms) | 661.0 / 806.2 / 823.2 | 676.8 / 825.5 / 853.2 |
| Read operations/s | 120.46 | 116.01 |
| Read CPU ms/op | 70.53 | 71.10 |
| Read peak process MiB | 16.79 | 17.28 |
| Read logical store calls | 2,500 | 2,500 |
| Save successes | 1,683 | 1,683 |
| Save (ms) | 1,529.3 / 8,733.7 / 9,799.0 | 1,585.8 / 5,311.8 / 6,179.9 |
| Save operations/s | 19.75 | 21.80 |
| Save CPU ms/op | 317.51 | 278.87 |
| Save peak process MiB | 17.72 | 18.50 |
| Save logical store calls | 20,196 | 20,196 |
| 11,001 refs: save p95 at 100 clients (ms) | 1,823.6 | 1,823.9 |
| 20,001 refs: save p95 at 100 clients (ms) | 9,619.5 | 5,990.3 |
| 200,001 refs: save p95 at 100 clients (ms) | 1,915.6 | 2,119.8 |
| List 200,001 names once (s) | 138.45 | 151.84 |
| List peak process MiB | 363.40 | 350.48 |

The aggregate is skewed by host contention: time lost to the hypervisor reached 62.5% of guest CPU time in one window. Across the 15 matched 100-writer windows, the median candidate/original changes were **-0.6% p95**, **+1.3% throughput**, **+0.9% CPU/edit**, **+4.4% peak process memory**. Peak memory increased in 15/15. Listing remains expensive; each build made 200,002 logical GETs and one logical list. The listing comparison is one observation per build.

## Signed S3 gateway: ten alternating windows per process

Four clients, each writing 32 KiB to its own key, reading it back and fetching 4 KiB of a shared 6 MiB file. The same two processes stayed up; each was active for ten windows of 160 cycles after warm-up. All responses were checked. CPU is server CPU only; peak RSS is since process start. Client retries were disabled.

| Metric | Go plugin | Native Rust |
|---|---:|---:|
| Successful cycles | 1,600 | 1,600 |
| Active seconds | 302.3 | 269.2 |
| PUT (ms) | 416.9 / 557.2 / 731.9 | 504.1 / 685.3 / 866.0 |
| GET (ms) | 97.1 / 129.8 / 162.1 | 66.3 / 100.2 / 131.8 |
| Range GET (ms) | 211.3 / 257.9 / 303.2 | 78.6 / 112.4 / 135.1 |
| Whole cycle (ms) | 731.0 / 900.1 / 1,068.4 | 652.8 / 846.9 / 1,045.6 |
| Cycles/s | 5.292 | 5.945 |
| CPU ms/cycle | 53.41 | 13.39 |
| Peak RSS MiB | 74.17 | 46.52 |
| RSS after warm-up → last window (MiB) | 48.7 → 58.7 | 30.5 → 46.5 |
| S3 requests, whole run¹ | 41,432 | 35,732 |
| Backend 4xx / conditional or other client responses¹ | 5,034 | 6,853 |
| Backend 5xx responses¹ | 0 | 0 |
| S3 payload downloaded, MiB¹ | 10,152.2 | 2,199.1 |

Against this Go implementation: **12.3% more complete cycles/s, 74.9% less server CPU per cycle, 37.3% lower peak RSS**. Whole-cycle p95 fell 5.9% and range p95 fell 56.4%, but PUT p95 rose **23.0%**. That makes this a better fit for this mixed workload, not a blanket improvement for write-heavy clients. In this test Rust rechecked policy before publication and read only the necessary chunks. Go took a different path. We did not isolate the cost of the extra check. This is not a language benchmark.

The native run recorded 13.8% fewer S3 requests and 78.3% fewer bytes downloaded. The S3 metrics include backend errors even though the client cycles succeeded. Conditional writes and missing-object checks can return 4xx. The aggregate does not identify the cause of each response. A metrics filter on a prefix does not capture every bucket-level operation.


| Window | Go p95 ms | Rust p95 ms | Go end RSS MiB | Rust end RSS MiB |
|---:|---:|---:|---:|---:|
| 1 | 835.0 | 807.2 | 49.3 | 38.5 |
| 2 | 850.7 | 844.0 | 55.1 | 39.8 |
| 3 | 855.9 | 898.1 | 51.6 | 40.6 |
| 4 | 909.6 | 883.8 | 54.4 | 41.8 |
| 5 | 880.1 | 902.9 | 57.6 | 43.0 |
| 6 | 879.7 | 898.8 | 57.2 | 43.8 |
| 7 | 879.4 | 848.8 | 54.7 | 44.3 |
| 8 | 1062.4 | 798.8 | 60.6 | 45.7 |
| 9 | 889.6 | 841.0 | 57.8 | 46.0 |
| 10 | 869.1 | 794.9 | 58.7 | 46.5 |

¹ CloudWatch S3 request metrics, separate prefixes per build. Best-effort counts include setup, warm-ups and checks. They are not billing counts. Logical CLI traces exclude checks, and one trace can generate multiple HTTP requests. The high-cardinality fixture was shared, so only logical requests are attributable there. CLI throughput divides successful operations by summed timed windows; memory is not the sum across clients. This short repeated run does not rule out long-term growth.

## Longer local memory check

Same gateway workload on local storage, 20 windows of 500 cycles per implementation, no server restarts. Each period below shows end-of-window resident memory (MiB); the peak includes startup. Background cleanup shared this host, so this check is not used to rank speed.

| Gateway | Warm | 500 | 2,500 | 5,000 | 7,500 | 10,000 | Peak |
|---|---:|---:|---:|---:|---:|---:|---:|
| Go plugin | 39.8 | 44.8 | 57.9 | 60.3 | 78.1 | 71.8 | 118.5 |
| Native Rust | 26.7 | 31.8 | 40.3 | 48.9 | 59.8 | 67.9 | 67.9 |

Rust memory kept rising. `Repo` maintains in-memory maps for pages, commits and heads; a long-lived gateway reuses the same repo. Those are candidates to profile, not a proven explanation of the growth. A lower peak on this workload does not establish bounded memory or rule out a leak. Check retention under longer-lived workloads before using this as a permanent service.

To rerun the paired and sustained checks see [Comparing two builds](regression.md). Use the explicit cloud options only on disposable stores. For the local memory check use `--clients 4 --rounds 20 --count 125` with the Go reference. The large fixture is a separate scale exercise, not a per-PR CI job.
