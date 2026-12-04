//go:build darwin || linux

package sandbox

import (
	"net/http"
	"time"
)

const (
	unmountTimeout = 20 * time.Second
	unmountRetries = 3
	unmountBackoff = 2 * time.Second
)

type pausePrepareResult struct {
	Unmounted bool   `json:"unmounted"`
	HadVolume bool   `json:"had_volume"`
	Forced    bool   `json:"forced,omitempty"`
	Dissenter string `json:"dissenter,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

func (s *Server) handlePausePrepare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, errMethodNotAllowed)

		return
	}

	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()

	writeJSON(w, http.StatusOK, s.preparePause(r.Context()))
}
