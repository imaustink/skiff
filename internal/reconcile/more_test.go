package reconcile

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/run"
)

func TestParseDSAttr(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"RealName: Alice Smith\n", "Alice Smith"},
		{"RealName:\n Alice Smith\n", "Alice Smith"},
		{"GroupMembership: root alice bob\n", "root alice bob"},
		{"No such key: RealName\n", ""},
	} {
		attr, _, _ := strings.Cut(c.in, ":")
		if attr == "No such key" {
			attr = "RealName"
		}
		if got := parseDSAttr(c.in, attr); got != c.want {
			t.Errorf("parseDSAttr(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMemberPlan(t *testing.T) {
	add, rm := memberPlan([]string{"root", "alice"}, []string{"alice", "bob"}, false)
	if !slices.Equal(add, []string{"bob"}) || rm != nil {
		t.Fatalf("not exclusive: add %v remove %v", add, rm)
	}
	add, rm = memberPlan([]string{"root", "alice"}, []string{"alice", "bob"}, true)
	if !slices.Equal(add, []string{"bob"}) || !slices.Equal(rm, []string{"root"}) {
		t.Fatalf("exclusive: add %v remove %v", add, rm)
	}
}

func TestSudoersDev(t *testing.T) {
	env, _, _ := devEnv(t)
	o := obj(t, "MacSudoers", "pmset", map[string]any{"rules": []string{"%admin ALL=(ALL) NOPASSWD: /usr/bin/pmset"}, "removeOnDelete": true})
	res := mustApply(t, sudoers{}, env, o)
	p := filepath.Join(env.Root, "etc/sudoers.d/skiff-pmset")
	if got := read(t, p); got != "# Managed by skiff (MacSudoers/pmset). Changes here are reverted.\n%admin ALL=(ALL) NOPASSWD: /usr/bin/pmset\n" {
		t.Fatalf("content:\n%s", got)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o440 {
		t.Fatalf("mode %v", st.Mode())
	}
	if again := mustApply(t, sudoers{}, env, o); again.Message != "matches" {
		t.Fatalf("second apply: %s", again.Message)
	}
	// visudo refuses a bad rule, and nothing is written.
	bad := obj(t, "MacSudoers", "broken", map[string]any{"rules": []string{"alice ALL=(ALL NOPASSWD /bin/sh"}})
	if r := (sudoers{}).Apply(env, bad); r.Phase != v1alpha1.Failed || !strings.Contains(r.Message, "visudo") {
		t.Fatalf("bad rule: %s %s", r.Phase, r.Message)
	}
	if _, err := os.Stat(filepath.Join(env.Root, "etc/sudoers.d/skiff-broken")); !os.IsNotExist(err) {
		t.Fatal("a rejected file was written")
	}
	if r := (sudoers{}).Apply(env, obj(t, "MacSudoers", "nl", map[string]any{"rules": []string{"a\nb"}})); r.Phase != v1alpha1.Failed {
		t.Fatalf("line break accepted: %s", r.Message)
	}
	if err := (sudoers{}).Undo(env, res.Undo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("undo left the file")
	}
}

func TestNVRAMParse(t *testing.T) {
	if got := parseNVRAM("StartupMute\t%01\n", "StartupMute"); got != "%01" {
		t.Fatalf("got %q", got)
	}
	if got := parseNVRAM("other\tx\n", "StartupMute"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestDestinationInfo(t *testing.T) {
	o := `====================================================
Name          : TimeMachine
Kind          : Network
URL           : smb://tm@bastion.local/TimeMachine
ID            : 1A2B
====================================================
Name          : Backup
Kind          : Local
Mount Point   : /Volumes/Backup
ID            : 3C4D
`
	ds := parseDestinationInfo(o)
	if len(ds) != 2 || ds[0].ID != "1A2B" || ds[1].Mount != "/Volumes/Backup" {
		t.Fatalf("parsed %+v", ds)
	}
	if !destMatches(v1alpha1.TimeMachineDestination{URL: "smb://other@Bastion.local/TimeMachine/"}, ds[0]) {
		t.Fatal("same share, other user and case, didn't match")
	}
	if destMatches(v1alpha1.TimeMachineDestination{URL: "smb://tm@bastion.local/Other"}, ds[0]) {
		t.Fatal("another share matched")
	}
	if !destMatches(v1alpha1.TimeMachineDestination{Volume: "/Volumes/Backup"}, ds[1]) {
		t.Fatal("volume didn't match")
	}
}

func TestLpadminArgs(t *testing.T) {
	got := strings.Join(lpadminArgs(v1alpha1.MacPrinterSpec{Name: "office", URI: "ipp://printer.local/ipp/print",
		Description: "Office", Options: map[string]string{"sides": "two-sided-long-edge", "media": "na_letter_8.5x11in"}}), " ")
	want := "-p office -E -v ipp://printer.local/ipp/print -m everywhere -D Office -o media=na_letter_8.5x11in -o sides=two-sided-long-edge -o printer-is-shared=false"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestLoginItemDev(t *testing.T) {
	env, self, _ := devEnv(t)
	if err := os.MkdirAll(filepath.Join(env.Root, "Applications/Slack.app"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := obj(t, "MacLoginItem", "slack", map[string]any{"user": self.Name, "application": "Slack", "hidden": true})
	res := mustApply(t, loginItem{}, env, o)
	p := filepath.Join(env.Root, self.Home, "Library/LaunchAgents/com.kurpuis.skiff.login.slack.plist")
	plist := read(t, p)
	for _, w := range []string{"<string>/usr/bin/open</string>", "<string>-g</string>", "<string>/Applications/Slack.app</string>", "<key>RunAtLoad</key>"} {
		if !strings.Contains(plist, w) {
			t.Fatalf("plist lacks %s:\n%s", w, plist)
		}
	}
	if !strings.Contains(res.Message, "not loaded") {
		t.Fatalf("message %q", res.Message)
	}
	if again := mustApply(t, loginItem{}, env, o); !strings.Contains(again.Message, "at login") {
		t.Fatalf("second apply: %s", again.Message)
	}
	missing := obj(t, "MacLoginItem", "x", map[string]any{"user": self.Name, "application": "NotThere"})
	if r := (loginItem{}).Apply(env, missing); r.Phase != v1alpha1.Failed {
		t.Fatalf("missing app: %s", r.Phase)
	}
}

// MacGroup and MacUser in dev mode only read the directory: here, the
// running user, who exists and is in staff.
func TestAccountsDev(t *testing.T) {
	env, self, _ := devEnv(t)
	if r := (macGroup{}).Apply(env, obj(t, "MacGroup", "staff", map[string]any{"name": "staff", "members": []string{self.Name}})); r.Phase != v1alpha1.Applied && r.Phase != v1alpha1.RequiresRoot {
		t.Fatalf("staff: %s %s", r.Phase, r.Message)
	}
	r := (macGroup{}).Apply(env, obj(t, "MacGroup", "new", map[string]any{"name": "skiff-test-nonexistent"}))
	if r.Phase != v1alpha1.RequiresRoot || !strings.Contains(r.Message, "create group") {
		t.Fatalf("new group: %s %s", r.Phase, r.Message)
	}
	r = (macGroup{}).Apply(env, obj(t, "MacGroup", "staff", map[string]any{"name": "staff", "ensure": "absent"}))
	if r.Phase != v1alpha1.Failed || !strings.Contains(r.Message, "wasn't created by skiff") {
		t.Fatalf("deleting someone else's group: %s %s", r.Phase, r.Message)
	}
	r = (macUser{}).Apply(env, obj(t, "MacUser", "me", map[string]any{"name": self.Name, "shell": "/bin/zsh-not-mine"}))
	if r.Phase != v1alpha1.RequiresRoot || !strings.Contains(r.Message, "UserShell") {
		t.Fatalf("change my shell: %s %s", r.Phase, r.Message)
	}
	r = (macUser{}).Apply(env, obj(t, "MacUser", "ghost", map[string]any{"name": "skiff-test-nobody"}))
	if r.Phase != v1alpha1.RequiresRoot || !strings.Contains(r.Message, "create user") {
		t.Fatalf("new user: %s %s", r.Phase, r.Message)
	}
	if err := deleteUser(env, "root"); err == nil || !strings.Contains(err.Error(), "system account") {
		t.Fatalf("deleting root: %v", err)
	}
	if c, err := run.ConsoleUser(); err == nil && c == self.Name {
		if err := deleteUser(env, self.Name); err == nil {
			t.Fatal("deleted the console user")
		}
	}
}
