package tsv

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFollow records across an hour boundary while a follower reads: it
// must start at a keyframe, see every later frame once and in order (across
// chunk preambles and into the next file), then report the recorder idle.
func TestFollow(t *testing.T) {
	root := t.TempDir()
	r := newRecorder(root)
	r.ChunkDur = 5 * time.Second // many chunk boundaries

	// The wall clock the follower sees tracks the newest frame written.
	var wall atomic.Int64
	wallClock = func() time.Time { return time.Unix(0, wall.Load()) }
	defer func() { wallClock = time.Now }()

	step := time.Second / fps
	start := 59*time.Minute + 30*time.Second
	i := int(start / step)
	write := func(d time.Duration) {
		fl, p := frame(i)
		if err := r.WriteFrame(fl, ts(d), p); err != nil && err != ErrNeedKey {
			t.Fatal(err)
		}
		wall.Store(ts(d))
		i++
	}
	// Ten seconds before the follower joins.
	d := start
	for ; d < start+10*time.Second; d += step {
		write(d)
	}
	if err := r.Sync(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []Record
	done := make(chan error, 1)
	go func() {
		done <- Store{Root: root}.Follow(context.Background(), "cam1", 300*time.Millisecond, func(rec Record) error {
			mu.Lock()
			got = append(got, rec)
			mu.Unlock()
			return nil
		})
	}()
	time.Sleep(100 * time.Millisecond)
	// Forty more seconds, crossing into the next hour, written in bursts.
	for end := d + 40*time.Second; d < end; d += step {
		write(d)
		if i%5 == 0 {
			r.Sync()
			time.Sleep(2 * time.Millisecond)
		}
	}
	r.Sync()
	if err := <-done; !errors.Is(err, ErrNotRecording) {
		t.Fatalf("Follow ended with %v, want ErrNotRecording", err)
	}
	r.Close()

	if len(got) == 0 {
		t.Fatal("no frames")
	}
	if !got[0].Key() {
		t.Error("first frame is not a keyframe")
	}
	if got[0].TS > ts(start+10*time.Second) || got[0].TS < ts(start+10*time.Second-gop*step) {
		t.Errorf("started at %v, want the newest keyframe before joining", time.Unix(0, got[0].TS).UTC())
	}
	for k := 1; k < len(got); k++ {
		if got[k].TS-got[k-1].TS != int64(step) {
			t.Fatalf("frame %d at %v follows %v", k, time.Unix(0, got[k].TS).UTC(), time.Unix(0, got[k-1].TS).UTC())
		}
	}
	if last := got[len(got)-1].TS; last != ts(d-step) {
		t.Errorf("last frame %v, want %v", time.Unix(0, last).UTC(), time.Unix(0, ts(d-step)).UTC())
	}
}
