package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"avairy/internal/journal"
	"avairy/internal/workspace"
)

// One node enrolls into two projects; each project-scoped client syncs into its own project's hub,
// gets that project's heartbeat queue, and journals into that project only.
func TestNodeWorksInSeveralProjects(t *testing.T) {
	apiHub, webHub := workspace.NewHub(), workspace.NewHub()
	apiJ, webJ := journal.NewMemory(), journal.NewMemory()
	core := NewCore(apiHub, apiJ)
	core.SetPrimaryID("api")
	web := NewChannel("web", webHub, webJ)
	core.AddChannel(web)
	var enrolledIn []string
	core.OnEnroll = func(string, map[string]string) {
		enrolledIn = append(enrolledIn, "api")
	}
	web.OnEnroll = func(string, map[string]string) {
		enrolledIn = append(enrolledIn, "web")
	}
	srv := httptest.NewServer(core.Handler())
	defer srv.Close()

	n := NewNode(srv.URL, "linux")
	if err := n.EnrollProjects(core.CurrentToken(), "linux", nil, []string{"api", "web"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(enrolledIn, ",") != "api,web" {
		t.Fatalf("OnEnroll ran for %v, want api and web", enrolledIn)
	}
	if got := core.Nodes()[0].Projects; strings.Join(got, ",") != "api,web" {
		t.Fatalf("node projects = %v", got)
	}

	apiN, webN := n.ForProject("api"), n.ForProject("web")
	apiDir, webDir := t.TempDir(), t.TempDir()
	writeFile(t, apiDir, "server.go", "package api")
	writeFile(t, webDir, "index.html", "<html>")
	if _, err := apiN.SyncUp(apiDir); err != nil {
		t.Fatal(err)
	}
	if _, err := webN.SyncUp(webDir); err != nil {
		t.Fatal(err)
	}
	if _, ok := apiHub.Get("server.go"); !ok {
		t.Fatal("api file missing from the api hub")
	}
	if _, ok := apiHub.Get("index.html"); ok {
		t.Fatal("web file leaked into the api hub")
	}
	if _, ok := webHub.Get("index.html"); !ok {
		t.Fatal("web file missing from the web hub")
	}

	// Heartbeat queues are per project.
	web.QueueCompact("linux")
	if err := apiN.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if apiN.TakeCompact() {
		t.Fatal("web's compact delivered to the api session")
	}
	if err := webN.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if !webN.TakeCompact() {
		t.Fatal("web's compact not delivered to the web session")
	}

	// Events land in the project's own journal.
	if err := webN.PostEvents([]AgentEventReport{{AgentID: "linux", Type: "text", Text: "hello web"}}); err != nil {
		t.Fatal(err)
	}
	if !journalHas(webJ, "hello web") || journalHas(apiJ, "hello web") {
		t.Fatal("web event not confined to the web journal")
	}

	// The legacy (no-project) client talks to the primary.
	writeFile(t, apiDir, "main.go", "package main")
	if _, err := n.SyncUp(apiDir); err != nil {
		t.Fatal(err)
	}
	if _, ok := apiHub.Get("main.go"); !ok {
		t.Fatal("a client without a project should sync into the primary hub")
	}
}

func TestProjectAccessIsChecked(t *testing.T) {
	core := NewCore(workspace.NewHub(), journal.NewMemory())
	core.SetPrimaryID("api")
	core.AddChannel(NewChannel("web", workspace.NewHub(), journal.NewMemory()))
	srv := httptest.NewServer(core.Handler())
	defer srv.Close()

	if err := NewNode(srv.URL, "x").EnrollProjects(core.CurrentToken(), "linux", nil, []string{"nope"}); err == nil || !strings.Contains(err.Error(), "unknown project") {
		t.Fatalf("enroll into an unknown project err = %v", err)
	}
	n := NewNode(srv.URL, "linux")
	if err := n.EnrollProjects(core.CurrentToken(), "linux", nil, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	if err := n.ForProject("web").Heartbeat(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("heartbeat into an unattached project err = %v, want 403", err)
	}
	if err := n.ForProject("ghost").Heartbeat(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("heartbeat into an unknown project err = %v, want 404", err)
	}
}

func TestMCPProxyRoutesToProjectBus(t *testing.T) {
	var gotPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
	}))
	defer backend.Close()
	n := NewNode(backend.URL, "linux").ForProject("web")
	h, err := n.MCPProxy(backend.URL, "linux")
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(h)
	defer front.Close()
	resp, err := http.Post(front.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotPath != "/mcp/web" {
		t.Fatalf("proxied path = %q, want /mcp/web", gotPath)
	}
}

func journalHas(j *journal.Memory, text string) bool {
	for _, r := range j.Records() {
		if strings.Contains(fmt.Sprintf("%+v", r.Data), text) {
			return true
		}
	}
	return false
}

// The operator attaches/detaches a node's agent to projects at runtime; the node learns its current
// projects on every heartbeat, and its allowlist is honored.
func TestAttachDetach(t *testing.T) {
	core := NewCore(workspace.NewHub(), journal.NewMemory())
	core.SetPrimaryID("api")
	webJ := journal.NewMemory()
	web := NewChannel("web", workspace.NewHub(), webJ)
	core.AddChannel(web)
	core.AddChannel(NewChannel("docs", workspace.NewHub(), journal.NewMemory()))
	var onWeb []string
	web.OnEnroll = func(id string, _ map[string]string) {
		onWeb = append(onWeb, id)
	}
	srv := httptest.NewServer(core.Handler())
	defer srv.Close()

	legacy := NewNode(srv.URL, "old")
	if err := legacy.Enroll(core.CurrentToken(), "linux", nil); err != nil {
		t.Fatal(err)
	}
	if err := core.Attach("old", "web"); err == nil || !strings.Contains(err.Error(), "without --project") {
		t.Fatalf("attaching a single-dir node err = %v", err)
	}

	n := NewNode(srv.URL, "box")
	n.SetAllowProjects([]string{"api", "web"})
	if err := n.EnrollProjects(core.CurrentToken(), "linux", nil, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	if err := core.Attach("box", "docs"); err == nil || !strings.Contains(err.Error(), "doesn't allow") {
		t.Fatalf("attach outside the allowlist err = %v", err)
	}
	if err := core.Attach("box", "web"); err != nil {
		t.Fatal(err)
	}
	if len(onWeb) != 1 || !journalHas(webJ, "node_attached") {
		t.Fatalf("attach didn't register on web's bus (%v) or journal it", onWeb)
	}
	api := n.ForProject("api")
	if err := api.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if got, known := api.Attachments(); !known || strings.Join(got, ",") != "api,web" {
		t.Fatalf("attachments = %v (known %v), want api,web", got, known)
	}
	// The web client may now talk to web.
	if err := n.ForProject("web").Heartbeat(); err != nil {
		t.Fatalf("attached project refused: %v", err)
	}

	if err := core.Detach("box", "web"); err != nil {
		t.Fatal(err)
	}
	if err := n.ForProject("web").Heartbeat(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("detached project still reachable: %v", err)
	}
	// Removing a project's channel (archive) detaches its nodes too.
	if err := core.Attach("box", "web"); err != nil {
		t.Fatal(err)
	}
	core.RemoveChannel("web")
	if err := api.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if got, _ := api.Attachments(); strings.Join(got, ",") != "api" {
		t.Fatalf("after removing web, attachments = %v", got)
	}
}

// Core can call a node in a project and get its answer back; calls to a node that isn't live in
// the project fail at once instead of hanging.
func TestCallNode(t *testing.T) {
	core := NewCore(workspace.NewHub(), journal.NewMemory())
	core.SetPrimaryID("api")
	web := NewChannel("web", workspace.NewHub(), journal.NewMemory())
	core.AddChannel(web)
	srv := httptest.NewServer(core.Handler())
	defer srv.Close()
	n := NewNode(srv.URL, "laptop")
	if err := n.EnrollProjects(core.CurrentToken(), "darwin", nil, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	if _, err := web.CallNode(context.Background(), "laptop", NodeCall{Op: CallGitHistory}); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("call into a project the node isn't in err = %v", err)
	}

	api := n.ForProject("api")
	go func() {
		for i := 0; i < 50; i++ {
			_ = api.Heartbeat()
			for _, c := range api.TakeCalls() {
				res := NodeCallResult{ID: c.ID, Output: "log for " + c.Ref}
				if c.Op == CallGitCommit {
					res = NodeCallResult{ID: c.ID, Error: "nothing to commit"}
				}
				_ = api.PostCallResult(res)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := core.CallNode(ctx, "laptop", NodeCall{Op: CallGitHistory, Ref: "HEAD~1"})
	if err != nil || res.Output != "log for HEAD~1" {
		t.Fatalf("history call = %+v, %v", res, err)
	}
	if _, err := core.CallNode(ctx, "laptop", NodeCall{Op: CallGitCommit, Message: "x"}); err == nil || err.Error() != "nothing to commit" {
		t.Fatalf("commit call err = %v", err)
	}
}
