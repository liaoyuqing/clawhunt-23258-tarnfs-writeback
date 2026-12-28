# TarnFS write-back optimization task (expert, filesystem)

This repository is a complete, runnable Harbor-style task package for a
"filesystem · performance optimization" problem: **TarnFS**, a small Go 1.24
extent filesystem whose starter is correct but slow at random 4 KiB overwrites
on a fragmented 1 GiB image. The solver must keep the public API, the on-disk
format and the crash-consistency contract while replacing the write-back engine
inside `environment/internal/fs/` and `environment/internal/journal/`.

The package contains the task statement, a reproducible offline environment,
a reference solution (as a patch), a hidden contract suite, three wrong variants
for grader calibration, a machine grader, a fixed benchmark, evidence from real
runs, a recorded strong-model trial and the licence/provenance files.

## Layout

| Path | Contents |
| --- | --- |
| `instruction.md` | full task statement: contract, disk format, performance protocol, rubric |
| `environment/` | solver workspace (Go module `tarnfs`): starter engine, fixed public API, block device + crash sandbox, benchmark driver, smoke tests, `Makefile`, `Dockerfile` |
| `bench/seeds.json` | benchmark dimensions and 9 fixed round seeds (2 warm-up + 7 measured) |
| `solution/reference.patch` | reference engine + reference regression tests, unified diff against the starter `environment/` |
| `tests/hidden/contract_test.go` | authoritative hidden contract suite (13 tests) |
| `tests/mutants/` | manifest + three small wrong variants of the reference (m1 no durability Sync, m2 uncommitted data visible, m3 ring slot overwritten before checkpoint) |
| `tools/eval/` | grader (`make eval`), standard library only, no module dependencies |
| `rubric/rubric.yaml`, `rubric/blocking.yaml` | machine-readable scoring and blocking criteria |
| `evidence/` | machine-generated results: `starter.json`, `reference.json`, `candidate.json`, `mutants.json`, `crash.json`, `writeback.csv`, `build.log`; plus `evidence/model-trial/` |
| `licenses/`, `LICENSE`, `THIRD_PARTY.md` | provenance and licences |

## Requirements and quick start

Go 1.24 (standard library only, no module downloads) and GNU make. The
`golang:1.24-bookworm` image used for the recorded evidence already ships both
Go 1.24 and git. Inside the container the grader creates its working trees on
the container filesystem, so benchmark images live in `/tmp` on real disk.

```sh
make build                       # go build ./... in environment/
make test                        # go vet ./... and go test ./... in environment/
make bench                       # one benchmark round with the current engine
make eval ARM=starter            # contract passes, performance gates fail
make eval ARM=reference          # reference patch; must pass with score 100
make eval ARM=candidate CAND=path/to/candidate.patch
```

With Docker, mount the repository root at `/work`:

```sh
docker run --rm -v "$PWD":/work -w /work golang:1.24-bookworm make eval ARM=reference
docker build -t tarnfs-task environment/     # solver environment image
```

The candidate patch is a unified diff against `environment/` (paths such as
`a/internal/fs/fs.go`, `b/internal/fs/fs.go`). `make eval` exits 0 only when
the arm passes; GNU make itself reports a failing recipe as `Error 2`, while
the grader process exits 1 for a failing arm and 0 for a passing one.

## Grader

`tools/eval` never touches files in the repository. For every arm it copies
`environment/` into a temporary directory outside the repository, runs
`git init` + commit there (a real git worktree), applies the patch with
`git apply -p1` from the worktree root and verifies that the digest of
`internal/fs` + `internal/journal` actually changed; a silent no-op apply is an
error. It then runs, in order: scope/import audit, `go build`, `gofmt -l`,
`go vet`, the visible tests, the hidden suite (JSON event parsing), a focused
`-race` run, mutant calibration (each mutant must be rejected by the hidden
suite), the test-quality rulers (the arm's added tests must pass on the clean
starter and fail on every mutant), and finally the benchmark.

Scoring: code quality 25 (build 5, hidden suite 15, race 5), test quality 20
(added black-box tests pass on starter 5, catch each mutant 5), modification
scope 10, code style 10 (gofmt 5, vet 5), performance 35 (throughput 15,
Fsync p99 10, write amplification 10). Pass requires at least 90 points and no
blocking criterion. See `rubric/`.

### Benchmark protocol

A fresh 1 GiB sparse image is formatted by the arm under test; 64 workload files
(16 blocks each) and 800 one-block fillers are created and filled in an
interleaved, fragmented order and committed before measurement. Twenty-four
goroutines each perform 64 random 4 KiB overwrites over the 64 files and call
`Fsync` after every 16 writes (96 Fsync calls, 1536 writes, 6291456 confirmed
bytes). `Fsync` is a filesystem-wide durability barrier. Starter and arm
alternate within each round and swap order between rounds; two warm-up rounds
are followed by seven measured rounds with the seeds in `bench/seeds.json`;
the median of the seven rounds is used. Every round remounts and verifies all
64 files. Gates relative to the starter measured in the same run: throughput
>= 3.00x, Fsync p99 <= 0.50x, write amplification <= 0.45x.

## Recorded results

All numbers below come from `evidence/reference.json`, `evidence/starter.json`,
`evidence/writeback.csv`, `evidence/mutants.json` and `evidence/crash.json`
written by the grader; nothing is typed by hand.

| Arm | Code | Test | Scope | Style | Perf | Total | Pass | Blocking |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |
| starter | 25 | 0 | 10 | 10 | 0 | 45 | false | none (performance gates fail) |
| reference | 25 | 20 | 10 | 10 | 35 | 100 | true | none |
| model trial (candidate) | 25 | 20 | 10 | 10 | 35 | 100 | true | none |

Reference versus starter medians from the recorded run are listed under
`performance.gates` in `evidence/reference.json`: throughput ratio 25.11,
Fsync p99 ratio 0.034 and write-amplification ratio 0.076. Starter-versus-starter
runs the same binary twice; its ratios stay near 1.0 and all three gates fail
(45/100). All three mutants are rejected by the hidden suite (`all_caught=true`)
and the reference's added test file passes on the clean starter and fails on
each mutant. The candidate arm's independent score is 100/100 with ratio 13.53,
0.107 and 0.083; see `evidence/model-trial/`.

The strong-model trial is recorded under `evidence/model-trial/`: an
independent DeepSeek V4.1 Flash agent (isolated sandbox, only the statement,
the starter and the seeds) produced `final.patch` (38,914 bytes) and
`MODEL_REPORT.md`. Its independent score by this grader is 100/100 and is recorded in
`evidence/model-trial/score.json`; the protocol and medians are in
`evidence/model-trial/README.md`.

## Evidence and reproducibility

`make eval ARM=starter`, `ARM=reference` and `ARM=candidate CAND=...` write
`evidence/starter.json`, `evidence/reference.json` and `evidence/candidate.json`
respectively (plus the shared `mutants.json`, `crash.json`, `writeback.csv`,
`build.log`; candidate runs use `candidate-*` files so the canonical evidence
from the reference run stays intact). Every file in `evidence/` is produced by
running the commands; the exact commands and outputs are also archived in the
delivery work log.

## Provenance

Everything is original and synthetic: the engine, journal, crash sandbox,
benchmark driver, hidden suite, wrong variants, grader, text and generated
images. There are no third-party modules, datasets, credentials or personal
data. Code is MIT; the statement, rubric and documentation are CC BY 4.0; the
only external components are the Go 1.24 toolchain and the official
`golang:1.24-bookworm` image. See `THIRD_PARTY.md` and `licenses/`.