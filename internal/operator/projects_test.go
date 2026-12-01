package operator_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"avairy/internal/journal"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// TestProjectLifecycleOverTheWire drives create/list/edit/archive/delete through the operator API
// client, checks the registry errors surface to the caller, and that each change is journaled.
func TestProjectLifecycleOverTheWire(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := project.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	jrnl := journal.NewMemory()
	svc := &operator.Services{Journal: jrnl, Projects: store}
	svc.ProjectOpen = func(id string) bool {
		return id == "open"
	}
	ts := httptest.NewServer(operator.NewServer(svc, "sekret", false).Handler())
	defer ts.Close()
	c := operator.NewAPIClient(ts.URL, "sekret", ts.Client())

	if _, err := c.CreateProject(ctx, project.Spec{ID: "api"}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("adopting a missing dir err = %v", err)
	}
	for _, d := range []string{"api", "open"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.CreateProject(ctx, project.Spec{ID: "api", Name: "API"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateProject(ctx, project.Spec{ID: "open"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateProject(ctx, project.Spec{ID: "api"}); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("duplicate create err = %v, want a 409", err)
	}
	if _, err := c.CreateProject(ctx, project.Spec{ID: "rel", Path: "relative/dir"}); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative path err = %v, want an absolute-path error", err)
	}

	list, err := c.ListProjects()
	if err != nil || len(list) != 2 || list[0].ID != "api" || list[0].Name != "API" {
		t.Fatalf("ListProjects = %+v, %v", list, err)
	}

	desc := "REST service"
	if m, err := c.UpdateProject("api", project.Patch{Description: &desc}); err != nil || m.Description != desc {
		t.Fatalf("UpdateProject = %+v, %v", m, err)
	}
	if err := c.DeleteProject("api", false, false); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("delete of an active project err = %v, want must-be-archived", err)
	}
	if _, err := c.ArchiveProject("open"); err == nil || !strings.Contains(err.Error(), "primary project") {
		t.Fatalf("archiving the open project err = %v", err)
	}
	if _, err := c.ArchiveProject("api"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UnarchiveProject("api"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ArchiveProject("api"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteProject("api", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "api")); !os.IsNotExist(err) {
		t.Fatalf("purge left the project dir: %v", err)
	}
	if err := c.DeleteProject("api", false, false); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("second delete err = %v, want a 404", err)
	}

	var events []string
	for _, r := range jrnl.Records() {
		if m, ok := r.Data.(map[string]any); ok {
			if ev, _ := m["event"].(string); strings.HasPrefix(ev, "project_") {
				events = append(events, ev)
			}
		}
	}
	want := "project_created project_created project_updated project_archived project_unarchived project_archived project_deleted"
	if got := strings.Join(events, " "); got != want {
		t.Fatalf("journaled events = %q, want %q", got, want)
	}
}

func TestProjectsDisabled(t *testing.T) {
	ts := httptest.NewServer(operator.NewServer(&operator.Services{}, "", false).Handler())
	defer ts.Close()
	if _, err := operator.NewAPIClient(ts.URL, "", ts.Client()).ListProjects(); err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("ListProjects without a registry err = %v, want a 501", err)
	}
}
