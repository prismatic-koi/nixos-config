package tmux_test

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prismatic-koi/prism/internal/tmux"
)

// A fake pi runs in a pane of a test server. Like pi, it ends on SIGHUP or
// SIGTERM: it writes session_shutdown, works for a short time, restores
// the terminal, and exits. A write to its terminal that fails before its
// exit is the failure of #3585, and the fake writes terminal_lost. pi
// writes a terminal_lost crash record in the same case when the write
// fails before its signal handler runs.
const (
	// fakePIModeEnv selects the fake: "pi" is the agent itself, as in a
	// host session. "relay" starts a "pi" in a process group of its own
	// and forwards the signals to that group, as `prism agent-run` does.
	fakePIModeEnv = "PRISM_TEST_FAKE_PI"
	fakePILogEnv  = "PRISM_TEST_FAKE_PI_LOG"
	// fakePIBusyEnv "1" makes the fake write to its terminal each 2 ms,
	// as pi does while it streams output.
	fakePIBusyEnv = "PRISM_TEST_FAKE_PI_BUSY"
)

func runFakePI(mode string) int {
	if mode == "relay" {
		return runFakePIRelay()
	}
	record := func(line string) {
		f, err := os.OpenFile(os.Getenv(fakePILogEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		fmt.Fprintln(f, line)
		f.Close()
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGHUP, syscall.SIGTERM)

	interval := 200 * time.Millisecond
	if os.Getenv(fakePIBusyEnv) == "1" {
		interval = 2 * time.Millisecond
	}
	lost := make(chan error, 1)
	go func() {
		for {
			if _, err := os.Stdout.Write([]byte(".")); err != nil {
				lost <- err
				return
			}
			time.Sleep(interval)
		}
	}()
	record("ready")

	select {
	case err := <-lost:
		record("terminal_lost: " + err.Error())
		return 1
	case <-stop:
	}
	record("session_shutdown")
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-lost:
		record("terminal_lost: " + err.Error())
		return 1
	default:
	}
	if _, err := os.Stdout.Write([]byte("\x1b[?1049l")); err != nil {
		record("terminal_lost: " + err.Error())
		return 1
	}
	record("exit")
	return 0
}

func runFakePIRelay() int {
	self, err := os.Executable()
	if err != nil {
		return 10
	}
	child := exec.Command(self)
	child.Env = append(os.Environ(), fakePIModeEnv+"=pi")
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM)
	if err := child.Start(); err != nil {
		return 10
	}
	go func() {
		for s := range sigs {
			_ = syscall.Kill(-child.Process.Pid, s.(syscall.Signal))
		}
	}()
	if err := child.Wait(); err != nil {
		return 1
	}
	return 0
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startFakePISession starts the session name with a fake pi in its only
// pane, waits until the fake is ready, and returns the path of its log.
func startFakePISession(t *testing.T, s *server, name, mode string, busy bool) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "pi.log")
	if err := s.run("new-session", "-d", "-s", name, "-c", os.TempDir(),
		"-e", fakePIModeEnv+"="+mode,
		"-e", fakePILogEnv+"="+logPath,
		"-e", fakePIBusyEnv+"="+boolEnv(busy),
		// A -race binary sleeps 1 s at exit by default, which the
		// timing checks would count as stop time.
		"-e", "GORACE=atexit_sleep_ms=0",
		shellQuote(self)); err != nil {
		t.Fatalf("start fake pi session: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(readFile(logPath), "ready") {
		if time.Now().After(deadline) {
			t.Fatalf("fake pi in %q did not start; log: %q", name, readFile(logPath))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return logPath
}

func boolEnv(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// requireCleanPIStop waits until the fake pi of logPath ended, and fails
// the test unless it ran its signal shutdown with a working terminal.
func requireCleanPIStop(t *testing.T, logPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	got := readFile(logPath)
	for !strings.Contains(got, "exit") && !strings.Contains(got, "terminal_lost") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		got = readFile(logPath)
	}
	if strings.Contains(got, "terminal_lost") || !strings.Contains(got, "session_shutdown") || !strings.Contains(got, "exit") {
		t.Errorf("fake pi log = %q, want session_shutdown and exit with no terminal_lost: "+
			"the pane process must get the stop signal and exit before tmux closes its terminal", got)
	}
}

// TestAPI_KillSession_PIStopsBeforeItsTerminalCloses_3585 covers the
// functional ACs of #3585 on a real tmux server: an idle pi and a pi that
// writes output, in the host shape (pi is the pane process) and in the
// sandbox shape (`prism agent-run` relays the signal).
func TestAPI_KillSession_PIStopsBeforeItsTerminalCloses_3585(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		busy bool
	}{
		{"host idle", "pi", false},
		{"host writes output", "pi", true},
		{"relay idle", "relay", false},
		{"relay writes output", "relay", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t)
			withServer(t, s)
			s.setGlobal("remain-on-exit", "on")
			logPath := startFakePISession(t, s, "repo@feat", tc.mode, tc.busy)

			start := time.Now()
			if err := tmux.KillSession("repo@feat"); err != nil {
				t.Fatalf("KillSession: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("KillSession took %v, want about the shutdown time of the fake pi", elapsed)
			}
			requireCleanPIStop(t, logPath)
			for _, n := range sessionNames(t, s) {
				if n == "repo@feat" || strings.HasPrefix(n, tmux.ClosingSessionPrefix) {
					t.Errorf("session %q is still present after the kill", n)
				}
			}
		})
	}
}

