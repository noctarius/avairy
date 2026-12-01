package operator_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"avairy/internal/journal"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// TestProjectLifecycleOverTheWire drives create/list/edit/archive/delete through the operator API
// client, checks the registry errors surface to the caller, and that each change is journaled.
func TestProjectLifecycleOverTheWire(t *testing.T) {
	store, err := project.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	jrnl := journal.NewMemory()
	svc := &operator.Services{Journal: jrnl, Projects: store}
	ts := httptest.NewServer(operator.NewServer(svc, "sekret", false).Handler())
	defer ts.Close()
	c := operator.NewAPIClient(ts.URL, "sekret", ts.Client())

	ws := t.TempDir()
	if _, err := c.CreateProject("api", "API", "", ws); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateProject("api", "", "", ""); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("duplicate create err = %v, want a 409", err)
	}
	if _, err := c.CreateProject("rel", "", "", "relative/dir"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative workspace err = %v, want an absolute-path error", err)
	}

	list, err := c.ListProjects()
	if err != nil || len(list) != 2 || list[1].ID != "api" || list[1].Workspace != ws {
		t.Fatalf("ListProjects = %+v, %v", list, err)
	}

	desc := "REST service"
	if m, err := c.UpdateProject("api", project.Patch{Description: &desc}); err != nil || m.Description != desc {
		t.Fatalf("UpdateProject = %+v, %v", m, err)
	}
	if err := c.DeleteProject("api"); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("delete of an active project err = %v, want must-be-archived", err)
	}
	if _, err := c.ArchiveProject(project.DefaultID); err == nil {
		t.Fatal("archiving the default project succeeded")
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
	if err := c.DeleteProject("api"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteProject("api"); err == nil || !strings.Contains(err.Error(), "404") {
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
	want := "project_created project_updated project_archived project_unarchived project_archived project_deleted"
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
