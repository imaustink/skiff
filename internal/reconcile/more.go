package reconcile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/launchd"
	"github.com/imaustink/skiff/internal/plistutil"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ---- MacRosetta ------------------------------------------------------------------

type rosetta struct{}

func (rosetta) Kind() string { return "MacRosetta" }

// rosettaRuntime exists once Rosetta 2 is installed.
var rosettaRuntime = "/Library/Apple/usr/libexec/oah/libRosettaRuntime"

func (rosetta) Apply(env *Env, obj *unstructured.Unstructured) Result {
	if runtime.GOARCH != "arm64" {
		return applied("not needed on Intel")
	}
	if _, err := os.Stat(rosettaRuntime); err == nil {
		return applied("installed")
	}
	if !run.Root() {
		return needsRoot([]string{"install Rosetta 2"})
	}
	if _, err := (run.Cmd{Name: "/usr/sbin/softwareupdate", Args: []string{"--install-rosetta", "--agree-to-license"},
		Timeout: 20 * time.Minute}).Run(env.Ctx); err != nil {
		return failed(err)
	}
	return applied("installed Rosetta 2")
}

func (rosetta) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacNVRAM --------------------------------------------------------------------

type nvram struct{}

func (nvram) Kind() string { return "MacNVRAM" }

var nvramKeyRE = regexp.MustCompile(`^[A-Za-z0-9_:.-]+$`)

// parseNVRAM reads `nvram <key>` output: "key\tvalue". A missing variable
// is an error from nvram, reported as "" here.
func parseNVRAM(o, key string) string {
	k, v, ok := strings.Cut(strings.TrimRight(o, "\n"), "\t")
	if !ok || k != key {
		return ""
	}
	return v
}

func nvramGet(env *Env, key string) (string, error) {
	o, err := out(env, "/usr/sbin/nvram", key)
	if err != nil {
		if strings.Contains(err.Error(), "data was not found") {
			return "", nil
		}
		return "", err
	}
	return parseNVRAM(o, key), nil
}

func (nvram) Apply(env *Env, obj *unstructured.Unstructured) Result {
	n, err := decode[v1alpha1.MacNVRAM](obj)
	if err != nil {
		return failed(err)
	}
	keys := make([]string, 0, len(n.Spec.Variables))
	for k := range n.Spec.Variables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cs []change
	for _, k := range keys {
		k, v := k, n.Spec.Variables[k]
		if !nvramKeyRE.MatchString(k) || strings.ContainsAny(v, "\n\r\x00") {
			return failed(fmt.Errorf("variable %q: bad name or value", k))
		}
		if slices.Contains(n.Spec.Delete, k) {
			return failed(fmt.Errorf("%s is both set and deleted", k))
		}
		cs = append(cs, change{name: k, want: v,
			get: func() (string, error) { return nvramGet(env, k) },
			set: func() error { return do(env, "/usr/sbin/nvram", k+"="+v) }})
	}
	for _, k := range n.Spec.Delete {
		k := k
		if !nvramKeyRE.MatchString(k) {
			return failed(fmt.Errorf("delete %q: bad name", k))
		}
		cs = append(cs, change{name: k, want: "",
			get: func() (string, error) { return nvramGet(env, k) },
			set: func() error { return do(env, "/usr/sbin/nvram", "-d", k) }})
	}
	return converge(env, cs)
}

func (nvram) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacTimeMachine --------------------------------------------------------------

type timeMachine struct{}

func (timeMachine) Kind() string { return "MacTimeMachine" }

const tmutil = "/usr/bin/tmutil"

// tmDest is a destination as `tmutil destinationinfo` lists it.
type tmDest struct {
	ID, Name, Kind, URL, Mount string
}

// parseDestinationInfo reads tmutil destinationinfo: blocks of
// "Key : Value" lines separated by "====" lines.
func parseDestinationInfo(o string) []tmDest {
	var ds []tmDest
	var cur *tmDest
	for _, l := range strings.Split(o, "\n") {
		if strings.HasPrefix(l, "====") {
			cur = nil
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if cur == nil {
			ds = append(ds, tmDest{})
			cur = &ds[len(ds)-1]
		}
		switch k {
		case "ID":
			cur.ID = v
		case "Name":
			cur.Name = v
		case "Kind":
			cur.Kind = v
		case "URL":
			cur.URL = v
		case "Mount Point":
			cur.Mount = v
		}
	}
	return slices.DeleteFunc(ds, func(d tmDest) bool { return d.ID == "" })
}

// shareKey is what a network destination is matched by: host and share,
// case-insensitive, without user or password.
func shareKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + strings.TrimSuffix(u.Host, ".") + "/" + strings.Trim(u.Path, "/"))
}

