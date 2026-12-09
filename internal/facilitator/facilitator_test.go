package facilitator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"avairy/internal/agent"
	"avairy/internal/bus"
	"avairy/internal/journal"
)

var roster = []Agent{
	{ID: "macbot", Caps: map[string]string{"os": "darwin"}},
	{ID: "linbot", Caps: map[string]string{"os": "linux"}},
}

// blockedDecision runs RuleBrain's first decision on a blocked report.
func blockedDecision(t *testing.T, agentID, detail string, roster []Agent) Decision {
	t.Helper()
	d, err := RuleBrain{}.Decide(context.Background(), Incident{Agent: agentID, Kind: TriggerBlocked, Detail: detail, Roster: roster, Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRuleBrain_CapabilityMatchmaking(t *testing.T) {
	d := blockedDecision(t, "macbot", "can't reproduce the panic on linux", roster)
	if d.Action != ActHandoff || d.To != "linbot" {
		t.Fatalf("got %+v", d)
	}
}

// Matchmaking generalizes beyond OS: it matches the blocker text against any declared cap
// (arch synonyms, boolean caps by key) and picks the differentiated peer.
func TestRuleBrain_MatchmakingBeyondOS(t *testing.T) {
	roster := []Agent{
		{ID: "x86bot", Caps: map[string]string{"os": "linux", "arch": "amd64"}},
		{ID: "armbot", Caps: map[string]string{"os": "linux", "arch": "arm64"}},
		{ID: "gpubot", Caps: map[string]string{"os": "linux", "gpu": "true"}},
	}
	if d := blockedDecision(t, "x86bot", "segfault only on aarch64", roster); d.To != "armbot" {
		t.Fatalf("aarch64 should point at armbot: %+v", d)
	}
	if d := blockedDecision(t, "armbot", "needs a GPU to reproduce", roster); d.To != "gpubot" {
		t.Fatalf("GPU blocker should point at gpubot: %+v", d)
	}
}

// Regression: an agent naming a peer while coordinating ("Sent macos a scope decision") must not be
// read as a capability requirement (the peer's id collides with os=darwin's "macos" synonym).
func TestRuleBrain_PeerNameIsNotACapabilitySignal(t *testing.T) {
	roster := []Agent{
		{ID: "linux", Caps: map[string]string{"os": "linux"}},
		{ID: "macos", Caps: map[string]string{"os": "darwin"}},
	}
	d := blockedDecision(t, "linux", "SMP reap-vs-dispatch race; Panic 2 reproduced. Sent macos a scope decision (A/B/C). Awaiting direction.", roster)
	if d.Action != ActHint || strings.Contains(d.Message, "os=darwin") {
		t.Fatalf("expected a plain ask-a-peer hint, got %+v", d)
	}
}

func TestRuleBrain_BlockedAloneEscalates(t *testing.T) {
	if d := blockedDecision(t, "solo", "stuck", []Agent{{ID: "solo"}}); d.Action != ActEscalate {
		t.Fatalf("expected escalation, got %+v", d)
	}
}

// The loop hint quotes the output the agent keeps getting back, instead of generic advice.
func TestRuleBrain_LoopHintQuotesTheResult(t *testing.T) {
	d, _ := RuleBrain{}.Decide(context.Background(), Incident{Agent: "linbot", Kind: TriggerLoop, Detail: "Bash: cd /root/test-workspace", Attempt: 1,
		Steps: []Step{{Tool: "Bash", Input: "cd /root/test-workspace", Result: "bash: cd: /root/test-workspace: No such file or directory"}}})
	if d.Action != ActHint || !strings.Contains(d.Message, "No such file or directory") {
		t.Fatalf("got %+v", d)
	}
}

// A blocked report observed from the journal results in a handoff on the bus.
func TestObserve_BlockedPublishesHandoff(t *testing.T) {
	j := journal.NewMemory()
	b := bus.New(j)
	f := New(b, RosterFunc(func() []Agent { return roster }), RuleBrain{})
	f.sync = true

	inbox, _ := b.Subscribe("linbot")
	f.Observe(journal.Record{Seq: 1, Kind: journal.KindSystem, Actor: "macbot",
		Data: map[string]any{"event": "report_status", "status": "blocked", "detail": "can't reproduce on linux"}})

	select {
	case m := <-inbox:
		if m.From != "facilitator" || !strings.Contains(m.Body, "macbot") || m.NoWake {
			t.Fatalf("unexpected handoff: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("expected the facilitator to hand off to linbot")
	}
}

// Regression for the incident: an agent that hands a decision to a peer and then reports
// low_confidence is awaiting a reply, not stuck.
func TestObserve_AwaitingPeerReplyIsNotNudged(t *testing.T) {
	var n int
	f := countingFacilitator(&n)
	clock := time.Unix(1000, 0)
	f.now = func() time.Time {
		return clock
	}
	f.Observe(journal.Record{Kind: journal.KindMessage, Actor: "linbot",
		Data: bus.Message{From: "linbot", To: bus.Agent("macbot"), Body: "scope decision A/B/C?"}})
	clock = clock.Add(7 * time.Second)
	f.Observe(journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "report_status", "status": "low_confidence", "detail": "awaiting scope decision"}})
	if n != 0 {
		t.Fatalf("awaiting a peer reply must not be nudged, got %d decisions", n)
	}
	clock = clock.Add(f.handoff)
	f.Observe(journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "report_status", "status": "blocked", "detail": "still stuck, no reply"}})
	if n != 1 {
		t.Fatalf("a block past the handoff window should be decided on, got %d", n)
	}
}

// countBrain counts decisions and answers each with a distinct hint.
type countBrain struct{ n *int }

func (c countBrain) Decide(_ context.Context, inc Incident) (Decision, error) {
	*c.n++
	return Decision{Action: ActHint, Message: fmt.Sprintf("hint %d for %s", *c.n, inc.Agent)}, nil
}

// countingFacilitator decides inline on every trigger (no backoff, no attempt limit) — for testing
// what triggers, independent of the incident policy.
func countingFacilitator(n *int) *Facilitator {
	f := New(bus.New(journal.NewMemory()), RosterFunc(func() []Agent { return roster }), countBrain{n})
	f.sync = true
	f.backoff = []time.Duration{0}
	f.maxTries = 1 << 20
	return f
}

// The incident policy: a flapping agent is decided on once, then again only after the backoff; after
// two attempts the third trigger escalates to the operator instead; reporting progress ends the
// incident, so a later block starts fresh.
func TestPolicy_BackoffAndEscalation(t *testing.T) {
	var n int
	j := journal.NewMemory()
	f := New(bus.New(j), RosterFunc(func() []Agent { return roster }), countBrain{&n})
	f.sync = true
	f.Journal = j
	clock := time.Unix(1000, 0)
	f.now = func() time.Time {
		return clock
	}
	blocked := journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "report_status", "status": "blocked", "detail": "stuck"}}

	f.Observe(blocked)
	f.Observe(blocked)
	f.Observe(blocked)
	if n != 1 {
		t.Fatalf("repeated blocked within the backoff should be decided once, got %d", n)
	}
	clock = clock.Add(5*time.Minute + time.Second)
	f.Observe(blocked)
	if n != 2 {
		t.Fatalf("expected a second decision after the backoff, got %d", n)
	}
	clock = clock.Add(15*time.Minute + time.Second)
	f.Observe(blocked)
	if n != 2 || !decided(j, ActEscalate) {
		t.Fatalf("third attempt should escalate, not ask the brain again (n=%d)", n)
	}
	clock = clock.Add(10 * time.Minute) // still triggering, within the quiet window
	f.Observe(blocked)
	if n != 2 {
		t.Fatalf("an escalated incident stays with the operator, got %d", n)
	}
	// Progress ends it; a new block is a new incident.
	f.Observe(journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "report_status", "status": "working"}})
	f.Observe(blocked)
	if n != 3 {
		t.Fatalf("progress should end the incident so a new block is decided on, got %d", n)
	}
}

