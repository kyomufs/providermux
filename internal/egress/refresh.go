package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"providermux/internal/state"
	"providermux/internal/subscriptions"
)

// RefreshConfig are the settings of the subscription refresh.
type RefreshConfig struct {
	// Command is the tool that rebuilds the profile, usually proxprobe.
	Command string
	// Sources is the list of subscriptions, rendered for the tool on every run.
	// The gateway owns it: the panel edits it, and a file the tool also writes
	// would be a second owner of the same answer.
	Sources *subscriptions.Store
	// FetchProxy is the proxy the tool fetches the subscriptions through.
	// Providers that block data-centre addresses answer a direct request with
	// a timeout, so the address that already reaches the panel is the only
	// working path to them. Empty means the tool goes direct.
	FetchProxy string
	// Out is the directory the tool writes the profile to.
	Out string
	// Check is the liveness check the tool runs on every node.
	Check string
	// Rotator reloads the rebuilt profile and returns the exit home.
	Rotator *Rotator
	// Ledger holds node verdicts. A successful rebuild is the only event that
	// clears them: the subscription may have replaced the nodes or renewed the
	// quota, and neither is knowable from a ping.
	Ledger *Ledger
	// Log is where the result is written. May be nil.
	Log *state.Logger
}

// profileFile is the name the tool writes its core profile under. The name is
// the tool's, not ours: it is the file a core reads when it is pointed at a
// directory, and renaming it here would break that contract.
const profileFile = "config.yaml"

// manifestFile is the name the tool writes its node manifest under.
const manifestFile = "nodes.json"

// Report is the outcome of one refresh.
type Report struct {
	// Started — when the last refresh began.
	Started time.Time `json:"started"`
	// Finished — when it ended; zero while it runs.
	Finished time.Time `json:"finished"`
	// Running — whether a refresh is in flight.
	Running bool `json:"running"`
	// Nodes — how many nodes the rebuilt profile carries, as the tool said.
	Nodes string `json:"nodes,omitempty"`
	// Error — the failure, empty on success.
	Error string `json:"error,omitempty"`
}

// Refresher rebuilds the exit's node list and reloads the controller with it.
//
// WHY IN THE GATEWAY. The node list and the process that chooses an exit are
// two halves of one thing: a list refreshed by a timer in one place and a
// controller configured in another drift apart the first time either changes.
// Owning the refresh here means the interval is one value the panel shows and
// writes, not a systemd unit whose timer file has to be edited and reloaded.
//
// The tool is a separate binary on purpose: parsing four subscription formats
// is a program of its own, and the gateway only needs its result.
type Refresher struct {
	cfg    RefreshConfig
	mu     sync.Mutex
	report Report

	// gate serializes runs: two refreshes at once would write one profile over
	// the other and reload the controller with whichever finished last.
	gate chan struct{}

	// interval is live: the panel changes it without a restart.
	interval time.Duration
	wake     chan struct{}

	// check is live too: the panel picks the builder's check, and the next
	// rebuild must use it without a daemon restart.
	check string

	// sources maps a node name in the profile to the subscriptions it came
	// from, as the tool reported it on the last successful build. Empty when
	// the tool wrote no manifest: the panel then shows nodes without a group
	// rather than in a group it guessed.
	sources map[string][]string
}

// NewRefresher creates the refresher.
func NewRefresher(cfg RefreshConfig) (*Refresher, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("egress: refresh command must not be empty")
	}
	if strings.TrimSpace(cfg.Out) == "" {
		return nil, fmt.Errorf("egress: refresh output directory must not be empty")
	}
	if cfg.Rotator == nil {
		return nil, fmt.Errorf("egress: refresh needs a rotator to reload the profile")
	}
	if cfg.Sources == nil {
		return nil, fmt.Errorf("egress: refresh needs the subscription list")
	}
	if cfg.Check == "" {
		cfg.Check = "tcp"
	}
	f := &Refresher{cfg: cfg, gate: make(chan struct{}, 1), wake: make(chan struct{}, 1), check: cfg.Check}
	// The manifest on disk describes the profile the controller loaded, so
	// the panel can group the nodes before the first rebuild of this process.
	f.readManifest(false)
	return f, nil
}

