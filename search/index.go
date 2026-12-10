package search

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/night"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Index answers queries over a store's sidecars. It reads each file once
// (vectors only, not the crops) and then only what was appended since, so
// repeated searches cost a scan of memory.
type Index struct {
	Store tsv.Store
	Model uint16

	mu     sync.Mutex
	files  map[string]*cached
	pruned time.Time
}

type cached struct {
	size  int64 // bytes read so far
	recs  []Record
	paths []Record // ModelPath records, one per object (the last written wins)
}

// Hit is the best-matching crop of one event.
type Hit struct {
	Camera     string
	Path       string // sidecar holding the crop
	Record            // JPEG and Vec not loaded
	Similarity float32
}

// Searched is what a query looked through: crops in range that passed
// the filter, and the earliest and latest frame among them (0 if none).
// Unchecked counts crops the filter could not judge (no path recorded for
// the object: footage analysed before paths were).
type Searched struct {
	Crops          int
	Oldest, Newest int64
	Unchecked      int
}

// Verdict is a filter's answer for one crop.
type Verdict int

const (
	Fail Verdict = iota
	Pass
	Unknown // cannot tell: left out, and counted in Searched.Unchecked
)

// Filter judges a crop, given the path of the object it shows (nil if none
// was recorded).
type Filter func(camera string, crop Record, path []zone.Sample) Verdict

// ZonesAt gives the zones in force on a camera at ts (Unix ns): those drawn
// for its view then, less night-only ones by day or with nothing moving in
// them (see zone.History.ActiveAt and package night).
type ZonesAt func(camera string, ts int64) []zone.Zone

// ZoneFilter keeps crops of objects whose path meets rule in the zone
// called name, as it was in force when the crop was taken. Without a path,
// In falls back to where the crop shows the object standing; other rules
// cannot be judged.
func ZoneFilter(at ZonesAt, name string, rule zone.Rule) Filter {
	return func(cam string, r Record, path []zone.Sample) Verdict {
		z, ok := zone.Find(at(cam, r.TS), name)
		switch {
		case !ok:
			return Fail
		case path != nil:
			if z.Matches(rule, path) {
				return Pass
			}
			return Fail
		case rule.NeedsPath():
			return Unknown
		case z.HasFoot(r.Box.X1, r.Box.Y1, r.Box.X2, r.Box.Y2):
			return Pass
		}
		return Fail
	}
}

