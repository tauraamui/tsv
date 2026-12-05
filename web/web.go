// Package web serves a TSV store over HTTP: JSON for the camera list and
// lookups, and video as fragmented MP4 that a browser <video> element (or
// an Android player) can play as it arrives. It only reads the store.
//
// Times in the API are Unix milliseconds.
//
//	GET /api/cameras                  ["cam1", ...]
//	GET /api/at?cam=&t=               {"keyframe": ms, "file": "..."}: where playback of t starts
//	GET /video?cam=&from=[&to=]       fMP4 from the keyframe at or before from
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
	"strconv"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/fmp4"
)

//go:embed static
var static embed.FS

// MaxRange caps one /video request; a player asks again to go further.
const MaxRange = 2 * time.Hour

// Handler serves the API, the video and the page.
func Handler(store tsv.Store) http.Handler {
	s := &server{store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cameras", s.cameras)
	mux.HandleFunc("GET /api/at", s.at)
	mux.HandleFunc("GET /video", s.video)
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(sub))
	return mux
}

type server struct {
	store tsv.Store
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
