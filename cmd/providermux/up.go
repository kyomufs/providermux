package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"providermux/internal/catalog"
	"providermux/internal/config"
	"providermux/internal/control"
	"providermux/internal/egress"
	"providermux/internal/gateway"
	"providermux/internal/provider"
	"providermux/internal/state"
	"providermux/internal/subscriptions"
	"providermux/internal/transport"
	"providermux/internal/update"
	"providermux/internal/webui"
)

// daemon — the assembled daemon with all its parts.
type daemon struct {
	cfg        *config.Config
	providers  *provider.Registry
	transport  transport.Transport
	transports map[provider.ID]transport.Transport
	keys       *keyRegistry
	state      *state.Store
	log        *state.Logger
	// egress observes the address this host's traffic leaves from. It may be
	// nil, which means the daemon does not know its address and the counters are
	// kept without one.
	egress *egress.Resolver
	// resolvers observes the address of each provider's own path. A provider
	// without an entry leaves by the transport above and is described by it.
	resolvers map[provider.ID]*egress.Resolver
	// exit is the movable exit as the panel sees it: the selector group and the
	// rebuild of its node list. nil means the deployment has no controller.
	exit *egress.Exit
	// subscriptions is the list the exit is built from, edited in the panel.
	// nil means this deployment keeps no list of its own.
	subscriptions *subscriptions.Store
	// rotate asks the proxy controller for another exit address. nil means the
	// deployment cannot change its exit.
	rotate func(ctx context.Context) (string, error)
	// ledger is the exit verdict store. nil when the deployment has no rotation.
	ledger *egress.Ledger
	// prime chooses the first live node at startup. nil means the deployment
	// has no controller.
	prime func(ctx context.Context) (string, error)
	// burn records the node carrying traffic as spent. nil means burn decisions
	// are not persisted.
	burn func(ctx context.Context, reason string) error
	// fail records the node carrying traffic as dead after a transport error.
	fail func(ctx context.Context, reason string) error
	// current reports the node this process last selected. A request records it
	// before an attempt so a verdict names the node it actually used.
	current func() string
	// burnNode and failNode record a verdict only while the named node is still
	// the exit, which keeps a concurrent session from burning the node another
	// request has just selected.
	burnNode func(ctx context.Context, name, reason string) error
	failNode func(ctx context.Context, name, reason string) error
	// proxy reports the live rotation strategy.
	proxy   func() bool
	handler http.Handler
}

