package web

// Redacted downloads: the Clip panel can hide people (or vehicles, or
// animals) and whole zones in what it downloads, and show beforehand what
// would be hidden, so one person (whoever made the video) can be left in.
//
//	GET  /api/redact/plan?cam=&from=&to=&kinds=person[,vehicle,animal]
//	     {"state": "running"|"ready"|"failed", "stage", "done" (0..1), "error",
//	      "hold" (ms), "objects": [{"id", "kind", "best", "boxes": [[t, x1, y1, x2, y2], ...]}]}:
//	     finds and follows the objects to hide, starting the work on the first
//	     request and reporting on it after; poll until ready. Boxes are where
//	     each object was, grown as they will be hidden (x, y: 0..1 of the
//	     frame); each is hidden from hold before it was seen until hold after
//	     (see redact.Object.At).
//	POST /api/redact/render {"cam", "from", "to", "kinds", "zones", "keep"}
//	     {"id"}: make the redacted MP4, objects whose ids are in keep left visible
//	GET  /api/redact/render?id=   {"state", "stage", "done", "error", "frames", "hidden"}
//	GET  /download?render=id      the finished MP4 (kept for an hour)
//
// One job runs at a time (they decode and, for renders, encode the whole
// clip); the rest wait their turn.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/redact"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// MaxRedact caps a redacted download: it is decoded and encoded again, at
// about real time.
const MaxRedact = 10 * time.Minute

// redactKeep is how long finished jobs (and rendered files) are kept.
const redactKeep = time.Hour

// redactHold is redact.Options.Hold for downloads, and what the page
// draws with.
const redactHold = 500 * time.Millisecond

type redactJob struct {
	mu      sync.Mutex
	state   string // running, ready, failed
	stage   string // waiting, exporting, analysing, encoding, packaging
	done    float64
	err     string
	made    time.Time
	objects []redact.Object // plans
	file    string          // renders: the MP4
	name    string          // its download name
	stats   redact.Stats
	ready   chan struct{} // closed when the job ends
}

func newJob() *redactJob {
	return &redactJob{state: "running", stage: "waiting", made: time.Now(), ready: make(chan struct{})}
}

func (j *redactJob) progress(stage string, done, total int) {
	j.mu.Lock()
	j.stage = stage
	if total > 0 {
		j.done = min(1, float64(done)/float64(total))
	}
	j.mu.Unlock()
}

func (j *redactJob) finish(err error) {
	j.mu.Lock()
	if err != nil {
		j.state, j.err = "failed", err.Error()
	} else {
		j.state, j.done = "ready", 1
	}
	j.made = time.Now()
	j.mu.Unlock()
	close(j.ready)
}

type redactor struct {
	mu       sync.Mutex
	plans    map[string]*redactJob
	renders  map[string]*redactJob
	turn     chan struct{} // one job at a time
	dir      string        // made on first use
	dirOnce  sync.Once
	dirErr   error
	detector func() (redact.Detector, error)
}

func newRedactor(dir string, detector func() (redact.Detector, error)) *redactor {
	return &redactor{plans: map[string]*redactJob{}, renders: map[string]*redactJob{},
		turn: make(chan struct{}, 1), dir: dir, detector: detector}
}

// workdir is where jobs keep their files, made on first use.
func (rd *redactor) workdir() (string, error) {
	rd.dirOnce.Do(func() {
		if rd.dir == "" {
			rd.dir, rd.dirErr = os.MkdirTemp("", "tsv-redact-")
		} else {
			rd.dirErr = os.MkdirAll(rd.dir, 0o700)
		}
	})
	return rd.dir, rd.dirErr
}

// prune drops jobs finished over redactKeep ago, and their files.
func (rd *redactor) prune() {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	old := func(j *redactJob) bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.state != "running" && time.Since(j.made) > redactKeep
	}
	for k, j := range rd.plans {
		if old(j) {
			delete(rd.plans, k)
		}
	}
	for k, j := range rd.renders {
		if old(j) {
			if j.file != "" {
				os.Remove(j.file)
			}
			delete(rd.renders, k)
		}
	}
}

// redactReq says what to redact; times in ms.
type redactReq struct {
	Cam   string   `json:"cam"`
	From  int64    `json:"from"`
	To    int64    `json:"to"`
	Kinds []string `json:"kinds"`
	Zones []string `json:"zones"`
	Keep  []int    `json:"keep"`
}

