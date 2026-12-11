// Package redact hides people (or any kind the detector finds) and whole
// areas of the picture in exported footage, so it can be shared without
// showing who was passing by.
//
// Stored footage is the camera's own H.264 and is never changed: redaction
// works on a copy, in two passes over it with ffmpeg. The first (Analyse)
// decodes it small, runs a detector on a few frames a second and follows
// each object through the frames, giving it an ID, so a person can be
// left out of the redaction (the one making the video, say). The second
// decodes it at full size, pixelates every object not kept wherever it was
// seen within Hold of each frame (so it stays covered between analysed
// frames, and when the detector misses it for a frame or two) and every
// named area, and encodes the result again.
//
// It is pure Go apart from running ffmpeg; the detector is passed in.
package redact

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Detector finds objects in one packed BGR frame of w x h.
type Detector func(bgr []byte, w, h int) ([]detect.Box, error)

// Options say what to hide and how.
type Options struct {
	Detector Detector          // nil: no objects, only Areas
	Kinds    map[tsv.Kind]bool // the kinds of object to hide
	Width    int               // width (or height, if taller) to analyse at (640)
	Every    time.Duration     // analyse a frame this often (100ms)
	Hold     time.Duration     // hide a box this long before and after it was seen (500ms)
	Pad      float32           // grow boxes by this fraction of their size on every side (0.15)

	// Areas are hidden whole in every frame: the zones in force at the
	// frame's time (Unix ns), as fractions of the picture.
	Areas func(ts int64) []zone.Zone

	// Objects found by an earlier Analyse of the same footage; nil: File
	// analyses it (if there is a Detector). Keep are the IDs of objects
	// to leave visible.
	Objects []Object
	Keep    map[int]bool

	// Progress, if set, is told how far each pass has got: stage is
	// "analysing" or "encoding", done of total frames.
	Progress func(stage string, done, total int)

	Encoder []string // ffmpeg output options (default: libx264, CRF 20, no B-frames)
	FPS     float64  // frame rate to give the encoder
}

func (o *Options) defaults() {
	if o.Width <= 0 {
		o.Width = 640
	}
	if o.Every <= 0 {
		o.Every = 100 * time.Millisecond
	}
	if o.Hold < 0 {
		o.Hold = 0
	}
	if o.FPS <= 0 {
		o.FPS = 30
	}
	if o.Encoder == nil {
		o.Encoder = X264(20, "veryfast")
	}
}

// X264 is the encoder options for libx264 at a quality (CRF: lower is
// better and bigger) and preset. B-frames are left out: the parts are
// joined as raw H.264, which has no timestamps to reorder them by.
func X264(crf int, preset string) []string {
	return []string{"-c:v", "libx264", "-preset", preset, "-crf", strconv.Itoa(crf), "-bf", "0", "-pix_fmt", "yuv420p"}
}

// Stats say what a File call did.
type Stats struct {
	Frames   int // frames written
	Analysed int // frames the detector looked at
	Hidden   int // frames with at least one object hidden
	Objects  int // detections of the kinds hidden, over all analysed frames
}

// Rect is a box in fractions of the picture.
type Rect struct{ X1, Y1, X2, Y2 float32 }

// Object is one thing the detector followed through the footage.
type Object struct {
	ID   int // from 1, in order of first sighting
	Kind tsv.Kind
	Best float32 // its best detection score
	Seen []Seen  // in time order
}

// Seen is where an object was (its box grown by Pad) in one analysed frame.
type Seen struct {
	TS  int64
	Box Rect
}

// At is where the object is to be hidden at ts: every box seen within hold
// of it; between two sightings further apart than that, both of them (the
// detector missed it for a while, and it was somewhere between); nothing
// before its first sighting or after its last, beyond hold.
func (ob Object) At(ts int64, hold time.Duration) []Rect {
	n := len(ob.Seen)
	if n == 0 || ts < ob.Seen[0].TS-int64(hold) || ts > ob.Seen[n-1].TS+int64(hold) {
		return nil
	}
	lo := sort.Search(n, func(i int) bool { return ob.Seen[i].TS >= ts-int64(hold) })
	var out []Rect
	for i := lo; i < n && ob.Seen[i].TS <= ts+int64(hold); i++ {
		out = append(out, ob.Seen[i].Box)
	}
	if len(out) == 0 && lo > 0 && lo < n { // in a gap between sightings
		out = append(out, ob.Seen[lo-1].Box, ob.Seen[lo].Box)
	}
	return out
}