// build assembles the daemon from the configuration.
//
// The order of the steps matters: each next one makes use of the previous. The
// log is opened first, because any failure further on has to be reported into
// it; the state comes before the providers, because the mechanisms write
// counters into it.
func build(cfg *config.Config) (*daemon, error) {
	d := &daemon{cfg: cfg}

	// The log. Rotation is done at open time: that is the only moment when the
	// file can be moved without racing the writers.
	logger, logErr := state.OpenLogger(cfg.Paths.LogFile)
	if logErr != nil {
		// The log is not critical: the daemon works without it too, and the
		// cause is visible on stderr. Refusing to start because of the log
		// would be disproportionate.
		fmt.Fprintf(os.Stderr, "warning: log unavailable: %v\n", logErr)
	}
	d.log = logger
	if d.log != nil {
		d.log.SetEnabled(cfg.Logging.Val)
	}

	// The state.
	st, err := state.OpenWithRetention(cfg.Paths.StateFile, cfg.Cleanup.Stats.RetentionDays())
	if err != nil {
		// A corrupted file does not block the start: the counters are for
		// reference only.
		if d.log != nil {
			d.log.Warn("state: %v", err)
		}
	}
	d.state = st

	// The providers. The log goes to the catalog refreshers: a poll failure has
	// no caller to return to, and the log is the only place it can be reported.
	var buildLog func(string, ...any)
	if d.log != nil {
		buildLog = d.log.Warn
	}
	providers, err := catalog.BuildWithLog(cfg, buildLog)
	if err != nil {
		return nil, fmt.Errorf("providers: %w", err)
	}
	d.providers = providers

	// The key rotation mechanisms.
	expandKeyPlaceholders(cfg)
	d.keys = newKeyRegistry(cfg, d.providers, d.log)

	tpReg := transport.NewRegistryWithDefaults()
	tr, err := tpReg.Build(transport.ID(cfg.Transport.Val), transportSettings(cfg))
	if err != nil {
		return nil, fmt.Errorf("transport: %w", err)
	}
	d.transport = tr

	providerTransports := make(map[provider.ID]transport.Transport)
	for _, p := range d.providers.All() {
		pid := string(p.ID())
		if pc, ok := cfg.Providers[pid]; ok && pc.Transport != "" {
			tID := transport.ID(pc.Transport)
			tSettings := providerTransportSettings(cfg, pc)
			ptr, err := tpReg.Build(tID, tSettings)
			if err != nil {
				return nil, fmt.Errorf("transport for provider %q: %w", pid, err)
			}
			providerTransports[p.ID()] = ptr
		}
	}
	d.transports = providerTransports

	// The egress address.
	//
	// The resolver is handed a way to make a transport of its own for a given
	// family: the observation has to travel the same path as the requests, or it
	// describes a different path. A failure to observe is not fatal — the
	// counters are then kept without an address.
	d.egress = d.resolverFor(d.transport, cfg)

	// One resolver per provider path.
	//
	// The address is a property of the path, not of the host. A deployment may
	// send one provider out through the tunnel and another through the host's
	// own routing, and a single resolver would label the second with the first's
	// address: the counters would be wrong and a rotation would compare the
	// wrong number. Providers that share a transport share the observation.
	d.resolvers = make(map[provider.ID]*egress.Resolver, len(d.providers.All()))
	seen := make(map[transport.Transport]*egress.Resolver)
	for _, p := range d.providers.All() {
		t := d.transport
		if ptr, ok := d.transports[p.ID()]; ok && ptr != nil {
			t = ptr
		}
		if r, ok := seen[t]; ok {
			d.resolvers[p.ID()] = r
			continue
		}
		r := d.resolverFor(t, cfg)
		seen[t] = r
		d.resolvers[p.ID()] = r
	}

	// The exit rotation, when the deployment names a proxy controller.
	//
	// Absence is a normal deployment, not a defect: a direct transport cannot
	// change its exit, and there a quota refusal is the client's to see. When
	// the controller is named, the rotator is built here — the request path
	// must not dial the controller's address out of its own configuration on
	// every refusal.
	if cfg.Rotation.Enabled() {
		ledger, err := egress.OpenLedger(filepath.Join(cfg.Paths.StateDir, "egress.json"))
		if err != nil {
			return nil, err
		}
		d.ledger = ledger
		rot, err := egress.NewRotator(egress.RotatorConfig{
			Controller: cfg.Rotation.Controller,
			Group:      cfg.Rotation.Group,
			Mode:       cfg.Rotation.Mode,
			Secret:     cfg.Rotation.Secret,
			ProbeURL:   cfg.Rotation.ProbeURL,
			ProbeCount: cfg.Rotation.ProbeCount,
			Ping:       cfg.Rotation.Ping(),
			Ledger:     ledger,
		})
		if err != nil {
			return nil, fmt.Errorf("rotation: %w", err)
		}
		d.rotate = func(ctx context.Context) (string, error) {
			name, err := rot.Rotate(ctx)
			if err != nil {
				return "", err
			}
			// The pools hold tunnels opened through the address just left, and a
			// reused one would defeat the rotation silently: the next request
			// would leave from the node the rotation was meant to abandon.
			d.closeIdle()
			return name, nil
		}
		d.prime = rot.Prime
		d.burn = func(ctx context.Context, reason string) error {
			if _, err := rot.BurnCurrent(ctx, reason); err != nil {
				return err
			}
			d.closeIdle()
			return nil
		}
		d.fail = func(ctx context.Context, reason string) error {
			if _, err := rot.FailCurrent(ctx, reason); err != nil {
				return err
			}
			d.closeIdle()
			return nil
		}
		d.current = rot.Current
		d.burnNode = func(ctx context.Context, name, reason string) error {
			if _, err := rot.BurnIfCurrent(ctx, name, reason); err != nil {
				return err
			}
			d.closeIdle()
			return nil
		}
		d.failNode = func(ctx context.Context, name, reason string) error {
			if _, err := rot.FailIfCurrent(ctx, name, reason); err != nil {
				return err
			}
			d.closeIdle()
			return nil
		}
		d.proxy = func() bool { return rot.Mode() == egress.ModeProxy }
		d.exit = &egress.Exit{Rotator: rot}
		if cfg.Refresh.Enabled() {
			// The panel and the refresh share one list: the panel edits it and the
			// builder is handed a rendering of it. Opening it here rather than when
			// the panel asks keeps a broken file a startup error, not a dead button.
			store, err := subscriptions.Open(cfg.Refresh.Subscriptions)
			if err != nil {
				return nil, err
			}
			d.subscriptions = store
			f, err := egress.NewRefresher(egress.RefreshConfig{
				Command:    cfg.Refresh.Command,
				Sources:    store,
				FetchProxy: cfg.Rotation.PingProxy,
				Out:        cfg.Refresh.Out,
				Check:      cfg.Refresh.Check,
				Rotator:    rot,
				Ledger:     ledger,
				Log:        d.log,
			})
			if err != nil {
				return nil, fmt.Errorf("egress refresh: %w", err)
			}
			d.exit.Refresher = f
		}
	}

	d.handler = d.buildHandler()
	return d, nil
}

