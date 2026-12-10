package night

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Movement in a night-only zone is how much its picture changes from one
// keyframe to the next (about 2 s apart): the mean absolute difference of
// its pixels, grey levels out of 255, in a 160×120 copy of the frame. On
// cam1 at night, Christmas lights that fade and twinkle are never under 6
// and their reflection on the road never under 1.3; with the lights off
// both are 0.3 to 0.5, the picture's own noise.
const (
	Moving = 1.0 // and above: something moves in the zone
	Settle = 3   // samples in a row that a zone must agree on to change state
)

// ZoneLog is when nothing moved in one night-only zone, at night. A zone
// starts each night as moving (in force), stands down after Settle samples
// in a row with nothing moving, and comes back after Settle with something
// moving: a car going by, or a minute in which fading lights happen to
// hold still, changes nothing. A change is dated from the first of those
// samples. Times are Unix ms.
type ZoneLog struct {
	Still   [][2]int64 `json:"still"`             // oldest first; while Quiet, the last ends at Watched
	Quiet   bool       `json:"quiet,omitempty"`   // the state at Watched
	Run     int        `json:"run,omitempty"`     // samples in a row so far that disagree with it
	RunFrom int64      `json:"runFrom,omitempty"` // the first of them
}

// Applies reports whether a night-only zone was in force at ts (ns): the
// camera in night vision, and something moving in the zone.
func (l Log) Applies(name string, ts int64) bool {
	return l.At(ts) && !l.Still(name, ts)
}

// Still reports whether nothing was moving in the night-only zone called
// name at ts (ns). After the log's end it is the last state seen.
func (l Log) Still(name string, ts int64) bool {
	z, ok := l.Zones[strings.ToLower(name)]
	if !ok {
		return false
	}
	ms := ts / 1e6
	if ms > l.Watched {
		return z.Quiet
	}
	for _, s := range z.Still {
		if ms >= s[0] && ms <= s[1] {
			return true
		}
	}
	return false
}

// StillBetween is, by zone (lower case), the spans with nothing moving that
// overlap [from, to] (ms), clipped to it.
func (l Log) StillBetween(from, to int64) map[string][][2]int64 {
	out := map[string][][2]int64{}
	for name, z := range l.Zones {
		for _, s := range z.Still {
			if s[1] >= from && s[0] <= to {
				out[name] = append(out[name], [2]int64{max(s[0], from), min(s[1], to)})
			}
		}
	}
	return out
}

// A ZoneSampler says, for each night-only zone in force at ts (ns), by
// lower-case name, whether something moved in it; ok false where there is
// no footage.
type ZoneSampler func(ctx context.Context, ts int64) (moving map[string]bool, ok bool, err error)

// Watch looks at the night-only zones from where it left off (or the log's
// start) up to where night vision is known (Checked), a sample every step,
// at night only. progress, if not nil, is called now and then with the log
// so far (to save it).
func (l *Log) Watch(ctx context.Context, sample ZoneSampler, step time.Duration, progress func(Log)) error {
	if l.Zones == nil {
		l.Zones = map[string]ZoneLog{}
	}
	if l.Watched < l.From {
		l.Watched = l.From
	}
	to := l.Checked * 1e6
	n := 0
	for t := l.Watched*1e6 + int64(step); t <= to; t += int64(step) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !l.At(t) {
			l.dawn()
			l.Watched = t / 1e6
			// On to the next night.
			next := int64(-1)
			for _, s := range l.Spans {
				if s[0]*1e6 > t {
					next = s[0] * 1e6
					break
				}
			}
			if next < 0 || next > to {
				l.Watched = l.Checked
				return nil
			}
			t = next - int64(step)
			continue
		}
		moving, ok, err := sample(ctx, t)
		if err == nil {
			err = ctx.Err() // cut off: not a gap in the footage
		}
		if err != nil {
			return err
		}
		ms := t / 1e6
		if !ok {
			moving = nil // a gap in the footage: each state carries on
			for name, z := range l.Zones {
				if z.Quiet && len(z.Still) > 0 {
					z.Still[len(z.Still)-1][1] = ms
					l.Zones[name] = z
				}
			}
		}
		for name, mv := range moving {
			l.observe(name, ms, mv)
		}
		l.Watched = ms
		if n++; progress != nil && n%50 == 0 {
			progress(*l)
		}
	}
	return nil
}

