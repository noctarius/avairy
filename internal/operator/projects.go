package operator

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"avairy/internal/journal"
	"avairy/internal/project"
)

// Project lifecycle routes (PROPOSAL-MULTI-PROJECT.md §9). Go 1.22 method+wildcard patterns:
//
//	GET    /operator/projects                  list
//	POST   /operator/projects                  create   (body: projectCreateRequest)
//	PATCH  /operator/projects/{id}             edit     (body: project.Patch)
//	POST   /operator/projects/{id}/archive     archive
//	POST   /operator/projects/{id}/unarchive   unarchive
//	DELETE /operator/projects/{id}             purge an archived project
const PathProjects = "/operator/projects"

// ProjectStore is the registry behind the project lifecycle; *project.Store implements it.
type ProjectStore interface {
	List() []project.Meta
	Get(id string) (project.Meta, bool)
	Create(project.Meta) (project.Meta, error)
	Update(id string, p project.Patch) (project.Meta, error)
	Archive(id string) (project.Meta, error)
	Unarchive(id string) (project.Meta, error)
	Delete(id string) error
}

// ErrNoProjects is returned when core wasn't wired with a project registry.
var ErrNoProjects = errors.New("project management is not available on this core")

// projectCreateRequest is the create body. Workspace is a path on the CORE machine and must be
// absolute (a remote CLI can't resolve it against core's working dir).
type projectCreateRequest struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
}

// ListProjects returns every project (active and archived).
func (s *Services) ListProjects() ([]project.Meta, error) {
	if s.Projects == nil {
		return nil, ErrNoProjects
	}
	return s.Projects.List(), nil
}

// CreateProject registers a new project. Its workspace, if any, must be an existing absolute dir on
// core. The project starts empty: nothing runs until agents are attached.
func (s *Services) CreateProject(id, name, description, workspace string) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	if workspace != "" {
		if !filepath.IsAbs(workspace) {
			return project.Meta{}, fmt.Errorf("workspace %q must be an absolute path on the core machine", workspace)
		}
		fi, err := os.Stat(workspace)
		if err != nil {
			return project.Meta{}, fmt.Errorf("workspace: %w", err)
		}
		if !fi.IsDir() {
			return project.Meta{}, fmt.Errorf("workspace %q is not a directory", workspace)
		}
	}
	m, err := s.Projects.Create(project.Meta{ID: id, Name: name, Description: description, Workspace: workspace})
	if err != nil {
		return project.Meta{}, err
	}
	s.journalProject("project_created", m, nil)
	return m, nil
}

// UpdateProject edits a project's mutable metadata (display name, description).
func (s *Services) UpdateProject(id string, p project.Patch) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	m, err := s.Projects.Update(id, p)
	if err != nil {
		return project.Meta{}, err
	}
	changed := map[string]any{}
	if p.Name != nil {
		changed["name"] = *p.Name
	}
	if p.Description != nil {
		changed["description"] = *p.Description
	}
	s.journalProject("project_updated", m, changed)
	return m, nil
}

// ArchiveProject makes a project read-only; UnarchiveProject reverses it.
func (s *Services) ArchiveProject(id string) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	m, err := s.Projects.Archive(id)
	if err != nil {
		return project.Meta{}, err
	}
	s.journalProject("project_archived", m, nil)
	return m, nil
}

// UnarchiveProject makes an archived project active again (agents are not re-attached).
func (s *Services) UnarchiveProject(id string) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	m, err := s.Projects.Unarchive(id)
	if err != nil {
		return project.Meta{}, err
	}
	s.journalProject("project_unarchived", m, nil)
	return m, nil
}

// DeleteProject permanently removes an archived project's state from core.
func (s *Services) DeleteProject(id string) error {
	if s.Projects == nil {
		return ErrNoProjects
	}
	m, _ := s.Projects.Get(id)
	if err := s.Projects.Delete(id); err != nil {
		return err
	}
	s.journalProject("project_deleted", m, nil)
	return nil
}

