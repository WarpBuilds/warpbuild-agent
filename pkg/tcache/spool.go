package tcache

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

// A save of actions/cache is answered as soon as its bytes are on this VM's disk. Its blocks go to
// storage from there, while the job goes on, and the entry is committed when they are all sent.
// The agent waits for these saves at the end of the job, before the VM is torn down.
//
// The blocks are kept on disk after the save, so a restore of the same key in the same job reads
// them from disk instead of from storage.
var (
	// spoolFreeMin is the disk that must stay free after a block is written. Below it the block
	// is sent to storage directly, as before, and the save is answered when storage has it.
	spoolFreeMin int64 = 2 << 30
	// keepMax is how much of the saves are kept on disk for restores, and keepFreeMin the disk
	// that must stay free to keep one, so the copies never crowd out the job.
	keepMax     int64 = 10 << 30
	keepFreeMin int64 = 10 << 30
	// waitMax is how long the end of a job waits for saves still going to storage.
	waitMax = 2 * time.Minute
)

// spooledBlock is one block of a save, written to disk.
type spooledBlock struct {
	path string
	size int64
}

// localCopy is a whole saved file on disk, as its blocks in order.
type localCopy struct {
	blocks []spooledBlock
	size   int64
}

// ReadAt reads the blocks as one file.
func (l *localCopy) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for _, b := range l.blocks {
		if len(p) == 0 {
			break
		}
		if off >= b.size {
			off -= b.size
			continue
		}
		f, err := os.Open(b.path)
		if err != nil {
			return n, err
		}
		m, err := f.ReadAt(p[:min(int64(len(p)), b.size-off)], off)
		f.Close()
		n, p, off = n+m, p[m:], 0
		if err != nil && err != io.EOF {
			return n, err
		}
	}
	if len(p) > 0 {
		return n, io.EOF
	}
	return n, nil
}

func (e *entry) isSpooled() bool {
	e.sentMu.Lock()
	defer e.sentMu.Unlock()
	return len(e.spooled) > 0
}

// putOrSpool writes size bytes of body to disk and sends them to storage in the background, as
// parts of each bytes numbered from first. When that is off, or the disk is short of space, it
// sends them directly with putPart. A Docker save is always sent directly: its layers and its
// index must be in storage, or noted as given up, when they are answered. See drops.
func (s *server) putOrSpool(ctx context.Context, e *entry, first int, each int64, body io.Reader, size int64) error {
	if size < 0 {
		return fmt.Errorf("%w: a block of %d bytes", errUnsupported, size)
	}
	if e.docker || s.opts.SpoolDir == "" || s.noSpool.Load() || freeBytes(s.opts.SpoolDir) < size+spoolFreeMin {
		return s.putPart(ctx, e, first, each, body, size)
	}
	f, err := os.CreateTemp(s.opts.SpoolDir, "block-*")
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(body, size))
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}

	e.sentMu.Lock()
	if e.spooled == nil {
		e.spooled = map[int]spooledBlock{}
	}
	if old, ok := e.spooled[first]; ok {
		// The client sent this block again.
		os.Remove(old.path)
	}
	e.spooled[first] = spooledBlock{f.Name(), size}
	e.sentMu.Unlock()

	e.sending.Add(1)
	go func() {
		defer e.sending.Done()
		if each != smallPart {
			// One part that fits no buffer: it is sent from the file. It takes the place of a
			// buffer, so no more parts go to storage at once.
			s.buffers <- struct{}{}
			s.sendLater(e, first, f, int(size), func() {
				f.Close()
				<-s.buffers
			})
			return
		}
		defer f.Close()
		for i := int64(0); i*smallPart < max(size, 1); i++ {
			// The buffer first: a block that waits for one must not hold memory.
			data := s.takeBuffer()[:min(smallPart, size-i*smallPart)]
			if _, err := f.ReadAt(data, i*smallPart); err != nil {
				s.giveBuffer(data)
				e.sentMu.Lock()
				e.sendErr = cmp.Or(e.sendErr, err)
				e.sentMu.Unlock()
				return
			}
			s.sendLater(e, first+int(i), bytes.NewReader(data), len(data), func() { s.giveBuffer(data) })
		}
	}()
	return nil
}

