package reconcile

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"golang.org/x/crypto/ssh"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ---- shared ---------------------------------------------------------------

// sshFilesUndo removes files, or this resource's block from a file, when the
// resource goes.
type sshFilesUndo struct {
	Remove []string `json:"remove,omitempty"`
	// Block, if set, is removed from File instead.
	File  string `json:"file,omitempty"`
	Block string `json:"block,omitempty"`
}

func undoSSHFiles(undo json.RawMessage) error {
	var u sshFilesUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	for _, p := range u.Remove {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if u.File != "" {
		_, err := spliceFile(u.File, u.Block, nil, false, -1, -1, 0)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

// sshUser resolves the user a per-user SSH resource is for.
func sshUser(name string) (*run.User, error) {
	if name == "" {
		return nil, errors.New("user is required")
	}
	return run.Lookup(name)
}

// userOwner is who a user's file should belong to: the user, when skiff is
// root; left as it falls when skiff already runs as them (dev mode).
func userOwner(u *run.User) (int, int, error) {
	if run.Root() {
		return int(u.UID), int(u.GID), nil
	}
	if u.UID == uint32(os.Getuid()) {
		return -1, -1, nil
	}
	return 0, 0, fmt.Errorf("writing %s's files: %w", u.Name, run.ErrNeedsRoot)
}

// systemOwner is root:wheel for system files; as it falls in dev mode, where
// they're under the dev root.
func systemOwner() (int, int) {
	if run.Root() {
		return 0, 0
	}
	return -1, -1
}

// sshDir is the user's ~/.ssh, created 0700 and theirs if missing.
func sshDir(env *Env, u *run.User) (string, error) {
	dir := env.Path(filepath.Join(u.Home, ".ssh"))
	uid, gid, err := userOwner(u)
	if err != nil {
		return "", err
	}
	return dir, ensureDir(dir, 0o700, uid, gid)
}

func ensureDir(dir string, mode os.FileMode, uid, gid int) error {
	fi, err := os.Stat(dir)
	if err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return permission(err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return permission(err)
	}
	if err := os.Mkdir(dir, mode); err != nil {
		return permission(err)
	}
	if err := os.Chmod(dir, mode); err != nil { // umask
		return err
	}
	if uid >= 0 {
		return os.Chown(dir, uid, gid)
	}
	return nil
}

// syncFile makes path hold want with mode and owner, and reports whether it
// changed anything. It refuses to write through a symlink.
func syncFile(path string, want []byte, mode os.FileMode, uid, gid int) (bool, error) {
	fi, err := os.Lstat(path)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		return false, fmt.Errorf("%s is a symlink; skiff does not write through symlinks", path)
	case err == nil && fi.IsDir():
		return false, fmt.Errorf("%s is a directory", path)
	case err == nil:
		have, rerr := os.ReadFile(path)
		if rerr != nil {
			return false, permission(rerr)
		}
		if bytes.Equal(have, want) && fi.Mode().Perm() == mode.Perm() && !ownerDiffers(fi, uid, gid) {
			return false, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return false, permission(err)
	}
	return true, permission(writeAtomic(path, want, mode, uid, gid))
}

// removeFiles deletes paths that exist and reports whether it deleted any.
func removeFiles(paths ...string) (bool, error) {
	changed := false
	for _, p := range paths {
		err := os.Remove(p)
		if err == nil {
			changed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return changed, permission(err)
		}
	}
	return changed, nil
}

// ---- marked blocks --------------------------------------------------------
//
// authorized_keys and known_hosts are shared files: each resource owns a
// block between markers, and lines outside every block are someone else's.

const (
	blockBegin = "# skiff:begin "
	blockEnd   = "# skiff:end "
)

type blockFile struct {
	free   []string
	order  []string
	blocks map[string][]string
}

func parseBlocks(b []byte) blockFile {
	f := blockFile{blocks: map[string][]string{}}
	cur := ""
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		switch {
		case cur == "" && strings.HasPrefix(line, blockBegin):
			cur = strings.TrimPrefix(line, blockBegin)
			if _, ok := f.blocks[cur]; !ok {
				f.order = append(f.order, cur)
			}
			f.blocks[cur] = f.blocks[cur][:0:0]
		case cur != "" && line == blockEnd+cur:
			cur = ""
		case cur != "":
			f.blocks[cur] = append(f.blocks[cur], line)
		case line != "" || len(f.free) > 0:
			f.free = append(f.free, line)
		}
	}
	for len(f.free) > 0 && f.free[len(f.free)-1] == "" {
		f.free = f.free[:len(f.free)-1]
	}
	return f
}

// set replaces (or, with nil lines, removes) one block.
func (f *blockFile) set(id string, lines []string) {
	if lines == nil {
		delete(f.blocks, id)
		return
	}
	if _, ok := f.blocks[id]; !ok {
		f.order = append(f.order, id)
	}
	f.blocks[id] = lines
}

func (f blockFile) render(exclusive bool) []byte {
	var out []string
	if !exclusive {
		out = append(out, f.free...)
	}
	for _, id := range f.order {
		lines, ok := f.blocks[id]
		if !ok {
			continue
		}
		out = append(out, blockBegin+id)
		out = append(out, lines...)
		out = append(out, blockEnd+id)
	}
	if len(out) == 0 {
		return nil
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// spliceFile sets one block in a shared file. uid -1 keeps the file's
// owner; mode 0 keeps its mode. It reports whether the file changed.
func spliceFile(path, id string, lines []string, exclusive bool, uid, gid int, mode os.FileMode) (bool, error) {
	fi, err := os.Lstat(path)
	var have []byte
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		return false, fmt.Errorf("%s is a symlink; skiff does not write through symlinks", path)
	case err == nil:
		if have, err = os.ReadFile(path); err != nil {
			return false, permission(err)
		}
		if mode == 0 {
			mode = fi.Mode().Perm()
		}
		if uid < 0 && run.Root() {
			uid, gid = statOwner(fi)
		}
	case errors.Is(err, os.ErrNotExist):
		if lines == nil {
			return false, nil
		}
	default:
		return false, permission(err)
	}
	if mode == 0 {
		mode = 0o600
	}
	f := parseBlocks(have)
	f.set(id, lines)
	return syncFile(path, f.render(exclusive), mode, uid, gid)
}

// cleanLines drops blank lines and comments and trims the rest.
func cleanLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func blockID(obj *unstructured.Unstructured) string {
	return obj.GetKind() + "/" + obj.GetName()
}

// ---- MacSSHAuthorizedKeys -------------------------------------------------

type authorizedKeys struct{}

func (authorizedKeys) Kind() string { return "MacSSHAuthorizedKeys" }

type authorizedKeysState struct {
	// GitHub is the keys last fetched per user, used when GitHub can't be
	// reached so a network blip doesn't lock anyone out.
	GitHub map[string][]string `json:"github,omitempty"`
}

var githubUserRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// githubKeysURL is a variable for tests.
var githubKeysURL = "https://github.com/%s.keys"

func fetchGitHubKeys(env *Env, user string) ([]string, error) {
	if !githubUserRE.MatchString(user) {
		return nil, fmt.Errorf("%q is not a GitHub user name", user)
	}
	req, err := http.NewRequestWithContext(env.Ctx, http.MethodGet, fmt.Sprintf(githubKeysURL, user), nil)
	if err != nil {
		return nil, err
	}
	c := http.Client{Timeout: 15 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github.com/%s.keys: %s", user, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, l := range cleanLines(string(b)) {
		keys = append(keys, l+" github:"+user)
	}
	return keys, nil
}

func (authorizedKeys) Apply(env *Env, obj *unstructured.Unstructured) Result {
	ak, err := decode[v1alpha1.MacSSHAuthorizedKeys](obj)
	if err != nil {
		return failed(err)
	}
	s := ak.Spec
	u, err := sshUser(s.User)
	if err != nil {
		return failed(err)
	}
	uid, gid, err := userOwner(u)
	if err != nil {
		return failed(err)
	}
	path := env.Path(filepath.Join(u.Home, ".ssh", "authorized_keys"))
	id := blockID(obj)
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(sshFilesUndo{File: path, Block: id})}

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := spliceFile(path, id, nil, false, uid, gid, 0)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed", false: "absent"}[changed]
		return res
	}

	lines := append([]string{}, s.Keys...)
	for i := range s.KeysFrom {
		b, err := content(env, nil, nil, &s.KeysFrom[i])
		if err != nil {
			return failed(err)
		}
		lines = append(lines, cleanLines(string(b))...)
	}
	var st authorizedKeysState
	_ = json.Unmarshal(env.State, &st)
	if st.GitHub == nil {
		st.GitHub = map[string][]string{}
	}
	var stale []string
	for _, gh := range s.GitHubUsers {
		keys, err := fetchGitHubKeys(env, gh)
		if err != nil {
			cached, ok := st.GitHub[gh]
			if !ok {
				return failed(err)
			}
			keys = cached
			stale = append(stale, gh)
		} else {
			st.GitHub[gh] = keys
		}
		lines = append(lines, keys...)
	}
	if len(s.GitHubUsers) > 0 && env.SetState != nil {
		env.SetState(mustJSON(st))
	}

	var keys []string
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l)); err != nil {
			return failed(fmt.Errorf("key %d is not an authorized_keys line: %v", i+1, err))
		}
		keys = append(keys, l)
	}
	if _, err := sshDir(env, u); err != nil {
		return failed(err)
	}
	if keys == nil {
		keys = []string{}
	}
	changed, err := spliceFile(path, id, keys, s.Exclusive, uid, gid, 0o600)
	if err != nil {
		return failed(err)
	}
	res.Message = fmt.Sprintf("%s for %s", plural(len(keys), "key"), u.Name)
	if changed {
		res.Message = "wrote " + res.Message
	}
	if len(stale) > 0 {
		res.Message += "; GitHub unreachable, kept last keys for " + strings.Join(stale, ", ")
	}
	return res
}

