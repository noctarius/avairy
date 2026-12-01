package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"avairy/internal/journal"
	"avairy/internal/workspace"
)

// NodeInfo is the core's record of an enrolled node (its ID is also the agent's bus identity).
type NodeInfo struct {
	ID        string
	OS        string
	Caps      map[string]string
	LastSeen  time.Time
	Live      bool // false once heartbeats lapse past LivenessTimeout (see RunLiveness)
	Ephemeral bool // joined by a temporary token (not a cert): forgotten on disconnect, not kept
	// Projects are the ids of the project channels the node's agent works in (one session each).
	Projects []string
	// MultiProject is true when the node joined naming its projects, so it can run a session per
	// project and be attached to more; a node that named none syncs a single dir for the primary.
	MultiProject bool
	// AllowProjects limits which projects the node may be attached to (empty → any).
	AllowProjects []string
}

// Core is the server side of the node↔core channel. It owns what's global to a node — enrollment,
// sessions, the node registry and liveness — and dispatches everything project-scoped (sync, inbox,
// events, approvals, heartbeat queues) to the project's Channel, chosen by HeaderProject.
//
// Core embeds its primary project's Channel: requests that name no project go there, and its hooks
// and queue methods (OnConflict, QueueConsult, …) are reachable on Core directly — so a core with a
// single project is wired exactly as before projects existed.
type Core struct {
	*Channel

	// LivenessTimeout is how long a node may go without contact before it's marked offline.
	// Must exceed the node's heartbeat interval (default 2s); NewCore defaults it to 15s.
	LivenessTimeout time.Duration
	// RequireClientCert disables token enrollment: a node must present a verified mTLS client cert
	// (its node id in the SAN). Set with -mtls-only — once every node authenticates by certificate,
	// the shared enrollment token is just a weaker credential to leak, so lock it off.
	RequireClientCert bool
	// Journal, if set, is core's project-independent journal: node enrollment, liveness and
	// attach/detach are recorded there too (each project's journal gets its own copy).
	Journal journal.Log

	mu       sync.Mutex
	pending  string            // current operator-facing token (hand to the next node)
	bound    map[string]string // enrollment token -> node id it's bound to (reusable for rejoin)
	sessions map[string]string // sessionToken -> nodeID
	nodes    map[string]*NodeInfo
	channels map[string]*Channel // project id -> channel (the primary is also reachable by "")
}

// NewCore returns a Core whose primary project channel is backed by hub, journaling to jrnl.
func NewCore(hub *workspace.Hub, jrnl journal.Log) *Core {
	return NewCoreFor(NewChannel("", hub, jrnl))
}

// NewCoreFor returns a Core whose primary project is served by primary.
func NewCoreFor(primary *Channel) *Core {
	c := &Core{
		Channel:         primary,
		LivenessTimeout: 15 * time.Second,
		bound:           make(map[string]string),
		sessions:        make(map[string]string),
		nodes:           make(map[string]*NodeInfo),
		channels:        make(map[string]*Channel),
	}
	primary.core = c
	if primary.ID != "" {
		c.channels[primary.ID] = primary
	}
	return c
}

// SetPrimaryID names the primary project, so nodes can address it explicitly too.
func (c *Core) SetPrimaryID(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Channel.ID != "" {
		delete(c.channels, c.Channel.ID)
	}
	c.Channel.ID = id
	if id != "" {
		c.channels[id] = c.Channel
	}
}

// AddChannel registers another project's channel. Nodes enrolling with that project id attach to it.
func (c *Core) AddChannel(ch *Channel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch.core = c
	c.channels[ch.ID] = ch
}

// RemoveChannel unregisters project id's channel (not the primary) and detaches every node from it;
// the nodes stop their sessions for it on their next heartbeat.
func (c *Core) RemoveChannel(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" || id == c.Channel.ID {
		return
	}
	delete(c.channels, id)
	for _, n := range c.nodes {
		n.Projects = slices.DeleteFunc(n.Projects, func(p string) bool {
			return p == id
		})
	}
}

