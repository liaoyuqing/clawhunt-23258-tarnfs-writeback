# Third-party components

TarnFS, its starter, reference engine, journal, block-device sandbox, benchmark
driver, hidden contract suite, three wrong variants, grader, rubric, text and
all generated data are original work created for this task package. No code,
data or media was copied from a third party.

| Component | Where | Origin | Licence |
| --- | --- | --- | --- |
| Task statement, README, rubric, blocking rules | `instruction.md`, `README.md`, `rubric/` | original text | CC BY 4.0 |
| Starter engine, journal, block device and crash sandbox, benchmark driver | `environment/` | original Go source | MIT |
| Reference engine and its regression tests | `solution/reference.patch` | original Go source | MIT |
| Hidden contract suite, three wrong variants, grader | `tests/`, `tools/eval/` | original Go source | MIT |
| Benchmark seeds and every generated image | `bench/seeds.json` | deterministic generator code in the arm under test | MIT (code) / CC BY 4.0 (data) |
| Go 1.24 toolchain | container image | The Go Authors | BSD 3-Clause; see `licenses/Go-toolchain-BSD-3-Clause.txt` |
| `golang:1.24-bookworm` image | container runtime | Docker Official Images, based on Debian | image notices; see https://github.com/docker-library/golang |

Only the Go standard library is used. `environment/go.mod` and
`tools/eval/go.mod` have no `require` directives; no module proxy or network
access is needed. The model trial under `evidence/model-trial/` is recorded
evidence only; its patch is not part of the task source and is not
relicensed by the task licence.

## Synthetic data statement

All file contents, images, seeds, timing numbers and crash matrices are
synthetic. Images are sparse files created at run time by the code under test;
file names are `w00`..`w63` and `f000`..`f799`, and block content is a
deterministic function of a small integer seed. Nothing comes from a real
filesystem, production service, personal device or third-party dataset. No
credentials, personal data, trademarks or paid assets are included.
