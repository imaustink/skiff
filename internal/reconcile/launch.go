package reconcile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/launchd"
	"github.com/imaustink/skiff/internal/plistutil"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type launchService struct{}

func (launchService) Kind() string { return "MacLaunchService" }

type launchUndo struct {
	Target string `json:"target"`
	Dir    string `json:"dir"`
	Label  string `json:"label"`
}

// where picks the launchd domain and plist directory for a service.
//
//	system: system domain, /Library/LaunchDaemons
//	user:   gui/<uid>,     ~user/Library/LaunchAgents
//
// In dev mode the directory is under Root, and a system service cannot be
// loaded at all.
func where(env *Env, s *v1alpha1.MacLaunchServiceSpec) (launchd.Domain, *run.User, error) {
	if s.Scope == "user" {
		name := s.User
		if name == "" {
			name = "$(CONSOLE_USER)"
		}
		u, err := run.Lookup(name)
		if err != nil {
			return launchd.Domain{}, nil, err
		}
		return launchd.Domain{
			Target: fmt.Sprintf("gui/%d", u.UID),
			Dir:    env.Path(filepath.Join(u.Home, "Library/LaunchAgents")),
		}, u, nil
	}
	if !run.Root() {
		return launchd.Domain{}, nil, fmt.Errorf("a system LaunchDaemon: %w", run.ErrNeedsRoot)
	}
	return launchd.Domain{Target: "system", Dir: env.Path("/Library/LaunchDaemons")}, nil, nil
}

func renderService(s *v1alpha1.MacLaunchServiceSpec) ([]byte, error) {
	m := map[string]any{
		"Label":            s.Label,
		"ProgramArguments": s.ProgramArguments,
	}
	if s.Scope != "user" && s.User != "" {
		name := s.User
		if name == "$(CONSOLE_USER)" {
			u, err := run.ConsoleUser()
			if err != nil {
				return nil, err
			}
			name = u
		}
		m["UserName"] = name
	}
	if len(s.Environment) > 0 {
		m["EnvironmentVariables"] = s.Environment
	}
	if s.WorkingDirectory != "" {
		m["WorkingDirectory"] = s.WorkingDirectory
	}
	if s.RunAtLoad != nil {
		m["RunAtLoad"] = *s.RunAtLoad
	}
	if s.KeepAlive {
		m["KeepAlive"] = true
	}
	if s.StartInterval > 0 {
		m["StartInterval"] = s.StartInterval
	}
	if len(s.StartCalendarInterval) > 0 {
		var cal []map[string]int
		for _, c := range s.StartCalendarInterval {
			e := map[string]int{}
			for k, v := range map[string]*int{"Minute": c.Minute, "Hour": c.Hour, "Day": c.Day, "Weekday": c.Weekday, "Month": c.Month} {
				if v != nil {
					e[k] = *v
				}
			}
			cal = append(cal, e)
		}
		m["StartCalendarInterval"] = cal
	}
	if s.StandardOutPath != "" {
		m["StandardOutPath"] = s.StandardOutPath
	}
	if s.StandardErrorPath != "" {
		m["StandardErrorPath"] = s.StandardErrorPath
	}
	return plistutil.Encode(m)
}

func (launchService) Apply(env *Env, obj *unstructured.Unstructured) Result {
	l, err := decode[v1alpha1.MacLaunchService](obj)
	if err != nil {
		return failed(err)
	}
	s := &l.Spec
	if skiffOwn(s.Label) {
		return failed(fmt.Errorf("%s is skiff's own label", s.Label))
	}
	d, u, err := where(env, s)
	if err != nil {
		return failed(err)
	}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if err := d.Remove(env.Ctx, s.Label); err != nil {
			return failed(err)
		}
		return applied("removed")
	}
	want, err := renderService(s)
	if err != nil {
		return failed(err)
	}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete,
		Undo: mustJSON(launchUndo{Target: d.Target, Dir: d.Dir, Label: s.Label})}
	have, _ := d.Plist(s.Label)
	st, err := d.Status(env.Ctx, s.Label)
	if err != nil {
		return failed(err)
	}
	if bytes.Equal(have, want) && st.Loaded {
		res.Message = describe(st)
		return res
	}
	uid, gid := -1, -1
	if u != nil && run.Root() {
		uid, gid = int(u.UID), int(u.GID)
	}
	if err := d.InstallPlist(env.Ctx, s.Label, want, uid, gid); err != nil {
		// A user who is not logged in has no gui domain: the agent is on
		// disk and loads at their next login.
		if s.Scope == "user" && strings.Contains(err.Error(), "Domain does not support") {
			res.Message = "installed; loads at the user's next login"
			return res
		}
		return failed(err)
	}
	res.Message = "installed and loaded"
	return res
}

func describe(st launchd.Status) string {
	switch {
	case st.Running:
		return fmt.Sprintf("loaded, running (pid %d)", st.PID)
	case st.LastExit != nil:
		return fmt.Sprintf("loaded, last exit %d", *st.LastExit)
	}
	return "loaded"
}

func (launchService) Undo(env *Env, undo json.RawMessage) error {
	var u launchUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	return launchd.Domain{Target: u.Target, Dir: u.Dir}.Remove(env.Ctx, u.Label)
}
