package tmux

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// PaneStopTimeout is the time that KillSession and KillServer wait for the
// pane processes to exit after SIGHUP. When it passes, they close the panes
// as tmux does: the close of the terminal stops a process that still runs.
const PaneStopTimeout = 5 * time.Second

const paneStopPoll = 20 * time.Millisecond

// maxAncestry stops the walk of the parent chain if the chain has a loop.
const maxAncestry = 64

// Tests replace these.
var (
	paneStopTimeout   = PaneStopTimeout
	signalPaneProcess = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
	paneProcessRuns   = processRuns
	parentPIDOf       = parentPID
)

// processRuns reports whether pid runs. A zombie does not run: it closed
// its terminal, and only waits for its parent to reap it. A tmux that is
// slow to reap a pane process must not make the stop wait.
func processRuns(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) && !isZombie(pid)
}

// hangUpPanes sends SIGHUP to the process of each live pane of the tmux
// sessions named in sessions. Then it waits until each of these processes
// exits, or until timeout passes. It returns the processes that still run.
//
// Give only sessions with a ClosingSessionPrefix name. A session closes by
// itself when its last pane process exits, and the session-closed hook
// must not get a real name (#3297).
//
// The close of a pane terminal sends the same signal to the pane process,
// but tmux closes the terminal first. A pi that writes to its terminal
// before its signal handler starts then gets EIO, and records a false
// terminal_lost crash (#3585). With the signal first, pi runs its signal
// shutdown while its terminal works. A pane process of a bwrap or
// sandbox-exec session is `prism agent-run`, which exits only after pi.
//
// It skips a dead pane. It also skips a pane whose process is this process
// or an ancestor of it: the signal can stop the caller before its kill.
//
// Before the signal, it sets remain-on-exit off on the window of each pane.
// tmux then runs pane-exited, not pane-died, when the process exits. The
// pane-died hook of tmux.nix expands #{session_name} when it runs, and the
// kill can remove the session first. tmux then expands the formats from
// another live session, often its agent pane, and the hook would set that
// session to interrupted. A pane whose window keeps remain-on-exit gets no
// signal.
func hangUpPanes(timeout time.Duration, sessions ...string) []int {
	var panes []livePane
	for _, s := range sessions {
		panes = append(panes, livePanes("-s", "-t", "="+s)...)
	}
	remainOff := map[string]bool{}
	var pids []int
	for _, p := range panes {
		off, done := remainOff[p.window]
		if !done {
			_, err := run("set-option", "-w", "-t", p.window, "remain-on-exit", "off")
			off = err == nil
			remainOff[p.window] = off
		}
		if off {
			pids = append(pids, p.pid)
		}
	}
	return hangUpProcesses(pids, timeout)
}

// hangUpProcesses is hangUpPanes after the list of the pane processes.
func hangUpProcesses(pids []int, timeout time.Duration) []int {
	if len(pids) == 0 {
		return nil
	}
	caller := callerLineage()
	var sent []int
	for _, pid := range pids {
		if caller[pid] {
			continue
		}
		if signalPaneProcess(pid, syscall.SIGHUP) == nil {
			sent = append(sent, pid)
		}
	}
	return waitProcessesExit(sent, timeout)
}

type livePane struct {
	pid    int
	window string // window ID, for example "@3"
}

// livePanes returns each pane that `list-panes <listArgs>` gives and whose
// process has not exited. A dead pane keeps the PID of its old process,
// which another process can now have.
func livePanes(listArgs ...string) []livePane {
	args := append([]string{"list-panes"}, listArgs...)
	args = append(args, "-F", "#{pane_pid} #{window_id} #{pane_dead}")
	out, err := run(args...)
	if err != nil {
		return nil
	}
	var panes []livePane
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || (len(f) > 2 && f[2] == "1") {
			continue
		}
		// Safety rule: kill(2) sends to a group for 0 and -1, and PID 1
		// is never a pane process.
		if pid, err := strconv.Atoi(f[0]); err == nil && pid > 1 {
			panes = append(panes, livePane{pid: pid, window: f[1]})
		}
	}
	return panes
}

// callerLineage returns this process and each ancestor of it that
// parentPIDOf can find.
func callerLineage() map[int]bool {
	lineage := map[int]bool{os.Getpid(): true}
	pid := os.Getppid()
	for range maxAncestry {
		if pid <= 1 || lineage[pid] {
			break
		}
		lineage[pid] = true
		next, err := parentPIDOf(pid)
		if err != nil {
			break
		}
		pid = next
	}
	return lineage
}

// waitProcessesExit waits until no process in pids runs, or until timeout
// passes. It returns the processes that still run.
func waitProcessesExit(pids []int, timeout time.Duration) []int {
	deadline := time.Now().Add(timeout)
	for {
		var running []int
		for _, pid := range pids {
			if paneProcessRuns(pid) {
				running = append(running, pid)
			}
		}
		if len(running) == 0 || !time.Now().Before(deadline) {
			return running
		}
		pids = running
		time.Sleep(paneStopPoll)
	}
}
