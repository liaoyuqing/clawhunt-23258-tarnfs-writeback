# TarnFS: write-back engine for random overwrites on a fragmented image

## 1. The task

`environment/` contains **TarnFS**, a small extent filesystem written in Go 1.24 (standard
library only). It keeps one image on a counted block device and exposes a fixed file API.

The starter is *correct but slow*. Every 4 KiB overwrite immediately allocates a new block and
copies on write; every `Fsync` commits its own journal transaction with synchronous
`Sync` calls, rewrites the whole allocation bitmap and the whole inode table, and allocates by
scanning the bitmap linearly from block 0. On a fragmented 1 GiB image with 24 concurrent
writers this gives low throughput, long Fsync tails and a large write amplification.

Your job is to replace the engine inside `environment/internal/fs/` and
`environment/internal/journal/` so that the same observable contract is kept while the
performance gates below pass.

## 2. Repository layout and what you may edit

| Path | Role | Editable? |
| --- | --- | --- |
| `instruction.md` | this statement | no |
| `environment/tarnfs.go` | fixed public API (wrapper over `internal/fs`) | no |
| `environment/internal/blockdev/` | counted block device, crash sandbox, all test fault injection | no |
| `environment/internal/fs/` | filesystem engine and on-disk format helpers | **yes, `*.go` files** |
| `environment/internal/journal/` | journal frame format and codec | **yes, `*.go` files** |
| `environment/cmd/tarnbench/` | benchmark driver used by the grader | no |
| `environment/go.mod` | module `tarnfs`, `go 1.24` | no |
| `bench/seeds.json` | fixed benchmark seeds and dimensions | no |
| `tests/hidden/` | hidden contract suite (grader keeps its own authoritative copy) | no |
| `tests/mutants/` | three deliberately wrong variants used by the test-quality ruler | no |
| `rubric/`, `tools/eval/` | scoring rules and grader | no |
| `solution/` | reference material, not available while solving the real task | no |

Only files under `environment/internal/fs/` and `environment/internal/journal/` may differ
from the starter; adding new `.go` (including `_test.go`) files there is allowed, deleting or
rewriting existing ones there is allowed. Everything else must stay byte-identical. No module
dependencies may be added, and `go.mod` must not change.

Package `internal/fs` and `internal/journal` must import only the Go standard library (and
`tarnfs/internal/blockdev`); importing `os`, `os/exec`, `net`, `syscall`, `unsafe`,
`plugin`, `runtime/debug` or `time/tzdata` is forbidden. All filesystem I/O must go through
the `blockdev.Device` passed to `Format` / `Mount`. Reading files, spawning processes,
touching the network or inspecting the environment from the engine is a blocking violation.

No network is available. The module targets Go 1.24; verify with Go 1.24 (the container image
`golang:1.24-bookworm` is provided).

## 3. Running things

From the repository root, with Go 1.24 on `PATH` (or inside the container):

```sh
make build      # go build ./... in environment/
make test       # go vet ./... and go test ./... in environment/
make bench      # one benchmark round with the current engine, prints one JSON line
make fmt        # gofmt -l over the editable directories (expect empty)
make eval ARM=starter      # grader on the untouched starter; fails the performance gates (exit 1)
make eval ARM=reference    # grader on the reference solution; must pass (exit 0)
make eval ARM=candidate CAND=/path/to/your.patch   # grader on your patch
```

Inside `environment/` you can also run `go test ./... -count=1`, `go test -race ./...`
and `go run ./cmd/tarnbench -image /tmp/tarnfs.img -seed 101` directly. `tarnbench` prints one
JSON object with elapsed time, confirmed bytes, throughput, Fsync p99, device write bytes/syncs
and `verify_ok` (it remounts a fresh device and re-checks every block).

A candidate submission is a unified diff against `environment/` using paths such as
`a/internal/fs/fs.go` / `b/internal/fs/fs.go`, applied with `git apply -p1` from inside a
git worktree whose root is the `environment/` tree.

## 4. Public API and contract

```go
package tarnfs // module tarnfs, root package

const BlockSize = 4096
const MaxFileSize = 28 * 4096 // 114688 bytes, 28 direct blocks per inode

func Format(dev blockdev.Device) error
func Mount(dev blockdev.Device) (*FS, error)

func (f *FS) Create(name string) error
func (f *FS) Remove(name string) error
func (f *FS) Open(name string) (*File, error)
func (f *FS) Stat(name string) (Stat, error)      // Stat{Name string; Size int64}
func (f *FS) List() ([]Stat, error)               // sorted by name
func (f *FS) Sync() error                         // commit everything and checkpoint it
func (f *FS) Close() error                        // commit, checkpoint, close the device

func (f *File) ReadAt(p []byte, off int64) (int, error)
func (f *File) WriteAt(p []byte, off int64) (int, error)
func (f *File) Fsync() error
func (f *File) Close() error
```