func (authorizedKeys) Undo(env *Env, undo json.RawMessage) error { return undoSSHFiles(undo) }

// ---- MacSSHKnownHosts -----------------------------------------------------

type knownHosts struct{}

func (knownHosts) Kind() string { return "MacSSHKnownHosts" }

func (knownHosts) Apply(env *Env, obj *unstructured.Unstructured) Result {
	kh, err := decode[v1alpha1.MacSSHKnownHosts](obj)
	if err != nil {
		return failed(err)
	}
	s := kh.Spec
	var path string
	uid, gid := systemOwner()
	var u *run.User
	if s.User == "" {
		path = env.Path("/etc/ssh/ssh_known_hosts")
	} else {
		if u, err = sshUser(s.User); err != nil {
			return failed(err)
		}
		if uid, gid, err = userOwner(u); err != nil {
			return failed(err)
		}
		path = env.Path(filepath.Join(u.Home, ".ssh", "known_hosts"))
	}
	id := blockID(obj)
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(sshFilesUndo{File: path, Block: id})}

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := spliceFile(path, id, nil, false, uid, gid, 0)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed", false: "absent"}[changed]
		return res
	}
	entries := []string{}
	for i, e := range s.Entries {
		e = strings.TrimSpace(e)
		if e == "" || strings.HasPrefix(e, "#") {
			continue
		}
		if _, _, _, _, _, err := ssh.ParseKnownHosts([]byte(e)); err != nil {
			return failed(fmt.Errorf("entry %d is not a known_hosts line: %v", i+1, err))
		}
		entries = append(entries, e)
	}
	if u != nil {
		if _, err := sshDir(env, u); err != nil {
			return failed(err)
		}
	}
	changed, err := spliceFile(path, id, entries, s.Exclusive, uid, gid, 0o644)
	if err != nil {
		return failed(err)
	}
	res.Message = plural(len(entries), "entry")
	if changed {
		res.Message = "wrote " + res.Message
	}
	return res
}

