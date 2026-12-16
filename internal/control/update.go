package control

import (
	"net/http"
	"strings"

	updatecheck "providermux/internal/update"
)

type updateView struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	updatecheck.Result
}

// handleUpdate reports the running build and whether GitHub's branch tip is a
// different commit. refresh=1 bypasses the short cache for an explicit click.
func (h *Handler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("force") == "1"
	view := updateView{Version: h.Version, Commit: h.Commit}
	if h.Updater != nil {
		view.Result = h.Updater.Check(r.Context(), force)
	} else {
		view.Result = updatecheck.Result{
			Current: h.Commit,
			Error:   "update checker is not configured",
		}
	}
	if strings.HasPrefix(r.URL.Path, Prefix) {
		writeJSON(w, http.StatusOK, view)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}
