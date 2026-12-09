// Command avairy runs the collaboration loop. By default it starts no local agents — bring
// them via avairy-node, or:
//
//	go run ./cmd/avairy -demo           # TUI with mock agents alice+bob (zero credits)
//	go run ./cmd/avairy -live           # alice is a real Claude Code agent on the MCP bus
//	go run ./cmd/avairy -live -family grok
//	go run ./cmd/avairy --advertise <ip> --headless     # serve, no TUI (nodes enroll; ctrl+c to stop)
//	go run ./cmd/avairy -live -send "create a task titled ping"
//	                                    # one real turn, print the journal, exit (for verification)
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"avairy/internal/adapter"
	"avairy/internal/adapter/claudecode"
	"avairy/internal/adapter/mock"
	"avairy/internal/agent"
	"avairy/internal/board"
	"avairy/internal/buildinfo"
	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/cost"
	"avairy/internal/dispatch"
	"avairy/internal/facilitator"
	"avairy/internal/gating"
	"avairy/internal/git"
	"avairy/internal/journal"
	"avairy/internal/mcp"
	"avairy/internal/operator"
	"avairy/internal/project"
	"avairy/internal/runner"
	"avairy/internal/supervisor"
	"avairy/internal/tui"
	"avairy/internal/workspace"
)

func main() {
	app := &cli.Command{
		Name:    "avairy",
		Usage:   "orchestrate a fleet of AI coding agents across machines",
		Version: buildinfo.Version,
		Commands: []*cli.Command{
			coreCommand(),
			nodeCommand(),
			tuiCommand(),
			projectCommand(),
			hookCommand(),
			{Name: "version", Usage: "print the build version", Action: func(context.Context, *cli.Command) error {
				fmt.Println(buildinfo.String())
				return nil
			}},
		},
	}
	if err := app.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "avairy:", err)
		os.Exit(1)
	}
}

// ref returns a pointer to v, so the core wiring can keep reading flags as *flag while urfave
// hands us plain values.
func ref[T any](v T) *T { return &v }

// hookCommand is the PreToolUse shim a locally-spawned Claude invokes per tool call
// (avairy hook -gate <url>). It parses its own flags, so urfave passes the raw args through.
func hookCommand() *cli.Command {
	return &cli.Command{Name: "hook", Hidden: true, SkipFlagParsing: true, Action: func(_ context.Context, cmd *cli.Command) error {
		gating.RunHookShim(cmd.Args().Slice())
		return nil
	}}
}

// coreFlags are shared by `core run` and `core serve` — they differ only in attaching the TUI.
func coreFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "demo", Usage: "spawn mock agents (alice, bob) for trying the loop / tests"},
		&cli.BoolFlag{Name: "live", Usage: "run 'alice' as a real agent on the MCP bus"},
		&cli.StringFlag{Name: "family", Value: "claude", Usage: "live agent family: claude | codex | copilot | grok"},
		&cli.StringFlag{Name: "model", Value: "haiku", Usage: "model for the live agent (kept cheap by default)"},
		&cli.StringFlag{Name: "send", Usage: "one-shot (dev): send this to a local 'alice', print the journal, and exit"},
		&cli.StringFlag{Name: "advertise", Usage: "host/IP remote nodes use to reach this core; setting it serves the control + operator API + MCP bus (one port, bound 0.0.0.0). Omit for a local-only core."},
		&cli.StringFlag{Name: "advertise-port", Value: defaultPort, Usage: "port to bind (0.0.0.0) and advertise"},
		&cli.StringFlag{Name: "project", Usage: "project to open (default: the one opened last, or the only one); see `avairy project`"},
		&cli.StringFlag{Name: "workspace", Usage: "project dir to open: the project living there, else it's registered as a new one (named after the dir)"},
		&cli.StringFlag{Name: "tls-cert", Usage: "PEM cert file: serve the control channel over TLS"},
		&cli.StringFlag{Name: "tls-key", Usage: "PEM private key file for --tls-cert"},
		&cli.BoolFlag{Name: "tls-auto", Usage: "self-manage a CA under .avairy and serve control + bus over TLS (enables mTLS)"},
		&cli.BoolFlag{Name: "allow-token-join", Usage: "allow temporary token-based node enrollment; default off — nodes join by minted mTLS cert (see `core add-node`)"},
		&cli.BoolFlag{Name: "gate-edits", Usage: "also require operator approval for file edits (not just risky commands)"},
		&cli.StringFlag{Name: "operator-token", Usage: "bearer token for the remote operator API; default: random"},
		&cli.BoolFlag{Name: "web", Usage: "serve the browser operator console at /operator/ui"},
		&cli.Float64Flag{Name: "budget", Usage: "fleet spend cap in USD: cross it and every agent is interrupted (0 = uncapped)"},
		&cli.Float64Flag{Name: "agent-budget", Usage: "per-agent spend cap in USD (0 = uncapped)"},
		&cli.DurationFlag{Name: "journal-retain", Usage: "drop sealed journal history older than this (e.g. 2160h = 90 days; 0 = keep all) — export a project first to archive it"},
		&cli.IntFlag{Name: "journal-retain-mb", Usage: "keep at most this many MB of sealed journal history per project (oldest dropped first; 0 = no limit)"},
		&cli.DurationFlag{Name: "idle-sleep", Usage: "park an idle core agent after this long quiet; the next directed message respawns it"},
	}
}

// coreCommand groups running core and managing who may join it.
func coreCommand() *cli.Command {
	return &cli.Command{
		Name:  "core",
		Usage: "run core, or invite nodes/operators to join it",
		Commands: []*cli.Command{
			{Name: "run", Usage: "run core with the operator TUI", Flags: coreFlags(),
				Action: func(ctx context.Context, cmd *cli.Command) error { return runCore(ctx, cmd, false) }},
			{Name: "serve", Usage: "run core headless (no TUI — attach a remote console)", Flags: coreFlags(),
				Action: func(ctx context.Context, cmd *cli.Command) error { return runCore(ctx, cmd, true) }},
			addNodeCommand(),
			addOperatorCommand(),
			inviteCommand(),
			operatorsCommand(),
		},
	}
}

