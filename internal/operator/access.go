package operator

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	PathRegister  = "/operator/operators"        // POST {name, serial, expires}: record a cert minted by the CLI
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

func (a *Access) audit(event string, data map[string]any) {
	if a.Journal == nil {
		return
	}
	data["event"] = event
	a.Journal.Append(journal.KindSystem, "human", data)
}

// InviteResult is a freshly created invite link.
type InviteResult struct {
	URL     string    `json:"url"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Expires time.Time `json:"expires"`
}

// AccessAPI manages operator access, served by a running core (*Client) or, with none running, on
// the registry directly (*Access).
type AccessAPI interface {
	InviteOperator(name string, ttl time.Duration) (InviteResult, error)
	ListOperators() (control.OperatorList, error)
	RevokeOperator(target string) ([]string, error)
	RegisterOperatorCert(name, serial string, expires time.Time) error
}

// RegisterOperatorCert records a cert minted outside an invite (`avairy core add-operator`).
func (a *Access) RegisterOperatorCert(name, serial string, expires time.Time) error {
	if err := a.Registry.Register(name, serial, expires); err != nil {
		return err
	}
	a.audit("operator_cert_issued", map[string]any{"name": name, "serial": serial, "source": "add-operator"})
	return nil
}

// InviteOperator creates an invite link for name.
func (a *Access) InviteOperator(name string, ttl time.Duration) (InviteResult, error) {
	_, base := a.state()
	if base == "" {
		return InviteResult{}, ErrInvitesOff
	}
	if ttl == 0 {
		ttl = DefaultInviteTTL
	}
	token, inv, err := a.Registry.Invite(name, ttl)
	if err != nil {
		return InviteResult{}, err
	}
	a.audit("operator_invited", map[string]any{"name": name, "invite": inv.ID, "expires": inv.Expires})
	return InviteResult{URL: base + PathJoin + token, ID: inv.ID, Name: name, Expires: inv.Expires}, nil
}

// ListOperators lists issued certs and invites.
func (a *Access) ListOperators() (control.OperatorList, error) {
	return a.Registry.List(), nil
}

// RevokeOperator revokes every cert/invite matching target (name, serial or invite id).
func (a *Access) RevokeOperator(target string) ([]string, error) {
	out, err := a.Registry.Revoke(target)
	if err == nil {
		a.audit("operator_revoked", map[string]any{"target": target, "revoked": out})
	}
	return out, err
}

func (s *Server) registerAccessRoutes(mux *http.ServeMux) {
	a := s.svc.Access
	if a == nil {
		return
	}
	mux.HandleFunc("GET "+PathOperators, s.auth(func(w http.ResponseWriter, r *http.Request) {
		l, _ := a.ListOperators()
		writeJSON(w, l)
	}))
	mux.HandleFunc("POST "+PathInvites, s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name    string `json:"name"`
			Expires string `json:"expires"` // Go duration; "" → default
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ttl time.Duration
		if req.Expires != "" {
			d, err := time.ParseDuration(req.Expires)
			if err != nil {
				http.Error(w, "bad expires: "+err.Error(), http.StatusBadRequest)
				return
			}
			ttl = d
		}
		res, err := a.InviteOperator(req.Name, ttl)
		if errors.Is(err, ErrInvitesOff) {
			http.Error(w, err.Error(), http.StatusNotImplemented)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, res)
	}))
	mux.HandleFunc("POST "+PathRegister, s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name    string    `json:"name"`
			Serial  string    `json:"serial"`
			Expires time.Time `json:"expires"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" || req.Serial == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := a.RegisterOperatorCert(req.Name, req.Serial, req.Expires); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST "+PathRevoke, s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target string `json:"target"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Target == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		out, err := a.RevokeOperator(req.Target)
		if errors.Is(err, control.ErrNoMatch) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"revoked": out})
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
		a.audit("operator_cert_issued", map[string]any{"name": oc.Name, "serial": oc.Serial, "invite": oc.Invite})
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

// InviteOperator asks core for an invite link for name (ttl 0 → core's default).
func (c *Client) InviteOperator(name string, ttl time.Duration) (InviteResult, error) {
	req := map[string]string{"name": name}
	if ttl > 0 {
		req["expires"] = ttl.String()
	}
	var out InviteResult
	err := c.post(PathInvites, req, &out)
	return out, err
}

// ListOperators lists core's issued operator certs and invites.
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
func (c *Client) RegisterOperatorCert(name, serial string, expires time.Time) error {
	return c.post(PathRegister, map[string]any{"name": name, "serial": serial, "expires": expires}, nil)
}
