package control

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Operator access (browser / remote-TUI client certs). Core records every operator cert it issues
// and every invite link it hands out in .avairy/operators.json, so an operator can see who has
// access and revoke it: a revoked serial is refused even though core's CA signed it.
//
// An invite is a one-time link (`avairy core invite`). Opening it lets the browser download a fresh
// operator cert (.p12) plus core's CA; the link stays usable until that cert is first seen
// authenticating (so a failed import can be retried) or until it expires, whichever comes first.

// OperatorsFile is the registry's file name inside the state dir.
const OperatorsFile = "operators.json"

// OperatorCertValidity is how long an issued operator cert is valid.
const OperatorCertValidity = 365 * 24 * time.Hour

var (
	ErrInviteUnknown = errors.New("unknown invite link")
	ErrInviteExpired = errors.New("invite link expired")
	ErrInviteUsed    = errors.New("invite link already used — its certificate is installed")
	ErrInviteRevoked = errors.New("invite link revoked")
	ErrNoMatch       = errors.New("no operator cert or invite matches")
)

// Operator roles. A user (the name on their operator certs) has a default role and optional
// per-project roles that override it; what each role may do is the operator package's business.
const (
	RoleNone     = "none"     // no access (to that project, or by default)
	RoleViewer   = "viewer"   // read-only
	RoleOperator = "operator" // drive the fleet: message, approve, resolve, commit, …
	RoleAdmin    = "admin"    // also manage projects, operators and node enrollment
)

// ValidRole reports whether r names a role.
func ValidRole(r string) bool {
	switch r {
	case RoleNone, RoleViewer, RoleOperator, RoleAdmin:
		return true
	}
	return false
}

// ErrBadRole is returned for an unknown role name.
var ErrBadRole = errors.New("unknown role (use none, viewer, operator or admin)")

// UserAccess is one user's roles.
type UserAccess struct {
	Role     string            `json:"role"`               // default, for every project without its own entry
	Projects map[string]string `json:"projects,omitempty"` // project id → role
}

// OperatorCert is one issued operator client cert.
type OperatorCert struct {
	Name      string     `json:"name"`
	Serial    string     `json:"serial"` // hex
	Source    string     `json:"source"` // "invite" | "add-operator"
	Invite    string     `json:"invite,omitempty"`
	Created   time.Time  `json:"created"`
	Expires   time.Time  `json:"expires"`
	LastSeen  *time.Time `json:"lastSeen,omitempty"`
	Revoked   bool       `json:"revoked,omitempty"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
}

// OperatorInvite is one invite link. Only the token's hash is stored.
type OperatorInvite struct {
	ID        string    `json:"id"` // short public id (for listing/revoking), not the secret
	TokenHash string    `json:"tokenHash"`
	Name      string    `json:"name"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires"`
	Serial    string    `json:"serial,omitempty"` // the cert last downloaded through it
	// Role / Grants are applied to the user when the invite's cert is issued. An empty Role keeps an
	// existing user's roles (a new user gets RoleOperator).
	Role      string            `json:"role,omitempty"`
	Grants    map[string]string `json:"grants,omitempty"`
	UsedAt    *time.Time        `json:"usedAt,omitempty"` // its cert was first seen authenticating
	Revoked   bool              `json:"revoked,omitempty"`
	RevokedAt *time.Time        `json:"revokedAt,omitempty"`
}

// State is the invite's state now: open, used, expired or revoked.
func (i OperatorInvite) State(now time.Time) string {
	switch {
	case i.Revoked:
		return "revoked"
	case i.UsedAt != nil:
		return "used"
	case now.After(i.Expires):
		return "expired"
	}
	return "open"
}

func (i OperatorInvite) err(now time.Time) error {
	switch i.State(now) {
	case "revoked":
		return ErrInviteRevoked
	case "used":
		return ErrInviteUsed
	case "expired":
		return ErrInviteExpired
	}
	return nil
}