// Run rebuilds the profile, reloads the controller and returns the exit home.
func (f *Refresher) Run(ctx context.Context) (Report, error) {
	select {
	case f.gate <- struct{}{}:
		defer func() { <-f.gate }()
	case <-ctx.Done():
		return f.Status(), ctx.Err()
	}

	f.mu.Lock()
	f.report = Report{Running: true, Started: time.Now()}
	started := f.report.Started
	f.mu.Unlock()

	report, err := f.run(ctx)

	f.mu.Lock()
	// The rebuild may have failed before it produced anything; the moment it
	// began is still the operator's answer to "how long did this take".
	report.Started = started
	report.Running = false
	report.Finished = time.Now()
	if err != nil {
		report.Error = err.Error()
	}
	f.report = report
	f.mu.Unlock()

	if err != nil {
		if f.cfg.Log != nil {
			f.cfg.Log.Warn("egress refresh: %v", err)
		}
		return report, err
	}
	if f.cfg.Log != nil {
		f.cfg.Log.Info("egress refresh: %s", report.Nodes)
	}
	return report, nil
}

// run performs one refresh.
func (f *Refresher) run(ctx context.Context) (Report, error) {
	sources, err := f.cfg.Sources.Render(strings.TrimSpace(f.cfg.FetchProxy))
	if err != nil {
		return Report{}, err
	}
	// The rendering lives in a temporary file: the tool reads a path, and the
	// list it reads must be the one the panel showed a moment ago.
	dir, err := os.MkdirTemp("", "pmux-sources-")
	if err != nil {
		return Report{}, fmt.Errorf("egress: staging the subscription list: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "sources.yaml")
	if err := os.WriteFile(path, sources, 0o600); err != nil {
		return Report{}, fmt.Errorf("egress: staging the subscription list: %w", err)
	}

	args := []string{
		"--check=" + f.checkValue(),
		"--mihomo", f.cfg.Out,
		"--out", f.cfg.Out,
		"--state-dir", f.cfg.Out,
		"--config", path,
		"--dedupe", f.cfg.Sources.Dedupe(),
	}
	cmd := exec.CommandContext(ctx, f.cfg.Command, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// The tool logs through the core it embeds, so a failed run leaves a wall
		// of timestamped lines. The panel shows the error in a toast and in one
		// row, and that wall is unreadable in both; the tool's own verdict line
		// says why the run failed. The rest is kept in the daemon log, where its
		// length costs nothing.
		if f.cfg.Log != nil {
			f.cfg.Log.Warn("egress refresh: %s", tail(string(out), 2000))
		}
		return Report{}, fmt.Errorf("%s: %s", filepath.Base(f.cfg.Command), verdictLine(f.cfg.Command, string(out), err))
	}

	profile := filepath.Join(f.cfg.Out, profileFile)
	if err := f.cfg.Rotator.Reload(ctx, profile); err != nil {
		return Report{Nodes: nodesLine(string(out))}, err
	}
	// A rebuilt list is a new pool. Verdicts belonged to the nodes and quota of
	// the previous list: keeping them would make the panel show "burned" for a
	// name that now points at a fresh node, or hide a replacement behind a dead
	// verdict inherited from its predecessor. This is the only reset in the
	// system; pings and "check all" never clear a verdict.
	if f.cfg.Ledger != nil {
		if err := f.cfg.Ledger.Reset(nil); err != nil {
			return Report{Nodes: nodesLine(string(out))}, fmt.Errorf("egress refresh: clearing verdicts: %w", err)
		}
	}
	// A reload keeps the selector's choice, and the node it names may be one the
	// new profile no longer carries. Choose the first live node from the new
	// order instead of returning to DIRECT: the rebuilt list is sorted by the
	// builder's measurement, and DIRECT is not a proxy exit.
	if _, err := f.cfg.Rotator.Prime(ctx); err != nil {
		// A rebuild that produced no live alternative is still a rebuilt list.
		// The reload has already happened; failing here would report the run as
		// broken while the panel's node table shows the new nodes.
		if f.cfg.Log != nil {
			f.cfg.Log.Warn("egress refresh: choosing an exit: %v", err)
		}
	}
	f.readManifest(true)
	f.loadVerdicts()
	return Report{Nodes: nodesLine(string(out))}, nil
}

// readManifest запоминает, из какой подписки пришёл каждый узел профиля.
//
// Манифест — единственный источник этого знания: в профиле ядра подписки нет,
// а имя узла может быть переименовано при уникализации. Старый манифест к
// новому профилю не подходит, поэтому отсутствие файла очищает карту, а не
// оставляет вчерашнюю: узлы без подписки честнее, чем узлы в чужой группе.
// noisy says whether a missing or broken manifest is worth a warning. A
// process that starts without one is normal — the deployment may never have
// rebuilt on this host — while a rebuild that leaves none is a fault.
func (f *Refresher) readManifest(noisy bool) {
	body, err := os.ReadFile(filepath.Join(f.cfg.Out, manifestFile))
	if err != nil {
		f.mu.Lock()
		f.sources = nil
		f.mu.Unlock()
		if f.cfg.Log != nil {
			if noisy {
				f.cfg.Log.Warn("egress refresh: no node manifest next to the profile: %v", err)
			}
		}
		return
	}

	var doc manifestDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		f.mu.Lock()
		f.sources = nil
		f.mu.Unlock()
		if f.cfg.Log != nil {
			if noisy {
				f.cfg.Log.Warn("egress refresh: node manifest does not parse: %v", err)
			}
		}
		return
	}

	sources := make(map[string][]string, len(doc.Nodes))
	for _, node := range doc.Nodes {
		if node.Name == "" {
			continue
		}
		sources[node.Name] = node.Sources
	}
	f.mu.Lock()
	f.sources = sources
	f.mu.Unlock()
}

// NodeSources возвращает карту «имя узла в профиле → подписки, из которых он
// пришёл». Копия, чтобы панель не могла править состояние сборки.
func (f *Refresher) NodeSources() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sources) == 0 {
		return nil
	}
	out := make(map[string][]string, len(f.sources))
	for name, list := range f.sources {
		out[name] = append([]string(nil), list...)
	}
	return out
}

