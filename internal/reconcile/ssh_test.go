package reconcile

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
)

func newKey(t *testing.T, comment string) (pubLine string, privPEM []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	blk, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		t.Fatal(err)
	}
	return authorizedLine(sp, comment), pem.EncodeToMemory(blk)
}

// devEnv is dev mode under a temp dir, as the current user.
func devEnv(t *testing.T, objs ...*corev1.Secret) (*Env, *run.User, *json.RawMessage) {
	t.Helper()
	if run.Root() {
		t.Skip("dev-mode tests run unprivileged")
	}
	var state json.RawMessage
	client := fake.NewClientset()
	for _, s := range objs {
		_, _ = client.CoreV1().Secrets("mac-system").Create(context.Background(), s, metav1.CreateOptions{})
	}
	env := &Env{
		Ctx: context.Background(), NodeName: "mac-test", Namespace: "mac-system",
		Client: client, Root: t.TempDir(),
		SetState: func(b json.RawMessage) { state = b },
	}
	return env, run.Self(), &state
}

func obj(t *testing.T, kind, name string, spec any) *unstructured.Unstructured {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"apiVersion": "skiff.kurpuis.com/v1alpha1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": "mac-system"},
		"spec":     spec,
	})
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(b); err != nil {
		t.Fatal(err)
	}
	return u
}

func mustApply(t *testing.T, r Reconciler, env *Env, o *unstructured.Unstructured) Result {
	t.Helper()
	res := r.Apply(env, o)
	if res.Phase != v1alpha1.Applied {
		t.Fatalf("%s: %s: %s", o.GetName(), res.Phase, res.Message)
	}
	return res
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBlocks(t *testing.T) {
	have := "ssh-ed25519 AAAA hand\n\n# skiff:begin A/x\nold\n# skiff:end A/x\nlater-by-hand\n"
	f := parseBlocks([]byte(have))
	if strings.Join(f.free, "|") != "ssh-ed25519 AAAA hand||later-by-hand" {
		t.Fatalf("free = %q", f.free)
	}
	f.set("A/x", []string{"new"})
	f.set("B/y", []string{"b1", "b2"})
	got := string(f.render(false))
	want := "ssh-ed25519 AAAA hand\n\nlater-by-hand\n# skiff:begin A/x\nnew\n# skiff:end A/x\n# skiff:begin B/y\nb1\nb2\n# skiff:end B/y\n"
	if got != want {
		t.Fatalf("render:\n%s\nwant:\n%s", got, want)
	}
	// Stable: parsing what was rendered gives the same file.
	if again := string(parseBlocks([]byte(got)).render(false)); again != got {
		t.Fatalf("not stable:\n%s", again)
	}
	f.set("A/x", nil)
	if got := string(f.render(true)); got != "# skiff:begin B/y\nb1\nb2\n# skiff:end B/y\n" {
		t.Fatalf("exclusive, A removed:\n%s", got)
	}
	f.set("B/y", nil)
	if got := f.render(true); got != nil {
		t.Fatalf("empty: %q", got)
	}
}

func TestAuthorizedKeys(t *testing.T) {
	k1, _ := newKey(t, "one")
	k2, _ := newKey(t, "two")
	gh, _ := newKey(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/octocat.keys" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, gh)
	}))
	defer srv.Close()
	old := githubKeysURL
	githubKeysURL = srv.URL + "/%s.keys"
	defer func() { githubKeysURL = old }()

	env, u, state := devEnv(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "more", Namespace: "mac-system"},
		Data:       map[string][]byte{"keys": []byte("# comment\n" + k2 + "\n")},
	})
	path := env.Path(filepath.Join(u.Home, ".ssh", "authorized_keys"))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("ssh-ed25519 AAAAhand by-hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := authorizedKeys{}
	spec := map[string]any{
		"user": u.Name, "keys": []string{k1},
		"keysFrom":    []map[string]any{{"secretKeyRef": map[string]any{"name": "more", "key": "keys"}}},
		"githubUsers": []string{"octocat"},
	}
	res := mustApply(t, r, env, obj(t, "MacSSHAuthorizedKeys", "alice", spec))
	if res.Message != "wrote 3 keys for "+u.Name {
		t.Fatalf("message %q", res.Message)
	}
	got := read(t, path)
	for _, want := range []string{"by-hand", k1, k2, gh + " github:octocat", "# skiff:begin MacSSHAuthorizedKeys/alice"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if res := r.Apply(env, obj(t, "MacSSHAuthorizedKeys", "alice", spec)); res.Message != "3 keys for "+u.Name {
		t.Errorf("second apply %q", res.Message)
	}

	// GitHub down: the cached keys stay.
	if !strings.Contains(string(*state), "octocat") {
		t.Fatalf("state %s", *state)
	}
	env.State = *state
	githubKeysURL = "http://127.0.0.1:1/%s.keys"
	res = mustApply(t, r, env, obj(t, "MacSSHAuthorizedKeys", "alice", spec))
	if !strings.Contains(res.Message, "kept last keys for octocat") || !strings.Contains(read(t, path), gh) {
		t.Fatalf("cache: %q\n%s", res.Message, read(t, path))
	}

	// A second, exclusive resource drops the hand-added key, keeps alice's.
	mustApply(t, r, env, obj(t, "MacSSHAuthorizedKeys", "ops", map[string]any{"user": u.Name, "keys": []string{k2}, "exclusive": true}))
	got = read(t, path)
	if strings.Contains(got, "by-hand") || !strings.Contains(got, k1) {
		t.Fatalf("exclusive:\n%s", got)
	}

	// Undo takes out only its own block.
	if err := r.Undo(env, res.Undo); err != nil {
		t.Fatal(err)
	}
	got = read(t, path)
	if strings.Contains(got, k1) || !strings.Contains(got, "MacSSHAuthorizedKeys/ops") {
		t.Fatalf("undo:\n%s", got)
	}

	if res := r.Apply(env, obj(t, "MacSSHAuthorizedKeys", "bad", map[string]any{"user": u.Name, "keys": []string{"not a key"}})); res.Phase != v1alpha1.Failed {
		t.Errorf("bad key: %s %s", res.Phase, res.Message)
	}
}

func TestSSHKeyGenerate(t *testing.T) {
	env, u, _ := devEnv(t)
	r := sshKey{}
	o := obj(t, "MacSSHKey", "gen", map[string]any{"user": u.Name, "generate": true})
	res := mustApply(t, r, env, o)
	if !strings.HasPrefix(res.Message, "generated: ssh-ed25519 ") || !strings.Contains(res.Message, u.Name+"@mac-test (SHA256:") {
		t.Fatalf("message %q", res.Message)
	}
	dir := env.Path(filepath.Join(u.Home, ".ssh"))
	priv := read(t, filepath.Join(dir, "id_ed25519"))
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("~/.ssh mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(dir, "id_ed25519")); fi.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", fi.Mode().Perm())
	}
	again := mustApply(t, r, env, o)
	if !strings.HasPrefix(again.Message, "exists: ") || read(t, filepath.Join(dir, "id_ed25519")) != priv {
		t.Fatalf("regenerated: %q", again.Message)
	}
	if strings.TrimPrefix(again.Message, "exists: ") != strings.TrimPrefix(res.Message, "generated: ") {
		t.Errorf("public key changed: %q vs %q", again.Message, res.Message)
	}
	if err := r.Undo(env, res.Undo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "id_ed25519")); !os.IsNotExist(err) {
		t.Errorf("undo left the key")
	}
}

