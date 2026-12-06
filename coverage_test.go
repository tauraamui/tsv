package tsv

import (
	"testing"
	"time"
)

func TestCoverage(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	record(t, r, 0, 10*time.Minute, nil)
	// The recorder stops for 20 minutes, then records past the hour.
	record(t, r, 30*time.Minute, 40*time.Minute, nil)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	s := Store{Root: root}
	spans, err := s.Coverage("cam1", ts(0), ts(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 2 {
		t.Fatalf("spans = %+v, want 2", spans)
	}
	near := func(got int64, want time.Duration) bool {
		d := time.Duration(got - ts(want))
		return d > -time.Second && d < time.Second
	}
	if !near(spans[0].Start, 0) || !near(spans[0].End, 10*time.Minute) ||
		!near(spans[1].Start, 30*time.Minute) || !near(spans[1].End, 70*time.Minute) {
		for _, sp := range spans {
			t.Logf("%v .. %v", time.Unix(0, sp.Start).UTC(), time.Unix(0, sp.End).UTC())
		}
		t.Fatal("coverage spans wrong")
	}
	// Clipped to the window asked for.
	spans, _ = s.Coverage("cam1", ts(5*time.Minute), ts(6*time.Minute))
	if len(spans) != 1 || spans[0].Start != ts(5*time.Minute) || !near(spans[0].End, 6*time.Minute) || spans[0].End > ts(6*time.Minute) {
		t.Fatalf("clipped spans = %+v", spans)
	}
}
