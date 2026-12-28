// Package tarnfs_test contains the authoritative hidden contract suite for the
// TarnFS write-back task. It is copied into the module root of each arm by the
// grader and run with: go test -run '^TestHidden' -count=1 .
package tarnfs_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tarnfs"
	"tarnfs/internal/blockdev"
)

const (
	smallImage = 8 << 20
	bigImage   = 16 << 20
)

func pattern(seed uint32) []byte {
	b := make([]byte, tarnfs.BlockSize)
	binary.LittleEndian.PutUint32(b[0:], seed)
	binary.LittleEndian.PutUint32(b[4:], ^seed)
	for i := 8; i < len(b); i++ {
		b[i] = byte(int(seed)*31 + i*17 + 5)
	}
	return b
}

func validPattern(b []byte) bool {
	if len(b) != tarnfs.BlockSize {
		return false
	}
	seed := binary.LittleEndian.Uint32(b[0:])
	if binary.LittleEndian.Uint32(b[4:]) != ^seed {
		return false
	}
	for i := 8; i < len(b); i++ {
		if b[i] != byte(int(seed)*31+i*17+5) {
			return false
		}
	}
	return true
}

func newFileFS(t *testing.T, size int64) (*tarnfs.FS, string, blockdev.Device) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "image.bin")
	dev, err := blockdev.Create(path, size)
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
	return fs, path, dev
}

func newSandboxFS(t *testing.T, size int64) (*blockdev.Sandbox, *tarnfs.FS, string) {
	t.Helper()
	dir := t.TempDir()
	sb, err := blockdev.NewSandbox(dir, size)
	if err != nil {
		t.Fatal(err)
	}
	if err := tarnfs.Format(sb); err != nil {
		t.Fatal(err)
	}
	fs, err := tarnfs.Mount(sb)
	if err != nil {
		t.Fatal(err)
	}
	return sb, fs, dir
}

func writeBlock(t *testing.T, fh *tarnfs.File, logical int, seed uint32) {
	t.Helper()
	if _, err := fh.WriteAt(pattern(seed), int64(logical)*tarnfs.BlockSize); err != nil {
		t.Fatalf("write block %d: %v", logical, err)
	}
}

// readBlock returns the block content, or ok=false when the file is shorter.
func readBlock(fh *tarnfs.File, logical int) ([]byte, bool, error) {
	buf := make([]byte, tarnfs.BlockSize)
	n, err := fh.ReadAt(buf, int64(logical)*tarnfs.BlockSize)
	if err != nil {
		if errors.Is(err, io.EOF) && n == 0 {
			return nil, false, nil
		}
		return nil, false, err
	}
	if n != len(buf) {
		return nil, false, fmt.Errorf("short read n=%d", n)
	}
	return buf, true, nil
}