func decided(j journal.Log, action string) bool {
	for _, r := range j.Records() {
		if m, ok := r.Data.(map[string]any); ok && m["event"] == "facilitator_decision" && m["action"] == action {
			return true
		}
	}
	return false
}

// scriptBrain answers with a fixed sequence of decisions.
type scriptBrain struct {
	ds []Decision
	i  *int
}

func (s scriptBrain) Decide(context.Context, Incident) (Decision, error) {
	d := s.ds[*s.i]
	*s.i++
	return d, nil
}

// The brain can't send the same thing twice, hand off to an agent that isn't there, or interrupt the
// agent more than once per incident.
func TestPolicy_NoRepeatsNoGhostsOneInterruption(t *testing.T) {
	j := journal.NewMemory()
	b := bus.New(j)
	var i int
	f := New(b, RosterFunc(func() []Agent { return roster }), scriptBrain{i: &i, ds: []Decision{
		{Action: ActHint, Message: "The build fails on a missing header: install libfoo-dev."},
		{Action: ActHint, Message: "the build fails on a missing header: install   libfoo-dev."}, // rephrased repeat
		{Action: ActHandoff, To: "ghost", Message: "take it"},
	}})
	f.sync = true
	f.maxTries = 3
	f.backoff = []time.Duration{0}
	inbox, _ := b.Subscribe("linbot")
	blocked := journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "report_status", "status": "blocked", "detail": "build fails"}}
	f.Observe(blocked)
	f.Observe(blocked)
	f.Observe(blocked)
	var got []bus.Message
	for len(got) < 5 {
		select {
		case m := <-inbox:
			got = append(got, m)
			continue
		case <-time.After(100 * time.Millisecond):
		}
		break
	}
	if len(got) != 1 || got[0].NoWake {
		t.Fatalf("want exactly one (waking) hint, got %+v", got)
	}
}

