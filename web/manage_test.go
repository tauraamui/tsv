package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, h http.Handler, url, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", url, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func dayEvents(t *testing.T, h http.Handler, hidden bool) []Event {
	t.Helper()
	url := fmt.Sprintf("/api/day?cam=cam1&from=%d&to=%d", msT(t0.Add(-time.Hour)), msT(t0.Add(23*time.Hour)))
	if hidden {
		url += "&hidden=1"
	}
	var day struct{ Events []Event }
	if err := json.Unmarshal(get(t, h, url).Body.Bytes(), &day); err != nil {
		t.Fatal(err)
	}
	return day.Events
}

func TestManage(t *testing.T) {
	store := testStore(t)
	logPath := filepath.Join(t.TempDir(), "state", "audit.jsonl")
	opts := Options{AuditLog: logPath, Writers: []string{"alex@example.com", "local"}}
	h := Handler(store, opts)
	alex := []string{"Tailscale-User-Login", "alex@example.com", "Tailscale-User-Name", "Alex"}

	var me User
	json.Unmarshal(get(t, h, "/api/me").Body.Bytes(), &me)
	if me.Login != "local" || !me.CanWrite {
		t.Errorf("me without tailscale: %+v", me)
	}

	evs := dayEvents(t, h, false)
	if len(evs) != 1 || evs[0].ID == "" {
		t.Fatalf("events %+v", evs)
	}
	id := evs[0].ID
	req := fmt.Sprintf(`{"cam":"cam1","id":%q}`, id)

	// Refused: a login not in Writers, a form post, a cross-site page.
	if w := post(t, h, "/api/hide", req, "Tailscale-User-Login", "eve@example.com"); w.Code != http.StatusForbidden {
		t.Errorf("hide by a watcher: %d", w.Code)
	}
	if w := post(t, h, "/api/hide", req, "Content-Type", "application/x-www-form-urlencoded"); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("hide as a form: %d", w.Code)
	}
	if w := post(t, h, "/api/hide", req, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusForbidden {
		t.Errorf("cross-site hide: %d", w.Code)
	}
	if w := post(t, h, "/api/hide", `{"cam":"../x","id":"1.2.0"}`); w.Code != http.StatusBadRequest {
		t.Errorf("hide on an unknown camera: %d", w.Code)
	}
	if w := post(t, h, "/api/hide", `{"cam":"cam1","id":"1.2.0"}`); w.Code != http.StatusNotFound {
		t.Errorf("hide an unknown event: %d", w.Code)
	}

	if w := post(t, h, "/api/hide", req, alex...); w.Code != 200 {
		t.Fatalf("hide: %d %s", w.Code, w.Body.String())
	}
	if evs := dayEvents(t, h, false); len(evs) != 0 {
		t.Errorf("hidden event still listed: %+v", evs)
	}
	evs = dayEvents(t, h, true)
	if len(evs) != 1 || !evs[0].Hidden || evs[0].Last == nil || evs[0].Last.Name != "Alex" || evs[0].Last.Action != "hide" {
		t.Errorf("with hidden=1: %+v", evs)
	}
	// A second hide (the other phone) is not an error.
	if w := post(t, h, "/api/hide", req); w.Code != 200 {
		t.Errorf("hide again: %d %s", w.Code, w.Body.String())
	}
	if w := post(t, h, "/api/restore", req); w.Code != 200 {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if evs := dayEvents(t, h, false); len(evs) != 1 || evs[0].Last.Action != "restore" || evs[0].Last.Name != "local" {
		t.Errorf("after restore: %+v", evs)
	}

	// Bookmarks.
	at := msT(t0.Add(2 * time.Minute))
	w := post(t, h, "/api/bookmark", fmt.Sprintf(`{"cam":"cam1","t":%d,"note":" parcel "}`, at), alex...)
	if w.Code != 200 {
		t.Fatalf("bookmark: %d %s", w.Code, w.Body.String())
	}
	var bm Event
	json.Unmarshal(w.Body.Bytes(), &bm)
	if bm.Kind != "manual" || bm.Start != at || bm.End != at+10000 || bm.Note != "parcel" || bm.By != "Alex" {
		t.Errorf("bookmark %+v", bm)
	}
	if bm.Preroll > at-5000 || bm.Preroll < at-7000 {
		t.Errorf("bookmark preroll %d for %d", bm.Preroll, at)
	}
	if w := post(t, h, "/api/bookmark", fmt.Sprintf(`{"cam":"cam1","t":%d}`, msT(t0.Add(-time.Hour)))); w.Code != http.StatusNotFound {
		t.Errorf("bookmark with no footage: %d", w.Code)
	}

	// A restarted server reads notes and names back from the log.
	h = Handler(store, opts)
	evs = dayEvents(t, h, false)
	if len(evs) != 2 || evs[0].Kind != "manual" || evs[0].Note != "parcel" || evs[0].By != "Alex" {
		t.Errorf("after restart: %+v", evs)
	}
	if evs[1].Last == nil || evs[1].Last.Action != "restore" {
		t.Errorf("person event after restart: %+v", evs[1])
	}
}

func TestClipID(t *testing.T) {
	for _, bad := range []string{"", "1.2", "x.2.0", "1.2.3", "1.99999.0"} {
		if _, _, _, err := parseClipID(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
