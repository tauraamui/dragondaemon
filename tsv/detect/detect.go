// Package detect turns object-detector output into TSV events: YOLOX
// decoding and non-maximum suppression, a small IoU tracker, and the rules
// that decide which tracks are worth an event (seen for long enough, and,
// for vehicles, actually moving).
//
// It is pure Go with no model runtime, so it can be tested on its own;
// cmd/tsvdetect feeds it from ONNX Runtime.
package detect

import (
	"math"
	"sort"

	"github.com/tauraamui/dragondaemon/tsv"
)

// Box is one detection in normalised image coordinates (0..1).
type Box struct {
	X1, Y1, X2, Y2 float32
	Class          int // COCO class index
	Score          float32
}

func (b Box) area() float32 { return max(0, b.X2-b.X1) * max(0, b.Y2-b.Y1) }
func (b Box) cx() float32   { return (b.X1 + b.X2) / 2 }
func (b Box) cy() float32   { return (b.Y1 + b.Y2) / 2 }

func iou(a, b Box) float32 {
	x1, y1 := max(a.X1, b.X1), max(a.Y1, b.Y1)
	x2, y2 := min(a.X2, b.X2), min(a.Y2, b.Y2)
	inter := max(0, x2-x1) * max(0, y2-y1)
	if inter == 0 {
		return 0
	}
	return inter / (a.area() + b.area() - inter)
}

// KindOf maps a COCO class to a TSV event kind (0 = not interesting).
func KindOf(class int) tsv.Kind {
	switch class {
	case 0:
		return tsv.KindPerson
	case 1, 2, 3, 5, 7: // bicycle, car, motorcycle, bus, truck
		return tsv.KindVehicle
	case 14, 15, 16, 17, 18, 19, 21: // bird, cat, dog, horse, sheep, cow, bear
		return tsv.KindAnimal
	}
	return 0
}

// DecodeYOLOX decodes the raw output of the official YOLOX ONNX export
// (shape [1, anchors, 5+classes], no decode in the graph): per anchor
// dx, dy, log w, log h, objectness, class scores (already sigmoided).
// size is the square network input; imgW, imgH the part of it the image
// occupies (letterboxed at the top-left). Boxes below conf are dropped.
func DecodeYOLOX(out []float32, size, classes, imgW, imgH int, conf float32) []Box {
	stride := 5 + classes
	var boxes []Box
	a := 0
	for _, s := range []int{8, 16, 32} {
		g := size / s
		for gy := 0; gy < g; gy++ {
			for gx := 0; gx < g; gx++ {
				o := out[a*stride : (a+1)*stride]
				a++
				obj := o[4]
				if obj < conf {
					continue
				}
				best, bs := 0, float32(0)
				for c := 0; c < classes; c++ {
					if o[5+c] > bs {
						best, bs = c, o[5+c]
					}
				}
				score := obj * bs
				if score < conf || KindOf(best) == 0 {
					continue
				}
				cx := (o[0] + float32(gx)) * float32(s)
				cy := (o[1] + float32(gy)) * float32(s)
				w := float32(math.Exp(float64(o[2]))) * float32(s)
				h := float32(math.Exp(float64(o[3]))) * float32(s)
				boxes = append(boxes, Box{
					X1: clamp((cx - w/2) / float32(imgW)), Y1: clamp((cy - h/2) / float32(imgH)),
					X2: clamp((cx + w/2) / float32(imgW)), Y2: clamp((cy + h/2) / float32(imgH)),
					Class: best, Score: score,
				})
			}
		}
	}
	return NMS(boxes, 0.45)
}

func clamp(v float32) float32 { return min(1, max(0, v)) }

// NMS keeps the best box among those of the same kind that overlap by more
// than thresh.
func NMS(boxes []Box, thresh float32) []Box {
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].Score > boxes[j].Score })
	var keep []Box
	for _, b := range boxes {
		ok := true
		for _, k := range keep {
			if KindOf(k.Class) == KindOf(b.Class) && iou(k, b) > thresh {
				ok = false
				break
			}
		}
		if ok {
			keep = append(keep, b)
		}
	}
	return keep
}

// Letterbox converts a packed BGR frame (w x h) into the network's CHW
// float input of size x size, image at the top-left, padding 114, values
// 0..255 as the YOLOX export expects. w and h must fit inside size.
func Letterbox(bgr []byte, w, h, size int, dst []float32) {
	plane := size * size
	for i := range dst[:3*plane] {
		dst[i] = 114
	}
	for y := 0; y < h; y++ {
		row := bgr[y*w*3 : (y+1)*w*3]
		base := y * size
		for x := 0; x < w; x++ {
			p := row[x*3 : x*3+3]
			dst[base+x] = float32(p[0])
			dst[plane+base+x] = float32(p[1])
			dst[2*plane+base+x] = float32(p[2])
		}
	}
}
