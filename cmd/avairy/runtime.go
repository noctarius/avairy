package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"avairy/internal/agent"
	"avairy/internal/board"
	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/git"
	"avairy/internal/index"
	"avairy/internal/journal"
	"avairy/internal/mcp"
	"avairy/internal/operator"
	"avairy/internal/project"
	"avairy/internal/tui"
	"avairy/internal/workspace"
)

// runtimeDeps is the core-wide configuration every project runtime is built from.
type runtimeDeps struct {
	store       *project.Store
	family      string
	model       string
	gateEdits   bool
	budget      float64
	agentBudget float64
	realAgents  bool   // an LLM-backed fresh look / dispatch picker may spend credits
	controlOn   bool   // the node control API is served: projects get a hub, seed sync and a channel
	opToken     string // operator API token
	web         bool   // serve the browser console
	httpLog     *log.Logger
	localBase   string            // http://127.0.0.1:<port>: the loopback bus + operator API
	coreJournal journal.Log       // core-wide audit trail (nil → not recorded)
	retention   journal.Retention // how much sealed journal history projects keep (zero → all)
	progress    *progress         // startup reporting (nil → silent; goes quiet once the console opens)
	access      *operator.Access  // operator certs, invites, revocation (nil → any CA-signed operator cert)
}

// projectRuntime is one running project on core: its state (coreProject) plus everything that
// works on it — approvals, owner-less conflicts, operator services, consults, facilitator,
// dispatch, cost monitor, journal index and, when nodes can connect, the canonical hub, seed sync,
// git and its control channel.
type projectRuntime struct {
	*coreProject
	ctx    context.Context
	cancel context.CancelFunc

	approvals *control.Approvals
	conflicts *control.Conflicts
	svc       *operator.Services
	op        http.Handler // the project's operator API
	mcpHTTP   http.Handler // the project's MCP bus endpoint
	consults  *consultMgr
	channel   *control.Channel // nil when the control API isn't served
	index     *index.Index     // the journal search index (nil when it couldn't be opened)

	cleanups []func() // run in reverse on stop
}

// busURL is where core-local agents (live alice, consults) reach this project's bus.
func (rt *projectRuntime) busURL(base string) string {
	return base + mcp.EndpointPath + "/" + rt.meta.ID
}

// runtimes holds the running projects. The primary is the project the attached TUI shows and that
// requests naming no project go to; it can't be archived while core runs.
type runtimes struct {
	deps runtimeDeps
	root context.Context

	mu       sync.Mutex
	m        map[string]*projectRuntime
	primary  string
	core     *control.Core                 // set when the first project starts with controlOn
	control  func() *operator.ControlState // set once the control API is up
	newToken func() string                 // rotate the enrollment token; nil when token joins are off
}

func newRuntimes(ctx context.Context, deps runtimeDeps) *runtimes {
	return &runtimes{deps: deps, root: ctx, m: map[string]*projectRuntime{}}
}

func (rs *runtimes) get(id string) *projectRuntime {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if id == "" {
		id = rs.primary
	}
	return rs.m[id]
}

func (rs *runtimes) all() []*projectRuntime {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := make([]*projectRuntime, 0, len(rs.m))
	for _, rt := range rs.m {
		out = append(out, rt)
	}
	return out
}

