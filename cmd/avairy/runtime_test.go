package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