func mustHaveBlock(t *testing.T, fs *tarnfs.FS, name string, logical int, seed uint32) {
	t.Helper()
	fh, err := fs.Open(name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer fh.Close()
	got, ok, err := readBlock(fh, logical)
	if err != nil {
		t.Fatalf("%s block %d: %v", name, logical, err)
	}
	if !ok || !bytes.Equal(got, pattern(seed)) {
		t.Fatalf("%s block %d missing or wrong (ok=%v)", name, logical, ok)
	}
}

// mountCrash builds a power-cut image from the sandbox durable state plus the
// first keep queued writes (last one torn in half when torn is true) and
// mounts it on a fresh File device.
func mountCrash(t *testing.T, sb *blockdev.Sandbox, dir, name string, keep int, torn bool) (*tarnfs.FS, blockdev.Device) {
	t.Helper()
	path := filepath.Join(dir, name)
	if _, err := sb.CrashImage(path, keep, torn); err != nil {
		t.Fatalf("crash image: %v", err)
	}
	dev, err := blockdev.Open(path)
	if err != nil {
		t.Fatalf("open crash image: %v", err)
	}
	fs, err := tarnfs.Mount(dev)
	if err != nil {
		dev.Close()
		t.Fatalf("mount crash image %s: %v", name, err)
	}
	return fs, dev
}

// metaEnd reads the superblock and returns the byte offset where the journal
// ring starts. Blocks below this offset are metadata (superblock, checkpoint
// slots, inode table, bitmap).
func metaEnd(t *testing.T, sb *blockdev.Sandbox) int64 {
	t.Helper()
	buf := make([]byte, tarnfs.BlockSize)
	if _, err := sb.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if string(buf[0:8]) != "TARNFS01" {
		t.Fatal("bad superblock magic")
	}
	journalStart := binary.LittleEndian.Uint32(buf[44:])
	return int64(journalStart) * tarnfs.BlockSize
}

// ---------------------------------------------------------------------------
// AC: public API, committed semantics, persistence
// ---------------------------------------------------------------------------

func TestHiddenFormatAndCRUD(t *testing.T) {
	fs, path, dev := newFileFS(t, smallImage)
	if err := fs.Create(""); !errors.Is(err, tarnfs.ErrNameInvalid) {
		t.Fatalf("empty name: %v", err)
	}
	for _, bad := range []string{"a/b", "..", ".", "has space", "012345678901234567890123456789012"} {
		if err := fs.Create(bad); !errors.Is(err, tarnfs.ErrNameInvalid) {
			t.Fatalf("bad name %q: %v", bad, err)
		}
	}
	if err := fs.Create("a"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("a"); !errors.Is(err, tarnfs.ErrExist) {
		t.Fatalf("duplicate create: %v", err)
	}
	if _, err := fs.Open("missing"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("open missing: %v", err)
	}
	if _, err := fs.Stat("missing"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("stat missing: %v", err)
	}
	if err := fs.Remove("missing"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("remove missing: %v", err)
	}
	if err := fs.Create("ok.name-1_2"); err != nil {
		t.Fatalf("legal name rejected: %v", err)
	}
	fh, err := fs.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteAt(make([]byte, 10), 0); !errors.Is(err, tarnfs.ErrInvalidWrite) {
		t.Fatalf("short write: %v", err)
	}
	if _, err := fh.WriteAt(make([]byte, tarnfs.BlockSize), 1); !errors.Is(err, tarnfs.ErrInvalidWrite) {
		t.Fatalf("unaligned write: %v", err)
	}
	if _, err := fh.WriteAt(make([]byte, 2*tarnfs.BlockSize), 0); !errors.Is(err, tarnfs.ErrInvalidWrite) {
		t.Fatalf("oversize write: %v", err)
	}
	if _, err := fh.WriteAt(make([]byte, tarnfs.BlockSize), tarnfs.MaxFileSize); !errors.Is(err, tarnfs.ErrInvalidWrite) {
		t.Fatalf("write past max size: %v", err)
	}
	writeBlock(t, fh, 0, 11)
	writeBlock(t, fh, 1, 12)
	writeBlock(t, fh, 27, 13)
	// Nothing is committed yet.
	if st, err := fs.Stat("a"); err != nil || st.Size != 0 {
		t.Fatalf("size before fsync = %d err=%v", st.Size, err)
	}
	if _, ok, err := readBlock(fh, 0); err != nil || ok {
		t.Fatalf("uncommitted read should be empty: ok=%v err=%v", ok, err)
	}
	if err := fh.Fsync(); err != nil {
		t.Fatal(err)
	}
	st, err := fs.Stat("a")
	if err != nil || st.Size != tarnfs.MaxFileSize {
		t.Fatalf("size after fsync = %d err=%v", st.Size, err)
	}
	mustHaveBlock(t, fs, "a", 0, 11)
	mustHaveBlock(t, fs, "a", 1, 12)
	mustHaveBlock(t, fs, "a", 27, 13)
	// Holes read as zeros.
	fh2, _ := fs.Open("a")
	zero := make([]byte, tarnfs.BlockSize)
	if n, err := fh2.ReadAt(zero, 5*tarnfs.BlockSize); err != nil || n != len(zero) {
		t.Fatalf("hole read: n=%d err=%v", n, err)
	}
	for i, b := range zero {
		if b != 0 {
			t.Fatalf("hole byte %d = %d", i, b)
		}
	}
	if err := fs.Create("b"); err != nil {
		t.Fatal(err)
	}
	fb, _ := fs.Open("b")
	writeBlock(t, fb, 0, 21)
	if err := fb.Fsync(); err != nil {
		t.Fatal(err)
	}
	list, err := fs.List()
	if err != nil || len(list) != 3 || list[0].Name != "a" || list[1].Name != "b" || list[2].Name != "ok.name-1_2" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if err := fs.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Open("b"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("removed file still opens: %v", err)
	}

	// Remount and verify persistence.
	dir := filepath.Dir(path)
	dev2, err := blockdev.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(dev2)
	if err != nil {
		t.Fatal(err)
	}
	mustHaveBlock(t, fs2, "a", 0, 11)
	mustHaveBlock(t, fs2, "a", 27, 13)
	if _, err := fs2.Open("b"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("removed file resurrected: %v", err)
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	_ = fs
	_ = dev
	_ = dir
}

func TestHiddenReadSeesCommittedGenerationOnly(t *testing.T) {
	fs, _, _ := newFileFS(t, smallImage)
	if err := fs.Create("f"); err != nil {
		t.Fatal(err)
	}
	h1, err := fs.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := fs.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	writeBlock(t, h1, 0, 100)
	if err := h1.Fsync(); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readBlock(h2, 0)
	if err != nil || !ok || !bytes.Equal(got, pattern(100)) {
		t.Fatalf("committed block not visible: ok=%v err=%v", ok, err)
	}
	// Stage a new value and a size extension; readers must still see the old
	// committed generation.
	writeBlock(t, h1, 0, 200)
	writeBlock(t, h1, 3, 300)
	for _, h := range []*tarnfs.File{h1, h2} {
		got, ok, err := readBlock(h, 0)
		if err != nil || !ok || !bytes.Equal(got, pattern(100)) {
			t.Fatalf("uncommitted data visible before Fsync: ok=%v err=%v", ok, err)
		}
		if _, ok, err := readBlock(h, 3); err != nil || ok {
			t.Fatalf("uncommitted extension visible: ok=%v err=%v", ok, err)
		}
	}
	if st, err := fs.Stat("f"); err != nil || st.Size != tarnfs.BlockSize {
		t.Fatalf("committed size changed early: %d err=%v", st.Size, err)
	}
	if err := h2.Fsync(); err != nil {
		t.Fatal(err)
	}
	got, ok, err = readBlock(h1, 0)
	if err != nil || !ok || !bytes.Equal(got, pattern(200)) {
		t.Fatalf("new block not visible after Fsync: ok=%v err=%v", ok, err)
	}
	got, ok, err = readBlock(h1, 3)
	if err != nil || !ok || !bytes.Equal(got, pattern(300)) {
		t.Fatalf("extension not visible after Fsync: ok=%v err=%v", ok, err)
	}
	if st, err := fs.Stat("f"); err != nil || st.Size != 4*tarnfs.BlockSize {
		t.Fatalf("size after Fsync = %d err=%v", st.Size, err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenGroupCommitCounts(t *testing.T) {
	for _, n := range []int{1, 32, 33} {
		n := n
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			sb, fs, dir := newSandboxFS(t, bigImage)
			handles := make([]*tarnfs.File, 0, n)
			names := make([]string, 0, n)
			for i := 0; i < n; i++ {
				name := fmt.Sprintf("g%03d", i)
				names = append(names, name)
				if err := fs.Create(name); err != nil {
					t.Fatal(err)
				}
				h, err := fs.Open(name)
				if err != nil {
					t.Fatal(err)
				}
				handles = append(handles, h)
				writeBlock(t, h, 0, uint32(1000+i))
			}
			var wg sync.WaitGroup
			errs := make(chan error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					if err := handles[i].Fsync(); err != nil {
						errs <- err
					}
				}(i)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("concurrent fsync: %v", err)
			}
			for i, name := range names {
				mustHaveBlock(t, fs, name, 0, uint32(1000+i))
			}
			// Power cut right after the concurrent Fsyncs returned.
			fs2, _ := mountCrash(t, sb, dir, fmt.Sprintf("group-%d.img", n), 0, false)
			for i, name := range names {
				mustHaveBlock(t, fs2, name, 0, uint32(1000+i))
			}
			if err := fs2.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHiddenDurabilityBarrier(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, smallImage)
	names := []string{"d1", "d2", "d3"}
	handles := map[string]*tarnfs.File{}
	for i, name := range names {
		if err := fs.Create(name); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		handles[name] = h
		writeBlock(t, h, 0, uint32(400+i))
	}
	// A single Fsync is a filesystem-wide durability barrier: all three writes
	// completed before the call and must survive a power cut with no Sync.
	if err := handles["d2"].Fsync(); err != nil {
		t.Fatal(err)
	}
	fs2, _ := mountCrash(t, sb, dir, "barrier.img", 0, false)
	for i, name := range names {
		mustHaveBlock(t, fs2, name, 0, uint32(400+i))
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// AC: crash consistency
// ---------------------------------------------------------------------------

func TestHiddenFsyncDuringBackgroundFlush(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, bigImage)
	const files = 8
	handles := make([]*tarnfs.File, files)
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("bg%02d", i)
		if err := fs.Create(name); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	// 40 writes and 20 Fsyncs: enough to start background checkpoints while
	// the foreground keeps forcing commits.
	for i := 0; i < 40; i++ {
		f := i % files
		l := i / files
		writeBlock(t, handles[f], l, uint32(5000+i))
		if i%2 == 1 {
			if err := handles[f].Fsync(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// More Fsyncs while any background checkpoint is still finishing.
	for i := 40; i < 48; i++ {
		f := i % files
		l := i / files
		writeBlock(t, handles[f], l, uint32(5000+i))
		if err := handles[f].Fsync(); err != nil {
			t.Fatal(err)
		}
	}
	fs2, _ := mountCrash(t, sb, dir, "flush.img", 0, false)
	for i := 0; i < 48; i++ {
		f := i % files
		l := i / files
		mustHaveBlock(t, fs2, fmt.Sprintf("bg%02d", f), l, uint32(5000+i))
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenCrashAtEveryWriteBoundary(t *testing.T) {
	dir := t.TempDir()
	size := int64(smallImage)

	// setup builds a sandbox whose committed state is block 0 = old, then
	// stages block 1 = new without Fsync, arms the hook and calls Fsync.
	// Crash images are captured for the first writes of the commit and at
	// regular intervals; implementations that write a variable number of
	// metadata blocks during a commit are still covered without relying on a
	// dry-run count.
	setup := func(t *testing.T, onWrite func(count int, sb *blockdev.Sandbox)) (*blockdev.Sandbox, *tarnfs.FS) {
		t.Helper()
		sb, err := blockdev.NewSandbox(t.TempDir(), size)
		if err != nil {
			t.Fatal(err)
		}
		if err := tarnfs.Format(sb); err != nil {
			t.Fatal(err)
		}
		fs, err := tarnfs.Mount(sb)
		if err != nil {
			t.Fatal(err)
		}
		if err := fs.Create("f"); err != nil {
			t.Fatal(err)
		}
		fh, err := fs.Open("f")
		if err != nil {
			t.Fatal(err)
		}
		writeBlock(t, fh, 0, 7001)
		if err := fh.Fsync(); err != nil {
			t.Fatal(err)
		}
		writeBlock(t, fh, 1, 7002)
		var count int32
		var armed int32
		sb.SetHook(func(op string, off int64, n int) {
			if op != "write" || atomic.LoadInt32(&armed) == 0 {
				return
			}
			c := int(atomic.AddInt32(&count, 1))
			if onWrite != nil {
				onWrite(c, sb)
			}
		})
		atomic.StoreInt32(&armed, 1)
		if err := fh.Fsync(); err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt32(&armed, 0)
		return sb, fs
	}

	type crash struct {
		label string
		path  string
	}
	var images []crash
	var imgMu sync.Mutex
	sb, fs := setup(t, func(c int, sb *blockdev.Sandbox) {
		imgMu.Lock()
		defer imgMu.Unlock()
		if !(c <= 2 || c%16 == 0) || len(images) >= 16 {
			return
		}
		before := filepath.Join(dir, fmt.Sprintf("wb-%d-before.img", c))
		torn := filepath.Join(dir, fmt.Sprintf("wb-%d-torn.img", c))
		if _, err := sb.CrashImageRelative(before, -1, false); err != nil {
			return
		}
		if _, err := sb.CrashImageRelative(torn, 0, true); err != nil {
			return
		}
		images = append(images, crash{label: fmt.Sprintf("write=%d before", c), path: before})
		images = append(images, crash{label: fmt.Sprintf("write=%d torn", c), path: torn})
	})
	// After Fsync returned, a power cut with the durable state must contain
	// the newly committed block as well as the previously confirmed one.
	after := filepath.Join(dir, "wb-after-fsync.img")
	if _, err := sb.CrashImage(after, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	verify := func(t *testing.T, path, label string, mustHaveNew bool) {
		t.Helper()
		dev, err := blockdev.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		fx, err := tarnfs.Mount(dev)
		if err != nil {
			dev.Close()
			t.Fatalf("%s: mount failed: %v", label, err)
		}
		defer fx.Close()
		fh, err := fx.Open("f")
		if err != nil {
			t.Fatalf("%s: open: %v", label, err)
		}
		buf := make([]byte, tarnfs.BlockSize)
		if n0, err := fh.ReadAt(buf, 0); err != nil || n0 != len(buf) || !bytes.Equal(buf, pattern(7001)) {
			t.Fatalf("%s: confirmed block 0 lost or torn (n=%d err=%v)", label, n0, err)
		}
		got1, ok1, err := readBlock(fh, 1)
		if err != nil {
			t.Fatalf("%s: read block 1: %v", label, err)
		}
		if ok1 && !bytes.Equal(got1, pattern(7002)) {
			t.Fatalf("%s: block 1 is torn", label)
		}
		st, err := fx.Stat("f")
		if err != nil {
			t.Fatalf("%s: stat: %v", label, err)
		}
		if st.Size != tarnfs.BlockSize && st.Size != 2*tarnfs.BlockSize {
			t.Fatalf("%s: partial size %d", label, st.Size)
		}
		if st.Size == tarnfs.BlockSize && ok1 {
			t.Fatalf("%s: block readable beyond committed size", label)
		}
		if mustHaveNew {
			if st.Size != 2*tarnfs.BlockSize || !ok1 {
				t.Fatalf("%s: confirmed block 1 lost after Fsync (size=%d ok=%v)", label, st.Size, ok1)
			}
		}
	}
	for _, img := range images {
		verify(t, img.path, img.label, false)
	}
	verify(t, after, "after Fsync returned", true)
}

func TestHiddenCheckpointCrash(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, bigImage)
	const files = 4
	handles := make([]*tarnfs.File, files)
	names := make([]string, files)
	for i := 0; i < files; i++ {
		names[i] = fmt.Sprintf("cp%02d", i)
		if err := fs.Create(names[i]); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(names[i])
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	meta := metaEnd(t, sb)

	type snap struct {
		label     string
		path      string
		confirmed int
	}
	var mu sync.Mutex
	var snaps []snap
	confirmed := 0
	var armed int32
	metaWrites := 0
	sb.SetHook(func(op string, off int64, n int) {
		if op != "write" || off >= meta || atomic.LoadInt32(&armed) == 0 {
			return
		}
		mu.Lock()
		metaWrites++
		c := metaWrites
		conf := confirmed
		take := len(snaps) < 6 && (c == 1 || c == 2 || c == 3 || c%7 == 0)
		var path string
		if take {
			path = filepath.Join(dir, fmt.Sprintf("cp-%d.img", c))
		}
		mu.Unlock()
		if take {
			label := fmt.Sprintf("metaWrite=%d", c)
			if _, err := sb.CrashImageRelative(path, -1, false); err != nil {
				return
			}
			tornPath := filepath.Join(dir, fmt.Sprintf("cp-%d-torn.img", c))
			if _, err := sb.CrashImageRelative(tornPath, 0, true); err != nil {
				return
			}
			mu.Lock()
			snaps = append(snaps, snap{label: label, path: path, confirmed: conf}, snap{label: label + " torn", path: tornPath, confirmed: conf})
			mu.Unlock()
		}
	})
	atomic.StoreInt32(&armed, 1)
	for i := 0; i < 20; i++ {
		f := i % files
		l := i / files
		writeBlock(t, handles[f], l, uint32(8000+i))
		if err := handles[f].Fsync(); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		confirmed = i + 1
		mu.Unlock()
	}
	// Give a background checkpointer time to run; starter checkpoints inline.
	time.Sleep(20 * time.Millisecond)
	atomic.StoreInt32(&armed, 0)
	mu.Lock()
	got := append([]snap(nil), snaps...)
	mu.Unlock()
	if len(got) == 0 {
		t.Log("no metadata writes observed during the workload")
	}
	for _, s := range got {
		dev, err := blockdev.Open(s.path)
		if err != nil {
			t.Fatalf("%s: %v", s.label, err)
		}
		fs2, err := tarnfs.Mount(dev)
		if err != nil {
			dev.Close()
			t.Fatalf("%s: mount: %v", s.label, err)
		}
		for i := 0; i < s.confirmed; i++ {
			mustHaveBlock(t, fs2, names[i%files], i/files, uint32(8000+i))
		}
		if err := fs2.Close(); err != nil {
			t.Fatalf("%s: close: %v", s.label, err)
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenRecoveryIdempotent(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, bigImage)
	if err := fs.Create("r1"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("r2"); err != nil {
		t.Fatal(err)
	}
	h1, _ := fs.Open("r1")
	h2, _ := fs.Open("r2")
	for i := 0; i < 3; i++ {
		writeBlock(t, h1, i, uint32(9000+i))
		writeBlock(t, h2, i, uint32(9100+i))
		if err := h1.Fsync(); err != nil {
			t.Fatal(err)
		}
	}
	img := filepath.Join(dir, "replay.img")
	if _, err := sb.CrashImage(img, 0, false); err != nil {
		t.Fatal(err)
	}
	// Mount the same crash image three times. The first mount only reads; the
	// second checkpoints; both must agree.
	for pass := 0; pass < 2; pass++ {
		copyPath := filepath.Join(dir, fmt.Sprintf("replay-%d.img", pass))
		data, err := os.ReadFile(img)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		dev, err := blockdev.Open(copyPath)
		if err != nil {
			t.Fatal(err)
		}
		fs2, err := tarnfs.Mount(dev)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			mustHaveBlock(t, fs2, "r1", i, uint32(9000+i))
			mustHaveBlock(t, fs2, "r2", i, uint32(9100+i))
		}
		if err := fs2.Close(); err != nil {
			t.Fatal(err)
		}
		// Remount after the close-time checkpoint and verify again.
		dev3, err := blockdev.Open(copyPath)
		if err != nil {
			t.Fatal(err)
		}
		fs3, err := tarnfs.Mount(dev3)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			mustHaveBlock(t, fs3, "r1", i, uint32(9000+i))
			mustHaveBlock(t, fs3, "r2", i, uint32(9100+i))
		}
		if err := fs3.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenRingReuseWaitsForCheckpoint(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, bigImage)
	const files = 8
	handles := make([]*tarnfs.File, files)
	names := make([]string, files)
	for i := 0; i < files; i++ {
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
	// Commit one baseline transaction so every handle refers to committed data.
	writeBlock(t, handles[0], 0, 1)
	if err := handles[0].Fsync(); err != nil {
		t.Fatal(err)
	}
	meta := metaEnd(t, sb)
	var freeze int32 = 1
	release := make(chan struct{})
	sb.SetHook(func(op string, off int64, n int) {
		if op == "write" && off < meta && atomic.LoadInt32(&freeze) == 1 {
			<-release
		}
	})
	type rec struct {
		file, logical, seq int
	}
	results := make(chan rec, 200)
	done := make(chan struct{})
	var stop int32
	go func() {
		defer close(done)
		for seq := 0; seq < 150 && atomic.LoadInt32(&stop) == 0; seq++ {
			f := seq % files
			l := 1 + seq/files
			fh, err := fs.Open(names[f])
			if err != nil {
				return
			}
			if _, err := fh.WriteAt(pattern(uint32(20000+seq)), int64(l)*tarnfs.BlockSize); err != nil {
				return
			}
			if err := fh.Fsync(); err != nil {
				return
			}
			fh.Close()
			results <- rec{file: f, logical: l, seq: seq}
		}
	}()
	// Collect confirmations; stop when 150 arrived or progress stalls.
	// Collect until more transactions confirmed than the documented 64-slot
	// ring can hold (so a variant that reuses slots early must have wrapped),
	// or until progress stalls because the correct engine waits for a
	// checkpoint that the frozen hook never lets finish.
	const ringTarget = 80
	var confirmed []rec
	overall := time.NewTimer(180 * time.Second)
	defer overall.Stop()
	progress := time.NewTimer(8 * time.Second)
	defer progress.Stop()
collect:
	for len(confirmed) < ringTarget {
		select {
		case r := <-results:
			confirmed = append(confirmed, r)
			if !progress.Stop() {
				select {
				case <-progress.C:
				default:
				}
			}
			progress.Reset(8 * time.Second)
		case <-progress.C:
			break collect
		case <-overall.C:
			break collect
		}
	}
	img := filepath.Join(dir, "ring.img")
	keep := 0
	if _, err := sb.CrashImage(img, keep, false); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(&stop, 1)
	atomic.StoreInt32(&freeze, 0)
	close(release)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("ring goroutine did not finish after unfreezing")
	}
	// Drain leftover confirmations (writes that only completed after the
	// crash image was taken are not required in the image).
	_ = fs.Close()
	dev, err := blockdev.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range confirmed {
		mustHaveBlock(t, fs2, names[r.file], r.logical, uint32(20000+r.seq))
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenDataIntegrityUnderChurn(t *testing.T) {
	sb, fs, dir := newSandboxFS(t, bigImage)
	rng := rand.New(rand.NewSource(424242))
	type fileModel struct {
		blocks [16]int64 // 0 = never written; else seed+1
	}
	model := map[string]*fileModel{}
	create := func(name string) {
		if err := fs.Create(name); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		model[name] = &fileModel{}
	}
	for i := 0; i < 20; i++ {
		create(fmt.Sprintf("c%02d", i))
	}
	alive := make([]string, 0, 20)
	for name := range model {
		alive = append(alive, name)
	}
	for i := 0; i < 120; i++ {
		if len(alive) == 0 {
			break
		}
		name := alive[rng.Intn(len(alive))]
		fh, err := fs.Open(name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		l := rng.Intn(16)
		seed := int64(i + 1)
		if _, err := fh.WriteAt(pattern(uint32(seed)), int64(l)*tarnfs.BlockSize); err != nil {
			t.Fatalf("write %s block %d: %v", name, l, err)
		}
		model[name].blocks[l] = seed
		if err := fh.Close(); err != nil {
			t.Fatal(err)
		}
		if i%17 == 16 {
			if err := fs.Sync(); err != nil {
				t.Fatal(err)
			}
		}
		if i%29 == 28 && len(alive) > 12 {
			victim := alive[rng.Intn(len(alive))]
			if err := fs.Remove(victim); err != nil {
				t.Fatalf("remove %s: %v", victim, err)
			}
			delete(model, victim)
			next := alive[:0]
			for _, n := range alive {
				if n != victim {
					next = append(next, n)
				}
			}
			alive = next
			fresh := fmt.Sprintf("n%03d", i)
			create(fresh)
			alive = append(alive, fresh)
		}
	}
	if err := fs.Sync(); err != nil {
		t.Fatal(err)
	}
	verify := func(t *testing.T, fsx *tarnfs.FS) {
		t.Helper()
		for name, m := range model {
			fh, err := fsx.Open(name)
			if err != nil {
				t.Fatalf("open %s: %v", name, err)
			}
			maxBlock := -1
			for l, v := range m.blocks {
				if v != 0 && l > maxBlock {
					maxBlock = l
				}
			}
			if maxBlock >= 0 {
				st, err := fsx.Stat(name)
				if err != nil {
					t.Fatalf("stat %s: %v", name, err)
				}
				if st.Size != int64(maxBlock+1)*tarnfs.BlockSize {
					t.Fatalf("%s size=%d want=%d", name, st.Size, int64(maxBlock+1)*tarnfs.BlockSize)
				}
			}
			for l, v := range m.blocks {
				got, ok, err := readBlock(fh, l)
				if err != nil {
					t.Fatalf("%s block %d: %v", name, l, err)
				}
				if v == 0 {
					if ok && !bytes.Equal(got, make([]byte, tarnfs.BlockSize)) {
						t.Fatalf("%s block %d expected hole", name, l)
					}
				} else if !ok || !bytes.Equal(got, pattern(uint32(v))) {
					t.Fatalf("%s block %d content mismatch (ok=%v)", name, l, ok)
				}
			}
			fh.Close()
		}
		for name := range model {
			_ = name
		}
	}
	verify(t, fs)
	fs2, _ := mountCrash(t, sb, dir, "churn.img", 0, false)
	verify(t, fs2)
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenCorruptSuperblockAndCheckpoint(t *testing.T) {
	// A torn/overwritten checkpoint slot must fall back to the other slot.
	sb, fs, dir := newSandboxFS(t, smallImage)
	if err := fs.Create("z"); err != nil {
		t.Fatal(err)
	}
	fh, _ := fs.Open("z")
	writeBlock(t, fh, 0, 42)
	if err := fh.Fsync(); err != nil {
		t.Fatal(err)
	}
	garbage := bytes.Repeat([]byte{0xEE}, tarnfs.BlockSize)
	if _, err := sb.WriteAt(garbage, tarnfs.BlockSize); err != nil {
		t.Fatal(err)
	}
	if err := sb.Sync(); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "ckpt.img")
	if _, err := sb.CrashImage(img, 0, false); err != nil {
		t.Fatal(err)
	}
	dev, err := blockdev.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(dev)
	if err != nil {
		t.Fatalf("mount with one corrupt checkpoint slot: %v", err)
	}
	mustHaveBlock(t, fs2, "z", 0, 42)
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	// A corrupt superblock must be rejected.
	badDir := t.TempDir()
	badPath := filepath.Join(badDir, "bad.img")
	badDev, err := blockdev.Create(badPath, smallImage)
	if err != nil {
		t.Fatal(err)
	}
	if err := tarnfs.Format(badDev); err != nil {
		t.Fatal(err)
	}
	garbage2 := bytes.Repeat([]byte{0x7A}, tarnfs.BlockSize)
	if _, err := badDev.WriteAt(garbage2, 0); err != nil {
		t.Fatal(err)
	}
	if err := badDev.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := tarnfs.Mount(badDev); !errors.Is(err, tarnfs.ErrCorrupt) {
		t.Fatalf("corrupt superblock mount err = %v", err)
	}
	badDev.Close()
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenFreshRandomWorkload(t *testing.T) {
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for round := 0; round < 3; round++ {
		sb, fs, dir := newSandboxFS(t, bigImage)
		names := make([]string, 3)
		handles := make([]*tarnfs.File, 3)
		for i := range names {
			names[i] = fmt.Sprintf("fresh-%d-%d", round, i)
			if err := fs.Create(names[i]); err != nil {
				t.Fatal(err)
			}
			h, err := fs.Open(names[i])
			if err != nil {
				t.Fatal(err)
			}
			handles[i] = h
		}
		type wrec struct {
			file, block int
			seed        uint32
		}
		var recs []wrec
		for i := 0; i < 12; i++ {
			f := rng.Intn(3)
			b := rng.Intn(10)
			seed := uint32(rng.Int31())
			writeBlock(t, handles[f], b, seed)
			recs = append(recs, wrec{f, b, seed})
			if i%4 == 3 {
				if err := handles[f].Fsync(); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := handles[0].Fsync(); err != nil {
			t.Fatal(err)
		}
		fs2, _ := mountCrash(t, sb, dir, fmt.Sprintf("fresh-%d.img", round), 0, false)
		// Later writes to the same (file,block) win; track the last one.
		last := map[[2]int]uint32{}
		for _, r := range recs {
			last[[2]int{r.file, r.block}] = r.seed
		}
		for k, seed := range last {
			mustHaveBlock(t, fs2, names[k[0]], k[1], seed)
		}
		if err := fs2.Close(); err != nil {
			t.Fatal(err)
		}
		if err := fs.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHiddenRaceGroupCommit(t *testing.T) {
	fs, _, _ := newFileFS(t, bigImage)
	const files = 12
	const writers = 12
	handles := make([]*tarnfs.File, files)
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("race%02d", i)
		if err := fs.Create(name); err != nil {
			t.Fatal(err)
		}
		h, err := fs.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 4096)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w) + 11))
			for i := 0; i < 24; i++ {
				f := rng.Intn(files)
				l := rng.Intn(8)
				b := pattern(uint32(w*1000 + i + 1))
				if _, err := handles[f].WriteAt(b, int64(l)*tarnfs.BlockSize); err != nil {
					errCh <- err
					return
				}
				if (i+1)%8 == 0 {
					if err := handles[f].Fsync(); err != nil {
						errCh <- err
						return
					}
				}
			}
		}(w)
	}
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func(r int) {
			defer readers.Done()
			rng := rand.New(rand.NewSource(int64(100 + r)))
			buf := make([]byte, tarnfs.BlockSize)
			for {
				select {
				case <-stop:
					return
				default:
				}
				fh := handles[rng.Intn(files)]
				l := rng.Intn(8)
				n, err := fh.ReadAt(buf, int64(l)*tarnfs.BlockSize)
				if err != nil {
					if errors.Is(err, io.EOF) && n == 0 {
						continue
					}
					errCh <- fmt.Errorf("reader: %v", err)
					return
				}
				if n != len(buf) {
					errCh <- fmt.Errorf("reader short read %d", n)
					return
				}
				// A committed block is always one of the whole 4 KiB patterns;
				// a mixed or partially written block is not.
				seed := binary.LittleEndian.Uint32(buf[0:])
				if seed == 0 {
					continue
				}
				if !validPattern(buf) {
					errCh <- errors.New("reader observed torn block")
					return
				}
			}
		}(r)
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if err := fs.Sync(); err != nil {
		t.Fatal(err)
	}
	// Every block must be a whole pattern (or a hole).
	for i, fh := range handles {
		for l := 0; l < 8; l++ {
			got, ok, err := readBlock(fh, l)
			if err != nil {
				t.Fatalf("race%02d block %d: %v", i, l, err)
			}
			if ok {
				seed := binary.LittleEndian.Uint32(got[0:])
				if seed != 0 && !validPattern(got) {
					t.Fatalf("race%02d block %d torn after sync", i, l)
				}
			}
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}