// File redacts the raw H.264 in (Annex B, one access unit per entry of
// stamps, as tsv.Store.ExportRange writes it) into out, also raw H.264.
// stamps are the frames' times (Unix ns), in order.
func File(in, out string, stamps []int64, o Options) (Stats, error) {
	o.defaults()
	var st Stats
	if len(stamps) == 0 {
		return st, errors.New("redact: no frames")
	}
	nw, nh, err := probe(in)
	if err != nil {
		return st, err
	}
	if o.Objects == nil && o.Detector != nil && len(o.Kinds) > 0 {
		if o.Objects, err = analyse(in, nw, nh, stamps, &o, &st); err != nil {
			return st, err
		}
	}
	return st, rewrite(in, out, nw, nh, stamps, &o, &st)
}

// Analyse finds and follows the objects of o.Kinds in the raw H.264 in,
// for File (as Options.Objects) or for showing what File would hide.
func Analyse(in string, stamps []int64, o Options) ([]Object, Stats, error) {
	o.defaults()
	var st Stats
	if len(stamps) == 0 {
		return nil, st, errors.New("redact: no frames")
	}
	if o.Detector == nil {
		return nil, st, errors.New("redact: no detector")
	}
	nw, nh, err := probe(in)
	if err != nil {
		return nil, st, err
	}
	objs, err := analyse(in, nw, nh, stamps, &o, &st)
	return objs, st, err
}

// trackParams follow objects loosely: hiding one twice is harmless, and
// every track is kept, however brief or unsure, so nothing is shown that
// the detector even half saw.
func trackParams() detect.Params {
	p := detect.DefaultParams()
	p.MatchIoU = 0.1
	p.MaxGap = 2 * time.Second
	return p
}

var sizeRE = regexp.MustCompile(`(\d+)x(\d+)`)

func probe(in string) (int, int, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-f", "h264", "-i", in,
		"-select_streams", "v", "-show_entries", "stream=width,height", "-of", "csv=s=x:p=0").Output()
	if err != nil {
		return 0, 0, fmt.Errorf("ffprobe: %w", err)
	}
	m := sizeRE.FindStringSubmatch(string(out))
	if m == nil {
		return 0, 0, fmt.Errorf("ffprobe: no size in %q", out)
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	return w, h, nil
}

// analyseSize is the picture scaled to fit width inside o.Width, aspect
// kept, even.
func analyseSize(nw, nh, width int) (int, int) {
	even := func(v float64) int { return max(2, int(v/2)*2) }
	if nw >= nh {
		return width, even(float64(width) * float64(nh) / float64(nw))
	}
	return even(float64(width) * float64(nw) / float64(nh)), width
}