func TestSSHKeyFromSecret(t *testing.T) {
	pub, priv := newKey(t, "deploy")
	env, u, _ := devEnv(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "deploy", Namespace: "mac-system"},
		Data:       map[string][]byte{"k": priv},
	})
	r := sshKey{}
	o := obj(t, "MacSSHKey", "deploy", map[string]any{
		"user": u.Name, "name": "id_deploy", "comment": "deploy",
		"privateKeyFrom": map[string]any{"secretKeyRef": map[string]any{"name": "deploy", "key": "k"}},
	})
	res := mustApply(t, r, env, o)
	dir := env.Path(filepath.Join(u.Home, ".ssh"))
	if read(t, filepath.Join(dir, "id_deploy")) != string(priv) || read(t, filepath.Join(dir, "id_deploy.pub")) != pub+"\n" {
		t.Fatal("files don't match the secret")
	}
	if !strings.HasPrefix(res.Message, "wrote ") {
		t.Errorf("message %q", res.Message)
	}
	if again := mustApply(t, r, env, o); strings.HasPrefix(again.Message, "wrote") {
		t.Errorf("rewrote unchanged key: %q", again.Message)
	}
	if res := r.Apply(env, obj(t, "MacSSHKey", "both", map[string]any{"user": u.Name, "generate": true, "privateKeyFrom": map[string]any{"secretKeyRef": map[string]any{"name": "deploy", "key": "k"}}})); res.Phase != v1alpha1.Failed {
		t.Errorf("generate and privateKeyFrom together: %s", res.Phase)
	}
}

