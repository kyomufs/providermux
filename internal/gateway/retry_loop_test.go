package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"providermux/internal/provider"
)

// quotaBody is the refusal the free lane answers with when the address's
// allowance is spent. It carries no Retry-After and no reset time: the answer is
// another address, not a wait.
const quotaBody = `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`

// quotaProvider is a stand-in that classifies 429 the way the opencode provider
// does — as a spent allowance rather than a rejected key.
func quotaProvider(t *testing.T, upstream *httptest.Server) *stubProvider {
	t.Helper()
	return &stubProvider{
		id:     "test",
		models: []provider.Model{{ID: "model", Context: 1000, MaxOutput: 100, Free: true}},
		build: func(provider.Request) (provider.Prepared, error) {
			return provider.Prepared{
				URL:     upstream.URL + "/chat/completions",
				Headers: http.Header{"content-type": []string{"application/json"}},
				Body:    []byte(`{"model":"model"}`),
			}, nil
		},
		classif: func(resp *http.Response, body []byte) provider.Failure {
			f := provider.Failure{Status: resp.StatusCode, Body: body, Headers: resp.Header}
			if resp.StatusCode == http.StatusTooManyRequests {
				f.QuotaRejected = true
			}
			if resp.StatusCode == http.StatusUnauthorized {
				f.KeyRejected = true
			}
			return f
		},
	}
}

// streamHandler answers with a complete one-event stream.
func streamHandler(w http.ResponseWriter) {
	w.Header().Set("content-type", "text/event-stream")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

const chatRequest = `{"model":"test/model","messages":[{"role":"user","content":"hello"}],"stream":true}`

// switchingAddress is an address that changes when the exit does.
//
// The gateway reads the address twice per rotation: once to label the refusal and
// once to decide whether the new exit is really another one. A constant would
// model a proxy whose nodes all share an address — which is a case of its own.
type switchingAddress struct {
	mu   sync.Mutex
	addr string
}

func (s *switchingAddress) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Refresh is what a real resolver does: re-read the address after the exit moved.
// Here the move is made by the Rotate stub, so there is nothing to do.
func (s *switchingAddress) Refresh(context.Context) {}

func (s *switchingAddress) set(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addr = addr
}

// TestATransportFailureIsRepeatedFromTheSameExit — a connection that dies before
// the provider answers is the one failure a repeat answers unconditionally:
// nothing was spent, and nothing reached the client.
func TestATransportFailureIsRepeatedFromTheSameExit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the test server cannot hijack")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, _, _ := newTestHandler(t, upstream)
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
	if !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("the client did not get the answer: %q", rec.Body.String())
	}
}

// TestATransportFailureMovesToAnotherExit — a dead path is repeated through
// another node when rotation is configured, not from the same dead node.
func TestATransportFailureMovesToAnotherExit(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the test server cannot hijack")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, _, _ := newTestHandler(t, upstream)
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		addr.set("198.51.100.9")
		return "next", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
	if got := addr.Address(); got != "198.51.100.9" {
		t.Fatalf("address = %q, want the rotated node", got)
	}
}

// TestAQuotaRefusalIsRepeatedFromAnotherExit — the refusal that motivated the
// policy: the allowance is spent per address, so the gateway leaves by another
// one and repeats the same request.
func TestAQuotaRefusalIsRepeatedFromAnotherExit(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	resetStub := quotaProvider(t, upstream)
	p.classif = resetStub.classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		addr.set("198.51.100.9")
		return "some-other-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}

// TestAQuotaRefusalWithoutRotationReachesTheClient — a deployment that cannot
// change its exit must not repeat the request: the counter does not move, and a
// repeat only spends traffic. The client sees the refusal exactly as issued.
func TestAQuotaRefusalWithoutRotationReachesTheClient(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}
	h.Addresses = fixedAddress("203.0.113.7")

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1: the refusal was repeated without a rotation", got)
	}
	if rec.Body.String() != quotaBody {
		t.Fatalf("the refusal was repackaged: %q", rec.Body.String())
	}
}

