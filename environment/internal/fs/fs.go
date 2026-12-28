// Package fs implements the TarnFS in-memory filesystem and its write-back
// engine. The starter is correct but slow: every write allocates immediately,
// every Fsync commits its own transaction with a synchronous checkpoint of the
// whole bitmap and the whole inode table, and allocation scans from the head of
// the image.
package fs

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"tarnfs/internal/blockdev"
	"tarnfs/internal/journal"
)

// Public errors. Callers match them with errors.Is.
var (
	ErrNotFound     = errors.New("tarnfs: file not found")
	ErrExist        = errors.New("tarnfs: file already exists")
	ErrNameInvalid  = errors.New("tarnfs: invalid file name")
	ErrTooLarge     = errors.New("tarnfs: file too large")
	ErrInvalidWrite = errors.New("tarnfs: write must be one aligned 4096-byte block")
	ErrNoSpace      = errors.New("tarnfs: no space left")
	ErrCorrupt      = errors.New("tarnfs: corrupt image")
	ErrClosed       = errors.New("tarnfs: filesystem closed")
	ErrIO           = errors.New("tarnfs: device I/O error")
)

// Stat is the committed metadata of one file.
type Stat struct {
	Name string
	Size int64
}

type liveInode struct {
	id         uint16
	created    bool
	deleted    bool
	pendBlocks [DirectBlocks]uint32
	pendSet    [DirectBlocks]bool
	pendMax    uint64
}

type mapChange struct {
	id      uint16
	logical uint8
	newPhys uint32
	oldPhys uint32
}

type sizeChange struct {
	id   uint16
	size uint64
}

type createChange struct {
	id   uint16
	name string
}

type deleteChange struct {
	id uint16
}

type batch struct {
	records []journal.Record
	creates []createChange
	deletes []deleteChange
	maps    []mapChange
	sizes   []sizeChange
	covered uint64
}

// FS is a mounted TarnFS image.
type FS struct {
	dev blockdev.Device
	g   geometry

	mu       sync.Mutex
	commitMu sync.Mutex
	cpMu     sync.Mutex
	closed   bool
	failed   error

	// committed metadata (as of appliedLSN)
	disk        []inode
	diskBitmap  []byte
	live        []byte // diskBitmap plus reserved-but-uncommitted blocks
	appliedLSN  uint64
	stageSeq    uint64
	appliedSeq  uint64
	ckptLSN     uint64
	cpSeq       uint64
	dirtyInode  [InodeTableBlocks]bool
	dirtyBitmap []bool
	// live namespace and staged changes
	names          map[string]uint16
	liveInodes     map[uint16]*liveInode
	pendingCreates map[uint16]string
	pendingDeletes map[uint16]bool
}

// Format initialises a fresh TarnFS image on dev.
func Format(dev blockdev.Device) error { return formatImage(dev) }

// Mount recovers and mounts the filesystem on dev.
func Mount(dev blockdev.Device) (*FS, error) {
	sbBuf := make([]byte, BlockSize)
	if _, err := readFullAt(dev, sbBuf, 0); err != nil {
		return nil, ErrCorrupt
	}
	g, err := decodeSuper(sbBuf)
	if err != nil {
		return nil, err
	}
	var bestSeq, bestLSN uint64
	found := false
	for _, blk := range []int64{checkpointBlock(1), checkpointBlock(2)} {
		buf := make([]byte, BlockSize)
		if _, err := readFullAt(dev, buf, blk); err != nil {
			continue
		}
		seq, lsn, ok := decodeCheckpoint(buf)
		if ok && (!found || seq > bestSeq) {
			found, bestSeq, bestLSN = true, seq, lsn
		}
	}
	if !found {
		return nil, ErrCorrupt
	}
	d, err := loadDiskState(dev, g)
	if err != nil {
		return nil, err
	}
	last, err := replayScan(dev, d, bestLSN+1)
	if err != nil {
		return nil, err
	}
	fs := &FS{
		dev:            dev,
		g:              g,
		disk:           d.inodes,
		diskBitmap:     d.bitmap,
		live:           append([]byte(nil), d.bitmap...),
		appliedLSN:     last,
		ckptLSN:        bestLSN,
		cpSeq:          bestSeq,
		dirtyBitmap:    make([]bool, g.bitmapBlocks),
		names:          make(map[string]uint16),
		liveInodes:     make(map[uint16]*liveInode),
		pendingCreates: make(map[uint16]string),
		pendingDeletes: make(map[uint16]bool),
	}
	for id := range fs.disk {
		if name := fs.disk[id].Name; name != "" {
			fs.names[name] = uint16(id)
		}
	}
	for i := range fs.dirtyInode {
		fs.dirtyInode[i] = true
	}
	for i := range fs.dirtyBitmap {
		fs.dirtyBitmap[i] = true
	}
	return fs, nil
}

