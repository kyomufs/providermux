package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"providermux/internal/egress"
)

// ExitState is what the panel shows about the exit.
type ExitState struct {
	// Group — the selector whose choice is the exit.
	Group string `json:"group"`
	// Now — the node currently carrying traffic. Named as the controller names
	// it, because the name is what a selection is made by.
	Now string `json:"now"`
	// Home — the first member, which is the direct exit and where a rotation
	// returns to.
	Home string `json:"home,omitempty"`
	// Nodes — every member, in the controller's order.
	Nodes []ExitNode `json:"nodes"`
	// Refresh — the last rebuild of the list, and whether one is in flight.
	Refresh egress.Report `json:"refresh"`
	// Interval — how often the list is rebuilt. Zero means never, which is also
	// what a deployment without a refresher reports.
	Interval string `json:"interval,omitempty"`
	// Error — why the controller could not be read, when it could not.
	Error string `json:"error,omitempty"`
	// Mode — proxy hops automatically; direct keeps the operator's choice.
	Mode string `json:"mode"`
	// RotationTransport — the path whose exit the controller moves. A direct
	// path has no selector behind it, and the panel disables the choice instead
	// of offering a switch that cannot act.
	RotationTransport string `json:"rotation_transport,omitempty"`
	// Ping — how liveness is measured.
	Ping PingState `json:"ping"`
	// RefreshCheck — the check the builder runs on every node when it rebuilds
	// the list. Empty when the deployment has no refresher.
	RefreshCheck string `json:"refresh_check,omitempty"`
	// Burned — how many nodes are spent, for the header summary.
	Burned int `json:"burned"`
}

// PingState is the probe configuration as the panel renders it.
type PingState struct {
	Mode    string `json:"mode"`
	URL     string `json:"url"`
	Timeout string `json:"timeout"`
	Proxy   string `json:"proxy,omitempty"`
	Group   string `json:"group,omitempty"`
}

// ExitNode is one member of the group.
type ExitNode struct {
	// Name — the node's name at the controller.
	Name string `json:"name"`
	// Now — whether this node is the current choice.
	Now bool `json:"now"`
	// Sources — the subscriptions that produced this node. A node that came
	// from no manifest has none, and the panel shows it as such rather than
	// inventing a group.
	Sources []string `json:"sources,omitempty"`
	// State — the last measurement or burn decision: ok, failed or burned.
	State string `json:"state,omitempty"`
	// Check — which check produced the state.
	Check string `json:"check,omitempty"`
	// DelayMS — the last measured round trip.
	DelayMS int `json:"delay_ms,omitempty"`
	// Reason — why the node failed or was burned.
	Reason string `json:"reason,omitempty"`
	// Updated — when the record was written.
	Updated string `json:"updated,omitempty"`
	// Burned — shorthand the panel uses for the row class.
	Burned bool `json:"burned,omitempty"`
}

// ExitControl is the movable exit: its nodes, the subscription refresh and the
// interval between rebuilds.
//
// Filled in by the entry point when the deployment has a controller and a
// refresher. nil means the deployment has no movable exit, and the routes are
// not registered — an endpoint that always answers "not configured" is a
// surface with nothing behind it.
type ExitControl interface {
	// Members is the group's nodes and its current choice.
	Members(ctx context.Context) ([]string, string, error)
	// Delay measures one node through the controller.
	Delay(ctx context.Context, name string) (int, error)
	// Probe measures one node with the configured check.
	Probe(ctx context.Context, name string) (int, error)
	// CheckNow runs the builder's checker over the saved pool. An empty name
	// checks every node, the same way a rebuild does.
	CheckNow(ctx context.Context, name string) (egress.CheckReport, error)
	// Ping reports the probe configuration.
	Ping() egress.Ping
	// SetPing changes it on the live daemon.
	SetPing(egress.Ping)
	// Check is the check the builder runs on every node.
	Check() string
	// SetCheck changes it for the next rebuild.
	SetCheck(string) error
	// Mode reports the live rotation strategy.
	Mode() string
	// SetMode changes it on the live daemon.
	SetMode(string) error
	// NodeStates returns the ledger.
	NodeStates() map[string]egress.NodeRecord
	// Burn marks a node as spent.
	Burn(name, reason string) error
	// Select makes the group's choice the named node.
	Select(ctx context.Context, name string) error
	// Group is the selector the controller moves.
	Group() string
	// NodeSources maps a node to the subscriptions that produced it. The list
	// is empty until a rebuild has written its manifest.
	NodeSources() map[string][]string
	// Refresh rebuilds the node list now.
	Refresh(ctx context.Context) (egress.Report, error)
	// RefreshStatus is the last rebuild, without starting one.
	RefreshStatus() egress.Report
	// Interval is how often the list is rebuilt; zero means never.
	Interval() time.Duration
	// SetInterval changes the interval on the live daemon.
	SetInterval(every time.Duration)
}