func destMatches(want v1alpha1.TimeMachineDestination, have tmDest) bool {
	if want.Volume != "" {
		return have.Mount == want.Volume
	}
	return have.URL != "" && shareKey(have.URL) == shareKey(want.URL)
}

func (timeMachine) Apply(env *Env, obj *unstructured.Unstructured) Result {
	t, err := decode[v1alpha1.MacTimeMachine](obj)
	if err != nil {
		return failed(err)
	}
	s := t.Spec
	for i, d := range s.Destinations {
		if (d.URL == "") == (d.Volume == "") {
			return failed(fmt.Errorf("destinations[%d]: set one of url and volume", i))
		}
		if d.Volume != "" && d.PasswordFrom != nil {
			return failed(fmt.Errorf("destinations[%d]: passwordFrom is for a url", i))
		}
	}
	if !run.Root() {
		return needsRoot([]string{"configure Time Machine"})
	}
	var did []string
	if len(s.Destinations) > 0 || s.ExclusiveDestinations {
		o, err := out(env, tmutil, "destinationinfo")
		if err != nil && !strings.Contains(err.Error(), "No destinations configured") {
			return failed(fullDiskAccess(err))
		}
		have := parseDestinationInfo(o)
		for i, d := range s.Destinations {
			if slices.ContainsFunc(have, func(h tmDest) bool { return destMatches(d, h) }) {
				continue
			}
			cmd := run.Cmd{Name: tmutil, Timeout: 2 * time.Minute}
			if d.Volume != "" {
				cmd.Args = []string{"setdestination", "-a", d.Volume}
			} else {
				cmd.Args = []string{"setdestination", "-a"}
				if d.PasswordFrom != nil {
					pw, err := content(env, nil, nil, d.PasswordFrom)
					if err != nil {
						return failed(fmt.Errorf("destinations[%d].passwordFrom: %w", i, err))
					}
					// -p prompts; with no terminal, tmutil reads stdin.
					cmd.Args = append(cmd.Args, "-p")
					cmd.Stdin = strings.TrimRight(string(pw), "\r\n") + "\n"
				}
				cmd.Args = append(cmd.Args, d.URL)
			}
			if _, err := cmd.Run(env.Ctx); err != nil {
				return failed(fmt.Errorf("adding %s: %v", or(d.URL, d.Volume), fullDiskAccess(err)))
			}
			did = append(did, "added "+or(d.URL, d.Volume))
		}
		if s.ExclusiveDestinations {
			for _, h := range have {
				if slices.ContainsFunc(s.Destinations, func(d v1alpha1.TimeMachineDestination) bool { return destMatches(d, h) }) {
					continue
				}
				if err := do(env, tmutil, "removedestination", h.ID); err != nil {
					return failed(fullDiskAccess(err))
				}
				did = append(did, "removed "+or(h.URL, or(h.Mount, h.Name)))
			}
		}
	}
	for _, p := range s.Exclusions {
		if !filepath.IsAbs(p) {
			return failed(fmt.Errorf("exclusion %q isn't an absolute path", p))
		}
		o, err := out(env, tmutil, "isexcluded", p)
		if err != nil {
			return failed(fullDiskAccess(err))
		}
		if strings.Contains(o, "[Excluded]") {
			continue
		}
		if err := do(env, tmutil, "addexclusion", "-p", p); err != nil {
			return failed(fullDiskAccess(err))
		}
		did = append(did, "excluded "+p)
	}
	if s.Enabled != nil {
		o, _ := out(env, "/usr/bin/defaults", "read", "/Library/Preferences/com.apple.TimeMachine", "AutoBackup")
		if on := strings.TrimSpace(o) == "1"; on != *s.Enabled {
			verb := map[bool]string{true: "enable", false: "disable"}[*s.Enabled]
			if err := do(env, tmutil, verb); err != nil {
				return failed(fullDiskAccess(err))
			}
			did = append(did, verb+"d automatic backups")
		}
	}
	if len(did) == 0 {
		return applied("matches")
	}
	return applied("%s", strings.Join(did, ", "))
}

