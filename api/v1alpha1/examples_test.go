package v1alpha1_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/imaustink/skiff/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

// TestExamples decodes every example strictly, so a misspelt field fails here
// rather than being pruned silently by the API server.
func TestExamples(t *testing.T) {
	types := map[string]func() any{
		"HomebrewTap":          func() any { return &v1.HomebrewTap{} },
		"HomebrewFormula":      func() any { return &v1.HomebrewFormula{} },
		"HomebrewCask":         func() any { return &v1.HomebrewCask{} },
		"MacAppStoreApp":       func() any { return &v1.MacAppStoreApp{} },
		"MacDefaults":          func() any { return &v1.MacDefaults{} },
		"MacFile":              func() any { return &v1.MacFile{} },
		"MacLaunchService":     func() any { return &v1.MacLaunchService{} },
		"MacScript":            func() any { return &v1.MacScript{} },
		"MacHostname":          func() any { return &v1.MacHostname{} },
		"MacTimeZone":          func() any { return &v1.MacTimeZone{} },
		"MacFirewall":          func() any { return &v1.MacFirewall{} },
		"MacRemoteAccess":      func() any { return &v1.MacRemoteAccess{} },
		"MacPowerSettings":     func() any { return &v1.MacPowerSettings{} },
		"MacSoftwareUpdate":    func() any { return &v1.MacSoftwareUpdate{} },
		"MacSSHServer":         func() any { return &v1.MacSSHServer{} },
		"MacSSHHostKey":        func() any { return &v1.MacSSHHostKey{} },
		"MacSSHAuthorizedKeys": func() any { return &v1.MacSSHAuthorizedKeys{} },
		"MacSSHKey":            func() any { return &v1.MacSSHKey{} },
		"MacSSHConfig":         func() any { return &v1.MacSSHConfig{} },
		"MacSSHKnownHosts":     func() any { return &v1.MacSSHKnownHosts{} },
		"MacWireGuard":         func() any { return &v1.MacWireGuard{} },
		"MacUser":              func() any { return &v1.MacUser{} },
		"MacGroup":             func() any { return &v1.MacGroup{} },
		"MacSudoers":           func() any { return &v1.MacSudoers{} },
		"MacRosetta":           func() any { return &v1.MacRosetta{} },
		"MacNVRAM":             func() any { return &v1.MacNVRAM{} },
		"MacTimeMachine":       func() any { return &v1.MacTimeMachine{} },
		"MacLoginItem":         func() any { return &v1.MacLoginItem{} },
		"MacUserPackage":       func() any { return &v1.MacUserPackage{} },
		"MacDownload":          func() any { return &v1.MacDownload{} },
		"MacPrinter":           func() any { return &v1.MacPrinter{} },
	}
	files, _ := filepath.Glob("../../examples/*.yaml")
	if len(files) == 0 {
		t.Fatal("no examples found")
	}
	seen := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, doc := range strings.Split(string(b), "\n---\n") {
			var meta struct{ Kind string }
			if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
				t.Fatalf("%s #%d: %v", f, i, err)
			}
			mk, ok := types[meta.Kind]
			if !ok {
				t.Errorf("%s #%d: unknown kind %q", f, i, meta.Kind)
				continue
			}
			seen[meta.Kind] = true
			if err := yaml.UnmarshalStrict([]byte(doc), mk()); err != nil {
				t.Errorf("%s #%d (%s): %v", f, i, meta.Kind, err)
			}
		}
	}
	for _, k := range v1.Kinds {
		if !seen[k.Kind] {
			t.Errorf("no example for %s", k.Kind)
		}
	}
}
