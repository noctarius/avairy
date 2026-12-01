package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"avairy/internal/adapter/mock"
	"avairy/internal/agent"
	"avairy/internal/control"
	"avairy/internal/gating"
	"avairy/internal/journal"
	"avairy/internal/workspace"
)

// limitHarness runs one node agent ("box") in several projects of an in-process core, each session
// driven by the mock adapter, sharing one set of spawn limits.
type limitHarness struct {
	t     *testing.T
	chans map[string]*control.Channel
	jrnls map[string]*journal.Memory

	mu    sync.Mutex
	inbox map[string][]control.InboxMessage
}

func newLimitHarness(t *testing.T, idle time.Duration, lim spawnLimits, projects ...string) *limitHarness {
	t.Helper()
	nodeAdapter = func(string, string, gating.Decider) (agent.Adapter, error) {
		return mock.New(), nil
	}
	t.Cleanup(func() {
		nodeAdapter = buildAdapter
	})
	h := &limitHarness{t: t, chans: map[string]*control.Channel{}, jrnls: map[string]*journal.Memory{}, inbox: map[string][]control.InboxMessage{}}
	var core *control.Core
	for i, p := range projects {
		j := journal.NewMemory()
		var ch *control.Channel
		if i == 0 {
			core = control.NewCore(workspace.NewHub(), j)
			core.SetPrimaryID(p)
			ch = core.Channel
		} else {
			ch = control.NewChannel(p, workspace.NewHub(), j)
			core.AddChannel(ch)
		}
		ch.InboxDrainer = func(string) []control.InboxMessage {
			h.mu.Lock()
			defer h.mu.Unlock()
			out := h.inbox[p]
			h.inbox[p] = nil
			return out
		}
		h.chans[p], h.jrnls[p] = ch, j
	}
	srv := httptest.NewServer(core.Handler())
	t.Cleanup(srv.Close)
	n := control.NewNode(srv.URL, "box")
	if err := n.EnrollProjects(core.CurrentToken(), "linux", nil, projects); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, p := range projects {
		if err := spawnAgent(ctx, n.ForProject(p), "mock", "box", "", "", "", 0, "", "127.0.0.1:1/p/"+p, "", agent.SessionEphemeral, false, idle, nil, nil, nil, lim); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// send queues a message for box in project p, from sender.
func (h *limitHarness) send(p, from, body string) {
	h.mu.Lock()
	h.inbox[p] = append(h.inbox[p], control.InboxMessage{ID: body, From: from, Body: body, ToKind: "agent"})
	h.mu.Unlock()
}

// answered reports whether box's agent in project p has echoed text.
func (h *limitHarness) answered(p, text string) bool {
	for _, r := range h.jrnls[p].Records() {
		if r.Kind == journal.KindAgentEvent && strings.Contains(fmt.Sprintf("%+v", r.Data), text) {
			return true
		}
	}
	return false
}

func (h *limitHarness) hasEvent(p, event string) bool {
	for _, r := range h.jrnls[p].Records() {
		if m, ok := r.Data.(map[string]any); ok && m["event"] == event {
			return true
		}
	}
	return false
}

func (h *limitHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

// With --max-active 1, a node working in two lazily-started projects runs one agent at a time: a
// wake in the second project waits (queued) until the first agent sleeps, then is delivered.
func TestMaxActiveQueuesWakes(t *testing.T) {
	h := newLimitHarness(t, 1500*time.Millisecond, spawnLimits{lazy: true, slots: newAgentSlots(1)}, "api", "web")

	h.send("api", "human", "hello api")
	h.waitFor("api's agent to answer", func() bool {
		return h.answered("api", "hello api")
	})
	h.send("web", "human", "hello web")
	h.waitFor("web's wake to be queued", func() bool {
		return h.hasEvent("web", "agent_queued")
	})
	if h.answered("web", "hello web") {
		t.Fatal("web's agent ran while api's held the only slot")
	}
	// api's agent idles out → sleeps → frees the slot → web's queued message is delivered.
	h.waitFor("api's agent to sleep", func() bool {
		return h.hasEvent("api", "agent_sleeping")
	})
	h.waitFor("web's agent to answer once a slot freed", func() bool {
		return h.answered("web", "hello web")
	})
}

// A waiting operator message takes the next free slot ahead of agent chatter queued earlier.
func TestMaxActiveOperatorFirst(t *testing.T) {
	// api's agent must hold the only slot until both wakes are queued, so it idles out slowly.
	h := newLimitHarness(t, 3*time.Second, spawnLimits{lazy: true, slots: newAgentSlots(1)}, "api", "web", "docs")

	h.send("api", "human", "hello api")
	h.waitFor("api's agent to answer", func() bool {
		return h.answered("api", "hello api")
	})
	h.send("web", "alice", "chatter for web") // agent chatter queues first…
	h.waitFor("web's wake to be queued", func() bool {
		return h.hasEvent("web", "agent_queued")
	})
	h.send("docs", "human", "operator for docs") // …then the operator's message
	h.waitFor("docs's wake to be queued", func() bool {
		return h.hasEvent("docs", "agent_queued")
	})
	h.waitFor("docs's agent to answer first", func() bool {
		return h.answered("docs", "operator for docs")
	})
	if h.answered("web", "chatter for web") {
		t.Fatal("agent chatter got the freed slot ahead of the operator's message")
	}
	// docs's agent sleeps in turn and web's chatter is delivered after all.
	h.waitFor("web's agent to answer eventually", func() bool {
		return h.answered("web", "chatter for web")
	})
}
