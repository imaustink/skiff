package reconcile

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ---- MacUserPackage
//
// Each manager runs as the package's user, with the manager's own
// directory first in PATH (npm's `#!/usr/bin/env node` must find the Node
// it belongs to). What's installed comes from the manager's own list,
// cached briefly so a pass over 30 extensions lists them once.

type userPackage struct {
	mu       sync.Mutex
	lists    map[string]map[string]bool // binary+uid -> installed names
	listedAt map[string]time.Time
}

func (*userPackage) Kind() string { return "MacUserPackage" }

var (
	pypiSep      = regexp.MustCompile(`[-_.]+`)
	majorVersion = regexp.MustCompile(`^v[0-9]+$`)
)

type userPkgUndo struct {
	User    string                  `json:"user"`
	Manager v1alpha1.PackageManager `json:"manager"`
	Name    string                  `json:"name"`
	Command string                  `json:"command,omitempty"`
}

// ---- finding the manager

// managerCandidates are where each manager usually is, in order.
func managerCandidates(m v1alpha1.PackageManager, home string) []string {
	switch m {
	case v1alpha1.ManagerNPM:
		var c []string
		if v := nvmDefault(home); v != "" {
			c = append(c, filepath.Join(home, ".nvm/versions/node", v, "bin/npm"))
		}
		return append(c, "/opt/homebrew/bin/npm", "/usr/local/bin/npm")
	case v1alpha1.ManagerPipx:
		return []string{filepath.Join(home, ".local/bin/pipx"), "/opt/homebrew/bin/pipx", "/usr/local/bin/pipx"}
	case v1alpha1.ManagerCargo:
		return []string{filepath.Join(home, ".cargo/bin/cargo"), "/opt/homebrew/bin/cargo", "/usr/local/bin/cargo"}
	case v1alpha1.ManagerGo:
		return []string{"/opt/homebrew/bin/go", "/usr/local/go/bin/go", "/usr/local/bin/go"}
	case v1alpha1.ManagerVSCode:
		const code = "Visual Studio Code.app/Contents/Resources/app/bin/code"
		return []string{"/Applications/" + code, filepath.Join(home, "Applications", code), "/opt/homebrew/bin/code", "/usr/local/bin/code"}
	}
	return nil
}

func findManager(m v1alpha1.PackageManager, command, home string) (string, error) {
	if command != "" {
		if _, err := os.Stat(command); err != nil {
			return "", fmt.Errorf("command %s: %w", command, err)
		}
		return command, nil
	}
	c := managerCandidates(m, home)
	for _, p := range c {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found (looked in %s); install it, or set command", m, strings.Join(c, ", "))
}

// nvmDefault is the installed Node version nvm's default alias names
// ("v22.14.0"), or "" without nvm or a default.
func nvmDefault(home string) string {
	dir := filepath.Join(home, ".nvm")
	ents, err := os.ReadDir(filepath.Join(dir, "versions/node"))
	if err != nil {
		return ""
	}
	var installed []string
	for _, e := range ents {
		installed = append(installed, e.Name())
	}
	alias := "default"
	for range 5 { // aliases can name aliases: default -> lts/* -> lts/jod
		b, err := os.ReadFile(filepath.Join(dir, "alias", alias))
		if err != nil {
			break
		}
		alias = strings.TrimSpace(string(b))
	}
	return nvmPick(alias, installed)
}

// nvmPick resolves a version alias ("22", "v22.14", "node") against the
// installed versions: the highest that matches, or "".
func nvmPick(alias string, installed []string) string {
	alias = strings.TrimPrefix(alias, "v")
	best := ""
	for _, v := range installed {
		n := strings.TrimPrefix(v, "v")
		ok := alias == "node" || alias == "stable" || n == alias || strings.HasPrefix(n, alias+".")
		if ok && (best == "" || versionLess(best, v)) {
			best = v
		}
	}
	return best
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

// ---- running it

func (r *userPackage) cmd(env *Env, u *run.User, bin string, args ...string) (run.Result, error) {
	path := filepath.Dir(bin) + ":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	return run.Cmd{
		Name: bin, Args: args, As: u, Timeout: 30 * time.Minute,
		Env: []string{"PATH=" + path, "NO_COLOR=1", "npm_config_fund=false", "npm_config_update_notifier=false"},
	}.Run(env.Ctx)
}

// userInstallArgs is the command line that installs a package.
func userInstallArgs(s v1alpha1.MacUserPackageSpec) []string {
	at := func(sep string) string {
		if s.Source != "" {
			return s.Source
		}
		if s.Version != "" {
			return s.Name + sep + s.Version
		}
		return s.Name
	}
	switch s.Manager {
	case v1alpha1.ManagerNPM:
		return []string{"install", "--global", at("@")}
	case v1alpha1.ManagerPipx:
		return []string{"install", at("==")}
	case v1alpha1.ManagerCargo:
		args := []string{"install", s.Name}
		if s.Version != "" {
			args = append(args, "--version", s.Version)
		}
		if s.Source != "" {
			args = append(args, "--git", s.Source)
		}
		return args
	case v1alpha1.ManagerGo:
		v := s.Version
		if v == "" {
			v = "latest"
		}
		return []string{"install", s.Name + "@" + v}
	case v1alpha1.ManagerVSCode:
		return []string{"--install-extension", at("@")}
	}
	return nil
}

func userUninstallArgs(m v1alpha1.PackageManager, name string) []string {
	switch m {
	case v1alpha1.ManagerNPM:
		return []string{"uninstall", "--global", name}
	case v1alpha1.ManagerPipx, v1alpha1.ManagerCargo:
		return []string{"uninstall", name}
	case v1alpha1.ManagerVSCode:
		return []string{"--uninstall-extension", name}
	}
	return nil // go: skiff deletes the binary
}

// ---- what's installed

// pkgKey is how a manager compares names: pipx normalizes like PyPI, and
// VS Code extension IDs ignore case.
func pkgKey(m v1alpha1.PackageManager, name string) string {
	switch m {
	case v1alpha1.ManagerPipx:
		return strings.ToLower(pypiSep.ReplaceAllString(name, "-"))
	case v1alpha1.ManagerVSCode:
		return strings.ToLower(name)
	}
	return name
}

func parseNPMList(out string) (map[string]bool, error) {
	var l struct {
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return nil, fmt.Errorf("reading npm ls: %w", err)
	}
	m := map[string]bool{}
	for n := range l.Dependencies {
		m[n] = true
	}
	return m, nil
}

func parsePipxList(out string) (map[string]bool, error) {
	var l struct {
		Venvs map[string]json.RawMessage `json:"venvs"`
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return nil, fmt.Errorf("reading pipx list: %w", err)
	}
	m := map[string]bool{}
	for n := range l.Venvs {
		m[pkgKey(v1alpha1.ManagerPipx, n)] = true
	}
	return m, nil
}

// parseCargoList reads `cargo install --list`: a line per crate,
// "name v1.2.3:" or "name v1.2.3 (source):", then its binaries indented.
func parseCargoList(out string) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		if l == "" || l[0] == ' ' || l[0] == '\t' {
			continue
		}
		if f := strings.Fields(l); len(f) > 0 {
			m[f[0]] = true
		}
	}
	return m
}

