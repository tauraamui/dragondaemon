// Package tsv implements TSV v2 (Time Series Video): a container that keeps
// events and video in the same file, so an event lookup returns the byte
// offset of its footage instead of a timestamp that must be resolved again.
//
// One file holds one camera for one hour. The first 64 KiB of every file is
// the search region: header, summary, a chunk directory and the event table.
// Reading that region alone answers "what happened this hour, and where is
// it". Video follows as chunks (about one minute each, always starting on a
// keyframe), each with its own keyframe index for sub-second seeking.
//
//	[ search region 64 KiB ][ chunk 0 ][ chunk 1 ] ... [ chunk n ]
//	chunk = [ chunk header 64 B ][ key index 128 x 16 B ][ records ... ]
//	record = len u32 | stream u8 | flags u8 | rsv u16 | ts i64 | payload | crc32
//
// All integers are little endian. Timestamps are Unix nanoseconds (UTC).
package tsv

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
)

const (
	FileMagic  = "TSV2"
	ChunkMagic = "TSVC"
	Version    = 2

	SearchRegionSize = 64 << 10

	// Search region layout.
	offHeader       = 0
	offCamera       = 16
	cameraNameSize  = 32
	offCodec        = 48
	offExtraLen     = 52
	offExtra        = 56
	MaxExtradata    = 512
	offSummary      = 568
	offChunkDir     = 1024
	ChunkDirSlots   = 64
	chunkDirEntSize = 24
	offEventTable   = 4096
	EventEntrySize  = 48
	EventCapacity   = (SearchRegionSize - offEventTable) / EventEntrySize // 1280

	// Chunk layout.
	ChunkHeaderSize   = 64
	KeyIndexCap       = 128
	KeyEntrySize      = 16
	ChunkPreambleSize = ChunkHeaderSize + KeyIndexCap*KeyEntrySize // 2112

	// Record framing.
	RecordHeaderSize  = 16
	RecordTrailerSize = 4
	MaxRecordPayload  = 16 << 20
)

// Codec identifies the video bitstream stored in records.
type Codec uint8

const (
	CodecUnknown Codec = 0
	CodecH264    Codec = 1
	CodecH265    Codec = 2
)

// Record flags.
const (
	FlagKey   uint8 = 1 << 0
	FlagAudio uint8 = 1 << 1
)

// Event flags.
const (
	EventOpen          uint16 = 1 << 0 // still in progress (or the writer died before closing it)
	EventContinues     uint16 = 1 << 1 // runs on into the next hour's file
	EventContinuedFrom uint16 = 1 << 2 // started in the previous hour's file
	EventAnnotated     uint16 = 1 << 3 // inserted after recording (tsvctl annotate, an offline detector)
	EventDeleted       uint16 = 1 << 4 // tombstoned: hidden from queries, still on disk
)

var (
	ErrBadMagic   = errors.New("tsv: bad magic")
	ErrCorrupt    = errors.New("tsv: corrupt record")
	ErrEventsFull = errors.New("tsv: event table full")
)

var le = binary.LittleEndian

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Header is the fixed file header at the start of the search region.
type Header struct {
	HourStart int64 // Unix ns of the hour this file covers
	Camera    string
	Codec     Codec
	Extradata []byte // decoder config, Annex-B (SPS/PPS for H.264)
}

// Summary lets a reader skip a whole file with one check.
type Summary struct {
	NChunks  uint32
	NEvents  uint32
	KindMask uint64 // bit (1<<kind) set if any event of that kind exists
	LastTS   int64  // timestamp of the last record written (as of the last chunk close)
}

// ChunkDirEntry points at one chunk.
type ChunkDirEntry struct {
	StartTS  int64
	Offset   uint64
	KindMask uint64
}

