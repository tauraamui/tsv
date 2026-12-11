package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/redact"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// realStore records 3 s of real H.264 (ffmpeg's test pattern, 10 fps), so
// redaction can decode it.
func realStore(t *testing.T) tsv.Store {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	raw, err := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10",
		"-frames:v", "30", "-c:v", "libx264", "-bf", "0", "-g", "10", "-x264-params", "aud=1:repeat-headers=1",
		"-pix_fmt", "yuv420p", "-f", "h264", "pipe:1").Output()
	if err != nil {
		t.Skipf("cannot make test footage: %v", err)
	}
	// Access units start at each access unit delimiter (NAL type 9).
	var aus [][]byte
	for _, part := range bytes.Split(raw, []byte{0, 0, 0, 1, 9}) {
		if len(part) > 0 {
			aus = append(aus, append([]byte{0, 0, 0, 1, 9}, part...))
		}
	}
	if len(aus) != 30 {
		t.Fatalf("%d access units", len(aus))
	}
	s := tsv.Store{Root: t.TempDir()}
	r := &tsv.Recorder{Store: s, Camera: "cam1", Codec: tsv.CodecH264, Extradata: annexB(sps, pps)}
	for i, au := range aus {
		flags := uint8(0)
		if bytes.Contains(au, []byte{0, 0, 1, 0x65}) {
			flags = tsv.FlagKey
		}
		if err := r.WriteFrame(flags, t0.Add(time.Duration(i)*100*time.Millisecond).UnixNano(), au); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return s
}

func fakeDetector() (redact.Detector, error) {
	return func(bgr []byte, w, h int) ([]detect.Box, error) {
		return []detect.Box{{X1: 0, Y1: 0, X2: .3, Y2: .3, Class: 0, Score: .9},
			{X1: .6, Y1: .6, X2: .9, Y2: .9, Class: 0, Score: .9}}, nil
	}, nil
}

func waitJSON(t *testing.T, h http.Handler, url string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		w := get(t, h, url)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body)
		}
		var j map[string]any
		json.Unmarshal(w.Body.Bytes(), &j)
		if j["state"] != "running" {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still running", url)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func postJSON(h http.Handler, url, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, req)
	return w
}

func TestRedactPlanAndRender(t *testing.T) {
	s := realStore(t)
	if err := zone.Save(s, "cam1", []zone.Zone{{Name: "road", Poly: []zone.Point{{0, .5}, {1, .5}, {1, .6}, {0, .6}}}}); err != nil {
		t.Fatal(err)
	}
	h := Handler(s, Options{Detector: fakeDetector, RedactDir: t.TempDir()})
	from, to := msT(t0), msT(t0.Add(3*time.Second))
	q := "cam=cam1&from=" + itoa(from) + "&to=" + itoa(to)

	plan := waitJSON(t, h, "/api/redact/plan?"+q+"&kinds=person")
	if plan["state"] != "ready" {
		t.Fatalf("plan: %v", plan)
	}
	objs, _ := plan["objects"].([]any)
	if len(objs) != 2 {
		t.Fatalf("plan found %d objects, want 2: %v", len(objs), plan)
	}
	first := objs[0].(map[string]any)
	if first["id"].(float64) != 1 || first["kind"] != "person" || len(first["boxes"].([]any)) < 10 {
		t.Errorf("object 1: %v", first)
	}

	w := postJSON(h, "/api/redact/render", `{"cam":"cam1","from":`+itoa(from)+`,"to":`+itoa(to)+`,"kinds":["person"],"zones":["road"],"keep":[2]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("render: %d %s", w.Code, w.Body)
	}
	var r struct{ ID string }
	json.Unmarshal(w.Body.Bytes(), &r)
	st := waitJSON(t, h, "/api/redact/render?id="+r.ID)
	if st["state"] != "ready" || st["frames"].(float64) != 30 || st["hidden"].(float64) != 30 {
		t.Fatalf("render: %v", st)
	}
	dl := get(t, h, "/download?render="+r.ID)
	if dl.Code != http.StatusOK || dl.Header().Get("Content-Type") != "video/mp4" || dl.Body.Len() < 1000 ||
		!strings.Contains(dl.Header().Get("Content-Disposition"), "_redacted.mp4") {
		t.Fatalf("download: %d %v %d bytes", dl.Code, dl.Header(), dl.Body.Len())
	}

	// Zones only, no detector needed.
	h2 := Handler(s, Options{RedactDir: t.TempDir()})
	if w := postJSON(h2, "/api/redact/render", `{"cam":"cam1","from":`+itoa(from)+`,"to":`+itoa(to)+`,"kinds":["person"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("person without a detector: %d", w.Code)
	}
	w = postJSON(h2, "/api/redact/render", `{"cam":"cam1","from":`+itoa(from)+`,"to":`+itoa(to)+`,"zones":["road"]}`)
	json.Unmarshal(w.Body.Bytes(), &r)
	if st := waitJSON(t, h2, "/api/redact/render?id="+r.ID); st["state"] != "ready" || st["hidden"].(float64) != 0 {
		t.Errorf("zones only: %v", st)
	}
}

func TestRedactRefuses(t *testing.T) {
	h := Handler(testStore(t), Options{Detector: fakeDetector})
	from := msT(t0)
	for _, c := range []struct{ body, why string }{
		{`{"cam":"cam1","from":` + itoa(from) + `,"to":` + itoa(from+11*60e3) + `,"kinds":["person"]}`, "too long"},
		{`{"cam":"cam1","from":` + itoa(from) + `,"to":` + itoa(from+1000) + `}`, "nothing to hide"},
		{`{"cam":"cam1","from":` + itoa(from) + `,"to":` + itoa(from+1000) + `,"kinds":["face"]}`, "not a detector kind"},
		{`{"cam":"cam1","from":` + itoa(from) + `,"to":` + itoa(from+1000) + `,"zones":["nope"]}`, "no such zone"},
		{`{"cam":"../x","from":` + itoa(from) + `,"to":` + itoa(from+1000) + `,"zones":["a"]}`, "bad camera"},
	} {
		if w := postJSON(h, "/api/redact/render", c.body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", c.why, w.Code, w.Body)
		}
	}
	req := httptest.NewRequest("GET", "/api/redact/plan?cam=cam1&from=1&to=2&kinds=person", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-site plan: %d", w.Code)
	}
	if w := get(t, h, "/download?render=nope"); w.Code != http.StatusNotFound {
		t.Errorf("unknown render: %d", w.Code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
