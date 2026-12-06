package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestHTTPProbeFallsBackWhenProfileHasNoProbeSurface: an upgraded daemon can
// start before its list is rebuilt. A 404 for the probe group means "old
// profile", not "dead node", so the controller delay endpoint must answer.
func TestHTTPProbeFallsBackWhenProfileHasNoProbeSurface(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/proxies/probe" && r.Method == http.MethodPut:
			http.Error(w, `{"message":"Resource not found"}`, http.StatusNotFound)
		case r.URL.Path == "/proxies/node/delay":
			_, _ = w.Write([]byte(`{"delay":42}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	defer controller.Close()

	rot, err := NewRotator(RotatorConfig{Controller: controller.URL, Group: "egress", ProbeURL: DefaultURL, ProbeCount: 1})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := Ping{Mode: PingHTTPGet, URL: DefaultURL, Timeout: time.Second, Proxy: "http://127.0.0.1:1", Group: "probe"}
	delay, err := rot.measure(context.Background(), "node", p)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if delay != 42 {
		t.Fatalf("delay = %d, want 42 from the fallback", delay)
	}
}
