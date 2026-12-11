package web

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Write actions: hiding and restoring events, and bookmarks. Who did each
// one comes from the Tailscale-User-Login header that tailscale serve adds
// for people on the tailnet; a request without it came from this machine
// and counts as "local". Every change is appended to the audit log, which
// is also where bookmark notes and "hidden by" live: the store's event
// table has no room for them.

// BookmarkSpan is how long a bookmark lasts from the instant it marks.
const BookmarkSpan = 10 * time.Second

// BookmarkPreroll is the footage a bookmark's clip starts with before it.
const BookmarkPreroll = 5 * time.Second

// Entry is one line of the audit log.
type Entry struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user"` // Tailscale login, or "local"
	Name   string    `json:"name,omitempty"`
	Action string    `json:"action"` // hide, restore, bookmark, zones, zones from, zones merge
	Cam    string    `json:"cam"`
	ID     string    `json:"id,omitempty"`
	Kind   string    `json:"kind,omitempty"`
	Start  int64     `json:"start,omitempty"` // ms
	End    int64     `json:"end,omitempty"`   // ms
	Note   string    `json:"note,omitempty"`
	// zones, "zones from", "zones merge": the set as saved (none for a
	// merge), and when the set starts (ms; 0: the first).
	Zones []zone.Zone `json:"zones,omitempty"`
	Set   int64       `json:"set,omitempty"`
}

// audit is the append-only log plus, per event, the latest change and the
// bookmark that made it, if any.
type audit struct {
	mu       sync.Mutex
	path     string
	last     map[string]Entry // cam/id -> latest entry
	bookmark map[string]Entry // cam/id -> the bookmark entry
}

func openAudit(path string) *audit {
	a := &audit{path: path, last: map[string]Entry{}, bookmark: map[string]Entry{}}
	if path == "" {
		return a
	}
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("audit log: %v", err)
		}
		return a
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			a.note(e)
		}
	}
	return a
}

func (a *audit) note(e Entry) {
	if e.ID == "" {
		return // not about an event (zones)
	}
	k := e.Cam + "/" + e.ID
	a.last[k] = e
	if e.Action == "bookmark" {
		a.bookmark[k] = e
	}
}