// buildHandler assembles the surfaces into a single handler.
//
// THE TOKEN CHECK WRAPS BOTH SURFACES. This is fundamental: the models surface
// spends the operator's quota — it goes to the provider on their behalf — while
// the control surface can change keys. Either of the two being open makes server
// mode an open relay, so the check sits around the whole router, not inside one
// of the surfaces.
//
// Previously the check existed only inside the control surface, and the models
// surface stayed open: anyone who found the port could spend the quota.
func (d *daemon) buildHandler() http.Handler {
	root := http.NewServeMux()

	// The OpenAI surface.
	gw := &gateway.Handler{
		Providers: d.providers,
		Transport: d.transport,
		TransportFor: func(id provider.ID) gateway.RoundTripperFactory {
			if t, ok := d.transports[id]; ok && t != nil {
				return t
			}
			return d.transport
		},
		State:     d.state,
		Log:       d.log,
		Addresses: d.egress,
		AddressesFor: func(id provider.ID) gateway.AddressResolver {
			if r, ok := d.resolvers[id]; ok && r != nil {
				return r
			}
			return nil
		},
		RotateFor: func(id provider.ID) bool {
			return d.cfg.RotatesProvider(string(id))
		},
		KeyRotation:     d.keys.rotationMap(),
		DefaultProvider: d.keys.firstProvider(),
		// The credential axis reaches the request path here. Without it the
		// gateway would fall back to the pool's presence, and a pool configured
		// under "anonymous" would be spent — the very thing the axis exists to
		// prevent.
		//
		// The adapter converts the provider identifier: the configuration speaks
		// in plain strings, while the gateway identifies providers by their own
		// type, and neither package should have to learn the other's spelling.
		Credential: func(id provider.ID) string { return d.cfg.CredentialFor(string(id)) },
		Account:    func(id provider.ID) string { return d.cfg.AccountFor(string(id)) },

		// The silence budgets reach the request path here. Without them the
		// gateway has only the numbers a provider declares for itself, and a
		// provider that declares none leaves a request waiting on a connection
		// that has gone quiet — which is what the client sees as a daemon that
		// has hung.
		//
		// Where both exist the provider's numbers win: they are part of ITS
		// contract, and the pause a reasoning model holds is why they are
		// per-model at all.
		FirstEventTimeout: d.cfg.FirstEventTimeout.Val,
		IdleTimeout:       d.cfg.IdleTimeout.Val,

		// The repeat policy reaches the request path here. It is inert until
		// the operator raises the attempt count: one client request is one
		// provider request by default.
		//
		// The rotation is passed as a function rather than a client: the
		// gateway decides WHEN a different exit is the answer, and the rotator
		// knows HOW to obtain one. Neither needs the other's configuration.
		Retry:    gateway.RetryPolicy{Attempts: d.cfg.Retry.Attempts, Delay: d.cfg.Retry.Delay},
		Rotate:   d.rotate,
		Burn:     d.burn,
		Fail:     d.fail,
		Current:  d.current,
		BurnNode: d.burnNode,
		FailNode: d.failNode,
		Proxy:    d.proxy,
	}
	gw.AllRoutes(root)

	// The control surface.
	ctrl := &control.Handler{
		Providers:     d.providers,
		KeyRotation:   d.keys,
		State:         d.state,
		Log:           d.log,
		Config:        d.cfg,
		Transports:    transportIDs(),
		Exit:          d.exitControl(),
		Ledger:        d.ledger,
		Subscriptions: d.subscriptions,
		Egress:        d.egress,
		StartTime:     time.Now(),
		Version:       version(),
		Commit:        commit(),
		Updater:       update.NewChecker(commit()),
	}
	ctrl.Routes(root)

	// Serve the Web UI at root "/" when no API endpoint matched.
	root.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			webui.Handler().ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})

	// The access check on top of both surfaces.
	//
	// The control surface receives the "token already checked" mark so that it
	// does not check it a second time: a double check is not an error, but it
	// would mean two places where one question is decided.
	return requireToken(root, d.cfg)
}

