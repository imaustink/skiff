package kubeletapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rancher/remotedialer"
	"github.com/virtual-kubelet/virtual-kubelet/log"
)

// Config is the kubelet API skiff serves.
type Config struct {
	Supervisor Supervisor
	NodeIP     string
	Port       int    // the Node's kubelet port, on loopback only
	Dir        string // serving certificate and client CA
	Logs       LogsFunc
	// Pages are served as GETs at exactly these paths: /metrics,
	// /metrics/resource and /stats/summary.
	Pages map[string]http.Handler
}

// Server is the kubelet API: logs, metrics and the stats summary. exec,
// attach and port-forward don't exist.
type Server struct {
	cfg      Config
	cert     atomic.Pointer[tls.Certificate]
	addr     atomic.Pointer[string]
	clientCA atomic.Pointer[x509.CertPool]
}

func New(cfg Config) *Server { return &Server{cfg: cfg} }

// Addr is where the API listens, once it does.
func (s *Server) Addr() string {
	if a := s.addr.Load(); a != nil {
		return *a
	}
	return ""
}

func (s *Server) certFile() string { return filepath.Join(s.cfg.Dir, "kubelet-serving.crt") }
func (s *Server) keyFile() string  { return filepath.Join(s.cfg.Dir, "kubelet-serving.key") }
func (s *Server) caFile() string   { return filepath.Join(s.cfg.Dir, "kubelet-client-ca.crt") }

// Run keeps the certificates, the listener and the tunnels up until ctx
// ends. On a cluster without a k3s supervisor it logs that and returns nil.
func (s *Server) Run(ctx context.Context) error {
	for wait := 5 * time.Second; ; wait = min(wait*2, 5*time.Minute) {
		err := s.refresh(ctx)
		if err == nil {
			break
		}
		if errors.Is(err, ErrNotK3s) {
			log.G(ctx).Warnf("kubectl logs is off: %v", err)
			return nil
		}
		log.G(ctx).Warnf("kubelet API certificates: %v; retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}

	var ln net.Listener
	for wait := 10 * time.Second; ; wait = min(wait*2, 5*time.Minute) {
		var err error
		if ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.cfg.Port))); err == nil {
			break
		}
		log.G(ctx).Warnf("kubelet API: %v (kubeletPort in the config picks another); retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	srv := &http.Server{
		Handler: handler(s.cfg.Logs, s.cfg.Pages),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return s.cert.Load(), nil
			},
			// Callers must hold a certificate from the cluster's client CA:
			// the API server's kubelet client. The pool is read per
			// handshake, so a refreshed CA applies at once.
			ClientAuth: tls.RequireAnyClientCert,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				return s.verifyClient(raw)
			},
		},
		ReadHeaderTimeout: 10 * time.Second,
	}
	a := ln.Addr().String()
	s.addr.Store(&a)
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go s.tunnels(ctx)
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.refresh(ctx); err != nil {
					log.G(ctx).Warnf("kubelet API certificates: %v", err)
				}
			}
		}
	}()
	log.G(ctx).Infof("kubelet API (logs, metrics) on %s, through the k3s tunnel", ln.Addr())
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) verifyClient(raw [][]byte) error {
	pool := s.clientCA.Load()
	if pool == nil || len(raw) == 0 {
		return errors.New("no client certificate")
	}
	certs := make([]*x509.Certificate, 0, len(raw))
	for _, r := range raw {
		c, err := x509.ParseCertificate(r)
		if err != nil {
			return err
		}
		certs = append(certs, c)
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err
}

// refresh loads the client CA and a serving certificate, asking the
// supervisor for whichever is missing or due.
func (s *Server) refresh(ctx context.Context) error {
	ca, err := s.cfg.Supervisor.ClientCA(ctx)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("client CA: no certificate")
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(s.caFile(), ca, 0o644); err != nil {
		return err
	}
	s.clientCA.Store(pool)

	if needsServingCert(s.certFile(), s.cfg.NodeIP) {
		certPEM, keyPEM, err := s.cfg.Supervisor.ServingCert(ctx, []string{s.cfg.NodeIP})
		if err != nil {
			return fmt.Errorf("serving certificate: %w", err)
		}
		if err := os.WriteFile(s.keyFile()+".new", keyPEM, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(s.certFile(), certPEM, 0o644); err != nil {
			return err
		}
		if err := os.Rename(s.keyFile()+".new", s.keyFile()); err != nil {
			return err
		}
		log.G(ctx).Infof("kubelet serving certificate for %s from the k3s supervisor", s.cfg.NodeIP)
	}
	c, err := tls.LoadX509KeyPair(s.certFile(), s.keyFile())
	if err != nil {
		return err
	}
	s.cert.Store(&c)
	return nil
}

// tunnels keeps one tunnel open to each API server, refreshing the list
// every few minutes.
func (s *Server) tunnels(ctx context.Context) {
	open := map[string]context.CancelFunc{}
	var mu sync.Mutex
	defer func() {
		mu.Lock()
		for _, c := range open {
			c()
		}
		mu.Unlock()
	}()
	for {
		addrs, err := s.cfg.Supervisor.APIServers(ctx)
		if err != nil || len(addrs) == 0 {
			if err != nil {
				log.G(ctx).Warnf("listing API servers for the tunnel: %v", err)
			}
			if u := hostPort(s.cfg.Supervisor.Server); u != "" {
				addrs = []string{u}
			}
		}
		want := map[string]bool{}
		for _, a := range addrs {
			want[a] = true
		}
		mu.Lock()
		for a, cancel := range open {
			if !want[a] {
				cancel()
				delete(open, a)
			}
		}
		for a := range want {
			if _, ok := open[a]; !ok {
				tctx, cancel := context.WithCancel(ctx)
				open[a] = cancel
				go s.tunnel(tctx, a)
			}
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

// tunnel holds a k3s tunnel to one API server open, reconnecting.
func (s *Server) tunnel(ctx context.Context, addr string) {
	tc, err := s.cfg.Supervisor.TLSConfig()
	if err != nil {
		log.G(ctx).Errorf("tunnel to %s: %v", addr, err)
		return
	}
	wsURL := "wss://" + addr + "/v1-k3s/connect"
	ws := &websocket.Dialer{TLSClientConfig: tc, HandshakeTimeout: 30 * time.Second}
	port := strconv.Itoa(s.cfg.Port)
	auth := func(proto, address string) bool { return allowed(proto, address, port) }
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if !allowed(network, address, port) { // auth said so already; belt and braces
			return nil, fmt.Errorf("refused %s %s", network, address)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	onConnect := func(context.Context, *remotedialer.Session) error {
		log.G(ctx).Infof("tunnel to %s open", addr)
		return nil
	}
	for ctx.Err() == nil {
		err := remotedialer.ConnectToProxyWithDialer(ctx, wsURL, nil, auth, ws, dial, onConnect)
		if ctx.Err() != nil {
			return
		}
		log.G(ctx).Warnf("tunnel to %s: %v; reconnecting", addr, err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// allowed is the only thing the API server may reach through the tunnel:
// this kubelet API, on loopback.
func allowed(proto, address, port string) bool {
	host, p, err := net.SplitHostPort(address)
	if err != nil || proto != "tcp" || p != port {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostPort(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	return u.Host
}