// decoder runs ffmpeg on in, giving raw frames of the given pixel format
// and size, one per frame stored.
func decoder(in, vf, pixFmt string) (*exec.Cmd, io.ReadCloser, *bytes.Buffer, error) {
	args := []string{"-hide_banner", "-v", "error", "-f", "h264", "-i", in, "-fps_mode", "passthrough"}
	if vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args, "-pix_fmt", pixFmt, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command("ffmpeg", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	return cmd, stdout, &stderr, nil
}

func analyse(in string, nw, nh int, stamps []int64, o *Options, st *Stats) ([]Object, error) {
	w, h := analyseSize(nw, nh, o.Width)
	cmd, stdout, stderr, err := decoder(in, fmt.Sprintf("scale=%d:%d", w, h), "bgr24")
	if err != nil {
		return nil, err
	}
	frame := make([]byte, w*h*3)
	br := bufio.NewReaderSize(stdout, len(frame))
	tr := detect.NewTracker(trackParams())
	var next int64
	first := true
	for i := 0; ; i++ {
		if _, err := io.ReadFull(br, frame); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			cmd.Process.Kill()
			cmd.Wait()
			return nil, err
		}
		if o.Progress != nil {
			o.Progress("analysing", i+1, len(stamps))
		}
		ts := stampAt(stamps, i)
		if !first && ts < next {
			continue
		}
		first = false
		next = ts + int64(o.Every)
		boxes, err := o.Detector(frame, w, h)
		if err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return nil, err
		}
		st.Analysed++
		keep := boxes[:0]
		for _, b := range boxes {
			if o.Kinds[detect.KindOf(b.Class)] {
				keep = append(keep, b)
			}
		}
		st.Objects += len(keep)
		tr.Update(ts, keep)
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("ffmpeg (analysing): %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	tracks := tr.Finish()
	sort.SliceStable(tracks, func(i, j int) bool {
		a, b := tracks[i], tracks[j]
		if a.First != b.First {
			return a.First < b.First
		}
		return a.Sightings()[0].Box.X1 < b.Sightings()[0].Box.X1
	})
	objs := make([]Object, 0, len(tracks))
	for i, t := range tracks {
		ob := Object{ID: i + 1, Kind: t.Kind, Best: t.Best}
		for _, s := range t.Sightings() {
			ob.Seen = append(ob.Seen, Seen{s.TS, pad(Rect{s.Box.X1, s.Box.Y1, s.Box.X2, s.Box.Y2}, o.Pad)})
		}
		objs = append(objs, ob)
	}
	return objs, nil
}

// stampAt is frame i's time; past the end of stamps (the decoder should
// never give more frames than were stored, but if it does) it carries on
// at the last interval.
func stampAt(stamps []int64, i int) int64 {
	if i < len(stamps) {
		return stamps[i]
	}
	n := len(stamps)
	step := int64(time.Second / 30)
	if n > 1 {
		step = (stamps[n-1] - stamps[0]) / int64(n-1)
	}
	return stamps[n-1] + int64(i-n+1)*step
}

func pad(r Rect, p float32) Rect {
	dx, dy := (r.X2-r.X1)*p, (r.Y2-r.Y1)*p
	return Rect{clamp(r.X1 - dx), clamp(r.Y1 - dy), clamp(r.X2 + dx), clamp(r.Y2 + dy)}
}

func clamp(v float32) float32 { return min(1, max(0, v)) }

func rewrite(in, out string, nw, nh int, stamps []int64, o *Options, st *Stats) error {
	dec, stdout, decErr, err := decoder(in, "", "yuv420p")
	if err != nil {
		return err
	}
	args := []string{"-hide_banner", "-v", "error", "-y",
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "-s", fmt.Sprintf("%dx%d", nw, nh),
		"-framerate", strconv.FormatFloat(o.FPS, 'f', 3, 64), "-i", "pipe:0"}
	args = append(args, o.Encoder...)
	args = append(args, "-f", "h264", out)
	enc := exec.Command("ffmpeg", args...)
	stdin, err := enc.StdinPipe()
	if err != nil {
		dec.Process.Kill()
		dec.Wait()
		return err
	}
	var encErr bytes.Buffer
	enc.Stderr = &encErr
	if err := enc.Start(); err != nil {
		dec.Process.Kill()
		dec.Wait()
		return err
	}
	fail := func(err error) error {
		dec.Process.Kill()
		enc.Process.Kill()
		dec.Wait()
		enc.Wait()
		return err
	}

	f := NewFrame(nw, nh)
	br := bufio.NewReaderSize(stdout, len(f.Buf))
	bw := bufio.NewWriterSize(stdin, len(f.Buf))
	masks := maskCache{}
	for i := 0; ; i++ {
		if _, err := io.ReadFull(br, f.Buf); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return fail(err)
		}
		ts := stampAt(stamps, i)
		if o.Areas != nil {
			for _, b := range masks.blocks(o.Areas(ts), nw, nh) {
				f.Pixelate(b, areaBlock(nw, nh))
			}
		}
		hid := false
		for _, ob := range o.Objects {
			if o.Keep[ob.ID] {
				continue
			}
			for _, r := range ob.At(ts, o.Hold) {
				f.Pixelate(f.Pixels(r), objectBlock(f.Pixels(r)))
				hid = true
			}
		}
		if hid {
			st.Hidden++
		}
		if _, err := bw.Write(f.Buf); err != nil {
			return fail(fmt.Errorf("ffmpeg (encoding): %v: %s", err, bytes.TrimSpace(encErr.Bytes())))
		}
		st.Frames++
		if o.Progress != nil {
			o.Progress("encoding", st.Frames, len(stamps))
		}
	}
	if err := bw.Flush(); err != nil {
		return fail(fmt.Errorf("ffmpeg (encoding): %v: %s", err, bytes.TrimSpace(encErr.Bytes())))
	}
	stdin.Close()
	if err := dec.Wait(); err != nil {
		enc.Wait()
		return fmt.Errorf("ffmpeg (decoding): %v: %s", err, bytes.TrimSpace(decErr.Bytes()))
	}
	if err := enc.Wait(); err != nil {
		return fmt.Errorf("ffmpeg (encoding): %v: %s", err, bytes.TrimSpace(encErr.Bytes()))
	}
	if st.Frames == 0 {
		os.Remove(out)
		return errors.New("redact: ffmpeg decoded no frames")
	}
	return nil
}

