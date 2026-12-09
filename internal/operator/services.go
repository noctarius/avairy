package operator

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"avairy/internal/agent"
	"avairy/internal/board"
	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/index"
	"avairy/internal/journal"
	"avairy/internal/project"
	"avairy/internal/tui"
)

// Services is core's live operator surface: the event journal plus the brokers/bus an operator
// drives. One value yields both the in-process TUI deps (Deps) and the remote HTTP API (NewServer),
// so the action logic — injection, approvals, conflict delegation, commits — lives in one place.
type Services struct {
	Journal journal.Log
	// Access is core's operator-cert registry (invites, revocation, roles); shared by every project.
	// nil → any CA-signed operator cert has full access and there are no invite routes.
	Access *Access
	// Principal is who these services act for: the server sets it per request (actions are
	// attributed to them, views filtered); zero → the owner (the in-process TUI).
	Principal Principal
	// JournalIndex is the queryable SQLite projection for history search / cold-archive lookup. nil
	// when the index failed to open (search disabled; the journal itself is unaffected).
	JournalIndex *index.Index
	Roster       func() []string
	Tasks        func() []board.Task
	Notes        func() []board.Note // blackboard read view (#27); nil → empty
	Approvals    ApprovalBroker
	Conflicts    *control.Conflicts
	Bus          *bus.Bus
	Commit       func(message, by string) (string, error) // nil when core has no git repo
	Control      func() *ControlState                     // nil when not serving the control API
	NewToken     func() string                            // rotate the enrollment token; nil when no control API
	// NodeDirective delivers the operator's verdict on a node's held startup conflict (#21) back to
	// that node (resync/resolve). nil when there's no control API.
	NodeDirective func(nodeID, decision string)
	// Consult / CloseConsult spawn and tear down operator-requested ephemeral consult agents (#24):
	// Consult returns the new agent's bus id; CloseConsult reports whether one was torn down. nil
	// disables the feature.
	Consult      func(target, family, by string) (string, error)
	CloseConsult func(id, by string) bool
	// ReconfigureAgent changes a running agent's model/effort (applied live where the family supports
	// it, else on the next idle boundary). nil disables the feature.
	ReconfigureAgent func(agentID, model, effort string)
	// AgentConfigs returns each agent's reconfigure options (modes, model list, current values) for
	// the operator dialog. nil → none.
	AgentConfigs func() []tui.AgentConfig
	// CompactAgent asks a running agent to compact its context now (claude /compact, codex
	// thread/compact/start; ACP families no-op). nil disables the feature.
	CompactAgent func(agentID string)
	// ClearSessionAgent discards a running agent's session and respawns it with a fresh context.
	// nil disables the feature.
	ClearSessionAgent func(agentID string)
	// Projects is the project registry behind the lifecycle API (create/edit/archive/delete). nil
	// disables project management.
	Projects ProjectStore
	// Project is the project these services operate ("" for a core without projects).
	Project string
	// AgentProjects maps each node agent to the projects it works in. nil → none known.
	AgentProjects func() map[string][]string
	// CoreJournal, if set, is core's project-independent journal: project lifecycle changes are
	// recorded there (the audit trail) as well as in this console's project journal.
	CoreJournal journal.Log
	// ProjectOpen reports whether project id is core's primary project (the one the attached
	// console shows and local agents work in); it can't be archived or deleted while core runs.
	// Other projects are stopped by archiving. nil → none is.
	ProjectOpen func(id string) bool
	// ProjectChanged, if set, runs after a lifecycle change succeeds (event is the journaled
	// project_* name) — core uses it to start a created/unarchived project and stop an
	// archived/deleted one.
	ProjectChanged func(event string, m project.Meta)
	// AttachAgent / DetachAgent add or remove a project for a node's agent (it then starts/stops a
	// session for it). nil when nodes can't connect (no control API).
	AttachAgent func(agentID, projectID string) error
	DetachAgent func(agentID, projectID string) error
	// Nodes lists the nodes core knows (nil when nodes can't connect).
	Nodes func() []NodeItem
	// History / ClearProjectHistory read and clear a project's journal history (nil → unsupported).
	History             func(id string) (journal.Stats, error)
	ClearProjectHistory func(id, keep, by string) (ClearResult, error)
}