func (fs *FS) dataBit(phys uint32) (uint32, bool) {
	if phys < fs.g.dataStart || phys >= fs.g.totalBlocks {
		return 0, false
	}
	return phys - fs.g.dataStart, true
}

func (fs *FS) markInodeDirtyLocked(id uint16) {
	fs.dirtyInode[inodeBlock(id)-InodeTableStart] = true
}

func (fs *FS) markBitmapDirtyLocked(phys uint32) {
	idx, ok := fs.dataBit(phys)
	if !ok {
		return
	}
	fs.dirtyBitmap[idx/(BlockSize*8)] = true
}

func (fs *FS) setFailed(err error) {
	fs.mu.Lock()
	if fs.failed == nil {
		fs.failed = err
	}
	fs.mu.Unlock()
}

// allocBlockLocked returns a free data block, scanning linearly from block 0.
func (fs *FS) allocBlockLocked() (uint32, bool) {
	for i := uint32(0); i < fs.g.dataBlocks; i++ {
		if !bitGet(fs.live, i) {
			bitSet(fs.live, i)
			return fs.g.dataStart + i, true
		}
	}
	return 0, false
}

// freeLiveBlockLocked releases a reserved block that was never committed.
func (fs *FS) freeLiveBlockLocked(phys uint32) {
	idx, ok := fs.dataBit(phys)
	if !ok {
		return
	}
	bitClear(fs.live, idx)
	fs.releaseBlock(phys)
}

// freeCommittedLocked releases a block that a committed transaction freed.
func (fs *FS) freeCommittedLocked(phys uint32) {
	idx, ok := fs.dataBit(phys)
	if !ok {
		return
	}
	bitClear(fs.live, idx)
	bitClear(fs.diskBitmap, idx)
	fs.markBitmapDirtyLocked(phys)
	fs.releaseBlock(phys)
}

// releaseBlock is the allocator hook for blocks returned to the free pool.
func (fs *FS) releaseBlock(phys uint32) {}

func (fs *FS) hasPendingLocked() bool {
	if len(fs.pendingCreates) > 0 || len(fs.pendingDeletes) > 0 {
		return true
	}
	for _, li := range fs.liveInodes {
		if li.deleted || li.pendMax > 0 {
			return true
		}
		for i := 0; i < DirectBlocks; i++ {
			if li.pendSet[i] {
				return true
			}
		}
	}
	return false
}

func sortedUint16Keys[V any](m map[uint16]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	return keys
}

