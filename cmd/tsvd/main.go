// Command tsvd records an RTSP camera into a TSV store, turning the
// camera's own motion/AI detections into events.
package main

import (
	"context"
	"flag"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/reolink"
	"git.catkin.dev/tauraamui/tsv/rtsp"
)

func main() {
	var (
		root     = flag.String("root", "/srv/cctv", "store directory")
		cam      = flag.String("cam", "cam1", "camera name (directory in the store)")
		envFile  = flag.String("env", "", "env file with <PREFIX>_HOST, _USER, _PASS (default ~/.config/cctv/<cam>.env)")
		stream   = flag.String("stream", "main", "main or sub")
		path     = flag.String("path", "", "RTSP path (default Reolink h264Preview_01_<stream>)")
		detect   = flag.Bool("detect", true, "poll the camera's motion/AI state for events")
		maskArea = flag.Bool("mask-ignore", true, "keep the camera's own motion detection out of ignore zones")
		poll     = flag.Duration("poll", 500*time.Millisecond, "detector poll interval")
		preroll  = flag.Duration("preroll", 5*time.Second, "footage kept before an event")
		postroll = flag.Duration("postroll", 5*time.Second, "an event ends this long after the detector goes quiet")
		retain   = flag.Duration("retain", 0, "delete hour files older than this (0 = keep)")
		minFree  = flag.Int64("min-free-gb", 5, "delete oldest hour files while free space is below this")
		watchOn  = flag.Bool("watchdog", true, "reboot the camera when its stream keeps stalling or its API stops answering")
		watchN   = flag.Int("watchdog-need", 8, "sick minutes, out of the last -watchdog-window, before a reboot")
		watchW   = flag.Int("watchdog-window", 10, "minutes the watchdog looks back over")
	)
	flag.Parse()
	if *envFile == "" {
		*envFile = reolink.EnvPath(*cam)
	}
	host, user, pass, err := reolink.LoadEnv(*envFile)
	if err != nil {
		log.Fatalf("env: %v", err)
	}
	if *path == "" {
		*path = "h264Preview_01_" + *stream
	}
	u := &url.URL{Scheme: "rtsp", User: url.UserPassword(user, pass), Host: host + ":554", Path: "/" + *path}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	store := tsv.Store{Root: *root}
	rec := &tsv.Recorder{Store: store, Camera: *cam, Codec: tsv.CodecH264, Preroll: *preroll}
	var mu sync.Mutex // guards rec
	h := &health{}

	if *detect {
		go detectLoop(ctx, &reolink.Client{Host: host, User: user, Pass: pass}, rec, &mu, *poll, *postroll, h)
	}
	go nightLoop(ctx, store, *cam, *retain)
	if *maskArea {
		go motionAreaLoop(ctx, &reolink.Client{Host: host, User: user, Pass: pass}, store, *cam)
	}
	if *watchOn {
		w := &watchdog{MinGaps: 3, Window: *watchW, Need: *watchN, Grace: 5 * time.Minute,
			Cooldown: 30 * time.Minute, MaxCooldown: 6 * time.Hour, Healed: 2 * time.Hour}
		ctl := &reolink.Client{Host: host, User: user, Pass: pass}
		go watch(ctx, h, w, ctl.Reboot)
	}
	go maintain(ctx, store, *cam, *retain, *minFree<<30, rec, &mu)

	backoff := time.Second
	for ctx.Err() == nil {
		err := recordOnce(ctx, u, rec, &mu, h)
		if ctx.Err() != nil {
			break
		}
		log.Printf("stream: %v; reconnecting in %v", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	mu.Lock()
	if err := rec.Close(); err != nil {
		log.Printf("close: %v", err)
	}
	mu.Unlock()
	log.Print("stopped")
}

func recordOnce(ctx context.Context, u *url.URL, rec *tsv.Recorder, mu *sync.Mutex, h *health) error {
	c, err := rtsp.Dial(u.String())
	if err != nil {
		return err
	}
	defer c.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-done:
		}
	}()

	var clock rtsp.Clock
	var frames, bytes int
	var keys int
	var prev int64
	lastLog := time.Now()
	log.Printf("connected to %s (%s)", u.Redacted(), c.Codec)
	return c.ReadAccessUnits(func(au rtsp.AccessUnit) error {
		now := time.Now().UnixNano()
		ts := clock.Wall(au.RTPTime, now)
		h.frames.Add(1)
		if prev != 0 && ts-prev > int64(LongGap) {
			h.gaps.Add(1)
		}
		prev = ts
		var flags uint8
		if au.Key {
			flags = tsv.FlagKey
			keys++
		}
		mu.Lock()
		if rec.Extradata == nil && au.Key {
			rec.Extradata = extradata(au.Data)
		}
		err := rec.WriteFrame(flags, ts, au.Data)
		mu.Unlock()
		if err != nil && err != tsv.ErrNeedKey {
			return err
		}
		frames++
		bytes += len(au.Data)
		if time.Since(lastLog) >= time.Minute {
			secs := time.Since(lastLog).Seconds()
			log.Printf("%.1f fps, %.2f Mbit/s, %d keyframes", float64(frames)/secs, float64(bytes)*8/secs/1e6, keys)
			frames, bytes, keys, lastLog = 0, 0, 0, time.Now()
		}
		return nil
	})
}

