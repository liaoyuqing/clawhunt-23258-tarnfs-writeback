// Package journal implements the TarnFS redo journal frame format.
//
// The journal is a ring of Slots fixed-size slots. Transaction lsn (starting
// at 1) lives in slot lsn%Slots. A frame is a 24-byte header followed by the
// payload; the frame is written from the slot start and the rest of the slot
// is ignored. A frame is valid only when its magic, header checksum, payload
// checksum and length checks all pass.
//
// Slot 0 and slot Blocks-1 geometry:
//
//	slot index = lsn % Slots
//	byte offset = (journalStart + slotIndex*SlotBlocks) * 4096
package journal

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

const (
	// SlotBlocks is the number of 4096-byte blocks per journal slot.
	SlotBlocks = 8
	// SlotSize is the byte size of one journal slot.
	SlotSize = SlotBlocks * 4096
	// Slots is the number of slots in the ring.
	Slots = 64
	// Blocks is the total number of blocks occupied by the journal ring.
	Blocks = Slots * SlotBlocks
	// HeaderSize is the frame header size in bytes.
	HeaderSize = 24
	// MaxPayload is the largest payload that fits in one slot.
	MaxPayload = SlotSize - HeaderSize
)

var (
	frameMagic = uint32(0x5446524D) // "TFRM" little-endian
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
	// ErrTooLarge reports a payload that cannot fit in a single slot.
	ErrTooLarge = errors.New("journal: payload exceeds one slot")
	// ErrBadPayload reports a malformed payload.
	ErrBadPayload = errors.New("journal: malformed payload")
)

// Record kinds. The payload is a sequence of records without separators.
const (
	RecMapSet byte = 1 // inode, logical, phys
	RecCreate byte = 2 // inode, name
	RecDelete byte = 3 // inode
	RecFree   byte = 4 // phys
	RecAlloc  byte = 5 // phys
	RecSize   byte = 6 // inode, size
)

// Record is one journaled metadata delta.
type Record struct {
	Kind    byte
	Inode   uint16
	Logical uint8
	Phys    uint32
	Name    string
	Size    uint64
}

// SlotOffset returns the byte offset of the slot that holds lsn.
func SlotOffset(journalStart uint32, lsn uint64) int64 {
	idx := lsn % Slots
	return (int64(journalStart) + int64(idx*SlotBlocks)) * 4096
}

// EncodeFrame builds the bytes of one frame (header + payload).
func EncodeFrame(lsn uint64, payload []byte) ([]byte, error) {
	if len(payload) > MaxPayload {
		return nil, ErrTooLarge
	}
	b := make([]byte, HeaderSize+len(payload))
	binary.LittleEndian.PutUint32(b[0:], frameMagic)
	binary.LittleEndian.PutUint64(b[4:], lsn)
	binary.LittleEndian.PutUint32(b[12:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(b[16:], crc32.Checksum(payload, castagnoli))
	binary.LittleEndian.PutUint32(b[20:], crc32.Checksum(b[:20], castagnoli))
	copy(b[HeaderSize:], payload)
	return b, nil
}

// DecodeFrame validates one slot's worth of bytes and returns the frame.
// The returned payload aliases slot.
func DecodeFrame(slot []byte) (uint64, []byte, bool) {
	if len(slot) < SlotSize {
		return 0, nil, false
	}
	if binary.LittleEndian.Uint32(slot[0:]) != frameMagic {
		return 0, nil, false
	}
	lsn := binary.LittleEndian.Uint64(slot[4:])
	n := binary.LittleEndian.Uint32(slot[12:])
	if n > MaxPayload {
		return 0, nil, false
	}
	if crc32.Checksum(slot[:20], castagnoli) != binary.LittleEndian.Uint32(slot[20:]) {
		return 0, nil, false
	}
	payload := slot[HeaderSize : HeaderSize+n]
	if crc32.Checksum(payload, castagnoli) != binary.LittleEndian.Uint32(slot[16:]) {
		return 0, nil, false
	}
	return lsn, payload, true
}

// AppendRecord appends the encoding of r to dst.
func AppendRecord(dst []byte, r Record) []byte {
	switch r.Kind {
	case RecCreate:
		dst = append(dst, r.Kind)
		dst = binary.LittleEndian.AppendUint16(dst, r.Inode)
		dst = append(dst, byte(len(r.Name)))
		dst = append(dst, r.Name...)
	case RecMapSet:
		dst = append(dst, r.Kind)
		dst = binary.LittleEndian.AppendUint16(dst, r.Inode)
		dst = append(dst, r.Logical)
		dst = binary.LittleEndian.AppendUint32(dst, r.Phys)
	case RecDelete:
		dst = append(dst, r.Kind)
		dst = binary.LittleEndian.AppendUint16(dst, r.Inode)
	case RecFree, RecAlloc:
		dst = append(dst, r.Kind)
		dst = binary.LittleEndian.AppendUint32(dst, r.Phys)
	case RecSize:
		dst = append(dst, r.Kind)
		dst = binary.LittleEndian.AppendUint16(dst, r.Inode)
		dst = binary.LittleEndian.AppendUint64(dst, r.Size)
	}
	return dst
}

// EncodeRecords encodes records into one payload.
func EncodeRecords(recs []Record) []byte {
	var dst []byte
	for _, r := range recs {
		dst = AppendRecord(dst, r)
	}
	return dst
}

// DecodeRecords parses one payload.
func DecodeRecords(p []byte) ([]Record, error) {
	var out []Record
	for len(p) > 0 {
		kind := p[0]
		p = p[1:]
		switch kind {
		case RecCreate:
			if len(p) < 3 {
				return nil, ErrBadPayload
			}
			id := binary.LittleEndian.Uint16(p)
			n := int(p[2])
			p = p[3:]
			if n == 0 || n > 31 || len(p) < n {
				return nil, ErrBadPayload
			}
			name := string(p[:n])
			p = p[n:]
			out = append(out, Record{Kind: kind, Inode: id, Name: name})
		case RecMapSet:
			if len(p) < 7 {
				return nil, ErrBadPayload
			}
			out = append(out, Record{
				Kind:    kind,
				Inode:   binary.LittleEndian.Uint16(p[0:]),
				Logical: p[2],
				Phys:    binary.LittleEndian.Uint32(p[3:]),
			})
			p = p[7:]
		case RecDelete:
			if len(p) < 2 {
				return nil, ErrBadPayload
			}
			out = append(out, Record{Kind: kind, Inode: binary.LittleEndian.Uint16(p)})
			p = p[2:]
		case RecFree, RecAlloc:
			if len(p) < 4 {
				return nil, ErrBadPayload
			}
			out = append(out, Record{Kind: kind, Phys: binary.LittleEndian.Uint32(p)})
			p = p[4:]
		case RecSize:
			if len(p) < 10 {
				return nil, ErrBadPayload
			}
			out = append(out, Record{
				Kind:  kind,
				Inode: binary.LittleEndian.Uint16(p[0:]),
				Size:  binary.LittleEndian.Uint64(p[2:]),
			})
			p = p[10:]
		default:
			return nil, ErrBadPayload
		}
	}
	return out, nil
}

// EncodeChunks splits records into payloads that each fit in one slot.
func EncodeChunks(recs []Record) ([][]byte, error) {
	var chunks [][]byte
	var cur []byte
	for _, r := range recs {
		rec := AppendRecord(nil, r)
		if len(rec) > MaxPayload {
			return nil, ErrTooLarge
		}
		if len(cur)+len(rec) > MaxPayload {
			chunks = append(chunks, cur)
			cur = nil
		}
		cur = append(cur, rec...)
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks, nil
}
