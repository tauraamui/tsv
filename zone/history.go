package zone

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"git.catkin.dev/tauraamui/tsv"
)

// MaxSets caps how many times a camera's zones can have been redrawn for a
// new view.
const MaxSets = 64

// Set is the zones drawn for one view of the camera, in force from From
// (Unix ms) until the next set's From.
type Set struct {
	From  int64  `json:"from"`
	Zones []Zone `json:"zones"`
}

// History is a camera's sets, oldest first. The first starts at 0, so it
// covers everything recorded before the second; the last is the current
// one. A camera with no zone file has an empty History.
type History []Set

// file is zones.json. The current set stays at the top, as "zones", so
// readers that only want what the camera sees now (the live overlays) need
// nothing else; earlier sets follow, oldest first.
type file struct {
	Zones   []Zone `json:"zones"`
	From    int64  `json:"from,omitempty"`
	Earlier []Set  `json:"earlier,omitempty"`
}

// LoadHistory reads the camera's zone history; empty (and no error) if it
// has no file.
func LoadHistory(s tsv.Store, camera string) (History, error) {
	b, err := os.ReadFile(Path(s, camera))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(s, camera), err)
	}
	return append(f.Earlier, Set{From: f.From, Zones: f.Zones}), nil
}

// SaveHistory replaces the camera's zone file after checking every set.
// The file is written beside the old one and renamed over it, so a reader
// never sees half of it.
func SaveHistory(s tsv.Store, camera string, h History) error {
	if err := h.Validate(); err != nil {
		return err
	}
	f := file{Zones: []Zone{}}
	if n := len(h); n > 0 {
		f = file{Zones: h[n-1].Zones, From: h[n-1].From, Earlier: h[:n-1]}
		if f.Zones == nil {
			f.Zones = []Zone{}
		}
		for i := range f.Earlier {
			if f.Earlier[i].Zones == nil {
				f.Earlier[i].Zones = []Zone{}
			}
		}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	path := Path(s, camera)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".zones-*.json")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// Validate checks each set's zones, and that the sets start at 0 and then
// in order.
func (h History) Validate() error {
	if len(h) > MaxSets {
		return fmt.Errorf("at most %d sets of zones", MaxSets)
	}
	for i := range h {
		if i == 0 && h[i].From != 0 {
			return errors.New("the first set of zones must start at 0")
		}
		if i > 0 && h[i].From <= h[i-1].From {
			return errors.New("sets of zones out of order")
		}
		if err := Validate(h[i].Zones); err != nil {
			return err
		}
	}
	return nil
}

// index is the set in force at ts (Unix ns); -1 for an empty History.
// Anything before the second set's start is the first set's, the first
// starting at 0.
func (h History) index(ts int64) int {
	i := sort.Search(len(h), func(i int) bool { return h[i].From*1e6 > ts }) - 1
	if i < 0 && len(h) > 0 {
		i = 0
	}
	return i
}

// At is the zones in force at ts (Unix ns).
func (h History) At(ts int64) []Zone {
	if i := h.index(ts); i >= 0 {
		return h[i].Zones
	}
	return nil
}

// ActiveAt is the zones in force at ts (Unix ns), night-only ones only if
// on says they applied then (nil: never).
func (h History) ActiveAt(ts int64, on func(z Zone, ts int64) bool) []Zone {
	if on == nil {
		return Active(h.At(ts), nil)
	}
	return Active(h.At(ts), func(z Zone) bool { return on(z, ts) })
}

// Find is the zone called name in force at ts (Unix ns), ignoring case.
func (h History) Find(ts int64, name string) (Zone, bool) {
	return Find(h.At(ts), name)
}

// Current is the zones for what the camera sees now: the last set's.
func (h History) Current() []Zone {
	if len(h) == 0 {
		return nil
	}
	return h[len(h)-1].Zones
}

// Latest is the From of the current set (0 if there is none).
func (h History) Latest() int64 {
	if len(h) == 0 {
		return 0
	}
	return h[len(h)-1].From
}

// AnyIgnore reports whether any set has an ignore zone.
func (h History) AnyIgnore() bool {
	for _, s := range h {
		if len(Ignoring(s.Zones)) > 0 {
			return true
		}
	}
	return false
}

// ErrNoSet means no set of zones starts at the time given.
var ErrNoSet = errors.New("no set of zones starts then")

// Replace gives the set starting at from new zones; with no sets yet, it
// makes the first. The result is a new History; h is unchanged.
func (h History) Replace(from int64, zones []Zone) History {
	out := append(History(nil), h...)
	for i := range out {
		if out[i].From == from {
			out[i].Zones = zones
			return out
		}
	}
	if len(out) == 0 {
		return History{{From: 0, Zones: zones}}
	}
	return out // no such set: unchanged (callers check with Has)
}

// Has reports whether a set starts at from.
func (h History) Has(from int64) bool {
	for _, s := range h {
		if s.From == from {
			return true
		}
	}
	return false
}

// Start begins a new set at from (Unix ms), for a camera that was moved
// then: footage from then until the next set (if any) uses zones, and
// what was recorded before keeps the zones it had. A set already starting
// at from is replaced. With no sets yet, zones are the first, from 0.
func (h History) Start(from int64, zones []Zone) History {
	if len(h) == 0 || from <= 0 {
		return h.Replace(0, zones)
	}
	out := append(History(nil), h...)
	i := sort.Search(len(out), func(i int) bool { return out[i].From >= from })
	if i < len(out) && out[i].From == from {
		out[i].Zones = zones
		return out
	}
	out = append(out, Set{})
	copy(out[i+1:], out[i:])
	out[i] = Set{From: from, Zones: zones}
	return out
}

// Merge removes the set starting at from, so the set before it carries on
// in its place. The first set cannot be removed.
func (h History) Merge(from int64) (History, error) {
	for i, s := range h {
		if s.From == from && i > 0 {
			return append(append(History(nil), h[:i]...), h[i+1:]...), nil
		}
	}
	return nil, ErrNoSet
}
