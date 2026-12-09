package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"avairy/internal/adapter"
	"avairy/internal/adapter/claudecode"
	"avairy/internal/agent"
	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/gating"
	"avairy/internal/git"
	"avairy/internal/project"
	"avairy/internal/workspace"
)

// nodeCommand groups the node-daemon subcommands. A node enrolls with core, serves a localhost MCP
// proxy for the agent on this machine, syncs a workspace to/from the canonical hub, and heartbeats.
func nodeCommand() *cli.Command {
	return &cli.Command{
		Name:  "node",
		Usage: "run an agent daemon on this machine",
		Commands: []*cli.Command{{
			Name:  "join",
			Usage: "enroll with core and run the daemon (MCP proxy + workspace sync + optional agent)",
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "core", Usage: "core control API base URL (or supplied by --join)"},
				&cli.StringFlag{Name: "token", Usage: "one-time enrollment token (or a client cert via --join)"},
				&cli.StringFlag{Name: "id", Usage: "node id — also the agent's bus identity"},
				&cli.StringFlag{Name: "os", Value: runtime.GOOS, Usage: "node OS capability"},
				&cli.StringFlag{Name: "workspace", Usage: "directory to sync (optional); with --project, the node's workspace root: project <id> syncs into <workspace>/<id>"},
				&cli.StringSliceFlag{Name: "project", Usage: "project the agent works in (repeatable; one session each; the operator can attach more); default: core's primary project"},
				&cli.BoolFlag{Name: "own-repos", Usage: "let core run git (history, signed commits, bundles) in this node's project dirs, for projects whose repo this node owns (`avairy project create <id> --owner <node>`)"},
				&cli.IntFlag{Name: "max-active", Usage: "run at most this many of the node's agents at once (one per project session); further wakes wait for a slot. Needs --idle-sleep so busy-then-idle agents free their slot (0 = no cap)"},
				&cli.StringSliceFlag{Name: "allow-project", Usage: "projects the operator may attach this node to (repeatable; default: any)"},
				&cli.StringFlag{Name: "proxy", Value: "127.0.0.1:7800", Usage: "local MCP proxy listen address"},
				&cli.DurationFlag{Name: "interval", Value: 2 * time.Second, Usage: "sync/heartbeat interval"},
				&cli.StringFlag{Name: "family", Usage: "spawn & drive the agent here: claude | codex | copilot | grok (empty = proxy only)"},
				&cli.StringFlag{Name: "model", Usage: "model for the spawned agent (family default if empty)"},
				&cli.StringFlag{Name: "effort", Usage: "reasoning effort for the spawned agent (family-specific, e.g. claude low|medium|high|xhigh|max; empty = family default)"},
				&cli.IntFlag{Name: "auto-compact", Usage: "auto-compact the agent's context past this many tokens so long sessions don't blow the window (codex model_auto_compact_token_limit; 0 = family default)"},
				&cli.StringFlag{Name: "role", Usage: "system prompt / role for the spawned agent"},
				&cli.BoolFlag{Name: "gate-edits", Usage: "also require operator approval for file edits"},
				&cli.StringFlag{Name: "ca", Usage: "PEM cert/CA to trust for an https core (self-signed/internal CA)"},
				&cli.BoolFlag{Name: "insecure", Usage: "skip TLS verification for an https core (DEV ONLY — exposes the channel to MITM)"},
				&cli.StringFlag{Name: "join", Usage: "join string from core (core URL + CA + token/cert); supplies --core/--token/--ca"},
				&cli.StringFlag{Name: "join-file", Usage: "file containing a join string (e.g. core's .avairy/join)"},
				&cli.DurationFlag{Name: "idle-sleep", Usage: "park this node's idle agent after this long quiet; the next directed message respawns it (resuming its session)"},
			},
			Action: runNodeJoin,
		}},
	}
}

// nodeCaps assembles the capability map a node reports at enroll: its OS, plus — when the daemon
// drives an agent — the agent family and (if pinned) the model. Empty values are omitted, so a
// proxy-only node reports just its OS and an unpinned agent reports no model. These land in the
// core's NodeInfo.Caps, the bus roster (list_agents), and the node_enrolled journal record.
func nodeCaps(os, family, model, effort string) map[string]string {
	caps := map[string]string{"os": os}
	if family != "" {
		caps["family"] = family
	}
	if model != "" {
		caps["model"] = model
	}
	if effort != "" {
		caps["effort"] = effort
	}
	return caps
}