// Check is the check the builder runs on every node.
func (f *Refresher) Check() string { return f.checkValue() }

// SetCheck changes the check the next rebuild uses.
//
// The builder's own default is tcp,http, but the gateway passes the check
// explicitly: one value the panel shows and writes, not two defaults that
// disagree. An empty value means the gateway default, which is plain TCP.
func (f *Refresher) SetCheck(check string) error {
	switch check {
	case "", "none", "tcp", "http":
	default:
		return fmt.Errorf("egress: unknown check %q: want tcp, http or none", check)
	}
	if check == "" {
		check = "tcp"
	}
	f.mu.Lock()
	f.check = check
	f.mu.Unlock()
	return nil
}

func (f *Refresher) checkValue() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.check == "" {
		return "tcp"
	}
	return f.check
}

// buildNode and buildVerdict are the parts of the builder's artifacts the
// gateway needs. They are declared here instead of importing the builder: the
// tool is a separate binary, and its artifact schema is the contract.
type buildNode struct {
	ID     string `json:"id"`
	Proto  string `json:"proto"`
	Name   string `json:"name"`
	Server string `json:"server"`
	Port   int    `json:"port"`
}

type buildVerdict struct {
	OK      bool    `json:"ok"`
	DelayMS float64 `json:"delay_ms"`
	Error   string  `json:"error"`
}

// loadVerdicts copies the builder's measurements into the ledger.
//
// The panel used to probe a handful of nodes within a ten-second budget and
// could not answer "which of these are alive" for a list of two hundred. The
// builder already answered that question for every node while it built the
// profile; reading its verdicts shows the real measurement instead of a sample.
// The artifacts are keyed by node ID and the profile by display name, so the
// join goes through the endpoint the manifest and the build share.
func (f *Refresher) loadVerdicts() {
	if f.cfg.Ledger == nil || f.checkValue() == "none" {
		return
	}
	buildRaw, err := os.ReadFile(filepath.Join(f.cfg.Out, "build.json"))
	if err != nil {
		f.warn("egress refresh: no build artifact next to the profile: %v", err)
		return
	}
	var build struct {
		Nodes []buildNode `json:"nodes"`
	}
	if err := json.Unmarshal(buildRaw, &build); err != nil {
		f.warn("egress refresh: build artifact does not parse: %v", err)
		return
	}
	checkedRaw, err := os.ReadFile(filepath.Join(f.cfg.Out, "checked.json"))
	if err != nil {
		f.warn("egress refresh: no check artifact next to the profile: %v", err)
		return
	}
	var checked struct {
		Results map[string]map[string]buildVerdict `json:"results"`
	}
	if err := json.Unmarshal(checkedRaw, &checked); err != nil {
		f.warn("egress refresh: check artifact does not parse: %v", err)
		return
	}
	names := f.namesByEndpoint()
	if len(names) == 0 {
		return
	}
	for _, node := range build.Nodes {
		verdict, check, ok := lastVerdict(checked.Results, node.ID)
		if !ok {
			continue
		}
		state := NodeOK
		if !verdict.OK {
			state = NodeFailed
		}
		for _, name := range names[endpointKey(node.Proto, node.Server, node.Port)] {
			if err := f.cfg.Ledger.Mark(name, state, check, int(verdict.DelayMS+0.5), verdict.Error); err != nil {
				f.warn("egress refresh: recording the builder's verdict: %v", err)
			}
		}
	}
}

