// Command tsvdetect is the offline detector: it works through the motion
// events the camera recorded, runs an object detector on their stored
// footage, and annotates what it finds (person, vehicle, animal) into the
// same hour files. Footage is never touched; a stopped detector just has a
// backlog, and a new detector version can re-run over the archive.
//
//	tsvdetect -since 24h                 # analyse once, then exit
//	tsvdetect -follow                    # keep up with new events
//	tsvdetect -since 6h -dry-run -v      # show decisions without writing
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/tauraamui/dragondaemon/tsv"
	"github.com/tauraamui/dragondaemon/tsv/detect"
)

// version is stored in each analysed motion event. Bump it when the model
// or the rules change enough that old results should be redone.
const version = 1

type config struct {
	store     tsv.Store
	cams      []string
	m         *model
	p         detect.Params
	fps       float64
	conf      float32
	width     int
	hwaccel   string
	preroll   time.Duration
	dryRun    bool
	verbose   bool
	reanalyse bool
	failed    map[string]int // reel -> failures, so one bad stretch cannot stall the rest
}

// maxFailures is how often a reel may fail before this process stops trying it.
const maxFailures = 3

func main() {
	home, _ := os.UserHomeDir()
	root := flag.String("root", envOr("TSV_ROOT", "/srv/cctv"), "store directory ($TSV_ROOT)")
	cam := flag.String("cam", "", "camera (default all)")
	since := flag.Duration("since", 24*time.Hour, "look back this far")
	follow := flag.Bool("follow", false, "keep running and analyse new events as they close")
	every := flag.Duration("every", 30*time.Second, "with -follow, how often to look")
	modelPath := flag.String("model", filepath.Join(home, ".local/share/tsvdetect/yolox_s.onnx"), "YOLOX ONNX model")
	lib := flag.String("ort", "/usr/lib/libonnxruntime.so", "ONNX Runtime shared library")
	threads := flag.Int("threads", 4, "CPU threads for inference")
	fps := flag.Float64("fps", 5, "frames per second to analyse")
	conf := flag.Float64("conf", 0.3, "per-frame detection threshold")
	minScore := flag.Float64("min-score", 0.5, "best score a track needs to become an event")
	width := flag.Int("width", 640, "analysis width (the model input is square)")
	hw := flag.String("hwaccel", "vaapi", "decoder: vaapi or none")
	dry := flag.Bool("dry-run", false, "print findings, write nothing")
	verbose := flag.Bool("v", false, "show every track and why it was kept or dropped")
	re := flag.Bool("reanalyse", false, "redo events already analysed by this version")
	flag.Parse()

	m, err := loadModel(*lib, *modelPath, *threads)
	if err != nil {
		log.Fatal(err)
	}
	defer m.close()
	p := detect.DefaultParams()
	p.MinScore = float32(*minScore)
	c := &config{store: tsv.Store{Root: *root}, m: m, p: p, fps: *fps, conf: float32(*conf),
		width: min(*width, m.size), hwaccel: *hw, preroll: 3 * time.Second, dryRun: *dry, verbose: *verbose, reanalyse: *re,
		failed: map[string]int{}}
	if *cam != "" {
		c.cams = []string{*cam}
	}
	// On SIGTERM/SIGINT finish the reel in hand (its annotations are written
	// under the file lock and should not be cut short), then stop.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	for {
		n, err := c.pass(ctx, time.Now().Add(-*since).UnixNano())
		if err != nil {
			log.Print(err)
		}
		if !*follow {
			if n == 0 && err == nil {
				log.Print("nothing to analyse")
			}
			return
		}
		select {
		case <-ctx.Done():
			log.Print("stopping")
			return
		case <-time.After(*every):
		}
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// pass analyses every closed, unanalysed motion event since from.
func (c *config) pass(ctx context.Context, from int64) (int, error) {
	clips, _, err := c.store.Find(tsv.Query{Cameras: c.cams, Kinds: tsv.KindMotion.Bit(), From: from})
	if err != nil {
		return 0, err
	}
	var todo []tsv.Clip
	for _, cl := range clips {
		if cl.Ongoing || cl.Annotated || (cl.Analysed >= version && !c.reanalyse) {
			continue
		}
		todo = append(todo, cl)
	}
	// Overlapping motion events share footage: analyse each stretch once.
	reels := tsv.MergeClips(todo, 2*time.Second)
	n := 0
	var errs []error
	for _, r := range reels {
		if ctx.Err() != nil {
			break
		}
		key := fmt.Sprintf("%s/%d", r.Camera, r.From)
		if c.failed[key] >= maxFailures {
			continue
		}
		n++
		if err := c.reel(r); err != nil {
			c.failed[key]++
			err = fmt.Errorf("%s %s: %w", r.Camera, local(r.From), err)
			if c.failed[key] == maxFailures {
				err = fmt.Errorf("%w (giving up on it)", err)
			}
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

func (c *config) reel(r tsv.Reel) error {
	began := time.Now()
	tr, frames, err := c.analyse(r)
	if err != nil {
		return err
	}
	tracks := tr.Finish()
	ivs := c.p.Intervals(tracks)
	took := time.Since(began)
	label := fmt.Sprintf("%s motion %s-%s", r.Camera, local(r.Clips[0].Start).Format("2006-01-02 15:04:05"), local(r.To).Format("15:04:05"))
	if len(r.Clips) > 1 {
		label += fmt.Sprintf(" (%d events)", len(r.Clips))
	}
	if c.verbose {
		for _, t := range tracks {
			ok, why := c.p.Keep(t)
			mark := "kept"
			if !ok {
				mark = "dropped: " + why
			}
			log.Printf("  track %-7s %s-%s hits %-3d best %.2f moved %.2f  %s", t.Kind,
				local(t.First).Format("15:04:05.0"), local(t.Last).Format("15:04:05.0"), t.Hits, t.Best, t.Moved(), mark)
		}
	}
	if len(ivs) == 0 {
		log.Printf("%s: nothing (%d frames in %v)", label, frames, took.Round(time.Millisecond))
	}
	for _, iv := range ivs {
		what := "annotated"
		if c.dryRun {
			what = "would annotate"
		} else {
			_, err := c.store.Annotate(tsv.Annotation{Camera: r.Camera, Kind: iv.Kind, Confidence: iv.Confidence,
				Start: iv.Start, End: iv.End, Preroll: c.preroll})
			if err != nil {
				return err
			}
		}
		log.Printf("%s: %s %s %s-%s conf %.2f (%d frames in %v)", label, what, iv.Kind,
			local(iv.Start).Format("15:04:05"), local(iv.End).Format("15:04:05"), iv.Confidence, frames, took.Round(time.Millisecond))
	}
	if c.dryRun {
		return nil
	}
	for _, cl := range r.Clips {
		if err := c.store.SetAnalysed(cl, version); err != nil {
			return err
		}
	}
	return nil
}

// analyse decodes a reel's stored footage with ffmpeg (frames scaled to
// the analysis size, one out per frame in) and feeds the tracker at c.fps.
func (c *config) analyse(r tsv.Reel) (*detect.Tracker, int, error) {
	w, h, err := c.frameSize(r)
	if err != nil {
		return nil, 0, err
	}
	args := []string{"-hide_banner", "-v", "error"}
	vf := fmt.Sprintf("scale=%d:%d", w, h)
	if c.hwaccel == "vaapi" {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
		vf = fmt.Sprintf("scale_vaapi=w=%d:h=%d,hwdownload,format=nv12", w, h)
	}
	args = append(args, "-f", "h264", "-i", "pipe:0", "-vf", vf, "-fps_mode", "passthrough",
		"-pix_fmt", "bgr24", "-f", "rawvideo", "pipe:1")
	cmd := exec.Command("ffmpeg", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	// Timestamps of the records sent, in order; decoded frame i is record i.
	stamps := make(chan int64, 1<<16)
	feedErr := make(chan error, 1)
	go func() {
		err := c.store.ExportRange(r.Camera, r.From, r.To, stdin, func(rec tsv.Record) { stamps <- rec.TS })
		close(stamps)
		stdin.Close()
		feedErr <- err
	}()

	tr := detect.NewTracker(c.p)
	frame := make([]byte, w*h*3)
	step := int64(float64(time.Second) / c.fps)
	var next int64
	analysed := 0
	br := bufio.NewReaderSize(stdout, len(frame))
	for {
		if _, err := io.ReadFull(br, frame); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			cmd.Process.Kill()
			cmd.Wait()
			return nil, 0, err
		}
		ts, ok := <-stamps
		if !ok {
			break
		}
		if ts < next {
			continue
		}
		next = ts + step
		boxes, err := c.m.detect(frame, w, h, c.conf)
		if err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return nil, 0, err
		}
		tr.Update(ts, boxes)
		analysed++
	}
	if err := cmd.Wait(); err != nil {
		return nil, 0, fmt.Errorf("ffmpeg: %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if err := <-feedErr; err != nil {
		return nil, 0, err
	}
	return tr, analysed, nil
}

var sizeRE = regexp.MustCompile(`(\d+)x(\d+)`)

// frameSize probes the stream's resolution from its first keyframe and
// returns the analysis size: c.width wide (or tall), aspect kept, even.
func (c *config) frameSize(r tsv.Reel) (int, int, error) {
	var buf bytes.Buffer
	err := c.store.ExportRange(r.Camera, r.From, r.From, &buf, nil)
	if err != nil {
		return 0, 0, err
	}
	probe := exec.Command("ffprobe", "-v", "error", "-f", "h264", "-i", "pipe:0",
		"-select_streams", "v", "-show_entries", "stream=width,height", "-of", "csv=s=x:p=0")
	probe.Stdin = &buf
	out, err := probe.Output()
	if err != nil {
		return 0, 0, fmt.Errorf("ffprobe: %w", err)
	}
	m := sizeRE.FindStringSubmatch(string(out))
	if m == nil {
		return 0, 0, fmt.Errorf("ffprobe: no size in %q", out)
	}
	sw, _ := strconv.Atoi(m[1])
	sh, _ := strconv.Atoi(m[2])
	even := func(v float64) int { return int(v/2) * 2 }
	if sw >= sh {
		return c.width, even(float64(c.width) * float64(sh) / float64(sw)), nil
	}
	return even(float64(c.width) * float64(sw) / float64(sh)), c.width, nil
}

func local(ns int64) time.Time { return time.Unix(0, ns).Local() }
