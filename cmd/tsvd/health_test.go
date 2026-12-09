package main

import (
	"testing"
	"time"
)

func newDog() *watchdog {
	return &watchdog{MinGaps: 3, Window: 10, Need: 8, Grace: 5 * time.Minute,
		Cooldown: 30 * time.Minute, MaxCooldown: 6 * time.Hour, Healed: 2 * time.Hour}
}

// Minutes as the camera gave them on 8-9 December 2026.
var (
	day     = sample{frames: 1800, apiOK: 120}
	night   = sample{frames: 730, apiOK: 120} // night mode: 12 fps, steady
	stalled = sample{frames: 600, gaps: 16, apiOK: 120}
	noAPI   = sample{frames: 1800, apiFail: 120}
	down    = sample{frames: 0, apiFail: 60}
)

// run feeds the watchdog one sample a minute and returns the minutes (from
// 1) at which it rebooted.
func run(w *watchdog, t0 time.Time, ss ...sample) []int {
	var at []int
	for i, s := range ss {
		if do, _ := w.minute(t0.Add(time.Duration(i+1)*time.Minute), s); do {
			at = append(at, i+1)
		}
	}
	return at
}

func repeat(s sample, n int) []sample {
	out := make([]sample, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestWatchdogLeavesAWellCameraAlone(t *testing.T) {
	ss := append(repeat(day, 600), repeat(night, 900)...)
	if at := run(newDog(), time.Unix(0, 0), ss...); len(at) != 0 {
		t.Fatalf("rebooted a well camera at minutes %v", at)
	}
}

func TestWatchdogRebootsAStallingCamera(t *testing.T) {
	ss := append(repeat(night, 30), repeat(stalled, 20)...)
	at := run(newDog(), time.Unix(0, 0), ss...)
	if len(at) != 1 || at[0] != 38 {
		t.Fatalf("rebooted at %v, want once at minute 38 (8 sick minutes in)", at)
	}
}

func TestWatchdogToleratesAFewBadMinutes(t *testing.T) {
	var ss []sample
	for range 20 { // 7 sick minutes in every 10: not enough
		ss = append(ss, repeat(stalled, 7)...)
		ss = append(ss, repeat(day, 3)...)
	}
	if at := run(newDog(), time.Unix(0, 0), ss...); len(at) != 0 {
		t.Fatalf("rebooted at %v", at)
	}
}

func TestWatchdogAPIAndOutage(t *testing.T) {
	for name, s := range map[string]sample{"api": noAPI, "down": down} {
		if at := run(newDog(), time.Unix(0, 0), repeat(s, 8)...); len(at) != 1 || at[0] != 8 {
			t.Errorf("%s: rebooted at %v, want minute 8", name, at)
		}
	}
}

// A camera that stays sick is rebooted again after 30 min, then 1 h, 2 h...
// and the backoff resets once it has been well for two hours.
func TestWatchdogBacksOff(t *testing.T) {
	w := newDog()
	at := run(w, time.Unix(0, 0), repeat(stalled, 8*60)...)
	want := []int{8, 38, 98, 218, 458}
	if len(at) != len(want) {
		t.Fatalf("rebooted at %v, want %v", at, want)
	}
	for i := range want {
		if at[i] != want[i] {
			t.Fatalf("rebooted at %v, want %v", at, want)
		}
	}
	t0 := time.Unix(0, 0).Add(8 * time.Hour)
	at = run(w, t0, append(repeat(day, 3*60), repeat(stalled, 60)...)...)
	if len(at) != 1 || at[0] != 3*60+8 {
		t.Fatalf("after healing: rebooted at %v, want once at %d", at, 3*60+8)
	}
}
