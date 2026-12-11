package node

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSpecReportsVersion(t *testing.T) {
	n := Spec("mac-test", "192.0.2.1", "skiff.kurpuis.com/managed", "1e8328f", 10250, Facts{})
	if got := n.Status.NodeInfo.KubeletVersion; got != "skiff-1e8328f" {
		t.Fatalf("kubelet version %q", got)
	}
	if n.Status.DaemonEndpoints.KubeletEndpoint.Port != 10250 || n.Status.Capacity.Pods().String() != MaxPods {
		t.Fatalf("kubelet port %d, pods %s", n.Status.DaemonEndpoints.KubeletEndpoint.Port, n.Status.Capacity.Pods())
	}
	if got := KubeletVersion(""); got != "skiff-dev" {
		t.Fatalf("empty version: %q", got)
	}
}

// A Mac that joined before reports the running skiff's version after a
// restart: the Node already exists, and its status is brought up to date.
func TestRunUpdatesVersionOnRestart(t *testing.T) {
	old := Spec("mac-test", "192.0.2.1", "skiff.kurpuis.com/managed", "old", 10250, Facts{})
	client := fake.NewSimpleClientset(old)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go func() {
		_ = Run(ctx, client, Spec("mac-test", "192.0.2.1", "skiff.kurpuis.com/managed", "new", 10250, Facts{}), ready)
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("not ready")
	}
	n, err := client.CoreV1().Nodes().Get(ctx, "mac-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.Status.NodeInfo.KubeletVersion; got != "skiff-new" {
		t.Fatalf("kubelet version after restart %q", got)
	}
}
