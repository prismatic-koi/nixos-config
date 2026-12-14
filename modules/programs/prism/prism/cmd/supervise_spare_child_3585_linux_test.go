//go:build linux

package cmd

// Tests of SuperviseOpts.SpareChild (#3585). The helper tree has the shape
// of the bwrap path of agent-run:
//
//	helper (SuperviseChild, as agent-run)
//	└── outer (own process group, ends on SIGHUP, as bwrap)
//	    └── inner (same group, Pdeathsig SIGKILL, as pi under --die-with-parent)
//
// inner ends on a stop signal after a short shutdown, and then writes
// "done" to a marker file. If outer gets the signal, outer ends at once,
// and the kernel kills inner before its shutdown ends.

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	spareChildEnv  = "PRISM_TEST_SPARE_CHILD"
	spareGraceEnv  = "PRISM_TEST_SPARE_GRACE"
	spareMarkerEnv = "PRISM_TEST_SPARE_MARKER"
	// spareInnerEnv "hang" makes inner keep running after the stop
	// signal, as an agent whose shutdown does not end.
	spareInnerEnv = "PRISM_TEST_SPARE_INNER"
)

// runSpareChildHelper is the helper body. It exits 0 when outer exited
// cleanly, and 11 when a signal or an error ended outer.
func runSpareChildHelper() int {
	grace, _ := time.ParseDuration(os.Getenv(spareGraceEnv))
	self, err := os.Executable()
	if err != nil {
		return 10
	}
	runtime.LockOSThread()
	outer := exec.Command(self)
	outer.Env = append(os.Environ(), "PRISM_TEST_SUPERVISE_MODE=spare-outer")
	outer.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	out, err := outer.StdoutPipe()
	if err != nil {
		return 10
	}
	if err := outer.Start(); err != nil {
		return 10
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		fmt.Fprintf(os.Stderr, "helper: inner readiness: %q %v\n", line, err)
		return 10
	}
	waitErr := SuperviseChild(outer, int(os.Stdin.Fd()), SuperviseOpts{
		SpareChild:   os.Getenv(spareChildEnv) == "1",
		stopGrace:    grace,
		onSubscribed: func() { fmt.Printf("pid=%d\n", os.Getpid()) },
	})
	if waitErr != nil {
		return 11
	}
	return 0
}

// runSpareChildOuter has no signal handler, so a stop signal ends it, as it
// ends bwrap.
func runSpareChildOuter() int {
	self, err := os.Executable()
	if err != nil {
		return 20
	}
	runtime.LockOSThread()
	inner := exec.Command(self)
	inner.Env = append(os.Environ(), "PRISM_TEST_SUPERVISE_MODE=spare-inner")
	inner.Stdout = os.Stdout
	inner.Stderr = os.Stderr
	inner.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := inner.Start(); err != nil {
		return 20
	}
	if err := inner.Wait(); err != nil {
		return 21
	}
	return 0
}

