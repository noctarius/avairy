package operator

import (
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"avairy/internal/control"
	"avairy/internal/journal"
)

// Operator access: invite links that hand a browser its own operator client cert, the list of
// issued certs and invites, and revocation. Core-wide (not per project): every project's operator
// server shares one Access.
const (
	PathOperators = "/operator/operators"        // GET: issued certs + invites
	PathInvites   = "/operator/invites"          // POST {name, expires}: new invite link
	PathRevoke    = "/operator/operators/revoke" // POST {target}: revoke by name, serial or invite id
	PathRegister  = "/operator/operators"        // POST {name, serial, expires, role}: record a cert minted by the CLI
	PathRole      = "/operator/operators/role"   // POST {name, role}: a user's default role
	PathGrant     = "/operator/operators/grant"  // POST {name, project, role}: a user's role in one project ("" → remove)
	PathJoin      = "/operator/join/"            // GET <token>: the install page (no auth: the token is the credential)
)

// DefaultInviteTTL is how long an invite link stays open when no expiry is given.
const DefaultInviteTTL = 24 * time.Hour

// ErrInvitesOff is returned when core can't issue browser certs (it isn't serving its own TLS).
var ErrInvitesOff = errors.New("invite links need core running with --tls-auto (it issues certs from its own CA)")

//go:embed web/join.html
var joinHTML []byte

// Access holds the operator cert registry and, when core serves TLS from its own CA, what invite
// links need: the CA to mint certs and the https URL links point at.
type Access struct {
	Registry *control.OperatorRegistry
	Journal  journal.Log // core-wide audit trail (nil → not recorded)

	mu      sync.RWMutex
	ca      *control.CA
	baseURL string
}

// NewAccess wraps a registry.
func NewAccess(reg *control.OperatorRegistry, j journal.Log) *Access {
	return &Access{Registry: reg, Journal: j}
}

// EnableInvites lets Access issue invite links pointing at baseURL (core's advertised https URL).
// ca mints the certs those links hand out; nil when only creating links (the CLI with no core
// running — core mints when the link is opened).
func (a *Access) EnableInvites(ca *control.CA, baseURL string) {
	a.mu.Lock()
	a.ca, a.baseURL = ca, strings.TrimRight(baseURL, "/")
	a.mu.Unlock()
}

func (a *Access) state() (*control.CA, string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ca, a.baseURL
}

// certAllowed reports whether a verified operator cert may authenticate (not revoked).
func (a *Access) certAllowed(r *http.Request) (ok, presented bool) {
	if r.TLS == nil {
		return false, false
	}
	for _, chain := range r.TLS.VerifiedChains {
		if len(chain) == 0 || control.OperatorIDFromCert(chain[0]) == "" {
			continue
		}
		if a == nil || a.Registry == nil || a.Registry.Allowed(chain[0]) {
			return true, true
		}
		return false, true
	}
	return false, false
}

func (a *Access) audit(by, event string, data map[string]any) {
	if a.Journal == nil {
		return
	}
	data["event"], data["by"] = event, by
	a.Journal.Append(journal.KindSystem, "human", data)
}

// InviteRequest describes an invite link to create.
type InviteRequest struct {
	Name    string            `json:"name"`
	Expires string            `json:"expires,omitempty"` // Go duration; "" → DefaultInviteTTL
	Role    string            `json:"role,omitempty"`    // "" → keep an existing user's roles (new user: operator)
	Grants  map[string]string `json:"grants,omitempty"`  // project → role
}

