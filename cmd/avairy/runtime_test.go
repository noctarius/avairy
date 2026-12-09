package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"avairy/internal/control"
	"avairy/internal/journal"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// Core runs every active project side by side, routes operator (and MCP) requests by project, and
// keeps the running set in step with the registry: create starts a project, archive stops it.
func TestRuntimesFollowTheRegistry(t *testing.T) {
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"api", "web"} {
		if err := os.Mkdir(filepath.Join(root, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Create(ctx, project.Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	rs := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", httpLog: log.New(io.Discard, "", 0)})
	defer rs.stopAll()
	api, _ := store.Get("api")
	if _, err := rs.start(api); err != nil {
		t.Fatal(err)
	}
	rs.startAll()

	srv := httptest.NewServer(rs.operatorHandler())
	defer srv.Close()
	status := func(id string) int {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+operator.PathState, nil)
		req.Header.Set("X-Avairy-Project", id)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for id, want := range map[string]int{"": 200, "api": 200, "web": 200, "docs": 404} {
		if got := status(id); got != want {
			t.Errorf("project %q: status %d, want %d", id, got, want)
		}
	}
	if !rs.isPrimary("api") || rs.isPrimary("web") {
		t.Fatal("the first project started should be the primary")
	}

	// Lifecycle through the operator surface: create starts, archive stops.
	svc := rs.get("web").svc
	if err := os.Mkdir(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProject(ctx, project.Spec{ID: "docs"}); err != nil {
		t.Fatal(err)
	}
	if got := status("docs"); got != 200 {
		t.Fatalf("created project not started: status %d", got)
	}
	if _, err := svc.ArchiveProject("docs"); err != nil {
		t.Fatal(err)
	}
	if got := status("docs"); got != 404 {
		t.Fatalf("archived project still served: status %d", got)
	}
	if _, err := svc.ArchiveProject("api"); err == nil {
		t.Fatal("archiving the primary project succeeded")
	}
}

// A gated action in one project shows up in every project's console (tagged with its project), and
// ruling on it from another project's console reaches the waiting agent.
func TestApprovalsAreVisibleFleetWide(t *testing.T) {
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"api", "web"} {
		if err := os.Mkdir(filepath.Join(root, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Create(ctx, project.Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	rs := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", httpLog: log.New(io.Discard, "", 0)})
	defer rs.stopAll()
	api, _ := store.Get("api")
	if _, err := rs.start(api); err != nil {
		t.Fatal(err)
	}
	rs.startAll()

	decided := make(chan string, 1)
	go func() {
		decided <- rs.get("web").approvals.Ask(ctx, control.Approval{AgentID: "box", Kind: "shell", Summary: "rm -rf build"})
	}()
	apiSvc := rs.get("api").svc
	var pending []control.Approval
	for i := 0; i < 200 && len(pending) == 0; i++ {
		pending = apiSvc.Approvals.Pending()
		time.Sleep(5 * time.Millisecond)
	}
	if len(pending) != 1 || !strings.HasPrefix(pending[0].ID, "web/") || pending[0].Summary != "[web] rm -rf build" {
		t.Fatalf("api console sees %+v, want the web approval tagged [web]", pending)
	}
	if !journalMentions(rs.get("api").jrnl, "approval_requested") {
		t.Fatal("approval not journaled into the api project (its console wouldn't refresh)")
	}
	apiSvc.ResolveApproval(pending[0].ID, control.DecisionAllow)
	select {
	case d := <-decided:
		if d != control.DecisionAllow {
			t.Fatalf("decision = %q, want allow", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resolving from the api console didn't reach the web agent")
	}
}

func journalMentions(j journal.Log, event string) bool {
	for _, r := range j.Records() {
		if m, ok := r.Data.(map[string]any); ok && m["event"] == event {
			return true
		}
	}
	return false
}

// A node-owned project runs on core without a project dir; while its owner is offline, git tools
// say so instead of hanging.
func TestOwnedProjectRuntime(t *testing.T) {
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m, err := store.Create(ctx, project.Spec{ID: "api", Owner: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	rs := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", controlOn: true, httpLog: log.New(io.Discard, "", 0)})
	defer rs.stopAll()
	rt, err := rs.start(m)
	if err != nil {
		t.Fatal(err)
	}
	if rt.svc.Commit == nil {
		t.Fatal("no operator commit for an owned project")
	}
	_, err = rt.svc.Commit("x", "owner")
	if err == nil || !strings.Contains(err.Error(), "laptop, which is offline") {
		t.Fatalf("commit with the owner offline err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "api")); !os.IsNotExist(err) {
		t.Fatal("an owned project got a dir on core")
	}
}

// The browser console page is served for an archived (stopped) project too, so its project tabs can
// still switch to a running one; the project's API stays 404.
func TestConsolePageForStoppedProject(t *testing.T) {
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"api", "web"} {
		if err := os.Mkdir(filepath.Join(root, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Create(ctx, project.Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	rs := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", web: true, httpLog: log.New(io.Discard, "", 0)})
	defer rs.stopAll()
	api, _ := store.Get("api")
	if _, err := rs.start(api); err != nil {
		t.Fatal(err)
	}
	rs.startAll()
	if _, err := rs.get("web").svc.ArchiveProject("web"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rs.operatorHandler())
	defer srv.Close()
	for path, want := range map[string]int{operator.PathUI + "?project=web": 200, operator.PathState + "?project=web": 404} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// Clearing a project's history drops its journal (but for what's kept) while its tasks survive, also
// across a restart, and the sequence goes on.
func TestClearHistoryKeepsState(t *testing.T) {
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := os.Mkdir(filepath.Join(root, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := store.Create(ctx, project.Spec{ID: "api"})
	if err != nil {
		t.Fatal(err)
	}
	rs := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", httpLog: log.New(io.Discard, "", 0)})
	rt, err := rs.start(m)
	if err != nil {
		t.Fatal(err)
	}
	rt.board.Post("human", "keep me", nil, nil)
	for i := 0; i < 30; i++ {
		rt.jrnl.Append(journal.KindSystem, "t", map[string]any{"i": i})
	}
	head := rt.jrnl.Head()
	res, err := rt.svc.ClearHistory("api", "5")
	if err != nil {
		t.Fatal(err)
	}
	if res.KeptFrom != head-4 || res.Dropped != head-5 {
		t.Fatalf("clear = %+v (head %d)", res, head)
	}
	st, err := rt.svc.HistoryStats("api")
	if err != nil {
		t.Fatal(err)
	}
	if st.First != head-4 || st.Head != head+1 {
		t.Fatalf("stats after clear = %+v", st)
	}
	if !journalMentions(rt.jrnl, "history_cleared") {
		t.Fatal("no history_cleared marker")
	}
	rs.stopAll()

	// Restart: the task is still there (from the snapshot), the sequence continues.
	rs2 := newRuntimes(ctx, runtimeDeps{store: store, model: "haiku", httpLog: log.New(io.Discard, "", 0)})
	defer rs2.stopAll()
	rt2, err := rs2.start(m)
	if err != nil {
		t.Fatal(err)
	}
	if tasks := rt2.board.List(); len(tasks) != 1 || tasks[0].Title != "keep me" {
		t.Fatalf("tasks after clear + restart = %+v", tasks)
	}
	if r := rt2.jrnl.Append(journal.KindSystem, "t", nil); r.Seq <= head+1 {
		t.Fatalf("seq reused after restart: %d", r.Seq)
	}
}
