package detect

import (
	"math"
	"testing"
	"time"

	"github.com/tauraamui/dragondaemon/tsv"
)

func TestDecodeYOLOX(t *testing.T) {
	const size, classes = 64, 80
	anchors := 0
	for _, s := range []int{8, 16, 32} {
		anchors += (size / s) * (size / s)
	}
	out := make([]float32, anchors*(5+classes))
	// A person centred on stride-8 cell (3,2): centre (3.5*8, 2.5*8) = (28,20), 16x24.
	set := func(a int, dx, dy, w, h, obj float32, cls int, cs float32) {
		o := out[a*(5+classes):]
		o[0], o[1] = dx, dy
		o[2], o[3] = float32(math.Log(float64(w/8))), float32(math.Log(float64(h/8)))
		o[4], o[5+cls] = obj, cs
	}
	g := size / 8
	set(2*g+3, 0.5, 0.5, 16, 24, 0.9, 0, 0.9)
	set(2*g+4, -0.4, 0.5, 16, 24, 0.8, 0, 0.8) // duplicate, suppressed by NMS
	set(5*g+5, 0.5, 0.5, 8, 8, 0.9, 56, 0.9)   // chair: not a kind we keep
	boxes := DecodeYOLOX(out, size, classes, size, size/2, 0.3)
	if len(boxes) != 1 {
		t.Fatalf("boxes %+v", boxes)
	}
	b := boxes[0]
	if b.Class != 0 || math.Abs(float64(b.X1-20.0/64)) > 1e-4 || math.Abs(float64(b.Y1-8.0/32)) > 1e-4 {
		t.Errorf("box %+v", b)
	}
}

func ns(d time.Duration) int64 { return int64(d) }

func TestTrackerRules(t *testing.T) {
	p := DefaultParams()
	tr := NewTracker(p)
	for i := 0; i < 20; i++ { // 4 s at 5 fps
		ts := ns(time.Duration(i) * 200 * time.Millisecond)
		x := float32(i) * 0.02
		boxes := []Box{
			{X1: 0.1 + x, Y1: 0.3, X2: 0.2 + x, Y2: 0.6, Class: 0, Score: 0.8}, // person walking
			{X1: 0.6, Y1: 0.6, X2: 0.9, Y2: 0.8, Class: 2, Score: 0.9},         // parked car
		}
		if i == 10 {
			boxes = append(boxes, Box{X1: 0.4, Y1: 0.1, X2: 0.45, Y2: 0.15, Class: 15, Score: 0.9}) // one-frame cat
		}
		tr.Update(ts, boxes)
	}
	ivs := p.Intervals(tr.Finish())
	if len(ivs) != 1 || ivs[0].Kind != tsv.KindPerson {
		t.Fatalf("intervals %+v", ivs)
	}
	if ivs[0].Start != 0 || ivs[0].End != ns(3800*time.Millisecond+time.Second) {
		t.Errorf("person interval %v..%v", ivs[0].Start, ivs[0].End)
	}

	// A car that drives across is kept; two sightings of one person a
	// couple of seconds apart become one event.
	tr = NewTracker(p)
	for i := 0; i < 15; i++ {
		ts := ns(time.Duration(i) * 200 * time.Millisecond)
		x := float32(i) * 0.04
		tr.Update(ts, []Box{{X1: x, Y1: 0.5, X2: x + 0.2, Y2: 0.7, Class: 2, Score: 0.7}})
	}
	for i := 0; i < 5; i++ {
		tr.Update(ns(6*time.Second+time.Duration(i)*200*time.Millisecond), []Box{{X1: 0.1, Y1: 0.1, X2: 0.2, Y2: 0.4, Class: 0, Score: 0.6}})
	}
	for i := 0; i < 5; i++ {
		tr.Update(ns(9*time.Second+time.Duration(i)*200*time.Millisecond), []Box{{X1: 0.5, Y1: 0.1, X2: 0.6, Y2: 0.4, Class: 0, Score: 0.7}})
	}
	ivs = p.Intervals(tr.Finish())
	if len(ivs) != 2 || ivs[0].Kind != tsv.KindVehicle || ivs[1].Kind != tsv.KindPerson || ivs[1].Tracks != 2 {
		t.Fatalf("intervals %+v", ivs)
	}

	// A car manoeuvring at 0.45 is kept because it travels; the same score
	// standing still, or a brief low-scoring sighting, is not.
	for _, c := range []struct {
		step float32
		n    int
		keep bool
	}{{0.01, 15, true}, {0, 15, false}, {0.03, 5, false}} {
		tr = NewTracker(p)
		for i := 0; i < c.n; i++ {
			x := float32(i) * c.step
			tr.Update(ns(time.Duration(i)*200*time.Millisecond), []Box{{X1: 0.2 + x, Y1: 0.5, X2: 0.5 + x, Y2: 0.7, Class: 2, Score: 0.45}})
		}
		if got := len(p.Intervals(tr.Finish())) == 1; got != c.keep {
			t.Errorf("step %v n %d: kept %v", c.step, c.n, got)
		}
	}
}

func TestLetterbox(t *testing.T) {
	bgr := []byte{1, 2, 3, 4, 5, 6} // 2x1
	dst := make([]float32, 3*4*4)
	Letterbox(bgr, 2, 1, 4, dst)
	if dst[0] != 1 || dst[1] != 4 || dst[16] != 2 || dst[32+1] != 6 || dst[2] != 114 || dst[4] != 114 {
		t.Errorf("letterbox %v", dst)
	}
}
