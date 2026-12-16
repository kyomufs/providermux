package egress

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeController is a proxy controller with a node list, one current choice and
// a set of dead nodes.
type fakeController struct {
	mu      sync.Mutex
	nodes   []string
	now     string
	dead    map[string]bool
	delays  map[string]int
	secret  string
	probes  []string
	chosen  []string
	queries []url.Values
}

func (c *fakeController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.secret != "" && r.Header.Get("authorization") != "Bearer "+c.secret {
		http.Error(w, "no secret", http.StatusUnauthorized)
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/proxies/")
	switch {
	case rest == "egress" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"all": c.nodes, "now": c.now})
	case rest == "egress" && r.Method == http.MethodPut:
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.chosen = append(c.chosen, body.Name)
		c.now = body.Name
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(rest, "/delay"):
		name := strings.TrimSuffix(rest, "/delay")
		c.probes = append(c.probes, name)
		c.queries = append(c.queries, r.URL.Query())
		if c.dead[name] {
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = io.WriteString(w, `{"message":"Timeout"}`)
			return
		}
		delay := 42
		if c.delays != nil {
			if d, ok := c.delays[name]; ok {
				delay = d
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]int{"delay": delay})
	default:
		http.NotFound(w, r)
	}
}

func newRotator(t *testing.T, c *fakeController, probeCount int) (*Rotator, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	rot, err := NewRotator(RotatorConfig{
		Controller: srv.URL,
		Group:      "egress",
		Secret:     c.secret,
		ProbeURL:   "https://1.1.1.1/cdn-cgi/trace",
		ProbeCount: probeCount,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	return rot, srv
}

// TestRotateSkipsDeadNodesAndWalksForward — the dead node is passed over, and the
// walk continues from the current choice rather than from the head of the list.
//
// Starting from the head would rotate between the same two nodes forever, and the
// second one is the address that just refused.
func TestRotateSkipsDeadNodesAndWalksForward(t *testing.T) {
	c := &fakeController{nodes: []string{"a", "b", "c"}, now: "a", dead: map[string]bool{"b": true}}
	rot, _ := newRotator(t, c, 6)

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if got != "c" {
		t.Fatalf("rotated to %q, want %q", got, "c")
	}
	if len(c.chosen) != 1 || c.chosen[0] != "c" {
		t.Fatalf("chosen = %v, want [c]", c.chosen)
	}
	if len(c.probes) != 2 {
		t.Fatalf("probes = %v, want the dead one and the live one", c.probes)
	}
}

// TestRotateEscapesNodeNames — node names are recorded as they are displayed,
// spaces and punctuation included, and one name must remain one path segment.
func TestRotateEscapesNodeNames(t *testing.T) {
	c := &fakeController{nodes: []string{"Нидерланды ALT #1", "x"}, now: "x"}
	rot, _ := newRotator(t, c, 6)

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if got != "Нидерланды ALT #1" {
		t.Fatalf("rotated to %q", got)
	}
	if len(c.probes) != 1 || c.probes[0] != "Нидерланды ALT #1" {
		t.Fatalf("the controller saw probes %q, want the name as one segment", c.probes)
	}
	if q := c.queries[0].Get("url"); q != "https://1.1.1.1/cdn-cgi/trace" {
		t.Fatalf("probe url = %q", q)
	}
	if q := c.queries[0].Get("timeout"); q != "4000" {
		t.Fatalf("probe timeout = %q", q)
	}
}

// TestRotateRefusesWithoutALiveNode — an exit that cannot carry traffic must not
// be selected: the group keeps the spent address the caller already had, and the
// refusal names the search that failed.
func TestRotateRefusesWithoutALiveNode(t *testing.T) {
	c := &fakeController{
		nodes: []string{"a", "b"},
		now:   "a",
		dead:  map[string]bool{"a": true, "b": true},
	}
	rot, _ := newRotator(t, c, 6)

	if _, err := rot.Rotate(context.Background()); err == nil {
		t.Fatal("a rotation to nothing was reported as success")
	} else if !strings.Contains(err.Error(), "no live node") {
		t.Fatalf("the error does not describe the search: %v", err)
	}
	if len(c.chosen) != 0 {
		t.Fatalf("a node was selected anyway: %v", c.chosen)
	}
}

// TestRotateRespectsTheProbeCount — the budget is a budget: a rotation inside a
// client request may not probe the whole list.
func TestRotateRespectsTheProbeCount(t *testing.T) {
	c := &fakeController{
		nodes: []string{"a", "b", "c"},
		now:   "a",
		dead:  map[string]bool{"a": true, "b": true, "c": true},
	}
	rot, _ := newRotator(t, c, 1)

	if _, err := rot.Rotate(context.Background()); err == nil {
		t.Fatal("the probe budget was exceeded")
	}
	if len(c.probes) != 2 {
		t.Fatalf("probes = %d, want two batches of 1", len(c.probes))
	}
}

// TestRotateSendsTheSecret — a controller with a shared secret refuses the rest.
func TestRotateSendsTheSecret(t *testing.T) {
	c := &fakeController{nodes: []string{"a", "b"}, now: "a", secret: "s3cret"}
	rot, srv := newRotator(t, c, 6)

	unauthenticated, err := NewRotator(RotatorConfig{
		Controller: srv.URL, Group: "egress", ProbeCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unauthenticated.Rotate(context.Background()); err == nil {
		t.Fatal("an unauthenticated rotation succeeded")
	}

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate with the secret: %v", err)
	}
	if got != "b" {
		t.Fatalf("rotated to %q, want b", got)
	}
}

// TestBurnIfCurrentDoesNotBurnANodeAnotherRequestSelected — a verdict names the
// node the request travelled through, and a concurrent rotation can move the
// group before the verdict is written.
func TestBurnIfCurrentDoesNotBurnANodeAnotherRequestSelected(t *testing.T) {
	c := &fakeController{nodes: []string{"a", "b"}, now: "b"}
	rot, _ := newRotator(t, c, 1)

	if _, err := rot.BurnIfCurrent(context.Background(), "a", "quota"); err != nil {
		t.Fatalf("BurnIfCurrent: %v", err)
	}
	if rec, ok := rot.ledger.Get("b"); ok && rec.State == NodeBurned {
		t.Fatal("burned the node another request selected")
	}
	if _, err := rot.BurnIfCurrent(context.Background(), "b", "quota"); err != nil {
		t.Fatalf("BurnIfCurrent: %v", err)
	}
	if rec, ok := rot.ledger.Get("b"); !ok || rec.State != NodeBurned {
		t.Fatalf("the matching node was not burned: %+v", rec)
	}
}

// TestRotateNeedsSomethingToRotateTo — a single-node group cannot rotate, and
// saying so is more useful than probing the node it already uses.
func TestRotateNeedsSomethingToRotateTo(t *testing.T) {
	c := &fakeController{nodes: []string{"only"}, now: "only"}
	rot, _ := newRotator(t, c, 6)

	if _, err := rot.Rotate(context.Background()); err == nil {
		t.Fatal("a rotation with one node was reported as success")
	}
}

// TestSettleReturnsToTheFirstMember — the default exit is the profile's first
// member, and returning to it is one PUT that is skipped when it is already
// chosen.
func TestSettleReturnsToTheFirstMember(t *testing.T) {
	ctrl := &fakeController{
		nodes: []string{"DIRECT", "🇳🇱 Нидерланды TURBO #4"},
		now:   "🇳🇱 Нидерланды TURBO #4",
	}
	rot, _ := newRotator(t, ctrl, 3)

	if err := rot.Settle(context.Background()); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(ctrl.chosen) != 1 || ctrl.chosen[0] != "DIRECT" {
		t.Fatalf("chosen = %v, want exactly [DIRECT]", ctrl.chosen)
	}
	if len(ctrl.probes) != 0 {
		t.Fatalf("Settle probed %v: returning home needs no liveness probe", ctrl.probes)
	}

	// Already home: nothing to write.
	if err := rot.Settle(context.Background()); err != nil {
		t.Fatalf("Settle home: %v", err)
	}
	if len(ctrl.chosen) != 1 {
		t.Fatalf("chosen = %v, want the second call to be a no-op", ctrl.chosen)
	}
}

// TestTerminalVerdictsSurviveALaterProbe — a ping is evidence, not a pardon.
// A node that spent its quota stays spent, and a node that failed stays failed,
// even when a later probe succeeds: otherwise every check-all resurrects the
// pool and the next request is sent into the same refusal.
func TestTerminalVerdictsSurviveALaterProbe(t *testing.T) {
	ledger := &Ledger{nodes: map[string]NodeRecord{}}
	if err := ledger.Mark("burned", NodeBurned, "quota", 0, "free limit"); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Mark("burned", NodeOK, "http", 12, ""); err != nil {
		t.Fatal(err)
	}
	if rec, _ := ledger.Get("burned"); rec.State != NodeBurned {
		t.Fatalf("state = %q, want burned", rec.State)
	}
	if err := ledger.Mark("dead", NodeFailed, "tcp", 0, "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Mark("dead", NodeOK, "tcp", 8, ""); err != nil {
		t.Fatal(err)
	}
	if rec, _ := ledger.Get("dead"); rec.State != NodeFailed {
		t.Fatalf("state = %q, want failed", rec.State)
	}
	if err := ledger.Reset(nil); err != nil {
		t.Fatal(err)
	}
	if n := len(ledger.Snapshot()); n != 0 {
		t.Fatalf("after reset: %d records, want 0", n)
	}
}

// TestRotationPrefersTheFastestLiveNode — the list is a set of candidates, not
// a priority order. A slow node above a fast one must not win.
func TestRotationPrefersTheFastestLiveNode(t *testing.T) {
	c := &fakeController{
		nodes:  []string{"slow", "fast", "medium"},
		now:    "slow",
		delays: map[string]int{"slow": 300, "fast": 40, "medium": 120},
	}
	rot, _ := newRotator(t, c, 3)

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if got != "fast" {
		t.Fatalf("rotated to %q, want fast", got)
	}
}

// TestBurnCurrentBurnsTheFastestNode — DIRECT is the first member, but a real
// node in that position is still a node and must be burnable. Treating every
// first member as DIRECT left the fastest exit permanently unburnable.
func TestBurnCurrentBurnsTheFastestNode(t *testing.T) {
	c := &fakeController{nodes: []string{"DIRECT", "fast", "slow"}, now: "fast"}
	rot, _ := newRotator(t, c, 3)

	name, err := rot.BurnCurrent(context.Background(), "quota")
	if err != nil {
		t.Fatalf("BurnCurrent: %v", err)
	}
	if name != "fast" {
		t.Fatalf("burned %q, want fast", name)
	}
	if !rot.ledger.Burned("fast") {
		t.Fatal("fast is not burned")
	}
}

// TestAFailedRotationProbeDoesNotCondemnTheNode — a rotation probe is a
// transient observation. Persisting it as a failed verdict shrinks the pool
// under load until "no live node" is reported while the nodes still answer a
// manual ping.
func TestAFailedRotationProbeDoesNotCondemnTheNode(t *testing.T) {
	c := &fakeController{
		nodes: []string{"a", "b", "c"},
		now:   "a",
		dead:  map[string]bool{"a": true, "b": true, "c": true},
	}
	rot, _ := newRotator(t, c, 6)

	if _, err := rot.Rotate(context.Background()); err == nil {
		t.Fatal("a rotation to nothing was reported as success")
	}
	for _, name := range []string{"b", "c"} {
		if rec, ok := rot.ledger.Get(name); ok && rec.State == NodeFailed {
			t.Fatalf("node %q was condemned by a rotation probe: %+v", name, rec)
		}
	}

	// The node must stay eligible for the next walk.
	c.dead = map[string]bool{"a": true, "b": false, "c": true}
	if got, err := rot.Rotate(context.Background()); err != nil || got != "b" {
		t.Fatalf("the next rotation did not retry %q: got %q, %v", "b", got, err)
	}
}

// TestRotationContinuesPastTheFirstBatch — the first probeCount candidates may
// all be spent; the next batch must still be tried instead of reporting that
// the whole group is dead.
func TestRotationContinuesPastTheFirstBatch(t *testing.T) {
	nodes := []string{"a", "b", "c", "d", "e", "f", "g"}
	dead := map[string]bool{}
	for _, name := range nodes[:6] {
		dead[name] = true
	}
	c := &fakeController{nodes: nodes, now: "a", dead: dead}
	rot, _ := newRotator(t, c, 6)

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("rotation stopped at the first batch: %v", err)
	}
	if got != "g" {
		t.Fatalf("rotated to %q, want g", got)
	}
}

// TestRotateReprobesFailedButNeverBurnedNode — burned is terminal and is never
// probed again; a failed node is re-checked through the live probe before it
// can be chosen. A node that fails that probe is passed over, which is how the
// rotation escapes a transport that rejects the provider's TLS path.
func TestRotateReprobesFailedButNeverBurnedNode(t *testing.T) {
	c := &fakeController{
		nodes: []string{"DIRECT", "failed", "burned", "live"},
		now:   "DIRECT",
		dead:  map[string]bool{"failed": true},
	}
	rot, _ := newRotator(t, c, 6)
	if err := rot.ledger.Mark("failed", NodeFailed, "transport", 0, "tls record"); err != nil {
		t.Fatal(err)
	}
	if err := rot.ledger.Burn("burned", "provider quota exhausted"); err != nil {
		t.Fatal(err)
	}

	got, err := rot.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if got != "live" {
		t.Fatalf("rotated to %q, want live", got)
	}
	if len(c.probes) != 2 || c.probes[0] != "failed" || c.probes[1] != "live" {
		t.Fatalf("probes = %v, want [failed live]", c.probes)
	}
}

// TestPrimeKeepsHealthyFirstMember — the current node is kept when it is still
// a healthy real node, even when it is the controller's first member. The old
// guard rotated away from such a node on every restart.
func TestPrimeKeepsHealthyFirstMember(t *testing.T) {
	c := &fakeController{nodes: []string{"fast", "slow"}, now: "fast"}
	rot, _ := newRotator(t, c, 6)

	got, err := rot.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}
	if got != "fast" {
		t.Fatalf("Prime chose %q, want the healthy current node fast", got)
	}
	if len(c.chosen) != 0 {
		t.Fatalf("Prime moved the selector: %v", c.chosen)
	}
}

// TestPrimeMovesOffFailedCurrentNode — a failed current node is re-probed, but
// when that probe fails Prime must move to the next live exit.
func TestPrimeMovesOffFailedCurrentNode(t *testing.T) {
	c := &fakeController{
		nodes: []string{"DIRECT", "failed", "live"},
		now:   "failed",
		dead:  map[string]bool{"failed": true},
	}
	rot, _ := newRotator(t, c, 6)
	if err := rot.ledger.Mark("failed", NodeFailed, "transport", 0, "tls record"); err != nil {
		t.Fatal(err)
	}

	got, err := rot.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}
	if got != "live" {
		t.Fatalf("Prime chose %q, want live", got)
	}
	if len(c.probes) != 2 || c.probes[0] != "failed" || c.probes[1] != "live" {
		t.Fatalf("probes = %v, want [failed live]", c.probes)
	}
}
