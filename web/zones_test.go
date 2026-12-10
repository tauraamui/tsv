package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/night"
	"git.catkin.dev/tauraamui/tsv/search"
	"git.catkin.dev/tauraamui/tsv/zone"
)

func TestZones(t *testing.T) {
	store := testStore(t)
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	f := &fakeEmbedder{}
	h := Handler(store, Options{AuditLog: logPath, Writers: []string{"local"}, Search: f})

	if w := get(t, h, "/api/zones?cam=cam1"); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"from":0,"sets":[],"zones":[]}` {
		t.Errorf("no zones: %d %s", w.Code, w.Body.String())
	}
	if w := get(t, h, "/api/zones?cam=../x"); w.Code != http.StatusBadRequest {
		t.Errorf("bad camera: %d", w.Code)
	}

	// The bottom half of the frame is the drive.
	drive := `{"cam":"cam1","zones":[{"name":"drive","poly":[[0,0.5],[1,0.5],[1,1],[0,1]],"color":"#e8a33d"}]}`
	if w := post(t, h, "/api/zones", drive, "Tailscale-User-Login", "eve@example.com"); w.Code != http.StatusForbidden {
		t.Errorf("save by a viewer: %d", w.Code)
	}
	for _, bad := range []string{
		`{"cam":"cam1","zones":[{"name":"drive","poly":[[0,0.5],[1,0.5]]}]}`,
		`{"cam":"nope","zones":[]}`,
	} {
		if w := post(t, h, "/api/zones", bad); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	if w := post(t, h, "/api/zones", drive); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	var got struct{ Zones []zone.Zone }
	json.Unmarshal(get(t, h, "/api/zones?cam=cam1").Body.Bytes(), &got)
	if len(got.Zones) != 1 || got.Zones[0].Name != "drive" || len(got.Zones[0].Poly) != 4 {
		t.Fatalf("zones %+v", got)
	}
	if b, _ := os.ReadFile(logPath); !strings.Contains(string(b), `"action":"zones"`) || !strings.Contains(string(b), `"poly"`) {
		t.Errorf("audit log: %s", b)
	}

	// Two events: a person on the drive (feet low in the frame) and one on
	// the pavement above it, whose crop is the closer match.
	a := t0.Add(time.Minute).UnixNano()
	b := t0.Add(3 * time.Minute).UnixNano()
	for _, start := range []int64{a, b} {
		if _, err := store.Annotate(tsv.Annotation{Camera: "cam1", Kind: tsv.KindPerson, Confidence: 0.9,
			Start: start, End: start + 10e9, Preroll: 3 * time.Second}); err != nil {
			t.Fatal(err)
		}
	}
	rec := func(ts, event int64, box search.Box, v []float32) search.Record {
		return search.Record{TS: ts, Event: event, Kind: tsv.KindPerson, Model: search.ModelMobileCLIPS2,
			Box: box, Vec: v, JPEG: []byte("j")}
	}
	onDrive := search.Box{X1: 0.4, Y1: 0.3, X2: 0.5, Y2: 0.8}
	above := search.Box{X1: 0.4, Y1: 0.1, X2: 0.5, Y2: 0.45} // reaches down near the drive, feet outside it
	if err := search.Append(search.Path(store, "cam1", a), rec(a+1e9, a, onDrive, unit(1)),
		rec(b+1e9, b, above, unit(0))); err != nil {
		t.Fatal(err)
	}
	var r struct {
		Results  []Result
		Searched struct{ Crops int }
	}
	w := get(t, h, "/api/search?q=pink&zone=Drive")
	if w.Code != 200 {
		t.Fatalf("zone search: %d %s", w.Code, w.Body.String())
	}
	json.Unmarshal(w.Body.Bytes(), &r)
	if len(r.Results) != 1 || r.Results[0].Event == nil || r.Results[0].Event.Start != a/1e6 || r.Searched.Crops != 1 {
		t.Errorf("zone search %+v", r)
	}
	if w := get(t, h, "/api/search?q=pink&zone=garden"); w.Code != http.StatusBadRequest {
		t.Errorf("unknown zone: %d", w.Code)
	}
	// The person on the drive walked down it and out of shot: a crossing.
	// The other has no path, so cannot be judged.
	var walk []zone.Sample
	for i := 0; i <= 6; i++ {
		walk = append(walk, zone.Sample{TS: a + int64(i)*250e6, X: 0.45, Y: 0.4 + 0.1*float32(i)})
	}
	if err := search.Append(search.Path(store, "cam1", a), search.Record{TS: a, Event: a, Kind: tsv.KindPerson,
		Model: search.ModelPath, Path: walk}); err != nil {
		t.Fatal(err)
	}
	var rc struct {
		Results  []Result
		Searched struct{ Crops, Unchecked int }
	}
	w = get(t, h, "/api/search?q=pink&zone=drive&how=cross")
	json.Unmarshal(w.Body.Bytes(), &rc)
	if w.Code != 200 || len(rc.Results) != 1 || rc.Results[0].Event.Start != a/1e6 || rc.Searched.Unchecked != 1 {
		t.Errorf("crossed: %d %+v", w.Code, rc)
	}
	rc.Results = nil
	json.Unmarshal(get(t, h, "/api/search?q=pink&zone=drive&how=stay&stay=5").Body.Bytes(), &rc)
	if len(rc.Results) != 0 {
		t.Errorf("stayed 5 s: %+v", rc.Results)
	}
	for _, u := range []string{"/api/search?q=pink&zone=drive&how=near", "/api/search?q=pink&zone=drive&how=stay&stay=x"} {
		if w := get(t, h, u); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", u, w.Code)
		}
	}
	// The same, typed: the zone phrase and the kind come from the words.
	var ru struct {
		Results    []Result
		Understood map[string]string
	}
	json.Unmarshal(get(t, h, "/api/search?q=pink+person+walking+across+the+drive").Body.Bytes(), &ru)
	if len(ru.Results) != 1 || ru.Understood["zone"] != "drive" || ru.Understood["how"] != "cross" ||
		ru.Understood["kind"] != "person" || f.asked[len(f.asked)-1] != "a photo of pink person walking" {
		t.Errorf("typed: %+v, asked %q", ru, f.asked[len(f.asked)-1])
	}
	// Menus win: how=stay from the request, not cross from the words.
	ru.Results, ru.Understood = nil, nil
	json.Unmarshal(get(t, h, "/api/search?q=person+walking+across+the+drive&zone=drive&how=stay").Body.Bytes(), &ru)
	if len(ru.Results) != 0 || ru.Understood["zone"] != "" {
		t.Errorf("menus: %+v", ru)
	}
	// parse=0: the words as typed, no zone.
	ru.Results, ru.Understood = nil, nil
	json.Unmarshal(get(t, h, "/api/search?q=person+walking+across+the+drive&parse=0").Body.Bytes(), &ru)
	if len(ru.Results) != 2 || len(ru.Understood) != 0 || f.asked[len(f.asked)-1] != "a photo of person walking across the drive" {
		t.Errorf("parse=0: %+v, asked %q", ru, f.asked[len(f.asked)-1])
	}
	// The other person only walked along the pavement above the drive;
	// mark the pavement an ignore zone and they drop out.
	var pave []zone.Sample
	for i := 0; i <= 8; i++ {
		pave = append(pave, zone.Sample{TS: b + int64(i)*250e6, X: 0.2 + 0.05*float32(i), Y: 0.45})
	}
	if err := search.Append(search.Path(store, "cam1", b), search.Record{TS: b, Event: b, Kind: tsv.KindPerson,
		Model: search.ModelPath, Path: pave}); err != nil {
		t.Fatal(err)
	}
	withPave := `{"cam":"cam1","zones":[{"name":"drive","poly":[[0,0.5],[1,0.5],[1,1],[0,1]]},
		{"name":"pavement","poly":[[0,0.4],[1,0.4],[1,0.5],[0,0.5]],"ignore":true}]}`
	if w := post(t, h, "/api/zones", withPave); w.Code != 200 {
		t.Fatalf("save with an ignore zone: %d %s", w.Code, w.Body.String())
	}
	ignored := map[int64]bool{}
	for _, e := range dayEvents(t, h, false) {
		ignored[e.Start] = e.Ignored
	}
	if !ignored[b/1e6] || ignored[a/1e6] {
		t.Errorf("ignored flags: %v (a %d, b %d)", ignored, a/1e6, b/1e6)
	}
	var ri struct{ Results []Result }
	json.Unmarshal(get(t, h, "/api/search?q=pink").Body.Bytes(), &ri)
	if len(ri.Results) != 1 || ri.Results[0].Event.Start != a/1e6 {
		t.Errorf("ignored person still searched: %+v", ri.Results)
	}
	ri.Results = nil
	json.Unmarshal(get(t, h, "/api/search?q=pink&ignored=1").Body.Bytes(), &ri)
	if len(ri.Results) != 2 {
		t.Errorf("ignored=1: %+v", ri.Results)
	}
	ri.Results = nil
	json.Unmarshal(get(t, h, "/api/search?q=pink&zone=pavement").Body.Bytes(), &ri)
	if len(ri.Results) != 2 { // both were on the pavement: the walker started there
		t.Errorf("searching the ignore zone itself: %+v", ri.Results)
	}
	json.Unmarshal(get(t, h, "/api/search?q=pink&ignored=1").Body.Bytes(), &r)
	if len(r.Results) != 2 || r.Results[0].Event.Start != b/1e6 {
		t.Errorf("without zone %+v", r.Results)
	}

	// Both paths, for drawing: times in ms, the pavement walker flagged.
	var rp struct {
		Paths []struct {
			Kind    string
			Event   int64
			Ignored bool
			Pts     [][3]float64
		}
	}
	lo, hi := min(a, b)/1e6-1000, max(a, b)/1e6+5000
	if w := get(t, h, fmt.Sprintf("/api/paths?cam=cam1&from=%d&to=%d", lo, hi)); w.Code != 200 {
		t.Fatalf("paths: %d %s", w.Code, w.Body.String())
	} else {
		json.Unmarshal(w.Body.Bytes(), &rp)
	}
	if len(rp.Paths) != 2 {
		t.Fatalf("paths: %+v", rp.Paths)
	}
	for _, p := range rp.Paths {
		pave := p.Event == b/1e6
		if p.Kind != "person" || p.Ignored != pave || int64(p.Pts[0][0]) != p.Event || len(p.Pts) != map[bool]int{true: 9, false: 7}[pave] {
			t.Errorf("path %+v", p)
		}
	}
	if w := get(t, h, fmt.Sprintf("/api/paths?cam=cam1&from=%d&to=%d", lo, lo+2*3600e3)); w.Code != http.StatusBadRequest {
		t.Errorf("two hours of paths: %d", w.Code)
	}

	// The camera is moved between the two walks, and the zones redrawn
	// for the new view with no pavement: the first walk keeps the zones it
	// had, the second gets the new ones.
	moved := (a + b) / 2 / 1e6
	if w := post(t, h, "/api/zones", fmt.Sprintf(`{"cam":"cam1","from":%d,"zones":[{"name":"drive","poly":[[0,0.6],[1,0.6],[1,1],[0,1]]}]}`, moved)); w.Code != 200 {
		t.Fatalf("zones from the move: %d %s", w.Code, w.Body.String())
	}
	var zr struct {
		Zones []zone.Zone
		From  int64
		Sets  []zone.Set
	}
	json.Unmarshal(get(t, h, "/api/zones?cam=cam1").Body.Bytes(), &zr)
	if len(zr.Zones) != 1 || zr.From != moved || len(zr.Sets) != 2 || zr.Sets[0].From != 0 || len(zr.Sets[0].Zones) != 2 || zr.Sets[1].From != moved {
		t.Fatalf("after the move: %+v", zr)
	}
	ignored = map[int64]bool{}
	for _, e := range dayEvents(t, h, false) {
		ignored[e.Start] = e.Ignored
	}
	if ignored[b/1e6] || ignored[a/1e6] {
		t.Errorf("after the move, the second walk is on no pavement: %v", ignored)
	}
	ri.Results = nil
	json.Unmarshal(get(t, h, "/api/search?q=pink&zone=pavement").Body.Bytes(), &ri)
	if len(ri.Results) != 1 || ri.Results[0].Event.Start != a/1e6 {
		t.Errorf("the pavement only existed before the move: %+v", ri.Results)
	}
	// Editing the earlier set by its start, then merging the new one away.
	if w := post(t, h, "/api/zones", `{"cam":"cam1","set":0,"zones":[{"name":"pavement","poly":[[0,0.4],[1,0.4],[1,0.5],[0,0.5]],"ignore":true}]}`); w.Code != 200 {
		t.Fatalf("edit the earlier set: %d %s", w.Code, w.Body.String())
	}
	if w := post(t, h, "/api/zones", `{"cam":"cam1","set":12345,"zones":[]}`); w.Code != http.StatusBadRequest {
		t.Errorf("a set that does not exist: %d", w.Code)
	}
	if w := post(t, h, "/api/zones", fmt.Sprintf(`{"cam":"cam1","merge":true,"set":%d}`, moved)); w.Code != 200 {
		t.Fatalf("merge: %d %s", w.Code, w.Body.String())
	}
	json.Unmarshal(get(t, h, "/api/zones?cam=cam1").Body.Bytes(), &zr)
	if len(zr.Sets) != 1 || zr.Zones[0].Name != "pavement" || zr.From != 0 {
		t.Errorf("after merging: %+v", zr)
	}
	if w := post(t, h, "/api/zones", fmt.Sprintf(`{"cam":"cam1","from":%d,"zones":[]}`, time.Now().Add(time.Hour).UnixMilli())); w.Code != http.StatusBadRequest {
		t.Errorf("zones from the future: %d", w.Code)
	}
	// Night-only: the pavement walker is ignored only if it was dark.
	if w := post(t, h, "/api/zones", `{"cam":"cam1","zones":[{"name":"pavement","poly":[[0,0.4],[1,0.4],[1,0.5],[0,0.5]],"ignore":true,"night":true}]}`); w.Code != 200 {
		t.Fatalf("night-only zone: %d %s", w.Code, w.Body.String())
	}
	if w := post(t, h, "/api/zones", `{"cam":"cam1","zones":[{"name":"pavement","poly":[[0,0.4],[1,0.4],[1,0.5],[0,0.5]],"night":true}]}`); w.Code != http.StatusBadRequest {
		t.Errorf("night-only but not ignore: %d", w.Code)
	}
	ignoredB := func() bool {
		for _, e := range dayEvents(t, h, false) {
			if e.Start == b/1e6 {
				return e.Ignored
			}
		}
		return false
	}
	if ignoredB() {
		t.Error("ignored by a night-only zone by day (no night log)")
	}
	dark := night.Log{From: t0.UnixMilli(), Checked: t0.Add(time.Hour).UnixMilli(),
		Spans: [][2]int64{{b/1e6 - 60e3, b/1e6 + 60e3}}}
	if err := night.Save(store, "cam1", dark); err != nil {
		t.Fatal(err)
	}
	if !ignoredB() {
		t.Error("not ignored by a night-only zone in the dark")
	}
	var dd struct{ Night [][2]int64 }
	json.Unmarshal(get(t, h, fmt.Sprintf("/api/day?cam=cam1&from=%d&to=%d", msT(t0), msT(t0.Add(time.Hour)))).Body.Bytes(), &dd)
	if len(dd.Night) != 1 || dd.Night[0][0] != b/1e6-60e3 {
		t.Errorf("day's night spans: %v", dd.Night)
	}
	ri.Results = nil
	json.Unmarshal(get(t, h, "/api/search?q=pink").Body.Bytes(), &ri)
	if len(ri.Results) != 1 || ri.Results[0].Event.Start != a/1e6 {
		t.Errorf("night: ignored person still searched: %+v", ri.Results)
	}

	// The lights went off: nothing moving in the zone, so it stands down.
	dark.Watched = dark.Checked
	dark.Zones = map[string]night.ZoneLog{"pavement": {Still: [][2]int64{{b/1e6 - 30e3, b/1e6 + 30e3}}}}
	if err := night.Save(store, "cam1", dark); err != nil {
		t.Fatal(err)
	}
	if ignoredB() {
		t.Error("ignored by a night-only zone with nothing moving in it")
	}
	var ds struct{ Still map[string][][2]int64 }
	json.Unmarshal(get(t, h, fmt.Sprintf("/api/day?cam=cam1&from=%d&to=%d", msT(t0), msT(t0.Add(time.Hour)))).Body.Bytes(), &ds)
	if sp := ds.Still["pavement"]; len(sp) != 1 || sp[0][0] != b/1e6-30e3 {
		t.Errorf("day's still spans: %v", ds.Still)
	}

	if b, _ := os.ReadFile(logPath); !strings.Contains(string(b), `"action":"zones from"`) || !strings.Contains(string(b), fmt.Sprintf(`"set":%d`, moved)) {
		t.Errorf("audit log: %s", b)
	}
}
