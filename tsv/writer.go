package tsv

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

var (
	ErrNeedKey  = errors.New("tsv: a chunk must start with a keyframe")
	ErrFileFull = errors.New("tsv: chunk directory full")
)

// Writer appends frames and events to a single hour file.
//
// Write ordering keeps the file readable at every point and recoverable
// after a crash: record bytes first, then the chunk header and key index
// (on chunk close), then the chunk directory and summary in the search
// region. Events are written in place in the zero-filled event table.
type Writer struct {
	f        *os.File
	path     string
	hdr      Header
	sum      Summary
	dir      []ChunkDirEntry
	events   []Event
	pos      uint64
	cur      *openChunk
	keys     []KeyEntry // every keyframe in this file, for preroll lookup
	ChunkDur time.Duration
}

type openChunk struct {
	idx  int
	off  uint64
	hdr  ChunkHeader
	keys []KeyEntry
	last int64
}

// OpenWriter creates path, or reopens it and recovers its tail if it
// already exists (for example after a crash or restart within the hour).
func OpenWriter(path string, hdr Header) (*Writer, error) {
	if _, err := os.Stat(path); err == nil {
		return recoverWriter(path)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return nil, err
	}
	region := make([]byte, SearchRegionSize)
	encodeHeader(region, hdr)
	if _, err := f.WriteAt(region, 0); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	return &Writer{f: f, path: path, hdr: hdr, pos: SearchRegionSize, ChunkDur: time.Minute}, nil
}

func (w *Writer) Path() string     { return w.path }
func (w *Writer) Header() Header   { return w.hdr }
func (w *Writer) Summary() Summary { return w.sum }
func (w *Writer) Events() []Event  { return append([]Event(nil), w.events...) }

// WriteFrame appends one access unit. A new chunk starts on the first
// keyframe after ChunkDur, or when the current chunk's key index is full.
func (w *Writer) WriteFrame(stream, flags uint8, ts int64, payload []byte) (uint64, error) {
	if len(payload) > MaxRecordPayload {
		return 0, fmt.Errorf("tsv: payload of %d bytes exceeds limit", len(payload))
	}
	key := flags&FlagKey != 0
	if w.cur == nil {
		if !key {
			return 0, ErrNeedKey
		}
		if err := w.startChunk(ts); err != nil {
			return 0, err
		}
	} else if key && (time.Duration(ts-w.cur.hdr.StartTS) >= w.ChunkDur || len(w.cur.keys) >= KeyIndexCap) {
		if len(w.dir) >= ChunkDirSlots {
			if len(w.cur.keys) >= KeyIndexCap {
				return 0, ErrFileFull
			}
			// No directory slot left: keep extending the current chunk.
		} else {
			if err := w.closeChunk(); err != nil {
				return 0, err
			}
			if err := w.startChunk(ts); err != nil {
				return 0, err
			}
		}
	}

	off := w.pos
	rec := encodeRecord(stream, flags, ts, payload)
	if _, err := w.f.WriteAt(rec, int64(off)); err != nil {
		return 0, err
	}
	w.pos += uint64(len(rec))
	c := w.cur
	c.hdr.NRecords++
	c.hdr.DataLen += uint64(len(rec))
	c.last = ts
	if key {
		k := KeyEntry{TS: ts, Offset: off}
		c.keys = append(c.keys, k)
		w.keys = append(w.keys, k)
	}
	return off, nil
}

func (w *Writer) startChunk(ts int64) error {
	if len(w.dir) >= ChunkDirSlots {
		return ErrFileFull
	}
	c := &openChunk{idx: len(w.dir), off: w.pos, hdr: ChunkHeader{Seq: uint32(len(w.dir)), StartTS: ts}}
	pre := make([]byte, ChunkPreambleSize)
	encodeChunkHeader(pre, c.hdr, nil)
	if _, err := w.f.WriteAt(pre, int64(c.off)); err != nil {
		return err
	}
	w.pos += ChunkPreambleSize
	w.cur = c
	w.dir = append(w.dir, ChunkDirEntry{StartTS: ts, Offset: c.off})
	w.sum.NChunks = uint32(len(w.dir))
	if err := w.writeDirSlot(c.idx); err != nil {
		return err
	}
	return w.writeSummary()
}

func (w *Writer) closeChunk() error {
	c := w.cur
	if c == nil {
		return nil
	}
	c.hdr.EndTS = c.last
	c.hdr.NKeys = uint32(len(c.keys))
	pre := make([]byte, ChunkPreambleSize)
	encodeChunkHeader(pre, c.hdr, c.keys)
	if _, err := w.f.WriteAt(pre, int64(c.off)); err != nil {
		return err
	}
	w.sum.LastTS = c.last
	if err := w.writeSummary(); err != nil {
		return err
	}
	w.cur = nil
	return w.f.Sync()
}

