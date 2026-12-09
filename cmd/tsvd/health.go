package main

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// LongGap is a pause between frames that a working camera never makes. A
// healthy RLC-410 sends one every 33-40 ms by day and 83 ms in night mode; an
// overrun one stalls for seconds at a time, a dozen times a minute.
const LongGap = time.Second

// health counts what the stream and the camera's API deliver, for the
// watchdog. The recorder and the detector add to it as they go.
type health struct {
	frames  atomic.Int64 // frames received from the stream
	gaps    atomic.Int64 // pauses over LongGap between frames
	apiOK   atomic.Int64 // motion polls answered
	apiFail atomic.Int64 // motion polls that failed
}

// sample is one minute of health counts.
type sample struct{ frames, gaps, apiOK, apiFail int64 }

// sick says what is wrong in a minute, or "" when nothing is. A minute is
// sick when the stream stalled MinGaps times or more, when it brought less
// than a frame a second (gone, or reconnecting), or when the camera's API
// answered none of the motion polls (so events are being missed).
func (w *watchdog) sick(s sample) string {
	switch {
	case s.frames < 60:
		return fmt.Sprintf("%d frames in a minute", s.frames)
	case s.gaps >= w.MinGaps:
		return fmt.Sprintf("stream stalled %d times in a minute", s.gaps)
	case s.apiOK == 0 && s.apiFail > 0:
		return "camera API not answering"
	}
	return ""
}

// watchdog decides, a minute at a time, when the camera has been sick long
// enough to reboot it: Need sick minutes out of the last Window. After a
// reboot it gives the camera Grace to come back before judging again, and
// waits at least Cooldown before rebooting again; the cooldown doubles each
// time a reboot does not cure it (up to MaxCooldown) and goes back to
// Cooldown once the camera has been well for Healed.
type watchdog struct {
	MinGaps     int64
	Window      int
	Need        int
	Grace       time.Duration
	Cooldown    time.Duration
	MaxCooldown time.Duration
	Healed      time.Duration

	recent     []bool // last Window verdicts, true = sick
	wellSince  time.Time
	lastReboot time.Time
	cooldown   time.Duration
}

// minute judges the minute ending at now and says whether to reboot, and
// why.
func (w *watchdog) minute(now time.Time, s sample) (bool, string) {
	if w.cooldown == 0 {
		w.cooldown = w.Cooldown
	}
	if !w.lastReboot.IsZero() && now.Sub(w.lastReboot) < w.Grace {
		return false, ""
	}
	why := w.sick(s)
	w.recent = append(w.recent, why != "")
	if len(w.recent) > w.Window {
		w.recent = w.recent[1:]
	}
	if why == "" {
		if w.wellSince.IsZero() {
			w.wellSince = now
		}
		if now.Sub(w.wellSince) >= w.Healed {
			w.cooldown = w.Cooldown
		}
		return false, ""
	}
	w.wellSince = time.Time{}
	n := 0
	for _, b := range w.recent {
		if b {
			n++
		}
	}
	if n < w.Need {
		return false, ""
	}
	if !w.lastReboot.IsZero() {
		if now.Sub(w.lastReboot) < w.cooldown {
			return false, ""
		}
		w.cooldown = min(2*w.cooldown, w.MaxCooldown)
	}
	w.lastReboot = now
	w.recent = w.recent[:0]
	return true, fmt.Sprintf("%s (%d of the last %d minutes sick)", why, n, w.Window)
}

// watch runs the watchdog over h each minute and reboots the camera when
// it says so.
func watch(ctx context.Context, h *health, w *watchdog, reboot func(context.Context) error) {
	log.Printf("watchdog: reboot the camera after %d sick minutes in %d", w.Need, w.Window)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	read := func() sample {
		return sample{h.frames.Load(), h.gaps.Load(), h.apiOK.Load(), h.apiFail.Load()}
	}
	last := read()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			cur := read()
			do, why := w.minute(now, sample{cur.frames - last.frames, cur.gaps - last.gaps, cur.apiOK - last.apiOK, cur.apiFail - last.apiFail})
			last = cur
			if !do {
				continue
			}
			log.Printf("watchdog: %s: rebooting the camera", why)
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := reboot(rctx)
			cancel()
			if err != nil {
				log.Printf("watchdog: reboot: %v", err)
			}
		}
	}
}