// detachLocked removes every staged change from the live state and returns a
// batch that can be journaled and applied later.
func (fs *FS) detachLocked() *batch {
	b := &batch{covered: fs.stageSeq}
	for _, id := range sortedUint16Keys(fs.pendingCreates) {
		uid := uint16(id)
		name := fs.pendingCreates[uid]
		delete(fs.pendingCreates, uid)
		b.creates = append(b.creates, createChange{id: uid, name: name})
		b.records = append(b.records, journal.Record{Kind: journal.RecCreate, Inode: uid, Name: name})
		if li := fs.liveInodes[uid]; li != nil {
			li.created = false
		}
	}
	for _, id := range sortedUint16Keys(fs.pendingDeletes) {
		uid := uint16(id)
		delete(fs.pendingDeletes, uid)
		b.deletes = append(b.deletes, deleteChange{id: uid})
		for _, phys := range fs.disk[uid].Blocks {
			if phys != 0 {
				b.records = append(b.records, journal.Record{Kind: journal.RecFree, Phys: phys})
			}
		}
		b.records = append(b.records, journal.Record{Kind: journal.RecDelete, Inode: uid})
		if li := fs.liveInodes[uid]; li != nil {
			li.deleted = true
		}
	}
	liveIDs := make([]int, 0, len(fs.liveInodes))
	for id := range fs.liveInodes {
		liveIDs = append(liveIDs, int(id))
	}
	sort.Ints(liveIDs)
	for _, id := range liveIDs {
		uid := uint16(id)
		li := fs.liveInodes[uid]
		if li == nil || li.deleted {
			continue
		}
		changed := false
		for l := 0; l < DirectBlocks; l++ {
			if !li.pendSet[l] {
				continue
			}
			newPhys := li.pendBlocks[l]
			oldPhys := fs.disk[uid].Blocks[l]
			li.pendSet[l] = false
			li.pendBlocks[l] = 0
			b.maps = append(b.maps, mapChange{id: uid, logical: uint8(l), newPhys: newPhys, oldPhys: oldPhys})
			b.records = append(b.records, journal.Record{Kind: journal.RecMapSet, Inode: uid, Logical: uint8(l), Phys: newPhys})
			b.records = append(b.records, journal.Record{Kind: journal.RecAlloc, Phys: newPhys})
			if oldPhys != 0 {
				b.records = append(b.records, journal.Record{Kind: journal.RecFree, Phys: oldPhys})
			}
			changed = true
		}
		if li.pendMax > 0 {
			newSize := fs.disk[uid].Size
			if li.pendMax > newSize {
				newSize = li.pendMax
			}
			li.pendMax = 0
			if newSize > fs.disk[uid].Size {
				b.sizes = append(b.sizes, sizeChange{id: uid, size: newSize})
				b.records = append(b.records, journal.Record{Kind: journal.RecSize, Inode: uid, Size: newSize})
			}
			changed = true
		}
		_ = changed
	}
	return b
}

// applyBatchLocked publishes a durable batch into the committed state.
func (fs *FS) applyBatchLocked(b *batch, lastLSN uint64) {
	for _, c := range b.creates {
		fs.disk[c.id] = inode{Name: c.name}
		fs.markInodeDirtyLocked(c.id)
		if li := fs.liveInodes[c.id]; li != nil {
			li.created = false
		}
	}
	for _, d := range b.deletes {
		for _, phys := range fs.disk[d.id].Blocks {
			if phys != 0 {
				fs.freeCommittedLocked(phys)
			}
		}
		fs.disk[d.id] = inode{}
		fs.markInodeDirtyLocked(d.id)
		delete(fs.liveInodes, d.id)
	}
	for _, m := range b.maps {
		if m.oldPhys != 0 {
			fs.freeCommittedLocked(m.oldPhys)
		}
		fs.disk[m.id].Blocks[m.logical] = m.newPhys
		if idx, ok := fs.dataBit(m.newPhys); ok {
			bitSet(fs.diskBitmap, idx)
			fs.markBitmapDirtyLocked(m.newPhys)
		}
		fs.markInodeDirtyLocked(m.id)
	}
	for _, s := range b.sizes {
		fs.disk[s.id].Size = s.size
		fs.markInodeDirtyLocked(s.id)
	}
	if b.covered > fs.appliedSeq {
		fs.appliedSeq = b.covered
	}
	fs.appliedLSN = lastLSN
}

func (fs *FS) writeFrame(lsn uint64, payload []byte) error {
	frame, err := journal.EncodeFrame(lsn, payload)
	if err != nil {
		return err
	}
	off := journal.SlotOffset(fs.g.journalStart, lsn)
	if err := writeFullAt(fs.dev, frame, off); err != nil {
		return fmt.Errorf("%w: %v", ErrIO, err)
	}
	if err := fs.dev.Sync(); err != nil {
		return fmt.Errorf("%w: %v", ErrIO, err)
	}
	return nil
}

