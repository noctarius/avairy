package facilitator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Step is one action an agent took, with what came back (trimmed).
type Step struct {
	Tool   string `json:"tool"`
	Input  string `json:"input"`
	Result string `json:"result,omitempty"`
}

// Incident is everything the facilitator knows about one stuck agent when it decides what to do:
// what tripped the trigger, what the agent actually did and got back, what it was asked, what core
// knows about its surroundings, and what the facilitator already tried in this incident.
type Incident struct {
	ID      string
	Agent   string
	Kind    TriggerKind
	Detail  string   // the trigger's own description (repeated action, blocked reason)
	Steps   []Step   // the agent's recent actions, oldest first
	Inbox   []string // recent messages to the agent, oldest first
	Facts   []string // from core: its task, approvals it waits on, conflicts, …
	Tried   []string // what the facilitator already told it in this incident
	History []string // recent facilitator decisions on other incidents (project memory)
	Roster  []Agent
	Attempt int // 1 for the first decision in this incident
}

// Decision actions.
const (
	ActHint     = "hint"     // tell the agent something specific it's missing
	ActHandoff  = "handoff"  // give the work to a better-placed agent (Decision.To)
	ActUnblock  = "unblock"  // the cause is outside the agent (approval, conflict, node): say so
	ActWait     = "wait"     // it's making progress or it's too early: stay out
	ActEscalate = "escalate" // a human has to decide
)

// Decision is what the facilitator does about an incident.
type Decision struct {
	Action  string `json:"action"`
	To      string `json:"to,omitempty"`      // handoff target
	Message string `json:"message,omitempty"` // to the agent (hint/unblock) or the target (handoff)
	Reason  string `json:"reason,omitempty"`  // why — journaled for the operator
}

// Brain decides what to do about an incident.
type Brain interface {
	Decide(ctx context.Context, inc Incident) (Decision, error)
}

// RuleBrain decides without a model: from the observed steps and the roster. It's the fallback when
// no LLM is available (and when one fails). It never says the same thing twice in an incident.
type RuleBrain struct{}

func (RuleBrain) Decide(_ context.Context, inc Incident) (Decision, error) {
	switch inc.Kind {
	case TriggerLoop:
		if inc.Attempt == 1 {
			return Decision{Action: ActHint, Message: loopHint(inc), Reason: "repeating " + inc.Detail}, nil
		}
		if peer, caps := bestPeer(inc.Roster, inc.Agent, inc.Detail); peer != "" {
			return Decision{Action: ActHandoff, To: peer,
				Message: fmt.Sprintf("%s is stuck repeating %s; you look better placed (%s). Take a look.", inc.Agent, inc.Detail, capStr(caps)),
				Reason:  "still looping after a hint; " + peer + " has " + capStr(caps)}, nil
		}
		return Decision{Action: ActEscalate, Reason: inc.Agent + " is still repeating " + inc.Detail + " after a hint"}, nil
	case TriggerBlocked:
		if inc.Attempt == 1 {
			if peer, caps := bestPeer(inc.Roster, inc.Agent, inc.Detail); peer != "" {
				return Decision{Action: ActHandoff, To: peer,
					Message: fmt.Sprintf("%s is blocked: %q. You look better placed (%s) — can you take it or help?", inc.Agent, inc.Detail, capStr(caps)),
					Reason:  peer + " has " + capStr(caps)}, nil
			}
			if peer := firstPeer(inc.Roster, inc.Agent); peer != "" {
				return Decision{Action: ActHint, Message: fmt.Sprintf("You're blocked on %q — ask %s directly with what you tried and what you need.", inc.Detail, peer),
					Reason: "blocked; " + peer + " is available"}, nil
			}
		}
		return Decision{Action: ActEscalate, Reason: inc.Agent + " is blocked: " + inc.Detail}, nil
	}
	return Decision{Action: ActWait}, nil
}

