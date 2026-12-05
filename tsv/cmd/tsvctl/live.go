package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/tauraamui/dragondaemon/tsv"
	"github.com/tauraamui/dragondaemon/tsv/reolink"
	"github.com/tauraamui/dragondaemon/tsv/rtsp"
)

// cmdLive opens a window on the camera's live picture, for aiming it or
// cleaning the lens. It is a second RTSP session of its own (the recorder
// keeps recording) and the stream goes to the player over a pipe, so the
// password never appears on a command line.
func cmdLive(args []string) error {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	root := fs.String("root", defaultRoot(), "store directory, used to pick the camera when there is only one ($TSV_ROOT)")
	cam := fs.String("cam", "", "camera (default: the only one in the store)")
	envFile := fs.String("env", "", "credentials file (default ~/.config/cctv/<cam>.env)")
	stream := fs.String("stream", "main", "main (full resolution) or sub (small, lighter)")
	player := fs.String("player", "mpv", "mpv or ffplay")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *cam == "" {
		cams, err := tsv.Store{Root: *root}.Cameras()
		if err != nil || len(cams) != 1 {
			return errors.New("give -cam")
		}
		*cam = cams[0]
	}
	if *envFile == "" {
		*envFile = reolink.EnvPath(*cam)
	}
	host, user, pass, err := reolink.LoadEnv(*envFile)
	if err != nil {
		return err
	}
	u := &url.URL{Scheme: "rtsp", User: url.UserPassword(user, pass), Host: host + ":554", Path: "/h264Preview_01_" + *stream}

	title := fmt.Sprintf("%s live (%s stream)", *cam, *stream)
	var argv []string
	switch *player {
	case "mpv":
		// Raw H.264 has no timestamps: show each frame as soon as it decodes.
		argv = []string{"mpv", "--profile=low-latency", "--untimed", "--cache=no",
			"--demuxer-lavf-format=h264", "--demuxer-lavf-probesize=32", "--demuxer-lavf-analyzeduration=0",
			"--force-window=immediate", "--keep-open=no", "--msg-level=all=error", "--title=" + title, "-"}
	case "ffplay":
		argv = []string{"ffplay", "-hide_banner", "-loglevel", "error", "-fflags", "nobuffer", "-flags", "low_delay",
			"-framedrop", "-f", "h264", "-window_title", title, "-i", "-"}
	default:
		return fmt.Errorf("unknown player %q (mpv or ffplay)", *player)
	}

	c, err := rtsp.Dial(u.String())
	if err != nil {
		return fmt.Errorf("%s: %w", u.Redacted(), err)
	}
	defer c.Close()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s: %s from %s; close the window or press q to stop\n", *cam, *stream, host)

	// Stop on Ctrl-C, or when the window is closed while the camera is quiet.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exited := make(chan struct{}) // closed when the player exits
	go func() { cmd.Wait(); close(exited) }()
	go func() {
		select {
		case <-ctx.Done():
		case <-exited:
		}
		c.Close()
	}()

	started := false
	err = c.ReadAccessUnits(func(au rtsp.AccessUnit) error {
		if !started && !au.Key {
			return nil // the decoder needs a keyframe (with SPS/PPS) first
		}
		started = true
		_, err := in.Write(au.Data)
		return err
	})
	in.Close()
	if ctx.Err() != nil || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
		return nil // stopped on purpose
	}
	select {
	case <-exited:
		return nil // player closed: the read failed because we closed the session
	default:
	}
	cmd.Process.Kill()
	return err
}
