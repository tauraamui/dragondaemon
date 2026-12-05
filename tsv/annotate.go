package tsv

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

// Annotation is an event found after the footage was recorded, by a person
// or an offline detector. Footage is stored first and as-is; annotations
// only fill reserved slots in the event table, so they never touch video.
type Annotation struct {
	Camera     string
	Kind       Kind
	Confidence float32
	Start, End int64
	Preroll    time.Duration
}

// Inserted reports what Annotate wrote into one hour file.
type Inserted struct {
	File      string
	ID        uint32
	Start     int64
	End       int64
	Duplicate bool // an identical annotation was already there; nothing written
}

var (
	ErrNoFootageAt = errors.New("tsv: no footage recorded at the annotation's start")
	ErrNotYet      = errors.New("tsv: annotation starts after the last recorded frame")
)

// Annotate inserts an event into the hour files its span covers, splitting
// it at hour boundaries with the same EventContinues / EventContinuedFrom
// links the recorder writes, so queries merge the pieces back into one
// clip. It is safe to run while tsvd is writing the same hour: the
// search region is updated under the file lock the live writer also takes.
// Re-running with the same annotation is a no-op.
func (s Store) Annotate(a Annotation) ([]Inserted, error) {
	if a.End < a.Start {
		return nil, fmt.Errorf("tsv: annotation ends before it starts")
	}
	if a.Kind == 0 {
		return nil, fmt.Errorf("tsv: annotation needs a kind")
	}
	files := s.HourFiles(a.Camera, a.Start, a.End)
	if len(files) == 0 || files[0] != s.Path(a.Camera, a.Start) {
		return nil, ErrNoFootageAt
	}
	// Each file's footage begins at its first chunk; the recorder rolls on
	// the first keyframe after the hour, so that is where a span splits.
	bounds := make([]int64, len(files))
	for i, p := range files {
		idx, err := ReadIndex(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if len(idx.Dir) == 0 {
			bounds[i] = idx.Header.HourStart
		} else {
			bounds[i] = idx.Dir[0].StartTS
		}
	}
	// Trim files that begin after the event ends (it finishes in the
	// previous file's tail, before that hour's first keyframe).
	for len(files) > 1 && bounds[len(files)-1] > a.End {
		files, bounds = files[:len(files)-1], bounds[:len(bounds)-1]
	}
	var out []Inserted
	for i, p := range files {
		segStart, segEnd := a.Start, a.End
		var flags uint16 = EventAnnotated
		if i > 0 {
			segStart = bounds[i]
			flags |= EventContinuedFrom
		}
		if i+1 < len(files) {
			segEnd = bounds[i+1]
			flags |= EventContinues
		}
		ins, err := annotateFile(p, a, segStart, segEnd, flags, i == 0)
		if err != nil {
			return out, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, ins)
	}
	return out, nil
}

func annotateFile(path string, a Annotation, start, end int64, flags uint16, first bool) (Inserted, error) {
	ins := Inserted{File: path, Start: start, End: end}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return ins, err
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return ins, err
	}
	defer unlockFile(f)

	idx, err := readIndex(f)
	if err != nil {
		return ins, err
	}
	for _, ev := range idx.Events {
		if ev.Annotated() && !ev.Deleted() && ev.Kind == a.Kind && ev.StartTS == start && ev.EndTS == end {
			ins.ID, ins.Duplicate = ev.ID, true
			return ins, nil
		}
	}
	if len(idx.Events) >= EventCapacity {
		return ins, ErrEventsFull
	}
	st, err := f.Stat()
	if err != nil {
		return ins, err
	}
	// Preroll: the recorder's rule, keyframe at or before start-preroll,
	// clamped to this file. A continuation starts at the file's first frame.
	at := start - int64(a.Preroll)
	if !first {
		at = start
	}
	key, last, ok, err := keyAndLast(f, idx.Dir, uint64(st.Size()), at)
	if err != nil {
		return ins, err
	}
	if !ok {
		return ins, ErrNoFootageAt
	}
	if first && start > last {
		return ins, ErrNotYet
	}

	ev := Event{
		ID:            uint32(len(idx.Events) + 1),
		Kind:          a.Kind,
		Flags:         flags,
		Confidence:    a.Confidence,
		StartTS:       start,
		EndTS:         end,
		PrerollKeyOff: key.Offset,
		PrerollKeyTS:  key.TS,
	}
	// Order: event slot, then the count that makes it visible, then hints.
	b := make([]byte, EventEntrySize)
	encodeEvent(b, ev)
	if _, err := f.WriteAt(b, int64(offEventTable+int(ev.ID-1)*EventEntrySize)); err != nil {
		return ins, err
	}
	sum := idx.Summary
	sum.NEvents = ev.ID
	sum.KindMask |= a.Kind.Bit()
	sb := make([]byte, 24)
	encodeSummary(sb, sum)
	if _, err := f.WriteAt(sb, offSummary); err != nil {
		return ins, err
	}
	for i, d := range idx.Dir {
		chunkEnd := int64(1<<63 - 1)
		if i+1 < len(idx.Dir) {
			chunkEnd = idx.Dir[i+1].StartTS
		}
		if d.StartTS > end || chunkEnd <= start {
			continue
		}
		d.KindMask |= a.Kind.Bit()
		db := make([]byte, chunkDirEntSize)
		encodeChunkDir(db, d)
		if _, err := f.WriteAt(db, int64(offChunkDir+i*chunkDirEntSize)); err != nil {
			return ins, err
		}
	}
	ins.ID = ev.ID
	return ins, f.Sync()
}

