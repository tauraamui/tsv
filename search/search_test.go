package search

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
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
	hits, seen, err := x.Query([]string{"cam1"}, t0-time.Hour.Nanoseconds(), t0+time.Hour.Nanoseconds(), 0, vec(2), 10)
	if err != nil || len(hits) != 2 || hits[0].Kind != tsv.KindVehicle || hits[0].JPEG != nil {
		t.Fatalf("hits %+v %v", hits, err)
	}
	if seen.Crops != 2 || seen.Oldest != a.TS || seen.Newest != b.TS {
		t.Errorf("searched %+v", seen)
	}
	c := a
	c.TS, c.Vec = t0+1e9, vec(2) // a better crop of the person event
	Append(path, c)
	hits, _, _ = x.Query([]string{"cam1"}, t0-time.Hour.Nanoseconds(), t0+time.Hour.Nanoseconds(), tsv.KindPerson.Bit(), vec(2), 10)
	if len(hits) != 1 || hits[0].TS != c.TS || hits[0].Similarity < 0.99 {
		t.Errorf("after append: %+v", hits)
	}
}