// finishInBackground answers the finalize of a spooled save at once, and commits it when its
// blocks are in storage. The caller holds e.mu.
func (s *server) finishInBackground(w http.ResponseWriter, r *http.Request, e *entry, req twirpRequest, id any) {
	// The client must have sent the whole file: a file cut short is refused now, as it would be
	// later, while the client can still say so.
	e.sentMu.Lock()
	received := int64(0)
	for _, b := range e.spooled {
		received += b.size
	}
	allSpooled := len(e.parts) == 0
	sendErr := e.sendErr
	e.sentMu.Unlock()
	if sendErr != nil {
		// Storage already refused a part: the save cannot be committed.
		s.removeSpooled(e)
		twirpError(w, r, http.StatusInternalServerError, "internal", textRefused, sendErr)
		return
	}
	for _, size := range e.sizes {
		received += size
	}
	if want := strings.Trim(string(req.SizeBytes), `"`); want != "" && want != "null" && want != strconv.FormatInt(received, 10) {
		s.removeSpooled(e)
		twirpError(w, r, http.StatusPreconditionFailed, "failed_precondition", textIncomplete, fmt.Errorf("the upload for key %q has %d bytes, the client sent %s", req.Key, received, want))
		return
	}

	copyKey := entryKey(req.Key, req.Version)
	kept := allSpooled && s.keep(e, copyKey, received)
	finalized(w, s.saved.Add(1))

	s.pending.Add(1)
	e.committing.Store(true)
	go func() {
		defer s.pending.Add(-1)
		defer e.committing.Store(false)
		e.mu.Lock()
		defer e.mu.Unlock()
		rec := httptest.NewRecorder()
		s.commitLocked(rec, r.Clone(context.Background()), e, req, id)
		if rec.Code != http.StatusOK {
			log.Logger().Errorf("transparent cache: the save of %q was answered early, then failed in the background: %s. Later saves of this job are answered when storage has them", req.Key, strings.TrimSpace(rec.Body.String()))
			s.notSaved.Add(1)
			s.noSpool.Store(true)
			s.entries.Delete(id)
			s.entryIDs.CompareAndDelete(copyKey, id)
			if kept {
				s.copies.Delete(copyKey)
				s.kept.Add(-received)
			}
			kept = false
		}
		if !kept {
			s.removeSpooled(e)
		}
	}()
}

// keep makes the spooled blocks of a save the local copy of its key, when there is room for it.
func (s *server) keep(e *entry, copyKey string, size int64) bool {
	if s.kept.Load()+size > keepMax || freeBytes(s.opts.SpoolDir) < keepFreeMin {
		return false
	}
	e.sentMu.Lock()
	l := &localCopy{size: size}
	for _, n := range slices.Sorted(maps.Keys(e.spooled)) {
		l.blocks = append(l.blocks, e.spooled[n])
	}
	e.sentMu.Unlock()
	s.copies.Store(copyKey, l)
	s.kept.Add(size)
	return true
}

// removeSpooled deletes the blocks of a save from disk.
func (s *server) removeSpooled(e *entry) {
	e.sentMu.Lock()
	defer e.sentMu.Unlock()
	for _, b := range e.spooled {
		os.Remove(b.path)
	}
	e.spooled = nil
}

// waitSaves answers when every save answered early is in storage, or after waitMax. The job's last
// hook (postrun.sh) asks it, so the job does not end, and the VM is not torn down, before then.
// The hook reads pending= and failed= from the answer and notes them in the job log.
func (s *server) waitSaves(w http.ResponseWriter, r *http.Request) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	began, end := time.Now(), time.After(waitMax)
	for s.pending.Load() > 0 {
		select {
		case <-tick.C:
		case <-end:
			log.Logger().Errorf("transparent cache: %d saves still going to storage after %s at the end of the job", s.pending.Load(), waitMax)
			http.Error(w, fmt.Sprintf("pending=%d failed=%d", s.pending.Load(), s.notSaved.Load()), http.StatusGatewayTimeout)
			return
		case <-r.Context().Done():
			return
		}
	}
	log.Logger().Infof("transparent cache: waited %s at the end of the job for saves going to storage; %d failed after they were answered", time.Since(began).Round(time.Millisecond), s.notSaved.Load())
	fmt.Fprintf(w, "pending=0 failed=%d\n", s.notSaved.Load())
}

// spoolDirFor is the folder for spooled blocks. A server started again in the middle of a job
// empties it: the blocks of the last server's saves can no longer be sent.
func spoolDirFor() string {
	dir := os.TempDir() + "/warpbuild-transparent-cache"
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		log.Logger().Errorf("transparent cache: the cache server started again with %d blocks of saves still on disk. Saves answered before the restart may not be in storage", len(left))
	}
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Logger().Errorf("transparent cache: saves go straight to storage, no folder for them on disk: %v", err)
		return ""
	}
	return dir
}
