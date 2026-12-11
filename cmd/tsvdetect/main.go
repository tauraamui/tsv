// Command tsvdetect is the offline detector: it works through the motion
// events the camera recorded, runs an object detector on their stored
// footage, and annotates what it finds (person, vehicle, animal) into the
// same hour files. Footage is never touched; a stopped detector just has a
// backlog, and a new detector version can re-run over the archive.
//
// With a MobileCLIP model installed (-clip) it also crops the best few
// frames of every object it keeps and stores their embeddings beside the
// footage, so the web front end can search by description (see package
// search), and the object's path through the frame, so a search can keep
// to what came into, crossed or stayed in a zone (see package zone).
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
	"sort"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/detect/yolox"
)

// version is stored in each analysed motion event. Bump it when the model
// or the rules change enough that old results should be redone. Version 2
// added the search embeddings, version 3 crops them tight to the object
// (2's square crops were mostly background), version 4 adds each object's
// path. Without the search model an event is marked version 1, so a later
// run with the model installed goes back for the rest. Events from
// version 1 on are never written again: footage from 1 or 2 gets crops and
// paths, from 3 only paths.
const (
	version       = 4
	versionCrops  = 3
	versionNoClip = 1
)

// upgradeBudget is how long a -follow pass spends bringing older footage
// up to version before it looks for new events again.
const upgradeBudget = 2 * time.Minute

