package search

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

func vec(seed float64) []float32 {
	v := make([]float32, 512)
	for i := range v {
		v[i] = float32(math.Sin(seed*float64(i+1) + seed))
	}
	return Normalise(v)
}

func TestRoundTrip(t *testing.T) {
	store := tsv.Store{Root: t.TempDir()}
	t0 := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC).UnixNano()
	path := Path(store, "cam1", t0)
	if filepath.Base(path) != "10.vec" || filepath.Base(filepath.Dir(path)) != "2026-12-07" {
		t.Fatalf("path %s", path)
	}
	a := Record{TS: t0, Event: t0 - 1e9, Kind: tsv.KindPerson, Model: ModelMobileCLIPS2,
		Box: Box{0.1, 0.2, 0.3, 0.9}, Score: 0.8, Vec: vec(1), JPEG: []byte("jpeg-a")}
	b := a
	b.TS, b.Kind, b.Vec, b.JPEG = t0+5e9, tsv.KindVehicle, vec(2), []byte("jpeg-b")
	if err := Append(path, a, b); err != nil {
		t.Fatal(err)
	}
	// A torn tail (a crash mid-write) is ignored.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.Write([]byte("TSVE\x10\x00"))
	f.Close()

	var got []Record
	f, _ = os.Open(path)
	end, err := Read(f, 0, false, func(r Record) error { got = append(got, r); return nil })
	f.Close()
	if err != nil || len(got) != 2 {
		t.Fatalf("read %d records, err %v", len(got), err)
	}
	if st, _ := os.Stat(path); end != st.Size()-6 {
		t.Errorf("end %d, size %d", end, st.Size())
	}
	r := got[0]
	if r.TS != a.TS || r.Event != a.Event || r.Kind != a.Kind || r.Model != a.Model || string(r.JPEG) != "jpeg-a" {
		t.Errorf("record %+v", r)
	}
	if math.Abs(float64(r.Box.Y2-0.9)) > 1e-4 || math.Abs(float64(r.Score-0.8)) > 1e-4 {
		t.Errorf("box %+v score %v", r.Box, r.Score)
	}
	if d := Dot(r.Vec, a.Vec); d < 0.995 {
		t.Errorf("quantised vector drifted: dot %v", d)
	}
	r2, err := ReadAt(path, got[1].Offset)
	if err != nil || string(r2.JPEG) != "jpeg-b" {
		t.Errorf("ReadAt: %v %q", err, r2.JPEG)
	}
	if _, err := ReadAt(path, got[1].Offset+3); err == nil {
		t.Error("ReadAt a bad offset succeeded")
	}

	// Index: best per event, ranked, kinds filter, appends picked up.
	x := &Index{Store: store, Model: ModelMobileCLIPS2}
	hits, seen, err := x.Query([]string{"cam1"}, t0-time.Hour.Nanoseconds(), t0+time.Hour.Nanoseconds(), 0, nil, vec(2), 10)
	if err != nil || len(hits) != 2 || hits[0].Kind != tsv.KindVehicle || hits[0].JPEG != nil {
		t.Fatalf("hits %+v %v", hits, err)
	}
	if seen.Crops != 2 || seen.Oldest != a.TS || seen.Newest != b.TS {
		t.Errorf("searched %+v", seen)
	}
	c := a
	c.TS, c.Vec = t0+1e9, vec(2) // a better crop of the person event
	Append(path, c)
	hits, _, _ = x.Query([]string{"cam1"}, t0-time.Hour.Nanoseconds(), t0+time.Hour.Nanoseconds(), tsv.KindPerson.Bit(), nil, vec(2), 10)
	if len(hits) != 1 || hits[0].TS != c.TS || hits[0].Similarity < 0.99 {
		t.Errorf("after append: %+v", hits)
	}

	// where: only crops it accepts count, and the hit is the best of those.
	left := func(_ string, r Record, _ []zone.Sample) Verdict {
		if r.Box.X2 < 0.5 {
			return Pass
		}
		return Fail
	}
	d := a
	d.TS, d.Box, d.Vec = t0+2e9, Box{0.6, 0.2, 0.8, 0.9}, vec(2) // the best match, but on the right
	Append(path, d)
	hits, seen, _ = x.Query([]string{"cam1"}, t0-time.Hour.Nanoseconds(), t0+time.Hour.Nanoseconds(), tsv.KindPerson.Bit(), left, vec(2), 10)
	if len(hits) != 1 || hits[0].TS != c.TS || seen.Crops != 2 {
		t.Errorf("with where: %+v, searched %+v", hits, seen)
	}
	none := func(string, Record, []zone.Sample) Verdict { return Fail }
	if hits, seen, _ = x.Query([]string{"cam1"}, 0, t0+time.Hour.Nanoseconds(), 0, none, vec(2), 10); len(hits) != 0 || seen.Crops != 0 {
		t.Errorf("where refusing all: %+v %+v", hits, seen)
	}
}

