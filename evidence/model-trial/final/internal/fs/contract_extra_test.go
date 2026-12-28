package fs_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tarnfs"
	"tarnfs/internal/blockdev"
)

// blkData builds a deterministic 4 KiB block. salt keeps different writes
// distinguishable.
func blkData(fill byte, salt int) []byte {
	b := make([]byte, tarnfs.BlockSize)
	for i := range b {
		b[i] = byte((int(fill)*31 + i*7 + salt*13) % 251)
	}
	return b
}

func newPlainFS(t *testing.T, size int64) *tarnfs.FS {
	t.Helper()
	dev, err := blockdev.Create(filepath.Join(t.TempDir(), "img"), size)
	if err != nil {
		t.Fatal(err)
	}
	if err := tarnfs.Format(dev); err != nil {
		t.Fatal(err)
	}
	fs, err := tarnfs.Mount(dev)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	return fs
}

func mountCrash(t *testing.T, path string) *tarnfs.FS {
	t.Helper()
	dev, err := blockdev.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := tarnfs.Mount(dev)
	if err != nil {
		t.Fatalf("mount crash image: %v", err)
	}
	t.Cleanup(func() { fs.Close() })
	return fs
}

func expectBlock(t *testing.T, h *tarnfs.File, off int64, want []byte, what string) {
	t.Helper()
	got := make([]byte, tarnfs.BlockSize)
	n, err := h.ReadAt(got, off)
	if err != nil {
		t.Fatalf("%s: read n=%d err=%v", what, n, err)
	}
	if n != tarnfs.BlockSize || !bytes.Equal(got, want) {
		t.Fatalf("%s: block mismatch n=%d", what, n)
	}
}

