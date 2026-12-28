package blockdev

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// WriteOp is one device write recorded since the last Sync.
type WriteOp struct {
	Off  int64
	Data []byte
}

// Sandbox is a fault-injecting Device used by tests. It keeps two real files:
// work.img (what reads observe) and durable.img (what survives a power cut).
// Writes go to work.img and are queued; Sync applies the queue to durable.img
// and fsyncs it. CrashImage builds a power-cut image from the durable state
// plus a chosen prefix of queued writes, optionally tearing the last write.
type Sandbox struct {
	mu       sync.Mutex
	dir      string
	work     *os.File
	durable  *os.File
	size     int64
	pending  []WriteOp
	counters Counters
	hook     func(op string, off int64, n int)
	closed   bool
}

// NewSandbox creates a fresh sandbox of the given byte size in dir.
func NewSandbox(dir string, size int64) (*Sandbox, error) {
	if size <= 0 || size%BlockSize != 0 {
		return nil, errors.New("blockdev: invalid sandbox size")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	work, err := os.Create(filepath.Join(dir, "work.img"))
	if err != nil {
		return nil, err
	}
	if err := work.Truncate(size); err != nil {
		work.Close()
		return nil, err
	}
	durable, err := os.Create(filepath.Join(dir, "durable.img"))
	if err != nil {
		work.Close()
		return nil, err
	}
	if err := durable.Truncate(size); err != nil {
		work.Close()
		durable.Close()
		return nil, err
	}
	return &Sandbox{dir: dir, work: work, durable: durable, size: size}, nil
}

func (s *Sandbox) callHook(op string, off int64, n int) {
	s.mu.Lock()
	h := s.hook
	s.mu.Unlock()
	if h != nil {
		h(op, off, n)
	}
}

// SetHook installs a callback fired before every read, write and sync.
func (s *Sandbox) SetHook(fn func(op string, off int64, n int)) {
	s.mu.Lock()
	s.hook = fn
	s.mu.Unlock()
}

func (s *Sandbox) check(off, n int64) error {
	if off < 0 || n < 0 || off+n > s.size {
		return fmt.Errorf("blockdev: access out of range off=%d n=%d", off, n)
	}
	return nil
}

func (s *Sandbox) ReadAt(p []byte, off int64) (int, error) {
	s.callHook("read", off, len(p))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	if err := s.check(off, int64(len(p))); err != nil {
		return 0, err
	}
	n, err := s.work.ReadAt(p, off)
	s.counters.ReadOps++
	s.counters.ReadBytes += int64(n)
	return n, err
}

// WriteAt records the write in the pending queue (visible to reads and to
// crash images) and then calls the hook. The hook runs outside the sandbox
// lock so it may block or build crash images without deadlocking.
func (s *Sandbox) WriteAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, os.ErrClosed
	}
	if err := s.check(off, int64(len(p))); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	n, err := s.work.WriteAt(p, off)
	if err != nil {
		s.mu.Unlock()
		return n, err
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	s.pending = append(s.pending, WriteOp{Off: off, Data: cp})
	s.counters.WriteOps++
	s.counters.WriteBytes += int64(n)
	s.mu.Unlock()
	s.callHook("write", off, len(p))
	return n, nil
}

func (s *Sandbox) Sync() error {
	s.callHook("sync", 0, 0)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	for _, op := range s.pending {
		if _, err := s.durable.WriteAt(op.Data, op.Off); err != nil {
			return err
		}
	}
	if err := s.durable.Sync(); err != nil {
		return err
	}
	s.pending = nil
	s.counters.Syncs++
	return nil
}

func (s *Sandbox) Size() (int64, error) { return s.size, nil }

func (s *Sandbox) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.work.Close()
	return s.durable.Close()
}

func (s *Sandbox) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counters
}

func (s *Sandbox) ResetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counters = Counters{}
}

// PendingCount reports how many queued writes have not been made durable.
func (s *Sandbox) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// PendingWrites returns a copy of the pending write descriptors.
func (s *Sandbox) PendingWrites() []WriteOp {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WriteOp, len(s.pending))
	for i, op := range s.pending {
		cp := make([]byte, len(op.Data))
		copy(cp, op.Data)
		out[i] = WriteOp{Off: op.Off, Data: cp}
	}
	return out
}

// CrashImage writes a power-cut image to path and returns its path.
//
// The image starts from the durable state (everything that was Synced). Then
// the first keep queued writes are applied in order. If tornLast is true the
// last applied write carries only its first half, modelling a torn sector.
func (s *Sandbox) CrashImage(path string, keep int, tornLast bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", os.ErrClosed
	}
	if keep < 0 || keep > len(s.pending) {
		return "", fmt.Errorf("blockdev: keep=%d outside [0,%d]", keep, len(s.pending))
	}
	if err := s.buildCrashLocked(path, keep, tornLast); err != nil {
		return "", err
	}
	return path, nil
}

// CrashImageRelative is CrashImage with the prefix length expressed relative
// to the current end of the pending queue, sampled atomically with the durable
// copy. offset=-1 selects every pending write except the last one, offset=0
// selects all pending writes. It is safe while other goroutines are staging
// writes or syncing.
func (s *Sandbox) CrashImageRelative(path string, offset int, tornLast bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", os.ErrClosed
	}
	keep := len(s.pending) + offset
	if keep < 0 || keep > len(s.pending) {
		return "", fmt.Errorf("blockdev: relative keep=%d outside [0,%d]", keep, len(s.pending))
	}
	if err := s.buildCrashLocked(path, keep, tornLast); err != nil {
		return "", err
	}
	return path, nil
}

// buildCrashLocked materialises the crash image. The caller holds s.mu, so the
// durable copy and the pending prefix come from one consistent instant.
func (s *Sandbox) buildCrashLocked(path string, keep int, tornLast bool) error {
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := s.durable.Seek(0, io.SeekStart); err != nil {
		out.Close()
		return err
	}
	if _, err := io.Copy(out, s.durable); err != nil {
		out.Close()
		return err
	}
	for i := 0; i < keep; i++ {
		op := s.pending[i]
		data := op.Data
		if tornLast && i == keep-1 {
			data = data[:len(data)/2]
		}
		if _, err := out.WriteAt(data, op.Off); err != nil {
			out.Close()
			return err
		}
	}
	return out.Close()
}