// journalProject records a lifecycle event so it shows up in the consoles and the audit trail.
func (s *Services) journalProject(event string, m project.Meta, changed map[string]any) {
	if s.Journal == nil {
		return
	}
	rec := map[string]any{"event": event, "project": m.ID}
	if m.Name != "" {
		rec["name"] = m.Name
	}
	if changed != nil {
		rec["changed"] = changed
	}
	s.Journal.Append(journal.KindSystem, "human", rec)
}

// --- HTTP ---

func (s *Server) registerProjectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+PathProjects, s.auth(s.handleListProjects))
	mux.HandleFunc("POST "+PathProjects, s.auth(s.handleCreateProject))
	mux.HandleFunc("PATCH "+PathProjects+"/{id}", s.auth(s.handleUpdateProject))
	mux.HandleFunc("POST "+PathProjects+"/{id}/archive", s.auth(s.handleArchiveProject))
	mux.HandleFunc("POST "+PathProjects+"/{id}/unarchive", s.auth(s.handleUnarchiveProject))
	mux.HandleFunc("DELETE "+PathProjects+"/{id}", s.auth(s.handleDeleteProject))
}

func (s *Server) handleListProjects(w http.ResponseWriter, _ *http.Request) {
	list, err := s.svc.ListProjects()
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, list)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req projectCreateRequest
	if !readJSON(w, r, &req) {
		return
	}
	m, err := s.svc.CreateProject(req.ID, req.Name, req.Description, req.Workspace)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	var p project.Patch
	if !readJSON(w, r, &p) {
		return
	}
	m, err := s.svc.UpdateProject(r.PathValue("id"), p)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleArchiveProject(w http.ResponseWriter, r *http.Request) {
	m, err := s.svc.ArchiveProject(r.PathValue("id"))
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleUnarchiveProject(w http.ResponseWriter, r *http.Request) {
	m, err := s.svc.UnarchiveProject(r.PathValue("id"))
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteProject(r.PathValue("id")); err != nil {
		writeProjectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeProjectError maps registry errors onto HTTP statuses; the message reaches the CLI verbatim.
func writeProjectError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, ErrNoProjects):
		status = http.StatusNotImplemented
	case errors.Is(err, project.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, project.ErrExists), errors.Is(err, project.ErrArchived),
		errors.Is(err, project.ErrNotArchived), errors.Is(err, project.ErrDefault):
		status = http.StatusConflict
	}
	http.Error(w, err.Error(), status)
}

// --- client ---

// NewAPIClient returns a Client for one-off API calls (e.g. the `avairy project` CLI) without
// attaching the journal stream that Connect sets up for a console.
func NewAPIClient(coreURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{base: trimBase(coreURL), token: token, http: httpClient, jrnl: journal.NewMemory(), seen: map[uint64]bool{}}
}

// ListProjects lists every project on core.
func (c *Client) ListProjects() ([]project.Meta, error) {
	var out []project.Meta
	err := c.get(PathProjects, &out)
	return out, err
}

// CreateProject registers a project; workspace must be an absolute path on the core machine.
func (c *Client) CreateProject(id, name, description, workspace string) (project.Meta, error) {
	var out project.Meta
	err := c.post(PathProjects, projectCreateRequest{ID: id, Name: name, Description: description, Workspace: workspace}, &out)
	return out, err
}

// UpdateProject edits a project's display name and/or description.
func (c *Client) UpdateProject(id string, p project.Patch) (project.Meta, error) {
	var out project.Meta
	err := c.send(http.MethodPatch, PathProjects+"/"+id, p, &out)
	return out, err
}

// ArchiveProject archives a project.
func (c *Client) ArchiveProject(id string) (project.Meta, error) {
	var out project.Meta
	err := c.post(PathProjects+"/"+id+"/archive", struct{}{}, &out)
	return out, err
}

// UnarchiveProject unarchives a project.
func (c *Client) UnarchiveProject(id string) (project.Meta, error) {
	var out project.Meta
	err := c.post(PathProjects+"/"+id+"/unarchive", struct{}{}, &out)
	return out, err
}

// DeleteProject purges an archived project.
func (c *Client) DeleteProject(id string) error {
	return c.send(http.MethodDelete, PathProjects+"/"+id, nil, nil)
}
