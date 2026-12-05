package tsv

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Store is a directory of TSV files laid out as root/<camera>/<YYYY-MM-DD>/<HH>.tsv
// (UTC). The path of any instant is computed, never looked up.
type Store struct {
	Root string
}

func HourStart(ts int64) int64 {
	return time.Unix(0, ts).UTC().Truncate(time.Hour).UnixNano()
}

func (s Store) Path(camera string, ts int64) string {
	t := time.Unix(0, ts).UTC()
	return filepath.Join(s.Root, camera, t.Format("2006-01-02"), t.Format("15")+".tsv")
}

// Cameras lists camera directories in the store.
func (s Store) Cameras() ([]string, error) {
	ents, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, err
	}
	var cams []string
	for _, e := range ents {
		if e.IsDir() {
			cams = append(cams, e.Name())
		}
	}
	return cams, nil
}

// HourFiles returns the existing hour files for a camera overlapping [from, to].
func (s Store) HourFiles(camera string, from, to int64) []string {
	var out []string
	for h := HourStart(from); h <= to; h += int64(time.Hour) {
		p := s.Path(camera, h)
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// Query selects events. Zero From/To mean unbounded within the last 7 days
// and now; Kinds 0 means every kind.
type Query struct {
	Cameras       []string // empty = all
	Kinds         uint64
	From, To      int64
	MinConfidence float32
	Deleted       bool // return only tombstoned events (to restore them)
}

// Clip is a query result: an event and where its footage is.
type Clip struct {
	Camera     string
	Kind       Kind
	Confidence float32
	Start, End int64 // End is the last frame written if the event is ongoing
	Ongoing    bool
	Annotated  bool      // inserted after recording, not by the live recorder
	Analysed   uint32    // offline detector version that examined it (lowest across pieces)
	Segments   []Segment // one per hour file the event spans
}

// Segment is a contiguous run of footage inside one file.
type Segment struct {
	File    string
	EventID uint32 // the event's entry in this file's event table
	Offset  uint64 // keyframe record to start reading at (includes preroll)
	KeyTS   int64
	Until   int64
}

func (c Clip) Duration() time.Duration { return time.Duration(c.End - c.Start) }

// Stats describes the work a query did, to show what the search region buys.
type Stats struct {
	FilesConsidered int
	FilesSkipped    int // rejected by the summary kind mask
	BytesRead       int64
}

// Find runs a query. Each candidate file costs one 64 KiB read; files
// with no matching kind are rejected from their summary alone.
func (s Store) Find(q Query) ([]Clip, Stats, error) {
	var st Stats
	now := time.Now().UnixNano()
	if q.To == 0 {
		q.To = now
	}
	if q.From == 0 {
		q.From = q.To - int64(7*24*time.Hour)
	}
	if q.Kinds == 0 {
		q.Kinds = ^uint64(0)
	}
	cams := q.Cameras
	if len(cams) == 0 {
		var err error
		if cams, err = s.Cameras(); err != nil {
			return nil, st, err
		}
	}
	var clips []Clip
	for _, cam := range cams {
		// A piece flagged EventContinuedFrom joins the clip of the same kind
		// and origin (recorder or annotation) left open in the previous file.
		type link struct {
			kind      Kind
			annotated bool
		}
		var open map[link]int
		for _, path := range s.HourFiles(cam, q.From, q.To) {
			st.FilesConsidered++
			idx, err := ReadIndex(path)
			if err != nil {
				return nil, st, fmt.Errorf("%s: %w", path, err)
			}
			st.BytesRead += SearchRegionSize
			next := map[link]int{}
			if idx.Summary.KindMask&q.Kinds == 0 {
				st.FilesSkipped++
				open = next
				continue
			}
			for _, ev := range idx.Events {
				if ev.Kind.Bit()&q.Kinds == 0 || ev.Confidence < q.MinConfidence || ev.Deleted() != q.Deleted {
					continue
				}
				l := link{ev.Kind, ev.Annotated()}
				end, ongoing := ev.EndTS, ev.Open()
				if ongoing || end == 0 {
					end, ongoing = idx.Summary.LastTS, true
				}
				seg := Segment{File: path, EventID: ev.ID, Offset: ev.PrerollKeyOff, KeyTS: ev.PrerollKeyTS, Until: end}
				if ev.Flags&EventContinuedFrom != 0 {
					if ci, ok := open[l]; ok {
						c := &clips[ci]
						c.End, c.Ongoing = end, ongoing
						c.Segments = append(c.Segments, seg)
						if ev.Analysed < c.Analysed {
							c.Analysed = ev.Analysed
						}
						if ev.Flags&EventContinues != 0 {
							next[l] = ci
						}
						continue
					}
				}
				if end < q.From || ev.StartTS > q.To {
					continue
				}
				clips = append(clips, Clip{
					Camera: cam, Kind: ev.Kind, Confidence: ev.Confidence,
					Start: ev.StartTS, End: end, Ongoing: ongoing, Annotated: ev.Annotated(), Analysed: ev.Analysed,
					Segments: []Segment{seg},
				})
				if ev.Flags&EventContinues != 0 {
					next[l] = len(clips) - 1
				}
			}
			open = next
		}
	}
	sort.SliceStable(clips, func(i, j int) bool { return clips[i].Start < clips[j].Start })
	return clips, st, nil
}

// Position is where footage for an instant starts.
type Position struct {
	File   string
	Offset uint64
	KeyTS  int64
}

// At finds the keyframe to start from to show camera at instant ts.
func (s Store) At(camera string, ts int64) (Position, error) {
	path := s.Path(camera, ts)
	f, err := Open(path)
	if err != nil {
		return Position{}, err
	}
	defer f.Close()
	k, err := f.SeekTime(ts)
	if err != nil {
		return Position{}, err
	}
	return Position{File: path, Offset: k.Offset, KeyTS: k.TS}, nil
}

// ErrNoFootage means nothing was recorded for the requested range.
var ErrNoFootage = errors.New("tsv: no footage in range")

// ExportClip writes a clip's video as an Annex-B elementary stream:
// decoder config first, then every access unit, keyframe first.
func (s Store) ExportClip(c Clip, w io.Writer, onFrame func(Record)) error {
	wrote := false
	for _, seg := range c.Segments {
		if err := exportSegment(seg, w, &wrote, onFrame); err != nil {
			return err
		}
	}
	if !wrote {
		return ErrNoFootage
	}
	return nil
}

// ExportRange writes footage for [from, to] across hour files.
func (s Store) ExportRange(camera string, from, to int64, w io.Writer, onFrame func(Record)) error {
	var segs []Segment
	for _, path := range s.HourFiles(camera, from, to) {
		f, err := Open(path)
		if err != nil {
			return err
		}
		k, err := f.SeekTime(from)
		f.Close()
		if err != nil {
			continue
		}
		segs = append(segs, Segment{File: path, Offset: k.Offset, KeyTS: k.TS, Until: to})
	}
	return s.ExportClip(Clip{Camera: camera, Start: from, End: to, Segments: segs}, w, onFrame)
}

func exportSegment(seg Segment, w io.Writer, wrote *bool, onFrame func(Record)) error {
	f, err := Open(seg.File)
	if err != nil {
		return err
	}
	defer f.Close()
	if !*wrote && len(f.Header.Extradata) > 0 {
		if _, err := w.Write(f.Header.Extradata); err != nil {
			return err
		}
	}
	return f.Records(seg.Offset, seg.Until, func(r Record) error {
		if r.Flags&FlagAudio != 0 {
			return nil
		}
		*wrote = true
		if onFrame != nil {
			onFrame(r)
		}
		_, err := w.Write(r.Payload)
		return err
	})
}

// Reel is a continuous stretch of footage covering one or more clips.
type Reel struct {
	Camera   string
	From, To int64 // From is the first clip's preroll keyframe
	Clips    []Clip
}

// MergeClips turns clips into reels for a combined export: one reel per
// clip, except that clips on the same camera whose footage overlaps, or is
// within gap of the previous one, share a reel so no frame plays twice.
// Clips must all have footage (at least one segment).
func MergeClips(clips []Clip, gap time.Duration) []Reel {
	sorted := append([]Clip(nil), clips...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Camera != sorted[j].Camera {
			return sorted[i].Camera < sorted[j].Camera
		}
		return sorted[i].Segments[0].KeyTS < sorted[j].Segments[0].KeyTS
	})
	var reels []Reel
	for _, c := range sorted {
		from := c.Segments[0].KeyTS
		if n := len(reels); n > 0 {
			r := &reels[n-1]
			if r.Camera == c.Camera && from <= r.To+int64(gap) {
				if c.End > r.To {
					r.To = c.End
				}
				r.Clips = append(r.Clips, c)
				continue
			}
		}
		reels = append(reels, Reel{Camera: c.Camera, From: from, To: c.End, Clips: []Clip{c}})
	}
	sort.SliceStable(reels, func(i, j int) bool { return reels[i].From < reels[j].From })
	return reels
}
