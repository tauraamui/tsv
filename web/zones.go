package web

import (
	"log"
	"net/http"
	"strings"
	"time"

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