// runNodeJoin enrolls and runs the daemon. Flags are read into *flag locals so the wiring is
// unchanged from the original avairy-node main().
func runNodeJoin(_ context.Context, cmd *cli.Command) error {
	core := ref(cmd.String("core"))
	coreMCP := ref("") // the MCP bus base for the local proxy; derived from the join's Bus or --core below
	token := ref(cmd.String("token"))
	id := ref(cmd.String("id"))
	osName := ref(cmd.String("os"))
	ws := ref(cmd.String("workspace"))
	proxy := ref(cmd.String("proxy"))
	interval := ref(cmd.Duration("interval"))
	family := ref(cmd.String("family"))
	model := ref(cmd.String("model"))
	effort := ref(cmd.String("effort"))
	autoCompact := ref(int(cmd.Int("auto-compact")))
	role := ref(cmd.String("role"))
	gateEdits := ref(cmd.Bool("gate-edits"))
	caFile := ref(cmd.String("ca"))
	insecure := ref(cmd.Bool("insecure"))
	join := ref(cmd.String("join"))
	joinFile := ref(cmd.String("join-file"))
	idleSleep := ref(cmd.Duration("idle-sleep"))
	projects := cmd.StringSlice("project")
	allowProjects := cmd.StringSlice("allow-project")
	maxActive := int(cmd.Int("max-active"))
	ownRepos := cmd.Bool("own-repos")

	// A join bundle supplies core URL + how to trust/authenticate in one string, overriding the
	// individual flags (DESIGN.md §4). It carries either an enrollment token or an mTLS client cert.
	var clientCertPEM, clientKeyPEM, joinCA []byte
	if *join != "" || *joinFile != "" {
		jb, err := control.ReadJoin(*join, *joinFile)
		if err != nil {
			return err
		}
		*core = jb.Core
		joinCA = jb.CA
		if jb.Bus != "" {
			*coreMCP = jb.Bus // so --family works from a join alone (needs the MCP bus base)
		}
		if jb.Token != "" {
			*token = jb.Token
		}
		if jb.NodeID != "" {
			*id = jb.NodeID // mTLS: id must match the client cert's SAN
		}
		clientCertPEM, clientKeyPEM = jb.ClientCert, jb.ClientKey
	}

	mtls := len(clientCertPEM) > 0
	if *core == "" || *id == "" || (*token == "" && !mtls) {
		return fmt.Errorf("need --core and --id, plus --token (or a join with a client cert)")
	}
	// The MCP bus rides /mcp on the control endpoint, so the bus base == the core URL. When no join
	// bundle supplied it (token join), default to --core; the local proxy appends /mcp.
	if *coreMCP == "" {
		*coreMCP = *core
	}
	if maxActive > 0 && *idleSleep == 0 {
		return fmt.Errorf("--max-active needs --idle-sleep: an agent only frees its slot when it goes to sleep")
	}
	for _, p := range projects {
		if !project.ValidID(p) {
			return fmt.Errorf("--project %q: %w", p, project.ErrInvalidID)
		}
	}
	slices.Sort(projects)
	projects = slices.Compact(projects)

	n := control.NewNode(*core, *id)
	// TLS trust + (optional) mTLS client identity. A join's CA/client-cert take precedence; else
	// --ca / --insecure. With a publicly-trusted cert and no client cert, none of this is needed.
	switch {
	case len(joinCA) > 0 || mtls:
		client, err := control.TLSClientPEM(joinCA, *insecure, clientCertPEM, clientKeyPEM)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		n.HTTP = client
		// mTLS auth is stateless on core, so the node can transparently re-enroll if core
		// restarts and forgets its session (a token node couldn't — its binding is gone).
		n.ReenrollOnExpiry = mtls
	case *caFile != "" || *insecure:
		client, err := control.TLSClient(*caFile, *insecure)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		n.HTTP = client
	}
	n.SetAllowProjects(allowProjects)
	if err := n.EnrollProjects(*token, *osName, nodeCaps(*osName, *family, *model, *effort), projects); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	fmt.Printf("enrolled node %q (os=%s) with core %s\n", *id, *osName, *core)

	// One session per project the agent works in, each with its own project-scoped client (sharing
	// the enrollment), synced dir and agent. Without --project there's one session on core's primary
	// project, synced into --workspace itself — the layout before projects. With projects,
	// --workspace is the node's workspace root and project <id> syncs into <root>/<id>, like core's;
	// the operator can attach/detach more projects at runtime (followed via the node heartbeat).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := nodeSessionConfig{
		id: *id, coreMCP: *coreMCP, proxy: *proxy, interval: *interval, family: *family, model: *model,
		effort: *effort, autoCompact: *autoCompact, role: *role, gateEdits: *gateEdits, idleSleep: *idleSleep,
		// A node working in several projects starts each session's agent asleep, so only projects
		// that actually get work spend a process (and tokens); --max-active caps how many run at once.
		limits:   spawnLimits{lazy: len(projects) > 0, slots: newAgentSlots(maxActive)},
		ownRepos: ownRepos,
	}
	ns := newNodeSessions(ctx, n, *ws, cfg)

	// Bind the shared local proxy port up front so a port clash aborts join with a clear message
	// instead of leaving a zombie node whose proxy died in the background.
	ln, err := net.Listen("tcp", *proxy)
	if err != nil {
		return fmt.Errorf("proxy: cannot bind %s: %w (another node running on this host? pass --proxy to pick a free port)", *proxy, err)
	}
	go func() {
		if err := http.Serve(ln, ns); err != nil {
			fmt.Fprintln(os.Stderr, "avairy node: proxy server:", err)
		}
	}()

	// Start the initial sessions; a bad family/model/effort aborts join with a clear error.
	initial := projects
	if len(initial) == 0 {
		initial = []string{""}
	}
	for _, p := range initial {
		if err := ns.add(p); err != nil {
			label := ""
			if p != "" {
				label = " for project " + p
			}
			return fmt.Errorf("start session%s: %w", label, err)
		}
	}
	if len(projects) > 0 {
		go ns.follow(ctx)
	}
	<-ctx.Done()
	fmt.Println("avairy node: shutting down")
	ns.wait()
	return nil
}

