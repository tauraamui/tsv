package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// Timescale is the media timescale: 90 kHz, as RTP uses for video.
const Timescale = 90000

// DefaultMaxGap is the longest pause between frames that plays as real
// time: a camera that stalls for a few seconds shows a held frame for as
// long as it stalled, so the picture keeps pace with the clock. Longer gaps
// are breaks in recording, not stalls (see Muxer.MaxGap).
const DefaultMaxGap = time.Minute

// frameMax is the longest interval still taken as a frame rate: it gives the
// last frame of a stream, and a collapsed gap, their length.
const frameMax = time.Second

// ErrGap means the next frame comes after a gap longer than MaxGap and the
// Muxer was told to stop there (StopAtGap). Everything before the gap has
// been written.
var ErrGap = errors.New("fmp4: recording gap")

// ErrNewSPS means the stream's sequence parameter set changed (a new
// resolution, say) after the init segment went out; start a new stream.
var ErrNewSPS = errors.New("fmp4: SPS changed mid-stream")

// Muxer writes one video track as fragmented MP4: an init segment (ftyp,
// moov) before the first keyframe, then a moof+mdat fragment per GOP, or
// more often when FragmentDur is set (for live, so frames are not held back
// for a whole GOP).
type Muxer struct {
	// FragmentDur, if set, closes a fragment once it holds this much video,
	// even mid-GOP. Zero means one fragment per GOP.
	FragmentDur time.Duration
	// MaxGap is the longest gap between frames kept as real time; a longer
	// gap (a break in recording) plays as one frame interval instead, or
	// ends the stream if StopAtGap is set.
	MaxGap time.Duration
	// StopAtGap makes WriteFrame flush and return ErrGap at a gap longer
	// than MaxGap instead of collapsing it, so that play time plus StartTS
	// is always the recorded time.
	StopAtGap bool

	w        io.Writer
	sps, pps []byte
	info     SPS
	started  bool
	startTS  int64
	seq      uint32
	decode   uint64 // decode time of the next fragment's first sample, 90 kHz
	pending  []sample
	last     *sample
	lastDur  uint32
	pendDur  uint64
	gaps     int64 // ns of collapsed gaps (see MaxGap) so far
}

type sample struct {
	ts   int64
	key  bool
	data []byte // AVCC: 4-byte length prefixed NAL units
	dur  uint32
}

// NewMuxer writes to w. extradata (Annex-B SPS/PPS, may be nil) is used
// when keyframes do not carry their own parameter sets.
func NewMuxer(w io.Writer, extradata []byte) *Muxer {
	m := &Muxer{w: w, MaxGap: DefaultMaxGap}
	for _, n := range SplitAnnexB(extradata) {
		m.noteParamSet(n)
	}
	return m
}

// Started reports whether the init segment has been written.
func (m *Muxer) Started() bool { return m.started }

// StartTS is the recorded timestamp (Unix ns) of the first sample, which
// plays at time zero.
func (m *Muxer) StartTS() int64 { return m.startTS }

// Info is the stream's SPS, once started.
func (m *Muxer) Info() SPS { return m.info }

func (m *Muxer) noteParamSet(n []byte) {
	if len(n) == 0 {
		return
	}
	switch n[0] & 0x1f {
	case nalSPS:
		m.sps = append([]byte(nil), n...)
	case nalPPS:
		m.pps = append([]byte(nil), n...)
	}
}

// WriteFrame adds one access unit (Annex-B) recorded at ts (Unix ns).
// Frames before the first keyframe are dropped. Output is written as
// fragments complete; call Flush to send the last one.
func (m *Muxer) WriteFrame(ts int64, key bool, annexB []byte) error {
	body, idr, params := toAVCC(annexB)
	for _, n := range params {
		// Parameter sets go in the avcC box, not the samples.
		if m.started && n[0]&0x1f == nalSPS && !bytes.Equal(n, m.sps) {
			if err := m.Flush(); err != nil {
				return err
			}
			return ErrNewSPS
		}
		m.noteParamSet(n)
	}
	key = key || idr
	if len(body) == 0 {
		return nil
	}
	if !m.started {
		if !key || m.sps == nil || m.pps == nil {
			return nil
		}
		info, err := ParseSPS(m.sps)
		if err != nil {
			return err
		}
		m.info, m.started, m.startTS = info, true, ts // set first: the writer may report them
		if _, err := m.w.Write(m.initSegment()); err != nil {
			return err
		}
	}
	if m.StopAtGap && m.last != nil && ts-m.last.ts > int64(m.MaxGap) {
		if err := m.Flush(); err != nil {
			return err
		}
		return ErrGap
	}
	s := &sample{ts: ts, key: key, data: body}
	if m.last != nil {
		if d := ts - m.last.ts; d > 0 && d <= int64(frameMax) {
			m.lastDur = uint32(d * Timescale / int64(time.Second))
		}
		m.last.dur = m.duration(ts)
		m.pending = append(m.pending, *m.last)
		m.pendDur += uint64(m.last.dur)
		if len(m.pending) > 0 && (key || (m.FragmentDur > 0 && m.pendDur*uint64(time.Second) >= uint64(m.FragmentDur)*Timescale)) {
			if err := m.writeFragment(); err != nil {
				return err
			}
		}
	}
	m.last = s
	return nil
}