// keyAndLast finds the keyframe at or before ts (or the file's first) and
// the timestamp of the last frame in the file, scanning the open chunk if
// the writer has not closed it yet.
func keyAndLast(r io.ReaderAt, dir []ChunkDirEntry, size uint64, ts int64) (KeyEntry, int64, bool, error) {
	if len(dir) == 0 {
		return KeyEntry{}, 0, false, nil
	}
	end := func(i int) uint64 {
		if i+1 < len(dir) {
			return dir[i+1].Offset
		}
		return size
	}
	lastHdr, _, _, err := readChunk(r, dir[len(dir)-1].Offset, end(len(dir)-1))
	if err != nil {
		return KeyEntry{}, 0, false, err
	}
	ci := sort.Search(len(dir), func(i int) bool { return dir[i].StartTS > ts }) - 1
	if ci < 0 {
		ci = 0
	}
	_, keys, _, err := readChunk(r, dir[ci].Offset, end(ci))
	if err != nil {
		return KeyEntry{}, 0, false, err
	}
	if len(keys) == 0 {
		return KeyEntry{}, 0, false, nil
	}
	ki := sort.Search(len(keys), func(i int) bool { return keys[i].TS > ts }) - 1
	if ki < 0 {
		ki = 0
	}
	return keys[ki], lastHdr.EndTS, true, nil
}

// Remove tombstones a clip's events (every hour-file piece of it). The
// entries stay on disk with EventDeleted set, so Restore can undo it.
// Events still being written by the recorder are refused.
func (s Store) Remove(c Clip) error { return s.setDeleted(c, true) }

// Restore clears the tombstone Remove set.
func (s Store) Restore(c Clip) error { return s.setDeleted(c, false) }

func (s Store) setDeleted(c Clip, del bool) error {
	if c.Ongoing && del {
		return fmt.Errorf("tsv: %s event at %s is still being recorded", c.Kind, time.Unix(0, c.Start).Local().Format("15:04:05"))
	}
	for _, seg := range c.Segments {
		if seg.EventID == 0 {
			return fmt.Errorf("tsv: clip has no event id")
		}
		if err := setEventFlag(seg.File, seg.EventID, EventDeleted, del); err != nil {
			return fmt.Errorf("%s: %w", seg.File, err)
		}
	}
	return nil
}

// SetAnalysed records that detector version ver has examined a clip.
func (s Store) SetAnalysed(c Clip, ver uint32) error {
	for _, seg := range c.Segments {
		err := updateEvent(seg.File, seg.EventID, func(ev *Event) error {
			ev.Analysed = ver
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", seg.File, err)
		}
	}
	return nil
}

func setEventFlag(path string, id uint32, flag uint16, on bool) error {
	return updateEvent(path, id, func(ev *Event) error {
		if ev.Open() {
			return fmt.Errorf("tsv: event %d is still open", id)
		}
		if on {
			ev.Flags |= flag
		} else {
			ev.Flags &^= flag
		}
		return nil
	})
}

// updateEvent rewrites one closed event's slot under the file lock. Open
// events belong to the live writer, which rewrites them when it closes them.
func updateEvent(path string, id uint32, fn func(*Event) error) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return err
	}
	defer unlockFile(f)
	off := int64(offEventTable + int(id-1)*EventEntrySize)
	b := make([]byte, EventEntrySize)
	if _, err := f.ReadAt(b, off); err != nil {
		return err
	}
	ev := decodeEvent(b)
	if ev.ID != id {
		return fmt.Errorf("tsv: event slot %d holds id %d", id, ev.ID)
	}
	if ev.Open() {
		return fmt.Errorf("tsv: event %d is still open", id)
	}
	if err := fn(&ev); err != nil {
		return err
	}
	encodeEvent(b, ev)
	if _, err := f.WriteAt(b, off); err != nil {
		return err
	}
	return f.Sync()
}
