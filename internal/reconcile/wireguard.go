package reconcile

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/launchd"
	"github.com/imaustink/skiff/internal/run"
	"golang.org/x/crypto/curve25519"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type wireGuard struct{}

func (wireGuard) Kind() string { return "MacWireGuard" }

const wgDir = "/etc/wireguard"

// wgToolPaths are where Homebrew puts wireguard-tools (Apple silicon, Intel).
var wgToolPaths = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// wgPath is the PATH the tunnel's commands run with: wg-quick needs
// Homebrew's bash 4 and wireguard-go.
const wgPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

type wgUndo struct {
	Name  string   `json:"name"`
	Label string   `json:"label"`
	Files []string `json:"files"`
}

func wgLabel(name string) string { return "com.kurpuis.skiff.wireguard." + name }

// wgKeyPair makes a WireGuard (Curve25519) private key and its public key,
// base64 as `wg genkey | wg pubkey` writes them.
func wgKeyPair() (priv, pub string, err error) {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		return "", "", err
	}
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	p, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(k[:]), base64.StdEncoding.EncodeToString(p), nil
}

// wgPublic is the public key for a base64 private key.
func wgPublic(priv string) (string, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(priv))
	if err != nil || len(k) != 32 {
		return "", errors.New("not a WireGuard private key")
	}
	p, err := curve25519.X25519(k, curve25519.Basepoint)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(p), nil
}

func validWGKey(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

// renderWG writes the wg-quick config. The private key isn't in it: PostUp
// loads it from the key file, so the config holds nothing secret but a
// pre-shared key, if there is one.
func renderWG(id, keyPath string, s v1alpha1.MacWireGuardSpec, psks []string) ([]byte, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by skiff (%s). Changes here are reverted.\n[Interface]\n", id)
	for _, a := range s.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			return nil, fmt.Errorf("address %q needs a prefix, like 192.168.3.10/32", a)
		}
	}
	fmt.Fprintf(&b, "Address = %s\n", strings.Join(s.Addresses, ", "))
	for _, d := range s.DNS {
		if _, err := netip.ParseAddr(d); err != nil {
			return nil, fmt.Errorf("dns %q is not an address", d)
		}
	}
	if len(s.DNS) > 0 {
		fmt.Fprintf(&b, "DNS = %s\n", strings.Join(s.DNS, ", "))
	}
	if s.MTU > 0 {
		fmt.Fprintf(&b, "MTU = %d\n", s.MTU)
	}
	fmt.Fprintf(&b, "PostUp = wg set %%i private-key %s\n", keyPath)
	for i, p := range s.Peers {
		if !validWGKey(p.PublicKey) {
			return nil, fmt.Errorf("peers[%d].publicKey is not a WireGuard key", i)
		}
		fmt.Fprintf(&b, "\n[Peer]\nPublicKey = %s\n", p.PublicKey)
		if psks[i] != "" {
			fmt.Fprintf(&b, "PresharedKey = %s\n", psks[i])
		}
		if p.Endpoint != "" {
			host, port, err := net.SplitHostPort(p.Endpoint)
			if err != nil || host == "" || strings.ContainsAny(p.Endpoint, " \t\r\n") {
				return nil, fmt.Errorf("peers[%d].endpoint %q must be host:port", i, p.Endpoint)
			}
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("peers[%d].endpoint port %q", i, port)
			}
			fmt.Fprintf(&b, "Endpoint = %s\n", p.Endpoint)
		}
		for _, a := range p.AllowedIPs {
			if _, err := netip.ParsePrefix(a); err != nil {
				return nil, fmt.Errorf("peers[%d].allowedIPs: %q is not a network", i, a)
			}
		}
		fmt.Fprintf(&b, "AllowedIPs = %s\n", strings.Join(p.AllowedIPs, ", "))
		if p.PersistentKeepaliveSeconds > 0 {
			fmt.Fprintf(&b, "PersistentKeepalive = %d\n", p.PersistentKeepaliveSeconds)
		}
	}
	return []byte(b.String()), nil
}

// wgWatchJob brings the tunnel up at boot and whenever it's gone (wireguard-go
// exited, or a down left it half torn down), checking every 30 seconds.
// wgIsUp is a shell test for the tunnel being up. On macOS the interface
// is a utunN, not the tunnel's name: wg-quick records which one in
// /var/run/wireguard/<name>.name, and `wg show <name>` always fails.
func wgIsUp(name string) string {
	return fmt.Sprintf(`i=$(cat /var/run/wireguard/%s.name 2>/dev/null) && [ -n "$i" ] && wg show "$i" >/dev/null 2>&1`, name)
}

func wgWatchJob(name, logPath string) launchd.Job {
	script := fmt.Sprintf(`PATH=%s; export PATH
while :; do
  if ! { %s; }; then
    echo "$(date '+%%F %%T') %s is down; bringing it up"
    wg-quick down %s >/dev/null 2>&1
    wg-quick up %s
  fi
  sleep 30
done`, wgPath, wgIsUp(name), name, name, name)
	return launchd.Job{
		Label:            wgLabel(name),
		ProgramArguments: []string{"/bin/sh", "-c", script},
		Restart:          launchd.RestartAlways,
		StdoutPath:       logPath,
		StderrPath:       logPath,
		ExitTimeout:      10,
		ThrottleInterval: 10,
	}
}

func wgToolsInstalled(env *Env) bool {
	for _, d := range wgToolPaths {
		if _, err := os.Stat(env.Path(filepath.Join(d, "wg-quick"))); err == nil {
			return true
		}
	}
	return false
}