// nodeSessionConfig is the agent/sync configuration every session of a node shares.
type nodeSessionConfig struct {
	id, coreMCP, proxy    string
	interval              time.Duration
	family, model, effort string
	autoCompact           int
	role                  string
	gateEdits             bool
	idleSleep             time.Duration
	limits                spawnLimits
	ownRepos              bool // run core's git calls for projects this node owns
}

// nodeSession is the node's agent working in one project: a project-scoped client, the synced
// project dir, its git mirror, the agent's session and its sync/heartbeat loop.
type nodeSession struct {
	n           *control.Node
	project     string // "" → core's primary project (a node started without --project)
	prefix      string // the session's path prefix on the local proxy ("" or /p/<project>)
	ws          string // synced project dir ("" → no sync)
	mirrorDir   string
	scratchBase string

	cancel context.CancelFunc // stops the session (detach / node shutdown)

	reconfigCh chan control.ReconfigureCommand
	compactCh  chan struct{}
	clearCh    chan struct{}
	consults   *nodeConsultMgr
}

// label names the session's project in log lines ("" for the single pre-projects session).
func (s *nodeSession) label() string {
	if s.project == "" {
		return ""
	}
	return " [" + s.project + "]"
}

// start keeps the session's mirror fresh and spawns its agent (if the node drives one).
func (s *nodeSession) start(ctx context.Context, cfg nodeSessionConfig) error {
	// Maintain a read-only mirror of the project's canonical repo so the agent can bisect/build
	// past commits locally — on this node's OS — without commit rights (DESIGN.md §9). Lives under
	// the sync-excluded .avairy dir; refreshed in the background, best-effort.
	if s.mirrorDir != "" {
		go func() {
			refreshMirror(ctx, s.n, s.mirrorDir)
			every(ctx, 5*time.Minute, func() {
				refreshMirror(ctx, s.n, s.mirrorDir)
			})
		}()
	}
	s.consults = &nodeConsultMgr{
		n: s.n, coreMCP: cfg.coreMCP, family: cfg.family, model: cfg.model, effort: cfg.effort, gateEdits: cfg.gateEdits,
		cancel: map[string]context.CancelFunc{},
	}
	if cfg.family == "" {
		return nil // proxy-only node
	}
	// Spawn & drive the agent, wired to the session's local MCP proxy. reconfigCh carries operator
	// model/effort changes from the heartbeat loop into the agent's run loop.
	s.reconfigCh = make(chan control.ReconfigureCommand, 8)
	s.compactCh = make(chan struct{}, 4)
	s.clearCh = make(chan struct{}, 4)
	return spawnAgent(ctx, s.n, cfg.family, cfg.id, cfg.role, cfg.model, cfg.effort, cfg.autoCompact, s.ws, cfg.proxy+s.prefix, s.mirrorDir, agent.SessionPersistent, cfg.gateEdits, cfg.idleSleep, s.reconfigCh, s.compactCh, s.clearCh, cfg.limits)
}

// handleCall runs a NodeCall core made of this session — git on the project's repo, which this node
// owns — in the synced project dir, and posts the result. Refused unless the node runs with
// --own-repos.
func (s *nodeSession) handleCall(ctx context.Context, c control.NodeCall, allowed bool) {
	res := control.NodeCallResult{ID: c.ID}
	defer func() {
		if err := s.n.PostCallResult(res); err != nil {
			fmt.Fprintln(os.Stderr, "post call result"+s.label()+":", err)
		}
	}()
	if !allowed {
		res.Error = "this node doesn't run git for core (start it with --own-repos to own a project's repo)"
		return
	}
	if s.ws == "" {
		res.Error = "this node has no synced dir for the project (start it with --workspace)"
		return
	}
	repo, err := git.Open(ctx, s.ws, true) // commits are signed with this machine's git signing key
	if err != nil {
		res.Error = err.Error()
		return
	}
	switch c.Op {
	case control.CallGitHistory:
		res.Output, err = repo.History(ctx, git.HistoryMode(c.Mode), c.Ref, c.Path, c.Limit)
	case control.CallGitCommit:
		res.Output, err = repo.Commit(ctx, c.Paths, c.Message)
		if err == nil {
			fmt.Printf("committed %s%s: %s\n", res.Output, s.label(), c.Message)
		}
	case control.CallGitBundle:
		res.Bundle, err = repo.Bundle(ctx, c.Have)
	default:
		err = fmt.Errorf("unknown call %q", c.Op)
	}
	if err != nil {
		res.Error = err.Error()
	}
}