// InviteResult is a freshly created invite link.
type InviteResult struct {
	URL     string    `json:"url"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Expires time.Time `json:"expires"`
}

// AccessAPI manages operator access, served by a running core (*Client) or, with none running, on
// the registry directly (*Access, acting as the owner).
type AccessAPI interface {
	InviteOperator(req InviteRequest) (InviteResult, error)
	ListOperators() (control.OperatorList, error)
	RevokeOperator(target string) ([]string, error)
	RegisterOperatorCert(name, serial string, expires time.Time, role string) error
	SetOperatorRole(name, role string) error
	GrantOperator(name, project, role string) error
}

// RegisterOperatorCert records a cert minted outside an invite (`avairy core add-operator`).
func (a *Access) RegisterOperatorCert(name, serial string, expires time.Time, role string) error {
	return a.registerBy(OwnerName, name, serial, expires, role)
}

func (a *Access) registerBy(by, name, serial string, expires time.Time, role string) error {
	if err := a.Registry.Register(name, serial, expires, role); err != nil {
		return err
	}
	a.audit(by, "operator_cert_issued", map[string]any{"name": name, "serial": serial, "source": "add-operator", "role": role})
	return nil
}

// InviteOperator creates an invite link.
func (a *Access) InviteOperator(req InviteRequest) (InviteResult, error) {
	return a.inviteBy(OwnerName, req)
}

func (a *Access) inviteBy(by string, req InviteRequest) (InviteResult, error) {
	_, base := a.state()
	if base == "" {
		return InviteResult{}, ErrInvitesOff
	}
	ttl := DefaultInviteTTL
	if req.Expires != "" {
		d, err := time.ParseDuration(req.Expires)
		if err != nil {
			return InviteResult{}, fmt.Errorf("bad expiry: %w", err)
		}
		ttl = d
	}
	token, inv, err := a.Registry.Invite(req.Name, ttl, req.Role, req.Grants)
	if err != nil {
		return InviteResult{}, err
	}
	a.audit(by, "operator_invited", map[string]any{"name": req.Name, "invite": inv.ID, "expires": inv.Expires, "role": req.Role, "grants": req.Grants})
	return InviteResult{URL: base + PathJoin + token, ID: inv.ID, Name: req.Name, Expires: inv.Expires}, nil
}

// ListOperators lists users, issued certs and invites.
func (a *Access) ListOperators() (control.OperatorList, error) {
	return a.Registry.List(), nil
}

// RevokeOperator revokes every cert/invite matching target (name, serial or invite id).
func (a *Access) RevokeOperator(target string) ([]string, error) {
	return a.revokeBy(OwnerName, target)
}

func (a *Access) revokeBy(by, target string) ([]string, error) {
	out, err := a.Registry.Revoke(target)
	if err == nil {
		a.audit(by, "operator_revoked", map[string]any{"target": target, "revoked": out})
	}
	return out, err
}

// SetOperatorRole sets a user's default role.
func (a *Access) SetOperatorRole(name, role string) error {
	return a.setRoleBy(OwnerName, name, role)
}

func (a *Access) setRoleBy(by, name, role string) error {
	if err := a.Registry.SetRole(name, role); err != nil {
		return err
	}
	a.audit(by, "operator_role_set", map[string]any{"name": name, "role": role})
	return nil
}

// GrantOperator sets a user's role in one project (role "" removes it: back to their default).
func (a *Access) GrantOperator(name, project, role string) error {
	return a.grantBy(OwnerName, name, project, role)
}

func (a *Access) grantBy(by, name, project, role string) error {
	if err := a.Registry.Grant(name, project, role); err != nil {
		return err
	}
	a.audit(by, "operator_grant_set", map[string]any{"name": name, "project": project, "role": role})
	return nil
}

func (s *Server) registerAccessRoutes(mux *http.ServeMux) {
	a := s.svc.Access
	if a == nil {
		return
	}
	// Managing operators needs operators.manage (a workspace permission).
	manage := func(h func(w http.ResponseWriter, r *http.Request, by string)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request) {
			if !s.require(w, r, PermOperators, "") {
				return
			}
			h(w, r, principalFrom(r.Context()).Name)
		})
	}
	fail := func(w http.ResponseWriter, err error) {
		switch {
		case errors.Is(err, ErrInvitesOff):
			http.Error(w, err.Error(), http.StatusNotImplemented)
		case errors.Is(err, control.ErrNoMatch):
			http.Error(w, err.Error(), http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}
	mux.HandleFunc("GET "+PathOperators, manage(func(w http.ResponseWriter, r *http.Request, _ string) {
		l, _ := a.ListOperators()
		writeJSON(w, l)
	}))
	mux.HandleFunc("POST "+PathInvites, manage(func(w http.ResponseWriter, r *http.Request, by string) {
		var req InviteRequest
		if !readJSON(w, r, &req) {
			return
		}
		res, err := a.inviteBy(by, req)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, res)
	}))
	mux.HandleFunc("POST "+PathRegister, manage(func(w http.ResponseWriter, r *http.Request, by string) {
		var req struct {
			Name    string    `json:"name"`
			Serial  string    `json:"serial"`
			Expires time.Time `json:"expires"`
			Role    string    `json:"role"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Name == "" || req.Serial == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := a.registerBy(by, req.Name, req.Serial, req.Expires, req.Role); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST "+PathRevoke, manage(func(w http.ResponseWriter, r *http.Request, by string) {
		var req struct {
			Target string `json:"target"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		out, err := a.revokeBy(by, req.Target)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"revoked": out})
	}))
	mux.HandleFunc("POST "+PathRole, manage(func(w http.ResponseWriter, r *http.Request, by string) {
		var req struct {
			Name string `json:"name"`
			Role string `json:"role"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if err := a.setRoleBy(by, req.Name, req.Role); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST "+PathGrant, manage(func(w http.ResponseWriter, r *http.Request, by string) {
		var req struct {
			Name    string `json:"name"`
			Project string `json:"project"`
			Role    string `json:"role"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if err := a.grantBy(by, req.Name, req.Project, req.Role); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// The install page and its calls: no operator auth — the invite token in the path is the
	// credential, and it only ever yields a cert for the invite's own name.
	mux.HandleFunc("GET "+PathJoin+"{token}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = w.Write(joinHTML)
	})
	mux.HandleFunc("GET "+PathJoin+"{token}/status", func(w http.ResponseWriter, r *http.Request) {
		// Close the connection after answering, so the next poll is a new TLS handshake — the one
		// where a browser that just imported the cert presents it.
		w.Header().Set("Connection", "close")
		w.Header().Set("Cache-Control", "no-store")
		inv, err := a.Registry.LookupInvite(r.PathValue("token"))
		if errors.Is(err, control.ErrInviteUnknown) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		installed := false
		if ok, _ := a.certAllowed(r); ok && inv.Serial != "" {
			for _, chain := range r.TLS.VerifiedChains {
				if len(chain) > 0 && control.SerialHex(chain[0]) == inv.Serial {
					installed = true
				}
			}
		}
		if installed {
			inv, _ = a.Registry.LookupInvite(r.PathValue("token")) // certAllowed just used it up
		}
		ca, _ := a.state()
		writeJSON(w, map[string]any{
			"name": inv.Name, "state": inv.State(time.Now()), "expires": inv.Expires,
			"installed": installed, "issued": inv.Serial != "", "tls": r.TLS != nil, "canIssue": ca != nil, "console": s.web,
		})
	})
	mux.HandleFunc("POST "+PathJoin+"{token}/cert", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Connection", "close") // the page's next status poll then starts a new handshake
		ca, _ := a.state()
		if ca == nil {
			http.Error(w, ErrInvitesOff.Error(), http.StatusNotImplemented)
			return
		}
		if r.TLS == nil {
			http.Error(w, "open the invite link over https", http.StatusBadRequest)
			return
		}
		password := RandomToken()[:12]
		p12, oc, err := a.Registry.IssueForInvite(ca, r.PathValue("token"), password)
		switch {
		case errors.Is(err, control.ErrInviteUnknown):
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		case errors.Is(err, control.ErrInviteUsed), errors.Is(err, control.ErrInviteExpired), errors.Is(err, control.ErrInviteRevoked):
			http.Error(w, err.Error(), http.StatusGone)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.audit(oc.Name, "operator_cert_issued", map[string]any{"name": oc.Name, "serial": oc.Serial, "invite": oc.Invite})
		writeJSON(w, map[string]any{
			"name": oc.Name, "serial": oc.Serial, "expires": oc.Expires, "password": password,
			"filename": "avairy-" + oc.Name + ".p12", "p12": base64.StdEncoding.EncodeToString(p12),
		})
	})
	mux.HandleFunc("GET "+PathJoin+"{token}/ca.crt", func(w http.ResponseWriter, r *http.Request) {
		ca, _ := a.state()
		if _, err := a.Registry.LookupInvite(r.PathValue("token")); ca == nil || errors.Is(err, control.ErrInviteUnknown) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="avairy-ca.crt"`)
		_, _ = w.Write(ca.CertPEM())
	})
}

