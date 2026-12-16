package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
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

	modeMu sync.RWMutex
	mode   string

	mu sync.Mutex

	// current is the node this process last selected. It is in memory on
	// purpose: the controller already owns the durable answer, and a request
	// needs the node IT travelled through, which can differ from the one a
	// concurrent request has just selected.
	currentMu sync.RWMutex
	current   string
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
	// Mode is proxy or direct: what the gateway does with a refused exit.
	Mode string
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

// Rotation modes, mirrored from the configuration so the rotator can report
// and change its own mode without importing the config package.
const (
	ModeProxy  = "proxy"
	ModeDirect = "direct"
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
	mode := cfg.Mode
	if mode == "" {
		mode = ModeProxy
	}
	if mode != ModeProxy && mode != ModeDirect {
		return nil, fmt.Errorf("egress: unknown rotation mode %q", mode)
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
		mode:       mode,
		ledger:     ledger,
		client:     &http.Client{},
	}
	client, err := pingClient(ping)
	if err != nil {
		return nil, err
	}
	r.httpClient = client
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
	// WHY TWO BATCHES. probeCount bounds the fast path, not the truth: the
	// fastest known nodes are often the first ones a provider exhausts. A
	// single batch turned six spent nodes into "no live node" while 200 others
	// still answered. The second batch is bounded too, and the wall clock
	// keeps a dead list from eating the client's whole timeout.
	maxAttempts := r.probeCount * 2
	deadline := time.Now().Add(30 * time.Second)
	tried := 0
	for _, name := range r.byDelay(all, now) {
		if tried >= maxAttempts || (tried >= r.probeCount && time.Now().After(deadline)) {
			break
		}
		tried++
		delay, err := r.measure(ctx, name, p)
		if err != nil {
			// WHY NOT A FAILED VERDICT. A rotation probe is a transient
			// observation under an exhausted client budget; writing it down
			// permanently removes the node from every later walk. That is how
			// one bad minute turned 240 live nodes into six candidates and a
			// "no live node" refusal. Only a manual probe may condemn a node.
			continue
		}
		_ = r.ledger.Mark(name, NodeOK, "ping:"+p.Mode, delay, "")
		if err := r.selectNode(ctx, name); err != nil {
			return "", err
		}
		r.setCurrent(name)
		return name, nil
	}
	return "", fmt.Errorf("egress: no live node among %d candidate(s) of group %q", tried, r.group)
}

// byDelay returns the candidates a selection may try, fastest first.
//
// The controller keeps its members in subscription order, which has nothing to
// do with how well they carry traffic: the first member is often the slowest or
// dead. The ledger already holds every measured delay, so "proxy" means the
// fastest known live node rather than whichever entry the subscription listed
// first. Unmeasured nodes keep their controller order after the measured ones;
// a stable sort makes that deterministic.
//
// Nodes with a failed or burned verdict are excluded. A liveness probe does not
// revive them (Ledger.Mark preserves the verdict), so offering them here would
// only spend the probe budget on nodes that cannot be selected.
func (r *Rotator) byDelay(all []string, exclude string) []string {
	records := r.ledger.Snapshot()
	out := make([]string, 0, len(all))
	for _, name := range all {
		if name == exclude || r.blocked(name) {
			continue
		}
		out = append(out, name)
	}
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := 0, 0
		if rec, ok := records[out[i]]; ok {
			di = rec.DelayMS
		}
		if rec, ok := records[out[j]]; ok {
			dj = rec.DelayMS
		}
		if di == 0 {
			return false
		}
		if dj == 0 {
			return true
		}
		return di < dj
	})
	return out
}

