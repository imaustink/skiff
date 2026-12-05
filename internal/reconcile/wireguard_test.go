package reconcile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestWGKeys(t *testing.T) {
	priv, pub, err := wgKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if !validWGKey(priv) || !validWGKey(pub) {
		t.Fatalf("bad keys %q %q", priv, pub)
	}
	if got, _ := wgPublic(priv + "\n"); got != pub {
		t.Fatalf("wgPublic = %q, want %q", got, pub)
	}
	// RFC 7748 section 6.1: Alice's private key and public key.
	const alicePriv = "dwdtCnMYpX08FsFyUbJmRd9ML4frwJkqsXf7pR25LCo="
	const alicePub = "hSDwCYkwp1R0i33ctD73Wg2/Og0mOBr066SpjqqbTmo="
	if got, _ := wgPublic(alicePriv); got != alicePub {
		t.Fatalf("RFC 7748 vector: %q", got)
	}
	if _, err := wgPublic("short"); err == nil {
		t.Fatal("accepted a bad key")
	}
}

func TestRenderWG(t *testing.T) {
	_, peer, _ := wgKeyPair()
	psk, _, _ := wgKeyPair()
	s := v1alpha1.MacWireGuardSpec{
		Name: "home", Addresses: []string{"192.168.3.10/32"}, DNS: []string{"192.168.1.1"}, MTU: 1420,
		Peers: []v1alpha1.WireGuardPeerSpec{{
			PublicKey: peer, Endpoint: "vpn.example.com:51820",
			AllowedIPs: []string{"192.168.4.0/24", "192.168.0.0/24"}, PersistentKeepaliveSeconds: 25,
		}},
	}
	got, err := renderWG("MacWireGuard/home", "/etc/wireguard/home.key", s, []string{psk})
	if err != nil {
		t.Fatal(err)
	}
	want := "# Managed by skiff (MacWireGuard/home). Changes here are reverted.\n[Interface]\n" +
		"Address = 192.168.3.10/32\nDNS = 192.168.1.1\nMTU = 1420\n" +
		"PostUp = wg set %i private-key /etc/wireguard/home.key\n\n" +
		"[Peer]\nPublicKey = " + peer + "\nPresharedKey = " + psk + "\n" +
		"Endpoint = vpn.example.com:51820\nAllowedIPs = 192.168.4.0/24, 192.168.0.0/24\nPersistentKeepalive = 25\n"
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	for name, mut := range map[string]func(*v1alpha1.MacWireGuardSpec){
		"address without prefix": func(s *v1alpha1.MacWireGuardSpec) { s.Addresses = []string{"192.168.3.10"} },
		"bad dns":                func(s *v1alpha1.MacWireGuardSpec) { s.DNS = []string{"dns.example"} },
		"bad key":                func(s *v1alpha1.MacWireGuardSpec) { s.Peers[0].PublicKey = "nope" },
		"endpoint no port":       func(s *v1alpha1.MacWireGuardSpec) { s.Peers[0].Endpoint = "vpn.example.com" },
		"endpoint newline":       func(s *v1alpha1.MacWireGuardSpec) { s.Peers[0].Endpoint = "a:1\nPostUp = x:1" },
		"bad allowed":            func(s *v1alpha1.MacWireGuardSpec) { s.Peers[0].AllowedIPs = []string{"everything"} },
	} {
		c := s
		c.Peers = append([]v1alpha1.WireGuardPeerSpec(nil), s.Peers...)
		mut(&c)
		if _, err := renderWG("x", "k", c, []string{""}); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
}

func TestWireGuardDev(t *testing.T) {
	psk, _, _ := wgKeyPair()
	env, _, _ := devEnv(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wg-psk", Namespace: "mac-system"},
		Data:       map[string][]byte{"psk": []byte(psk + "\n")},
	})
	_, peer, _ := wgKeyPair()
	spec := map[string]any{
		"name": "home", "addresses": []string{"192.168.3.10/32"},
		"peers": []map[string]any{{
			"publicKey": peer, "endpoint": "vpn.example.com:51820", "allowedIPs": []string{"192.168.4.0/24"},
			"presharedKeyFrom": map[string]any{"secretKeyRef": map[string]any{"name": "wg-psk", "key": "psk"}},
		}},
	}
	o := obj(t, "MacWireGuard", "home", spec)
	res := wireGuard{}.Apply(env, o)
	if res.Phase != v1alpha1.RequiresRoot || !strings.Contains(res.Message, "generated a key") {
		t.Fatalf("%s: %s", res.Phase, res.Message)
	}
	dir := filepath.Join(env.Root, "etc/wireguard")
	key := strings.TrimSpace(read(t, filepath.Join(dir, "home.key")))
	pub, err := wgPublic(key)
	if err != nil || !strings.Contains(res.Message, "public key "+pub) {
		t.Fatalf("message %q, key pub %q (%v)", res.Message, pub, err)
	}
	conf := read(t, filepath.Join(dir, "home.conf"))
	if strings.Contains(conf, key) || !strings.Contains(conf, "PresharedKey = "+psk+"\n") ||
		!strings.Contains(conf, "PostUp = wg set %i private-key /etc/wireguard/home.key") {
		t.Fatalf("conf:\n%s", conf)
	}
	for _, f := range []string{"home.key", "home.conf"} {
		if st, _ := os.Stat(filepath.Join(dir, f)); st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", f, st.Mode())
		}
	}

	// Again: the key is kept, nothing changes.
	res = wireGuard{}.Apply(env, o)
	if strings.Contains(res.Message, "generated") || strings.Contains(res.Message, "wrote") ||
		!strings.Contains(res.Message, "public key "+pub) {
		t.Fatalf("second apply: %s", res.Message)
	}

	// Absent removes both files.
	spec["ensure"] = "absent"
	res = wireGuard{}.Apply(env, obj(t, "MacWireGuard", "home", spec))
	if res.Phase != v1alpha1.Applied {
		t.Fatalf("absent: %s: %s", res.Phase, res.Message)
	}
	if _, err := os.Stat(filepath.Join(dir, "home.key")); !os.IsNotExist(err) {
		t.Fatal("key still there")
	}
}