func (q *redactReq) check(s *server) (map[tsv.Kind]bool, error) {
	if err := s.checkCam(q.Cam); err != nil {
		return nil, err
	}
	if q.To <= q.From || time.Duration(q.To-q.From)*time.Millisecond > MaxRedact {
		return nil, fmt.Errorf("to must be after from, at most %v on", MaxRedact)
	}
	kinds := map[tsv.Kind]bool{}
	for _, n := range q.Kinds {
		k, err := tsv.ParseKind(strings.TrimSpace(n))
		if err != nil {
			return nil, err
		}
		if k != tsv.KindPerson && k != tsv.KindVehicle && k != tsv.KindAnimal {
			return nil, fmt.Errorf("the detector finds person, vehicle and animal, not %s", k)
		}
		kinds[k] = true
	}
	if len(kinds) > 0 && s.redact.detector == nil {
		return nil, errors.New("this server has no detector: only zones can be hidden")
	}
	if len(kinds) == 0 && len(q.Zones) == 0 {
		return nil, errors.New("nothing to hide: give kinds or zones")
	}
	return kinds, nil
}

// planKey names a plan: the same clip and kinds give the same objects.
func (q *redactReq) planKey(kinds map[tsv.Kind]bool) string {
	var ks []string
	for k := range kinds {
		ks = append(ks, k.String())
	}
	sort.Strings(ks)
	return fmt.Sprintf("%s|%d|%d|%s", q.Cam, q.From, q.To, strings.Join(ks, ","))
}

// sameSite refuses requests another site's page made the browser send:
// a plan or a render is no change to the store, but costs minutes of CPU.
func sameSite(w http.ResponseWriter, r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return false
	}
	return true
}

// clipFile is a clip's footage as raw H.264 in a temporary file, and the
// time of each frame in it.
func (s *server) clipFile(q *redactReq, name string) (string, []int64, error) {
	dir, err := s.redact.workdir()
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, name+".h264")
	f, err := os.Create(path)
	if err != nil {
		return "", nil, err
	}
	var stamps []int64
	err = s.store.ExportRange(q.Cam, wholeMS(q.From*int64(time.Millisecond)), q.To*int64(time.Millisecond), f,
		func(rec tsv.Record) { stamps = append(stamps, rec.TS) })
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && len(stamps) == 0 {
		err = tsv.ErrNoFootage
	}
	if err != nil {
		os.Remove(path)
		return "", nil, err
	}
	return path, stamps, nil
}

func token() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// plan returns the plan job for q, starting it if there is none.
func (s *server) plan(q *redactReq, kinds map[tsv.Kind]bool) *redactJob {
	key := q.planKey(kinds)
	s.redact.mu.Lock()
	j := s.redact.plans[key]
	if j != nil {
		j.mu.Lock()
		failed := j.state == "failed"
		j.mu.Unlock()
		if failed {
			j = nil // try again
		}
	}
	if j == nil {
		j = newJob()
		s.redact.plans[key] = j
		go func() {
			s.redact.turn <- struct{}{}
			defer func() { <-s.redact.turn }()
			j.finish(s.runPlan(j, q, kinds))
		}()
	}
	s.redact.mu.Unlock()
	return j
}

func (s *server) runPlan(j *redactJob, q *redactReq, kinds map[tsv.Kind]bool) error {
	j.progress("exporting", 0, 0)
	in, stamps, err := s.clipFile(q, "plan-"+token())
	if err != nil {
		return err
	}
	defer os.Remove(in)
	det, err := s.redact.detector()
	if err != nil {
		return err
	}
	objs, _, err := redact.Analyse(in, stamps, redact.Options{Detector: det, Kinds: kinds, Progress: j.progress})
	if err != nil {
		return err
	}
	j.mu.Lock()
	j.objects = objs
	j.mu.Unlock()
	return nil
}

type planObject struct {
	ID    int          `json:"id"`
	Kind  string       `json:"kind"`
	Best  float32      `json:"best"`
	Boxes [][5]float64 `json:"boxes"`
}