// TestOneAttemptIsTheDefault — without an explicit policy one client request is
// one provider request.
func TestOneAttemptIsTheDefault(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hijacker, _ := w.(http.Hijacker)
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()

	h, _, _ := newTestHandler(t, upstream)

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

// TestTheQuotaRepeatWaitsForTheExit — a new exit is not the whole answer.
//
// Measured: one address refused a dozen requests in two minutes and answered
// the same address again a minute later, so the free lane also counts a burst.
// The repeat therefore waits before it leaves, and the wait is the client's: it
// ends the moment the client does, without spending a second provider request.
func TestTheQuotaRepeatWaitsForTheExit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: 30 * time.Second}
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		addr.set("198.51.100.9")
		return "some-other-node", nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatRequest))
	h.handleChat(httptest.NewRecorder(), req.WithContext(ctx))

	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1: the repeat did not wait for the exit", got)
	}
}

// TestAQuotaOnTheLastAttemptIsPassedThrough — the budget is spent on the last
// attempt, and then the refusal the client gets is the provider's own, unchanged.
func TestAQuotaOnTheLastAttemptIsPassedThrough(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		addr.set("198.51.100.9")
		return "node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1: the last attempt must not rotate", got)
	}
	if rec.Body.String() != quotaBody {
		t.Fatalf("the refusal was repackaged: %q", rec.Body.String())
	}
}

// unobservedAddress is a resolver that can never confirm the new exit.
type unobservedAddress string

func (u unobservedAddress) Address() string { return string(u) }
func (u unobservedAddress) Fresh(context.Context) (string, error) {
	return "", errors.New("echo is down")
}

// TestAnUnobservedExitIsRepeatedNotWalked — a failed observation is not a
// shared address.
//
// The old code read the cached address after a failed refresh and concluded the
// node had not moved, then spent the whole rotation budget burning nodes. An
// unknown answer must end the walk: the node did change, and repeating the
// request is the honest next step.
func TestAnUnobservedExitIsRepeatedNotWalked(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}
	h.Addresses = unobservedAddress("203.0.113.7")
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "another-name", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1: an unobserved exit is repeated, not walked", got)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
}

