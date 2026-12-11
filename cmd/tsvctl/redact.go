package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/detect/yolox"
	"git.catkin.dev/tauraamui/tsv/redact"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// redactFlags are export's options for hiding people and areas.
type redactFlags struct {
	kinds   string
	zones   string
	every   time.Duration
	hold    time.Duration
	conf    float64
	pad     float64
	crf     int
	preset  string
	model   string
	lib     string
	threads int
}

func (r *redactFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&r.kinds, "redact", "", "pixelate these kinds of object wherever the detector finds them: person, vehicle, animal (comma-separated); re-encodes")
	fs.StringVar(&r.zones, "redact-zone", "", "pixelate these zones (as drawn in tsvctl serve's page) in every frame, comma-separated; re-encodes")
	fs.DurationVar(&r.every, "redact-every", 100*time.Millisecond, "with -redact, look for objects this often")
	fs.DurationVar(&r.hold, "redact-hold", 500*time.Millisecond, "with -redact, hide each box this long before and after it was seen")
	fs.Float64Var(&r.conf, "redact-conf", redactConf, "with -redact, detection threshold (low: hide too much rather than too little)")
	fs.Float64Var(&r.pad, "redact-pad", 0.15, "with -redact, grow each box by this fraction of its size on every side")
	fs.IntVar(&r.crf, "crf", 20, "when re-encoding: x264 quality (lower is better and bigger)")
	fs.StringVar(&r.preset, "preset", "veryfast", "when re-encoding: x264 preset")
	fs.StringVar(&r.model, "model", defaultModel(), "with -redact, YOLOX ONNX model")
	fs.StringVar(&r.lib, "ort", "/usr/lib/libonnxruntime.so", "with -redact, ONNX Runtime shared library")
	fs.IntVar(&r.threads, "threads", 4, "with -redact, CPU threads for detection")
}

// redactConf is the detection threshold for hiding: low, to hide too much
// rather than too little.
const redactConf = 0.2

func defaultModel() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/tsvdetect/yolox_s.onnx")
}

func (r *redactFlags) on() bool { return r.kinds != "" || r.zones != "" }

// redactor redacts one reel's raw H.264 at a time.
type redactor struct {
	opts  redact.Options
	model *yolox.Model
	hist  zone.History
	names []string
	total redact.Stats
}

func (r *redactFlags) open(store tsv.Store, camera string) (*redactor, error) {
	rd := &redactor{opts: redact.Options{Every: r.every, Hold: r.hold, Pad: float32(r.pad),
		Encoder: redact.X264(r.crf, r.preset)}}
	if r.kinds != "" {
		rd.opts.Kinds = map[tsv.Kind]bool{}
		for _, s := range strings.Split(r.kinds, ",") {
			k, err := tsv.ParseKind(strings.TrimSpace(s))
			if err != nil {
				return nil, err
			}
			if k != tsv.KindPerson && k != tsv.KindVehicle && k != tsv.KindAnimal {
				return nil, fmt.Errorf("-redact: the detector finds person, vehicle and animal, not %s", k)
			}
			rd.opts.Kinds[k] = true
		}
		if err := clip.Init(r.lib); err != nil {
			return nil, err
		}
		m, err := yolox.Load(r.model, r.threads)
		if err != nil {
			return nil, fmt.Errorf("-redact needs the detector's model: %w", err)
		}
		rd.model = m
		rd.opts.Width = m.Size
		conf := float32(r.conf)
		rd.opts.Detector = func(bgr []byte, w, h int) ([]detect.Box, error) { return m.Detect(bgr, w, h, conf) }
	}
	if r.zones != "" {
		h, err := zone.LoadHistory(store, camera)
		if err != nil {
			return nil, err
		}
		for _, n := range strings.Split(r.zones, ",") {
			n = strings.TrimSpace(n)
			found := false
			for _, s := range h {
				if _, ok := zone.Find(s.Zones, n); ok {
					found = true
				}
			}
			if !found {
				rd.close()
				return nil, fmt.Errorf("-redact-zone: %s has no zone called %q", camera, n)
			}
			rd.names = append(rd.names, n)
		}
		rd.hist = h
		rd.opts.Areas = rd.areas
	}
	return rd, nil
}

// areas is the named zones in force at ts. A name missing from the set in
// force then (drawn only after the camera moved) is left out of that
// stretch rather than failing the export; the summary warns about it.
func (rd *redactor) areas(ts int64) []zone.Zone {
	set := rd.hist.At(ts)
	out := make([]zone.Zone, 0, len(rd.names))
	for _, n := range rd.names {
		if z, ok := zone.Find(set, n); ok {
			out = append(out, z)
		}
	}
	return out
}

// reel redacts the raw H.264 at path in place.
func (rd *redactor) reel(path string, stamps []int64, fps float64) (redact.Stats, error) {
	o := rd.opts
	o.FPS = fps
	out := path + ".redacted"
	st, err := redact.File(path, out, stamps, o)
	if err != nil {
		os.Remove(out)
		return st, err
	}
	rd.total.Frames += st.Frames
	rd.total.Analysed += st.Analysed
	rd.total.Hidden += st.Hidden
	rd.total.Objects += st.Objects
	return st, os.Rename(out, path)
}

// missing names the zones that some of [from, to] has no zone for.
func (rd *redactor) missing(reels []tsv.Reel) []string {
	var out []string
	for _, n := range rd.names {
		for _, r := range reels {
			_, a := rd.hist.Find(r.From, n)
			_, b := rd.hist.Find(r.To, n)
			if !a || !b {
				out = append(out, n)
				break
			}
		}
	}
	return out
}

func (rd *redactor) summary(reels []tsv.Reel) string {
	var parts []string
	if rd.opts.Detector != nil {
		var kinds []string
		for _, k := range []tsv.Kind{tsv.KindPerson, tsv.KindVehicle, tsv.KindAnimal} {
			if rd.opts.Kinds[k] {
				kinds = append(kinds, k.String())
			}
		}
		parts = append(parts, fmt.Sprintf("%s hidden in %d of %d frames (%d frames analysed)",
			strings.Join(kinds, ", "), rd.total.Hidden, rd.total.Frames, rd.total.Analysed))
	}
	if len(rd.names) > 0 {
		parts = append(parts, "zones hidden: "+strings.Join(rd.names, ", "))
	}
	s := "redacted: " + strings.Join(parts, "; ")
	if m := rd.missing(reels); len(m) > 0 {
		s += fmt.Sprintf("\nwarning: zone(s) %s not drawn for all of the footage (the camera moved); those stretches are not hidden", strings.Join(m, ", "))
	}
	return s
}

func (rd *redactor) close() {
	if rd != nil && rd.model != nil {
		rd.model.Close()
	}
}
