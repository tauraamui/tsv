package zone

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.catkin.dev/tauraamui/tsv"
)

// A drive seen from above the door: a trapezoid, wider near the camera.
var drive = Zone{Name: "Drive", Poly: []Point{{0.3, 0.5}, {0.6, 0.5}, {0.9, 1}, {0.1, 1}}, Color: "#e8a33d"}

func TestContains(t *testing.T) {
	for _, c := range []struct {
		x, y float32
		in   bool
	}{
		{0.45, 0.75, true},
		{0.15, 0.95, true},  // wide end
		{0.15, 0.55, false}, // beside the narrow end: outside the trapezoid, inside its bounding box
		{0.45, 0.4, false},
		{0.95, 0.9, false},
	} {
		if got := drive.Contains(c.x, c.y); got != c.in {
			t.Errorf("Contains(%v, %v) = %v", c.x, c.y, got)
		}
	}
	// A person on the pavement above the drive whose box reaches into it:
	// the box overlaps, the feet do not.
	if drive.HasFoot(0.4, 0.35, 0.5, 0.48) {
		t.Error("feet above the drive counted as on it")
	}
	if !drive.HasFoot(0.4, 0.4, 0.5, 0.7) {
		t.Error("feet on the drive not counted")
	}
	if got := drive.Area(); got < 0.274 || got > 0.276 {
		t.Errorf("area %v, want 0.275", got)
	}
}

func TestSaveLoad(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	os.MkdirAll(filepath.Join(s.Root, "cam1"), 0o755)
	if z, err := Load(s, "cam1"); err != nil || z != nil {
		t.Fatalf("no file: %v %v", z, err)
	}
	in := []Zone{drive, {Name: " path ", Poly: []Point{{0, 0}, {0.2, 0}, {0.2, 0.2}}}}
	if err := Save(s, "cam1", in); err != nil {
		t.Fatal(err)
	}
	got, err := Load(s, "cam1")
	if err != nil || len(got) != 2 || got[1].Name != "path" || got[0].Poly[2] != (Point{0.9, 1}) || got[0].Color != "#e8a33d" {
		t.Fatalf("loaded %+v %v", got, err)
	}
	if z, ok := Find(got, "DRIVE"); !ok || z.Name != "Drive" {
		t.Error("Find ignoring case")
	}
	if _, ok := Find(got, "garden"); ok {
		t.Error("found a zone that isn't there")
	}
	if err := Save(s, "cam1", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(s, "cam1"); len(got) != 0 {
		t.Errorf("after clearing: %+v", got)
	}
	if ents, _ := os.ReadDir(filepath.Join(s.Root, "cam1")); len(ents) != 1 {
		t.Errorf("left temporary files: %v", ents)
	}
}

func TestValidate(t *testing.T) {
	tri := []Point{{0, 0}, {0.5, 0}, {0.5, 0.5}}
	many := make([]Zone, MaxZones+1)
	for i := range many {
		many[i] = Zone{Name: strings.Repeat("z", i+1), Poly: tri}
	}
	for name, zs := range map[string][]Zone{
		"no name":    {{Name: "  ", Poly: tri}},
		"long name":  {{Name: strings.Repeat("x", MaxName+1), Poly: tri}},
		"control":    {{Name: "a\nb", Poly: tri}},
		"duplicate":  {{Name: "drive", Poly: tri}, {Name: "Drive", Poly: tri}},
		"colour":     {{Name: "a", Poly: tri, Color: "red"}},
		"two points": {{Name: "a", Poly: tri[:2]}},
		"outside":    {{Name: "a", Poly: []Point{{0, 0}, {1.2, 0}, {1, 1}}}},
		"flat":       {{Name: "a", Poly: []Point{{0, 0}, {0.5, 0.5}, {1, 1}}}},
		"too many":   many,
	} {
		if err := Validate(zs); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := Validate([]Zone{drive}); err != nil {
		t.Errorf("good zone refused: %v", err)
	}
}

func TestLookup(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	for _, c := range []string{"cam1", "cam2", "cam3"} {
		os.MkdirAll(filepath.Join(s.Root, c), 0o755)
	}
	Save(s, "cam1", []Zone{drive})
	other := drive
	other.Name = "drive"
	Save(s, "cam3", []Zone{other})
	got, err := Lookup(s, []string{"cam1", "cam2", "cam3"}, "drive")
	z1, _ := got["cam1"].Find(0, "drive")
	z3, _ := got["cam3"].Find(0, "drive")
	if err != nil || len(got) != 2 || z1.Name != "Drive" || z3.Name != "drive" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := Lookup(s, []string{"cam2"}, "drive"); !errors.Is(err, ErrNoZone) {
		t.Errorf("camera without it: %v", err)
	}
}

func TestNightOnly(t *testing.T) {
	lights := Zone{Name: "lights", Poly: []Point{{0.7, 0}, {0.9, 0}, {0.9, 0.2}, {0.7, 0.2}}, Ignore: true, Night: true}
	zs := []Zone{drive, lights}
	if got := Active(zs, func(Zone) bool { return true }); len(got) != 2 {
		t.Errorf("at night: %v", got)
	}
	if got := Active(zs, func(Zone) bool { return false }); len(got) != 1 || got[0].Name != "Drive" {
		t.Errorf("by day: %v", got)
	}
	if got := Active(zs, nil); len(got) != 1 || got[0].Name != "Drive" {
		t.Errorf("no log: %v", got)
	}
	notIgnore := lights
	notIgnore.Ignore = false
	if err := Validate([]Zone{notIgnore}); err == nil {
		t.Error("a night-only zone that is not an ignore zone accepted")
	}
	h := History{{From: 0, Zones: zs}}
	dark := func(z Zone, ts int64) bool { return ts >= 100 }
	if len(h.ActiveAt(50, dark)) != 1 || len(h.ActiveAt(150, dark)) != 2 || len(h.ActiveAt(150, nil)) != 1 {
		t.Error("ActiveAt")
	}
}
