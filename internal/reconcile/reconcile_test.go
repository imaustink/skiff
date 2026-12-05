package reconcile

import "testing"

func TestInstalled(t *testing.T) {
	list := []string{"tree", "derailed/k9s/k9s", "gh"}
	for name, want := range map[string]bool{
		"tree": true, "homebrew/core/tree": true, "derailed/k9s/k9s": true,
		"k9s": false, "other/tap/tree": false, "wget": false,
	} {
		if got := installed(list, name); got != want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestRefusedPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/": true, "/System/Library/x": true, "/usr/bin/sudo": true, "/usr/local/bin/x": false,
		"/etc/hosts": false, "/Library/LaunchDaemons/com.kurpuis.skiff.plist": true,
		"/Users/a/.zshrc": false, "/private/var/db/x": true,
	} {
		if got := refusedPath(p); got != want {
			t.Errorf("%s: got %v", p, got)
		}
	}
}

func TestPmsetCustom(t *testing.T) {
	out := "Battery Power:\n Sleep On Power Button 1\n displaysleep         60\n powermode            0\nAC Power:\n sleep                0\n womp                 1\n"
	m := pmsetCustom(out)
	if m["Battery Power"]["displaysleep"] != "60" || m["AC Power"]["womp"] != "1" || m["Battery Power"]["Sleep On Power Button"] != "1" {
		t.Fatalf("%v", m)
	}
}

func TestSkiffOwn(t *testing.T) {
	for label, want := range map[string]bool{
		"com.kurpuis.skiff":      true,
		"com.kurpuis.skiff.e2e":  true,
		"com.kurpuis.skiff-test": false,
		"com.kurpuis.skiffy":     false,
		"com.kurpuis.backup":     false,
	} {
		if got := skiffOwn(label); got != want {
			t.Errorf("skiffOwn(%q) = %v, want %v", label, got, want)
		}
	}
	for p, want := range map[string]bool{
		"/Library/LaunchDaemons/com.kurpuis.skiff.plist":      true,
		"/Library/LaunchDaemons/com.kurpuis.skiff-test.plist": false,
		"/etc/com.kurpuis.skiff.e2e":                          true,
	} {
		if got := refusedPath(p); got != want {
			t.Errorf("refusedPath(%q) = %v, want %v", p, got, want)
		}
	}
}