// ids lists the running projects, sorted.
func (rs *runtimes) ids() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := make([]string, 0, len(rs.m))
	for id := range rs.m {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (rs *runtimes) controlCore() *control.Core {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.core
}

// isPrimary reports whether id is the primary project (backs Services.ProjectOpen).
func (rs *runtimes) isPrimary(id string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return id == rs.primary
}

// setControl publishes the control API's state and token rotation to every project's operator
// services (including ones started later).
func (rs *runtimes) setControl(state func() *operator.ControlState, newToken func() string) {
	rs.mu.Lock()
	rs.control, rs.newToken = state, newToken
	rts := make([]*projectRuntime, 0, len(rs.m))
	for _, rt := range rs.m {
		rts = append(rts, rt)
	}
	rs.mu.Unlock()
	for _, rt := range rts {
		rt.svc.NewToken = newToken
	}
}

func (rs *runtimes) controlState() *operator.ControlState {
	rs.mu.Lock()
	f := rs.control
	rs.mu.Unlock()
	if f == nil {
		return nil
	}
	return f()
}

// startAll starts every active project; the primary must already run.
func (rs *runtimes) startAll() {
	for _, m := range rs.deps.store.List() {
		if m.Archived || rs.get(m.ID) != nil {
			continue
		}
		if _, err := rs.start(m); err != nil {
			rs.deps.httpLog.Printf("avairy: project %s not started: %v", m.ID, err)
		}
	}
}

// projectChanged keeps the running set in step with the registry: a created or unarchived project
// starts, an archived or deleted one stops.
func (rs *runtimes) projectChanged(event string, m project.Meta) {
	switch event {
	case "project_created", "project_unarchived":
		if rs.get(m.ID) == nil {
			if _, err := rs.start(m); err != nil {
				rs.deps.httpLog.Printf("avairy: start project %s: %v", m.ID, err)
			}
		}
	case "project_archived", "project_deleted":
		rs.stop(m.ID)
	}
}

// stop shuts project id's runtime down: unroutes it, cancels its goroutines and persists/closes its
// state.
func (rs *runtimes) stop(id string) {
	rs.mu.Lock()
	rt := rs.m[id]
	delete(rs.m, id)
	core := rs.core
	rs.mu.Unlock()
	if rt == nil {
		return
	}
	if core != nil {
		core.RemoveChannel(id)
	}
	rt.cancel()
	for i := len(rt.cleanups) - 1; i >= 0; i-- {
		rt.cleanups[i]()
	}
}

// stopAll stops every project (at core shutdown).
func (rs *runtimes) stopAll() {
	for _, rt := range rs.all() {
		rs.stop(rt.meta.ID)
	}
}

// start opens project m and wires everything that runs on it. The first project started becomes the
// primary.
func (rs *runtimes) start(m project.Meta) (*projectRuntime, error) {
	d := rs.deps
	p, err := openCoreProject(d.store, m, d.progress)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(rs.root)
	rt := &projectRuntime{coreProject: p, ctx: ctx, cancel: cancel}
	rt.cleanups = append(rt.cleanups, p.Close) // runs last
	id, jrnl, b, bd, mcpSrv := m.ID, p.jrnl, p.bus, p.board, p.mcpSrv
	rt.mcpHTTP = mcpSrv.HTTPHandler()

	// fresh_look: any agent can request a clean-context second opinion (DESIGN.md §8).
	mcpSrv.EnableFreshLook(makeFreshLook(d.family, d.model, bd, mcpSrv.Blackboard()))

	// Human-in-the-loop gating broker (DESIGN.md §7): gated actions from any agent (local or
	// via a node) block here until the operator allows/denies them in the TUI. Journaling the
	// lifecycle both audits it and wakes the TUI to refresh its approvals view. The wait is
	// bounded (just under the node hook's 300s timeout) and fails closed.
	// Each project has its own broker (so an allow-for-session grant stays within the project), but
	// every console sees all of them (fleetApprovals) — and the lifecycle is journaled into every
	// running project, so a console on any project refreshes and nothing waits unseen until it
	// times out.
	rt.approvals = control.NewApprovals(280 * time.Second)
	rt.approvals.OnRequest = func(a control.Approval) {
		rs.journalEverywhere(a.AgentID, map[string]any{"event": "approval_requested", "id": a.ID, "kind": a.Kind, "summary": a.Summary, "project": id})
	}
	rt.approvals.OnResolve = func(a control.Approval, decision string) {
		rs.journalEverywhere(a.AgentID, map[string]any{"event": "approval_resolved", "id": a.ID, "kind": a.Kind, "summary": a.Summary, "decision": decision, "project": id, "by": a.By})
	}

	// Owner-less conflicts (DESIGN.md §9, item #19): the operator's seed workspace diverging from a
	// node's edit (or a git conflict) has no agent to hand it to, so it surfaces in the TUI Conflicts
	// view. Journaling the lifecycle wakes the TUI to refresh.
	rt.conflicts = control.NewConflicts()
	rt.conflicts.OnRaise = func(oc control.OperatorConflict) {
		jrnl.Append(journal.KindSystem, "core", map[string]any{"event": "conflict_raised", "id": oc.ID, "path": oc.Path, "source": oc.Source})
	}
	rt.conflicts.OnResolve = func(oc control.OperatorConflict, decision string) {
		jrnl.Append(journal.KindSystem, "core", map[string]any{"event": "conflict_resolved", "id": oc.ID, "path": oc.Path, "decision": decision, "by": oc.By})
	}

	// The project's operator surface (#18): it yields both the in-process TUI deps (svc.Deps) and
	// the remote operator API.
	svc := &operator.Services{
		Journal: jrnl, Roster: rosterOf(mcpSrv), Tasks: bd.List,
		Notes:     func() []board.Note { return mcpSrv.Blackboard().Read("") }, // blackboard view (#27)
		Approvals: fleetApprovals{rs: rs, own: id}, Conflicts: rt.conflicts, Bus: b,
		Projects: d.store, CoreJournal: d.coreJournal, Project: id,
		AgentProjects: rs.agentProjects, Access: d.access,
	}
	rt.svc = svc
	svc.ProjectOpen = rs.isPrimary
	svc.ProjectChanged = rs.projectChanged
	svc.History = func(pid string) (journal.Stats, error) {
		return projectHistory(d.store, pid)
	}
	svc.ClearProjectHistory = rs.clearHistory
	svc.Control = rs.controlState
	rs.mu.Lock()
	svc.NewToken = rs.newToken
	rs.mu.Unlock()
	// Agent commands go to a core-local agent's supervisor directly, else to the node whose id
	// matches the agent, on this project's channel (delivered on its next heartbeat).
	svc.ReconfigureAgent = func(agentID, rcModel, rcEffort string) {
		if sup := localAgents.get(agentID); sup != nil {
			sup.Reconfigure(rcModel, rcEffort)
		} else if rt.channel != nil {
			rt.channel.QueueReconfigure(agentID, control.ReconfigureCommand{AgentID: agentID, Model: rcModel, Effort: rcEffort})
		}
	}
	svc.CompactAgent = func(agentID string) {
		if sup := localAgents.get(agentID); sup != nil {
			sup.Compact()
		} else if rt.channel != nil {
			rt.channel.QueueCompact(agentID)
		}
	}
	svc.ClearSessionAgent = func(agentID string) {
		if sup := localAgents.get(agentID); sup != nil {
			sup.ClearSession()
		} else if rt.channel != nil {
			rt.channel.QueueClearSession(agentID)
		}
	}
	svc.AgentConfigs = func() []tui.AgentConfig {
		return rs.agentConfigs(rt)
	}
	if d.controlOn {
		svc.AttachAgent = func(agentID, projectID string) error {
			return rs.controlCore().Attach(agentID, projectID)
		}
		svc.DetachAgent = func(agentID, projectID string) error {
			return rs.controlCore().Detach(agentID, projectID)
		}
		svc.Nodes = rs.nodeItems
	}

	// Snapshot the materialized views (task board + blackboard) with the journal seq they reflect,
	// so a restart replays only the tail after the snapshot instead of the whole journal (DESIGN.md
	// §10). Persisted on a timer and on stop.
	saveSnapshot := func() {
		head := jrnl.Head()
		if err := board.SaveSnapshot(p.snapshotPath(), head, bd, mcpSrv.Blackboard()); err != nil {
			d.httpLog.Printf("avairy: project %s: persist snapshot: %v", id, err)
			return
		}
		p.snapSeq.Store(head)
	}
	rt.cleanups = append(rt.cleanups, saveSnapshot)
	go every(ctx, 30*time.Second, saveSnapshot)

	// Queryable SQLite projection of the journal (DESIGN.md §10): search over message/agent content
	// and a seq→segment map for locating old records in the cold archive. Fail-soft — the JSONL
	// segments remain the source of truth, so a DB failure just disables querying.
	var ix *index.Index
	if opened, err := index.Open(p.indexPath()); err != nil {
		d.httpLog.Printf("avairy: project %s: open journal index (search disabled): %v", id, err)
	} else {
		ix = opened
		rt.index = ix
		svc.JournalIndex = ix
		go ix.Run(ctx, p.dir, jrnl)
		rt.cleanups = append(rt.cleanups, func() {
			ix.Close()
		})
	}

	// Journal retention: hourly, drop the oldest sealed segments past the configured age/size —
	// only ones the board snapshot already covers, so a restart never needs them — and their rows
	// in the search index.
	if d.retention.Enabled() {
		go soonAndEvery(ctx, time.Minute, time.Hour, func() {
			pruned, err := journal.PruneSegments(p.dir, d.retention, p.snapSeq.Load())
			if err != nil {
				d.httpLog.Printf("avairy: project %s: prune journal: %v", id, err)
			}
			if pruned > 0 {
				d.httpLog.Printf("avairy: project %s: pruned journal history up to seq %d", id, pruned)
				if ix != nil {
					_ = ix.Prune(pruned)
				}
			}
		})
	}

	// Operator-spawned ephemeral consult agents (#24), on this project's bus.
	rt.consults = &consultMgr{
		ctx: ctx, family: d.family, model: d.model, busURL: rt.busURL(d.localBase), b: b, jrnl: jrnl,
		approvals: rt.approvals, mcpSrv: mcpSrv, gateEdits: d.gateEdits, nodeOnline: rs.nodeOnline,
		cancel: map[string]context.CancelFunc{}, node: map[string]string{}, used: map[string]bool{},
	}
	rs.mu.Lock()
	if rs.primary != "" && rs.primary != id {
		rt.consults.scope = "-" + id
	}
	rs.mu.Unlock()
	svc.Consult = rt.consults.Open
	svc.CloseConsult = rt.consults.Close

	// Background services: the facilitator nudges stuck agents and routes @facilitator requests; the
	// cost monitor enforces budgets.
	startFacilitator(ctx, b, mcpSrv, bd, jrnl, d.realAgents, d.family, d.model, rt.approvals, rt.conflicts)
	rt.cleanups = append(rt.cleanups, startCostMonitor(jrnl, b, d.agentBudget, d.budget))
	startFacilitatorDispatch(ctx, b, mcpSrv, jrnl, d.realAgents, d.family, d.model)

	if d.controlOn {
		rs.wireControl(rt)
	}
	rt.op = operator.NewServer(svc, d.opToken, d.web).Handler()

	rs.mu.Lock()
	if rs.primary == "" {
		rs.primary = id
	}
	rs.m[id] = rt
	rs.mu.Unlock()
	return rt, nil
}

// wireControl gives a project what remote nodes need: the canonical hub (restored from disk and
// persisted), seed sync of the project dir (with git history/commit/bundle when it's a repo), and
// its control channel, registered on the shared control.Core.
func (rs *runtimes) wireControl(rt *projectRuntime) {
	d := rs.deps
	ctx, id, jrnl, b, mcpSrv := rt.ctx, rt.meta.ID, rt.jrnl, rt.bus, rt.mcpSrv

	// Restore the canonical hub from disk so a core restart doesn't lose state (DESIGN.md §9);
	// persist it periodically and on stop. Contents live in a content-addressed blob store; only
	// the index is held in memory and rewritten (an older hub.json snapshot is imported once).
	doneHub := d.progress.step("%s: loading the file hub", id)
	hub, err := workspace.OpenHub(rt.hubDir(), rt.hubPath())
	if err != nil {
		d.httpLog.Printf("avairy: project %s: open hub (starting empty, in memory): %v", id, err)
		hub = workspace.NewHub()
	}
	doneHub("%s files", thousands(len(hub.List())))
	rt.cleanups = append(rt.cleanups, func() {
		if err := hub.Save(rt.hubPath()); err != nil {
			d.httpLog.Printf("avairy: project %s: persist hub: %v", id, err)
		}
	})
	go every(ctx, 5*time.Second, func() {
		if _, err := hub.SaveIfDirty(rt.hubPath()); err != nil {
			d.httpLog.Printf("avairy: project %s: persist hub: %v", id, err)
		}
	})

	ch := control.NewChannel(id, hub, jrnl)
	var bundleFn func(context.Context, []string) ([]byte, error)
	if rt.meta.Owner != "" {
		// A node owns the repo: no dir on core to seed from; the hub is filled by the owner's first
		// sync, and git (history, commits, mirror bundles) runs on the owner over the channel.
		owner := &ownerRepo{store: d.store, id: id, ch: ch}
		mcpSrv.EnableGit(owner, gitApprover(rt.approvals))
		rt.svc.Commit = func(message, by string) (string, error) {
			hash, err := owner.Commit(context.Background(), nil, message)
			if err == nil {
				jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "git_commit", "hash": hash, "message": message, "owner": owner.owner(), "by": by})
			}
			return hash, err
		}
		bundleFn = owner.bundle
	} else {
		// Seed the canonical hub from the project dir (synced both ways) and, if it's a git repo,
		// wire history/commit/bundle.
		var commitFn func(message, by string) (string, error)
		var seedCleanup func()
		doneSeed := d.progress.step("%s: scanning %s", id, rt.workDir)
		commitFn, bundleFn, seedCleanup = setupSeedWorkspace(ctx, mcpSrv, hub, rt.workDir, rt.conflicts, rt.approvals, jrnl)
		doneSeed("in sync with the hub")
		rt.cleanups = append(rt.cleanups, seedCleanup)
		rt.svc.Commit = commitFn // operator /commit over the API/TUI (nil when no git repo)
	}
	rt.channel = ch
	ch.Approvals = rt.approvals // one broker feeds both node agents and the operator TUI
	ch.Bundle = bundleFn        // serve the repo as a bundle for node mirrors (nil if no repo)
	ch.OnConflict = func(agentID, path string, hubVersion uint64, hubContent, yourContent []byte) {
		body := fmt.Sprintf("CONFLICT on %s — another agent changed it (now hub v%d). Your working copy now has git-style conflict markers (<<<<<<< your edit / ======= / >>>>>>> hub); edit %s to resolve them and remove the markers — it will then sync as the next version. (Or submit a merge directly with resolve_conflict.)",
			path, hubVersion, path)
		b.Publish("avairy", bus.Agent(agentID), body, agent.DeliverySteer)
	}
	// A node's first-sync (startup) conflicts have no owning agent — surface the operator's choice
	// (resync / resolve / overview) on the Conflicts surface; the verdict rides back to the node on
	// its heartbeat (#21). One entry per node; Path carries the node id.
	ch.OnNodeConflict = func(nodeID, summary string, paths []string) {
		rt.conflicts.Raise(control.OperatorConflict{Path: nodeID, Source: "node-startup", Detail: summary})
	}
	rt.svc.NodeDirective = ch.SetNodeDirective
	// Conflict reconciliation (DESIGN.md §9): agents resolve divergent edits via resolve_conflict
	// (merged content → next canonical version). For a node agent, also unlock the path so the node
	// drops its stale markers and pulls the merged content (#22).
	mcpSrv.EnableConflicts(func(agentID, path string, content []byte) (uint64, error) {
		v := hub.Resolve(agentID, path, content).Version
		ch.ResolveNodeConflict(agentID, path)
		return v, nil
	})
	// list_conflicts (#22): the agent's authoritative conflicted-file list, from what its node
	// reports on heartbeat — so it never greps for markers (agent id == node id).
	mcpSrv.EnableConflictList(ch.NodeConflicts)
	// When a node enrolls into this project, register its agent on the project's bus (identity,
	// caps, inbox); deliver that agent's inbound bus messages back over the control channel.
	ch.OnEnroll = func(nodeID string, caps map[string]string) {
		mcpSrv.RegisterAgent(nodeID, mcp.AgentRoles(nodeID, caps), caps) // node id == agent's bus identity
	}
	ch.OnForget = func(nodeID string) {
		mcpSrv.Unregister(nodeID) // ephemeral node dropped on disconnect → remove its agent from the roster
	}
	ch.InboxDrainer = func(agentID string) []control.InboxMessage {
		var out []control.InboxMessage
		for _, m := range mcpSrv.DrainInbox(agentID) {
			out = append(out, control.InboxMessage{ID: m.ID, From: m.From, Body: m.Body, Delivery: string(m.Delivery), Interrupt: m.Interrupt, NoWake: m.NoWake, ToKind: string(m.To.Kind)})
		}
		return out
	}
	rt.consults.ch = ch // enable node-targeted consults (#24)

	rs.mu.Lock()
	if rs.core == nil {
		rs.core = control.NewCoreFor(ch) // the first project started is the primary
		rs.core.Journal = d.coreJournal
	} else {
		rs.core.AddChannel(ch)
	}
	core := rs.core
	rs.mu.Unlock()
	// The owner works in its project: attach it if it's already connected (else it attaches by
	// joining with --project, or the operator attaches it later).
	if rt.meta.Owner != "" {
		_ = core.Attach(rt.meta.Owner, id)
	}
}

