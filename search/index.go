package search

import (
	"os"
	"sort"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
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
	size int64 // bytes read so far
	recs []Record
}

// Hit is the best-matching crop of one event.
type Hit struct {
	Camera     string
	Path       string // sidecar holding the crop
	Record            // JPEG and Vec not loaded
	Similarity float32
}

// Searched is what a query looked through: crops in range, and the
// earliest and latest frame among them (0 if none).
type Searched struct {
	Crops          int
	Oldest, Newest int64
}

// Query ranks the events of cameras in [from, to] (by frame time) against
// the normalised query vector q and returns at most limit, best first,
// one hit per event: its closest crop. kinds 0 means every kind.
func (x *Index) Query(cameras []string, from, to int64, kinds uint64, q []float32, limit int) ([]Hit, Searched, error) {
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
		for _, path := range Files(x.Store, cam, from, to) {
			recs, err := x.load(path)
			if err != nil {
				return nil, seen, err
			}
			for _, r := range recs {
				if r.TS < from || r.TS > to || r.Model != x.Model || (kinds != 0 && kinds&r.Kind.Bit() == 0) {
					continue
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
// last call. Files that vanished (retention) are dropped.
func (x *Index) load(path string) ([]Record, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.files == nil {
		x.files = map[string]*cached{}
	}
	st, err := os.Stat(path)
	if err != nil {
		delete(x.files, path)
		return nil, nil
	}
	c := x.files[path]
	if c == nil || st.Size() < c.size {
		c = &cached{}
		x.files[path] = c
	}
	if st.Size() == c.size {
		return c.recs, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c.size, err = Read(f, c.size, true, func(r Record) error {
		c.recs = append(c.recs, r)
		return nil
	})
	return c.recs, err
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
