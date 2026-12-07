//go:build darwin || linux

package sandbox

import (
	"net/http"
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