// Sync makes everything written so far durable without closing the chunk.
func (w *Writer) Sync() error {
	if w.cur != nil {
		w.sum.LastTS = w.cur.last
		if err := w.writeSummary(); err != nil {
			return err
		}
	}
	return w.f.Sync()
}

// OpenEvent records the start of an event. Its playback position is the
// last keyframe at or before ts-preroll (or the file's first keyframe).
func (w *Writer) OpenEvent(kind Kind, confidence float32, ts int64, preroll time.Duration, flags uint16) (uint32, error) {
	var id uint32
	err := w.withLock(func() error {
		// Another process may have appended events since we last looked.
		if err := w.syncEvents(); err != nil {
			return err
		}
		if len(w.events) >= EventCapacity {
			return ErrEventsFull
		}
		ev := Event{
			ID:         uint32(len(w.events) + 1),
			Kind:       kind,
			Flags:      flags | EventOpen,
			Confidence: confidence,
			StartTS:    ts,
		}
		if k, ok := w.keyAtOrBefore(ts - int64(preroll)); ok {
			ev.PrerollKeyOff, ev.PrerollKeyTS = k.Offset, k.TS
		}
		w.events = append(w.events, ev)
		if err := w.writeEvent(len(w.events) - 1); err != nil {
			return err
		}
		w.sum.NEvents = uint32(len(w.events))
		w.sum.KindMask |= kind.Bit()
		if w.cur != nil {
			w.dir[w.cur.idx].KindMask |= kind.Bit()
			if err := w.putDirSlot(w.cur.idx); err != nil {
				return err
			}
		}
		id = ev.ID
		return w.putSummary()
	})
	return id, err
}

// CloseEvent sets an event's end time. extraFlags are OR'd in (EventContinues).
func (w *Writer) CloseEvent(id uint32, ts int64, extraFlags uint16) error {
	i := int(id) - 1
	if i < 0 || i >= len(w.events) {
		return fmt.Errorf("tsv: no event %d", id)
	}
	ev := &w.events[i]
	ev.EndTS = ts
	ev.Flags = (ev.Flags &^ EventOpen) | extraFlags
	return w.withLock(func() error { return w.writeEvent(i) })
}

func (w *Writer) keyAtOrBefore(ts int64) (KeyEntry, bool) {
	if len(w.keys) == 0 {
		return KeyEntry{}, false
	}
	best := w.keys[0]
	for _, k := range w.keys {
		if k.TS > ts {
			break
		}
		best = k
	}
	return best, true
}

// LastTS is the timestamp of the most recent frame written.
func (w *Writer) LastTS() int64 {
	if w.cur != nil {
		return w.cur.last
	}
	return w.sum.LastTS
}

