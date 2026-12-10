package web

import (
	"io/fs"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

// storageJSON is /api/storage: the store's disk and what each camera keeps
// on it. Sizes are bytes, times Unix ms.
type storageJSON struct {
	Now    int64        `json:"now"`
	Root   string       `json:"root"`
	Disk   diskJSON     `json:"disk"`
	Thumbs int64        `json:"thumbs"` // the page's thumbnail cache (elsewhere, not on Disk)
	Cams   []camStorage `json:"cams"`
}

type diskJSON struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`  // by everything, the store included
	Avail int64 `json:"avail"` // free to the recorder (root's reserve left out)
}

type camStorage struct {
	Cam    string `json:"cam"`
	Bytes  int64  `json:"bytes"`  // footage (.tsv)
	Search int64  `json:"search"` // the detector's search crops (.vec)
	Other  int64  `json:"other"`  // zones, night log, ...
	// Hours: [start, footage bytes, search bytes, seconds recorded], oldest
	// first; seconds is -1 while it is still being counted (ask again).
	Hours  [][4]int64     `json:"hours"`
	Policy *tsv.Retention `json:"policy,omitempty"` // nil: its recorder has not said
}

// hourSecs caches how much of a closed hour file was recorded, by path.
type hourSecs struct {
	mu      sync.Mutex
	m       map[string]secsEntry
	queued  map[string]bool
	todo    []secsJob
	running bool
}

type secsJob struct {
	cam, p string
	info   fs.FileInfo
	t      time.Time
}

type secsEntry struct {
	size int64
	mod  time.Time
	secs int64
}

func (s *server) storage(w http.ResponseWriter, r *http.Request) {
	cams, err := s.store.Cameras()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := storageJSON{Now: time.Now().UnixMilli(), Root: s.store.Root, Disk: diskUsage(s.store.Root), Cams: []camStorage{}}
	if s.thumbDir != "" {
		out.Thumbs = dirSize(s.thumbDir)
	}
	for _, cam := range cams {
		cs := camStorage{Cam: cam, Hours: [][4]int64{}}
		hours := map[int64]*[4]int64{}
		root := filepath.Join(s.store.Root, cam)
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			size := info.Size()
			ext := filepath.Ext(p)
			if filepath.Dir(p) == root || (ext != ".tsv" && ext != ".vec") {
				cs.Other += size
				return nil
			}
			day := filepath.Base(filepath.Dir(p))
			t, err := time.Parse("2006-01-02 15", day+" "+strings.TrimSuffix(filepath.Base(p), ext))
			if err != nil {
				cs.Other += size
				return nil
			}
			h := hours[t.UnixMilli()]
			if h == nil {
				h = &[4]int64{t.UnixMilli(), 0, 0, 0}
				hours[t.UnixMilli()] = h
			}
			if ext == ".vec" {
				h[2] += size
				cs.Search += size
				return nil
			}
			h[1] += size
			cs.Bytes += size
			h[3] = s.recorded(cam, p, info, t)
			return nil
		})
		for _, h := range hours {
			cs.Hours = append(cs.Hours, *h)
		}
		sort.Slice(cs.Hours, func(i, j int) bool { return cs.Hours[i][0] < cs.Hours[j][0] })
		if pol, ok, err := s.store.ReadRetention(cam); err == nil && ok {
			cs.Policy = &pol
		}
		out.Cams = append(out.Cams, cs)
	}
	writeJSON(w, out)
}

// recorded is how many seconds of the hour starting at t the file at p
// holds, or -1 while that is still being counted: it reads every chunk's
// preamble, a minute's work for a fortnight on a cold disk, so it is done
// in the background and remembered for files no longer being written.
func (s *server) recorded(cam, p string, info fs.FileInfo, t time.Time) int64 {
	h := &s.secs
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.m[p]; ok && e.size == info.Size() && e.mod.Equal(info.ModTime()) {
		return e.secs
	}
	if time.Since(t) < 2*time.Hour {
		// The hour being written, or the one before: cheap while cached
		// by the recorder's own writes, and it changes, so count it now.
		h.mu.Unlock()
		n := countRecorded(s.store, cam, t)
		h.mu.Lock()
		return n
	}
	if h.queued == nil {
		h.queued = map[string]bool{}
	}
	if !h.queued[p] {
		h.queued[p] = true
		h.todo = append(h.todo, secsJob{cam, p, info, t})
		if !h.running {
			h.running = true
			go s.countQueued()
		}
	}
	return -1
}

func (s *server) countQueued() {
	h := &s.secs
	for {
		h.mu.Lock()
		if len(h.todo) == 0 {
			h.running = false
			h.mu.Unlock()
			return
		}
		j := h.todo[len(h.todo)-1] // newest first: the top of the page
		h.todo = h.todo[:len(h.todo)-1]
		h.mu.Unlock()
		n := countRecorded(s.store, j.cam, j.t)
		h.mu.Lock()
		if h.m == nil {
			h.m = map[string]secsEntry{}
		}
		h.m[j.p] = secsEntry{j.info.Size(), j.info.ModTime(), n}
		delete(h.queued, j.p)
		h.mu.Unlock()
	}
}

func countRecorded(store tsv.Store, cam string, t time.Time) int64 {
	from := t.UnixNano()
	spans, err := store.Coverage(cam, from, from+int64(time.Hour)-1)
	if err != nil {
		return 0
	}
	var n int64
	for _, sp := range spans {
		n += sp.End - sp.Start
	}
	return (n + int64(time.Second)/2) / int64(time.Second)
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