// fullDiskAccess explains tmutil's usual failure.
func fullDiskAccess(err error) error {
	if err != nil && (strings.Contains(err.Error(), "Full Disk Access") || strings.Contains(err.Error(), "not permitted")) {
		return fmt.Errorf("%v (grant /usr/local/bin/skiff Full Disk Access)", err)
	}
	return err
}

func (timeMachine) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacPrinter -----------------------------------------------------------------

type printer struct{}

func (printer) Kind() string { return "MacPrinter" }

type printerUndo struct {
	Name string `json:"name"`
}

type printerState struct {
	// Hash is of the spec last applied: lpadmin reports options in its own
	// words, so a change is spotted by the spec, and a missing queue or
	// changed URI by asking CUPS.
	Hash string `json:"hash"`
}

var printerOptionRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func lpadminArgs(s v1alpha1.MacPrinterSpec) []string {
	args := []string{"-p", s.Name, "-E", "-v", s.URI, "-m", or(s.Model, "everywhere")}
	if s.Description != "" {
		args = append(args, "-D", s.Description)
	}
	if s.Location != "" {
		args = append(args, "-L", s.Location)
	}
	keys := make([]string, 0, len(s.Options))
	for k := range s.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-o", k+"="+s.Options[k])
	}
	return append(args, "-o", "printer-is-shared="+map[bool]string{true: "true", false: "false"}[s.Shared])
}

// printerURI is the queue's device URI, "" when there is no such queue.
func printerURI(env *Env, name string) (string, error) {
	o, err := out(env, "/usr/bin/lpstat", "-v", name)
	if err != nil {
		if strings.Contains(err.Error(), "Invalid destination") || strings.Contains(err.Error(), "No destinations") {
			return "", nil
		}
		return "", err
	}
	// "device for NAME: URI"
	if _, uri, ok := strings.Cut(o, ": "); ok {
		return strings.TrimSpace(uri), nil
	}
	return "", nil
}

func (printer) Apply(env *Env, obj *unstructured.Unstructured) Result {
	p, err := decode[v1alpha1.MacPrinter](obj)
	if err != nil {
		return failed(err)
	}
	s := p.Spec
	for k, v := range s.Options {
		if !printerOptionRE.MatchString(k) || strings.ContainsAny(v, "\n\r") {
			return failed(fmt.Errorf("option %q: bad name or value", k))
		}
	}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(printerUndo{Name: s.Name})}
	uri, err := printerURI(env, s.Name)
	if err != nil {
		return failed(err)
	}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if uri == "" {
			res.Message = "absent"
			return res
		}
		if !run.Root() {
			return needsRoot([]string{"remove printer " + s.Name})
		}
		if err := do(env, "/usr/sbin/lpadmin", "-x", s.Name); err != nil {
			return failed(err)
		}
		res.Message = "removed " + s.Name
		return res
	}
	args := lpadminArgs(s)
	sum := sha256.Sum256([]byte(strings.Join(args, "\x00")))
	hash := hex.EncodeToString(sum[:8])
	var st printerState
	_ = json.Unmarshal(env.State, &st)

	var did []string
	if uri != s.URI || st.Hash != hash {
		if !run.Root() {
			return needsRoot([]string{"lpadmin " + strings.Join(args, " ")})
		}
		if _, err := (run.Cmd{Name: "/usr/sbin/lpadmin", Args: args, Timeout: 2 * time.Minute}).Run(env.Ctx); err != nil {
			return failed(err)
		}
		env.SetState(mustJSON(printerState{Hash: hash}))
		did = append(did, map[bool]string{true: "added ", false: "updated "}[uri == ""]+s.Name)
	}
	if s.Default {
		o, _ := out(env, "/usr/bin/lpstat", "-d")
		if !strings.HasSuffix(strings.TrimSpace(o), ": "+s.Name) {
			if !run.Root() {
				return needsRoot([]string{"make " + s.Name + " the default printer"})
			}
			if err := do(env, "/usr/sbin/lpadmin", "-d", s.Name); err != nil {
				return failed(err)
			}
			did = append(did, "made it the default")
		}
	}
	res.Message = "matches"
	if len(did) > 0 {
		res.Message = strings.Join(did, ", ")
	}
	return res
}

