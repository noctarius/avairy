package operator_test

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/journal"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// stubApprovals is a fleet-style broker: requests tagged with their project.
type stubApprovals struct {
	pending  []control.Approval
	resolved map[string]string // id → by
}

func (s *stubApprovals) Pending() []control.Approval { return s.pending }
func (s *stubApprovals) ResolveBy(id, _, by string) bool {
	s.resolved[id] = by
	return true
}

// permHarness serves two projects ("api", "web") over mTLS from one Access, like core does.
type permHarness struct {
	t       *testing.T
	ca      *control.CA
	reg     *control.OperatorRegistry
	urls    map[string]string
	jrnls   map[string]*journal.Memory
	appr    *stubApprovals
	clients map[string]*http.Client
}

func newPermHarness(t *testing.T) *permHarness {
	dir := t.TempDir()
	ca, err := control.EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, _ := ca.ServerTLS([]string{"127.0.0.1"})
	reg, _ := control.OpenOperatorRegistry(dir)
	access := operator.NewAccess(reg, nil)
	store, err := project.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &permHarness{t: t, ca: ca, reg: reg, urls: map[string]string{}, jrnls: map[string]*journal.Memory{}, clients: map[string]*http.Client{},
		appr: &stubApprovals{resolved: map[string]string{}, pending: []control.Approval{
			{ID: "1", AgentID: "box", Kind: "shell", Summary: "make", Project: "api"},
			{ID: "web/2", AgentID: "box", Kind: "shell", Summary: "[web] rm", Project: "web"},
		}}}
	for _, id := range []string{"api", "web"} {
		j := journal.NewMemory()
		svc := &operator.Services{Journal: j, Bus: bus.New(j), Approvals: h.appr, Conflicts: control.NewConflicts(), Access: access, Project: id, Projects: store,
			Nodes: func() []operator.NodeItem {
				return []operator.NodeItem{{ID: "box", Online: true, Projects: []string{"api", "web"}, MultiProject: true}}
			},
			Control: func() *operator.ControlState {
				return &operator.ControlState{Token: "enroll-secret", WebURL: "https://core/operator/ui?token=owner-secret"}
			}}
		ts := httptest.NewUnstartedServer(operator.NewServer(svc, "owner-secret", false).Handler())
		ts.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: ca.Pool()}
		ts.StartTLS()
		t.Cleanup(ts.Close)
		h.urls[id], h.jrnls[id] = ts.URL, j
	}
	return h
}

// user mints a cert for name with a default role (and grants) and returns a client presenting it.
func (h *permHarness) user(name, role string, grants map[string]string) *http.Client {
	cert, key, err := h.ca.OperatorCert(name, control.OperatorCertValidity)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.reg.Register(name, control.SerialHex(cert), cert.NotAfter, role); err != nil {
		h.t.Fatal(err)
	}
	for p, g := range grants {
		if err := h.reg.Grant(name, p, g); err != nil {
			h.t.Fatal(err)
		}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: h.ca.Pool(), Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}},
	}}}
}

func (h *permHarness) do(c *http.Client, method, proj, path string, body any) (int, []byte) {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, h.urls[proj]+path, rd)
	resp, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func (h *permHarness) state(c *http.Client, proj string) operator.State {
	code, b := h.do(c, "GET", proj, operator.PathState, nil)
	if code != 200 {
		h.t.Fatalf("state %s: %d %s", proj, code, b)
	}
	var st operator.State
	_ = json.Unmarshal(b, &st)
	return st
}

