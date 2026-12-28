package fs_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"tarnfs"
	"tarnfs/internal/blockdev"
)

func block(fill byte) []byte {
	b := make([]byte, tarnfs.BlockSize)
	for i := range b {
		b[i] = fill + byte(i%13)
	}
	return b
}

func TestSmokeCreateWriteReadRemount(t *testing.T) {
	dir := t.TempDir()
	dev, err := blockdev.Create(filepath.Join(dir, "img"), 8<<20)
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
	if err := fs.Create("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("beta"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create("alpha"); !errors.Is(err, tarnfs.ErrExist) {
		t.Fatalf("duplicate create: %v", err)
	}
	a, err := fs.Open("alpha")
	if err != nil {
		t.Fatal(err)
	}
	first := block(1)
	if _, err := a.WriteAt(first, 0); err != nil {
		t.Fatal(err)
	}
	second := block(2)
	if _, err := a.WriteAt(second, tarnfs.BlockSize); err != nil {
		t.Fatal(err)
	}
	if err := a.Fsync(); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 2*tarnfs.BlockSize)
	if n, err := a.ReadAt(got, 0); err != nil || n != len(got) {
		t.Fatalf("read: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got[:tarnfs.BlockSize], first) || !bytes.Equal(got[tarnfs.BlockSize:], second) {
		t.Fatal("committed data mismatch")
	}
	if st, err := fs.Stat("alpha"); err != nil || st.Size != int64(len(got)) {
		t.Fatalf("stat: %+v err=%v", st, err)
	}
	if err := fs.Remove("beta"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}

	dev2, err := blockdev.Open(filepath.Join(dir, "img"))
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(dev2)
	if err != nil {
		t.Fatal(err)
	}
	list, err := fs2.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "alpha" || list[0].Size != int64(len(got)) {
		t.Fatalf("list after remount: %+v", list)
	}
	a2, err := fs2.Open("alpha")
	if err != nil {
		t.Fatal(err)
	}
	got2 := make([]byte, len(got))
	if _, err := a2.ReadAt(got2, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got2, got) {
		t.Fatal("data mismatch after remount")
	}
	if _, err := fs2.Open("beta"); !errors.Is(err, tarnfs.ErrNotFound) {
		t.Fatalf("removed file still present: %v", err)
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSmokeUncommittedWriteIsNotVisible(t *testing.T) {
	dir := t.TempDir()
	dev, err := blockdev.Create(filepath.Join(dir, "img"), 8<<20)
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
	if err := fs.Create("f"); err != nil {
		t.Fatal(err)
	}
	fh, err := fs.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	old := block(3)
	if _, err := fh.WriteAt(old, 0); err != nil {
		t.Fatal(err)
	}
	if err := fh.Fsync(); err != nil {
		t.Fatal(err)
	}
	newData := block(7)
	if _, err := fh.WriteAt(newData, 0); err != nil {
		t.Fatal(err)
	}
	probe := make([]byte, tarnfs.BlockSize)
	if _, err := fh.ReadAt(probe, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(probe, old) {
		t.Fatal("uncommitted write became visible before Fsync")
	}
	if err := fh.Fsync(); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.ReadAt(probe, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(probe, newData) {
		t.Fatal("write not visible after Fsync")
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSmokeCrashKeepsConfirmedWrite(t *testing.T) {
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
	if err := fs.Create("durable"); err != nil {
		t.Fatal(err)
	}
	fh, err := fs.Open("durable")
	if err != nil {
		t.Fatal(err)
	}
	want := block(5)
	if _, err := fh.WriteAt(want, 0); err != nil {
		t.Fatal(err)
	}
	if err := fh.Fsync(); err != nil {
		t.Fatal(err)
	}
	crashPath := filepath.Join(dir, "crashed.img")
	if _, err := sb.CrashImage(crashPath, 0, false); err != nil {
		t.Fatal(err)
	}
	dev2, err := blockdev.Open(crashPath)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := tarnfs.Mount(dev2)
	if err != nil {
		t.Fatal(err)
	}
	fh2, err := fs2.Open("durable")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, tarnfs.BlockSize)
	if n, err := fh2.ReadAt(got, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("read after crash: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("confirmed write lost after crash")
	}
	if err := fs2.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(crashPath)
}