// runCore is the core's main loop (core run / core serve). headlessMode skips the in-process TUI.
// Flags are read into *flag locals so the wiring below is unchanged from the original main().
func runCore(_ context.Context, cmd *cli.Command, headlessMode bool) error {
	demo := ref(cmd.Bool("demo"))
	live := ref(cmd.Bool("live"))
	family := ref(cmd.String("family"))
	headless := ref(headlessMode)
	send := ref(cmd.String("send"))
	model := ref(cmd.String("model"))
	advertise := ref(cmd.String("advertise"))
	advertisePort := ref(cmd.String("advertise-port"))
	workspaceDir := ref(cmd.String("workspace"))
	projectFlag := cmd.String("project")
	tlsCert := ref(cmd.String("tls-cert"))
	tlsKey := ref(cmd.String("tls-key"))
	tlsAuto := ref(cmd.Bool("tls-auto"))
	allowTokenJoin := ref(cmd.Bool("allow-token-join"))
	gateEdits := ref(cmd.Bool("gate-edits"))
	operatorToken := ref(cmd.String("operator-token"))
	web := ref(cmd.Bool("web"))
	budget := ref(cmd.Float64("budget"))
	agentBudget := ref(cmd.Float64("agent-budget"))
	idleSleep := ref(cmd.Duration("idle-sleep"))

	// Secure by default (b): token enrollment is OFF unless --allow-token-join. A node joins with a
	// minted mTLS client cert (`core add-node`); a token is a deliberate, temporary opt-in. So
	// mtlsEnabled ("cert-only, no token") is the default and only relaxes when tokens are allowed.
	mtlsEnabled := !*allowTokenJoin

	// Self-ignore .avairy so its journal / hub / CA key can never be accidentally committed to the
	// project repo (even without --tls-auto, which is what also calls this via EnsureCA).
	_ = control.EnsureStateDir(".avairy")

	// Projects (PROPOSAL-MULTI-PROJECT.md): the current dir is the workspace root. Each project owns
	// its journal, board, blackboard and hub under .avairy/projects/<id>/, and its dir is <root>/<id>
	// (or an external path). Core runs every active project; the selected one is the primary — the
	// one the attached TUI shows, where local agents (--live/--demo) run, and where requests naming
	// no project go.
	projects, err := project.Open(".")
	if err != nil {
		fail("open projects", err)
	}
	meta, err := selectProject(projects, projectFlag, *workspaceDir)
	if err != nil {
		fail("select project", err)
	}
	if meta.Archived {
		fail("open project", fmt.Errorf("%w: %s (unarchive it first)", project.ErrArchived, meta.ID))
	}
	_ = projects.SetCurrent(meta.ID)

	opToken := *operatorToken
	if opToken == "" {
		opToken = operator.RandomToken()
	}

	// Self-managed TLS material (DESIGN.md §4), shared by the MCP bus and the control channel, so
	// both encrypted listeners use one cert and the CA travels to nodes in the join bundle.
	ca, serverCert, caPEM := serverTLS(*tlsAuto, *advertise)

	// HTTP servers' per-connection errors (e.g. a browser refusing the self-signed cert, which the
	// peer reports as a TLS alert) must NOT hit the terminal — under the TUI's alt-screen they
	// corrupt the display. Route every server's ErrorLog (and project runtime warnings) to a file.
	httpLog := log.New(io.Discard, "", 0)
	if f, ferr := os.OpenFile(filepath.Join(".avairy", "server.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); ferr == nil {
		httpLog = log.New(f, "", log.LstdFlags)
		defer f.Close()
	}

	// Agents on THIS machine (core --live, ephemeral consults) reach the bus via a PLAIN loopback
	// listener — they never cross the network, so they never need TLS. Remote nodes instead reach
	// the bus at /mcp on the control listener (mounted in serveControlAPI), so there's one port.
	lnLocal, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fail("listen local bus", err)
	}
	_, localPort, _ := net.SplitHostPort(lnLocal.Addr().String())
	localBase := "http://127.0.0.1:" + localPort

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	coreJournal := openCoreJournal()
	if coreJournal != nil {
		defer coreJournal.Close()
	}
	retention := journal.Retention{MaxAge: cmd.Duration("journal-retain"), MaxBytes: int64(cmd.Int("journal-retain-mb")) << 20}
	if retention.Enabled() && coreJournal != nil {
		// The core journal has no materialized view to rebuild, so any sealed segment may go.
		go soonAndEvery(ctx, time.Minute, time.Hour, func() {
			_, _ = journal.PruneSegments(filepath.Join(".avairy", "core"), retention, math.MaxUint64)
		})
	}

	// Operator access: issued operator certs and invite links (`avairy core invite`), with
	// revocation. Invite links are enabled once the control API serves core's own TLS.
	opReg, err := control.OpenOperatorRegistry(".avairy")
	if err != nil {
		fail("open operator registry", err)
	}
	defer opReg.Flush()
	access := operator.NewAccess(opReg, logOf(coreJournal))

	// An LLM-backed fresh look / dispatch picker needs a real agent family, so it's gated to -live or
	// a control server (a -demo mock loop must not spend credits).
	// Report startup as it goes: reading journals and scanning project dirs can take a while.
	pr := newProgress()
	if *send != "" {
		pr = nil // one-shot: its output is the journal
	}
	var active []string
	for _, m := range projects.List() {
		if !m.Archived {
			active = append(active, m.ID)
		}
	}
	pr.note("starting core in %s — %d project(s): %s (opening %s first)", projects.Root(), len(active), strings.Join(active, ", "), meta.ID)
	rs := newRuntimes(ctx, runtimeDeps{
		store: projects, family: *family, model: *model, gateEdits: *gateEdits,
		budget: *budget, agentBudget: *agentBudget, realAgents: *live || *advertise != "",
		controlOn: *advertise != "", opToken: opToken, web: *web, httpLog: httpLog, localBase: localBase,
		coreJournal: logOf(coreJournal), retention: retention, access: access, progress: pr,
	})
	defer rs.stopAll()
	primary, err := rs.start(meta)
	if err != nil {
		fail("open project", err)
	}
	rs.startAll() // the other active projects run alongside the primary
	b, jrnl := primary.bus, primary.jrnl
	busURL := primary.busURL(localBase)

	// The loopback listener also serves the operator API, so CLIs on this machine (`avairy project`)
	// reach a core that doesn't --advertise. Its operator-join is overwritten by serveControlAPI's
	// advertised one when the control API is up.
	localMux := http.NewServeMux()
	localMux.Handle(mcp.EndpointPath, rs.mcpHandler())
	localMux.Handle(mcp.EndpointPath+"/", rs.mcpHandler())
	localMux.Handle("/operator/", rs.operatorHandler())
	go (&http.Server{Handler: localMux, ErrorLog: httpLog}).Serve(lnLocal)
	_ = os.WriteFile(localOperatorJoin, []byte(control.EncodeJoin(control.JoinBundle{Core: localBase, Token: opToken})), 0o600)

	// Optionally serve the node control + operator API so remote daemons enroll/sync and remote
	// consoles attach.
	if *advertise != "" {
		serveControlAPI(controlDeps{
			ctx: ctx, rs: rs,
			ca: ca, serverCert: serverCert, caPEM: caPEM, access: access,
			opToken: opToken, httpLog: httpLog, mtlsEnabled: mtlsEnabled,
			tlsCert: tlsCert, tlsKey: tlsKey,
			advertise: advertise, advertisePort: advertisePort, send: send, tlsAuto: tlsAuto, web: web, headless: headless,
		})
	}

	caps := map[string]string{"os": runtime.GOOS}

	// Local agents are opt-in: none by default (bring agents via avairy-node). -live runs one
	// real 'alice'; -demo spawns mock alice+bob for the playground/tests; -send needs a local
	// 'alice' to talk to, so default it to a mock when neither -live nor -demo is set. They work
	// in the primary project.
	runLiveAlice := *live
	runMockAlice := *demo && !*live
	runMockBob := *demo
	if *send != "" && !runLiveAlice && !runMockAlice {
		runMockAlice = true
	}

	mcpSrv := primary.mcpSrv
	if runLiveAlice {
		mcpSrv.RegisterAgent("alice", mcp.AgentRoles("alice", caps), caps)
		startLiveAlice(ctx, *family, *model, busURL, b, jrnl, primary.approvals, *gateEdits, *idleSleep)
	}
	if runMockAlice {
		mcpSrv.RegisterAgent("alice", []string{"backend"}, caps)
		startMock(ctx, "alice", b, jrnl)
	}
	if runMockBob {
		mcpSrv.RegisterAgent("bob", []string{"backend"}, caps)
		startMock(ctx, "bob", b, jrnl)
	}

	if *send != "" {
		runOnce(b, jrnl, *send)
		return nil
	}
	if *headless {
		// Serve without a TUI: nodes enroll/sync and agents work; block until interrupted.
		pr.finish("ready")
		fmt.Println("avairy: serving headless (no TUI) — ctrl+c to stop")
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		fmt.Println("avairy: shutting down")
		return nil
	}
	// The attached TUI runs in-process against the same operator surface a remote client uses. It
	// opens on the primary project; /project <id> reopens it on another running project.
	current := primary
	pr.finish("ready — opening the console")
	for {
		deps := current.svc.Deps()
		deps.Project = current.meta.ID
		deps.Projects = rs.ids
		next, err := tui.RunSwitch(deps)
		if err != nil || next == "" {
			return err
		}
		if rt := rs.get(next); rt != nil {
			current = rt
		}
	}
}

