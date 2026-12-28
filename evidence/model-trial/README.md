# Strong-model trial (AC3)

## Protocol

| Item | Value |
| --- | --- |
| Model | `deepseek-v4.1-flash` (DeepSeek V4.1 Flash), reasoning effort `high` |
| Route | `opencode2738215720/deepseek-v4.1-flash` via an independent DeepSeek Harness subagent |
| Harness | subagent `trial-23258`, own context, no access to the reference session |
| Isolation | sandbox `trial/sandbox` containing only `instruction.md`, a copy of `environment/` (starter), a pristine `starter/` copy, `bench/seeds.json` and an empty `submission/` |
| Not provided | reference patch, hidden suite, mutants, grader, rubric/blocking rules, prior evidence |
| Network | no task network; Go 1.24 and git from the local `golang:1.24-bookworm` image |
| Time budget | about 90 minutes; the agent worked inside the sandbox only (instruction-level isolation) |

## Model output

* `raw-output.md` - the agent's final completion message, verbatim.
* `MODEL_REPORT.md` - the agent's own report (approach, commands, measured numbers, limits).
* `final.patch` - submitted unified diff (38,914 bytes): rewrites `internal/fs/fs.go` and adds
  `internal/fs/contract_extra_test.go` (5 black-box tests). `internal/journal/` is untouched.
* `final/` - the two files as they were at hand-over.
* `rounds.csv`, `eval.log`, `score.json` - independent scoring by this package's grader.

## Independent scoring by the delivered grader

Command (inside a clean git clone of the delivered repository, from its root):

```sh
make eval ARM=candidate CAND=evidence/model-trial/final.patch
```

The grader copies the clean starter into a git worktree outside the repository, applies the patch
with `git apply -p1` and proves the engine digest changed, then runs scope audit, build, gofmt,
vet, visible tests, the 13 hidden tests, the focused race suite, mutant calibration, the
test-quality rulers and the 7-round benchmark. Result of the recorded run:

| Component | Result |
| --- | --- |
| Total score | **100/100**, pass = **true**, blocking = [] |
| Code quality (25) | build 0, hidden suite 13/13, race clean -> 25/25 |
| Test quality (20) | added `contract_extra_test.go` passes on the clean starter and fails on all three mutants -> 20/20 |
| Scope (10) | only `internal/fs/fs.go` and `internal/fs/contract_extra_test.go` changed; no forbidden imports -> 10/10 |
| Style (10) | gofmt empty, go vet clean -> 10/10 |
| Performance (35) | 35/35 (details below) |

Measured medians versus the clean starter in the same run:

| Gate | Starter | Trial arm | Ratio | Threshold | Pass |
| --- | ---: | ---: | ---: | ---: | --- |
| Throughput | 7,720,199 B/s | 104,480,113 B/s | 13.533 | >= 3.00 | true |
| Fsync p99 (pooled, 672 calls) | 796,753,959 ns | 85,083,671 ns | 0.107 | <= 0.50 | true |
| Write amplification | 12.391 | 1.027 | 0.083 | <= 0.45 | true |

All rounds reported `verify_ok=true`, `confirmed_writes=1536` and `fsync_calls=96`.
These numbers differ from the trial author's own report (24.11x / 0.0349x / 0.1351x) because that
report used its own single-run methodology and the starter inode table was still 2048 inodes at
trial time (the delivered starter uses 4096 inodes, which increases starter write amplification);
only the grader's numbers are authoritative.

## Notes

The patch is evidence only. It is not merged into the task source and is not relicensed. The
trial's added tests were kept in the patch to exercise the test-quality ruler; they are not part
of the hidden suite.