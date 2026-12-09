package web

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
)

var (
	sps, _ = hex.DecodeString("67640033ace802800f19")
	pps, _ = hex.DecodeString("68ee3cb0")
)

func annexB(nals ...[]byte) []byte {
	var b []byte
	for _, n := range nals {
		b = append(append(b, 0, 0, 0, 1), n...)
	}
	return b
}

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// testStore records 10 minutes at 10 fps with one person event at 12:05.
func testStore(t *testing.T) tsv.Store {
	t.Helper()
	s := tsv.Store{Root: t.TempDir()}
	r := &tsv.Recorder{Store: s, Camera: "cam1", Codec: tsv.CodecH264, Extradata: annexB(sps, pps), Preroll: 5 * time.Second}
	var ev tsv.EventHandle
	for i := 0; i < 6000; i++ {
		ts := t0.Add(time.Duration(i) * 100 * time.Millisecond)
		var err error
		switch i {
		case 3000:
			ev, err = r.StartEvent(tsv.KindPerson, 0.8, ts.UnixNano())
		case 3100:
			err = r.EndEvent(ev, ts.UnixNano())
		}
		if err != nil {
			t.Fatal(err)
		}
		flags, au := uint8(0), annexB([]byte{0x41, byte(i)})
		if i%20 == 0 {
			flags, au = tsv.FlagKey, annexB(sps, pps, []byte{0x65, byte(i)})
		}
		if err := r.WriteFrame(flags, ts.UnixNano(), au); err != nil && err != tsv.ErrNeedKey {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return s
}

func get(t *testing.T, h http.Handler, url string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
	return w
}

func msT(tm time.Time) int64 { return tm.UnixMilli() }

func TestAPI(t *testing.T) {
	h := Handler(testStore(t), Options{})

	if w := get(t, h, "/api/cameras"); w.Body.String() != "[\"cam1\"]\n" {
		t.Errorf("cameras: %q", w.Body.String())
	}
	if w := get(t, h, "/api/at?cam=../x&t=1"); w.Code != http.StatusBadRequest {
		t.Errorf("unknown camera: %d", w.Code)
	}

	w := get(t, h, fmt.Sprintf("/api/day?cam=cam1&from=%d&to=%d", msT(t0.Add(-time.Hour)), msT(t0.Add(23*time.Hour))))
	var day struct {
		Coverage [][2]int64
		Events   []Event
	}
	if err := json.Unmarshal(w.Body.Bytes(), &day); err != nil {
		t.Fatalf("day: %v: %s", err, w.Body.String())
	}
	if len(day.Coverage) != 1 || day.Coverage[0][0] != msT(t0) || day.Coverage[0][1] < msT(t0.Add(599*time.Second)) {
		t.Errorf("coverage %v", day.Coverage)
	}
	if len(day.Events) != 1 {
		t.Fatalf("events %+v", day.Events)
	}
	e := day.Events[0]
	if e.Kind != "person" || e.Start != msT(t0.Add(5*time.Minute)) || e.End != msT(t0.Add(310*time.Second)) {
		t.Errorf("event %+v", e)
	}
	if e.Preroll > e.Start-5000 || e.Preroll < e.Start-7000 {
		t.Errorf("preroll %d, start %d", e.Preroll, e.Start)
	}

	w = get(t, h, fmt.Sprintf("/api/at?cam=cam1&t=%d", msT(t0.Add(61*time.Second))))
	if w.Body.String() != fmt.Sprintf("{\"keyframe\":%d}\n", msT(t0.Add(60*time.Second))) {
		t.Errorf("at: %s", w.Body.String())
	}

	w = get(t, h, fmt.Sprintf("/video?cam=cam1&from=%d&to=%d", msT(t0.Add(time.Minute)), msT(t0.Add(70*time.Second))))
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp4" || string(body[4:8]) != "ftyp" {
		t.Fatalf("video: %d %q %q", w.Code, w.Header().Get("Content-Type"), body[:8])
	}
	if got := w.Header().Get("X-TSV-Start"); got != fmt.Sprint(msT(t0.Add(time.Minute))) {
		t.Errorf("X-TSV-Start %s", got)
	}
	if w := get(t, h, fmt.Sprintf("/video?cam=cam1&from=%d", msT(t0.Add(-48*time.Hour)))); w.Code != http.StatusNotFound {
		t.Errorf("video with no footage: %d", w.Code)
	}
	w = get(t, h, fmt.Sprintf("/download?cam=cam1&from=%d&to=%d", msT(t0.Add(5*time.Minute)), msT(t0.Add(310*time.Second))))
	body, _ = io.ReadAll(w.Body)
	if w.Code != 200 || w.Header().Get("Content-Length") != fmt.Sprint(len(body)) || string(body[4:8]) != "ftyp" || string(body[36:40]) != "moov" {
		t.Fatalf("download: %d length %s of %d, %q", w.Code, w.Header().Get("Content-Length"), len(body), body[:40])
	}
	if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="cam1_`+time.Unix(0, msT(t0.Add(5*time.Minute))*1e6).Format("2006-01-02_15-04-05")+`.mp4"` {
		t.Errorf("download name %s", cd)
	}
	if w := get(t, h, fmt.Sprintf("/download?cam=cam1&from=%d&to=%d", msT(t0), msT(t0.Add(2*time.Hour)))); w.Code != http.StatusBadRequest {
		t.Errorf("over-long download: %d", w.Code)
	}

	// The test footage is from the past: nothing is being recorded now.
	if w := get(t, h, "/live?cam=cam1"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("live with no recorder: %d %s", w.Code, w.Body.String())
	}
}

func TestPWA(t *testing.T) {
	h := Handler(testStore(t), Options{})
	w := get(t, h, "/manifest.webmanifest")
	if ct := w.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest type %q", ct)
	}
	var m struct {
		StartURL string `json:"start_url"`
		Display  string
		Icons    []struct{ Src, Purpose string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.StartURL != "./" || m.Display != "standalone" || len(m.Icons) == 0 {
		t.Errorf("manifest %+v", m)
	}
	for _, ic := range append(m.Icons, struct{ Src, Purpose string }{Src: "sw.js"}) {
		if w := get(t, h, "/"+ic.Src); w.Code != 200 || w.Body.Len() == 0 {
			t.Errorf("%s: %d", ic.Src, w.Code)
		}
	}
}

// Keyframes rarely fall on a whole millisecond, and the page sends back the
// millisecond times it was given: asking from a keyframe's must start at
// that keyframe, not the one before.
func TestKeyframeMS(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	r := &tsv.Recorder{Store: s, Camera: "cam1", Codec: tsv.CodecH264, Extradata: annexB(sps, pps)}
	stamp := func(i int) int64 { return t0.UnixNano() + int64(i)*33366700 + 400000 } // 29.97 fps, 0.4 ms in
	for i := 0; i < 300; i++ {
		flags, au := uint8(0), annexB([]byte{0x41, byte(i)})
		if i%60 == 0 {
			flags, au = tsv.FlagKey, annexB(sps, pps, []byte{0x65, byte(i)})
		}
		if err := r.WriteFrame(flags, stamp(i), au); err != nil && err != tsv.ErrNeedKey {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	h := Handler(s, Options{})
	key := stamp(120) / 1e6
	var at struct{ Keyframe int64 }
	json.Unmarshal(get(t, h, fmt.Sprintf("/api/at?cam=cam1&t=%d", key)).Body.Bytes(), &at)
	if at.Keyframe != key {
		t.Errorf("api/at at a keyframe's ms: %d, want %d", at.Keyframe, key)
	}
	w := get(t, h, fmt.Sprintf("/video?cam=cam1&from=%d", key))
	if got := w.Header().Get("X-TSV-Start"); got != strconv.FormatInt(key, 10) {
		t.Errorf("video from a keyframe's ms starts at %s, want %d", got, key)
	}
}

// A recording with a 20 s stall at 12:01 and a 5 minute break at 12:02:20:
// a stream plays through the stall but stops at the break, and after=1
// finds where recording picks up again.
func TestRecordingGaps(t *testing.T) {
	s := tsv.Store{Root: t.TempDir()}
	r := &tsv.Recorder{Store: s, Camera: "cam1", Codec: tsv.CodecH264, Extradata: annexB(sps, pps)}
	after := t0.Add(2*time.Minute + 20*time.Second + 5*time.Minute)
	// Each run's frames carry its tag: AVCC length 3, then 0x41, tag, frame.
	frame := func(tag byte, i int) []byte { return []byte{0, 0, 0, 3, 0x41, tag, byte(i)} }
	write := func(from time.Time, n int, tag byte) time.Time {
		for i := 0; i < n; i++ {
			flags, au := uint8(0), annexB(frame(tag, i)[4:])
			if i%20 == 0 {
				flags, au = tsv.FlagKey, annexB(sps, pps, []byte{0x65, byte(i)})
			}
			if err := r.WriteFrame(flags, from.UnixNano(), au); err != nil {
				t.Fatal(err)
			}
			from = from.Add(100 * time.Millisecond)
		}
		return from
	}
	end := write(t0, 600, 1)                     // 12:00:00 to 12:01:00
	end = write(end.Add(20*time.Second), 600, 2) // the stall, then to 12:02:20
	write(after, 600, 3)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	h := Handler(s, Options{})

	w := get(t, h, fmt.Sprintf("/video?cam=cam1&from=%d", msT(t0)))
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 {
		t.Fatalf("video: %d", w.Code)
	}
	if !bytes.Contains(body, frame(2, 599)) {
		t.Error("video stopped before the break")
	}
	if bytes.Contains(body, frame(3, 1)) {
		t.Error("video ran on past the break")
	}

	// The page asks from where the stream ended: just after the last frame.
	var at struct{ Keyframe, T int64 }
	w = get(t, h, fmt.Sprintf("/api/at?cam=cam1&t=%d&after=1", msT(end)))
	if err := json.Unmarshal(w.Body.Bytes(), &at); err != nil {
		t.Fatalf("after: %v: %s", err, w.Body.String())
	}
	if at.T != msT(after) || at.Keyframe != msT(after) {
		t.Errorf("after the break: %+v, want %d", at, msT(after))
	}
	// Mid-recording, it is just the next frame.
	w = get(t, h, fmt.Sprintf("/api/at?cam=cam1&t=%d&after=1", msT(t0.Add(30*time.Second))))
	json.Unmarshal(w.Body.Bytes(), &at)
	if at.T != msT(t0.Add(30*time.Second+100*time.Millisecond)) || at.Keyframe != msT(t0.Add(30*time.Second)) {
		t.Errorf("after 12:00:30: %+v", at)
	}
	if w := get(t, h, fmt.Sprintf("/api/at?cam=cam1&t=%d&after=1", msT(after.Add(time.Hour)))); w.Code != http.StatusNotFound {
		t.Errorf("after the end: %d %s", w.Code, w.Body.String())
	}
}
