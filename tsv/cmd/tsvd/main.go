// Command tsvd records an RTSP camera into a TSV store, turning the
// camera's own motion/AI detections into events.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tauraamui/dragondaemon/tsv"
	"github.com/tauraamui/dragondaemon/tsv/reolink"
	"github.com/tauraamui/dragondaemon/tsv/rtsp"
)

func main() {
	var (
		root     = flag.String("root", "/srv/cctv", "store directory")
		cam      = flag.String("cam", "cam1", "camera name (directory in the store)")
		envFile  = flag.String("env", "", "env file with <PREFIX>_HOST, _USER, _PASS (default ~/.config/cctv/<cam>.env)")
		stream   = flag.String("stream", "main", "main or sub")
		path     = flag.String("path", "", "RTSP path (default Reolink h264Preview_01_<stream>)")
		detect   = flag.Bool("detect", true, "poll the camera's motion/AI state for events")
		poll     = flag.Duration("poll", 500*time.Millisecond, "detector poll interval")
		preroll  = flag.Duration("preroll", 5*time.Second, "footage kept before an event")
		postroll = flag.Duration("postroll", 5*time.Second, "an event ends this long after the detector goes quiet")
		retain   = flag.Duration("retain", 0, "delete hour files older than this (0 = keep)")
		minFree  = flag.Int64("min-free-gb", 5, "delete oldest hour files while free space is below this")
	)
	flag.Parse()
	if *envFile == "" {
		home, _ := os.UserHomeDir()
		*envFile = filepath.Join(home, ".config", "cctv", *cam+".env")
	}
	host, user, pass, err := loadEnv(*envFile)
	if err != nil {
		log.Fatalf("env: %v", err)
	}
	if *path == "" {
		*path = "h264Preview_01_" + *stream
	}
	u := &url.URL{Scheme: "rtsp", User: url.UserPassword(user, pass), Host: host + ":554", Path: "/" + *path}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	store := tsv.Store{Root: *root}
	rec := &tsv.Recorder{Store: store, Camera: *cam, Codec: tsv.CodecH264, Preroll: *preroll}
	var mu sync.Mutex // guards rec

	if *detect {
		go detectLoop(ctx, &reolink.Client{Host: host, User: user, Pass: pass}, rec, &mu, *poll, *postroll)
	}
	go maintain(ctx, store, *cam, *retain, *minFree<<30, rec, &mu)

	backoff := time.Second
	for ctx.Err() == nil {
		err := recordOnce(ctx, u, rec, &mu)
		if ctx.Err() != nil {
			break
		}
		log.Printf("stream: %v; reconnecting in %v", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	mu.Lock()
	if err := rec.Close(); err != nil {
		log.Printf("close: %v", err)
	}
	mu.Unlock()
	log.Print("stopped")
}

func recordOnce(ctx context.Context, u *url.URL, rec *tsv.Recorder, mu *sync.Mutex) error {
	c, err := rtsp.Dial(u.String())
	if err != nil {
		return err
	}
	defer c.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-done:
		}
	}()

	var clock rtsp.Clock
	var frames, bytes int
	var keys int
	lastLog := time.Now()
	log.Printf("connected to %s (%s)", u.Redacted(), c.Codec)
	return c.ReadAccessUnits(func(au rtsp.AccessUnit) error {
		now := time.Now().UnixNano()
		ts := clock.Wall(au.RTPTime, now)
		var flags uint8
		if au.Key {
			flags = tsv.FlagKey
			keys++
		}
		mu.Lock()
		if rec.Extradata == nil && au.Key {
			rec.Extradata = extradata(au.Data)
		}
		err := rec.WriteFrame(flags, ts, au.Data)
		mu.Unlock()
		if err != nil && err != tsv.ErrNeedKey {
			return err
		}
		frames++
		bytes += len(au.Data)
		if time.Since(lastLog) >= time.Minute {
			secs := time.Since(lastLog).Seconds()
			log.Printf("%.1f fps, %.2f Mbit/s, %d keyframes", float64(frames)/secs, float64(bytes)*8/secs/1e6, keys)
			frames, bytes, keys, lastLog = 0, 0, 0, time.Now()
		}
		return nil
	})
}

