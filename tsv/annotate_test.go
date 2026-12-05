package tsv

import (
	"sync"
	"testing"
	"time"
)

func TestAnnotateAcrossHour(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	record(t, r, 0, 90*time.Minute, nil) // footage only, no live events
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	s := Store{Root: root}
	a := Annotation{Camera: "cam1", Kind: KindPerson, Confidence: 0.7,
		Start: ts(59*time.Minute + 50*time.Second), End: ts(60*time.Minute + 20*time.Second), Preroll: 5 * time.Second}
	ins, err := s.Annotate(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) != 2 || ins[0].Duplicate || ins[1].Start != ins[0].End {
		t.Fatalf("inserted %+v", ins)
	}

	q := Query{Kinds: KindPerson.Bit(), From: ts(0), To: ts(2 * time.Hour)}
	clips, _, err := s.Find(q)
	if err != nil {
		t.Fatal(err)
	}
	if len(clips) != 1 || !clips[0].Annotated || len(clips[0].Segments) != 2 {
		t.Fatalf("clips %+v", clips)
	}
	c := clips[0]
	if c.Start != a.Start || c.End != a.End {
		t.Errorf("clip %v..%v", c.Start, c.End)
	}
	if pre := c.Segments[0].KeyTS; pre > ts(59*time.Minute+45*time.Second) || pre < ts(59*time.Minute+43*time.Second) {
		t.Errorf("preroll keyframe at %v", time.Unix(0, pre).UTC())
	}
	// The preroll offset must point at a real keyframe record.
	var first Record
	n := 0
	if err := s.ExportClip(c, discard{}, func(rec Record) {
		if n == 0 {
			first = rec
		}
		n++
	}); err != nil {
		t.Fatal(err)
	}
	if !first.Key() || first.TS != c.Segments[0].KeyTS {
		t.Errorf("export starts at key=%v ts=%v", first.Key(), first.TS)
	}

	// Idempotent.
	again, err := s.Annotate(a)
	if err != nil || len(again) != 2 || !again[0].Duplicate || !again[1].Duplicate {
		t.Fatalf("re-annotate %+v %v", again, err)
	}

	// Remove hides it; Restore brings it back.
	if err := s.Remove(c); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Find(q); len(got) != 0 {
		t.Fatalf("after remove %d clips", len(got))
	}
	dq := q
	dq.Deleted = true
	gone, _, _ := s.Find(dq)
	if len(gone) != 1 {
		t.Fatalf("deleted query %d clips", len(gone))
	}
	if err := s.Restore(gone[0]); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Find(q); len(got) != 1 {
		t.Fatalf("after restore %d clips", len(got))
	}

	// No footage there.
	if _, err := s.Annotate(Annotation{Camera: "cam1", Kind: KindPerson, Start: ts(5 * time.Hour), End: ts(5*time.Hour + time.Second)}); err != ErrNoFootageAt {
		t.Errorf("annotate without footage: %v", err)
	}
}

// Annotations and live events written into the same hour at the same time
// must all survive: neither writer may overwrite the other's slots or
// counts.
func TestAnnotateWhileRecording(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	s := Store{Root: root}
	const each = 40
	var annErr error
	var wg sync.WaitGroup
	start := make(chan struct{})
	record(t, r, 0, 20*time.Minute, func(d time.Duration) {
		if d == 5*time.Minute {
			// Late writer runs concurrently with the live one from here.
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < each; i++ {
					at := ts(time.Minute + time.Duration(i)*time.Second)
					if _, err := s.Annotate(Annotation{Camera: "cam1", Kind: KindVehicle, Confidence: 0.5, Start: at, End: at + int64(time.Second)}); err != nil {
						annErr = err
						return
					}
				}
			}()
			close(start)
		}
		if d >= 5*time.Minute && d < 5*time.Minute+each*time.Second && d%time.Second == 0 {
			h, err := r.StartEvent(KindMotion, 1, ts(d))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.EndEvent(h, ts(d)+int64(time.Second/2)); err != nil {
				t.Fatal(err)
			}
		}
	})
	wg.Wait()
	if annErr != nil {
		t.Fatal(annErr)
	}
	// Annotate inside the chunk tsvd still has open (key index not yet
	// written), then close and check everything.
	if _, err := s.Annotate(Annotation{Camera: "cam1", Kind: KindAnimal, Start: ts(19*time.Minute + 30*time.Second), End: ts(19*time.Minute + 40*time.Second), Preroll: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartEvent(KindPerson, 1, ts(20*time.Minute)); err != nil { // live event after the late writes
		t.Fatal(err)
	}
	record(t, r, 20*time.Minute, time.Minute, nil)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	idx, err := ReadIndex(s.Path("cam1", ts(0)))
	if err != nil {
		t.Fatal(err)
	}
	want := 2*each + 2
	if len(idx.Events) != want || int(idx.Summary.NEvents) != want {
		t.Fatalf("events %d, summary %d, want %d", len(idx.Events), idx.Summary.NEvents, want)
	}
	count := map[Kind]int{}
	for i, ev := range idx.Events {
		if int(ev.ID) != i+1 {
			t.Fatalf("slot %d has id %d", i, ev.ID)
		}
		count[ev.Kind]++
		if ev.Kind == KindMotion && ev.Annotated() || ev.Kind == KindVehicle && !ev.Annotated() {
			t.Errorf("event %d annotated flag wrong: %+v", ev.ID, ev)
		}
	}
	if count[KindMotion] != each || count[KindVehicle] != each || count[KindAnimal] != 1 || count[KindPerson] != 1 {
		t.Errorf("kinds %v", count)
	}
	for _, k := range []Kind{KindMotion, KindVehicle, KindAnimal, KindPerson} {
		if idx.Summary.KindMask&k.Bit() == 0 {
			t.Errorf("summary mask lost %v", k)
		}
	}
	// Chunk hints survive the live writer's directory rewrites.
	var dirMask uint64
	for _, d := range idx.Dir {
		dirMask |= d.KindMask
	}
	if dirMask&KindVehicle.Bit() == 0 || dirMask&KindAnimal.Bit() == 0 {
		t.Errorf("chunk dir masks lost annotations: %b", dirMask)
	}
	animals, _, _ := s.Find(Query{Kinds: KindAnimal.Bit(), From: ts(0), To: ts(time.Hour)})
	if len(animals) != 1 {
		t.Fatalf("animal clips %d", len(animals))
	}
	if k := animals[0].Segments[0].KeyTS; k > ts(19*time.Minute+27*time.Second) || k < ts(19*time.Minute+25*time.Second) {
		t.Errorf("animal preroll key %v", time.Unix(0, k).UTC())
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
