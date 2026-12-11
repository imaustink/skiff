package reconcile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
)

func TestNVMPick(t *testing.T) {
	installed := []string{"v12.2.0", "v22.13.1", "v22.14.0", "v22.21.1", "v24.15.0", "v24.21.0"}
	for alias, want := range map[string]string{
		"22.14.0": "v22.14.0", "v22.14.0": "v22.14.0", "22": "v22.21.1", "22.13": "v22.13.1",
		"node": "v24.21.0", "2": "", "18": "", "lts/*": "",
	} {
		if got := nvmPick(alias, installed); got != want {
			t.Errorf("%s: %q, want %q", alias, got, want)
		}
	}
	if !versionLess("v9.1.0", "v10.0.0") {
		t.Error("versions compared as strings")
	}
}

func TestNVMDefault(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"v20.1.0", "v22.14.0", "v22.3.0"} {
		if err := os.MkdirAll(filepath.Join(home, ".nvm/versions/node", v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, ".nvm/alias/lts"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(p, s string) {
		if err := os.WriteFile(filepath.Join(home, ".nvm/alias", p), []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := nvmDefault(home); got != "" {
		t.Errorf("no default alias: %q", got)
	}
	write("default", "lts/*") // default -> lts/* -> lts/jod -> 22
	write("lts/*", "lts/jod")
	write("lts/jod", "v22")
	if got := nvmDefault(home); got != "v22.14.0" {
		t.Errorf("through aliases: %q", got)
	}
	if got := managerCandidates(v1alpha1.ManagerNPM, home)[0]; got != filepath.Join(home, ".nvm/versions/node/v22.14.0/bin/npm") {
		t.Errorf("npm candidate: %s", got)
	}
}

func TestUserInstallArgs(t *testing.T) {
	spec := func(m v1alpha1.PackageManager, name, version, source string) v1alpha1.MacUserPackageSpec {
		return v1alpha1.MacUserPackageSpec{Manager: m, Name: name, Version: version, Source: source}
	}
	for _, c := range []struct {
		s    v1alpha1.MacUserPackageSpec
		want []string
	}{
		{spec("npm", "@devcontainers/cli", "", ""), []string{"install", "--global", "@devcontainers/cli"}},
		{spec("npm", "pnpm", "10.33.0", ""), []string{"install", "--global", "pnpm@10.33.0"}},
		{spec("npm", "x", "", "github:me/x"), []string{"install", "--global", "github:me/x"}},
		{spec("pipx", "ufbt", "0.2.6", ""), []string{"install", "ufbt==0.2.6"}},
		{spec("cargo", "cross", "", "https://github.com/cross-rs/cross"), []string{"install", "cross", "--git", "https://github.com/cross-rs/cross"}},
		{spec("cargo", "ripgrep", "14.1.0", ""), []string{"install", "ripgrep", "--version", "14.1.0"}},
		{spec("go", "golang.org/x/tools/cmd/goimports", "", ""), []string{"install", "golang.org/x/tools/cmd/goimports@latest"}},
		{spec("go", "golang.org/x/tools/cmd/goimports", "v0.30.0", ""), []string{"install", "golang.org/x/tools/cmd/goimports@v0.30.0"}},
		{spec("vscode", "golang.go", "0.58.0", ""), []string{"--install-extension", "golang.go@0.58.0"}},
		{spec("vscode", "me.ext", "", "/tmp/ext.vsix"), []string{"--install-extension", "/tmp/ext.vsix"}},
	} {
		if got := userInstallArgs(c.s); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.s, got, c.want)
		}
	}
}

func TestUserPackageLists(t *testing.T) {
	// npm ls --global --depth=0 --json, npm 10.
	npm, err := parseNPMList(`{"name":"lib","dependencies":{"@anthropic-ai/claude-code":{"version":"2.1.126"},"pnpm":{"version":"10.33.0"}}}`)
	if err != nil || !npm["@anthropic-ai/claude-code"] || !npm["pnpm"] || len(npm) != 2 {
		t.Errorf("npm: %v %v", npm, err)
	}
	// pipx list --json (trimmed).
	pipx, err := parsePipxList(`{"pipx_spec_version":"0.1","venvs":{"ufbt":{},"Some_Tool":{}}}`)
	if err != nil || !pipx["ufbt"] || !pipx[pkgKey("pipx", "some.tool")] {
		t.Errorf("pipx: %v %v", pipx, err)
	}
	cargo := parseCargoList("cross v0.2.5 (https://github.com/cross-rs/cross#846d469b):\n    cross\n    cross-util\nripgrep v14.1.0:\n    rg\n")
	if !reflect.DeepEqual(cargo, map[string]bool{"cross": true, "ripgrep": true}) {
		t.Errorf("cargo: %v", cargo)
	}
	code := parseLines("Golang.Go\nms-python.python\n\n", "vscode")
	if !code[pkgKey("vscode", "golang.go")] || !code["ms-python.python"] {
		t.Errorf("vscode: %v", code)
	}
}

func TestGoNames(t *testing.T) {
	for pkg, want := range map[string]string{
		"golang.org/x/tools/cmd/goimports":   "goimports",
		"github.com/a/tool/v2":               "tool",
		"github.com/a/tool/v2/cmd/x":         "x",
		"honnef.co/go/tools/cmd/staticcheck": "staticcheck",
	} {
		if got := goBinName(pkg); got != want {
			t.Errorf("%s: %s", pkg, got)
		}
	}
	// go version -m, Go 1.26.
	out := "/Users/a/go/bin/goimports: go1.26.3\n\tpath\tgolang.org/x/tools/cmd/goimports\n\tmod\tgolang.org/x/tools\tv0.30.0\th1:x=\n"
	if got := goModPath(out); got != "golang.org/x/tools/cmd/goimports" {
		t.Errorf("mod path: %q", got)
	}
}

// fakeNPM is an npm that keeps its global packages, one per line, in a
// file next to it, and logs its arguments.
func fakeNPM(t *testing.T) (bin, db, log string) {
	dir := t.TempDir()
	bin, db, log = filepath.Join(dir, "npm"), filepath.Join(dir, "db"), filepath.Join(dir, "log")
	script := `#!/bin/sh
db="` + db + `"
echo "$*" >> "` + log + `"
touch "$db"
case "$1" in
ls) printf '{"dependencies":{'; sep=""; while read -r p; do printf '%s"%s":{}' "$sep" "$p"; sep=","; done < "$db"; printf '}}'
    exit 1 ;;  # npm ls exits 1 when the tree has problems, and still lists it
install) echo "${3%@*}" >> "$db" ;;
uninstall) grep -vx "$3" "$db" > "$db.new"; mv "$db.new" "$db" ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return
}

func TestUserPackageFakeNPM(t *testing.T) {
	env, self, _ := devEnv(t)
	bin, db, log := fakeNPM(t)
	r := &userPackage{}
	spec := map[string]any{"user": self.Name, "manager": "npm", "name": "pnpm", "command": bin, "removeOnDelete": true}

	res := mustApply(t, r, env, obj(t, "MacUserPackage", "pnpm", spec))
	if !strings.Contains(res.Message, "installed just now") || !res.RemoveOnDelete {
		t.Fatalf("first apply: %+v", res)
	}
	if again := mustApply(t, r, env, obj(t, "MacUserPackage", "pnpm", spec)); again.Message != "installed with "+bin {
		t.Fatalf("second apply: %q", again.Message)
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "install --global pnpm") != 1 {
		t.Fatalf("installed more than once:\n%s", b)
	}

	if err := r.Undo(env, res.Undo); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(db); strings.TrimSpace(string(b)) != "" {
		t.Fatalf("still installed after undo: %q", b)
	}

	var u userPkgUndo
	if err := json.Unmarshal(res.Undo, &u); err != nil || u.Command != bin || u.Name != "pnpm" {
		t.Fatalf("undo record: %s", res.Undo)
	}

	absent := map[string]any{"user": self.Name, "manager": "npm", "name": "pnpm", "command": bin, "ensure": "absent"}
	if r := mustApply(t, r, env, obj(t, "MacUserPackage", "pnpm", absent)); r.Message != "not installed" {
		t.Fatalf("absent: %q", r.Message)
	}
}

func TestUserPackageRefuses(t *testing.T) {
	env, self, _ := devEnv(t)
	r := &userPackage{}
	missing := obj(t, "MacUserPackage", "x", map[string]any{"user": self.Name, "manager": "npm", "name": "x", "command": "/nonexistent/npm"})
	if res := r.Apply(env, missing); res.Phase != v1alpha1.Failed {
		t.Errorf("missing command: %s", res.Phase)
	}
	goSource := obj(t, "MacUserPackage", "x", map[string]any{"user": self.Name, "manager": "go", "name": "a/b", "source": "https://x"})
	if res := r.Apply(env, goSource); res.Phase != v1alpha1.Failed || !strings.Contains(res.Message, "source") {
		t.Errorf("go with source: %+v", res)
	}
}