type config struct {
	store     tsv.Store
	cams      []string
	m         *yolox.Model
	clip      *clip.ImageModel // nil: no search embeddings
	crops     int              // per object
	p         detect.Params
	fps       float64
	conf      float32
	width     int
	hwaccel   string
	preroll   time.Duration
	dryRun    bool
	verbose   bool
	reanalyse bool
	follow    bool
	nativeW   int // the stream's size, from the last probe
	nativeH   int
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
	clipDir := flag.String("clip", filepath.Join(home, ".local/share/tsvdetect/mobileclip_s2"), "MobileCLIP model directory for search (empty: none)")
	crops := flag.Int("crops", 3, "frames per object to embed for search")
	flag.Parse()

	if err := clip.Init(*lib); err != nil {
		log.Fatal(err)
	}
	m, err := yolox.Load(*modelPath, *threads)
	if err != nil {
		log.Fatal(err)
	}
	defer m.Close()
	var cm *clip.ImageModel
	switch {
	case *clipDir == "" || *crops <= 0:
	case !clip.Available(*clipDir, "vision_model.onnx"):
		log.Printf("no search model in %s: detecting only", *clipDir)
	default:
		if cm, err = clip.LoadImage(*clipDir, *threads); err != nil {
			log.Fatal(err)
		}
		defer cm.Close()
	}
	p := detect.DefaultParams()
	p.MinScore = float32(*minScore)
	c := &config{store: tsv.Store{Root: *root}, m: m, clip: cm, crops: *crops, p: p, fps: *fps, conf: float32(*conf),
		width: min(*width, m.Size), hwaccel: *hw, preroll: 3 * time.Second, dryRun: *dry, verbose: *verbose, reanalyse: *re,
		follow: *follow, failed: map[string]int{}}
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
	// New events first. Then older footage that an earlier version
	// analysed, newest first (the likeliest to be searched); while
	// following, only for upgradeBudget, so new events never wait behind a
	// backlog.
	var fresh, older []tsv.Clip
	for _, cl := range clips {
		switch {
		case cl.Ongoing || cl.Annotated || (cl.Analysed >= c.version() && !c.reanalyse):
		case cl.Analysed == 0:
			fresh = append(fresh, cl)
		default:
			older = append(older, cl)
		}
	}
	// Overlapping motion events share footage: analyse each stretch once.
	reels := tsv.MergeClips(fresh, 2*time.Second)
	upgrades := tsv.MergeClips(older, 2*time.Second)
	sort.SliceStable(upgrades, func(i, j int) bool { return upgrades[i].From > upgrades[j].From })
	newCount := len(reels)
	reels = append(reels, upgrades...)
	began := time.Now()
	n := 0
	var errs []error
	for i, r := range reels {
		if ctx.Err() != nil {
			break
		}
		if i >= newCount && c.follow && time.Since(began) > upgradeBudget {
			log.Printf("%d older reels still to bring up to version %d", len(reels)-i, c.version())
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

func (c *config) version() uint32 {
	if c.clip == nil {
		return versionNoClip
	}
	return version
}

func (c *config) reel(r tsv.Reel) error {
	// Already detected by an earlier version, only the search crops are
	// missing: write no events. Detecting again would not quite repeat
	// itself (a backlog merges into longer reels, and the tracker sees
	// more), leaving near-duplicate events.
	embedOnly := c.clip != nil && !c.reanalyse
	pathsOnly := embedOnly // the crops are there too
	for _, cl := range r.Clips {
		embedOnly = embedOnly && cl.Analysed >= versionNoClip
		pathsOnly = pathsOnly && cl.Analysed >= versionCrops
	}
	began := time.Now()
	tr, frames, stamps, err := c.analyse(r)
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
	if embedOnly {
		ivs = nil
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
	if c.clip != nil {
		events, _, err := c.store.Find(tsv.Query{Cameras: []string{r.Camera}, From: r.From, To: r.To})
		if err != nil {
			return err
		}
		if !pathsOnly {
			crops := c.plan(tracks, events, stamps)
			t := time.Now()
			n, err := c.embed(r, crops, c.nativeW, c.nativeH)
			if err != nil {
				return fmt.Errorf("search crops: %w", err)
			}
			if n > 0 {
				log.Printf("%s: %s", label, clipTook(n, time.Since(t)))
			}
		}
		n, err := c.paths(r.Camera, tracks, events)
		if err != nil {
			return fmt.Errorf("paths: %w", err)
		}
		if n > 0 && pathsOnly {
			log.Printf("%s: %d paths added (%d frames in %v)", label, n, frames, took.Round(time.Millisecond))
		}
	}
	for _, cl := range r.Clips {
		if err := c.store.SetAnalysed(cl, c.version()); err != nil {
			return err
		}
	}
	return nil
}

// analyse decodes a reel's stored footage with ffmpeg (frames scaled to
// the analysis size, one out per frame in) and feeds the tracker at c.fps.
// It also returns the time of every frame decoded, in order.
func (c *config) analyse(r tsv.Reel) (*detect.Tracker, int, []int64, error) {
	w, h, err := c.frameSize(r)
	if err != nil {
		return nil, 0, nil, err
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
		return nil, 0, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, 0, nil, err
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

	// ffmpeg can hang for good on broken footage (seen with VAAPI on a
	// stream full of gaps: no CPU, no output, for hours), and everything
	// behind it waits. Kill it when it goes quiet; the reel then fails and
	// is retried, then given up on.
	var stalled atomic.Bool
	watch := time.AfterFunc(stallTimeout, func() { stalled.Store(true); cmd.Process.Kill() })
	defer watch.Stop()

	tr := detect.NewTracker(c.p)
	frame := make([]byte, w*h*3)
	step := int64(float64(time.Second) / c.fps)
	var next int64
	var all []int64
	analysed := 0
	br := bufio.NewReaderSize(stdout, len(frame))
	for {
		if _, err := io.ReadFull(br, frame); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			cmd.Process.Kill()
			cmd.Wait()
			return nil, 0, nil, err
		}
		watch.Reset(stallTimeout)
		ts, ok := <-stamps
		if !ok {
			break
		}
		all = append(all, ts)
		if ts < next {
			continue
		}
		next = ts + step
		boxes, err := c.m.Detect(frame, w, h, c.conf)
		if err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return nil, 0, nil, err
		}
		tr.Update(ts, boxes)
		analysed++
	}
	err = cmd.Wait()
	if stalled.Load() {
		return nil, 0, nil, fmt.Errorf("ffmpeg gave no frame for %v: killed it", stallTimeout)
	}
	if err != nil {
		return nil, 0, nil, fmt.Errorf("ffmpeg: %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if err := <-feedErr; err != nil {
		return nil, 0, nil, err
	}
	return tr, analysed, all, nil
}

// stallTimeout is how long ffmpeg may go without producing a frame. The
// first can take a moment (opening the hardware decoder); after that,
// frames come many times faster than real time.
var stallTimeout = time.Minute

var sizeRE = regexp.MustCompile(`(\d+)x(\d+)`)

// frameSize probes the stream's resolution from its first keyframe and
// returns the analysis size: c.width wide (or tall), aspect kept, even.
// The full size is kept in c.nativeW and c.nativeH for the search crops.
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
	c.nativeW, c.nativeH = sw, sh
	even := func(v float64) int { return int(v/2) * 2 }
	if sw >= sh {
		return c.width, even(float64(c.width) * float64(sh) / float64(sw)), nil
	}
	return even(float64(c.width) * float64(sw) / float64(sh)), c.width, nil
}

func local(ns int64) time.Time { return time.Unix(0, ns).Local() }
