package web

import (
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/search"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// zonesJSON is what GET and POST /api/zones return: the current zones (all
// the live overlays read), when they started, and every set, oldest first.
func zonesJSON(h zone.History) map[string]any {
	cur := h.Current()
	if cur == nil {
		cur = []zone.Zone{}
	}
	sets := make([]zone.Set, len(h))
	for i, set := range h {
		sets[i] = set
		if sets[i].Zones == nil {
			sets[i].Zones = []zone.Zone{}
		}
	}
	return map[string]any{"zones": cur, "from": h.Latest(), "sets": sets}
}

// zones (GET /api/zones?cam=) lists the camera's zones.
func (s *server) zones(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h, err := zone.LoadHistory(s.store, cam)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, zonesJSON(h))
}

// saveZones (POST /api/zones) changes the camera's zones; the audit log
// keeps every version. {"cam", "zones"} replaces the current set;
// with "set": ms, the set that starts then instead (0: the first);
// with "from": ms, the zones start a new set then, for a camera moved at
// that time, and footage from before keeps the zones it had;
// with "merge": true and "set", that set is removed and the one before it
// carries on in its place.
func (s *server) saveZones(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cam   string
		Zones []zone.Zone
		Set   *int64
		From  int64
		Merge bool
	}
	u, ok := s.writeRequest(w, r, &req)
	if !ok {
		return
	}
	if err := s.checkCam(req.Cam); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.From > time.Now().Add(time.Minute).UnixMilli() {
		http.Error(w, "zones cannot start in the future", http.StatusBadRequest)
		return
	}
	s.zoneMu.Lock()
	h, err := zone.LoadHistory(s.store, req.Cam)
	if err != nil {
		s.zoneMu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	action := "zones"
	var set int64
	switch {
	case req.Merge:
		if req.Set == nil {
			err = errors.New("merge needs the set's start")
			break
		}
		set, action = *req.Set, "zones merge"
		h, err = h.Merge(set)
	case req.From > 0:
		set, action = req.From, "zones from"
		h = h.Start(req.From, req.Zones)
	default:
		set = h.Latest()
		if req.Set != nil {
			set = *req.Set
		}
		if len(h) > 0 && !h.Has(set) {
			err = zone.ErrNoSet
			break
		}
		h = h.Replace(set, req.Zones)
	}
	if err == nil {
		err = zone.SaveHistory(s.store, req.Cam, h)
	}
	s.zoneMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	zs := req.Zones
	if req.Merge {
		zs = nil
	} else if zs == nil {
		zs = []zone.Zone{}
	}
	names := make([]string, len(zs))
	for i, z := range zs {
		names[i] = z.Name
	}
	e := Entry{Time: time.Now().UTC().Truncate(time.Second), User: u.Login, Name: u.Name, Action: action,
		Cam: req.Cam, Zones: zs, Set: set}
	if err := s.audit.add(e); err != nil {
		log.Printf("audit log: %v", err)
	}
	log.Printf("%s %s %s (set from %d): %s", u.Login, action, req.Cam, set, strings.Join(names, ", "))
	writeJSON(w, zonesJSON(h))
}

// ignorer judges a camera's events against its ignore zones (see
// zone.Ignorable), as they were drawn at the time, from the paths the
// detector recorded.
type ignorer struct {
	zones search.ZonesAt
	cam   string
	paths []search.Record
}

// ignorer is nil when the camera has never had ignore zones.
func (s *server) ignorer(cam string, from, to int64) (*ignorer, error) {
	h, err := zone.LoadHistory(s.store, cam)
	if err != nil {
		return nil, err
	}
	if !h.AnyIgnore() {
		return nil, nil
	}
	at, err := search.StoreZones(s.store, []string{cam})
	if err != nil {
		return nil, err
	}
	ps, err := s.index.Paths(cam, from, to)
	if err != nil {
		return nil, err
	}
	return &ignorer{zones: at, cam: cam, paths: ps}, nil
}

// ignored reports whether every object seen in a clip stayed in the
// ignore zones. A detector event's objects are the paths filed under it
// (or, failing that, those of its kind during it); a motion event's are
// every path during it. A clip with no objects to judge, and a bookmark,
// is never ignored.
func (ig *ignorer) ignored(c tsv.Clip) bool {
	if ig == nil || c.Kind == tsv.KindManual {
		return false
	}
	during := func(p search.Record) bool { return p.TS <= c.End && p.Path[len(p.Path)-1].TS >= c.Start }
	var objs []search.Record
	if c.Annotated {
		for _, p := range ig.paths {
			if p.Kind == c.Kind && p.Event == c.Start {
				objs = append(objs, p)
			}
		}
		if len(objs) == 0 {
			for _, p := range ig.paths {
				if p.Kind == c.Kind && during(p) {
					objs = append(objs, p)
				}
			}
		}
	} else {
		for _, p := range ig.paths {
			if during(p) {
				objs = append(objs, p)
			}
		}
	}
	for _, p := range objs {
		if !zone.Ignorable(ig.zones(ig.cam, p.TS), p.Path) {
			return false
		}
	}
	return len(objs) > 0
}

// MaxPaths is the longest span /api/paths covers in one call.
const MaxPaths = time.Hour

// paths (GET /api/paths?cam=&from=&to=) lists the paths of the objects
// seen between from and to, for the page to draw over the video.
func (s *server) paths(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	from, err := msParam(r, "from")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	to, err := msParam(r, "to")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if to <= from || to-from > int64(MaxPaths) {
		http.Error(w, "to must be after from, at most an hour on", http.StatusBadRequest)
		return
	}
	at, err := search.StoreZones(s.store, []string{cam})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ps, err := s.index.Paths(cam, from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type path struct {
		Kind    string       `json:"kind"`
		Event   int64        `json:"event,omitempty"`
		Ignored bool         `json:"ignored,omitempty"`
		Pts     [][3]float64 `json:"pts"`
	}
	round := func(f float32) float64 { return math.Round(float64(f)*1e3) / 1e3 }
	out := make([]path, 0, len(ps))
	for _, p := range ps {
		q := path{Kind: p.Kind.String(), Ignored: zone.Ignorable(at(cam, p.TS), p.Path), Pts: make([][3]float64, len(p.Path))}
		if p.Event != 0 {
			q.Event = ms(p.Event)
		}
		for i, x := range p.Path {
			q.Pts[i] = [3]float64{float64(ms(x.TS)), round(x.X), round(x.Y)}
		}
		out = append(out, q)
	}
	writeJSON(w, map[string]any{"paths": out})
}