// The brief carries what the agent actually did and got back, and what was already tried.
func TestIncidentBrief(t *testing.T) {
	var brief Incident
	f := New(bus.New(journal.NewMemory()), RosterFunc(func() []Agent { return roster }), briefBrain{&brief})
	f.sync = true
	f.Facts = func(string) []string { return []string{"task: fix the build"} }
	use := journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot",
		Data: agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Bash", Input: map[string]any{"command": "make"}}}}
	res := journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot",
		Data: agent.Event{Type: agent.EventToolResult, Tool: &agent.ToolCall{Name: "Bash", Result: "error: foo.h: No such file"}}}
	for k := 0; k < 3; k++ {
		f.Observe(use)
		f.Observe(res)
	}
	if brief.Kind != TriggerLoop || len(brief.Steps) == 0 || !strings.Contains(brief.Steps[0].Result, "foo.h") || len(brief.Facts) != 1 {
		t.Fatalf("brief = %+v", brief)
	}
	p := brief.Prompt()
	for _, want := range []string{"foo.h: No such file", "task: fix the build", `"action"`} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
}

type briefBrain struct{ got *Incident }

func (b briefBrain) Decide(_ context.Context, inc Incident) (Decision, error) {
	*b.got = inc
	return Decision{Action: ActWait}, nil
}

func TestParseDecisionAndFallback(t *testing.T) {
	d, err := ParseDecision("Sure.\n```json\n{\"action\":\"unblock\",\"message\":\"you wait on an approval\",\"reason\":\"pending\"}\n```")
	if err != nil || d.Action != ActUnblock || d.Message != "you wait on an approval" {
		t.Fatalf("parse = %+v, %v", d, err)
	}
	if _, err := ParseDecision(`{"action":"dance"}`); err == nil {
		t.Fatal("unknown action accepted")
	}
	l := LLMBrain{Ask: func(context.Context, string) (string, error) { return "no json here", nil }, Fallback: RuleBrain{}}
	d, err = l.Decide(context.Background(), Incident{Agent: "solo", Kind: TriggerBlocked, Detail: "x", Attempt: 1, Roster: []Agent{{ID: "solo"}}})
	if err != nil || d.Action != ActEscalate {
		t.Fatalf("fallback = %+v, %v", d, err)
	}
}

