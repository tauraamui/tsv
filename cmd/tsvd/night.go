package main

import (
	"context"
	"errors"
	"log"
	"os/exec"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	nightlog "git.catkin.dev/tauraamui/tsv/night"
)

// nightLoop keeps the camera's night log (see package night): first back
// over the footage kept (a frame every 10 minutes, switches narrowed down to
// 30 s), then a frame a minute as it records. It needs ffmpeg; without it
// there is no log and night-only zones never apply.
func nightLoop(ctx context.Context, store tsv.Store, cam string, retain time.Duration) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		log.Print("night: no ffmpeg, so night vision is not tracked (night-only zones will not apply)")
		return
	}
	l, err := nightlog.Load(store, cam)
	if err != nil {
		log.Printf("night: %v; starting the log again", err)
		l = nightlog.Log{}
	}
	sample := nightlog.FootageSampler(store, cam)
	save := func(l nightlog.Log) {
		if err := nightlog.Save(store, cam, l); err != nil {
			log.Printf("night: %v", err)
		}
	}
	if retain <= 0 {
		retain = 14 * 24 * time.Hour // footage kept for ever: look back a fortnight
	}
	from := time.Now().Add(-retain).UnixNano()
	if l.Checked < from/1e6 {
		l = nightlog.Log{} // too old to carry on from: start again over what is kept
	}
	if l.Checked == 0 {
		log.Printf("night: reading the footage kept for when the camera was in night vision")
	}
	start := time.Now()
	if err := l.Extend(ctx, sample, from, time.Now().Add(-10*time.Second).UnixNano(), 10*time.Minute, 30*time.Second, save); err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("night: %v", err)
		}
		return
	}
	save(l)
	log.Printf("night: up to date (%d nights, %v); night vision %s", len(l.Spans), time.Since(start).Round(time.Second), onOff(l.Night))
	was := l.Night
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := l.Extend(ctx, sample, 0, time.Now().Add(-10*time.Second).UnixNano(), time.Minute, 15*time.Second, nil); err != nil {
			if ctx.Err() == nil {
				log.Printf("night: %v", err)
			}
			continue
		}
		save(l)
		if l.Night != was {
			since := l.Checked
			if l.Night && len(l.Spans) > 0 {
				since = l.Spans[len(l.Spans)-1][0]
			}
			log.Printf("night: night vision %s since %s", onOff(l.Night), time.UnixMilli(since).Format("15:04:05"))
			was = l.Night
		}
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