// loopHint names the repeated step and, when the agent keeps getting the same result back, quotes it:
// the point is that repeating won't change it.
func loopHint(inc Incident) string {
	last := ""
	for i := len(inc.Steps) - 1; i >= 0; i-- {
		if r := strings.TrimSpace(inc.Steps[i].Result); r != "" {
			last = r
			break
		}
	}
	msg := fmt.Sprintf("You've repeated %s several times in a row", inc.Detail)
	if last != "" {
		msg += " and it keeps returning: " + clip(oneLine(last), 220) + " — running it again won't change that. Read that output and change the command, its inputs, or your approach."
	} else {
		msg += " without a different outcome. Stop and work out why before trying it again — or try a different approach."
	}
	return msg
}

// Prompt renders the incident for an LLM brain, asking for a JSON Decision.
func (inc Incident) Prompt() string {
	var b strings.Builder
	b.WriteString("You are the facilitator of a team of autonomous coding agents working on one project. " +
		"An agent tripped a stuck-detector. Decide the ONE most useful thing to do — often that's nothing.\n\n")
	fmt.Fprintf(&b, "Agent: %s\nTrigger: %s — %s\nAttempt in this incident: %d\n", inc.Agent, inc.Kind, inc.Detail, inc.Attempt)
	section := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, l := range lines {
			fmt.Fprintf(&b, "- %s\n", l)
		}
	}
	var steps []string
	for _, s := range inc.Steps {
		line := s.Tool + " " + s.Input
		if s.Result != "" {
			line += "\n    → " + clip(oneLine(s.Result), 300)
		}
		steps = append(steps, line)
	}
	section("Its recent actions (oldest first, with results)", steps)
	section("Recent messages to it", inc.Inbox)
	section("What core knows", inc.Facts)
	section("Already tried in THIS incident (do not repeat or rephrase these)", inc.Tried)
	section("Recent facilitator decisions elsewhere", inc.History)
	var roster []string
	for _, a := range inc.Roster {
		if a.ID != inc.Agent {
			roster = append(roster, a.ID+" "+capStr(a.Caps))
		}
	}
	section("Other agents (for a handoff)", roster)
	b.WriteString(`
Choose one action:
- "hint": tell the agent something SPECIFIC it is missing, grounded in the actions/results above (quote the error or output it keeps ignoring). Not generic advice.
- "handoff": another agent is clearly better placed (capabilities, or the work belongs to them); set "to".
- "unblock": the cause is outside the agent — an approval it waits on, a sync conflict flood, an offline node, a missing operator decision. Tell it what it is waiting on so it stops retrying.
- "wait": it is actually making progress, or there's too little to go on. Prefer this over a vague hint.
- "escalate": only a human can resolve it (credentials, a product decision, repeated failure after hints).

Rules: address the agent as "you"; at most 400 characters; never repeat or rephrase anything under "Already tried"; no speculation you can't support from the data.

Reply with ONLY a JSON object: {"action": "...", "to": "...", "message": "...", "reason": "..."}`)
	return b.String()
}

// ParseDecision reads a Decision from an LLM reply (the first JSON object in it).
func ParseDecision(reply string) (Decision, error) {
	start := strings.Index(reply, "{")
	end := strings.LastIndex(reply, "}")
	if start < 0 || end <= start {
		return Decision{}, errors.New("no JSON object in the reply")
	}
	var d Decision
	if err := json.Unmarshal([]byte(reply[start:end+1]), &d); err != nil {
		return Decision{}, err
	}
	switch d.Action {
	case ActHint, ActHandoff, ActUnblock, ActWait, ActEscalate:
	default:
		return Decision{}, fmt.Errorf("unknown action %q", d.Action)
	}
	return d, nil
}

// LLMBrain asks a model (through Ask, a one-shot call) and falls back to Fallback when the call or
// its reply fails.
type LLMBrain struct {
	Ask      func(ctx context.Context, prompt string) (string, error)
	Fallback Brain
}

func (l LLMBrain) Decide(ctx context.Context, inc Incident) (Decision, error) {
	reply, err := l.Ask(ctx, inc.Prompt())
	if err == nil {
		var d Decision
		if d, err = ParseDecision(reply); err == nil {
			return d, nil
		}
	}
	if l.Fallback != nil {
		return l.Fallback.Decide(ctx, inc)
	}
	return Decision{}, err
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clip(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