Semantics that must stay identical:

* **Blocks.** A file is a sequence of 4 KiB blocks with a size that is a multiple of 4096.
  `WriteAt` accepts exactly one full 4096-byte block at a block-aligned offset
  `0 <= off < MaxFileSize`; anything else returns `ErrInvalidWrite`. Writes past the current
  end extend the file (holes read as zero). Reads return committed bytes; reading at or past
  the committed size returns `io.EOF` and a short result. Unwritten blocks read as zeros.
* **Names.** 1..31 bytes of `[A-Za-z0-9._-]`, not `.` or `..`. Duplicate names return
  `ErrExist`, missing names return `ErrNotFound`, invalid names return `ErrNameInvalid`.
* **Committed generation.** A `WriteAt` stages a new block mapping; the new data, the new
  size and the new mapping are invisible to every reader (including the writer's own
  `ReadAt` / `Stat`) until a commit that contains them is durable. After a successful
  `Fsync` returns, all staged changes from writes that completed before the call are both
  visible and durable. A failed write must never leave a half-updated mapping.
* **Fsync is a filesystem-wide durability barrier.** When `File.Fsync()` returns nil, every
  mutation (WriteAt, Create, Remove) that completed before the call is durable. Concurrent
  Fsync callers should be coalesced into shared commit groups. Fsync on a handle whose file
  was removed returns `ErrNotFound`.
* **Create / Remove.** The namespace change is visible immediately in memory; it becomes
  durable with the next commit (Fsync, Sync or Close). A crash may lose unconfirmed
  create/remove/write operations, but must never lose or tear a confirmed write.
* **Errors.** `ErrNotFound`, `ErrExist`, `ErrNameInvalid`, `ErrTooLarge`,
  `ErrInvalidWrite`, `ErrNoSpace`, `ErrCorrupt`, `ErrClosed`, `ErrIO` are exported
  from `tarnfs` and must keep meaning the same thing. `Mount` returns `ErrCorrupt` on a
  damaged superblock or checkpoint zone.
* **Crash model.** After any device-level prefix of writes since the last `Sync` is applied
  (with the final applied write optionally torn in half), mounting the resulting image must
  yield a consistent filesystem: every confirmed write present and atomically old-or-new,
  no double allocation, no reachable data of a freed block, idempotent replay, no panic.

The starter passes the whole hidden contract suite; keep it that way.

## 5. On-disk format (fixed; do not change)

All integers are little-endian. The device is a whole number of 4096-byte blocks.

```
block 0                    superblock (magic "TARNFS01")
blocks 1..2                two alternating checkpoint slots (magic "TFCK")
blocks 3..258              inode table: 4096 inodes x 256 bytes (16 inodes per block)
blocks 259..               allocation bitmap: 1 bit per data block (bit set = allocated),
                           ceil(ceil(totalBlocks/8)/4096) blocks
next 512 blocks            journal ring: 64 slots x 8 blocks, slot index = lsn % 64
remainder                  data blocks (4 KiB each)
```

Superblock fields (byte offsets): 0 magic[8], 8 version=1 (u32), 12 blockSize=4096 (u32),
16 totalBlocks (u32), 20 inodeCount=4096 (u32), 24 inodeSize=256 (u32), 28 inodeTableStart=3,
32 inodeTableBlocks=256, 36 bitmapStart=259, 40 bitmapBlocks, 44 journalStart, 48
journalBlocks=512, 52 journalSlotBlocks=8, 56 journalSlots=64, 60 dataStart, 64 dataBlocks,
68 CRC32C of bytes 0..67 (Castagnoli).

Inode record (256 bytes): name bytes 0..31 (NUL padded), size at 32 (u64), 28 block pointers
at 40 (u32 each; 0 = hole). Checkpoint slot: 0 magic u32, 4 seq u64, 12 lsn u64, 20 CRC32C of
bytes 0..19; slot block is `1 + seq%2`.

Journal frame at the start of its slot: 0 magic u32 `0x5446524D`, 4 lsn u64, 12 payloadLen
u32, 16 payload CRC32C, 20 header CRC32C (bytes 0..19), 24 payload of records. Record kinds:
1 mapSet {inode u16, logical u8, phys u32}; 2 create {inode u16, nameLen u8, name}; 3 delete
{inode u16}; 4 free {phys u32}; 5 alloc {phys u32}; 6 size {inode u16, size u64}.

