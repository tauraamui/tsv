package web

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

// TestEmpty: camera motion the detector examined and found nothing in is
// flagged empty; motion with a detection in it, or not examined yet, is not.
func TestEmpty(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	r := &tsv.Recorder{Store: s, Camera: "cam1", Codec: tsv.CodecH264, Extradata: annexB(sps, pps), Preroll: 5 * time.Second}
	at := func(i int) int64 { return t0.Add(time.Duration(i) * 100 * time.Millisecond).UnixNano() }
	var ev tsv.EventHandle
	for i := 0; i < 6000; i++ {
		var err error
		switch i {
		case 1000, 3000, 5000: // 12:01:40, 12:05:00, 12:08:20, 10 s each
			ev, err = r.StartEvent(tsv.KindMotion, 1, at(i))
		case 1100, 3100, 5100:
			err = r.EndEvent(ev, at(i))
		}
		if err != nil {
			t.Fatal(err)
		}
		flags, au := uint8(0), annexB([]byte{0x41, byte(i)})
		if i%20 == 0 {
			flags, au = tsv.FlagKey, annexB(sps, pps, []byte{0x65, byte(i)})
		}
		if err := r.WriteFrame(flags, at(i), au); err != nil && err != tsv.ErrNeedKey {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// A person in the second; the first two examined, the third not yet.
	if _, err := s.Annotate(tsv.Annotation{Camera: "cam1", Kind: tsv.KindPerson, Confidence: .8, Start: at(3020), End: at(3060)}); err != nil {
		t.Fatal(err)
	}
	clips, _, err := s.Find(tsv.Query{Kinds: tsv.KindMotion.Bit(), From: t0.UnixNano(), To: t0.Add(time.Hour).UnixNano()})
	if err != nil || len(clips) != 3 {
		t.Fatalf("%d motion clips, %v", len(clips), err)
	}
	for _, c := range clips[:2] {
		if err := s.SetAnalysed(c, 3); err != nil {
			t.Fatal(err)
		}
	}
	w := get(t, Handler(s, Options{}), fmt.Sprintf("/api/day?cam=cam1&from=%d&to=%d", msT(t0), msT(t0.Add(time.Hour))))
	var d struct{ Events []Event }
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err, w.Body.String())
	}
	var got []string
	for _, e := range d.Events {
		got = append(got, fmt.Sprintf("%s@%s empty=%v", e.Kind, time.UnixMilli(e.Start).UTC().Format("15:04:05"), e.Empty))
	}
	want := []string{"motion@12:01:40 empty=true", "motion@12:05:00 empty=false", "person@12:05:02 empty=false", "motion@12:08:20 empty=false"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}
