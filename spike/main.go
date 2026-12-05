// vkspike: Phase 0 of managed-macs. A Virtual Kubelet node with a mock
// provider, joined with a node identity from TLS bootstrap, serving logs on
// the kubelet port. Wired from the low-level node package rather than
// nodeutil.NewNode, because NewNode starts cluster-wide Secret and ConfigMap
// informers, which a system:node identity may not list. nodeutil is avoided
// altogether: its webhook auth drags in most of k8s.io/apiserver (auth.go).
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/virtual-kubelet/virtual-kubelet/log"
	logruslogger "github.com/virtual-kubelet/virtual-kubelet/log/logrus"
	"github.com/virtual-kubelet/virtual-kubelet/node"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

func main() {
	var (
		name        = flag.String("name", "mac-spike", "node name")
		server      = flag.String("server", "", "API server URL")
		token       = flag.String("token", "", "join token, k3s K10 or ferry F10 bootstrap token (first run only)")
		stateDir    = flag.String("state-dir", "./state", "where the node identity lives")
		nodeIP      = flag.String("node-ip", "127.0.0.1", "InternalIP to advertise (the Mac's Tailscale address)")
		port        = flag.Int("port", 10250, "kubelet API port")
		namespace   = flag.String("namespace", "mac-system", "the only namespace whose pods run here")
		servingWait = flag.Duration("serving-wait", 2*time.Minute, "how long to wait for the serving CSR before self-signing")
		verbose     = flag.Bool("v", false, "debug logging")
		k3sTunnel   = flag.Bool("k3s-tunnel", false, "open the k3s agent tunnel so the API server reaches the kubelet port through it")
		clientCA    = flag.String("client-ca", "", "CA that signs the API server's kubelet-client cert, if not the cluster CA (k3s: client-ca.crt)")
	)
	flag.Parse()

	l := logrus.StandardLogger()
	if *verbose {
		l.SetLevel(logrus.DebugLevel)
	}
	log.L = logruslogger.FromLogrus(logrus.NewEntry(l))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *name, *server, *token, *stateDir, net.ParseIP(*nodeIP), *port, *namespace, *servingWait, *k3sTunnel, *clientCA); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, name, server, token, stateDir string, ip net.IP, port int, namespace string, servingWait time.Duration, k3sTunnel bool, clientCAFile string) error {
	id, err := ensureClientCert(ctx, stateDir, server, token, name)
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(id.restConfig())
	if err != nil {
		return err
	}

	nodeSpec := buildNode(name, ip, port)

	// Pods bound to this node only. Secrets/ConfigMaps/Services informers are
	// required by NewPodController but never started: with
	// SkipDownwardAPIResolution the provider resolves references itself, by GET.
	podFactory := informers.NewSharedInformerFactoryWithOptions(client, time.Minute,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = "spec.nodeName=" + name
		}))
	unused := informers.NewSharedInformerFactoryWithOptions(client, time.Minute, informers.WithNamespace(namespace))
	podInformer := podFactory.Core().V1().Pods()

	eb := record.NewBroadcaster()
	eb.StartRecordingToSink(&corev1client.EventSinkImpl{Interface: client.CoreV1().Events("")})
	defer eb.Shutdown()
	recorder := eb.NewRecorder(scheme.Scheme, corev1.EventSource{Component: path.Join(name, "pod-controller")})

	provider := newMockProvider(client, namespace)
	pc, err := node.NewPodController(node.PodControllerConfig{
		PodClient:                 client.CoreV1(),
		PodInformer:               podInformer,
		EventRecorder:             recorder,
		Provider:                  provider,
		SecretInformer:            unused.Core().V1().Secrets(),
		ConfigMapInformer:         unused.Core().V1().ConfigMaps(),
		ServiceInformer:           unused.Core().V1().Services(),
		SkipDownwardAPIResolution: true,
	})
	if err != nil {
		return err
	}

	nc, err := node.NewNodeController(node.NewNaiveNodeProvider(), nodeSpec, client.CoreV1().Nodes(),
		node.WithNodeEnableLeaseV1(client.CoordinationV1().Leases(corev1.NamespaceNodeLease), node.DefaultLeaseDuration))
	if err != nil {
		return err
	}

	// Kubelet API: logs only. mTLS from the API server (its kubelet-client cert
	// is signed by the cluster CA), then TokenReview/SubjectAccessReview, the
	// same delegated auth a kubelet does with webhook mode.
	serving, err := ensureServingCert(ctx, stateDir, id, name, ip, servingWait)
	if err != nil {
		return err
	}
	clientCAPEM := id.caPEM
	if clientCAFile != "" {
		if clientCAPEM, err = os.ReadFile(clientCAFile); err != nil {
			return err
		}
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(clientCAPEM)
	handler := newKubeletAuth(client, name).wrap(api.PodHandler(api.PodHandlerConfig{
		GetContainerLogs: provider.GetContainerLogs,
		GetPodsFromKubernetes: func(context.Context) ([]*corev1.Pod, error) {
			return podInformer.Lister().List(everything())
		},
	}, false))
	ln, err := tls.Listen("tcp", fmt.Sprintf(":%d", port), &tls.Config{
		Certificates: []tls.Certificate{serving},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		return err
	}
	srv := httpServer(handler)
	go srv.Serve(ln) //nolint:errcheck
	defer srv.Close()

	go podFactory.Start(ctx.Done())
	errc := make(chan error, 2)
	go func() { errc <- pc.Run(ctx, 2) }()
	select {
	case <-pc.Ready():
	case err := <-errc:
		return fmt.Errorf("pod controller: %w", err)
	case <-ctx.Done():
		return ctx.Err()
	}
	go func() { errc <- nc.Run(ctx) }()
	if k3sTunnel {
		go func() { errc <- runK3sTunnel(ctx, id, port) }()
	}
	log.G(ctx).Infof("node %s registered; kubelet API on %s:%d", name, ip, port)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func buildNode(name string, ip net.IP, port int) *corev1.Node {
	now := metav1.Now()
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			// NodeRestriction lets a node set kubernetes.io/{hostname,os,arch}
			// and anything outside kubernetes.io/k8s.io. VK's default
			// kubernetes.io/role would be refused, so it is not set.
			Labels: map[string]string{
				"type":                      "virtual-kubelet",
				"kubernetes.io/hostname":    name,
				"kubernetes.io/os":          "darwin",
				"kubernetes.io/arch":        "arm64",
				"skiff.kurpuis.com/managed": "true",
			},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{Key: "skiff.kurpuis.com/managed", Value: "true", Effect: corev1.TaintEffectNoSchedule}},
		},
		Status: corev1.NodeStatus{
			Phase: corev1.NodeRunning,
			Capacity: corev1.ResourceList{
				corev1.ResourcePods:   resource.MustParse("20"),
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourcePods:   resource.MustParse("20"),
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: ip.String()},
				{Type: corev1.NodeHostName, Address: name},
			},
			DaemonEndpoints: corev1.NodeDaemonEndpoints{KubeletEndpoint: corev1.DaemonEndpoint{Port: int32(port)}},
			NodeInfo: corev1.NodeSystemInfo{
				OperatingSystem: "darwin",
				Architecture:    "arm64",
				KubeletVersion:  "v1.37.3-vk-spike",
			},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", Message: "mock provider ready", LastHeartbeatTime: now, LastTransitionTime: now},
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse, LastHeartbeatTime: now, LastTransitionTime: now},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse, LastHeartbeatTime: now, LastTransitionTime: now},
				{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse, LastHeartbeatTime: now, LastTransitionTime: now},
				{Type: corev1.NodeNetworkUnavailable, Status: corev1.ConditionFalse, LastHeartbeatTime: now, LastTransitionTime: now},
			},
		},
	}
}
