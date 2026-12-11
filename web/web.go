// Package web serves a TSV store over HTTP: JSON for the camera list and
// lookups, and video as fragmented MP4 that a browser <video> element (or
// an Android player) can play as it arrives. It only reads the store.
//
// Times in the API are Unix milliseconds.
//
//	GET /api/cameras                  ["cam1", ...]
//	GET /api/at?cam=&t=               {"keyframe": ms}: where playback of t starts
//	GET /api/at?cam=&t=&after=1       {"keyframe": ms, "t": ms}: the first frame recorded after t
//	                                  (within a day), and where playback of it starts; 404 if none
//	GET /api/day?cam=&from=&to=       {"coverage": [[start, end], ...], "events": [...], "night": [[start, end], ...]}
//	                                  (night: when the camera was in night vision, see package night;
//	                                  "nightNow": the last span is still going on)
//	                                  (the caller picks the bounds, so "a day" is in its own time zone)
//	GET /video?cam=&from=[&to=]       fMP4 from the keyframe at or before from (X-TSV-Start: its ms);
//	                                  play time is recorded time, pauses of up to fmp4.DefaultMaxGap
//	                                  included, and the stream ends at a longer break (go on with after=1)
//	GET /live?cam=                    fMP4 as it is recorded, from the newest keyframe; never ends
//	                                  (X-TSV-Start: first frame's ms, X-TSV-Codec: for MediaSource);
//	                                  503 if the camera is not recording
//	GET /download?cam=&from=&to=      a regular MP4 file (index first, Content-Length), at most MaxDownload
//	GET /download?render=             a redacted MP4 made by POST /api/redact/render (see redact.go)
//	GET /thumb?cam=&t=                JPEG of the keyframe at or before t (needs ffmpeg; cached)
//	GET /api/me                       {"login", "name", "canWrite", "search", "redact"}: who the server
//	                                  thinks is asking, whether it can search, and whether it can hide
//	                                  people (redact: it has a detector)
//	POST /api/hide {"cam", "id"}      hide an event (a tombstone; nothing is deleted)
//	POST /api/restore {"cam", "id"}   bring a hidden event back
//	POST /api/bookmark {"cam", "t", "note"}  mark an instant; returns the new event
//	GET /api/search?q=[&cam=&from=&to=&kind=&zone=&how=&stay=&parse=&limit=&hidden=&ignored=]
//	                                  {"results": [...], "searched": {"crops", "oldest", "newest", "unchecked"}}:
//	                                  what the detector saw, best match to the description first,
//	                                  one per event (see package search); with zone, only objects
//	                                  whose path was in (how=in, the default), came into (enter),
//	                                  crossed (cross) or stayed stay= seconds in (stay, 10 s) the zone
//	                                  of that name, on the cameras that have one; "unchecked" counts
//	                                  sightings left out for having no path to judge; the description
//	                                  is read for a zone phrase ("across my drive") and a kind ("van")
//	                                  unless parse=0, parameters given win, and "understood" says what
//	                                  it took from the words: {"text", "zone", "how", "kind"}; objects
//	                                  that stayed in ignore zones are left out unless the search
//	                                  keeps to a zone or says ignored=1
//	GET /api/zones?cam=               {"zones": [{"name", "poly": [[x, y], ...], "color"}, ...], "from": ms,
//	                                  "sets": [{"from": ms, "zones": [...]}, ...]}: the current zones and
//	                                  when they started, and every set, oldest first (one per view the
//	                                  camera has had; the first from 0)
//	                                  (x, y: 0..1 of the frame from its top left; see package zone)
//	POST /api/zones {"cam", "zones"[, "set": ms | "from": ms | "merge": true, "set": ms]}
//	                                  replace the current zones; or the set starting at set; or start
//	                                  a new set at from (the camera moved then); or drop a set so the
//	                                  one before carries on
//	GET /api/paths?cam=&from=&to=     {"paths": [{"kind", "event", "ignored", "pts": [[t, x, y], ...]}]}:
//	                                  how each object the detector followed moved, those seen
//	                                  between from and to (at most an hour apart); t in Unix ms,
//	                                  x, y where its feet were (as for zones)
//	GET /crop?cam=&t=&o=              a search result's JPEG
//	GET /api/storage                  {"disk": {"total", "used", "avail"}, "thumbs", "cams": [{"cam",
//	                                  "bytes", "search", "other", "hours": [[start, bytes, search bytes,
//	                                  seconds recorded], ...], "policy": {"retain" (ns), "minFree",
//	                                  "sweep", "removed": [...]}}]}: what the store keeps and how it
//	                                  makes room (policy as the recorder wrote it, see tsv.Retention)
//
// /api/day?...&hidden=1 also lists hidden events, flagged "hidden". Events
// whose objects all stayed in the camera's ignore zones are flagged
// "ignored", and the camera's motion the detector looked at and found
// nothing in "empty"; the page leaves both out unless asked. Writes
// must be JSON; each one is appended to the audit log with who made it.
//
// It has no login of its own: listen on localhost and reach it through
// something that does (tailscale serve, an SSH tunnel). Who is asking comes
// from the Tailscale-User-Login header tailscale serve adds; without it
// the request came from this machine and counts as "local".
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/fmp4"
	"git.catkin.dev/tauraamui/tsv/night"
	"git.catkin.dev/tauraamui/tsv/redact"
	"git.catkin.dev/tauraamui/tsv/search"
)

