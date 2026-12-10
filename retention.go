package tsv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// RetentionFile is where a camera's recorder says how it frees space:
// root/<camera>/storage.json. The recorder writes it; readers (the web
// page) only show it.
const RetentionFile = "storage.json"

// Retention is a recorder's storage policy and what it last did about it.
type Retention struct {
	Retain  time.Duration `json:"retain"`  // hour files older than this go (0: kept until space runs short)
	MinFree int64         `json:"minFree"` // oldest hour files go while free space is below this many bytes
	Sweep   int64         `json:"sweep"`   // Unix ms of the last check
	Removed []Removal     `json:"removed,omitempty"`
}

// Removal is an hour file the recorder deleted.
type Removal struct {
	Hour  int64  `json:"hour"`  // Unix ms the hour started
	Bytes int64  `json:"bytes"` // its size, search crops included
	At    int64  `json:"at"`    // Unix ms
	Why   string `json:"why"`   // "age" or "space"
}

// MaxRemovals is how many removals a Retention remembers.
const MaxRemovals = 200

func (s Store) retentionPath(camera string) string {
	return filepath.Join(s.Root, camera, RetentionFile)
}

// ReadRetention reads camera's storage policy; ok is false if its recorder
// has not written one.
func (s Store) ReadRetention(camera string) (r Retention, ok bool, err error) {
	b, err := os.ReadFile(s.retentionPath(camera))
	if os.IsNotExist(err) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	return r, true, json.Unmarshal(b, &r)
}

// WriteRetention replaces camera's storage policy file, whole or not at all.
func (s Store) WriteRetention(camera string, r Retention) error {
	if len(r.Removed) > MaxRemovals {
		r.Removed = r.Removed[len(r.Removed)-MaxRemovals:]
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := s.retentionPath(camera)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