// controlDeps are the built components + flag pointers serveControlAPI needs.
type controlDeps struct {
	ctx         context.Context
	rs          *runtimes
	ca          *control.CA
	access      *operator.Access
	serverCert  tls.Certificate
	caPEM       []byte
	opToken     string
	httpLog     *log.Logger
	mtlsEnabled bool

	tlsCert, tlsKey, advertise, advertisePort, send *string
	tlsAuto, web, headless                          *bool
}

// serveControlAPI stands up the node control API, the operator API and the MCP bus on one
// listener (TLS per config) and writes the join bundles. Every running project is reachable on it:
// nodes pick theirs with the X-Avairy-Project header, their agents' MCP proxies use /mcp/<project>,
// and operator clients name the project the same way (none → the primary).
func serveControlAPI(d controlDeps) {
	ctx, rs := d.ctx, d.rs
	ca, serverCert, caPEM := d.ca, d.serverCert, d.caPEM
	opToken, httpLog, mtlsEnabled := d.opToken, d.httpLog, d.mtlsEnabled
	tlsCert, tlsKey, advertise, advertisePort, send := d.tlsCert, d.tlsKey, d.advertise, d.advertisePort, d.send
	bindAddr := "0.0.0.0:" + *advertisePort // one listener, all interfaces; --advertise is the host nodes dial
	tlsAuto, web, headless := d.tlsAuto, d.web, d.headless

	core := rs.controlCore()
	core.RequireClientCert = mtlsEnabled // reject token enrollment; nodes join by mTLS client cert

	// One listener serves all three planes (shared TLS): /mcp → the MCP bus (remote nodes' proxies
	// reach it here over mTLS — no separate bus port); /operator/* → remote TUI/web clients;
	// everything else → the node control channel (enroll/heartbeat/sync). Local agents on core use
	// the plain loopback bus instead; only remote nodes hit /mcp here.
	mux := http.NewServeMux()
	mux.Handle(mcp.EndpointPath, rs.mcpHandler())
	mux.Handle(mcp.EndpointPath+"/", rs.mcpHandler())
	mux.Handle("/operator/", rs.operatorHandler())
	mux.Handle("/", core.Handler())
	ctrlScheme := "http"
	ctrlSrv := &http.Server{Addr: bindAddr, Handler: mux, ErrorLog: httpLog}
	serve := func() error {
		return ctrlSrv.ListenAndServe()
	}
	switch {
	case *tlsAuto:
		ctrlScheme = "https"
		ctrlSrv.TLSConfig = &tls.Config{
			Certificates: []tls.Certificate{serverCert}, // shared self-CA cert (built above)
			ClientAuth:   tls.VerifyClientCertIfGiven,   // verify a node's client cert (mTLS) if presented; the operator API on this listener presents none
			ClientCAs:    ca.Pool(),
		}
		control.ResumeOnlyWithClientCert(ctrlSrv.TLSConfig) // a browser that imports an operator cert gets asked for it
		serve = func() error {
			return ctrlSrv.ListenAndServeTLS("", "")
		}
	case *tlsCert != "" && *tlsKey != "":
		ctrlScheme = "https"
		serve = func() error {
			return ctrlSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
		}
	}
	go func() {
		if err := serve(); err != nil {
			fmt.Fprintln(os.Stderr, "control server:", err)
		}
	}()
	go core.RunLiveness(ctx) // mark nodes offline when heartbeats lapse

	ctrlURL := ctrlScheme + "://" + net.JoinHostPort(*advertise, *advertisePort)
	if *tlsAuto && d.access != nil {
		// Core requests client certs from its own CA on this listener, so a browser cert minted from
		// an invite link authenticates here.
		d.access.EnableInvites(ca, ctrlURL)
	}
	// The MCP bus rides the same endpoint; the node's proxy dials this base and appends /mcp, so the
	// bundled base must NOT carry the path. One reachable port now covers control + operator + bus.
	busBase := ctrlURL
	warn := ""
	if unreachableHost(*advertise) {
		warn = "advertised host " + *advertise + " isn't reachable from other machines — pass --advertise <routable ip/host>"
	}
	// Token enrollment (opt-in, temporary): write a one-string join bundle (core URL + CA + token)
	// for the next node, refreshed when the token is read or rotated. Skipped when token joins are
	// off (the default) — nodes authenticate by minted mTLS client cert (`avairy core add-node`).
	joinPath := filepath.Join(".avairy", "join")
	writeJoin := func(tok string) {
		jb := control.EncodeJoin(control.JoinBundle{Core: ctrlURL, Bus: busBase, CA: caPEM, Token: tok})
		_ = os.WriteFile(joinPath, []byte(jb), 0o600)
	}
	curToken := func() string {
		if mtlsEnabled {
			return ""
		}
		t := core.CurrentToken()
		writeJoin(t)
		return t
	}
	var newTokenFn func() string
	if !mtlsEnabled {
		newTokenFn = func() string {
			t := core.NewPendingToken()
			writeJoin(t)
			return t
		}
	}
	// A remote operator attaches the same TUI from another machine. Bundle core URL + CA + the
	// operator token into one .avairy/operator-join string so `avairy tui connect --join-file` is a
	// single argument. (For mTLS, `core add-operator` mints a cert-carrying join instead.)
	operatorJoinFile := filepath.Join(".avairy", "operator-join")
	_ = os.WriteFile(operatorJoinFile, []byte(control.EncodeJoin(control.JoinBundle{Core: ctrlURL, CA: caPEM, Token: opToken})), 0o600)
	// The web console URL is only meaningful when --web actually serves the page.
	webURL := ""
	if *web {
		webURL = ctrlURL + operator.PathUI + "?token=" + opToken
	}
	joinFileShown := joinPath
	if mtlsEnabled {
		joinFileShown = "" // no token join when token enrollment is off
	}
	rs.setControl(func() *operator.ControlState {
		return &operator.ControlState{ControlURL: ctrlURL, BusBase: busBase, Warn: warn, Token: curToken(), JoinFile: joinFileShown, OperatorJoin: operatorJoinFile, WebURL: webURL, MTLSOnly: mtlsEnabled}
	}, newTokenFn)
	// Under the TUI's alt-screen, stdout is hidden — so the token/join is shown in the TUI. Only
	// print here when there's no TUI (headless serve, or a one-shot --send).
	if *headless || *send != "" {
		fmt.Printf("control API:  %s\nMCP bus:      %s%s (shared port)\n", ctrlURL, ctrlURL, mcp.EndpointPath)
		if !mtlsEnabled {
			fmt.Printf("enroll token: %s\nnode join:    %s\n", curToken(), joinPath)
		}
		fmt.Printf("operator token: %s\n", opToken)
		if webURL != "" {
			fmt.Printf("web console:  %s\n", webURL)
		}
		if warn != "" {
			fmt.Println("warning:", warn)
		}
	}
}