// Attach adds project id to a node's projects: its agent is registered on the project's bus and the
// node starts a session for it on its next heartbeat. Only nodes that joined naming their projects
// (--project) can be attached, and only to projects they allow.
func (c *Core) Attach(nodeID, id string) error {
	c.mu.Lock()
	n := c.nodes[nodeID]
	ch := c.channelLocked(id)
	switch {
	case n == nil:
		c.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	case ch == nil:
		c.mu.Unlock()
		return fmt.Errorf("unknown or stopped project %q", id)
	case !n.MultiProject:
		c.mu.Unlock()
		return fmt.Errorf("node %q joined without --project, so it syncs a single dir for the primary project; restart it with --project to work in several", nodeID)
	case !allowed(n.AllowProjects, ch.ID):
		c.mu.Unlock()
		return fmt.Errorf("node %q doesn't allow project %q (its --allow-project list: %s)", nodeID, ch.ID, strings.Join(n.AllowProjects, ", "))
	case slices.Contains(n.Projects, ch.ID):
		c.mu.Unlock()
		return nil
	}
	n.Projects = append(n.Projects, ch.ID)
	caps := n.Caps
	c.mu.Unlock()
	if ch.OnEnroll != nil {
		ch.OnEnroll(nodeID, caps)
	}
	ch.jrnl.Append(journal.KindSystem, nodeID, map[string]any{"event": "node_attached", "project": ch.ID})
	c.journalCore(nodeID, map[string]any{"event": "node_attached", "project": ch.ID})
	return nil
}

// Detach removes project id from a node's projects: its agent leaves the project's bus and the node
// stops that session on its next heartbeat (its synced dir is kept).
func (c *Core) Detach(nodeID, id string) error {
	c.mu.Lock()
	n := c.nodes[nodeID]
	ch := c.channelLocked(id)
	switch {
	case n == nil:
		c.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	case ch == nil || !slices.Contains(n.Projects, ch.ID):
		c.mu.Unlock()
		return fmt.Errorf("node %q isn't attached to project %q", nodeID, id)
	case !n.MultiProject:
		c.mu.Unlock()
		return fmt.Errorf("node %q joined without --project; it can't be detached from its only project", nodeID)
	}
	n.Projects = slices.DeleteFunc(n.Projects, func(p string) bool {
		return p == ch.ID
	})
	c.mu.Unlock()
	ch.forgetNode(nodeID)
	ch.jrnl.Append(journal.KindSystem, nodeID, map[string]any{"event": "node_detached", "project": ch.ID})
	c.journalCore(nodeID, map[string]any{"event": "node_detached", "project": ch.ID})
	return nil
}

// journalCore records a node event in core's project-independent journal, if any.
func (c *Core) journalCore(actor string, data map[string]any) {
	if c.Journal != nil {
		c.Journal.Append(journal.KindSystem, actor, data)
	}
}

// nodeProjects returns the projects a node is attached to (never nil).
func (c *Core) nodeProjects(nodeID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.nodes[nodeID]; n != nil {
		return append([]string{}, n.Projects...)
	}
	return []string{}
}

// allowed reports whether project id passes an allowlist (empty → anything; "*" → anything).
func allowed(list []string, id string) bool {
	return len(list) == 0 || slices.Contains(list, "*") || slices.Contains(list, id)
}

// ChannelFor returns project id's channel ("" → the primary), or nil if unknown.
func (c *Core) ChannelFor(id string) *Channel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channelLocked(id)
}

func (c *Core) channelLocked(id string) *Channel {
	if id == "" || id == c.Channel.ID {
		return c.Channel
	}
	return c.channels[id]
}

// NodeOnline reports whether nodeID is enrolled and live (heartbeating).
func (c *Core) NodeOnline(nodeID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.nodes[nodeID]
	return n != nil && n.Live
}

func (c *Core) isNode(nodeID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.nodes[nodeID]
	return ok
}

// CurrentToken returns the operator-facing enrollment token for the next node (minting one if
// needed). It stays stable until a new node consumes it (then it auto-regenerates).
func (c *Core) CurrentToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == "" {
		c.pending = randToken()
	}
	return c.pending
}

// NewPendingToken rotates the operator-facing token (manual rotation; invalidates the old
// unused one). Already-bound node tokens are unaffected.
func (c *Core) NewPendingToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = randToken()
	return c.pending
}

// Nodes returns a snapshot of enrolled nodes (for the TUI fleet/health view).
func (c *Core) Nodes() []NodeInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]NodeInfo, 0, len(c.nodes))
	for _, n := range c.nodes {
		cp := *n
		cp.Projects = slices.Clone(n.Projects)
		out = append(out, cp)
	}
	return out
}