// ownerCallTimeout bounds a git call to a project's owner node (a commit may wait on signing).
const ownerCallTimeout = 2 * time.Minute

// ownerRepo is a project's canonical repo held by its owner node: history, commits and mirror
// bundles run there, over the project's control channel. The owner is read from the registry on
// every call, so a hand-over takes effect at once.
type ownerRepo struct {
	store *project.Store
	id    string
	ch    *control.Channel
}

func (o *ownerRepo) owner() string {
	m, _ := o.store.Get(o.id)
	return m.Owner
}

func (o *ownerRepo) call(ctx context.Context, c control.NodeCall) (control.NodeCallResult, error) {
	ctx, cancel := context.WithTimeout(ctx, ownerCallTimeout)
	defer cancel()
	owner := o.owner()
	res, err := o.ch.CallNode(ctx, owner, c)
	if errors.Is(err, control.ErrNodeOffline) {
		return res, fmt.Errorf("project %s's repo is on node %s, which is offline — history and commits are unavailable until it's back", o.id, owner)
	}
	return res, err
}

func (o *ownerRepo) History(ctx context.Context, mode git.HistoryMode, ref, path string, limit int) (string, error) {
	res, err := o.call(ctx, control.NodeCall{Op: control.CallGitHistory, Mode: string(mode), Ref: ref, Path: path, Limit: limit})
	return res.Output, err
}

