package clip

import (
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.catkin.dev/tauraamui/tsv/search"
)

// The model is too big for the repository: these tests use the installed
// copy and skip without it.
func modelDir(t *testing.T) string {
	if d := os.Getenv("TSV_CLIP_MODEL"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	d := filepath.Join(home, ".local/share/tsvdetect/mobileclip_s2")
	if _, err := os.Stat(filepath.Join(d, "tokenizer.json")); err != nil {
		t.Skip("no MobileCLIP model installed")
	}
	return d
}

func TestTokenizer(t *testing.T) {
	tok, err := LoadTokenizer(filepath.Join(modelDir(t), "tokenizer.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		text string
		want []int64
	}{
		// Reference ids from OpenAI's CLIP tokenizer.
		{"a photo of a cat", []int64{49406, 320, 1125, 539, 320, 2368, 49407}},
		{"  A   Photo of a CAT ", []int64{49406, 320, 1125, 539, 320, 2368, 49407}},
		{"", []int64{49406, 49407}},
	} {
		got := tok.Encode(c.text)
		if len(got) != Context || !slices.Equal(got[:len(c.want)], c.want) || slices.ContainsFunc(got[len(c.want):], func(v int64) bool { return v != 0 }) {
			t.Errorf("%q: %v", c.text, got[:12])
		}
	}
	// Punctuation, digits and rare words still give start ... end.
	long := tok.Encode("hi-vis jacket, 2 bins & a wheelbarrow")
	if long[0] != 49406 || !slices.Contains(long, 49407) {
		t.Errorf("long: %v", long)
	}
	many := tok.Encode(strings.Repeat("pink ", 100))
	if many[Context-1] != 49407 {
		t.Errorf("truncated text must end with the end token: %v", many[70:])
	}
}

func TestCropRect(t *testing.T) {
	// A tall person near the right edge of a 1920x1080 frame: the box
	// plus a margin, cut at the frame edge, not squared up.
	r := CropRect(1920, 1080, 0.9, 0.2, 0.98, 0.8)
	if r.Max.X > 1920 || r.Min.Y < 0 || r.Dy() < int(0.6*1080) || r.Dx() > r.Dy()/3 {
		t.Errorf("rect %v", r)
	}
	// A box outside the frame is clipped to it.
	r = CropRect(640, 360, 0.1, -0.1, 0.3, 1.2)
	if r.Dy() != 360 || r.Min.Y != 0 {
		t.Errorf("rect %v", r)
	}
	// Crop keeps the aspect: grey bars either side of a tall crop.
	bgr := make([]byte, 100*200*3)
	img := Crop(bgr, 100, image.Rect(0, 0, 100, 200))
	if c := img.RGBAAt(10, 128); c.R != Pad {
		t.Errorf("left bar %v", c)
	}
	if c := img.RGBAAt(128, 128); c.R != 0 {
		t.Errorf("middle %v", c)
	}
}

func solid(c color.RGBA) *image.RGBA {
	// Build it the way the detector does: BGR frame, then Crop.
	w, h := 400, 300
	bgr := make([]byte, w*h*3)
	for i := 0; i < len(bgr); i += 3 {
		bgr[i], bgr[i+1], bgr[i+2] = c.B, c.G, c.R
	}
	return Crop(bgr, w, CropRect(w, h, 0.25, 0.1, 0.75, 0.9))
}

// TestModels checks the whole chain, colour order included: a pink image
// must sit closer to "pink" than to "green", and the other way round.
func TestModels(t *testing.T) {
	dir := modelDir(t)
	if err := Init("/usr/lib/libonnxruntime.so"); err != nil {
		t.Skip(err)
	}
	im, err := LoadImage(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer im.Close()
	tm, err := LoadText(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	pink, _ := im.Embed(solid(color.RGBA{255, 105, 180, 255}))
	green, _ := im.Embed(solid(color.RGBA{30, 160, 40, 255}))
	tp, _ := tm.Embed("a photo of something pink")
	tg, _ := tm.Embed("a photo of something green")
	if len(pink) != Dims || len(tp) != Dims {
		t.Fatalf("dims %d %d", len(pink), len(tp))
	}
	t.Logf("pink img: pink %.3f green %.3f; green img: pink %.3f green %.3f",
		search.Dot(pink, tp), search.Dot(pink, tg), search.Dot(green, tp), search.Dot(green, tg))
	if search.Dot(pink, tp) <= search.Dot(pink, tg) || search.Dot(green, tg) <= search.Dot(green, tp) {
		t.Error("colours not told apart")
	}
}
