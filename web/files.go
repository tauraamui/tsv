package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/fmp4"
)

// MaxDownload caps one /download.
const MaxDownload = time.Hour

// download sends [from, to] as a regular MP4. The frames are read twice:
// once to size and index every sample, so the index goes first and the
// length is known, then again to send them.
func (s *server) download(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("render"); id != "" {
		s.downloadRender(w, r, id)
		return
	}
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
	if to <= from || to-from > int64(MaxDownload) {
		http.Error(w, fmt.Sprintf("to must be after from, at most %v on", MaxDownload), http.StatusBadRequest)
		return
	}
	f := fmp4.NewFile(nil)
	if _, err := s.store.Frames(cam, wholeMS(from), to, func(rec tsv.Record) error {
		return f.Add(rec.TS, rec.Key(), rec.Payload)
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	head, err := f.Header()
	if err != nil {
		http.Error(w, "no footage in that range", http.StatusNotFound)
		return
	}
	size, _ := f.Size()
	name := fmt.Sprintf("%s_%s.mp4", cam, time.Unix(0, f.StartTS()).Format("2006-01-02_15-04-05"))
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	if _, err := w.Write(head); err != nil {
		return
	}
	sent := int64(len(head))
	ctx := r.Context()
	_, err = s.store.Frames(cam, wholeMS(from), to, func(rec tsv.Record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, ok, err := f.Sample(rec.TS, rec.Payload)
		if err != nil || !ok {
			return err
		}
		sent += int64(len(b))
		_, err = w.Write(b)
		return err
	})
	if err == nil && sent != size {
		err = fmt.Errorf("sent %d of %d bytes (footage changed between passes)", sent, size)
	}
	if err != nil && ctx.Err() == nil {
		// Headers are gone: all that's left is to cut the response short.
		log.Printf("download %s %d: %v", cam, ms(from), err)
		panic(http.ErrAbortHandler)
	}
}

// thumb returns a small JPEG of the keyframe at or before t.
func (s *server) thumb(w http.ResponseWriter, r *http.Request) {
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
	pos, err := s.store.At(cam, wholeMS(t))
	if err != nil {
		http.Error(w, "no footage at that time", http.StatusNotFound)
		return
	}
	var cached string
	if s.thumbDir != "" {
		cached = filepath.Join(s.thumbDir, cam, strconv.FormatInt(ms(pos.KeyTS), 10)+".jpg")
		if b, err := os.ReadFile(cached); err == nil {
			sendJPEG(w, b)
			return
		}
	}
	var frame []byte
	f, err := tsv.Open(pos.File)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	extradata := f.Header.Extradata
	err = f.Records(pos.Offset, pos.KeyTS, func(rec tsv.Record) error {
		if rec.Key() && frame == nil {
			frame = rec.Payload
		}
		return nil
	})
	f.Close()
	if err != nil || frame == nil {
		http.Error(w, "keyframe unreadable", http.StatusInternalServerError)
		return
	}
	select {
	case s.thumbSem <- struct{}{}:
		defer func() { <-s.thumbSem }()
	case <-r.Context().Done():
		return
	}
	img, err := renderJPEG(r.Context(), append(append([]byte(nil), extradata...), frame...))
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			http.Error(w, "thumbnails need ffmpeg", http.StatusNotImplemented)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if cached != "" {
		if err := os.MkdirAll(filepath.Dir(cached), 0o750); err == nil {
			tmp := cached + ".tmp"
			if os.WriteFile(tmp, img, 0o640) == nil {
				os.Rename(tmp, cached)
			}
		}
	}
	sendJPEG(w, img)
}

func sendJPEG(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	// A keyframe never changes; footage past retention just 404s.
	w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
	w.Write(b)
}

// renderJPEG decodes one Annex-B keyframe with ffmpeg and scales it down.
func renderJPEG(ctx context.Context, annexB []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "nice", "-n", "10", "ffmpeg", "-v", "error", "-threads", "1",
		"-f", "h264", "-i", "pipe:0", "-frames:v", "1", "-vf", "scale=320:-2", "-q:v", "5", "-f", "image2", "-c:v", "mjpeg", "pipe:1")
	cmd.Stdin = bytes.NewReader(annexB)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if out.Len() == 0 {
		return nil, errors.New("ffmpeg produced no image")
	}
	return out.Bytes(), nil
}

// PruneThumbs removes cached thumbnails older than age (their footage has
// normally been deleted by then).
func PruneThumbs(dir string, age time.Duration) {
	cutoff := time.Now().Add(-age)
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().Before(cutoff) {
			os.Remove(p)
		}
		return nil
	})
}
