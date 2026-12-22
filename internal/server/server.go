// Package server builds and runs the Outpost API server on apikit.
package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/brief"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/delegation"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/mcp"
	"github.com/agent-fox-dev/outpost/internal/mentions"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/rules"
	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/store"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
	"github.com/agent-fox-dev/outpost/internal/web"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// MountPoint is where the API is served, whatever config.toml says: apikit's
// CLI client addresses the API under this fixed prefix.
const MountPoint = "/api/v1"

// Options configure New.
type Options struct {
	// AdminEmail is the bootstrap admin email, required on the first start.
	AdminEmail string
	// TeamName names the team created on the first start; later starts
	// ignore it.
	TeamName string
	// Stdout receives the bootstrap admin token, once, on the first start.
	// Nil means os.Stdout.
	Stdout io.Writer
	// Pre is middleware run before every other on each request, outermost
	// first; tests use it to observe exchanges.
	Pre []echo.MiddlewareFunc
	// AuditPruneEvery is how often the running server removes audit entries
	// older than a year; zero means audit.PruneEvery.
	AuditPruneEvery time.Duration
	// Engine is the container engine the server runs containers on; nil
	// means engine.Unavailable, whose every call fails as unreachable.
	Engine engine.Engine
	// OpenHub opens the workspaces' hubs for the workspace handlers; nil
	// means hub.Open. Tests point it at fakes.
	OpenHub func(hub.Spec) (hub.Hub, error)
	// TaskCPUs and TaskMemoryMB limit each task's container; zero means 2
	// CPUs and 4096 MiB.
	TaskCPUs     float64
	TaskMemoryMB int
	// MaxAwake is how many tasks may have a running container at once;
	// zero means 40.
	MaxAwake int
	// SweepEvery is how often the running server deletes the volumes of
	// tasks archived long ago; zero means tasks.SweepEvery.
	SweepEvery time.Duration
	// EventsPruneEvery is how often the running server deletes events
	// older than 7 days; zero means events.PruneEvery.
	EventsPruneEvery time.Duration
	// EventKeepalive is how often an idle event stream sends a comment
	// line; zero means events.KeepaliveEvery.
	EventKeepalive time.Duration
	// SessionURL is the URL sessions reach the server at, from
	// --session-url; empty means OUTPOST_SESSION_URL, else the bound port
	// on host.containers.internal.
	SessionURL string
	// SessionRenewEvery is how often the running sessions' tokens are
	// checked; zero means sessions.RenewEvery.
	SessionRenewEvery time.Duration
	// Now is the clock of the task rules: sleep, check-ins, CI waits and
	// tickets; nil means time.Now. Session tokens and apikit keep the
	// real time.
	Now func() time.Time
	// IdleScale multiplies the idle timeout, the 15 minutes without a
	// client and the 60 minutes of a CI wait; zero means 1.
	IdleScale float64
	// SleepCheckEvery, CheckinTick and CIPollEvery are how often the idle
	// tasks are checked for sleep, the due check-ins delivered and the CI
	// waits polled; zero means 1 minute, 30 s and 60 s.
	SleepCheckEvery time.Duration
	CheckinTick     time.Duration
	CIPollEvery     time.Duration
	// TaskNetwork is the container network every task joins, on which the
	// server reaches the tasks' services; empty means outpost.
	TaskNetwork string
	// NotifyTick is how often the notification worker delivers; zero
	// means 5 s.
	NotifyTick time.Duration
	// Logger is the server's logger; nil means slog.Default().
	Logger *slog.Logger
	// NotifyCommand is run with sh -c for each workspace turning red or
	// held and each decision, the event as JSON on its standard input;
	// empty for none.
	NotifyCommand string
	// GuardBinary is the outpost binary copied into each claude-code
	// session's volume as its guard; empty means os.Executable().
	GuardBinary string
	// ReviewTimeout bounds the reviewer's run; zero means 60 s.
	ReviewTimeout time.Duration
	// GuardRetryWindow and GuardRetryEvery are how long and how often the
	// guard retries a server it cannot reach; zero means 60 s and 5 s.
	GuardRetryWindow, GuardRetryEvery time.Duration
	// GuardPollWait is how long one poll of the guard waits for a
	// verdict; zero means 60 s.
	GuardPollWait time.Duration
	// EgressAddr is the address of the egress proxy, from --egress-addr;
	// empty means :3128. An address that cannot be bound is logged and
	// the server runs without the proxy.
	EgressAddr string
	// EgressDial dials the proxy's upstream connections; nil means a
	// net.Dialer.
	EgressDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// PreviewWait and TerminalWait bound how long a preview request waits
	// for its port and a terminal for its task's container; zero means
	// 30 s and 60 s.
	PreviewWait  time.Duration
	TerminalWait time.Duration
	// IssueTick is how often the items' issue updates due are sent; zero
	// means rules.IssueTick, and a negative one runs no loop.
	IssueTick time.Duration
	// BriefTick is how often the briefs due are sent; zero means
	// brief.Tick, and a negative one runs no loop.
	BriefTick time.Duration
	// SpawnsPerDay is how many children the team's tasks may spawn in a
	// UTC day; zero means delegation.SpawnsPerDay.
	SpawnsPerDay int
	// ProxyGitLabHosts are the hosts of self-managed GitLab instances the
	// egress proxy binds GITLAB_TOKEN to, besides gitlab.com.
	ProxyGitLabHosts []string
	// UpstreamRoots verify the certificates of the hosts the egress proxy
	// intercepts for; nil means the system's.
	UpstreamRoots *x509.CertPool
	// CABundlePaths are where a task's image may keep its CA bundle, tried
	// in order; nil means /etc/ssl/certs/ca-certificates.crt,
	// /etc/pki/tls/certs/ca-bundle.crt and /etc/ssl/cert.pem.
	CABundlePaths []string
	// CodexTimeout bounds a refresh of a Codex ChatGPT login; zero means
	// 10 s.
	CodexTimeout time.Duration
	// ItemTick is how often the item loop starts the items' due steps;
	// zero means items.ItemTick, and a negative one runs no loop.
	ItemTick time.Duration
	// GateTimeout bounds the gate of an item's version; zero means
	// items.GateTimeout.
	GateTimeout time.Duration
}

