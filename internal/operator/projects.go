package operator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"avairy/internal/control"
	"avairy/internal/journal"
	"avairy/internal/project"
)

// Project lifecycle routes (PROPOSAL-MULTI-PROJECT.md §9). Go 1.22 method+wildcard patterns:
//
//	GET    /operator/projects                  list
//	POST   /operator/projects                  create   (body: project.Spec)
//	PATCH  /operator/projects/{id}             edit     (body: project.Patch)
//	POST   /operator/projects/{id}/archive     archive
//	POST   /operator/projects/{id}/unarchive   unarchive
//	DELETE /operator/projects/{id}[?purge=1]   delete an archived project (purge: also its dir)
//	GET    /operator/projects/{id}/export      the project as a .tar.gz (state + git bundle)
//	POST   /operator/projects/{id}/attach      attach a node's agent   (body: {"agent": "<node id>"})
//	POST   /operator/projects/{id}/detach      detach a node's agent   (body: {"agent": "<node id>"})
const PathProjects = "/operator/projects"

// ProjectStore is the registry behind the project lifecycle; *project.Store implements it.
type ProjectStore interface {
	List() []project.Meta
	Get(id string) (project.Meta, bool)
	Create(ctx context.Context, spec project.Spec) (project.Meta, error)
	Update(id string, p project.Patch) (project.Meta, error)
	Archive(id string) (project.Meta, error)
	Unarchive(id string) (project.Meta, error)
	Delete(ctx context.Context, id string, purgeDir, force bool) error
	Export(ctx context.Context, id string, w io.Writer) error
}

var (
	// ErrNoProjects is returned when core wasn't wired with a project registry.
	ErrNoProjects = errors.New("project management is not available on this core")
	// ErrProjectOpen is returned when archiving or deleting core's primary project.
	ErrProjectOpen = errors.New("project is the running core's primary project (the one its console shows and local agents work in); restart core with --project <other> first")
)

// ListProjects returns every project (active and archived).
func (s *Services) ListProjects() ([]project.Meta, error) {
	if s.Projects == nil {
		return nil, ErrNoProjects
	}
	var out []project.Meta
	for _, m := range s.Projects.List() {
		if s.can(PermView, m.ID) {
			out = append(out, m) // only the projects this principal can see
		}
	}
	return out, nil
}

// CreateProject registers a new project per spec (init / clone / adopt a subfolder / adopt an
// external path; see project.Spec). The project starts empty: nothing runs until agents are attached.
func (s *Services) CreateProject(ctx context.Context, spec project.Spec) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	m, err := s.Projects.Create(ctx, spec)
	if err != nil {
		return project.Meta{}, err
	}
	s.journalProject("project_created", m, nil)
	s.notifyProject("project_created", m)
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
	if p.Owner != nil {
		changed["owner"] = *p.Owner
	}
	s.journalProject("project_updated", m, changed)
	s.notifyProject("project_updated", m)
	return m, nil
}

// ArchiveProject makes a project read-only; UnarchiveProject reverses it.
func (s *Services) ArchiveProject(id string) (project.Meta, error) {
	if s.Projects == nil {
		return project.Meta{}, ErrNoProjects
	}
	if s.ProjectOpen != nil && s.ProjectOpen(id) {
		return project.Meta{}, ErrProjectOpen
	}
	m, err := s.Projects.Archive(id)
	if err != nil {
		return project.Meta{}, err
	}
	s.journalProject("project_archived", m, nil)
	s.notifyProject("project_archived", m)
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
	s.notifyProject("project_unarchived", m)
	return m, nil
}

// DeleteProject permanently removes an archived project's state from core; purgeDir also removes
// its project dir (never an external one, and one with unsaved work only with force).
func (s *Services) DeleteProject(id string, purgeDir, force bool) error {
	if s.Projects == nil {
		return ErrNoProjects
	}
	if s.ProjectOpen != nil && s.ProjectOpen(id) {
		return ErrProjectOpen
	}
	m, _ := s.Projects.Get(id)
	if err := s.Projects.Delete(context.Background(), id, purgeDir, force); err != nil {
		return err
	}
	s.journalProject("project_deleted", m, map[string]any{"purged_dir": purgeDir})
	s.notifyProject("project_deleted", m)
	return nil
}

// ExportProject writes project id as a gzipped tar (see project.Store.Export).
func (s *Services) ExportProject(ctx context.Context, id string, w io.Writer) error {
	if s.Projects == nil {
		return ErrNoProjects
	}
	return s.Projects.Export(ctx, id, w)
}

// ErrNoNodes is returned for attach/detach on a core that doesn't serve the node control API.
var ErrNoNodes = errors.New("attach/detach needs nodes: start core with --advertise")

