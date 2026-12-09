package control

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	pkcs12 "software.sslmate.com/src/go-pkcs12"

	"avairy/internal/journal"
	"avairy/internal/workspace"
)

func parseLeaf(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// EnsureCA generates a usable CA and persists it — a second call loads the same one (so node
// trust survives a core restart). The server cert it issues is trusted by a client holding the
// CA cert, and a client cert's avairy node id round-trips through the SAN.
func TestCAPersistAndCerts(t *testing.T) {
	dir := t.TempDir()
	ca, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureCA(dir); err != nil { // reload path
		t.Fatalf("reload CA: %v", err)
	}
	// Persisted to disk.
	for _, f := range []string{"ca.crt", "ca.key"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s not persisted: %v", f, err)
		}
	}

	// Client cert carries the node id in the SAN.
	certPEM, _, err := ca.ClientTLS("linbot")
	if err != nil {
		t.Fatal(err)
	}
	if id := nodeIDFromCert(parseLeaf(t, certPEM)); id != "linbot" {
		t.Fatalf("node id from cert = %q, want linbot", id)
	}
}

// mTLS enrollment: a node presenting a CA-issued client cert authenticates by its SAN id with
// no token; a mismatched id is rejected.
func TestEnrollByClientCert(t *testing.T) {
	dir := t.TempDir()
	ca, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCore(workspace.NewHub(), journal.NewMemory())

	serverCert, err := ca.ServerTLS([]string{"127.0.0.1", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(c.Handler())
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    ca.Pool(),
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	certPEM, keyPEM, err := ca.ClientTLS("linbot")
	if err != nil {
		t.Fatal(err)
	}
	client, err := TLSClientPEM(ca.CertPEM(), false, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	// Correct id (matches SAN) → enrolls with no token.
	n := NewNode(srv.URL, "linbot")
	n.HTTP = client
	if err := n.Enroll("", "linux", nil); err != nil {
		t.Fatalf("mTLS enroll: %v", err)
	}

	// Wrong id (cert SAN says linbot) → rejected.
	bad := NewNode(srv.URL, "imposter")
	bad.HTTP = client
	if err := bad.Enroll("", "linux", nil); err == nil {
		t.Fatal("enroll with id != client-cert SAN should be rejected")
	}
}

// After core drops the session (e.g. a restart), an mTLS node with ReenrollOnExpiry transparently
// re-enrolls on the next 401 and the call succeeds; a node without it just gets the 401.
func TestAutoReenrollOnSessionLoss(t *testing.T) {
	dir := t.TempDir()
	ca, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCore(workspace.NewHub(), journal.NewMemory())
	serverCert, err := ca.ServerTLS([]string{"127.0.0.1", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(c.Handler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: ca.Pool()}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	certPEM, keyPEM, _ := ca.ClientTLS("linbot")
	client, _ := TLSClientPEM(ca.CertPEM(), false, certPEM, keyPEM)

	n := NewNode(srv.URL, "linbot")
	n.HTTP = client
	n.ReenrollOnExpiry = true
	if err := n.Enroll("", "linux", nil); err != nil {
		t.Fatal(err)
	}
	if err := n.Heartbeat(); err != nil {
		t.Fatal(err)
	}

	// Simulate a core restart: it forgets all sessions.
	c.mu.Lock()
	c.sessions = map[string]string{}
	c.mu.Unlock()

	// Heartbeat now 401s, but the node re-enrolls (by cert) and retries → succeeds.
	if err := n.Heartbeat(); err != nil {
		t.Fatalf("mTLS node should auto-reenroll and recover, got %v", err)
	}

	// Without auto-reenroll, the same situation surfaces the 401.
	c.mu.Lock()
	c.sessions = map[string]string{}
	c.mu.Unlock()
	n.ReenrollOnExpiry = false
	if err := n.Heartbeat(); err == nil {
		t.Fatal("without ReenrollOnExpiry, a dropped session should surface a 401")
	}
}

func TestJoinEncodeDecode(t *testing.T) {
	in := JoinBundle{Core: "https://core:7700", CA: []byte("CA-PEM"), Token: "tok", NodeID: "linbot"}
	out, err := DecodeJoin(EncodeJoin(in))
	if err != nil {
		t.Fatal(err)
	}
	if out.Core != in.Core || string(out.CA) != "CA-PEM" || out.Token != "tok" || out.NodeID != "linbot" {
		t.Fatalf("round-trip mismatch: %+v", out)
	}
	if _, err := DecodeJoin("!!!not base64!!!"); err == nil {
		t.Fatal("bad join string should error")
	}
}

// An operator cert (avairy-operator: SAN) is recognized as an operator; a node cert (avairy: SAN),
// though CA-signed, is NOT — so a node can't authenticate to the operator API (#30).
func TestOperatorCertDistinctFromNode(t *testing.T) {
	ca, err := EnsureCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opPEM, _, err := ca.OperatorTLS("alice-op")
	if err != nil {
		t.Fatal(err)
	}
	if got := OperatorIDFromCert(parseCertPEM(t, opPEM)); got != "alice-op" {
		t.Fatalf("operator id from operator cert = %q, want alice-op", got)
	}
	nodePEM, _, err := ca.ClientTLS("linbot")
	if err != nil {
		t.Fatal(err)
	}
	nodeCert := parseCertPEM(t, nodePEM)
	if OperatorIDFromCert(nodeCert) != "" {
		t.Fatal("a node cert must NOT count as an operator cert")
	}
	if nodeIDFromCert(nodeCert) != "linbot" {
		t.Fatalf("node id from node cert = %q, want linbot", nodeIDFromCert(nodeCert))
	}
}

// OperatorP12 produces a browser-importable PKCS#12 carrying the operator key, cert, and CA chain.
func TestOperatorP12RoundTrip(t *testing.T) {
	ca, err := EnsureCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p12, _, err := ca.OperatorP12("op", "secret123")
	if err != nil {
		t.Fatal(err)
	}
	key, cert, caCerts, err := pkcs12.DecodeChain(p12, "secret123")
	if err != nil {
		t.Fatalf("decode p12: %v", err)
	}
	if key == nil || cert == nil {
		t.Fatal("p12 missing key/cert")
	}
	if OperatorIDFromCert(cert) != "op" {
		t.Fatalf("p12 cert SAN = %q, want op", OperatorIDFromCert(cert))
	}
	if len(caCerts) != 1 {
		t.Fatalf("p12 should carry the CA chain, got %d certs", len(caCerts))
	}
}

func parseCertPEM(t *testing.T, p []byte) *x509.Certificate {
	t.Helper()
	b, _ := pem.Decode(p)
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
