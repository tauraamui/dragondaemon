package tsv

import (
	"bytes"
	"os"
	"testing"
	"time"
)

const (
	fps = 10
	gop = 20 // keyframe every 2 s
)

var t0 = time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)

func ts(d time.Duration) int64 { return t0.Add(d).UnixNano() }

func frame(i int) (uint8, []byte) {
	var flags uint8
	if i%gop == 0 {
		flags = FlagKey
	}
	p := append([]byte{0, 0, 0, 1, 0x41}, bytes.Repeat([]byte{byte(i)}, 200)...)
	if flags&FlagKey != 0 {
		p[4] = 0x65
	}
	return flags, p
}

// record writes frames from start for dur, calling at(t) before each frame.
func record(t *testing.T, r *Recorder, start, dur time.Duration, at func(time.Duration)) {
	t.Helper()
	step := time.Second / fps
	for d, i := start, int(start/step); d < start+dur; d, i = d+step, i+1 {
		if at != nil {
			at(d)
		}
		fl, p := frame(i)
		if err := r.WriteFrame(fl, ts(d), p); err != nil && err != ErrNeedKey {
			t.Fatalf("write at %v: %v", d, err)
		}
	}
}

func newRecorder(root string) *Recorder {
	return &Recorder{
		Store: Store{Root: root}, Camera: "cam1", Codec: CodecH264,
		Extradata: []byte{0, 0, 0, 1, 0x67, 1, 2, 3, 0, 0, 0, 1, 0x68, 4, 5},
		Preroll:   5 * time.Second,
	}
}

