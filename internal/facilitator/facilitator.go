// Package facilitator is avairy's facilitator (DESIGN.md §5): a trigger-invoked observer that helps
// stuck agents. Detection is deterministic and cheap — loops and cycles in an agent's actions, or a
// self-reported block — over the event-sourced journal. What to do about it is a Brain's call (an
// LLM with an incident brief: the agent's actual recent actions and results, its messages, what core
// knows, what was already tried; or RuleBrain without one): a specific hint, a handoff to a better
// placed agent, telling it what external thing it waits on, waiting, or escalating to the operator.
// The policy around the brain (one decision per incident at a time, backoff, no repeats, escalation
// after two attempts) is enforced here.
package facilitator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"avairy/internal/agent"
	"avairy/internal/bus"
	"avairy/internal/journal"
)

// TriggerKind classifies a detected stuck condition.
type TriggerKind string

const (
	TriggerBlocked TriggerKind = "blocked" // agent self-declared blocked/low-confidence
	TriggerLoop    TriggerKind = "loop"    // agent repeating the same step
)

// Trigger is a detected stuck condition for one agent.
type Trigger struct {
	Kind   TriggerKind
	Agent  string
	Detail string
}

// Agent is a roster entry used for capability matchmaking.
type Agent struct {
	ID   string
	Caps map[string]string
}

// Roster supplies the current agents and their capabilities.
type Roster interface{ Agents() []Agent }

// RosterFunc adapts a func to Roster.
type RosterFunc func() []Agent

func (f RosterFunc) Agents() []Agent { return f() }

// Facilitator watches the journal for stuck agents (cheap, deterministic triggers) and, per
// incident, asks its Brain what to do — with the policy enforced here, not trusted to the brain:
// one decision at a time per incident, backing off between attempts (5m → 15m → 60m), never the
// same message twice, at most one interrupting message per incident, and an escalation to the
// operator once two attempts haven't helped.
type Facilitator struct {
	bus      *bus.Bus
	roster   Roster
	brain    Brain
	loopN    int           // identical consecutive steps that count as a loop
	handoff  time.Duration // after reaching out to a peer, how long a block counts as "awaiting", not stuck
	backoff  []time.Duration
	quiet    time.Duration // an incident with no trigger for this long is over
	maxTries int           // decisions per incident before escalating
	now      func() time.Time
	sync     bool // decide inline (tests); otherwise each decision runs in its own goroutine
	// Facts, if set, returns what core knows about an agent's surroundings for its incident brief:
	// its task, approvals it waits on, conflicts, node state.
	Facts func(agentID string) []string
	// Journal, if set, records every decision (facilitator_decision) and escalation for the
	// operator's consoles and audit.
	Journal journal.Log

	mu        sync.Mutex
	recent    map[string][]string  // agent -> recent activity signatures
	stale     map[string]int       // agent -> consecutive actions with nothing never-seen (circling, #14a)
	lastReach map[string]time.Time // agent -> when it last reached out to a peer (awaiting a reply, not stuck)
	steps     map[string][]Step    // agent -> its recent actions with results
	inbox     map[string][]string  // agent -> recent messages to it
	incidents map[string]*incident // (agent, trigger kind) -> the open incident
	history   []string             // recent decisions, project-wide
	nextID    int
}

// incident is one stuck episode of one agent.
type incident struct {
	id       string
	attempts int
	tried    []string // messages already sent
	next     time.Time
	last     time.Time // last trigger
	busy     bool      // a decision is being made
	woke     bool      // an interrupting message was already sent
	done     bool      // escalated: wait for the operator (or the incident to end)
}

const (
	maxSteps = 20
	maxInbox = 5
	maxMsg   = 600
)

// New builds a Facilitator publishing as "facilitator" onto b, deciding with brain.
func New(b *bus.Bus, roster Roster, brain Brain) *Facilitator {
	return &Facilitator{
		bus:       b,
		roster:    roster,
		brain:     brain,
		loopN:     3,
		handoff:   60 * time.Second,
		backoff:   []time.Duration{5 * time.Minute, 15 * time.Minute, 60 * time.Minute},
		quiet:     30 * time.Minute,
		maxTries:  2,
		now:       time.Now,
		recent:    make(map[string][]string),
		stale:     make(map[string]int),
		lastReach: make(map[string]time.Time),
		steps:     make(map[string][]Step),
		inbox:     make(map[string][]string),
		incidents: make(map[string]*incident),
	}
}