func runSpareChildInner() int {
	stop := make(chan os.Signal, 4)
	signal.Notify(stop, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	fmt.Println("ready")
	<-stop
	if os.Getenv(spareInnerEnv) == "hang" {
		select {}
	}
	time.Sleep(200 * time.Millisecond)
	f, err := os.OpenFile(os.Getenv(spareMarkerEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 30
	}
	fmt.Fprintln(f, "done")
	f.Close()
	return 0
}

// startSpareChildHelper starts the helper tree and returns the helper and
// the path of the marker file.
func startSpareChildHelper(t *testing.T, spare bool, grace time.Duration, inner string) (*exec.Cmd, int, string) {
	t.Helper()
	marker := t.TempDir() + "/marker"
	helper, stdout, _ := startSuperviseHelperWithMode(t, "spare", []string{
		spareChildEnv + "=" + boolFlag(spare),
		spareGraceEnv + "=" + grace.String(),
		spareMarkerEnv + "=" + marker,
		spareInnerEnv + "=" + inner,
		// A -race binary sleeps 1 s at exit by default. Three of them
		// exit in a row here.
		"GORACE=atexit_sleep_ms=0",
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read helper pid line: %v", err)
	}
	var pid int
	if _, err := fmt.Sscanf(line, "pid=%d", &pid); err != nil {
		t.Fatalf("parse helper pid line %q: %v", line, err)
	}
	return helper, pid, marker
}

// helperExit starts the wait for the helper. The helper is a child of the
// test, so it stays a zombie until this wait, and kill(pid, 0) cannot show
// its exit.
func helperExit(helper *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() { done <- helper.Wait() }()
	return done
}

// requireHelperRuns fails the test if the helper exits within d.
func requireHelperRuns(t *testing.T, done <-chan error, d time.Duration, why string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("helper exited (%v) %s, want it to wait for inner", err, why)
	case <-time.After(d):
	}
}

// awaitHelperExit waits for the helper and returns its exit code.
func awaitHelperExit(t *testing.T, done <-chan error, within time.Duration) int {
	t.Helper()
	select {
	case err := <-done:
		if err == nil {
			return 0
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		t.Fatalf("helper Wait: %v", err)
	case <-time.After(within):
		t.Fatalf("helper did not exit within %v", within)
	}
	return -1
}

// TestSuperviseChild_SpareChildLetsTheAgentEndItsShutdown_3585: with
// SpareChild, a SIGHUP reaches inner and not outer, so inner ends its
// shutdown, and outer then exits cleanly.
func TestSuperviseChild_SpareChildLetsTheAgentEndItsShutdown_3585(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process-spawning test in -short mode")
	}
	helper, pid, marker := startSpareChildHelper(t, true, 30*time.Second, "finish")
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if code := awaitHelperExit(t, helperExit(helper), 5*time.Second); code != 0 {
		t.Errorf("helper exit code %d, want 0: outer must exit cleanly after inner", code)
	}
	if got := strings.TrimSpace(readFileString(marker)); got != "done" {
		t.Errorf("marker = %q, want done: inner must end its shutdown", got)
	}
}

// TestSuperviseChild_WithoutSpareChildTheAgentIsKilled_3585 shows the
// failure that SpareChild prevents: the group signal ends outer, and the
// kernel kills inner before its shutdown ends.
func TestSuperviseChild_WithoutSpareChildTheAgentIsKilled_3585(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process-spawning test in -short mode")
	}
	helper, pid, marker := startSpareChildHelper(t, false, 0, "finish")
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if code := awaitHelperExit(t, helperExit(helper), 5*time.Second); code != 11 {
		t.Errorf("helper exit code %d, want 11: SIGHUP ends outer", code)
	}
	time.Sleep(300 * time.Millisecond)
	if got := readFileString(marker); got != "" {
		t.Errorf("marker = %q, want empty: Pdeathsig kills inner before its shutdown ends", got)
	}
}

// TestSuperviseChild_SpareChildSecondStopSignalReachesTheChild_3585: the
// second stop signal goes to the whole group. In a prism stop, it is the
// SIGHUP of the terminal close after the time limit.
func TestSuperviseChild_SpareChildSecondStopSignalReachesTheChild_3585(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process-spawning test in -short mode")
	}
	helper, pid, _ := startSpareChildHelper(t, true, 30*time.Second, "hang")
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	done := helperExit(helper)
	requireHelperRuns(t, done, 500*time.Millisecond, "after the first SIGHUP")
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if code := awaitHelperExit(t, done, 5*time.Second); code != 11 {
		t.Errorf("helper exit code %d, want 11: the second SIGHUP ends outer", code)
	}
}

// TestSuperviseChild_SpareChildGraceReachesTheChild_3585: when the stop
// grace ends, the stop signal goes to the whole group, so a hung agent
// does not keep the sandbox.
func TestSuperviseChild_SpareChildGraceReachesTheChild_3585(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process-spawning test in -short mode")
	}
	helper, pid, _ := startSpareChildHelper(t, true, 1500*time.Millisecond, "hang")
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	done := helperExit(helper)
	requireHelperRuns(t, done, 500*time.Millisecond, "before the end of the grace")
	if code := awaitHelperExit(t, done, 5*time.Second); code != 11 {
		t.Errorf("helper exit code %d, want 11: the end of the grace ends outer", code)
	}
}

func readFileString(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}