// OperatorRegistry is the persisted set of operator certs and invites. Safe for concurrent use; one
// process (the running core, else the CLI) owns the file at a time.
type OperatorRegistry struct {
	path string
	mu   sync.Mutex
	data operatorData
	// lastSeen updates are batched: persisted at most once a minute.
	seenDirty bool
	seenSaved time.Time
	now       func() time.Time
}

type operatorData struct {
	Certs   []OperatorCert         `json:"certs"`
	Invites []OperatorInvite       `json:"invites"`
	Users   map[string]*UserAccess `json:"users,omitempty"`
}

// OpenOperatorRegistry loads dir/operators.json (empty if absent).
func OpenOperatorRegistry(dir string) (*OperatorRegistry, error) {
	r := &OperatorRegistry{path: filepath.Join(dir, OperatorsFile), now: time.Now}
	b, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &r.data); err != nil {
		return nil, fmt.Errorf("%s: %w", r.path, err)
	}
	return r, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Invite creates an invite link for name, valid for ttl, that gives the user role (""→ keep an
// existing user's roles, RoleOperator for a new one) plus per-project grants once its cert is
// issued. It returns the secret token (shown once; only its hash is stored).
func (r *OperatorRegistry) Invite(name string, ttl time.Duration, role string, grants map[string]string) (string, OperatorInvite, error) {
	if name == "" {
		return "", OperatorInvite{}, errors.New("invite needs a name")
	}
	if ttl <= 0 {
		return "", OperatorInvite{}, errors.New("invite expiry must be positive")
	}
	if err := checkRoles(role, grants); err != nil {
		return "", OperatorInvite{}, err
	}
	token := randomHex(24)
	now := r.now()
	inv := OperatorInvite{ID: randomHex(4), TokenHash: hashToken(token), Name: name, Created: now, Expires: now.Add(ttl), Role: role, Grants: grants}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data.Invites = append(r.data.Invites, inv)
	return token, inv, r.saveLocked()
}

// LookupInvite returns the invite for token, with an error when it can't be used (unknown, used,
// expired or revoked) — the invite itself is still returned for the latter three.
func (r *OperatorRegistry) LookupInvite(token string) (OperatorInvite, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.inviteLocked(token)
	if i < 0 {
		return OperatorInvite{}, ErrInviteUnknown
	}
	inv := r.data.Invites[i]
	return inv, inv.err(r.now())
}

func (r *OperatorRegistry) inviteLocked(token string) int {
	h := hashToken(token)
	for i, inv := range r.data.Invites {
		if inv.TokenHash == h {
			return i
		}
	}
	return -1
}

// IssueForInvite mints a fresh operator cert for an open invite and returns it as a PKCS#12 bundle
// protected by password. A cert downloaded earlier through the same invite, never used, is revoked:
// only the latest download works.
func (r *OperatorRegistry) IssueForInvite(ca *CA, token, password string) ([]byte, OperatorCert, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.inviteLocked(token)
	if i < 0 {
		return nil, OperatorCert{}, ErrInviteUnknown
	}
	now := r.now()
	inv := &r.data.Invites[i]
	if err := inv.err(now); err != nil {
		return nil, OperatorCert{}, err
	}
	cert, key, err := ca.OperatorCert(inv.Name, OperatorCertValidity)
	if err != nil {
		return nil, OperatorCert{}, err
	}
	p12, err := EncodeOperatorP12(ca, cert, key, password)
	if err != nil {
		return nil, OperatorCert{}, err
	}
	if inv.Serial != "" {
		r.revokeSerialLocked(inv.Serial, now)
	}
	oc := OperatorCert{Name: inv.Name, Serial: SerialHex(cert), Source: "invite", Invite: inv.ID, Created: now, Expires: cert.NotAfter}
	inv.Serial = oc.Serial
	r.data.Certs = append(r.data.Certs, oc)
	r.applyLocked(inv.Name, inv.Role, inv.Grants)
	return p12, oc, r.saveLocked()
}

// Register records a cert issued outside an invite (`avairy core add-operator`) and gives its user
// role ("" → keep an existing user's roles, RoleOperator for a new one).
func (r *OperatorRegistry) Register(name, serial string, expires time.Time, role string) error {
	if err := checkRoles(role, nil); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data.Certs = append(r.data.Certs, OperatorCert{Name: name, Serial: serial, Source: "add-operator", Created: r.now(), Expires: expires})
	r.applyLocked(name, role, nil)
	return r.saveLocked()
}

func checkRoles(role string, grants map[string]string) error {
	if role != "" && !ValidRole(role) {
		return fmt.Errorf("%w: %q", ErrBadRole, role)
	}
	for p, g := range grants {
		if !ValidRole(g) {
			return fmt.Errorf("%w: %q for project %s", ErrBadRole, g, p)
		}
	}
	return nil
}

// applyLocked sets a user's roles as an invite or registration asks.
func (r *OperatorRegistry) applyLocked(name, role string, grants map[string]string) {
	if r.data.Users == nil {
		r.data.Users = map[string]*UserAccess{}
	}
	u := r.data.Users[name]
	if u == nil {
		u = &UserAccess{Role: RoleOperator}
		r.data.Users[name] = u
	}
	if role != "" {
		u.Role = role
	}
	for p, g := range grants {
		if u.Projects == nil {
			u.Projects = map[string]string{}
		}
		u.Projects[p] = g
	}
}

// RoleFor returns name's role in project ("" → the default role). ok is false for a name the
// registry doesn't know (a cert issued before users existed): callers treat it as an admin, as
// such certs were before.
func (r *OperatorRegistry) RoleFor(name, project string) (role string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := r.data.Users[name]
	if u == nil {
		return "", false
	}
	if g, ok := u.Projects[project]; ok && project != "" {
		return g, true
	}
	return u.Role, true
}

// SetRole sets name's default role, creating the user if needed.
func (r *OperatorRegistry) SetRole(name, role string) error {
	if !ValidRole(role) {
		return fmt.Errorf("%w: %q", ErrBadRole, role)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyLocked(name, role, nil)
	return r.saveLocked()
}

// Grant sets name's role in one project; role "" removes the project's entry (back to the default).
func (r *OperatorRegistry) Grant(name, project, role string) error {
	if project == "" {
		return errors.New("grant needs a project")
	}
	if role != "" && !ValidRole(role) {
		return fmt.Errorf("%w: %q", ErrBadRole, role)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if role == "" {
		if u := r.data.Users[name]; u != nil {
			delete(u.Projects, project)
		}
		return r.saveLocked()
	}
	if r.data.Users[name] == nil {
		// A grant alone gives no access elsewhere.
		r.applyLocked(name, RoleNone, nil)
	}
	r.applyLocked(name, "", map[string]string{project: role})
	return r.saveLocked()
}

// SerialHex is a cert's serial as the registry stores it.
func SerialHex(cert *x509.Certificate) string {
	return cert.SerialNumber.Text(16)
}

// Allowed reports whether a verified operator cert may authenticate: anything but a revoked serial.
// (Certs issued before the registry existed aren't listed and stay valid.) A listed cert's use is
// recorded; its invite, if any, is used up.
func (r *OperatorRegistry) Allowed(cert *x509.Certificate) bool {
	serial := SerialHex(cert)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for i := range r.data.Certs {
		c := &r.data.Certs[i]
		if c.Serial != serial {
			continue
		}
		if c.Revoked {
			return false
		}
		t := now
		c.LastSeen = &t
		r.seenDirty = true
		if c.Invite != "" {
			for j := range r.data.Invites {
				inv := &r.data.Invites[j]
				if inv.ID == c.Invite && inv.Serial == serial && inv.UsedAt == nil {
					inv.UsedAt = &t
					_ = r.saveLocked() // the link dies now: persist right away
				}
			}
		}
		if r.seenDirty && now.Sub(r.seenSaved) > time.Minute {
			_ = r.saveLocked()
		}
		return true
	}
	return true
}

// Revoke revokes every cert and invite matching target — an operator name, a cert serial or an
// invite id — and returns what it revoked.
func (r *OperatorRegistry) Revoke(target string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var out []string
	for i := range r.data.Certs {
		c := &r.data.Certs[i]
		if !c.Revoked && (c.Name == target || c.Serial == target) {
			c.Revoked, c.RevokedAt = true, &now
			out = append(out, "cert "+c.Name+" ("+c.Serial+")")
		}
	}
	for i := range r.data.Invites {
		inv := &r.data.Invites[i]
		if inv.Revoked || (inv.Name != target && inv.ID != target) {
			continue
		}
		if inv.UsedAt == nil && !now.After(inv.Expires) {
			inv.Revoked, inv.RevokedAt = true, &now
			out = append(out, "invite "+inv.ID+" for "+inv.Name)
		}
		if inv.ID == target && inv.Serial != "" && r.revokeSerialLocked(inv.Serial, now) {
			out = append(out, "cert "+inv.Name+" ("+inv.Serial+")")
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w %q", ErrNoMatch, target)
	}
	return out, r.saveLocked()
}

func (r *OperatorRegistry) revokeSerialLocked(serial string, now time.Time) bool {
	for i := range r.data.Certs {
		c := &r.data.Certs[i]
		if c.Serial == serial && !c.Revoked {
			c.Revoked, c.RevokedAt = true, &now
			return true
		}
	}
	return false
}

// OperatorList is a snapshot of the registry, newest first.
type OperatorList struct {
	Users   map[string]UserAccess `json:"users"`
	Certs   []OperatorCert        `json:"certs"`
	Invites []InviteListing       `json:"invites"`
	Now     time.Time             `json:"now"`
}

// InviteListing is an invite with its current state (never its token hash).
type InviteListing struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Role    string            `json:"role,omitempty"`
	Grants  map[string]string `json:"grants,omitempty"`
	State   string            `json:"state"`
	Created time.Time         `json:"created"`
	Expires time.Time         `json:"expires"`
	UsedAt  *time.Time        `json:"usedAt,omitempty"`
}

// List returns every cert and invite.
func (r *OperatorRegistry) List() OperatorList {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := OperatorList{Certs: append([]OperatorCert(nil), r.data.Certs...), Now: now, Users: map[string]UserAccess{}}
	for n, u := range r.data.Users {
		cp := UserAccess{Role: u.Role}
		if len(u.Projects) > 0 {
			cp.Projects = map[string]string{}
			for p, g := range u.Projects {
				cp.Projects[p] = g
			}
		}
		out.Users[n] = cp
	}
	for _, inv := range r.data.Invites {
		out.Invites = append(out.Invites, InviteListing{ID: inv.ID, Name: inv.Name, Role: inv.Role, Grants: inv.Grants, State: inv.State(now), Created: inv.Created, Expires: inv.Expires, UsedAt: inv.UsedAt})
	}
	sort.SliceStable(out.Certs, func(i, j int) bool {
		return out.Certs[i].Created.After(out.Certs[j].Created)
	})
	sort.SliceStable(out.Invites, func(i, j int) bool {
		return out.Invites[i].Created.After(out.Invites[j].Created)
	})
	return out
}

// Flush persists pending last-seen updates.
func (r *OperatorRegistry) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.seenDirty {
		return nil
	}
	return r.saveLocked()
}

func (r *OperatorRegistry) saveLocked() error {
	b, err := json.MarshalIndent(r.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.path), ".operators-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, r.path); err != nil {
		os.Remove(name)
		return err
	}
	r.seenDirty, r.seenSaved = false, r.now()
	return nil
}