// Reading many *different* files is not a loop — only the same action repeated is. (Regression:
// remote agents used to lose tool args, making every Read look identical.)
func TestObserve_DifferentFilesAreNotALoop(t *testing.T) {
	var n int
	f := countingFacilitator(&n)
	for _, path := range []string{"a.go", "b.go", "c.go", "d.go"} {
		f.Observe(journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot",
			Data: agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Read", Input: map[string]any{"file_path": path}}}})
	}
	if n != 0 {
		t.Fatalf("reading distinct files should not trip the loop detector, got %d nudges", n)
	}
}

// Regression for the live incident: an operator away from the keyboard let three commit approvals
// expire, the broker failed closed each time, and the agent re-requested the same commit — which
// looked like "the same step over and over" and drew a nudge plus a wasted fresh-look session. An
// approval that nobody answered resets the window: the retry it caused isn't the agent's repetition.
func TestObserve_UnansweredGateResetsLoopWindow(t *testing.T) {
	var n int
	f := countingFacilitator(&n)

	commit := journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot", Data: agent.Event{
		Type: agent.EventToolUse,
		Tool: &agent.ToolCall{Name: "mcp__avairy__request_commit", Input: map[string]any{"message": "fix: the thing"}},
	}}
	timedOut := journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "approval_resolved", "kind": "git_mutate", "decision": "timeout"}}

	for range 4 {
		f.Observe(commit)
		f.Observe(timedOut)
	}
	if n != 0 {
		t.Fatalf("re-requests caused by unanswered gates must not read as a loop, got %d nudges", n)
	}

	// An operator who actually denies is a different story: the agent re-asking for a verdict it
	// already got is worth flagging, so the window still accumulates.
	denied := journal.Record{Kind: journal.KindSystem, Actor: "linbot",
		Data: map[string]any{"event": "approval_resolved", "kind": "git_mutate", "decision": "deny"}}
	for range 3 {
		f.Observe(commit)
		f.Observe(denied)
	}
	if n != 1 {
		t.Fatalf("re-requesting a denied commit should still trip the loop detector, got %d nudges", n)
	}
}

// The commit path journals its own timeout record; it resets the window the same way.
func TestObserve_CommitTimeoutResetsLoopWindow(t *testing.T) {
	var n int
	f := countingFacilitator(&n)
	for range 4 {
		f.Observe(journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot", Data: agent.Event{
			Type: agent.EventToolUse,
			Tool: &agent.ToolCall{Name: "mcp__avairy__request_commit", Input: map[string]any{"message": "fix: the thing"}},
		}})
		f.Observe(journal.Record{Kind: journal.KindSystem, Actor: "linbot",
			Data: map[string]any{"event": "commit_timeout", "message": "fix: the thing"}})
	}
	if n != 0 {
		t.Fatalf("commit timeouts must not read as a loop, got %d nudges", n)
	}
}

// Three different commits back to back are three actions, not one repeated: the loop signature
// keys on the commit's subject line, so a distinct message is a distinct step.
func TestLoop_DistinctCommitsAreNotALoop(t *testing.T) {
	commit := func(msg string) agent.Event {
		return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{
			Name: "mcp__avairy__request_commit", Input: map[string]any{"message": msg},
		}}
	}
	distinct := []agent.Event{
		commit("build/kernel: add WASMOS_WARP_RUNTIME_LOAD_AOT\n\nbody"),
		commit("warp/shmem: fix the linmem window frame lifecycle\n\nbody"),
		commit("warp: identify the linmem block correctly\n\nbody"),
	}
	if n := loopFires(distinct); n != 0 {
		t.Fatalf("three distinct commits should not trip the loop detector, fired %d", n)
	}
	same := commit("fix: same subject\n\nbody")
	if n := loopFires([]agent.Event{same, same, same}); n != 1 {
		t.Fatalf("the same commit re-requested three times is still a loop, fired %d", n)
	}
}

