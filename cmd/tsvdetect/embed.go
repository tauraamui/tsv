package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os/exec"
	"sort"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/search"
)

// crop is one sighting to embed.
type crop struct {
	frame int // index of the frame in the reel's decode order
	ts    int64
	event int64
	kind  tsv.Kind
	box   detect.Box
}

// plan picks the frames to embed for the kept tracks and ties each to the
// detector event of its kind it overlaps most (events holds the reel's
// annotated events, already written).
func (c *config) plan(tracks []*detect.Track, events []tsv.Clip, stamps []int64) []crop {
	var out []crop
	for _, tr := range tracks {
		if ok, _ := c.p.Keep(tr); !ok {
			continue
		}
		var event, most int64
		for _, ev := range events {
			if ev.Kind != tr.Kind || !ev.Annotated {
				continue
			}
			if o := min(ev.End, tr.Last) - max(ev.Start, tr.First); o >= 0 && (event == 0 || o > most) {
				event, most = ev.Start, o
			}
		}
		for _, s := range tr.Picks(c.crops) {
			i := sort.Search(len(stamps), func(i int) bool { return stamps[i] >= s.TS })
			if i == len(stamps) || stamps[i] != s.TS {
				continue
			}
			out = append(out, crop{frame: i, ts: s.TS, event: event, kind: tr.Kind, box: s.Box})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].frame < out[j].frame })
	return out
}

// embed decodes the reel again at full resolution, keeping only the
// planned frames, and appends a vector and a small JPEG for each crop to
// the hour sidecars. Returns how many crops it wrote.
func (c *config) embed(r tsv.Reel, crops []crop, w, h int) (int, error) {
	if len(crops) == 0 {
		return 0, nil
	}
	var frames []int
	for _, cr := range crops {
		if len(frames) == 0 || frames[len(frames)-1] != cr.frame {
			frames = append(frames, cr.frame)
		}
	}
	var sel []string
	for _, f := range frames {
		sel = append(sel, fmt.Sprintf("eq(n\\,%d)", f))
	}
	vf := "select='" + strings.Join(sel, "+") + "'"
	args := []string{"-hide_banner", "-v", "error"}
	if c.hwaccel == "vaapi" {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
		vf += ",hwdownload,format=nv12"
	}
	args = append(args, "-f", "h264", "-i", "pipe:0", "-vf", vf, "-fps_mode", "passthrough",
		"-pix_fmt", "bgr24", "-f", "rawvideo", "pipe:1")
	cmd := exec.Command("ffmpeg", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	feedErr := make(chan error, 1)
	go func() {
		err := c.store.ExportRange(r.Camera, r.From, r.To, stdin, nil)
		stdin.Close()
		feedErr <- err
	}()

	byHour := map[string][]search.Record{}
	var order []string
	frame := make([]byte, w*h*3)
	br := bufio.NewReaderSize(stdout, 1<<20)
	next := 0
	var failed error
	for _, f := range frames {
		if _, err := io.ReadFull(br, frame); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				failed = err
			}
			break
		}
		for ; next < len(crops) && crops[next].frame == f; next++ {
			cr := crops[next]
			img := clip.Crop(frame, w, clip.CropRect(w, h, cr.box.X1, cr.box.Y1, cr.box.X2, cr.box.Y2))
			vec, err := c.clip.Embed(img)
			if err != nil {
				failed = err
				break
			}
			var jb bytes.Buffer
			if err := jpeg.Encode(&jb, img, &jpeg.Options{Quality: 80}); err != nil {
				failed = err
				break
			}
			path := search.Path(c.store, r.Camera, cr.ts)
			if _, ok := byHour[path]; !ok {
				order = append(order, path)
			}
			byHour[path] = append(byHour[path], search.Record{TS: cr.ts, Event: cr.event, Kind: cr.kind,
				Model: clip.Model, Box: search.Box{X1: cr.box.X1, Y1: cr.box.Y1, X2: cr.box.X2, Y2: cr.box.Y2},
				Score: cr.box.Score, Vec: vec, JPEG: jb.Bytes()})
		}
		if failed != nil {
			break
		}
	}
	if failed != nil {
		cmd.Process.Kill()
	}
	io.Copy(io.Discard, br)
	werr := cmd.Wait()
	ferr := <-feedErr
	if failed != nil {
		return 0, failed
	}
	if werr != nil {
		return 0, fmt.Errorf("ffmpeg: %v: %s", werr, bytes.TrimSpace(stderr.Bytes()))
	}
	if ferr != nil {
		return 0, ferr
	}
	n := 0
	for _, p := range order {
		if err := search.Append(p, byHour[p]...); err != nil {
			return n, err
		}
		n += len(byHour[p])
	}
	if n < len(crops) {
		return n, fmt.Errorf("decoded only %d of %d crops", n, len(crops))
	}
	return n, nil
}

// clipTook formats the embedding time for the log.
func clipTook(n int, d time.Duration) string {
	return fmt.Sprintf("%d crops in %v", n, d.Round(time.Millisecond))
}
