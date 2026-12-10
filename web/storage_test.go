package web

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

func TestStorage(t *testing.T) {
	s := testStore(t)
	os.WriteFile(filepath.Join(s.Root, "cam1", "zones.json"), []byte("[]"), 0o644)
	os.WriteFile(filepath.Join(s.Root, "cam1", "2026-12-05", "12.vec"), make([]byte, 100), 0o644)
	pol := tsv.Retention{Retain: 48 * time.Hour, MinFree: 5 << 30, Sweep: 1,
		Removed: []tsv.Removal{{Hour: t0.Add(-time.Hour).UnixMilli(), Bytes: 42, At: 2, Why: "age"}}}
	if err := s.WriteRetention("cam1", pol); err != nil {
		t.Fatal(err)
	}
	h := Handler(s, Options{})
	var got storageJSON
	// Recorded time of an old hour is counted in the background: ask
	// until it is in.
	for i := 0; ; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/storage", nil))
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		got = storageJSON{}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Cams) == 1 && len(got.Cams[0].Hours) == 1 && got.Cams[0].Hours[0][3] >= 0 {
			break
		}
		if i == 100 {
			t.Fatalf("recorded time never counted: %+v", got.Cams)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got.Disk.Total == 0 || got.Disk.Avail == 0 {
		t.Errorf("disk %+v", got.Disk)
	}
	c := got.Cams[0]
	info, _ := os.Stat(s.Path("cam1", t0.UnixNano()))
	if c.Bytes != info.Size() || c.Search != 100 {
		t.Errorf("bytes %d search %d, want %d 100", c.Bytes, c.Search, info.Size())
	}
	if c.Other == 0 {
		t.Error("zones.json and storage.json not counted as other")
	}
	hr := c.Hours[0]
	if hr[0] != t0.UnixMilli() || hr[1] != info.Size() || hr[2] != 100 {
		t.Errorf("hour %v", hr)
	}
	if hr[3] < 598 || hr[3] > 600 { // 10 minutes
		t.Errorf("recorded %d s, want 600", hr[3])
	}
	if c.Policy == nil || c.Policy.Retain != pol.Retain || len(c.Policy.Removed) != 1 || c.Policy.Removed[0].Why != "age" {
		t.Errorf("policy %+v", c.Policy)
	}
}
