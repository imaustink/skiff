package run

import "testing"

func TestParseConsoleUser(t *testing.T) {
	for _, c := range []struct {
		out, name string
		ok        bool
	}{
		{"<dictionary> {\n  GID : 20\n  Name : alice\n  SessionInfo : <array> {\n    0 : <dictionary> {\n      kCGSSessionUserNameKey : alice\n    }\n  }\n  UID : 501\n}\n", "alice", true},
		{"<dictionary> {\n  Name : loginwindow\n}\n", "loginwindow", true},
		{"  No such key\n", "", false},
		{"", "", false},
	} {
		name, ok := parseConsoleUser(c.out)
		if name != c.name || ok != c.ok {
			t.Errorf("parseConsoleUser(%q) = %q, %v; want %q, %v", c.out, name, ok, c.name, c.ok)
		}
	}
}

func TestConsoleName(t *testing.T) {
	for _, n := range []string{"", "root", "loginwindow", "_mbsetupuser"} {
		if _, err := consoleName(n); err == nil {
			t.Errorf("consoleName(%q) accepted a login-window account", n)
		}
	}
	if n, err := consoleName("alice"); err != nil || n != "alice" {
		t.Errorf("consoleName(alice) = %q, %v", n, err)
	}
}
