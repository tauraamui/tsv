package fmp4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
	"time"
)

func TestFile(t *testing.T) {
	type fr struct {
		ts  int64
		key bool
		au  []byte
	}
	t0 := int64(1e18)
	step := int64(100 * time.Millisecond)
	var frames []fr
	frames = append(frames, fr{t0 - step, false, annexB([]byte{0x41, 0xff})}) // before any keyframe: dropped
	ts := t0
	for i := 0; i < 30; i++ {
		if i == 20 {
			ts += int64(time.Hour) // a recording gap: collapsed
		}
		if i == 25 {
			ts += int64(20 * time.Second) // a stall: kept
		}
		au := annexB([]byte{0x41, byte(i), 1, 2})
		if i%10 == 0 {
			au = annexB([]byte{0x09, 0xf0}, testSPS, testPPS, []byte{0x65, byte(i)})
		}
		frames = append(frames, fr{ts, i%10 == 0, au})
		ts += step
	}
	f := NewFile(nil)
	for _, x := range frames {
		if err := f.Add(x.ts, x.key, x.au); err != nil {
			t.Fatal(err)
		}
	}
	if f.Frames() != 30 || f.StartTS() != t0 {
		t.Fatalf("frames %d start %d", f.Frames(), f.StartTS())
	}
	h, err := f.Header()
	if err != nil {
		t.Fatal(err)
	}
	size, _ := f.Size()
	var out bytes.Buffer
	out.Write(h)
	for _, x := range frames {
		b, ok, err := f.Sample(x.ts, x.au)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			out.Write(b)
		}
	}
	if int64(out.Len()) != size {
		t.Fatalf("wrote %d bytes, Size said %d", out.Len(), size)
	}
	// ftyp, moov, then mdat (64-bit size) running to the end.
	b := out.Bytes()
	var types []string
	for o := 0; o < len(b); {
		n := uint64(binary.BigEndian.Uint32(b[o:]))
		if n == 1 {
			n = binary.BigEndian.Uint64(b[o+8:])
		}
		types = append(types, string(b[o+4:o+8]))
		o += int(n)
		if o > len(b) {
			t.Fatalf("box %s overruns", types[len(types)-1])
		}
	}
	if len(types) != 3 || types[0] != "ftyp" || types[1] != "moov" || types[2] != "mdat" {
		t.Fatalf("boxes %v", types)
	}
	moov := child(b[binary.BigEndian.Uint32(b):], "moov")
	stbl := child(moov, "trak", "mdia", "minf", "stbl")
	if stss := child(stbl, "stss"); binary.BigEndian.Uint32(stss[4:]) != 3 || binary.BigEndian.Uint32(stss[12:]) != 11 {
		t.Error("keyframes not 1, 11, 21")
	}
	// Every sample lasts one frame interval, the hour-long gap gone, except
	// frame 25 (the 25th from 1), held for the 20 s stall after it.
	stts := child(stbl, "stts")
	frame := uint32(Timescale / 10)
	want := []uint32{24, frame, 1, frame + 20*Timescale, 5, frame}
	got := make([]uint32, 0, 6)
	for i := uint32(0); i < 2*binary.BigEndian.Uint32(stts[4:]); i++ {
		got = append(got, binary.BigEndian.Uint32(stts[8+4*i:]))
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("stts runs %v, want %v", got, want)
	}
	// The chunk offset points at the first sample: just past the mdat header.
	co := child(stbl, "co64")
	if off := binary.BigEndian.Uint64(co[8:]); off != uint64(len(h)) {
		t.Errorf("chunk offset %d, header %d", off, len(h))
	}
}
