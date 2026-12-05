package launchd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const sample = `gui/501/com.kurpuis.skiff.probe = {
	active count = 0
	path = /tmp/t.plist
	type = LaunchAgent
	state = not running

	program = /bin/sh
	arguments = {
		/bin/sh
		state = running
	}

	domain = gui/501 [100024]
	runs = 2
	last exit code = 3

	resource coalition = {
		ID = 138691
		state = active
	}
}
`

func TestParsePrint(t *testing.T) {
	st := ParsePrint(sample)
	if !st.Loaded || st.Running || st.Runs != 2 || st.LastExit == nil || *st.LastExit != 3 {
		t.Fatalf("got %+v", st)
	}
	run := ParsePrint(strings.Replace(strings.Replace(sample, "state = not running", "state = running\n\tpid = 4242", 1), "\tlast exit code = 3\n", "\tlast exit code = (never exited)\n", 1))
	if !run.Running || run.PID != 4242 || run.LastExit != nil {
		t.Fatalf("got %+v", run)
	}
}

func TestPlistEscapesAndOmitsEnv(t *testing.T) {
	p := string(Job{Label: "l", ProgramArguments: []string{"/bin/echo", "<&>"}, Restart: RestartOnFailure}.Plist())
	if !strings.Contains(p, "&lt;&amp;&gt;") || !strings.Contains(p, "<key>SuccessfulExit</key>") {
		t.Fatal(p)
	}
	if strings.Contains(p, "EnvironmentVariables") {
		t.Fatal("env must never be in a plist")
	}
}

// Against the real launchd, in the user's gui domain. Skipped off macOS and
// under -short.
func TestRealLaunchd(t *testing.T) {
	if runtime.GOOS != "darwin" || testing.Short() {
		t.Skip("needs launchd")
	}
	ctx := context.Background()
	dir := t.TempDir()
	d := Domain{Target: fmt.Sprintf("gui/%d", os.Getuid()), Dir: dir}
	label := fmt.Sprintf("com.kurpuis.skiff.test.%d", time.Now().UnixNano())
	log := filepath.Join(dir, "out.log")
	t.Cleanup(func() { _ = d.Remove(ctx, label) })

	if err := d.Install(ctx, Job{Label: label, ProgramArguments: []string{"/bin/sh", "-c", "echo hello; exit 7"}, Restart: RestartNever, StdoutPath: log}); err != nil {
		t.Fatal(err)
	}
	var st Status
	for i := 0; i < 50; i++ {
		st, _ = d.Status(ctx, label)
		if st.LastExit != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if st.LastExit == nil || *st.LastExit != 7 || st.Runs != 1 {
		t.Fatalf("status %+v", st)
	}
	if b, _ := os.ReadFile(log); string(b) != "hello\n" {
		t.Fatalf("log %q", b)
	}
	if labels, _ := d.Labels("com.kurpuis.skiff.test."); len(labels) != 1 {
		t.Fatalf("labels %v", labels)
	}
	if err := d.Remove(ctx, label); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Status(ctx, label); st.Loaded {
		t.Fatal("still loaded")
	}
	if err := d.Remove(ctx, label); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}