// NodeList is Nodes with each node's projects narrowed to those the principal can see.
func (s *Services) NodeList() []NodeItem {
	if s.Nodes == nil {
		return []NodeItem{}
	}
	out := []NodeItem{}
	for _, n := range s.Nodes() {
		var vis []string
		for _, p := range n.Projects {
			if s.can(PermView, p) {
				vis = append(vis, p)
			}
		}
		n.Projects = vis
		out = append(out, n)
	}
	return out
}

// ApprovalBroker is what the operator surface needs from the gating approvals broker: the pending
// requests and a way to rule on one. *control.Approvals implements it; core gives each console a
// fleet-wide view over every running project's broker.
type ApprovalBroker interface {
	Pending() []control.Approval
	ResolveBy(id, decision, by string) bool
}

// who is the principal these services act for.
func (s *Services) who() Principal {
	if s.Principal.Name == "" {
		return ownerPrincipal
	}
	return s.Principal
}

// can reports whether the principal may do perm in project ("" → this services' project).
func (s *Services) can(perm Perm, project string) bool {
	if project == "" {
		project = s.Project
	}
	return s.Access.Can(s.who(), perm, project)
}

// human publishes a message from the operator, attributed to the principal.
func (s *Services) human(m bus.Message) bus.Message {
	m.From, m.By = bus.SenderHuman, s.who().Name
	return s.Bus.Send(m)
}

// visible reports whether a journal record may be shown to the principal: records about another
// project (approvals are journaled into every project) need view there.
func (s *Services) visible(rec journal.Record) bool {
	m, ok := rec.Data.(map[string]any)
	if !ok {
		return true
	}
	proj, _ := m["project"].(string)
	return proj == "" || proj == s.Project || s.can(PermView, proj)
}

// ApprovalProject is the project an approval id belongs to (fleet ids are "<project>/<id>").
func (s *Services) ApprovalProject(id string) string {
	if p, _, ok := strings.Cut(id, "/"); ok {
		return p
	}
	return s.Project
}

// Inject publishes a human message: target "" broadcasts, else it's an agent id. A leading "@<id> "
// in the body addresses that agent and overrides target — so typing "@macos …" reaches macos even
// when the recipient selector is on broadcast (the web composer relies on this; the TUI also sends
// a clean target, for which the parse is a no-op).
func (s *Services) Inject(target, body string) {
	if mention, rest := splitAddressedMention(body); mention != "" && rest != "" {
		target, body = mention, rest
	}
	s.human(bus.Message{To: addrOf(target), Body: body, Delivery: agent.DeliverySteer})
}

// splitAddressedMention extracts a leading "@<id> " address from a message, but ONLY when there's a
// real body after it: a bare "@id" returns ("", s) so it isn't swallowed as an empty injection.
// (The TUI's own splitMention differs — it returns the id even for a bare "@id" — because there it
// drives the recipient selector, not a publish.)
func splitAddressedMention(s string) (mention, rest string) {
	if !strings.HasPrefix(s, "@") {
		return "", s
	}
	body := s[1:]
	if i := strings.IndexByte(body, ' '); i >= 0 {
		return body[:i], strings.TrimLeft(body[i:], " ")
	}
	return "", s
}

// Interrupt stops whatever agents are running (broadcast interrupt).
func (s *Services) Interrupt() {
	s.human(bus.Message{To: bus.Broadcast(), Body: "⎋ stop", Delivery: agent.DeliveryInterrupt, Interrupt: true})
}

// Reaction kinds an operator attaches to an agent message (the quick-feedback control).
const (
	ReactUp     = "up"     // 👍 positive — delivered as context, no interrupt
	ReactDown   = "down"   // 👎 negative — delivered as context, no interrupt
	ReactReject = "reject" // ❌ hard stop + reconsider — interrupt the agent and steer it to rethink
)

// ReactWindow is how many of an agent's most recent text messages stay reactable. Older messages
// keep any badge they already have but can no longer be reacted to — reacting to something an agent
// has long moved past would just deliver stale feedback. The consoles mirror this for the buttons.
const ReactWindow = 5

