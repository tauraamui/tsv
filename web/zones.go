package web

import (
	"log"
	"net/http"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/search"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// zones (GET /api/zones?cam=) lists the camera's zones.
func (s *server) zones(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	zs, err := zone.Load(s.store, cam)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if zs == nil {
		zs = []zone.Zone{}
	}
	writeJSON(w, map[string]any{"zones": zs})
}

// saveZones (POST /api/zones) takes {"cam", "zones": [...]} and replaces
// the camera's zones with them; the audit log keeps every version.
func (s *server) saveZones(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cam   string
		Zones []zone.Zone
	}
	u, ok := s.writeRequest(w, r, &req)
	if !ok {
		return
	}
	if err := s.checkCam(req.Cam); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.zoneMu.Lock()
	err := zone.Save(s.store, req.Cam, req.Zones)
	s.zoneMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Zones == nil {
		req.Zones = []zone.Zone{}
	}
	names := make([]string, len(req.Zones))
	for i, z := range req.Zones {
		names[i] = z.Name
	}
	e := Entry{Time: time.Now().UTC().Truncate(time.Second), User: u.Login, Name: u.Name, Action: "zones",
		Cam: req.Cam, Zones: req.Zones}
	if err := s.audit.add(e); err != nil {
		log.Printf("audit log: %v", err)
	}
	log.Printf("%s zones %s: %s", u.Login, req.Cam, strings.Join(names, ", "))
	writeJSON(w, map[string]any{"zones": req.Zones})
}

// ignorer judges a camera's events against its ignore zones (see
// zone.Ignorable), from the paths the detector recorded.
type ignorer struct {
	zones []zone.Zone
	paths []search.Record
}

// ignorer is nil when the camera has no ignore zones.
func (s *server) ignorer(cam string, from, to int64) (*ignorer, error) {
	zs, err := zone.Load(s.store, cam)
	if err != nil {
		return nil, err
	}
	if zs = zone.Ignoring(zs); len(zs) == 0 {
		return nil, nil
	}
	ps, err := s.index.Paths(cam, from, to)
	if err != nil {
		return nil, err
	}
	return &ignorer{zones: zs, paths: ps}, nil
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
		if !zone.Ignorable(ig.zones, p.Path) {
			return false
		}
	}
	return len(objs) > 0
}
