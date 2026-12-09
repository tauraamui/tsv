// Package search keeps image embeddings of what the detector saw, so
// footage can be found by description ("person wearing a pink top").
//
// For each object worth an event, the detector crops a few of its best
// frames, turns each crop into a vector with an image–text model (CLIP
// family) and appends it here with a small JPEG of the crop. A text query
// goes through the same model's text side; the closest vectors are the
// answer. Nothing is labelled in advance, so any wording works.
//
// The vectors live beside the footage, one sidecar per hour file
// (root/<camera>/<YYYY-MM-DD>/<HH>.vec), so they are kept and deleted with
// it. A sidecar is append-only: each record is written in one call and
// carries a CRC, and readers stop at a torn or foreign tail.
package search

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Model identifies the embedding model in each record; vectors from
// different models cannot be compared.
const ModelMobileCLIPS2 = 1

// ModelPath marks a record that holds an object's path through the frame
// (Record.Path) instead of a crop: no vector, no JPEG. It is laid out as a
// crop record with both empty and the path after them, so a reader that
// predates paths decodes it, sees a model it does not search, and skips it.
const ModelPath = 0xFFFF

// MaxPath is the most samples a path record holds.
const MaxPath = 8192

const magic = "TSVE"

// Box is a detection in normalised frame coordinates (0..1).
type Box struct{ X1, Y1, X2, Y2 float32 }

// Record is one embedded crop.
type Record struct {
	TS    int64    // time of the frame the crop came from
	Event int64    // start of the event the object belongs to (0: none)
	Kind  tsv.Kind // the detector's kind for the object
	Model uint16
	Box   Box
	Score float32 // detector score
	Vec   []float32
	JPEG  []byte
	// For ModelPath: where the object stood (the foot of its box), in time
	// order. TS is the first sample's, Box covers every sighting.
	Path []zone.Sample

	// Set by Read: where the record starts in its file.
	Offset int64
}

// Path is the sidecar for the hour file holding ts.
func Path(s tsv.Store, camera string, ts int64) string {
	return strings.TrimSuffix(s.Path(camera, ts), ".tsv") + ".vec"
}

// Files lists camera's sidecars for hours overlapping [from, to], oldest
// first. It globs the camera's days rather than stepping hour by hour, so
// an open-ended range costs nothing.
func Files(s tsv.Store, camera string, from, to int64) []string {
	all, _ := filepath.Glob(filepath.Join(s.Root, camera, "*", "*.vec"))
	var out []string
	for _, p := range all {
		day := filepath.Base(filepath.Dir(p))
		hour := strings.TrimSuffix(filepath.Base(p), ".vec")
		t, err := time.Parse("2006-01-02 15", day+" "+hour)
		if err != nil {
			continue
		}
		if h := t.UnixNano(); h+int64(time.Hour) > from && h <= to {
			out = append(out, p)
		}
	}
	return out
}

// Prompt is how a description is put to the text model: CLIP was trained
// on captions, so "a photo of a person in a pink top" matches better than
// the bare words.
func Prompt(q string) string {
	q = strings.TrimSpace(q)
	l := strings.ToLower(q)
	if strings.HasPrefix(l, "a photo") || strings.HasPrefix(l, "a picture") {
		return q
	}
	return "a photo of " + q
}

func u16(v float32) uint16 { return uint16(math.Round(float64(min(max(v, 0), 1)) * 65535)) }
func f16(v uint16) float32 { return float32(v) / 65535 }

// encode lays a record out; vectors are normalised and stored as int8
// with one scale, which keeps dot products within about half a percent.
func (r *Record) encode() ([]byte, error) {
	path := r.Model == ModelPath
	switch {
	case path && (len(r.Vec) != 0 || len(r.JPEG) != 0 || len(r.Path) == 0 || len(r.Path) > MaxPath):
		return nil, errors.New("search: bad path record")
	case !path && (len(r.Vec) == 0 || len(r.Vec) > math.MaxUint16):
		return nil, errors.New("search: bad vector length")
	}
	var b bytes.Buffer
	le := binary.LittleEndian
	w := func(v any) { binary.Write(&b, le, v) }
	w(r.TS)
	w(r.Event)
	w(uint16(r.Kind))
	w(r.Model)
	w([5]uint16{u16(r.Box.X1), u16(r.Box.Y1), u16(r.Box.X2), u16(r.Box.Y2), u16(r.Score)})
	v := Normalise(append([]float32(nil), r.Vec...))
	peak := float32(0)
	for _, x := range v {
		peak = max(peak, float32(math.Abs(float64(x))))
	}
	scale := peak / 127
	if scale == 0 {
		scale = 1
	}
	w(uint16(len(v)))
	w(scale)
	q := make([]byte, len(v))
	for i, x := range v {
		q[i] = byte(int8(math.Round(float64(x / scale))))
	}
	b.Write(q)
	w(uint32(len(r.JPEG)))
	b.Write(r.JPEG)
	if path {
		// Samples as ms after TS and the foot in 1/65535ths of the frame.
		w(uint16(len(r.Path)))
		for _, p := range r.Path {
			dt := (p.TS - r.TS) / int64(1e6)
			if dt < 0 || dt > math.MaxUint32 {
				return nil, errors.New("search: path out of order")
			}
			w(uint32(dt))
			w([2]uint16{u16(p.X), u16(p.Y)})
		}
	}
	body := b.Bytes()
	out := make([]byte, 0, 8+len(body)+4)
	out = append(out, magic...)
	out = le.AppendUint32(out, uint32(len(body)+4))
	out = append(out, body...)
	return le.AppendUint32(out, crc32.ChecksumIEEE(body)), nil
}

