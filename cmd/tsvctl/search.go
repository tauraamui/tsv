package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/search"
)

func defaultClipDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/tsvdetect/mobileclip_s2")
}

// lazyText loads the text model on first use: it is large (about 250 MB
// resident) and most visits never search.
type lazyText struct {
	dir, lib string
	once     sync.Once
	m        *clip.TextModel
	err      error
}

func (l *lazyText) Embed(q string) ([]float32, error) {
	l.once.Do(func() {
		if !clip.Available(l.dir, "text_model.onnx") {
			l.err = fmt.Errorf("no search model in %s", l.dir)
			return
		}
		if l.err = clip.Init(l.lib); l.err == nil {
			l.m, l.err = clip.LoadText(l.dir, 2)
		}
	})
	if l.err != nil {
		return nil, l.err
	}
	return l.m.Embed(q)
}

func cmdSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	var q queryFlags
	q.register(fs)
	n := fs.Int("n", 10, "results")
	out := fs.String("out", "", "write each result's crop here as a JPEG")
	dir := fs.String("clip", defaultClipDir(), "MobileCLIP model directory")
	lib := fs.String("ort", "/usr/lib/libonnxruntime.so", "ONNX Runtime shared library")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `usage: tsvctl search [flags] "description"

Ranks what the detector saw against a description, e.g.
  tsvctl search -last 7d "person wearing a pink top"
Only footage analysed by tsvdetect with its search model is covered.`)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	text := strings.Join(fs.Args(), " ")
	if strings.TrimSpace(text) == "" {
		fs.Usage()
		os.Exit(2)
	}
	store, query, err := q.build()
	if err != nil {
		return err
	}
	// Unlike query, no -from means all of it.
	if q.from == "" && q.last == "" && !q.today {
		query.From = 0
	}
	if query.To == 0 {
		query.To = time.Now().UnixNano()
	}
	cams := query.Cameras
	if len(cams) == 0 {
		if cams, err = store.Cameras(); err != nil {
			return err
		}
	}
	lt := &lazyText{dir: *dir, lib: *lib}
	vec, err := lt.Embed(search.Prompt(text))
	if err != nil {
		return err
	}
	x := &search.Index{Store: store, Model: clip.Model}
	hits, seen, err := x.Query(cams, query.From, query.To, query.Kinds, vec, *n)
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		return errors.New("nothing indexed in that range (is tsvdetect running with its search model?)")
	}
	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tSCORE\tCAMERA\tKIND\tSEEN\tEVENT\tCROP")
	for i, h := range hits {
		crop := ""
		if *out != "" {
			r, err := search.ReadAt(h.Path, h.Offset)
			if err != nil {
				return err
			}
			crop = filepath.Join(*out, fmt.Sprintf("%02d-%s-%s.jpg", i+1, local(h.TS).Format("20060102-150405"), h.Kind))
			if err := os.WriteFile(crop, r.JPEG, 0o644); err != nil {
				return err
			}
		}
		event := "-"
		if h.Event != 0 {
			event = local(h.Event).Format("15:04:05")
		}
		fmt.Fprintf(tw, "%d\t%.3f\t%s\t%s\t%s\t%s\t%s\n", i+1, h.Similarity, h.Camera, h.Kind,
			local(h.TS).Format("2006-01-02 15:04:05"), event, crop)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "searched %d crops seen %s to %s\n", seen.Crops,
		local(seen.Oldest).Format("2006-01-02 15:04"), local(seen.Newest).Format("2006-01-02 15:04"))
	return nil
}