//go:embed static
var static embed.FS

func init() {
	// Not in Go's built-in table; browsers want this type for the manifest.
	mime.AddExtensionType(".webmanifest", "application/manifest+json")
}

// MaxRange caps one /video request; a player asks again to go further.
const MaxRange = 2 * time.Hour

// Options configure a Handler.
type Options struct {
	// ThumbDir caches thumbnails; empty means render every request.
	ThumbDir string
	// AuditLog is the JSON-lines file of who hid, restored or bookmarked
	// what; it also keeps bookmark notes. Empty: kept in memory only.
	AuditLog string
	// Writers are the Tailscale logins (or "local") allowed to change
	// anything; empty means everyone who can reach the server.
	Writers []string
	// Search embeds descriptions for /api/search; nil turns search off.
	Search Embedder
	// Detector loads the object detector for redacted downloads (called
	// on first use); nil: they can hide zones only.
	Detector func() (redact.Detector, error)
	// RedactDir holds redacted downloads while they are made and for an
	// hour after; empty: a new directory under the system's temporary one.
	RedactDir string
}

// Handler serves the API, the video and the page.
func Handler(store tsv.Store, opts Options) http.Handler {
	s := &server{store: store, thumbDir: opts.ThumbDir, thumbSem: make(chan struct{}, 2),
		audit: openAudit(opts.AuditLog), writers: opts.Writers, embedder: opts.Search,
		index: &search.Index{Store: store, Model: search.ModelMobileCLIPS2}}
	s.redact = newRedactor(opts.RedactDir, opts.Detector)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cameras", s.cameras)
	mux.HandleFunc("GET /api/at", s.at)
	mux.HandleFunc("GET /api/day", s.day)
	mux.HandleFunc("GET /video", s.video)
	mux.HandleFunc("GET /live", s.live)
	mux.HandleFunc("GET /download", s.download)
	mux.HandleFunc("GET /thumb", s.thumb)
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("POST /api/hide", s.hide)
	mux.HandleFunc("POST /api/restore", s.restore)
	mux.HandleFunc("POST /api/bookmark", s.bookmarkHandler)
	mux.HandleFunc("GET /api/search", s.searchHandler)
	mux.HandleFunc("GET /crop", s.crop)
	mux.HandleFunc("GET /api/zones", s.zones)
	mux.HandleFunc("POST /api/zones", s.saveZones)
	mux.HandleFunc("GET /api/paths", s.paths)
	mux.HandleFunc("GET /api/storage", s.storage)
	mux.HandleFunc("GET /api/redact/plan", s.redactPlan)
	mux.HandleFunc("POST /api/redact/render", s.redactRender)
	mux.HandleFunc("GET /api/redact/render", s.renderStatus)
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(sub))
	return mux
}

