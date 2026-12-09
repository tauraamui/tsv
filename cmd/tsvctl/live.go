package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/reolink"
	"git.catkin.dev/tauraamui/tsv/rtsp"
	"git.catkin.dev/tauraamui/tsv/zone"
)

//go:embed livezones.lua
var liveZonesLua []byte

// cmdLive opens a window on the camera's live picture.
//
// By default it plays what the recorder is recording, from tsvctl serve's
// /live (-via): no second session on the camera, whose processor is
// already busy, and the frames carry their times, so mpv plays them evenly
// however unevenly the camera sends them. The camera's zones are drawn
// over the picture (z hides them). If the server is not running, or with
// -via "" or -stream sub, it opens an RTSP session of its own and pipes the
// raw stream to the player (the password never appears on a command line);
// that shows each frame as it comes, so it is lower latency but jerkier.
func cmdLive(args []string) error {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	root := fs.String("root", defaultRoot(), "store directory, used to pick the camera when there is only one ($TSV_ROOT)")
	cam := fs.String("cam", "", "camera (default: the only one in the store)")
	envFile := fs.String("env", "", "credentials file (default ~/.config/cctv/<cam>.env)")
	stream := fs.String("stream", "main", "main (full resolution) or sub (small, lighter)")
	player := fs.String("player", "mpv", "mpv or ffplay")
	via := fs.String("via", "http://127.0.0.1:8484", `tsvctl serve to play the recording's live edge from ("" = straight from the camera)`)
	zones := fs.Bool("zones", true, "draw the camera's zones (with -via; z toggles)")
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
	title := fmt.Sprintf("%s live (%s stream)", *cam, *stream)
	if *via != "" && *stream == "main" && *player == "mpv" {
		if err := serving(*via); err == nil {
			return liveVia(*via, *cam, title, zone.Path(tsv.Store{Root: *root}, *cam), *zones)
		} else {
			fmt.Fprintf(os.Stderr, "%s: %v; going to the camera directly\n", *via, err)
		}
	}
	if *envFile == "" {
		*envFile = reolink.EnvPath(*cam)
	}
	host, user, pass, err := reolink.LoadEnv(*envFile)
	if err != nil {
		return err
	}
	u := &url.URL{Scheme: "rtsp", User: url.UserPassword(user, pass), Host: host + ":554", Path: "/h264Preview_01_" + *stream}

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

// serving checks that a tsvctl serve answers at base.
func serving(base string) error {
	hc := &http.Client{Timeout: 2 * time.Second}
	res, err := hc.Get(base + "/api/cameras")
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("/api/cameras: %s", res.Status)
	}
	return nil
}

// liveVia plays base's /live for cam in mpv, with the zones script.
func liveVia(base, cam, title, zonesFile string, zones bool) error {
	script, err := os.CreateTemp("", "tsv-livezones-*.lua")
	if err != nil {
		return err
	}
	defer os.Remove(script.Name())
	if _, err := script.Write(liveZonesLua); err != nil {
		return err
	}
	script.Close()
	show := "yes"
	if !zones {
		show = "no"
	}
	u := base + "/live?cam=" + url.QueryEscape(cam)
	cmd := exec.Command("mpv",
		// Wait for about a second of frames before starting, to ride out
		// the camera's bursts; the script keeps it there.
		"--cache=yes", "--cache-pause-initial=yes", "--cache-pause-wait=1.2",
		"--hwdec=auto-safe", "--force-window=immediate", "--keep-open=no",
		"--msg-level=all=error", "--title="+title,
		"--script="+script.Name(), "--script-opts=tsvzones-file="+zonesFile+",tsvzones-show="+show,
		u)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	fmt.Fprintf(os.Stderr, "%s: live from %s; close the window or press q to stop (z: zones)\n", cam, base)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		cmd.Process.Signal(syscall.SIGTERM)
		<-done
		return nil
	case err := <-done:
		return err
	}
}
