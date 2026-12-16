// skiff manages a Mac from a Kubernetes cluster.
//
//	skiff join --server https://k3s:6443 --token K10…   # once, as root
//	skiff run                                           # the daemon (launchd runs it)
//	skiff uninstall [--purge]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/imaustink/skiff/internal/bootstrap"
	"github.com/imaustink/skiff/internal/config"
	"github.com/imaustink/skiff/internal/controller"
	"github.com/imaustink/skiff/internal/kubeletapi"
	"github.com/imaustink/skiff/internal/launchd"
	"github.com/imaustink/skiff/internal/logbuf"
	"github.com/imaustink/skiff/internal/metrics"
	"github.com/imaustink/skiff/internal/node"
	"github.com/imaustink/skiff/internal/pods"
	"github.com/imaustink/skiff/internal/run"
	"github.com/sirupsen/logrus"
	"github.com/virtual-kubelet/virtual-kubelet/log"
	logruslogger "github.com/virtual-kubelet/virtual-kubelet/log/logrus"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var version = "dev"

const binPath = "/usr/local/bin/skiff"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	switch os.Args[1] {
	case "join":
		err = join(ctx, os.Args[2:])
	case "run":
		err = runDaemon(ctx, os.Args[2:])
	case "uninstall":
		err = uninstall(ctx, os.Args[2:])
	case "version", "--version":
		fmt.Println("skiff", version)
	default:
		usage()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "skiff:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  skiff join --server URL --token TOKEN [--name mac-<host>] [--dev-root DIR]
  skiff run [--config /etc/skiff/config.yaml] [-v]
  skiff uninstall [--config …] [--purge]
  skiff version
`)
	os.Exit(2)
}

func setupLogging(verbose bool, w io.Writer) {
	l := logrus.StandardLogger()
	l.SetOutput(w)
	if verbose {
		l.SetLevel(logrus.DebugLevel)
	}
	log.L = logruslogger.FromLogrus(logrus.NewEntry(l))
}

// ---- join

func join(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	server := fs.String("server", "", "API server URL (https://host:6443)")
	token := fs.String("token", "", "bootstrap token: k3s token create (K10…) or ferry token create (F10…)")
	name := fs.String("name", "", "Node name (default mac-<hostname>)")
	nodeIP := fs.String("node-ip", "", "InternalIP to report (default: the address that routes to the server)")
	namespace := fs.String("namespace", "mac-system", "namespace with this Mac's resources")
	devRoot := fs.String("dev-root", "", "dev mode: run unprivileged with every path under this directory, and do not install the daemon")
	_ = fs.Parse(args)
	setupLogging(false, os.Stderr)

	if *server == "" || *token == "" {
		return errors.New("--server and --token are required")
	}
	if !strings.HasPrefix(*server, "https://") {
		*server = "https://" + *server
	}
	if *devRoot == "" && !run.Root() {
		return errors.New("join installs a root daemon: run it with sudo (or use --dev-root to try skiff unprivileged)")
	}
	if *name == "" {
		h, _ := os.Hostname()
		*name = "mac-" + nodeNameFrom(h)
	}
	if *nodeIP == "" {
		ip, err := routeTo(*server)
		if err != nil {
			return fmt.Errorf("finding this Mac's address (pass --node-ip): %w", err)
		}
		*nodeIP = ip
	}
	cfg := &config.Config{Server: *server, NodeName: *name, NodeIP: *nodeIP, Namespace: *namespace}
	if *devRoot != "" {
		abs, err := filepath.Abs(*devRoot)
		if err != nil {
			return err
		}
		cfg.Root = abs
	}
	cfg.Defaults()

	fmt.Printf("joining %s as %s\n", cfg.Server, cfg.NodeName)
	if _, err := bootstrap.Join(ctx, cfg.PKIDir(), cfg.Server, *token, cfg.NodeName); err != nil {
		return err
	}
	cfgPath := filepath.Join(cfg.EtcDir(), "config.yaml")
	if err := cfg.Save(cfgPath); err != nil {
		return err
	}
	fmt.Println("  ✓ node certificate issued")
	fmt.Println("  ✓ config written to", cfgPath)
	if cfg.Dev() {
		fmt.Printf("\ndev mode: run it in the foreground with\n  skiff run --config %s\n", cfgPath)
		return nil
	}
	if err := installDaemon(ctx, cfgPath); err != nil {
		return err
	}
	fmt.Println("  ✓ launchd daemon", config.DaemonLabel, "installed and started")
	fmt.Printf("\nlogs: %s/skiff.log\n", cfg.LogDir())
	return nil
}

// nodeNameFrom turns a hostname into a DNS label.
func nodeNameFrom(h string) string {
	h = strings.ToLower(strings.TrimSuffix(strings.SplitN(h, ".", 2)[0], ".local"))
	var b strings.Builder
	for _, r := range h {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "unknown"
	}
	return s
}

// routeTo is the local address the OS would use to reach the server. Nothing
// is sent: a UDP "connection" only picks a route.
func routeTo(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	c, err := net.Dial("udp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

func installDaemon(ctx context.Context, cfgPath string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	if self != binPath {
		if err := copyFile(self, binPath, 0o755); err != nil {
			return fmt.Errorf("installing %s: %w", binPath, err)
		}
	}
	if err := os.MkdirAll("/var/log/skiff", 0o755); err != nil {
		return err
	}
	d := launchd.Domain{Target: "system", Dir: "/Library/LaunchDaemons"}
	return d.Install(ctx, launchd.Job{
		Label:            config.DaemonLabel,
		ProgramArguments: []string{binPath, "run", "--config", cfgPath},
		Restart:          launchd.RestartAlways,
		StdoutPath:       "/var/log/skiff/skiff.log",
		StderrPath:       "/var/log/skiff/skiff.log",
		ExitTimeout:      30,
		ThrottleInterval: 10,
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ---- run

// logs is the daemon's recent output, for kubectl logs on its pod.
var logs = logbuf.New(4 << 20)

func runDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "config file")
	verbose := fs.Bool("v", false, "debug logging")
	_ = fs.Parse(args)
	setupLogging(*verbose, io.MultiWriter(os.Stderr, logs))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !cfg.Dev() && !run.Root() {
		return errors.New("skiff run needs root outside dev mode")
	}
	id, err := bootstrap.Load(cfg.PKIDir(), cfg.Server)
	if err != nil {
		return err
	}
	// A certificate renewed at startup means a fresh process picks it up:
	// let launchd start us again.
	if renewed, err := bootstrap.RenewIfDue(ctx, id, cfg.NodeName); err != nil {
		log.G(ctx).Warnf("certificate renewal: %v", err)
	} else if renewed {
		log.G(ctx).Info("client certificate renewed; restarting")
		return nil
	}
	rc := id.RESTConfig()
	rc.UserAgent = "skiff/" + version
	client, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	facts := node.Gather(ctx)
	ready := make(chan struct{})
	errc := make(chan error, 4)
	kubeletPort := int32(cfg.KubeletPort)
	if kubeletPort < 0 {
		kubeletPort = 0
	}
	go func() {
		errc <- node.Run(ctx, client, node.Spec(cfg.NodeName, cfg.NodeIP, config.ManagedLabel, version, kubeletPort, facts), ready)
	}()
	select {
	case <-ready:
	case err := <-errc:
		return fmt.Errorf("registering node: %w", err)
	}
	log.G(ctx).Infof("node %s registered (macOS %s, %s)", cfg.NodeName, facts.MacOSVersion, facts.Model)
	go node.WatchMACs(ctx, client, cfg.NodeName, facts.MACs, time.Minute, node.MACs)

	// What the kubelet API's metrics pages report.
	recs := &metrics.Reconciles{}
	sampler := &metrics.Sampler{}
	if facts.Battery {
		sampler.Battery = metrics.PmsetBattery
	}

	disabled := map[string]bool{}
	for _, k := range cfg.DisabledKinds {
		disabled[k] = true
	}
	// The reconciler runs as skiff's pod: while the DaemonSet has one on
	// this Mac, and not otherwise.
	pm := pods.New(pods.Config{
		Client: client, NodeName: cfg.NodeName, NodeIP: cfg.NodeIP, Namespace: cfg.Namespace,
		Image: cfg.Image, Version: version,
		Run: func(ctx context.Context, ready func()) error {
			ctrl, err := controller.New(controller.Config{
				Client: client, Dynamic: dyn, NodeName: cfg.NodeName, Namespace: cfg.Namespace,
				StateDir: cfg.StateDir(), Root: cfg.Root, Disabled: disabled,
				Resync:   time.Duration(cfg.ResyncMinutes) * time.Minute,
				OnSynced: ready,
				Observe:  recs.Observe, Forget: recs.Forget,
			})
			if err != nil {
				return err
			}
			return ctrl.Run(ctx)
		},
	})
	go func() { errc <- pm.Run(ctx) }()

	// kubectl logs on that pod (the daemon's recent log), and the Mac's
	// metrics, through the k3s tunnel to a kubelet API on loopback.
	if cfg.KubeletPort > 0 {
		kapi := kubeletapi.New(kubeletapi.Config{
			Supervisor: kubeletapi.Supervisor{
				Server: cfg.Server, NodeName: cfg.NodeName, CAPEM: id.CAPEM,
				CertFile: id.Cert, KeyFile: id.Key,
				PasswordFile: filepath.Join(cfg.PKIDir(), "node-password"),
			},
			NodeIP: cfg.NodeIP, Port: cfg.KubeletPort, Dir: filepath.Join(cfg.PKIDir(), "kubelet"),
			Logs: func(ctx context.Context, ns, pod, container string, o kubeletapi.LogOpts) (io.ReadCloser, error) {
				rns, rname, ok := pm.Running()
				if !ok || ns != rns || pod != rname || container != pods.ContainerName {
					return nil, kubeletapi.ErrNotFound
				}
				return logs.Open(ctx, o.Tail, o.Follow), nil
			},
			Pages: (&metrics.Pages{
				NodeName: cfg.NodeName, Version: version, Start: time.Now(),
				Facts:      metrics.Facts{MacOSVersion: facts.MacOSVersion, Build: facts.Build, Model: facts.Model, Kernel: facts.Kernel},
				Sampler:    sampler,
				Reconciles: recs,
				Pod: func() (metrics.Pod, bool) {
					i, ok := pm.Info()
					return metrics.Pod{Namespace: i.Namespace, Name: i.Name, UID: string(i.UID), Container: pods.ContainerName,
						Start: i.Start, ContainerStart: i.ContainerStart}, ok
				},
			}).Handlers(),
		})
		go func() {
			if err := kapi.Run(ctx); err != nil {
				log.G(ctx).Errorf("kubelet API: %v", err)
			}
		}()
	}
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if renewed, err := bootstrap.RenewIfDue(ctx, id, cfg.NodeName); err != nil {
					log.G(ctx).Warnf("certificate renewal: %v", err)
				} else if renewed {
					log.G(ctx).Info("client certificate renewed; restarting")
					errc <- nil
					return
				}
			}
		}
	}()
	return <-errc
}

// ---- uninstall

func uninstall(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "config file")
	purge := fs.Bool("purge", false, "also delete skiff's config, identity, state and logs")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !cfg.Dev() {
		if !run.Root() {
			return errors.New("uninstall needs root")
		}
		d := launchd.Domain{Target: "system", Dir: "/Library/LaunchDaemons"}
		if err := d.Remove(ctx, config.DaemonLabel); err != nil {
			return err
		}
		fmt.Println("  ✓ daemon stopped and removed")
	}
	if *purge {
		for _, p := range []string{cfg.EtcDir(), cfg.StateDir(), cfg.LogDir()} {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
		if !cfg.Dev() {
			_ = os.Remove(binPath)
		}
		fmt.Println("  ✓ config, identity, state and logs removed")
	}
	fmt.Printf("\nWhat skiff applied (packages, files, settings) stays. Remove the Node with:\n  kubectl delete node %s\n", cfg.NodeName)
	return nil
}
