// Package bootstrap gets skiff a node identity the way a kubelet does, without
// a kubelet: a bootstrap token buys a CSR for system:node:<name>, which the
// cluster auto-approves (deploy/bootstrap), and the node renews its own
// certificate before it expires.
package bootstrap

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

// Identity is a node credential on disk.
type Identity struct {
	Server string
	CAPEM  []byte
	Cert   string // paths
	Key    string
}

// RESTConfig is a client config that authenticates as the node.
func (id Identity) RESTConfig() *rest.Config {
	return &rest.Config{
		Host: id.Server,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   id.CAPEM,
			CertFile: id.Cert,
			KeyFile:  id.Key,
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

// Load returns the identity stored in dir, if it has a certificate that has
// not expired.
func Load(dir, server string) (Identity, error) {
	id := Identity{Server: server, Cert: filepath.Join(dir, "client.crt"), Key: filepath.Join(dir, "client.key")}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return id, err
	}
	id.CAPEM = ca
	if left, _ := lifeLeft(id.Cert); left <= 0 {
		return id, fmt.Errorf("no valid client certificate in %s; run skiff join again", dir)
	}
	return id, nil
}

// Join returns the identity in dir, or bootstraps one with token if there
// is none.
func Join(ctx context.Context, dir, server, token, nodeName string) (Identity, error) {
	if id, err := Load(dir, server); err == nil {
		return id, nil
	}
	id := Identity{Server: server, Cert: filepath.Join(dir, "client.crt"), Key: filepath.Join(dir, "client.key")}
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
	id.CAPEM = caPEM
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
	for p, b := range map[string][]byte{filepath.Join(dir, "ca.crt"): caPEM, id.Cert: certPEM, id.Key: keyPEM} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return id, err
		}
	}
	return id, nil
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

// lifeLeft is the fraction of the certificate's lifetime still to run.
func lifeLeft(path string) (float64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	certs, err := certutil.ParseCertsPEM(b)
	if err != nil || len(certs) == 0 {
		return 0, fmt.Errorf("%s: no certificate", path)
	}
	c := certs[0]
	total := c.NotAfter.Sub(c.NotBefore)
	if total <= 0 {
		return 0, nil
	}
	return float64(time.Until(c.NotAfter)) / float64(total), nil
}

// RenewIfDue asks for a new client certificate, with the current one, once
// less than 30% of its life is left (the kubelet's own threshold is similar).
// selfnodeclient RBAC auto-approves it. It reports whether it renewed: the
// caller restarts so every client picks up the new pair.
func RenewIfDue(ctx context.Context, id Identity, nodeName string) (bool, error) {
	left, err := lifeLeft(id.Cert)
	if err != nil {
		return false, err
	}
	if left > 0.3 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	certPEM, keyPEM, err := requestCert(ctx, id.RESTConfig(), nodeName,
		certificatesv1.KubeAPIServerClientKubeletSignerName,
		[]certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth}, nil)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(id.Key+".new", keyPEM, 0o600); err != nil {
		return false, err
	}
	if err := os.WriteFile(id.Cert, certPEM, 0o600); err != nil {
		return false, err
	}
	return true, os.Rename(id.Key+".new", id.Key)
}
