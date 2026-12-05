// Command tsvctl queries a TSV store: find events as a list of clips, seek
// to an instant, export footage, and inspect files.
//
//	tsvctl query -kind person -today
//	tsvctl query -cam cam1 -kind motion,vehicle -last 6h -json
//	tsvctl at -cam cam1 15:42:10
//	tsvctl export -kind person -today -clip 3 -o porch.mp4
//	tsvctl export -cam cam1 -from 15:40 -to 15:45 -o range.mp4
//	tsvctl inspect /srv/cctv/cam1/2026-12-05/15.tsv
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tauraamui/dragondaemon/tsv"
)

func usage() {
	fmt.Fprintln(os.Stderr, `usage: tsvctl <command> [flags]

commands:
  query    list events as clips (kind, time range, camera)
  at       find the keyframe and byte offset for an instant
  export   write a clip or time range to .mp4 (needs ffmpeg) or .h264
  inspect  dump a file's search region and chunks

run "tsvctl <command> -h" for flags`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "query", "q":
		err = cmdQuery(os.Args[2:])
	case "at":
		err = cmdAt(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "inspect":
		err = cmdInspect(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tsvctl:", err)
		os.Exit(1)
	}
}

func defaultRoot() string {
	if r := os.Getenv("TSV_ROOT"); r != "" {
		return r
	}
	return "/srv/cctv"
}

type queryFlags struct {
	root, cam, kind, from, to, last string
	today                           bool
	minConf                         float64
}

func (q *queryFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&q.root, "root", defaultRoot(), "store directory ($TSV_ROOT)")
	fs.StringVar(&q.cam, "cam", "", "camera(s), comma-separated (default all)")
	fs.StringVar(&q.kind, "kind", "", "event kinds: motion,person (alias pedestrian),vehicle (car),animal,face,manual")
	fs.StringVar(&q.from, "from", "", "start: 2026-12-05, 2026-12-05T15:00, 15:00 (today), local time")
	fs.StringVar(&q.to, "to", "", "end (default now)")
	fs.StringVar(&q.last, "last", "", "relative window, e.g. 30m, 6h, 7d")
	fs.BoolVar(&q.today, "today", false, "since local midnight")
	fs.Float64Var(&q.minConf, "min-conf", 0, "minimum detector confidence")
}

func (q *queryFlags) build() (tsv.Store, tsv.Query, error) {
	store := tsv.Store{Root: q.root}
	var out tsv.Query
	mask, err := tsv.ParseKinds(q.kind)
	if err != nil {
		return store, out, err
	}
	out.Kinds = mask
	out.MinConfidence = float32(q.minConf)
	if q.cam != "" {
		out.Cameras = strings.Split(q.cam, ",")
	}
	now := time.Now()
	switch {
	case q.today:
		y, m, d := now.Date()
		out.From = time.Date(y, m, d, 0, 0, 0, 0, time.Local).UnixNano()
	case q.last != "":
		d, err := parseDuration(q.last)
		if err != nil {
			return store, out, err
		}
		out.From = now.Add(-d).UnixNano()
	case q.from != "":
		t, err := parseTime(q.from)
		if err != nil {
			return store, out, err
		}
		out.From = t.UnixNano()
	}
	if q.to != "" {
		t, err := parseTime(q.to)
		if err != nil {
			return store, out, err
		}
		out.To = t.UnixNano()
	}
	return store, out, nil
}

func parseDuration(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		var n float64
		if _, err := fmt.Sscanf(s, "%gd", &n); err != nil {
			return 0, err
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

func parseTime(s string) (time.Time, error) {
	for _, l := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t, nil
		}
	}
	for _, l := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			y, m, d := time.Now().Date()
			return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, time.Local), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q", s)
}

func local(ns int64) time.Time { return time.Unix(0, ns).Local() }

type clipJSON struct {
	N          int           `json:"n"`
	Camera     string        `json:"camera"`
	Kind       string        `json:"kind"`
	Confidence float32       `json:"confidence"`
	Start      time.Time     `json:"start"`
	End        time.Time     `json:"end"`
	Seconds    float64       `json:"seconds"`
	Ongoing    bool          `json:"ongoing"`
	Segments   []segmentJSON `json:"segments"`
}