// exitControl hands the panel the movable exit. It answers nil when the
// deployment has none: a typed nil in an interface is not nil, and the routes
// would then be registered with nothing behind them.
func (d *daemon) exitControl() control.ExitControl {
	if d.exit == nil {
		return nil
	}
	return d.exit
}

// serve starts the daemon and runs until a stop signal.
func (d *daemon) serve(ctx context.Context) error {
	if err := d.transport.Start(ctx); err != nil {
		return fmt.Errorf("starting the transport: %w", err)
	}
	defer d.transport.Stop()

	for pid, t := range d.transports {
		if err := t.Start(ctx); err != nil {
			return fmt.Errorf("starting transport for provider %q: %w", pid, err)
		}
		defer t.Stop()
	}

	// The egress observation starts before the listener, on purpose: the first
	// request must be attributable to an address, and an observation started
	// later would leave the first request of the session uncounted by address.
	// It cannot fail in a way that matters — an address that could not be learned
	// leaves the counters without one.
	if err := d.egress.Start(ctx); err != nil && d.log != nil {
		d.log.Warn("egress: %v", err)
	}
	defer d.egress.Stop()

	// The observations of the other paths start with the same reasoning, and a
	// shared resolver is started once: two providers on one transport measure
	// one address, and starting it twice would open two polls on one path.
	started := map[*egress.Resolver]bool{d.egress: true}
	for _, r := range d.resolvers {
		if r == nil || started[r] {
			continue
		}
		started[r] = true
		if err := r.Start(ctx); err != nil && d.log != nil {
			d.log.Warn("egress: %v", err)
		}
		defer r.Stop()
	}

	// Choose a working exit before the first request. The controller starts
	// with its first member, which proxprobe makes DIRECT: leaving it there
	// would send provider traffic from the host's address while the panel
	// shows a configured proxy. A failure is not fatal — the gateway still
	// answers, and the next quota refusal asks for another node.
	if d.prime != nil {
		go func() {
			pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			name, err := d.prime(pctx)
			if err != nil {
				if d.log != nil {
					d.log.Warn("egress: choosing the first live exit: %v", err)
				}
				return
			}
			d.closeIdle()
			if d.log != nil {
				d.log.Info("egress: exit %q selected", name)
			}
		}()
	}

	// The rebuild of the exit's node list starts here, before the listener: a
	// profile that was rebuilt by an earlier run is already loaded by the
	// controller, and the interval is the one the file named. A failure is not
	// fatal — the gateway works with the list the controller has.
	if d.exit != nil && d.exit.Refresher != nil {
		d.exit.SetInterval(d.cfg.Refresh.Interval)
		d.exit.Refresher.Start(ctx)
	}

	// The janitor removes what the retention schedule no longer keeps. It runs
	// for the lifetime of the daemon and re-reads the schedule every cycle, so
	// a change made in the panel takes effect without a restart.
	go d.runCleanup(ctx)

	// The catalog refresh starts before the listener too, and for the same
	// reason: reads come out of memory, so a catalog that is still empty would
	// answer 404 to every request until the first poll. Start waits for that
	// first read, and a failure is not fatal — the poller keeps trying and the
	// gateway works, minus the models it cannot name.
	startPollers(ctx, d.providers)
	defer stopPollers(d.providers)

	srv := &http.Server{
		Addr:              d.cfg.Listen.Val,
		Handler:           d.handler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	ln, err := net.Listen("tcp", d.cfg.Listen.Val)
	if err != nil {
		return fmt.Errorf("address %s is taken: %w", d.cfg.Listen.Val, err)
	}

	// The identifier is written AFTER the listener is bound, so a file that
	// exists always names a daemon that reached the point of serving. Writing
	// it earlier would leave a claim behind on the failure paths above, and a
	// stale claim is what makes `stop` signal an unrelated process.
	//
	// A failure here is not fatal: the daemon works without the file, and the
	// only thing lost is the ability to stop it by file. Refusing to start
	// over a bookkeeping file would trade a working gateway for a tidy
	// directory.
	if err := writePIDFile(d.cfg.Paths.PIDFile); err != nil && d.log != nil {
		d.log.Warn("cannot write the pid file %s: %v", d.cfg.Paths.PIDFile, err)
	}
	defer removePIDFile(d.cfg.Paths.PIDFile)

	if d.log != nil {
		d.log.Info("daemon started on %s, mode %s, transport %s, providers %d",
			d.cfg.Listen.Val, d.cfg.Mode.Val, d.cfg.Transport.Val, d.providers.Len())
		if d.cfg.Mode.Val == config.ModeServer {
			switch {
			case d.cfg.PublicURL.Val != "":
				d.log.Info("server mode: point the dsh plugin at %s (provider base URL; token required)", d.cfg.PublicURL.Val)
			case strings.HasPrefix(d.cfg.Listen.Val, "0.0.0.0:") || strings.HasPrefix(d.cfg.Listen.Val, "[::]:"):
				d.log.Warn("server mode: listen is %s but public_url is empty; set public_url so clients know where to connect", d.cfg.Listen.Val)
			default:
				d.log.Info("server mode: point the dsh plugin at http://%s (token required)", d.cfg.Listen.Val)
			}
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		// Clean shutdown: wait for the current requests to finish so as not
		// to cut streams off in the middle.
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		if d.log != nil {
			d.log.Info("daemon stopped")
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// runCleanup is the retention janitor. The schedule is read on every 30-second
// wake-up rather than latched at start: the panel can change it live, and a
// latched interval would keep the old cadence until restart. Thirty seconds is
// the granularity of the schedule's reaction, not of the retention itself.
func (d *daemon) runCleanup(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	last := make(map[string]time.Time)
	for {
		p := d.cfg.Snapshot().Cleanup
		now := time.Now()
		for _, target := range []struct {
			name string
			item config.CleanupItem
		}{
			{"stats", p.Stats},
			{"logs", p.Logs},
			{"egress", p.Egress},
		} {
			if !target.item.Enabled() {
				continue
			}
			if prev, ok := last[target.name]; ok && now.Sub(prev) < target.item.Interval {
				continue
			}
			d.cleanupItem(now, target.name, target.item)
			last[target.name] = now
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *daemon) cleanupItem(now time.Time, id string, item config.CleanupItem) {
	if !item.Enabled() {
		return
	}
	removed := 0
	unit := ""
	switch id {
	case "stats":
		unit = "stats days"
		if d.state != nil {
			n, err := d.state.Prune()
			if err != nil && d.log != nil {
				d.log.Warn("cleanup: statistics: %v", err)
			}
			removed = n
		}
	case "logs":
		unit = "log generations"
		logPath := d.cfg.Paths.LogFile
		if d.log != nil && d.log.Path() != "" {
			logPath = d.log.Path()
		}
		if logPath != "" {
			n, err := state.PruneLogs(logPath, time.Duration(item.Days)*24*time.Hour)
			if err != nil && d.log != nil {
				d.log.Warn("cleanup: logs: %v", err)
			}
			removed = n
		}
	case "egress":
		unit = "exit records"
		if d.ledger != nil {
			n, err := d.ledger.Prune(now, time.Duration(item.Days)*24*time.Hour)
			if err != nil && d.log != nil {
				d.log.Warn("cleanup: egress ledger: %v", err)
			}
			removed = n
		}
	}
	if removed > 0 && d.log != nil {
		d.log.Info("cleanup: removed %d %s", removed, unit)
	}
}

// cmdUp starts the daemon.
func cmdUp(args []string) error {
	f, err := parseFlags(args)
	if err != nil {
		return err
	}
	if f == nil {
		return nil
	}

	cfg, err := loadConfigFor(f)
	if err != nil {
		return err
	}

	// Printing the effective configuration is useful in itself, and also as a
	// way to check the merging of the levels without starting anything.
	if f.printConfig {
		return printEffectiveConfig(cfg)
	}

	d, err := build(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if d.log != nil {
			_ = d.log.Close()
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return d.serve(ctx)
}

// buildVersion and buildCommit are injected at build time through -ldflags.
var buildVersion, buildCommit string

// commit reports the full git revision of the build. The injected value wins
// because a fetched Nix source tree has no .git for the toolchain to stamp.
// A plain go build falls back to the embedded VCS stamp.
func commit() string {
	if buildCommit != "" {
		return buildCommit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value
			}
		}
	}
	return ""
}

// version reports the build version.
//
// The order matters, because the injected value is absent in builds that were
// not produced by the release recipe. A development build used to answer
// "unknown", which is exactly the case where the version is most useful: a
// failure gets reported from a binary whose provenance nobody recorded.
//
// So the injected value is preferred, and the module version embedded by the
// toolchain is the fallback. That second source needs no flags at all, and it
// is populated when the binary is built from a module (which includes
// `go install`). Only when both are empty — a plain `go build` in a working
// copy — does the result stay unknown, and then the revision suffix still
// identifies the checkout it came from.
func version() string {
	if v := buildVersion; v != "" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
		// A working-copy build carries no version, but the toolchain records
		// the revision it was made from. Reporting that is what turns an
		// otherwise anonymous binary back into a traceable one.
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				if len(s.Value) > 12 {
					return "devel+" + s.Value[:12]
				}
				return "devel+" + s.Value
			}
		}
	}
	return "unknown"
}

// transportSettings returns the transport's settings with the addressing axis
// folded in.
//
// The family is a first-class axis, while the transport also carries a bag of
// keys of its own. Folding rather than replacing keeps whatever a particular
// transport needs; the family key belongs to the axis, so the axis wins — two
// places holding one value is how the value ends up disagreeing with itself.
//
// This is the whole of the plumbing: the transport has pinned the address family
// all along, and the axis was simply never reaching it.
func transportSettings(cfg *config.Config) map[string]any {
	settings := make(map[string]any, len(cfg.TransportConfig)+1)
	for k, v := range cfg.TransportConfig {
		settings[k] = v
	}
	settings["family"] = cfg.Family.Val
	return settings
}

// providerTransportSettings assembles settings for a provider's own transport.
func providerTransportSettings(cfg *config.Config, pc config.ProviderConfig) map[string]any {
	src := pc.EffectiveTransportConfig(cfg.TransportConfig)
	settings := make(map[string]any, len(src)+1)
	for k, v := range src {
		settings[k] = v
	}
	if _, ok := settings["family"]; !ok {
		settings["family"] = cfg.Family.Val
	}
	return settings
}

// transportIDs returns the available transports as strings.
//
// The interfaces need strings, not typed identifiers: they build a choice out of
// them, and the typing adds nothing there.
func transportIDs() []string {
	ids := transport.NewRegistryWithDefaults().IDs()
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, string(id))
	}
	return out
}

// startPollers starts the providers that keep their catalog fresh themselves.
//
// Type-asserted rather than declared on Provider: a provider whose catalog is a
// constant has nothing to refresh, and requiring the method of everyone would
// put two do-nothing implementations in the codebase to satisfy an interface.
//
// A provider that fails to warm up is NOT reported here: Start does not fail, it
// leaves the catalog empty and keeps retrying. The failure is visible in the
// poller's log line instead, where the reason is.
func startPollers(ctx context.Context, reg *provider.Registry) {
	for _, p := range reg.All() {
		if polling, ok := p.(provider.Polling); ok {
			polling.Start(ctx)
		}
	}
}

// stopPollers ends the catalog refreshers.
func stopPollers(reg *provider.Registry) {
	for _, p := range reg.All() {
		if polling, ok := p.(provider.Polling); ok {
			_ = polling.Stop()
		}
	}
}

// resolverFor builds an address observation for one transport.
//
// The observation has to travel the same path as the requests it describes, or
// it measures a different path: under direct routing the address is observed
// through a transport of the family being measured, because the family is what
// the observation is about, while under any other transport the family axis is
// inert — the path is the transport's own, and asking for a family would
// describe a route that is not used.
func (d *daemon) resolverFor(t transport.Transport, cfg *config.Config) *egress.Resolver {
	path := func(family string) (http.RoundTripper, error) {
		if t == nil || t.ID() == transport.Direct {
			return transport.Pinned(family), nil
		}
		return t.RoundTripper()
	}
	return egress.New(egress.Config{
		Families:  egress.FamiliesFor(cfg.Family.Val),
		URL:       cfg.EgressURL.Val,
		Transport: path,
		Log:       d.log,
	})
}

// closeIdle drops pooled connections everywhere they are held.
//
// Both the request path and the address observation have their own pool, and
// both are pinned to the exit they were opened through. One is closed here by
// the same call the other is: the transports.
func (d *daemon) closeIdle() {
	closers := []any{d.transport}
	for _, t := range d.transports {
		closers = append(closers, t)
	}
	for _, c := range closers {
		if closer, ok := c.(interface{ CloseIdleConnections() }); ok && closer != nil {
			closer.CloseIdleConnections()
		}
	}
}
