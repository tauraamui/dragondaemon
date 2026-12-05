package tsv

import (
	"bufio"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"sort"
)

// Index is everything in a file's search region: one 64 KiB read.
type Index struct {
	Path    string
	Header  Header
	Summary Summary
	Dir     []ChunkDirEntry
	Events  []Event
}

// ReadIndex reads only the search region of a file.
func ReadIndex(path string) (*Index, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	idx, err := readIndex(f)
	if err != nil {
		return nil, err
	}
	idx.Path = path
	return idx, nil
}

func readIndex(r io.ReaderAt) (*Index, error) {
	b := make([]byte, SearchRegionSize)
	if _, err := r.ReadAt(b, 0); err != nil {
		return nil, err
	}
	hdr, err := decodeHeader(b)
	if err != nil {
		return nil, err
	}
	idx := &Index{Header: hdr, Summary: decodeSummary(b[offSummary:])}
	n := int(idx.Summary.NChunks)
	if n > ChunkDirSlots {
		n = ChunkDirSlots
	}
	for i := 0; i < n; i++ {
		idx.Dir = append(idx.Dir, decodeChunkDir(b[offChunkDir+i*chunkDirEntSize:]))
	}
	m := int(idx.Summary.NEvents)
	if m > EventCapacity {
		m = EventCapacity
	}
	for i := 0; i < m; i++ {
		ev := decodeEvent(b[offEventTable+i*EventEntrySize:])
		if ev.ID == 0 {
			break // summary updated ahead of a torn event write
		}
		idx.Events = append(idx.Events, ev)
	}
	return idx, nil
}

// File is an open TSV file for seeking and reading frames.
type File struct {
	*Index
	f    *os.File
	size int64
}

func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	idx, err := readIndex(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	idx.Path = path
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &File{Index: idx, f: f, size: st.Size()}, nil
}

func (f *File) Close() error { return f.f.Close() }

func (f *File) chunkEnd(i int) uint64 {
	if i+1 < len(f.Dir) {
		return f.Dir[i+1].Offset
	}
	return uint64(f.size)
}

// Chunk returns a chunk's header and key index, rebuilding them by scan if
// the chunk is still being written.
func (f *File) Chunk(i int) (ChunkHeader, []KeyEntry, error) {
	h, k, _, err := readChunk(f.f, f.Dir[i].Offset, f.chunkEnd(i))
	return h, k, err
}

// SeekTime finds the keyframe to start from to show time ts: the chunk
// directory narrows it to a minute, the key index to a GOP.
func (f *File) SeekTime(ts int64) (KeyEntry, error) {
	if len(f.Dir) == 0 {
		return KeyEntry{}, io.EOF
	}
	ci := sort.Search(len(f.Dir), func(i int) bool { return f.Dir[i].StartTS > ts }) - 1
	if ci < 0 {
		ci = 0
	}
	_, keys, err := f.Chunk(ci)
	if err != nil {
		return KeyEntry{}, err
	}
	if len(keys) == 0 {
		return KeyEntry{}, io.EOF
	}
	ki := sort.Search(len(keys), func(i int) bool { return keys[i].TS > ts }) - 1
	if ki < 0 {
		ki = 0
	}
	return keys[ki], nil
}

var errStop = errors.New("stop")

// Records calls fn for each record from the record at offset from, across
// chunk boundaries, until a record's timestamp passes until (0 = no limit).
func (f *File) Records(from uint64, until int64, fn func(Record) error) error {
	ci := sort.Search(len(f.Dir), func(i int) bool { return f.Dir[i].Offset > from }) - 1
	if ci < 0 {
		ci = 0
		from = 0
	}
	for ; ci < len(f.Dir); ci++ {
		start := f.Dir[ci].Offset + ChunkPreambleSize
		if from > start {
			start = from
		}
		err := scanRecords(f.f, start, f.chunkEnd(ci), func(r Record, _ uint64) error {
			if until != 0 && r.TS > until {
				return errStop
			}
			return fn(r)
		}, true)
		if err == errStop {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// scanRecords reads records in [start, end). It stops quietly at the first
// record that is short or fails its CRC: that is the torn tail of a chunk
// that was being written.
func scanRecords(r io.ReaderAt, start, end uint64, fn func(Record, uint64) error, keepPayload bool) error {
	if end <= start {
		return nil
	}
	br := bufio.NewReaderSize(io.NewSectionReader(r, int64(start), int64(end-start)), 1<<20)
	off := start
	hdr := make([]byte, RecordHeaderSize)
	var buf []byte
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			return nil
		}
		n := le.Uint32(hdr[0:])
		if n > MaxRecordPayload {
			return nil
		}
		need := int(n) + RecordTrailerSize
		if cap(buf) < need {
			buf = make([]byte, need)
		}
		buf = buf[:need]
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil
		}
		c := crc32.Update(crc32.Checksum(hdr, crcTable), crcTable, buf[:n])
		if c != le.Uint32(buf[n:]) {
			return nil
		}
		rec := Record{Offset: off, Stream: hdr[4], Flags: hdr[5], TS: int64(le.Uint64(hdr[8:]))}
		if keepPayload {
			rec.Payload = append([]byte(nil), buf[:n]...)
		}
		size := uint64(RecordHeaderSize + need)
		if err := fn(rec, size); err != nil {
			return err
		}
		off += size
	}
}
