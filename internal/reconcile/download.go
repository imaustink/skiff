package reconcile

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ---- MacDownload
//
// The resource's state on the Mac records the sha256 it installed, and for
// a file, the installed file's own sha256: while both still hold, nothing
// is downloaded. An app is only checked for being there, so an app that
// updates itself isn't put back every resync.

const (
	maxDownload = 4 << 30 // bytes
	maxExtract  = 8 << 30
)

type download struct {
	client *http.Client // nil: http.DefaultClient's behaviour, with a timeout
}

func (*download) Kind() string { return "MacDownload" }

type downloadState struct {
	SHA256    string `json:"sha256"`
	Installed string `json:"installed,omitempty"` // a file's own sha256
}

type downloadUndo struct {
	Path string `json:"path"`
	App  bool   `json:"app,omitempty"`
}

func (d *download) Apply(env *Env, obj *unstructured.Unstructured) Result {
	o, err := decode[v1alpha1.MacDownload](obj)
	if err != nil {
		return failed(err)
	}
	s := o.Spec
	if !filepath.IsAbs(s.Path) || filepath.Clean(s.Path) != s.Path {
		return failed(errors.New("path must be clean and absolute"))
	}
	if refusedPath(s.Path) {
		return failed(fmt.Errorf("skiff does not write %s", s.Path))
	}
	app := strings.HasSuffix(s.Path, ".app")
	if app && s.Extract == "" {
		return failed(errors.New("an app comes in an archive: set extract to the .app inside it"))
	}
	dest := env.Path(s.Path)
	fi, statErr := os.Lstat(dest)
	switch {
	case statErr == nil && fi.Mode()&os.ModeSymlink != 0:
		return failed(fmt.Errorf("%s is a symlink; skiff does not write through symlinks", s.Path))
	case statErr == nil && fi.IsDir() != app:
		return failed(fmt.Errorf("%s is a %s, and path says %s", s.Path, kindOf(fi.IsDir()), kindOf(app)))
	}

	if ensureOf(s.Ensure) == v1alpha1.Absent {
		if statErr != nil {
			return applied("absent")
		}
		if err := os.RemoveAll(dest); err != nil {
			return failed(permission(err))
		}
		return applied("removed")
	}

	mode := os.FileMode(0o755)
	if s.Mode != "" {
		m, err := strconv.ParseUint(s.Mode, 8, 32)
		if err != nil {
			return failed(fmt.Errorf("mode %q: %w", s.Mode, err))
		}
		mode = os.FileMode(m)
	}
	uid, gid, err := owner(s.Owner, s.Group)
	if err != nil {
		return failed(err)
	}
	if uid >= 0 && !run.Root() && uid != os.Getuid() {
		return needsRoot([]string{"install " + s.Path + " owned by " + s.Owner})
	}
	res := Result{Phase: v1alpha1.Applied, RemoveOnDelete: s.RemoveOnDelete, Undo: mustJSON(downloadUndo{dest, app})}

	var st downloadState
	_ = json.Unmarshal(env.State, &st)
	if statErr == nil && st.SHA256 == s.SHA256 {
		if app {
			res.Message = "installed"
			return res
		}
		if have, err := fileSHA256(dest); err == nil && have == st.Installed {
			fixed, err := fixFile(dest, fi, mode, uid, gid)
			if err != nil {
				return failed(permission(err))
			}
			res.Message = "matches" + fixed
			return res
		}
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(dest), ".skiff-dl-")
	if err != nil {
		if mkErr := os.MkdirAll(filepath.Dir(dest), 0o755); mkErr != nil {
			return failed(permission(mkErr))
		}
		if tmpDir, err = os.MkdirTemp(filepath.Dir(dest), ".skiff-dl-"); err != nil {
			return failed(permission(err))
		}
	}
	defer os.RemoveAll(tmpDir)

	got := filepath.Join(tmpDir, "download")
	if err := d.fetch(env, s.URL, s.SHA256, got); err != nil {
		return failed(err)
	}
	payload := got
	if s.Extract != "" {
		root := filepath.Join(tmpDir, "x")
		if err := extract(got, s.Extract, root); err != nil {
			return failed(err)
		}
		payload = filepath.Join(root, filepath.FromSlash(s.Extract))
	}
	pfi, err := os.Lstat(payload)
	if err != nil {
		return failed(err)
	}
	if pfi.IsDir() != app {
		return failed(fmt.Errorf("%s in the download is a %s, and path says %s", s.Extract, kindOf(pfi.IsDir()), kindOf(app)))
	}

	newState := downloadState{SHA256: s.SHA256}
	if app {
		if err := installApp(payload, dest, tmpDir, uid, gid); err != nil {
			return failed(permission(err))
		}
		res.Message = "installed just now"
	} else {
		sum, err := fileSHA256(payload)
		if err != nil {
			return failed(err)
		}
		newState.Installed = sum
		if have, err := fileSHA256(dest); err == nil && have == sum {
			// Already there (installed by hand): take it over as it is.
			if fi, err = os.Lstat(dest); err != nil {
				return failed(err)
			}
			fixed, err := fixFile(dest, fi, mode, uid, gid)
			if err != nil {
				return failed(permission(err))
			}
			res.Message = "matches the download" + fixed
		} else {
			if err := installFile(payload, dest, mode, uid, gid); err != nil {
				return failed(permission(err))
			}
			res.Message = "installed just now"
		}
	}
	if env.SetState != nil {
		env.SetState(mustJSON(newState))
	}
	return res
}