// Handler mounts the control API.
func (c *Core) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(PathEnroll, c.handleEnroll)
	mux.Handle(PathHeartbeat, c.auth((*Channel).handleHeartbeat))
	mux.Handle(PathPush, c.auth((*Channel).handlePush))
	mux.Handle(PathPull, c.auth((*Channel).handlePull))
	mux.Handle(PathInbox, c.auth((*Channel).handleInbox))
	mux.Handle(PathEvents, c.auth((*Channel).handleEvents))
	mux.Handle(PathApprove, c.auth((*Channel).handleApprove))
	mux.Handle(PathBundle, c.auth((*Channel).handleBundle))
	mux.Handle(PathManifest, c.auth((*Channel).handleManifest))
	mux.HandleFunc(PathNodeHeartbeat, c.handleNodeHeartbeat)
	mux.Handle(PathCallResult, c.auth((*Channel).handleCallResult))
	return mux
}

func (c *Core) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req EnrollRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.NodeID == "" {
		http.Error(w, "invalid enrollment: missing node id", http.StatusUnauthorized)
		return
	}
	// mTLS path: a verified client cert authenticates the node by its SAN, no token needed.
	certID := verifiedNodeID(r)
	if c.RequireClientCert && certID == "" {
		http.Error(w, "invalid enrollment: client certificate required (token enrollment is disabled)", http.StatusUnauthorized)
		return
	}
	if certID == "" && req.Token == "" {
		http.Error(w, "invalid enrollment: token or client certificate required", http.StatusUnauthorized)
		return
	}
	if certID != "" && certID != req.NodeID {
		http.Error(w, "client certificate identity does not match node id", http.StatusUnauthorized)
		return
	}

	c.mu.Lock()
	// Resolve the projects the node's agent joins; none named → the primary project.
	projects := req.Projects
	if len(projects) == 0 {
		projects = []string{c.Channel.ID}
	}
	var chans []*Channel
	for _, p := range projects {
		ch := c.channelLocked(p)
		if ch == nil {
			c.mu.Unlock()
			http.Error(w, fmt.Sprintf("invalid enrollment: unknown project %q", p), http.StatusBadRequest)
			return
		}
		if !slices.Contains(chans, ch) {
			chans = append(chans, ch)
		}
	}
	ids := make([]string, 0, len(chans))
	for _, ch := range chans {
		ids = append(ids, ch.ID)
	}

	accepted, rejoin := false, false
	switch {
	case certID != "":
		// Authenticated by client cert: accept; rejoin if we've seen this node before.
		_, known := c.nodes[req.NodeID]
		accepted, rejoin = true, known
	case req.Token == c.pending:
		// First use: bind the token to this node and regenerate the operator-facing token.
		c.bound[req.Token] = req.NodeID
		c.pending = randToken()
		accepted = true
	case c.bound[req.Token] == req.NodeID:
		// The same node re-enrolling with its bound token — a rejoin (restart/crash recovery).
		accepted, rejoin = true, true
	}
	session := randToken()
	if accepted {
		c.sessions[session] = req.NodeID
		if prev := c.nodes[req.NodeID]; prev != nil && rejoin && prev.MultiProject && len(req.Projects) > 0 {
			// A rejoining node keeps what the operator attached it to (if it may still work there).
			for _, p := range prev.Projects {
				if ch := c.channelLocked(p); ch != nil && !slices.Contains(ids, p) && allowed(req.AllowProjects, p) {
					ids = append(ids, p)
					chans = append(chans, ch)
				}
			}
		}
		c.nodes[req.NodeID] = &NodeInfo{ID: req.NodeID, OS: req.OS, Caps: req.Caps, LastSeen: time.Now(), Live: true, Ephemeral: certID == "", Projects: ids, MultiProject: len(req.Projects) > 0, AllowProjects: req.AllowProjects}
	}
	c.mu.Unlock()
	if !accepted {
		http.Error(w, "invalid enrollment token (unknown, or bound to another node)", http.StatusUnauthorized)
		return
	}

	event := "node_enrolled"
	if rejoin {
		event = "node_rejoined"
	}
	c.journalCore(req.NodeID, map[string]any{"event": event, "os": req.OS, "caps": req.Caps, "projects": ids})
	for _, ch := range chans {
		// Register the agent on the project's bus BEFORE journaling the enrollment: the journal
		// record wakes the operator's roster refresh, so if it ran first the refresh could read an
		// empty roster (and not re-run until the agent later emits an event) — leaving an enrolled
		// node invisible in the fleet.
		if ch.OnEnroll != nil {
			ch.OnEnroll(req.NodeID, req.Caps)
		}
		ch.jrnl.Append(journal.KindSystem, req.NodeID, map[string]any{"event": event, "os": req.OS, "caps": req.Caps})
	}
	writeJSON(w, EnrollResponse{SessionToken: session})
}