// AttachProject attaches node agent agentID to project id: its agent joins the project's bus and the
// node starts a session for it.
func (s *Services) AttachProject(id, agentID string) error {
	if s.AttachAgent == nil {
		return ErrNoNodes
	}
	return s.AttachAgent(agentID, id)
}

// DetachProject detaches node agent agentID from project id: the node stops that session.
func (s *Services) DetachProject(id, agentID string) error {
	if s.DetachAgent == nil {
		return ErrNoNodes
	}
	return s.DetachAgent(agentID, id)
}

// journalProject records a lifecycle event so it shows up in the consoles and the audit trail.
func (s *Services) journalProject(event string, m project.Meta, changed map[string]any) {
	rec := map[string]any{"event": event, "project": m.ID, "by": s.who().Name}
	if m.Name != "" {
		rec["name"] = m.Name
	}
	if changed != nil {
		rec["changed"] = changed
	}
	if s.CoreJournal != nil {
		s.CoreJournal.Append(journal.KindSystem, "human", rec)
	}
	if s.Journal != nil {
		s.Journal.Append(journal.KindSystem, "human", rec)
	}
}

// notifyProject runs the ProjectChanged hook, if any.
func (s *Services) notifyProject(event string, m project.Meta) {
	if s.ProjectChanged != nil {
		s.ProjectChanged(event, m)
	}
}

// --- HTTP ---

func (s *Server) registerProjectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+PathProjects, s.auth(s.handleListProjects)) // filtered to what the caller can view
	mux.HandleFunc("POST "+PathProjects, s.auth(s.handleCreateProject))
	mux.HandleFunc("PATCH "+PathProjects+"/{id}", s.onProject(PermManage, s.handleUpdateProject))
	mux.HandleFunc("POST "+PathProjects+"/{id}/archive", s.onProject(PermManage, s.handleArchiveProject))
	mux.HandleFunc("POST "+PathProjects+"/{id}/unarchive", s.onProject(PermManage, s.handleUnarchiveProject))
	mux.HandleFunc("DELETE "+PathProjects+"/{id}", s.onProject(PermManage, s.handleDeleteProject))
	mux.HandleFunc("GET "+PathProjects+"/{id}/export", s.onProject(PermManage, s.handleExport))
	mux.HandleFunc("POST "+PathProjects+"/{id}/attach", s.onProject(PermAttach, s.handleAttach))
	mux.HandleFunc("POST "+PathProjects+"/{id}/detach", s.onProject(PermAttach, s.handleDetach))
	mux.HandleFunc("GET "+PathProjects+"/{id}/history", s.onProject(PermView, s.handleHistory))
	mux.HandleFunc("POST "+PathProjects+"/{id}/history/clear", s.onProject(PermManage, s.handleClearHistory))
}

// onProject authenticates a request and requires perm in the project named by its {id}.
func (s *Server) onProject(perm Perm, h http.HandlerFunc) http.HandlerFunc {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		if !s.require(w, r, perm, r.PathValue("id")) {
			return
		}
		h(w, r)
	})
}

// handleExport streams the project archive. Errors before the first byte become a status; a
// failure mid-stream truncates the archive (the client sees a corrupt gzip, not a silent success).
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.svc.Projects == nil {
		writeProjectError(w, ErrNoProjects)
		return
	}
	if _, ok := s.svc.Projects.Get(id); !ok {
		writeProjectError(w, fmt.Errorf("%w: %s", project.ErrNotFound, id))
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+id+".tar.gz")
	_ = s.as(r).ExportProject(r.Context(), id, w)
}

// attachRequest names the node agent to attach/detach.
type attachRequest struct {
	Agent string `json:"agent"`
}

