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

// CleanupItemView is the JSON form of one store's retention schedule.
//
// The interval travels as a Go duration string: the panel already reads that
// notation from the options page, and a number of nanoseconds would be a unit
// nobody could type back.
type CleanupItemView struct {
	Enable   bool   `json:"enable"`
	Interval string `json:"interval"`
	Days     int    `json:"days"`
}

// CleanupView is the JSON form of the retention schedule, one block per store.
type CleanupView struct {
	Stats  CleanupItemView `json:"stats"`
	Logs   CleanupItemView `json:"logs"`
	Egress CleanupItemView `json:"egress"`
}

// DataOverview is the answer of GET data and of the clear action.
type DataOverview struct {
	Items   []DataItem  `json:"items"`
	Cleanup CleanupView `json:"cleanup"`
	Logging bool        `json:"logging"`
}

func cleanupView(p config.CleanupPolicy) CleanupView {
	item := func(i config.CleanupItem) CleanupItemView {
		return CleanupItemView{Enable: i.Enable, Interval: i.Interval.String(), Days: i.Days}
	}
	return CleanupView{
		Stats:  item(p.Stats),
		Logs:   item(p.Logs),
		Egress: item(p.Egress),
	}
}

func (h *Handler) cleanupPolicy() config.CleanupPolicy {
	if h.Config == nil {
		return config.Default().Cleanup
	}
	return h.Config.Snapshot().Cleanup
}

func (h *Handler) loggingEnabled() bool {
	if h.Config == nil {
		return true
	}
	return h.Config.Snapshot().Logging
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
		Logging: h.loggingEnabled(),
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

// cleanupItemUpdate uses pointers so a partial body only changes the fields it
// names.
type cleanupItemUpdate struct {
	Enable   *bool   `json:"enable"`
	Interval *string `json:"interval"`
	Days     *int    `json:"days"`
}

// cleanupUpdate accepts the per-item form used by the panel, a nested full
// schedule, and the flat legacy form so an old client keeps working.
type cleanupUpdate struct {
	Item       string             `json:"item"`
	Enable     *bool              `json:"enable"`
	Interval   *string            `json:"interval"`
	Days       *int               `json:"days"`
	StatsDays  *int               `json:"stats_days"`
	LogsDays   *int               `json:"logs_days"`
	EgressDays *int               `json:"egress_days"`
	Stats      *cleanupItemUpdate `json:"stats"`
	Logs       *cleanupItemUpdate `json:"logs"`
	Egress     *cleanupItemUpdate `json:"egress"`
}

func validateCleanup(p config.CleanupPolicy) error {
	for _, d := range []struct {
		name string
		item config.CleanupItem
	}{
		{"stats", p.Stats},
		{"logs", p.Logs},
		{"egress", p.Egress},
	} {
		if d.item.Interval <= 0 {
			return fmt.Errorf("cleanup.%s.interval must be positive", d.name)
		}
		if d.item.Days < 0 || d.item.Days > config.MaxRetentionDays {
			return fmt.Errorf("cleanup.%s.days must be between 0 and %d", d.name, config.MaxRetentionDays)
		}
	}
	return nil
}

func applyCleanupItem(dst *config.CleanupItem, name string, u cleanupItemUpdate) error {
	if u.Enable != nil {
		dst.Enable = *u.Enable
	}
	if u.Days != nil {
		dst.Days = *u.Days
	}
	if u.Interval != nil {
		d, err := time.ParseDuration(*u.Interval)
		if err != nil {
			return fmt.Errorf("invalid cleanup.%s.interval %q: %v", name, *u.Interval, err)
		}
		dst.Interval = d
	}
	return nil
}

func applyCleanupPolicy(src cleanupUpdate, policy config.CleanupPolicy) (config.CleanupPolicy, error) {
	next := policy
	if src.Item != "" {
		item, ok := next.CleanupItemByID(src.Item)
		if !ok {
			return policy, fmt.Errorf("unknown data item %q", src.Item)
		}
		if err := applyCleanupItem(&item, src.Item, cleanupItemUpdate{Enable: src.Enable, Interval: src.Interval, Days: src.Days}); err != nil {
			return policy, err
		}
		next, _ = next.WithCleanupItem(src.Item, item)
		return next, nil
	}

	// The flat legacy keys applied to every store at once.
	for _, raw := range []struct {
		name string
		days *int
	}{
		{"stats", src.StatsDays},
		{"logs", src.LogsDays},
		{"egress", src.EgressDays},
	} {
		item, _ := next.CleanupItemByID(raw.name)
		if err := applyCleanupItem(&item, raw.name, cleanupItemUpdate{Enable: src.Enable, Interval: src.Interval, Days: raw.days}); err != nil {
			return policy, err
		}
		next, _ = next.WithCleanupItem(raw.name, item)
	}

	for _, nested := range []struct {
		name string
		u    *cleanupItemUpdate
	}{
		{"stats", src.Stats},
		{"logs", src.Logs},
		{"egress", src.Egress},
	} {
		if nested.u == nil {
			continue
		}
		item, _ := next.CleanupItemByID(nested.name)
		if err := applyCleanupItem(&item, nested.name, *nested.u); err != nil {
			return policy, err
		}
		next, _ = next.WithCleanupItem(nested.name, item)
	}
	return next, nil
}

func persistSection(path, key string, value any) error {
	configDocMu.Lock()
	defer configDocMu.Unlock()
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
	next, err := applyCleanupPolicy(req, h.cleanupPolicy())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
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
		if err := h.State.SetRetention(next.Stats.RetentionDays()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "the schedule was saved, but the statistics could not be trimmed: " + err.Error(),
			})
			return
		}
	}
	h.info("data: cleanup schedule updated (stats=%t/%s/%dd logs=%t/%s/%dd egress=%t/%s/%dd)",
		next.Stats.Enable, next.Stats.Interval, next.Stats.Days,
		next.Logs.Enable, next.Logs.Interval, next.Logs.Days,
		next.Egress.Enable, next.Egress.Interval, next.Egress.Days)
	writeJSON(w, http.StatusOK, h.dataOverview())
}