// StartError is a failure met before the server serves. `outpost serve`
// prints its message alone on stderr and exits 1.
type StartError struct {
	Err error
}

func (e *StartError) Error() string { return e.Err.Error() }
func (e *StartError) Unwrap() error { return e.Err }

func startErr(err error) error { return &StartError{Err: err} }

// Server is a built Outpost server, ready to Start.
type Server struct {
	api    *apikit.Server
	db     *apikit.DB
	teamID string
	vault  *vault.Vault
	engine engine.Engine

	pruneEvery  time.Duration
	stopPruner  func()
	sweepEvery  time.Duration
	stopSweeper func()
	notify      *notify.Worker
	runner      *tasks.Runner

	eventsPruneEvery time.Duration
	stopEvents       func()
	stream           *events.Handler

	sessionURL  func() string
	renewEvery  time.Duration
	stopRenewer func()

	reviewTimeout time.Duration
	egress        *guard.Egress
	ca            *intercept.CA
	items         *items.Handlers
	brief         *brief.Handlers
	rules         *rules.Handlers
}

// New loads the configuration, opens the database, runs the bootstrap,
// creates the team on the first start and mounts the API. Every error it
// returns is a *StartError.
func New(ctx context.Context, opts Options) (*Server, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	cfg, err := apikit.LoadConfig()
	if err != nil {
		return nil, startErr(err)
	}
	cfg.Server.MountPoint = MountPoint

	db, err := apikit.OpenDatabase(cfg.Database.Path)
	if err != nil {
		return nil, startErr(fmt.Errorf("opening the database: %w", err))
	}
	s, err := build(ctx, cfg, db, opts, stdout)
	if err != nil {
		_ = db.Close() // the build's error is the one to report
		return nil, startErr(err)
	}
	return s, nil
}