// Event is one entry in the event table. PrerollKeyOff is the byte offset of
// the keyframe record to start playback from, in this same file.
type Event struct {
	ID            uint32
	Kind          Kind
	Flags         uint16
	Confidence    float32
	StartTS       int64
	EndTS         int64 // 0 while open
	PrerollKeyOff uint64
	PrerollKeyTS  int64
	// Analysed is the version of the offline detector that has examined
	// this event's footage (0 = not yet). It lives in what was a reserved
	// field, so older files read as unanalysed.
	Analysed uint32
}

func (e Event) Open() bool      { return e.Flags&EventOpen != 0 }
func (e Event) Annotated() bool { return e.Flags&EventAnnotated != 0 }
func (e Event) Deleted() bool   { return e.Flags&EventDeleted != 0 }

// ChunkHeader is the fixed header at the start of each chunk.
type ChunkHeader struct {
	Seq      uint32
	StartTS  int64
	EndTS    int64 // 0 while the chunk is being written
	NRecords uint32
	NKeys    uint32
	DataLen  uint64 // bytes of records following the preamble
}

// KeyEntry maps a keyframe timestamp to its record's absolute file offset.
type KeyEntry struct {
	TS     int64
	Offset uint64
}

// Record is one frame (a whole access unit) as stored.
type Record struct {
	Offset  uint64 // absolute offset of the record header
	Stream  uint8
	Flags   uint8
	TS      int64
	Payload []byte
}

func (r Record) Key() bool { return r.Flags&FlagKey != 0 }

func encodeHeader(b []byte, h Header) {
	copy(b[0:4], FileMagic)
	le.PutUint16(b[4:], Version)
	le.PutUint16(b[6:], 0)
	le.PutUint64(b[8:], uint64(h.HourStart))
	name := make([]byte, cameraNameSize)
	copy(name, h.Camera)
	copy(b[offCamera:offCamera+cameraNameSize], name)
	b[offCodec] = byte(h.Codec)
	n := len(h.Extradata)
	if n > MaxExtradata {
		n = MaxExtradata
	}
	le.PutUint16(b[offExtraLen:], uint16(n))
	copy(b[offExtra:offExtra+MaxExtradata], h.Extradata[:n])
}

func decodeHeader(b []byte) (Header, error) {
	if string(b[0:4]) != FileMagic {
		return Header{}, ErrBadMagic
	}
	name := b[offCamera : offCamera+cameraNameSize]
	end := 0
	for end < len(name) && name[end] != 0 {
		end++
	}
	n := int(le.Uint16(b[offExtraLen:]))
	if n > MaxExtradata {
		n = MaxExtradata
	}
	return Header{
		HourStart: int64(le.Uint64(b[8:])),
		Camera:    string(name[:end]),
		Codec:     Codec(b[offCodec]),
		Extradata: append([]byte(nil), b[offExtra:offExtra+n]...),
	}, nil
}

func encodeSummary(b []byte, s Summary) {
	le.PutUint32(b[0:], s.NChunks)
	le.PutUint32(b[4:], s.NEvents)
	le.PutUint64(b[8:], s.KindMask)
	le.PutUint64(b[16:], uint64(s.LastTS))
}

func decodeSummary(b []byte) Summary {
	return Summary{
		NChunks:  le.Uint32(b[0:]),
		NEvents:  le.Uint32(b[4:]),
		KindMask: le.Uint64(b[8:]),
		LastTS:   int64(le.Uint64(b[16:])),
	}
}

func encodeChunkDir(b []byte, e ChunkDirEntry) {
	le.PutUint64(b[0:], uint64(e.StartTS))
	le.PutUint64(b[8:], e.Offset)
	le.PutUint64(b[16:], e.KindMask)
}

func decodeChunkDir(b []byte) ChunkDirEntry {
	return ChunkDirEntry{StartTS: int64(le.Uint64(b[0:])), Offset: le.Uint64(b[8:]), KindMask: le.Uint64(b[16:])}
}

