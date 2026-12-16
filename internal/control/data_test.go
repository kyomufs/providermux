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

	body := `{"enable":true,"interval":"2h","stats_days":7,"logs_days":3,"egress_days":14}`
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
	if overview.Cleanup != (CleanupView{Enable: true, Interval: "2h0m0s", StatsDays: 7, LogsDays: 3, EgressDays: 14}) {
		t.Fatalf("cleanup = %+v", overview.Cleanup)
	}
	if h.Config.Snapshot().Cleanup.Interval.String() != "2h0m0s" || h.State.Retention() != 7 {
		t.Fatalf("live cleanup = %+v retention=%d", h.Config.Snapshot().Cleanup, h.State.Retention())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"stats_days": 7`) || !strings.Contains(string(raw), `"2h0m0s"`) {
		t.Fatalf("persisted config = %s", raw)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, Prefix+"data/cleanup", strings.NewReader(`{"interval":"not-a-duration"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad interval = %d, want 400", rec.Code)
	}
	if h.Config.Snapshot().Cleanup.Interval.String() != "2h0m0s" {
		t.Fatal("a rejected schedule changed the live config")
	}

	rec = get(t, mux, Prefix+"logs?level=INFO&q=hello&limit=5", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"entries"`) || !strings.Contains(rec.Body.String(), `"hello`) {
		t.Fatalf("logs body = %s", rec.Body.String())
	}
}
