package tsv

import (
	"os"
	"time"
)

// Span is a stretch of time with footage, [Start, End] in Unix ns.
type Span struct {
	Start, End int64
}

// coverageJoin is the largest gap between chunks still drawn as one span.
const coverageJoin = 5 * time.Second

// Coverage lists when camera has footage between from and to. It reads each
// file's chunk directory and the 2 KiB preamble of each closed chunk, never
// the video. A chunk still being written is taken to run until the file was
// last modified.
func (s Store) Coverage(camera string, from, to int64) ([]Span, error) {
	var spans []Span
	add := func(a, b int64) {
		a, b = max(a, from), min(b, to)
		if b <= a {
			return
		}
		if n := len(spans); n > 0 && a-spans[n-1].End <= int64(coverageJoin) {
			spans[n-1].End = max(spans[n-1].End, b)
			return
		}
		spans = append(spans, Span{a, b})
	}
	for _, path := range s.HourFiles(camera, from, to) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		idx, err := readIndex(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		pre := make([]byte, ChunkPreambleSize)
		for i, d := range idx.Dir {
			end := int64(0)
			if _, err := f.ReadAt(pre, int64(d.Offset)); err == nil {
				if h, _, closed, err := decodeChunkHeader(pre); err == nil && closed {
					end = h.EndTS
				}
			}
			if end == 0 {
				if i+1 < len(idx.Dir) {
					end = idx.Dir[i+1].StartTS
				} else {
					end = min(st.ModTime().UnixNano(), idx.Header.HourStart+int64(time.Hour))
				}
			}
			add(d.StartTS, end)
		}
		f.Close()
	}
	return spans, nil
}
