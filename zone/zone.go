// Package zone keeps named areas of a camera's picture ("drive", "path")
// and answers whether something seen there was inside one.
//
// A zone is a polygon in normalised frame coordinates (0..1, origin top
// left), so it fits any stream of the camera. Zones are per camera, in
// <root>/<camera>/zones.json, and are applied when footage is searched,
// never when it is analysed: redrawing a zone covers everything already
// recorded. When the camera is moved, the zones drawn for its new view
// start a new Set from that time, and footage from before keeps the zones
// that were drawn for the old view (see History).
//
// What counts as an object's position is the bottom centre of its box
// (Foot): for anything standing on the ground that is roughly where it
// stands, so a person on the pavement whose head overlaps the drive in the
// picture is not on the drive.
package zone

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"git.catkin.dev/tauraamui/tsv"
)

// Limits on what Save accepts.
const (
	MaxZones  = 16
	MaxPoints = 64
	MaxName   = 40 // bytes
	minArea   = 1e-4
)

// Point is (x, y) in normalised frame coordinates.
type Point [2]float32

// Zone is one named area.
type Zone struct {
	Name  string  `json:"name"`
	Poly  []Point `json:"poly"`
	Color string  `json:"color,omitempty"` // #rrggbb, for drawing it
	// Ignore marks an area whose comings and goings are noise (the road
	// outside): an object that stays in such zones is left out of the
	// event list and of searches that do not name the zone. See Ignorable.
	Ignore bool `json:"ignore,omitempty"`
	// Night limits an ignore zone to when the camera is in night vision
	// (see package night) and something keeps moving in it: Christmas
	// lights in a window, or their reflection on the road, are only noise
	// in the dark, and only while they are on. By day, and once the lights
	// go off, the zone is as if it were not there. See Active.
	Night bool `json:"night,omitempty"`
}

// Active is the zones in force: night-only zones only where on says they
// apply (nil: never), as package night's log does.
func Active(zones []Zone, on func(Zone) bool) []Zone {
	var out []Zone
	for _, z := range zones {
		if !z.Night || (on != nil && on(z)) {
			out = append(out, z)
		}
	}
	if len(out) == len(zones) {
		return zones
	}
	return out
}

// Path is the camera's zone file.
func Path(s tsv.Store, camera string) string {
	return filepath.Join(s.Root, camera, "zones.json")
}

// Load reads the camera's current zones, those for what it sees now; none
// (and no error) if it has no file.
func Load(s tsv.Store, camera string) ([]Zone, error) {
	h, err := LoadHistory(s, camera)
	return h.Current(), err
}

// Save replaces the camera's current zones after checking them, keeping
// the time they started from.
func Save(s tsv.Store, camera string, zones []Zone) error {
	h, err := LoadHistory(s, camera)
	if err != nil {
		return err
	}
	return SaveHistory(s, camera, h.Replace(h.Latest(), zones))
}

