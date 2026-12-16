package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"providermux/internal/transport"
)

// Ping modes. The controller's own delay endpoint performs a HEAD request and
// has no way to ask for another method, so a probe that must be GET or POST
// travels through a dedicated proxy listener instead.
const (
	PingTCP      = "tcp"
	PingHTTPGet  = "http-get"
	PingHTTPPost = "http-post"
)

// Defaults for the probe path. The listener and group are emitted by proxprobe
// beside the live egress selector: switching the probe group must not disturb
// the node the gateway is currently using.
const (
	DefaultPingMode    = PingHTTPGet
	DefaultPingProxy   = "http://127.0.0.1:17891"
	DefaultPingGroup   = "probe"
	DefaultPingTimeout = 4 * time.Second
)

// Ping is how a node's liveness is measured.
type Ping struct {
	Mode    string
	URL     string
	Timeout time.Duration
	// Proxy is the listener that fronts the probe group. Empty disables the
	// listener path and falls back to the controller's delay endpoint.
	Proxy string
	// Group is the selector the listener is bound to.
	Group string
}

// DefaultPing returns the built-in probe settings.
func DefaultPing() Ping {
	return Ping{
		Mode:    DefaultPingMode,
		URL:     DefaultURL,
		Timeout: DefaultPingTimeout,
		Proxy:   DefaultPingProxy,
		Group:   DefaultPingGroup,
	}
}

// Normalized fills empty fields and accepts the historical alias "http".
func (p Ping) Normalized() Ping {
	if p.Mode == "" || p.Mode == "http" {
		p.Mode = DefaultPingMode
	}
	if p.URL == "" {
		p.URL = DefaultURL
	}
	if p.Timeout <= 0 {
		p.Timeout = DefaultPingTimeout
	}
	if p.Proxy == "" {
		p.Proxy = DefaultPingProxy
	}
	if p.Group == "" {
		p.Group = DefaultPingGroup
	}
	return p
}

// Validate refuses settings that would make every node look dead.
func (p Ping) Validate() error {
	p = p.Normalized()
	switch p.Mode {
	case PingTCP, PingHTTPGet, PingHTTPPost:
	default:
		return fmt.Errorf("egress: unknown ping mode %q (want tcp, http-get or http-post)", p.Mode)
	}
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("egress: ping url %q: want an http(s) URL", p.URL)
	}
	if p.Mode != PingTCP {
		pu, err := url.Parse(p.Proxy)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return fmt.Errorf("egress: ping proxy %q: want an http(s) URL", p.Proxy)
		}
		if strings.TrimSpace(p.Group) == "" {
			return fmt.Errorf("egress: ping group must not be empty")
		}
	}
	if p.Timeout < time.Second || p.Timeout > 30*time.Second {
		return fmt.Errorf("egress: ping timeout %s: want 1s..30s", p.Timeout)
	}
	return nil
}

// SetPing changes the live probe settings.
func (r *Rotator) SetPing(p Ping) {
	p = p.Normalized()
	r.pingMu.Lock()
	defer r.pingMu.Unlock()
	r.ping = p
	if r.httpClient != nil {
		r.httpClient.CloseIdleConnections()
	}
	client, err := pingClient(p)
	if err != nil {
		client = &http.Client{Transport: errorRoundTripper{err: err}, Timeout: p.Timeout}
	}
	r.httpClient = client
}

// Ping reports the live probe settings.
func (r *Rotator) Ping() Ping {
	r.pingMu.RLock()
	defer r.pingMu.RUnlock()
	return r.ping
}

// Probe measures one node without moving the live exit.
func (r *Rotator) Probe(ctx context.Context, name string) (int, error) {
	if strings.TrimSpace(name) == "" {
		return 0, fmt.Errorf("egress: node name must not be empty")
	}
	p := r.Ping()
	delay, err := r.measure(ctx, name, p)
	check := "ping:" + p.Mode
	if err != nil {
		_ = r.ledger.Mark(name, NodeFailed, check, 0, err.Error())
		return 0, err
	}
	_ = r.ledger.Mark(name, NodeOK, check, delay, "")
	return delay, nil
}

// measure runs the configured check.
func (r *Rotator) measure(ctx context.Context, name string, p Ping) (int, error) {
	switch p.Mode {
	case PingTCP:
		return r.probeTCP(ctx, name, p)
	case PingHTTPGet, PingHTTPPost:
		delay, err := r.probeHTTP(ctx, name, p)
		if err == nil {
			return delay, nil
		}
		// A deployment that has not rebuilt its profile yet has no probe
		// listener. Falling back to the controller keeps rotation useful
		// instead of declaring every node dead after an upgrade.
		if isDialError(err) || isMissingProbeSurface(err) {
			return r.probeController(ctx, name)
		}
		return 0, err
	default:
		return r.probeController(ctx, name)
	}
}

