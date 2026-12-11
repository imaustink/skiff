package reconcile

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
)

type entry struct {
	name, body, link string
	dir, hard        bool
	mode             int64
}

func tarGz(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644}
		if e.mode != 0 {
			h.Mode = e.mode
		}
		switch {
		case e.dir:
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		case e.hard:
			h.Typeflag, h.Linkname = tar.TypeLink, e.link
		case e.link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		switch {
		case e.dir:
			h.Name = strings.TrimSuffix(e.name, "/") + "/"
			h.SetMode(os.ModeDir | 0o755)
		case e.link != "":
			h.SetMode(os.ModeSymlink | 0o777)
		default:
			m := os.FileMode(0o644)
			if e.mode != 0 {
				m = os.FileMode(e.mode)
			}
			h.SetMode(m)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if e.link != "" {
			_, _ = w.Write([]byte(e.link))
		} else if !e.dir {
			_, _ = w.Write([]byte(e.body))
		}
	}
	zw.Close()
	return buf.Bytes()
}

// bundle is an app shaped like a real one: a framework with the usual
// Versions/Current links, and an AppleDouble file macOS's tar adds.
var bundle = []entry{
	{name: "Tool.app/", dir: true},
	{name: "Tool.app/Contents/Info.plist", body: "<plist/>"},
	{name: "Tool.app/Contents/MacOS/Tool", body: "#!/bin/sh\n", mode: 0o755},
	{name: "Tool.app/Contents/Frameworks/X.framework/Versions/A/X", body: "lib", mode: 0o755},
	{name: "Tool.app/Contents/Frameworks/X.framework/Versions/Current", link: "A"},
	{name: "Tool.app/Contents/Frameworks/X.framework/X", link: "Versions/Current/X"},
	{name: "Tool.app/Contents/._Info.plist", body: "appledouble"},
	{name: "README", body: "not wanted"},
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// serve serves body at /f and counts requests.
func serve(t *testing.T, body []byte) (*download, string, *int32) {
	var n int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &download{client: srv.Client()}, srv.URL + "/f", &n
}

// apply runs Apply with the state the last apply left, like the controller.
func applyDL(t *testing.T, d *download, env *Env, state *json.RawMessage, spec map[string]any) Result {
	t.Helper()
	env.State = *state
	return d.Apply(env, obj(t, "MacDownload", "x", spec))
}

func TestDownloadFile(t *testing.T) {
	env, _, state := devEnv(t)
	bin := []byte("\xcf\xfa\xed\xfe a binary")
	d, url, hits := serve(t, bin)
	spec := map[string]any{"url": url, "sha256": sum(bin), "path": "/usr/local/bin/tool", "removeOnDelete": true}
	p := filepath.Join(env.Root, "usr/local/bin/tool")

	if r := applyDL(t, d, env, state, spec); r.Phase != v1alpha1.Applied || r.Message != "installed just now" {
		t.Fatalf("first: %+v", r)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, bin) {
		t.Fatal("content")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if r := applyDL(t, d, env, state, spec); r.Message != "matches" || *hits != 1 {
		t.Fatalf("second: %+v, %d downloads", r, *hits)
	}

	_ = os.Chmod(p, 0o700)
	if r := applyDL(t, d, env, state, spec); r.Message != "matches; set mode" || *hits != 1 {
		t.Fatalf("mode drift: %+v, %d downloads", r, *hits)
	}
	_ = os.WriteFile(p, []byte("changed"), 0o755)
	if r := applyDL(t, d, env, state, spec); r.Message != "installed just now" || *hits != 2 {
		t.Fatalf("content drift: %+v", r)
	}

	r := applyDL(t, d, env, state, spec)
	if err := d.Undo(env, r.Undo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("undo left the file")
	}
}

func TestDownloadTakesOverAndRefusesBadSum(t *testing.T) {
	env, _, state := devEnv(t)
	bin := []byte("already here")
	d, url, _ := serve(t, bin)
	p := filepath.Join(env.Root, "usr/local/bin/tool")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, bin, 0o755)
	if r := applyDL(t, d, env, state, map[string]any{"url": url, "sha256": sum(bin), "path": "/usr/local/bin/tool"}); r.Message != "matches the download" {
		t.Fatalf("take over: %+v", r)
	}

	env2, _, state2 := devEnv(t)
	r := applyDL(t, d, env2, state2, map[string]any{"url": url, "sha256": strings.Repeat("0", 64), "path": "/usr/local/bin/tool"})
	if r.Phase != v1alpha1.Failed || !strings.Contains(r.Message, "sha256 is "+sum(bin)) {
		t.Fatalf("bad sum: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(env2.Root, "usr/local/bin/tool")); !os.IsNotExist(err) {
		t.Fatal("installed despite a bad sum")
	}
	for _, refused := range []string{"/usr/bin/tool", "/System/x", "relative/x"} {
		if r := applyDL(t, d, env2, state2, map[string]any{"url": url, "sha256": sum(bin), "path": refused}); r.Phase != v1alpha1.Failed {
			t.Errorf("%s: %s", refused, r.Phase)
		}
	}
}

func TestDownloadApp(t *testing.T) {
	for name, archive := range map[string][]byte{"tar.gz": tarGz(t, bundle), "zip": zipOf(t, bundle)} {
		t.Run(name, func(t *testing.T) {
			env, _, state := devEnv(t)
			d, url, hits := serve(t, archive)
			app := filepath.Join(env.Root, "Applications/Tool.app")
			// An older copy installed by hand, to be replaced.
			_ = os.MkdirAll(filepath.Join(app, "Contents"), 0o755)
			_ = os.WriteFile(filepath.Join(app, "Contents/old"), nil, 0o644)

			spec := map[string]any{"url": url, "sha256": sum(archive), "path": "/Applications/Tool.app", "extract": "Tool.app"}
			if r := applyDL(t, d, env, state, spec); r.Phase != v1alpha1.Applied || r.Message != "installed just now" {
				t.Fatalf("first: %+v", r)
			}
			if b, _ := os.ReadFile(filepath.Join(app, "Contents/Frameworks/X.framework/X")); string(b) != "lib" {
				t.Fatalf("framework link: %q", b)
			}
			if fi, err := os.Stat(filepath.Join(app, "Contents/MacOS/Tool")); err != nil || fi.Mode().Perm() != 0o755 {
				t.Fatalf("executable: %v %v", fi, err)
			}
			for _, gone := range []string{"Contents/old", "Contents/._Info.plist", "../README"} {
				if _, err := os.Lstat(filepath.Join(app, gone)); err == nil {
					t.Errorf("%s is there", gone)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(env.Root, "Applications/.skiff-*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
			if r := applyDL(t, d, env, state, spec); r.Message != "installed" || *hits != 1 {
				t.Fatalf("second: %+v, %d downloads", r, *hits)
			}
		})
	}
}

func TestExtractRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		entries []entry
		why     string
	}{
		"dot-dot":        {[]entry{{name: "M/../../evil", body: "x"}}, "points outside it"},
		"absolute":       {[]entry{{name: "/etc/evil", body: "x"}}, "points outside it"},
		"link out":       {[]entry{{name: "M/l", link: "../../etc"}}, "leaves M"},
		"absolute link":  {[]entry{{name: "M/l", link: "/etc"}}, "is absolute"},
		"through a link": {[]entry{{name: "M/d", dir: true}, {name: "M/l", link: "d"}, {name: "M/l/f", body: "x"}}, "goes through the link M/l"},
		// A link shallower than itself turns `..` into somewhere else on
		// disk: lexically M/a/b/c/n -> M/a, physically far above M.
		"link chain": {[]entry{
			{name: "M/t", dir: true},
			{name: "M/a/b/c/s", link: "../../../t"},
			{name: "M/a/b/c/n", link: "s/../../../.."},
			{name: "M/a/b/c/n/evil", body: "x"},
		}, "goes through the link M/a/b/c/n"},
		// The same links with nothing written through them: each passes the
		// text check, but n leads out of M on disk.
		"link chain, links only": {[]entry{
			{name: "M/t", dir: true},
			{name: "M/a/b/c/s", link: "../../../t"},
			{name: "M/a/b/c/n", link: "s/../../../.."},
		}, "leads out of what's installed"},
		"hard link": {[]entry{{name: "M/f", body: "x"}, {name: "M/h", link: "M/f", hard: true}}, "doesn't unpack"},
		"missing":   {[]entry{{name: "Other/f", body: "x"}}, "isn't in the archive (it has Other)"},
		"duplicate": {[]entry{{name: "M/f", body: "x"}, {name: "M/f", body: "y"}}, "file exists"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := filepath.Join(dir, "a.tgz")
			_ = os.WriteFile(a, tarGz(t, c.entries), 0o644)
			root := filepath.Join(dir, "x")
			err := extract(a, "M", root)
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("got %v, want %q", err, c.why)
			}
			if _, serr := os.Stat(filepath.Join(dir, "evil")); serr == nil {
				t.Fatal("wrote outside")
			}
		})
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "plain")
	_ = os.WriteFile(a, []byte("not an archive"), 0o644)
	if err := extract(a, "M", filepath.Join(dir, "x")); err == nil || !strings.Contains(err.Error(), ".tar.gz or .zip") {
		t.Fatalf("plain file: %v", err)
	}
}
