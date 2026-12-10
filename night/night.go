// Package night keeps, per camera, when its picture was in night vision:
// the black-and-white infrared picture a camera switches to in the dark.
// Things that only matter in the dark (an ignore zone over Christmas lights
// in a window) apply only then.
//
// The camera does not say when it switches (cam1's API reports its
// day/night setting, Auto, never its state), so it is read from the footage:
// in night vision the picture has no colour at all. On cam1 the spread of
// the colour planes over a small copy of a keyframe is never above 0.5 at
// night and never below 6 by day.
//
// A night-only zone applies only while something keeps moving in it, too:
// the lights it covers go off at bedtime, and from then on the zone is as
// if it were not there. That is read from the footage as well (see Watch).
//
// The log is <root>/<camera>/night.json. tsvd writes it (see Extend), back
// over the footage kept and then as it records; everything else reads it.
package night

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

// Log is when a camera was in night vision. Times are Unix ms.
type Log struct {
	From    int64      `json:"from"`    // looked at from here
	Checked int64      `json:"checked"` // and up to here
	Night   bool       `json:"night"`   // the state at Checked
	Spans   [][2]int64 `json:"spans"`   // night, oldest first; while Night, the last ends at Checked

	// Whether anything moves in the night-only zones, at night (see Watch).
	Watched int64              `json:"watched,omitempty"` // looked at up to here
	Zones   map[string]ZoneLog `json:"zones,omitempty"`   // by zone name, lower case
}

// Path is the camera's night log.
func Path(s tsv.Store, camera string) string {
	return filepath.Join(s.Root, camera, "night.json")
}

// Load reads the camera's night log; empty (never night) if it has none.
func Load(s tsv.Store, camera string) (Log, error) {
	var l Log
	b, err := os.ReadFile(Path(s, camera))
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return Log{}, fmt.Errorf("%s: %w", Path(s, camera), err)
	}
	return l, nil
}

// Save writes the log, beside the old one and renamed over it.
func Save(s tsv.Store, camera string, l Log) error {
	if l.Spans == nil {
		l.Spans = [][2]int64{}
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	path := Path(s, camera)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// At reports whether the camera was in night vision at ts (Unix ns). After
// the log's end it is the last state seen; before its start, day.
func (l Log) At(ts int64) bool {
	ms := ts / 1e6
	if ms > l.Checked {
		return l.Night
	}
	for _, s := range l.Spans {
		if ms >= s[0] && ms <= s[1] {
			return true
		}
	}
	return false
}

// Between is the night spans that overlap [from, to] (ms), clipped to it;
// a night still going on runs to the end of the log.
func (l Log) Between(from, to int64) [][2]int64 {
	out := [][2]int64{}
	for _, s := range l.Spans {
		if s[1] >= from && s[0] <= to {
			out = append(out, [2]int64{max(s[0], from), min(s[1], to)})
		}
	}
	return out
}

// set records the state at ms, which is after Checked.
func (l *Log) set(ms int64, night bool) {
	switch {
	case night && l.Night && len(l.Spans) > 0:
		l.Spans[len(l.Spans)-1][1] = ms
	case night:
		l.Spans = append(l.Spans, [2]int64{ms, ms})
	}
	l.Checked, l.Night = ms, night
}

// A Sampler says whether the picture was in night vision at ts (ns), and
// the time of the frame it looked at; ok false where there is no footage.
type Sampler func(ctx context.Context, ts int64) (night bool, frame int64, ok bool, err error)

// Extend looks at the footage from where the log ends (or from, for a new
// log) up to to (ns), a frame every step; where the state changes, it
// narrows the moment down to within precision. Stretches with no footage
// keep the state they started with. progress, if not nil, is called now
// and then with the log so far (to save it).
func (l *Log) Extend(ctx context.Context, sample Sampler, from, to int64, step, precision time.Duration, progress func(Log)) error {
	at := l.Checked * 1e6
	if l.From == 0 || at == 0 {
		*l = Log{From: from / 1e6, Checked: from / 1e6}
		at = from
	}
	n := 0
	for t := at + int64(step); t <= to; t += int64(step) {
		if err := ctx.Err(); err != nil {
			return err
		}
		night, frame, ok, err := sample(ctx, t)
		if err != nil {
			return err
		}
		if !ok || frame < t-2*int64(step) {
			l.Checked = t / 1e6 // a gap in the footage: the state carries on
			if l.Night && len(l.Spans) > 0 {
				l.Spans[len(l.Spans)-1][1] = l.Checked
			}
			continue
		}
		if night != l.Night {
			// Narrow it down: the switch is after lo and at or before hi.
			lo, hi := l.Checked*1e6, t
			for time.Duration(hi-lo) > precision {
				mid := lo + (hi-lo)/2
				n2, f2, ok2, err := sample(ctx, mid)
				if err != nil {
					return err
				}
				if ok2 && f2 > lo && n2 == night {
					hi = f2
				} else {
					lo = mid
				}
			}
			if !night && l.Night && len(l.Spans) > 0 {
				l.Spans[len(l.Spans)-1][1] = lo / 1e6 // night until just before day
			}
			l.set(hi/1e6, night)
		}
		l.set(t/1e6, night)
		if n++; progress != nil && n%50 == 0 {
			progress(*l)
		}
	}
	return nil
}

// Spread is how far a picture is from black and white: the standard
// deviations of its two colour planes, added. Night vision is under
// Threshold.
func Spread(u, v []byte) float64 {
	return stddev(u) + stddev(v)
}

// Threshold splits night vision from colour (see the package comment).
const Threshold = 2.0

func stddev(p []byte) float64 {
	if len(p) == 0 {
		return 0
	}
	var sum, sq float64
	for _, b := range p {
		f := float64(b)
		sum += f
		sq += f * f
	}
	n := float64(len(p))
	m := sum / n
	return math.Sqrt(max(sq/n-m*m, 0))
}

const sw, sh = 64, 48 // size of the copy looked at

// FootageSampler samples a camera's recording: the keyframe at or before
// ts, decoded with ffmpeg.
func FootageSampler(s tsv.Store, camera string) Sampler {
	return func(ctx context.Context, ts int64) (bool, int64, bool, error) {
		pos, err := s.At(camera, ts)
		if err != nil {
			return false, 0, false, nil
		}
		f, err := tsv.Open(pos.File)
		if err != nil {
			return false, 0, false, nil
		}
		var frame []byte
		err = f.Records(pos.Offset, pos.KeyTS, func(rec tsv.Record) error {
			if rec.Key() && frame == nil {
				frame = rec.Payload
			}
			return nil
		})
		au := append(append([]byte(nil), f.Header.Extradata...), frame...)
		f.Close()
		if err != nil || frame == nil {
			return false, 0, false, nil
		}
		yuv, err := decode(ctx, au)
		if err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return false, 0, false, err
			}
			return false, 0, false, nil // a bad frame: as if none
		}
		return Spread(yuv[sw*sh:2*sw*sh], yuv[2*sw*sh:]) < Threshold, pos.KeyTS, true, nil
	}
}

// decode turns one Annex-B keyframe into a small planar YUV 4:4:4 picture.
func decode(ctx context.Context, annexB []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nice", "-n", "15", "ffmpeg", "-v", "error", "-threads", "1",
		"-f", "h264", "-i", "pipe:0", "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:%d,format=yuv444p", sw, sh), "-f", "rawvideo", "pipe:1")
	cmd.Stdin = bytes.NewReader(annexB)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(out) != 3*sw*sh {
		return nil, fmt.Errorf("night: ffmpeg gave %d bytes", len(out))
	}
	return out, nil
}
