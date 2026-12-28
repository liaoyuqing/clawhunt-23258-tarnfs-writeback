// Package blockdev defines the only block device surface TarnFS is allowed to use.
package blockdev

import (
	"errors"
	"io"
	"os"
	"sync/atomic"
)

// BlockSize is the fixed block size of every TarnFS image.
const BlockSize = 4096

// Counters are cumulative device-level counters since the last ResetCounters.
type Counters struct {
	ReadOps    int64
	WriteOps   int64
	Syncs      int64
	ReadBytes  int64
	WriteBytes int64
}

// Device is the block device contract. All filesystem I/O must pass through it.
type Device interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Sync() error
	Size() (int64, error)
	Close() error
}

// File is a real on-disk file implementing Device. Reads, writes and syncs
// may run concurrently the way they do on a real block device.
type File struct {
	f        *os.File
	size     int64
	closed   atomic.Bool
	readOps  atomic.Int64
	writeOps atomic.Int64
	syncs    atomic.Int64
	readB    atomic.Int64
	writeB   atomic.Int64
}

// Create truncates or creates path with exactly size bytes and opens it.
func Create(path string, size int64) (*File, error) {
	if size <= 0 || size%BlockSize != 0 {
		return nil, errors.New("blockdev: size must be a positive multiple of 4096")
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return nil, err
	}
	return &File{f: f, size: size}, nil
}

// Open opens an existing image file.
func Open(path string) (*File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() <= 0 || st.Size()%BlockSize != 0 {
		f.Close()
		return nil, errors.New("blockdev: image size must be a positive multiple of 4096")
	}
	return &File{f: f, size: st.Size()}, nil
}

func (d *File) ReadAt(p []byte, off int64) (int, error) {
	if d.closed.Load() {
		return 0, os.ErrClosed
	}
	n, err := readFull(d.f, p, off)
	d.readOps.Add(1)
	d.readB.Add(int64(n))
	return n, err
}

func (d *File) WriteAt(p []byte, off int64) (int, error) {
	if d.closed.Load() {
		return 0, os.ErrClosed
	}
	n, err := writeFull(d.f, p, off)
	d.writeOps.Add(1)
	d.writeB.Add(int64(n))
	return n, err
}

func (d *File) Sync() error {
	if d.closed.Load() {
		return os.ErrClosed
	}
	d.syncs.Add(1)
	return d.f.Sync()
}

func (d *File) Size() (int64, error) { return d.size, nil }

func (d *File) Close() error {
	if d.closed.Swap(true) {
		return nil
	}
	return d.f.Close()
}

func (d *File) Counters() Counters {
	return Counters{
		ReadOps:    d.readOps.Load(),
		WriteOps:   d.writeOps.Load(),
		Syncs:      d.syncs.Load(),
		ReadBytes:  d.readB.Load(),
		WriteBytes: d.writeB.Load(),
	}
}

func (d *File) ResetCounters() {
	d.readOps.Store(0)
	d.writeOps.Store(0)
	d.syncs.Store(0)
	d.readB.Store(0)
	d.writeB.Store(0)
}

func readFull(f *os.File, p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		n, err := f.ReadAt(p[total:], off+int64(total))
		total += n
		if err != nil {
			if err == io.EOF && total == len(p) {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

func writeFull(f *os.File, p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		n, err := f.WriteAt(p[total:], off+int64(total))
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, errors.New("blockdev: short write")
		}
	}
	return total, nil
}
