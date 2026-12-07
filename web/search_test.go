package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/search"
)

// fakeEmbedder maps words to fixed vectors, so "pink" finds the pink crop.
type fakeEmbedder struct{ asked []string }

func (f *fakeEmbedder) Embed(text string) ([]float32, error) {
	f.asked = append(f.asked, text)
	if strings.Contains(text, "pink") {
		return unit(0), nil
	}
	return unit(1), nil
}

func unit(i int) []float32 {
	v := make([]float32, 8)
	v[i] = 1
	return v
}

func TestSearch(t *testing.T) {
	store := testStore(t)
	h := Handler(store, Options{})
	if w := get(t, h, "/api/search?q=pink"); w.Code != http.StatusNotImplemented {
		t.Errorf("search without a model: %d", w.Code)
	}

	// Two detector events, each with crops in the sidecar.
	a := t0.Add(time.Minute).UnixNano()
	b := t0.Add(3 * time.Minute).UnixNano()
	for _, start := range []int64{a, b} {
		if _, err := store.Annotate(tsv.Annotation{Camera: "cam1", Kind: tsv.KindPerson, Confidence: 0.9,
			Start: start, End: start + 10e9, Preroll: 3 * time.Second}); err != nil {
			t.Fatal(err)
		}
	}
	rec := func(ts, event int64, v []float32, jpeg string) search.Record {
		return search.Record{TS: ts, Event: event, Kind: tsv.KindPerson, Model: search.ModelMobileCLIPS2,
			Vec: v, JPEG: []byte(jpeg)}
	}
	if err := search.Append(search.Path(store, "cam1", a), rec(a+1e9, a, unit(1), "grey"),
		rec(a+2e9, a, unit(0), "pink"), rec(b+1e9, b, unit(1), "other")); err != nil {
		t.Fatal(err)
	}

	f := &fakeEmbedder{}
	h = Handler(store, Options{Search: f})
	var me User
	json.Unmarshal(get(t, h, "/api/me").Body.Bytes(), &me)
	if !me.Search {
		t.Error("me: search not offered")
	}
	type resp struct{ Results []Result }
	do := func(url string) []Result {
		t.Helper()
		w := get(t, h, url)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body.String())
		}
		var r resp
		json.Unmarshal(w.Body.Bytes(), &r)
		return r.Results
	}
	res := do("/api/search?q=person+in+pink")
	if f.asked[0] != "a photo of person in pink" {
		t.Errorf("prompt %q", f.asked[0])
	}
	if len(res) != 2 || res[0].Event == nil || res[0].Event.Start != a/1e6 || res[0].T != (a+2e9)/1e6 || res[0].Score < 0.99 {
		t.Fatalf("results %+v", res)
	}
	w := get(t, h, "/"+res[0].Crop)
	if w.Code != 200 || w.Body.String() != "pink" || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("crop: %d %q", w.Code, w.Body.String())
	}
	bad := strings.Replace(res[0].Crop, "&o=", "&o=1", 1)
	if w := get(t, h, "/"+bad); w.Code != http.StatusNotFound {
		t.Errorf("crop at a bad offset: %d", w.Code)
	}

	// A hidden event drops out unless asked for.
	id := res[1].Event.ID
	if w := post(t, h, "/api/hide", fmt.Sprintf(`{"cam":"cam1","id":%q}`, id)); w.Code != 200 {
		t.Fatalf("hide: %d", w.Code)
	}
	if res := do("/api/search?q=pink"); len(res) != 1 {
		t.Errorf("hidden event still found: %+v", res)
	}
	if res := do("/api/search?q=pink&hidden=1"); len(res) != 2 || !res[1].Event.Hidden {
		t.Errorf("with hidden=1: %+v", res)
	}
	// Time range and kind filters.
	if res := do(fmt.Sprintf("/api/search?q=pink&from=%d", (b-1e9)/1e6)); len(res) != 0 {
		t.Errorf("from after both visible events: %+v", res)
	}
	if res := do("/api/search?q=pink&kind=vehicle"); len(res) != 0 {
		t.Errorf("kind=vehicle: %+v", res)
	}
	for _, u := range []string{"/api/search", "/api/search?q=" + strings.Repeat("x", 201), "/api/search?q=x&cam=../x", "/api/search?q=x&limit=0"} {
		if w := get(t, h, u); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", u[:min(len(u), 40)], w.Code)
		}
	}
}
