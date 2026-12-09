package antigravity

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestZZLCAProbe(t *testing.T) {
	key := os.Getenv("PMUX_PROBE_KEY")
	if key == "" {
		t.Skip("PMUX_PROBE_KEY unset")
	}
	p, err := New(Config{Project: os.Getenv("PMUX_PROBE_PROJECT"), Log: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	access := p.tokens.access(key)
	if access == "" {
		t.Fatal("no access token")
	}
	for _, base := range []string{"https://daily-cloudcode-pa.googleapis.com", "https://cloudcode-pa.googleapis.com"} {
		body := []byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/v1internal:loadCodeAssist", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		setAntigravityHeaders(req, access, os.Getenv("PMUX_PROBE_UA"))
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Logf("BASE=%s ERR=%v", base, err)
			continue
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Logf("BASE=%s STATUS=%d BODY=%s", base, resp.StatusCode, string(out))
	}
}