// TestContractUncommittedWritesHidden checks that a staged write (overwrite or
// extension) is invisible to every reader until a successful Fsync. A mutant
// that publishes staged mappings early fails here.
func TestContractUncommittedWritesHidden(t *testing.T) {
	fs := newPlainFS(t, 8<<20)
	if err := fs.Create("iso"); err != nil {
		t.Fatal(err)
	}
	h, err := fs.Open("iso")
	if err != nil {
		t.Fatal(err)
	}
	old := blkData(3, 1)
	if _, err := h.WriteAt(old, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Fsync(); err != nil {
		t.Fatal(err)
	}
	newData := blkData(7, 2)
	if _, err := h.WriteAt(newData, 0); err != nil {
		t.Fatal(err)
	}
	ext := blkData(9, 3)
	if _, err := h.WriteAt(ext, 2*tarnfs.BlockSize); err != nil {
		t.Fatal(err)
	}
	other, err := fs.Open("iso")
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range []*tarnfs.File{h, other} {
		expectBlock(t, reader, 0, old, "staged overwrite visible before Fsync")
		got := make([]byte, tarnfs.BlockSize)
		if n, err := reader.ReadAt(got, 2*tarnfs.BlockSize); !errors.Is(err, io.EOF) || n != 0 {
			t.Fatalf("staged extension visible before Fsync: n=%d err=%v", n, err)
		}
	}
	st, err := fs.Stat("iso")
	if err != nil || st.Size != tarnfs.BlockSize {
		t.Fatalf("staged size visible before Fsync: %+v err=%v", st, err)
	}
	if err := h.Fsync(); err != nil {
		t.Fatal(err)
	}
	expectBlock(t, h, 0, newData, "committed overwrite")
	expectBlock(t, h, 2*tarnfs.BlockSize, ext, "committed extension")
	hole := make([]byte, tarnfs.BlockSize)
	if n, err := h.ReadAt(hole, tarnfs.BlockSize); err != nil || n != tarnfs.BlockSize {
		t.Fatalf("hole read: n=%d err=%v", n, err)
	}
	for _, b := range hole {
		if b != 0 {
			t.Fatal("hole block is not zero")
		}
	}
}

// TestContractFsyncDurableAcrossPowerCut takes a power cut immediately after
// Fsync returns. A mutant whose Fsync returns before the commit is durable
// loses the confirmed data or resurrects the removed name.
func TestContractFsyncDurableAcrossPowerCut(t *testing.T) {
	dir := t.TempDir()
	sb, err := blockdev.NewSandbox(dir, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	if err := tarnfs.Format(sb); err != nil {
		t.Fatal(err)
	}
	fs, err := tarnfs.Mount(sb)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("keep"); err != nil {
		t.Fatal(err)
	}
	h, err := fs.Open("keep")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(blkData(11, 1), 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Fsync(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("gone"); err != nil {
		t.Fatal(err)
	}
	g, err := fs.Open("gone")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt(blkData(13, 2), 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Fsync(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Remove("gone"); err != nil {
		t.Fatal(err)
	}
	if err := g.Fsync(); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("Fsync on removed handle: %v", err)
	}
	second := blkData(12, 3)
	if _, err := h.WriteAt(second, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Fsync(); err != nil {
		t.Fatal(err)
	}
	crashPath := filepath.Join(dir, "crash.img")
	if _, err := sb.CrashImage(crashPath, 0, false); err != nil {
		t.Fatal(err)
	}
	fs2 := mountCrash(t, crashPath)
	h2, err := fs2.Open("keep")
	if err != nil {
		t.Fatalf("confirmed file lost after crash: %v", err)
	}
	expectBlock(t, h2, 0, second, "confirmed overwrite after crash")
	if _, err := fs2.Open("gone"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("removed file resurrected after crash: %v", err)
	}
}

// TestContractConcurrentFsyncConfirmedSurvive runs many writers that each call
// Fsync, then cuts power. Every write whose Fsync returned nil must survive.
func TestContractConcurrentFsyncConfirmedSurvive(t *testing.T) {
	dir := t.TempDir()
	sb, err := blockdev.NewSandbox(dir, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	if err := tarnfs.Format(sb); err != nil {
		t.Fatal(err)
	}
	fs, err := tarnfs.Mount(sb)
	if err != nil {
		t.Fatal(err)
	}
	const n = 12
	names := make([]string, n)
	handles := make([]*tarnfs.File, n)
	for i := 0; i < n; i++ {
		names[i] = fmt.Sprintf("conc%02d", i)
		if err := fs.Create(names[i]); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(names[i])
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	if err := fs.Sync(); err != nil {
		t.Fatal(err)
	}
	confirmed := make([]bool, n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var failErr error
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data := blkData(byte(20+i), i)
			if _, err := handles[i].WriteAt(data, 0); err != nil {
				mu.Lock()
				if failErr == nil {
					failErr = err
				}
				mu.Unlock()
				return
			}
			if err := handles[i].Fsync(); err != nil {
				mu.Lock()
				if failErr == nil {
					failErr = err
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			confirmed[i] = true
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if failErr != nil {
		t.Fatal(failErr)
	}
	crashPath := filepath.Join(dir, "conc-crash.img")
	if _, err := sb.CrashImage(crashPath, 0, false); err != nil {
		t.Fatal(err)
	}
	fs2 := mountCrash(t, crashPath)
	for i := 0; i < n; i++ {
		if !confirmed[i] {
			t.Fatalf("writer %d did not confirm", i)
		}
		h, err := fs2.Open(names[i])
		if err != nil {
			t.Fatalf("file %s lost after crash: %v", names[i], err)
		}
		expectBlock(t, h, 0, blkData(byte(20+i), i), fmt.Sprintf("concurrent writer %d", i))
	}
}

// sampleKeeps chooses crash prefixes around journal frame writes and at the
// ends of the pending queue.
func sampleKeeps(pending []blockdev.WriteOp, journalStart, dataStart int64) []int {
	n := len(pending)
	set := map[int]bool{0: true}
	for _, k := range []int{1, 2, 3, n / 4, n / 2, (3 * n) / 4, n - 2, n - 1, n} {
		if k >= 0 && k <= n {
			set[k] = true
		}
	}
	js, ds := journalStart*tarnfs.BlockSize, dataStart*tarnfs.BlockSize
	for i, op := range pending {
		if op.Off >= js && op.Off < ds {
			for _, k := range []int{i, i + 1, i + 2} {
				if k >= 0 && k <= n {
					set[k] = true
				}
			}
		}
	}
	out := make([]int, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// TestContractCrashAtEveryWritePrefix captures the pending device writes at the
// Sync that makes a journal frame durable, then cuts power at sampled prefixes
// (with and without a torn final write). Every reachable block must be
// atomically old or new.
func TestContractCrashAtEveryWritePrefix(t *testing.T) {
	dir := t.TempDir()
	sb, err := blockdev.NewSandbox(dir, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	if err := tarnfs.Format(sb); err != nil {
		t.Fatal(err)
	}
	sbBuf := make([]byte, tarnfs.BlockSize)
	if _, err := sb.ReadAt(sbBuf, 0); err != nil {
		t.Fatal(err)
	}
	journalStart := int64(binary.LittleEndian.Uint32(sbBuf[44:48]))
	dataStart := int64(binary.LittleEndian.Uint32(sbBuf[60:64]))
	fs, err := tarnfs.Mount(sb)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"pre0", "pre1", "pre2"}
	handles := make([]*tarnfs.File, len(names))
	base := make([][]byte, len(names))
	for i, name := range names {
		if err := fs.Create(name); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
		base[i] = blkData(byte(40+i), i)
		if _, err := h.WriteAt(base[i], 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := handles[0].Fsync(); err != nil {
		t.Fatal(err)
	}
	next := make([][]byte, len(names))
	for i := range names {
		next[i] = blkData(byte(60+i), i+10)
		if _, err := handles[i].WriteAt(next[i], 0); err != nil {
			t.Fatal(err)
		}
	}
	ext := blkData(90, 77)
	if _, err := handles[0].WriteAt(ext, tarnfs.BlockSize); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("prefresh"); err != nil {
		t.Fatal(err)
	}
	fresh, err := fs.Open("prefresh")
	if err != nil {
		t.Fatal(err)
	}
	freshData := blkData(95, 99)
	if _, err := fresh.WriteAt(freshData, 0); err != nil {
		t.Fatal(err)
	}

	captureDir := t.TempDir()
	var mu sync.Mutex
	var paths []string
	captured := false
	sb.SetHook(func(op string, off int64, n int) {
		if op != "sync" {
			return
		}
		pending := sb.PendingWrites()
		hasFrame := false
		for _, w := range pending {
			if w.Off >= journalStart*tarnfs.BlockSize && w.Off < dataStart*tarnfs.BlockSize {
				hasFrame = true
				break
			}
		}
		if !hasFrame {
			return
		}
		mu.Lock()
		if captured {
			mu.Unlock()
			return
		}
		captured = true
		keeps := sampleKeeps(pending, journalStart, dataStart)
		for _, keep := range keeps {
			for _, torn := range []bool{false, true} {
				if torn && keep == 0 {
					continue
				}
				path := filepath.Join(captureDir, fmt.Sprintf("p-%d-%v.img", keep, torn))
				if _, err := sb.CrashImage(path, keep, torn); err == nil {
					paths = append(paths, path)
				}
			}
		}
		mu.Unlock()
	})
	if err := handles[0].Fsync(); err != nil {
		t.Fatal(err)
	}
	sb.SetHook(nil)
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatal("hook did not capture a journal frame sync")
	}
	for _, path := range got {
		fs2 := mountCrash(t, path)
		for i, name := range names {
			h, err := fs2.Open(name)
			if err != nil {
				t.Fatalf("%s: file %s lost: %v", path, name, err)
			}
			probe := make([]byte, tarnfs.BlockSize)
			n, rerr := h.ReadAt(probe, 0)
			if rerr != nil || n != tarnfs.BlockSize {
				t.Fatalf("%s: %s block0 read n=%d err=%v", path, name, n, rerr)
			}
			if !bytes.Equal(probe, base[i]) && !bytes.Equal(probe, next[i]) {
				t.Fatalf("%s: %s block0 is neither old nor new", path, name)
			}
			st, serr := fs2.Stat(name)
			if serr != nil {
				t.Fatal(serr)
			}
			if st.Size != tarnfs.BlockSize && st.Size != 2*tarnfs.BlockSize {
				t.Fatalf("%s: %s size %d", path, name, st.Size)
			}
		}
		h0, err := fs2.Open(names[0])
		if err != nil {
			t.Fatal(err)
		}
		st0, err := fs2.Stat(names[0])
		if err != nil {
			t.Fatal(err)
		}
		if st0.Size == 2*tarnfs.BlockSize {
			expectBlock(t, h0, tarnfs.BlockSize, ext, path+" extension")
		} else {
			probe := make([]byte, tarnfs.BlockSize)
			if n, rerr := h0.ReadAt(probe, tarnfs.BlockSize); !errors.Is(rerr, io.EOF) || n != 0 {
				t.Fatalf("%s: short file read past end n=%d err=%v", path, n, rerr)
			}
		}
		fh, ferr := fs2.Open("prefresh")
		if ferr != nil {
			if !errors.Is(ferr, tarnfs.ErrNotFound) {
				t.Fatalf("%s: open fresh: %v", path, ferr)
			}
			continue
		}
		fst, serr := fs2.Stat("prefresh")
		if serr != nil {
			t.Fatal(serr)
		}
		if fst.Size != 0 && fst.Size != tarnfs.BlockSize {
			t.Fatalf("%s: fresh size %d", path, fst.Size)
		}
		if fst.Size == tarnfs.BlockSize {
			expectBlock(t, fh, 0, freshData, path+" fresh")
		}
	}
}

// metaFailDevice fails every write below the journal ring, modelling a test
// that keeps metadata (checkpoint slots, inode table, bitmap) from advancing
// while the journal and data remain writable.
type metaFailDevice struct {
	*blockdev.Sandbox
	metaEnd int64
	fail    atomic.Bool
}

func (d *metaFailDevice) WriteAt(p []byte, off int64) (int, error) {
	if d.fail.Load() && off < d.metaEnd {
		return 0, errors.New("test: metadata write blocked")
	}
	return d.Sandbox.WriteAt(p, off)
}

// TestContractJournalRingKeepsConfirmedWrites blocks all metadata writes and
// performs more commits than the 64-slot journal ring can hold without a
// checkpoint. Whether an Fsync succeeds (and is then confirmed) or reports an
// error (and is then unconfirmed), no confirmed write may be lost when the
// journal ring wraps. A mutant that overwrites an uncheckpointed slot fails.
func TestContractJournalRingKeepsConfirmedWrites(t *testing.T) {
	dir := t.TempDir()
	sb, err := blockdev.NewSandbox(dir, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := tarnfs.Format(sb); err != nil {
		t.Fatal(err)
	}
	sbBuf := make([]byte, tarnfs.BlockSize)
	if _, err := sb.ReadAt(sbBuf, 0); err != nil {
		t.Fatal(err)
	}
	journalStart := binary.LittleEndian.Uint32(sbBuf[44:48])
	dev := &metaFailDevice{Sandbox: sb, metaEnd: int64(journalStart) * tarnfs.BlockSize}
	fs, err := tarnfs.Mount(dev)
	if err != nil {
		t.Fatal(err)
	}
	const n = 70
	names := make([]string, n)
	handles := make([]*tarnfs.File, n)
	for i := 0; i < n; i++ {
		names[i] = fmt.Sprintf("ring%02d", i)
		if err := fs.Create(names[i]); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(names[i])
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	if err := fs.Sync(); err != nil {
		t.Fatal(err)
	}
	dev.fail.Store(true)
	confirmed := make([]bool, n)
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < n; i++ {
			if _, err := handles[i].WriteAt(blkData(byte(20+i), i+5), 0); err != nil {
				continue
			}
			if err := handles[i].Fsync(); err != nil {
				continue
			}
			mu.Lock()
			confirmed[i] = true
			mu.Unlock()
		}
	}()
	timedOut := false
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		timedOut = true
	}
	crashPath := filepath.Join(dir, "ring-crash.img")
	if _, err := sb.CrashImage(crashPath, 0, false); err != nil {
		t.Fatal(err)
	}
	crashDev, err := blockdev.Open(crashPath)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(crashDev)
	if err != nil {
		t.Fatalf("mount after journal wrap: %v", err)
	}
	defer fs2.Close()
	mu.Lock()
	conf := append([]bool(nil), confirmed...)
	mu.Unlock()
	for i := 0; i < n; i++ {
		if !conf[i] {
			continue
		}
		h, err := fs2.Open(names[i])
		if err != nil {
			t.Fatalf("confirmed ring write %d lost after crash: %v", i, err)
		}
		expectBlock(t, h, 0, blkData(byte(20+i), i+5), fmt.Sprintf("ring write %d", i))
	}
	if timedOut {
		return
	}
	sb.Close()
}
