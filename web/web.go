// Package web serves a TSV store over HTTP: JSON for the camera list and
// lookups, and video as fragmented MP4 that a browser <video> element (or
// an Android player) can play as it arrives. It only reads the store.
//
// Times in the API are Unix milliseconds.
//
//	GET /api/cameras                  ["cam1", ...]
//	GET /api/at?cam=&t=               {"keyframe": ms}: where playback of t starts
//	GET /api/day?cam=&from=&to=       {"coverage": [[start, end], ...], "events": [...]}
//	                                  (the caller picks the bounds, so "a day" is in its own time zone)
//	GET /video?cam=&from=[&to=]       fMP4 from the keyframe at or before from
//	GET /live?cam=                    fMP4 as it is recorded, from the newest keyframe; never ends
//	                                  (X-TSV-Start: first frame's ms, X-TSV-Codec: for MediaSource);
//	                                  503 if the camera is not recording
//	GET /download?cam=&from=&to=      a regular MP4 file (index first, Content-Length), at most MaxDownload
//	GET /thumb?cam=&t=                JPEG of the keyframe at or before t (needs ffmpeg; cached)
//
// It has no login of its own: listen on localhost and reach it through
// something that does (tailscale serve, an SSH tunnel).
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/fmp4"
)

//go:embed static
var static embed.FS

// MaxRange caps one /video request; a player asks again to go further.
const MaxRange = 2 * time.Hour

// Options configure a Handler.
type Options struct {
	// ThumbDir caches thumbnails; empty means render every request.
	ThumbDir string
}

// Handler serves the API, the video and the page.
func Handler(store tsv.Store, opts Options) http.Handler {
	s := &server{store: store, thumbDir: opts.ThumbDir, thumbSem: make(chan struct{}, 2)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cameras", s.cameras)
	mux.HandleFunc("GET /api/at", s.at)
	mux.HandleFunc("GET /api/day", s.day)
	mux.HandleFunc("GET /video", s.video)
	mux.HandleFunc("GET /live", s.live)
	mux.HandleFunc("GET /download", s.download)
	mux.HandleFunc("GET /thumb", s.thumb)
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(sub))
	return mux
}

type server struct {
	store    tsv.Store
	thumbDir string
	thumbSem chan struct{} // ffmpeg processes at once
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func ms(ns int64) int64 { return ns / int64(time.Millisecond) }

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
	pos, err := s.store.At(cam, t)
	if err != nil {
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"keyframe": ms(pos.KeyTS)})
}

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
	pos, err := s.store.At(cam, from)
	if err != nil {
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-TSV-Start", strconv.FormatInt(ms(pos.KeyTS), 10))
	mx := fmp4.NewMuxer(flushWriter{w, http.NewResponseController(w)}, nil)
	ctx := r.Context()
	_, err = s.store.Frames(cam, from, to, func(rec tsv.Record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return mx.WriteFrame(rec.TS, rec.Key(), rec.Payload)
	})
	if err == nil {
		err = mx.Flush()
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, fmp4.ErrNewSPS) {
		log.Printf("video %s %d: %v", cam, ms(from), err)
	}
}

// MaxDay caps one /api/day request.
const MaxDay = 7 * 24 * time.Hour

// Event is one event as the API returns it.
type Event struct {
	Kind       string  `json:"kind"`
	Start      int64   `json:"start"`
	End        int64   `json:"end"`
	Preroll    int64   `json:"preroll"` // keyframe to start playing from
	Confidence float32 `json:"confidence"`
	Ongoing    bool    `json:"ongoing,omitempty"`
	Annotated  bool    `json:"annotated,omitempty"` // added after recording (detector or by hand)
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
	cov := make([][2]int64, 0, len(spans))
	for _, sp := range spans {
		cov = append(cov, [2]int64{ms(sp.Start), ms(sp.End)})
	}
	evs := make([]Event, 0, len(clips))
	for _, c := range clips {
		e := Event{Kind: c.Kind.String(), Start: ms(c.Start), End: ms(c.End), Preroll: ms(c.Start),
			Confidence: c.Confidence, Ongoing: c.Ongoing, Annotated: c.Annotated}
		if len(c.Segments) > 0 {
			e.Preroll = ms(c.Segments[0].KeyTS)
		}
		evs = append(evs, e)
	}
	writeJSON(w, map[string]any{"coverage": cov, "events": evs})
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