func parseLines(out string, m v1alpha1.PackageManager) map[string]bool {
	set := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			set[pkgKey(m, l)] = true
		}
	}
	return set
}

// list is what the manager has installed, keyed by pkgKey.
func (r *userPackage) list(env *Env, u *run.User, m v1alpha1.PackageManager, bin string) (map[string]bool, error) {
	key := fmt.Sprintf("%s|%d", bin, u.UID)
	r.mu.Lock()
	if t, ok := r.listedAt[key]; ok && time.Since(t) < 30*time.Second {
		l := r.lists[key]
		r.mu.Unlock()
		return l, nil
	}
	r.mu.Unlock()

	var (
		set map[string]bool
		err error
	)
	switch m {
	case v1alpha1.ManagerNPM:
		// npm ls exits 1 for problems in the tree (an extraneous or invalid
		// package) but still lists it.
		out, rerr := r.cmd(env, u, bin, "ls", "--global", "--depth=0", "--json")
		if set, err = parseNPMList(out.Stdout); err != nil && rerr != nil {
			err = rerr
		}
	case v1alpha1.ManagerPipx:
		var out run.Result
		if out, err = r.cmd(env, u, bin, "list", "--json"); err == nil {
			set, err = parsePipxList(out.Stdout)
		}
	case v1alpha1.ManagerCargo:
		var out run.Result
		if out, err = r.cmd(env, u, bin, "install", "--list"); err == nil {
			set = parseCargoList(out.Stdout)
		}
	case v1alpha1.ManagerVSCode:
		var out run.Result
		if out, err = r.cmd(env, u, bin, "--list-extensions"); err == nil {
			set = parseLines(out.Stdout, m)
		}
	default:
		return nil, fmt.Errorf("%s has no list", m)
	}
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.lists == nil {
		r.lists, r.listedAt = map[string]map[string]bool{}, map[string]time.Time{}
	}
	r.lists[key], r.listedAt[key] = set, time.Now()
	r.mu.Unlock()
	return set, nil
}

func (r *userPackage) invalidate() {
	r.mu.Lock()
	r.lists, r.listedAt = nil, nil
	r.mu.Unlock()
}

// ---- go: no list, so the binary is the record