func (o *ownerRepo) Commit(ctx context.Context, paths []string, message string) (string, error) {
	res, err := o.call(ctx, control.NodeCall{Op: control.CallGitCommit, Paths: paths, Message: message})
	return res.Output, err
}

func (o *ownerRepo) bundle(ctx context.Context, have []string) ([]byte, error) {
	res, err := o.call(ctx, control.NodeCall{Op: control.CallGitBundle, Have: have})
	return res.Bundle, err
}

// agentProjects maps each agent-driving node to the projects it works in.
func (rs *runtimes) agentProjects() map[string][]string {
	core := rs.controlCore()
	if core == nil {
		return nil
	}
	out := map[string][]string{}
	for _, n := range core.Nodes() {
		if n.Caps["family"] != "" && len(n.Projects) > 0 {
			out[n.ID] = n.Projects
		}
	}
	return out
}

// nodeOnline reports whether a node is enrolled and live (false when nodes can't connect).
// clearHistory clears a running project's history; a stopped one is cleared offline.
func (rs *runtimes) clearHistory(id, keep, by string) (operator.ClearResult, error) {
	if rt := rs.get(id); rt != nil {
		return clearHistory(rt.coreProject, rt.index, keep, by)
	}
	if _, ok := rs.deps.store.Get(id); !ok {
		return operator.ClearResult{}, fmt.Errorf("%w: %s", project.ErrNotFound, id)
	}
	return clearHistoryOffline(rs.deps.store, id, keep)
}

