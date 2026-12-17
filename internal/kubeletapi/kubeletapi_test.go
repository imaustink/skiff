package kubeletapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, name string) *ca {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &ca{c, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// sign issues a leaf for pub.
func (c *ca) sign(t *testing.T, cn string, pub any, usage x509.ExtKeyUsage, ips ...net.IP) []byte {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{usage}, KeyUsage: x509.KeyUsageDigitalSignature, IPAddresses: ips}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, pub, c.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func (c *ca) keyPair(t *testing.T, cn string, usage x509.ExtKeyUsage, ips ...net.IP) (certPEM, keyPEM []byte) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(key)
	return c.sign(t, cn, &key.PublicKey, usage, ips...), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// fakeK3s is a k3s supervisor: server CA, client CA, and the endpoints
// skiff uses. It requires the node's client certificate, like k3s.
type fakeK3s struct {
	srv                *httptest.Server
	serverCA, clientCA *ca
	gotHeaders         http.Header
	notK3s             bool
}

func newFakeK3s(t *testing.T) *fakeK3s {
	f := &fakeK3s{serverCA: newCA(t, "server-ca"), clientCA: newCA(t, "client-ca")}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1-k3s/client-ca.crt", func(w http.ResponseWriter, r *http.Request) {
		if f.notK3s {
			http.NotFound(w, r)
			return
		}
		w.Write(f.clientCA.pem)
	})
	mux.HandleFunc("/v1-k3s/apiservers", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("[]")) })
	mux.HandleFunc("/v1-k3s/serving-kubelet.crt", func(w http.ResponseWriter, r *http.Request) {
		f.gotHeaders = r.Header.Clone()
		if r.Header.Get("k3s-Node-Name") != "mac-test" || r.Header.Get("k3s-Node-Password") == "" {
			http.Error(w, "bad node", http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		csr, err := x509.ParseCertificateRequest(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ips := []net.IP{net.ParseIP("127.0.0.1")}
		for _, s := range strings.Split(r.Header.Get("k3s-Node-IP"), ",") {
			ips = append(ips, net.ParseIP(s))
		}
		w.Write(append(f.serverCA.sign(t, "mac-test", csr.PublicKey, x509.ExtKeyUsageServerAuth, ips...), f.serverCA.pem...))
	})
	f.srv = httptest.NewUnstartedServer(mux)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.clientCA.pem)
	f.srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// supervisor is skiff's side: a node client certificate from the client CA.
func (f *fakeK3s) supervisor(t *testing.T, dir string) Supervisor {
	certPEM, keyPEM := f.clientCA.keyPair(t, "system:node:mac-test", x509.ExtKeyUsageClientAuth)
	os.WriteFile(filepath.Join(dir, "client.crt"), certPEM, 0o600)
	os.WriteFile(filepath.Join(dir, "client.key"), keyPEM, 0o600)
	return Supervisor{
		Server: f.srv.URL, NodeName: "mac-test",
		CAPEM:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}),
		CertFile: filepath.Join(dir, "client.crt"), KeyFile: filepath.Join(dir, "client.key"),
		PasswordFile: filepath.Join(dir, "node-password"),
	}
}

