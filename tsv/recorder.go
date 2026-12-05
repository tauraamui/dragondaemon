package tsv

import (
	"os"
	"path/filepath"
	"time"
)

// Recorder writes one camera into a Store, rolling to a new hour file on
// the first keyframe of each hour. Events that are open at a roll are
// closed with EventContinues and reopened in the new file with
// EventContinuedFrom, so every file stays self-describing.
type Recorder struct {
	Store     Store
	Camera    string
	Codec     Codec
	Extradata []byte
	Preroll   time.Duration
	ChunkDur  time.Duration

	w      *Writer
	hour   int64
	nextID uint64
	events map[uint64]*liveEvent
}

type liveEvent struct {
	kind    Kind
	conf    float32
	start   int64
	id      uint32 // id in the current file, 0 if not yet written
	carried bool   // closed in the previous file with EventContinues
}

// EventHandle identifies an open event across hour rolls.
type EventHandle uint64

func (r *Recorder) init() {
	if r.events == nil {
		r.events = map[uint64]*liveEvent{}
	}
	if r.ChunkDur == 0 {
		r.ChunkDur = time.Minute
	}
}

// WriteFrame appends one access unit. Frames before the first keyframe are
// dropped (ErrNeedKey), since nothing can decode them.
func (r *Recorder) WriteFrame(flags uint8, ts int64, payload []byte) error {
	r.init()
	key := flags&FlagKey != 0
	h := HourStart(ts)
	if r.w == nil || (h != r.hour && key) {
		if !key {
			return ErrNeedKey
		}
		if err := r.roll(h, ts); err != nil {
			return err
		}
		if _, err := r.w.WriteFrame(0, flags, ts, payload); err != nil {
			return err
		}
		// Reopen carried-over events now that this file has a keyframe.
		for _, ev := range r.events {
			if ev.id == 0 {
				var flags uint16
				start := ev.start
				if ev.carried {
					flags, start = EventContinuedFrom, ts
				}
				id, err := r.w.OpenEvent(ev.kind, ev.conf, start, r.Preroll, flags)
				if err != nil {
					return err
				}
				ev.id, ev.carried = id, false
			}
		}
		return nil
	}
	_, err := r.w.WriteFrame(0, flags, ts, payload)
	if err == ErrFileFull {
		// Pathological GOP settings; start the next file early.
		if err := r.roll(h, ts); err != nil {
			return err
		}
		_, err = r.w.WriteFrame(0, flags, ts, payload)
	}
	return err
}

func (r *Recorder) roll(h, ts int64) error {
	if r.w != nil {
		for _, ev := range r.events {
			if ev.id != 0 {
				if err := r.w.CloseEvent(ev.id, ts, EventContinues); err != nil {
					return err
				}
				ev.id, ev.carried = 0, true
			}
		}
		if err := r.w.Close(); err != nil {
			return err
		}
		r.w = nil
	}
	path := r.Store.Path(r.Camera, ts)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	w, err := OpenWriter(path, Header{HourStart: h, Camera: r.Camera, Codec: r.Codec, Extradata: r.Extradata})
	if err != nil {
		return err
	}
	w.ChunkDur = r.ChunkDur
	r.w, r.hour = w, h
	return nil
}

// StartEvent opens an event at ts. Footage for it starts Preroll earlier.
func (r *Recorder) StartEvent(kind Kind, confidence float32, ts int64) (EventHandle, error) {
	r.init()
	r.nextID++
	ev := &liveEvent{kind: kind, conf: confidence, start: ts}
	if r.w != nil {
		id, err := r.w.OpenEvent(kind, confidence, ts, r.Preroll, 0)
		if err != nil {
			return 0, err
		}
		ev.id = id
	}
	r.events[r.nextID] = ev
	return EventHandle(r.nextID), nil
}

// EndEvent closes an event at ts.
func (r *Recorder) EndEvent(h EventHandle, ts int64) error {
	ev, ok := r.events[uint64(h)]
	if !ok {
		return nil
	}
	delete(r.events, uint64(h))
	if r.w == nil || ev.id == 0 {
		return nil
	}
	return r.w.CloseEvent(ev.id, ts, 0)
}

func (r *Recorder) Sync() error {
	if r.w == nil {
		return nil
	}
	return r.w.Sync()
}

// Close ends open events at the last frame and closes the file.
func (r *Recorder) Close() error {
	if r.w == nil {
		return nil
	}
	last := r.w.LastTS()
	for h, ev := range r.events {
		if ev.id != 0 {
			_ = r.w.CloseEvent(ev.id, last, 0)
		}
		delete(r.events, h)
	}
	err := r.w.Close()
	r.w = nil
	return err
}