// Run feeds journal records to Observe until ctx is cancelled or sub closes.
func (f *Facilitator) Run(ctx context.Context, sub <-chan journal.Record) {
	for {
		select {
		case <-ctx.Done():
			return
		case rec, ok := <-sub:
			if !ok {
				return
			}
			f.Observe(rec)
		}
	}
}

// Observe folds one record into what the facilitator knows and, on a trigger, handles the incident.
func (f *Facilitator) Observe(rec journal.Record) {
	f.trackReach(rec)
	f.trackContext(rec)
	if agentID, status, ok := reportStatus(rec); ok && status != "blocked" && status != "low_confidence" {
		f.closeIncident(agentID, TriggerBlocked) // it reports progress: that block is over
	}
	// A gated request nobody answered (§7) is the one repeat that is not the agent's doing: the
	// broker fails closed, the action never happened, and re-asking is the correct move. Clearing
	// the window means the retries on either side of the timeout don't accumulate into a cycle.
	if agentID, ok := gateTimedOut(rec); ok {
		f.mu.Lock()
		f.resetLoop(agentID)
		f.mu.Unlock()
	}
	t, ok := f.detect(rec)
	if !ok {
		return
	}
	// An agent that just reached out to a peer and then reports blocked/low_confidence is awaiting a
	// reply, not stuck.
	if t.Kind == TriggerBlocked && f.awaitingReply(t.Agent) {
		return
	}
	inc, brief, escalate, ok := f.open(t)
	if !ok {
		return
	}
	if escalate {
		f.escalate(t, inc, "still stuck after "+fmt.Sprint(inc.attempts-1)+" facilitator attempts: "+t.Detail)
		return
	}
	decide := func() {
		d, err := f.brain.Decide(context.Background(), brief)
		if err != nil {
			d = Decision{Action: ActWait, Reason: "no decision: " + err.Error()}
		}
		f.apply(t, inc, d)
	}
	if f.sync {
		decide()
	} else {
		go decide()
	}
}

// open starts or continues the incident for t, unless it's backing off or a decision is pending.
// It returns the incident brief to decide on, or escalate when attempts are used up.
func (f *Facilitator) open(t Trigger) (inc *incident, brief Incident, escalate, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	key := nudgeKey(t.Agent, t.Kind)
	inc = f.incidents[key]
	if inc != nil && now.Sub(inc.last) > f.quiet {
		inc = nil // long quiet since the last trigger: a new incident
	}
	if inc == nil {
		f.nextID++
		inc = &incident{id: fmt.Sprintf("i%d", f.nextID)}
		f.incidents[key] = inc
	}
	inc.last = now
	if inc.busy || inc.done || now.Before(inc.next) {
		return nil, Incident{}, false, false
	}
	inc.attempts++
	if inc.attempts > f.maxTries {
		inc.done = true
		return inc, Incident{}, true, true
	}
	inc.busy = true
	brief = Incident{
		ID: inc.id, Agent: t.Agent, Kind: t.Kind, Detail: t.Detail, Attempt: inc.attempts,
		Steps: append([]Step(nil), f.steps[t.Agent]...), Inbox: append([]string(nil), f.inbox[t.Agent]...),
		Tried: append([]string(nil), inc.tried...), History: append([]string(nil), f.history...),
		Roster: f.roster.Agents(),
	}
	if f.Facts != nil {
		f.mu.Unlock()
		brief.Facts = f.Facts(t.Agent)
		f.mu.Lock()
	}
	return inc, brief, false, true
}

// apply carries a decision out under the policy, and records it.
func (f *Facilitator) apply(t Trigger, inc *incident, d Decision) {
	d.Message = clip(strings.TrimSpace(d.Message), maxMsg)
	f.mu.Lock()
	inc.busy = false
	step := inc.attempts - 1
	if step >= len(f.backoff) {
		step = len(f.backoff) - 1
	}
	inc.next = f.now().Add(f.backoff[step])
	if d.Message != "" && slices.ContainsFunc(inc.tried, func(s string) bool { return sameMessage(s, d.Message) }) {
		d = Decision{Action: ActWait, Reason: "would repeat an earlier message"}
	}
	if (d.Action == ActHandoff) && (d.To == "" || d.To == t.Agent || !f.inRoster(d.To)) {
		d = Decision{Action: ActWait, Reason: "handoff to an unknown agent " + d.To}
	}
	if d.Message == "" && (d.Action == ActHint || d.Action == ActUnblock || d.Action == ActHandoff) {
		d.Action = ActWait
	}
	wake := !inc.woke && d.Action != ActWait && d.Action != ActEscalate
	if wake {
		inc.woke = true
	}
	if d.Message != "" && d.Action != ActWait {
		inc.tried = append(inc.tried, d.Message)
	}
	if d.Action != ActWait {
		f.history = append(f.history, fmt.Sprintf("%s (%s): %s — %s", t.Agent, t.Kind, d.Action, clip(d.Reason, 120)))
		if len(f.history) > 10 {
			f.history = f.history[len(f.history)-10:]
		}
	}
	f.mu.Unlock()

	f.record(t, inc, d)
	switch d.Action {
	case ActHint, ActUnblock:
		f.send(t.Agent, d.Message, wake)
	case ActHandoff:
		f.send(d.To, "from the facilitator — "+d.Message, true)
		f.send(t.Agent, fmt.Sprintf("I've asked %s to look at this (%s).", d.To, clip(d.Reason, 200)), false)
	case ActEscalate:
		f.mu.Lock()
		inc.done = true
		f.mu.Unlock()
	}
}

