package main

// TLS bootstrap the way a kubelet does it, without a kubelet.
//
// ferry's `join` hands this to the real kubelet (--bootstrap-kubeconfig), so
// there is no Go code in ferry to reuse for the client side. What is reusable
// is the server side: `ferry token create` mints the bootstrap token, the
// RBAC that auto-approves node client CSRs, and the cluster-info ConfigMap in
// kube-public. This file is the client half of that, reading ferry's F10 token.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/certificate/csr"
	"k8s.io/client-go/util/keyutil"
)

type identity struct {
	server string
	caPEM  []byte
	cert   string // paths
	key    string
}

func (id identity) restConfig() *rest.Config {
	return &rest.Config{
		Host: id.server,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   id.caPEM,
			CertFile: id.cert,
			KeyFile:  id.key,
		},
	}
}

// decodeToken reads a join token. Two flavours, same shape:
//
//	F10<sha256 of the CA's SPKI>::<id>.<secret>   ferry token create
//	K10<sha256 of /cacerts>::<id>.<secret>         k3s token create
func decodeToken(tok string) (kind, caHash, credential string, err error) {
	if len(tok) < 3 || (tok[:3] != "F10" && tok[:3] != "K10") {
		return "", "", "", fmt.Errorf("not an F10 or K10 token")
	}
	kind = tok[:3]
	caHash, credential, ok := strings.Cut(tok[3:], "::")
	if !ok || len(caHash) != 64 || !strings.Contains(credential, ".") {
		return "", "", "", fmt.Errorf("malformed token (a K10 server token, not a bootstrap token?)")
	}
	return kind, caHash, credential, nil
}

// fetchK3sCA reads k3s' /cacerts unverified and checks it against the token.
// k3s hashes the raw bytes (or the root's DER for a bundle; not handled here).
func fetchK3sCA(server, caHash string) ([]byte, error) {
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // pinned below
	}}
	resp, err := c.Get(server + "/cacerts")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != caHash {
		return nil, fmt.Errorf("/cacerts does not match the token's hash")
	}
	return b, nil
}

// fetchCA does kubeadm-style discovery: read cluster-info unverified, then
// check the CA in it against the hash the token carries.
func fetchCA(server, caHash string) ([]byte, error) {
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // pinned below
	}}
	resp, err := c.Get(server + "/api/v1/namespaces/kube-public/configmaps/cluster-info")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("cluster-info: %s", resp.Status)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cm); err != nil {
		return nil, err
	}
	caPEM := []byte(cm.Data["ca.crt"])
	block, _ := pem.Decode(caPEM)
	if block == nil {
		return nil, fmt.Errorf("cluster-info has no ca.crt")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	if hex.EncodeToString(sum[:]) != caHash {
		return nil, fmt.Errorf("CA does not match the token's hash")
	}
	return caPEM, nil
}

// ensureClientCert returns a node identity, bootstrapping one if the state dir
// has none (or it expires within a day).
func ensureClientCert(ctx context.Context, dir, server, token, nodeName string) (identity, error) {
	id := identity{server: server, cert: filepath.Join(dir, "client.crt"), key: filepath.Join(dir, "client.key")}
	if ca, err := os.ReadFile(filepath.Join(dir, "ca.crt")); err == nil && certValid(id.cert) {
		id.caPEM = ca
		return id, nil
	}
	if token == "" {
		return id, fmt.Errorf("no usable client cert in %s and no --token", dir)
	}
	kind, caHash, cred, err := decodeToken(token)
	if err != nil {
		return id, err
	}
	fetch := fetchCA
	if kind == "K10" {
		fetch = fetchK3sCA
	}
	caPEM, err := fetch(server, caHash)
	if err != nil {
		return id, err
	}
	id.caPEM = caPEM
	bootCfg := &rest.Config{Host: server, BearerToken: cred, TLSClientConfig: rest.TLSClientConfig{CAData: caPEM}}
	certPEM, keyPEM, err := requestCert(ctx, bootCfg, nodeName,
		certificatesv1.KubeAPIServerClientKubeletSignerName,
		[]certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth}, nil)
	if err != nil {
		return id, fmt.Errorf("client CSR: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return id, err
	}
	for p, b := range map[string][]byte{filepath.Join(dir, "ca.crt"): caPEM, id.cert: certPEM, id.key: keyPEM} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return id, err
		}
	}
	return id, nil
}

// ensureServingCert asks for a kubelet-serving cert with the node's IP in it.
// kube-controller-manager never auto-approves these: someone (or an approver)
// has to `kubectl certificate approve` it. Falls back to self-signed after
// `wait`, which works only because the API server is not given
// --kubelet-certificate-authority.
func ensureServingCert(ctx context.Context, dir string, id identity, nodeName string, ip net.IP, wait time.Duration) (tls.Certificate, error) {
	crt, key := filepath.Join(dir, "serving.crt"), filepath.Join(dir, "serving.key")
	if certValid(crt) {
		return tls.LoadX509KeyPair(crt, key)
	}
	cctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	certPEM, keyPEM, err := requestCert(cctx, id.restConfig(), nodeName,
		certificatesv1.KubeletServingSignerName,
		[]certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageServerAuth}, []net.IP{ip})
	if err != nil {
		fmt.Fprintf(os.Stderr, "serving CSR not issued (%v); using a self-signed serving cert\n", err)
		certPEM, keyPEM, err = certutil.GenerateSelfSignedCertKey(nodeName, []net.IP{ip}, nil)
		if err != nil {
			return tls.Certificate{}, err
		}
	} else {
		_ = os.WriteFile(crt, certPEM, 0o600)
		_ = os.WriteFile(key, keyPEM, 0o600)
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

func requestCert(ctx context.Context, cfg *rest.Config, nodeName, signer string, usages []certificatesv1.KeyUsage, ips []net.IP) (certPEM, keyPEM []byte, err error) {
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csrPEM, err := certutil.MakeCSR(priv, &pkix.Name{CommonName: "system:node:" + nodeName, Organization: []string{"system:nodes"}}, nil, ips)
	if err != nil {
		return nil, nil, err
	}
	name, uid, err := csr.RequestCertificateWithContext(ctx, client, csrPEM, "", signer, nil, usages, priv)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(os.Stderr, "CSR %s (%s) created; waiting for approval\n", name, signer)
	certPEM, err = csr.WaitForCertificate(ctx, client, name, uid)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = keyutil.MarshalPrivateKeyToPEM(priv)
	return certPEM, keyPEM, err
}

func certValid(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	certs, err := certutil.ParseCertsPEM(b)
	return err == nil && len(certs) > 0 && time.Until(certs[0].NotAfter) > 24*time.Hour
}
