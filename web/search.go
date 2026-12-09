package web

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/search"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Embedder turns text into a vector comparable with the crops tsvdetect
// stores (see package clip; tsvctl serve loads it on first use). The
// server passes it search.Prompt of what was typed.
type Embedder interface {
	Embed(text string) ([]float32, error)
}

// Search limits.
const (
	MaxQuery         = 200 // bytes of description
	MaxSearchResults = 100
)

// Result is one search answer: the crop that matched best, and the event
// it belongs to (nil if that event is gone or hidden).
type Result struct {
	Cam   string  `json:"cam"`
	T     int64   `json:"t"` // when the crop was seen
	Kind  string  `json:"kind"`
	Score float32 `json:"score"` // cosine similarity; only the order means much
	Crop  string  `json:"crop"`  // URL of the crop's JPEG
	Event *Event  `json:"event,omitempty"`
}

func (s *server) searchHandler(w http.ResponseWriter, r *http.Request) {
	if s.embedder == nil {
		http.Error(w, "search is not set up on this server", http.StatusNotImplemented)
		return
	}
	q := r.URL.Query()
	text := strings.TrimSpace(q.Get("q"))
	if text == "" || len(text) > MaxQuery {
		http.Error(w, "q: a description of at most 200 bytes", http.StatusBadRequest)
		return
	}
	var cams []string
	if q.Get("cam") != "" {
		cam, err := s.camera(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cams = []string{cam}
	} else {
		var err error
		if cams, err = s.store.Cameras(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	from, to := int64(0), time.Now().UnixNano()
	var err error
	if q.Get("from") != "" {
		if from, err = msParam(r, "from"); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if q.Get("to") != "" {
		if to, err = msParam(r, "to"); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	var kinds uint64
	if k := q.Get("kind"); k != "" {
		if kinds, err = tsv.ParseKinds(k); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	limit := 30
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 1 {
			http.Error(w, "limit: a positive number", http.StatusBadRequest)
			return
		}
		limit = min(limit, MaxSearchResults)
	}
	withHidden := q.Get("hidden") == "1"

	// Read the description for a zone phrase ("across my drive") and a
	// kind ("van"), unless parse=0. What the request sets itself wins.
	zoneName, how := q.Get("zone"), q.Get("how")
	understood := map[string]string{}
	if q.Get("parse") != "0" {
		names, err := zone.Names(s.store, cams)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		u := search.Understand(text, names)
		text = u.Text
		understood["text"] = u.Text
		if zoneName == "" && u.Zone != "" {
			zoneName, understood["zone"] = u.Zone, u.Zone
			if how == "" {
				how, understood["how"] = string(u.How), string(u.How)
			}
		}
		if kinds == 0 && u.Kind != 0 {
			kinds, understood["kind"] = u.Kind.Bit(), u.Kind.String()
		}
	}
	var where search.Filter
	rule, err := zone.ParseRule(how, q.Get("stay"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if zoneName != "" {
		zs, err := zone.Lookup(s.store, cams, zoneName)
		if errors.Is(err, zone.ErrNoZone) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cams = cams[:0]
		for c := range zs {
			cams = append(cams, c)
		}
		at, err := search.StoreZones(s.store, cams)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		where = search.ZoneFilter(at, zoneName, rule)
	} else if q.Get("ignored") != "1" {
		// Leave out what stayed in ignore zones (traffic on the road),
		// as they were in force at the time.
		anyIgnore := false
		for _, cam := range cams {
			h, err := zone.LoadHistory(s.store, cam)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			anyIgnore = anyIgnore || h.AnyIgnore()
		}
		if anyIgnore {
			at, err := search.StoreZones(s.store, cams)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			where = search.SkipIgnored(nil, at)
		}
	}

	vec, err := s.embedder.Embed(search.Prompt(text))
	if err != nil {
		http.Error(w, "search: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	// Hidden events are dropped after ranking, so ask for spares.
	hits, seen, err := s.index.Query(cams, from, to, kinds, where, vec, limit*2)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]Result, 0, limit)
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		res := Result{Cam: h.Camera, T: ms(h.TS), Kind: h.Kind.String(), Score: h.Similarity,
			Crop: "crop?cam=" + h.Camera + "&t=" + strconv.FormatInt(ms(h.TS), 10) + "&o=" + strconv.FormatInt(h.Offset, 10)}
		if h.Event != 0 {
			c, hidden, ok := s.eventAt(h.Camera, h.Event, h.Kind, h.TS)
			if hidden && !withHidden {
				continue
			}
			if ok {
				e := s.event(c, hidden)
				res.Event = &e
			}
		}
		out = append(out, res)
	}
	writeJSON(w, map[string]any{"results": out,
		"searched": map[string]int64{"crops": int64(seen.Crops), "oldest": ms(seen.Oldest), "newest": ms(seen.Newest),
			"unchecked": int64(seen.Unchecked)}, "understood": understood})
}

// eventAt finds the detector's event starting at start, shown or hidden.
func (s *server) eventAt(cam string, start int64, kind tsv.Kind, seen int64) (c tsv.Clip, hidden, ok bool) {
	for _, deleted := range []bool{false, true} {
		clips, _, err := s.store.Find(tsv.Query{Cameras: []string{cam}, Kinds: kind.Bit(),
			From: start, To: max(seen, start) + int64(time.Minute), Deleted: deleted})
		if err != nil {
			return c, false, false
		}
		for _, cl := range clips {
			if cl.Start == start && cl.Annotated {
				return cl, deleted, true
			}
		}
	}
	return c, false, false
}

// crop serves the JPEG of one search result.
func (s *server) crop(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := msParam(r, "t")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	off, err := strconv.ParseInt(r.URL.Query().Get("o"), 10, 64)
	if err != nil || off < 0 {
		http.Error(w, "o: a file offset", http.StatusBadRequest)
		return
	}
	rec, err := search.ReadAt(search.Path(s.store, cam, t), off)
	if err != nil || ms(rec.TS) != ms(t) {
		if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, search.ErrNoRecord) {
			http.Error(w, "no such crop", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sendJPEG(w, rec.JPEG)
}