// loop syncs the session's dir both ways and heartbeats its project until ctx is cancelled.
func (s *nodeSession) loop(ctx context.Context, cfg nodeSessionConfig) {
	n, ws := s.n, s.ws
	syncUp := func() {
		if ws == "" {
			return
		}
		conflicts, err := n.SyncUp(ws)
		if err != nil {
			fmt.Fprintln(os.Stderr, "syncUp"+s.label()+":", err)
		}
		for _, c := range conflicts {
			fmt.Printf("CONFLICT%s %s (hub v%d) — needs reconciliation\n", s.label(), c.Path, c.HubVersion)
		}
	}

	// Push local edits the instant they happen (fsnotify), with the ticker as the fallback poll
	// and the driver for heartbeat + SyncDown (pulling others' changes can't be event-driven —
	// there's no server→node push).
	var watch <-chan struct{}
	if ws != "" {
		if ch, err := workspace.Watch(ctx, ws, workspace.IgnoreFor(ws)); err != nil {
			fmt.Fprintln(os.Stderr, "avairy node: watch (falling back to poll):", err)
		} else {
			watch = ch
		}
	}

	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-watch:
			syncUp() // local change → propagate now
		case <-ticker.C:
			if err := n.Heartbeat(); err != nil {
				fmt.Fprintln(os.Stderr, "heartbeat"+s.label()+":", err)
			}
			// The operator's verdict on a held startup conflict (#21) rides back on the heartbeat.
			if d := n.TakeDirective(); d != "" && ws != "" {
				fmt.Printf("operator chose %q for held startup conflicts%s\n", d, s.label())
				if err := n.ApplyDirective(ws, d); err != nil {
					fmt.Fprintln(os.Stderr, "apply directive:", err)
				}
			}
			// Conflicts the agent resolved via resolve_conflict (#22): unlock + pull canonical BEFORE
			// syncUp, so the marker scan doesn't re-lock the still-markered file first.
			if u := n.TakeUnlocks(); len(u) > 0 && ws != "" {
				if err := n.ApplyUnlocks(ws, u); err != nil {
					fmt.Fprintln(os.Stderr, "apply unlocks:", err)
				}
			}
			// Git work core asks of the project's repo owner (history, commits, bundles).
			for _, c := range n.TakeCalls() {
				go s.handleCall(ctx, c, cfg.ownRepos)
			}
			// Operator-spawned ephemeral consults targeted at this node (#24).
			for _, c := range n.TakeConsults() {
				s.consults.apply(ctx, c)
			}
			// Operator model/effort changes → the agent's run loop (best-effort; dropped only if the
			// small queue overflows or there's no driven agent on this node).
			for _, rc := range n.TakeReconfigures() {
				select {
				case s.reconfigCh <- rc:
				default:
				}
			}
			if n.TakeCompact() {
				select {
				case s.compactCh <- struct{}{}:
				default:
				}
			}
			if n.TakeClearSession() {
				select {
				case s.clearCh <- struct{}{}:
				default:
				}
			}
			syncUp()
			if ws != "" {
				if err := n.SyncDown(ws); err != nil {
					fmt.Fprintln(os.Stderr, "syncDown"+s.label()+":", err)
				}
			}
		}
	}
}

const defaultRole = "You are an avairy agent. Collaborate ONLY through the avairy MCP tools " +
	"(send_message, read_inbox, list_agents, claim_response, post_task, claim_task, list_tasks, report_status, git_history, request_commit, scratch_worktree, list_conflicts, resolve_conflict, fresh_look, note, read_notes). Be terse. " +
	"CRITICAL — how messaging works: your normal turn reply reaches the HUMAN OPERATOR only; it is NOT delivered to any agent. To send ANYTHING to another agent you MUST call send_message(to, body) — a plain turn reply never reaches them, so answering in your reply instead of calling send_message means the recipient gets nothing. " +
	"The operator already sees every send_message in the shared console, so send it ONCE via send_message and do NOT repeat its content in your turn reply (that just wastes tokens). " +
	"When a message in your inbox has \"to\":\"team\", it's a request for exactly ONE agent to handle: call claim_response with its id BEFORE replying — if it returns \"granted\" answer it, if \"denied\" another agent took it so stand down and don't answer."

// readSession reads a persisted agent session id (empty if absent/unreadable).
func readSession(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// writeSession persists the agent's session id (best-effort) so a respawn can resume it.
func writeSession(path, id string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(id), 0o600)
}

// refreshMirror pulls a fresh repo bundle from core and (re)builds the node's read-only mirror.
// Best-effort: a missing repo on core or a transient error just leaves the mirror as-is.
func refreshMirror(ctx context.Context, n *control.Node, mirrorDir string) {
	have, _ := git.MirrorRefs(ctx, mirrorDir) // what we already have → incremental bundle
	b, err := n.PullBundle(ctx, have)
	if err != nil {
		return // core may have no repo, or be briefly unreachable; try again next tick
	}
	if len(b) == 0 {
		return // already current (nothing new)
	}
	if err := git.UpdateMirror(ctx, mirrorDir, b); err != nil {
		fmt.Fprintln(os.Stderr, "avairy node: mirror update:", err)
	}
}

