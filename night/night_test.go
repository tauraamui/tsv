package night

import (
	"context"
	"testing"
	"time"
)

const minute = int64(time.Minute)

// A day with dusk at 16:20:37 and dawn at 07:41:05 next day, keyframes every
// 2 s, and no footage from 02:00 to 03:00.
func fake(t0 int64) (Sampler, int64, int64) {
	dusk := t0 + 16*60*minute + 20*minute + 37e9
	dawn := t0 + 24*60*minute + 7*60*minute + 41*minute + 5e9
	gapFrom, gapTo := t0+26*60*minute, t0+27*60*minute
	return func(_ context.Context, ts int64) (bool, int64, bool, error) {
		if ts < t0 {
			return false, 0, false, nil
		}
		if ts >= gapFrom && ts < gapTo {
			return dusk < gapFrom, gapFrom - 1e9, true, nil // the last keyframe before the gap
		}
		key := ts - (ts-t0)%int64(2*time.Second)
		return key >= dusk && key < dawn, key, true, nil
	}, dusk, dawn
}

func TestExtend(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).UnixNano()
	s, dusk, dawn := fake(t0)
	var l Log
	// Backfill to 20:00 in 10 minute steps, then on in 1 minute steps (live).
	if err := l.Extend(context.Background(), s, t0, t0+20*60*minute, 10*time.Minute, 30*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	if !l.Night || len(l.Spans) != 1 {
		t.Fatalf("at 20:00: %+v", l)
	}
	if d := l.Spans[0][0]*1e6 - dusk; d < 0 || d > int64(30*time.Second) {
		t.Errorf("dusk found %v off", time.Duration(d))
	}
	if err := l.Extend(context.Background(), s, 0, t0+36*60*minute, time.Minute, 30*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	if l.Night || len(l.Spans) != 1 {
		t.Fatalf("next day: %+v", l)
	}
	if d := l.Spans[0][1]*1e6 - dawn; d > 0 || d < -int64(31*time.Second) {
		t.Errorf("dawn found %v off", time.Duration(d))
	}
	for _, c := range []struct {
		at    int64
		night bool
	}{
		{t0 + 12*60*minute, false},
		{dusk + int64(time.Minute), true},
		{t0 + 26*60*minute + 30*minute, true}, // in the gap: still night
		{dawn - int64(time.Minute), true},
		{dawn + int64(time.Minute), false},
		{t0 + 40*60*minute, false}, // after the log: its last state
		{t0 - minute, false},       // before it
	} {
		if got := l.At(c.at); got != c.night {
			t.Errorf("At %v: %v", time.Duration(c.at-t0), got)
		}
	}
	if b := l.Between(t0/1e6+20*60*60e3, t0/1e6+30*60*60e3); len(b) != 1 || b[0][0] != t0/1e6+20*60*60e3 {
		t.Errorf("Between: %v", b)
	}
}

func TestSpread(t *testing.T) {
	grey := make([]byte, 100)
	for i := range grey {
		grey[i] = 129
	}
	colour := make([]byte, 100)
	for i := range colour {
		colour[i] = byte(110 + i%40)
	}
	if Spread(grey, grey) >= Threshold || Spread(colour, grey) < Threshold {
		t.Errorf("spread grey %v colour %v", Spread(grey, grey), Spread(colour, grey))
	}
}