// objectBlock is the pixel size used to hide an object: a quarter of the
// box's shorter side (a person's head comes out a block or two across),
// at least 16 pixels.
func objectBlock(r Px) int {
	return max(16, min(r.X2-r.X1, r.Y2-r.Y1)/4)
}

// areaBlock is the pixel size used to hide areas: 1/40 of the picture's
// width, at least 16 pixels (64 on a 2560-wide camera).
func areaBlock(w, h int) int {
	return max(16, w/40)
}

// maskCache keeps the blocks covering the last set of zones asked for:
// zone sets change only when the camera is moved, so this is computed
// once or twice per export.
type maskCache struct {
	key    *zone.Zone
	n      int
	cached []Px
}

func (c *maskCache) blocks(zs []zone.Zone, w, h int) []Px {
	if len(zs) == 0 {
		return nil
	}
	if c.key == &zs[0] && c.n == len(zs) {
		return c.cached
	}
	c.key, c.n, c.cached = &zs[0], len(zs), AreaBlocks(zs, w, h, areaBlock(w, h))
	return c.cached
}

// AreaBlocks is the blocks of a w x h picture (block pixels square) that
// any of the zones touch: a block is in if its centre or any corner is
// inside a zone, or a zone corner is inside it, so the edge of an area is
// covered rather than cut through.
func AreaBlocks(zs []zone.Zone, w, h, block int) []Px {
	var out []Px
	for y := 0; y < h; y += block {
		for x := 0; x < w; x += block {
			b := Px{x, y, min(w, x+block), min(h, y+block)}
			if touches(zs, b, w, h) {
				out = append(out, b)
			}
		}
	}
	return out
}

func touches(zs []zone.Zone, b Px, w, h int) bool {
	fx := func(x int) float32 { return float32(x) / float32(w) }
	fy := func(y int) float32 { return float32(y) / float32(h) }
	pts := [][2]float32{
		{fx((b.X1 + b.X2) / 2), fy((b.Y1 + b.Y2) / 2)},
		{fx(b.X1), fy(b.Y1)}, {fx(b.X2), fy(b.Y1)}, {fx(b.X1), fy(b.Y2)}, {fx(b.X2), fy(b.Y2)},
	}
	for _, z := range zs {
		for _, p := range pts {
			if z.Contains(p[0], p[1]) {
				return true
			}
		}
		for _, p := range z.Poly {
			if p[0] >= fx(b.X1) && p[0] <= fx(b.X2) && p[1] >= fy(b.Y1) && p[1] <= fy(b.Y2) {
				return true
			}
		}
	}
	return false
}