// nodeItems lists the nodes core knows for the consoles. A node that joined without --project
// works in the primary project only.
func (rs *runtimes) nodeItems() []operator.NodeItem {
	core := rs.controlCore()
	if core == nil {
		return nil
	}
	rs.mu.Lock()
	primary := rs.primary
	rs.mu.Unlock()
	var out []operator.NodeItem
	for _, n := range core.Nodes() {
		ps := append([]string(nil), n.Projects...)
		if len(ps) == 0 && !n.MultiProject {
			ps = []string{primary}
		}
		out = append(out, operator.NodeItem{
			ID: n.ID, Online: n.Live, Family: n.Caps["family"], OS: n.OS, LastSeen: n.LastSeen,
			Projects: ps, MultiProject: n.MultiProject, AllowProjects: n.AllowProjects,
		})
	}
	slices.SortFunc(out, func(a, b operator.NodeItem) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (rs *runtimes) nodeOnline(nodeID string) bool {
	core := rs.controlCore()
	return core != nil && core.NodeOnline(nodeID)
}

// agentConfigs builds the reconfigure options for a project's agents: its core-local agents (from
// their supervisors) plus each agent-driving node attached to it (modes from the family, current
// model/effort from its enroll caps; node model enumeration is a follow-up, so their picker is
// free-text for now).
func (rs *runtimes) agentConfigs(rt *projectRuntime) []tui.AgentConfig {
	roster := rosterOf(rt.mcpSrv)()
	var out []tui.AgentConfig
	for _, c := range localConfigs() {
		if slices.Contains(roster, c.Agent) {
			out = append(out, c)
		}
	}
	core := rs.controlCore()
	if core == nil {
		return out
	}
	for _, n := range core.Nodes() {
		fam := n.Caps["family"]
		if fam == "" || !slices.Contains(n.Projects, rt.meta.ID) {
			continue // proxy-only node, or not working in this project
		}
		ad, err := buildAdapter(fam, "", nil)
		if err != nil {
			continue
		}
		out = append(out, agentConfig(n.ID, ad.Capabilities(), n.Caps["model"], n.Caps["effort"], nil))
	}
	return out
}

// mcpHandler serves the MCP bus: /mcp is the primary project's, /mcp/<id> project id's.
func (rs *runtimes) mcpHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(mcp.EndpointPath, func(w http.ResponseWriter, r *http.Request) {
		rs.serveMCP("", w, r)
	})
	mux.HandleFunc(mcp.EndpointPath+"/{project}", func(w http.ResponseWriter, r *http.Request) {
		rs.serveMCP(r.PathValue("project"), w, r)
	})
	return mux
}

func (rs *runtimes) serveMCP(id string, w http.ResponseWriter, r *http.Request) {
	rt := rs.get(id)
	if rt == nil {
		http.Error(w, "unknown or stopped project "+id, http.StatusNotFound)
		return
	}
	rt.mcpHTTP.ServeHTTP(w, r)
}

// operatorHandler serves the operator API of the project a request names (X-Avairy-Project header,
// or ?project= for the browser's EventSource); none → the primary project.
func (rs *runtimes) operatorHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(control.HeaderProject)
		if id == "" {
			id = r.URL.Query().Get("project")
		}
		rt := rs.get(id)
		if rt == nil && strings.HasPrefix(r.URL.Path, operator.PathUI) {
			// The console page and its assets are static: serve them for a stopped project too, so its
			// project tabs (fetched project-less) still offer a way over to a running one.
			rt = rs.get("")
		}
		if rt == nil {
			http.Error(w, "unknown or stopped project "+id, http.StatusNotFound)
			return
		}
		rt.op.ServeHTTP(w, r)
	})
}

