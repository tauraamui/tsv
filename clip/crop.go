package clip

import (
	"image"
	"math"
)

// Size is the image model's square input.
const Size = 256

// CropRect is the region (in pixels) of a w x h frame to embed for a
// detection box in normalised coordinates: the box with a small margin,
// kept inside the frame. It is not squared up with more of the scene: a
// standing person's box is tall and narrow, and filling the square from
// the frame would make most of the picture background (a red car beside
// someone in black then matches "pink top"). Crop pads the sides instead.
func CropRect(w, h int, x1, y1, x2, y2 float32) image.Rectangle {
	bw, bh := float64(x2-x1)*float64(w), float64(y2-y1)*float64(h)
	mx, my := math.Max(bw*0.06, 4), math.Max(bh*0.06, 4)
	r := image.Rect(int(float64(x1)*float64(w)-mx), int(float64(y1)*float64(h)-my),
		int(math.Ceil(float64(x2)*float64(w)+mx)), int(math.Ceil(float64(y2)*float64(h)+my)))
	r = r.Intersect(image.Rect(0, 0, w, h))
	if r.Dx() < 2 || r.Dy() < 2 {
		return image.Rect(0, 0, min(w, 2), min(h, 2))
	}
	return r
}

// Pad is the grey the sides of a non-square crop are filled with.
const Pad = 128

// Crop cuts r out of a packed BGR frame (w pixels wide, as ffmpeg's
// bgr24) and scales it to fit Size x Size, aspect kept, centred on grey.
// It averages the source pixels under each output pixel (bilinear when
// enlarging). It returns the RGB pixels.
func Crop(bgr []byte, w int, r image.Rectangle) *image.RGBA {
	out := image.NewRGBA(image.Rect(0, 0, Size, Size))
	for i := 0; i < len(out.Pix); i += 4 {
		out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = Pad, Pad, Pad, 255
	}
	scale := float64(max(r.Dx(), r.Dy())) / Size // source pixels per output pixel
	ow, oh := max(1, int(math.Round(float64(r.Dx())/scale))), max(1, int(math.Round(float64(r.Dy())/scale)))
	ox0, oy0 := (Size-ow)/2, (Size-oh)/2
	sx, sy := float64(r.Dx())/float64(ow), float64(r.Dy())/float64(oh)
	for oy := 0; oy < oh; oy++ {
		fy0 := float64(r.Min.Y) + float64(oy)*sy
		for ox := 0; ox < ow; ox++ {
			fx0 := float64(r.Min.X) + float64(ox)*sx
			var c [3]float64
			if sx <= 1 && sy <= 1 {
				c = bilinear(bgr, w, r, fx0+sx/2-0.5, fy0+sy/2-0.5)
			} else {
				c = area(bgr, w, fx0, fy0, math.Min(fx0+sx, float64(r.Max.X)), math.Min(fy0+sy, float64(r.Max.Y)))
			}
			i := out.PixOffset(ox0+ox, oy0+oy)
			out.Pix[i+0] = uint8(math.Round(c[2])) // R
			out.Pix[i+1] = uint8(math.Round(c[1])) // G
			out.Pix[i+2] = uint8(math.Round(c[0])) // B
		}
	}
	return out
}

func px(bgr []byte, w, x, y int) []byte { i := (y*w + x) * 3; return bgr[i : i+3] }

func bilinear(bgr []byte, w int, r image.Rectangle, fx, fy float64) [3]float64 {
	fx = math.Min(math.Max(fx, float64(r.Min.X)), float64(r.Max.X-1))
	fy = math.Min(math.Max(fy, float64(r.Min.Y)), float64(r.Max.Y-1))
	x0, y0 := int(fx), int(fy)
	x1, y1 := min(x0+1, r.Max.X-1), min(y0+1, r.Max.Y-1)
	ax, ay := fx-float64(x0), fy-float64(y0)
	var c [3]float64
	for k := 0; k < 3; k++ {
		top := float64(px(bgr, w, x0, y0)[k])*(1-ax) + float64(px(bgr, w, x1, y0)[k])*ax
		bot := float64(px(bgr, w, x0, y1)[k])*(1-ax) + float64(px(bgr, w, x1, y1)[k])*ax
		c[k] = top*(1-ay) + bot*ay
	}
	return c
}

// area averages the pixels covering [x0,x1) x [y0,y1), weighting the
// partly covered ones at the edges.
func area(bgr []byte, w int, x0, y0, x1, y1 float64) [3]float64 {
	var c [3]float64
	var total float64
	for y := int(y0); float64(y) < y1; y++ {
		wy := math.Min(float64(y+1), y1) - math.Max(float64(y), y0)
		for x := int(x0); float64(x) < x1; x++ {
			wx := math.Min(float64(x+1), x1) - math.Max(float64(x), x0)
			p := px(bgr, w, x, y)
			wt := wx * wy
			c[0] += float64(p[0]) * wt
			c[1] += float64(p[1]) * wt
			c[2] += float64(p[2]) * wt
			total += wt
		}
	}
	for k := range c {
		c[k] /= total
	}
	return c
}

// Pixels writes img (Size x Size) as the model input: planar RGB scaled
// to 0..1 (MobileCLIP takes no mean/std normalisation).
func Pixels(img *image.RGBA, dst []float32) {
	const plane = Size * Size
	for y := 0; y < Size; y++ {
		for x := 0; x < Size; x++ {
			i := img.PixOffset(x, y)
			j := y*Size + x
			dst[j] = float32(img.Pix[i]) / 255
			dst[plane+j] = float32(img.Pix[i+1]) / 255
			dst[2*plane+j] = float32(img.Pix[i+2]) / 255
		}
	}
}