func TestQueriesAcrossHours(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	var person, vehicle EventHandle
	record(t, r, 0, 90*time.Minute, func(d time.Duration) {
		var err error
		switch d {
		case 20 * time.Minute:
			vehicle, err = r.StartEvent(KindVehicle, 0.9, ts(d))
		case 21 * time.Minute:
			err = r.EndEvent(vehicle, ts(d))
		case 59*time.Minute + 50*time.Second:
			person, err = r.StartEvent(KindPerson, 0.8, ts(d))
		case 60*time.Minute + 20*time.Second:
			err = r.EndEvent(person, ts(d))
		}
		if err != nil {
			t.Fatal(err)
		}
	})
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	s := Store{Root: root}
	from, to := ts(0), ts(2*time.Hour)

	clips, st, err := s.Find(Query{Kinds: KindPerson.Bit(), From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	if len(clips) != 1 {
		t.Fatalf("person clips = %d, want 1 (merged across the hour)", len(clips))
	}
	c := clips[0]
	if c.Start != ts(59*time.Minute+50*time.Second) || c.End != ts(60*time.Minute+20*time.Second) {
		t.Errorf("person clip %v..%v", time.Unix(0, c.Start).UTC(), time.Unix(0, c.End).UTC())
	}
	if len(c.Segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(c.Segments))
	}
	if st.FilesConsidered != 2 || st.BytesRead != 2*SearchRegionSize {
		t.Errorf("stats = %+v", st)
	}
	pre := c.Segments[0].KeyTS
	if pre > ts(59*time.Minute+45*time.Second) || pre < ts(59*time.Minute+43*time.Second) {
		t.Errorf("preroll keyframe at %v", time.Unix(0, pre).UTC())
	}

	// Export: starts at the preroll keyframe, crosses the hour, stops at the end.
	var buf bytes.Buffer
	var n int
	var first, last Record
	err = s.ExportClip(c, &buf, func(rec Record) {
		if n == 0 {
			first = rec
		}
		last = rec
		n++
	})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Key() || first.TS != pre {
		t.Errorf("first exported frame key=%v ts=%v", first.Key(), time.Unix(0, first.TS).UTC())
	}
	if last.TS > c.End || last.TS < c.End-int64(time.Second/fps) {
		t.Errorf("last exported frame at %v", time.Unix(0, last.TS).UTC())
	}
	if want := int((c.End-pre)/int64(time.Second/fps)) + 1; n != want {
		t.Errorf("exported %d frames, want %d", n, want)
	}
	if !bytes.HasPrefix(buf.Bytes(), r.Extradata) {
		t.Error("export does not start with SPS/PPS")
	}

	// A kind nobody saw is answered from the summaries alone.
	clips, st, _ = s.Find(Query{Kinds: KindAnimal.Bit(), From: from, To: to})
	if len(clips) != 0 || st.FilesSkipped != 2 {
		t.Errorf("animal: %d clips, stats %+v", len(clips), st)
	}

	all, _, _ := s.Find(Query{From: from, To: to})
	if len(all) != 2 || all[0].Kind != KindVehicle {
		t.Errorf("all clips = %+v", all)
	}

	// Time seek lands on the keyframe at or before the instant.
	want := ts(42*time.Minute + 10*time.Second + 500*time.Millisecond)
	p, err := s.At("cam1", want)
	if err != nil {
		t.Fatal(err)
	}
	if p.KeyTS > want || want-p.KeyTS >= int64(gop*time.Second/fps) {
		t.Errorf("At: key at %v for %v", time.Unix(0, p.KeyTS).UTC(), time.Unix(0, want).UTC())
	}
}

func TestCrashRecovery(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	record(t, r, 0, 3*time.Minute, nil)
	if _, err := r.StartEvent(KindMotion, 1, ts(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	record(t, r, 3*time.Minute, 30*time.Second, nil)
	if err := r.Sync(); err != nil {
		t.Fatal(err)
	}
	path := r.w.Path()
	// Simulate power loss: no Close, and a torn final record.
	st, _ := os.Stat(path)
	if err := os.Truncate(path, st.Size()-50); err != nil {
		t.Fatal(err)
	}
	r.w.f.Close()

	w, err := OpenWriter(path, Header{})
	if err != nil {
		t.Fatal(err)
	}
	evs := w.Events()
	if len(evs) != 1 || evs[0].Open() || evs[0].EndTS == 0 {
		t.Fatalf("recovered events = %+v", evs)
	}
	lastGood := w.LastTS()
	if lastGood < ts(3*time.Minute+29*time.Second) {
		t.Errorf("recovered last ts %v", time.Unix(0, lastGood).UTC())
	}
	// Writing resumes on the next keyframe.
	fl, p := frame(0)
	if _, err := w.WriteFrame(0, fl, ts(3*time.Minute+40*time.Second), p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var n int
	if err := f.Records(0, 0, func(Record) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if want := 3*60*fps + 30*fps; n != want { // last torn frame lost, one new frame added
		t.Errorf("records after recovery = %d, want %d", n, want)
	}
}

func TestMergeClips(t *testing.T) {
	clip := func(cam string, key, start, end time.Duration) Clip {
		return Clip{Camera: cam, Start: ts(start), End: ts(end), Segments: []Segment{{KeyTS: ts(key)}}}
	}
	reels := MergeClips([]Clip{
		clip("cam1", 100*time.Second, 105*time.Second, 120*time.Second),
		clip("cam1", 116*time.Second, 121*time.Second, 130*time.Second), // preroll overlaps the first
		clip("cam1", 200*time.Second, 205*time.Second, 210*time.Second),
		clip("cam1", 211*time.Second, 216*time.Second, 220*time.Second), // 1 s after: separate without gap
	}, 0)
	if len(reels) != 3 || len(reels[0].Clips) != 2 || reels[0].To != ts(130*time.Second) {
		t.Fatalf("gap 0: %d reels %+v", len(reels), reels)
	}
	if got := MergeClips(reels[1].Clips, 0); len(got) != 1 {
		t.Fatal("single clip should be one reel")
	}
	if got := MergeClips([]Clip{
		clip("cam1", 200*time.Second, 205*time.Second, 210*time.Second),
		clip("cam1", 211*time.Second, 216*time.Second, 220*time.Second),
	}, 2*time.Second); len(got) != 1 {
		t.Fatalf("gap 2s: want 1 reel, got %d", len(got))
	}
}
