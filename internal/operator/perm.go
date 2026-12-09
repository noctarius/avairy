package operator

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"avairy/internal/control"
)

// Perm is one thing an operator may do. Every operator route requires one; roles are named sets of
// them. Project-scoped permissions are checked against the project a request is for (a user's role
// there, else their default role); workspace-scoped ones against the default role.
type Perm string

const (
	PermView      Perm = "view"             // stream, state, history, search; see the project at all
	PermMessage   Perm = "message"          // send messages, react to agent messages
	PermInterrupt Perm = "interrupt"        // stop agents
	PermApprove   Perm = "approve"          // rule on gated actions
	PermResolve   Perm = "resolve"          // resolve conflicts
	PermConsult   Perm = "consult"          // open/close consult agents
	PermConfigure Perm = "agents.configure" // change an agent's model/effort, compact, clear its session
	PermCommit    Perm = "commit"           // operator commits
	PermManage    Perm = "projects.manage"  // edit, archive, unarchive, delete, export the project
	PermAttach    Perm = "projects.attach"  // attach/detach node agents to/from the project

	// Workspace-wide.
	PermCreate    Perm = "projects.create"  // create projects
	PermEnroll    Perm = "enroll"           // see / rotate the node enrollment token
	PermOperators Perm = "operators.manage" // invite, list, revoke operators; change roles
)

// workspacePerms are checked against the user's default role, not a project's.
var workspacePerms = map[Perm]bool{PermCreate: true, PermEnroll: true, PermOperators: true}

var (
	viewerPerms   = []Perm{PermView}
	operatorPerms = append(append([]Perm{}, viewerPerms...), PermMessage, PermInterrupt, PermApprove, PermResolve, PermConsult, PermConfigure, PermCommit)
	adminPerms    = append(append([]Perm{}, operatorPerms...), PermManage, PermAttach, PermCreate, PermEnroll, PermOperators)
)

// RolePerms maps each role to its permissions.
var RolePerms = map[string][]Perm{
	control.RoleNone:     nil,
	control.RoleViewer:   viewerPerms,
	control.RoleOperator: operatorPerms,
	control.RoleAdmin:    adminPerms,
}

func roleHas(role string, p Perm) bool {
	for _, q := range RolePerms[role] {
		if q == p {
			return true
		}
	}
	return false
}

// OwnerName is who the operator token acts as: whoever runs core (the attached TUI, local CLIs).
const OwnerName = "owner"

// Principal is who a request acts as.
type Principal struct {
	Name  string // cert name, or OwnerName
	Owner bool   // the operator token (or an open dev core): every permission
}

var ownerPrincipal = Principal{Name: OwnerName, Owner: true}

type principalKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// principalFrom returns the request's principal (the owner when none was set: in-process callers).
func principalFrom(ctx context.Context) Principal {
	if p, ok := ctx.Value(principalKey{}).(Principal); ok {
		return p
	}
	return ownerPrincipal
}

// Can reports whether p may do perm in project ("" or a workspace permission → the default role).
// The owner may do everything; so may a cert whose name the registry doesn't know (issued before
// users existed — they had full access then), and anyone when there's no registry.
func (a *Access) Can(p Principal, perm Perm, project string) bool {
	if p.Owner || a == nil || a.Registry == nil {
		return true
	}
	if workspacePerms[perm] {
		project = ""
	}
	role, known := a.Registry.RoleFor(p.Name, project)
	if !known {
		return true
	}
	return roleHas(role, perm)
}

// Perms lists what p may do in project (for a console to show only usable controls).
func (a *Access) Perms(p Principal, project string) []Perm {
	var out []Perm
	for _, q := range adminPerms {
		if a.Can(p, q, project) {
			out = append(out, q)
		}
	}
	return out
}

// identify authenticates a request: a verified, unrevoked operator cert → its name; the operator
// token → the owner. ok false → 401; revoked → 403.
func (s *Server) identify(r *http.Request) (p Principal, ok, revoked bool) {
	if s.token == "" {
		return ownerPrincipal, true, false // open (dev)
	}
	// mTLS (#30): a verified operator client cert authenticates without a token. Only an operator
	// cert (avairy-operator: SAN) qualifies — a node cert, though CA-signed, does not — and only
	// while it isn't revoked.
	if allowed, presented := s.svc.Access.certAllowed(r); allowed {
		for _, chain := range r.TLS.VerifiedChains {
			if len(chain) > 0 {
				if name := control.OperatorIDFromCert(chain[0]); name != "" {
					return Principal{Name: name}, true, false
				}
			}
		}
	} else if presented {
		return Principal{}, false, true
	}
	// Bearer header (API clients) OR ?token= query param — the browser's EventSource can't set
	// headers, so the web UI passes the token in the URL.
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if got == "" {
		got = r.URL.Query().Get("token")
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1 {
		return ownerPrincipal, true, false
	}
	return Principal{}, false, false
}

// auth authenticates a request and puts its principal on the context; handlers check permissions.
func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok, revoked := s.identify(r)
		switch {
		case revoked:
			http.Error(w, "operator certificate revoked", http.StatusForbidden)
			return
		case !ok:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
}

// allow authenticates a request and requires perm in this server's project.
func (s *Server) allow(perm Perm, h http.HandlerFunc) http.HandlerFunc {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		if !s.require(w, r, perm, s.svc.Project) {
			return
		}
		h(w, r)
	})
}

// require checks perm in project for the request's principal, answering 403 when it's missing.
func (s *Server) require(w http.ResponseWriter, r *http.Request, perm Perm, project string) bool {
	p := principalFrom(r.Context())
	if s.svc.Access.Can(p, perm, project) {
		return true
	}
	where := ""
	if project != "" && !workspacePerms[perm] {
		where = " in project " + project
	}
	http.Error(w, p.Name+" lacks permission "+string(perm)+where, http.StatusForbidden)
	return false
}

// as returns these services acting for the request's principal: actions are attributed to them and
// views filtered to what they may see.
func (s *Server) as(r *http.Request) *Services {
	cp := *s.svc
	cp.Principal = principalFrom(r.Context())
	return &cp
}
