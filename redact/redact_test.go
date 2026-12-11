package redact

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/detect"
	"git.catkin.dev/tauraamui/tsv/zone"
)

func TestPixelateAveragesBlocks(t *testing.T) {
	f := NewFrame(8, 4)
	for i := range f.Buf[:32] {
		f.Buf[i] = byte(i * 4)
	}
	before := append([]byte(nil), f.Buf...)
	f.Pixelate(Px{0, 0, 4, 4}, 4)
	// Y of the left 4x4 block: rows 0..3, cols 0..3 of values i*4.
	var sum int
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			sum += int(before[y*8+x])
		}
	}
	want := byte((sum + 8) / 16)
	for y := 0; y < 4; y++ {
		for x := 0; x < 8; x++ {
			got := f.Buf[y*8+x]
			if x < 4 && got != want {
				t.Fatalf("Y(%d,%d) = %d, want block average %d", x, y, got, want)
			}
			if x >= 4 && got != before[y*8+x] {
				t.Fatalf("Y(%d,%d) outside the box changed", x, y)
			}
		}
	}
}

func TestPixelsEvenAndClipped(t *testing.T) {
	f := NewFrame(100, 50)
	p := f.Pixels(Rect{0.013, 0.011, 0.999, 1})
	if p.X1%2 != 0 || p.Y1%2 != 0 {
		t.Errorf("odd start %+v", p)
	}
	if p.X2 > 100 || p.Y2 > 50 {
		t.Errorf("past the frame %+v", p)
	}
	// Pixelating past the edge must not panic.
	f.Pixelate(Px{-10, -10, 200, 200}, 7)
}

func TestObjectAt(t *testing.T) {
	ms := int64(time.Millisecond)
	a, b, c := Rect{0, 0, .1, .1}, Rect{.2, .2, .3, .3}, Rect{.5, .5, .6, .6}
	ob := Object{ID: 1, Seen: []Seen{{0, a}, {100 * ms, b}, {1000 * ms, c}}}
	if got := ob.At(50*ms, 60*time.Millisecond); len(got) != 2 {
		t.Errorf("50ms hold 60ms: %v, want a and b", got)
	}
	if got := ob.At(500*ms, 100*time.Millisecond); len(got) != 2 || got[0] != b || got[1] != c {
		t.Errorf("in the gap: %v, want b and c (either side)", got)
	}
	if got := ob.At(1050*ms, 100*time.Millisecond); len(got) != 1 || got[0] != c {
		t.Errorf("just after the last: %v, want c (held)", got)
	}
	if got := ob.At(1200*ms, 100*time.Millisecond); got != nil {
		t.Errorf("after the hold: %v, want nothing", got)
	}
	if got := ob.At(-200*ms, 100*time.Millisecond); got != nil {
		t.Errorf("before: %v, want nothing", got)
	}
}

func TestAreaBlocksCoverZone(t *testing.T) {
	z := zone.Zone{Name: "street", Poly: []zone.Point{{0, 0}, {0.5, 0}, {0.5, 0.25}, {0, 0.25}}}
	bs := AreaBlocks([]zone.Zone{z}, 100, 100, 10)
	in := map[[2]int]bool{}
	for _, b := range bs {
		in[[2]int{b.X1, b.Y1}] = true
	}
	for y := 0; y < 20; y += 10 {
		for x := 0; x < 50; x += 10 {
			if !in[[2]int{x, y}] {
				t.Errorf("block %d,%d inside the zone not covered", x, y)
			}
		}
	}
	if in[[2]int{80, 80}] {
		t.Error("block far from the zone covered")
	}
}

// TestFile runs both passes on generated footage with a detector that
// always sees one person in the top-left quarter, and checks that quarter
// comes out in flat blocks and the rest does not.
func TestFile(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.h264"), filepath.Join(dir, "out.h264")
	gen := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10",
		"-frames:v", "10", "-c:v", "libx264", "-bf", "0", "-qp", "0", "-pix_fmt", "yuv420p", "-f", "h264", in)
	if b, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot make test footage: %v %s", err, b)
	}
	stamps := make([]int64, 10)
	for i := range stamps {
		stamps[i] = int64(i) * int64(100*time.Millisecond)
	}
	calls := 0
	o := Options{
		Detector: func(bgr []byte, w, h int) ([]detect.Box, error) {
			calls++
			return []detect.Box{{X1: 0, Y1: 0, X2: 0.4, Y2: 0.4, Class: 0, Score: 0.9},
				{X1: 0.7, Y1: 0, X2: 1, Y2: 0.3, Class: 0, Score: 0.9},      // person 2: kept
				{X1: 0.6, Y1: 0.6, X2: 1, Y2: 1, Class: 2, Score: 0.9}}, nil // a car: not hidden
		},
		Kinds:   map[tsv.Kind]bool{tsv.KindPerson: true},
		Every:   300 * time.Millisecond,
		Hold:    0,
		Encoder: []string{"-c:v", "libx264", "-qp", "0", "-bf", "0", "-pix_fmt", "yuv420p"},
		FPS:     10,
		Keep:    map[int]bool{2: true},
	}
	st, err := File(in, out, stamps, o)
	if err != nil {
		t.Fatal(err)
	}
	if st.Frames != 10 || st.Analysed != 4 || st.Hidden != 10 || calls != 4 {
		t.Errorf("stats %+v (detector called %d times), want 10 frames, 4 analysed, 10 hidden", st, calls)
	}
	dec := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-f", "h264", "-i", out, "-frames:v", "1",
		"-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	y, err := dec.Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(y) != 320*240 {
		t.Fatalf("decoded %d bytes", len(y))
	}
	// Person box padded 15% each side: 0..0.46 of the frame; with a 32px
	// block (a quarter of 96+ pixels' short side, min 16) rows 0..15 of
	// the first block must all match.
	row := func(r int) []byte { return y[r*320 : r*320+16] }
	for r := 1; r < 16; r++ {
		if !bytes.Equal(row(r), row(0)) {
			t.Fatalf("hidden block not flat: row %d %v vs %v", r, row(r), row(0))
		}
	}
	// Outside the person's box (the car's corner) the picture is untouched:
	// both encodes are lossless.
	orig, err := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-f", "h264", "-i", in, "-frames:v", "1",
		"-pix_fmt", "gray", "-f", "rawvideo", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for r := 160; r < 240; r++ {
		if !bytes.Equal(y[r*320+200:r*320+320], orig[r*320+200:r*320+320]) {
			t.Fatalf("row %d changed outside the hidden box (the car was hidden?)", r)
		}
	}
	// The kept person (top right) is untouched too.
	for r := 0; r < 70; r++ {
		if !bytes.Equal(y[r*320+260:r*320+320], orig[r*320+260:r*320+320]) {
			t.Fatalf("row %d of the kept person changed", r)
		}
	}
	if bytes.Equal(row(0), orig[:16]) && bytes.Equal(y[320:336], orig[320:336]) {
		t.Error("the person's block is unchanged")
	}
	if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
		t.Errorf("output: %v", err)
	}
}