// React records the operator's 👍/👎/❌ on the agent message at journal seq and acts on it: 👍/👎
// reach the agent as context-only feedback (seen on its next turn, never interrupting); ❌
// interrupts the agent now and steers it to reconsider that step. The reaction is journaled so both
// consoles can render the badge and it survives a reload. Only the agent's last ReactWindow text
// messages are reactable; anything older is ignored.
func (s *Services) React(seq uint64, kind string) {
	agentID, snippet, ok := s.reactable(seq)
	if !ok {
		return // unknown seq, not an agent message, or too old to react to
	}
	s.Journal.Append(journal.KindSystem, "human", map[string]any{
		"event": "reaction", "seq": seq, "kind": kind, "agent": agentID, "by": s.who().Name,
	})
	to := bus.Agent(agentID)
	switch kind {
	case ReactUp:
		s.human(bus.Message{To: to, Body: "👍 the operator approved this step: \"" + snippet + "\"", Delivery: agent.DeliverySteer, NoWake: true})
	case ReactDown:
		s.human(bus.Message{To: to, Body: "👎 the operator flagged this step as off-track: \"" + snippet + "\" — reconsider it on your next step (no need to stop now).", Delivery: agent.DeliverySteer, NoWake: true})
	case ReactReject:
		s.human(bus.Message{To: to, Body: "⎋ stop", Delivery: agent.DeliveryInterrupt, Interrupt: true})
		s.human(bus.Message{To: to, Body: "✗ the operator REJECTED this step: \"" + snippet + "\". Stop this approach now and reconsider before continuing.", Delivery: agent.DeliverySteer})
	}
}

// reactable reports the agent and a short quote for the message at seq, and whether it's currently
// reactable — i.e. among that agent's last ReactWindow text messages (tool actions don't count).
// This both finds the target and enforces the recency limit, so a stale client can't react to an
// old message and deliver confusing late feedback.
func (s *Services) reactable(seq uint64) (agentID, snippet string, ok bool) {
	type entry struct {
		seq  uint64
		text string
	}
	byAgent := map[string][]entry{}
	for _, r := range s.Journal.Records() {
		var who, text string
		switch r.Kind {
		case journal.KindAgentEvent:
			if ev, k := r.Data.(agent.Event); k && ev.Type == agent.EventText {
				who, text = r.Actor, ev.Text
			}
		case journal.KindMessage:
			// an agent's own utterance (send_message) — not the human, facilitator, or a
			// control/reaction-delivery message.
			if m, k := r.Data.(bus.Message); k && m.From != "human" && m.From != "facilitator" && !m.Interrupt && !m.NoWake {
				who, text = m.From, m.Body
			}
		}
		if who != "" {
			byAgent[who] = append(byAgent[who], entry{r.Seq, text})
		}
	}
	for who, es := range byAgent {
		start := len(es) - ReactWindow
		if start < 0 {
			start = 0
		}
		for _, e := range es[start:] {
			if e.seq == seq {
				return who, snip(e.text), true
			}
		}
	}
	return "", "", false
}

func snip(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) > 100 {
		s = s[:100] + "…"
	}
	return s
}

// ResolveApproval delivers the operator's verdict on a gated action to the waiting agent.
func (s *Services) ResolveApproval(id, decision string) {
	s.Approvals.ResolveBy(id, decision, s.who().Name)
}

// ResolveConflict clears an owner-less conflict; on "delegate" it steers the chosen agent to fix
// the markers (target "" / "broadcast" → broadcast the request).
func (s *Services) ResolveConflict(id, decision, target string) {
	oc, ok := s.Conflicts.ResolveBy(id, decision, s.who().Name)
	if !ok {
		return
	}
	// Node startup conflict (#21): the verdict (resync/resolve) goes back to the node, not the bus.
	if oc.Source == "node-startup" {
		if s.NodeDirective != nil {
			s.NodeDirective(oc.Path, decision) // oc.Path carries the node id
		}
		return
	}
	if decision != control.ConflictDelegate {
		return // seed "mine": the operator edits the marked file; the next seed sync picks it up
	}
	s.human(bus.Message{To: addrOf(target), Body: delegateBody(oc), Delivery: agent.DeliverySteer})
}

// CommitAs makes an operator commit attributed to the principal.
func (s *Services) CommitAs(message string) (string, error) {
	if s.Commit == nil {
		return "", errors.New("core has no git repo")
	}
	return s.Commit(message, s.who().Name)
}