var color = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Validate checks names (present, short, printable, unique ignoring case),
// colours and polygons (3 to MaxPoints points inside the frame, enclosing
// some area). It trims names in place.
func Validate(zones []Zone) error {
	if len(zones) > MaxZones {
		return fmt.Errorf("at most %d zones", MaxZones)
	}
	seen := map[string]bool{}
	for i := range zones {
		z := &zones[i]
		z.Name = strings.TrimSpace(z.Name)
		switch {
		case z.Name == "":
			return fmt.Errorf("zone %d has no name", i+1)
		case len(z.Name) > MaxName:
			return fmt.Errorf("zone name %q too long (%d bytes at most)", z.Name, MaxName)
		case strings.IndexFunc(z.Name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0:
			return fmt.Errorf("zone name %q has unprintable characters", z.Name)
		case seen[strings.ToLower(z.Name)]:
			return fmt.Errorf("two zones named %q", z.Name)
		case z.Night && !z.Ignore:
			return fmt.Errorf("zone %q: only an ignore zone can be night-only", z.Name)
		case z.Color != "" && !color.MatchString(z.Color):
			return fmt.Errorf("zone %q: colour %q is not #rrggbb", z.Name, z.Color)
		case len(z.Poly) < 3 || len(z.Poly) > MaxPoints:
			return fmt.Errorf("zone %q: want 3 to %d points, have %d", z.Name, MaxPoints, len(z.Poly))
		}
		seen[strings.ToLower(z.Name)] = true
		for _, p := range z.Poly {
			for _, c := range p {
				if math.IsNaN(float64(c)) || c < 0 || c > 1 {
					return fmt.Errorf("zone %q: point %v is outside the frame", z.Name, p)
				}
			}
		}
		if z.Area() < minArea {
			return fmt.Errorf("zone %q encloses no area", z.Name)
		}
	}
	return nil
}

// Find returns the zone called name, ignoring case.
func Find(zones []Zone, name string) (Zone, bool) {
	name = strings.TrimSpace(name)
	for _, z := range zones {
		if strings.EqualFold(z.Name, name) {
			return z, true
		}
	}
	return Zone{}, false
}

// Area is the polygon's area as a fraction of the frame.
func (z Zone) Area() float64 {
	var a float64
	for i, p := range z.Poly {
		q := z.Poly[(i+1)%len(z.Poly)]
		a += float64(p[0])*float64(q[1]) - float64(q[0])*float64(p[1])
	}
	return math.Abs(a) / 2
}

// Contains reports whether (x, y) is inside the polygon (even-odd rule,
// so a polygon that crosses itself still means something).
func (z Zone) Contains(x, y float32) bool {
	in := false
	n := len(z.Poly)
	for i, j := 0, n-1; i < n; j, i = i, i+1 {
		a, b := z.Poly[i], z.Poly[j]
		if (a[1] > y) != (b[1] > y) && x < (b[0]-a[0])*(y-a[1])/(b[1]-a[1])+a[0] {
			in = !in
		}
	}
	return in
}

// Foot is the bottom centre of a box: where an object stands.
func Foot(x1, y1, x2, y2 float32) (x, y float32) {
	return (x1 + x2) / 2, max(y1, y2)
}

// HasFoot reports whether the box's foot is inside the zone.
func (z Zone) HasFoot(x1, y1, x2, y2 float32) bool {
	return z.Contains(Foot(x1, y1, x2, y2))
}

// ErrNoZone means none of the cameras asked about has a zone of that name.
var ErrNoZone = errors.New("no such zone")

// Lookup finds the cameras with a zone called name (ignoring case) at some
// time, and returns their histories; see History.Find for the zone at a
// given time. Several cameras may each have their own "drive".
func Lookup(s tsv.Store, cameras []string, name string) (map[string]History, error) {
	out := map[string]History{}
	for _, cam := range cameras {
		h, err := LoadHistory(s, cam)
		if err != nil {
			return nil, err
		}
		for _, set := range h {
			if _, ok := Find(set.Zones, name); ok {
				out[cam] = h
				break
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w %q on %s", ErrNoZone, strings.TrimSpace(name), strings.Join(cameras, ", "))
	}
	return out, nil
}

// Names lists the zones of cameras, each name once (ignoring case), in
// the order found: today's first, then any only earlier zones had.
func Names(s tsv.Store, cameras []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, cam := range cameras {
		h, err := LoadHistory(s, cam)
		if err != nil {
			return nil, err
		}
		for i := len(h) - 1; i >= 0; i-- {
			for _, z := range h[i].Zones {
				if k := strings.ToLower(z.Name); !seen[k] {
					seen[k] = true
					out = append(out, z.Name)
				}
			}
		}
	}
	return out, nil
}

// IgnorePercent is how much of a path must lie in ignore zones for the
// object to count as ignorable: not all, since a box's foot wobbles across
// a zone's edge from frame to frame, most of all where the object comes
// into the picture or leaves it (on cam1, cars driving the length of the
// road spend 80-89% of their path in it).
const IgnorePercent = 75

// Ignoring returns the zones marked Ignore.
func Ignoring(zones []Zone) []Zone {
	var out []Zone
	for _, z := range zones {
		if z.Ignore {
			out = append(out, z)
		}
	}
	return out
}

// IgnoreMask is a cols × rows grid over the picture, row by row from the
// top left, true for each cell an ignore zone covers any of (its centre or
// a corner): where a camera's own motion detection should not look. Cells
// the zone only clips are included, since a light at the zone's edge would
// still set off the camera.
func IgnoreMask(zones []Zone, cols, rows int) []bool {
	ign := Ignoring(zones)
	out := make([]bool, cols*rows)
	if len(ign) == 0 {
		return out
	}
	cw, ch := 1/float32(cols), 1/float32(rows)
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			// Corners pulled in a little, so a zone that only touches a
			// cell's edge does not take it.
			x0, y0, x1, y1 := (float32(c)+0.02)*cw, (float32(r)+0.02)*ch, (float32(c)+0.98)*cw, (float32(r)+0.98)*ch
			pts := [][2]float32{{(x0 + x1) / 2, (y0 + y1) / 2}, {x0, y0}, {x1, y0}, {x0, y1}, {x1, y1}}
		cell:
			for _, z := range ign {
				for _, p := range pts {
					if z.Contains(p[0], p[1]) {
						out[r*cols+c] = true
						break cell
					}
				}
			}
		}
	}
	return out
}

// Ignorable reports whether an object with this path stayed in the
// ignore zones among zones (at least IgnorePercent of its samples) and
// never set foot in one of the others: a car that turns off the road onto
// the drive is never ignorable. With no ignore zones, or no path, nothing
// is.
func Ignorable(zones []Zone, path []Sample) bool {
	if len(path) == 0 || len(Ignoring(zones)) == 0 {
		return false
	}
	in := 0
	for _, s := range path {
		ignored := false
		for _, z := range zones {
			if !z.Contains(s.X, s.Y) {
				continue
			}
			if !z.Ignore {
				return false
			}
			ignored = true
		}
		if ignored {
			in++
		}
	}
	return in*100 >= IgnorePercent*len(path)
}
