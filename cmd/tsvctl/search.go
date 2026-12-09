package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"git.catkin.dev/tauraamui/tsv/clip"
	"git.catkin.dev/tauraamui/tsv/search"
	"git.catkin.dev/tauraamui/tsv/zone"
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
	zoneName := fs.String("zone", "", "only objects that were in this zone (drawn in tsvctl serve's page)")
	how := fs.String("how", "in", "with -zone: in, enter (came into), cross (crossed) or stay")
	stay := fs.String("stay", "", "with -how stay: for at least this long (default 10s)")
	asTyped := fs.Bool("as-typed", false, "search the whole description, without reading a zone phrase or kind from it")
	out := fs.String("out", "", "write each result's crop here as a JPEG")
	dir := fs.String("clip", defaultClipDir(), "MobileCLIP model directory")
	lib := fs.String("ort", "/usr/lib/libonnxruntime.so", "ONNX Runtime shared library")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `usage: tsvctl search [flags] "description"

Ranks what the detector saw against a description, e.g.
  tsvctl search -last 7d "person wearing a pink top"
  tsvctl search -zone drive "person carrying a parcel"
  tsvctl search -zone drive -how cross "person walking"
  tsvctl search "person walking across my drive"     (the same, read from the words)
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
	// Read the description for a zone phrase and a kind; flags win.
	howSet := false
	fs.Visit(func(f *flag.Flag) { howSet = howSet || f.Name == "how" })
	if !*asTyped {
		names, err := zone.Names(store, cams)
		if err != nil {
			return err
		}
		u := search.Understand(text, names)
		var took []string
		if *zoneName == "" && u.Zone != "" {
			*zoneName = u.Zone
			if !howSet {
				*how = string(u.How)
			}
			took = append(took, fmt.Sprintf("zone %q, how %s", u.Zone, *how))
		}
		if q.kind == "" && u.Kind != 0 { // no -kind given (Kinds is then every kind)
			query.Kinds = u.Kind.Bit()
			took = append(took, "kind "+u.Kind.String())
		}
		if len(took) > 0 {
			text = u.Text
			fmt.Fprintf(os.Stderr, "read as %q, %s (-as-typed to search the words as they are)\n", text, strings.Join(took, ", "))
		}
	}
	var where search.Filter
	if *zoneName != "" {
		rule, err := zone.ParseRule(*how, *stay)
		if err != nil {
			return err
		}
		zs, err := zone.Lookup(store, cams, *zoneName)
		if err != nil {
			return err
		}
		cams = cams[:0]
		for c := range zs {
			cams = append(cams, c)
		}
		sort.Strings(cams)
		at, err := search.StoreZones(store, cams)
		if err != nil {
			return err
		}
		where = search.ZoneFilter(at, *zoneName, rule)
	}
	lt := &lazyText{dir: *dir, lib: *lib}
	vec, err := lt.Embed(search.Prompt(text))
	if err != nil {
		return err
	}
	x := &search.Index{Store: store, Model: clip.Model}
	hits, seen, err := x.Query(cams, query.From, query.To, query.Kinds, where, vec, *n)
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		if where != nil {
			if seen.Unchecked > 0 {
				return fmt.Errorf("nothing found; %d sightings had no path to check (none recorded for that object)", seen.Unchecked)
			}
			return errors.New("nothing seen in that zone in that range")
		}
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
	if seen.Unchecked > 0 {
		fmt.Fprintf(os.Stderr, "left out %d crops with no path to check (none recorded for that object)\n", seen.Unchecked)
	}
	return nil
}