// journalEverywhere appends a system record to every running project's journal.
func (rs *runtimes) journalEverywhere(actor string, data map[string]any) {
	for _, rt := range rs.all() {
		rt.jrnl.Append(journal.KindSystem, actor, data)
	}
}

// fleetApprovals is a console's view of the approvals of every running project: its own project's
// first, then the others' — tagged "[project]" with ids qualified as "<project>/<id>", so resolving
// one reaches the broker it came from.
type fleetApprovals struct {
	rs  *runtimes
	own string
}

func (f fleetApprovals) Pending() []control.Approval {
	rts := f.rs.all()
	slices.SortFunc(rts, func(a, b *projectRuntime) int {
		switch {
		case a.meta.ID == f.own:
			return -1
		case b.meta.ID == f.own:
			return 1
		}
		return strings.Compare(a.meta.ID, b.meta.ID)
	})
	var out []control.Approval
	for _, rt := range rts {
		for _, p := range rt.approvals.Pending() {
			p.Project = rt.meta.ID
			if rt.meta.ID != f.own {
				p.ID = rt.meta.ID + "/" + p.ID
				p.Summary = "[" + rt.meta.ID + "] " + p.Summary
			}
			out = append(out, p)
		}
	}
	return out
}

func (f fleetApprovals) ResolveBy(id, decision, by string) bool {
	proj, local := f.own, id
	if p, rest, ok := strings.Cut(id, "/"); ok {
		proj, local = p, rest
	}
	rt := f.rs.get(proj)
	return rt != nil && rt.approvals.ResolveBy(local, decision, by)
}

// rosterOf lists the agent ids registered on a project's bus.
func rosterOf(mcpSrv *mcp.Server) func() []string {
	return func() []string {
		metas := mcpSrv.AgentList()
		ids := make([]string, 0, len(metas))
		for _, mm := range metas {
			ids = append(ids, mm.ID)
		}
		return ids
	}
}

// soonAndEvery runs fn once after first (so short-lived cores still do it) and then every interval,
// until ctx is cancelled.
func soonAndEvery(ctx context.Context, first, interval time.Duration, fn func()) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(first):
	}
	fn()
	every(ctx, interval, fn)
}

// every runs fn on each tick of interval until ctx is cancelled.
func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}