// verifiedNodeID returns the node id from a verified client cert (mTLS), or "" if none was
// presented. VerifiedChains is non-empty only when the TLS layer verified the cert against the
// configured ClientCAs, so trusting it here is safe.
func verifiedNodeID(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return ""
	}
	return nodeIDFromCert(r.TLS.VerifiedChains[0][0])
}

// auth authenticates the node by its session token, marks it seen, and runs h on the channel of the
// project the request names (HeaderProject; none → primary). A node may only use projects it
// enrolled into.
func (c *Core) auth(h func(ch *Channel, nodeID string, w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		c.mu.Lock()
		nodeID, ok := c.sessions[tok]
		var ch *Channel
		attached := false
		if ok {
			ch = c.channelLocked(r.Header.Get(HeaderProject))
			if n := c.nodes[nodeID]; n != nil {
				n.LastSeen = time.Now()
				attached = ch != nil && (slices.Contains(n.Projects, ch.ID) || (len(n.Projects) == 0 && ch == c.Channel))
			}
		}
		c.mu.Unlock()
		switch {
		case !ok:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case ch == nil:
			http.Error(w, "unknown project "+r.Header.Get(HeaderProject), http.StatusNotFound)
		case !attached:
			http.Error(w, "node "+nodeID+" is not attached to project "+ch.ID, http.StatusForbidden)
		default:
			h(ch, nodeID, w, r)
		}
	})
}

// handleNodeHeartbeat marks the node seen and returns its current projects (HeartbeatResponse with
// only Projects set).
func (c *Core) handleNodeHeartbeat(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	nodeID, ok := c.sessions[bearer(r)]
	if n := c.nodes[nodeID]; ok && n != nil {
		n.LastSeen = time.Now()
	}
	c.mu.Unlock()
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, HeartbeatResponse{Projects: c.nodeProjects(nodeID)})
}

// RunLiveness marks nodes offline when their heartbeats lapse (and online again when they
// return), journaling each transition so the operator TUI reflects it. Blocks until ctx is
// cancelled. Node id == agent id, so an offline node shows its agent as offline in the fleet.
func (c *Core) RunLiveness(ctx context.Context) {
	tick := c.LivenessTimeout / 3
	if tick < time.Second {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sweepLiveness()
		}
	}
}

// sweepLiveness flips each node's Live flag based on LastSeen and journals the transitions into
// each of the node's projects (outside the lock so journal subscribers can't deadlock on c.mu).
func (c *Core) sweepLiveness() {
	now := time.Now()
	type change struct {
		id, event string
		chans     []*Channel
		forget    bool
	}
	var changes []change
	c.mu.Lock()
	for id, n := range c.nodes {
		live := now.Sub(n.LastSeen) < c.LivenessTimeout
		if live == n.Live {
			continue
		}
		chans := []*Channel{c.Channel} // a node without recorded projects belongs to the primary
		if len(n.Projects) > 0 {
			chans = chans[:0]
			for _, p := range n.Projects {
				if ch := c.channelLocked(p); ch != nil {
					chans = append(chans, ch)
				}
			}
		}
		if !live && n.Ephemeral {
			// A token-joined node is ephemeral: on disconnect, forget it (free its slot, roster,
			// and pending state) rather than holding it as offline. A cert node is kept.
			delete(c.nodes, id)
			changes = append(changes, change{id, "node_forgotten", chans, true})
			continue
		}
		n.Live = live
		event := "node_offline"
		if live {
			event = "node_online"
		}
		changes = append(changes, change{id, event, chans, false})
	}
	c.mu.Unlock()
	for _, ch := range changes {
		c.journalCore(ch.id, map[string]any{"event": ch.event})
		for _, pc := range ch.chans {
			if ch.forget {
				pc.forgetNode(ch.id) // unregister the agent from the project's bus/roster
			}
			pc.jrnl.Append(journal.KindSystem, ch.id, map[string]any{"event": ch.event})
		}
	}
}

func randToken() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