func (knownHosts) Undo(env *Env, undo json.RawMessage) error { return undoSSHFiles(undo) }

// ---- MacSSHKey ------------------------------------------------------------

type sshKey struct{}

func (sshKey) Kind() string { return "MacSSHKey" }

// authorizedLine is "type base64 comment".
func authorizedLine(pub ssh.PublicKey, comment string) string {
	l := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	if comment != "" {
		l += " " + comment
	}
	return l
}

func describeKey(line string, pub ssh.PublicKey) string {
	return line + " (" + ssh.FingerprintSHA256(pub) + ")"
}

func (sshKey) Apply(env *Env, obj *unstructured.Unstructured) Result {
	k, err := decode[v1alpha1.MacSSHKey](obj)
	if err != nil {
		return failed(err)
	}
	s := k.Spec
	u, err := sshUser(s.User)
	if err != nil {
		return failed(err)
	}
	uid, gid, err := userOwner(u)
	if err != nil {
		return failed(err)
	}
	name := s.Name
	if name == "" {
		name = "id_ed25519"
	}
	if strings.ContainsAny(name, "/") || name == "." || name == ".." || strings.HasSuffix(name, ".pub") {
		return failed(fmt.Errorf("name %q is not a key file name", name))
	}
	dir := env.Path(filepath.Join(u.Home, ".ssh"))
	priv, pubPath := filepath.Join(dir, name), filepath.Join(dir, name+".pub")
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(sshFilesUndo{Remove: []string{priv, pubPath}})}

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := removeFiles(priv, pubPath)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed", false: "absent"}[changed]
		return res
	}
	if (s.PrivateKeyFrom != nil) == s.Generate {
		return failed(errors.New("set exactly one of privateKeyFrom and generate"))
	}
	comment := s.Comment
	if comment == "" {
		comment = u.Name + "@" + env.NodeName
	}
	if _, err := sshDir(env, u); err != nil {
		return failed(err)
	}

	if s.Generate {
		if b, err := os.ReadFile(priv); err == nil {
			// There already: report it, never replace it.
			if signer, err := ssh.ParsePrivateKey(b); err == nil {
				line := authorizedLine(signer.PublicKey(), comment)
				if pb, err := os.ReadFile(pubPath); err == nil {
					if p, c, _, _, err := ssh.ParseAuthorizedKey(pb); err == nil && bytes.Equal(p.Marshal(), signer.PublicKey().Marshal()) {
						line = authorizedLine(p, c)
					}
				}
				if _, err := syncFile(pubPath, []byte(line+"\n"), 0o644, uid, gid); err != nil {
					return failed(err)
				}
				res.Message = "exists: " + describeKey(line, signer.PublicKey())
				return res
			}
			if pb, err := os.ReadFile(pubPath); err == nil {
				if p, _, _, _, err := ssh.ParseAuthorizedKey(pb); err == nil {
					res.Message = "exists (passphrase): " + describeKey(strings.TrimSpace(string(pb)), p)
					return res
				}
			}
			res.Message = "exists; not readable as an OpenSSH key, left alone"
			return res
		} else if !errors.Is(err, os.ErrNotExist) {
			return failed(permission(err))
		}
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return failed(err)
		}
		block, err := ssh.MarshalPrivateKey(key, comment)
		if err != nil {
			return failed(err)
		}
		sp, _ := ssh.NewPublicKey(pub)
		line := authorizedLine(sp, comment)
		if _, err := syncFile(priv, pem.EncodeToMemory(block), 0o600, uid, gid); err != nil {
			return failed(err)
		}
		if _, err := syncFile(pubPath, []byte(line+"\n"), 0o644, uid, gid); err != nil {
			return failed(err)
		}
		res.Message = "generated: " + describeKey(line, sp)
		return res
	}

	b, err := content(env, nil, nil, s.PrivateKeyFrom)
	if err != nil {
		return failed(err)
	}
	var pub ssh.PublicKey
	signer, err := ssh.ParsePrivateKey(b)
	var missing *ssh.PassphraseMissingError
	switch {
	case err == nil:
		pub = signer.PublicKey()
	case errors.As(err, &missing):
		if s.PublicKey == "" {
			if missing.PublicKey == nil {
				return failed(errors.New("the key has a passphrase: set publicKey"))
			}
			pub = missing.PublicKey
		} else if pub, _, _, _, err = ssh.ParseAuthorizedKey([]byte(s.PublicKey)); err != nil {
			return failed(fmt.Errorf("publicKey: %v", err))
		}
	default:
		return failed(fmt.Errorf("privateKeyFrom is not an OpenSSH private key: %v", err))
	}
	line := authorizedLine(pub, comment)
	c1, err := syncFile(priv, b, 0o600, uid, gid)
	if err != nil {
		return failed(err)
	}
	c2, err := syncFile(pubPath, []byte(line+"\n"), 0o644, uid, gid)
	if err != nil {
		return failed(err)
	}
	res.Message = describeKey(line, pub)
	if c1 || c2 {
		res.Message = "wrote " + res.Message
	}
	return res
}