// commitRound journals and publishes one batch of staged changes, then
// checkpoints synchronously. Concurrent callers are serialised.
func (fs *FS) commitRound() error {
	fs.commitMu.Lock()
	defer fs.commitMu.Unlock()
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return ErrClosed
	}
	if fs.failed != nil {
		err := fs.failed
		fs.mu.Unlock()
		return err
	}
	if !fs.hasPendingLocked() {
		fs.mu.Unlock()
		return nil
	}
	b := fs.detachLocked()
	lsn := fs.appliedLSN + 1
	fs.mu.Unlock()

	chunks, err := journal.EncodeChunks(b.records)
	if err != nil {
		fs.setFailed(err)
		return err
	}
	if len(chunks) == 0 {
		return nil
	}
	for _, payload := range chunks {
		if err := fs.writeFrame(lsn, payload); err != nil {
			fs.setFailed(err)
			return err
		}
		lsn++
	}
	last := lsn - 1
	fs.mu.Lock()
	fs.applyBatchLocked(b, last)
	fs.mu.Unlock()
	if err := fs.checkpointOnce(); err != nil {
		fs.setFailed(err)
		return err
	}
	return nil
}

// checkpointOnce writes the whole inode table and the whole bitmap, then the
// checkpoint slot, syncing after each stage. The starter always checkpoints
// the complete metadata even when one block changed.
func (fs *FS) checkpointOnce() error {
	fs.cpMu.Lock()
	defer fs.cpMu.Unlock()
	fs.mu.Lock()
	target := fs.appliedLSN
	if target == fs.ckptLSN {
		fs.mu.Unlock()
		return nil
	}
	seq := fs.cpSeq + 1
	inodeBytes := make([]byte, InodeTableBlocks*BlockSize)
	for id := 0; id < InodeCount; id++ {
		encodeInode(fs.disk[id], inodeBytes[id*InodeSize:(id+1)*InodeSize])
	}
	bitmap := append([]byte(nil), fs.diskBitmap...)
	fs.mu.Unlock()

	for b := 0; b < InodeTableBlocks; b++ {
		if err := writeFullAt(fs.dev, inodeBytes[b*BlockSize:(b+1)*BlockSize], int64(InodeTableStart+b)*BlockSize); err != nil {
			return fmt.Errorf("%w: %v", ErrIO, err)
		}
	}
	for b := 0; b < len(bitmap)/BlockSize; b++ {
		if err := writeFullAt(fs.dev, bitmap[b*BlockSize:(b+1)*BlockSize], int64(BitmapStart+b)*BlockSize); err != nil {
			return fmt.Errorf("%w: %v", ErrIO, err)
		}
	}
	if err := fs.dev.Sync(); err != nil {
		return fmt.Errorf("%w: %v", ErrIO, err)
	}
	if err := writeFullAt(fs.dev, encodeCheckpoint(seq, target), checkpointBlock(seq)); err != nil {
		return fmt.Errorf("%w: %v", ErrIO, err)
	}
	if err := fs.dev.Sync(); err != nil {
		return fmt.Errorf("%w: %v", ErrIO, err)
	}
	fs.mu.Lock()
	fs.ckptLSN = target
	fs.cpSeq = seq
	fs.mu.Unlock()
	return nil
}

// Create stages a new empty file. It becomes durable with the next commit.
func (fs *FS) Create(name string) error {
	if !validName(name) {
		return ErrNameInvalid
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return ErrClosed
	}
	if fs.failed != nil {
		return fs.failed
	}
	if _, ok := fs.names[name]; ok {
		return ErrExist
	}
	id := -1
	for i := 0; i < InodeCount; i++ {
		if fs.disk[i].Name != "" {
			continue
		}
		if _, pending := fs.pendingCreates[uint16(i)]; pending {
			continue
		}
		id = i
		break
	}
	if id < 0 {
		return ErrNoSpace
	}
	uid := uint16(id)
	fs.names[name] = uid
	fs.pendingCreates[uid] = name
	li := &liveInode{id: uid, created: true}
	fs.liveInodes[uid] = li
	fs.stageSeq++
	return nil
}