func build(ctx context.Context, cfg *apikit.Config, db *apikit.DB, opts Options, stdout io.Writer) (*Server, error) {
	var bootstrapped bool
	if err := db.SqlDB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM admin_config WHERE key = 'admin_token_hash')`,
	).Scan(&bootstrapped); err != nil {
		return nil, fmt.Errorf("reading the bootstrap state: %w", err)
	}
	if !bootstrapped && strings.TrimSpace(opts.AdminEmail) == "" {
		return nil, errors.New("the first start needs the bootstrap admin email: give --admin-email or set OUTPOST_ADMIN_EMAIL")
	}

	// apikit writes the admin_token file without creating its directory.
	if err := os.MkdirAll(apikit.ConfigDir(), 0o700); err != nil {
		return nil, fmt.Errorf("creating the configuration directory: %w", err)
	}
	err := apikit.Bootstrap(ctx, db, apikit.BootstrapOptions{AdminEmail: opts.AdminEmail})
	switch {
	case errors.Is(err, apikit.ErrBootstrapComplete):
		if err := printAdminToken(stdout); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}

	if err := store.Migrate(ctx, db.SqlDB); err != nil {
		return nil, err
	}
	// The secret key is loaded before anything listens: a start whose key
	// cannot open the values already sealed serves nothing.
	v, err := loadVault(ctx, db)
	if err != nil {
		return nil, err
	}
	// The egress proxy's CA, made on the first start and kept after.
	ca, err := intercept.LoadCA(ctx, db.SqlDB, v)
	if err != nil {
		return nil, err
	}
	// Entries older than a year go at every start that goes on to serve,
	// then every pruneEvery while the server runs; a refused start leaves
	// the log as it was.
	if err := audit.Prune(ctx, db.SqlDB, time.Now()); err != nil {
		return nil, fmt.Errorf("pruning the audit log: %w", err)
	}
	// Events older than 7 days go at every start, then every
	// eventsPruneEvery while the server runs.
	if err := events.Prune(ctx, db, time.Now()); err != nil {
		return nil, fmt.Errorf("pruning the events: %w", err)
	}
	teamID, err := team.EnsureTeam(ctx, db, opts.TeamName)
	if err != nil {
		return nil, err
	}

	api := apikit.NewServer(cfg, func() error { return db.Ping(context.Background()) })
	e := api.Echo()
	e.Pre(opts.Pre...)
	providers := make([]string, 0, len(cfg.OAuth.Providers))
	for _, p := range cfg.OAuth.Providers {
		providers = append(providers, p.Name)
	}
	// Middleware added with Use runs inside apikit's own (request id,
	// security headers, logging, recovery), once Echo has chosen the route.
	e.Use(signIn(MountPoint+"/auth/callback", providers, cfg.Server.MaxBodyBytes()))
	e.Use(adminTokenOnly(db))
	// A session token reaches only its task's routes, apikit's own
	// included.
	e.Use(sessions.Limit(db))
	e.Use(redactInviteToken(MountPoint + "/invites/:token/accept"))
	e.Use(redactUIToken)

	// Routes added to the API group before MountHandlers need no credential.
	api.APIGroup().GET("/openapi.yaml", serveOpenAPI)

	// apikit captures the hook when the handlers are mounted.
	api.OnAfterUserCreate(team.JoinBootstrapAdmin(teamID))
	if err := api.MountHandlers(db, Scopes...); err != nil {
		return nil, fmt.Errorf("mounting the API: %w", err)
	}

	// Routes added to the API group after MountHandlers sit behind apikit's
	// credential check; the team's endpoints sit behind membership as well.
	teamGroup := api.APIGroup().Group("/team", team.RequireMember(db.SqlDB, teamID))
	teamGroup.GET("", team.GetTeam(db.SqlDB, teamID))
	invites := &team.Invites{DB: db, TeamID: teamID, ExternalURL: cfg.Server.ExternalURL}
	invites.Register(teamGroup, api.APIGroup())
	members := &team.Members{DB: db, TeamID: teamID}
	members.Register(teamGroup)

	// The personal endpoints serve a member's own accounts and secrets:
	// membership, then a person rather than the admin token, then the PAT
	// scope me:manage.
	meGroup := api.APIGroup().Group("/me",
		team.RequireMember(db.SqlDB, teamID), team.RequirePerson, requirePermission("me", "manage"))
	agentAccounts := &accounts.Handlers{DB: db, Vault: v, TeamID: teamID}
	agentAccounts.Register(meGroup, teamGroup)
	memberSecrets := &secrets.Handlers{DB: db, Vault: v, TeamID: teamID}
	memberSecrets.Register(meGroup, teamGroup)
	(&notify.Handlers{DB: db, Vault: v}).Register(meGroup)
	briefs := &brief.Handlers{DB: db, TeamID: teamID, Options: brief.Options{Tick: opts.BriefTick, Now: opts.Now, Logger: opts.logger()}}
	briefs.Register(meGroup, api.APIGroup())
	teamGroup.GET("/audit", team.AdminOnly(db.SqlDB, audit.ReadHandler(db.SqlDB)))

	eng := opts.Engine
	if eng == nil {
		eng = engine.Unavailable
	}
	// The workspace endpoints sit behind membership; their writes need
	// workspaces:admin and the Admin role.
	openHub := opts.OpenHub
	if openHub == nil {
		openHub = hub.Open
	}
	ws := &workspaces.Handlers{DB: db, Vault: v, Engine: eng, OpenHub: openHub, TeamID: teamID}
	ws.Register(api.APIGroup())

	// The event stream sits behind membership and the scope team:read.
	keepalive := opts.EventKeepalive
	if keepalive <= 0 {
		keepalive = events.KeepaliveEvery
	}
	stream := &events.Handler{DB: db, TeamID: teamID, Keepalive: keepalive}
	stream.Register(api.APIGroup())

	// MCP sits behind apikit's credential check only: the REST request a
	// tool runs through the router applies every other check.
	(&mcp.Handler{Router: api.Echo()}).Register(api.APIGroup())

	sessionURL := sessionURLOf(api, opts.SessionURL)
	itemHandlers := &items.Handlers{
		DB: db, Vault: v, Engine: eng, OpenHub: hub.Open, TeamID: teamID,
		Options: items.Options{
			ItemTick: opts.ItemTick, Now: opts.Now, Logger: opts.logger(),
			CPUs: opts.TaskCPUs, MemoryMB: opts.TaskMemoryMB, Network: opts.TaskNetwork,
			ProxyCA: ca.CertPEM(), CABundlePaths: opts.CABundlePaths, SessionURL: sessionURL,
			GateTimeout: opts.GateTimeout,
		},
	}
	runner, taskOpts, egress := startTasks(ctx, api, db, v, ca, eng, teamID, opts, sessionURL, itemHandlers)
	// The loop's work reaches tasks, such as a spawned item's parent,
	// through the runner.
	itemHandlers.Options.Context = func(ctx context.Context) context.Context { return tasks.WithRunner(ctx, runner) }
	startItems(ctx, api, itemHandlers)
	// The answers recorded as rules, and the rule decisions, reach the
	// rule writer through every request's context.
	ruleHandlers := &rules.Handlers{DB: db, Vault: v, Engine: eng, OpenHub: hub.Open, TeamID: teamID,
		Options: rules.Options{CPUs: opts.TaskCPUs, MemoryMB: opts.TaskMemoryMB, Network: opts.TaskNetwork, Logger: opts.logger()}}
	api.Echo().Use(ruleHandlers.Middleware)
	ruleHandlers.Register(api.APIGroup())
	ruleHandlers.StartIssues(clock.With(context.Background(), opts.Now), opts.IssueTick)

	// The pruner and the sweeper start last, once nothing can fail:
	// Shutdown, or the end of Start, stops them.
	pruneEvery := opts.AuditPruneEvery
	if pruneEvery <= 0 {
		pruneEvery = audit.PruneEvery
	}
	stop := audit.StartPruner(context.Background(), db.SqlDB, pruneEvery, time.Now)
	// The briefs due are sent now, then every BriefTick.
	briefs.Start()
	stopSweeper := tasks.StartSweeper(context.Background(), db.SqlDB, eng, taskOpts.SweepEvery, time.Now, items.SweepVolumes)
	eventsPruneEvery := opts.EventsPruneEvery
	if eventsPruneEvery <= 0 {
		eventsPruneEvery = events.PruneEvery
	}
	stopEvents := events.StartPruner(context.Background(), db, eventsPruneEvery, time.Now)
	renewEvery := opts.SessionRenewEvery
	if renewEvery <= 0 {
		renewEvery = sessions.RenewEvery
	}
	stopRenewer := sessions.StartRenewer(context.Background(), db, eng, renewEvery, time.Now)
	notifier := startNotifier(db, v, opts)
	return &Server{
		api: api, db: db, teamID: teamID, vault: v, engine: eng,
		pruneEvery: pruneEvery, stopPruner: stop, sweepEvery: taskOpts.SweepEvery, stopSweeper: stopSweeper,
		eventsPruneEvery: eventsPruneEvery, stopEvents: stopEvents, stream: stream,
		sessionURL: sessionURL, renewEvery: renewEvery, stopRenewer: stopRenewer,
		runner: runner, notify: notifier, reviewTimeout: opts.reviewTimeout(), egress: egress, ca: ca,
		items: itemHandlers, brief: briefs, rules: ruleHandlers,
	}, nil
}

// startItems mounts the item endpoints, behind membership, takes up the
// sessions a stopped server left running and starts the item loop, which
// Shutdown, or the end of Start, stops.
func startItems(ctx context.Context, api *apikit.Server, h *items.Handlers) {
	// Every request's context carries the item handlers, which the answers
	// of item decisions act through.
	api.Echo().Use(h.Middleware)
	h.Register(api.APIGroup())
	h.RecoverAtStart(ctx)
	h.StartLoop()
}

// startNotifier starts the notification worker, delivering every
// NotifyTick (default notify.Tick).
func startNotifier(db *apikit.DB, v *vault.Vault, opts Options) *notify.Worker {
	tick := opts.NotifyTick
	if tick <= 0 {
		tick = notify.Tick
	}
	w := notify.NewWorker(db.SqlDB, v, opts.NotifyCommand, opts.logger(), opts.Now)
	w.Start(tick)
	return w
}

// codexLogins refreshes the Codex ChatGPT logins at the default token
// endpoint, reached as the egress proxy reaches the hosts it intercepts
// for: through its dialer, trusting UpstreamRoots.
func codexLogins(db *apikit.DB, v *vault.Vault, opts Options) *accounts.CodexLogins {
	dial := opts.EgressDial
	if dial == nil {
		dial = guard.DialUpstream
	}
	return &accounts.CodexLogins{
		DB: db.SqlDB, Vault: v, Now: opts.Now, Timeout: opts.CodexTimeout,
		Client: &http.Client{Transport: &http.Transport{
			DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: opts.UpstreamRoots, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
		}},
	}
}

// startGuard mounts the guard's routes, starts the egress proxy, which
// also serves the item sessions, and installs the guard in every
// claude-code session the runner starts.
func startGuard(api *apikit.Server, db *apikit.DB, v *vault.Vault, ca *intercept.CA, eng engine.Engine, runner *tasks.Runner, opts Options, sessionURL func() string, itemSessions *items.Handlers) *guard.Egress {
	binary := opts.GuardBinary
	if binary == "" {
		if exe, err := os.Executable(); err == nil {
			binary = exe
		}
	}
	guard.RegisterAnswers()
	reviewer := &guard.Reviewer{DB: db.SqlDB, Vault: v, Engine: eng, Timeout: opts.reviewTimeout(), Logger: opts.logger(), Env: runner.OutpostEnv}
	handlers := &guard.Handlers{DB: db.SqlDB, SessionURL: sessionURL, Now: opts.Now, Reviewer: reviewer}
	handlers.Register(api.APIGroup())
	addr := cmp.Or(opts.EgressAddr, DefaultEgressAddr)
	dial := opts.EgressDial
	if dial == nil {
		dial = guard.DialUpstream
	}
	proxy := &guard.Proxy{
		Handlers: handlers, Dial: opts.EgressDial, Wait: opts.reviewTimeout(), Logger: opts.logger(), Items: itemSessions,
		Intercept: &intercept.Interceptor{
			CA: ca, Bindings: intercept.NewBindings(opts.ProxyGitLabHosts), Source: runner,
			Dial: dial, Roots: opts.UpstreamRoots, Log: opts.logger(),
		},
	}
	// A task's git push through the interception is checked ref by ref.
	proxy.Intercept.Pushes = proxy
	egress := guard.ServeEgress(addr, proxy, opts.logger())
	in := &guard.Installer{
		Binary:      binary,
		RetryWindow: cmp.Or(opts.GuardRetryWindow, 60*time.Second),
		RetryEvery:  cmp.Or(opts.GuardRetryEvery, 5*time.Second),
		PollWait:    cmp.Or(opts.GuardPollWait, 60*time.Second),
		DB:          db.SqlDB,
		// A proxy that could not be bound still names its configured port:
		// the sessions' programs fail to reach it, and so reach nothing.
		EgressPort: func() string {
			_, port, _ := net.SplitHostPort(cmp.Or(egress.Addr(), addr))
			return port
		},
	}
	runner.SetEgressPort(in.EgressPort)
	itemSessions.Options.EgressPort = in.EgressPort
	runner.OnSessionStart(in.Install)
	runner.OnEnd(func(ctx context.Context, n int64, reason string) { guard.EndTask(ctx, db.SqlDB, n, reason) })
	return egress
}

// DefaultEgressAddr is the egress proxy's address when Options names none.
const DefaultEgressAddr = ":3128"

// reviewTimeout bounds the guard's reviewer: ReviewTimeout, 60 s when
// zero.
func (o Options) reviewTimeout() time.Duration { return cmp.Or(o.ReviewTimeout, 60*time.Second) }

// logger is the server's logger, slog.Default() when none is set.
func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

// startTasks mounts the task endpoints, behind membership, where only a
// task's owner reads or drives a task, and makes the runner, which runs
// the sessions until Shutdown. The volumes of tasks archived more than 30
// days ago go first, then the tasks a stopped server left working or
// starting start again, a working one's turn ended with a notice, and the
// queued ones are admitted while the awake limit allows. A volume the
// engine cannot delete, or a task that cannot be taken up, is logged; the
// start goes on.
func startTasks(ctx context.Context, api *apikit.Server, db *apikit.DB, v *vault.Vault, ca *intercept.CA, eng engine.Engine, teamID string, opts Options, sessionURL func() string, itemSessions *items.Handlers) (*tasks.Runner, tasks.Options, *guard.Egress) {
	taskOpts := tasks.Options{
		CPUs: opts.TaskCPUs, MemoryMB: opts.TaskMemoryMB, MaxAwake: opts.MaxAwake, SweepEvery: opts.SweepEvery,
		Now: opts.Now, IdleScale: opts.IdleScale,
		SleepCheckEvery: opts.SleepCheckEvery, CheckinTick: opts.CheckinTick, CIPollEvery: opts.CIPollEvery,
		TaskNetwork: opts.TaskNetwork, PreviewWait: opts.PreviewWait, TerminalWait: opts.TerminalWait,
		ProxyCA: ca.CertPEM(), CABundlePaths: opts.CABundlePaths, CodexLogins: codexLogins(db, v, opts),
	}.WithDefaults()
	runner := tasks.NewRunner(db.SqlDB, v, eng, hub.Open, taskOpts)
	runner.SetSessionURL(sessionURL)
	// Every request's context carries the runner, through which other
	// packages wake, message and hold tasks.
	api.Echo().Use(runner.Middleware)
	taskHandlers := &tasks.Handlers{DB: db, Vault: v, OpenHub: hub.Open, Runner: runner, TeamID: teamID}
	taskHandlers.Register(api.APIGroup())
	taskHandlers.RegisterPreviews(api.Echo())
	taskHandlers.RegisterTerminals(api.Echo())
	web.Register(api.Echo())
	(&asks.Handlers{DB: db, TeamID: teamID, Logger: opts.logger()}).Register(api.APIGroup())
	(&decisions.Handlers{DB: db, TeamID: teamID, Logger: opts.logger()}).Register(api.APIGroup())
	(&mentions.Handlers{DB: db, TeamID: teamID}).Register(api.APIGroup())
	(&delegation.Handlers{DB: db, TeamID: teamID, Logger: opts.logger(), SpawnsPerDay: opts.SpawnsPerDay}).Register(api.APIGroup())
	egress := startGuard(api, db, v, ca, eng, runner, opts, sessionURL, itemSessions)
	if err := tasks.SweepVolumes(ctx, db.SqlDB, eng, time.Now()); err != nil {
		slog.Warn("deleting the volumes of tasks archived long ago", "error", err)
	}
	if err := runner.Recover(ctx); err != nil {
		slog.Warn("taking up the tasks of the stopped server", "error", err)
	}
	// The stopped server's sessions ended with it, and so did the actions
	// their guards held.
	if err := guard.RecoverAtStart(ctx, db.SqlDB); err != nil {
		slog.Warn("refusing the actions the stopped server held", "error", err)
	}
	runner.StartLoops()
	return runner, taskOpts, egress
}

// requirePermission is middleware that refuses a PAT without the permission
// resource:action with apikit's 403 "insufficient permissions".
func requirePermission(resource, action string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if err := apikit.RequirePermission(c, resource, action); err != nil {
				return err
			}
			return next(c)
		}
	}
}

// loadVault loads the secret key from apikit's configuration directory,
// creating it only while no sealed value is stored: no agent account or
// team key, no secret, no workspace with a credential and no webhook.
func loadVault(ctx context.Context, db *apikit.DB) (*vault.Vault, error) {
	var sealed int
	if err := db.SqlDB.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM outpost_agent_accounts) + (SELECT COUNT(*) FROM outpost_secrets)
		      + (SELECT COUNT(*) FROM outpost_workspaces WHERE length(credential) > 0)
		      + (SELECT COUNT(*) FROM outpost_notify_settings WHERE length(webhook_secret) > 0)
		      + (SELECT COUNT(*) FROM outpost_proxy_ca)`,
	).Scan(&sealed); err != nil {
		return nil, fmt.Errorf("counting the sealed values: %w", err)
	}
	return vault.Load(apikit.ConfigDir(), sealed > 0)
}