func (s *Server) handleAttach(w http.ResponseWriter, r *http.Request) {
	var req attachRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.as(r).AttachProject(r.PathValue("id"), req.Agent); err != nil {
		writeProjectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDetach(w http.ResponseWriter, r *http.Request) {
	var req attachRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.as(r).DetachProject(r.PathValue("id"), req.Agent); err != nil {
		writeProjectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.as(r).ListProjects()
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, list)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var spec project.Spec
	if !readJSON(w, r, &spec) {
		return
	}
	if !s.require(w, r, PermCreate, "") {
		return
	}
	svc := s.as(r)
	m, err := svc.CreateProject(r.Context(), spec)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	// Whoever creates a project runs it: admin there, unless their default role already is.
	if p := svc.who(); !s.svc.Access.Can(p, PermManage, m.ID) && s.svc.Access != nil && s.svc.Access.Registry != nil {
		_ = s.svc.Access.Registry.Grant(p.Name, m.ID, control.RoleAdmin)
	}
	writeJSON(w, m)
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	var p project.Patch
	if !readJSON(w, r, &p) {
		return
	}
	m, err := s.as(r).UpdateProject(r.PathValue("id"), p)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleArchiveProject(w http.ResponseWriter, r *http.Request) {
	m, err := s.as(r).ArchiveProject(r.PathValue("id"))
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleUnarchiveProject(w http.ResponseWriter, r *http.Request) {
	m, err := s.as(r).UnarchiveProject(r.PathValue("id"))
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	purge, _ := strconv.ParseBool(r.URL.Query().Get("purge"))
	force, _ := strconv.ParseBool(r.URL.Query().Get("force"))
	if err := s.as(r).DeleteProject(r.PathValue("id"), purge, force); err != nil {
		writeProjectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeProjectError maps registry errors onto HTTP statuses; the message reaches the CLI verbatim.
func writeProjectError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, ErrNoProjects), errors.Is(err, ErrNoNodes):
		status = http.StatusNotImplemented
	case errors.Is(err, project.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, project.ErrExists), errors.Is(err, project.ErrArchived),
		errors.Is(err, project.ErrNotArchived), errors.Is(err, project.ErrOverlap), errors.Is(err, project.ErrUnsavedWork),
		errors.Is(err, ErrProjectOpen):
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

// CreateProject registers a project; spec.Path must be an absolute path on the core machine.
func (c *Client) CreateProject(_ context.Context, spec project.Spec) (project.Meta, error) {
	var out project.Meta
	err := c.post(PathProjects, spec, &out)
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

// ExportProject downloads project id's archive into w.
func (c *Client) ExportProject(_ context.Context, id string, w io.Writer) error {
	req, err := http.NewRequest(http.MethodGet, c.base+PathProjects+"/"+id+"/export", nil)
	if err != nil {
		return err
	}
	c.authHeader(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("operator %s: %s: %s", req.URL.Path, resp.Status, strings.TrimSpace(string(msg)))
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// AttachProject attaches node agent agentID to project id.
func (c *Client) AttachProject(id, agentID string) error {
	return c.post(PathProjects+"/"+id+"/attach", attachRequest{Agent: agentID}, nil)
}

// DetachProject detaches node agent agentID from project id.
func (c *Client) DetachProject(id, agentID string) error {
	return c.post(PathProjects+"/"+id+"/detach", attachRequest{Agent: agentID}, nil)
}

// DeleteProject deletes an archived project's state; purgeDir also removes its project dir.
func (c *Client) DeleteProject(id string, purgeDir, force bool) error {
	q := url.Values{}
	if purgeDir {
		q.Set("purge", "1")
	}
	if force {
		q.Set("force", "1")
	}
	path := PathProjects + "/" + id
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return c.send(http.MethodDelete, path, nil, nil)
}

// ClearResult reports a history clear: how many records were dropped and the first seq kept.
type ClearResult struct {
	Dropped  uint64 `json:"dropped"`
	KeptFrom uint64 `json:"keptFrom"`
}

// HistoryStats summarizes project id's journal on disk.
func (s *Services) HistoryStats(id string) (journal.Stats, error) {
	if s.History == nil {
		return journal.Stats{}, ErrNoProjects
	}
	return s.History(id)
}

// ClearHistory drops project id's journal history (all, or all but keep: a record count, "7d" or a
// duration), keeping its tasks and notes. Recorded as done by the principal.
func (s *Services) ClearHistory(id, keep string) (ClearResult, error) {
	if s.ClearProjectHistory == nil {
		return ClearResult{}, ErrNoProjects
	}
	res, err := s.ClearProjectHistory(id, keep, s.who().Name)
	if err == nil && s.CoreJournal != nil {
		s.CoreJournal.Append(journal.KindSystem, "human", map[string]any{"event": "history_cleared", "project": id, "by": s.who().Name, "dropped": res.Dropped})
	}
	return res, err
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	st, err := s.as(r).HistoryStats(r.PathValue("id"))
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, st)
}

func (s *Server) handleClearHistory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keep string `json:"keep"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	res, err := s.as(r).ClearHistory(r.PathValue("id"), req.Keep)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, res)
}

// HistoryStats asks core for project id's journal stats.
func (c *Client) HistoryStats(id string) (journal.Stats, error) {
	var out journal.Stats
	err := c.get(PathProjects+"/"+id+"/history", &out)
	return out, err
}

// ClearHistory asks core to clear project id's history (keep "" → all of it).
func (c *Client) ClearHistory(id, keep string) (ClearResult, error) {
	var out ClearResult
	err := c.post(PathProjects+"/"+id+"/history/clear", map[string]string{"keep": keep}, &out)
	return out, err
}