func TestLogsThroughTheAPI(t *testing.T) {
	f := newFakeK3s(t)
	dir := t.TempDir()
	srv := New(Config{
		Supervisor: f.supervisor(t, dir), NodeIP: "192.0.2.10", Port: 0, Dir: filepath.Join(dir, "kubelet"),
		Logs: func(_ context.Context, ns, pod, container string, o LogOpts) (io.ReadCloser, error) {
			if ns != "mac-system" || pod != "skiff-a" || container != "skiff" {
				return nil, ErrNotFound
			}
			if o.Tail != 2 {
				return io.NopCloser(strings.NewReader("all\n")), nil
			}
			return io.NopCloser(strings.NewReader("line one\nline two\n")), nil
		},
		Pages: map[string]http.Handler{
			"/metrics": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("m 1\n")) }),
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	for i := 0; srv.Addr() == "" && i < 100; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.Addr() == "" {
		t.Fatal("not listening")
	}
	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Fatalf("listens on %s, not loopback", srv.Addr())
	}
	if f.gotHeaders.Get("k3s-Node-IP") != "192.0.2.10" {
		t.Fatalf("asked for IPs %q", f.gotHeaders.Get("k3s-Node-IP"))
	}

	// The API server: trusts the server CA, checks the node's IP, and holds
	// a kubelet client certificate from the client CA.
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(f.serverCA.pem)
	get := func(path string, client *ca) (int, string, error) {
		tc := &tls.Config{RootCAs: roots, ServerName: "192.0.2.10"}
		if client != nil {
			c, k := client.keyPair(t, "kube-apiserver-kubelet-client", x509.ExtKeyUsageClientAuth)
			pair, _ := tls.X509KeyPair(c, k)
			tc.Certificates = []tls.Certificate{pair}
		}
		hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
		resp, err := hc.Get("https://" + srv.Addr() + path)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), nil
	}

	if code, body, err := get("/containerLogs/mac-system/skiff-a/skiff?tailLines=2", f.clientCA); err != nil || code != 200 || body != "line one\nline two\n" {
		t.Fatalf("logs: %d %q %v", code, body, err)
	}
	if code, _, err := get("/containerLogs/mac-system/other/skiff", f.clientCA); err != nil || code != 404 {
		t.Fatalf("unknown pod: %d %v", code, err)
	}
	for _, p := range []string{"/exec/mac-system/skiff-a/skiff?command=sh", "/attach/mac-system/skiff-a/skiff", "/portForward/mac-system/skiff-a", "/run/mac-system/skiff-a/skiff"} {
		if code, _, err := get(p, f.clientCA); err != nil || code != 404 {
			t.Fatalf("%s: %d %v", p, code, err)
		}
	}
	// Pages: at their exact path, GET only.
	if code, body, err := get("/metrics", f.clientCA); err != nil || code != 200 || body != "m 1\n" {
		t.Fatalf("/metrics: %d %q %v", code, body, err)
	}
	for _, p := range []string{"/metrics/cadvisor", "/metrics/", "/stats/summary"} {
		if code, _, err := get(p, f.clientCA); err != nil || code != 404 {
			t.Fatalf("%s: %d %v", p, code, err)
		}
	}
	if _, _, err := get("/metrics", nil); err == nil {
		t.Fatal("served /metrics to a caller with no certificate")
	}
	if _, _, err := get("/containerLogs/mac-system/skiff-a/skiff", nil); err == nil {
		t.Fatal("served a caller with no certificate")
	}
	if _, _, err := get("/containerLogs/mac-system/skiff-a/skiff", newCA(t, "someone-else")); err == nil {
		t.Fatal("served a caller with a certificate from another CA")
	}

	// The node password is kept and reused.
	pass, _ := os.ReadFile(filepath.Join(dir, "node-password"))
	if len(strings.TrimSpace(string(pass))) < 16 {
		t.Fatalf("password %q", pass)
	}
	if st, _ := os.Stat(filepath.Join(dir, "kubelet", "kubelet-serving.key")); st == nil || st.Mode().Perm() != 0o600 {
		t.Fatal("serving key not 0600")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNotK3s(t *testing.T) {
	f := newFakeK3s(t)
	f.notK3s = true
	dir := t.TempDir()
	srv := New(Config{Supervisor: f.supervisor(t, dir), NodeIP: "192.0.2.10", Dir: dir})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Run(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("Run on a cluster without k3s: %v (ctx %v)", err, ctx.Err())
	}
}

func TestNeedsServingCert(t *testing.T) {
	c := newCA(t, "ca")
	dir := t.TempDir()
	p := filepath.Join(dir, "c.crt")
	if !needsServingCert(p, "192.0.2.10") {
		t.Fatal("missing file")
	}
	cert, _ := c.keyPair(t, "n", x509.ExtKeyUsageServerAuth, net.ParseIP("192.0.2.10"))
	os.WriteFile(p, cert, 0o644)
	if needsServingCert(p, "192.0.2.10") {
		t.Fatal("fresh certificate for the IP")
	}
	if !needsServingCert(p, "192.0.2.11") {
		t.Fatal("another IP")
	}
}

func TestAllowed(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:10250": true, "[::1]:10250": true,
		"127.0.0.1:22": false, "192.0.2.10:10250": false, "10.0.0.1:10250": false, "localhost:10250": false, "garbage": false,
	} {
		if got := allowed("tcp", addr, "10250"); got != want {
			t.Errorf("allowed(%s) = %v", addr, got)
		}
	}
	if allowed("udp", "127.0.0.1:10250", "10250") {
		t.Error("udp allowed")
	}
}

func TestPagesMethods(t *testing.T) {
	h := handler(nil, map[string]http.Handler{"/metrics": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})})
	for method, want := range map[string]int{http.MethodGet: 200, http.MethodHead: 200, http.MethodPost: 405, http.MethodDelete: 405} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/metrics", nil))
		if rec.Code != want {
			t.Errorf("%s /metrics: %d, want %d", method, rec.Code, want)
		}
	}
}