// mirrorRole describes, for the agent's system prompt, how to use the local read-only mirror
// for isolated bisect/build/repro without touching the synced workspace.
func mirrorRole(ws, mirrorDir string) string {
	scratch := filepath.Join(ws, ".avairy", "scratch")
	return " WORKING DISCIPLINE — the synced workspace is a STAGING AREA for commits, shared live with " +
		"other agents; do NOT build, run tests, or experiment in it (that churns everyone's tree). " +
		"You have a READ-ONLY git mirror of the repo at " + mirrorDir + ". Do ALL editing, building, and " +
		"testing in a throwaway worktree off it: `git --git-dir=" + mirrorDir + " worktree add " + scratch +
		"/<name> <ref>` (ref defaults to canonical HEAD), iterate there, then `git --git-dir=" + mirrorDir +
		" worktree remove " + scratch + "/<name>`. Keep every scratch checkout under " + scratch +
		" (NEVER the synced tree). Only once a change is finished and tested, copy just that change into the " +
		"synced workspace and call request_commit — you cannot push the mirror. (To build on your own not-yet-" +
		"committed change, seed the worktree from the synced workspace instead of the mirror.)"
}

// nodeConsultRole is the persona for an operator-spawned ephemeral consult agent running ON a node
// (#24) — same disposable contract as the core consult, but it answers from THIS machine's OS.
const nodeConsultRole = "You are an ephemeral CONSULT agent in avairy, running on this node — so " +
	"you answer from THIS machine's actual OS and filesystem (e.g. validating whether a path exists " +
	"or is valid here). Be concise and direct. You have the avairy MCP tools — use send_message to " +
	"ask other agents and read_inbox for replies. CRITICAL: this session is disposable and NOT saved " +
	"— when it closes, everything here is gone. Anything worth keeping you MUST write to the shared " +
	"blackboard with note(key, text) or open a task with post_task."

// nodeConsultMgr spawns/tears down ephemeral consult agents on this node, on command from core
// (#24). Each runs on its own local proxy (stamping its bus id) and is torn down on "close".
type nodeConsultMgr struct {
	n         *control.Node
	coreMCP   string
	family    string
	model     string
	effort    string
	gateEdits bool
	cancel    map[string]context.CancelFunc // id -> cancel (loop-goroutine only; no mutex needed)
}

func (m *nodeConsultMgr) apply(parent context.Context, cmd control.ConsultCommand) {
	switch cmd.Action {
	case "open":
		if m.coreMCP == "" {
			fmt.Fprintln(os.Stderr, "consult: cannot spawn without a core MCP bus base")
			return
		}
		fam := cmd.Family
		if fam == "" {
			fam = m.family
		}
		cctx, cancel := context.WithCancel(parent)
		proxyAddr, err := startConsultProxy(cctx, m.n, m.coreMCP, cmd.ID, m.gateEdits)
		if err != nil {
			cancel()
			fmt.Fprintln(os.Stderr, "consult proxy:", err)
			return
		}
		ws, err := os.MkdirTemp("", "avairy-"+cmd.ID+"-")
		if err != nil {
			cancel()
			fmt.Fprintln(os.Stderr, "consult workspace:", err)
			return
		}
		if err := spawnAgent(cctx, m.n, fam, cmd.ID, nodeConsultRole, m.model, m.effort, 0, ws, proxyAddr, "", agent.SessionEphemeral, m.gateEdits, 0, nil, nil, nil, spawnLimits{}); err != nil {
			cancel()
			fmt.Fprintln(os.Stderr, "consult spawn:", err)
			return
		}
		m.cancel[cmd.ID] = cancel
		fmt.Printf("opened ephemeral consult %q on this node\n", cmd.ID)
	case "close":
		if c := m.cancel[cmd.ID]; c != nil {
			c()
			delete(m.cancel, cmd.ID)
			fmt.Printf("closed consult %q\n", cmd.ID)
		}
	}
}

// startConsultProxy serves a fresh local MCP proxy (stamping id) + gate on an ephemeral port for a
// consult agent, torn down when ctx cancels. Returns the proxy's listen address.
func startConsultProxy(ctx context.Context, n *control.Node, coreMCP, id string, gateEdits bool) (string, error) {
	h, err := n.MCPProxy(coreMCP, id)
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.Handle("/gate", gating.HookHandler(gateDecider(n, id, gateEdits)))
	mux.Handle("/", h)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	go func() { <-ctx.Done(); _ = srv.Close() }()
	return ln.Addr().String(), nil
}

