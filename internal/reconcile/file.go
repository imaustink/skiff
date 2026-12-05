package reconcile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type file struct{}

func (file) Kind() string { return "MacFile" }

type fileUndo struct {
	Path string `json:"path"`
}

// refusedPath is a path no resource may write, as a guard against a typo
// taking out the OS. SIP covers most of these already.
func refusedPath(p string) bool {
	p = filepath.Clean(p)
	if p == "/" {
		return true
	}
	for _, pre := range []string{"/System", "/bin", "/sbin", "/usr", "/private/var/db", "/var/db", "/Library/Apple"} {
		if p == pre || strings.HasPrefix(p, pre+"/") {
			return !(strings.HasPrefix(p, "/usr/local/") || p == "/usr/local")
		}
	}
	return skiffOwn(strings.TrimSuffix(filepath.Base(p), ".plist"))
}

func (file) Apply(env *Env, obj *unstructured.Unstructured) Result {
	f, err := decode[v1alpha1.MacFile](obj)
	if err != nil {
		return failed(err)
	}
	if !filepath.IsAbs(f.Spec.Path) || filepath.Clean(f.Spec.Path) != f.Spec.Path {
		return failed(fmt.Errorf("path must be clean and absolute"))
	}
	if refusedPath(f.Spec.Path) {
		return failed(fmt.Errorf("skiff does not write %s", f.Spec.Path))
	}
	path := env.Path(f.Spec.Path)
	fi, statErr := os.Lstat(path)
	if statErr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return failed(fmt.Errorf("%s is a symlink; skiff does not write through symlinks", f.Spec.Path))
	}
	if statErr == nil && fi.IsDir() {
		return failed(fmt.Errorf("%s is a directory", f.Spec.Path))
	}

	if ensureOf(f.Spec.Ensure) == v1alpha1.Absent {
		if statErr != nil {
			return applied("absent")
		}
		if err := os.Remove(path); err != nil {
			return failed(permission(err))
		}
		return applied("removed")
	}

	want, err := content(env, f.Spec.Content, f.Spec.ContentBase64, f.Spec.ContentFrom)
	if err != nil {
		return failed(err)
	}
	mode := os.FileMode(0o644)
	if f.Spec.Mode != "" {
		m, err := strconv.ParseUint(f.Spec.Mode, 8, 32)
		if err != nil {
			return failed(fmt.Errorf("mode %q: %w", f.Spec.Mode, err))
		}
		mode = os.FileMode(m)
	}
	uid, gid, err := owner(f.Spec.Owner, f.Spec.Group)
	if err != nil {
		return failed(err)
	}

	var changes []string
	if statErr != nil {
		changes = append(changes, "created")
	} else {
		have, err := os.ReadFile(path)
		if err != nil {
			return failed(permission(err))
		}
		if !bytes.Equal(have, want) {
			changes = append(changes, "content")
		}
		if fi.Mode().Perm() != mode.Perm() {
			changes = append(changes, "mode")
		}
		if st := fi.Sys().(*syscall.Stat_t); uid >= 0 && (int(st.Uid) != uid || int(st.Gid) != gid) {
			changes = append(changes, "owner")
		}
	}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: f.Spec.RemoveOnDelete, Undo: mustJSON(fileUndo{path})}
	if len(changes) == 0 {
		res.Message = "matches"
		return res
	}
	if uid >= 0 && !run.Root() && uid != os.Getuid() {
		return needsRoot([]string{"write " + f.Spec.Path + " owned by " + f.Spec.Owner})
	}
	if err := writeAtomic(path, want, mode, uid, gid); err != nil {
		return failed(permission(err))
	}
	res.Message = "wrote " + strings.Join(changes, ", ")
	return res
}

// owner resolves owner and group names. Without root and without either set,
// it returns -1: leave ownership as it falls.
func owner(user, group string) (int, int, error) {
	if user == "" && group == "" {
		if !run.Root() {
			return -1, -1, nil
		}
		return 0, 0, nil
	}
	uid, gid := 0, 0
	if user != "" {
		u, err := run.Lookup(user)
		if err != nil {
			return 0, 0, err
		}
		uid, gid = int(u.UID), int(u.GID)
	}
	if group != "" {
		g, err := lookupGroup(group)
		if err != nil {
			return 0, 0, err
		}
		gid = g
	}
	return uid, gid, nil
}

// writeAtomic writes through a temp file in the same directory, so readers
// never see half a file and a symlink at the path is replaced, not followed.
func writeAtomic(path string, b []byte, mode os.FileMode, uid, gid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".skiff-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if uid >= 0 {
		if err := tmp.Chown(uid, gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func permission(err error) error {
	if errors.Is(err, os.ErrPermission) && !run.Root() {
		return fmt.Errorf("%v: %w", err, run.ErrNeedsRoot)
	}
	return err
}

func (file) Undo(env *Env, undo json.RawMessage) error {
	var u fileUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	if err := os.Remove(u.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func lookupGroup(name string) (int, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(g.Gid)
}