func (sshKey) Undo(env *Env, undo json.RawMessage) error { return undoSSHFiles(undo) }

// ---- MacSSHConfig ---------------------------------------------------------

type sshConfig struct{}

func (sshConfig) Kind() string { return "MacSSHConfig" }

var sshOptionRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// renderSSHConfig writes Host blocks. Values can't hold newlines: one line
// per option, so a value can't smuggle in another.
func renderSSHConfig(id string, s v1alpha1.MacSSHConfigSpec) ([]byte, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by skiff (%s). Changes here are reverted.\n", id)
	opt := func(k, v string) error {
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%s: newlines are not allowed", k)
		}
		if v != "" {
			fmt.Fprintf(&b, "    %s %s\n", k, v)
		}
		return nil
	}
	yesNo := func(p *bool) string {
		if p == nil {
			return ""
		}
		return map[bool]string{true: "yes", false: "no"}[*p]
	}
	for i, h := range s.Hosts {
		if strings.TrimSpace(h.Host) == "" || strings.ContainsAny(h.Host, "\r\n") {
			return nil, fmt.Errorf("hosts[%d]: host must be one line of patterns", i)
		}
		fmt.Fprintf(&b, "\nHost %s\n", h.Host)
		port := ""
		if h.Port != 0 {
			port = strconv.Itoa(int(h.Port))
		}
		for _, kv := range [][2]string{
			{"HostName", h.HostName}, {"User", h.User}, {"Port", port},
			{"IdentityFile", h.IdentityFile}, {"IdentitiesOnly", yesNo(h.IdentitiesOnly)},
			{"ProxyJump", h.ProxyJump}, {"ForwardAgent", yesNo(h.ForwardAgent)},
		} {
			if err := opt(kv[0], kv[1]); err != nil {
				return nil, fmt.Errorf("hosts[%d]: %w", i, err)
			}
		}
		keys := make([]string, 0, len(h.Options))
		for k := range h.Options {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !sshOptionRE.MatchString(k) {
				return nil, fmt.Errorf("hosts[%d]: %q is not an option name", i, k)
			}
			if err := opt(k, h.Options[k]); err != nil {
				return nil, fmt.Errorf("hosts[%d]: %w", i, err)
			}
		}
	}
	if s.ExtraConfig != "" {
		b.WriteString("\n" + strings.TrimRight(s.ExtraConfig, "\n") + "\n")
	}
	return []byte(b.String()), nil
}