// send delivers a facilitator message: waking the agent, or as context it sees on its next turn.
func (f *Facilitator) send(to, body string, wake bool) {
	f.bus.Send(bus.Message{From: bus.SenderFacilitator, To: bus.Agent(to), Body: body, Delivery: agent.DeliverySteer, NoWake: !wake})
}

func (f *Facilitator) escalate(t Trigger, inc *incident, reason string) {
	f.record(t, inc, Decision{Action: ActEscalate, Reason: reason})
}

// record journals a decision (the consoles show all but waits).
func (f *Facilitator) record(t Trigger, inc *incident, d Decision) {
	if f.Journal == nil {
		return
	}
	f.Journal.Append(journal.KindSystem, bus.SenderFacilitator, map[string]any{
		"event": "facilitator_decision", "agent": t.Agent, "trigger": string(t.Kind), "detail": t.Detail,
		"action": d.Action, "to": d.To, "message": d.Message, "reason": d.Reason, "incident": inc.id, "attempt": inc.attempts,
	})
}

func (f *Facilitator) inRoster(id string) bool {
	for _, a := range f.roster.Agents() {
		if a.ID == id {
			return true
		}
	}
	return false
}

// closeIncident ends agent's open incident of kind k (it made progress).
func (f *Facilitator) closeIncident(agentID string, k TriggerKind) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.incidents, nudgeKey(agentID, k))
}