func (d *download) Undo(env *Env, undo json.RawMessage) error {
	var u downloadUndo
	if err := json.Unmarshal(undo, &u); err != nil {
		return err
	}
	if err := os.RemoveAll(u.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func kindOf(dir bool) string {
	if dir {
		return "directory (an app)"
	}
	return "file"
}

// fetch downloads url to dst, checking its sha256 as it goes.
func (d *download) fetch(env *Env, url, want, dst string) error {
	client := d.client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Minute}
	}
	req, err := http.NewRequestWithContext(env.Ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "skiff")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxDownload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	if n > maxDownload {
		return fmt.Errorf("GET %s: larger than %d GiB", url, maxDownload>>30)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("GET %s: sha256 is %s, not %s; not installed", url, got, want)
	}
	return nil
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fixFile sets a file's mode and owner if they differ, and says so.
func fixFile(p string, fi os.FileInfo, mode os.FileMode, uid, gid int) (string, error) {
	var fixed []string
	if fi.Mode().Perm() != mode.Perm() {
		if err := os.Chmod(p, mode); err != nil {
			return "", err
		}
		fixed = append(fixed, "mode")
	}
	if st := fi.Sys().(*syscall.Stat_t); uid >= 0 && (int(st.Uid) != uid || int(st.Gid) != gid) {
		if err := os.Lchown(p, uid, gid); err != nil {
			return "", err
		}
		fixed = append(fixed, "owner")
	}
	if len(fixed) == 0 {
		return "", nil
	}
	return "; set " + strings.Join(fixed, ", "), nil
}

// installFile copies src next to dst and renames it over dst, so the path
// never holds half a file and a running binary keeps its old inode.
func installFile(src, dst string, mode os.FileMode, uid, gid int) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".skiff-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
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
	return os.Rename(tmp.Name(), dst)
}

// installApp moves the extracted bundle into place. An old bundle is moved
// aside first and deleted after, so the path is never empty for long and
// never holds a mix of the two.
func installApp(src, dst, tmpDir string, uid, gid int) error {
	if uid >= 0 {
		err := filepath.WalkDir(src, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(p, uid, gid)
		})
		if err != nil {
			return err
		}
	}
	old := filepath.Join(tmpDir, "old.app")
	if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	return nil // tmpDir, with the old bundle, is removed by the caller
}

// ---- archives

// extract takes member (a file, or a directory and everything under it) out
// of a .tar.gz or .zip at archive, into root, keeping its path. Entries
// that would land outside root, links out of the member, and macOS's
// AppleDouble files are refused or skipped.
func extract(archive, member, root string) error {
	member = path.Clean(member)
	if !validEntry(member) {
		return fmt.Errorf("extract %q: not a relative path inside the archive", member)
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return fmt.Errorf("reading the download: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	x := &extractor{member: member, root: root, budget: maxExtract}
	switch {
	case magic[0] == 0x1f && magic[1] == 0x8b:
		err = x.tar(f)
	case bytes.Equal(magic, []byte("PK\x03\x04")):
		var fi os.FileInfo
		if fi, err = f.Stat(); err == nil {
			err = x.zip(f, fi.Size())
		}
	default:
		return errors.New("extract: the download isn't a .tar.gz or .zip")
	}
	if err != nil {
		return err
	}
	if !x.found {
		return fmt.Errorf("extract: %s isn't in the archive (it has %s)", member, strings.Join(x.top(), ", "))
	}
	return checkLinks(x.dest(member))
}

// validEntry: relative, clean, and not climbing out.
func validEntry(name string) bool {
	return name != "" && name != "." && !path.IsAbs(name) && name != ".." && !strings.HasPrefix(name, "../")
}

type extractor struct {
	member string
	root   string
	budget int64
	found  bool
	tops   map[string]bool
}

func (x *extractor) top() []string {
	var t []string
	for n := range x.tops {
		t = append(t, n)
		if len(t) == 5 {
			t = append(t, "…")
			break
		}
	}
	return t
}

// want says whether an entry is part of the member, after cleaning its name.
func (x *extractor) want(raw string) (string, bool, error) {
	name := path.Clean(strings.TrimPrefix(raw, "./"))
	if name == "." {
		return "", false, nil
	}
	if !validEntry(name) {
		return "", false, fmt.Errorf("extract: archive entry %q points outside it", raw)
	}
	if x.tops == nil {
		x.tops = map[string]bool{}
	}
	x.tops[strings.SplitN(name, "/", 2)[0]] = true
	base := path.Base(name)
	if strings.HasPrefix(base, "._") || name == "__MACOSX" || strings.HasPrefix(name, "__MACOSX/") || base == ".DS_Store" {
		return "", false, nil
	}
	if name != x.member && !strings.HasPrefix(name, x.member+"/") {
		return "", false, nil
	}
	x.found = true
	return name, true, nil
}

func (x *extractor) dest(name string) string { return filepath.Join(x.root, filepath.FromSlash(name)) }

// parents makes the directories above an entry. None of them may be a
// link: a link's target is checked as text, and an entry written through
// one could climb out of the archive on disk (a link deeper than what it
// points at turns `..` into somewhere else). Archives store real paths, so
// a bundle never needs it.
func (x *extractor) parents(name string) error {
	dir := x.root
	parts := strings.Split(name, "/")
	for _, p := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, p)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("extract: %s goes through the link %s", name, strings.TrimPrefix(dir, x.root+"/"))
		case !fi.IsDir():
			return fmt.Errorf("extract: %s is under a file", name)
		}
	}
	return nil
}