// lastVerdict mirrors the builder's NodeVerdict: the last check that ran wins,
// and any negative verdict makes the node failed.
func lastVerdict(results map[string]map[string]buildVerdict, id string) (buildVerdict, string, bool) {
	var last buildVerdict
	lastCheck := ""
	found := false
	for _, check := range []string{"tcp", "http"} {
		got, ok := results[check][id]
		if !ok {
			continue
		}
		found = true
		last, lastCheck = got, check
		if !got.OK {
			return last, lastCheck, true
		}
	}
	return last, lastCheck, found
}

func (f *Refresher) namesByEndpoint() map[string][]string {
	body, err := os.ReadFile(filepath.Join(f.cfg.Out, manifestFile))
	if err != nil {
		return nil
	}
	var doc struct {
		Nodes []struct {
			Name   string `json:"name"`
			Proto  string `json:"proto"`
			Server string `json:"server"`
			Port   int    `json:"port"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	out := make(map[string][]string, len(doc.Nodes))
	for _, node := range doc.Nodes {
		if node.Name == "" {
			continue
		}
		key := endpointKey(node.Proto, node.Server, node.Port)
		out[key] = append(out[key], node.Name)
	}
	return out
}

func endpointKey(proto, server string, port int) string {
	return proto + "\x00" + server + "\x00" + fmt.Sprint(port)
}

func (f *Refresher) warn(format string, args ...any) {
	if f.cfg.Log != nil {
		f.cfg.Log.Warn(format, args...)
	}
}

// Start runs the refresh on its interval until the context ends.
//
// A failure does not stop the loop: the next tick is a new attempt, and a
// subscription that was unreachable for one night is usually reachable the next.
func (f *Refresher) Start(ctx context.Context) {
	go func() {
		for {
			f.mu.Lock()
			every := f.interval
			f.mu.Unlock()
			if every <= 0 {
				select {
				case <-ctx.Done():
					return
				case <-f.wake:
					continue
				}
			}
			timer := time.NewTimer(every)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-f.wake:
				timer.Stop()
			case <-timer.C:
				if _, err := f.Run(ctx); err != nil && errors.Is(err, context.Canceled) {
					return
				}
			}
		}
	}()
}

// Interval reports how often the profile is rebuilt. Zero means never.
func (f *Refresher) Interval() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interval
}

// SetInterval changes how often the profile is rebuilt.
//
// The running loop is woken so the new interval takes effect now rather than
// after the old one expires: an operator who shortened it expects a refresh
// within the new period, not within the old.
func (f *Refresher) SetInterval(every time.Duration) {
	f.mu.Lock()
	f.interval = every
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Status reports the last refresh.
func (f *Refresher) Status() Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.report
}

// nodesLine pulls the tool's own summary line out of its output.
//
// The tool prints it and it is the most useful number the operator can see:
// how many nodes the list actually has after duplicate removal and liveness
// probing. Re-parsing the profile here would be a second implementation of the
// same count.
func nodesLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "config.yaml:"); i >= 0 {
			return strings.TrimSpace(line[i+len("config.yaml:"):])
		}
	}
	return ""
}

// tail keeps the end of a tool's output, which is where its failure is.
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return strings.Join(strings.Fields(s), " ")
	}
	return strings.Join(strings.Fields(s[len(s)-n:]), " ")
}

// verdictLine is the part of a failed run's output that a person can act on.
//
// The tool prints one line of its own, prefixed with its name: "no nodes passed
// checks (http); sub.yaml left untouched" and the like. That line is the reason
// the run failed. Everything else around it is the core's log — timestamps,
// startup banners, shutdown notices — which the daemon log keeps in full.
func verdictLine(command, out string, err error) string {
	prefix := filepath.Base(command) + ": "
	verdict := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			verdict = strings.TrimPrefix(line, prefix)
		}
	}
	if verdict != "" {
		return verdict
	}
	return err.Error() + ": " + tail(out, 160)
}

// manifestDoc is the part of the tool's manifest the panel needs. The rest of
// the file (protocol, address) is for humans reading it; the gateway only maps
// a name in the profile to the subscriptions it came from.
type manifestDoc struct {
	Nodes []struct {
		Name    string   `json:"name"`
		Sources []string `json:"sources"`
	} `json:"nodes"`
}