// spawnAgent starts an agent on this node wired to the local MCP proxy, ships its events to
// the core journal, and injects inbound bus messages (pulled from core) into its session. When
// idle > 0 it tears the subprocess down to a "sleeping" state after that long quiet and lazily
// respawns it on the next wake-worthy directed message (#28) — the node-side mirror of
// internal/supervisor, over the HTTP pull/post transport instead of the in-process bus. A respawn
// resumes the agent's session (so context survives sleep for families that support --resume).
//
// lim.lazy starts the agent asleep (the first wake-worthy message spawns it); lim.slots, if set,
// caps how many of the node's agents run at once — a wake beyond the cap waits (messages kept) until
// another session sleeps and frees its slot.
func spawnAgent(ctx context.Context, n *control.Node, family, agentID, role, model, effort string, autoCompact int, ws, proxy, mirrorDir string, mode agent.SessionMode, gateEdits bool, idle time.Duration, reconfig <-chan control.ReconfigureCommand, compact, clear <-chan struct{}, lim spawnLimits) error {
	if role == "" {
		role = defaultRole
	}
	if mirrorDir != "" {
		role += mirrorRole(ws, mirrorDir)
	}
	// proxy is host:port, optionally followed by the session's path prefix (/p/<project>).
	hostport, prefix, _ := strings.Cut(proxy, "/")
	if prefix != "" {
		prefix = "/" + prefix
	}
	_, pport, err := net.SplitHostPort(hostport)
	if err != nil {
		return err
	}
	proxyURL := "http://127.0.0.1:" + pport + prefix + "/mcp"
	gateURL := "http://127.0.0.1:" + pport + prefix + "/gate"

	ad, err := nodeAdapter(family, gateURL, gateDecider(n, agentID, gateEdits))
	if err != nil {
		return err
	}
	// Fail fast on a bad --effort (e.g. a typo) with a message listing the valid levels, instead of
	// letting the agent spawn and error cryptically later.
	if err := agent.ValidateConfig(ad.Capabilities(), agent.SessionConfig{Model: model, Effort: effort}); err != nil {
		return fmt.Errorf("%s agent %q: %w", family, agentID, err)
	}
	// Persist/resume the session id (DESIGN.md §8) only for a persistent session — never an
	// ephemeral one. Across both node restarts and idle respawns, ResumeID restores the agent's
	// prior conversation for families that honor it (claude --resume, codex thread/resume).
	var sessionFile string
	if ws != "" && ad.Capabilities().SupportsResume && mode != agent.SessionEphemeral {
		sessionFile = filepath.Join(ws, ".avairy", "session")
	}

	// Shared activity state, updated by the per-session event goroutine and the pull loop; read by
	// the idle check. A session is never slept mid-turn (working stays true until turn_done).
	var (
		mu         sync.Mutex
		lastActive = time.Now()
		working    bool
		curModel   = model // mutable: a reconfigure updates these; a respawn picks them up
		curEffort  = effort
	)
	touch := func() {
		mu.Lock()
		lastActive = time.Now()
		mu.Unlock()
	}

	// spawn starts a fresh session (resuming if we have a prior id) and a goroutine shipping its
	// events to core + persisting its session id. Each respawn gets its own event goroutine, which
	// ends when the session's stream closes (on sleep / shutdown).
	spawn := func(sctx context.Context) (agent.Session, error) {
		mu.Lock()
		spModel, spEffort := curModel, curEffort
		mu.Unlock()
		cfg := agent.SessionConfig{
			AgentID:           agentID,
			Role:              role,
			Mode:              mode,
			Workspace:         ws,
			Model:             spModel,
			Effort:            spEffort,
			AutoCompactTokens: autoCompact,
			MCP:               []agent.MCPServer{{Name: "avairy", Type: "http", URL: proxyURL}},
		}
		if sessionFile != "" {
			if prev := readSession(sessionFile); prev != "" {
				cfg.ResumeID = prev
				fmt.Printf("resuming %s session %s for agent %q\n", family, prev, agentID)
			}
		}
		sess, err := ad.Start(sctx, cfg)
		if err != nil {
			return nil, err
		}
		fmt.Printf("spawned %s agent %q → bus via %s\n", family, agentID, proxyURL)
		go func() {
			savedSession := ""
			for ev := range sess.Events() {
				if sessionFile != "" {
					if id := sess.ID(); id != "" && id != savedSession {
						savedSession = id
						writeSession(sessionFile, id)
					}
				}
				r := control.AgentEventReport{AgentID: agentID, Type: string(ev.Type), Text: ev.Text}
				if ev.Tool != nil {
					r.Tool = ev.Tool.Name
					r.ToolInput = agent.TrimInput(ev.Tool.Input) // ship the args so core sees what the agent did
					r.ToolResult = agent.TrimResult(ev.Tool.Result)
				}
				if ev.Usage != nil {
					r.CostUSD = ev.Usage.CostUSD
				}
				_ = n.PostEvents([]control.AgentEventReport{r})
				mu.Lock()
				lastActive = time.Now()
				working = ev.Type != agent.EventTurnDone
				mu.Unlock()
			}
		}()
		touch()
		return sess, nil
	}

	// The node-side runner: spawn (awake), pull inbound messages each tick, wake/deliver/interrupt,
	// and (when idle > 0) sleep on quiet / lazily respawn on the next wake-worthy message.
	go func() {
		var (
			sess            agent.Session
			sessCancel      context.CancelFunc
			pendingReconfig bool                   // a reconfigure awaits the next idle boundary to respawn
			pendingClear    bool                   // a session-clear awaits idle: respawn fresh (sessionFile already wiped)
			holdsSlot       bool                   // this session holds one of the node's --max-active slots
			queued          []control.InboxMessage // wake-worthy messages waiting for a slot
		)
		releaseSlot := func() {
			if holdsSlot {
				lim.slots.release()
				holdsSlot = false
			}
		}
		defer releaseSlot()
		// urgent: one of the operator's messages waits for a slot — it gets the next free one ahead
		// of sessions waiting with only agent chatter.
		urgent := false
		setUrgent := func(on bool) {
			if lim.slots != nil && on != urgent {
				lim.slots.setUrgent(on)
				urgent = on
			}
		}
		defer setUrgent(false)
		wakeUp := func(wasAsleep bool) bool {
			if sess != nil {
				return true
			}
			if lim.slots != nil && !holdsSlot {
				if !lim.slots.tryAcquire(urgent) {
					return false // at the node's --max-active cap: wait for a slot
				}
				holdsSlot = true
				setUrgent(false)
			}
			sctx, sc := context.WithCancel(ctx)
			s, err := spawn(sctx)
			if err != nil {
				sc()
				releaseSlot()
				fmt.Fprintln(os.Stderr, "avairy node: respawn agent:", err)
				return false
			}
			sess, sessCancel = s, sc
			pendingReconfig = false // the fresh session already carries the current model/effort
			if wasAsleep {
				_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventAgentAwake}})
			}
			return true
		}
		sleep := func() {
			if sess == nil {
				return
			}
			sessCancel()
			_ = sess.Close()
			sess, sessCancel = nil, nil
			releaseSlot()
			mu.Lock()
			working = false
			mu.Unlock()
			_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventAgentSleeping}})
			fmt.Printf("agent %q sleeping — a directed message wakes it\n", agentID)
		}
		reportReconfigured := func() {
			mu.Lock()
			m, e := curModel, curEffort
			mu.Unlock()
			_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventReconfigured, Text: m + "/" + e}})
		}
		// applyReconfig records the desired model/effort and applies it live via the session's
		// Reconfigurer where the family supports it, else flags a respawn for the next idle boundary.
		applyReconfig := func(cmd control.ReconfigureCommand) {
			mu.Lock()
			if cmd.Model != "" {
				curModel = cmd.Model
			}
			if cmd.Effort != "" {
				curEffort = cmd.Effort
			}
			mu.Unlock()
			if rc, ok := sess.(agent.Reconfigurer); ok && sess != nil && rc.Reconfigure(ctx, cmd.Model, cmd.Effort) == nil {
				pendingReconfig = false
				reportReconfigured()
				return
			}
			pendingReconfig = true // not live-applicable: respawn once idle (checked each tick)
		}

		if lim.lazy || !wakeUp(false) { // start awake, unless lazy (or no slot free)
			_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventAgentSleeping}})
		}
		// deliver dispatches a wake-worthy message as a turn, waking the agent first; false means
		// there's no slot (or the spawn failed) and the message must wait.
		deliver := func(m control.InboxMessage) bool {
			if sess == nil && m.From == bus.SenderHuman {
				setUrgent(true) // the operator's message may take a slot ahead of others
			}
			if sess == nil && !wakeUp(true) {
				return false
			}
			// Report the turn as starting the moment we dispatch, so the core journal (and both
			// consoles) show "working" during the think gap before the agent's first event.
			mu.Lock()
			working = true
			mu.Unlock()
			_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: string(agent.EventTurnStart)}})
			_ = sess.Send(ctx, bus.AnnotateDelivery(m.ID, bus.ToKind(m.ToKind), m.Body), agent.DeliverySteer)
			touch()
			return true
		}
		waker := bus.NewWaker()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				if sess != nil {
					sessCancel()
					_ = sess.Close()
				}
				return
			case <-t.C:
				// Messages that waited for a --max-active slot go first, in order.
				for len(queued) > 0 && deliver(queued[0]) {
					queued = queued[1:]
				}
				if msgs, err := n.PullInbox(agentID); err == nil {
					for _, m := range msgs {
						if m.Interrupt {
							// Cancel the turn in-band; if the family can't (e.g. claude), hard-stop by
							// closing the subprocess so Stop actually stops it. The next directed message
							// respawns it (resuming the session for families that support --resume).
							if sess == nil {
								continue
							}
							mu.Lock()
							w := working
							mu.Unlock()
							if sess.Interrupt(ctx) != nil {
								sleep() // non-interruptible (claude) → hard-stop, shows "went to sleep"
							} else if w {
								// Interruptible + mid-turn: the turn was cancelled in-band and the agent stays
								// awake. Confirm it, else Stop looks skipped for codex/copilot/grok (no sleep).
								_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventInterrupted}})
							}
							continue
						}
						if m.NoWake {
							continue // context-only (👍/👎 reaction): the agent reads it via read_inbox; no turn
						}
						// Bus hardening (#25): only wake the agent for messages that should trigger a
						// turn (direct, or human/facilitator, within the autonomous-wake budget).
						if !waker.Wake(m.From, bus.ToKind(m.ToKind), false, time.Now()) {
							continue
						}
						if len(queued) > 0 || !deliver(m) {
							if lim.slots != nil && sess == nil {
								if len(queued) == 0 {
									_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventAgentQueued, Text: "waiting for a free agent slot (node --max-active)"}})
									fmt.Printf("agent %q queued — node at its --max-active limit\n", agentID)
								}
								// The operator's messages go ahead of queued agent chatter (order kept within each).
								at := len(queued)
								if m.From == bus.SenderHuman {
									at = slices.IndexFunc(queued, func(q control.InboxMessage) bool {
										return q.From != bus.SenderHuman
									})
									if at < 0 {
										at = len(queued)
									}
								}
								queued = slices.Insert(queued, at, m)
							}
							continue
						}
					}
				}
				if idle > 0 && sess != nil {
					mu.Lock()
					elapsed := !working && time.Since(lastActive) >= idle
					mu.Unlock()
					if elapsed {
						sleep()
					}
				}
				// Apply a pending reconfigure (a family that can't do it live) once the agent is idle —
				// never mid-turn. Respawn with the new model/effort, resuming context where supported.
				if pendingReconfig && sess != nil {
					mu.Lock()
					w := working
					mu.Unlock()
					if !w {
						sessCancel()
						_ = sess.Close()
						sess, sessCancel = nil, nil
						if wakeUp(false) { // uses curModel/curEffort; clears pendingReconfig
							reportReconfigured()
						}
					}
				}
				// Apply a pending session-clear once idle: the sessionFile is already wiped, so the
				// respawn starts a fresh (no-resume) context.
				if pendingClear && sess != nil {
					mu.Lock()
					w := working
					mu.Unlock()
					if !w {
						sessCancel()
						_ = sess.Close()
						sess, sessCancel = nil, nil
						pendingClear = false
						if wakeUp(false) {
							_ = n.PostEvents([]control.AgentEventReport{{AgentID: agentID, Type: control.EventReconfigured, Text: "session cleared"}})
						}
					}
				}
			case cmd := <-reconfig:
				applyReconfig(cmd)
			case <-compact:
				if cp, ok := sess.(agent.Compactor); ok && sess != nil {
					if err := cp.Compact(ctx); err != nil {
						fmt.Fprintln(os.Stderr, "avairy node: compact:", err)
					}
				}
			case <-clear:
				// Discard the persisted session id now so any respawn is fresh; do the respawn at the
				// next idle boundary (checked in the tick), never mid-turn.
				if sessionFile != "" {
					_ = os.Remove(sessionFile)
				}
				pendingClear = true
			}
		}
	}()
	return nil
}

