package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"avairy/internal/agent"
	"avairy/internal/journal"
	"avairy/internal/workspace"
)

// HeaderProject names the project a node request is for. Requests without it go to core's primary
// project, so nodes that predate projects keep working unchanged.
const HeaderProject = "X-Avairy-Project"

// Channel is one project's side of the node↔core channel: workspace sync against the project's
// canonical hub, inbox delivery from and event delivery to the project's bus/journal, gated-action
// approvals, and the per-node queues (conflict state, operator directives, consult/reconfigure/
// compact/clear commands) that ride the heartbeat. Enrollment, sessions and liveness are global and
// live on Core; a node reaches a project's Channel by naming it in HeaderProject.
type Channel struct {
	// ID is the project id ("" for a core that predates projects).
	ID   string
	hub  *workspace.Hub
	jrnl journal.Log
	core *Core // set by Core.AddChannel / NewCore; nil for a standalone channel

	// OnEnroll, if set, runs when a node attached to this project enrolls — used to register it on
	// the project's bus (the node id is the agent's bus identity).
	OnEnroll func(nodeID string, caps map[string]string)
	// OnForget, if set, runs when an ephemeral (token-joined) node is dropped after going offline
	// — used to unregister its agent from the bus/roster (a cert node is kept, just marked offline).
	OnForget func(nodeID string)
	// InboxDrainer, if set, returns and clears bus messages buffered for an agent.
	InboxDrainer func(agentID string) []InboxMessage
	// Approvals routes a node agent's gated actions to the operator (DESIGN.md §7). NewChannel
	// installs a default broker; share one across local agents + the TUI by replacing it.
	Approvals *Approvals
	// OnConflict, if set, routes a rejected (divergent) push to the responsible agent for
	// reconciliation (DESIGN.md §9). It carries BOTH sides — the hub's current content and the
	// agent's rejected edit — because the node's SyncDown will overwrite the local file with the
	// hub version before the agent acts, so the message is the agent's only copy of its own edit.
	// Deduped per (agent, path, hub version) so re-pushing a stale edit doesn't re-notify each tick.
	OnConflict func(agentID, path string, hubVersion uint64, hubContent, yourContent []byte)
	// Bundle, if set, returns a git bundle of the canonical repo excluding the commit shas the
	// node already has (incremental; DESIGN.md §9). (nil, nil) means the node is already current.
	// Nodes pull this to build a local read-only mirror. nil field → /repo/bundle 404s.
	Bundle func(ctx context.Context, have []string) ([]byte, error)
	// OnNodeConflict, if set, routes a node's held startup conflicts (item #21) to the operator's
	// choice (resync/resolve) rather than the agent. summary is a human-readable overview of the
	// conflicted paths (with hub versions/ages). Raised once per node until the operator decides.
	OnNodeConflict func(nodeID, summary string, paths []string)

	mu         sync.Mutex
	conflicts  map[string]uint64           // agent\x00path -> last-notified hub version
	directives map[string]string           // nodeID -> pending heartbeat directive (resync/resolve)
	startup    map[string]bool             // nodeID -> startup conflict already raised (dedup until resolved)
	nConflicts map[string][]string         // nodeID -> its currently-conflicted paths (reported on heartbeat, #22)
	unlocks    map[string][]string         // nodeID -> paths resolved via resolve_conflict to unlock (#22)
	consults   map[string][]ConsultCommand // nodeID -> queued open/close consult commands (#24)
	reconfigs  map[string][]ReconfigureCommand
	compacts   map[string]bool                // nodeID -> a pending "compact now" for its agent
	clears     map[string]bool                // nodeID -> a pending "clear session + respawn fresh"
	calls      map[string][]NodeCall          // nodeID -> calls awaiting delivery
	waiters    map[string]chan NodeCallResult // call id -> its caller
	callSeq    uint64
}

// NewChannel returns project id's channel, backed by hub and journaling to jrnl.
func NewChannel(id string, hub *workspace.Hub, jrnl journal.Log) *Channel {
	return &Channel{
		ID:         id,
		hub:        hub,
		jrnl:       jrnl,
		Approvals:  NewApprovals(0),
		conflicts:  make(map[string]uint64),
		directives: make(map[string]string),
		startup:    make(map[string]bool),
		nConflicts: make(map[string][]string),
		unlocks:    make(map[string][]string),
		consults:   make(map[string][]ConsultCommand),
		reconfigs:  make(map[string][]ReconfigureCommand),
		compacts:   make(map[string]bool),
		clears:     make(map[string]bool),
		calls:      make(map[string][]NodeCall),
		waiters:    make(map[string]chan NodeCallResult),
	}
}

