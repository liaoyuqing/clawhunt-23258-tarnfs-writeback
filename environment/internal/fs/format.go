package fs

import (
	"encoding/binary"
	"errors"
	"hash/crc32"

	"tarnfs/internal/blockdev"
	"tarnfs/internal/journal"
)

// On-disk geometry. The block layout is fixed by the task contract:
//
//	block 0                  superblock
//	blocks 1..2              two alternating checkpoint slots
//	blocks 3..258            inode table (4096 inodes x 256 bytes = 256 blocks)
//	next bitmapBlocks blocks allocation bitmap (one bit per data block)
//	next journal.Blocks      redo journal ring (64 slots x 8 blocks)
//	remainder                data blocks
const (
	BlockSize          = blockdev.BlockSize
	InodeCount         = 4096
	InodeSize          = 256
	InodeTableStart    = 3
	InodeTableBlocks   = InodeCount * InodeSize / BlockSize
	BitmapStart        = InodeTableStart + InodeTableBlocks
	DirectBlocks       = 28
	NameMax            = 31
	MaxFileSize        = DirectBlocks * BlockSize
	SuperMagic         = "TARNFS01"
	superSize          = 72
	checkpointMagic    = uint32(0x5446434B) // "TFCK"
	checkpointSlotBase = 1
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// geometry is the decoded superblock.
type geometry struct {
	totalBlocks  uint32
	bitmapBlocks uint32
	journalStart uint32
	dataStart    uint32
	dataBlocks   uint32
}

func computeGeometry(totalBlocks uint32) geometry {
	// Upper bound: one bit per total block, rounded up to whole bitmap blocks.
	bitmapBytes := (uint64(totalBlocks) + 7) / 8
	bmBlocks := uint32((bitmapBytes + BlockSize - 1) / BlockSize)
	journalStart := BitmapStart + bmBlocks
	dataStart := journalStart + journal.Blocks
	return geometry{
		totalBlocks:  totalBlocks,
		bitmapBlocks: bmBlocks,
		journalStart: journalStart,
		dataStart:    dataStart,
		dataBlocks:   totalBlocks - dataStart,
	}
}

func encodeSuper(g geometry) []byte {
	b := make([]byte, BlockSize)
	copy(b[0:8], SuperMagic)
	le := binary.LittleEndian
	le.PutUint32(b[8:], 1)
	le.PutUint32(b[12:], BlockSize)
	le.PutUint32(b[16:], g.totalBlocks)
	le.PutUint32(b[20:], InodeCount)
	le.PutUint32(b[24:], InodeSize)
	le.PutUint32(b[28:], InodeTableStart)
	le.PutUint32(b[32:], InodeTableBlocks)
	le.PutUint32(b[36:], BitmapStart)
	le.PutUint32(b[40:], g.bitmapBlocks)
	le.PutUint32(b[44:], g.journalStart)
	le.PutUint32(b[48:], journal.Blocks)
	le.PutUint32(b[52:], journal.SlotBlocks)
	le.PutUint32(b[56:], journal.Slots)
	le.PutUint32(b[60:], g.dataStart)
	le.PutUint32(b[64:], g.dataBlocks)
	le.PutUint32(b[68:], crc32.Checksum(b[:68], castagnoli))
	return b
}

func decodeSuper(b []byte) (geometry, error) {
	var g geometry
	if len(b) < BlockSize || string(b[0:8]) != SuperMagic {
		return g, ErrCorrupt
	}
	le := binary.LittleEndian
	if crc32.Checksum(b[:68], castagnoli) != le.Uint32(b[68:]) {
		return g, ErrCorrupt
	}
	if le.Uint32(b[8:]) != 1 || le.Uint32(b[12:]) != BlockSize {
		return g, ErrCorrupt
	}
	if le.Uint32(b[20:]) != InodeCount || le.Uint32(b[24:]) != InodeSize ||
		le.Uint32(b[28:]) != InodeTableStart || le.Uint32(b[32:]) != InodeTableBlocks ||
		le.Uint32(b[36:]) != BitmapStart {
		return g, ErrCorrupt
	}
	if le.Uint32(b[48:]) != journal.Blocks || le.Uint32(b[52:]) != journal.SlotBlocks ||
		le.Uint32(b[56:]) != journal.Slots {
		return g, ErrCorrupt
	}
	g.totalBlocks = le.Uint32(b[16:])
	g.bitmapBlocks = le.Uint32(b[40:])
	g.journalStart = le.Uint32(b[44:])
	g.dataStart = le.Uint32(b[60:])
	g.dataBlocks = le.Uint32(b[64:])
	want := computeGeometry(g.totalBlocks)
	if g != want {
		return g, ErrCorrupt
	}
	if g.dataBlocks < 1024 || uint64(g.dataBlocks)+8 > uint64(totalBitmapBits(g)) {
		return g, ErrCorrupt
	}
	return g, nil
}

func totalBitmapBits(g geometry) uint64 { return uint64(g.bitmapBlocks) * BlockSize * 8 }

func encodeCheckpoint(seq, lsn uint64) []byte {
	b := make([]byte, BlockSize)
	le := binary.LittleEndian
	le.PutUint32(b[0:], checkpointMagic)
	le.PutUint64(b[4:], seq)
	le.PutUint64(b[12:], lsn)
	le.PutUint32(b[20:], crc32.Checksum(b[:20], castagnoli))
	return b
}

func decodeCheckpoint(b []byte) (seq, lsn uint64, ok bool) {
	if len(b) < BlockSize {
		return 0, 0, false
	}
	le := binary.LittleEndian
	if le.Uint32(b[0:]) != checkpointMagic {
		return 0, 0, false
	}
	if crc32.Checksum(b[:20], castagnoli) != le.Uint32(b[20:]) {
		return 0, 0, false
	}
	return le.Uint64(b[4:]), le.Uint64(b[12:]), true
}

func checkpointBlock(seq uint64) int64 {
	return int64(checkpointSlotBase+(seq%2)) * BlockSize
}

// inode is the on-disk record of one file.
type inode struct {
	Name   string
	Size   uint64
	Blocks [DirectBlocks]uint32
}

func encodeInode(in inode, dst []byte) {
	for i := range dst {
		dst[i] = 0
	}
	copy(dst[0:NameMax+1], in.Name)
	binary.LittleEndian.PutUint64(dst[32:], in.Size)
	for i := 0; i < DirectBlocks; i++ {
		binary.LittleEndian.PutUint32(dst[40+i*4:], in.Blocks[i])
	}
}

func decodeInode(src []byte) inode {
	var in inode
	n := 0
	for n < NameMax+1 && src[n] != 0 {
		n++
	}
	in.Name = string(src[:n])
	in.Size = binary.LittleEndian.Uint64(src[32:])
	for i := 0; i < DirectBlocks; i++ {
		in.Blocks[i] = binary.LittleEndian.Uint32(src[40+i*4:])
	}
	return in
}

func inodeBlock(id uint16) uint32 { return InodeTableStart + uint32(id)/(BlockSize/InodeSize) }

func validName(name string) bool {
	if len(name) == 0 || len(name) > NameMax {
		return false
	}
	if name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	return true
}

// diskState is the committed metadata state: exactly what a checkpoint writes
// and what journal replay operates on.
type diskState struct {
	g      geometry
	inodes []inode
	bitmap []byte
}

func newDiskState(g geometry) *diskState {
	return &diskState{
		g:      g,
		inodes: make([]inode, InodeCount),
		bitmap: make([]byte, int(g.bitmapBlocks)*BlockSize),
	}
}

func bitGet(bm []byte, i uint32) bool {
	return bm[i>>3]&(1<<(i&7)) != 0
}

func bitSet(bm []byte, i uint32) {
	bm[i>>3] |= 1 << (i & 7)
}

func bitClear(bm []byte, i uint32) {
	bm[i>>3] &^= 1 << (i & 7)
}

func (d *diskState) dataBit(phys uint32) (uint32, bool) {
	if phys < d.g.dataStart || phys >= d.g.totalBlocks {
		return 0, false
	}
	return phys - d.g.dataStart, true
}

// applyRecord applies one journaled delta. It is idempotent so replaying the
// same frame twice converges to the same state.
func (d *diskState) applyRecord(r journal.Record) error {
	switch r.Kind {
	case journal.RecCreate:
		if int(r.Inode) >= InodeCount || !validName(r.Name) {
			return ErrCorrupt
		}
		d.inodes[r.Inode] = inode{Name: r.Name}
	case journal.RecDelete:
		if int(r.Inode) >= InodeCount {
			return ErrCorrupt
		}
		d.inodes[r.Inode] = inode{}
	case journal.RecMapSet:
		if int(r.Inode) >= InodeCount || int(r.Logical) >= DirectBlocks {
			return ErrCorrupt
		}
		if r.Phys != 0 {
			if _, ok := d.dataBit(r.Phys); !ok {
				return ErrCorrupt
			}
		}
		d.inodes[r.Inode].Blocks[r.Logical] = r.Phys
	case journal.RecSize:
		if int(r.Inode) >= InodeCount || r.Size > MaxFileSize {
			return ErrCorrupt
		}
		d.inodes[r.Inode].Size = r.Size
	case journal.RecAlloc:
		idx, ok := d.dataBit(r.Phys)
		if !ok {
			return ErrCorrupt
		}
		bitSet(d.bitmap, idx)
	case journal.RecFree:
		idx, ok := d.dataBit(r.Phys)
		if !ok {
			return ErrCorrupt
		}
		bitClear(d.bitmap, idx)
	default:
		return ErrCorrupt
	}
	return nil
}

// loadDiskState reads and validates the committed metadata from the device.
func loadDiskState(dev blockdev.Device, g geometry) (*diskState, error) {
	d := newDiskState(g)
	buf := make([]byte, BlockSize)
	for b := uint32(0); b < InodeTableBlocks; b++ {
		if _, err := readFullAt(dev, buf, int64(InodeTableStart+b)*BlockSize); err != nil {
			return nil, ErrCorrupt
		}
		for j := 0; j < BlockSize/InodeSize; j++ {
			id := int(b)*(BlockSize/InodeSize) + j
			in := decodeInode(buf[j*InodeSize : (j+1)*InodeSize])
			if in.Name != "" && !validName(in.Name) {
				return nil, ErrCorrupt
			}
			d.inodes[id] = in
		}
	}
	for b := uint32(0); b < g.bitmapBlocks; b++ {
		off := int64(BitmapStart+b) * BlockSize
		dst := d.bitmap[int(b)*BlockSize : int(b+1)*BlockSize]
		if _, err := readFullAt(dev, dst, off); err != nil {
			return nil, ErrCorrupt
		}
	}
	return d, nil
}

func readFullAt(dev blockdev.Device, p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		n, err := dev.ReadAt(p[total:], off+int64(total))
		total += n
		if err != nil {
			if total == len(p) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, errors.New("tarnfs: short device read")
		}
	}
	return total, nil
}