// exitBudget bounds a panel request that reaches the controller.
//
// The panel is a person waiting: a controller that does not answer must not
// leave the page spinning. A refresh is the exception — it runs a builder over
// the whole subscription and is answered by a job, not by the request.
const exitBudget = 10 * time.Second

// exitProbeWorkers bounds how many nodes the controller path measures at once.
const exitProbeWorkers = 12

// exitCheckBudget bounds one manual check. The builder walks the whole pool
// through its own probe instance, so this is minutes, not the ten seconds a
// controller round trip gets.
const exitCheckBudget = 5 * time.Minute

// handleExitStatus reports the exit and its nodes.
func (h *Handler) handleExitStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "exit")
		return
	}
	// A deployment without rotation still serves the panel and server mode.
	// Touching a nil exit here used to panic, and the browser saw an empty
	// reply instead of the server card it was opening the page for.
	if h.Exit == nil {
		writeJSON(w, http.StatusOK, ExitState{Error: "egress rotation is not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), exitBudget)
	defer cancel()

	state := ExitState{Group: h.Exit.Group(), Mode: h.Exit.Mode(), Refresh: h.Exit.RefreshStatus(), Ping: pingState(h.Exit.Ping()), RefreshCheck: h.Exit.Check()}
	if h.Config != nil {
		state.RotationTransport = h.Config.RotationTransport()
	}
	if every := h.Exit.Interval(); every > 0 {
		state.Interval = every.String()
	}

	all, now, err := h.Exit.Members(ctx)
	if err != nil {
		// The controller is unreachable, which is the state the operator needs
		// to see. Answering an empty list with 200 would hide it behind a page
		// that looks configured and does nothing.
		state.Error = err.Error()
		writeJSON(w, http.StatusOK, state)
		return
	}
	state.Now = now
	if len(all) > 0 {
		state.Home = all[0]
	}
	state.Nodes = make([]ExitNode, 0, len(all))
	// The provenance is a property of the list the controller loaded, not of
	// the controller: it is known only after a rebuild that wrote a manifest.
	sources := h.Exit.NodeSources()
	records := h.Exit.NodeStates()
	for _, name := range all {
		node := ExitNode{Name: name, Now: name == now, Sources: sources[name]}
		if rec, ok := records[name]; ok {
			node.State = rec.State
			node.Check = rec.Check
			node.DelayMS = rec.DelayMS
			node.Reason = rec.Reason
			node.Burned = rec.State == egress.NodeBurned
			if !rec.Updated.IsZero() {
				node.Updated = rec.Updated.Format(time.RFC3339)
			}
			if node.Burned {
				state.Burned++
			}
		}
		state.Nodes = append(state.Nodes, node)
	}
	writeJSON(w, http.StatusOK, state)
}

// handleExitMode reports or changes the rotation strategy.
func (h *Handler) handleExitMode(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"mode": h.Exit.Mode()})
	case http.MethodPut, http.MethodPost:
		var req struct {
			Mode string `json:"mode"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if req.Mode != egress.ModeProxy && req.Mode != egress.ModeDirect {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mode must be proxy or direct"})
			return
		}
		if err := h.Exit.SetMode(req.Mode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := h.persistMode(req.Mode); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		h.info("exit: mode set to %s", req.Mode)
		writeJSON(w, http.StatusOK, map[string]any{"mode": req.Mode})
	default:
		methodNotAllowed(w, "exit/mode")
	}
}

// handleExitProbe measures one node, or every node when no name is given.
func (h *Handler) handleExitProbe(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "exit")
		return
	}
	var req struct {
		Name  string   `json:"name"`
		Names []string `json:"names"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	// The builder's checker, not the controller's delay endpoint: the panel
	// must show the same numbers a rebuild would produce. A single name is
	// checked through a one-node copy of the build artifact.
	checkCtx, cancel := context.WithTimeout(r.Context(), exitCheckBudget)
	defer cancel()
	report, err := h.Exit.CheckNow(checkCtx, req.Name)
	if err == nil {
		keep := make(map[string]bool, len(req.Names))
		for _, name := range req.Names {
			keep[name] = true
		}
		type result struct {
			Name     string `json:"name"`
			Delay    int    `json:"delay"`
			Measured bool   `json:"measured"`
			Error    string `json:"error,omitempty"`
		}
		out := make([]result, 0, len(report.Results))
		for _, node := range report.Results {
			if len(keep) > 0 && !keep[node.Name] {
				continue
			}
			out = append(out, result{
				Name:     node.Name,
				Delay:    node.DelayMS,
				Measured: true,
				Error:    node.Error,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"nodes":   out,
			"check":   report.Check,
			"checked": report.Checked,
			"alive":   report.Alive,
			"failed":  report.Failed,
		})
		return
	}
	if !errors.Is(err, egress.ErrNoRefresher) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	h.probeLive(w, r, req.Name, req.Names)
}

// probeLive is the fallback for a deployment whose list is rebuilt elsewhere:
// it measures through the controller, with the ten-second budget that path
// needs.
func (h *Handler) probeLive(w http.ResponseWriter, r *http.Request, single string, list []string) {
	ctx, cancel := context.WithTimeout(r.Context(), exitBudget)
	defer cancel()

	names := list
	switch {
	case single != "":
		names = []string{single}
	case len(names) > 0:
	default:
		all, _, err := h.Exit.Members(ctx)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		names = all
	}

	type result struct {
		Name     string `json:"name"`
		Delay    int    `json:"delay"`
		Measured bool   `json:"measured"`
		Error    string `json:"error,omitempty"`
	}
	// The order of the answer is the order of the request: the panel renders
	// rows by name, and a shuffled answer would make the table jump.
	out := make([]result, len(names))
	sem := make(chan struct{}, exitProbeWorkers)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				out[i] = result{Name: name, Error: "not measured: the budget expired"}
				return
			}
			if ctx.Err() != nil {
				out[i] = result{Name: name, Error: "not measured: the budget expired"}
				return
			}
			delay, err := h.Exit.Probe(ctx, name)
			if err != nil {
				if ctx.Err() != nil {
					// The request was cut by the panel budget, not by the node:
					// an unmeasured node is not a dead one.
					out[i] = result{Name: name, Error: "not measured: the budget expired"}
					return
				}
				out[i] = result{Name: name, Measured: true, Error: err.Error()}
				return
			}
			out[i] = result{Name: name, Delay: delay, Measured: true}
		}(i, name)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"nodes": out})
}

