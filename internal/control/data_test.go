package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"providermux/internal/state"
)

func TestDataOverviewAndClearing(t *testing.T) {
	h, mux := newTestControl(t)
	logPath := filepath.Join(t.TempDir(), "app.log")
	logger, err := state.OpenLogger(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	h.Log = logger
	logger.Info("hello %s", "world")

	h.State.RecordSuccess(state.Outcome{Model: "m1", Address: "1.2.3.4"})

	rec := get(t, mux, Prefix+"data", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("data = %d: %s", rec.Code, rec.Body.String())
	}
	var overview DataOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if len(overview.Items) != 2 {
		t.Fatalf("items = %+v, want stats and logs", overview.Items)
	}
	if overview.Items[0].Records == 0 || overview.Items[1].Bytes == 0 {
		t.Fatalf("items = %+v, want non-empty stats and logs", overview.Items)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, Prefix+"data/clear", strings.NewReader(`{"item":"logs"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear logs = %d: %s", rec.Code, rec.Body.String())
	}
	page, err := state.ReadLog(logPath, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Message != "data: log cleared" {
		t.Fatalf("log after clear = %+v, want only the audit line", page.Entries)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, Prefix+"data/clear", strings.NewReader(`{"item":"nope"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown item = %d, want 400", rec.Code)
	}
}

func TestCleanupScheduleIsStoredAndTrimmed(t *testing.T) {
	h, mux := newTestControl(t)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.Config.Paths.ConfigFile = cfgPath
	h.State.RecordSuccess(state.Outcome{Model: "m1"})
	logger, err := state.OpenLogger(filepath.Join(t.TempDir(), "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	h.Log = logger
	logger.Info("hello world")

	body := `{"stats":{"enable":true,"interval":"2h","days":7},"logs":{"enable":true,"interval":"1h","days":3},"egress":{"enable":false,"interval":"3h","days":14}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, Prefix+"data/cleanup", strings.NewReader(body))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	var overview DataOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	want := CleanupView{
		Stats:  CleanupItemView{Enable: true, Interval: "2h0m0s", Days: 7},
		Logs:   CleanupItemView{Enable: true, Interval: "1h0m0s", Days: 3},
		Egress: CleanupItemView{Enable: false, Interval: "3h0m0s", Days: 14},
	}
	if overview.Cleanup != want {
		t.Fatalf("cleanup = %+v", overview.Cleanup)
	}
	if h.Config.Snapshot().Cleanup.Stats.Interval.String() != "2h0m0s" || h.Config.Snapshot().Cleanup.Logs.Interval.String() != "1h0m0s" || h.State.Retention() != 7 {
		t.Fatalf("live cleanup = %+v retention=%d", h.Config.Snapshot().Cleanup, h.State.Retention())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"days": 7`) || !strings.Contains(string(raw), `"stats"`) || !strings.Contains(string(raw), `"2h0m0s"`) {
		t.Fatalf("persisted config = %s", raw)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"data/cleanup", strings.NewReader(`{"item":"stats","interval":"not-a-duration"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad interval = %d, want 400", rec.Code)
	}
	if h.Config.Snapshot().Cleanup.Stats.Interval.String() != "2h0m0s" {
		t.Fatal("a rejected schedule changed the live config")
	}

	// One item changes without touching its neighbours.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"data/cleanup", strings.NewReader(`{"item":"logs","days":9}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("per-item cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	snap := h.Config.Snapshot().Cleanup
	if snap.Logs.Days != 9 || snap.Stats.Days != 7 || snap.Egress.Days != 14 || !snap.Logs.Enable {
		t.Fatalf("per-item change leaked into neighbours: %+v", snap)
	}

	// Disabling stats retention stops write-time trimming instead of silently
	// keeping the old window.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"data/cleanup", strings.NewReader(`{"item":"stats","enable":false}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable stats cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	if h.State.Retention() != 0 || h.Config.Snapshot().Cleanup.Stats.RetentionDays() != 0 {
		t.Fatalf("disabled stats cleanup still trims: retention=%d", h.State.Retention())
	}

	rec = get(t, mux, Prefix+"logs?level=INFO&q=hello&limit=5", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"entries"`) || !strings.Contains(rec.Body.String(), `"hello`) {
		t.Fatalf("logs body = %s", rec.Body.String())
	}

	rec = get(t, mux, Prefix+"logs?limit=0", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("all-lines logs = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"limit": 0`) {
		t.Fatalf("all-lines response did not echo the zero limit: %s", rec.Body.String())
	}
}

func TestLoggingTogglePersistsAndStopsWrites(t *testing.T) {
	h, mux := newTestControl(t)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.Config.Paths.ConfigFile = cfgPath
	logPath := filepath.Join(t.TempDir(), "app.log")
	logger, err := state.OpenLogger(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	h.Log = logger

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, Prefix+"logging", strings.NewReader(`{"enabled":false}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable logging = %d: %s", rec.Code, rec.Body.String())
	}
	var overview DataOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if overview.Logging {
		t.Fatalf("overview logging = true after disabling: %+v", overview)
	}
	if h.Config.Snapshot().Logging || logger.Enabled() {
		t.Fatalf("live state logging=%v logger=%v, want both false", h.Config.Snapshot().Logging, logger.Enabled())
	}
	logger.Info("must not be written")
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "must not be written") {
		t.Fatalf("disabled logger wrote a line: %q", raw)
	}
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfgRaw), `"logging": false`) {
		t.Fatalf("persisted config = %s, want logging false", cfgRaw)
	}

	rec = get(t, mux, Prefix+"data", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"logging": false`) {
		t.Fatalf("data overview after disable = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"logging", strings.NewReader(`{"enabled":true}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable logging = %d: %s", rec.Code, rec.Body.String())
	}
	if !h.Config.Snapshot().Logging || !logger.Enabled() {
		t.Fatal("enabling logging did not restore live writes")
	}
	logger.Info("written again")
	raw, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "written again") {
		t.Fatalf("enabled logger did not write: %q", raw)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"logging", strings.NewReader(`{}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing enabled = %d, want 400", rec.Code)
	}
	rec = get(t, mux, Prefix+"logging", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logging = %d, want 405", rec.Code)
	}
}
