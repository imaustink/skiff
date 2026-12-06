package reconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	dscl        = "/usr/bin/dscl"
	dseditgroup = "/usr/sbin/dseditgroup"
	sysadminctl = "/usr/sbin/sysadminctl"
)

// dsAttr reads one attribute of a directory record: dscl . -read /Users/x
// RealName. Values can be on the same line or, when long, on the next.
// Missing record: errNoRecord. Missing attribute: "".
func dsAttr(env *Env, record, attr string) (string, error) {
	o, err := out(env, dscl, ".", "-read", record, attr)
	if err != nil {
		if strings.Contains(err.Error(), "eDSRecordNotFound") || strings.Contains(err.Error(), "eDSUnknownNodeName") {
			return "", errNoRecord
		}
		if strings.Contains(err.Error(), "No such key") {
			return "", nil
		}
		return "", err
	}
	return parseDSAttr(o, attr), nil
}

var errNoRecord = errors.New("no such record")

func parseDSAttr(o, attr string) string {
	o = strings.TrimSpace(o)
	if !strings.HasPrefix(o, attr+":") {
		return ""
	}
	return strings.TrimSpace(strings.Join(strings.Fields(strings.TrimPrefix(o, attr+":")), " "))
}

// ---- MacUser -----------------------------------------------------------------

type macUser struct{}

func (macUser) Kind() string { return "MacUser" }

type userUndo struct {
	Name string `json:"name"`
}

func (macUser) Apply(env *Env, obj *unstructured.Unstructured) Result {
	mu, err := decode[v1alpha1.MacUser](obj)
	if err != nil {
		return failed(err)
	}
	s := mu.Spec
	rec := "/Users/" + s.Name
	_, err = dsAttr(env, rec, "UniqueID")
	exists := err == nil
	if err != nil && !errors.Is(err, errNoRecord) {
		return failed(err)
	}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if !exists {
			return applied("absent")
		}
		if err := deleteUser(env, s.Name); err != nil {
			return failed(err)
		}
		return applied("deleted %s (home folder kept)", s.Name)
	}

	res := Result{Phase: v1alpha1.Applied}
	var did []string
	if !exists {
		if !run.Root() {
			return needsRoot([]string{"create user " + s.Name})
		}
		args := []string{"-addUser", s.Name, "-shell", or(s.Shell, "/bin/zsh")}
		if s.RealName != "" {
			args = append(args, "-fullName", s.RealName)
		}
		if s.UID != 0 {
			args = append(args, "-UID", strconv.Itoa(int(s.UID)))
		}
		var stdin string
		if s.PasswordFrom != nil {
			pw, err := content(env, nil, nil, s.PasswordFrom)
			if err != nil {
				return failed(fmt.Errorf("passwordFrom: %w", err))
			}
			// "-" makes sysadminctl prompt; with no terminal (launchd) it
			// reads the answer from stdin, so the password is never an
			// argument anyone could see in ps.
			args = append(args, "-password", "-")
			stdin = strings.TrimRight(string(pw), "\r\n") + "\n"
		}
		if _, err := (run.Cmd{Name: sysadminctl, Args: args, Stdin: stdin, Timeout: 2 * time.Minute}).Run(env.Ctx); err != nil {
			return failed(fmt.Errorf("sysadminctl -addUser: %v", err))
		}
		if _, err := dsAttr(env, rec, "UniqueID"); err != nil {
			return failed(fmt.Errorf("sysadminctl ran but %s doesn't exist: %v", s.Name, err))
		}
		did = append(did, "created "+s.Name)
		// Only an account skiff made is deleted on removeOnDelete.
		res.RemoveOnDelete, res.Undo = s.RemoveOnDelete, mustJSON(userUndo{Name: s.Name})
		env.SetState(mustJSON(userUndo{Name: s.Name}))
	} else if len(env.State) > 0 {
		var made userUndo
		if json.Unmarshal(env.State, &made) == nil && made.Name == s.Name {
			res.RemoveOnDelete, res.Undo = s.RemoveOnDelete, mustJSON(made)
		}
	}

	var cs []change
	if s.RealName != "" {
		cs = append(cs, dsChange(env, rec, "RealName", s.RealName))
	}
	if s.Shell != "" {
		cs = append(cs, dsChange(env, rec, "UserShell", s.Shell))
	}
	if s.Hidden != nil {
		want := map[bool]string{true: "1", false: ""}[*s.Hidden]
		cs = append(cs, change{name: "hidden", want: want,
			get: func() (string, error) {
				v, err := dsAttr(env, rec, "IsHidden")
				if v == "0" {
					v = ""
				}
				return v, err
			},
			set: func() error {
				if want == "" {
					return do(env, dscl, ".", "-delete", rec, "IsHidden")
				}
				return do(env, dscl, ".", "-create", rec, "IsHidden", "1")
			}})
	}
	if s.Admin != nil {
		cs = append(cs, memberChange(env, "admin", s.Name, *s.Admin))
	}
	r := converge(env, cs)
	if r.Phase != v1alpha1.Applied {
		if len(did) > 0 {
			r.Message = strings.Join(did, ", ") + "; " + r.Message
		}
		return r
	}
	res.Message = strings.Join(append(did, r.Message), "; ")
	return res
}

