package buildcache

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Stats struct {
	Attached       bool   `json:"attached"`
	AttachMS       int64  `json:"attach_ms"`
	Hits           int64  `json:"hits"`
	Misses         int64  `json:"misses"`
	BytesRead      int64  `json:"bytes_read"`
	BytesWritten   int64  `json:"bytes_written"`
	EntriesTrimmed int64  `json:"entries_trimmed"`
	TrimDays       int64  `json:"trim_days"`
	Writer         bool   `json:"writer"`
	AttachError    string `json:"attach_error,omitempty"`
}

func (s Stats) idle() bool {
	s.Writer, s.TrimDays, s.EntriesTrimmed = false, 0, 0

	return s == Stats{}
}

func (s Stats) used() bool {
	return s.Hits != 0 || s.Misses != 0 || s.BytesRead != 0 || s.BytesWritten != 0
}

func readStats(path string) (Stats, error) {
	var s Stats
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}

	return s, json.Unmarshal(b, &s)
}

func writeStats(path string, s Stats) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}

	return writeAtomic(path, b, 0o644)
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err != nil {
		return err
	}

	return os.Rename(f.Name(), path)
}

type counters struct {
	path string

	mu    sync.Mutex
	s     Stats
	dirty bool
}

func loadCounters(path string) (*counters, error) {
	s, err := readStats(path)
	if err != nil {
		return nil, err
	}

	return &counters{path: path, s: s}, nil
}

func (c *counters) update(f func(*Stats)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.s)
	c.dirty = true
}

func (c *counters) Hit()          { c.update(func(s *Stats) { s.Hits++ }) }
func (c *counters) Miss()         { c.update(func(s *Stats) { s.Misses++ }) }
func (c *counters) Read(n int64)  { c.update(func(s *Stats) { s.BytesRead += n }) }
func (c *counters) Wrote(n int64) { c.update(func(s *Stats) { s.BytesWritten += n }) }

// Recorded when an attach starts, so a job stopped mid-attach still reports one.
var errUnfinished = errors.New("the cache disk is not attached: the attach did not finish")

func (c *counters) attaching() {
	c.update(func(s *Stats) { s.AttachError = errUnfinished.Error() })
}

func (c *counters) attached(took time.Duration, err error) {
	c.update(func(s *Stats) {
		s.Attached, s.AttachMS, s.AttachError = err == nil, took.Milliseconds(), ""
		if err != nil {
			s.AttachError = err.Error()
		}
	})
}

func (c *counters) snapshot() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.s
}

func (c *counters) flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty {
		return nil
	}
	if err := writeStats(c.path, c.s); err != nil {
		return err
	}
	c.dirty = false

	return nil
}
