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
	// Tools is what each tool other than Bazel did with the cache. The counts above are Bazel's.
	Tools ToolStats `json:"tools,omitzero"`
}

type ToolStats struct {
	Turbo Counts `json:"turbo,omitzero"`
	Nx    Counts `json:"nx,omitzero"`
}

type Counts struct {
	Hits         int64 `json:"hits"`
	Misses       int64 `json:"misses"`
	BytesRead    int64 `json:"bytes_read"`
	BytesWritten int64 `json:"bytes_written"`
}

func (s Stats) idle() bool {
	s.Writer, s.TrimDays, s.EntriesTrimmed = false, 0, 0

	return s == Stats{}
}

func (s Stats) used() bool {
	return s.Hits != 0 || s.Misses != 0 || s.BytesRead != 0 || s.BytesWritten != 0 || s.Tools != ToolStats{}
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

	return writeAtomic(path, b)
}

func writeAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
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

// toolCounters counts one tool's calls in its own part of the stats.
type toolCounters struct {
	c    *counters
	pick func(*Stats) *Counts
}

func (c *counters) turbo() toolCounters {
	return toolCounters{c: c, pick: func(s *Stats) *Counts { return &s.Tools.Turbo }}
}

func (c *counters) nx() toolCounters {
	return toolCounters{c: c, pick: func(s *Stats) *Counts { return &s.Tools.Nx }}
}

func (t toolCounters) Hit()          { t.c.update(func(s *Stats) { t.pick(s).Hits++ }) }
func (t toolCounters) Miss()         { t.c.update(func(s *Stats) { t.pick(s).Misses++ }) }
func (t toolCounters) Read(n int64)  { t.c.update(func(s *Stats) { t.pick(s).BytesRead += n }) }
func (t toolCounters) Wrote(n int64) { t.c.update(func(s *Stats) { t.pick(s).BytesWritten += n }) }

func (c *counters) attaching() {
	c.update(func(s *Stats) { s.AttachError = unfinished })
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
