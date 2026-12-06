package tsv

import (
	"context"
	"errors"
	"os"
	"time"
)

// ErrNotRecording means no new frame arrived within Follow's idle limit:
// the recorder is stopped or has lost the camera.
var ErrNotRecording = errors.New("tsv: camera not recording")

// wallClock is the time Follow compares with recording times; tests move it.
var wallClock = time.Now

// followPoll is how often Follow looks for new records at the end of a file.
const followPoll = 50 * time.Millisecond

// Follow calls fn with camera's video frames as the recorder writes them,
// starting at the newest keyframe, until ctx ends, fn fails, or no frame
// arrives for idle (ErrNotRecording). It only reads: the recorder's own
// writes are the source, so watching costs the camera nothing.
//
// The recorder appends whole records and writes a chunk's preamble before
// its first record, so the reader keeps an offset into the open file and
// waits there: a record that is short or fails its CRC is not written yet.
// At the hour it moves on to the next file once that file exists and the
// old one has nothing more.
func (s Store) Follow(ctx context.Context, camera string, idle time.Duration, fn func(Record) error) error {
	now := wallClock().UnixNano()
	path := s.Path(camera, now)
	if _, err := os.Stat(path); err != nil {
		// Just past the hour, the recorder may still be on the old file
		// until the next keyframe.
		path = s.Path(camera, now-int64(time.Minute))
	}
	f, off, err := openFollow(path, true)
	if err != nil {
		return err
	}
	defer func() { f.Close() }()
	hour := HourStart(now)
	if idx, err := readIndex(f); err == nil {
		hour = idx.Header.HourStart
	}

	last := time.Now()
	for {
		got := false
		st, err := f.Stat()
		if err != nil {
			return err
		}
		err = scanRecords(f, off, uint64(st.Size()), func(r Record, size uint64) error {
			off = r.Offset + size
			got = true
			if r.Flags&FlagAudio != 0 {
				return nil
			}
			return fn(r)
		}, true)
		if err != nil {
			return err
		}
		// Stopped at the next chunk's preamble rather than a torn record?
		magic := make([]byte, 4)
		if _, err := f.ReadAt(magic, int64(off)); err == nil && string(magic) == ChunkMagic {
			off += ChunkPreambleSize
			continue
		}
		if got {
			last = time.Now()
			continue
		}
		next := s.Path(camera, hour+int64(time.Hour))
		if wallClock().UnixNano() >= hour+int64(time.Hour) {
			if _, err := os.Stat(next); err == nil {
				// One more pass over the old file in case its last frames
				// landed after this scan, then switch.
				st, _ := f.Stat()
				var tail []Record
				scanRecords(f, off, uint64(st.Size()), func(r Record, size uint64) error {
					off = r.Offset + size
					if r.Flags&FlagAudio == 0 {
						tail = append(tail, r)
					}
					return nil
				}, true)
				for _, r := range tail {
					if err := fn(r); err != nil {
						return err
					}
				}
				nf, noff, err := openFollow(next, false)
				if err != nil {
					return err
				}
				f.Close()
				f, off, hour = nf, noff, hour+int64(time.Hour)
				continue
			}
		}
		if time.Since(last) > idle {
			return ErrNotRecording
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(followPoll):
		}
	}
}

// openFollow opens a file being recorded and returns where to start
// reading: the newest keyframe if newest, else the first record.
func openFollow(path string, newest bool) (*os.File, uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	idx, err := readIndex(f)
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	if len(idx.Dir) == 0 {
		// Header written, no chunk yet: the first one starts right after
		// the search region.
		return f, SearchRegionSize + ChunkPreambleSize, nil
	}
	if !newest {
		return f, idx.Dir[0].Offset + ChunkPreambleSize, nil
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	for i := len(idx.Dir) - 1; i >= 0; i-- {
		end := uint64(st.Size())
		if i+1 < len(idx.Dir) {
			end = idx.Dir[i+1].Offset
		}
		_, keys, _, err := readChunk(f, idx.Dir[i].Offset, end)
		if err == nil && len(keys) > 0 {
			return f, keys[len(keys)-1].Offset, nil
		}
	}
	return f, idx.Dir[0].Offset + ChunkPreambleSize, nil
}