// checkSSHConfig has ssh parse the file on its own, which catches unknown
// options and bad values before anyone's ssh trips on them.
func checkSSHConfig(env *Env, b []byte) error {
	tmp, err := os.CreateTemp("", "skiff-ssh-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	if _, err := (run.Cmd{Name: "/usr/bin/ssh", Args: []string{"-G", "-F", tmp.Name(), "skiff-check.invalid"}, Timeout: 30 * time.Second}).Run(env.Ctx); err != nil {
		return fmt.Errorf("ssh rejects this config: %v", err)
	}
	return nil
}

const userIncludeLine = "Include config.d/skiff-*.conf"

// ensureUserInclude puts the Include for skiff's files at the top of
// ~/.ssh/config: Include only applies to what comes after it, and options
// before the first Host apply to every host.
func ensureUserInclude(path string, uid, gid int) (bool, error) {
	have, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, permission(err)
	}
	for _, l := range strings.Split(string(have), "\n") {
		if strings.TrimSpace(l) == userIncludeLine {
			return false, nil
		}
	}
	want := "# Added by skiff: SSH config managed from the cluster.\n" + userIncludeLine + "\n"
	if len(have) > 0 {
		want += "\n" + string(have)
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return syncFile(path, []byte(want), mode, uid, gid)
}