// ConsultAs opens a consult agent for the principal.
func (s *Services) ConsultAs(target, family string) (string, error) {
	if s.Consult == nil {
		return "", errors.New("consult unavailable")
	}
	return s.Consult(target, family, s.who().Name)
}

// CloseConsultAs tears down a consult agent for the principal.
func (s *Services) CloseConsultAs(id string) bool {
	return s.CloseConsult != nil && s.CloseConsult(id, s.who().Name)
}

// Reconfigure changes a running agent's model/effort, if the feature is wired.
func (s *Services) Reconfigure(agentID, model, effort string) {
	if s.ReconfigureAgent != nil {
		s.ReconfigureAgent(agentID, model, effort)
	}
}

// Compact triggers an on-demand context compaction of a running agent, if the feature is wired.
func (s *Services) Compact(agentID string) error {
	if err := s.knownAgent(agentID); err != nil {
		return err
	}
	if s.CompactAgent != nil {
		s.CompactAgent(agentID)
	}
	return nil
}

// ClearSession discards a running agent's session and respawns it fresh, if the feature is wired.
func (s *Services) ClearSession(agentID string) error {
	if err := s.knownAgent(agentID); err != nil {
		return err
	}
	if s.ClearSessionAgent != nil {
		s.ClearSessionAgent(agentID)
	}
	return nil
}

// knownAgent rejects a target that is not on the roster, so a mistyped or shortened id fails loudly
// instead of vanishing. Both of these commands end in a queue keyed by agent id (Core.QueueClear /
// QueueCompact write a map entry no node ever claims), so an unknown id used to be a silent no-op
// under a console that cheerfully reported success — the live case was "/clear @linux-intel-mac"
// against an agent actually named linux-intel-macpro. /consult already guards this way via
// NodeOnline. Fails OPEN when no roster is wired: validation must never disable the command.
func (s *Services) knownAgent(agentID string) error {
	if agentID == "" {
		return errors.New("no agent given")
	}
	if s.Roster == nil {
		return nil
	}
	known := s.Roster()
	if slices.Contains(known, agentID) {
		return nil
	}
	if near := nearest(agentID, known); near != "" {
		return fmt.Errorf("unknown agent %q — did you mean %q?", agentID, near)
	}
	return fmt.Errorf("unknown agent %q", agentID)
}

// nearest picks the roster entry an id most likely meant: the best prefix/substring relative of the
// typed id (so a shortened "linux-intel-mac" points at "linux-intel-macpro"), else "".
func nearest(id string, known []string) string {
	best, bestLen := "", 0
	for _, k := range known {
		if !strings.Contains(k, id) && !strings.Contains(id, k) {
			continue
		}
		if n := len(commonPrefix(k, id)); n > bestLen {
			best, bestLen = k, n
		}
	}
	return best
}

func commonPrefix(a, b string) string {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return a[:i]
}

// state assembles the snapshot the client reads while rendering.
func (s *Services) state() State {
	st := State{Roster: callOrNil(s.Roster), Project: s.Project}
	p := s.who()
	st.Me = &Me{Name: p.Name, Owner: p.Owner, Perms: s.Access.Perms(p, s.Project)}
	if s.AgentProjects != nil {
		// Only name the projects this principal can see.
		st.AgentProjects = map[string][]string{}
		for agentID, ps := range s.AgentProjects() {
			var vis []string
			for _, proj := range ps {
				if s.can(PermView, proj) {
					vis = append(vis, proj)
				}
			}
			st.AgentProjects[agentID] = vis
		}
	}
	if s.Tasks != nil {
		st.Tasks = s.Tasks()
	}
	if s.Notes != nil {
		st.Notes = s.Notes()
	}
	for _, p := range s.Approvals.Pending() {
		if !s.can(PermView, p.Project) {
			continue // another project's request, one this principal can't see
		}
		st.Approvals = append(st.Approvals, ApprovalItem{ID: p.ID, AgentID: p.AgentID, Kind: p.Kind, Summary: p.Summary, Reason: p.Reason, Diff: p.Diff})
	}
	for _, c := range s.Conflicts.Pending() {
		st.Conflicts = append(st.Conflicts, ConflictItem{ID: c.ID, Path: c.Path, HubVersion: c.HubVersion, Source: c.Source, Detail: c.Detail})
	}
	if s.Control != nil {
		if cs := s.Control(); cs != nil {
			c := *cs
			if !s.can(PermEnroll, "") {
				c.Token, c.JoinFile = "", ""
			}
			if !p.Owner {
				// These carry the operator token: the owner's credential, never handed to a cert user.
				c.WebURL, c.OperatorJoin = "", ""
			}
			st.Control = &c
		}
	}
	if s.AgentConfigs != nil {
		for _, c := range s.AgentConfigs() {
			st.Configs = append(st.Configs, AgentConfig{
				Agent: c.Agent, ModelMode: c.ModelMode, EffortMode: c.EffortMode,
				Efforts: c.Efforts, Models: c.Models, CurrentModel: c.CurrentModel, CurrentEffort: c.CurrentEffort,
			})
		}
	}
	return st
}