func (printer) Undo(env *Env, undo json.RawMessage) error {
	var u printerUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	if uri, err := printerURI(env, u.Name); err != nil || uri == "" {
		return err
	}
	return do(env, "/usr/sbin/lpadmin", "-x", u.Name)
}

// ---- MacLoginItem ---------------------------------------------------------------

type loginItem struct{}

func (loginItem) Kind() string { return "MacLoginItem" }

func loginLabel(name string) string { return "com.kurpuis.skiff.login." + name }

// findApp resolves an application: a path to a .app, or a name in
// /Applications or the user's ~/Applications.
func findApp(env *Env, app string, u *run.User) (string, error) {
	if strings.HasPrefix(app, "/") {
		if _, err := os.Stat(env.Path(app)); err != nil {
			return "", fmt.Errorf("%s isn't installed", app)
		}
		return app, nil
	}
	name := strings.TrimSuffix(app, ".app") + ".app"
	if strings.Contains(name, "/") {
		return "", fmt.Errorf("application %q: a name, or an absolute path", app)
	}
	for _, d := range []string{"/Applications", filepath.Join(u.Home, "Applications"), "/System/Applications"} {
		p := filepath.Join(d, name)
		if _, err := os.Stat(env.Path(p)); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s isn't installed in /Applications or ~/Applications", name)
}

func renderLoginItem(label, app string, hidden bool) ([]byte, error) {
	args := []string{"/usr/bin/open"}
	if hidden {
		args = append(args, "-g", "-j")
	}
	return plistutil.Encode(map[string]any{
		"Label":                  label,
		"ProgramArguments":       append(args, "-a", app),
		"RunAtLoad":              true,
		"LimitLoadToSessionType": "Aqua",
	})
}

func (loginItem) Apply(env *Env, obj *unstructured.Unstructured) Result {
	li, err := decode[v1alpha1.MacLoginItem](obj)
	if err != nil {
		return failed(err)
	}
	s := li.Spec
	u, err := run.Lookup(s.User)
	if err != nil {
		return failed(err)
	}
	label := loginLabel(obj.GetName())
	d := launchd.Domain{Target: fmt.Sprintf("gui/%d", u.UID), Dir: env.Path(filepath.Join(u.Home, "Library/LaunchAgents"))}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete,
		Undo: mustJSON(launchUndo{Target: d.Target, Dir: d.Dir, Label: label})}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		have, _ := d.Plist(label)
		if have == nil {
			res.Message = "absent"
			return res
		}
		if err := d.Remove(env.Ctx, label); err != nil {
			return failed(err)
		}
		res.Message = "removed"
		return res
	}
	app, err := findApp(env, s.Application, u)
	if err != nil {
		return failed(err)
	}
	want, err := renderLoginItem(label, app, s.Hidden)
	if err != nil {
		return failed(err)
	}
	if have, _ := d.Plist(label); bytes.Equal(have, want) {
		res.Message = "opens " + filepath.Base(app) + " at login"
		return res
	}
	if env.Dev() {
		// Write the agent, but don't load it: loading opens the app now.
		if err := writeAtomic(filepath.Join(d.Dir, label+".plist"), want, 0o644, -1, -1); err != nil {
			return failed(permission(err))
		}
		res.Message = "wrote the agent for " + filepath.Base(app) + " (not loaded in dev mode)"
		return res
	}
	uid, gid := -1, -1
	if run.Root() {
		uid, gid = int(u.UID), int(u.GID)
	}
	// Installed but not loaded: loading now would open the app in the middle
	// of someone's session. launchd loads it, and opens the app, at the next
	// login.
	if err := writeAtomic(filepath.Join(d.Dir, label+".plist"), want, 0o644, uid, gid); err != nil {
		return failed(permission(err))
	}
	res.Message = "opens " + filepath.Base(app) + " from the next login"
	return res
}

func (loginItem) Undo(env *Env, undo json.RawMessage) error { return launchService{}.Undo(env, undo) }