func (sshConfig) Apply(env *Env, obj *unstructured.Unstructured) Result {
	c, err := decode[v1alpha1.MacSSHConfig](obj)
	if err != nil {
		return failed(err)
	}
	s := c.Spec
	var path string
	var u *run.User
	uid, gid := systemOwner()
	mode := os.FileMode(0o644)
	if s.User == "" {
		path = env.Path("/etc/ssh/ssh_config.d/050-skiff-" + obj.GetName() + ".conf")
	} else {
		if u, err = sshUser(s.User); err != nil {
			return failed(err)
		}
		if uid, gid, err = userOwner(u); err != nil {
			return failed(err)
		}
		path = env.Path(filepath.Join(u.Home, ".ssh", "config.d", "skiff-"+obj.GetName()+".conf"))
		mode = 0o600
	}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(sshFilesUndo{Remove: []string{path}})}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := removeFiles(path)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed", false: "absent"}[changed]
		return res
	}
	want, err := renderSSHConfig(blockID(obj), s)
	if err != nil {
		return failed(err)
	}
	if err := checkSSHConfig(env, want); err != nil {
		return failed(err)
	}
	var changes []string
	if u != nil {
		dir, err := sshDir(env, u)
		if err != nil {
			return failed(err)
		}
		if err := ensureDir(filepath.Join(dir, "config.d"), 0o700, uid, gid); err != nil {
			return failed(err)
		}
		added, err := ensureUserInclude(filepath.Join(dir, "config"), uid, gid)
		if err != nil {
			return failed(err)
		}
		if added {
			changes = append(changes, "added Include to ~/.ssh/config")
		}
	} else if err := ensureDir(filepath.Dir(path), 0o755, uid, gid); err != nil {
		return failed(err)
	}
	changed, err := syncFile(path, want, mode, uid, gid)
	if err != nil {
		return failed(err)
	}
	if changed {
		changes = append([]string{"wrote " + filepath.Base(path)}, changes...)
	}
	if len(changes) == 0 {
		res.Message = plural(len(s.Hosts), "host") + " match"
	} else {
		res.Message = strings.Join(changes, "; ")
	}
	return res
}

func (sshConfig) Undo(env *Env, undo json.RawMessage) error { return undoSSHFiles(undo) }

// ---- MacSSHServer ---------------------------------------------------------

type sshServer struct{}

func (sshServer) Kind() string { return "MacSSHServer" }

const (
	sshdDropIn   = "/etc/ssh/sshd_config.d/000-skiff.conf"
	sshdBanner   = "/etc/ssh/skiff-banner"
	sshdUserCA   = "/etc/ssh/skiff-user-ca.pub"
	sshdBinary   = "/usr/sbin/sshd"
	sshdTestTime = 30 * time.Second
)