// extradata pulls the SPS/PPS NAL units out of a keyframe access unit.
func extradata(au []byte) []byte {
	var out []byte
	nals := splitAnnexB(au)
	for _, n := range nals {
		if t := n[0] & 0x1f; t == 7 || t == 8 {
			out = append(append(out, 0, 0, 0, 1), n...)
		}
	}
	return out
}

func splitAnnexB(b []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end--
				}
				out = append(out, b[start:end])
			}
			start = i + 3
			i += 2
		}
	}
	if start >= 0 && start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

func detectLoop(ctx context.Context, cam *reolink.Client, rec *tsv.Recorder, mu *sync.Mutex, every, postroll time.Duration, h *health) {
	defer cam.Logout(context.Background())
	ai := cam.SupportsAI(ctx)
	log.Printf("detector: motion polling every %v (AI: %v)", every, ai)
	type open struct {
		h           tsv.EventHandle
		start, last time.Time
	}
	active := map[string]*open{}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := cam.Poll(ctx, ai)
		if err != nil {
			h.apiFail.Add(1)
			if ctx.Err() == nil {
				log.Printf("detector: %v", err)
			}
			continue
		}
		h.apiOK.Add(1)
		now := time.Now()
		for name, on := range st {
			o := active[name]
			switch {
			case on && o == nil:
				kind, _ := tsv.ParseKind(name)
				mu.Lock()
				h, err := rec.StartEvent(kind, 1, now.UnixNano())
				mu.Unlock()
				if err != nil {
					log.Printf("event start: %v", err)
					continue
				}
				active[name] = &open{h: h, start: now, last: now}
				log.Printf("event: %s started", name)
			case on:
				o.last = now
			case o != nil && now.Sub(o.last) >= postroll:
				mu.Lock()
				err := rec.EndEvent(o.h, now.UnixNano())
				mu.Unlock()
				if err != nil {
					log.Printf("event end: %v", err)
				}
				log.Printf("event: %s ended, %v long", name, now.Sub(o.start).Round(time.Second))
				delete(active, name)
			}
		}
	}
}

// maintain syncs the open file and enforces retention and free space.
func maintain(ctx context.Context, store tsv.Store, cam string, retain time.Duration, minFree int64, rec *tsv.Recorder, mu *sync.Mutex) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	var n int
	// What it does goes in the camera's storage file for the web page.
	pol, _, err := store.ReadRetention(cam)
	if err != nil {
		log.Printf("retention: %v (starting a new storage file)", err)
	}
	pol.Retain, pol.MinFree = retain, minFree
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		mu.Lock()
		if err := rec.Sync(); err != nil {
			log.Printf("sync: %v", err)
		}
		mu.Unlock()
		if n++; n%60 != 1 { // every 5 minutes
			continue
		}
		files, _ := filepath.Glob(filepath.Join(store.Root, cam, "*", "*.tsv"))
		sort.Strings(files) // date/hour layout sorts oldest first
		current := store.Path(cam, time.Now().UnixNano())
		for _, f := range files {
			if f >= current {
				break
			}
			old := retain > 0 && fileHour(f).Before(time.Now().Add(-retain))
			if !old && freeBytes(store.Root) >= minFree {
				break
			}
			vec := strings.TrimSuffix(f, ".tsv") + ".vec" // tsvdetect's search crops for it
			size := fileSize(f) + fileSize(vec)
			if err := os.Remove(f); err == nil {
				log.Printf("retention: removed %s", f)
				os.Remove(vec)
				os.Remove(filepath.Dir(f)) // only succeeds once the day is empty
				why := "space"
				if old {
					why = "age"
				}
				pol.Removed = append(pol.Removed, tsv.Removal{Hour: fileHour(f).UnixMilli(), Bytes: size, At: time.Now().UnixMilli(), Why: why})
			}
		}
		pol.Sweep = time.Now().UnixMilli()
		if err := store.WriteRetention(cam, pol); err != nil {
			log.Printf("retention: %v", err)
		}
	}
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func fileHour(path string) time.Time {
	day := filepath.Base(filepath.Dir(path))
	hour := strings.TrimSuffix(filepath.Base(path), ".tsv")
	t, _ := time.Parse("2006-01-02 15", day+" "+hour)
	return t
}

func freeBytes(path string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return 1 << 62
	}
	return int64(s.Bavail) * int64(s.Bsize)
}