// loopFires reports how many loop triggers a sequence of agent events produces (via a counting
// nudger; cooldown dedups repeats, so a single detected loop is 1).
func loopFires(events []agent.Event) int {
	var n int
	f := countingFacilitator(&n)
	for _, ev := range events {
		f.Observe(journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot", Data: ev})
	}
	return n
}

func toolEv(cmd string) agent.Event {
	return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Bash", Input: map[string]any{"command": cmd}}}
}

// Cycle detection: A↔B oscillation and interleaved-reasoning retries are loops; two rounds are not.
func TestLoop_CycleDetection(t *testing.T) {
	a, bb, text := toolEv("make"), toolEv("test"), agent.Event{Type: agent.EventText, Text: "thinking…"}

	if n := loopFires([]agent.Event{a, bb, a, bb, a, bb}); n != 1 { // A↔B ×3
		t.Fatalf("A↔B oscillation should be a loop, fired %d", n)
	}
	if n := loopFires([]agent.Event{a, text, a, text, a}); n != 1 { // retries with reasoning between
		t.Fatalf("interleaved retries should be a loop, fired %d", n)
	}
	if n := loopFires([]agent.Event{a, a, a}); n != 1 { // classic back-to-back
		t.Fatalf("repeated step should be a loop, fired %d", n)
	}
	if n := loopFires([]agent.Event{a, bb, a, bb}); n != 0 { // only two rounds — normal iteration
		t.Fatalf("two edit/test rounds should NOT be a loop, fired %d", n)
	}
	if n := loopFires([]agent.Event{toolEv("a"), toolEv("b"), toolEv("c"), toolEv("d")}); n != 0 {
		t.Fatalf("distinct actions should not be a loop, fired %d", n)
	}
}

// Editing the same file several times in a row is building up a change — progress, not a loop. The
// loop signature can't see edit *content* (remote agents don't even journal old/new strings), so
// three consecutive Edits to one file look identical; they must NOT trip the detector and fire a
// spurious fresh-look. A genuine edit↔test oscillation that never resolves IS still a loop.
func TestLoop_RepeatedFileEditsAreNotALoop(t *testing.T) {
	edit := func(path string) agent.Event {
		return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Edit", Input: map[string]any{"file_path": path}}}
	}
	e := edit("buffers.c")
	if n := loopFires([]agent.Event{e, e, e}); n != 0 {
		t.Fatalf("three edits to the same file is progress, not a loop; fired %d", n)
	}
	if n := loopFires([]agent.Event{e, e, e, e, e, e}); n != 0 {
		t.Fatalf("repeated same-file edits must never trip the loop detector; fired %d", n)
	}
	// But edit ↔ test oscillation that never converges is still a loop.
	if n := loopFires([]agent.Event{e, toolEv("make test"), e, toolEv("make test"), e, toolEv("make test")}); n != 1 {
		t.Fatalf("edit↔test oscillation should still be a loop; fired %d", n)
	}
}

// codex edits arrive as `fileChange` items (a distinct tool name) whose payload is a `changes`
// array. They must be treated like any other edit: distinct fileChanges are progress, not a loop.
func TestLoop_CodexFileChangesAreNotALoop(t *testing.T) {
	fc := func(path, diff string) agent.Event {
		return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "fileChange",
			Input: map[string]any{"type": "fileChange", "changes": []any{
				map[string]any{"path": path, "kind": "update", "diff": diff},
			}}}}
	}
	// Distinct edits to distinct files — clearly progress.
	seq := []agent.Event{fc("a.c", "-1\n+2"), fc("b.c", "-3\n+4"), fc("c.c", "-5\n+6")}
	if n := loopFires(seq); n != 0 {
		t.Fatalf("three distinct fileChanges are progress, not a loop; fired %d", n)
	}
	// Even repeated edits to the same file are progress (each is a new change), like Edit.
	same := fc("a.c", "-1\n+2")
	if n := loopFires([]agent.Event{same, same, same, same}); n != 0 {
		t.Fatalf("repeated fileChanges to one file must not trip the loop detector; fired %d", n)
	}
}

