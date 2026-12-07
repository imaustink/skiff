// Package launchd writes job plists and drives launchctl.
//
// Everything goes through launchctl rather than the private XPC API: it is
// what an admin would type, its failures are readable, and it needs no cgo.
package launchd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Restart says when launchd should start a job again.
type Restart int

const (
	RestartAlways    Restart = iota // KeepAlive true
	RestartOnFailure                // KeepAlive {SuccessfulExit: false}
	RestartNever                    // run once at load
)

// Job is the subset of launchd.plist(5) skiff uses.
type Job struct {
	Label            string
	ProgramArguments []string
	Restart          Restart
	StdoutPath       string
	StderrPath       string
	ExitTimeout      int // seconds between SIGTERM and SIGKILL on bootout
	ThrottleInterval int // minimum seconds between starts
}

// Plist renders the job. Environment, working directory and user are not
// here on purpose: they can carry Secret values, and a plist under
// /Library/LaunchDaemons is world-readable, as is `launchctl print`. The
// program skiff runs reads those from a root-only file instead.
func (j Job) Plist() []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	str := func(k, v string) {
		fmt.Fprintf(&b, "\t<key>%s</key>\n\t<string>%s</string>\n", k, esc(v))
	}
	num := func(k string, v int) {
		fmt.Fprintf(&b, "\t<key>%s</key>\n\t<integer>%d</integer>\n", k, v)
	}
	str("Label", j.Label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, a := range j.ProgramArguments {
		fmt.Fprintf(&b, "\t\t<string>%s</string>\n", esc(a))
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	switch j.Restart {
	case RestartAlways:
		b.WriteString("\t<key>KeepAlive</key>\n\t<true/>\n")
	case RestartOnFailure:
		b.WriteString("\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	}
	if j.StdoutPath != "" {
		str("StandardOutPath", j.StdoutPath)
	}
	if j.StderrPath != "" {
		str("StandardErrorPath", j.StderrPath)
	}
	if j.ExitTimeout > 0 {
		num("ExitTimeOut", j.ExitTimeout)
	}
	if j.ThrottleInterval > 0 {
		num("ThrottleInterval", j.ThrottleInterval)
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

// esc escapes text for a plist <string>. Only &, < and > become entities:
// launchd cuts a string at a character reference such as &#xA;, which
// xml.EscapeText writes for every line break, so a multi-line sh -c script
// ran only its first line.
var esc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// Domain is a launchd domain plus the directory its plists live in.
//
// Production: Target "system", Dir /Library/LaunchDaemons, so jobs survive a
// reboot even before skiff itself starts. Tests: Target "gui/<uid>" and a
// scratch Dir, which runs the same code without root.
type Domain struct {
	Target string
	Dir    string
}

func (d Domain) path(label string) string { return filepath.Join(d.Dir, label+".plist") }

// Install writes the plist and loads it. A job that is already loaded is
// booted out first, so Install always leaves the plist on disk in force.
func (d Domain) Install(ctx context.Context, j Job) error {
	return d.InstallPlist(ctx, j.Label, j.Plist(), -1, -1)
}

// InstallPlist is Install for a plist rendered elsewhere. uid and gid, if not
// -1, own the file (a user's LaunchAgent must belong to the user).
func (d Domain) InstallPlist(ctx context.Context, label string, plist []byte, uid, gid int) error {
	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return err
	}
	p := d.path(label)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, plist, 0o644); err != nil {
		return err
	}
	if uid >= 0 {
		if err := os.Chown(tmp, uid, gid); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	if st, err := d.Status(ctx, label); err == nil && st.Loaded {
		_ = d.bootout(ctx, label)
	}
	return d.bootstrap(ctx, label)
}

// bootstrap loads the plist for label. launchd refuses to load a job that is
// still going away ("Bootstrap failed: 5: Input/output error"), which is
// what a bootstrap right after a bootout often meets: wait for the old job
// to be gone, and retry while launchd says 5, for up to bootstrapWait.
func (d Domain) bootstrap(ctx context.Context, label string) error {
	deadline := time.Now().Add(bootstrapWait)
	for {
		if st, err := d.Status(ctx, label); err == nil && st.Loaded && time.Now().Before(deadline) {
			if !sleepCtx(ctx, bootstrapPoll) {
				return ctx.Err()
			}
			continue
		}
		err := d.run(ctx, "bootstrap", d.Target, d.path(label))
		if err == nil || !stillGoing(err) || !time.Now().Before(deadline) {
			return err
		}
		if !sleepCtx(ctx, bootstrapPoll) {
			return err
		}
	}
}

var (
	bootstrapWait = 15 * time.Second
	bootstrapPoll = 250 * time.Millisecond
)

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// stillGoing is launchd's answer to loading a job that is being booted out.
func stillGoing(err error) bool {
	var ce *cmdError
	if !errors.As(err, &ce) {
		return false
	}
	return strings.Contains(ce.out, "Bootstrap failed: 5:")
}

// Plist returns the plist on disk for label, if any.
func (d Domain) Plist(label string) ([]byte, error) { return os.ReadFile(d.path(label)) }

// Load loads a plist already on disk, if it is not loaded. Used to adopt
// jobs after a restart without restarting them.
func (d Domain) Load(ctx context.Context, label string) error {
	if st, err := d.Status(ctx, label); err == nil && st.Loaded {
		return nil
	}
	return d.bootstrap(ctx, label)
}

// Remove stops the job (SIGTERM, then SIGKILL after ExitTimeOut) and deletes
// its plist. Removing a job that does not exist is not an error.
func (d Domain) Remove(ctx context.Context, label string) error {
	err := d.bootout(ctx, label)
	if rmErr := os.Remove(d.path(label)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
		err = rmErr
	}
	return err
}

// Unload stops the job but leaves the plist, so it is not run again until
// something loads it. Used for jobs that have finished for good.
func (d Domain) Unload(ctx context.Context, label string) error {
	if err := d.bootout(ctx, label); err != nil {
		return err
	}
	if err := os.Remove(d.path(label)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (d Domain) bootout(ctx context.Context, label string) error {
	err := d.run(ctx, "bootout", d.Target+"/"+label)
	if err != nil && notFound(err) {
		return nil
	}
	return err
}

// Labels lists the labels with the prefix that have a plist in Dir.
func (d Domain) Labels(prefix string) ([]string, error) {
	ents, err := os.ReadDir(d.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, ".plist") {
			out = append(out, strings.TrimSuffix(n, ".plist"))
		}
	}
	sort.Strings(out)
	return out, nil
}

// Status is what `launchctl print` says about a job.
type Status struct {
	Loaded     bool
	Running    bool
	PID        int
	Runs       int
	LastExit   *int   // nil until the job has exited once
	LastSignal string // set instead of LastExit when it was killed
}

func (d Domain) Status(ctx context.Context, label string) (Status, error) {
	out, err := d.output(ctx, "print", d.Target+"/"+label)
	if err != nil {
		if notFound(err) {
			return Status{}, nil
		}
		return Status{}, err
	}
	return ParsePrint(out), nil
}

// ParsePrint reads the top-level fields of `launchctl print <service>`.
// Nested blocks (arguments, environment, coalitions) are skipped: some of
// them repeat field names such as "state".
func ParsePrint(out string) Status {
	st := Status{Loaded: true}
	depth := 0
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasSuffix(t, "{") {
			depth++
			continue
		}
		if t == "}" {
			depth--
			continue
		}
		if depth != 1 {
			continue
		}
		k, v, ok := strings.Cut(t, " = ")
		if !ok {
			continue
		}
		switch k {
		case "state":
			st.Running = v == "running"
		case "pid":
			st.PID, _ = strconv.Atoi(v)
		case "runs":
			st.Runs, _ = strconv.Atoi(v)
		case "last exit code":
			if n, err := strconv.Atoi(v); err == nil {
				st.LastExit = &n
			}
		case "last terminating signal":
			st.LastSignal = v
		}
	}
	if !st.Running {
		st.PID = 0
	}
	return st
}

type cmdError struct {
	args []string
	out  string
	err  error
}

func (e *cmdError) Error() string {
	return fmt.Sprintf("launchctl %s: %v: %s", strings.Join(e.args, " "), e.err, strings.TrimSpace(e.out))
}

func notFound(err error) bool {
	var ce *cmdError
	if !errors.As(err, &ce) {
		return false
	}
	o := strings.ToLower(ce.out)
	// print: 'Could not find service'; bootout: 'No such process' (exit 3)
	// or 'Boot-out failed: 3: No such process'.
	return strings.Contains(o, "could not find service") || strings.Contains(o, "no such process")
}

func (d Domain) run(ctx context.Context, args ...string) error {
	_, err := d.output(ctx, args...)
	return err
}

func (d Domain) output(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // bootout waits for ExitTimeOut
	defer cancel()
	out, err := exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
	if err != nil {
		return string(out), &cmdError{args: args, out: string(out), err: err}
	}
	return string(out), nil
}
