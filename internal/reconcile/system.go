package reconcile

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// change is one setting to bring in line: Get the current value, Set the
// wanted one. Every system kind is a list of these.
type change struct {
	name string
	want string
	get  func() (string, error)
	set  func() error
}

// converge reads every setting, and if any differ, sets them, as root. In
// dev mode it reports what it would change instead.
func converge(env *Env, changes []change) Result {
	var todo []change
	var desc []string
	for _, c := range changes {
		have, err := c.get()
		if err != nil {
			return failed(fmt.Errorf("reading %s: %w", c.name, err))
		}
		if have != c.want {
			todo = append(todo, c)
			desc = append(desc, fmt.Sprintf("set %s %q→%q", c.name, have, c.want))
		}
	}
	if len(todo) == 0 {
		return applied("%d settings match", len(changes))
	}
	if !run.Root() {
		return needsRoot(desc)
	}
	for _, c := range todo {
		if err := c.set(); err != nil {
			return failed(fmt.Errorf("setting %s: %w", c.name, err))
		}
	}
	return applied("%s", strings.Join(desc, "; "))
}

func out(env *Env, name string, args ...string) (string, error) {
	return run.Output(env.Ctx, name, args...)
}

func do(env *Env, name string, args ...string) error {
	_, err := run.Cmd{Name: name, Args: args}.Run(env.Ctx)
	return err
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// ---- MacHostname

type hostname struct{}

func (hostname) Kind() string { return "MacHostname" }

func serial(env *Env) string {
	o, _ := out(env, "/usr/sbin/ioreg", "-c", "IOPlatformExpertDevice", "-d", "2")
	if m := regexp.MustCompile(`"IOPlatformSerialNumber" = "([^"]+)"`).FindStringSubmatch(o); m != nil {
		return m[1]
	}
	return ""
}

func (hostname) Apply(env *Env, obj *unstructured.Unstructured) Result {
	h, err := decode[v1alpha1.MacHostname](obj)
	if err != nil {
		return failed(err)
	}
	subst := strings.NewReplacer("$(NODE_NAME)", env.NodeName, "$(SERIAL)", serial(env))
	var cs []change
	for _, f := range []struct{ key, val string }{
		{"ComputerName", h.Spec.ComputerName}, {"LocalHostName", h.Spec.LocalHostName}, {"HostName", h.Spec.HostName},
	} {
		if f.val == "" {
			continue
		}
		key, want := f.key, subst.Replace(f.val)
		cs = append(cs, change{name: key, want: want,
			get: func() (string, error) {
				v, err := out(env, "/usr/sbin/scutil", "--get", key)
				if err != nil && strings.Contains(err.Error(), "not set") {
					return "", nil
				}
				return v, err
			},
			set: func() error { return do(env, "/usr/sbin/scutil", "--set", key, want) },
		})
	}
	return converge(env, cs)
}

func (hostname) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacTimeZone

type timeZone struct{}

func (timeZone) Kind() string { return "MacTimeZone" }

func systemsetup(env *Env, args ...string) (string, error) {
	if !run.Root() {
		return "", fmt.Errorf("systemsetup: %w", run.ErrNeedsRoot)
	}
	o, err := out(env, "/usr/sbin/systemsetup", args...)
	if err != nil {
		return "", err
	}
	// "Network Time: On", "Network Time Server: time.apple.com"
	if _, v, ok := strings.Cut(o, ": "); ok {
		return strings.TrimSpace(v), nil
	}
	return o, nil
}

func (timeZone) Apply(env *Env, obj *unstructured.Unstructured) Result {
	t, err := decode[v1alpha1.MacTimeZone](obj)
	if err != nil {
		return failed(err)
	}
	var cs []change
	if tz := t.Spec.TimeZone; tz != "" {
		if _, err := os.Stat("/usr/share/zoneinfo/" + tz); err != nil {
			return failed(fmt.Errorf("unknown time zone %q", tz))
		}
		cs = append(cs, change{name: "time zone", want: tz,
			get: func() (string, error) {
				l, err := os.Readlink("/etc/localtime")
				if err != nil {
					return "", err
				}
				return l[strings.Index(l, "zoneinfo/")+len("zoneinfo/"):], nil
			},
			set: func() error { _, err := systemsetup(env, "-settimezone", tz); return err },
		})
	}
	if nt := t.Spec.NetworkTime; nt != nil {
		want := "Off"
		if *nt {
			want = "On"
		}
		cs = append(cs, change{name: "network time", want: want,
			get: func() (string, error) { return systemsetup(env, "-getusingnetworktime") },
			set: func() error { _, err := systemsetup(env, "-setusingnetworktime", strings.ToLower(want)); return err },
		})
	}
	if srv := t.Spec.TimeServer; srv != "" {
		cs = append(cs, change{name: "time server", want: srv,
			get: func() (string, error) { return systemsetup(env, "-getnetworktimeserver") },
			set: func() error { _, err := systemsetup(env, "-setnetworktimeserver", srv); return err },
		})
	}
	return converge(env, cs)
}

func (timeZone) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacFirewall

type firewall struct{}

func (firewall) Kind() string { return "MacFirewall" }

const socketfilterfw = "/usr/libexec/ApplicationFirewall/socketfilterfw"

func (firewall) Apply(env *Env, obj *unstructured.Unstructured) Result {
	f, err := decode[v1alpha1.MacFirewall](obj)
	if err != nil {
		return failed(err)
	}
	// Each getter's output, and the words in it that mean "on".
	read := func(flag string, line int, on ...string) func() (string, error) {
		return func() (string, error) {
			o, err := out(env, socketfilterfw, flag)
			if err != nil {
				return "", err
			}
			lines := strings.Split(o, "\n")
			if line >= len(lines) {
				return "", fmt.Errorf("unexpected output %q", o)
			}
			for _, w := range on {
				if strings.Contains(lines[line], w) {
					return "on", nil
				}
			}
			return "off", nil
		}
	}
	var cs []change
	add := func(name string, v *bool, get func() (string, error), setFlag string) {
		if v == nil {
			return
		}
		want := onOff(*v)
		cs = append(cs, change{name: name, want: want, get: get,
			set: func() error { return do(env, socketfilterfw, setFlag, want) }})
	}
	add("firewall", f.Spec.Enabled, read("--getglobalstate", 0, "enabled", "State = 1", "State = 2"), "--setglobalstate")
	add("stealth mode", f.Spec.StealthMode, read("--getstealthmode", 0, " on", "enabled"), "--setstealthmode")
	add("block all", f.Spec.BlockAll, read("--getblockall", 0, "set to enabled", "ENABLED"), "--setblockall")
	add("allow signed", f.Spec.AllowSigned, read("--getallowsigned", 0, "ENABLED"), "--setallowsigned")
	add("allow signed downloaded", f.Spec.AllowSignedDownloaded, read("--getallowsigned", 1, "ENABLED"), "--setallowsignedapp")
	return converge(env, cs)
}

func (firewall) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacRemoteAccess

type remoteAccess struct{}

func (remoteAccess) Kind() string { return "MacRemoteAccess" }

// serviceEnabled reads launchd's override for a system service. With no
// override, both sshd and screen sharing ship disabled.
func serviceEnabled(env *Env, label string) (string, error) {
	o, err := out(env, "/bin/launchctl", "print-disabled", "system")
	if err != nil {
		return "", err
	}
	m := regexp.MustCompile(`"` + regexp.QuoteMeta(label) + `" => (enabled|disabled|true|false)`).FindStringSubmatch(o)
	if m == nil {
		return "off", nil
	}
	if m[1] == "enabled" || m[1] == "false" { // "false" is the older "disabled => false"
		return "on", nil
	}
	return "off", nil
}

func (remoteAccess) Apply(env *Env, obj *unstructured.Unstructured) Result {
	r, err := decode[v1alpha1.MacRemoteAccess](obj)
	if err != nil {
		return failed(err)
	}
	var cs []change
	if v := r.Spec.RemoteLogin; v != nil {
		want := onOff(*v)
		cs = append(cs, change{name: "remote login", want: want,
			get: func() (string, error) { return serviceEnabled(env, "com.openssh.sshd") },
			set: func() error {
				err := do(env, "/usr/sbin/systemsetup", "-f", "-setremotelogin", want)
				if err != nil && strings.Contains(err.Error(), "Full Disk Access") {
					return fmt.Errorf("%w (give /usr/local/bin/skiff Full Disk Access in System Settings)", err)
				}
				return err
			},
		})
	}
	if v := r.Spec.ScreenSharing; v != nil {
		want := onOff(*v)
		const label, plist = "com.apple.screensharing", "/System/Library/LaunchDaemons/com.apple.screensharing.plist"
		cs = append(cs, change{name: "screen sharing", want: want,
			get: func() (string, error) { return serviceEnabled(env, label) },
			set: func() error {
				if *v {
					if err := do(env, "/bin/launchctl", "enable", "system/"+label); err != nil {
						return err
					}
					_ = do(env, "/bin/launchctl", "bootstrap", "system", plist) // already loaded is fine
					return nil
				}
				_ = do(env, "/bin/launchctl", "bootout", "system/"+label)
				return do(env, "/bin/launchctl", "disable", "system/"+label)
			},
		})
	}
	return converge(env, cs)
}

func (remoteAccess) Undo(*Env, json.RawMessage) error { return nil }

// ---- MacPowerSettings

type power struct{}

func (power) Kind() string { return "MacPowerSettings" }

// pmsetCustom parses `pmset -g custom` into section → key → value.
func pmsetCustom(o string) map[string]map[string]string {
	out := map[string]map[string]string{}
	var cur map[string]string
	for _, line := range strings.Split(o, "\n") {
		if strings.HasSuffix(line, "Power:") && !strings.HasPrefix(line, " ") {
			cur = map[string]string{}
			out[strings.TrimSuffix(line, ":")] = cur
			continue
		}
		f := strings.Fields(line)
		if cur != nil && len(f) >= 2 {
			cur[strings.Join(f[:len(f)-1], " ")] = f[len(f)-1]
		}
	}
	return out
}

func (power) Apply(env *Env, obj *unstructured.Unstructured) Result {
	p, err := decode[v1alpha1.MacPowerSettings](obj)
	if err != nil {
		return failed(err)
	}
	o, err := out(env, "/usr/bin/pmset", "-g", "custom")
	if err != nil {
		return failed(err)
	}
	sections := pmsetCustom(o)
	var cs []change
	for _, prof := range []struct {
		section, flag string
		p             *v1alpha1.PowerProfile
	}{{"AC Power", "-c", p.Spec.AC}, {"Battery Power", "-b", p.Spec.Battery}} {
		if prof.p == nil {
			continue
		}
		have, ok := sections[prof.section]
		if !ok {
			continue // no battery: the battery profile does not apply
		}
		b := func(v *bool) *int {
			if v == nil {
				return nil
			}
			n := 0
			if *v {
				n = 1
			}
			return &n
		}
		lowPower := "lowpowermode"
		if _, ok := have["powermode"]; ok {
			lowPower = "powermode" // macOS 14+: 1 is low power, 0 automatic
		}
		for _, kv := range []struct {
			key string
			v   *int
		}{
			{"sleep", prof.p.SleepMinutes}, {"displaysleep", prof.p.DisplaySleepMinutes},
			{"disksleep", prof.p.DiskSleepMinutes}, {"womp", b(prof.p.WakeOnNetwork)},
			{"powernap", b(prof.p.PowerNap)}, {"autorestart", b(prof.p.RestartAfterPowerFailure)},
			{lowPower, b(prof.p.LowPowerMode)},
		} {
			if kv.v == nil {
				continue
			}
			key, want, flag, section := kv.key, strconv.Itoa(*kv.v), prof.flag, prof.section
			cs = append(cs, change{name: section + " " + key, want: want,
				get: func() (string, error) {
					v, ok := have[key]
					if !ok {
						return "", fmt.Errorf("this Mac has no %s setting", key)
					}
					return v, nil
				},
				set: func() error { return do(env, "/usr/bin/pmset", flag, key, want) },
			})
		}
	}
	return converge(env, cs)
}

func (power) Undo(*Env, json.RawMessage) error { return nil }
