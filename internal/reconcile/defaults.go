package reconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/plistutil"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// prefs is one preference domain, read and written with `defaults`, as the
// user it belongs to: writing a user's domain as root would leave files
// cfprefsd does not see, owned by the wrong user.
type prefs struct {
	user        *run.User // nil: the system domain, /Library/Preferences
	domain      string
	currentHost bool
}

func (p prefs) args(verb string, rest ...string) []string {
	var a []string
	if p.currentHost {
		a = append(a, "-currentHost")
	}
	d := p.domain
	if p.user == nil && d != "NSGlobalDomain" && d != "-g" && !strings.HasPrefix(d, "/") {
		d = "/Library/Preferences/" + d
	}
	return append(append(a, verb, d), rest...)
}

func (p prefs) cmd(env *Env, args []string) (run.Result, error) {
	return run.Cmd{Name: "/usr/bin/defaults", Args: args, As: p.user}.Run(env.Ctx)
}

func (p prefs) read(env *Env) (map[string]any, error) {
	r, err := p.cmd(env, p.args("export", "-"))
	if err != nil {
		// A domain nobody has written yet does not exist; that is empty.
		if strings.Contains(err.Error(), "does not exist") {
			return map[string]any{}, nil
		}
		return nil, err
	}
	return plistutil.Decode([]byte(r.Stdout))
}

func (p prefs) write(env *Env, key string, v any) error {
	frag, err := plistutil.Fragment(v)
	if err != nil {
		return err
	}
	if p.user == nil && !run.Root() {
		return fmt.Errorf("writing the system domain: %w", run.ErrNeedsRoot)
	}
	_, err = p.cmd(env, p.args("write", key, frag))
	return err
}

func (p prefs) delete(env *Env, key string) error {
	if p.user == nil && !run.Root() {
		return fmt.Errorf("writing the system domain: %w", run.ErrNeedsRoot)
	}
	_, err := p.cmd(env, p.args("delete", key))
	return err
}

// setting is one desired key.
type setting struct {
	key    string
	value  any
	absent bool
}

// sync makes the domain hold the settings and returns what it changed. In
// dev mode a change it cannot make comes back as RequiresRoot with the
// changes listed.
func (p prefs) sync(env *Env, want []setting) ([]string, error) {
	have, err := p.read(env)
	if err != nil {
		return nil, err
	}
	var changes []string
	var needRoot []string
	for _, s := range want {
		cur, exists := have[s.key]
		switch {
		case s.absent && exists:
			if err := p.delete(env, s.key); err != nil {
				if errors.Is(err, run.ErrNeedsRoot) {
					needRoot = append(needRoot, "delete "+s.key)
					continue
				}
				return changes, err
			}
			changes = append(changes, "deleted "+s.key)
		case !s.absent && (!exists || !plistutil.Equal(cur, s.value)):
			if err := p.write(env, s.key, s.value); err != nil {
				if errors.Is(err, run.ErrNeedsRoot) {
					needRoot = append(needRoot, fmt.Sprintf("set %s=%v", s.key, s.value))
					continue
				}
				return changes, err
			}
			changes = append(changes, "set "+s.key)
		}
	}
	if len(needRoot) > 0 {
		return changes, fmt.Errorf("%s: %w", strings.Join(needRoot, ", "), run.ErrNeedsRoot)
	}
	return changes, nil
}

// ---- MacDefaults

type defaultsKind struct{}

func (defaultsKind) Kind() string { return "MacDefaults" }

func (defaultsKind) Apply(env *Env, obj *unstructured.Unstructured) Result {
	d, err := decode[v1alpha1.MacDefaults](obj)
	if err != nil {
		return failed(err)
	}
	p := prefs{domain: d.Spec.Domain, currentHost: d.Spec.CurrentHost}
	if d.Spec.User != "" {
		if p.user, err = run.Lookup(d.Spec.User); err != nil {
			return failed(err)
		}
	}
	var want []setting
	for _, s := range d.Spec.Settings {
		if ensureOf(s.Ensure) == v1alpha1.Absent {
			want = append(want, setting{key: s.Key, absent: true})
			continue
		}
		if s.Value == nil {
			return failed(fmt.Errorf("setting %s: value is required", s.Key))
		}
		v, err := plistutil.FromJSON(s.Value.Raw, s.Type)
		if err != nil {
			return failed(fmt.Errorf("setting %s: %w", s.Key, err))
		}
		want = append(want, setting{key: s.Key, value: v})
	}
	changes, err := p.sync(env, want)
	if err != nil {
		return failed(err)
	}
	if len(changes) == 0 {
		return applied("%d keys in %s match", len(want), d.Spec.Domain)
	}
	for _, proc := range d.Spec.Restart {
		_, _ = run.Cmd{Name: "/usr/bin/killall", Args: []string{proc}, As: p.user}.Run(env.Ctx)
	}
	sort.Strings(changes)
	return applied("%s", strings.Join(changes, ", "))
}

func (defaultsKind) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacSoftwareUpdate: the same engine, on Apple's keys

type softwareUpdate struct{}

func (softwareUpdate) Kind() string { return "MacSoftwareUpdate" }

func (softwareUpdate) Apply(env *Env, obj *unstructured.Unstructured) Result {
	u, err := decode[v1alpha1.MacSoftwareUpdate](obj)
	if err != nil {
		return failed(err)
	}
	su, commerce := prefs{domain: "com.apple.SoftwareUpdate"}, prefs{domain: "com.apple.commerce"}
	var suWant, cWant []setting
	add := func(list *[]setting, key string, v *bool) {
		if v != nil {
			*list = append(*list, setting{key: key, value: *v})
		}
	}
	s := u.Spec
	add(&suWant, "AutomaticCheckEnabled", s.AutomaticCheck)
	add(&suWant, "AutomaticDownload", s.AutomaticDownload)
	add(&suWant, "AutomaticallyInstallMacOSUpdates", s.InstallMacOSUpdates)
	add(&suWant, "CriticalUpdateInstall", s.InstallSecurityResponses)
	add(&suWant, "ConfigDataInstall", s.InstallSecurityResponses)
	add(&cWant, "AutoUpdate", s.InstallAppUpdates)
	var all []string
	for _, x := range []struct {
		p    prefs
		want []setting
	}{{su, suWant}, {commerce, cWant}} {
		if len(x.want) == 0 {
			continue
		}
		ch, err := x.p.sync(env, x.want)
		if err != nil {
			return failed(err)
		}
		all = append(all, ch...)
	}
	if len(all) == 0 {
		return applied("update settings match")
	}
	return applied("%s", strings.Join(all, ", "))
}

func (softwareUpdate) Undo(*Env, json.RawMessage) error { return nil }
