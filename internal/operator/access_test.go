package operator_test

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pkcs12 "software.sslmate.com/src/go-pkcs12"

	"avairy/internal/bus"
	"avairy/internal/control"
	"avairy/internal/journal"
	"avairy/internal/operator"
)

// An invite link hands a browser its own operator cert: the link yields a .p12 that authenticates
// the API with no token; the link dies once that cert is used; revoking the operator locks the
// cert out again.
func TestInviteInstallsRevocableCert(t *testing.T) {
	dir := t.TempDir()
	ca, err := control.EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := ca.ServerTLS([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := control.OpenOperatorRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	coreJ := journal.NewMemory()
	access := operator.NewAccess(reg, coreJ)
	j := journal.NewMemory()
	svc := &operator.Services{Journal: j, Bus: bus.New(j), Approvals: control.NewApprovals(0), Conflicts: control.NewConflicts(), Access: access}
	ts := httptest.NewUnstartedServer(operator.NewServer(svc, "sekret", true).Handler())
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: ca.Pool()}
	ts.StartTLS()
	defer ts.Close()

	client := func(cert *tls.Certificate) *http.Client {
		tc := &tls.Config{RootCAs: ca.Pool()}
		if cert != nil {
			tc.Certificates = []tls.Certificate{*cert}
		}
		return &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}
	}
	plain := client(nil)
	api := operator.NewAPIClient(ts.URL, "sekret", plain)

	// Without TLS on core's own CA, there's nothing to hand out.
	if _, err := api.InviteOperator(operator.InviteRequest{Name: "alice"}); err == nil || !strings.Contains(err.Error(), "--tls-auto") {
		t.Fatalf("invite without invites enabled: err = %v", err)
	}
	access.EnableInvites(ca, ts.URL)
	inv, err := api.InviteOperator(operator.InviteRequest{Name: "alice", Expires: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(inv.URL, ts.URL+operator.PathJoin) {
		t.Fatalf("invite url = %s", inv.URL)
	}

	getJSON := func(c *http.Client, url string, out any) int {
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil && resp.StatusCode == 200 {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	type status struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		Installed bool   `json:"installed"`
	}
	var st status
	if code := getJSON(plain, inv.URL+"/status", &st); code != 200 || st.State != "open" || st.Installed || st.Name != "alice" {
		t.Fatalf("fresh invite status %d %+v", code, st)
	}
	if code := getJSON(plain, inv.URL, nil); code != 200 {
		t.Fatalf("install page: %d", code)
	}
	if code := getJSON(plain, ts.URL+operator.PathJoin+"nope/status", nil); code != 404 {
		t.Fatalf("unknown invite: %d", code)
	}

	issue := func() (*tls.Certificate, string) {
		resp, err := plain.Post(inv.URL+"/cert", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			P12      string `json:"p12"`
			Password string `json:"password"`
			Serial   string `json:"serial"`
		}
		if resp.StatusCode != 200 {
			t.Fatalf("issue: %d", resp.StatusCode)
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		raw, _ := base64.StdEncoding.DecodeString(out.P12)
		key, cert, _, err := pkcs12.DecodeChain(raw, out.Password)
		if err != nil {
			t.Fatal(err)
		}
		return &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}, out.Serial
	}
	first, _ := issue()
	second, serial := issue() // downloading again retires the first, unused cert

	stateCode := func(c *http.Client) int {
		return getJSON(c, ts.URL+operator.PathState, nil)
	}
	if got := stateCode(client(first)); got != http.StatusForbidden {
		t.Fatalf("superseded invite cert: %d, want 403", got)
	}
	alice := client(second)
	if code := getJSON(alice, inv.URL+"/status", &st); code != 200 || !st.Installed || st.State != "used" {
		t.Fatalf("status with the cert: %d %+v", code, st)
	}
	if got := stateCode(alice); got != 200 {
		t.Fatalf("invite cert should authenticate token-less: %d", got)
	}
	// The link is spent: no more certs from it.
	resp, err := plain.Post(inv.URL+"/cert", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("issuing from a used invite: %d, want 410", resp.StatusCode)
	}

	l, err := api.ListOperators()
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Certs) != 2 || len(l.Invites) != 1 || l.Invites[0].State != "used" {
		t.Fatalf("list = %+v", l)
	}
	revoked, err := api.RevokeOperator("alice")
	if err != nil || len(revoked) != 1 || !strings.Contains(revoked[0], serial) {
		t.Fatalf("revoke = %v, %v", revoked, err)
	}
	if got := stateCode(client(second)); got != http.StatusForbidden {
		t.Fatalf("revoked cert: %d, want 403", got)
	}
	if _, err := api.RevokeOperator("nobody"); err == nil {
		t.Fatal("revoking an unknown operator succeeded")
	}

	// It survives a restart: the registry is on disk.
	reg2, err := control.OpenOperatorRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l := reg2.List(); len(l.Certs) != 2 || !l.Certs[0].Revoked || !l.Certs[1].Revoked {
		t.Fatalf("reloaded registry = %+v", l.Certs)
	}
	if !journalHas(coreJ, "operator_revoked") || !journalHas(coreJ, "operator_cert_issued") {
		t.Fatal("access changes not in the core journal")
	}
}

// An expired invite can't issue a cert.
func TestInviteExpires(t *testing.T) {
	dir := t.TempDir()
	reg, err := control.OpenOperatorRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := control.EnsureCA(dir)
	token, _, err := reg.Invite("bob", time.Millisecond, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, _, err := reg.IssueForInvite(ca, token, "pw"); err != control.ErrInviteExpired {
		t.Fatalf("err = %v, want expired", err)
	}
}

func journalHas(j journal.Log, event string) bool {
	for _, r := range j.Records() {
		if m, ok := r.Data.(map[string]any); ok && m["event"] == event {
			return true
		}
	}
	return false
}

// A browser keeps one TLS session cache: its first visit (no cert yet) must not leave it resuming a
// cert-less session forever — once it has imported the invite's cert, the next connection presents
// it and the install page sees it.
func TestInviteCertSeenAfterCertlessSession(t *testing.T) {
	dir := t.TempDir()
	ca, _ := control.EnsureCA(dir)
	serverCert, _ := ca.ServerTLS([]string{"127.0.0.1"})
	reg, _ := control.OpenOperatorRegistry(dir)
	access := operator.NewAccess(reg, nil)
	j := journal.NewMemory()
	svc := &operator.Services{Journal: j, Bus: bus.New(j), Approvals: control.NewApprovals(0), Conflicts: control.NewConflicts(), Access: access}
	ts := httptest.NewUnstartedServer(operator.NewServer(svc, "sekret", true).Handler())
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: ca.Pool()}
	control.ResumeOnlyWithClientCert(ts.TLS)
	ts.StartTLS()
	defer ts.Close()
	access.EnableInvites(ca, ts.URL)
	token, _, err := reg.Invite("chris", time.Hour, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	url := ts.URL + operator.PathJoin + token

	// The "browser": one session cache, and a cert store that's empty until the import.
	var imported *tls.Certificate
	browser := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:            ca.Pool(),
		ClientSessionCache: tls.NewLRUClientSessionCache(8),
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if imported == nil {
				return &tls.Certificate{}, nil
			}
			return imported, nil
		},
	}}}
	installed := func() bool {
		resp, err := browser.Get(url + "/status")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var st struct {
			Installed bool `json:"installed"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&st)
		return st.Installed
	}
	if installed() {
		t.Fatal("installed before any cert")
	}
	_ = installed() // a second cert-less connection: would resume the first session
	resp, err := browser.Post(url+"/cert", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		P12      string `json:"p12"`
		Password string `json:"password"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	raw, _ := base64.StdEncoding.DecodeString(out.P12)
	key, cert, _, err := pkcs12.DecodeChain(raw, out.Password)
	if err != nil {
		t.Fatal(err)
	}
	imported = &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}
	// The first poll may still ride the connection the download used; it closes it, so the next
	// poll is a fresh connection, as the install page's polling does.
	if !installed() && !installed() {
		t.Fatal("the imported cert wasn't presented: the cert-less TLS session was resumed")
	}
}
