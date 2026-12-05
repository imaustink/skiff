package main

// The k3s agent tunnel, without the k3s agent.
//
// In every egress-selector-mode but "disabled", k3s sends the API server's
// connections to a node's kubelet port through a remotedialer session that the
// node opened (k3s pkg/daemons/control/tunnel.go dialBackend), and refuses
// them if the node has none. The server accepts a session from any
// system:node:* identity, which this node already has. Opening one means logs
// work over the Mac's own outbound connection: nothing needs to reach the Mac.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rancher/remotedialer"
	"github.com/virtual-kubelet/virtual-kubelet/log"
)

func runK3sTunnel(ctx context.Context, id identity, port int) error {
	cert, err := tls.LoadX509KeyPair(id.cert, id.key)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(id.caPEM)
	ws := &websocket.Dialer{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool}}
	url := "wss://" + strings.TrimPrefix(id.server, "https://") + "/v1-k3s/connect"

	// Only ever dial our own kubelet port on loopback, whatever the server asks.
	want := strconv.Itoa(port)
	auth := func(proto, address string) bool {
		host, p, err := net.SplitHostPort(address)
		ok := err == nil && proto == "tcp" && p == want && net.ParseIP(host).IsLoopback()
		if !ok {
			log.G(ctx).Warnf("tunnel: refused dial to %s/%s", proto, address)
		}
		return ok
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", want))
	}
	onConnect := func(context.Context, *remotedialer.Session) error {
		log.G(ctx).Infof("tunnel: connected to %s", url)
		return nil
	}
	for ctx.Err() == nil {
		err := remotedialer.ConnectToProxyWithDialer(ctx, url, nil, auth, ws, dial, onConnect)
		if err != nil && ctx.Err() == nil {
			log.G(ctx).Warnf("tunnel: %v; reconnecting", err)
			time.Sleep(5 * time.Second)
		}
	}
	return fmt.Errorf("tunnel stopped: %w", ctx.Err())
}
