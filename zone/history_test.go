package zone

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"git.catkin.dev/tauraamui/tsv"
)

// The camera is moved at 12:50: footage before keeps the zones drawn for
// the old view, footage after gets the new ones, and the live overlays
// (which read only "zones") see the new ones.
func TestHistory(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	os.MkdirAll(filepath.Join(s.Root, "cam1"), 0o755)
	old := []Zone{drive}
	moved := drive
	moved.Poly = []Point{{0.25, 0.45}, {0.55, 0.45}, {0.85, 0.95}, {0.05, 0.95}}
	moved.Name = "drive"
	road := Zone{Name: "road", Poly: []Point{{0, 0}, {1, 0}, {1, 0.2}, {0, 0.2}}, Ignore: true}

	// A file from before history: one set, from 0.
	os.WriteFile(Path(s, "cam1"), []byte(`{"zones": [{"name": "Drive", "poly": [[0.3,0.5],[0.6,0.5],[0.9,1],[0.1,1]]}]}`), 0o644)
	h, err := LoadHistory(s, "cam1")
	if err != nil || len(h) != 1 || h[0].From != 0 || h[0].Zones[0].Name != "Drive" {
		t.Fatalf("old file: %+v %v", h, err)
	}

	const movedAt = int64(1796820610000) // ms
	h = h.Start(movedAt, []Zone{moved, road})
	if err := SaveHistory(s, "cam1", h); err != nil {
		t.Fatal(err)
	}
	h, err = LoadHistory(s, "cam1")
	if err != nil || len(h) != 2 {
		t.Fatalf("loaded %+v %v", h, err)
	}
	for _, c := range []struct {
		ms   int64
		want Point
	}{
		{0, old[0].Poly[0]},
		{movedAt - 1, old[0].Poly[0]},
		{movedAt, moved.Poly[0]},
		{movedAt + 3600e3, moved.Poly[0]},
	} {
		if z, ok := h.Find(c.ms*1e6, "DRIVE"); !ok || z.Poly[0] != c.want {
			t.Errorf("drive at %d: %v %v, want corner %v", c.ms, z.Poly, ok, c.want)
		}
	}
	if _, ok := h.Find((movedAt-1)*1e6, "road"); ok {
		t.Error("the road zone, drawn after the move, applied before it")
	}
	if !h.AnyIgnore() {
		t.Error("AnyIgnore")
	}

	// The file keeps today's zones on top for the live overlays.
	b, _ := os.ReadFile(Path(s, "cam1"))
	var top struct{ Zones []Zone }
	json.Unmarshal(b, &top)
	if len(top.Zones) != 2 || top.Zones[0].Poly[0] != moved.Poly[0] {
		t.Errorf("top-level zones %+v", top.Zones)
	}
	if cur, _ := Load(s, "cam1"); len(cur) != 2 {
		t.Errorf("Load: %+v", cur)
	}

	// Saving plainly changes the current set only.
	if err := Save(s, "cam1", []Zone{moved}); err != nil {
		t.Fatal(err)
	}
	h, _ = LoadHistory(s, "cam1")
	if len(h) != 2 || h[1].From != movedAt || len(h[1].Zones) != 1 || h[0].Zones[0].Name != "Drive" {
		t.Errorf("after Save: %+v", h)
	}

	// A set between two others runs until the next; merging it away lets
	// the one before carry on.
	mid := h.Start(movedAt/2, []Zone{road})
	if len(mid) != 3 || mid[1].From != movedAt/2 || len(mid.At(movedAt*1e6)) != 1 || mid.At(movedAt * 1e6)[0].Name != "drive" {
		t.Errorf("inserted: %+v", mid)
	}
	back, err := mid.Merge(movedAt / 2)
	if err != nil || len(back) != 2 || back.At((movedAt - 1) * 1e6)[0].Name != "Drive" {
		t.Errorf("merged: %+v %v", back, err)
	}
	if _, err := mid.Merge(0); err == nil {
		t.Error("merged away the first set")
	}

	// Out of order, or a first set not from 0, is refused.
	if err := SaveHistory(s, "cam1", History{{From: 5, Zones: old}}); err == nil {
		t.Error("first set from 5 accepted")
	}
	if err := SaveHistory(s, "cam1", History{{0, old}, {9, old}, {9, old}}); err == nil {
		t.Error("two sets from the same time accepted")
	}
	var none History
	if none.At(1) != nil || none.Current() != nil {
		t.Error("empty history has zones")
	}
}
