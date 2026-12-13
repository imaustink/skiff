// Package run executes commands on the Mac, as root or as a given user.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrNeedsRoot is returned for anything that would need privileges skiff
// does not have (dev mode).
var ErrNeedsRoot = errors.New("needs root")

// User is who a command runs as.
type User struct {
	Name string
	UID  uint32
	GID  uint32
	Home string
}

// Lookup resolves a user name. "$(CONSOLE_USER)" is whoever owns the
// console (is logged in at the screen); it fails if nobody is.
func Lookup(name string) (*User, error) {
	if name == "$(CONSOLE_USER)" {
		n, err := ConsoleUser()
		if err != nil {
			return nil, err
		}
		name = n
	}
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, _ := strconv.ParseUint(u.Uid, 10, 32)
	gid, _ := strconv.ParseUint(u.Gid, 10, 32)
	return &User{Name: u.Username, UID: uint32(uid), GID: uint32(gid), Home: u.HomeDir}, nil
}

// LookupID resolves a uid.
func LookupID(uid uint32) (*User, error) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return nil, err
	}
	return Lookup(u.Username)
}

// ConsoleUser is the user logged in at the screen. It asks the window
// server's record (SCDynamicStore State:/Users/ConsoleUser, through scutil)
// and falls back to the owner of /dev/console only when that can't be read:
// macOS can hand /dev/console back to root while a user stays logged in,
// and then the owner says nobody is there when somebody is.
func ConsoleUser() (string, error) {
	cmd := exec.Command("/usr/sbin/scutil")
	cmd.Stdin = strings.NewReader("show State:/Users/ConsoleUser\n")
	if out, err := cmd.Output(); err == nil {
		if name, ok := parseConsoleUser(string(out)); ok {
			return consoleName(name)
		}
	}
	fi, err := os.Stat("/dev/console")
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("cannot read /dev/console owner")
	}
	u, err := user.LookupId(strconv.FormatUint(uint64(st.Uid), 10))
	if err != nil {
		return "", err
	}
	return consoleName(u.Username)
}

// parseConsoleUser reads the Name out of scutil's State:/Users/ConsoleUser
// dictionary. ok is false when the key is missing.
func parseConsoleUser(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(line), " : ")
		if found && k == "Name" {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

// consoleName turns the login window's own accounts into "nobody".
func consoleName(name string) (string, error) {
	switch name {
	case "", "root", "loginwindow", "_mbsetupuser":
		return "", errors.New("nobody is logged in at the console")
	}
	return name, nil
}

// Root reports whether skiff can act as anyone.
func Root() bool { return os.Geteuid() == 0 }

// Self is the user skiff runs as.
func Self() *User {
	u, err := user.Current()
	if err != nil {
		return &User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Home: "/var/root"}
	}
	r, _ := Lookup(u.Username)
	return r
}

// Cmd is one command to run.
type Cmd struct {
	Name    string
	Args    []string
	As      *User // nil: as skiff itself
	Env     []string
	Dir     string
	Stdin   string
	Timeout time.Duration
}

// Result is what a command did. Err is set for a non-zero exit, with the
// tail of its output in the message.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

func (c Cmd) Run(ctx context.Context) (Result, error) {
	if c.Timeout == 0 {
		c.Timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	env := []string{"PATH=/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "LANG=en_US.UTF-8"}
	if c.As != nil && c.As.UID != uint32(os.Geteuid()) {
		if !Root() {
			return Result{}, fmt.Errorf("running as %s: %w", c.As.Name, ErrNeedsRoot)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: c.As.UID, Gid: c.As.GID}}
	}
	if u := c.As; u != nil {
		env = append(env, "HOME="+u.Home, "USER="+u.Name, "LOGNAME="+u.Name)
	} else if s := Self(); s != nil {
		env = append(env, "HOME="+s.Home, "USER="+s.Name)
	}
	cmd.Env = append(env, c.Env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	r := Result{Stdout: out.String(), Stderr: errb.String()}
	if cmd.ProcessState != nil {
		r.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		msg := strings.TrimSpace(r.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(r.Stdout)
		}
		return r, fmt.Errorf("%s %s: %v: %s", c.Name, strings.Join(c.Args, " "), err, Tail(msg, 400))
	}
	return r, nil
}

// Tail is the last n bytes of s, on a rune boundary.
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for i := 0; i < len(s) && i < 4; i++ {
		if s[i]&0xC0 != 0x80 {
			return "…" + s[i:]
		}
	}
	return "…" + s
}

// Output runs a command and returns its trimmed stdout.
func Output(ctx context.Context, name string, args ...string) (string, error) {
	r, err := Cmd{Name: name, Args: args, Timeout: time.Minute}.Run(ctx)
	return strings.TrimSpace(r.Stdout), err
}
