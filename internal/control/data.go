package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"providermux/internal/config"
	"providermux/internal/state"
)

// DataItem describes one clearable store of accumulated data.
type DataItem struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Files     int    `json:"files"`
	Records   int    `json:"records"`
	Exists    bool   `json:"exists"`
	Clearable bool   `json:"clearable"`
}

// CleanupView is the JSON form of the retention schedule.
//
// The interval travels as a Go duration string: the panel already reads that
// notation from the options page, and a number of nanoseconds would be a unit
// nobody could type back.
type CleanupView struct {
	Enable     bool   `json:"enable"`
	Interval   string `json:"interval"`
	StatsDays  int    `json:"stats_days"`
	LogsDays   int    `json:"logs_days"`
	EgressDays int    `json:"egress_days"`
}

// DataOverview is the answer of GET data and of the clear action.
type DataOverview struct {
	Items   []DataItem  `json:"items"`
	Cleanup CleanupView `json:"cleanup"`
}

func cleanupView(p config.CleanupPolicy) CleanupView {
	return CleanupView{
		Enable:     p.Enable,
		Interval:   p.Interval.String(),
		StatsDays:  p.StatsDays,
		LogsDays:   p.LogsDays,
		EgressDays: p.EgressDays,
	}
}

func (h *Handler) cleanupPolicy() config.CleanupPolicy {
	if h.Config == nil {
		return config.Default().Cleanup
	}
	return h.Config.Snapshot().Cleanup
}

func (h *Handler) statsPath() string {
	if h.Config == nil {
		return ""
	}
	return h.Config.Paths.StateFile
}

func (h *Handler) logPath() string {
	if h.Log != nil {
		return h.Log.Path()
	}
	if h.Config == nil {
		return ""
	}
	return h.Config.Paths.LogFile
}

func (h *Handler) dataOverview() DataOverview {
	out := DataOverview{
		Items:   []DataItem{},
		Cleanup: cleanupView(h.cleanupPolicy()),
	}

	stats := DataItem{ID: "stats", Path: h.statsPath(), Clearable: h.State != nil}
	if stats.Path != "" {
		if info, err := os.Stat(stats.Path); err == nil && !info.IsDir() {
			stats.Exists = true
			stats.Bytes = info.Size()
			stats.Files = 1
		}
	}
	if h.State != nil {
		stats.Records = len(h.State.Snapshot().Days)
	}
	out.Items = append(out.Items, stats)

	logs := DataItem{ID: "logs", Path: h.logPath(), Clearable: true}
	if logs.Path != "" {
		if bytes, files, err := state.LogFileSize(logs.Path); err == nil {
			logs.Bytes, logs.Files = bytes, files
			logs.Exists = files > 0
			logs.Records = files
		}
	}
	out.Items = append(out.Items, logs)

	if h.Ledger != nil {
		egress := DataItem{ID: "egress", Path: h.Ledger.Path(), Clearable: true}
		if egress.Path != "" {
			if info, err := os.Stat(egress.Path); err == nil && !info.IsDir() {
				egress.Exists = true
				egress.Bytes = info.Size()
				egress.Files = 1
			}
		}
		for _, n := range h.Ledger.Counts() {
			egress.Records += n
		}
		out.Items = append(out.Items, egress)
	}
	return out
}

func (h *Handler) handleData(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "data")
		return
	}
	writeJSON(w, http.StatusOK, h.dataOverview())
}