func renderSSHD(id string, s v1alpha1.MacSSHServerSpec) (dropIn, banner, ca []byte, err error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by skiff (%s). Changes here are reverted.\n", id)
	put := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s %s\n", k, v)
		}
	}
	yesNo := func(p *bool) string {
		if p == nil {
			return ""
		}
		return map[bool]string{true: "yes", false: "no"}[*p]
	}
	num := func(p *int32) string {
		if p == nil {
			return ""
		}
		return strconv.Itoa(int(*p))
	}
	for _, l := range [][]string{s.AllowUsers, s.AllowGroups, s.DenyUsers, s.DenyGroups, s.AuthorizedKeysFile} {
		for _, v := range l {
			if v == "" || strings.ContainsAny(v, " \t\r\n") {
				return nil, nil, nil, fmt.Errorf("%q: list entries are single words", v)
			}
		}
	}
	put("PasswordAuthentication", yesNo(s.PasswordAuthentication))
	put("KbdInteractiveAuthentication", yesNo(s.KbdInteractiveAuthentication))
	put("PubkeyAuthentication", yesNo(s.PubkeyAuthentication))
	put("PermitRootLogin", s.PermitRootLogin)
	put("PermitEmptyPasswords", yesNo(s.PermitEmptyPasswords))
	put("AllowUsers", strings.Join(s.AllowUsers, " "))
	put("AllowGroups", strings.Join(s.AllowGroups, " "))
	put("DenyUsers", strings.Join(s.DenyUsers, " "))
	put("DenyGroups", strings.Join(s.DenyGroups, " "))
	put("MaxAuthTries", num(s.MaxAuthTries))
	put("LoginGraceTime", num(s.LoginGraceTimeSeconds))
	put("ClientAliveInterval", num(s.ClientAliveIntervalSeconds))
	put("ClientAliveCountMax", num(s.ClientAliveCountMax))
	put("X11Forwarding", yesNo(s.X11Forwarding))
	put("AllowTcpForwarding", s.AllowTCPForwarding)
	put("AllowAgentForwarding", yesNo(s.AllowAgentForwarding))
	put("GatewayPorts", s.GatewayPorts)
	put("AuthorizedKeysFile", strings.Join(s.AuthorizedKeysFile, " "))
	if s.Banner != "" {
		put("Banner", sshdBanner)
		banner = []byte(strings.TrimRight(s.Banner, "\n") + "\n")
	}
	if len(s.TrustedUserCAKeys) > 0 {
		var lines []string
		for i, k := range s.TrustedUserCAKeys {
			k = strings.TrimSpace(k)
			if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k)); err != nil || strings.Contains(k, "\n") {
				return nil, nil, nil, fmt.Errorf("trustedUserCAKeys[%d] is not a public key", i)
			}
			lines = append(lines, k)
		}
		put("TrustedUserCAKeys", sshdUserCA)
		ca = []byte(strings.Join(lines, "\n") + "\n")
	}
	if s.ExtraConfig != "" {
		b.WriteString(strings.TrimRight(s.ExtraConfig, "\n") + "\n")
	}
	return []byte(b.String()), banner, ca, nil
}

func (sshServer) Apply(env *Env, obj *unstructured.Unstructured) Result {
	sv, err := decode[v1alpha1.MacSSHServer](obj)
	if err != nil {
		return failed(err)
	}
	s := sv.Spec
	dropIn, bannerPath, caPath := env.Path(sshdDropIn), env.Path(sshdBanner), env.Path(sshdUserCA)
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(sshFilesUndo{Remove: []string{dropIn, bannerPath, caPath}})}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := removeFiles(dropIn, bannerPath, caPath)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed the drop-in", false: "absent"}[changed]
		return res
	}
	conf, banner, ca, err := renderSSHD(blockID(obj), s)
	if err != nil {
		return failed(err)
	}
	if !env.Dev() && !run.Root() {
		return needsRoot([]string{"write " + sshdDropIn})
	}
	uid, gid := systemOwner()
	if err := ensureDir(filepath.Dir(dropIn), 0o755, uid, gid); err != nil {
		return failed(err)
	}
	old, oldErr := os.ReadFile(dropIn)

	var changes []string
	for _, f := range []struct {
		path string
		want []byte
		name string
	}{{bannerPath, banner, "banner"}, {caPath, ca, "user CAs"}} {
		var changed bool
		if f.want == nil {
			changed, err = removeFiles(f.path)
		} else {
			changed, err = syncFile(f.path, f.want, 0o644, uid, gid)
		}
		if err != nil {
			return failed(err)
		}
		if changed {
			changes = append(changes, f.name)
		}
	}
	changed, err := syncFile(dropIn, conf, 0o644, uid, gid)
	if err != nil {
		return failed(err)
	}
	if changed {
		changes = append(changes, "sshd config")
	}
	if len(changes) == 0 {
		res.Message = "matches"
		return res
	}
	if env.Dev() {
		res.Message = "wrote " + strings.Join(changes, ", ") + " (not checked with sshd -t in dev mode)"
		return res
	}
	// sshd -t reads the whole config, drop-ins included, as the next login
	// will. Roll back what it rejects: a broken config locks everyone out.
	if _, err := (run.Cmd{Name: sshdBinary, Args: []string{"-t"}, Timeout: sshdTestTime}).Run(env.Ctx); err != nil {
		if oldErr == nil {
			_ = writeAtomic(dropIn, old, 0o644, uid, gid)
		} else {
			_ = os.Remove(dropIn)
		}
		return failed(fmt.Errorf("sshd rejected the config, rolled back: %v", err))
	}
	res.Message = "wrote " + strings.Join(changes, ", ")
	return res
}