// handleLogging turns writes to the daemon journal on or off.
//
// The setting is persisted in config.json because it describes what the
// operator wants the daemon to record, not a transient UI preference. Existing
// lines stay readable and clearable while writes are off.
func (h *Handler) handleLogging(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		methodNotAllowed(w, "logging")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body: " + err.Error()})
		return
	}
	if req.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "logging.enabled is required"})
		return
	}
	enabled := *req.Enabled
	if h.Config == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "configuration is not loaded"})
		return
	}
	if path := h.Config.Paths.ConfigFile; path != "" {
		if err := persistSection(path, "logging", enabled); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "the logging setting was not saved: " + err.Error(),
			})
			return
		}
	}
	h.Config.SetLogging(enabled)
	if h.Log != nil {
		if enabled {
			h.Log.SetEnabled(true)
			h.info("data: logging enabled")
		} else {
			h.info("data: logging disabled")
			h.Log.SetEnabled(false)
		}
	}
	writeJSON(w, http.StatusOK, h.dataOverview())
}

// cleanupShapeFromPolicy keeps the persisted key names identical to what the
// configuration loader reads back.
func cleanupShapeFromPolicy(p config.CleanupPolicy) map[string]any {
	item := func(i config.CleanupItem) map[string]any {
		return map[string]any{
			"enable":   i.Enable,
			"interval": i.Interval.String(),
			"days":     i.Days,
		}
	}
	return map[string]any{
		"stats":  item(p.Stats),
		"logs":   item(p.Logs),
		"egress": item(p.Egress),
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

// readAllLogs returns the newest matching entries across every existing log
// generation, oldest first. Each file is read with the same limit so a busy
// current file cannot hide entries in an older generation.
func readAllLogs(paths []string, level, search string, limit int) ([]state.LogEntry, bool, int64, error) {
	entries := make([]state.LogEntry, 0)
	truncated := false
	var scanned int64
	// paths is newest-first; read oldest-first so the concatenated slice stays
	// in chronological order.
	for i := len(paths) - 1; i >= 0; i-- {
		page, err := state.ReadLog(paths[i], level, search, limit)
		if err != nil {
			return nil, false, scanned, err
		}
		scanned += page.Scanned
		if page.Truncated {
			truncated = true
		}
		entries = append(entries, page.Entries...)
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
		truncated = true
	}
	return entries, truncated, scanned, nil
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
	allFiles := false
	if raw := strings.TrimSpace(q.Get("file")); raw != "" {
		if strings.EqualFold(raw, "all") {
			allFiles = true
			selected = -1
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n >= len(files) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown log file"})
				return
			}
			selected = n
		}
	}
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit must be zero or a positive integer"})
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

	var entries []state.LogEntry
	var truncated bool
	var scanned int64
	var err error
	if allFiles {
		entries, truncated, scanned, err = readAllLogs(paths, level, search, limit)
	} else {
		page, readErr := state.ReadLog(paths[selected], level, search, limit)
		err = readErr
		entries, truncated, scanned = page.Entries, page.Truncated, page.Scanned
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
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
		"truncated": truncated,
		"scanned":   scanned,
	})
}