// Edit ↔ read ↔ edit on one file, where each edit changes *different* content, is iteration — not a
// loop. The signature folds in the edit's content (and a read's offset) so it isn't seen as an A↔B
// cycle. Re-applying the identical edit against a failing build still is a loop; re-reading a file
// (polling) is NOT (see below).
func TestLoop_ContentAwareEditReadIsNotALoop(t *testing.T) {
	f := "CMakeLists.txt"
	edit := func(oldS, newS string) agent.Event {
		return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Edit",
			Input: map[string]any{"file_path": f, "old_string": oldS, "new_string": newS}}}
	}
	read := func(offset int) agent.Event {
		return agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Read",
			Input: map[string]any{"file_path": f, "offset": offset}}}
	}
	// distinct edits, each verified by re-reading the (same) file — progress, not a loop.
	if n := loopFires([]agent.Event{edit("a", "A"), read(0), edit("b", "B"), read(0), edit("c", "C"), read(0)}); n != 0 {
		t.Fatalf("distinct edits interleaved with reads should not be a loop, fired %d", n)
	}
	// re-reading the same file repeatedly is polling (e.g. waiting for a build-output file), NOT a
	// loop — reads are read-only and the content changes underneath.
	if n := loopFires([]agent.Event{read(0), read(0), read(0), read(0)}); n != 0 {
		t.Fatalf("re-reading a file (polling) must not trip the loop detector, fired %d", n)
	}
	// the same edit re-applied against a failing build is still a loop.
	same, build := edit("x", "X"), toolEv("cmake --build build")
	if n := loopFires([]agent.Event{same, build, same, build, same, build}); n != 1 {
		t.Fatalf("identical edit↔build oscillation should still be a loop, fired %d", n)
	}
}

// The reported false positive: an agent polling a build-output file (repeated whole-file reads,
// interspersed with reasoning) is waiting, not stuck — the facilitator must NOT nudge it. But a
// read that oscillates with real work (read↔build↔read↔build making no progress) still is a loop.
func TestLoop_PollingReadsAreNotALoop(t *testing.T) {
	poll := agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Read",
		Input: map[string]any{"file_path": "/tmp/task/build.output"}}} // whole-file, no offset
	if n := loopFires([]agent.Event{poll, poll, poll, poll, poll}); n != 0 {
		t.Fatalf("polling a build-output file must not fire; fired %d", n)
	}
	// read↔build oscillation with no progress is still a genuine loop.
	build := toolEv("cmake --build build")
	if n := loopFires([]agent.Event{poll, build, poll, build, poll, build}); n != 1 {
		t.Fatalf("read↔build oscillation should still be a loop; fired %d", n)
	}
}

// Circling detection (#14a): an agent churning the same few actions in no fixed order has no
// period (so the cycle detector stays silent), but introduces no new action for a stretch → a loop.
func TestLoop_CirclingDetection(t *testing.T) {
	a, b, c := toolEv("a"), toolEv("b"), toolEv("c")
	// a b c b a c c a b — no period-≤4 ×3 repeat, but nothing new after the first three → circling.
	if n := loopFires([]agent.Event{a, b, c, b, a, c, c, a, b}); n != 1 {
		t.Fatalf("aperiodic circling should fire once, fired %d", n)
	}
	// Progress: a brand-new action every few steps keeps resetting the novelty counter — not a loop.
	d, e, ff := toolEv("d"), toolEv("e"), toolEv("f")
	if n := loopFires([]agent.Event{a, b, a, b, c, a, b, d, a, b, e, ff}); n != 0 {
		t.Fatalf("introducing new actions is progress, should NOT fire, fired %d", n)
	}
}

// On a detected loop, the facilitator runs a fresh look and delivers its answer to the agent.
// Loop detection fires only after loopN identical consecutive steps.
func TestObserve_LoopDetection(t *testing.T) {
	j := journal.NewMemory()
	b := bus.New(j)
	f := New(b, RosterFunc(func() []Agent { return roster }), RuleBrain{})
	inbox, _ := b.Subscribe("linbot")

	rec := journal.Record{Kind: journal.KindAgentEvent, Actor: "linbot",
		Data: agent.Event{Type: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Bash", Input: map[string]any{"command": "make"}}}}
	f.Observe(rec) // 1
	f.Observe(rec) // 2 — no trigger yet
	select {
	case <-inbox:
		t.Fatal("loop fired too early")
	case <-time.After(50 * time.Millisecond):
	}
	f.Observe(rec) // 3 — loop!
	select {
	case m := <-inbox:
		if !strings.Contains(m.Body, "repeated") {
			t.Fatalf("unexpected: %q", m.Body)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a loop nudge")
	}
}
