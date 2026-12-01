package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"avairy/internal/control"
	"avairy/internal/gating"
	"avairy/internal/git"
)

// nodeSessions runs a node's sessions — one per project its agent works in — and keeps them in step
// with the projects core reports (operator attach/detach) on the node-level heartbeat. It also
// routes the shared local proxy port: /p/<project>/mcp and /p/<project>/gate go to that session; a
// node started without --project has a single session served at the root (/mcp, /gate).
type nodeSessions struct {
	n    *control.Node // the node's enrolled client (no project)
	root string        // the node's workspace root ("" → no sync)
	cfg  nodeSessionConfig
	ctx  context.Context

	mu       sync.Mutex
	sessions map[string]*nodeSession // project id ("" for the single pre-projects session) → session
	handlers map[string]http.Handler // path prefix → that session's proxy routes
	wg       sync.WaitGroup
}

func newNodeSessions(ctx context.Context, n *control.Node, root string, cfg nodeSessionConfig) *nodeSessions {
	return &nodeSessions{n: n, root: root, cfg: cfg, ctx: ctx, sessions: map[string]*nodeSession{}, handlers: map[string]http.Handler{}}
}

// ServeHTTP routes the local proxy port to the session the path names.
func (ns *nodeSessions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := ""
	if rest, ok := strings.CutPrefix(r.URL.Path, "/p/"); ok {
		id, _, _ := strings.Cut(rest, "/")
		prefix = "/p/" + id
	}
	ns.mu.Lock()
	h := ns.handlers[prefix]
	ns.mu.Unlock()
	if h == nil {
		http.Error(w, "no session for "+prefix+" on this node", http.StatusNotFound)
		return
	}
	h.ServeHTTP(w, r)
}

// add starts a session for project id ("" → the single session syncing root itself for core's
// primary project): prepares its synced dir, serves its proxy routes, spawns its agent and runs its
// sync/heartbeat loop until removed or the node stops.
func (ns *nodeSessions) add(id string) error {
	ns.mu.Lock()
	_, running := ns.sessions[id]
	ns.mu.Unlock()
	if running {
		return nil
	}
	s := &nodeSession{n: ns.n, ws: ns.root}
	if id != "" {
		s.n, s.project, s.prefix = ns.n.ForProject(id), id, "/p/"+id
		if ns.root != "" {
			s.ws = filepath.Join(ns.root, id)
		}
	}
	if s.ws != "" {
		// The session's synced copy; create it if absent (SyncDown populates it from the hub).
		if err := os.MkdirAll(s.ws, 0o755); err != nil {
			return fmt.Errorf("workspace: %w", err)
		}
		// Self-ignore the session's <ws>/.avairy (mirror, session, scratch) so it's never committed
		// to the synced project repo.
		_ = control.EnsureStateDir(filepath.Join(s.ws, ".avairy"))
		// Adopt the hub's versions for files already present locally before the first sync, so a
		// pre-populated workspace (or a restart — base is in-memory) doesn't push everything from
		// base 0 and report a spurious conflict on every file.
		if err := s.n.ResumeFromHub(s.ws); err != nil {
			fmt.Fprintln(os.Stderr, "avairy node: resume from hub"+s.label()+":", err)
		}
		// The read-only mirror and disposable scratch worktrees (sync-excluded .avairy), known up
		// front so the proxy can cut scratch worktrees here, on this node, instead of on core.
		s.mirrorDir = filepath.Join(s.ws, ".avairy", "mirror.git")
		s.scratchBase = filepath.Join(s.ws, ".avairy", "scratch")
	}

	// The MCP proxy → the project's bus on core (stamping this node's identity == agent id) plus
	// the /gate endpoint the Claude PreToolUse hook calls.
	h, err := s.n.MCPProxy(ns.cfg.coreMCP, ns.cfg.id)
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	// scratch_worktree must run on THIS node (build/reproduce is node-local, DESIGN.md §9), so
	// intercept it and cut worktrees off the local mirror; every other tool passes through.
	if s.mirrorDir != "" {
		h = control.InterceptWorktree(h, &git.Repo{Dir: s.mirrorDir, WorktreeBase: s.scratchBase})
	}
	mux := http.NewServeMux()
	mux.Handle(s.prefix+"/gate", gating.HookHandler(gateDecider(s.n, ns.cfg.id, ns.cfg.gateEdits)))
	mux.Handle(s.prefix+"/", http.StripPrefix(s.prefix, h)) // MCP proxy (serves <prefix>/mcp)

	ctx, cancel := context.WithCancel(ns.ctx)
	s.cancel = cancel
	ns.mu.Lock()
	ns.sessions[id] = s
	ns.handlers[s.prefix] = mux
	ns.mu.Unlock()
	if err := s.start(ctx, ns.cfg); err != nil {
		ns.remove(id)
		return err
	}
	fmt.Printf("session%s: MCP proxy for agent %q at http://%s%s/mcp → %s (gate at %s/gate)\n", s.label(), ns.cfg.id, ns.cfg.proxy, s.prefix, ns.cfg.coreMCP, s.prefix)
	ns.wg.Add(1)
	go func() {
		defer ns.wg.Done()
		s.loop(ctx, ns.cfg)
	}()
	return nil
}

// remove stops project id's session: its agent, sync loop and proxy routes. Its synced dir is kept.
func (ns *nodeSessions) remove(id string) {
	ns.mu.Lock()
	s := ns.sessions[id]
	delete(ns.sessions, id)
	if s != nil {
		delete(ns.handlers, s.prefix)
	}
	ns.mu.Unlock()
	if s != nil && s.cancel != nil {
		s.cancel()
		fmt.Printf("session%s stopped (detached)\n", s.label())
	}
}

// reconcile starts sessions for newly attached projects and stops the ones the node was detached
// from.
func (ns *nodeSessions) reconcile(projects []string) {
	ns.mu.Lock()
	var stale []string
	for id := range ns.sessions {
		if id != "" && !slices.Contains(projects, id) {
			stale = append(stale, id)
		}
	}
	ns.mu.Unlock()
	for _, id := range stale {
		ns.remove(id)
	}
	for _, id := range projects {
		if err := ns.add(id); err != nil {
			fmt.Fprintf(os.Stderr, "avairy node: start session for project %s: %v\n", id, err)
		}
	}
}

// follow keeps the node live and its sessions matching its attachments, until ctx is cancelled.
func (ns *nodeSessions) follow(ctx context.Context) {
	every(ctx, ns.cfg.interval, func() {
		if err := ns.n.NodeHeartbeat(); err != nil {
			fmt.Fprintln(os.Stderr, "node heartbeat:", err)
			return
		}
		if projects, known := ns.n.Attachments(); known {
			ns.reconcile(projects)
		}
	})
}

// wait blocks until every session's loop has returned.
func (ns *nodeSessions) wait() {
	ns.wg.Wait()
}
