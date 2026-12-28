# Provenance and licences

Every artifact in this repository was authored for this task package. The
reference engine is a patch against the starter written in the same style; the
three wrong variants are small edits of the reference; the hidden suite and the
grader are original Go programs.

| Component | Where | Licence |
| --- | --- | --- |
| Task statement, README, rubric, blocking rules, documentation | `instruction.md`, `README.md`, `rubric/`, `licenses/` | CC BY 4.0 (`CC-BY-4.0.txt`) |
| Starter engine and helper packages, benchmark driver, images generated at run time | `environment/` | MIT (`MIT.txt`) |
| Reference engine and its regression tests | `solution/reference.patch` | MIT |
| Hidden contract suite, wrong variants, grader | `tests/`, `tools/eval/` | MIT |
| Go 1.24 toolchain distributed in the container image | container runtime | BSD 3-Clause (`Go-toolchain-BSD-3-Clause.txt`) |

CC BY 4.0 permits sharing and adaptation, including for AI model training,
evaluation and further modification, with attribution; the MIT licence permits
reuse, modification and redistribution with the copyright notice. The recorded
strong-model trial under `evidence/model-trial/` is evidence only and is not
merged into the source or relicensed.

No third-party datasets, images, code or paid assets are used. The only
external components are the official Go toolchain and the official Go container
image named above. See `../THIRD_PARTY.md` for details.
