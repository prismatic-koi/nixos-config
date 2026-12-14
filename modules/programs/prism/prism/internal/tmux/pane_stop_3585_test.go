package tmux

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests replace TmuxBin with a script that logs each tmux call and
// answers from files, so they need no tmux server. A pane process is a
// shell that the test starts. It writes "hup" to the same log when SIGHUP
// arrives, so the log shows the order of the signal and the tmux calls.

type fakeTmux struct {
	dir string
	log string
}

// newFakeTmux points TmuxBin at a fake tmux. Its list-sessions prints
// sessions. Its list-panes prints the file panes-<name> for the session
// that rename-session renamed from <name> (setSessionPanes), else panes.
// Each name in fail makes that tmux command exit 1. A file
// rename-fails-<name> makes the rename of the session <name> exit 1.
func newFakeTmux(t *testing.T, panes, sessions string, fail ...string) *fakeTmux {
	t.Helper()
	dir := t.TempDir()
	f := &fakeTmux{dir: dir, log: filepath.Join(dir, "log")}
	for name, body := range map[string]string{"panes": panes, "sessions": sessions} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var failCases strings.Builder
	for _, cmd := range fail {
		fmt.Fprintf(&failCases, "  %s) exit 1 ;;\n", cmd)
	}
	// rename-session -t =<old> <new> records <old> in map-<new>.
	// list-panes -s -t =<new> reads it back.
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %[1]q
d=%[3]q
case "$1" in
%[2]s  rename-session)
    [ -e "$d/rename-fails-${3#=}" ] && exit 1
    printf '%%s' "${3#=}" > "$d/map-$4" ;;
  list-panes)
    old=$(cat "$d/map-${4#=}" 2>/dev/null)
    if [ -n "$old" ] && [ -e "$d/panes-$old" ]; then cat "$d/panes-$old"; else cat "$d/panes"; fi ;;
  list-sessions) cat "$d/sessions" ;;
