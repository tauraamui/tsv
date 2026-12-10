package night

import (
	"context"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv/zone"
)

func TestWatch(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).UnixNano()
	h := func(hh, mm int) int64 { return t0 + int64(hh)*60*minute + int64(mm)*minute }
	// Night 16:20 to 07:40 next day. The lights fade all evening (bar one
	// still minute at 19:00) and go off at 21:31; a car lights the zone up
	// at 22:10; footage is missing from 02:00 to 03:00. The next evening
	// they come on with the night.
	l := Log{From: h(0, 0) / 1e6, Checked: h(44, 0) / 1e6, Night: true,
		Spans: [][2]int64{{h(16, 20) / 1e6, h(31, 40) / 1e6}, {h(40, 20) / 1e6, h(44, 0) / 1e6}}}
	samples := 0
	s := func(_ context.Context, ts int64) (map[string]bool, bool, error) {
		samples++
		if ts >= h(26, 0) && ts < h(27, 0) {
			return nil, false, nil
		}
		on := (ts >= h(16, 20) && ts < h(21, 31) && ts != h(19, 0)) || ts >= h(40, 20) || ts == h(22, 10)
		return map[string]bool{"lights": on}, true, nil
	}
	if err := l.Watch(context.Background(), s, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if l.Watched != l.Checked {
		t.Errorf("watched to %v, not %v", l.Watched, l.Checked)
	}
	if nights := (31*60 + 40 - (16*60 + 20)) + (44*60 - (40*60 + 20)); samples > nights+5 {
		t.Errorf("%d samples: looked by day", samples)
	}
	z := l.Zones["lights"]
	if len(z.Still) != 1 || z.Still[0] != [2]int64{h(21, 31) / 1e6, h(31, 40) / 1e6} || z.Quiet {
		t.Fatalf("%+v", z)
	}
	for _, c := range []struct {
		hh, mm int
		on     bool
	}{
		{12, 0, false},  // day
		{17, 0, true},   // lights on
		{19, 0, true},   // one still minute
		{21, 30, true},  //
		{21, 31, false}, // off
		{22, 10, false}, // a car
		{26, 30, false}, // no footage
		{31, 0, false},
		{32, 0, false}, // day
		{40, 30, true}, // the next night
		{50, 0, true},  // after the log: last state
	} {
		if got := l.Applies("Lights", h(c.hh, c.mm)); got != c.on {
			t.Errorf("%02d:%02d: applies %v", c.hh%24, c.mm, got)
		}
	}
	if l.Applies("other", h(17, 0)) != true {
		t.Error("a zone never watched does not apply at night")
	}
	if got := l.StillBetween(h(21, 0)/1e6, h(22, 0)/1e6)["lights"]; len(got) != 1 || got[0][0] != h(21, 31)/1e6 || got[0][1] != h(22, 0)/1e6 {
		t.Errorf("StillBetween: %v", got)
	}

	// Live: a minute at a time carries on where it left off.
	l.Checked += 2 * minute / 1e6
	l.Spans[1][1] = l.Checked
	samples = 0
	if err := l.Watch(context.Background(), s, time.Minute, nil); err != nil || samples != 2 {
		t.Errorf("live: %d samples, %v", samples, err)
	}
}

func TestMovement(t *testing.T) {
	z := zone.Zone{Name: "lights", Poly: []zone.Point{{0, 0}, {0.5, 0}, {0.5, 0.5}, {0, 0.5}}}
	a, b := make([]byte, mw*mh), make([]byte, mw*mh)
	for i := range b {
		b[i] = 10
	}
	if m := Movement([][]byte{a, a, a}, z); m != 0 {
		t.Errorf("still: %v", m)
	}
	if m := Movement([][]byte{a, b, b}, z); m != 5 {
		t.Errorf("one change in two pairs: %v", m)
	}
	// Only the zone's pixels count.
	c := make([]byte, mw*mh)
	c[mh/2*mw+mw-1] = 255
	if m := Movement([][]byte{a, c}, z); m != 0 {
		t.Errorf("outside the zone: %v", m)
	}
	if Movement([][]byte{a}, z) != -1 {
		t.Error("one frame")
	}
}