// Remove unlinks name. The inode and its blocks are freed at the next commit.
func (fs *FS) Remove(name string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return ErrClosed
	}
	if fs.failed != nil {
		return fs.failed
	}
	uid, ok := fs.names[name]
	if !ok {
		return ErrNotFound
	}
	delete(fs.names, name)
	li := fs.liveInodes[uid]
	if _, uncommitted := fs.pendingCreates[uid]; uncommitted && fs.disk[uid].Name == "" {
		delete(fs.pendingCreates, uid)
		if li != nil {
			for l := 0; l < DirectBlocks; l++ {
				if li.pendSet[l] {
					fs.freeLiveBlockLocked(li.pendBlocks[l])
					li.pendSet[l] = false
					li.pendBlocks[l] = 0
				}
			}
		}
		delete(fs.liveInodes, uid)
		fs.stageSeq++
		return nil
	}
	if li == nil {
		li = &liveInode{id: uid}
		fs.liveInodes[uid] = li
	}
	for l := 0; l < DirectBlocks; l++ {
		if li.pendSet[l] {
			fs.freeLiveBlockLocked(li.pendBlocks[l])
			li.pendSet[l] = false
			li.pendBlocks[l] = 0
		}
	}
	li.pendMax = 0
	fs.pendingDeletes[uid] = true
	fs.stageSeq++
	return nil
}

// Open returns a handle for the committed name.
func (fs *FS) Open(name string) (*File, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return nil, ErrClosed
	}
	uid, ok := fs.names[name]
	if !ok {
		return nil, ErrNotFound
	}
	return &File{fs: fs, id: uid}, nil
}

// Stat returns the committed metadata of name.
func (fs *FS) Stat(name string) (Stat, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return Stat{}, ErrClosed
	}
	uid, ok := fs.names[name]
	if !ok {
		return Stat{}, ErrNotFound
	}
	return Stat{Name: name, Size: int64(fs.disk[uid].Size)}, nil
}