// extradata pulls the SPS/PPS NAL units out of a keyframe access unit.
func extradata(au []byte) []byte {
	var out []byte
	nals := splitAnnexB(au)
	for _, n := range nals {
		if t := n[0] & 0x1f; t == 7 || t == 8 {
			out = append(append(out, 0, 0, 0, 1), n...)
		}
	}
	return out
}

func splitAnnexB(b []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end--
				}
				out = append(out, b[start:end])
			}
			start = i + 3
			i += 2
		}
	}
	if start >= 0 && start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

func detectLoop(ctx context.Context, cam *reolink.Client, rec *tsv.Recorder, mu *sync.Mutex, every, postroll time.Duration) {
	defer cam.Logout(context.Background())
	ai := cam.SupportsAI(ctx)
	log.Printf("detector: motion polling every %v (AI: %v)", every, ai)
	type open struct {
		h           tsv.EventHandle
		start, last time.Time
	}
	active := map[string]*open{}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := cam.Poll(ctx, ai)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("detector: %v", err)
			}
			continue
		}
		now := time.Now()
		for name, on := range st {
			o := active[name]
			switch {
			case on && o == nil:
				kind, _ := tsv.ParseKind(name)
				mu.Lock()
				h, err := rec.StartEvent(kind, 1, now.UnixNano())
				mu.Unlock()
				if err != nil {
					log.Printf("event start: %v", err)
					continue
				}
				active[name] = &open{h: h, start: now, last: now}
				log.Printf("event: %s started", name)
			case on:
				o.last = now
			case o != nil && now.Sub(o.last) >= postroll:
				mu.Lock()
				err := rec.EndEvent(o.h, now.UnixNano())
				mu.Unlock()
				if err != nil {
					log.Printf("event end: %v", err)
				}
				log.Printf("event: %s ended, %v long", name, now.Sub(o.start).Round(time.Second))
				delete(active, name)
			}
		}
	}
}

// maintain syncs the open file and enforces retention and free space.
func maintain(ctx context.Context, store tsv.Store, cam string, retain time.Duration, minFree int64, rec *tsv.Recorder, mu *sync.Mutex) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	var n int
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		mu.Lock()
		if err := rec.Sync(); err != nil {
			log.Printf("sync: %v", err)
		}
		mu.Unlock()
		if n++; n%60 != 1 { // every 5 minutes
			continue
		}
		files, _ := filepath.Glob(filepath.Join(store.Root, cam, "*", "*.tsv"))
		sort.Strings(files) // date/hour layout sorts oldest first
		current := store.Path(cam, time.Now().UnixNano())
		for _, f := range files {
			if f >= current {
				break
			}
			old := retain > 0 && fileHour(f).Before(time.Now().Add(-retain))
			if !old && freeBytes(store.Root) >= minFree {
				break
			}
			if err := os.Remove(f); err == nil {
				log.Printf("retention: removed %s", f)
				os.Remove(filepath.Dir(f)) // only succeeds once the day is empty
			}
		}
	}
}

func fileHour(path string) time.Time {
	day := filepath.Base(filepath.Dir(path))
	hour := strings.TrimSuffix(filepath.Base(path), ".tsv")
	t, _ := time.Parse("2006-01-02 15", day+" "+hour)
	return t
}

func freeBytes(path string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return 1 << 62
	}
	return int64(s.Bavail) * int64(s.Bsize)
}

func loadEnv(path string) (host, user, pass string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch {
		case strings.HasSuffix(k, "_HOST"):
			host = v
		case strings.HasSuffix(k, "_USER"):
			user = v
		case strings.HasSuffix(k, "_PASS"):
			pass = v
		}
	}
	if host == "" || user == "" {
		return "", "", "", fmt.Errorf("%s: need *_HOST and *_USER", path)
	}
	return host, user, pass, sc.Err()
}
