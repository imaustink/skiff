package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type script struct{}

func (script) Kind() string { return "MacScript" }

// scriptState is kept on the Mac between runs.
type scriptState struct {
	Hash     string    `json:"hash"`
	LastRun  time.Time `json:"lastRun"`
	ExitCode int       `json:"exitCode"`
	OK       bool      `json:"ok"`
	Output   string    `json:"output,omitempty"`
}

func (script) Apply(env *Env, obj *unstructured.Unstructured) Result {
	m, err := decode[v1alpha1.MacScript](obj)
	if err != nil {
		return failed(err)
	}
	s := m.Spec
	var body []byte
	switch {
	case s.Script != "" && s.ScriptFrom != nil:
		return failed(fmt.Errorf("set script or scriptFrom, not both"))
	case s.Script != "":
		body = []byte(s.Script)
	case s.ScriptFrom != nil:
		if body, err = content(env, nil, nil, s.ScriptFrom); err != nil {
			return failed(err)
		}
	default:
		return failed(fmt.Errorf("script or scriptFrom is required"))
	}
	interp := s.Interpreter
	if len(interp) == 0 {
		interp = []string{"/bin/sh"}
	}
	runMode := s.Run
	if runMode == "" {
		runMode = "onChange"
	}
	var interval time.Duration
	if runMode == "interval" {
		if interval, err = time.ParseDuration(s.Interval); err != nil || interval < time.Minute {
			return failed(fmt.Errorf("run: interval needs an interval of at least 1m"))
		}
	}

	var st scriptState
	_ = json.Unmarshal(env.State, &st)
	hash := scriptHash(body, interp, s)

	due := false
	var after time.Duration
	switch runMode {
	case "once":
		due = !st.OK
	case "onChange":
		due = st.Hash != hash || !st.OK
	case "interval":
		next := st.LastRun.Add(interval)
		due = st.Hash != hash || time.Now().After(next) || st.LastRun.IsZero()
		if !due {
			after = time.Until(next)
		}
	}
	if !due {
		return Result{Phase: v1alpha1.Applied, Message: summary(st), After: after}
	}
	if s.Creates != "" {
		if _, err := os.Stat(env.Path(s.Creates)); err == nil {
			st.Hash, st.OK = hash, true
			env.SetState(mustJSON(st))
			return Result{Phase: v1alpha1.Applied, Message: "skipped: " + s.Creates + " exists", After: interval}
		}
	}
	u, err := lookupUser(s.User)
	if err != nil {
		return failed(err)
	}
	timeout := 10 * time.Minute
	if s.TimeoutSeconds > 0 {
		timeout = time.Duration(s.TimeoutSeconds) * time.Second
	}
	var envv []string
	for _, k := range sortedMapKeys(s.Env) {
		envv = append(envv, k+"="+s.Env[k])
	}
	envv = append(envv, "SKIFF_NODE_NAME="+env.NodeName)
	if len(s.Unless) > 0 {
		if _, err := (run.Cmd{Name: s.Unless[0], Args: s.Unless[1:], As: u, Env: envv, Timeout: timeout}).Run(env.Ctx); err == nil {
			st.Hash, st.OK = hash, true
			env.SetState(mustJSON(st))
			return Result{Phase: v1alpha1.Applied, Message: "skipped: unless succeeded", After: interval}
		}
	}

	// The script goes in a file only its runner can read; on the command line
	// it would show in ps.
	f, err := os.CreateTemp("", "skiff-script-*")
	if err != nil {
		return failed(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(body); err != nil {
		f.Close()
		return failed(err)
	}
	f.Close()
	_ = os.Chmod(f.Name(), 0o700)
	if u != nil && run.Root() {
		_ = os.Chown(f.Name(), int(u.UID), int(u.GID))
	}
	args := append(append([]string{}, interp[1:]...), f.Name())
	r, runErr := run.Cmd{Name: interp[0], Args: args, As: u, Env: envv, Timeout: timeout}.Run(env.Ctx)
	st = scriptState{Hash: hash, LastRun: time.Now(), ExitCode: r.ExitCode, OK: runErr == nil,
		Output: run.Tail(strings.TrimSpace(r.Stdout+"\n"+r.Stderr), 300)}
	env.SetState(mustJSON(st))
	if runErr != nil {
		return failed(runErr)
	}
	return Result{Phase: v1alpha1.Applied, Message: summary(st), After: interval}
}

func summary(st scriptState) string {
	if st.LastRun.IsZero() {
		return "ran"
	}
	msg := fmt.Sprintf("ran %s, exit %d", st.LastRun.UTC().Format(time.RFC3339), st.ExitCode)
	if st.Output != "" {
		msg += ": " + st.Output
	}
	return msg
}

func scriptHash(body []byte, interp []string, s v1alpha1.MacScriptSpec) string {
	h := sha256.New()
	h.Write(body)
	fmt.Fprintf(h, "\x00%q\x00%s\x00%s\x00%s\x00%q\x00%q", interp, s.User, s.Creates, s.Run, s.Unless, s.Env)
	return hex.EncodeToString(h.Sum(nil))
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (script) Undo(*Env, json.RawMessage) error { return nil }