// printAdminToken writes the token apikit's bootstrap left in the admin_token
// file alone on one line, then deletes the file, so that the token appears
// once and a later start is not refused over the file.
func printAdminToken(stdout io.Writer) error {
	path := filepath.Join(apikit.ConfigDir(), "admin_token")
	token, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the bootstrap admin token: %w", err)
	}
	if _, err := fmt.Fprintln(stdout, strings.TrimSpace(string(token))); err != nil {
		return fmt.Errorf("printing the bootstrap admin token: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("deleting the admin_token file: %w", err)
	}
	return nil
}

// runnerStopTimeout bounds how long the end of Start waits for the task
// runner's goroutines.
const runnerStopTimeout = 10 * time.Second

// Start serves until shutdown. A failure to serve is a *StartError.
func (s *Server) Start() error {
	defer s.db.Close()
	// Deferred after the database's close, so they run first: the pruner,
	// the sweeper and the task runner stop before the database closes.
	defer s.stopPruner()
	defer s.stopSweeper()
	defer s.stopEvents()
	defer s.stopRenewer()
	defer s.notify.Stop()
	defer s.egress.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), runnerStopTimeout)
		defer cancel()
		_ = s.runner.Shutdown(ctx)
		_ = s.items.Stop(ctx)
	}()
	if err := s.api.Start(); err != nil {
		return startErr(err)
	}
	return nil
}