// handleExitSelect makes a node the exit.
func (h *Handler) handleExitSelect(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "exit")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), exitBudget)
	defer cancel()
	if err := h.Exit.Select(ctx, req.Name); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	h.info("exit: %q was chosen in the panel", req.Name)
	writeJSON(w, http.StatusOK, map[string]any{"now": req.Name})
}

// handleExitRefresh starts a rebuild of the node list.
//
// It answers at once: proxprobe probes every node in the subscription, which
// takes minutes, and a request held open that long would be a timeout on every
// proxy in between. The panel polls the status, where the same rebuild shows as
// running and then as finished or failed.
func (h *Handler) handleExitRefresh(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "exit")
		return
	}
	if status := h.Exit.RefreshStatus(); status.Running {
		writeJSON(w, http.StatusAccepted, map[string]any{"running": true, "started": status.Started})
		return
	}
	go func() {
		// Detached from the request on purpose: the rebuild outlives the page
		// that asked for it.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if _, err := h.Exit.Refresh(ctx); err != nil {
			h.warn("exit refresh: %v", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"running": true})
}

// handleExitSchedule reads or changes the interval.
func (h *Handler) handleExitSchedule(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	switch r.Method {
	case http.MethodGet:
		state := map[string]any{"refresh": h.Exit.RefreshStatus()}
		if every := h.Exit.Interval(); every > 0 {
			state["interval"] = every.String()
		}
		writeJSON(w, http.StatusOK, state)
	case http.MethodPut:
		var req struct {
			Interval string `json:"interval"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		every, err := parseInterval(req.Interval)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		h.Exit.SetInterval(every)
		h.info("exit refresh: interval is now %s", every)
		writeJSON(w, http.StatusOK, map[string]any{"interval": every.String()})
	default:
		methodNotAllowed(w, "exit")
	}
}

// handleExitBurn marks a node as spent by hand.
func (h *Handler) handleExitBurn(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		notConfigured(w, "egress rotation")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "exit")
		return
	}
	var req struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name is required"})
		return
	}
	if req.Reason == "" {
		req.Reason = "marked in the panel"
	}
	if err := h.Exit.Burn(req.Name, req.Reason); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	h.info("exit: %q marked burned: %s", req.Name, req.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"name": req.Name, "state": egress.NodeBurned})
}

// persistPing writes the probe settings and the builder's check into the config
// file without touching the live-only fields the panel does not own.
func (h *Handler) persistPing(p egress.Ping, check string) error {
	if h.Config == nil || h.Config.Paths.ConfigFile == "" {
		return nil
	}
	path := h.Config.Paths.ConfigFile
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("config: decoding %s: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	rotation, _ := doc["rotation"].(map[string]any)
	if rotation == nil {
		rotation = map[string]any{}
	}
	rotation["ping"] = p.Mode
	rotation["ping_proxy"] = p.Proxy
	rotation["ping_timeout"] = p.Timeout.String()
	doc["rotation"] = rotation
	refresh, _ := doc["egress_refresh"].(map[string]any)
	if refresh == nil {
		refresh = map[string]any{}
	}
	refresh["check"] = check
	doc["egress_refresh"] = refresh
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("config: writing %s: %w", path, err)
	}
	return nil
}

// persistMode writes the strategy into the config file.
func (h *Handler) persistMode(mode string) error {
	if h.Config == nil {
		return nil
	}
	h.Config.Update(func() { h.Config.Rotation.Mode = mode })
	if h.Config.Paths.ConfigFile == "" {
		return nil
	}
	path := h.Config.Paths.ConfigFile
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("config: decoding %s: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	rotation, _ := doc["rotation"].(map[string]any)
	if rotation == nil {
		rotation = map[string]any{}
	}
	rotation["mode"] = mode
	doc["rotation"] = rotation
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, byte(10))
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("config: writing %s: %w", path, err)
	}
	return nil
}

func pingState(p egress.Ping) PingState {
	p = p.Normalized()
	return PingState{
		Mode:    p.Mode,
		URL:     p.URL,
		Timeout: p.Timeout.String(),
		Proxy:   p.Proxy,
		Group:   p.Group,
	}
}

// parseInterval reads the interval the panel writes.
//
// Zero is a value, not an absence: an operator who turns the refresh off expects
// it to stop, and rejecting "0s" would leave them editing the file and
// restarting the daemon to do the same thing.
func parseInterval(s string) (time.Duration, error) {
	if s == "" {
		return 0, errors.New("interval is required")
	}
	every, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("interval must be a duration such as 6h or 24h: %w", err)
	}
	if every < 0 {
		return 0, errors.New("interval must not be negative")
	}
	return every, nil
}

func notConfigured(w http.ResponseWriter, what string) {
	writeJSON(w, http.StatusNotImplemented, map[string]any{"error": what + " is not configured"})
}

// handleExitPing reports and changes the one check mode the panel owns.
func (h *Handler) handleExitPing(w http.ResponseWriter, r *http.Request) {
	if h.Exit == nil {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, pingState(egress.Ping{}.Normalized()))
			return
		}
		notConfigured(w, "egress rotation")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, pingState(h.Exit.Ping()))
	case http.MethodPut:
		var req struct {
			PingState
			Check string `json:"check"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		current := h.Exit.Ping()

		// One control, one store. The panel sends the selected mode; the
		// builder's check and the rotation probe are two faces of it.
		check := req.Check
		if check == "" {
			switch req.Mode {
			case "none":
				check = "none"
			case "tcp":
				check = "tcp"
			default:
				check = "http"
			}
		}
		switch check {
		case "tcp", "http", "none":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "check must be tcp, http or none"})
			return
		}

		// Turning checks off keeps the rotation probe as it was: there is
		// nothing to validate and nothing to switch on the live daemon.
		if check == "none" {
			if err := h.Exit.SetCheck("none"); err != nil && h.Exit.Check() != "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			if err := h.persistPing(current, "none"); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			h.info("exit: checks are off")
			writeJSON(w, http.StatusOK, pingState(h.Exit.Ping()))
			return
		}

		mode := req.Mode
		switch mode {
		case "", "none":
			mode = current.Mode
		case "http":
			mode = "http-get"
		}
		if req.Timeout == "" {
			req.Timeout = current.Timeout.String()
		}
		timeout, err := time.ParseDuration(req.Timeout)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "timeout must be a duration such as 4s"})
			return
		}
		if req.URL == "" {
			req.URL = current.URL
		}
		if req.Proxy == "" {
			req.Proxy = current.Proxy
		}
		if req.Group == "" {
			req.Group = current.Group
		}
		p := egress.Ping{Mode: mode, URL: req.URL, Timeout: timeout, Proxy: req.Proxy, Group: req.Group}
		if err := p.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		h.Exit.SetPing(p)
		// A deployment whose list is rebuilt elsewhere has no refresher to
		// change; the check is still written to the config for that builder.
		if err := h.Exit.SetCheck(check); err != nil && h.Exit.Check() != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := h.persistPing(p, check); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		h.info("exit: ping mode is %s, check is %s", p.Mode, check)
		writeJSON(w, http.StatusOK, pingState(h.Exit.Ping()))
	default:
		methodNotAllowed(w, "exit")
	}
}