type server struct {
	store    tsv.Store
	thumbDir string
	thumbSem chan struct{} // ffmpeg processes at once
	audit    *audit
	writers  []string
	embedder Embedder
	index    *search.Index
	zoneMu   sync.Mutex // one zone save at a time
	secs     hourSecs   // /api/storage: seconds recorded in closed hour files
	redact   *redactor
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func ms(ns int64) int64 { return ns / int64(time.Millisecond) }

// wholeMS takes a time the page gave in milliseconds to the end of that
// millisecond. Times sent out are cut down to the millisecond, so a
// keyframe comes back as a moment just before itself: "the keyframe at or
// before" it would otherwise be the one before (two seconds early on cam1).
func wholeMS(ns int64) int64 { return ns + int64(time.Millisecond) - 1 }

// param reads a required query parameter.
func param(r *http.Request, name string) (string, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return "", errors.New("missing " + name)
	}
	return v, nil
}

// msParam reads a Unix-millisecond parameter as nanoseconds.
func msParam(r *http.Request, name string) (int64, error) {
	v, err := param(r, name)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, errors.New(name + ": want Unix milliseconds")
	}
	return n * int64(time.Millisecond), nil
}

// camera reads cam and checks it is one of the store's cameras, so the
// name can never walk out of the store directory.
func (s *server) camera(r *http.Request) (string, error) {
	cam, err := param(r, "cam")
	if err != nil {
		return "", err
	}
	cams, err := s.store.Cameras()
	if err != nil {
		return "", err
	}
	for _, c := range cams {
		if c == cam {
			return cam, nil
		}
	}
	return "", errors.New("unknown camera " + strconv.Quote(cam))
}

func (s *server) cameras(w http.ResponseWriter, r *http.Request) {
	cams, err := s.store.Cameras()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if cams == nil {
		cams = []string{}
	}
	writeJSON(w, cams)
}

func (s *server) at(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := msParam(r, "t")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("after") == "1" {
		next, err := s.after(cam, wholeMS(t))
		if err != nil {
			http.Error(w, "no footage after that time", http.StatusNotFound)
			return
		}
		pos, err := s.store.At(cam, next)
		if err != nil {
			http.Error(w, "no footage after that time", http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"keyframe": ms(pos.KeyTS), "t": ms(next + int64(time.Millisecond) - 1)})
		return
	}
	pos, err := s.store.At(cam, wholeMS(t))
	if err != nil {
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"keyframe": ms(pos.KeyTS)})
}

// after finds the first video frame recorded after t (ns), looking a day
// ahead. It reads from the keyframe before t, so after a gap that is a few
// frames at most.
func (s *server) after(cam string, t int64) (int64, error) {
	var next int64
	_, err := s.store.Frames(cam, t, t+int64(24*time.Hour), func(rec tsv.Record) error {
		if rec.TS > t {
			next = rec.TS
			return errFound
		}
		return nil
	})
	if next != 0 {
		return next, nil
	}
	if err == nil {
		err = tsv.ErrNoFootage
	}
	return 0, err
}

var errFound = errors.New("found")

// flushWriter pushes each fragment to the client as soon as it is written.
type flushWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