func writeFullAt(dev blockdev.Device, p []byte, off int64) error {
	total := 0
	for total < len(p) {
		n, err := dev.WriteAt(p[total:], off+int64(total))
		total += n
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("tarnfs: short device write")
		}
	}
	return nil
}

// replayScan replays valid journal frames starting at lsn from. It returns the
// last lsn applied (from-1 when nothing was replayed).
func replayScan(dev blockdev.Device, d *diskState, from uint64) (uint64, error) {
	buf := make([]byte, journal.SlotSize)
	last := from - 1
	for lsn := from; ; lsn++ {
		off := journal.SlotOffset(d.g.journalStart, lsn)
		if _, err := readFullAt(dev, buf, off); err != nil {
			return last, nil
		}
		flsn, payload, ok := journal.DecodeFrame(buf)
		if !ok || flsn != lsn {
			return last, nil
		}
		recs, err := journal.DecodeRecords(payload)
		if err != nil {
			return last, nil
		}
		for _, r := range recs {
			if err := d.applyRecord(r); err != nil {
				return last, err
			}
		}
		last = lsn
	}
}

// formatImage initialises a fresh filesystem on dev.
func formatImage(dev blockdev.Device) error {
	size, err := dev.Size()
	if err != nil {
		return err
	}
	if size <= 0 || size%BlockSize != 0 {
		return ErrCorrupt
	}
	if size/BlockSize > int64(^uint32(0)) {
		return ErrCorrupt
	}
	total := uint32(size / BlockSize)
	g := computeGeometry(total)
	if g.dataStart >= total || g.dataBlocks < 1024 {
		return errors.New("tarnfs: image too small")
	}
	zero := make([]byte, BlockSize)
	for b := uint32(InodeTableStart); b < g.dataStart; b++ {
		if err := writeFullAt(dev, zero, int64(b)*BlockSize); err != nil {
			return err
		}
	}
	if err := writeFullAt(dev, encodeSuper(g), 0); err != nil {
		return err
	}
	if err := writeFullAt(dev, encodeCheckpoint(1, 0), checkpointBlock(1)); err != nil {
		return err
	}
	return dev.Sync()
}
