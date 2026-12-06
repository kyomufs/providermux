package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Rotator asks a running proxy controller for a different exit address.
//
// WHY THE CONTROLLER AND NOT THE CONFIG. The proxy's node list belongs to
// whoever maintains the subscription: several hundred entries, renamed and
// reshuffled whenever the list is refreshed. A copy of it in this daemon's
// configuration would be stale the day it was written, and editing the proxy's
// own file from here would fight the process that owns it. The controller API
// answers the only two questions that matter — which nodes exist and whether
// one of them carries traffic — without either side knowing the other's layout.
//
// WHY A LIVENESS PROBE. The list contains dead nodes; that is measured, not
// assumed (one of the first nodes tried answered a probe with a timeout). A
// rotation that trusts the list trades a quota refusal for a connect timeout,
// which is a worse answer for the same money: the client's turn still fails,
// and the failure takes longer to arrive.
type Rotator struct {
	controller *url.URL
	group      string
	secret     string
	probeURL   string
	probeCount int
	client     *http.Client

	// The ledger outlives a process: a node burned by a quota refusal must not
	// come back just because the daemon restarted.
	ledger *Ledger

	// Probe settings are changed live from the panel, so they have their own
	// lock: rotation holds mu for the length of a walk and must not deadlock a
	// reader of the settings.
	pingMu     sync.RWMutex
	ping       Ping
	httpClient *http.Client
	probeMu    sync.Mutex

	mu sync.Mutex
}

// RotatorConfig are the settings of the rotator.
type RotatorConfig struct {
	// Controller is the base URL of the proxy's controller.
	Controller string
	// Group is the selector group whose current choice is the exit.
	Group string
	// Secret is the controller's shared secret, if it has one.
	Secret string
	// ProbeURL is fetched through a candidate node to prove it carries traffic.
	ProbeURL string
	// ProbeCount bounds how many candidates one rotation tries.
	ProbeCount int
	// Ping is how liveness is measured.
	Ping Ping
	// Ledger remembers burned nodes. nil keeps the decisions in memory.
	Ledger *Ledger
}

// Budgets. A rotation happens inside a client request, so every number here is
// a delay the client also waits for; they are short for that reason.
const (
	controllerTimeout = 5 * time.Second
	probeTimeout      = 4 * time.Second
)

// NewRotator creates the rotator.
func NewRotator(cfg RotatorConfig) (*Rotator, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.Controller))
	if err != nil {
		return nil, fmt.Errorf("egress: invalid controller %q: %w", cfg.Controller, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("egress: controller %q: want an http(s) URL", cfg.Controller)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("egress: controller %q has no host", cfg.Controller)
	}
	if cfg.Group == "" {
		return nil, fmt.Errorf("egress: rotation group must not be empty")
	}
	if cfg.ProbeCount < 1 {
		return nil, fmt.Errorf("egress: probe count must be positive")
	}
	probe := cfg.ProbeURL
	if probe == "" {
		probe = DefaultURL
	}
	ping := cfg.Ping
	if ping.Mode == "" {
		// A caller that did not ask for a mode gets the controller's delay
		// endpoint, which is what this rotator used before modes existed.
		ping.Mode = "controller"
		ping.Proxy = ""
	}
	ping = ping.Normalized()
	if cfg.Ping.URL == "" {
		ping.URL = probe
	}
	if ping.Mode != "controller" {
		if err := ping.Validate(); err != nil {
			return nil, err
		}
	}
	ledger := cfg.Ledger
	if ledger == nil {
		ledger = &Ledger{nodes: map[string]NodeRecord{}}
	}
	r := &Rotator{
		controller: u,
		group:      cfg.Group,
		secret:     cfg.Secret,
		probeURL:   probe,
		probeCount: cfg.ProbeCount,
		ping:       ping,
		ledger:     ledger,
		client:     &http.Client{},
	}
	r.httpClient = pingClient(ping)
	return r, nil
}

