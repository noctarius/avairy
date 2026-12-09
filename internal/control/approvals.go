package control

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Decision strings delivered to a waiting Ask. Kept as plain strings so this package stays
// independent of internal/gating (which maps them to gating.Decision at the edges).
const (
	DecisionAllow           = "allow"
	DecisionDeny            = "deny"
	DecisionAllowForSession = "allow_for_session" // allow this, and auto-allow this kind from this agent for the rest of the session
	// DecisionTimeout is "nobody answered": the request expired or the caller gave up waiting. It
	// fails closed exactly like DecisionDeny — every call site tests for allow — but it is NOT the
	// operator's verdict, and callers that tell the agent what happened must say so. Conflating the
	// two made agents read an unattended gate as a rejection and retry the identical request.
	DecisionTimeout = "timeout"
)

// Approval is a pending request for the operator to allow or deny a gated action (DESIGN.md
// §7). It surfaces in the TUI approvals view; the operator's verdict is delivered back to the
// agent (local or via a node) that is blocked waiting on it.
type Approval struct {
	ID      string    `json:"id"`
	AgentID string    `json:"agentId"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
	Reason  string    `json:"reason,omitempty"`
	Diff    string    `json:"diff,omitempty"` // unified diff for a file edit (#7), shown in the approval card
	At      time.Time `json:"-"`
	// Project is the project the request came from, when a console shows several projects' requests.
	Project string `json:"project,omitempty"`
	// By is the operator who ruled on it (set on the Approval OnResolve receives; "" on a timeout).
	By string `json:"by,omitempty"`
}

// Approvals brokers human-in-the-loop approvals: Ask registers a request and blocks; the
// operator sees it (Pending) and rules on it (Resolve); the verdict is delivered to Ask.
// Unanswered requests fail CLOSED (DecisionTimeout, treated as deny by every caller) on timeout
// or caller cancellation — a gate the human never answers must not silently allow.
type Approvals struct {
	timeout time.Duration

	// OnRequest/OnResolve, if set, observe the lifecycle (used to journal so the TUI refreshes
	// and the decision is audited). OnResolve fires once with the final verdict, however reached.
	OnRequest func(Approval)
	OnResolve func(Approval, string)

	mu           sync.Mutex
	seq          int
	pending      map[string]*waiter
	sessionAllow map[string]bool // (agentID, kind) the operator has blanket-allowed this session
}

type waiter struct {
	Approval
	ch chan string
	by string // who resolved it, set before the verdict is sent on ch
}

// NewApprovals returns a broker; unanswered requests resolve as DecisionTimeout after timeout
// (default 5m), which fails closed.
func NewApprovals(timeout time.Duration) *Approvals {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	return &Approvals{timeout: timeout, pending: make(map[string]*waiter), sessionAllow: make(map[string]bool)}
}

func sessionKey(agentID, kind string) string { return agentID + "\x00" + kind }

// Ask registers req as pending and blocks until the operator resolves it, ctx is cancelled,
// or the timeout elapses. Returns the operator's decision, or DecisionTimeout when none arrived
// (cancel/timeout) — which fails closed like a deny but is reported as the unanswered gate it is.
func (a *Approvals) Ask(ctx context.Context, req Approval) string {
	// The locked critical section is just registration; we must NOT hold the lock across the
	// blocking wait below, or Resolve/Pending would deadlock. So the lock lives in register().
	w := a.register(&req)
	if w == nil {
		return DecisionAllow // operator blanket-allowed this kind earlier; don't re-prompt
	}

	if a.OnRequest != nil {
		a.OnRequest(req)
	}

	timer := time.NewTimer(a.timeout)
	defer timer.Stop()

	decision := DecisionTimeout
	select {
	case d := <-w.ch:
		decision = d
		req.By = w.by
	case <-ctx.Done():
	case <-timer.C:
	}
	a.remove(req.ID)
	if a.OnResolve != nil {
		a.OnResolve(req, decision)
	}
	return decision
}

// register assigns req an id and adds it to the pending set, returning its waiter — or nil if
// the (agent, kind) is already blanket-allowed for the session (caller short-circuits allow).
func (a *Approvals) register(req *Approval) *waiter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessionAllow[sessionKey(req.AgentID, req.Kind)] {
		return nil
	}
	a.seq++
	req.ID = fmt.Sprintf("ap%d", a.seq)
	req.At = time.Now()
	w := &waiter{Approval: *req, ch: make(chan string, 1)}
	a.pending[req.ID] = w
	return w
}

// Pending returns a snapshot of unresolved approvals, oldest first (for the TUI).
func (a *Approvals) Pending() []Approval {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Approval, 0, len(a.pending))
	for _, w := range a.pending {
		out = append(out, w.Approval)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Resolve delivers the operator's decision to the waiting Ask and clears the request. It
// reports whether id was still pending (false if it already timed out or was resolved).
func (a *Approvals) Resolve(id, decision string) bool {
	return a.ResolveBy(id, decision, "")
}

// ResolveBy is Resolve recording which operator ruled.
func (a *Approvals) ResolveBy(id, decision, by string) bool {
	w := a.take(id, decision, by) // critical section in take(); deliver outside the lock
	if w == nil {
		return false
	}
	w.ch <- decision
	return true
}

// take removes a pending request and records a session-allow grant, returning its waiter (nil
// if already resolved/timed out). The channel send happens in the caller, lock-free.
func (a *Approvals) take(id, decision, by string) *waiter {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.pending[id]
	if !ok {
		return nil
	}
	delete(a.pending, id)
	w.by = by
	if decision == DecisionAllowForSession {
		a.sessionAllow[sessionKey(w.AgentID, w.Kind)] = true // auto-allow this kind from here on
	}
	return w
}

func (a *Approvals) remove(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pending, id)
}