// probeController is the old delay endpoint: HEAD through the node, measured by
// the controller. Kept as the fallback and as the historical behaviour.
func (r *Rotator) probeController(ctx context.Context, name string) (int, error) {
	var body struct {
		Delay int `json:"delay"`
	}
	if err := r.get(ctx, name+"/delay", &body, probeTimeout, r.probeURL); err != nil {
		return 0, err
	}
	if body.Delay <= 0 {
		return 0, fmt.Errorf("egress: node %q reported no delay", name)
	}
	return body.Delay, nil
}

// probeTCP dials the node's own server and port.
func (r *Rotator) probeTCP(ctx context.Context, name string, p Ping) (int, error) {
	host, port, err := r.target(ctx, name, p)
	if err != nil {
		return 0, err
	}
	d := net.Dialer{Timeout: p.Timeout}
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return 0, err
	}
	_ = conn.Close()
	return int(time.Since(start).Milliseconds()), nil
}

// probeHTTP fetches the probe URL through the node.
//
// The method is the point: a provider may answer HEAD while refusing GET, and a
// POST-only endpoint cannot be checked at all through the controller. A status
// below 500 proves the request left through the node; the target's opinion of
// the method is not a liveness signal.
func (r *Rotator) probeHTTP(ctx context.Context, name string, p Ping) (int, error) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()

	if err := r.selectGroup(ctx, p.Group, name); err != nil {
		return 0, err
	}
	method := http.MethodGet
	body := []byte(nil)
	if p.Mode == PingHTTPPost {
		method = http.MethodPost
		body = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, p.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if method == http.MethodPost {
		req.Header.Set("content-type", "application/json")
	}
	start := time.Now()
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return 0, fmt.Errorf("egress: ping through %q: %s", name, resp.Status)
	}
	return int(time.Since(start).Milliseconds()), nil
}

// target resolves a node to a dialable host and port. DIRECT has no server of
// its own, so it is measured at the probe URL's host.
func (r *Rotator) target(ctx context.Context, name string, p Ping) (string, int, error) {
	var body struct {
		Type   string `json:"type"`
		Server string `json:"server"`
		Port   int    `json:"port"`
	}
	if err := r.get(ctx, name, &body, controllerTimeout, ""); err != nil {
		return "", 0, err
	}
	if strings.EqualFold(body.Type, "direct") || strings.EqualFold(name, "DIRECT") || body.Server == "" {
		u, err := url.Parse(p.URL)
		if err != nil {
			return "", 0, err
		}
		port := 443
		if u.Scheme == "http" {
			port = 80
		}
		if v := u.Port(); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", 0, err
			}
			port = n
		}
		return u.Hostname(), port, nil
	}
	return body.Server, body.Port, nil
}

// selectGroup changes a selector other than the live one.
func (r *Rotator) selectGroup(ctx context.Context, group, name string) error {
	payload, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, controllerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPut, r.url(group, ""), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	r.authorize(req)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("egress: selecting probe node %q: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("egress: selecting probe node %q: %s: %s", name, resp.Status, excerpt(detail))
	}
	return nil
}

// pingClient builds the probe client on the same TLS path as provider traffic.
//
// The probe must measure the handshake the provider sees. A plain net/http
// client sends Go's crypto/tls hello through Go's proxy path; a node that
// passes that probe can still refuse the provider-admitted hello with a
// transport error, and rotation then keeps choosing broken exits. The proxy
// transport writes CONNECT itself and wraps the tunnel in the same uTLS hello
// as the live transport, so a probe failure here is the failure the request
// would have met.
func pingClient(p Ping) (*http.Client, error) {
	tr, err := transport.NewProxy(map[string]any{"url": p.Proxy})
	if err != nil {
		return nil, fmt.Errorf("egress: ping proxy %q: %w", p.Proxy, err)
	}
	rt, err := tr.RoundTripper()
	if err != nil {
		return nil, fmt.Errorf("egress: ping proxy %q: %w", p.Proxy, err)
	}
	return &http.Client{Transport: rt, Timeout: p.Timeout}, nil
}

// errorRoundTripper makes a rejected probe configuration visible to the caller
// instead of panicking on a nil transport. Settings are validated before they
// reach the rotator, so this is a last safety net.
type errorRoundTripper struct{ err error }

func (e errorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.err
}

// isMissingProbeSurface reports the upgrade case: the profile still has no
// probe group or listener. That is a 404 from the controller, not a dead node,
// so the controller delay endpoint answers instead.
func isMissingProbeSurface(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "404") || strings.Contains(text, "not found")
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op)
}
