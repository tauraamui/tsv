package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	nightlog "git.catkin.dev/tauraamui/tsv/night"
	"git.catkin.dev/tauraamui/tsv/reolink"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// The camera's own motion detection is told not to look inside ignore
// zones (Christmas lights in a window across the road, say), which TSV
// cannot leave out of motion events itself: a motion event carries no
// position, only the objects the detector followed do.
//
// The area the camera watches is a grid (80 × 60 on cam1). What it watched
// before TSV touched it, the base, is kept in <root>/<camera>/motion-area.json
// with the grid TSV last wrote, so removing an ignore zone gives its cells
// back, and a change made in the camera's own app is taken as the new base
// rather than undone.

const (
	areaPoll  = 15 * time.Second // how often the zone file is looked at
	areaCheck = 10 * time.Minute // how often the camera is checked anyway (reset, changed elsewhere)
)

// areaState is motion-area.json: grids as the camera writes them.
type areaState struct {
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Base  string `json:"base"`  // what the camera watched without TSV's masks
	Wrote string `json:"wrote"` // what TSV last set
}

// planArea works out what the camera should watch: its base, less the
// cells masked for ignore zones. st is the saved state (nil: none yet, the
// camera's grid is the base); cur is what the camera has now.
func planArea(st *areaState, cur reolink.MotionArea, mask []bool) (want reolink.MotionArea, base []bool) {
	n := len(cur.Cells)
	base = append([]bool(nil), cur.Cells...)
	if st != nil && st.Cols == cur.Cols && st.Rows == cur.Rows && len(st.Base) == n && len(st.Wrote) == n {
		if st.Wrote == cur.String() {
			for i := range base {
				base[i] = st.Base[i] == '1'
			}
		} else {
			// Changed on the camera since TSV wrote it: take its grid, except
			// that cells TSV had masked go back to the base they had.
			for i := range base {
				masked := st.Base[i] == '1' && st.Wrote[i] == '0'
				base[i] = cur.Cells[i] || masked
			}
		}
	}
	want = reolink.MotionArea{Cols: cur.Cols, Rows: cur.Rows, Cells: make([]bool, n)}
	for i := range base {
		want.Cells[i] = base[i] && !(i < len(mask) && mask[i])
	}
	return want, base
}

func gridString(cells []bool) string {
	return reolink.MotionArea{Cells: cells}.String()
}

// syncArea brings the camera's motion area into line with the camera's
// current ignore zones (night-only ones if dark is set, less those with
// nothing moving in them, by lower-case name), and reports what it did (""
// for nothing).
func syncArea(ctx context.Context, cam *reolink.Client, store tsv.Store, name string, dark bool, still map[string]bool) (string, error) {
	all, err := zone.Load(store, name)
	if err != nil {
		return "", err
	}
	zs := zone.Active(all, func(z zone.Zone) bool { return dark && !still[strings.ToLower(z.Name)] })
	cur, err := cam.MotionArea(ctx)
	if err != nil {
		return "", err
	}
	statePath := filepath.Join(store.Root, name, "motion-area.json")
	var st *areaState
	if b, err := os.ReadFile(statePath); err == nil {
		st = &areaState{}
		if err := json.Unmarshal(b, st); err != nil {
			st = nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	want, base := planArea(st, cur, zone.IgnoreMask(zs, cur.Cols, cur.Rows))
	did := ""
	if want.String() != cur.String() {
		if err := cam.SetMotionArea(ctx, want); err != nil {
			return "", err
		}
		got, err := cam.MotionArea(ctx)
		if err != nil {
			return "", err
		}
		if got.String() != want.String() {
			return "", errors.New("the camera did not keep the motion area it was given")
		}
		var names []string
		for _, z := range zone.Ignoring(zs) {
			names = append(names, z.Name)
		}
		did = "watching " + strconv.Itoa(want.Watched()) + " of " + strconv.Itoa(len(want.Cells)) + " cells"
		if len(names) > 0 {
			did += ", not " + strings.Join(names, ", ")
		} else {
			did += ", no ignore zones"
		}
		if dark {
			did += " (night vision"
			var quiet []string
			for _, z := range all {
				if z.Night && still[strings.ToLower(z.Name)] {
					quiet = append(quiet, z.Name)
				}
			}
			if len(quiet) > 0 {
				did += "; nothing moving in " + strings.Join(quiet, ", ")
			}
			did += ")"
		}
	}
	next := areaState{Cols: cur.Cols, Rows: cur.Rows, Base: gridString(base), Wrote: want.String()}
	if st == nil || *st != next {
		b, _ := json.MarshalIndent(next, "", "  ")
		tmp := statePath + ".tmp"
		if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
			return did, err
		}
		if err := os.Rename(tmp, statePath); err != nil {
			return did, err
		}
	}
	return did, nil
}

// motionAreaLoop keeps the camera's motion area in line with the ignore
// zones: when the zone file changes, when night vision comes on or goes
// off or something starts or stops moving in a night-only zone, and every
// areaCheck anyway.
func motionAreaLoop(ctx context.Context, cam *reolink.Client, store tsv.Store, name string) {
	path := zone.Path(store, name)
	var seen time.Time // the zone file's mtime last synced
	var checked time.Time
	lastErr := ""
	wasDark := false
	var wasStill map[string]bool // night-only zones with nothing moving in them
	t := time.NewTicker(areaPoll)
	defer t.Stop()
	for {
		var mod time.Time
		if fi, err := os.Stat(path); err == nil {
			mod = fi.ModTime()
		}
		// Night-only zones follow the night log, once it is up to date
		// (while it is still being read back over old footage, its end
		// says nothing about now): until then the last state stands. A
		// zone stands down only on the log's word that nothing moves in it.
		dark, still := wasDark, wasStill
		if l, err := nightlog.Load(store, name); err == nil && time.Since(time.UnixMilli(l.Checked)) < 5*time.Minute {
			now := time.Now().UnixNano()
			dark = l.At(now)
			still = map[string]bool{}
			if time.Since(time.UnixMilli(l.Watched)) < 5*time.Minute {
				for zn := range l.Zones {
					if l.Still(zn, now) {
						still[zn] = true
					}
				}
			}
		}
		if !mod.Equal(seen) || dark != wasDark || !maps.Equal(still, wasStill) || time.Since(checked) >= areaCheck {
			c, cancel := context.WithTimeout(ctx, 30*time.Second)
			did, err := syncArea(c, cam, store, name, dark, still)
			cancel()
			switch {
			case err != nil && ctx.Err() == nil:
				if err.Error() != lastErr {
					log.Printf("motion area: %v (trying again)", err)
				}
				lastErr = err.Error()
			case err == nil:
				if did != "" {
					log.Printf("motion area: %s", did)
				} else if lastErr != "" {
					log.Print("motion area: in line with the ignore zones again")
				}
				seen, checked, lastErr, wasDark, wasStill = mod, time.Now(), "", dark, still
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