// Rotate moves the group to the first live, not burned node in the
// controller's order.
//
// WHY FROM THE TOP, NOT AFTER THE CURRENT CHOICE. The list is already sorted by
// the builder: probing it in order is the operator's priority, and a walk that
// starts after the current node turns the list into a ring where a healthy
// server above the spent one is never tried. A node burned by a quota refusal
// is skipped permanently; a node that fails this probe is skipped for this
// walk but stays eligible, because a timeout is not a spent quota.
func (r *Rotator) Rotate(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) < 2 {
		return "", fmt.Errorf("egress: group %q has %d node(s): nothing to rotate to", r.group, len(all))
	}
	p := r.Ping()
	tried := 0
	for _, name := range all {
		if name == now {
			continue
		}
		if r.ledger.Burned(name) {
			continue
		}
		if tried >= r.probeCount {
			break
		}
		tried++
		delay, err := r.measure(ctx, name, p)
		if err != nil {
			_ = r.ledger.Mark(name, NodeFailed, "ping:"+p.Mode, 0, err.Error())
			continue
		}
		_ = r.ledger.Mark(name, NodeOK, "ping:"+p.Mode, delay, "")
		if err := r.selectNode(ctx, name); err != nil {
			return "", err
		}
		return name, nil
	}
	return "", fmt.Errorf("egress: no live node among %d candidate(s) of group %q", tried, r.group)
}

// Prime chooses the first live node at startup, or keeps the current one when
// it is a real node and still answers.
//
// WHY NOT SETTLE TO HOME. The gateway's purpose here is to send provider
// traffic through the proxy. Returning the selector to DIRECT makes the daemon
// look configured while it leaves from the host's own address. Keeping a
// working node across a restart is the same decision seen from the other side.
func (r *Rotator) Prime(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) == 0 {
		return "", fmt.Errorf("egress: group %q has no members", r.group)
	}
	if len(all) == 1 {
		return all[0], nil
	}
	p := r.Ping()
	home := all[0]
	if now != "" && now != home && !r.ledger.Burned(now) {
		if delay, err := r.measure(ctx, now, p); err == nil {
			_ = r.ledger.Mark(now, NodeOK, "ping:"+p.Mode, delay, "")
			return now, nil
		}
		_ = r.ledger.Mark(now, NodeFailed, "ping:"+p.Mode, 0, "startup probe failed")
	}
	tried := 0
	for _, name := range all {
		if name == home || r.ledger.Burned(name) {
			continue
		}
		if tried >= r.probeCount {
			break
		}
		tried++
		delay, err := r.measure(ctx, name, p)
		if err != nil {
			_ = r.ledger.Mark(name, NodeFailed, "ping:"+p.Mode, 0, err.Error())
			continue
		}
		_ = r.ledger.Mark(name, NodeOK, "ping:"+p.Mode, delay, "")
		if err := r.selectNode(ctx, name); err != nil {
			return "", err
		}
		return name, nil
	}
	return "", fmt.Errorf("egress: no live node among %d candidate(s) of group %q", tried, r.group)
}

// BurnCurrent marks the node carrying traffic as spent and reports its name.
//
// DIRECT is the deployment's own address, not a server that can be replaced by
// another member: marking it would hide the fact that the quota belongs to the
// host and every later request would still leave from it.
func (r *Rotator) BurnCurrent(ctx context.Context, reason string) (string, error) {
	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) == 0 || now == "" || now == all[0] {
		return now, nil
	}
	if err := r.ledger.Burn(now, reason); err != nil {
		return now, err
	}
	return now, nil
}

// Burn marks a named node as spent.
func (r *Rotator) Burn(name, reason string) error {
	return r.ledger.Burn(name, reason)
}

// ResetNodes forgets measurements and burn decisions.
func (r *Rotator) ResetNodes(names []string) error {
	return r.ledger.Reset(names)
}

// NodeStates returns the ledger snapshot.
func (r *Rotator) NodeStates() map[string]NodeRecord {
	return r.ledger.Snapshot()
}

// Settle returns the group to its first member, the direct exit.
//
// The gateway no longer calls this automatically: a successful answer is not a
// reason to move a working exit, and a spent node is handled by the ledger.
// The method remains for an explicit operator request and for older callers.
func (r *Rotator) Settle(ctx context.Context) error {
	all, now, err := r.list(ctx)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return fmt.Errorf("egress: group %q has no members", r.group)
	}
	home := all[0]
	if now == home {
		return nil
	}
	return r.selectNode(ctx, home)
}

