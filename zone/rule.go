package zone

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Sample is where an object stood (the foot of its box) at one instant.
type Sample struct {
	TS   int64 // ns
	X, Y float32
}

// How an object's path has to relate to a zone.
type How string

const (
	In    How = "in"    // seen standing in it at least once
	Enter How = "enter" // seen outside it, then in it
	Cross How = "cross" // came in and went out again on the far side
	Stay  How = "stay"  // in it for at least Rule.Stay altogether
)

// Rule is a test of a path against a zone.
type Rule struct {
	How  How
	Stay time.Duration // for Stay
}

// DefaultStay is how long "stayed" means when not given.
const DefaultStay = 10 * time.Second

// ParseRule reads how ("" means in) and, for stay, a duration in seconds
// or a Go duration ("" means DefaultStay).
func ParseRule(how, stay string) (Rule, error) {
	r := Rule{How: How(strings.ToLower(strings.TrimSpace(how)))}
	switch r.How {
	case "":
		r.How = In
	case In, Enter, Cross:
	case Stay:
		r.Stay = DefaultStay
		if stay = strings.TrimSpace(stay); stay != "" {
			d, err := time.ParseDuration(stay)
			if err != nil {
				var s float64
				if _, err2 := fmt.Sscanf(stay, "%g", &s); err2 != nil {
					return r, fmt.Errorf("stay: want seconds or a duration, got %q", stay)
				}
				d = time.Duration(s * float64(time.Second))
			}
			if d <= 0 || d > time.Hour {
				return r, fmt.Errorf("stay: want a duration up to an hour, got %q", stay)
			}
			r.Stay = d
		}
	default:
		return r, fmt.Errorf("how: want in, enter, cross or stay, got %q", how)
	}
	return r, nil
}

// NeedsPath reports whether the rule can only be judged from a path (In
// can fall back to a single sighting).
func (r Rule) NeedsPath() bool { return r.How != In }

func (r Rule) String() string {
	switch r.How {
	case Enter:
		return "came into"
	case Cross:
		return "crossed"
	case Stay:
		return fmt.Sprintf("stayed %v+ in", r.Stay)
	}
	return "in"
}

// edge is how close to the border of the frame a sighting must be for an
// object that appears or vanishes there to count as coming or going
// through it (out of shot, not out of the zone's sight).
const edge = 0.03

func atEdge(s Sample) bool {
	return s.X < edge || s.Y < edge || s.X > 1-edge || s.Y > 1-edge
}

// Matches tests a path (samples in time order) against the zone.
func (z Zone) Matches(r Rule, path []Sample) bool {
	if len(path) == 0 {
		return false
	}
	in := make([]bool, len(path))
	for i, s := range path {
		in[i] = z.Contains(s.X, s.Y)
	}
	switch r.How {
	case In:
		for _, v := range in {
			if v {
				return true
			}
		}
	case Enter:
		out := false
		for _, v := range in {
			if !v {
				out = true
			} else if out {
				return true
			}
		}
	case Stay:
		var t int64
		for i := 1; i < len(path); i++ {
			if in[i] && in[i-1] {
				t += path[i].TS - path[i-1].TS
			}
		}
		need := r.Stay
		if need <= 0 {
			need = DefaultStay
		}
		return t >= int64(need)
	case Cross:
		// Each stretch inside: it must begin with a step in from outside
		// (or the object appearing at the frame's border inside the zone)
		// and end with a step out (or vanishing at the border), and cover
		// at least half the zone's extent in the direction travelled. Coming
		// in and going back out the same side covers almost none of it;
		// clipping a corner covers little.
		for i := 0; i < len(path); {
			if !in[i] {
				i++
				continue
			}
			j := i
			for j+1 < len(path) && in[j+1] {
				j++
			}
			came := i > 0 || atEdge(path[i])
			went := j < len(path)-1 || atEdge(path[j])
			if came && went && z.spans(path[i], path[j]) {
				return true
			}
			i = j + 1
		}
	}
	return false
}

// spans reports whether going from a to b covers at least half the zone's
// extent along that direction.
func (z Zone) spans(a, b Sample) bool {
	dx, dy := float64(b.X-a.X), float64(b.Y-a.Y)
	d := math.Hypot(dx, dy)
	if d == 0 {
		return false
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, p := range z.Poly {
		v := (float64(p[0])*dx + float64(p[1])*dy) / d
		lo, hi = min(lo, v), max(hi, v)
	}
	return d >= (hi-lo)/2
}