func (s *server) redactPlan(w http.ResponseWriter, r *http.Request) {
	if !sameSite(w, r) {
		return
	}
	s.redact.prune()
	q := &redactReq{}
	var err error
	if q.Cam, err = s.camera(r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if q.From, err = msParam(r, "from"); err == nil {
		q.To, err = msParam(r, "to")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q.From, q.To = ms(q.From), ms(q.To) // msParam gives ns
	q.Kinds = splitParam(r.URL.Query().Get("kinds"))
	if len(q.Kinds) == 0 {
		http.Error(w, "missing kinds", http.StatusBadRequest)
		return
	}
	kinds, err := q.check(s)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	j := s.plan(q, kinds)
	j.mu.Lock()
	defer j.mu.Unlock()
	out := map[string]any{"state": j.state, "stage": j.stage, "done": j.done, "error": j.err, "hold": redactHold.Milliseconds()}
	if j.state == "ready" {
		objs := make([]planObject, 0, len(j.objects))
		for _, ob := range j.objects {
			po := planObject{ID: ob.ID, Kind: ob.Kind.String(), Best: ob.Best}
			for _, sn := range ob.Seen {
				b := sn.Box
				po.Boxes = append(po.Boxes, [5]float64{float64(ms(sn.TS)), round4(b.X1), round4(b.Y1), round4(b.X2), round4(b.Y2)})
			}
			objs = append(objs, po)
		}
		out["objects"] = objs
	}
	writeJSON(w, out)
}

func round4(v float32) float64 { return float64(int(v*10000+0.5)) / 10000 }

func splitParam(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *server) redactRender(w http.ResponseWriter, r *http.Request) {
	if !sameSite(w, r) {
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "want application/json", http.StatusUnsupportedMediaType)
		return
	}
	var q redactReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	kinds, err := q.check(s)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var hist zone.History
	if len(q.Zones) > 0 {
		if hist, err = zone.LoadHistory(s.store, q.Cam); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, n := range q.Zones {
			if !slices.ContainsFunc(hist, func(set zone.Set) bool { _, ok := zone.Find(set.Zones, n); return ok }) {
				http.Error(w, fmt.Sprintf("%s has no zone called %q", q.Cam, n), http.StatusBadRequest)
				return
			}
		}
	}
	s.redact.prune()
	var plan *redactJob
	if len(kinds) > 0 {
		plan = s.plan(&q, kinds)
	}
	id := token()
	j := newJob()
	s.redact.mu.Lock()
	s.redact.renders[id] = j
	s.redact.mu.Unlock()
	go func() {
		if plan != nil {
			<-plan.ready // takes its own turn
		}
		s.redact.turn <- struct{}{}
		defer func() { <-s.redact.turn }()
		j.finish(s.runRender(j, id, &q, plan, hist))
	}()
	writeJSON(w, map[string]string{"id": id})
}

func (s *server) runRender(j *redactJob, id string, q *redactReq, plan *redactJob, hist zone.History) error {
	o := redact.Options{Hold: redactHold, Progress: j.progress, Keep: map[int]bool{}}
	if plan != nil {
		plan.mu.Lock()
		objs, perr := plan.objects, plan.err
		plan.mu.Unlock()
		if perr != "" {
			return errors.New("finding what to hide: " + perr)
		}
		o.Objects = objs
	}
	for _, k := range q.Keep {
		o.Keep[k] = true
	}
	if len(q.Zones) > 0 {
		o.Areas = func(ts int64) []zone.Zone {
			set := hist.At(ts)
			var out []zone.Zone
			for _, n := range q.Zones {
				if z, ok := zone.Find(set, n); ok {
					out = append(out, z)
				}
			}
			return out
		}
	}
	j.progress("exporting", 0, 0)
	in, stamps, err := s.clipFile(q, "render-"+id)
	if err != nil {
		return err
	}
	defer os.Remove(in)
	o.FPS = 30
	if n := len(stamps); n > 1 && stamps[n-1] > stamps[0] {
		o.FPS = float64(n-1) / time.Duration(stamps[n-1]-stamps[0]).Seconds()
	}
	h264 := filepath.Join(filepath.Dir(in), "render-"+id+".redacted.h264")
	defer os.Remove(h264)
	st, err := redact.File(in, h264, stamps, o)
	if err != nil {
		return err
	}
	j.progress("packaging", 0, 0)
	mp4 := filepath.Join(filepath.Dir(in), "render-"+id+".mp4")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-r", fmt.Sprintf("%.3f", o.FPS), "-f", "h264", "-i", h264, "-c", "copy", "-movflags", "+faststart", mp4)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(mp4)
		return fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(out)))
	}
	j.mu.Lock()
	j.file, j.stats = mp4, st
	j.name = fmt.Sprintf("%s_%s_redacted.mp4", q.Cam, time.Unix(0, stamps[0]).Format("2006-01-02_15-04-05"))
	j.mu.Unlock()
	return nil
}

func (s *server) renderStatus(w http.ResponseWriter, r *http.Request) {
	j := s.renderJob(r.URL.Query().Get("id"))
	if j == nil {
		http.Error(w, "no such render (they are kept for an hour)", http.StatusNotFound)
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	writeJSON(w, map[string]any{"state": j.state, "stage": j.stage, "done": j.done, "error": j.err,
		"frames": j.stats.Frames, "hidden": j.stats.Hidden})
}

func (s *server) renderJob(id string) *redactJob {
	s.redact.mu.Lock()
	defer s.redact.mu.Unlock()
	return s.redact.renders[id]
}

// downloadRender serves a finished render (GET /download?render=).
func (s *server) downloadRender(w http.ResponseWriter, r *http.Request, id string) {
	j := s.renderJob(id)
	if j == nil {
		http.Error(w, "no such render (they are kept for an hour)", http.StatusNotFound)
		return
	}
	j.mu.Lock()
	file, name, state := j.file, j.name, j.state
	j.mu.Unlock()
	if state != "ready" {
		http.Error(w, "not ready: "+state, http.StatusConflict)
		return
	}
	f, err := os.Open(file)
	if err != nil {
		http.Error(w, err.Error(), http.StatusGone)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}