// TestAPI_KillSession_SessionClosesByItself_3585: with remain-on-exit off,
// the session closes when its pane process exits on SIGHUP, before the
// kill. KillSession reports success.
func TestAPI_KillSession_SessionClosesByItself_3585(t *testing.T) {
	s := newServer(t)
	withServer(t, s)
	s.setGlobal("remain-on-exit", "off")
	logPath := startFakePISession(t, s, "repo@feat", "pi", true)

	if err := tmux.KillSession("repo@feat"); err != nil {
		t.Errorf("KillSession = %v, want nil: the session closed", err)
	}
	requireCleanPIStop(t, logPath)
	if s.hasSession("repo@feat") {
		t.Error("session repo@feat is still present")
	}
}

// TestAPI_KillSession_RunsNoPaneDiedHook_3585: the pane processes exit
// before the kill, but tmux must run no pane-died hook for them. The hook
// expands its formats when it runs. After the kill, tmux expands them from
// another live session, and the prism hook would set that session to
// interrupted. A later pane of another session, which exits with status 3,
// shows that the hook runs on this server.
func TestAPI_KillSession_RunsNoPaneDiedHook_3585(t *testing.T) {
	s := newServer(t)
	withServer(t, s)
	s.setGlobal("remain-on-exit", "on")
	hookLog := filepath.Join(t.TempDir(), "hook.log")
	if err := s.run("set-hook", "-g", "pane-died",
		"run-shell 'printf \"%s %s\\n\" \"#{session_name}\" \"#{pane_dead_status}\" >> "+hookLog+"'"); err != nil {
		t.Fatalf("set-hook: %v", err)
	}
	logPath := startFakePISession(t, s, "repo@feat", "pi", false)
	gate := filepath.Join(t.TempDir(), "gate")
	if err := s.run("new-session", "-d", "-s", "repo@sentinel", "-c", os.TempDir(),
		"while [ ! -e "+shellQuote(gate)+" ]; do sleep 0.05; done; exit 3"); err != nil {
		t.Fatalf("start the sentinel session: %v", err)
	}

	if err := tmux.KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	requireCleanPIStop(t, logPath)

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const sentinelRun = "repo@sentinel 3"
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(readFile(hookLog), sentinelRun) {
		if time.Now().After(deadline) {
			t.Fatalf("no pane-died run for the sentinel in 15s; hook log: %q", readFile(hookLog))
		}
		// tmux 3.4 can miss the SIGCHLD of a pane process until another
		// child of the server exits (see waitRun in cmd).
		_ = s.run("run-shell", "-b", "true")
		time.Sleep(200 * time.Millisecond)
	}
	for _, line := range strings.Split(strings.TrimSpace(readFile(hookLog)), "\n") {
		if line != sentinelRun {
			t.Errorf("pane-died hook run %q, want only %q: the kill must run no pane-died hook", line, sentinelRun)
		}
	}
}

// TestAPI_KillServer_PIStopsBeforeItsTerminalCloses_3585 covers the
// kill-server path of `prism reset` and `prism restart`.
func TestAPI_KillServer_PIStopsBeforeItsTerminalCloses_3585(t *testing.T) {
	s := newServer(t)
	withServer(t, s)
	s.setGlobal("remain-on-exit", "on")
	host := startFakePISession(t, s, "repo@host", "pi", true)
	relay := startFakePISession(t, s, "repo@relay", "relay", true)

	start := time.Now()
	if err := tmux.KillServer(); err != nil {
		t.Fatalf("KillServer: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("KillServer took %v, want about the shutdown time of the fake pi", elapsed)
	}
	requireCleanPIStop(t, host)
	requireCleanPIStop(t, relay)
	if err := s.run("info"); err == nil {
		t.Error("the tmux server still runs after KillServer")
	}
}
