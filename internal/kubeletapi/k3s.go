// Package kubeletapi serves the part of the kubelet API skiff has, container
// logs, so `kubectl logs` works on the skiff pod.
//
// The API server reaches a node's kubelet API through k3s's tunnel: each
// node keeps a websocket open to every API server (/v1-k3s/connect), and
// the API server dials the node's kubelet through it. So the Mac still only
// dials out, and the API listens on loopback alone. The k3s supervisor
// signs the serving certificate, with the server CA the API server checks
// kubelets against, and hands out the client CA, which the API's callers'
// certificates must chain to. All of it authenticates as this node, with
// its client certificate.
//
// k3s only. Elsewhere there's no supervisor (ErrNotK3s), and logs are off.
package kubeletapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrNotK3s means the server has no k3s supervisor.
var ErrNotK3s = errors.New("no k3s supervisor on the server (kubectl logs needs k3s)")

// Supervisor is the k3s supervisor, on the API server's port, as this node.
type Supervisor struct {
	Server   string // https://host:6443
	NodeName string
	CAPEM    []byte // the cluster's server CA, to trust the server
	CertFile string // this node's client certificate and key
	KeyFile  string
	// PasswordFile holds the node password k3s keeps a hash of
	// (kube-system/<node>.node-password.k3s). Made on first use.
	PasswordFile string
}

// TLSConfig authenticates as the node. The client certificate is read at
// each handshake, so a renewed one is picked up.
func (s Supervisor) TLSConfig() (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.CAPEM) {
		return nil, errors.New("no CA certificate")
	}
	return &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
			return &c, err
		},
	}, nil
}

func (s Supervisor) do(ctx context.Context, method, path string, body []byte, hdr http.Header) ([]byte, error) {
	tc, err := s.TLSConfig()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.Server, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotK3s
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return b, nil
}

// ClientCA is the CA the API server's kubelet client certificate is from.
func (s Supervisor) ClientCA(ctx context.Context) ([]byte, error) {
	b, err := s.do(ctx, http.MethodGet, "/v1-k3s/client-ca.crt", nil, nil)
	if err != nil {
		return nil, err
	}
	if p, _ := pem.Decode(b); p == nil || p.Type != "CERTIFICATE" {
		return nil, ErrNotK3s // an API server answering something else
	}
	return b, nil
}

// APIServers are the addresses (host:port) of every API server, each of
// which needs its own tunnel.
func (s Supervisor) APIServers(ctx context.Context) ([]string, error) {
	b, err := s.do(ctx, http.MethodGet, "/v1-k3s/apiservers", nil, nil)
	if err != nil {
		return nil, err
	}
	var addrs []string
	if err := json.Unmarshal(b, &addrs); err != nil {
		return nil, fmt.Errorf("apiservers: %w", err)
	}
	return addrs, nil
}

// ServingCert asks for a kubelet serving certificate for ips, signed by
// the server CA. The key is made here and never leaves the Mac.
func (s Supervisor) ServingCert(ctx context.Context, ips []string) (certPEM, keyPEM []byte, err error) {
	pass, err := s.password()
	if err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: s.NodeName}}, key)
	if err != nil {
		return nil, nil, err
	}
	hdr := http.Header{}
	hdr.Set("k3s-Node-Name", s.NodeName)
	hdr.Set("k3s-Node-Password", pass)
	hdr.Set("k3s-Node-IP", strings.Join(ips, ","))
	b, err := s.do(ctx, http.MethodPost, "/v1-k3s/serving-kubelet.crt", csr, hdr)
	if err != nil {
		return nil, nil, err
	}
	// The leaf, then the CA chain; no key, since we sent a CSR.
	leaf, _ := pem.Decode(b)
	if leaf == nil || leaf.Type != "CERTIFICATE" {
		return nil, nil, errors.New("serving-kubelet.crt: no certificate in the answer")
	}
	cert, err := x509.ParseCertificate(leaf.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if !cert.PublicKey.(*ecdsa.PublicKey).Equal(&key.PublicKey) {
		return nil, nil, errors.New("serving-kubelet.crt: certificate is not for the key sent")
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return b, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// password is the node password, made once.
func (s Supervisor) password() (string, error) {
	if b, err := os.ReadFile(s.PasswordFile); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	r := make([]byte, 16)
	if _, err := rand.Read(r); err != nil {
		return "", err
	}
	p := hex.EncodeToString(r)
	if err := os.MkdirAll(filepath.Dir(s.PasswordFile), 0o700); err != nil {
		return "", err
	}
	return p, os.WriteFile(s.PasswordFile, []byte(p+"\n"), 0o600)
}

// needsServingCert says whether the certificate at path is missing, has
// less than a third of its life left, or doesn't cover ip.
func needsServingCert(path, ip string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return true
	}
	c, err := x509.ParseCertificate(p.Bytes)
	if err != nil {
		return true
	}
	if total := c.NotAfter.Sub(c.NotBefore); total <= 0 || float64(time.Until(c.NotAfter))/float64(total) < 1.0/3 {
		return true
	}
	want := net.ParseIP(ip)
	for _, a := range c.IPAddresses {
		if a.Equal(want) {
			return false
		}
	}
	return true
}
