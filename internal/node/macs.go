package node

import (
	"context"
	"encoding/json"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// MACsAnnotation lists the hardware addresses the Mac is on a network with
// now ("aa:bb:cc:dd:ee:ff,..."), so a router's client list can say where it
// is: at home on the Wi-Fi, say, while its WireGuard tunnel is up and its
// node address is the tunnel's. macOS gives each Wi-Fi network a private
// address of its own, so this changes as the Mac moves; skiff keeps it
// current.
const MACsAnnotation = LabelPrefix + "macs"

// MACs are the hardware addresses of the interfaces that have an IPv4
// address now (not a link-local one), sorted. Tunnels and loopback have
// none; the bridges macOS makes for VMs are left out.
func MACs() string {
	ifs, err := net.Interfaces()
	if err != nil {
		return ""
	}
	return macsOf(ifs, func(i net.Interface) []net.Addr { a, _ := i.Addrs(); return a })
}

func macsOf(ifs []net.Interface, addrs func(net.Interface) []net.Addr) string {
	var out []string
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 ||
			len(i.HardwareAddr) == 0 || strings.HasPrefix(i.Name, "bridge") {
			continue
		}
		for _, a := range addrs(i) {
			ipn, ok := a.(*net.IPNet)
			if ok && ipn.IP.To4() != nil && !ipn.IP.IsLinkLocalUnicast() {
				out = append(out, strings.ToLower(i.HardwareAddr.String()))
				break
			}
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// WatchMACs keeps the node's MACsAnnotation current, checking every
// interval, until ctx ends. last is the value the node was registered with.
func WatchMACs(ctx context.Context, client kubernetes.Interface, name, last string, every time.Duration, macs func() string) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := macs()
		if now == last {
			continue
		}
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{MACsAnnotation: now},
		}})
		if _, err := client.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			log.G(ctx).Warnf("updating %s: %v", MACsAnnotation, err)
			continue
		}
		last = now
	}
}