// Append adds records to the sidecar at path, creating it (and its day
// directory) if needed.
func Append(path string, recs ...Record) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	// Readers stop at the first bad record, so a tail torn by a crash
	// would hide everything after it: cut it off first. (One writer per
	// camera, the detector, so nothing else is mid-write.)
	end, err := Read(f, 0, true, func(Record) error { return nil })
	if err == nil {
		var st os.FileInfo
		if st, err = f.Stat(); err == nil && st.Size() > end {
			err = f.Truncate(end)
		}
	}
	if err == nil {
		_, err = f.Seek(end, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return err
	}
	for i := range recs {
		b, err := recs[i].encode()
		if err == nil {
			_, err = f.Write(b)
		}
		if err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

const maxRecord = 4 << 20

// Read calls fn for each whole record in r from offset on and returns the
// offset after the last one. With noJPEG the crops are skipped (JPEG nil).
func Read(r io.ReaderAt, offset int64, noJPEG bool, fn func(Record) error) (int64, error) {
	head := make([]byte, 8)
	var body []byte
	for {
		if _, err := r.ReadAt(head, offset); err != nil {
			return offset, nil // end, or a torn header
		}
		n := binary.LittleEndian.Uint32(head[4:])
		if string(head[:4]) != magic || n < 4 || n > maxRecord {
			return offset, nil
		}
		if cap(body) < int(n) {
			body = make([]byte, n)
		}
		body = body[:n]
		if _, err := r.ReadAt(body, offset+8); err != nil {
			return offset, nil
		}
		data := body[:n-4]
		if crc32.ChecksumIEEE(data) != binary.LittleEndian.Uint32(body[n-4:]) {
			return offset, nil
		}
		rec, err := decode(data, noJPEG)
		if err != nil {
			return offset, err
		}
		rec.Offset = offset
		if err := fn(rec); err != nil {
			return offset, err
		}
		offset += 8 + int64(n)
	}
}

func decode(b []byte, noJPEG bool) (Record, error) {
	le := binary.LittleEndian
	const fixed = 8 + 8 + 2 + 2 + 10 + 2 + 4
	if len(b) < fixed {
		return Record{}, errors.New("search: short record")
	}
	r := Record{TS: int64(le.Uint64(b)), Event: int64(le.Uint64(b[8:])), Kind: tsv.Kind(le.Uint16(b[16:])), Model: le.Uint16(b[18:])}
	r.Box = Box{f16(le.Uint16(b[20:])), f16(le.Uint16(b[22:])), f16(le.Uint16(b[24:])), f16(le.Uint16(b[26:]))}
	r.Score = f16(le.Uint16(b[28:]))
	dims := int(le.Uint16(b[30:]))
	scale := math.Float32frombits(le.Uint32(b[32:]))
	b = b[fixed:]
	if len(b) < dims+4 {
		return Record{}, errors.New("search: short vector")
	}
	r.Vec = make([]float32, dims)
	for i := range r.Vec {
		r.Vec[i] = float32(int8(b[i])) * scale
	}
	b = b[dims:]
	n := int(le.Uint32(b))
	if len(b) < 4+n {
		return Record{}, errors.New("search: short crop")
	}
	if !noJPEG && n > 0 {
		r.JPEG = append([]byte(nil), b[4:4+n]...)
	}
	if r.Model == ModelPath {
		b = b[4+n:]
		if len(b) < 2 {
			return Record{}, errors.New("search: short path")
		}
		k := int(le.Uint16(b))
		b = b[2:]
		if len(b) < 8*k {
			return Record{}, errors.New("search: short path")
		}
		r.Path = make([]zone.Sample, k)
		for i := range r.Path {
			q := b[8*i:]
			r.Path[i] = zone.Sample{TS: r.TS + int64(le.Uint32(q))*int64(1e6), X: f16(le.Uint16(q[4:])), Y: f16(le.Uint16(q[6:]))}
		}
		r.Vec = nil
	}
	return r, nil
}

// ErrNoRecord means no whole record starts at the offset given to ReadAt.
var ErrNoRecord = errors.New("search: no record there")

// ReadAt returns the record starting at offset in the sidecar at path.
func ReadAt(path string, offset int64) (Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return Record{}, err
	}
	defer f.Close()
	var got *Record
	stop := errors.New("stop")
	_, err = Read(f, offset, false, func(r Record) error { got = &r; return stop })
	if got == nil {
		if err == nil || err == stop {
			err = ErrNoRecord
		}
		return Record{}, err
	}
	return *got, nil
}

// Normalise scales v to unit length in place and returns it.
func Normalise(v []float32) []float32 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return v
	}
	inv := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= inv
	}
	return v
}

// Dot is the similarity of two normalised vectors (cosine).
func Dot(a, b []float32) float32 {
	if len(a) != len(b) {
		return -1
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}