func (x *extractor) dir(name string) error {
	if err := x.parents(name); err != nil {
		return err
	}
	p := x.dest(name)
	if fi, err := os.Lstat(p); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("extract: %s is a directory and something else", name)
		}
		return nil
	}
	return os.Mkdir(p, 0o755)
}

func (x *extractor) file(name string, mode os.FileMode, r io.Reader) error {
	if err := x.parents(name); err != nil {
		return err
	}
	p := x.dest(name)
	// O_EXCL: a second entry with the same name, or one through a link the
	// archive made, fails instead of writing through it.
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm()|0o200)
	if err != nil {
		return fmt.Errorf("extract %s: %w", name, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, x.budget+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("extract %s: %w", name, err)
	}
	if x.budget -= n; x.budget < 0 {
		return fmt.Errorf("extract: more than %d GiB unpacked", maxExtract>>30)
	}
	return os.Chmod(p, mode.Perm())
}

// link makes a symlink whose target stays inside the member: bundles link
// Versions/Current -> A, never out of themselves.
func (x *extractor) link(name, target string) error {
	if path.IsAbs(target) {
		return fmt.Errorf("extract: link %s -> %s is absolute", name, target)
	}
	to := path.Clean(path.Join(path.Dir(name), target))
	if to != x.member && !strings.HasPrefix(to, x.member+"/") {
		return fmt.Errorf("extract: link %s -> %s leaves %s", name, target, x.member)
	}
	if err := x.parents(name); err != nil {
		return err
	}
	return os.Symlink(target, x.dest(name))
}

// checkLinks makes sure every link in the extracted member resolves, on
// disk, to something inside it.
func checkLinks(member string) error {
	base, err := filepath.EvalSymlinks(member)
	if err != nil {
		return err
	}
	return filepath.WalkDir(member, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink == 0 {
			return err
		}
		to, err := filepath.EvalSymlinks(p)
		if err != nil {
			return fmt.Errorf("extract: link %s doesn't resolve: %w", p, err)
		}
		if to != base && !strings.HasPrefix(to, base+string(filepath.Separator)) {
			return fmt.Errorf("extract: link %s leads out of what's installed", strings.TrimPrefix(p, filepath.Dir(member)+"/"))
		}
		return nil
	})
}

func (x *extractor) tar(r io.Reader) error {
	gz, err := gzip.NewReader(bufio.NewReader(r))
	if err != nil {
		return fmt.Errorf("extract: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("extract: %w", err)
		}
		name, ok, err := x.want(h.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = x.dir(name)
		case tar.TypeReg:
			err = x.file(name, os.FileMode(h.Mode), tr)
		case tar.TypeSymlink:
			err = x.link(name, h.Linkname)
		default:
			err = fmt.Errorf("extract: %s is a %q entry, which skiff doesn't unpack", h.Name, h.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

func (x *extractor) zip(r io.ReaderAt, size int64) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("extract: %w", err)
	}
	for _, f := range zr.File {
		name, ok, err := x.want(f.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		m := f.Mode()
		switch {
		case m.IsDir():
			err = x.dir(name)
		case m&os.ModeSymlink != 0:
			var target []byte
			if target, err = readZip(f, 4096); err == nil {
				err = x.link(name, string(target))
			}
		case m.IsRegular():
			var rc io.ReadCloser
			if rc, err = f.Open(); err == nil {
				err = x.file(name, m, rc)
				rc.Close()
			}
		default:
			err = fmt.Errorf("extract: %s is a %v entry, which skiff doesn't unpack", f.Name, m.Type())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func readZip(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}
