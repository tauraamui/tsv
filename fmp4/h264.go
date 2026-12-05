// Package fmp4 writes H.264 access units as fragmented MP4, the form a
// browser <video> element (or Android's ExoPlayer) plays while it is still
// arriving. Nothing is re-encoded: the NAL units are copied into MP4 samples
// and each sample's time comes from the recorded timestamp, not a guessed
// frame rate.
package fmp4

import (
	"errors"
	"fmt"
)

// NAL unit types used here.
const (
	nalIDR = 5
	nalSPS = 7
	nalPPS = 8
	nalAUD = 9
)

// SplitAnnexB returns the NAL units in an Annex-B byte stream (start codes
// of three or four bytes), without their start codes.
func SplitAnnexB(b []byte) [][]byte {
	var nals [][]byte
	start := -1
	i := 0
	for i+2 < len(b) {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end-- // four-byte start code
				}
				if end > start {
					nals = append(nals, b[start:end])
				}
			}
			i += 3
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(b) {
		nals = append(nals, b[start:])
	}
	return nals
}

// SPS holds what the MP4 sample entry needs from a sequence parameter set.
type SPS struct {
	Profile, Compat, Level uint8
	Width, Height          int
}

// Codec is the RFC 6381 codecs string, e.g. avc1.64001f, for MSE and
// players that ask for it.
func (s SPS) Codec() string {
	return fmt.Sprintf("avc1.%02x%02x%02x", s.Profile, s.Compat, s.Level)
}

var errShortSPS = errors.New("fmp4: truncated SPS")

// ParseSPS reads the profile and the cropped picture size from an SPS NAL
// unit (with its one-byte header).
func ParseSPS(nal []byte) (SPS, error) {
	if len(nal) < 4 || nal[0]&0x1f != nalSPS {
		return SPS{}, errors.New("fmp4: not an SPS")
	}
	s := SPS{Profile: nal[1], Compat: nal[2], Level: nal[3]}
	r := &bitReader{b: unescape(nal[4:])}
	r.ue() // seq_parameter_set_id
	chroma := uint(1)
	switch s.Profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chroma = r.ue()
		if chroma == 3 {
			r.bit() // separate_colour_plane_flag
		}
		r.ue()            // bit_depth_luma_minus8
		r.ue()            // bit_depth_chroma_minus8
		r.bit()           // qpprime_y_zero_transform_bypass_flag
		if r.bit() == 1 { // seq_scaling_matrix_present_flag
			n := 8
			if chroma == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if r.bit() == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := 8, 8
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + r.se() + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	r.ue()          // log2_max_frame_num_minus4
	switch r.ue() { // pic_order_cnt_type
	case 0:
		r.ue() // log2_max_pic_order_cnt_lsb_minus4
	case 1:
		r.bit()
		r.se()
		r.se()
		for n := r.ue(); n > 0 && r.err == nil; n-- {
			r.se()
		}
	}
	r.ue()  // max_num_ref_frames
	r.bit() // gaps_in_frame_num_value_allowed_flag
	wMbs := int(r.ue()) + 1
	hMapUnits := int(r.ue()) + 1
	frameMbsOnly := r.bit()
	if frameMbsOnly == 0 {
		r.bit() // mb_adaptive_frame_field_flag
	}
	r.bit() // direct_8x8_inference_flag
	var cl, cr, ct, cb int
	if r.bit() == 1 { // frame_cropping_flag
		cl, cr, ct, cb = int(r.ue()), int(r.ue()), int(r.ue()), int(r.ue())
	}
	if r.err != nil {
		return SPS{}, r.err
	}
	cropX, cropY := 1, 2-int(frameMbsOnly)
	switch chroma {
	case 1:
		cropX, cropY = 2, 2*(2-int(frameMbsOnly))
	case 2:
		cropX, cropY = 2, 2-int(frameMbsOnly)
	}
	s.Width = wMbs*16 - cropX*(cl+cr)
	s.Height = (2-int(frameMbsOnly))*hMapUnits*16 - cropY*(ct+cb)
	if s.Width <= 0 || s.Height <= 0 {
		return SPS{}, errors.New("fmp4: bad SPS dimensions")
	}
	return s, nil
}

// unescape removes emulation prevention bytes (00 00 03 -> 00 00).
func unescape(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

type bitReader struct {
	b   []byte
	pos int // in bits
	err error
}

func (r *bitReader) bit() uint {
	if r.pos >= len(r.b)*8 {
		r.err = errShortSPS
		return 0
	}
	v := uint(r.b[r.pos/8]>>(7-r.pos%8)) & 1
	r.pos++
	return v
}

func (r *bitReader) ue() uint {
	zeros := 0
	for r.bit() == 0 && r.err == nil {
		zeros++
		if zeros > 31 {
			r.err = errShortSPS
			return 0
		}
	}
	v := uint(0)
	for i := 0; i < zeros; i++ {
		v = v<<1 | r.bit()
	}
	return (1<<zeros - 1) + v
}

func (r *bitReader) se() int {
	v := r.ue()
	if v&1 == 1 {
		return int(v+1) / 2
	}
	return -int(v / 2)
}