// setupSeedWorkspace seeds the canonical hub from the operator's project dir and keeps it synced
// both ways (so nodes get a working copy on their first SyncDown), routing seed conflicts to the
// operator's Conflicts view. If the dir is a git repo it also wires history/commit/bundle over the
// bus. Returns the operator /commit and repo-bundle hooks (nil when there's no repo) and a cleanup
// to run at exit.
func setupSeedWorkspace(ctx context.Context, mcpSrv *mcp.Server, hub *workspace.Hub, dir string, conflicts *control.Conflicts, approvals *control.Approvals, jrnl journal.Log) (commitFn func(message, by string) (string, error), bundleFn func(context.Context, []string) ([]byte, error), cleanup func()) {
	cleanup = func() {}
	seed := workspace.NewNodeView("core")
	seed.ResumeFromHub(hub, dir) // adopt restored versions; don't re-conflict/delete
	// seedSyncUp pushes the operator's edits; for any that lost a race with a node's edit it writes
	// git-style markers locally + routes the owner-less conflict to the operator. A path held last
	// tick but not now → its markers were removed and it synced → clear the notification.
	seedSyncUp := func() {
		before := seed.LockedPaths()
		raised, serr := seed.SyncUp(hub, dir, workspace.IgnoreFor(dir))
		if serr != nil {
			fmt.Fprintln(os.Stderr, "avairy: seed workspace:", serr)
			return
		}
		for _, cf := range raised {
			if mErr := seed.MarkConflict(dir, cf); mErr != nil {
				continue
			}
			conflicts.Raise(control.OperatorConflict{
				Path: cf.Path, HubVersion: cf.Hub.Version, Source: "seed",
				Detail: "a node changed it while you were editing — your copy now has markers",
			})
		}
		for _, p := range before {
			if !seed.IsLocked(p) {
				conflicts.ClearPath(p)
			}
		}
	}
	seedSyncUp()
	var seedWatch <-chan struct{}
	if ch, werr := workspace.Watch(ctx, dir, workspace.IgnoreFor(dir)); werr != nil {
		fmt.Fprintln(os.Stderr, "avairy: watch (falling back to poll):", werr)
	} else {
		seedWatch = ch
	}
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-seedWatch: // operator edited the project → push now
				seedSyncUp()
			case <-t.C: // fallback poll + pull remote changes (no server→node push)
				seedSyncUp()
				_ = seed.SyncDown(hub, dir)
			}
		}
	}()
	// If the operator's workspace is a git repo, expose history reads + gated signed commits over
	// the bus (DESIGN.md §9: the canonical repo lives only on core).
	if repo, gerr := git.Open(ctx, dir, true); gerr != nil {
		fmt.Fprintln(os.Stderr, "avairy: git tools disabled:", gerr)
	} else {
		mcpSrv.EnableGit(repo, gitApprover(approvals))
		cleanup = func() { repo.PruneWorktrees(context.Background()) } // disposable scratch checkouts
		commitFn = func(message, by string) (string, error) {
			hash, cerr := repo.Commit(context.Background(), nil, message)
			if cerr == nil {
				jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "git_commit", "hash": hash, "message": message, "by": by})
			}
			return hash, cerr
		}
		bundleFn = repo.Bundle
	}
	return commitFn, bundleFn, cleanup
}

// serverTLS builds the self-managed CA + one server cert covering the advertised control host and
// loopback (DESIGN.md §4); the single control listener serves the control channel, the operator API,
// and the MCP bus (/mcp). Returns zero values when tlsAuto is off.
func serverTLS(tlsAuto bool, advertise string) (*control.CA, tls.Certificate, []byte) {
	if !tlsAuto {
		return nil, tls.Certificate{}, nil
	}
	ca, err := control.EnsureCA(".avairy")
	if err != nil {
		fail("ca", err)
	}
	cert, err := ca.ServerTLS([]string{
		advertise,
		"127.0.0.1", "localhost", "::1",
	})
	if err != nil {
		fail("server cert", err)
	}
	return ca, cert, ca.CertPEM()
}

// startFacilitator wires the journal-watching facilitator that nudges stuck agents (DESIGN.md §5).
// With a real agent family in play (freshLook), it can run a clean-context fresh look on a loop.
func startFacilitator(ctx context.Context, b *bus.Bus, mcpSrv *mcp.Server, bd *board.Board, jrnl journal.Log, llm bool, family, model string, approvals *control.Approvals, conflicts *control.Conflicts) {
	var brain facilitator.Brain = facilitator.RuleBrain{}
	if llm {
		// One cheap one-shot per decision; the incident brief carries the memory (what was tried, what
		// happened since), so no long-lived session drifts or grows.
		brain = facilitator.LLMBrain{
			Ask: func(ctx context.Context, prompt string) (string, error) {
				ws, err := os.MkdirTemp("", "avairy-facilitator-")
				if err != nil {
					return "", err
				}
				defer os.RemoveAll(ws)
				return oneShot(ctx, freshLookAdapter(family), facilitatorRole, model, ws, prompt)
			},
			Fallback: facilitator.RuleBrain{},
		}
	}
	fac := facilitator.New(b, facilitator.RosterFunc(func() []facilitator.Agent {
		metas := mcpSrv.AgentList()
		out := make([]facilitator.Agent, 0, len(metas))
		for _, m := range metas {
			out = append(out, facilitator.Agent{ID: m.ID, Caps: m.Caps})
		}
		return out
	}), brain)
	fac.Journal = jrnl
	fac.Facts = func(agentID string) []string {
		var facts []string
		for _, t := range bd.List() {
			if t.Claimant == agentID {
				facts = append(facts, fmt.Sprintf("it holds task %s %q (%s)", t.ID, t.Title, t.State))
			}
		}
		for _, a := range approvals.Pending() {
			if a.AgentID == agentID {
				facts = append(facts, fmt.Sprintf("it is WAITING on an operator approval for %s: %s (pending, unanswered)", a.Kind, a.Summary))
			}
		}
		if n := len(conflicts.Pending()); n > 0 {
			facts = append(facts, fmt.Sprintf("%d file conflict(s) are waiting for the operator", n))
		}
		if len(facts) == 0 {
			facts = append(facts, "no task claimed, no pending approvals")
		}
		return facts
	}
	sub, _ := jrnl.Subscribe()
	go fac.Run(ctx, sub)
}

