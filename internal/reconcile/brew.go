package reconcile

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func decodeBase64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// brew runs Homebrew as the user who owns its prefix: Homebrew refuses to
// run as root, and a prefix owned by root breaks every later `brew` the
// user runs.
type brew struct {
	mu         sync.Mutex
	lists      map[string][]string // "formula" | "cask" | "tap"
	listedAt   map[string]time.Time
	lastUpdate time.Time
}

func (b *brew) bin() (string, error) {
	for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("Homebrew is not installed (no /opt/homebrew/bin/brew or /usr/local/bin/brew)")
}

func (b *brew) run(env *Env, args ...string) (run.Result, error) {
	bin, err := b.bin()
	if err != nil {
		return run.Result{}, err
	}
	u, err := b.ownerByUID(bin)
	if err != nil {
		return run.Result{}, err
	}
	return run.Cmd{
		Name: bin, Args: args, As: u, Timeout: 30 * time.Minute,
		Env: []string{
			"HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_ENV_HINTS=1", "HOMEBREW_NO_ANALYTICS=1",
			"HOMEBREW_NO_INSTALL_CLEANUP=1", "NONINTERACTIVE=1",
		},
	}.Run(env.Ctx)
}

func (b *brew) ownerByUID(bin string) (*run.User, error) {
	fi, err := os.Stat(filepath.Dir(filepath.Dir(bin)))
	if err != nil {
		return nil, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid == 0 {
		return nil, fmt.Errorf("the Homebrew prefix is owned by root; Homebrew will not run as root")
	}
	return run.LookupID(st.Uid)
}

// list returns installed formulae, casks or taps, cached briefly: one pass
// over many packages should not run `brew list` for each.
func (b *brew) list(env *Env, what string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lists == nil {
		b.lists, b.listedAt = map[string][]string{}, map[string]time.Time{}
	}
	if t, ok := b.listedAt[what]; ok && time.Since(t) < 30*time.Second {
		return b.lists[what], nil
	}
	var args []string
	switch what {
	case "tap":
		args = []string{"tap"}
	default:
		args = []string{"list", "--" + what, "--full-name", "-1"}
	}
	r, err := b.run(env, args...)
	if err != nil {
		return nil, err
	}
	out := strings.Fields(r.Stdout)
	b.lists[what], b.listedAt[what] = out, time.Now()
	return out, nil
}

func (b *brew) invalidate() {
	b.mu.Lock()
	b.listedAt = nil
	b.lists = nil
	b.mu.Unlock()
}

// update runs `brew update` at most hourly, before installing.
func (b *brew) update(env *Env) {
	b.mu.Lock()
	due := time.Since(b.lastUpdate) > time.Hour
	if due {
		b.lastUpdate = time.Now()
	}
	b.mu.Unlock()
	if due {
		_, _ = b.run(env, "update", "--quiet")
	}
}

// installed matches a spec name against `brew list --full-name`, where core
// packages appear bare and tapped ones as user/repo/name.
func installed(list []string, name string) bool {
	short := name[strings.LastIndex(name, "/")+1:]
	for _, l := range list {
		if l == name || (!strings.Contains(name, "/") && l == short) || strings.TrimPrefix(name, "homebrew/core/") == l || strings.TrimPrefix(name, "homebrew/cask/") == l {
			return true
		}
	}
	return false
}

// ---- HomebrewTap

type brewTap struct{ b *brew }

func (r *brewTap) Kind() string { return "HomebrewTap" }

type tapUndo struct {
	Name    string `json:"name"`
	Trusted bool   `json:"trusted,omitempty"`
}

// trustedTaps returns the taps Homebrew trusts, lower-case, or ok=false
// for a Homebrew without `brew trust` (before 7), which trusts every tap.
func (b *brew) trustedTaps(env *Env) (taps map[string]bool, ok bool, err error) {
	r, err := b.run(env, "trust", "--json=v1")
	if err != nil {
		if noTrustCommand(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	taps, err = parseTrusted(r.Stdout)
	return taps, err == nil, err
}

func noTrustCommand(err error) bool {
	return strings.Contains(err.Error(), "Unknown command")
}

// parseTrusted reads `brew trust --json=v1`.
func parseTrusted(out string) (map[string]bool, error) {
	var t struct {
		Taps []string `json:"taps"`
	}
	if err := json.Unmarshal([]byte(out), &t); err != nil {
		return nil, fmt.Errorf("reading brew trust --json=v1: %w", err)
	}
	taps := map[string]bool{}
	for _, n := range t.Taps {
		taps[strings.ToLower(n)] = true
	}
	return taps, nil
}

func (r *brewTap) Apply(env *Env, obj *unstructured.Unstructured) Result {
	t, err := decode[v1alpha1.HomebrewTap](obj)
	if err != nil {
		return failed(err)
	}
	taps, err := r.b.list(env, "tap")
	if err != nil {
		return failed(err)
	}
	have := installed(taps, strings.ToLower(t.Spec.Name))
	if ensureOf(t.Spec.Ensure) == v1alpha1.Absent {
		if have {
			if _, err := r.b.run(env, "untap", t.Spec.Name); err != nil {
				return failed(err)
			}
			r.b.invalidate()
			return applied("untapped")
		}
		return applied("not tapped")
	}
	res := applied("tapped")
	if !have {
		args := []string{"tap", t.Spec.Name}
		if t.Spec.URL != "" {
			args = append(args, t.Spec.URL)
		}
		if _, err := r.b.run(env, args...); err != nil {
			return failed(err)
		}
		r.b.invalidate()
		res.Message = "tapped just now"
	}
	if t.Spec.Trusted {
		trusted, supported, err := r.b.trustedTaps(env)
		if err != nil {
			return failed(err)
		}
		switch {
		case !supported:
			res.Message += "; this Homebrew trusts every tap"
		case !trusted[strings.ToLower(t.Spec.Name)]:
			if _, err := r.b.run(env, "trust", "--tap", t.Spec.Name); err != nil {
				return failed(err)
			}
			res.Message += ", trusted just now"
		default:
			res.Message += ", trusted"
		}
	}
	res.RemoveOnDelete, res.Undo = t.Spec.RemoveOnDelete, mustJSON(tapUndo{t.Spec.Name, t.Spec.Trusted})
	return res
}

func (r *brewTap) Undo(env *Env, undo json.RawMessage) error {
	var u tapUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	_, err := r.b.run(env, "untap", u.Name)
	r.b.invalidate()
	if err == nil && u.Trusted {
		if _, uerr := r.b.run(env, "untrust", "--tap", u.Name); uerr != nil && !noTrustCommand(uerr) {
			return uerr
		}
	}
	return err
}

// ---- HomebrewFormula and HomebrewCask

type brewPackage struct {
	b    *brew
	cask bool
}

func (r *brewPackage) Kind() string {
	if r.cask {
		return "HomebrewCask"
	}
	return "HomebrewFormula"
}

func (r *brewPackage) flag() string {
	if r.cask {
		return "cask"
	}
	return "formula"
}

type pkgUndo struct {
	Name string `json:"name"`
	// Service: stop the formula's service before uninstalling it.
	Service bool `json:"service,omitempty"`
}

// installArgs is the `brew install` command line for a package.
func installArgs(flag, name string, adopt bool) []string {
	args := []string{"install", "--" + flag}
	if adopt {
		args = append(args, "--adopt")
	}
	return append(args, name)
}

// installHint adds what to do about the usual reason a cask fails to
// install: an app (or font, binary…) already there, outside Homebrew. The
// texts are Homebrew's (cask/artifact/moved.rb).
func installHint(err error, name string, adopt bool) error {
	msg := err.Error()
	switch {
	case !adopt && strings.Contains(msg, "It seems there is already a"):
		return fmt.Errorf("%w; set adopt: true to take over what's there", err)
	case adopt && strings.Contains(msg, "is different from the one being installed"):
		return fmt.Errorf("%w; what's there isn't the cask's version, so it can't be adopted: replace it once on the Mac with brew install --cask --force %s", err, name)
	}
	return err
}

// serviceInfo is the part of `brew services info --json` skiff reads.
type serviceInfo struct {
	Loaded   bool   `json:"loaded"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
}

func parseServiceInfo(out string) (serviceInfo, error) {
	var l []serviceInfo
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return serviceInfo{}, fmt.Errorf("reading brew services info: %w", err)
	}
	if len(l) == 0 {
		return serviceInfo{}, errors.New("brew services info: no service")
	}
	return l[0], nil
}

// serviceAction is the `brew services` subcommand that takes a service from
// what it is to what the spec wants, or "" when it's there already.
func serviceAction(want v1alpha1.ServiceState, s serviceInfo) string {
	switch want {
	case v1alpha1.ServiceStarted:
		if !s.Loaded {
			return "start"
		}
		if s.Status == "error" {
			return "restart"
		}
	case v1alpha1.ServiceStopped:
		if s.Loaded {
			return "stop"
		}
	}
	return ""
}

// service brings a formula's service to the state the spec wants and says
// what it did.
func (r *brewPackage) service(env *Env, name string, want v1alpha1.ServiceState) (string, error) {
	out, err := r.b.run(env, "services", "info", "--json", name)
	if err != nil {
		return "", err
	}
	info, err := parseServiceInfo(out.Stdout)
	if err != nil {
		return "", err
	}
	action := serviceAction(want, info)
	if action == "" {
		return "service " + string(want), nil
	}
	if _, err := r.b.run(env, "services", action, name); err != nil {
		return "", fmt.Errorf("brew services %s %s: %w", action, name, err)
	}
	if action == "restart" {
		return "service restarted just now (it had exited with an error)", nil
	}
	return "service " + string(want) + " just now", nil
}

func (r *brewPackage) Apply(env *Env, obj *unstructured.Unstructured) Result {
	var (
		spec    v1alpha1.HomebrewPackageSpec
		adopt   bool
		service v1alpha1.ServiceState
	)
	if r.cask {
		c, err := decode[v1alpha1.HomebrewCask](obj)
		if err != nil {
			return failed(err)
		}
		spec, adopt = c.Spec.HomebrewPackageSpec, c.Spec.Adopt
	} else {
		f, err := decode[v1alpha1.HomebrewFormula](obj)
		if err != nil {
			return failed(err)
		}
		spec, service = f.Spec.HomebrewPackageSpec, f.Spec.Service
	}
	list, err := r.b.list(env, r.flag())
	if err != nil {
		return failed(err)
	}
	have := installed(list, spec.Name)
	if ensureOf(spec.Ensure) == v1alpha1.Absent {
		if !have {
			return applied("not installed")
		}
		if _, err := r.b.run(env, "uninstall", "--"+r.flag(), spec.Name); err != nil {
			return failed(err)
		}
		r.b.invalidate()
		return applied("uninstalled")
	}
	res := applied("installed")
	switch {
	case !have:
		r.b.update(env)
		if _, err := r.b.run(env, installArgs(r.flag(), spec.Name, adopt)...); err != nil {
			return failed(installHint(err, spec.Name, adopt))
		}
		r.b.invalidate()
		res.Message = "installed just now"
		if adopt {
			res.Message = "installed (adopted) just now"
		}
	case spec.Upgrade:
		out, err := r.b.run(env, "outdated", "--"+r.flag(), "--quiet", spec.Name)
		if err == nil && strings.TrimSpace(out.Stdout) != "" {
			r.b.update(env)
			if _, err := r.b.run(env, "upgrade", "--"+r.flag(), spec.Name); err != nil {
				return failed(err)
			}
			r.b.invalidate()
			res.Message = "upgraded just now"
		} else {
			res.Message = "installed, up to date"
		}
	}
	if service != "" {
		msg, err := r.service(env, spec.Name, service)
		if err != nil {
			return failed(err)
		}
		res.Message += "; " + msg
	}
	res.RemoveOnDelete, res.Undo = spec.RemoveOnDelete, mustJSON(pkgUndo{spec.Name, service == v1alpha1.ServiceStarted})
	return res
}

func (r *brewPackage) Undo(env *Env, undo json.RawMessage) error {
	var u pkgUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	list, err := r.b.list(env, r.flag())
	if err != nil || !installed(list, u.Name) {
		return err
	}
	if u.Service {
		// Best effort: uninstall goes ahead if the service is already gone.
		_, _ = r.b.run(env, "services", "stop", u.Name)
	}
	_, err = r.b.run(env, "uninstall", "--"+r.flag(), u.Name)
	r.b.invalidate()
	return err
}

// ---- MacAppStoreApp

type masApp struct{ b *brew }

func (r *masApp) Kind() string { return "MacAppStoreApp" }

type masUndo struct {
	AppID int64 `json:"appID"`
}

func (r *masApp) find() (string, *run.User, error) {
	var bin string
	for _, p := range []string{"/opt/homebrew/bin/mas", "/usr/local/bin/mas"} {
		if _, err := os.Stat(p); err == nil {
			bin = p
		}
	}
	if bin == "" {
		return "", nil, fmt.Errorf("mas is not installed (add a HomebrewFormula named mas)")
	}
	u, err := lookupUser("$(CONSOLE_USER)")
	if err != nil {
		return "", nil, fmt.Errorf("the App Store needs a signed-in console user: %w", err)
	}
	return bin, u, nil
}

// masChange is `mas install` or `mas uninstall`. Those need root, and get it
// by running themselves again with sudo, which has nobody to ask for a
// password here. So start mas the way its sudo would: as root, with SUDO_UID
// and SUDO_GID naming the user it then acts as, dropping root except to run
// the installer and to change an app's owner. sudo would also have started
// it in that user's login session, where the App Store's agents are; a
// daemon isn't in it, which is what asuser is for.
func masChange(bin string, u *run.User, verb string, appID int64) run.Cmd {
	uid, gid := fmt.Sprint(u.UID), fmt.Sprint(u.GID)
	return run.Cmd{
		Name: "/bin/launchctl",
		Args: []string{"asuser", uid, bin, verb, fmt.Sprint(appID)},
		Env: []string{
			"HOME=" + u.Home, "SUDO_USER=" + u.Name, "SUDO_UID=" + uid, "SUDO_GID=" + gid,
			"MAS_NO_AUTO_INDEX=1",
		},
		Timeout: 30 * time.Minute,
	}
}

func (r *masApp) change(env *Env, verb string, appID int64) error {
	if !run.Root() {
		return fmt.Errorf("mas %s %d: %w", verb, appID, run.ErrNeedsRoot)
	}
	bin, u, err := r.find()
	if err != nil {
		return err
	}
	_, err = masChange(bin, u, verb, appID).Run(env.Ctx)
	return err
}

// installed looks for the app's receipt, and asks mas only when there is
// none in /Applications (the App Store can install to another volume). mas
// finds apps through Spotlight, so while its index is off or being rebuilt
// `mas list` leaves out apps that are there.
func (r *masApp) installed(env *Env, appID int64) (bool, error) {
	if hasReceipt("/Applications", appID) {
		return true, nil
	}
	ids, err := r.installedIDs(env)
	return ids[fmt.Sprint(appID)], err
}

func (r *masApp) installedIDs(env *Env) (map[string]bool, error) {
	bin, u, err := r.find()
	if err != nil {
		return nil, err
	}
	out, err := run.Cmd{Name: bin, Args: []string{"list"}, As: u, Timeout: time.Minute}.Run(env.Ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			ids[f[0]] = true
		}
	}
	return ids, nil
}

func (r *masApp) Apply(env *Env, obj *unstructured.Unstructured) Result {
	a, err := decode[v1alpha1.MacAppStoreApp](obj)
	if err != nil {
		return failed(err)
	}
	installed, err := r.installed(env, a.Spec.AppID)
	if err != nil {
		return failed(err)
	}
	if ensureOf(a.Spec.Ensure) == v1alpha1.Absent {
		if !installed {
			return applied("not installed")
		}
		if err := r.change(env, "uninstall", a.Spec.AppID); err != nil {
			return failed(err)
		}
		return applied("uninstalled")
	}
	res := applied("installed")
	if !installed {
		if err := r.change(env, "install", a.Spec.AppID); err != nil {
			return failed(err)
		}
		res.Message = "installed just now"
	}
	res.RemoveOnDelete, res.Undo = a.Spec.RemoveOnDelete, mustJSON(masUndo{a.Spec.AppID})
	return res
}

func (r *masApp) Undo(env *Env, undo json.RawMessage) error {
	var u masUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	// Someone may have removed it already, and mas fails on an app that
	// isn't there.
	installed, err := r.installed(env, u.AppID)
	if err != nil || !installed {
		return err
	}
	return r.change(env, "uninstall", u.AppID)
}