func (a *audit) add(e Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.path != "" {
		if err := os.MkdirAll(filepath.Dir(a.path), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(a.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(e)
		_, err = f.Write(append(b, '\n'))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	a.note(e)
	return nil
}

func (a *audit) lookup(cam, id string) (last, bookmark Entry, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	last, ok = a.last[cam+"/"+id]
	bookmark = a.bookmark[cam+"/"+id]
	return
}

// clipID names a clip across requests: its start (ns), kind, and whether
// it was added after recording. Those three are what Find can match on.
func clipID(c tsv.Clip) string {
	a := 0
	if c.Annotated {
		a = 1
	}
	return fmt.Sprintf("%d.%d.%d", c.Start, c.Kind, a)
}

func parseClipID(id string) (start int64, kind tsv.Kind, annotated bool, err error) {
	p := strings.Split(id, ".")
	if len(p) != 3 {
		return 0, 0, false, errors.New("bad event id")
	}
	start, err1 := strconv.ParseInt(p[0], 10, 64)
	k, err2 := strconv.ParseUint(p[1], 10, 16)
	if err1 != nil || err2 != nil || (p[2] != "0" && p[2] != "1") {
		return 0, 0, false, errors.New("bad event id")
	}
	return start, tsv.Kind(k), p[2] == "1", nil
}

// findClip looks an id up among the hidden (deleted) or the shown events.
// The window reaches a day on so every hour-file piece of a long event is
// found, not just the first.
func (s *server) findClip(cam, id string, deleted bool) (tsv.Clip, error) {
	start, kind, annotated, err := parseClipID(id)
	if err != nil {
		return tsv.Clip{}, err
	}
	clips, _, err := s.store.Find(tsv.Query{Cameras: []string{cam}, Kinds: kind.Bit(),
		From: start, To: start + int64(24*time.Hour), Deleted: deleted})
	if err != nil {
		return tsv.Clip{}, err
	}
	for _, c := range clips {
		if c.Start == start && c.Annotated == annotated {
			return c, nil
		}
	}
	return tsv.Clip{}, errNoEvent
}

var errNoEvent = errors.New("no such event")

// User is who is asking, as tailscale serve tells it.
type User struct {
	Login    string `json:"login"`
	Name     string `json:"name"`
	CanWrite bool   `json:"canWrite"`
	Search   bool   `json:"search"` // the server can search by description
	Redact   bool   `json:"redact"` // the server can hide people in downloads
}

func (s *server) user(r *http.Request) User {
	u := User{Login: r.Header.Get("Tailscale-User-Login"), Name: r.Header.Get("Tailscale-User-Name")}
	if u.Login == "" {
		u.Login = "local"
	}
	if u.Name == "" {
		u.Name = u.Login
	}
	u.CanWrite = len(s.writers) == 0 || slices.Contains(s.writers, u.Login)
	u.Search = s.embedder != nil
	u.Redact = s.redact != nil && s.redact.detector != nil
	return u
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.user(r))
}

// writeRequest checks a write: allowed for this user, JSON (so a page on
// another site cannot send it without a preflight this server never
// answers) and not marked cross-site by the browser. It decodes the body.
func (s *server) writeRequest(w http.ResponseWriter, r *http.Request, body any) (User, bool) {
	u := s.user(r)
	if !u.CanWrite {
		http.Error(w, u.Login+" may only watch", http.StatusForbidden)
		return u, false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return u, false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "want application/json", http.StatusUnsupportedMediaType)
		return u, false
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(body); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return u, false
	}
	return u, true
}

// checkCam is camera() for a name from a request body.
func (s *server) checkCam(cam string) error {
	cams, err := s.store.Cameras()
	if err != nil {
		return err
	}
	if !slices.Contains(cams, cam) {
		return errors.New("unknown camera " + strconv.Quote(cam))
	}
	return nil
}

// hide (POST /api/hide) and restore (POST /api/restore) take {"cam", "id"}.
func (s *server) hide(w http.ResponseWriter, r *http.Request)    { s.setHidden(w, r, true) }
func (s *server) restore(w http.ResponseWriter, r *http.Request) { s.setHidden(w, r, false) }

func (s *server) setHidden(w http.ResponseWriter, r *http.Request, hide bool) {
	var req struct{ Cam, ID string }
	u, ok := s.writeRequest(w, r, &req)
	if !ok {
		return
	}
	if err := s.checkCam(req.Cam); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c, err := s.findClip(req.Cam, req.ID, !hide)
	if errors.Is(err, errNoEvent) {
		// Already done (by the other person, or a second tap) is fine.
		if _, err2 := s.findClip(req.Cam, req.ID, hide); err2 == nil {
			writeJSON(w, map[string]any{"ok": true, "already": true})
			return
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	action := "hide"
	if hide {
		err = s.store.Remove(c)
	} else {
		action = "restore"
		err = s.store.Restore(c)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.log(u, action, c, "")
	writeJSON(w, map[string]any{"ok": true})
}

// bookmark (POST /api/bookmark) takes {"cam", "t": ms, "note"} and adds a
// manual event from t for BookmarkSpan. It returns the new event.
func (s *server) bookmarkHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cam  string
		T    int64
		Note string
	}
	u, ok := s.writeRequest(w, r, &req)
	if !ok {
		return
	}
	if err := s.checkCam(req.Cam); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	if len(req.Note) > 500 {
		http.Error(w, "note too long (500 bytes at most)", http.StatusBadRequest)
		return
	}
	start := req.T * int64(time.Millisecond)
	_, err := s.store.Annotate(tsv.Annotation{Camera: req.Cam, Kind: tsv.KindManual, Confidence: 1,
		Start: start, End: start + int64(BookmarkSpan), Preroll: BookmarkPreroll})
	switch {
	case errors.Is(err, tsv.ErrNoFootageAt), errors.Is(err, tsv.ErrNotYet):
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c, err := s.findClip(req.Cam, clipID(tsv.Clip{Start: start, Kind: tsv.KindManual, Annotated: true}), false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log(u, "bookmark", c, req.Note)
	writeJSON(w, s.event(c, false))
}

func (s *server) log(u User, action string, c tsv.Clip, note string) {
	e := Entry{Time: time.Now().UTC().Truncate(time.Second), User: u.Login, Name: u.Name, Action: action,
		Cam: c.Camera, ID: clipID(c), Kind: c.Kind.String(), Start: ms(c.Start), End: ms(c.End), Note: note}
	if err := s.audit.add(e); err != nil {
		log.Printf("audit log: %v", err)
	}
	log.Printf("%s %s %s %s %s", u.Login, action, c.Camera, c.Kind, time.Unix(0, c.Start).Local().Format("2006-01-02 15:04:05"))
}