func TestPaths(t *testing.T) {
	store := tsv.Store{Root: t.TempDir()}
	h := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC).UnixNano()
	t0 := h + int64(59*time.Minute+58*time.Second) // the walk starts just before 11:00
	ms := int64(time.Millisecond)
	// A person walks left to right along y=0.8 at 5 fps, for 4 s.
	var walk []zone.Sample
	for i := 0; i <= 20; i++ {
		walk = append(walk, zone.Sample{TS: t0 + int64(i)*200*ms, X: 0.05 + 0.045*float32(i), Y: 0.8})
	}
	p := Record{TS: t0, Event: t0, Kind: tsv.KindPerson, Model: ModelPath, Box: Box{0, 0.5, 1, 0.8}, Score: 0.9, Path: walk}
	path10 := Path(store, "cam1", t0)
	if err := Append(path10, p); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(path10)
	var got []Record
	Read(f, 0, false, func(r Record) error { got = append(got, r); return nil })
	f.Close()
	if len(got) != 1 || len(got[0].Path) != 21 || got[0].Vec != nil || got[0].JPEG != nil ||
		got[0].Path[20].TS != walk[20].TS || math.Abs(float64(got[0].Path[20].X-0.95)) > 1e-4 {
		t.Fatalf("path round trip: %+v", got)
	}
	for _, bad := range []Record{{Model: ModelPath, TS: t0}, {Model: ModelPath, TS: t0 + 1e9, Path: walk}} {
		if _, err := bad.encode(); err == nil {
			t.Errorf("bad path record encoded: %+v", bad.Path)
		}
	}

	// Two crops in the next hour's sidecar (11:00): one of the walker, taken
	// 100 ms off any sample (a later run sampled other frames), and one of
	// someone else standing at the top, with no path.
	walker := Record{TS: t0 + 2900*ms, Event: t0, Kind: tsv.KindPerson, Model: ModelMobileCLIPS2,
		Box: Box{0.6, 0.5, 0.7, 0.81}, Vec: vec(1), JPEG: []byte("w")}
	other := Record{TS: t0 + 3000*ms, Event: t0 + 1, Kind: tsv.KindPerson, Model: ModelMobileCLIPS2,
		Box: Box{0.4, 0.1, 0.5, 0.3}, Vec: vec(1), JPEG: []byte("o")}
	if Path(store, "cam1", walker.TS) == path10 {
		t.Fatal("crops meant for the next hour's sidecar")
	}
	Append(Path(store, "cam1", walker.TS), walker, other)

	drive := zone.Zone{Name: "drive", Poly: []zone.Point{{0.3, 0.5}, {0.7, 0.5}, {0.7, 1}, {0.3, 1}}}
	top := zone.Zone{Name: "top", Poly: []zone.Point{{0, 0}, {1, 0}, {1, 0.4}, {0, 0.4}}}
	x := &Index{Store: store, Model: ModelMobileCLIPS2}
	q := func(z zone.Zone, how zone.How) ([]Hit, Searched) {
		t.Helper()
		hits, seen, err := x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0,
			ZoneFilter(histories(map[string]zone.History{"cam1": {{From: 0, Zones: []zone.Zone{z}}}}), z.Name, zone.Rule{How: how}), vec(1), 10)
		if err != nil {
			t.Fatal(err)
		}
		return hits, seen
	}
	if hits, seen := q(drive, zone.Cross); len(hits) != 1 || string(hits[0].Record.JPEG) != "" || hits[0].TS != walker.TS || seen.Unchecked != 1 {
		t.Errorf("crossed the drive: %+v, searched %+v", hits, seen)
	}
	// A crop outside the zone still counts when the path went through it.
	narrow := zone.Zone{Name: "gate", Poly: []zone.Point{{0, 0.7}, {0.2, 0.7}, {0.2, 0.9}, {0, 0.9}}}
	if hits, _ := q(narrow, zone.In); len(hits) != 1 || hits[0].TS != walker.TS {
		t.Errorf("path in the gate, crop outside it: %+v", hits)
	}
	// No path: In falls back to the crop.
	if hits, seen := q(top, zone.In); len(hits) != 1 || hits[0].Event != other.Event || seen.Unchecked != 0 {
		t.Errorf("in the top, from the crop: %+v %+v", hits, seen)
	}
	if hits, seen := q(top, zone.Stay); len(hits) != 0 || seen.Unchecked != 1 {
		t.Errorf("stay without a path: %+v %+v", hits, seen)
	}
	// The walker's whole path lies in an ignore zone: skipped unless the
	// search keeps to a zone (then the filter alone decides).
	lane := []zone.Zone{{Name: "lane", Poly: []zone.Point{{0, 0.7}, {1, 0.7}, {1, 0.9}, {0, 0.9}}, Ignore: true}}
	all := func(string, Record, []zone.Sample) Verdict { return Pass }
	hits, _, _ := x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0, SkipIgnored(nil, histories(map[string]zone.History{"cam1": {{From: 0, Zones: lane}}})), vec(1), 10)
	if len(hits) != 1 || hits[0].Event != other.Event {
		t.Errorf("ignored walker still found: %+v", hits)
	}
	hits, _, _ = x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0, SkipIgnored(all, histories(nil)), vec(1), 10)
	if len(hits) != 2 {
		t.Errorf("no ignore zones: %+v", hits)
	}
	// Zones drawn for a later view of the camera (moved a minute after
	// the walk) do not apply to it: the walker is neither ignored nor
	// found crossing a drive that was only drawn afterwards.
	moved := t0/1e6 + 60e3 // ms
	later := zone.History{{From: 0}, {From: moved, Zones: append([]zone.Zone{drive}, lane...)}}
	hits, _, _ = x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0, SkipIgnored(nil, histories(map[string]zone.History{"cam1": later})), vec(1), 10)
	if len(hits) != 2 {
		t.Errorf("ignored by zones drawn after the walk: %+v", hits)
	}
	hits, _, _ = x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0, ZoneFilter(histories(map[string]zone.History{"cam1": later}), "drive", zone.Rule{How: zone.Cross}), vec(1), 10)
	if len(hits) != 0 {
		t.Errorf("crossed a drive drawn after the walk: %+v", hits)
	}
	earlier := zone.History{{From: 0, Zones: []zone.Zone{drive}}, {From: moved}}
	hits, _, _ = x.Query([]string{"cam1"}, t0, t0+int64(time.Hour), 0, ZoneFilter(histories(map[string]zone.History{"cam1": earlier}), "drive", zone.Rule{How: zone.Cross}), vec(1), 10)
	if len(hits) != 1 || hits[0].TS != walker.TS {
		t.Errorf("crossed the drive as drawn then: %+v", hits)
	}
	if ps, err := x.Paths("cam1", t0+3e9, t0+3e9); err != nil || len(ps) != 1 || len(ps[0].Path) != 21 {
		t.Errorf("Paths: %d %v", len(ps), err)
	}
	if ps, _ := x.Paths("cam1", t0+int64(time.Minute), t0+int64(2*time.Minute)); len(ps) != 0 {
		t.Errorf("Paths after the walk: %d", len(ps))
	}

	// Written again (-reanalyse) with a shorter path: the newer one wins.
	p.Path = walk[:5]
	Append(path10, p)
	if hits, _ := q(drive, zone.Cross); len(hits) != 0 {
		t.Errorf("old path still used: %+v", hits)
	}
}

// histories gives the zones in force by camera and time, never night.
func histories(h map[string]zone.History) ZonesAt {
	return func(cam string, ts int64) []zone.Zone { return h[cam].ActiveAt(ts, nil) }
}
