package reconcile

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
)

func TestParseTrusted(t *testing.T) {
	// brew trust --json=v1, Homebrew 7.0.
	out := `{"taps":["docker/tap","Ariga/Tap"],"formulae":["imaustink/ferry/ferry"],"casks":["docker/tap/sbx"],"commands":[]}`
	taps, err := parseTrusted(out)
	if err != nil {
		t.Fatal(err)
	}
	if !taps["docker/tap"] || !taps["ariga/tap"] || taps["imaustink/ferry"] {
		t.Errorf("taps: %v", taps)
	}
	if _, err := parseTrusted("Error: nope"); err == nil {
		t.Error("garbage parsed")
	}
	if !noTrustCommand(errors.New("exit 1: Error: Unknown command: brew trust")) {
		t.Error("an old Homebrew's error not recognized")
	}
}

func TestInstallArgs(t *testing.T) {
	if got := installArgs("cask", "slack", true); !reflect.DeepEqual(got, []string{"install", "--cask", "--adopt", "slack"}) {
		t.Errorf("adopt: %v", got)
	}
	if got := installArgs("formula", "gh", false); !reflect.DeepEqual(got, []string{"install", "--formula", "gh"}) {
		t.Errorf("plain: %v", got)
	}
}

func TestInstallHint(t *testing.T) {
	occupied := errors.New("exit 1: Error: It seems there is already an App at '/Applications/Slack.app'.")
	different := errors.New("exit 1: Error: It seems the existing App is different from the one being installed.")
	other := errors.New("exit 1: Error: Download failed")
	for _, c := range []struct {
		err   error
		adopt bool
		want  string
	}{
		{occupied, false, "set adopt: true"},
		{different, true, "brew install --cask --force slack"},
		{occupied, true, ""}, // can't happen with --adopt; leave it alone
		{other, false, ""},
	} {
		got := installHint(c.err, "slack", c.adopt).Error()
		if c.want == "" {
			if got != c.err.Error() {
				t.Errorf("%q adopt=%v: added %q", c.err, c.adopt, got)
			}
		} else if !strings.Contains(got, c.want) {
			t.Errorf("%q adopt=%v: %q lacks %q", c.err, c.adopt, got, c.want)
		}
	}
}

func TestServiceAction(t *testing.T) {
	// brew services info --json ollama, Homebrew 7.0 (trimmed).
	running, err := parseServiceInfo(`[{"name":"ollama","running":true,"loaded":true,"status":"started","exit_code":null}]`)
	if err != nil {
		t.Fatal(err)
	}
	none, _ := parseServiceInfo(`[{"name":"nginx","running":false,"loaded":false,"status":"none","exit_code":null}]`)
	crashed, _ := parseServiceInfo(`[{"name":"x","running":false,"loaded":true,"status":"error","exit_code":78}]`)
	for _, c := range []struct {
		want v1alpha1.ServiceState
		info serviceInfo
		act  string
	}{
		{v1alpha1.ServiceStarted, running, ""},
		{v1alpha1.ServiceStarted, none, "start"},
		{v1alpha1.ServiceStarted, crashed, "restart"},
		{v1alpha1.ServiceStopped, running, "stop"},
		{v1alpha1.ServiceStopped, crashed, "stop"},
		{v1alpha1.ServiceStopped, none, ""},
	} {
		if got := serviceAction(c.want, c.info); got != c.act {
			t.Errorf("%s with %+v: %q, want %q", c.want, c.info, got, c.act)
		}
	}
	if _, err := parseServiceInfo(`[]`); err == nil {
		t.Error("empty list parsed")
	}
}