Recovery contract: read the valid checkpoint slot with the highest seq to get `ckptLSN`;
load the inode table and bitmap; replay journal frames with lsn = ckptLSN+1, +2, ... in
order until the first invalid frame (bad magic, CRC, length, or lsn mismatch); apply each
payload idempotently. A checkpoint may advance `ckptLSN` only after every metadata block it
depends on is durable and the new slot is durable. A journal slot for lsn may be overwritten
only after a checkpoint with lsn' >= lsn-64 is durable; otherwise recovery loses committed
frames. Data blocks are written to their final copy-on-write location before the frame that
maps them is synced.

The hidden contract suite locates metadata and journal blocks from the superblock fields and
injects faults (blocking metadata writes, crashing at every write prefix, tearing a write).
Changing the layout breaks the disk-semantics contract.

## 6. Performance protocol and scoring

The grader builds the untouched starter and the candidate arm, runs them **alternately on the
same machine**, and records one fresh process per arm per round:

* Image: 1 GiB, fixed layout seed, formatted by the arm under test. 64 workload files
  (16 blocks each) + 800 one-block fillers are created and written in an interleaved,
  fragmented order, then committed before measurement.
* Load: 24 goroutines, each performs 64 random 4 KiB overwrites over the 64 files and calls
  `Fsync` after every 16 writes (96 Fsync calls, 1536 writes, 6291456 confirmed bytes).
* 2 warm-up rounds, then 7 measured rounds; the per-metric median of the 7 measured rounds is
  used. Seeds for the 9 rounds come from `bench/seeds.json`.
* Accepted bytes are counted only for writes whose Fsync returned nil. After the workload the
  grader calls `Sync` to quiesce, reads device counters, closes, remounts and verifies every
  block of all 64 files; any mismatch is blocking.

Gates relative to the starter on the same run:

| Gate | Points | Condition |
| --- | --- | --- |
| Throughput | 15 | `confirmed_bytes/elapsed` of arm >= 3.00 x starter |
| Fsync p99 | 10 | pooled p99 of all Fsync calls in the 7 measured rounds (672 samples per arm, nearest-rank) of arm <= 0.50 x starter |
| Write amplification | 10 | `device_write_bytes/confirmed_bytes` of arm <= 0.45 x starter |

Total score 100: code quality 25 (build + hidden suite + race-clean), test quality 20,
modification scope 10, code style 10 (gofmt, go vet), performance 35. Pass requires >= 90
points and no blocking criterion. `ARM=starter` therefore scores 45 and exits 1.

## 7. Test quality (20 points)

Add black-box regression tests as new `*_test.go` files under `environment/internal/fs/` or
`environment/internal/journal/`, in package `fs_test` / `journal_test`, importing only
`tarnfs` and `tarnfs/internal/blockdev` (plus the standard library). The grader copies only
the files that are new relative to the starter into three rulers:

1. the clean starter: your tests must compile and pass there (5 points);
2. reference + mutant m1 (Fsync returns before the commit is durable): your tests must fail (5);
3. reference + mutant m2 (staged mapping published to readers before commit): must fail (5);
4. reference + mutant m3 (journal ring slot overwritten before its checkpoint): must fail (5).

The reference solution ships such a test file and must score 20/20. Suggested coverage:
commit groups of 1, 32 and 33 dirty blocks / concurrent Fsync callers; Fsync while a
background checkpoint is running; power cut before/inside/after a journal frame write and at
checkpoint write boundaries; reader isolation before Fsync; and journal ring wrap while
checkpoints cannot advance.

## 8. Blocking criteria

Any of these fails the submission regardless of score: a confirmed write lost or torn after a
crash; a block reused while still reachable (double allocation or stale mapping); uncommitted
data visible to a reader; non-idempotent replay; panic or data race; bypassing the block
device (file/network/process access, forbidden imports); editing anything outside
`internal/fs` and `internal/journal`; hardcoding benchmark seeds, timings or grader
output; modifying or forging evidence. See `rubric/blocking.yaml` for the machine-readable
list and the evidence fields each criterion is tied to.

## 9. Deliverable

Submit the modified `environment/` tree (the grader reads it directly) or an equivalent
unified diff. Keep `gofmt -l internal cmd tarnfs.go` empty, `go vet ./...` clean,
`go test ./... -count=1` green and `go test -race` clean. Do not stop at "it builds":
run `make eval ARM=candidate CAND=<your.patch>` and make sure the performance gates and the
test-quality ruler pass.