// mentionRE matches an @agent mention.
var mentionRE = regexp.MustCompile(`(?:^|\s)@([a-z0-9][a-z0-9._-]*[a-z0-9])`)

// absentMentions lists the agents a request @mentions that aren't on the roster.
func absentMentions(body string, roster []mcp.AgentMeta) []string {
	known := map[string]bool{"team": true, "facilitator": true, "all": true, "human": true, "operator": true}
	for _, m := range roster {
		known[strings.ToLower(m.ID)] = true
	}
	var out []string
	for _, m := range mentionRE.FindAllStringSubmatch(strings.ToLower(body), -1) {
		if !known[m[1]] && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// facilitatorRole frames the facilitator's one-shot decisions.
const facilitatorRole = "You are the facilitator of a team of autonomous coding agents. You see an incident brief " +
	"and answer with a single JSON decision. Be specific and grounded in the data; prefer waiting over vague advice."

// startCostMonitor folds per-agent/total spend off the journal and, when a cap is crossed, journals
// a budget_exceeded event (surfaced in the consoles) and interrupts the runaway (#26).
func startCostMonitor(jrnl journal.Log, b *bus.Bus, agentBudget, totalBudget float64) (stop func()) {
	mon := cost.New(agentBudget, totalBudget)
	mon.OnExceed = func(agentID, scope string, spent float64) {
		actor := agentID
		if actor == "" {
			actor = "core"
		}
		jrnl.Append(journal.KindSystem, actor, map[string]any{
			"event": "budget_exceeded", "scope": scope, "agent": agentID, "spent": spent,
		})
		if scope == "agent" && agentID != "" {
			b.Interrupt("avairy", bus.Agent(agentID))
		} else {
			b.Interrupt("avairy", bus.Broadcast())
		}
	}
	sub, unsubscribe := jrnl.Subscribe()
	go mon.Run(sub)
	return unsubscribe
}

// startFacilitatorDispatch handles @facilitator requests: triage via the dispatch cascade (rules,
// then an ephemeral LLM picker when several candidates qualify) and auto-assign one agent (or open a
// @team claim), journaling the routing (#team phase 2). Only this loop receives @facilitator messages.
func startFacilitatorDispatch(ctx context.Context, b *bus.Bus, mcpSrv *mcp.Server, jrnl journal.Log, llm bool, family, model string) {
	inbox, _ := b.Subscribe(bus.SenderFacilitator)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case req, ok := <-inbox:
				if !ok {
					return
				}
				if req.Interrupt {
					continue
				}
				roster := mcpSrv.AgentList()
				// A request for a specific agent that isn't connected goes back to its sender — routing
				// it to whoever else is online just interrupts the wrong agent.
				if missing := absentMentions(req.Body, roster); len(missing) > 0 {
					var online []string
					for _, m := range roster {
						online = append(online, m.ID)
					}
					b.Publish(bus.SenderFacilitator, bus.Agent(req.From),
						fmt.Sprintf("Not routed: @%s isn't connected (online: %s). Address someone who is, or ask the operator.",
							strings.Join(missing, ", @"), strings.Join(online, ", ")), agent.DeliverySteer)
					jrnl.Append(journal.KindSystem, bus.SenderFacilitator, map[string]any{"event": "facilitator_dispatch", "rule": "absent", "request": req.Body, "missing": missing})
					continue
				}
				var workers []string
				for _, m := range roster {
					if m.ID == req.From || strings.HasPrefix(m.ID, "consult-") {
						continue // don't route a request back to its sender or to an ephemeral consult
					}
					workers = append(workers, m.ID)
				}
				var pick func() string
				if llm && len(workers) > 1 {
					pick = func() string { return pickWorker(ctx, family, model, req.Body, roster, workers) }
				}
				d, routed := dispatch.Decide(workers, pick)
				rec := map[string]any{"event": "facilitator_dispatch", "rule": d.Rule, "request": req.Body}
				if routed {
					b.Publish(bus.SenderFacilitator, d.To, req.Body, agent.DeliverySteer)
					if rec["to"] = d.To.Value; d.To.Value == "" {
						rec["to"] = string(d.To.Kind) // "team"
					}
				}
				jrnl.Append(journal.KindSystem, bus.SenderFacilitator, rec)
			}
		}
	}()
}

const aliceRole = "You are 'alice', a backend engineer agent in the avairy multi-agent system. " +
	"Collaborate ONLY through the avairy MCP tools: post_task, claim_task, list_tasks, " +
	"send_message, read_inbox, list_agents, claim_response, report_status, git_history, request_commit, scratch_worktree, list_conflicts, resolve_conflict, fresh_look, note, read_notes. Be terse and do exactly what you are asked, then stop. " +
	"CRITICAL — how messaging works: your normal turn reply reaches the HUMAN OPERATOR only; it is NOT delivered to any agent. To send ANYTHING to another agent you MUST call send_message(to, body) — answering in your reply instead means the recipient gets nothing. " +
	"The operator already sees every send_message in the shared console, so send it ONCE via send_message and do NOT repeat its content in your turn reply. " +
	"When an inbox message has \"to\":\"team\", it's a request for ONE agent to take: call claim_response with its id before replying — answer only if \"granted\"; if \"denied\", stand down."

// localAgents tracks core-local agent supervisors by id, so the operator's reconfigure action can
// reach a core-local agent directly (node agents are reached via core.QueueReconfigure instead).
var localAgents = &agentRegistry{m: map[string]*supervisor.Supervisor{}}

type agentRegistry struct {
	mu sync.Mutex
	m  map[string]*supervisor.Supervisor
}

func (r *agentRegistry) set(id string, s *supervisor.Supervisor) {
	r.mu.Lock()
	r.m[id] = s
	r.mu.Unlock()
}
func (r *agentRegistry) get(id string) *supervisor.Supervisor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.m[id]
}
func (r *agentRegistry) del(id string) {
	r.mu.Lock()
	delete(r.m, id)
	r.mu.Unlock()
}
func (r *agentRegistry) all() map[string]*supervisor.Supervisor {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]*supervisor.Supervisor, len(r.m))
	for k, v := range r.m {
		out[k] = v
	}
	return out
}

// localConfigs builds the reconfigure options for every core-local agent (from its supervisor).
func localConfigs() []tui.AgentConfig {
	var out []tui.AgentConfig
	for id, sup := range localAgents.all() {
		m, e := sup.Current()
		out = append(out, agentConfig(id, sup.Caps(), m, e, sup.Models()))
	}
	return out
}

func agentConfig(id string, caps agent.Capabilities, model, effort string, models []agent.ModelInfo) tui.AgentConfig {
	return tui.AgentConfig{
		Agent:        id,
		ModelMode:    string(caps.ReconfigureModel),
		EffortMode:   string(caps.ReconfigureEffort),
		Efforts:      caps.ReasoningEfforts,
		Models:       models,
		CurrentModel: model, CurrentEffort: effort,
	}
}

func startLiveAlice(ctx context.Context, family, model, busURL string, b *bus.Bus, jrnl journal.Log, approvals *control.Approvals, gateEdits bool, idle time.Duration) {
	if err := spawnLocalAgent(ctx, "alice", aliceRole, agent.SessionPersistent, family, model, busURL, b, jrnl, approvals, gateEdits, idle); err != nil {
		fail("start alice", err)
	}
}

