package fmp4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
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
			ts += int64(time.Hour) // a break in recording: collapsed by MaxGap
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

// writeRun writes n frames step apart from ts (a keyframe every 10) and
// returns the time after the last.
func writeRun(t *testing.T, m *Muxer, ts, step int64, n int) (int64, error) {
	t.Helper()
	for i := 0; i < n; i++ {
		au := annexB([]byte{0x41, byte(i)})
		if i%10 == 0 {
			au = annexB(testSPS, testPPS, []byte{0x65, byte(i)})
		}
		if err := m.WriteFrame(ts, i%10 == 0, au); err != nil {
			return ts, err
		}
		ts += step
	}
	return ts, nil
}

// fragments reads every sample duration the muxer wrote.
func fragments(t *testing.T, out []byte) (durs []uint32) {
	types, bodies := topBoxes(t, out)
	for i, ty := range types {
		if ty == "moof" {
			durs = append(durs, parseFragment(t, bodies[i]).durs...)
		}
	}
	return durs
}

// A camera that stalls for less than MaxGap: the held frame lasts as long
// as the stall, so play time stays recorded time, and the stream's last
// frame still gets one frame interval, not the stall's length.
func TestMuxerStall(t *testing.T) {
	var out bytes.Buffer
	m := NewMuxer(&out, nil)
	step := int64(100 * time.Millisecond)
	ts, _ := writeRun(t, m, 1e18, step, 5)
	ts += int64(30 * time.Second)
	ts, _ = writeRun(t, m, ts-step, step, 1)
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	durs := fragments(t, out.Bytes())
	frame := uint32(Timescale / 10)
	want := []uint32{frame, frame, frame, frame, 30 * Timescale, frame} // the 5th frame is held 30 s
	if fmt.Sprint(durs) != fmt.Sprint(want) {
		t.Errorf("durations %v, want %v", durs, want)
	}
}

// With StopAtGap, a break longer than MaxGap ends the stream there, with
// everything before it written.
func TestStopAtGap(t *testing.T) {
	var out bytes.Buffer
	m := NewMuxer(&out, nil)
	m.StopAtGap = true
	step := int64(100 * time.Millisecond)
	ts, _ := writeRun(t, m, 1e18, step, 15)
	ts += int64(10 * time.Second) // a stall: kept
	ts, _ = writeRun(t, m, ts, step, 5)
	if _, err := writeRun(t, m, ts+int64(5*time.Minute), step, 5); err != ErrGap {
		t.Fatalf("got %v, want ErrGap", err)
	}
	durs := fragments(t, out.Bytes())
	var total uint64
	for _, d := range durs {
		total += uint64(d)
	}
	if len(durs) != 20 || total != 20*Timescale/10+10*Timescale {
		t.Errorf("%d samples lasting %d, want 20 lasting %d", len(durs), total, 20*Timescale/10+10*Timescale)
	}
}

// A sick camera stamps frames seconds ahead, then steps back: play time
// keeps to the recorded time over the wobble, and the frames stamped
// before where play has got to squeeze in.
func TestMuxerWobble(t *testing.T) {
	var out bytes.Buffer
	m := NewMuxer(&out, nil)
	step := int64(100 * time.Millisecond)
	t0 := int64(1e18)
	ts, _ := writeRun(t, m, t0, step, 10)
	ts, _ = writeRun(t, m, ts+int64(2600*time.Millisecond), step, 10) // ahead 2.6 s
	ts, _ = writeRun(t, m, ts-int64(2000*time.Millisecond), step, 30) // back 2 s
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, d := range fragments(t, out.Bytes()) {
		total += int64(d)
	}
	want := (ts - t0) * Timescale / int64(time.Second) // the last frame starts one step before ts and lasts one step
	if total != want {
		t.Errorf("plays %v, recorded span %v", time.Duration(total*int64(time.Second)/Timescale), time.Duration(ts-t0))
	}
}