func dsChange(env *Env, rec, attr, want string) change {
	return change{name: attr, want: want,
		get: func() (string, error) { return dsAttr(env, rec, attr) },
		set: func() error { return do(env, dscl, ".", "-create", rec, attr, want) }}
}

// isMember asks the directory, which also counts nested groups.
func isMember(env *Env, group, user string) (bool, error) {
	o, err := out(env, dseditgroup, "-o", "checkmember", "-m", user, group)
	if strings.HasPrefix(o, "yes") {
		return true, nil
	}
	if strings.HasPrefix(o, "no") || (err != nil && strings.Contains(err.Error(), "no "+user)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return false, fmt.Errorf("dseditgroup checkmember: %q", o)
}

func memberChange(env *Env, group, user string, want bool) change {
	return change{name: user + " in " + group, want: onOff(want),
		get: func() (string, error) {
			m, err := isMember(env, group, user)
			return onOff(m), err
		},
		set: func() error {
			op := map[bool]string{true: "-a", false: "-d"}[want]
			return do(env, dseditgroup, "-o", "edit", op, user, "-t", "user", group)
		}}
}

func deleteUser(env *Env, name string) error {
	uid, err := dsAttr(env, "/Users/"+name, "UniqueID")
	if errors.Is(err, errNoRecord) {
		return nil
	}
	if err != nil {
		return err
	}
	if n, _ := strconv.Atoi(uid); n < 501 {
		return fmt.Errorf("refusing to delete %s: uid %s is a system account", name, uid)
	}
	if c, _ := run.ConsoleUser(); c == name {
		return fmt.Errorf("refusing to delete %s: logged in at the screen", name)
	}
	if !run.Root() {
		return fmt.Errorf("deleting user %s: %w", name, run.ErrNeedsRoot)
	}
	return do(env, sysadminctl, "-deleteUser", name, "-keepHome")
}

func (macUser) Undo(env *Env, undo json.RawMessage) error {
	var u userUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	return deleteUser(env, u.Name)
}

// ---- MacGroup ------------------------------------------------------------------

type macGroup struct{}

func (macGroup) Kind() string { return "MacGroup" }

type groupUndo struct {
	Name string `json:"name"`
}

// groupMembers are the users listed in a group (GroupMembership), not
// nested groups.
func groupMembers(env *Env, name string) ([]string, error) {
	v, err := dsAttr(env, "/Groups/"+name, "GroupMembership")
	if err != nil {
		return nil, err
	}
	return strings.Fields(v), nil
}

// memberPlan is who to add and who to take out.
func memberPlan(have, want []string, exclusive bool) (add, remove []string) {
	for _, w := range want {
		if !slices.Contains(have, w) {
			add = append(add, w)
		}
	}
	if exclusive {
		for _, h := range have {
			if !slices.Contains(want, h) {
				remove = append(remove, h)
			}
		}
	}
	return add, remove
}

func (macGroup) Apply(env *Env, obj *unstructured.Unstructured) Result {
	mg, err := decode[v1alpha1.MacGroup](obj)
	if err != nil {
		return failed(err)
	}
	s := mg.Spec
	have, err := groupMembers(env, s.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, errNoRecord) {
		return failed(err)
	}
	var made groupUndo
	_ = json.Unmarshal(env.State, &made)
	ours := made.Name == s.Name

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		switch {
		case !exists:
			return applied("absent")
		case !ours:
			return failed(fmt.Errorf("group %s wasn't created by skiff; not deleting it", s.Name))
		case !run.Root():
			return needsRoot([]string{"delete group " + s.Name})
		}
		if err := do(env, dseditgroup, "-o", "delete", s.Name); err != nil {
			return failed(err)
		}
		env.SetState(nil)
		return applied("deleted group %s", s.Name)
	}

	var did []string
	if !exists {
		if !run.Root() {
			return needsRoot([]string{"create group " + s.Name})
		}
		args := []string{"-o", "create"}
		if s.RealName != "" {
			args = append(args, "-r", s.RealName)
		}
		if err := do(env, dseditgroup, append(args, s.Name)...); err != nil {
			return failed(err)
		}
		env.SetState(mustJSON(groupUndo{Name: s.Name}))
		ours, have = true, nil
		did = append(did, "created group "+s.Name)
	}
	add, remove := memberPlan(have, s.Members, s.Exclusive)
	// GroupMembership leaves out users whose primary group this is (staff,
	// for most people); ask the directory before adding someone.
	add = slices.DeleteFunc(add, func(u string) bool {
		m, err := isMember(env, s.Name, u)
		return err == nil && m
	})
	if len(add)+len(remove) > 0 && !run.Root() {
		return needsRoot([]string{fmt.Sprintf("add %v to and remove %v from %s", add, remove, s.Name)})
	}
	for _, u := range add {
		if _, err := run.Lookup(u); err != nil {
			return failed(fmt.Errorf("member %s: %v", u, err))
		}
		if err := do(env, dseditgroup, "-o", "edit", "-a", u, "-t", "user", s.Name); err != nil {
			return failed(err)
		}
		did = append(did, "added "+u)
	}
	for _, u := range remove {
		if err := do(env, dseditgroup, "-o", "edit", "-d", u, "-t", "user", s.Name); err != nil {
			return failed(err)
		}
		did = append(did, "removed "+u)
	}
	res := Result{Phase: v1alpha1.Applied, Message: "members match"}
	if len(did) > 0 {
		res.Message = strings.Join(did, ", ")
	}
	if ours {
		res.RemoveOnDelete, res.Undo = s.RemoveOnDelete, mustJSON(groupUndo{Name: s.Name})
	}
	return res
}