// spawnLocalAgent starts an agent on core wired to the bus: it builds the family adapter with real
// §7 gating (keyed by id) once, then hands a spawn closure to a supervisor that drives the session
// and (when idle > 0) sleeps/respawns it on idle (#28). idle == 0 means never sleep — behaviorally a
// plain runner, which is what ephemeral consults (#24) use (ctx-cancel still tears them down).
func spawnLocalAgent(ctx context.Context, id, role string, mode agent.SessionMode, family, model, busURL string, b *bus.Bus, jrnl journal.Log, approvals *control.Approvals, gateEdits bool, idle time.Duration) error {
	ad, err := buildLocalAdapter(family, id, approvals, gateEdits)
	if err != nil {
		return err
	}
	// Each (re)spawn gets a fresh temp workspace; the adapter (and any gate server) is reused. The
	// supervisor passes the current model/effort so a respawn picks up a reconfigure.
	spawn := func(sctx context.Context, spModel, spEffort string) (agent.Session, error) {
		ws, err := os.MkdirTemp("", "avairy-"+id+"-")
		if err != nil {
			return nil, err
		}
		cfg := agent.SessionConfig{
			AgentID:   id,
			Role:      role,
			Mode:      mode,
			Workspace: ws,
			Model:     spModel,
			Effort:    spEffort,
			MCP: []agent.MCPServer{{
				Name:    "avairy",
				Type:    "http",
				URL:     busURL,
				Headers: map[string]string{"X-Avairy-Agent": id},
			}},
		}
		if family == "codex" && cfg.Model == "haiku" { // the claude-flavored default isn't a codex model
			cfg.Model = ""
		}
		return ad.Start(sctx, cfg)
	}
	sup := supervisor.New(id, []string{"backend"}, spawn, b, jrnl, idle, model, "", ad.Capabilities())
	localAgents.set(id, sup) // so the operator can reconfigure this agent's model/effort
	go func() {
		sup.Run(ctx)
		localAgents.del(id)
	}()
	return nil
}

// buildLocalAdapter constructs the family adapter with real §7 gating keyed by id. For claude this
// starts a long-lived local /gate server whose URL is baked into the PreToolUse hook settings —
// built once and reused across respawns so sleep/wake cycles don't leak gate servers.
func buildLocalAdapter(family, id string, approvals *control.Approvals, gateEdits bool) (agent.Adapter, error) {
	dec := localGateDecider(approvals, id, gateEdits) // gated actions block on the operator's allow/deny
	if ad, ok := adapter.NewGated(family, dec); ok {
		return ad, nil
	}
	// claude (the default family): serve a local /gate and register a PreToolUse hook for every
	// tool call — the hook is the permission system, so we don't bypass permissions.
	gateURL, err := startLocalGate(dec)
	if err != nil {
		return nil, err
	}
	settings, err := gating.ClaudeHookSettings(gateURL)
	if err != nil {
		return nil, err
	}
	ca := claudecode.New()
	ca.ExtraArgs = []string{"--settings", settings}
	return ca, nil
}

// consultRole is the persona for an operator-spawned ephemeral consult agent (#24).
const consultRole = "You are an ephemeral CONSULT agent in avairy. The operator spun you up to " +
	"answer a question, validate something (e.g. whether a path is valid on THIS machine's OS), or " +
	"discuss an idea. Be concise and direct. You have the avairy MCP tools — use send_message to ask " +
	"other agents (e.g. one on a different OS) and read_inbox for their replies. CRITICAL: this " +
	"session is disposable and NOT saved — when it closes, everything here is gone. So anything worth " +
	"keeping (a finding, a decision, a follow-up) you MUST write to the shared blackboard with " +
	"note(key, text) or open a task with post_task. Don't rely on the operator to remember it."

// consultMgr spawns and tears down operator-requested ephemeral consult agents on core, assigning
// each a unique, location-encoded id (#24).
type consultMgr struct {
	ctx       context.Context
	family    string
	model     string
	busURL    string
	b         *bus.Bus
	jrnl      journal.Log
	approvals *control.Approvals
	mcpSrv    *mcp.Server
	gateEdits bool
	// ch is the project's control channel (set when the control API is up) and nodeOnline reports
	// whether a node is live; both are needed for node-targeted consults.
	ch         *control.Channel
	nodeOnline func(nodeID string) bool
	// scope suffixes consult ids ("-<project>" outside the primary project), keeping them unique
	// across projects — core-local agents share one registry.
	scope string

	mu     sync.Mutex
	cancel map[string]context.CancelFunc // id -> cancel (core-local consults only)
	node   map[string]string             // id -> node id (node-targeted consults)
	used   map[string]bool
}

// Open spawns an ephemeral consult agent and returns its bus id. target "" / "core" runs it on core;
// otherwise it runs on that node (for OS-specific feedback). family overrides the default family.
func (cm *consultMgr) Open(target, family, by string) (string, error) {
	fam := family
	if fam == "" {
		fam = cm.family
	}
	if target != "" && target != "core" {
		return cm.openOnNode(target, fam, by)
	}
	id := cm.assignID("consult-core" + cm.scope)
	cctx, cancel := context.WithCancel(cm.ctx)
	cm.mcpSrv.RegisterAgent(id, []string{"consult"}, map[string]string{"os": runtime.GOOS, "ephemeral": "true"})
	if err := spawnLocalAgent(cctx, id, consultRole, agent.SessionEphemeral, fam, cm.model, cm.busURL, cm.b, cm.jrnl, cm.approvals, cm.gateEdits, 0); err != nil {
		cancel()
		cm.mcpSrv.Unregister(id)
		cm.release(id)
		return "", err
	}
	cm.mu.Lock()
	cm.cancel[id] = cancel
	cm.mu.Unlock()
	// Journal it (not a TUI-local line) so both the TUI and the web console show it, and it's
	// audited. Registration already happened above, so the roster reflects it when this record lands.
	cm.jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "consult_opened", "id": id, "by": by})
	return id, nil
}

// openOnNode registers the consult on the bus and queues an open command for the node, which spawns
// it (with that OS/filesystem) and wires it to the bus on its next heartbeat (#24).
func (cm *consultMgr) openOnNode(node, family, by string) (string, error) {
	if cm.ch == nil {
		return "", fmt.Errorf("node-targeted consults need the control API (--advertise)")
	}
	if !cm.nodeOnline(node) {
		return "", fmt.Errorf("node %q is not online", node)
	}
	id := cm.assignID("consult-" + node + cm.scope)
	cm.mcpSrv.RegisterAgent(id, []string{"consult"}, map[string]string{"ephemeral": "true"})
	cm.ch.QueueConsult(node, control.ConsultCommand{ID: id, Action: "open", Family: family})
	cm.mu.Lock()
	cm.node[id] = node
	cm.mu.Unlock()
	cm.jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "consult_opened", "id": id, "node": node, "by": by})
	return id, nil
}