func TestSSHConfigUser(t *testing.T) {
	env, u, _ := devEnv(t)
	dir := env.Path(filepath.Join(u.Home, ".ssh"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("Host old\n    User me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := sshConfig{}
	o := obj(t, "MacSSHConfig", "hosts", map[string]any{
		"user": u.Name,
		"hosts": []map[string]any{
			{"host": "nas", "hostName": "nas.home.arpa", "port": 2222, "identitiesOnly": true},
			{"host": "*", "options": map[string]string{"ServerAliveInterval": "30", "AddKeysToAgent": "yes"}},
		},
	})
	res := mustApply(t, r, env, o)
	if !strings.Contains(res.Message, "added Include") {
		t.Errorf("message %q", res.Message)
	}
	conf := read(t, filepath.Join(dir, "config"))
	if !strings.HasPrefix(conf, "# Added by skiff") || !strings.Contains(conf, "Include config.d/skiff-*.conf\n\nHost old") {
		t.Fatalf("config:\n%s", conf)
	}
	got := read(t, filepath.Join(dir, "config.d", "skiff-hosts.conf"))
	want := "# Managed by skiff (MacSSHConfig/hosts). Changes here are reverted.\n\nHost nas\n    HostName nas.home.arpa\n    Port 2222\n    IdentitiesOnly yes\n\nHost *\n    AddKeysToAgent yes\n    ServerAliveInterval 30\n"
	if got != want {
		t.Fatalf("rendered:\n%s\nwant:\n%s", got, want)
	}
	if again := mustApply(t, r, env, o); again.Message != "2 hosts match" {
		t.Errorf("second apply %q", again.Message)
	}
	if strings.Count(read(t, filepath.Join(dir, "config")), "Include") != 1 {
		t.Error("Include added twice")
	}
	// ssh itself rejects an unknown option.
	if res := r.Apply(env, obj(t, "MacSSHConfig", "bad", map[string]any{"user": u.Name, "hosts": []map[string]any{{"host": "x", "options": map[string]string{"NoSuchOption": "1"}}}})); res.Phase != v1alpha1.Failed || !strings.Contains(res.Message, "ssh rejects") {
		t.Errorf("unknown option: %s %s", res.Phase, res.Message)
	}
	// A newline can't smuggle in another option.
	if res := r.Apply(env, obj(t, "MacSSHConfig", "inj", map[string]any{"user": u.Name, "hosts": []map[string]any{{"host": "x", "user": "a\nProxyCommand evil"}}})); res.Phase != v1alpha1.Failed {
		t.Errorf("newline accepted")
	}
}

func TestSSHServerDev(t *testing.T) {
	env, _, _ := devEnv(t)
	ca, _ := newKey(t, "ca")
	no := false
	r := sshServer{}
	o := obj(t, "MacSSHServer", "sshd", v1alpha1.MacSSHServerSpec{
		PasswordAuthentication: &no, PermitRootLogin: "no", AllowGroups: []string{"admin", "staff"},
		Banner: "hello", TrustedUserCAKeys: []string{ca},
	})
	res := mustApply(t, r, env, o)
	got := read(t, env.Path(sshdDropIn))
	for _, want := range []string{"PasswordAuthentication no\n", "PermitRootLogin no\n", "AllowGroups admin staff\n", "Banner /etc/ssh/skiff-banner\n", "TrustedUserCAKeys /etc/ssh/skiff-user-ca.pub\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "PubkeyAuthentication") {
		t.Error("unset option written")
	}
	if read(t, env.Path(sshdUserCA)) != ca+"\n" || read(t, env.Path(sshdBanner)) != "hello\n" {
		t.Error("banner or CA file wrong")
	}
	if again := mustApply(t, r, env, o); again.Message != "matches" {
		t.Errorf("second apply %q", again.Message)
	}
	// Dropping the banner removes its file.
	mustApply(t, r, env, obj(t, "MacSSHServer", "sshd", v1alpha1.MacSSHServerSpec{PermitRootLogin: "no"}))
	if _, err := os.Stat(env.Path(sshdBanner)); !os.IsNotExist(err) {
		t.Error("banner file left behind")
	}
	if err := r.Undo(env, res.Undo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(env.Path(sshdDropIn)); !os.IsNotExist(err) {
		t.Error("undo left the drop-in")
	}
}

func TestSSHHostKeyAndKnownHosts(t *testing.T) {
	pub, priv := newKey(t, "")
	env, _, _ := devEnv(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: "mac-system"},
		Data:       map[string][]byte{"key": priv},
	})
	res := mustApply(t, sshHostKey{}, env, obj(t, "MacSSHHostKey", "h", map[string]any{
		"privateKeyFrom": map[string]any{"secretKeyRef": map[string]any{"name": "host", "key": "key"}},
	}))
	if !strings.HasPrefix(res.Message, "installed ed25519 host key SHA256:") {
		t.Errorf("message %q", res.Message)
	}
	if !strings.HasPrefix(read(t, env.Path("/etc/ssh/ssh_host_ed25519_key.pub")), pub+" root@mac-test") {
		t.Error("public host key wrong")
	}

	kh := knownHosts{}
	mustApply(t, kh, env, obj(t, "MacSSHKnownHosts", "home", map[string]any{
		"entries": []string{"nas.home.arpa " + pub, "@cert-authority *.home.arpa " + pub},
	}))
	got := read(t, env.Path("/etc/ssh/ssh_known_hosts"))
	if !strings.Contains(got, "@cert-authority *.home.arpa") {
		t.Fatalf("known_hosts:\n%s", got)
	}
	if res := kh.Apply(env, obj(t, "MacSSHKnownHosts", "bad", map[string]any{"entries": []string{"nas.home.arpa"}})); res.Phase != v1alpha1.Failed {
		t.Errorf("bad entry accepted")
	}
}