func (macGroup) Undo(env *Env, undo json.RawMessage) error {
	var g groupUndo
	if err := json.Unmarshal(undo, &g); err != nil {
		return err
	}
	if _, err := groupMembers(env, g.Name); errors.Is(err, errNoRecord) {
		return nil
	}
	if !run.Root() {
		return fmt.Errorf("deleting group %s: %w", g.Name, run.ErrNeedsRoot)
	}
	return do(env, dseditgroup, "-o", "delete", g.Name)
}

// ---- MacSudoers ----------------------------------------------------------------

type sudoers struct{}

func (sudoers) Kind() string { return "MacSudoers" }

const (
	sudoersDir = "/etc/sudoers.d"
	visudo     = "/usr/sbin/visudo"
)

// sudoersPath is the drop-in for a resource. sudo skips files in
// sudoers.d with a dot or ending in ~, so the name is kept plain.
func sudoersPath(env *Env, name string) string {
	return env.Path(filepath.Join(sudoersDir, "skiff-"+strings.NewReplacer(".", "-").Replace(name)))
}

func renderSudoers(id string, rules []string) ([]byte, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by skiff (%s). Changes here are reverted.\n", id)
	for i, r := range rules {
		if strings.ContainsAny(r, "\n\r") {
			return nil, fmt.Errorf("rules[%d] has a line break; give one rule per item", i)
		}
		if strings.TrimSpace(r) == "" {
			return nil, fmt.Errorf("rules[%d] is empty", i)
		}
		b.WriteString(r + "\n")
	}
	return []byte(b.String()), nil
}

// checkSudoers runs visudo's syntax check on content, in a file of its own.
func checkSudoers(env *Env, content []byte) error {
	tmp, err := os.CreateTemp("", "skiff-sudoers-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	if _, err := (run.Cmd{Name: visudo, Args: []string{"-c", "-q", "-f", tmp.Name()}, Timeout: 30 * time.Second}).Run(env.Ctx); err != nil {
		return fmt.Errorf("visudo rejected it: %v", err)
	}
	return nil
}

func (sudoers) Apply(env *Env, obj *unstructured.Unstructured) Result {
	su, err := decode[v1alpha1.MacSudoers](obj)
	if err != nil {
		return failed(err)
	}
	s := su.Spec
	path := sudoersPath(env, obj.GetName())
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(fileUndo{Path: path})}
	if ensureOf(s.Ensure) == v1alpha1.Absent {
		changed, err := removeFiles(path)
		if err != nil {
			return failed(err)
		}
		res.Message = map[bool]string{true: "removed " + filepath.Base(path), false: "absent"}[changed]
		return res
	}
	want, err := renderSudoers(blockID(obj), s.Rules)
	if err != nil {
		return failed(err)
	}
	if err := checkSudoers(env, want); err != nil {
		return failed(err)
	}
	if !env.Dev() && !run.Root() {
		return needsRoot([]string{"write " + path})
	}
	if !env.Dev() {
		if err := sudoersIncludesDir(); err != nil {
			return failed(err)
		}
	}
	uid, gid := systemOwner()
	if err := ensureDir(filepath.Dir(path), 0o755, uid, gid); err != nil {
		return failed(err)
	}
	changed, err := syncFile(path, want, 0o440, uid, gid)
	if err != nil {
		return failed(err)
	}
	res.Message = map[bool]string{true: "wrote " + filepath.Base(path), false: "matches"}[changed]
	return res
}

// sudoersIncludesDir checks that /etc/sudoers reads sudoers.d, as macOS's
// does: a drop-in nobody reads would report Applied and do nothing.
func sudoersIncludesDir() error {
	b, err := os.ReadFile("/etc/sudoers")
	if err != nil {
		return permission(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && (f[0] == "#includedir" || f[0] == "@includedir") &&
			(f[1] == sudoersDir || f[1] == "/private"+sudoersDir) {
			return nil
		}
	}
	return errors.New("/etc/sudoers doesn't include /etc/sudoers.d")
}

func (sudoers) Undo(env *Env, undo json.RawMessage) error { return file{}.Undo(env, undo) }

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