// observe takes one sample of a zone at ms.
func (l *Log) observe(name string, ms int64, moving bool) {
	z := l.Zones[name]
	switch {
	case moving != z.Quiet: // agrees with its state
		z.Run, z.RunFrom = 0, 0
		if z.Quiet && len(z.Still) > 0 {
			z.Still[len(z.Still)-1][1] = ms
		}
	default:
		if z.Run == 0 {
			z.RunFrom = ms
		}
		if z.Run++; z.Run >= Settle {
			if !moving {
				z.Still = append(z.Still, [2]int64{z.RunFrom, ms})
			} // else the still span ends at the last quiet sample, as it does
			z.Quiet, z.Run, z.RunFrom = !moving, 0, 0
		}
	}
	l.Zones[name] = z
}

// dawn ends the night for every zone: each starts the next one in force.
func (l *Log) dawn() {
	for name, z := range l.Zones {
		if z.Quiet || z.Run > 0 {
			z.Quiet, z.Run, z.RunFrom = false, 0, 0
			l.Zones[name] = z
		}
	}
}

const mw, mh = 160, 120 // size of the copy movement is measured on

// Movement is how much the part of the frames inside z changes from one to
// the next: the mean absolute difference of its pixels, averaged over the
// pairs. frames are mw×mh grey. -1 if it cannot tell (under two frames, or
// a zone too small to cover a pixel).
func Movement(frames [][]byte, z zone.Zone) float64 {
	var px []int
	for y := 0; y < mh; y++ {
		for x := 0; x < mw; x++ {
			if z.Contains((float32(x)+.5)/mw, (float32(y)+.5)/mh) {
				px = append(px, y*mw+x)
			}
		}
	}
	if len(frames) < 2 || len(px) == 0 {
		return -1
	}
	var sum float64
	for i := 1; i < len(frames); i++ {
		a, b := frames[i-1], frames[i]
		d := 0
		for _, k := range px {
			if a[k] > b[k] {
				d += int(a[k] - b[k])
			} else {
				d += int(b[k] - a[k])
			}
		}
		sum += float64(d) / float64(len(px))
	}
	return sum / float64(len(frames)-1)
}

// FootageZoneSampler samples a camera's recording for movement in its
// night-only zones, as drawn at the time: the keyframes of the 6 s up to
// ts, decoded with ffmpeg. A zone it cannot tell about counts as moving.
func FootageZoneSampler(s tsv.Store, camera string) ZoneSampler {
	return func(ctx context.Context, ts int64) (map[string]bool, bool, error) {
		h, err := zone.LoadHistory(s, camera)
		if err != nil {
			return nil, false, err
		}
		var zs []zone.Zone
		for _, z := range h.At(ts) {
			if z.Night {
				zs = append(zs, z)
			}
		}
		if len(zs) == 0 {
			return nil, true, nil
		}
		pos, err := s.At(camera, ts)
		if err != nil {
			return nil, false, nil
		}
		f, err := tsv.Open(pos.File)
		if err != nil {
			return nil, false, nil
		}
		extra := f.Header.Extradata
		f.Close()
		var au []byte
		var keys int
		var last int64
		if _, err := s.Frames(camera, ts-int64(6*time.Second), ts, func(r tsv.Record) error {
			if r.Key() {
				au = append(append(au, extra...), r.Payload...)
				keys, last = keys+1, r.TS
			}
			return nil
		}); err != nil || keys < 2 || last < ts-int64(10*time.Second) {
			return nil, false, nil
		}
		frames, err := decodeGrey(ctx, au)
		if err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return nil, false, err
			}
			return nil, false, nil // bad frames: as if none
		}
		if len(frames) < 2 {
			return nil, false, nil
		}
		out := map[string]bool{}
		for _, z := range zs {
			m := Movement(frames, z)
			out[strings.ToLower(z.Name)] = m < 0 || m >= Moving
		}
		return out, true, nil
	}
}

// decodeGrey turns Annex-B keyframes into mw×mh grey pictures.
func decodeGrey(ctx context.Context, annexB []byte) ([][]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nice", "-n", "15", "ffmpeg", "-v", "error", "-threads", "1",
		"-f", "h264", "-i", "pipe:0",
		"-vf", fmt.Sprintf("scale=%d:%d,format=gray", mw, mh), "-f", "rawvideo", "pipe:1")
	cmd.Stdin = bytes.NewReader(annexB)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var frames [][]byte
	for len(out) >= mw*mh {
		frames = append(frames, out[:mw*mh])
		out = out[mw*mh:]
	}
	return frames, nil
}
