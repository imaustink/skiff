// Package node keeps the Mac's Node object: registered, labelled with what
// the Mac is, and holding its lease, so `kubectl get nodes` shows it and a
// closed lid shows as NotReady.
//
// Only Virtual Kubelet's node half runs. No pods run on a Mac: its pod
// capacity is 0 and it carries a NoSchedule taint, so nothing is scheduled
// to it, and nothing would run a pod that was bound to it anyway.
package node

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"

	"github.com/imaustink/skiff/internal/run"
	"github.com/virtual-kubelet/virtual-kubelet/node"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const LabelPrefix = "skiff.kurpuis.com/"

// Facts are what skiff reports about the Mac, as Node labels (for
// nodeSelectors) and NodeInfo.
type Facts struct {
	MacOSVersion string // 26.6.2
	Build        string
	Model        string // Mac16,5
	Kernel       string
	CPUs         string
	MemoryBytes  string
	Battery      bool // a laptop
	Serial       string
	MACs         string // the MACsAnnotation, when registering
}

func Gather(ctx context.Context) Facts {
	o := func(name string, args ...string) string { s, _ := run.Output(ctx, name, args...); return s }
	f := Facts{
		MacOSVersion: o("/usr/bin/sw_vers", "-productVersion"),
		Build:        o("/usr/bin/sw_vers", "-buildVersion"),
		Model:        o("/usr/sbin/sysctl", "-n", "hw.model"),
		Kernel:       o("/usr/bin/uname", "-r"),
		CPUs:         o("/usr/sbin/sysctl", "-n", "hw.ncpu"),
		MemoryBytes:  o("/usr/sbin/sysctl", "-n", "hw.memsize"),
	}
	f.Battery = strings.Contains(o("/usr/bin/pmset", "-g", "batt"), "InternalBattery")
	if m := regexp.MustCompile(`"IOPlatformSerialNumber" = "([^"]+)"`).FindStringSubmatch(o("/usr/sbin/ioreg", "-c", "IOPlatformExpertDevice", "-d", "2")); m != nil {
		f.Serial = m[1]
	}
	f.MACs = MACs()
	return f
}

var labelUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func labelValue(s string) string {
	s = labelUnsafe.ReplaceAllString(s, "-")
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-_.")
}

// Labels are what skiff owns on its Node. People add their own with
// `kubectl label node`; skiff leaves those alone.
func (f Facts) Labels(nodeName, managed string) map[string]string {
	major := f.MacOSVersion
	if i := strings.Index(major, "."); i > 0 {
		major = major[:i]
	}
	l := map[string]string{
		"kubernetes.io/hostname":    nodeName,
		"kubernetes.io/os":          "darwin",
		"kubernetes.io/arch":        runtime.GOARCH,
		managed:                     "true",
		LabelPrefix + "macos":       labelValue(f.MacOSVersion),
		LabelPrefix + "macos-major": labelValue(major),
		LabelPrefix + "model":       labelValue(f.Model),
		LabelPrefix + "laptop":      fmt.Sprint(f.Battery),
	}
	return l
}

// MaxPods is the Node's pod capacity. skiff runs one pod, its own; the
// room is so the scheduler can place it, and refused pods, while they
// fail, don't keep a replacement out.
const MaxPods = "4"

// Spec is the Node skiff registers. version is skiff's own, which the Node
// reports as its kubelet version (kubectl get nodes' VERSION column).
// kubeletPort is where its kubelet API (logs) answers, through the k3s
// tunnel; 0 for none.
func Spec(name, ip, managed, version string, kubeletPort int32, f Facts) *corev1.Node {
	now := metav1.Now()
	cpu := resource.MustParse("0")
	if q, err := resource.ParseQuantity(f.CPUs); err == nil {
		cpu = q
	}
	mem := resource.MustParse("0")
	if q, err := resource.ParseQuantity(f.MemoryBytes); err == nil {
		mem = q
	}
	res := corev1.ResourceList{corev1.ResourcePods: resource.MustParse(MaxPods), corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem}
	cond := func(t corev1.NodeConditionType, s corev1.ConditionStatus, reason, msg string) corev1.NodeCondition {
		return corev1.NodeCondition{Type: t, Status: s, Reason: reason, Message: msg, LastHeartbeatTime: now, LastTransitionTime: now}
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      f.Labels(name, managed),
			Annotations: map[string]string{LabelPrefix + "serial": f.Serial, MACsAnnotation: f.MACs},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{Key: managed, Value: "true", Effect: corev1.TaintEffectNoSchedule}},
		},
		Status: corev1.NodeStatus{
			Phase: corev1.NodeRunning,
			DaemonEndpoints: corev1.NodeDaemonEndpoints{
				KubeletEndpoint: corev1.DaemonEndpoint{Port: kubeletPort},
			},
			Capacity:    res,
			Allocatable: res,
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: ip},
				{Type: corev1.NodeHostName, Address: name},
			},
			NodeInfo: corev1.NodeSystemInfo{
				OperatingSystem:         "darwin",
				Architecture:            runtime.GOARCH,
				OSImage:                 "macOS " + f.MacOSVersion + " (" + f.Build + ")",
				KernelVersion:           f.Kernel,
				KubeletVersion:          KubeletVersion(version),
				ContainerRuntimeVersion: "skiff://launchd",
				MachineID:               f.Serial,
			},
			Conditions: []corev1.NodeCondition{
				cond(corev1.NodeReady, corev1.ConditionTrue, "SkiffReady", "skiff is managing this Mac"),
				cond(corev1.NodeMemoryPressure, corev1.ConditionFalse, "", ""),
				cond(corev1.NodeDiskPressure, corev1.ConditionFalse, "", ""),
				cond(corev1.NodePIDPressure, corev1.ConditionFalse, "", ""),
				cond(corev1.NodeNetworkUnavailable, corev1.ConditionFalse, "", ""),
			},
		},
	}
}

// KubeletVersion is what the Node reports for skiff version v: skiff-<v>.
func KubeletVersion(v string) string {
	if v == "" {
		v = "dev"
	}
	return "skiff-" + v
}

// Run registers the Node and keeps its lease until ctx ends. ready is
// closed once the Node exists.
func Run(ctx context.Context, client kubernetes.Interface, spec *corev1.Node, ready chan<- struct{}) error {
	nc, err := node.NewNodeController(node.NewNaiveNodeProvider(), spec, client.CoreV1().Nodes(),
		node.WithNodeEnableLeaseV1(client.CoordinationV1().Leases(corev1.NamespaceNodeLease), node.DefaultLeaseDuration))
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- nc.Run(ctx) }()
	select {
	case <-nc.Ready():
	case err := <-errc:
		return err
	}
	// VK sets labels only when it creates the Node. On a restart the Node
	// is already there, so bring skiff's own labels up to date (a macOS
	// update changes them) with a patch that leaves everyone else's alone.
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"labels": spec.Labels, "annotations": spec.Annotations,
	}})
	if _, err := client.CoreV1().Nodes().Patch(ctx, spec.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("labelling node: %w", err)
	}
	close(ready)
	return <-errc
}