// Close seals the open chunk and closes the file. Open events stay open;
// the caller decides whether they end here or continue in the next file.
func (w *Writer) Close() error {
	err := w.closeChunk()
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (w *Writer) withLock(fn func() error) error {
	if err := lockFile(w.f); err != nil {
		return err
	}
	defer unlockFile(w.f)
	return fn()
}

func (w *Writer) writeSummary() error { return w.withLock(w.putSummary) }

func (w *Writer) writeDirSlot(i int) error {
	return w.withLock(func() error { return w.putDirSlot(i) })
}

// putSummary writes the summary, keeping event counts and kind bits that
// other writers added. Call with the lock held.
func (w *Writer) putSummary() error {
	b := make([]byte, 24)
	if _, err := w.f.ReadAt(b, offSummary); err != nil {
		return err
	}
	disk := decodeSummary(b)
	if disk.NEvents > w.sum.NEvents {
		w.sum.NEvents = disk.NEvents
	}
	w.sum.KindMask |= disk.KindMask
	encodeSummary(b, w.sum)
	_, err := w.f.WriteAt(b, offSummary)
	return err
}

// putDirSlot writes a chunk directory entry, keeping kind bits other
// writers set on it. Call with the lock held.
func (w *Writer) putDirSlot(i int) error {
	b := make([]byte, chunkDirEntSize)
	off := int64(offChunkDir + i*chunkDirEntSize)
	if _, err := w.f.ReadAt(b, off); err != nil {
		return err
	}
	if disk := decodeChunkDir(b); disk.Offset == w.dir[i].Offset {
		w.dir[i].KindMask |= disk.KindMask
	}
	encodeChunkDir(b, w.dir[i])
	_, err := w.f.WriteAt(b, off)
	return err
}

// syncEvents loads event slots appended by other writers. Call with the
// lock held.
func (w *Writer) syncEvents() error {
	b := make([]byte, 24)
	if _, err := w.f.ReadAt(b, offSummary); err != nil {
		return err
	}
	n := int(decodeSummary(b).NEvents)
	if n > EventCapacity {
		n = EventCapacity
	}
	e := make([]byte, EventEntrySize)
	for i := len(w.events); i < n; i++ {
		if _, err := w.f.ReadAt(e, int64(offEventTable+i*EventEntrySize)); err != nil {
			return err
		}
		ev := decodeEvent(e)
		if ev.ID == 0 {
			break
		}
		w.events = append(w.events, ev)
	}
	return nil
}

func (w *Writer) writeEvent(i int) error {
	b := make([]byte, EventEntrySize)
	encodeEvent(b, w.events[i])
	_, err := w.f.WriteAt(b, int64(offEventTable+i*EventEntrySize))
	return err
}

// recoverWriter reopens an existing file for appending. The last chunk is
// validated by scanning its records' CRCs; anything after the last good
// record is truncated. Events left open by a dead writer are closed at the
// last good timestamp.
func recoverWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	defer unlockFile(f)
	idx, err := readIndex(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	w := &Writer{f: f, path: path, hdr: idx.Header, sum: idx.Summary, dir: idx.Dir, events: idx.Events, pos: SearchRegionSize, ChunkDur: time.Minute}

	for i := range w.dir {
		end := uint64(st.Size())
		if i+1 < len(w.dir) {
			end = w.dir[i+1].Offset
		}
		hdr, keys, closed, err := readChunk(f, w.dir[i].Offset, end)
		if err != nil {
			// Unreadable chunk preamble: drop it and everything after.
			w.dir = w.dir[:i]
			break
		}
		if !closed && hdr.NRecords == 0 {
			// Chunk started but nothing usable was written: drop it.
			w.dir = w.dir[:i]
			break
		}
		w.keys = append(w.keys, keys...)
		w.pos = w.dir[i].Offset + ChunkPreambleSize + hdr.DataLen
		if hdr.EndTS > w.sum.LastTS {
			w.sum.LastTS = hdr.EndTS
		}
		if !closed {
			hdr.NKeys = uint32(len(keys))
			pre := make([]byte, ChunkPreambleSize)
			encodeChunkHeader(pre, hdr, keys)
			if _, err := f.WriteAt(pre, int64(w.dir[i].Offset)); err != nil {
				f.Close()
				return nil, err
			}
		}
	}
	// Clear directory slots for dropped chunks.
	for i := len(w.dir); i < int(idx.Summary.NChunks) && i < ChunkDirSlots; i++ {
		if _, err := f.WriteAt(make([]byte, chunkDirEntSize), int64(offChunkDir+i*chunkDirEntSize)); err != nil {
			f.Close()
			return nil, err
		}
	}
	w.sum.NChunks = uint32(len(w.dir))
	if err := f.Truncate(int64(w.pos)); err != nil {
		f.Close()
		return nil, err
	}
	for i := range w.events {
		if w.events[i].Open() {
			w.events[i].EndTS = w.sum.LastTS
			w.events[i].Flags &^= EventOpen
			if err := w.writeEvent(i); err != nil {
				f.Close()
				return nil, err
			}
		}
	}
	if err := w.putSummary(); err != nil {
		f.Close()
		return nil, err
	}
	return w, f.Sync()
}

// readChunk reads a chunk preamble. For a chunk that was never closed, it
// scans the records to rebuild the key index, record count and data length.
func readChunk(r io.ReaderAt, off, end uint64) (ChunkHeader, []KeyEntry, bool, error) {
	pre := make([]byte, ChunkPreambleSize)
	if _, err := r.ReadAt(pre, int64(off)); err != nil {
		return ChunkHeader{}, nil, false, err
	}
	hdr, keys, closed, err := decodeChunkHeader(pre)
	if err != nil || closed {
		return hdr, keys, closed, err
	}
	hdr.NRecords, hdr.DataLen, keys = 0, 0, nil
	err = scanRecords(r, off+ChunkPreambleSize, end, func(rec Record, size uint64) error {
		hdr.NRecords++
		hdr.DataLen += size
		hdr.EndTS = rec.TS
		if rec.Key() && len(keys) < KeyIndexCap {
			keys = append(keys, KeyEntry{TS: rec.TS, Offset: rec.Offset})
		}
		return nil
	}, false)
	return hdr, keys, false, err
}