func (h *Handler) handleDataClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "data/clear")
		return
	}
	var req struct {
		Item string `json:"item"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body: " + err.Error()})
		return
	}

	switch req.Item {
	case "stats":
		if h.State == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "statistics are not available"})
			return
		}
		if err := h.State.Clear(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		h.info("data: statistics cleared")
	case "logs":
		path := h.logPath()
		if path == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "the log is not available"})
			return
		}
		if err := state.ClearLog(path); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		h.info("data: log cleared")
	case "egress":
		if h.Ledger == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "this deployment has no egress ledger"})
			return
		}
		if err := h.Ledger.Reset(nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		h.info("data: egress verdicts cleared")
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("unknown data item %q", req.Item)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cleared": true,
		"item":    req.Item,
		"data":    h.dataOverview(),
	})
}

// cleanupUpdate uses pointers so a partial body only changes the fields it names.
type cleanupUpdate struct {
	Enable     *bool   `json:"enable"`
	Interval   *string `json:"interval"`
	StatsDays  *int    `json:"stats_days"`
	LogsDays   *int    `json:"logs_days"`
	EgressDays *int    `json:"egress_days"`
}

func validateCleanup(p config.CleanupPolicy) error {
	if p.Interval <= 0 {
		return fmt.Errorf("cleanup.interval must be positive")
	}
	for _, d := range []struct {
		name string
		days int
	}{
		{"cleanup.stats_days", p.StatsDays},
		{"cleanup.logs_days", p.LogsDays},
		{"cleanup.egress_days", p.EgressDays},
	} {
		if d.days < 0 || d.days > config.MaxRetentionDays {
			return fmt.Errorf("%s must be between 0 and %d", d.name, config.MaxRetentionDays)
		}
	}
	return nil
}

func persistSection(path, key string, value any) error {
	doc, err := readConfigDoc(path)
	if err != nil {
		return err
	}
	doc[key] = value
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeAtomic(path, out)
}

func (h *Handler) handleDataCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		methodNotAllowed(w, "data/cleanup")
		return
	}
	var req cleanupUpdate
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body: " + err.Error()})
		return
	}
	next := h.cleanupPolicy()
	if req.Enable != nil {
		next.Enable = *req.Enable
	}
	if req.Interval != nil {
		d, err := time.ParseDuration(*req.Interval)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("invalid cleanup.interval %q: %v", *req.Interval, err)})
			return
		}
		next.Interval = d
	}
	if req.StatsDays != nil {
		next.StatsDays = *req.StatsDays
	}
	if req.LogsDays != nil {
		next.LogsDays = *req.LogsDays
	}
	if req.EgressDays != nil {
		next.EgressDays = *req.EgressDays
	}
	if err := validateCleanup(next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if h.Config == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "configuration is not loaded"})
		return
	}
	if path := h.Config.Paths.ConfigFile; path != "" {
		shape := cleanupShapeFromPolicy(next)
		if err := persistSection(path, "cleanup", shape); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "the schedule was not saved: " + err.Error(),
			})
			return
		}
	}
	h.Config.SetCleanup(next)
	if h.State != nil {
		if err := h.State.SetRetention(next.StatsDays); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "the schedule was saved, but the statistics could not be trimmed: " + err.Error(),
			})
			return
		}
	}
	h.info("data: cleanup schedule updated (enable=%t interval=%s stats_days=%d logs_days=%d egress_days=%d)",
		next.Enable, next.Interval, next.StatsDays, next.LogsDays, next.EgressDays)
	writeJSON(w, http.StatusOK, h.dataOverview())
}

// cleanupShapeFromPolicy keeps the persisted key names identical to what the
// configuration loader reads back.
func cleanupShapeFromPolicy(p config.CleanupPolicy) map[string]any {
	return map[string]any{
		"enable":      p.Enable,
		"interval":    p.Interval.String(),
		"stats_days":  p.StatsDays,
		"logs_days":   p.LogsDays,
		"egress_days": p.EgressDays,
	}
}

// LogFileInfo describes one log file offered by the viewer.
type LogFileInfo struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
	Current  bool   `json:"current"`
}

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "logs")
		return
	}
	path := h.logPath()
	if path == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "the log is not available"})
		return
	}

	paths := state.LogFiles(path)
	files := make([]LogFileInfo, 0, len(paths))
	for i, p := range paths {
		info := LogFileInfo{Index: i, Name: filepath.Base(p), Current: i == 0}
		if st, err := os.Stat(p); err == nil {
			info.Size = st.Size()
			info.Modified = st.ModTime().UnixMilli()
		}
		files = append(files, info)
	}

	q := r.URL.Query()
	selected := 0
	if raw := strings.TrimSpace(q.Get("file")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n >= len(files) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown log file"})
			return
		}
		selected = n
	}
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit must be a positive integer"})
			return
		}
		limit = n
		if limit > 1000 {
			limit = 1000
		}
	}
	level := strings.ToUpper(strings.TrimSpace(q.Get("level")))
	switch level {
	case "", "INFO", "WARN", "ERROR", "DEBUG", "RAW":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown log level"})
		return
	}
	search := strings.TrimSpace(q.Get("q"))

	page, err := state.ReadLog(paths[selected], level, search, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	entries := page.Entries
	if entries == nil {
		entries = []state.LogEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"files":     files,
		"selected":  selected,
		"level":     level,
		"search":    search,
		"limit":     limit,
		"entries":   entries,
		"truncated": page.Truncated,
		"scanned":   page.Scanned,
	})
}
