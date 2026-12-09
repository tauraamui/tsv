package detect

import (
	"math"
	"sort"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

// Params control the tracker and the event rules.
type Params struct {
	MatchIoU  float32       // minimum overlap to continue a track (0.25)
	MaxGap    time.Duration // a track survives this long unseen (1.5s)
	MinHits   int           // frames needed before a track counts (3)
	MinScore  float32       // best score a track needs (0.5)
	StillMove float32       // vehicles moving less than this (fraction of the frame diagonal) are parked (0.04)
	// A vehicle seen for a while and clearly travelling is real even if the
	// model never scores it highly (turning, half hidden behind another car):
	// such tracks need only MovingScore. Zero disables the relaxation.
	MovingScore float32       // relaxed best score (0.4)
	MovingHits  int           // frames needed for the relaxation (10)
	MovingMove  float32       // distance needed for the relaxation (0.08)
	MergeGap    time.Duration // events of one kind closer than this merge (3s)
	ExtendBy    time.Duration // padding after the last sighting (1s)
}

func DefaultParams() Params {
	return Params{MatchIoU: 0.25, MaxGap: 1500 * time.Millisecond, MinHits: 3, MinScore: 0.5,
		StillMove: 0.04, MovingScore: 0.4, MovingHits: 10, MovingMove: 0.08,
		MergeGap: 3 * time.Second, ExtendBy: time.Second}
}

// Track is one object followed through consecutive frames.
type Track struct {
	Kind        tsv.Kind
	First, Last int64
	Hits        int
	Best        float32
	box         Box
	startX      float32
	startY      float32
	maxMove     float32
	seen        []Sighting
}

// Sighting is one frame in which a track was seen.
type Sighting struct {
	TS  int64
	Box Box
}

// Picks returns up to n of the track's sightings that show the object
// best (confident, large, not cut off by the frame edge), at least a
// spread of the track's length apart, in time order. They are the frames
// worth cropping to describe it.
func (t *Track) Picks(n int) []Sighting {
	if n <= 0 || len(t.seen) == 0 {
		return nil
	}
	quality := func(s Sighting) float64 {
		b := s.Box
		q := float64(b.Score) * math.Sqrt(float64(b.area()))
		if b.X1 < 0.01 || b.Y1 < 0.01 || b.X2 > 0.99 || b.Y2 > 0.99 {
			q *= 0.7
		}
		return q
	}
	order := append([]Sighting(nil), t.seen...)
	sort.SliceStable(order, func(i, j int) bool { return quality(order[i]) > quality(order[j]) })
	gap := max(int64(time.Second), (t.Last-t.First)/int64(2*n))
	var out []Sighting
	for _, s := range order {
		if len(out) == n {
			break
		}
		near := false
		for _, o := range out {
			if d := s.TS - o.TS; d < gap && d > -gap {
				near = true
				break
			}
		}
		if !near {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

// Sightings are every frame the track was seen in, in time order. The
// slice is the track's own: read it, never change it.
func (t *Track) Sightings() []Sighting { return t.seen }

// Moved is how far the track's centre got from where it started, at most,
// as a fraction of the frame diagonal.
func (t *Track) Moved() float32 { return t.maxMove }

// Tracker matches detections frame to frame.
type Tracker struct {
	P    Params
	live []*Track
	Done []*Track
}

func NewTracker(p Params) *Tracker { return &Tracker{P: p} }

// Update feeds one frame's detections at time ts.
func (t *Tracker) Update(ts int64, boxes []Box) {
	// Retire tracks unseen for too long.
	keep := t.live[:0]
	for _, tr := range t.live {
		if time.Duration(ts-tr.Last) > t.P.MaxGap {
			t.Done = append(t.Done, tr)
		} else {
			keep = append(keep, tr)
		}
	}
	t.live = keep

	// Greedy matching, best overlaps first.
	type pair struct {
		ti, bi int
		v      float32
	}
	var pairs []pair
	for ti, tr := range t.live {
		for bi, b := range boxes {
			if KindOf(b.Class) != tr.Kind {
				continue
			}
			if v := iou(tr.box, b); v >= t.P.MatchIoU {
				pairs = append(pairs, pair{ti, bi, v})
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].v > pairs[j].v })
	usedT, usedB := map[int]bool{}, map[int]bool{}
	for _, p := range pairs {
		if usedT[p.ti] || usedB[p.bi] {
			continue
		}
		usedT[p.ti], usedB[p.bi] = true, true
		tr, b := t.live[p.ti], boxes[p.bi]
		tr.box, tr.Last = b, ts
		tr.Hits++
		tr.Best = max(tr.Best, b.Score)
		tr.seen = append(tr.seen, Sighting{ts, b})
		d := float32(math.Hypot(float64(b.cx()-tr.startX), float64(b.cy()-tr.startY)) / math.Sqrt2)
		tr.maxMove = max(tr.maxMove, d)
	}
	for bi, b := range boxes {
		if usedB[bi] {
			continue
		}
		t.live = append(t.live, &Track{Kind: KindOf(b.Class), First: ts, Last: ts, Hits: 1,
			Best: b.Score, box: b, startX: b.cx(), startY: b.cy(), seen: []Sighting{{ts, b}}})
	}
}

// Finish retires every remaining track.
func (t *Tracker) Finish() []*Track {
	t.Done = append(t.Done, t.live...)
	t.live = nil
	return t.Done
}

// Interval is one event to annotate.
type Interval struct {
	Kind       tsv.Kind
	Start, End int64
	Confidence float32
	Tracks     int
}

// Keep reports whether a track is worth an event, and why not if it isn't.
func (p Params) Keep(tr *Track) (bool, string) {
	switch {
	case tr.Hits < p.MinHits:
		return false, "too brief"
	case tr.Best < p.MinScore && !p.travelling(tr):
		return false, "low score"
	case tr.Kind == tsv.KindVehicle && tr.maxMove < p.StillMove:
		return false, "parked"
	}
	return true, ""
}

func (p Params) travelling(tr *Track) bool {
	return p.MovingScore > 0 && tr.Kind == tsv.KindVehicle && tr.Best >= p.MovingScore &&
		tr.Hits >= p.MovingHits && tr.maxMove >= p.MovingMove
}

// Intervals turns the kept tracks into one event per kind per stretch of
// time, merging tracks of a kind that overlap or nearly touch.
func (p Params) Intervals(tracks []*Track) []Interval {
	byKind := map[tsv.Kind][]Interval{}
	for _, tr := range tracks {
		if ok, _ := p.Keep(tr); !ok {
			continue
		}
		byKind[tr.Kind] = append(byKind[tr.Kind], Interval{Kind: tr.Kind, Start: tr.First,
			End: tr.Last + int64(p.ExtendBy), Confidence: tr.Best, Tracks: 1})
	}
	var out []Interval
	for _, ivs := range byKind {
		sort.Slice(ivs, func(i, j int) bool { return ivs[i].Start < ivs[j].Start })
		cur := ivs[0]
		for _, iv := range ivs[1:] {
			if iv.Start <= cur.End+int64(p.MergeGap) {
				cur.End = max(cur.End, iv.End)
				cur.Confidence = max(cur.Confidence, iv.Confidence)
				cur.Tracks++
				continue
			}
			out = append(out, cur)
			cur = iv
		}
		out = append(out, cur)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}