func (s *server) video(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	from, err := msParam(r, "from")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	to := from + int64(MaxRange)
	if r.URL.Query().Get("to") != "" {
		if to, err = msParam(r, "to"); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		to = min(to, from+int64(MaxRange))
	}
	if to <= from {
		http.Error(w, "to must be after from", http.StatusBadRequest)
		return
	}
	pos, err := s.store.At(cam, wholeMS(from))
	if err != nil {
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-TSV-Start", strconv.FormatInt(ms(pos.KeyTS), 10))
	mx := fmp4.NewMuxer(flushWriter{w, http.NewResponseController(w)}, nil)
	mx.StopAtGap = true // so the page's clock (X-TSV-Start + play time) never drifts
	ctx := r.Context()
	_, err = s.store.Frames(cam, wholeMS(from), to, func(rec tsv.Record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return mx.WriteFrame(rec.TS, rec.Key(), rec.Payload)
	})
	if err == nil {
		err = mx.Flush()
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, fmp4.ErrNewSPS) && !errors.Is(err, fmp4.ErrGap) {
		log.Printf("video %s %d: %v", cam, ms(from), err)
	}
}

// MaxDay caps one /api/day request.
const MaxDay = 7 * 24 * time.Hour

// Event is one event as the API returns it.
type Event struct {
	ID         string  `json:"id"` // for hide and restore
	Kind       string  `json:"kind"`
	Start      int64   `json:"start"`
	End        int64   `json:"end"`
	Preroll    int64   `json:"preroll"` // keyframe to start playing from
	Confidence float32 `json:"confidence"`
	Ongoing    bool    `json:"ongoing,omitempty"`
	Annotated  bool    `json:"annotated,omitempty"` // added after recording (detector or by hand)
	Hidden     bool    `json:"hidden,omitempty"`
	Ignored    bool    `json:"ignored,omitempty"` // every object in it stayed in ignore zones
	Empty      bool    `json:"empty,omitempty"`   // camera motion the detector examined and found nothing in
	Note       string  `json:"note,omitempty"`    // a bookmark's note
	By         string  `json:"by,omitempty"`      // who bookmarked it
	Last       *Change `json:"last,omitempty"`    // the latest hide, restore or bookmark
}

// Change is who last changed an event, and when.
type Change struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	Time   int64  `json:"time"` // ms
}

func (s *server) event(c tsv.Clip, hidden bool) Event {
	e := Event{ID: clipID(c), Kind: c.Kind.String(), Start: ms(c.Start), End: ms(c.End), Preroll: ms(c.Start),
		Confidence: c.Confidence, Ongoing: c.Ongoing, Annotated: c.Annotated, Hidden: hidden}
	if len(c.Segments) > 0 {
		// Rounded up: truncating would land just before the keyframe, and
		// playing from there would start at the keyframe before it.
		e.Preroll = ms(c.Segments[0].KeyTS + int64(time.Millisecond) - 1)
	}
	if last, bm, ok := s.audit.lookup(c.Camera, e.ID); ok {
		e.Last = &Change{Action: last.Action, Name: last.Name, Time: last.Time.UnixMilli()}
		e.Note, e.By = bm.Note, bm.Name
	}
	return e
}

