package main

import (
	"testing"

	"git.catkin.dev/tauraamui/tsv/reolink"
	"git.catkin.dev/tauraamui/tsv/zone"
)

func area(s string) reolink.MotionArea {
	a := reolink.MotionArea{Cols: 4, Rows: 2, Cells: make([]bool, len(s))}
	for i := range s {
		a.Cells[i] = s[i] == '1'
	}
	return a
}

func mask(s string) []bool { return area(s).Cells }

// The camera's grid is 4 × 2 here; an ignore zone covers the top right.
func TestPlanArea(t *testing.T) {
	lights := mask("00110000")
	step := func(st *areaState, cur reolink.MotionArea, m []bool) (string, *areaState) {
		want, base := planArea(st, cur, m)
		return want.String(), &areaState{Cols: 4, Rows: 2, Base: gridString(base), Wrote: want.String()}
	}

	// First sync: what the camera watches is the base; the zone is masked.
	got, st := step(nil, area("11111111"), lights)
	if got != "11001111" || st.Base != "11111111" {
		t.Fatalf("first: %s, base %s", got, st.Base)
	}
	// Nothing changed: the same again.
	if got, _ := step(st, area(got), lights); got != "11001111" {
		t.Errorf("steady: %s", got)
	}
	// Someone turns off the bottom left in the camera's app: kept, and the
	// mask stays.
	got, st = step(st, area("11000111"), lights)
	if got != "11000111" || st.Base != "11110111" {
		t.Errorf("changed on the camera: %s, base %s", got, st.Base)
	}
	// The ignore zone is removed: its cells come back, the app's change stays.
	got, st = step(st, area(got), mask("00000000"))
	if got != "11110111" {
		t.Errorf("zone removed: %s", got)
	}
	// The camera is reset to watch everything while a zone is set: masked
	// again, and the reset taken as the base.
	_, st = step(st, area(got), lights)
	got, st = step(st, area("11111111"), lights)
	if got != "11001111" || st.Base != "11111111" {
		t.Errorf("after a reset: %s, base %s", got, st.Base)
	}
}

func TestIgnoreMask(t *testing.T) {
	win := zone.Zone{Name: "lights", Ignore: true, Poly: []zone.Point{{0.5, 0}, {1, 0}, {1, 0.5}, {0.5, 0.5}}}
	other := zone.Zone{Name: "drive", Poly: []zone.Point{{0, 0.5}, {1, 0.5}, {1, 1}, {0, 1}}}
	if got := gridString(zone.IgnoreMask([]zone.Zone{win, other}, 4, 2)); got != "00110000" { // exactly the top right: neighbours only touch it
		t.Errorf("mask %s", got)
	}
	if got := gridString(zone.IgnoreMask([]zone.Zone{other}, 4, 2)); got != "00000000" {
		t.Errorf("no ignore zones: %s", got)
	}
}