// toAVCC converts an Annex-B access unit to 4-byte length-prefixed NAL
// units, as MP4 samples hold them. Parameter sets are returned apart (they
// belong in the avcC box) and access unit delimiters are dropped.
func toAVCC(annexB []byte) (body []byte, idr bool, params [][]byte) {
	for _, n := range SplitAnnexB(annexB) {
		if len(n) == 0 {
			continue
		}
		switch n[0] & 0x1f {
		case nalSPS, nalPPS:
			params = append(params, n)
			continue
		case nalAUD:
			continue
		case nalIDR:
			idr = true
		}
		body = binary.BigEndian.AppendUint32(body, uint32(len(n)))
		body = append(body, n...)
	}
	return body, idr, params
}

// duration gives the last frame its length, ending where the frame at ts
// starts (ts 0: the end of the stream). Times come from each frame's offset
// from the start, so rounding never accumulates; a gap longer than MaxGap
// is collapsed to one frame interval (the last one up to frameMax).
func (m *Muxer) duration(ts int64) uint32 {
	prev := m.lastDur
	if prev == 0 {
		prev = Timescale / 25
	}
	if ts == 0 {
		return prev
	}
	// A step back in time of up to MaxGap is a camera's timestamps
	// wobbling (stamped ahead, then back): frames squeeze in until play
	// time is back on the recorded time. Collapsing it instead would leave
	// the step ahead that came before it counted, and the stream would run
	// slow of the clock. A longer step back (the clock was set) collapses.
	d := ts - m.last.ts
	if d > int64(m.MaxGap) || d < -int64(m.MaxGap) {
		m.gaps += d - int64(prev)*int64(time.Second)/Timescale
	}
	end := uint64(max(ts-m.startTS-m.gaps, 0)) * Timescale / uint64(time.Second)
	start := m.decode + m.pendDur
	if end <= start {
		return 1 // keep decode times increasing
	}
	return uint32(end - start)
}

// Flush writes everything buffered, giving the final frame the previous
// frame's duration. Call it at the end of a stream.
func (m *Muxer) Flush() error {
	if m.last != nil {
		m.last.dur = m.duration(0)
		m.pending = append(m.pending, *m.last)
		m.last = nil
	}
	if len(m.pending) == 0 {
		return nil
	}
	return m.writeFragment()
}

func (m *Muxer) writeFragment() error {
	m.seq++
	var mdatSize uint64 = 8
	for _, s := range m.pending {
		mdatSize += uint64(len(s.data))
	}
	moof := m.moof(0)
	moof = m.moof(uint32(len(moof)) + 8) // data offset: past moof and mdat header
	out := make([]byte, 0, len(moof)+int(mdatSize))
	out = append(out, moof...)
	out = binary.BigEndian.AppendUint32(out, uint32(mdatSize))
	out = append(out, "mdat"...)
	for _, s := range m.pending {
		out = append(out, s.data...)
		m.decode += uint64(s.dur)
	}
	m.pending, m.pendDur = m.pending[:0], 0
	_, err := m.w.Write(out)
	return err
}

func (m *Muxer) moof(dataOffset uint32) []byte {
	trun := newBox("trun")
	trun.u32(0x000701) // version 0; data-offset, duration, size, flags present
	trun.u32(uint32(len(m.pending)))
	trun.u32(dataOffset)
	for _, s := range m.pending {
		trun.u32(s.dur)
		trun.u32(uint32(len(s.data)))
		if s.key {
			trun.u32(0x02000000) // depends on no other sample
		} else {
			trun.u32(0x01010000) // depends on others, not a sync sample
		}
	}
	tfhd := newBox("tfhd")
	tfhd.u32(0x020000) // default-base-is-moof
	tfhd.u32(1)
	tfdt := newBox("tfdt")
	tfdt.u32(1 << 24) // version 1: 64-bit time
	tfdt.u64(m.decode)
	mfhd := newBox("mfhd")
	mfhd.u32(0)
	mfhd.u32(m.seq)
	return box("moof", mfhd.bytes(), box("traf", tfhd.bytes(), tfdt.bytes(), trun.bytes()))
}

func (m *Muxer) initSegment() []byte {
	return movie(m.info, m.sps, m.pps, 0, nil)
}