func encodeEvent(b []byte, e Event) {
	le.PutUint32(b[0:], e.ID)
	le.PutUint16(b[4:], uint16(e.Kind))
	le.PutUint16(b[6:], e.Flags)
	le.PutUint32(b[8:], math.Float32bits(e.Confidence))
	le.PutUint32(b[12:], e.Analysed)
	le.PutUint64(b[16:], uint64(e.StartTS))
	le.PutUint64(b[24:], uint64(e.EndTS))
	le.PutUint64(b[32:], e.PrerollKeyOff)
	le.PutUint64(b[40:], uint64(e.PrerollKeyTS))
}

func decodeEvent(b []byte) Event {
	return Event{
		ID:            le.Uint32(b[0:]),
		Kind:          Kind(le.Uint16(b[4:])),
		Flags:         le.Uint16(b[6:]),
		Confidence:    math.Float32frombits(le.Uint32(b[8:])),
		StartTS:       int64(le.Uint64(b[16:])),
		EndTS:         int64(le.Uint64(b[24:])),
		PrerollKeyOff: le.Uint64(b[32:]),
		PrerollKeyTS:  int64(le.Uint64(b[40:])),
		Analysed:      le.Uint32(b[12:]),
	}
}

func encodeChunkHeader(b []byte, h ChunkHeader, keys []KeyEntry) {
	copy(b[0:4], ChunkMagic)
	le.PutUint32(b[4:], h.Seq)
	le.PutUint64(b[8:], uint64(h.StartTS))
	le.PutUint64(b[16:], uint64(h.EndTS))
	le.PutUint32(b[24:], h.NRecords)
	le.PutUint32(b[28:], h.NKeys)
	le.PutUint64(b[32:], h.DataLen)
	for i, k := range keys {
		o := ChunkHeaderSize + i*KeyEntrySize
		le.PutUint64(b[o:], uint64(k.TS))
		le.PutUint64(b[o+8:], k.Offset)
	}
	// CRC over header (minus the CRC field) and key index, written last.
	le.PutUint32(b[60:], crc32.Checksum(append(append([]byte{}, b[:60]...), b[ChunkHeaderSize:ChunkPreambleSize]...), crcTable))
}

func decodeChunkHeader(b []byte) (ChunkHeader, []KeyEntry, bool, error) {
	if string(b[0:4]) != ChunkMagic {
		return ChunkHeader{}, nil, false, ErrBadMagic
	}
	h := ChunkHeader{
		Seq:      le.Uint32(b[4:]),
		StartTS:  int64(le.Uint64(b[8:])),
		EndTS:    int64(le.Uint64(b[16:])),
		NRecords: le.Uint32(b[24:]),
		NKeys:    le.Uint32(b[28:]),
		DataLen:  le.Uint64(b[32:]),
	}
	closed := h.EndTS != 0
	if closed {
		want := le.Uint32(b[60:])
		got := crc32.Checksum(append(append([]byte{}, b[:60]...), b[ChunkHeaderSize:ChunkPreambleSize]...), crcTable)
		if want != got {
			// Header torn mid-write: treat as open and rebuild by scanning.
			closed = false
		}
	}
	var keys []KeyEntry
	if closed {
		n := int(h.NKeys)
		if n > KeyIndexCap {
			n = KeyIndexCap
		}
		keys = make([]KeyEntry, n)
		for i := range keys {
			o := ChunkHeaderSize + i*KeyEntrySize
			keys[i] = KeyEntry{TS: int64(le.Uint64(b[o:])), Offset: le.Uint64(b[o+8:])}
		}
	}
	return h, keys, closed, nil
}

// encodeRecord frames a payload: header, payload, CRC32-C over both.
func encodeRecord(stream, flags uint8, ts int64, payload []byte) []byte {
	b := make([]byte, RecordHeaderSize+len(payload)+RecordTrailerSize)
	le.PutUint32(b[0:], uint32(len(payload)))
	b[4] = stream
	b[5] = flags
	le.PutUint64(b[8:], uint64(ts))
	copy(b[RecordHeaderSize:], payload)
	n := RecordHeaderSize + len(payload)
	le.PutUint32(b[n:], crc32.Checksum(b[:n], crcTable))
	return b
}