type segmentJSON struct {
	File   string    `json:"file"`
	Offset uint64    `json:"offset"`
	From   time.Time `json:"from"`
}

func cmdQuery(args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	var q queryFlags
	q.register(fs)
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	store, query, err := q.build()
	if err != nil {
		return err
	}
	began := time.Now()
	clips, st, err := store.Find(query)
	if err != nil {
		return err
	}
	took := time.Since(began)
	if *asJSON {
		out := make([]clipJSON, len(clips))
		for i, c := range clips {
			out[i] = clipJSON{N: i + 1, Camera: c.Camera, Kind: c.Kind.String(), Confidence: c.Confidence,
				Start: local(c.Start), End: local(c.End), Seconds: c.Duration().Seconds(), Ongoing: c.Ongoing}
			for _, s := range c.Segments {
				out[i].Segments = append(out[i].Segments, segmentJSON{File: s.File, Offset: s.Offset, From: local(s.KeyTS)})
			}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tCAMERA\tKIND\tSTART\tEND\tLENGTH\tFOOTAGE")
	for i, c := range clips {
		end := local(c.End).Format("15:04:05")
		if c.Ongoing {
			end += " (ongoing)"
		}
		seg := c.Segments[0]
		foot := fmt.Sprintf("%s@%d (from %s)", rel(q.root, seg.File), seg.Offset, local(seg.KeyTS).Format("15:04:05"))
		if len(c.Segments) > 1 {
			foot += fmt.Sprintf(" +%d file", len(c.Segments)-1)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", i+1, c.Camera, c.Kind, local(c.Start).Format("2006-01-02 15:04:05"), end, c.Duration().Round(time.Second), foot)
	}
	tw.Flush()
	fmt.Fprintf(os.Stderr, "%d clip(s); searched %d file(s), %d skipped by summary mask, read %s in %v\n",
		len(clips), st.FilesConsidered, st.FilesSkipped, humanBytes(st.BytesRead), took.Round(time.Microsecond))
	return nil
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KiB", n>>10)
	}
}

func cmdAt(args []string) error {
	fs := flag.NewFlagSet("at", flag.ExitOnError)
	root := fs.String("root", defaultRoot(), "store directory")
	cam := fs.String("cam", "cam1", "camera")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: tsvctl at [-cam cam1] <time>")
	}
	t, err := parseTime(fs.Arg(0))
	if err != nil {
		return err
	}
	began := time.Now()
	p, err := tsv.Store{Root: *root}.At(*cam, t.UnixNano())
	if err != nil {
		return err
	}
	fmt.Printf("%s@%d  keyframe %s (%.1fs before %s)  [%v]\n", rel(*root, p.File), p.Offset,
		local(p.KeyTS).Format("15:04:05.000"), t.Sub(local(p.KeyTS)).Seconds(), t.Format("15:04:05"), time.Since(began).Round(time.Microsecond))
	return nil
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	var q queryFlags
	q.register(fs)
	clipN := fs.Int("clip", 0, "export clip number N from the query (as listed by tsvctl query)")
	clipSpec := fs.String("clips", "", `export several clips back to back: "all", or numbers/ranges like 1,3,5-8`)
	gap := fs.Duration("merge", 0, "with -clips: also join clips whose footage is less than this apart (overlaps always join)")
	out := fs.String("o", "", "output file: .mp4/.mkv (remuxed with ffmpeg, no re-encode, one chapter per clip) or .h264")
	fs.Parse(args)
	if *out == "" {
		return errors.New("-o is required")
	}
	store, query, err := q.build()
	if err != nil {
		return err
	}

	// Work out what to export as a list of reels: continuous stretches of footage.
	var reels []tsv.Reel
	switch {
	case *clipN > 0 || *clipSpec != "":
		clips, _, err := store.Find(query)
		if err != nil {
			return err
		}
		spec := *clipSpec
		if *clipN > 0 {
			spec = strconv.Itoa(*clipN)
		}
		picked, err := pickClips(clips, spec)
		if err != nil {
			return err
		}
		cams := map[string]bool{}
		for _, c := range picked {
			cams[c.Camera] = true
		}
		if len(cams) > 1 {
			return errors.New("clips come from more than one camera; add -cam to export one camera at a time")
		}
		reels = tsv.MergeClips(picked, *gap)
	case query.From != 0:
		if len(query.Cameras) != 1 {
			return errors.New("a time-range export needs exactly one -cam")
		}
		to := query.To
		if to == 0 {
			to = time.Now().UnixNano()
		}
		reels = []tsv.Reel{{Camera: query.Cameras[0], From: query.From, To: to}}
	default:
		return errors.New("give -clip N or -clips all|1,3,5-8 (with query flags), or -from/-to with -cam")
	}

	remux := strings.HasSuffix(*out, ".mp4") || strings.HasSuffix(*out, ".mkv")
	tmp, err := os.MkdirTemp(filepath.Dir(*out), ".tsvctl-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if tmp, err = filepath.Abs(tmp); err != nil {
		return err
	}

	// Each reel is written and timed on its own: the camera's real frame rate
	// changes (30 fps by day, ~12 fps at night), so one global rate would play
	// some clips too fast and others too slow.
	spans := make([]span, len(reels))
	var total int
	var raw *os.File
	if !remux {
		if raw, err = os.Create(*out); err != nil {
			return err
		}
		defer raw.Close()
	}
	for i, r := range reels {
		sp := &spans[i]
		w := io.Writer(raw)
		var part *os.File
		if remux {
			if part, err = os.Create(filepath.Join(tmp, fmt.Sprintf("%04d.h264", i))); err != nil {
				return err
			}
			w = part
		}
		err := store.ExportRange(r.Camera, r.From, r.To, w, func(rec tsv.Record) {
			if sp.frames == 0 {
				sp.first = rec.TS
			}
			sp.last = rec.TS
			sp.frames++
		})
		if part != nil {
			if cerr := part.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil && err != tsv.ErrNoFootage {
			return err
		}
		sp.fps = 30
		if sp.frames > 1 && sp.last > sp.first {
			sp.fps = float64(sp.frames-1) / time.Duration(sp.last-sp.first).Seconds()
		}
		total += sp.frames
	}
	if total == 0 {
		return tsv.ErrNoFootage
	}

	if remux {
		// Wrap each reel with its own frame rate, then join them (no re-encode).
		var list strings.Builder
		for i, sp := range spans {
			if sp.frames == 0 {
				continue
			}
			in := filepath.Join(tmp, fmt.Sprintf("%04d.h264", i))
			mkv := filepath.Join(tmp, fmt.Sprintf("%04d.mkv", i))
			if err := ffmpeg("-r", fmt.Sprintf("%.3f", sp.fps), "-f", "h264", "-i", in, "-c", "copy", mkv); err != nil {
				return err
			}
			// Exact length so the next part starts one frame after this one ends.
			fmt.Fprintf(&list, "file '%s'\nduration %.6f\n", mkv, sp.seconds())
		}
		listFile := filepath.Join(tmp, "list.txt")
		meta := filepath.Join(tmp, "chapters.txt")
		if err := os.WriteFile(listFile, []byte(list.String()), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(meta, chapters(reels, spans), 0o600); err != nil {
			return err
		}
		if err := ffmpeg("-f", "concat", "-safe", "0", "-i", listFile, "-i", meta,
			"-map", "0", "-map_metadata", "1", "-map_chapters", "1", "-c", "copy", *out); err != nil {
			return err
		}
	}

	if len(reels) == 1 && len(reels[0].Clips) <= 1 {
		sp := spans[0]
		fmt.Printf("wrote %s: %d frames, %v, %s → %s\n", *out, sp.frames, time.Duration(sp.last-sp.first).Round(time.Millisecond),
			local(sp.first).Format("15:04:05"), local(sp.last).Format("15:04:05"))
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CHAPTER\tAT\tFOOTAGE\tLENGTH\tEVENTS")
	var at float64
	for i, r := range reels {
		sp := spans[i]
		if sp.frames == 0 {
			continue // footage already deleted by retention
		}
		fmt.Fprintf(tw, "%d\t%s\t%s → %s\t%v\t%s\n", i+1, clock(at), local(sp.first).Format("15:04:05"), local(sp.last).Format("15:04:05"),
			time.Duration(sp.last-sp.first).Round(time.Second), reelEvents(r))
		at += sp.seconds()
	}
	tw.Flush()
	fmt.Printf("wrote %s: %d chapter(s), %d frames, %s of footage\n", *out, len(reels), total, clock(at))
	return nil
}

// pickClips selects clips by 1-based number: "all", "3", "1,4", "2-5".
func pickClips(clips []tsv.Clip, spec string) ([]tsv.Clip, error) {
	if len(clips) == 0 {
		return nil, errors.New("the query matched no clips")
	}
	if spec == "all" {
		return clips, nil
	}
	seen := map[int]bool{}
	var out []tsv.Clip
	for _, part := range strings.Split(spec, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			return nil, fmt.Errorf("bad clip number %q", part)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				return nil, fmt.Errorf("bad clip range %q", part)
			}
		}
		for n := a; n <= b; n++ {
			if n < 1 || n > len(clips) {
				return nil, fmt.Errorf("query has %d clip(s), no clip %d", len(clips), n)
			}
			if !seen[n] {
				seen[n] = true
				out = append(out, clips[n-1])
			}
		}
	}
	return out, nil
}

// chapters writes an ffmetadata file with one chapter per reel.
func chapters(reels []tsv.Reel, spans []span) []byte {
	var b strings.Builder
	b.WriteString(";FFMETADATA1\n")
	var at float64
	for i, r := range reels {
		d := spans[i].seconds()
		if d == 0 {
			continue
		}
		title := fmt.Sprintf("%s %s", local(r.From).Format("15:04:05"), reelEvents(r))
		fmt.Fprintf(&b, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n", int64(at*1000), int64((at+d)*1000), metaEscape(title))
		at += d
	}
	return []byte(b.String())
}

func reelEvents(r tsv.Reel) string {
	if len(r.Clips) == 0 {
		return "range"
	}
	var parts []string
	for _, c := range r.Clips {
		parts = append(parts, fmt.Sprintf("%s %s (%v)", c.Kind, local(c.Start).Format("15:04:05"), c.Duration().Round(time.Second)))
	}
	return strings.Join(parts, ", ")
}

func metaEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "=", `\=`, ";", `\;`, "#", `\#`, "\n", " ")
	return r.Replace(s)
}

// span is what one reel produced in the output.
type span struct {
	frames      int
	first, last int64
	fps         float64
}

// seconds is how long the span plays for in the output.
func (s span) seconds() float64 {
	if s.frames == 0 {
		return 0
	}
	return float64(s.frames) / s.fps
}

func ffmpeg(args ...string) error {
	cmd := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	return nil
}

func clock(sec float64) string {
	d := time.Duration(sec * float64(time.Second)).Round(time.Second)
	return fmt.Sprintf("%d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
}

func cmdInspect(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tsvctl inspect <file.tsv>")
	}
	f, err := tsv.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	h, s := f.Header, f.Summary
	fmt.Printf("camera %s, hour %s, codec %d, extradata %d B\n", h.Camera, local(h.HourStart).Format("2006-01-02 15:04 MST"), h.Codec, len(h.Extradata))
	fmt.Printf("chunks %d, events %d, kinds %s, last frame %s\n", s.NChunks, s.NEvents, kinds(s.KindMask), local(s.LastTS).Format("15:04:05"))
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\nCHUNK\tSTART\tOFFSET\tRECORDS\tKEYS\tBYTES\tKINDS")
	for i, d := range f.Dir {
		ch, keys, err := f.Chunk(i)
		if err != nil {
			return err
		}
		fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%d\t%s\t%s\n", i, local(d.StartTS).Format("15:04:05"), d.Offset, ch.NRecords, len(keys), humanBytes(int64(ch.DataLen)), kinds(d.KindMask))
	}
	tw.Flush()
	if len(f.Events) > 0 {
		tw = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "\nEVENT\tKIND\tSTART\tEND\tFLAGS\tPLAY FROM")
		for _, e := range f.Events {
			end := "open"
			if e.EndTS != 0 {
				end = local(e.EndTS).Format("15:04:05")
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%#x\t@%d (%s)\n", e.ID, e.Kind, local(e.StartTS).Format("15:04:05"), end, e.Flags, e.PrerollKeyOff, local(e.PrerollKeyTS).Format("15:04:05"))
		}
		tw.Flush()
	}
	return nil
}

func kinds(mask uint64) string {
	var names []string
	for k := tsv.Kind(0); k < 64; k++ {
		if mask&k.Bit() != 0 {
			names = append(names, k.String())
		}
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ",")
}