// blocked reports whether the ledger holds a verdict against the node.
//
// Only burned is terminal for selection. A failed node is re-probed before it
// can be chosen again: transport failures can be transient, while a node that
// still refuses the probe is passed over by the walk.
func (r *Rotator) blocked(name string) bool {
	rec, ok := r.ledger.Get(name)
	return ok && rec.State == NodeBurned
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
		r.setCurrent(all[0])
		return all[0], nil
	}
	p := r.Ping()
	// Keep the current real node when it still answers. The old guard skipped
	// it whenever it happened to be the first controller member, which rotated
	// away from a healthy exit on every restart. DIRECT is not a real proxy
	// exit, so when alternatives exist it is not kept.
	triedCurrent := false
	if now != "" && !strings.EqualFold(now, "DIRECT") && !r.blocked(now) {
		triedCurrent = true
		if delay, err := r.measure(ctx, now, p); err == nil {
			_ = r.ledger.Mark(now, NodeOK, "ping:"+p.Mode, delay, "")
			r.setCurrent(now)
			return now, nil
		}
	}
	exclude := ""
	if triedCurrent {
		exclude = now
	}
	tried := 0
	for _, name := range r.byDelay(all, exclude) {
		if tried >= r.probeCount {
			break
		}
		if strings.EqualFold(name, "DIRECT") {
			continue
		}
		tried++
		delay, err := r.measure(ctx, name, p)
		if err != nil {
			// WHY NOT A FAILED VERDICT. A rotation probe is a transient
			// observation under an exhausted client budget; writing it down
			// permanently removes the node from every later walk. That is how
			// one bad minute turned 240 live nodes into six candidates and a
			// "no live node" refusal. Only a manual probe may condemn a node.
			continue
		}
		_ = r.ledger.Mark(name, NodeOK, "ping:"+p.Mode, delay, "")
		if err := r.selectNode(ctx, name); err != nil {
			return "", err
		}
		r.setCurrent(name)
		return name, nil
	}
	return "", fmt.Errorf("egress: no live node among %d candidate(s) of group %q", tried, r.group)
}

// FailCurrent marks the node carrying traffic as dead.
//
// A transport failure is not a quota verdict, but it is a verdict on the path:
// leaving the node eligible would send the next request through the same dead
// server. DIRECT is not a node and is left alone.
func (r *Rotator) FailCurrent(ctx context.Context, reason string) (string, error) {
	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) == 0 || now == "" || strings.EqualFold(now, "DIRECT") {
		return now, nil
	}
	if err := r.ledger.Mark(now, NodeFailed, "transport", 0, reason); err != nil {
		return now, err
	}
	return now, nil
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
	if len(all) == 0 || now == "" || strings.EqualFold(now, "DIRECT") {
		return now, nil
	}
	if err := r.ledger.Burn(now, reason); err != nil {
		return now, err
	}
	return now, nil
}

// Current reports the node this process last selected, or "" when unknown.
//
// The answer is in memory and may be behind the controller when another
// process moves the group. That is the point: a request needs the node it
// itself was sent through, not whatever the group points at now.
func (r *Rotator) Current() string {
	r.currentMu.RLock()
	defer r.currentMu.RUnlock()
	return r.current
}

// setCurrent records the node just selected.
func (r *Rotator) setCurrent(name string) {
	r.currentMu.Lock()
	r.current = name
	r.currentMu.Unlock()
}

// BurnIfCurrent marks expected as spent only while it is still the exit.
//
// WHY THE EXPECTED NAME. Two requests can run at once: one is refused for a
// spent address while the other has already rotated to a new node. A blind
// BurnCurrent then burns the new node, which nobody proved spent, and the pool
// loses a healthy server to a race. The request knows which node it travelled
// through; a burn that no longer matches the group is stale and is dropped.
func (r *Rotator) BurnIfCurrent(ctx context.Context, expected, reason string) (string, error) {
	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) == 0 || now == "" || strings.EqualFold(now, "DIRECT") {
		return now, nil
	}
	if expected != "" && !strings.EqualFold(now, expected) {
		return now, nil
	}
	if err := r.ledger.Burn(now, reason); err != nil {
		return now, err
	}
	return now, nil
}

// FailIfCurrent is BurnIfCurrent for a transport verdict.
func (r *Rotator) FailIfCurrent(ctx context.Context, expected, reason string) (string, error) {
	all, now, err := r.list(ctx)
	if err != nil {
		return "", err
	}
	if len(all) == 0 || now == "" || strings.EqualFold(now, "DIRECT") {
		return now, nil
	}
	if expected != "" && !strings.EqualFold(now, expected) {
		return now, nil
	}
	if err := r.ledger.Mark(now, NodeFailed, "transport", 0, reason); err != nil {
		return now, err
	}
	return now, nil
}

// Burn marks a named node as spent.
func (r *Rotator) Burn(name, reason string) error {
	return r.ledger.Burn(name, reason)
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

// Mode reports whether the gateway hops automatically.
func (r *Rotator) Mode() string {
	r.modeMu.RLock()
	defer r.modeMu.RUnlock()
	return r.mode
}

// SetMode changes the live strategy.
func (r *Rotator) SetMode(mode string) error {
	if mode != ModeProxy && mode != ModeDirect {
		return fmt.Errorf("egress: unknown rotation mode %q", mode)
	}
	r.modeMu.Lock()
	defer r.modeMu.Unlock()
	r.mode = mode
	return nil
}