// Addr is the address the server listens on, once Start has bound it.
func (s *Server) Addr() string { return s.api.Addr() }

// Shutdown stops the task runner, which writes nothing after, then the
// volume sweeper and the pruners, ends the open event streams, then stops
// the server.
func (s *Server) Shutdown(ctx context.Context) error {
	runnerErr := errors.Join(s.runner.Shutdown(ctx), s.items.Stop(ctx))
	s.stopSweeper()
	s.stopPruner()
	s.stopEvents()
	s.stopRenewer()
	s.brief.Stop()
	s.rules.StopIssues()
	s.notify.Stop()
	s.egress.Close()
	// Open streams would hold the drain until its timeout.
	s.stream.Close()
	return errors.Join(runnerErr, s.api.Shutdown(ctx))
}

// Echo is the server's Echo instance.
func (s *Server) Echo() *echo.Echo { return s.api.Echo() }

// Notify is the server's notification worker.
func (s *Server) Notify() *notify.Worker { return s.notify }

// DB is the database the server opened.
func (s *Server) DB() *apikit.DB { return s.db }

// TeamID is the id of the team's organization.
func (s *Server) TeamID() string { return s.teamID }

// Vault seals and opens values under the server's secret key.
func (s *Server) Vault() *vault.Vault { return s.vault }