// nodeAdapter builds a node agent's family adapter; a variable so tests can drive a mock.
var nodeAdapter = buildAdapter

// spawnLimits are the node-wide constraints on spawning a session's agent.
type spawnLimits struct {
	lazy  bool        // start asleep: the first wake-worthy message spawns the agent
	slots *agentSlots // caps concurrently running agents (nil → no cap)
}

// agentSlots is a node-wide cap on concurrently running agents (--max-active). Sessions waiting with
// an operator message are urgent: while any is, a freed slot goes only to an urgent session.
type agentSlots struct {
	mu     sync.Mutex
	limit  int
	used   int
	urgent int // sessions currently waiting with an operator message
}

func newAgentSlots(n int) *agentSlots {
	if n <= 0 {
		return nil
	}
	return &agentSlots{limit: n}
}

// tryAcquire takes a slot if one is free — and, while urgent sessions wait, only for an urgent one.
func (s *agentSlots) tryAcquire(urgent bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used >= s.limit || (!urgent && s.urgent > 0) {
		return false
	}
	s.used++
	return true
}

func (s *agentSlots) release() {
	s.mu.Lock()
	s.used--
	s.mu.Unlock()
}

// setUrgent registers (on) or withdraws a session waiting with an operator message.
func (s *agentSlots) setUrgent(on bool) {
	s.mu.Lock()
	if on {
		s.urgent++
	} else {
		s.urgent--
	}
	s.mu.Unlock()
}