// goBinName is the command `go install` makes for a package path:
// golang.org/x/tools/cmd/goimports -> goimports, example.com/tool/v2 -> tool.
func goBinName(pkg string) string {
	parts := strings.Split(strings.TrimSuffix(pkg, "/"), "/")
	last := parts[len(parts)-1]
	if len(parts) > 1 && majorVersion.MatchString(last) {
		last = parts[len(parts)-2]
	}
	return last
}

// goModPath reads the package path `go version -m` prints for a binary.
func goModPath(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "path" {
			return f[1]
		}
	}
	return ""
}

// goBin is where `go install` puts the package's binary for this user.
func (r *userPackage) goBin(env *Env, u *run.User, bin, pkg string) (string, error) {
	out, err := r.cmd(env, u, bin, "env", "GOBIN", "GOPATH")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(out.Stdout, "\n"), "\n")
	dir := ""
	if len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
		dir = strings.TrimSpace(lines[0])
	} else if len(lines) > 1 {
		dir = filepath.Join(filepath.SplitList(strings.TrimSpace(lines[1]))[0], "bin")
	}
	if dir == "" {
		return "", errors.New("go env: no GOBIN or GOPATH")
	}
	return filepath.Join(dir, goBinName(pkg)), nil
}

// goState says whether pkg is installed at path: yes, no, or another
// package's binary is there.
func (r *userPackage) goState(env *Env, u *run.User, bin, path, pkg string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	out, err := r.cmd(env, u, bin, "version", "-m", path)
	if err != nil {
		return false, fmt.Errorf("%s is there but isn't a Go binary skiff can read: %w", path, err)
	}
	if got := goModPath(out.Stdout); got != pkg {
		return false, fmt.Errorf("%s is from %s, not %s", path, got, pkg)
	}
	return true, nil
}

// ---- Apply and Undo

func (r *userPackage) Apply(env *Env, obj *unstructured.Unstructured) Result {
	p, err := decode[v1alpha1.MacUserPackage](obj)
	if err != nil {
		return failed(err)
	}
	s := p.Spec
	if s.Source != "" && s.Manager == v1alpha1.ManagerGo {
		return failed(errors.New("source isn't used with go: put a version in version"))
	}
	u, err := lookupUser(s.User)
	if err != nil {
		return failed(err)
	}
	bin, err := findManager(s.Manager, s.Command, u.Home)
	if err != nil {
		if ensureOf(s.Ensure) == v1alpha1.Absent {
			return applied("not installed (no %s)", s.Manager)
		}
		return failed(err)
	}

	var have bool
	var goPath string
	if s.Manager == v1alpha1.ManagerGo {
		if goPath, err = r.goBin(env, u, bin, s.Name); err == nil {
			have, err = r.goState(env, u, bin, goPath, s.Name)
		}
	} else {
		var set map[string]bool
		if set, err = r.list(env, u, s.Manager, bin); err == nil {
			have = set[pkgKey(s.Manager, s.Name)]
		}
	}
	if err != nil {
		return failed(err)
	}

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if !have {
			return applied("not installed")
		}
		if err := r.remove(env, u, s.Manager, bin, s.Name, goPath); err != nil {
			return failed(err)
		}
		return applied("uninstalled")
	}
	res := applied("installed with %s", bin)
	if !have {
		if _, err := r.cmd(env, u, bin, userInstallArgs(s)...); err != nil {
			return failed(err)
		}
		r.invalidate()
		res.Message = "installed just now with " + bin
	}
	res.RemoveOnDelete = s.RemoveOnDelete
	res.Undo = mustJSON(userPkgUndo{User: s.User, Manager: s.Manager, Name: s.Name, Command: s.Command})
	return res
}

func (r *userPackage) remove(env *Env, u *run.User, m v1alpha1.PackageManager, bin, name, goPath string) error {
	defer r.invalidate()
	if m == v1alpha1.ManagerGo {
		return os.Remove(goPath)
	}
	_, err := r.cmd(env, u, bin, userUninstallArgs(m, name)...)
	return err
}

func (r *userPackage) Undo(env *Env, undo json.RawMessage) error {
	var x userPkgUndo
	if err := json.Unmarshal(undo, &x); err != nil {
		return err
	}
	u, err := lookupUser(x.User)
	if err != nil {
		return err
	}
	bin, err := findManager(x.Manager, x.Command, u.Home)
	if err != nil {
		return nil // the manager is gone, and its packages with it
	}
	var goPath string
	if x.Manager == v1alpha1.ManagerGo {
		if goPath, err = r.goBin(env, u, bin, x.Name); err != nil {
			return err
		}
		if have, err := r.goState(env, u, bin, goPath, x.Name); err != nil || !have {
			return err
		}
	} else {
		set, err := r.list(env, u, x.Manager, bin)
		if err != nil {
			return err
		}
		if !set[pkgKey(x.Manager, x.Name)] {
			return nil
		}
	}
	return r.remove(env, u, x.Manager, bin, x.Name, goPath)
}
