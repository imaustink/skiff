package node

import (
	"context"
	"net"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestMACsOf(t *testing.T) {
	hw := func(s string) net.HardwareAddr { a, _ := net.ParseMAC(s); return a }
	up := net.FlagUp | net.FlagBroadcast
	ifs := []net.Interface{
		{Name: "en0", Flags: up, HardwareAddr: hw("3A:21:00:00:F2:97")},                // Wi-Fi, on a network
		{Name: "en1", Flags: up, HardwareAddr: hw("3e:00:00:1b:00:c0")},                // Thunderbolt, no address
		{Name: "en7", Flags: up, HardwareAddr: hw("00:11:22:33:44:55")},                // Ethernet, link-local only
		{Name: "en8", Flags: net.FlagBroadcast, HardwareAddr: hw("00:11:22:33:44:66")}, // down
		{Name: "en9", Flags: up, HardwareAddr: hw("00:11:22:33:44:77")},                // Ethernet, on a network
		{Name: "bridge100", Flags: up, HardwareAddr: hw("7a:00:00:0c:61:64")},          // a VM bridge
		{Name: "utun8", Flags: net.FlagUp | net.FlagPointToPoint},                      // the tunnel
		{Name: "lo0", Flags: net.FlagUp | net.FlagLoopback},
	}
	ipn := func(s string) net.Addr { ip, n, _ := net.ParseCIDR(s); n.IP = ip; return n }
	addrs := map[string][]net.Addr{
		"en0":       {ipn("fe80::1/64"), ipn("192.0.2.29/24")},
		"en7":       {ipn("169.254.3.4/16")},
		"en8":       {ipn("192.0.2.30/24")},
		"en9":       {ipn("198.51.100.7/24")},
		"bridge100": {ipn("203.0.113.1/24")},
		"utun8":     {ipn("192.0.2.110/32")},
		"lo0":       {ipn("127.0.0.1/8")},
	}
	got := macsOf(ifs, func(i net.Interface) []net.Addr { return addrs[i.Name] })
	if want := "00:11:22:33:44:77,3a:21:00:00:f2:97"; got != want {
		t.Fatalf("macsOf = %q, want %q", got, want)
	}
}

func TestWatchMACs(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mac-a",
		Annotations: map[string]string{MACsAnnotation: "aa:aa:aa:aa:aa:aa", "other": "kept"}}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		WatchMACs(ctx, client, "mac-a", "aa:aa:aa:aa:aa:aa", time.Millisecond, func() string { return "bb:bb:bb:bb:bb:bb" })
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := client.CoreV1().Nodes().Get(ctx, "mac-a", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if n.Annotations[MACsAnnotation] == "bb:bb:bb:bb:bb:bb" {
			if n.Annotations["other"] != "kept" {
				t.Fatalf("other annotations changed: %v", n.Annotations)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("annotation not updated: %v", n.Annotations)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
