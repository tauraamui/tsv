package main

import (
	"sync"

	"flag"
	"fmt"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/detect/yolox"
	"git.catkin.dev/tauraamui/tsv/redact"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/web"
)

// cmdServe runs the web front end. It has no login: keep it on localhost
// and reach it through tailscale serve or an SSH tunnel.
func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	root := fs.String("root", defaultRoot(), "store directory ($TSV_ROOT)")
	addr := fs.String("addr", "127.0.0.1:8484", "listen address")
	thumbs := fs.String("thumbs", defaultThumbDir(), "thumbnail cache directory (empty: no cache)")
	auditLog := fs.String("audit", defaultAuditLog(), "log of who hid, restored or bookmarked events (JSON lines)")
	writers := fs.String("writers", "", "comma-separated Tailscale logins (or local) allowed to hide and bookmark; empty: everyone")
	clipDir := fs.String("clip", defaultClipDir(), "MobileCLIP model directory for search by description (empty: no search)")
	ortLib := fs.String("ort", "/usr/lib/libonnxruntime.so", "ONNX Runtime shared library")
	model := fs.String("model", defaultModel(), "YOLOX ONNX model for hiding people in downloads (empty: zones only)")
	threads := fs.Int("threads", 4, "CPU threads for hiding people in downloads")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "serving %s on http://%s\n", *root, ln.Addr())
	if *thumbs != "" {
		go func() {
			for {
				web.PruneThumbs(*thumbs, 8*24*time.Hour)
				time.Sleep(24 * time.Hour)
			}
		}()
	}
	opts := web.Options{ThumbDir: *thumbs, AuditLog: *auditLog, Writers: splitList(*writers)}
	if *clipDir != "" && clip.Available(*clipDir, "text_model.onnx") {
		opts.Search = &lazyText{dir: *clipDir, lib: *ortLib}
	} else if *clipDir != "" {
		fmt.Fprintf(os.Stderr, "no search model in %s: search is off\n", *clipDir)
	}
	if *model != "" {
		if _, err := os.Stat(*model); err == nil {
			opts.Detector = (&lazyDetector{path: *model, lib: *ortLib, threads: *threads}).load
		} else {
			fmt.Fprintf(os.Stderr, "no detector model at %s: redacted downloads can hide zones only\n", *model)
		}
	}
	srv := &http.Server{
		Handler:           web.Handler(tsv.Store{Root: *root}, opts),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.Serve(ln)
}

func defaultThumbDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "tsv", "thumbs")
}

// defaultAuditLog is $XDG_STATE_HOME/tsv/audit.jsonl (~/.local/state).
func defaultAuditLog() string {
	d := os.Getenv("XDG_STATE_HOME")
	if d == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		d = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(d, "tsv", "audit.jsonl")
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// lazyDetector loads the YOLOX model on the first redacted download.
// The server runs one redaction at a time, so one model is enough.
type lazyDetector struct {
	path, lib string
	threads   int
	once      sync.Once
	det       redact.Detector
	err       error
}

func (l *lazyDetector) load() (redact.Detector, error) {
	l.once.Do(func() {
		if l.err = clip.Init(l.lib); l.err != nil {
			return
		}
		m, err := yolox.Load(l.path, l.threads)
		if err != nil {
			l.err = err
			return
		}
		l.det = func(bgr []byte, w, h int) ([]detect.Box, error) { return m.Detect(bgr, w, h, redactConf) }
	})
	return l.det, l.err
}