func (sshServer) Undo(env *Env, undo json.RawMessage) error { return undoSSHFiles(undo) }

// ---- MacSSHHostKey --------------------------------------------------------

type sshHostKey struct{}

func (sshHostKey) Kind() string { return "MacSSHHostKey" }

func hostKeyType(raw any) (string, error) {
	switch k := raw.(type) {
	case *ed25519.PrivateKey, ed25519.PrivateKey:
		return "ed25519", nil
	case *ecdsa.PrivateKey:
		return "ecdsa", nil
	case *rsa.PrivateKey:
		if k.N.BitLen() < 3072 {
			return "", fmt.Errorf("RSA host keys need at least 3072 bits, this one has %d", k.N.BitLen())
		}
		return "rsa", nil
	}
	return "", fmt.Errorf("unsupported host key type %T", raw)
}

func (sshHostKey) Apply(env *Env, obj *unstructured.Unstructured) Result {
	hk, err := decode[v1alpha1.MacSSHHostKey](obj)
	if err != nil {
		return failed(err)
	}
	b, err := content(env, nil, nil, &hk.Spec.PrivateKeyFrom)
	if err != nil {
		return failed(err)
	}
	raw, err := ssh.ParseRawPrivateKey(b)
	if err != nil {
		return failed(fmt.Errorf("privateKeyFrom is not an OpenSSH private key without a passphrase: %v", err))
	}
	typ, err := hostKeyType(raw)
	if err != nil {
		return failed(err)
	}
	signer, err := ssh.NewSignerFromKey(raw)
	if err != nil {
		return failed(err)
	}
	if !env.Dev() && !run.Root() {
		return needsRoot([]string{"install the " + typ + " host key"})
	}
	priv := env.Path("/etc/ssh/ssh_host_" + typ + "_key")
	line := authorizedLine(signer.PublicKey(), "root@"+env.NodeName)
	uid, gid := systemOwner()
	if err := ensureDir(filepath.Dir(priv), 0o755, uid, gid); err != nil {
		return failed(err)
	}
	c1, err := syncFile(priv, b, 0o600, uid, gid)
	if err != nil {
		return failed(err)
	}
	c2, err := syncFile(priv+".pub", []byte(line+"\n"), 0o644, uid, gid)
	if err != nil {
		return failed(err)
	}
	msg := typ + " host key " + ssh.FingerprintSHA256(signer.PublicKey())
	if c1 || c2 {
		msg = "installed " + msg
	}
	return applied("%s", msg)
}

func (sshHostKey) Undo(env *Env, undo json.RawMessage) error { return nil }

func statOwner(fi os.FileInfo) (int, int) {
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid)
}

func ownerDiffers(fi os.FileInfo, uid, gid int) bool {
	if uid < 0 {
		return false
	}
	u, g := statOwner(fi)
	return u != uid || g != gid
}

// plural is "1 key", "2 keys", "1 entry", "3 entries".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if word == "entry" {
		return fmt.Sprintf("%d entries", n)
	}
	return fmt.Sprintf("%d %ss", n, word)
}