// Close tears down a consult (local: cancel the session; node: queue a close command) and drops it
// from the bus. Reports whether it existed.
func (cm *consultMgr) Close(id, by string) bool {
	cm.mu.Lock()
	cancel := cm.cancel[id]
	node := cm.node[id]
	delete(cm.cancel, id)
	delete(cm.node, id)
	delete(cm.used, id)
	cm.mu.Unlock()
	switch {
	case cancel != nil: // core-local
		cancel()
	case node != "" && cm.ch != nil: // on a node
		cm.ch.QueueConsult(node, control.ConsultCommand{ID: id, Action: "close"})
	default:
		return false
	}
	cm.mcpSrv.Unregister(id)
	cm.jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "consult_closed", "id": id, "by": by})
	return true
}

func (cm *consultMgr) release(id string) {
	cm.mu.Lock()
	delete(cm.used, id)
	cm.mu.Unlock()
}

// assignID returns base, or base-2, base-3, … if earlier consults already took it.
func (cm *consultMgr) assignID(base string) string {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	id := base
	for i := 2; cm.used[id]; i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	cm.used[id] = true
	return id
}

// localGateDecider gates a local agent's actions via the §7 policy, routing gated ones to the
// operator (TUI approvals) through the shared broker — the in-process twin of the node's
// gateDecider. Free actions pass; gated actions block until allowed/denied (unanswered → Timeout,
// which blocks but tells the agent it was never ruled on).
func localGateDecider(approvals *control.Approvals, agentID string, gateEdits bool) gating.Decider {
	policy := gating.Policy{GateEdits: gateEdits, Approve: func(ctx context.Context, req gating.Request) (gating.Decision, error) {
		return gateDecision(approvals.Ask(ctx, control.Approval{
			AgentID: agentID, Kind: string(req.Kind), Summary: req.Summary, Reason: req.Reason, Diff: req.Diff,
		})), nil
	}}
	return policy.Decide
}

// startLocalGate serves the PreToolUse gate endpoint on a loopback port for a locally-spawned
// Claude and returns its URL. Tool calls POSTed here are ruled on by decide (free → allow,
// gated → the operator's Approvals tab). The listener lives for the process lifetime.
func startLocalGate(decide gating.Decider) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.Handle("/gate", gating.HookHandler(decide))
	go http.Serve(ln, mux)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return "http://127.0.0.1:" + port + "/gate", nil
}

const freshLookRole = "You are a fresh pair of eyes with NO prior conversation context. Reason " +
	"independently from the facts you are given and answer concisely. You have no tools — just think and reply."

// makeFreshLook returns a fresh_look runner: each call spins up an ephemeral, clean-context
// session (same family/model as the live agent), seeds it with the current task board + the
// question, returns the answer, and tears the session down (DESIGN.md §8). Tools are denied so
// it stays a pure thinker.
func makeFreshLook(family, model string, bd *board.Board, bb *board.Blackboard) mcp.FreshLookFunc {
	return func(ctx context.Context, question string) (string, error) {
		ws, err := os.MkdirTemp("", "avairy-fresh-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(ws)
		prompt := "Current task board:\n" + boardSummary(bd) +
			"\n\nShared notes (blackboard):\n" + notesSummary(bb) +
			"\n\nQuestion: " + question + "\n\nGive your independent analysis."
		return oneShot(ctx, freshLookAdapter(family), freshLookRole, model, ws, prompt)
	}
}

func notesSummary(bb *board.Blackboard) string {
	notes := bb.Read("")
	if len(notes) == 0 {
		return "(none)"
	}
	var sb strings.Builder
	for _, n := range notes {
		fmt.Fprintf(&sb, "- [%s] %s\n", n.Key, n.Text)
	}
	return sb.String()
}

// denyAll gates every action closed — the fresh-look session is a pure thinker; any tool attempt
// is denied fast (not left pending), so a one-shot turn can't hang on a permission prompt.
func denyAll(context.Context, gating.Request) (gating.Decision, error) { return gating.Deny, nil }

// freshLookAdapter builds a plain, bus-less, tool-denied adapter for one-shot thinking.
func freshLookAdapter(family string) agent.Adapter {
	if ad, ok := adapter.NewGated(family, denyAll); ok {
		return ad
	}
	ca := claudecode.New() // claude (default): no tools — pure reasoning
	ca.ExtraArgs = []string{"--allowedTools", ""}
	return ca
}

// dispatchRole steers the ephemeral picker used by @facilitator: choose ONE agent by capability.
const dispatchRole = "You are a dispatcher. Choose the single best-suited agent for a request based " +
	"on the agents' capabilities and roles. Reply with ONLY one agent id, or the word \"team\" if any " +
	"of them could handle it equally well. No explanation, no punctuation."

// pickWorker asks an ephemeral one-shot session which agent should own a request (#team phase 2).
// Returns the chosen id (or "team"); on any error or garbage, an empty/unknown string, which the
// dispatch cascade treats as "open a team claim".
func pickWorker(ctx context.Context, family, model, request string, roster []mcp.AgentMeta, workers []string) string {
	ws, err := os.MkdirTemp("", "avairy-dispatch-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(ws)
	want := make(map[string]bool, len(workers))
	for _, w := range workers {
		want[w] = true
	}
	var b strings.Builder
	for _, m := range roster {
		if want[m.ID] {
			fmt.Fprintf(&b, "- %s (caps: %v, roles: %v)\n", m.ID, m.Caps, m.Roles)
		}
	}
	prompt := "An operator needs exactly ONE agent to own this request:\n\n" + request +
		"\n\nAvailable agents:\n" + b.String() + "\nReply with ONLY the best-suited id, or \"team\"."
	out, err := oneShot(ctx, freshLookAdapter(family), dispatchRole, model, ws, prompt)
	if err != nil {
		return ""
	}
	out = strings.Trim(strings.TrimSpace(out), "\"'`.")
	if i := strings.IndexAny(out, " \n\t"); i >= 0 {
		out = out[:i] // first token only
	}
	return out
}

// oneShot runs one ephemeral turn: start a fresh session, send prompt, collect assistant text
// until the turn completes, then close. Bounded so it can't hang. It deliberately persists
// NOTHING (no session id, throwaway workspace) — a fresh look must not touch the agent's real
// persistent session.
func oneShot(ctx context.Context, ad agent.Adapter, role, model, workspace, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	sess, err := ad.Start(ctx, agent.SessionConfig{
		AgentID:   "fresh-look",
		Role:      role,
		Mode:      agent.SessionEphemeral,
		Model:     model,
		Workspace: workspace,
	})
	if err != nil {
		return "", err
	}
	defer sess.Close()
	if err := sess.Send(ctx, prompt, agent.DeliverySteer); err != nil {
		return "", err
	}
	var sb strings.Builder
	for {
		select {
		case <-ctx.Done():
			return strings.TrimSpace(sb.String()), ctx.Err()
		case ev, ok := <-sess.Events():
			if !ok {
				return strings.TrimSpace(sb.String()), nil
			}
			switch ev.Type {
			case agent.EventText:
				sb.WriteString(ev.Text)
			case agent.EventError:
				return strings.TrimSpace(sb.String()), fmt.Errorf("%s", ev.Text)
			case agent.EventTurnDone:
				return strings.TrimSpace(sb.String()), nil
			}
		}
	}
}

func boardSummary(bd *board.Board) string {
	tasks := bd.List()
	if len(tasks) == 0 {
		return "(no tasks)"
	}
	var sb strings.Builder
	for _, t := range tasks {
		sb.WriteString(fmt.Sprintf("- %s [%s] %q\n", t.ID, t.State, t.Title))
	}
	return sb.String()
}

// gitApprover routes a request_commit (a §7 git mutation) to the operator via the shared
// approvals broker, keyed by the requesting agent — so commits surface in the Approvals tab.
func gitApprover(approvals *control.Approvals) gating.Decider {
	return func(ctx context.Context, req gating.Request) (gating.Decision, error) {
		return gateDecision(approvals.Ask(ctx, control.Approval{
			AgentID: req.AgentID, Kind: string(req.Kind), Summary: req.Summary,
		})), nil
	}
}

// gateDecision maps a broker verdict to a gating one. Everything but an allow blocks; an
// unanswered gate stays distinguishable from a refusal all the way to the agent (§7).
func gateDecision(dec string) gating.Decision {
	switch dec {
	case control.DecisionAllow, control.DecisionAllowForSession:
		return gating.Allow
	case control.DecisionTimeout:
		return gating.Timeout
	default:
		return gating.Deny
	}
}

// truncateForBus bounds hub content embedded in a conflict notification (huge/binary files
// would bloat the message); the agent has its own side locally and can read more if needed.
func truncateForBus(b []byte) string {
	const max = 4000
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "\n… (truncated)"
}

// defaultPort is the conventional port avairy's single listener serves on (control channel +
// operator API + the MCP bus at /mcp). It's the default for --advertise-port and is used to infer
// --core from --advertise. Override with --advertise-port (or an explicit --core URL).
const defaultPort = "7700"

// addNodeCommand (`avairy core add-node`) invites a node by minting an mTLS client-cert join
// bundle from the self-managed CA — no enrollment token. The node it's given to authenticates by
// certificate (durable membership). Prints the join string (redirect it to a file).
func addNodeCommand() *cli.Command {
	return &cli.Command{
		Name:  "add-node",
		Usage: "invite a node: mint an mTLS client-cert join bundle (prints the join string)",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "id", Required: true, Usage: "node id (becomes the client cert identity)"},
			&cli.StringFlag{Name: "advertise", Required: true, Usage: "core host/IP the node will dial (must match core's --advertise / cert SAN)"},
			&cli.StringFlag{Name: "advertise-port", Value: defaultPort, Usage: "core port the node will dial"},
			&cli.StringFlag{Name: "dir", Value: ".avairy", Usage: "directory holding the CA (ca.crt/ca.key)"},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			coreURL := "https://" + net.JoinHostPort(cmd.String("advertise"), cmd.String("advertise-port"))
			ca, err := control.EnsureCA(cmd.String("dir"))
			if err != nil {
				return fmt.Errorf("ca: %w", err)
			}
			cert, key, err := ca.ClientTLS(cmd.String("id"))
			if err != nil {
				return fmt.Errorf("client cert: %w", err)
			}
			fmt.Println(control.EncodeJoin(control.JoinBundle{
				// Bus == Core: the bus rides /mcp on the control endpoint, and the node's proxy appends
				// /mcp to this base. One reachable port covers both.
				Core: coreURL, Bus: coreURL, CA: ca.CertPEM(), NodeID: cmd.String("id"), ClientCert: cert, ClientKey: key,
			}))
			return nil
		},
	}
}

