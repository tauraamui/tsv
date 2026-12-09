package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"time"
)

// File writes a regular, non-fragmented MP4 with the index (moov) first, so
// it plays anywhere and can be sent with a Content-Length before the video
// is read. That takes two passes over the same frames: Add each one to learn
// the sample sizes and times, then write Header() followed by Sample() for
// each frame again, in the same order.
type File struct {
	// MaxGap is the longest gap between frames kept as real time, as in Muxer.
	MaxGap time.Duration

	sps, pps []byte
	info     SPS
	ts       []int64
	sizes    []uint32
	keys     []uint32 // 1-based sample numbers of keyframes
	done     bool     // stopped at an SPS change
	next     int      // second pass: index of the next sample to write
}

// NewFile starts a file; extradata (Annex-B SPS/PPS, may be nil) is used
// when keyframes do not carry their own parameter sets.
func NewFile(extradata []byte) *File {
	f := &File{MaxGap: DefaultMaxGap}
	_, _, params := toAVCC(extradata)
	for _, n := range params {
		f.noteParamSet(n)
	}
	return f
}

func (f *File) noteParamSet(n []byte) {
	switch n[0] & 0x1f {
	case nalSPS:
		f.sps = append([]byte(nil), n...)
	case nalPPS:
		f.pps = append([]byte(nil), n...)
	}
}

// Add is the first pass: it notes one access unit. Frames before the first
// keyframe are skipped; at an SPS change the file ends there.
func (f *File) Add(ts int64, key bool, annexB []byte) error {
	if f.done {
		return nil
	}
	body, idr, params := toAVCC(annexB)
	for _, n := range params {
		if len(f.ts) > 0 && n[0]&0x1f == nalSPS && !bytes.Equal(n, f.sps) {
			f.done = true
			return nil
		}
		f.noteParamSet(n)
	}
	key = key || idr
	if len(body) == 0 {
		return nil
	}
	if len(f.ts) == 0 {
		if !key || f.sps == nil || f.pps == nil {
			return nil
		}
		info, err := ParseSPS(f.sps)
		if err != nil {
			return err
		}
		f.info = info
	}
	if n := len(f.ts); n > 0 && ts <= f.ts[n-1] {
		return nil // out of order or repeated: leave it out of both passes
	}
	f.ts = append(f.ts, ts)
	f.sizes = append(f.sizes, uint32(len(body)))
	if key {
		f.keys = append(f.keys, uint32(len(f.ts)))
	}
	return nil
}

// Frames is the number of samples the file will hold.
func (f *File) Frames() int { return len(f.ts) }

// StartTS is the recorded time of the first sample.
func (f *File) StartTS() int64 {
	if len(f.ts) == 0 {
		return 0
	}
	return f.ts[0]
}

// durations turns recorded times into sample durations (90 kHz), timed from
// the first frame so rounding never accumulates; a gap over MaxGap plays as
// one frame interval.
func (f *File) durations() []uint32 {
	n := len(f.ts)
	durs := make([]uint32, n)
	var media, prevNs, gaps int64
	prevNs = int64(time.Second / 25)
	for i := 1; i < n; i++ {
		d := f.ts[i] - f.ts[i-1]
		if d <= 0 || d > int64(f.MaxGap) {
			gaps += d - prevNs
		} else if d <= int64(frameMax) {
			prevNs = d
		}
		t := (f.ts[i] - f.ts[0] - gaps) * Timescale / int64(time.Second)
		if t <= media {
			t = media + 1
		}
		durs[i-1] = uint32(t - media)
		media = t
	}
	if n > 0 {
		durs[n-1] = uint32(prevNs * Timescale / int64(time.Second)) // the last frame: one frame interval
	}
	return durs
}

const mdatHeaderSize = 16 // 64-bit size form

// Header is everything before the first sample: ftyp, moov and the mdat
// box header. It needs at least one frame.
func (f *File) Header() ([]byte, error) {
	if len(f.ts) == 0 {
		return nil, errors.New("fmp4: no frames")
	}
	durs := f.durations()
	var total uint64
	for _, d := range durs {
		total += uint64(d)
	}
	var data uint64
	for _, s := range f.sizes {
		data += uint64(s)
	}
	build := func(offset uint64) []byte {
		stts := newBox("stts")
		var runs [][2]uint32
		for _, d := range durs {
			if k := len(runs); k > 0 && runs[k-1][1] == d {
				runs[k-1][0]++
			} else {
				runs = append(runs, [2]uint32{1, d})
			}
		}
		stts.u32(0)
		stts.u32(uint32(len(runs)))
		for _, r := range runs {
			stts.u32(r[0])
			stts.u32(r[1])
		}
		stss := newBox("stss")
		stss.u32(0)
		stss.u32(uint32(len(f.keys)))
		for _, k := range f.keys {
			stss.u32(k)
		}
		stsc := newBox("stsc")
		stsc.u32(0)
		stsc.u32(1)
		stsc.u32(1)                    // first chunk
		stsc.u32(uint32(len(f.sizes))) // every sample in one chunk
		stsc.u32(1)
		stsz := newBox("stsz")
		stsz.u32(0)
		stsz.u32(0)
		stsz.u32(uint32(len(f.sizes)))
		for _, s := range f.sizes {
			stsz.u32(s)
		}
		co64 := newBox("co64")
		co64.u32(0)
		co64.u32(1)
		co64.u64(offset)
		head := movie(f.info, f.sps, f.pps, total, [][]byte{stts.bytes(), stss.bytes(), stsc.bytes(), stsz.bytes(), co64.bytes()})
		head = binary.BigEndian.AppendUint32(head, 1)
		head = append(head, "mdat"...)
		return binary.BigEndian.AppendUint64(head, mdatHeaderSize+data)
	}
	h := build(0)
	return build(uint64(len(h))), nil
}

// Size is the whole file's length in bytes.
func (f *File) Size() (int64, error) {
	h, err := f.Header()
	if err != nil {
		return 0, err
	}
	n := int64(len(h))
	for _, s := range f.sizes {
		n += int64(s)
	}
	return n, nil
}

// Sample is the second pass: given the frames again in the same order, it
// returns the bytes to write for each one that Add kept (ok false: skip it).
func (f *File) Sample(ts int64, annexB []byte) (body []byte, ok bool, err error) {
	if f.next >= len(f.ts) || ts != f.ts[f.next] {
		return nil, false, nil
	}
	body, _, _ = toAVCC(annexB)
	if uint32(len(body)) != f.sizes[f.next] {
		return nil, false, errors.New("fmp4: frame changed between passes")
	}
	f.next++
	return body, true, nil
}