// ErrNodeOffline is returned by CallNode when the node isn't enrolled, live and in the project.
var ErrNodeOffline = errors.New("node is offline")

// CallNode asks nodeID to perform call in this project and waits for its result (or ctx). The call
// rides the node's next project heartbeat, so it takes up to one heartbeat interval to start.
func (ch *Channel) CallNode(ctx context.Context, nodeID string, call NodeCall) (NodeCallResult, error) {
	if ch.core == nil || !ch.core.NodeOnline(nodeID) || !slices.Contains(ch.core.nodeProjects(nodeID), ch.ID) {
		return NodeCallResult{}, fmt.Errorf("%w: %s (not live in project %s)", ErrNodeOffline, nodeID, ch.ID)
	}
	ch.mu.Lock()
	ch.callSeq++
	call.ID = fmt.Sprintf("call%d", ch.callSeq)
	wait := make(chan NodeCallResult, 1)
	ch.waiters[call.ID] = wait
	ch.calls[nodeID] = append(ch.calls[nodeID], call)
	ch.mu.Unlock()
	defer func() {
		ch.mu.Lock()
		delete(ch.waiters, call.ID)
		ch.mu.Unlock()
	}()
	select {
	case res := <-wait:
		if res.Error != "" {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-ctx.Done():
		return NodeCallResult{}, ctx.Err()
	}
}

func (ch *Channel) handleCallResult(_ string, w http.ResponseWriter, r *http.Request) {
	var res NodeCallResult
	if !readJSON(w, r, &res) {
		return
	}
	ch.mu.Lock()
	wait := ch.waiters[res.ID]
	ch.mu.Unlock()
	if wait != nil {
		select {
		case wait <- res:
		default:
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// QueueReconfigure queues a model/effort change for a node's agent; delivered on the next heartbeat.
func (ch *Channel) QueueReconfigure(nodeID string, cmd ReconfigureCommand) {
	ch.mu.Lock()
	ch.reconfigs[nodeID] = append(ch.reconfigs[nodeID], cmd)
	ch.mu.Unlock()
}

// QueueCompact asks a node to compact its agent's context; delivered on the next heartbeat.
func (ch *Channel) QueueCompact(nodeID string) {
	ch.mu.Lock()
	ch.compacts[nodeID] = true
	ch.mu.Unlock()
}

// QueueClearSession asks a node to discard its agent's session and respawn fresh; next heartbeat.
func (ch *Channel) QueueClearSession(nodeID string) {
	ch.mu.Lock()
	ch.clears[nodeID] = true
	ch.mu.Unlock()
}

// QueueConsult queues an open/close consult command for a node; it's delivered on the node's next
// heartbeat (#24).
func (ch *Channel) QueueConsult(nodeID string, cmd ConsultCommand) {
	ch.mu.Lock()
	ch.consults[nodeID] = append(ch.consults[nodeID], cmd)
	ch.mu.Unlock()
}

// NodeConflicts returns the paths a node last reported as conflicted (marker-locked or startup-held).
// Backs the agent's list_conflicts MCP tool (#22) — agent id == node id.
func (ch *Channel) NodeConflicts(nodeID string) []string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return append([]string(nil), ch.nConflicts[nodeID]...)
}

// ResolveNodeConflict records that agent resolved path via resolve_conflict (the merged content is
// already on the hub). It queues an unlock so the node drops its lock on the next heartbeat and
// SyncDown lands the canonical content — closing the gap where the tool left the node's markers
// stale (#22). No-op for a non-node caller (local/seed agents don't poll heartbeats).
func (ch *Channel) ResolveNodeConflict(nodeID, path string) {
	if ch.core == nil || !ch.core.isNode(nodeID) {
		return
	}
	ch.mu.Lock()
	ch.unlocks[nodeID] = append(ch.unlocks[nodeID], path)
	ch.mu.Unlock()
}

// SetNodeDirective queues the operator's verdict on a node's held startup conflict; the node picks
// it up on its next heartbeat. Clears the dedup flag so a later restart can raise again (#21).
func (ch *Channel) SetNodeDirective(nodeID, decision string) {
	ch.mu.Lock()
	ch.directives[nodeID] = decision
	delete(ch.startup, nodeID)
	ch.mu.Unlock()
}

// forgetNode drops a forgotten node's per-project state and unregisters its agent.
func (ch *Channel) forgetNode(nodeID string) {
	ch.mu.Lock()
	delete(ch.nConflicts, nodeID)
	delete(ch.directives, nodeID)
	delete(ch.startup, nodeID)
	ch.mu.Unlock()
	if ch.OnForget != nil {
		ch.OnForget(nodeID)
	}
}

// handleManifest returns the hub's canonical fingerprint (checksum + version + age per path) so a
// node can reconcile its tree against it and pull only the delta (item #21).
func (ch *Channel) handleManifest(_ string, w http.ResponseWriter, _ *http.Request) {
	entries := ch.hub.Manifest()
	out := make([]ManifestEntry, 0, len(entries))
	for _, e := range entries {
		mod := ""
		if !e.Modified.IsZero() {
			mod = e.Modified.Format(time.RFC3339)
		}
		out = append(out, ManifestEntry{Path: e.Path, Checksum: e.Checksum, Version: e.Version, Modified: mod})
	}
	writeJSON(w, ManifestResponse{Files: out})
}

// handleBundle streams an (incremental) git bundle of the canonical repo to an enrolled node as
// raw bytes. The request body lists the shas the node already has; 204 means nothing new.
func (ch *Channel) handleBundle(_ string, w http.ResponseWriter, r *http.Request) {
	var req BundleRequest
	if !readJSON(w, r, &req) {
		return
	}
	if ch.Bundle == nil {
		http.Error(w, "no canonical repo on core", http.StatusNotFound)
		return
	}
	b, err := ch.Bundle(r.Context(), req.Have)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(b) == 0 {
		w.WriteHeader(http.StatusNoContent) // node already current
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(b)
}

// handleApprove blocks until the operator rules on a node agent's gated action (or it times
// out / the node disconnects → deny). The request surfaces in the operator TUI via the broker.
func (ch *Channel) handleApprove(nodeID string, w http.ResponseWriter, r *http.Request) {
	var req ApprovalRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.AgentID == "" {
		req.AgentID = nodeID
	}
	decision := ch.Approvals.Ask(r.Context(), Approval{
		AgentID: req.AgentID, Kind: req.Kind, Summary: req.Summary, Reason: req.Reason, Diff: req.Diff,
	})
	writeJSON(w, ApprovalResponse{Decision: decision})
}

func (ch *Channel) handleInbox(_ string, w http.ResponseWriter, r *http.Request) {
	var req InboxPullRequest
	if !readJSON(w, r, &req) {
		return
	}
	var msgs []InboxMessage
	if ch.InboxDrainer != nil {
		msgs = ch.InboxDrainer(req.AgentID)
	}
	writeJSON(w, InboxPullResponse{Messages: msgs})
}

func (ch *Channel) handleEvents(_ string, w http.ResponseWriter, r *http.Request) {
	var req EventsRequest
	if !readJSON(w, r, &req) {
		return
	}
	for _, e := range req.Events {
		// Idle teardown (#28): the node reports a sleeping/awake agent lifecycle over the same
		// events channel; translate those into the system events the operator consoles render
		// (they aren't real agent stream events).
		if e.Type == EventAgentSleeping || e.Type == EventAgentAwake {
			event := "agent_sleeping"
			if e.Type == EventAgentAwake {
				event = "agent_awake"
			}
			ch.jrnl.Append(journal.KindSystem, e.AgentID, map[string]any{"event": event})
			continue
		}
		if e.Type == EventAgentQueued {
			ch.jrnl.Append(journal.KindSystem, e.AgentID, map[string]any{"event": "agent_queued", "detail": e.Text})
			continue
		}
		if e.Type == EventReconfigured {
			ch.jrnl.Append(journal.KindSystem, e.AgentID, map[string]any{"event": "reconfigured", "detail": e.Text})
			continue
		}
		if e.Type == EventInterrupted {
			ch.jrnl.Append(journal.KindSystem, e.AgentID, map[string]any{"event": "agent_interrupted"})
			continue
		}
		ev := agent.Event{Type: agent.EventType(e.Type), Text: e.Text}
		if e.Tool != "" || e.ToolResult != "" {
			ev.Tool = &agent.ToolCall{Name: e.Tool, Input: e.ToolInput, Result: e.ToolResult}
		}
		if e.CostUSD != 0 {
			ev.Usage = &agent.Usage{CostUSD: e.CostUSD}
		}
		ch.jrnl.Append(journal.KindAgentEvent, e.AgentID, ev)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (ch *Channel) handleHeartbeat(nodeID string, w http.ResponseWriter, r *http.Request) {
	var req HeartbeatRequest
	_ = json.NewDecoder(r.Body).Decode(&req) // body optional; missing → no conflict update
	ch.mu.Lock()
	if req.Conflicts != nil {
		ch.nConflicts[nodeID] = req.Conflicts
	}
	dir := ch.directives[nodeID]
	delete(ch.directives, nodeID) // deliver once
	unlock := ch.unlocks[nodeID]
	delete(ch.unlocks, nodeID)
	consults := ch.consults[nodeID]
	delete(ch.consults, nodeID)
	reconfigs := ch.reconfigs[nodeID]
	delete(ch.reconfigs, nodeID)
	compact := ch.compacts[nodeID]
	delete(ch.compacts, nodeID)
	clear := ch.clears[nodeID]
	delete(ch.clears, nodeID)
	calls := ch.calls[nodeID]
	delete(ch.calls, nodeID)
	ch.mu.Unlock()
	projects := []string{}
	if ch.core != nil {
		projects = ch.core.nodeProjects(nodeID)
	}
	writeJSON(w, HeartbeatResponse{Calls: calls, Projects: projects, Directive: dir, Unlock: unlock, Consults: consults, Reconfigures: reconfigs, Compact: compact, ClearSession: clear})
}

func (ch *Channel) handlePush(nodeID string, w http.ResponseWriter, r *http.Request) {
	var req PushRequest
	if !readJSON(w, r, &req) {
		return
	}
	results := make([]SyncResult, 0, len(req.Changes))
	var startup []string // conflicted paths on a first sync → operator's choice, not the agent
	for _, c := range req.Changes {
		res := ch.hub.Push(nodeID, workspace.Change{
			Path:    c.Path,
			Content: c.Content,
			Mode:    fs.FileMode(c.Mode),
			Deleted: c.Deleted,
			Base:    c.Base,
		})
		sr := SyncResult{Path: c.Path, Applied: res.Applied, Version: res.Version}
		if res.Conflict != nil {
			sr.Conflict = true
			sr.HubVersion = res.Conflict.Hub.Version
			sr.HubContent = res.Conflict.Hub.Content
			ch.jrnl.Append(journal.KindSystem, nodeID, map[string]any{"event": "sync_conflict", "path": c.Path})
			if req.FirstSync {
				// Startup conflict: the node holds it; the operator chooses resync vs resolve (#21).
				startup = append(startup, c.Path)
			} else if ch.OnConflict != nil && ch.newConflict(nodeID, c.Path, res.Conflict.Hub.Version) {
				// Mid-run: route to the agent for reconciliation — once per hub version, not every tick.
				ch.OnConflict(nodeID, c.Path, res.Conflict.Hub.Version, res.Conflict.Hub.Content, res.Conflict.Incoming.Content)
			}
		}
		results = append(results, sr)
	}
	ch.raiseStartupConflict(nodeID, startup)
	writeJSON(w, PushResponse{Results: results})
}

// raiseStartupConflict routes a node's first-sync conflicts to the operator's choice (#21), once
// per node until the operator decides. The summary lists the conflicted paths with their hub
// version + age, for the operator's inline overview.
func (ch *Channel) raiseStartupConflict(nodeID string, paths []string) {
	if len(paths) == 0 || ch.OnNodeConflict == nil {
		return
	}
	ch.mu.Lock()
	already := ch.startup[nodeID]
	ch.startup[nodeID] = true
	ch.mu.Unlock()
	if already {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d file(s) diverged from canonical while %q was offline:\n", len(paths), nodeID)
	for _, p := range paths {
		if f, ok := ch.hub.Get(p); ok {
			age := "unknown age"
			if !f.Modified.IsZero() {
				age = time.Since(f.Modified).Round(time.Second).String() + " ago"
			}
			fmt.Fprintf(&b, "  %s — hub v%d, changed %s\n", p, f.Version, age)
		} else {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	ch.OnNodeConflict(nodeID, strings.TrimRight(b.String(), "\n"), paths)
}

func (ch *Channel) handlePull(_ string, w http.ResponseWriter, r *http.Request) {
	var req PullRequest
	if !readJSON(w, r, &req) {
		return
	}
	files := ch.hub.Pull(req.Base)
	out := make([]PullFile, 0, len(files))
	for _, f := range files {
		out = append(out, PullFile{
			Path:    f.Path,
			Content: f.Content,
			Mode:    uint32(f.Mode),
			Version: f.Version,
			Deleted: f.Deleted,
		})
	}
	writeJSON(w, PullResponse{Files: out})
}

// newConflict reports whether (agent, path) hasn't already been notified at this hub version,
// recording it so repeated pushes of the same stale edit don't re-notify until the hub moves.
func (ch *Channel) newConflict(agentID, path string, hubVersion uint64) bool {
	key := agentID + "\x00" + path
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.conflicts[key] == hubVersion {
		return false
	}
	ch.conflicts[key] = hubVersion
	return true
}