// List returns all names sorted with their committed sizes.
func (fs *FS) List() ([]Stat, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return nil, ErrClosed
	}
	out := make([]Stat, 0, len(fs.names))
	for name, uid := range fs.names {
		out = append(out, Stat{Name: name, Size: int64(fs.disk[uid].Size)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (fs *FS) writeAt(id uint16, p []byte, off int64) (int, error) {
	if len(p) != BlockSize || off < 0 || off%BlockSize != 0 || off+BlockSize > MaxFileSize {
		return 0, ErrInvalidWrite
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return 0, ErrClosed
	}
	if fs.failed != nil {
		return 0, fs.failed
	}
	if !fs.inodeWritableLocked(id) {
		return 0, ErrNotFound
	}
	li := fs.liveInodes[id]
	if li == nil {
		li = &liveInode{id: id}
		fs.liveInodes[id] = li
	}
	logical := uint8(off / BlockSize)
	phys, ok := fs.allocBlockLocked()
	if !ok {
		return 0, ErrNoSpace
	}
	if err := writeFullAt(fs.dev, p, int64(phys)*BlockSize); err != nil {
		fs.freeLiveBlockLocked(phys)
		return 0, fmt.Errorf("%w: %v", ErrIO, err)
	}
	if li.pendSet[logical] {
		fs.freeLiveBlockLocked(li.pendBlocks[logical])
	}
	li.pendBlocks[logical] = phys
	li.pendSet[logical] = true
	sz := uint64(off + BlockSize)
	if sz > li.pendMax {
		li.pendMax = sz
	}
	fs.stageSeq++
	return BlockSize, nil
}

func (fs *FS) readAt(id uint16, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, ErrInvalidWrite
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed {
		return 0, ErrClosed
	}
	if fs.failed != nil {
		return 0, fs.failed
	}
	if _, gone := fs.pendingDeletes[id]; gone {
		return 0, ErrNotFound
	}
	li := fs.liveInodes[id]
	if li != nil && li.deleted {
		return 0, ErrNotFound
	}
	d := fs.disk[id]
	if d.Name == "" && li == nil {
		if _, ok := fs.pendingCreates[id]; !ok {
			return 0, ErrNotFound
		}
	}
	size := int64(d.Size)
	if off >= size {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > size-off {
		n = int(size - off)
	}
	buf := make([]byte, BlockSize)
	done := 0
	for done < n {
		cur := off + int64(done)
		logical := int(cur / BlockSize)
		inBlock := int(cur % BlockSize)
		chunk := BlockSize - inBlock
		if chunk > n-done {
			chunk = n - done
		}
		phys := d.Blocks[logical]
		if phys == 0 {
			for i := 0; i < chunk; i++ {
				p[done+i] = 0
			}
		} else {
			if _, err := readFullAt(fs.dev, buf, int64(phys)*BlockSize); err != nil {
				return done, fmt.Errorf("%w: %v", ErrIO, err)
			}
			copy(p[done:done+chunk], buf[inBlock:inBlock+chunk])
		}
		done += chunk
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (fs *FS) fsync(id uint16) error {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return ErrClosed
	}
	if fs.failed != nil {
		err := fs.failed
		fs.mu.Unlock()
		return err
	}
	if !fs.inodeWritableLocked(id) {
		fs.mu.Unlock()
		return ErrNotFound
	}
	target := fs.stageSeq
	fs.mu.Unlock()
	for {
		fs.mu.Lock()
		if fs.failed != nil {
			err := fs.failed
			fs.mu.Unlock()
			return err
		}
		applied := fs.appliedSeq
		fs.mu.Unlock()
		if applied >= target {
			return nil
		}
		if err := fs.commitRound(); err != nil {
			return err
		}
	}
}

// inodeWritableLocked reports whether id currently names a live file.
func (fs *FS) inodeWritableLocked(id uint16) bool {
	if _, gone := fs.pendingDeletes[id]; gone {
		return false
	}
	if li := fs.liveInodes[id]; li != nil {
		// A live inode stays writable while its create or delete commit is in
		// flight (detached but not yet applied).
		return !li.deleted
	}
	if fs.disk[id].Name != "" {
		return true
	}
	_, pending := fs.pendingCreates[id]
	return pending
}

// Sync commits all staged changes and waits for them to be checkpointed.
func (fs *FS) Sync() error {
	for {
		fs.mu.Lock()
		if fs.closed {
			fs.mu.Unlock()
			return ErrClosed
		}
		if fs.failed != nil {
			err := fs.failed
			fs.mu.Unlock()
			return err
		}
		pending := fs.hasPendingLocked()
		fs.mu.Unlock()
		if !pending {
			break
		}
		if err := fs.commitRound(); err != nil {
			return err
		}
	}
	return fs.checkpointOnce()
}

// Close commits, checkpoints, then closes the device.
func (fs *FS) Close() error {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return nil
	}
	fs.mu.Unlock()
	if err := fs.Sync(); err != nil {
		return err
	}
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return nil
	}
	fs.closed = true
	fs.mu.Unlock()
	return fs.dev.Close()
}

// File is an open handle to one inode.
type File struct {
	fs     *FS
	id     uint16
	mu     sync.Mutex
	closed bool
}

func (f *File) check() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return ErrClosed
	}
	return nil
}

// ReadAt reads committed bytes. Uncommitted writes are not visible.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if err := f.check(); err != nil {
		return 0, err
	}
	return f.fs.readAt(f.id, p, off)
}

// WriteAt stages one 4096-byte block at a block-aligned offset.
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	if err := f.check(); err != nil {
		return 0, err
	}
	return f.fs.writeAt(f.id, p, off)
}

// Fsync makes every staged write of this handle durable before returning.
func (f *File) Fsync() error {
	if err := f.check(); err != nil {
		return err
	}
	return f.fs.fsync(f.id)
}

// Close closes this handle only.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}