// Engine is the container engine the server runs containers on.
func (s *Server) Engine() engine.Engine { return s.engine }

// AuditPruneEvery is how often the running server removes old audit
// entries.
func (s *Server) AuditPruneEvery() time.Duration { return s.pruneEvery }

// Tasks is the runner of the tasks' sessions: tests start a task's
// session through it, as a task's retry and wake do.
func (s *Server) Tasks() *tasks.Runner { return s.runner }

// Items serves the work items and runs their sessions.
func (s *Server) Items() *items.Handlers { return s.items }

// Rules writes and lands the rules and keeps the items' issues told.
func (s *Server) Rules() *rules.Handlers { return s.rules }

// Brief sends the members' daily briefs.
func (s *Server) Brief() *brief.Handlers { return s.brief }

// SweepEvery is how often the running server deletes the volumes of tasks
// archived long ago.
func (s *Server) SweepEvery() time.Duration { return s.sweepEvery }

// SessionURL is the URL sessions reach the server at.
func (s *Server) SessionURL() string { return s.sessionURL() }

// SessionRenewEvery is how often the running sessions' tokens are checked.
func (s *Server) SessionRenewEvery() time.Duration { return s.renewEvery }

// boundWait bounds how long a session's start waits for the listener to
// bind, when its URL needs the bound port.
const boundWait = 10 * time.Second

