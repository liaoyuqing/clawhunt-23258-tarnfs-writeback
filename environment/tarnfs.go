// Package tarnfs is the fixed public API of the TarnFS extent filesystem.
package tarnfs

import (
	"tarnfs/internal/blockdev"
	"tarnfs/internal/fs"
)

const (
	// BlockSize is the fixed block size of a TarnFS image.
	BlockSize = blockdev.BlockSize
	// MaxFileSize is the largest file a TarnFS inode can address.
	MaxFileSize = fs.MaxFileSize
)

// Stat is the committed metadata of one file.
type Stat struct {
	Name string
	Size int64
}

// Errors returned by the public API. Match them with errors.Is.
var (
	ErrNotFound     = fs.ErrNotFound
	ErrExist        = fs.ErrExist
	ErrNameInvalid  = fs.ErrNameInvalid
	ErrTooLarge     = fs.ErrTooLarge
	ErrInvalidWrite = fs.ErrInvalidWrite
	ErrNoSpace      = fs.ErrNoSpace
	ErrCorrupt      = fs.ErrCorrupt
	ErrClosed       = fs.ErrClosed
	ErrIO           = fs.ErrIO
)

// FS is a mounted filesystem.
type FS struct{ inner *fs.FS }

// File is an open file handle.
type File struct{ inner *fs.File }

// Format initialises a fresh filesystem image on dev.
func Format(dev blockdev.Device) error { return fs.Format(dev) }

// Mount recovers and mounts the filesystem on dev.
func Mount(dev blockdev.Device) (*FS, error) {
	inner, err := fs.Mount(dev)
	if err != nil {
		return nil, err
	}
	return &FS{inner: inner}, nil
}

// Create creates an empty file. The directory entry becomes durable with the
// next successful Fsync or Sync.
func (f *FS) Create(name string) error { return f.inner.Create(name) }

// Remove unlinks a file and frees its blocks at the next commit.
func (f *FS) Remove(name string) error { return f.inner.Remove(name) }

// Open returns a handle for an existing name.
func (f *FS) Open(name string) (*File, error) {
	inner, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &File{inner: inner}, nil
}

// Stat returns the committed metadata of name.
func (f *FS) Stat(name string) (Stat, error) {
	st, err := f.inner.Stat(name)
	if err != nil {
		return Stat{}, err
	}
	return Stat{Name: st.Name, Size: st.Size}, nil
}

// List returns every name with its committed size, sorted by name.
func (f *FS) List() ([]Stat, error) {
	src, err := f.inner.List()
	if err != nil {
		return nil, err
	}
	out := make([]Stat, len(src))
	for i, st := range src {
		out[i] = Stat{Name: st.Name, Size: st.Size}
	}
	return out, nil
}

// Sync commits all staged changes and checkpoints them.
func (f *FS) Sync() error { return f.inner.Sync() }

// Close commits, checkpoints and closes the underlying device.
func (f *FS) Close() error { return f.inner.Close() }

// ReadAt reads committed bytes. Uncommitted writes are not visible.
func (f *File) ReadAt(p []byte, off int64) (int, error) { return f.inner.ReadAt(p, off) }

// WriteAt stages exactly one 4096-byte block at a block-aligned offset.
func (f *File) WriteAt(p []byte, off int64) (int, error) { return f.inner.WriteAt(p, off) }

// Fsync makes this handle's staged writes durable before returning.
func (f *File) Fsync() error { return f.inner.Fsync() }

// Close closes this handle.
func (f *File) Close() error { return f.inner.Close() }