func (s *server) day(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	from, err := msParam(r, "from")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	to, err := msParam(r, "to")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if to <= from || to-from > int64(MaxDay) {
		http.Error(w, "to must be after from, at most 7 days on", http.StatusBadRequest)
		return
	}
	spans, err := s.store.Coverage(cam, from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	clips, _, err := s.store.Find(tsv.Query{Cameras: []string{cam}, From: from, To: to})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var gone []tsv.Clip
	if r.URL.Query().Get("hidden") == "1" {
		if gone, _, err = s.store.Find(tsv.Query{Cameras: []string{cam}, From: from, To: to, Deleted: true}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	cov := make([][2]int64, 0, len(spans))
	for _, sp := range spans {
		cov = append(cov, [2]int64{ms(sp.Start), ms(sp.End)})
	}
	ig, err := s.ignorer(cam, from-int64(time.Minute), to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	evs := make([]Event, 0, len(clips)+len(gone))
	for i, c := range append(clips, gone...) {
		e := s.event(c, i >= len(clips))
		e.Ignored = ig.ignored(c)
		e.Empty = empty(c, clips)
		evs = append(evs, e)
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].Start < evs[j].Start })
	nl, err := night.Load(s.store, cam)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	nights := nl.Between(ms(from), ms(to))
	if n := len(nights); n > 0 && nl.Night && nights[n-1][1] == nl.Checked {
		nights[n-1][1] = min(time.Now().UnixMilli(), ms(to)) // still dark
	}
	nightNow := nl.Night && len(nights) > 0 && nights[len(nights)-1][1] >= min(time.Now().UnixMilli(), ms(to))
	// Night-only zones with nothing moving in them, by lower-case name; a
	// zone still so now runs on like the night.
	still := nl.StillBetween(ms(from), ms(to))
	stillNow := []string{}
	for name, z := range nl.Zones {
		if sp := still[name]; z.Quiet && len(sp) > 0 && sp[len(sp)-1][1] == nl.Watched {
			sp[len(sp)-1][1] = min(time.Now().UnixMilli(), ms(to))
			stillNow = append(stillNow, name)
		}
	}
	sort.Strings(stillNow)
	writeJSON(w, map[string]any{"coverage": cov, "events": evs, "night": nights, "nightNow": nightNow, "still": still, "stillNow": stillNow})
}

// emptySlack is how far apart a detection may be from a motion event and
// still count as what moved in it.
const emptySlack = 2 * time.Second

// empty reports whether c is the camera's motion that the offline detector
// has examined and found no object in: no detection in all (the events not
// hidden; a detection hidden as wrong does not count) overlaps it. Insects and snow lit up by the
// camera's infrared, rain, shadows.
func empty(c tsv.Clip, all []tsv.Clip) bool {
	if c.Kind != tsv.KindMotion || c.Annotated || c.Analysed == 0 || c.Ongoing {
		return false
	}
	for _, o := range all {
		if !o.Annotated || o.Kind == tsv.KindMotion || o.Kind == tsv.KindManual {
			continue
		}
		if o.Start <= c.End+int64(emptySlack) && o.End >= c.Start-int64(emptySlack) {
			return false
		}
	}
	return true
}

// LiveIdle is how long /live waits for a frame before giving up.
const LiveIdle = 10 * time.Second

// liveWriter sends the response headers with the first bytes, once the
// muxer knows the stream's start time and codec.
type liveWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	mx      *fmp4.Muxer
	started bool
}

func (l *liveWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		h := l.w.Header()
		h.Set("Content-Type", "video/mp4")
		h.Set("Cache-Control", "no-store")
		h.Set("X-TSV-Start", strconv.FormatInt(ms(l.mx.StartTS()), 10))
		h.Set("X-TSV-Codec", l.mx.Info().Codec())
		h.Set("X-Accel-Buffering", "no")
	}
	n, err := l.w.Write(p)
	if err == nil {
		err = l.rc.Flush()
	}
	return n, err
}

func (s *server) live(w http.ResponseWriter, r *http.Request) {
	cam, err := s.camera(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	lw := &liveWriter{w: w, rc: http.NewResponseController(w)}
	mx := fmp4.NewMuxer(lw, nil)
	mx.FragmentDur = 250 * time.Millisecond // don't hold frames back for a whole GOP
	lw.mx = mx
	ctx := r.Context()
	err = s.store.Follow(ctx, cam, LiveIdle, func(rec tsv.Record) error {
		return mx.WriteFrame(rec.TS, rec.Key(), rec.Payload)
	})
	if !lw.started {
		if errors.Is(err, tsv.ErrNotRecording) || errors.Is(err, os.ErrNotExist) {
			http.Error(w, "camera not recording", http.StatusServiceUnavailable)
		} else if err != nil && ctx.Err() == nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, tsv.ErrNotRecording) && !errors.Is(err, fmp4.ErrNewSPS) {
		log.Printf("live %s: %v", cam, err)
	}
}