// trackContext keeps each agent's recent actions (with results) and the messages it received — the
// material of an incident brief.
func (f *Facilitator) trackContext(rec journal.Record) {
	switch rec.Kind {
	case journal.KindAgentEvent:
		ev, ok := rec.Data.(agent.Event)
		if !ok || ev.Tool == nil {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		steps := f.steps[rec.Actor]
		switch ev.Type {
		case agent.EventToolUse:
			steps = append(steps, Step{Tool: ev.Tool.Name, Input: clip(oneLine(agent.ToolSummary(ev.Tool)), 200)})
			if len(steps) > maxSteps {
				steps = steps[len(steps)-maxSteps:]
			}
		case agent.EventToolResult:
			if len(steps) > 0 && steps[len(steps)-1].Result == "" {
				steps[len(steps)-1].Result = clip(strings.TrimSpace(ev.Tool.Result), 600)
			}
		}
		f.steps[rec.Actor] = steps
	case journal.KindMessage:
		m, ok := rec.Data.(bus.Message)
		if !ok || m.Interrupt || m.To.Kind != bus.ToAgent || m.From == bus.SenderFacilitator {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		in := append(f.inbox[m.To.Value], m.From+": "+clip(oneLine(m.Body), 300))
		if len(in) > maxInbox {
			in = in[len(in)-maxInbox:]
		}
		f.inbox[m.To.Value] = in
	}
}

// sameMessage reports whether two messages say essentially the same (case/space-insensitive
// prefix match), so a rephrased repeat still counts.
func sameMessage(a, b string) bool {
	na, nb := strings.ToLower(oneLine(a)), strings.ToLower(oneLine(b))
	n := min(len(na), len(nb), 80)
	return n > 0 && na[:n] == nb[:n]
}

// reportStatus extracts (agent, status) from a report_status system record.
func reportStatus(rec journal.Record) (agentID, status string, ok bool) {
	if rec.Kind != journal.KindSystem {
		return "", "", false
	}
	m, isMap := rec.Data.(map[string]any)
	if !isMap || m["event"] != "report_status" {
		return "", "", false
	}
	status, _ = m["status"].(string)
	return rec.Actor, status, true
}

// gateTimedOut extracts the agent from a §7 approval that expired unanswered — journalled as
// approval_resolved with control.DecisionTimeout, or (for the commit path, whose own record is
// what the operator console shows) commit_timeout. An operator's actual deny is not this: a
// refused action that the agent then re-requests unchanged IS worth flagging.
func gateTimedOut(rec journal.Record) (string, bool) {
	if rec.Kind != journal.KindSystem {
		return "", false
	}
	m, ok := rec.Data.(map[string]any)
	if !ok {
		return "", false
	}
	switch {
	case m["event"] == "approval_resolved" && m["decision"] == "timeout",
		m["event"] == "commit_timeout":
		return rec.Actor, true
	}
	return "", false
}

func (f *Facilitator) detect(rec journal.Record) (Trigger, bool) {
	switch rec.Kind {
	case journal.KindSystem:
		_, status, ok := reportStatus(rec)
		if !ok {
			return Trigger{}, false
		}
		if status == "blocked" || status == "low_confidence" {
			detail, _ := rec.Data.(map[string]any)["detail"].(string)
			return Trigger{Kind: TriggerBlocked, Agent: rec.Actor, Detail: detail}, true
		}
	case journal.KindAgentEvent:
		ev, ok := rec.Data.(agent.Event)
		if !ok {
			return Trigger{}, false
		}
		if sig := signature(ev); sig != "" {
			// A back-to-back repeat of an edit (building up a change) or a read (polling) is progress,
			// not a loop — collapse it. Genuine oscillation/circling is still caught.
			return f.trackLoop(rec.Actor, sig, mutatesFiles(ev.Tool) || readOnly(ev.Tool))
		}
	}
	return Trigger{}, false
}

// loopMaxPeriod is the largest repeating cycle length trackLoop looks for.
const loopMaxPeriod = 4

// trackLoop records an agent's action signatures and fires a loop trigger when the recent
// history ends in a repeating cycle — the same block of 1..loopMaxPeriod actions repeated loopN
// times. Period 1 is the classic "same step over and over"; period ≥2 catches A↔B oscillation
// (ping-ponging between two fixes). Interleaved reasoning is already filtered out (signature
// only tracks tool actions), so retries with thinking in between still register. Resets on a
// hit to avoid re-firing on the same loop.
func (f *Facilitator) trackLoop(agentID, sig string, repeatable bool) (Trigger, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.recent[agentID]
	// A "repeatable" action repeated back-to-back — an Edit building up a change, or a Read polling a
	// file — is progress, not looping, and the signature can't see the differing/changing content, so
	// they look identical. Treat it as progress: don't grow the window with the duplicate, and clear
	// the circling counter. Interleaved repeats (edit↔test, read↔work oscillation) still register.
	if repeatable && len(old) > 0 && old[len(old)-1] == sig {
		f.stale[agentID] = 0
		return Trigger{}, false
	}
	novel := !slices.Contains(old, sig) // a never-seen-this-window action = progress
	w := append(old, sig)
	if maxLen := loopMaxPeriod * f.loopN; len(w) > maxLen {
		w = w[len(w)-maxLen:]
	}
	f.recent[agentID] = w

	// Periodic cycle: a block of 1..loopMaxPeriod actions repeated loopN times (period-1 repeats,
	// A↔B oscillation, interleaved retries).
	for p := 1; p <= loopMaxPeriod && p*f.loopN <= len(w); p++ {
		if isCycle(w[len(w)-p*f.loopN:], p) {
			f.resetLoop(agentID)
			return Trigger{Kind: TriggerLoop, Agent: agentID, Detail: cycleDetail(w[len(w)-p:])}, true
		}
	}

	// Aperiodic circling (#14a): the agent churns the same few actions in no fixed order, so there's
	// no period — but it introduces no NEW action for circleN steps. A novel action means progress
	// (resets); circleN consecutive non-novel steps means it's stuck recycling old moves.
	if novel {
		f.stale[agentID] = 0
	} else if f.stale[agentID]++; f.stale[agentID] >= circleN {
		detail := circlingDetail(w)
		f.resetLoop(agentID)
		return Trigger{Kind: TriggerLoop, Agent: agentID, Detail: detail}, true
	}
	return Trigger{}, false
}

// circleN is how many consecutive actions introducing nothing never-seen-this-window count as
// circling. Kept below the window (loopMaxPeriod*loopN) so a still-in-window action stays non-novel.
const circleN = 6

func (f *Facilitator) resetLoop(agentID string) {
	f.recent[agentID] = nil
	delete(f.stale, agentID)
}

// circlingDetail summarizes the churn for the handoff to a fresh-look agent: the distinct actions
// being recycled, in first-seen order. Enough context to analyze — without dumping the transcript.
func circlingDetail(w []string) string {
	seen := make(map[string]bool, len(w))
	var distinct []string
	for _, s := range w {
		a := strings.TrimPrefix(s, "tool:")
		if !seen[a] {
			seen[a] = true
			distinct = append(distinct, a)
		}
	}
	return "circling these actions without progress: " + strings.Join(distinct, ", ")
}

// isCycle reports whether tail is a single block of length p repeated (tail[i] == tail[i-p]).
func isCycle(tail []string, p int) bool {
	for i := p; i < len(tail); i++ {
		if tail[i] != tail[i-p] {
			return false
		}
	}
	return true
}

// cycleDetail renders the repeating block for the trigger ("Bash: make → Bash: test").
func cycleDetail(block []string) string {
	parts := make([]string, len(block))
	for i, s := range block {
		parts[i] = strings.TrimPrefix(s, "tool:")
	}
	return strings.Join(parts, " → ")
}

func nudgeKey(agentID string, k TriggerKind) string { return agentID + "\x00" + string(k) }

// trackReach records when an agent reaches out to another party — a directed message to a peer, a
// role, the team, or the facilitator dispatcher. Such an agent that then reports blocked is awaiting
// a reply, not stalled; awaitingReply uses this to suppress a redundant consult nudge.
func (f *Facilitator) trackReach(rec journal.Record) {
	if rec.Kind != journal.KindMessage {
		return
	}
	msg, ok := rec.Data.(bus.Message)
	if !ok || !solicitsPeer(rec.Actor, msg) {
		return
	}
	f.mu.Lock()
	f.lastReach[rec.Actor] = f.now()
	f.mu.Unlock()
}

// awaitingReply reports whether the agent reached out to a peer within the handoff grace window.
func (f *Facilitator) awaitingReply(agentID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	last, ok := f.lastReach[agentID]
	return ok && f.now().Sub(last) < f.handoff
}

// solicitsPeer reports whether msg from sender asks another party for input — a directed message to
// a different agent, a role, the team, or the facilitator dispatcher. Broadcasts (announcements) and
// interrupts (control signals, not requests) don't count.
func solicitsPeer(sender string, msg bus.Message) bool {
	if msg.Interrupt {
		return false
	}
	switch msg.To.Kind {
	case bus.ToAgent:
		return msg.To.Value != "" && msg.To.Value != sender
	case bus.ToRole, bus.ToTeam, bus.ToFacilitator:
		return true
	}
	return false
}

// signature is the per-step key for loop detection: only tool actions count (interleaved reasoning
// is ignored), keyed on the full action via agent.ActionKey — tool + identifying arg + a digest of
// the edit content + the read region — so reading 100 different files (or editing one file 100
// different ways) is 100 distinct steps, not a loop. Returns "" for events that don't count.
func signature(ev agent.Event) string {
	if ev.Type == agent.EventToolUse && ev.Tool != nil {
		return "tool:" + agent.ActionKey(ev.Tool)
	}
	return ""
}

// fileMutators are tools that change the workspace: repeating one is progress (a new change), not
// the stuck-repetition the loop detector hunts for. Covers the common families' edit/write tools.
var fileMutators = map[string]bool{
	"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true, "apply_patch": true,
	"fileChange": true, // codex app-server edit item
}

func mutatesFiles(tc *agent.ToolCall) bool {
	return tc != nil && fileMutators[tc.Name]
}

// readTools are read-only inspections. Re-doing one back-to-back is polling/re-checking (e.g.
// re-reading a build-output file while waiting for it to finish), not the stuck repetition the loop
// detector hunts — and the signature can't see the file's changing content anyway. So a repeated
// read is collapsed like a repeated edit (progress, not looping); read↔work oscillation still fires.
var readTools = map[string]bool{
	"Read": true, "Grep": true, "Glob": true, "LS": true, "NotebookRead": true,
	// avairy MCP read-only tools — polling the bus/board/blackboard is not a loop either.
	"read_inbox": true, "list_agents": true, "list_tasks": true, "list_conflicts": true,
	"read_notes": true, "git_history": true,
}

func readOnly(tc *agent.ToolCall) bool {
	return tc != nil && readTools[tc.Name]
}