func buildAdapter(family, gateURL string, dec gating.Decider) (agent.Adapter, error) {
	if ad, ok := adapter.NewGated(family, dec); ok {
		return ad, nil
	}
	if family != "claude" {
		return nil, fmt.Errorf("unknown family %q (want claude|codex|copilot|grok)", family)
	}
	// The agent runs headless (-p, stream-json) with no interactive prompt, so the PreToolUse hook
	// decides every tool call (allow free actions, deny gated ones) — the hook is the permission system.
	settings, err := gating.ClaudeHookSettings(gateURL)
	if err != nil {
		return nil, err
	}
	ca := claudecode.New()
	ca.ExtraArgs = []string{"--settings", settings}
	return ca, nil
}

// gateDecider is the node's §7 enforcement decision. Free actions pass; gated actions
// (destructive commands, git mutations, installs) are routed to the human operator at core,
// which blocks until the operator allows/denies (or nobody answers → Timeout, which blocks the
// same way but is reported as unanswered, not refused). If core is unreachable it fails closed.
// The verdict is logged so node-side activity is visible.
func gateDecider(n *control.Node, agentID string, gateEdits bool) gating.Decider {
	policy := gating.Policy{GateEdits: gateEdits, Approve: func(ctx context.Context, req gating.Request) (gating.Decision, error) {
		dec, err := n.RequestApproval(ctx, control.ApprovalRequest{
			AgentID: agentID, Kind: string(req.Kind), Summary: req.Summary, Reason: req.Reason, Diff: req.Diff,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "GATE ask-core failed, denying [%s] %s: %v\n", req.Kind, req.Summary, err)
			return gating.Deny, nil
		}
		return gateDecision(dec), nil
	}}
	return func(ctx context.Context, req gating.Request) (gating.Decision, error) {
		d, err := policy.Decide(ctx, req)
		switch {
		case err != nil || d == gating.Deny:
			fmt.Fprintf(os.Stderr, "GATE deny [%s] %s\n", req.Kind, req.Summary)
		case d == gating.Timeout:
			fmt.Fprintf(os.Stderr, "GATE unanswered (timeout, not a denial) [%s] %s\n", req.Kind, req.Summary)
		}
		return d, err
	}
}