// TestAKeyRefusalIsNotRepeated — a rejected key is answered by another key, not
// by another address, and no policy in this file does that. Repeating it here
// would spend the whole pool on one bad credential.
func TestAKeyRefusalIsNotRepeated(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"AuthenticationError","message":"bad key"}}`)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}
	h.Addresses = fixedAddress("203.0.113.7")
	h.Rotate = func(context.Context) (string, error) {
		t.Error("a key refusal must not rotate the exit")
		return "", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

// TestANodeSharingTheSpentAddressIsNotAnAnswer — MEASURED, not imagined.
//
// Three consecutive nodes of one subscription were found to exit from
// 72.56.82.193 (2026-11-19). Selecting a node therefore proves nothing about the
// address, and a repeat from the same address with a new node name is a repeat
// that cannot succeed: the gateway asks for another node while the exit has not
// moved, and once the budget is spent the refusal reaches the client unchanged.
func TestANodeSharingTheSpentAddressIsNotAnAnswer(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}
	h.Addresses = fixedAddress("72.56.82.193")
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "another-name", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rotations.Load(); got != rotationTries {
		t.Fatalf("rotations = %d, want the bounded %d", got, rotationTries)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1: the same address was not asked again", got)
	}
	if rec.Body.String() != quotaBody {
		t.Fatalf("the refusal was repackaged: %q", rec.Body.String())
	}
}

// TestARotationWalksPastNodesThatShareTheSpentAddress — the pool is not a set of
// addresses. Three nodes behind one NAT answer from one address, and a fourth
// node that does move is the first useful answer. The walk must reach it instead
// of spending its bounded tries on the cluster and returning the refusal.
func TestARotationWalksPastNodesThatShareTheSpentAddress(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}

	const spent = "79.127.185.8"
	addr := &switchingAddress{addr: spent}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		n := rotations.Add(1)
		if n == 4 {
			addr.set("138.199.2.138")
		}
		return fmt.Sprintf("node-%d", n), nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2: the request must repeat from the moved address", got)
	}
	if got := rotations.Load(); got != 4 {
		t.Fatalf("rotations = %d, want 4: three shared addresses and the one that moved", got)
	}
}

// TestTheExitStaysOnTheNodeThatAnswered — a successful answer does not move a
// working exit. Returning to DIRECT after every success would send the next
// request from the host's own address, which is the opposite of what a proxy
// deployment asks for.
func TestTheExitStaysOnTheNodeThatAnswered(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		addr.set("198.51.100.9")
		return "some-other-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := addr.Address(); got != "198.51.100.9" {
		t.Fatalf("the exit moved back to %q after a successful answer", got)
	}
}

// TestAProviderOutsideTheRotatedTransportKeepsTheRefusal — a deployment may send
// one provider through the tunnel and another through the host's own routing. The
// selector stands behind one of them, so a refusal from the other one cannot be
// answered by moving it: the refusal goes to the client as issued, and no
// rotation is spent on a request that would leave from the same address again.
func TestAProviderOutsideTheRotatedTransportKeepsTheRefusal(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}
	h.Addresses = fixedAddress("203.0.113.7")
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "some-other-node", nil
	}
	h.RotateFor = func(provider.ID) bool { return false }

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1: the refusal was repeated for a provider the rotation does not move", got)
	}
	if got := rotations.Load(); got != 0 {
		t.Fatalf("rotations = %d, want 0", got)
	}
	if rec.Body.String() != quotaBody {
		t.Fatalf("the refusal was repackaged: %q", rec.Body.String())
	}
}

// TestTheAddressFollowsTheProviderPath — the address that decides whether a
// rotation worked is the address the provider's own traffic leaves from. A
// resolver built on the deployment's transport describes a different path, and
// comparing the two would either miss a real move or invent one.
func TestTheAddressFollowsTheProviderPath(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 2, Delay: time.Millisecond}

	// The deployment's own path never moves; the provider's path does.
	h.Addresses = fixedAddress("203.0.113.7")
	providerPath := &switchingAddress{addr: "203.0.113.7"}
	h.AddressesFor = func(provider.ID) AddressResolver { return providerPath }
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		providerPath.set("198.51.100.9")
		return "some-other-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2: the moved provider path was not seen", got)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}

// TestProxyModeHopsOnQuotaWithoutRetryAttempts — the operator's proxy mode owns
// the hop budget. retry.attempts is one, the client never repeats a free-lane
// refusal, and the request still reaches the second server instead of dying in
// the chat with "Free usage limit reached".
func TestProxyModeHopsOnQuotaWithoutRetryAttempts(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)
			return
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 1, Delay: time.Millisecond}
	h.Proxy = func() bool { return true }
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		addr.set("198.51.100.9")
		return "next-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}

// TestDirectModeKeepsTheQuotaRefusal — direct means the operator chose this
// server. The refusal is passed through verbatim and nothing is rotated.
func TestDirectModeKeepsTheQuotaRefusal(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 5, Delay: time.Millisecond}
	h.Proxy = func() bool { return false }
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "next-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	if got := rotations.Load(); got != 0 {
		t.Fatalf("rotations = %d, want 0", got)
	}
}

// TestProxyModeHopsOffADeadServer — a dead transport is a verdict on the path,
// so proxy mode marks the node failed and moves on even when retry.attempts is
// one. The client must not receive the broken connection while a live node
// remains.
func TestProxyModeHopsOffADeadServer(t *testing.T) {
	var hits, rotations, failures atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 1, Delay: time.Millisecond}
	h.Proxy = func() bool { return true }
	h.Addresses = &switchingAddress{addr: "203.0.113.7"}
	h.Fail = func(context.Context, string) error { failures.Add(1); return nil }
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "next-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := failures.Load(); got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}

// TestDirectModeDoesNotHopOffADeadServer — direct mode keeps the chosen exit
// and reports the transport failure; a retry, if configured, stays on the same
// server.
func TestDirectModeDoesNotHopOffADeadServer(t *testing.T) {
	var rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 3, Delay: time.Millisecond}
	h.Proxy = func() bool { return false }
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "next-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if got := rotations.Load(); got != 0 {
		t.Fatalf("rotations = %d, want 0", got)
	}
}

// TestTheQuotaWalkIsBoundedInTime — a pool whose allowance is spent answers 429
// from every node. The client must receive that refusal after a bounded walk,
// not after the gateway has visited all 142 exits.
func TestTheQuotaWalkIsBoundedInTime(t *testing.T) {
	var hits, rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 1, Delay: time.Millisecond}
	h.Proxy = func() bool { return true }
	h.QuotaWalk = 25 * time.Millisecond
	addr := &switchingAddress{addr: "203.0.113.7"}
	h.Addresses = addr
	h.Rotate = func(context.Context) (string, error) {
		n := rotations.Add(1)
		addr.set(fmt.Sprintf("198.51.100.%d", n))
		return fmt.Sprintf("node-%d", n), nil
	}

	start := time.Now()
	rec := postChat(t, h, chatRequest)
	elapsed := time.Since(start)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != quotaBody {
		t.Fatalf("the refusal was repackaged: %q", rec.Body.String())
	}
	if got := hits.Load(); got < 2 {
		t.Fatalf("upstream hits = %d, want at least 2", got)
	}
	if elapsed > time.Second {
		t.Fatalf("the walk took %s, want a bounded refusal", elapsed)
	}
}

// TestProxyModeTransportVerdictNamesTheRequestNode — a transport verdict must
// name the node the failed request travelled through, not whichever node the
// selector points at after a concurrent rotation.
func TestProxyModeTransportVerdictNamesTheRequestNode(t *testing.T) {
	var hits, failures, blind atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		streamHandler(w)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 1, Delay: time.Millisecond}
	h.Proxy = func() bool { return true }
	h.Addresses = &switchingAddress{addr: "203.0.113.7"}
	var current atomic.Value
	current.Store("old-node")
	h.Current = func() string { return current.Load().(string) }
	h.Fail = func(context.Context, string) error { blind.Add(1); return nil }
	h.FailNode = func(_ context.Context, name, _ string) error {
		failures.Add(1)
		if name != "old-node" {
			t.Errorf("failed node = %q, want old-node", name)
		}
		return nil
	}
	h.Rotate = func(context.Context) (string, error) {
		current.Store("new-node")
		return "new-node", nil
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := failures.Load(); got != 1 {
		t.Fatalf("node verdicts = %d, want 1", got)
	}
	if got := blind.Load(); got != 0 {
		t.Fatalf("blind Fail calls = %d, want 0", got)
	}
}

// TestProxyModeDoesNotRepeatAFailedRotation — when the walk finds no live node
// the request reports the transport failure; it must not invoke the rotator a
// second time for the same attempt and spend another full probe budget.
func TestProxyModeDoesNotRepeatAFailedRotation(t *testing.T) {
	var rotations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer upstream.Close()

	h, p, _ := newTestHandler(t, upstream)
	p.classif = quotaProvider(t, upstream).classif
	h.Retry = RetryPolicy{Attempts: 1, Delay: time.Millisecond}
	h.Proxy = func() bool { return true }
	h.Addresses = &switchingAddress{addr: "203.0.113.7"}
	h.Rotate = func(context.Context) (string, error) {
		rotations.Add(1)
		return "", errors.New("no live node")
	}

	rec := postChat(t, h, chatRequest)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if got := rotations.Load(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}
