package redact

// Frame is one planar YUV 4:2:0 picture (ffmpeg's yuv420p): the Y plane,
// then U and V at half size each way, rounded up.
type Frame struct {
	W, H   int
	CW, CH int // chroma plane size
	Buf    []byte
}

// Px is a box in whole pixels, X2 and Y2 exclusive.
type Px struct{ X1, Y1, X2, Y2 int }

func NewFrame(w, h int) *Frame {
	cw, ch := (w+1)/2, (h+1)/2
	return &Frame{W: w, H: h, CW: cw, CH: ch, Buf: make([]byte, w*h+2*cw*ch)}
}

// Pixels is r in this frame's pixels, widened to even edges so the chroma
// planes line up with it.
func (f *Frame) Pixels(r Rect) Px {
	x1 := int(r.X1*float32(f.W)) &^ 1
	y1 := int(r.Y1*float32(f.H)) &^ 1
	x2 := min(f.W, (int(r.X2*float32(f.W)+0.999)+1)&^1)
	y2 := min(f.H, (int(r.Y2*float32(f.H)+0.999)+1)&^1)
	return Px{x1, y1, x2, y2}
}

// Pixelate replaces each block x block square of b (clipped to b) with
// its average colour. block is rounded up to even.
func (f *Frame) Pixelate(b Px, block int) {
	b.X1, b.Y1 = max(0, b.X1&^1), max(0, b.Y1&^1)
	b.X2, b.Y2 = min(f.W, b.X2), min(f.H, b.Y2)
	if b.X2 <= b.X1 || b.Y2 <= b.Y1 {
		return
	}
	block = max(2, (block+1)&^1)
	y, u, v := f.Buf[:f.W*f.H], f.Buf[f.W*f.H:f.W*f.H+f.CW*f.CH], f.Buf[f.W*f.H+f.CW*f.CH:]
	for by := b.Y1; by < b.Y2; by += block {
		for bx := b.X1; bx < b.X2; bx += block {
			c := Px{bx, by, min(b.X2, bx+block), min(b.Y2, by+block)}
			fill(y, f.W, c)
			cc := Px{c.X1 / 2, c.Y1 / 2, min(f.CW, (c.X2+1)/2), min(f.CH, (c.Y2+1)/2)}
			fill(u, f.CW, cc)
			fill(v, f.CW, cc)
		}
	}
}

// fill sets every sample of c in a plane (stride wide) to their average.
func fill(plane []byte, stride int, c Px) {
	var sum, n int
	for y := c.Y1; y < c.Y2; y++ {
		for _, p := range plane[y*stride+c.X1 : y*stride+c.X2] {
			sum += int(p)
		}
		n += c.X2 - c.X1
	}
	if n == 0 {
		return
	}
	avg := byte((sum + n/2) / n)
	for y := c.Y1; y < c.Y2; y++ {
		row := plane[y*stride+c.X1 : y*stride+c.X2]
		for i := range row {
			row[i] = avg
		}
	}
}