func TestRolesGateRoutes(t *testing.T) {
	h := newPermHarness(t)
	viewer := h.user("vic", control.RoleViewer, nil)
	op := h.user("olga", control.RoleOperator, nil)
	admin := h.user("ada", control.RoleAdmin, nil)
	inject := map[string]string{"Target": "", "Body": "hi"}

	for _, tc := range []struct {
		who    string
		c      *http.Client
		method string
		path   string
		body   any
		want   int
	}{
		{"viewer reads", viewer, "GET", operator.PathState, nil, 200},
		{"viewer can't message", viewer, "POST", operator.PathInject, inject, 403},
		{"viewer can't interrupt", viewer, "POST", operator.PathInterrupt, nil, 403},
		{"operator messages", op, "POST", operator.PathInject, inject, 204},
		{"operator can't invite", op, "POST", operator.PathInvites, map[string]string{"name": "x"}, 403},
		{"operator can't list operators", op, "GET", operator.PathOperators, nil, 403},
		{"operator can't create projects", op, "POST", operator.PathProjects, map[string]string{"id": "x"}, 403},
		{"operator can't archive", op, "POST", operator.PathProjects + "/web/archive", nil, 403},
		{"operator can't rotate the enroll token", op, "POST", operator.PathToken, nil, 403},
		{"admin lists operators", admin, "GET", operator.PathOperators, nil, 200},
		{"operator can't clear history", op, "POST", operator.PathProjects + "/api/history/clear", map[string]string{"keep": ""}, 403},
	} {
		if code, b := h.do(tc.c, tc.method, "api", tc.path, tc.body); code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", tc.who, code, tc.want, strings.TrimSpace(string(b)))
		}
	}

	// The viewer's console learns it can't act, and never sees the enroll token or owner URL.
	st := h.state(viewer, "api")
	if st.Me == nil || st.Me.Name != "vic" || len(st.Me.Perms) != 1 || st.Me.Perms[0] != operator.PermView {
		t.Fatalf("viewer me = %+v", st.Me)
	}
	if st.Control == nil || st.Control.Token != "" || st.Control.WebURL != "" {
		t.Fatalf("viewer sees secrets: %+v", st.Control)
	}
	if st := h.state(admin, "api"); st.Control.Token != "enroll-secret" || st.Control.WebURL != "" {
		t.Fatalf("admin control = %+v (enroll token yes, owner URL no)", st.Control)
	}

	// Messages are attributed to their sender; agents still see them from "human".
	var by string
	for _, r := range h.jrnls["api"].Records() {
		if m, ok := r.Data.(bus.Message); ok && m.Body == "hi" {
			if m.From != bus.SenderHuman {
				t.Fatalf("From = %q", m.From)
			}
			by = m.By
		}
	}
	if by != "olga" {
		t.Fatalf("message by %q, want olga", by)
	}
}

func TestProjectGrants(t *testing.T) {
	h := newPermHarness(t)
	// No access by default; operator in api.
	alice := h.user("alice", control.RoleNone, map[string]string{"api": control.RoleOperator})

	if code, _ := h.do(alice, "GET", "api", operator.PathState, nil); code != 200 {
		t.Fatalf("alice in api: %d", code)
	}
	if code, _ := h.do(alice, "GET", "web", operator.PathState, nil); code != 403 {
		t.Fatalf("alice in web: %d, want 403", code)
	}
	// Only api's approval shows, and ruling on web's is refused.
	st := h.state(alice, "api")
	if len(st.Approvals) != 1 || st.Approvals[0].ID != "1" {
		t.Fatalf("alice sees approvals %+v", st.Approvals)
	}
	if code, _ := h.do(alice, "POST", "api", operator.PathApproval, map[string]string{"ID": "web/2", "Decision": "allow"}); code != 403 {
		t.Fatalf("ruling on web's approval: %d, want 403", code)
	}
	if code, _ := h.do(alice, "POST", "api", operator.PathApproval, map[string]string{"ID": "1", "Decision": "allow"}); code != 204 {
		t.Fatalf("ruling on api's approval: %d", code)
	}
	if h.appr.resolved["1"] != "alice" {
		t.Fatalf("approval resolved by %q", h.appr.resolved["1"])
	}

	// The node list only names the projects she can see.
	code, b := h.do(alice, "GET", "api", operator.PathNodes, nil)
	var nodes []operator.NodeItem
	_ = json.Unmarshal(b, &nodes)
	if code != 200 || len(nodes) != 1 || len(nodes[0].Projects) != 1 || nodes[0].Projects[0] != "api" {
		t.Fatalf("nodes as alice: %d %+v", code, nodes)
	}

	// A viewer grant in web lets her look but not act there.
	if err := h.reg.Grant("alice", "web", control.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do(alice, "GET", "web", operator.PathState, nil); code != 200 {
		t.Fatalf("alice viewing web: %d", code)
	}
	if code, _ := h.do(alice, "POST", "web", operator.PathInject, map[string]string{"Body": "x"}); code != 403 {
		t.Fatalf("alice messaging in web: %d, want 403", code)
	}
}

// A cert from before users existed (unknown to the registry) keeps full access, as it had.
func TestUnknownCertIsAdmin(t *testing.T) {
	h := newPermHarness(t)
	cert, key, _ := h.ca.OperatorCert("legacy", control.OperatorCertValidity)
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: h.ca.Pool(), Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}},
	}}}
	if code, _ := h.do(c, "GET", "api", operator.PathOperators, nil); code != 200 {
		t.Fatalf("legacy cert: %d, want 200", code)
	}
}