esac
exit 0
`, f.log, failCases.String(), dir)
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	orig := TmuxBin
	TmuxBin = bin
	t.Cleanup(func() { TmuxBin = orig })
	return f
}

// setSessionPanes sets the list-panes output of the session that starts
// with the name session.
func (f *fakeTmux) setSessionPanes(t *testing.T, session, panes string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "panes-"+session), []byte(panes), 0o600); err != nil {
		t.Fatal(err)
	}
}

// lines returns the log, one tmux call or "hup" per line.
func (f *fakeTmux) lines(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// index returns the index of the first line that starts with prefix, or -1.
func index(lines []string, prefix string) int {
	return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// startPaneProcess starts a shell that acts as a pane process. With
// exitOnHUP, it writes "hup" to log and exits on SIGHUP. Without it, it
// ignores SIGHUP. The test reaps it, as tmux reaps a pane process.
func startPaneProcess(t *testing.T, log string, exitOnHUP bool) int {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	trap := `trap '' HUP`
	if exitOnHUP {
		trap = fmt.Sprintf(`trap 'echo hup >> %q; exit 0' HUP`, log)
	}
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf(`%s; : > %q; while :; do sleep 0.01; done`, trap, ready))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var reaped sync.WaitGroup
	reaped.Add(1)
	go func() {
		defer reaped.Done()
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		reaped.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			return cmd.Process.Pid
		}
		if time.Now().After(deadline) {
			t.Fatal("pane process did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func setPaneStopTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := paneStopTimeout
	paneStopTimeout = d
	t.Cleanup(func() { paneStopTimeout = orig })
}

// TestKillSession_HangsUpPaneBeforeTheKill_3585: the pane process gets
// SIGHUP and exits before tmux closes its terminal. remain-on-exit is off on
// its window before the signal, so tmux runs no pane-died hook.
func TestKillSession_HangsUpPaneBeforeTheKill_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "")
	pid := startPaneProcess(t, f.log, true)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(fmt.Sprintf("%d @1 0\n", pid)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}

	lines := f.lines(t)
	rename, list, hup, kill := index(lines, "rename-session"), index(lines, "list-panes"), index(lines, "hup"), index(lines, "kill-session")
	remainOff := index(lines, "set-option -w -t @1 remain-on-exit off")
	if rename < 0 || list < 0 || remainOff < 0 || hup < 0 || kill < 0 ||
		!(rename < list && list < remainOff && remainOff < hup && hup < kill) {
		t.Fatalf("want rename-session, list-panes, set-option remain-on-exit off, hup, kill-session in this order; log:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[list], "=prism-closing-") || !strings.Contains(lines[kill], "=prism-closing-") {
		t.Errorf("list-panes and kill-session must target the closing name; log:\n%s", strings.Join(lines, "\n"))
	}
}

// TestHangUpProcesses_ExitOnTheSignalAddsLittleTime_3585 measures the time
// that the change adds to a stop: the signal and the wait. The list-panes
// call is not in it, because the fake tmux of this file is much slower than
// tmux. AC: the stop of a session that exits on the signal takes no more
// than 1 s longer.
func TestHangUpProcesses_ExitOnTheSignalAddsLittleTime_3585(t *testing.T) {
	pid := startPaneProcess(t, filepath.Join(t.TempDir(), "log"), true)
	start := time.Now()
	if running := hangUpProcesses([]int{pid}, 5*time.Second); len(running) > 0 {
		t.Fatalf("processes %v still run, want none", running)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("signal and wait took %v, want at most 1s for a process that exits on SIGHUP", elapsed)
	}
}

// TestKillSession_ClosesThePaneAtTheTimeout_3585: a pane process that does
// not exit gets the kill when the time limit passes.
func TestKillSession_ClosesThePaneAtTheTimeout_3585(t *testing.T) {
	const timeout = 300 * time.Millisecond
	setPaneStopTimeout(t, timeout)
	f := newFakeTmux(t, "", "")
	pid := startPaneProcess(t, f.log, false)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(fmt.Sprintf("%d @1 0\n", pid)), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	elapsed := time.Since(start)

	if elapsed < timeout {
		t.Errorf("KillSession returned after %v, want a wait of the time limit %v", elapsed, timeout)
	}
	if index(f.lines(t), "kill-session") < 0 {
		t.Errorf("no kill-session after the time limit; log:\n%s", strings.Join(f.lines(t), "\n"))
	}
}

// TestHangUpProcesses_ZombieAddsNoWait_3585: a pane process that exited
// and that tmux did not reap yet is a zombie. It closed its terminal, so
// the stop does not wait for it.
func TestHangUpProcesses_ZombieAddsNoWait_3585(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })
	pid := cmd.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for !isZombie(pid) {
		if time.Now().After(deadline) {
			t.Skipf("process %d is not a zombie after 5s here", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	if running := hangUpProcesses([]int{pid}, 5*time.Second); len(running) > 0 {
		t.Errorf("processes %v still run, want none: a zombie does not run", running)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("wait took %v, want no wait for a zombie", elapsed)
	}
}

// TestHangUpProcesses_StopsWaitingAtTheTimeout_3585: the wait for a
// process that ignores SIGHUP ends at the time limit, and names the
// process.
func TestHangUpProcesses_StopsWaitingAtTheTimeout_3585(t *testing.T) {
	const timeout = 300 * time.Millisecond
	pid := startPaneProcess(t, filepath.Join(t.TempDir(), "log"), false)
	start := time.Now()
	running := hangUpProcesses([]int{pid}, timeout)
	elapsed := time.Since(start)
	if !slices.Equal(running, []int{pid}) {
		t.Errorf("running = %v, want [%d]", running, pid)
	}
	if elapsed < timeout || elapsed > timeout+time.Second {
		t.Errorf("wait took %v, want about %v", elapsed, timeout)
	}
}

// TestKillSession_NoWaitForAnExitedPaneProcess_3585: a dead pane, and a
// pane whose process already exited, do not make the stop wait.
func TestKillSession_NoWaitForAnExitedPaneProcess_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)

	exited := exec.Command("/bin/sh", "-c", "exit 0")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	f := newFakeTmux(t, "", "")
	// A dead pane keeps the PID of its old process. Here another process
	// has that PID, and it must not get the signal.
	other := startPaneProcess(t, f.log, true)
	panes := fmt.Sprintf("%d @1 1\n%d @1 0\n", other, exited.Process.Pid)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(panes), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("KillSession took %v, want no wait for the time limit", elapsed)
	}
	lines := f.lines(t)
	if index(lines, "hup") >= 0 {
		t.Errorf("the process with the PID of a dead pane got SIGHUP; log:\n%s", strings.Join(lines, "\n"))
	}
	if index(lines, "kill-session") < 0 {
		t.Errorf("no kill-session; log:\n%s", strings.Join(lines, "\n"))
	}
}

// TestKillSession_NoSignalToTheCaller_3585: a pane whose process is this
// process or an ancestor of it gets no signal. The signal can end the
// caller before its kill, for example `prism cleanup` that a user runs in
// a pane of the session that it stops.
func TestKillSession_NoSignalToTheCaller_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	var signalled []int
	orig := signalPaneProcess
	signalPaneProcess = func(pid int, sig syscall.Signal) error {
		signalled = append(signalled, pid)
		return nil
	}
	t.Cleanup(func() { signalPaneProcess = orig })

	f := newFakeTmux(t, fmt.Sprintf("%d @1 0\n%d @2 0\n", os.Getpid(), os.Getppid()), "")
	if err := KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	if len(signalled) > 0 {
		t.Errorf("signalled %v, want no signal to this process (%d) or its parent (%d)", signalled, os.Getpid(), os.Getppid())
	}
	if index(f.lines(t), "kill-session") < 0 {
		t.Errorf("no kill-session; log:\n%s", strings.Join(f.lines(t), "\n"))
	}
}

// TestCallerLineage_HoldsTheAncestors_3585 checks the parent chain that
// TestKillSession_NoSignalToTheCaller_3585 relies on, past the direct
// parent.
func TestCallerLineage_HoldsTheAncestors_3585(t *testing.T) {
	ppid := os.Getppid()
	grand, err := parentPID(ppid)
	if err != nil {
		t.Skipf("cannot read the parent of %d here: %v", ppid, err)
	}
	lineage := callerLineage()
	for _, pid := range []int{os.Getpid(), ppid, grand} {
		if pid > 1 && !lineage[pid] {
			t.Errorf("callerLineage() = %v, want it to hold %d", lineage, pid)
		}
	}
}

// TestKillSession_SessionThatClosedByItself_3585: when remain-on-exit is
// off, the session closes when its last pane process exits. The kill then
// fails, and KillSession reports success.
func TestKillSession_SessionThatClosedByItself_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "", "kill-session", "has-session")
	if err := KillSession("repo@feat"); err != nil {
		t.Errorf("KillSession = %v, want nil: the session is gone", err)
	}
	if n := len(slices.DeleteFunc(f.lines(t), func(l string) bool { return !strings.HasPrefix(l, "rename-session") })); n != 1 {
		t.Errorf("%d rename-session calls, want 1: no rename back for a session that is gone; log:\n%s", n, strings.Join(f.lines(t), "\n"))
	}
}

// TestKillSession_KillFailsOnALiveSession_3585 keeps the rename back of
// #3297: a kill that fails on a session that still exists gives the
// session its own name again.
func TestKillSession_KillFailsOnALiveSession_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "", "kill-session")
	if err := KillSession("repo@feat"); err == nil {
		t.Error("KillSession = nil, want the error of the kill")
	}
	lines := f.lines(t)
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "rename-session") || !strings.HasSuffix(last, " repo@feat") {
		t.Errorf("last call %q, want the rename back to repo@feat; log:\n%s", last, strings.Join(lines, "\n"))
	}
}

// TestKillSession_NoSignalWhenTheRenameFails_3585: with no closing name,
// the pane-died hook would get the real name of the session. So the
// session gets the plain kill.
func TestKillSession_NoSignalWhenTheRenameFails_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "", "rename-session")
	pid := startPaneProcess(t, f.log, true)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(fmt.Sprintf("%d @1 0\n", pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = KillSession("repo@feat")
	lines := f.lines(t)
	if index(lines, "list-panes") >= 0 || index(lines, "hup") >= 0 {
		t.Errorf("want no pane stop after a failed rename; log:\n%s", strings.Join(lines, "\n"))
	}
	if kill := index(lines, "kill-session"); kill < 0 || !strings.Contains(lines[kill], "=repo@feat") {
		t.Errorf("want kill-session -t =repo@feat; log:\n%s", strings.Join(lines, "\n"))
	}
}

// TestKillSession_NoSignalWhenRemainOnExitStaysOn_3585: if remain-on-exit
// cannot be set off, the pane-died hook could run after the kill with the
// formats of another live session. So the pane gets the plain kill.
func TestKillSession_NoSignalWhenRemainOnExitStaysOn_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "", "set-option")
	pid := startPaneProcess(t, f.log, true)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(fmt.Sprintf("%d @1 0\n", pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := KillSession("repo@feat"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	lines := f.lines(t)
	if index(lines, "hup") >= 0 {
		t.Errorf("the pane process got SIGHUP, want none when remain-on-exit stays on; log:\n%s", strings.Join(lines, "\n"))
	}
	if index(lines, "kill-session") < 0 {
		t.Errorf("no kill-session; log:\n%s", strings.Join(lines, "\n"))
	}
}

// TestKillServer_ServerThatExitedByItself_3585: the server exits by itself
// when its last session closes after the pane processes exit. KillServer
// then reports success.
func TestKillServer_ServerThatExitedByItself_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	newFakeTmux(t, "", "repo@a\n", "kill-server", "info")
	if err := KillServer(); err != nil {
		t.Errorf("KillServer = %v, want nil: the server is gone", err)
	}
}

// TestKillServer_KillFailsOnALiveServer_3585: a kill-server that fails while
// the server runs is an error.
func TestKillServer_KillFailsOnALiveServer_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	newFakeTmux(t, "", "repo@a\n", "kill-server")
	if err := KillServer(); err == nil {
		t.Error("KillServer = nil, want the error of kill-server")
	}
}

// TestKillServer_HangsUpEachPaneBeforeTheKill_3585: KillServer renames each
// session, sends SIGHUP to each pane process, waits for both at the same
// time, and then kills the server.
func TestKillServer_HangsUpEachPaneBeforeTheKill_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	f := newFakeTmux(t, "", "repo@a\nrepo@b\n")
	a := startPaneProcess(t, f.log, true)
	b := startPaneProcess(t, f.log, true)
	f.setSessionPanes(t, "repo@a", fmt.Sprintf("%d @1 0\n", a))
	f.setSessionPanes(t, "repo@b", fmt.Sprintf("%d @2 0\n", b))

	if err := KillServer(); err != nil {
		t.Fatalf("KillServer: %v", err)
	}

	lines := f.lines(t)
	var renames, lists, hups []int
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "rename-session"):
			renames = append(renames, i)
		case strings.HasPrefix(l, "list-panes -s -t =prism-closing-"):
			lists = append(lists, i)
		case l == "hup":
			hups = append(hups, i)
		}
	}
	kill := index(lines, "kill-server")
	remainOff := index(lines, "set-option -w -t @2 remain-on-exit off")
	if len(renames) != 2 || len(lists) != 2 || len(hups) != 2 || remainOff < 0 || kill < 0 ||
		renames[1] > lists[0] || lists[1] > remainOff || remainOff > hups[0] || hups[1] > kill {
		t.Fatalf("want 2 renames, 2 list-panes of the closing names, set-option remain-on-exit off, 2 hups, kill-server in this order; log:\n%s", strings.Join(lines, "\n"))
	}
}

// TestKillServer_NoSignalToASessionThatKeepsItsName_3585: a session whose
// rename fails gets no SIGHUP. It would close by itself under its real name
// while the server still answers, and the session-closed hook would end its
// rows (#3297). It stops at kill-server.
func TestKillServer_NoSignalToASessionThatKeepsItsName_3585(t *testing.T) {
	setPaneStopTimeout(t, 5*time.Second)
	var signalled []int
	orig := signalPaneProcess
	signalPaneProcess = func(pid int, sig syscall.Signal) error {
		signalled = append(signalled, pid)
		return syscall.Kill(pid, sig)
	}
	t.Cleanup(func() { signalPaneProcess = orig })

	f := newFakeTmux(t, "", "repo@a\nrepo@b\n")
	a := startPaneProcess(t, f.log, true)
	b := startPaneProcess(t, f.log, true)
	f.setSessionPanes(t, "repo@a", fmt.Sprintf("%d @1 0\n", a))
	f.setSessionPanes(t, "repo@b", fmt.Sprintf("%d @2 0\n", b))
	// A list of all the panes of the server, as `list-panes -a` gives.
	all := fmt.Sprintf("%d @1 0\n%d @2 0\n", a, b)
	if err := os.WriteFile(filepath.Join(f.dir, "panes"), []byte(all), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "rename-fails-repo@b"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := KillServer(); err != nil {
		t.Fatalf("KillServer: %v", err)
	}
	if !slices.Equal(signalled, []int{a}) {
		t.Errorf("signalled %v, want only the pane of the renamed session [%d] (not %d)", signalled, a, b)
	}
	if index(f.lines(t), "kill-server") < 0 {
		t.Errorf("no kill-server; log:\n%s", strings.Join(f.lines(t), "\n"))
	}
}