func (wireGuard) Apply(env *Env, obj *unstructured.Unstructured) Result {
	w, err := decode[v1alpha1.MacWireGuard](obj)
	if err != nil {
		return failed(err)
	}
	s := w.Spec
	if s.Name == "" || len(s.Name) > 15 || strings.ContainsAny(s.Name, "/ ") {
		return failed(fmt.Errorf("name %q is not a tunnel name", s.Name))
	}
	dir := env.Path(wgDir)
	keyPath, confPath := filepath.Join(dir, s.Name+".key"), filepath.Join(dir, s.Name+".conf")
	logPath := env.Path("/var/log/skiff/wireguard-" + s.Name + ".log")
	label := wgLabel(s.Name)
	d := launchd.Domain{Target: "system", Dir: env.Path("/Library/LaunchDaemons")}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete,
		Undo: mustJSON(wgUndo{Name: s.Name, Label: label, Files: []string{confPath}})}

	if !env.Dev() && !run.Root() {
		return needsRoot([]string{"set up WireGuard tunnel " + s.Name})
	}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if err := wgDown(env, s.Name, label, d, confPath); err != nil {
			return failed(err)
		}
		res.Message = "removed"
		return res
	}

	psks := make([]string, len(s.Peers))
	for i, p := range s.Peers {
		if p.PresharedKeyFrom == nil {
			continue
		}
		b, err := content(env, nil, nil, p.PresharedKeyFrom)
		if err != nil {
			return failed(fmt.Errorf("peers[%d].presharedKeyFrom: %w", i, err))
		}
		if psks[i] = strings.TrimSpace(string(b)); !validWGKey(psks[i]) {
			return failed(fmt.Errorf("peers[%d]: the pre-shared key is not a WireGuard key", i))
		}
	}
	conf, err := renderWG(blockID(obj), filepath.Join(wgDir, s.Name+".key"), s, psks)
	if err != nil {
		return failed(err)
	}

	uid, gid := systemOwner()
	if err := ensureDir(dir, 0o700, uid, gid); err != nil {
		return failed(err)
	}
	// The key: made here once, kept across restarts and config changes.
	var pub string
	var changes []string
	if b, err := os.ReadFile(keyPath); err == nil {
		if pub, err = wgPublic(string(b)); err != nil {
			return failed(fmt.Errorf("%s: %v", keyPath, err))
		}
	} else if errors.Is(err, os.ErrNotExist) {
		priv, p, err := wgKeyPair()
		if err != nil {
			return failed(err)
		}
		if _, err := syncFile(keyPath, []byte(priv+"\n"), 0o600, uid, gid); err != nil {
			return failed(err)
		}
		pub = p
		changes = append(changes, "generated a key")
	} else {
		return failed(permission(err))
	}
	confChanged, err := syncFile(confPath, conf, 0o600, uid, gid)
	if err != nil {
		return failed(err)
	}
	if confChanged {
		changes = append(changes, "wrote "+s.Name+".conf")
	}
	keyMsg := "public key " + pub

	if env.Dev() {
		msg := keyMsg + "; would run the tunnel (dev mode)"
		if len(changes) > 0 {
			msg = strings.Join(changes, ", ") + "; " + msg
		}
		return Result{Phase: v1alpha1.RequiresRoot, Message: msg}
	}
	if !wgToolsInstalled(env) {
		return failed(fmt.Errorf("%s; wg-quick not found: install wireguard-tools (HomebrewFormula wireguard-tools)", keyMsg))
	}

	// A changed config takes effect by restarting the tunnel; the watch job
	// brings it back up.
	if confChanged {
		_, _ = (run.Cmd{Name: "/bin/sh", Args: []string{"-c", "PATH=" + wgPath + " wg-quick down " + s.Name}, Timeout: time.Minute}).Run(env.Ctx)
	}
	job := wgWatchJob(s.Name, logPath)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return failed(err)
	}
	have, _ := d.Plist(label)
	st, _ := d.Status(env.Ctx, label)
	if string(have) != string(job.Plist()) || !st.Loaded {
		if err := d.Install(env.Ctx, job); err != nil {
			return failed(err)
		}
		changes = append(changes, "started the tunnel job")
	}
	state := "up"
	if _, err := (run.Cmd{Name: "/bin/sh", Args: []string{"-c", "PATH=" + wgPath + "; export PATH; " + wgIsUp(s.Name)}, Timeout: 30 * time.Second}).Run(env.Ctx); err != nil {
		state = "coming up"
	}
	res.Message = keyMsg + "; " + state
	if len(changes) > 0 {
		res.Message = strings.Join(changes, ", ") + "; " + res.Message
	}
	return res
}

// wgDown takes a tunnel down and removes its config and job. The key stays:
// it's the Mac's identity to the server, which knows only its public key.
// A Mac that made a new one (the tunnel taken down when a node was renamed,
// say, then brought back) would be cut off until someone updated the
// server, possibly with no way to reach the Mac. Delete the key file by hand
// to rotate it.
func wgDown(env *Env, name, label string, d launchd.Domain, files ...string) error {
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool { return strings.HasSuffix(f, ".key") })
	if env.Dev() { // nothing was started; leave the real Mac alone
		_, err := removeFiles(files...)
		return err
	}
	if err := d.Remove(env.Ctx, label); err != nil {
		return err
	}
	_, _ = (run.Cmd{Name: "/bin/sh", Args: []string{"-c", "PATH=" + wgPath + " wg-quick down " + name}, Timeout: time.Minute}).Run(env.Ctx)
	_, err := removeFiles(files...)
	return err
}

func (wireGuard) Undo(env *Env, undo json.RawMessage) error {
	var u wgUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	return wgDown(env, u.Name, u.Label, launchd.Domain{Target: "system", Dir: env.Path("/Library/LaunchDaemons")}, u.Files...)
}