// sessionURLOf answers the session URL: the flag, else
// OUTPOST_SESSION_URL, else host.containers.internal on the port the
// listener bound, waited for while it has not bound yet.
func sessionURLOf(api *apikit.Server, flag string) func() string {
	return func() string {
		if flag != "" || os.Getenv("OUTPOST_SESSION_URL") != "" {
			return sessions.URL(flag, os.Getenv, 0)
		}
		deadline := time.Now().Add(boundWait)
		addr := api.Addr()
		for addr == "" && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			addr = api.Addr()
		}
		_, p, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(p)
		return sessions.URL("", os.Getenv, port)
	}
}

// ReviewTimeout bounds the guard's reviewer.
func (s *Server) ReviewTimeout() time.Duration { return s.reviewTimeout }

// EgressAddr is the address the egress proxy is bound to; ” when it
// could not be bound.
func (s *Server) EgressAddr() string { return s.egress.Addr() }

// ProxyCA is the egress proxy's CA certificate, in PEM.
func (s *Server) ProxyCA() []byte { return s.ca.CertPEM() }

// EventKeepalive is how often an idle event stream sends a comment line.
func (s *Server) EventKeepalive() time.Duration { return s.stream.Keepalive }

// EventsPruneEvery is how often the running server deletes old events.
func (s *Server) EventsPruneEvery() time.Duration { return s.eventsPruneEvery }