// Query ranks the events of cameras in [from, to] (by frame time) against
// the normalised query vector q and returns at most limit, best first,
// one hit per event: its closest crop. kinds 0 means every kind. where,
// if not nil, keeps only crops it passes (a zone, say); it is applied
// before an event's best crop is picked, so each hit is the closest crop
// that passed.
func (x *Index) Query(cameras []string, from, to int64, kinds uint64, where Filter, q []float32, limit int) ([]Hit, Searched, error) {
	type key struct {
		cam   string
		event int64
		kind  tsv.Kind
		ts    int64 // only for crops outside any event
	}
	if x.mu.Lock(); time.Since(x.pruned) > time.Hour {
		x.pruned = time.Now()
		x.mu.Unlock()
		x.Forget()
	} else {
		x.mu.Unlock()
	}
	best := map[key]Hit{}
	var seen Searched
	for _, cam := range cameras {
		// A path is filed under the hour its object was first seen, so a
		// crop's may be in the hour before.
		var prev *cached
		prevHour := int64(-1)
		for _, path := range Files(x.Store, cam, from-int64(time.Hour), to) {
			c, err := x.load(path)
			if err != nil {
				return nil, seen, err
			}
			hour := hourOf(path)
			var before []Record
			if prev != nil && hour-prevHour == int64(time.Hour) {
				before = prev.paths
			}
			prev, prevHour = c, hour
			for _, r := range c.recs {
				if r.TS < from || r.TS > to || r.Model != x.Model || (kinds != 0 && kinds&r.Kind.Bit() == 0) {
					continue
				}
				if where != nil {
					switch where(cam, r, matchPath(r, c.paths, before)) {
					case Fail:
						continue
					case Unknown:
						seen.Unchecked++
						continue
					}
				}
				seen.Crops++
				if seen.Oldest == 0 || r.TS < seen.Oldest {
					seen.Oldest = r.TS
				}
				seen.Newest = max(seen.Newest, r.TS)
				k := key{cam: cam, event: r.Event, kind: r.Kind}
				if r.Event == 0 {
					k.ts = r.TS
				}
				sim := Dot(q, r.Vec)
				if h, ok := best[k]; !ok || sim > h.Similarity {
					best[k] = Hit{Camera: cam, Path: path, Record: r, Similarity: sim}
				}
			}
		}
	}
	hits := make([]Hit, 0, len(best))
	for _, h := range best {
		h.Vec = nil
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Similarity != hits[j].Similarity {
			return hits[i].Similarity > hits[j].Similarity
		}
		return hits[i].TS > hits[j].TS
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, seen, nil
}

// load returns path's records, reading only what was appended since the
// last call. Files that vanished (retention) are dropped. The result is
// shared: read it, never change it.
func (x *Index) load(path string) (*cached, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.files == nil {
		x.files = map[string]*cached{}
	}
	st, err := os.Stat(path)
	if err != nil {
		delete(x.files, path)
		return &cached{}, nil
	}
	c := x.files[path]
	if c == nil || st.Size() < c.size {
		c = &cached{}
		x.files[path] = c
	}
	if st.Size() == c.size {
		return c, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Copy on write, so a query still holding the old slices is unaffected.
	recs, paths := c.recs[:len(c.recs):len(c.recs)], c.paths[:len(c.paths):len(c.paths)]
	size, err := Read(f, c.size, true, func(r Record) error {
		if r.Model != ModelPath {
			recs = append(recs, r)
			return nil
		}
		for i, p := range paths { // the same object written again (-reanalyse): keep the newer
			if p.Kind == r.Kind && p.TS == r.TS {
				paths = append(paths[:i:i], paths[i+1:]...)
				break
			}
		}
		paths = append(paths, r)
		return nil
	})
	c = &cached{size: size, recs: recs, paths: paths}
	x.files[path] = c
	return c, err
}

// hourOf is the start of the hour a sidecar covers (ns), or -1.
func hourOf(path string) int64 {
	day := filepath.Base(filepath.Dir(path))
	hour := strings.TrimSuffix(filepath.Base(path), ".vec")
	t, err := time.Parse("2006-01-02 15", day+" "+hour)
	if err != nil {
		return -1
	}
	return t.UnixNano()
}

// Matching a crop to its object's path. The crop was cut from a frame the
// tracker saw, but a path written later (when footage analysed before
// paths existed is gone over again) comes from a fresh run that may have
// sampled other frames, so match on the nearest sample rather than the
// same one: close in time, and the foot close to where the crop shows it.
const (
	matchWithin = 300 * time.Millisecond
	matchFoot   = 0.06 // of the frame
)

func matchPath(r Record, lists ...[]Record) []zone.Sample {
	fx, fy := zone.Foot(r.Box.X1, r.Box.Y1, r.Box.X2, r.Box.Y2)
	var best []zone.Sample
	bestD := math.Inf(1)
	for _, paths := range lists {
		for _, p := range paths {
			if p.Kind != r.Kind || len(p.Path) == 0 || r.TS < p.TS-int64(matchWithin) ||
				r.TS > p.Path[len(p.Path)-1].TS+int64(matchWithin) {
				continue
			}
			i := sort.Search(len(p.Path), func(i int) bool { return p.Path[i].TS >= r.TS })
			for _, j := range []int{i - 1, i} {
				if j < 0 || j >= len(p.Path) {
					continue
				}
				s := p.Path[j]
				if dt := s.TS - r.TS; dt > int64(matchWithin) || dt < -int64(matchWithin) {
					continue
				}
				if d := math.Hypot(float64(s.X-fx), float64(s.Y-fy)); d <= matchFoot && d < bestD {
					best, bestD = p.Path, d
				}
			}
		}
	}
	return best
}

// Forget drops cached files no longer on disk, so memory follows retention.
func (x *Index) Forget() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for p := range x.files {
		if _, err := os.Stat(p); err != nil {
			delete(x.files, p)
		}
	}
}

// Paths returns the camera's object paths that overlap [from, to], oldest
// first. The records are shared: read them, never change them.
func (x *Index) Paths(camera string, from, to int64) ([]Record, error) {
	var out []Record
	for _, path := range Files(x.Store, camera, from-int64(time.Hour), to) {
		c, err := x.load(path)
		if err != nil {
			return nil, err
		}
		for _, p := range c.paths {
			if len(p.Path) > 0 && p.TS <= to && p.Path[len(p.Path)-1].TS >= from {
				out = append(out, p)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// SkipIgnored wraps a filter (nil: pass everything) so that crops of
// objects whose path stayed in the ignore zones of their camera fail (see
// zone.Ignorable). Crops without a path go on to the filter.
func SkipIgnored(inner Filter, at ZonesAt) Filter {
	return func(cam string, r Record, path []zone.Sample) Verdict {
		if zone.Ignorable(at(cam, r.TS), path) {
			return Fail
		}
		if inner == nil {
			return Pass
		}
		return inner(cam, r, path)
	}
}

// StoreZones reads the zone histories and night logs of cameras from the
// store, for ZonesAt.
func StoreZones(s tsv.Store, cameras []string) (ZonesAt, error) {
	hs := map[string]zone.History{}
	ns := map[string]night.Log{}
	for _, cam := range cameras {
		h, err := zone.LoadHistory(s, cam)
		if err != nil {
			return nil, err
		}
		n, err := night.Load(s, cam)
		if err != nil {
			return nil, err
		}
		hs[cam], ns[cam] = h, n
	}
	return func(cam string, ts int64) []zone.Zone {
		return hs[cam].ActiveAt(ts, func(z zone.Zone, ts int64) bool { return ns[cam].Applies(z.Name, ts) })
	}, nil
}
