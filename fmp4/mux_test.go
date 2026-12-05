package fmp4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"
)

// SPS and PPS from a Reolink main stream: High profile, level 5.1, 2560x1920.
var (
	testSPS, _ = hex.DecodeString("67640033ace802800f19")
	testPPS, _ = hex.DecodeString("68ee3cb0")
)

func annexB(nals ...[]byte) []byte {
	var b []byte
	for _, n := range nals {
		b = append(append(b, 0, 0, 0, 1), n...)
	}
	return b
}

func TestParseSPS(t *testing.T) {
	s, err := ParseSPS(testSPS)
	if err != nil {
		t.Fatal(err)
	}
	if s.Width != 2560 || s.Height != 1920 || s.Codec() != "avc1.640033" {
		t.Fatalf("got %+v %s", s, s.Codec())
	}
}

func TestSplitAnnexB(t *testing.T) {
	b := append(annexB([]byte{0x67, 1}, []byte{0x68, 2}), 0, 0, 1, 0x65, 3, 0, 0, 3, 1)
	got := SplitAnnexB(b)
	want := [][]byte{{0x67, 1}, {0x68, 2}, {0x65, 3, 0, 0, 3, 1}}
	if len(got) != len(want) {
		t.Fatalf("got %d NALs", len(got))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("NAL %d: %x, want %x", i, got[i], want[i])
		}
	}
}

// topBoxes walks the top-level boxes, checking their sizes tile the output.
func topBoxes(t *testing.T, b []byte) (types []string, bodies [][]byte) {
	t.Helper()
	for len(b) > 0 {
		if len(b) < 8 {
			t.Fatalf("%d trailing bytes", len(b))
		}
		n := binary.BigEndian.Uint32(b)
		if n < 8 || int(n) > len(b) {
			t.Fatalf("box %q size %d of %d left", b[4:8], n, len(b))
		}
		types = append(types, string(b[4:8]))
		bodies = append(bodies, b[8:n])
		b = b[n:]
	}
	return
}

// child finds a box by path inside a container body.
func child(b []byte, path ...string) []byte {
	for _, want := range path {
		found := false
		for len(b) >= 8 {
			n := binary.BigEndian.Uint32(b)
			if n < 8 || int(n) > len(b) {
				return nil
			}
			if string(b[4:8]) == want {
				b, found = b[8:n], true
				break
			}
			b = b[n:]
		}
		if !found {
			return nil
		}
	}
	return b
}

type trunInfo struct {
	decode uint64
	durs   []uint32
	keys   []bool
}

func parseFragment(t *testing.T, moof []byte) trunInfo {
	t.Helper()
	tfdt := child(moof, "traf", "tfdt")
	trun := child(moof, "traf", "trun")
	if tfdt == nil || trun == nil {
		t.Fatal("moof without tfdt/trun")
	}
	ti := trunInfo{decode: binary.BigEndian.Uint64(tfdt[4:])}
	n := int(binary.BigEndian.Uint32(trun[4:]))
	for i := 0; i < n; i++ {
		e := trun[12+i*12:]
		ti.durs = append(ti.durs, binary.BigEndian.Uint32(e))
		ti.keys = append(ti.keys, binary.BigEndian.Uint32(e[8:]) == 0x02000000)
	}
	return ti
}

func TestMuxer(t *testing.T) {
	var out bytes.Buffer
	m := NewMuxer(&out, nil)
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC).UnixNano()
	step := int64(100 * time.Millisecond)
	// A P-frame before any keyframe is dropped.
	if err := m.WriteFrame(t0-step, false, annexB([]byte{0x41, 9})); err != nil {
		t.Fatal(err)
	}
	ts := t0
	for i := 0; i < 25; i++ {
		if i == 15 {
			ts += int64(time.Minute) // recording paused: collapsed by MaxGap
		}
		var au []byte
		if i%10 == 0 {
			au = annexB([]byte{0x09, 0xf0}, testSPS, testPPS, []byte{0x65, byte(i)})
		} else {
			au = annexB([]byte{0x41, byte(i)})
		}
		if err := m.WriteFrame(ts, i%10 == 0, au); err != nil {
			t.Fatal(err)
		}
		ts += step
	}
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	if m.StartTS() != t0 {
		t.Errorf("start %d, want %d", m.StartTS(), t0)
	}
	types, bodies := topBoxes(t, out.Bytes())
	want := []string{"ftyp", "moov", "moof", "mdat", "moof", "mdat", "moof", "mdat"}
	if len(types) != len(want) {
		t.Fatalf("boxes %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("boxes %v, want %v", types, want)
		}
	}
	if avcC := child(bodies[1], "trak", "mdia", "minf", "stbl", "stsd"); avcC == nil || !bytes.Contains(avcC, testSPS) {
		t.Error("SPS not in the sample description")
	}
	var decode uint64
	frame := uint32(Timescale / 10)
	for f := 0; f < 3; f++ {
		ti := parseFragment(t, bodies[2+2*f])
		if ti.decode != decode {
			t.Errorf("fragment %d starts at %d, want %d", f, ti.decode, decode)
		}
		if !ti.keys[0] {
			t.Errorf("fragment %d does not start on a keyframe", f)
		}
		for i, d := range ti.durs {
			if d != frame {
				t.Errorf("fragment %d sample %d lasts %d, want %d", f, i, d, frame)
			}
			decode += uint64(d)
		}
		// Samples carry no parameter sets or delimiters, only the slice.
		mdat := bodies[3+2*f]
		if n := binary.BigEndian.Uint32(mdat); n != 2 {
			t.Errorf("fragment %d first sample NAL is %d bytes, want 2", f, n)
		}
	}
}

func TestFragmentDur(t *testing.T) {
	var out bytes.Buffer
	m := NewMuxer(&out, annexB(testSPS, testPPS))
	m.FragmentDur = 300 * time.Millisecond
	t0 := int64(1e18)
	for i := 0; i < 10; i++ {
		au := annexB([]byte{0x41, byte(i)})
		if i == 0 {
			au = annexB([]byte{0x65, 0})
		}
		if err := m.WriteFrame(t0+int64(i)*int64(100*time.Millisecond), i == 0, au); err != nil {
			t.Fatal(err)
		}
	}
	types, _ := topBoxes(t, out.Bytes())
	moofs := 0
	for _, ty := range types {
		if ty == "moof" {
			moofs++
		}
	}
	// 9 frames handed on so far (the 10th waits for its duration), in
	// fragments of 3: live viewers get video before the GOP ends.
	if moofs != 3 {
		t.Errorf("%d fragments before Flush, want 3 (%v)", moofs, types)
	}
}

func TestNewSPS(t *testing.T) {
	m := NewMuxer(&bytes.Buffer{}, nil)
	if err := m.WriteFrame(1, true, annexB(testSPS, testPPS, []byte{0x65})); err != nil {
		t.Fatal(err)
	}
	other := append([]byte(nil), testSPS...)
	other[len(other)-1] ^= 1
	if err := m.WriteFrame(2, true, annexB(other, testPPS, []byte{0x65})); err != ErrNewSPS {
		t.Fatalf("got %v, want ErrNewSPS", err)
	}
}