// decodeRecords turns persisted journal records back into typed in-memory records, so the TUI
// can replay history after a restart. The journal package can't type these itself (it can't
// import its consumers), so we do it here. Seqs are renumbered contiguously for stable de-dup.
func decodeRecords(prs []journal.PersistedRecord) []journal.Record {
	out := make([]journal.Record, 0, len(prs))
	for _, pr := range prs {
		var data any
		switch pr.Kind {
		case journal.KindMessage:
			var m bus.Message
			if json.Unmarshal(pr.Data, &m) == nil {
				data = m
			}
		case journal.KindAgentEvent:
			var e agent.Event
			if json.Unmarshal(pr.Data, &e) == nil {
				data = e
			}
		case journal.KindTask, journal.KindHandover:
			var tk board.Task
			if json.Unmarshal(pr.Data, &tk) == nil {
				data = tk
			}
		default: // system / approval — map payloads
			var mm map[string]any
			if json.Unmarshal(pr.Data, &mm) == nil {
				data = mm
			}
		}
		if data == nil {
			continue
		}
		out = append(out, journal.Record{Seq: uint64(len(out) + 1), Time: pr.Time, Kind: pr.Kind, Actor: pr.Actor, Data: data})
	}
	return out
}

func startMock(ctx context.Context, id string, b *bus.Bus, jrnl journal.Log) {
	sess, err := mock.New().Start(ctx, agent.SessionConfig{AgentID: id, Role: "backend dev"})
	if err != nil {
		fail("start "+id, err)
	}
	go runner.New(runner.Agent{ID: id, Roles: []string{"backend"}}, sess, b, jrnl).Run(ctx)
}

// runOnce sends one message to a local alice, waits for her turn to complete, and prints the journal.
func runOnce(b *bus.Bus, jrnl journal.Log, msg string) {
	sub, cancelSub := jrnl.Subscribe()
	defer cancelSub()

	b.Publish("human", bus.Agent("alice"), msg, agent.DeliverySteer)

	deadline := time.After(180 * time.Second)
	for {
		select {
		case rec := <-sub:
			if rec.Kind == journal.KindAgentEvent && rec.Actor == "alice" {
				if ev, ok := rec.Data.(agent.Event); ok && ev.Type == agent.EventTurnDone {
					goto done
				}
			}
		case <-deadline:
			fmt.Fprintln(os.Stderr, "timeout waiting for alice's turn")
			goto done
		}
	}
done:
	fmt.Println("=== journal ===")
	for _, rec := range jrnl.Records() {
		fmt.Printf("  #%d %-12s actor=%-8s %s\n", rec.Seq, rec.Kind, rec.Actor, summarize(rec.Data))
	}
}

func summarize(data any) string {
	switch v := data.(type) {
	case bus.Message:
		return fmt.Sprintf("%s -> %s:%s %q", v.From, v.To.Kind, v.To.Value, v.Body)
	case agent.Event:
		if v.Tool != nil {
			return fmt.Sprintf("%s tool=%s %v", v.Type, v.Tool.Name, v.Tool.Input)
		}
		if v.Usage != nil {
			return fmt.Sprintf("%s ($%.4f)", v.Type, v.Usage.CostUSD)
		}
		return fmt.Sprintf("%s %q", v.Type, v.Text)
	case board.Task:
		return fmt.Sprintf("task %s [%s] %q requires=%v claimant=%s", v.ID, v.State, v.Title, v.Requires, v.Claimant)
	default:
		return fmt.Sprintf("%v", data)
	}
}

func fail(what string, err error) {
	fmt.Fprintf(os.Stderr, "avairy: %s: %v\n", what, err)
	os.Exit(1)
}

// unreachableHost reports whether a host can't be dialed from another machine.
func unreachableHost(h string) bool {
	if h == "" || h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}
