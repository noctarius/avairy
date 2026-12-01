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

// With --max-active 1, a node working in two lazily-started projects runs one agent at a time: a
// wake in the second project waits (queued) until the first agent sleeps, then is delivered.
func TestMaxActiveQueuesWakes(t *testing.T) {
	nodeAdapter = func(string, string, gating.Decider) (agent.Adapter, error) {
		return mock.New(), nil
	}
	defer func() {
		nodeAdapter = buildAdapter
	}()

	apiJ, webJ := journal.NewMemory(), journal.NewMemory()
	core := control.NewCore(workspace.NewHub(), apiJ)
	core.SetPrimaryID("api")
	web := control.NewChannel("web", workspace.NewHub(), webJ)
	core.AddChannel(web)
	inbox := map[*control.Channel][]control.InboxMessage{}
	var mu sync.Mutex
	drain := func(ch *control.Channel) func(string) []control.InboxMessage {
		return func(string) []control.InboxMessage {
			mu.Lock()
			defer mu.Unlock()
			out := inbox[ch]
			inbox[ch] = nil
			return out
		}
	}
	core.InboxDrainer = drain(core.Channel)
	web.InboxDrainer = drain(web)
	send := func(ch *control.Channel, body string) {
		mu.Lock()
		inbox[ch] = append(inbox[ch], control.InboxMessage{ID: body, From: "human", Body: body, ToKind: "agent"})
		mu.Unlock()
	}
	srv := httptest.NewServer(core.Handler())
	defer srv.Close()

	n := control.NewNode(srv.URL, "box")
	if err := n.EnrollProjects(core.CurrentToken(), "linux", nil, []string{"api", "web"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lim := spawnLimits{lazy: true, slots: newAgentSlots(1)}
	for _, p := range []string{"api", "web"} {
		if err := spawnAgent(ctx, n.ForProject(p), "mock", "box", "", "", "", 0, "", "127.0.0.1:1/p/"+p, "", agent.SessionEphemeral, false, 1500*time.Millisecond, nil, nil, nil, lim); err != nil {
			t.Fatal(err)
		}
	}

	waitFor := func(j *journal.Memory, what string, cond func(journal.Record) bool) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			for _, r := range j.Records() {
				if cond(r) {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	event := func(name string) func(journal.Record) bool {
		return func(r journal.Record) bool {
			m, ok := r.Data.(map[string]any)
			return ok && m["event"] == name
		}
	}
	saidBack := func(text string) func(journal.Record) bool {
		return func(r journal.Record) bool {
			return r.Kind == journal.KindAgentEvent && containsText(r.Data, text)
		}
	}

	send(core.Channel, "hello api")
	waitFor(apiJ, "api's agent to answer", saidBack("hello api"))
	send(web, "hello web")
	waitFor(webJ, "web's wake to be queued", event("agent_queued"))
	for _, r := range webJ.Records() {
		if saidBack("hello web")(r) {
			t.Fatal("web's agent ran while api's held the only slot")
		}
	}
	// api's agent idles out → sleeps → frees the slot → web's queued message is delivered.
	waitFor(apiJ, "api's agent to sleep", event("agent_sleeping"))
	waitFor(webJ, "web's agent to answer once a slot freed", saidBack("hello web"))
}

func containsText(data any, text string) bool {
	return strings.Contains(fmt.Sprintf("%+v", data), text)
}