// movie builds ftyp and moov. With stbl nil it is a fragmented movie's init
// segment (empty sample tables, mvex); otherwise stbl's sample tables
// describe every sample and duration (90 kHz) is the whole length.
func movie(info SPS, sps, pps []byte, duration uint64, stbl [][]byte) []byte {
	ftyp := newBox("ftyp")
	ftyp.raw([]byte("iso5"))
	ftyp.u32(512)
	ftyp.raw([]byte("iso5iso6mp41avc1"))

	mvhd := newBox("mvhd")
	mvhd.u32(0)
	mvhd.u32(0)
	mvhd.u32(0)
	mvhd.u32(1000)                                // timescale
	mvhd.u32(uint32(duration * 1000 / Timescale)) // 0: unknown, fragments follow
	mvhd.u32(0x00010000)
	mvhd.u16(0x0100)
	mvhd.raw(make([]byte, 10))
	mvhd.matrix()
	mvhd.raw(make([]byte, 24))
	mvhd.u32(2) // next track ID

	tkhd := newBox("tkhd")
	tkhd.u32(3) // enabled, in movie
	tkhd.u32(0)
	tkhd.u32(0)
	tkhd.u32(1) // track ID
	tkhd.u32(0)
	tkhd.u32(uint32(duration * 1000 / Timescale))
	tkhd.raw(make([]byte, 8))
	tkhd.u16(0)
	tkhd.u16(0)
	tkhd.u16(0)
	tkhd.u16(0)
	tkhd.matrix()
	tkhd.u32(uint32(info.Width) << 16)
	tkhd.u32(uint32(info.Height) << 16)

	mdhd := newBox("mdhd")
	mdhd.u32(0)
	mdhd.u32(0)
	mdhd.u32(0)
	mdhd.u32(Timescale)
	mdhd.u32(uint32(duration))
	mdhd.u16(0x55c4) // "und"
	mdhd.u16(0)

	hdlr := newBox("hdlr")
	hdlr.u32(0)
	hdlr.u32(0)
	hdlr.raw([]byte("vide"))
	hdlr.raw(make([]byte, 12))
	hdlr.raw([]byte("TSV video\x00"))

	vmhd := newBox("vmhd")
	vmhd.u32(1)
	vmhd.raw(make([]byte, 8))

	urlb := newBox("url ")
	urlb.u32(1) // media is in this file
	dref := newBox("dref")
	dref.u32(0)
	dref.u32(1)
	dref.raw(urlb.bytes())

	avcC := newBox("avcC")
	avcC.raw([]byte{1, sps[1], sps[2], sps[3], 0xff, 0xe1})
	avcC.u16(uint16(len(sps)))
	avcC.raw(sps)
	avcC.raw([]byte{1})
	avcC.u16(uint16(len(pps)))
	avcC.raw(pps)

	avc1 := newBox("avc1")
	avc1.raw(make([]byte, 6))
	avc1.u16(1) // data reference index
	avc1.raw(make([]byte, 16))
	avc1.u16(uint16(info.Width))
	avc1.u16(uint16(info.Height))
	avc1.u32(0x00480000) // 72 dpi
	avc1.u32(0x00480000)
	avc1.u32(0)
	avc1.u16(1) // frame count
	avc1.raw(make([]byte, 32))
	avc1.u16(0x0018) // depth
	avc1.u16(0xffff)
	avc1.raw(avcC.bytes())

	stsd := newBox("stsd")
	stsd.u32(0)
	stsd.u32(1)
	stsd.raw(avc1.bytes())

	empty := func(typ string, extra int) []byte {
		b := newBox(typ)
		b.u32(0)
		for i := 0; i < extra; i++ {
			b.u32(0)
		}
		return b.bytes()
	}
	tables := stbl
	if tables == nil {
		tables = [][]byte{empty("stts", 1), empty("stsc", 1), empty("stsz", 2), empty("stco", 1)}
	}
	minf := box("minf", vmhd.bytes(), box("dinf", dref.bytes()), box("stbl", append([][]byte{stsd.bytes()}, tables...)...))
	mdia := box("mdia", mdhd.bytes(), hdlr.bytes(), minf)
	trak := box("trak", tkhd.bytes(), mdia)

	trex := newBox("trex")
	trex.u32(0)
	trex.u32(1) // track ID
	trex.u32(1) // sample description index
	trex.u32(0)
	trex.u32(0)
	trex.u32(0)

	moov := box("moov", mvhd.bytes(), trak, box("mvex", trex.bytes()))
	if stbl != nil {
		moov = box("moov", mvhd.bytes(), trak)
	}
	return append(ftyp.bytes(), moov...)
}

// boxBuf builds one box; its size is filled in by bytes().
type boxBuf struct{ b []byte }

func newBox(typ string) *boxBuf { return &boxBuf{b: append(make([]byte, 4, 64), typ...)} }

func (b *boxBuf) u16(v uint16) { b.b = binary.BigEndian.AppendUint16(b.b, v) }
func (b *boxBuf) u32(v uint32) { b.b = binary.BigEndian.AppendUint32(b.b, v) }
func (b *boxBuf) u64(v uint64) { b.b = binary.BigEndian.AppendUint64(b.b, v) }
func (b *boxBuf) raw(p []byte) { b.b = append(b.b, p...) }

func (b *boxBuf) matrix() {
	for _, v := range []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000} {
		b.u32(v)
	}
}

func (b *boxBuf) bytes() []byte {
	binary.BigEndian.PutUint32(b.b, uint32(len(b.b)))
	return b.b
}

// box wraps children in a container box.
func box(typ string, children ...[]byte) []byte {
	b := newBox(typ)
	for _, c := range children {
		b.raw(c)
	}
	return b.bytes()
}