// Deps builds the in-process TUI deps from these services (the attached-TUI run mode).
func (s *Services) Deps() tui.Deps {
	d := tui.Deps{
		Journal:         s.Journal,
		Roster:          s.Roster,
		Tasks:           s.Tasks,
		Notes:           s.Notes,
		Inject:          s.Inject,
		Interrupt:       s.Interrupt,
		React:           s.React,
		ResolveApproval: s.ResolveApproval,
		ResolveConflict: s.ResolveConflict,
		Consult:         s.ConsultAs,
		CloseConsult:    s.CloseConsultAs,
		Reconfigure:     s.Reconfigure,
		Configs:         s.AgentConfigs,
		Project:         s.Project,
		AgentProjects:   s.AgentProjects,
		Compact:         s.Compact,
		ClearSession:    s.ClearSession,
		PendingApprovals: func() []tui.ApprovalItem {
			ps := s.Approvals.Pending()
			out := make([]tui.ApprovalItem, 0, len(ps))
			for _, p := range ps {
				if !s.can(PermView, p.Project) {
					continue
				}
				out = append(out, tui.ApprovalItem{ID: p.ID, AgentID: p.AgentID, Kind: p.Kind, Summary: p.Summary, Reason: p.Reason, Diff: p.Diff})
			}
			return out
		},
		PendingConflicts: func() []tui.ConflictItem {
			cs := s.Conflicts.Pending()
			out := make([]tui.ConflictItem, 0, len(cs))
			for _, c := range cs {
				out = append(out, tui.ConflictItem{ID: c.ID, Path: c.Path, HubVersion: c.HubVersion, Source: c.Source, Detail: c.Detail})
			}
			return out
		},
	}
	if s.Commit != nil {
		d.Commit = s.CommitAs
	}
	if s.Consult == nil {
		d.Consult = nil
	}
	if s.CloseConsult == nil {
		d.CloseConsult = nil
	}
	if s.Control != nil {
		if cs := s.Control(); cs != nil {
			d.Control = &tui.ControlInfo{
				ControlURL:   cs.ControlURL,
				BusBase:      cs.BusBase,
				Warn:         cs.Warn,
				JoinFile:     cs.JoinFile,
				OperatorJoin: cs.OperatorJoin,
				WebURL:       cs.WebURL,
				MTLSOnly:     cs.MTLSOnly,
				CurrentToken: func() string { return s.Control().Token },
				NewToken:     s.NewToken,
			}
		}
	}
	return d
}

// delegateBody is the steer message handed to an agent asked to resolve a conflict (shared by the
// in-process and remote paths so the wording stays identical).
func delegateBody(oc control.OperatorConflict) string {
	return fmt.Sprintf("Please resolve the conflict in %s (hub v%d). The file has git-style conflict markers (<<<<<<< / ======= / >>>>>>>); edit it to merge both sides and remove the markers, then call resolve_conflict (or just save it marker-free).", oc.Path, oc.HubVersion)
}

// addrOf maps an operator target string to a bus address ("" or "broadcast" → broadcast).
func addrOf(target string) bus.Addr {
	switch target {
	case "", "broadcast", "all":
		return bus.Broadcast()
	case "team":
		return bus.Team() // one agent claims it and answers (claim_response); the rest stand down
	case "facilitator":
		return bus.Facilitator() // triage: pick/assign one agent
	}
	return bus.Agent(target)
}

func callOrNil(f func() []string) []string {
	if f == nil {
		return nil
	}
	return f()
}