// --- client ---

// InviteOperator asks core for an invite link.
func (c *Client) InviteOperator(req InviteRequest) (InviteResult, error) {
	var out InviteResult
	err := c.post(PathInvites, req, &out)
	return out, err
}

// ListOperators lists core's users, issued operator certs and invites.
func (c *Client) ListOperators() (control.OperatorList, error) {
	var out control.OperatorList
	err := c.get(PathOperators, &out)
	return out, err
}

// RevokeOperator revokes operator certs/invites matching target.
func (c *Client) RevokeOperator(target string) ([]string, error) {
	var out struct {
		Revoked []string `json:"revoked"`
	}
	err := c.post(PathRevoke, map[string]string{"target": target}, &out)
	return out.Revoked, err
}

// RegisterOperatorCert records a CLI-minted operator cert with core.
func (c *Client) RegisterOperatorCert(name, serial string, expires time.Time, role string) error {
	return c.post(PathRegister, map[string]any{"name": name, "serial": serial, "expires": expires, "role": role}, nil)
}

// SetOperatorRole sets a user's default role.
func (c *Client) SetOperatorRole(name, role string) error {
	return c.post(PathRole, map[string]string{"name": name, "role": role}, nil)
}

// GrantOperator sets (role "" removes) a user's role in one project.
func (c *Client) GrantOperator(name, project, role string) error {
	return c.post(PathGrant, map[string]string{"name": name, "project": project, "role": role}, nil)
}