// list returns the group's nodes and its current choice.
func (r *Rotator) list(ctx context.Context) ([]string, string, error) {
	var body struct {
		All []string `json:"all"`
		Now string   `json:"now"`
	}
	if err := r.get(ctx, r.group, &body, controllerTimeout, ""); err != nil {
		return nil, "", fmt.Errorf("egress: reading group %q: %w", r.group, err)
	}
	return body.All, body.Now, nil
}

// selectNode makes the group's choice the given node.
func (r *Rotator) selectNode(ctx context.Context, name string) error {
	payload, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, controllerTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodPut, r.url(r.group, ""), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	r.authorize(req)

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("egress: selecting node %q: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("egress: selecting node %q: %s: %s", name, resp.Status, excerpt(detail))
	}
	return nil
}

// get reads a controller resource into out.
func (r *Rotator) get(ctx context.Context, path string, out any, timeout time.Duration, probe string) error {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodGet, r.url(path, probe), nil)
	if err != nil {
		return err
	}
	r.authorize(req)

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, excerpt(detail))
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("decoding the controller's answer: %w", err)
	}
	return nil
}

// url builds a controller address. The node name is one path segment even when
// it contains spaces or punctuation: those are recorded as they are displayed.
//
// The name goes into Path unescaped and the URL escapes it on the way out.
// Escaping it here would escape the escapes ("%D0…" → "%25D0…") and the
// controller would then look up a node that does not exist.
func (r *Rotator) url(path, probe string) string {
	u := *r.controller
	u.Path = strings.TrimSuffix(u.Path, "/") + "/proxies/" + path
	if probe != "" {
		q := url.Values{}
		q.Set("timeout", fmt.Sprint(probeTimeout.Milliseconds()))
		q.Set("url", probe)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// authorize attaches the controller's secret.
func (r *Rotator) authorize(req *http.Request) {
	if r.secret != "" {
		req.Header.Set("authorization", "Bearer "+r.secret)
	}
}

// excerpt renders at most n bytes of a body as a single log-safe line.
func excerpt(body []byte) string {
	s := strings.TrimSpace(strings.Join(strings.Fields(string(body)), " "))
	if s == "" {
		return "(empty)"
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Delay asks the controller how long a node takes to fetch the probe URL.
//
// The controller performs the request on the node's side, so the number says
// both that the node is reachable and that it carries traffic. It is the same
// measurement a rotation uses before it dares move the group, exposed because
// the panel shows it: a list of names without a liveness number is a list the
// operator cannot choose from.
func (r *Rotator) Delay(ctx context.Context, name string) (int, error) {
	var body struct {
		Delay int `json:"delay"`
	}
	if err := r.get(ctx, name+"/delay", &body, probeTimeout, r.probeURL); err != nil {
		return 0, err
	}
	return body.Delay, nil
}

// Select makes the group's choice the named node.
//
// The controller accepts any name it knows, so an unknown one is refused by the
// controller rather than guessed at here: the list belongs to it.
func (r *Rotator) Select(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("egress: node name must not be empty")
	}
	return r.selectNode(ctx, name)
}

// Reload makes the controller read a profile from disk.
//
// WHY NOT A RESTART. A restart drops every established tunnel for the length of
// the reload and takes the whole exit down; the reload swaps the node list in
// place and leaves the selector's choice to be settled separately.
func (r *Rotator) Reload(ctx context.Context, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("egress: profile path must not be empty")
	}
	payload, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		return err
	}
	u := *r.controller
	u.Path = strings.TrimSuffix(u.Path, "/") + "/configs"
	q := url.Values{}
	q.Set("force", "true")
	u.RawQuery = q.Encode()

	cctx, cancel := context.WithTimeout(ctx, controllerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPut, u.String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	r.authorize(req)

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("egress: reloading the profile: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("egress: reloading the profile: %s: %s", resp.Status, excerpt(detail))
	}
	return nil
}

// Members returns the group's nodes and its current choice.
//
// Exposed for the panel: the operator chooses a node by name, and the names are
// the controller's, not a copy kept here.
func (r *Rotator) Members(ctx context.Context) ([]string, string, error) {
	return r.list(ctx)
}

// Group reports the selector this rotator moves.
func (r *Rotator) Group() string { return r.group }
