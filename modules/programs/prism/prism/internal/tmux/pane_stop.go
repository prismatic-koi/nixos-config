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
	paneProcessExists = func(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
	parentPIDOf       = parentPID
)

// hangUpPanes sends SIGHUP to the process of each live pane that
// `list-panes <listArgs>` gives. Then it waits until each of these processes
// exits, or until timeout passes. It returns the processes that still run.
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
func hangUpPanes(timeout time.Duration, listArgs ...string) []int {
	return hangUpProcesses(livePanePIDs(listArgs...), timeout)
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

// livePanePIDs returns the process of each pane that `list-panes <listArgs>`
// gives and that has not exited. A dead pane keeps the PID of its old
// process, which another process can now have.
func livePanePIDs(listArgs ...string) []int {
	args := append([]string{"list-panes"}, listArgs...)
	args = append(args, "-F", "#{pane_pid} #{pane_dead}")
	out, err := run(args...)
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || (len(f) > 1 && f[1] == "1") {
			continue
		}
		// Safety rule: kill(2) sends to a group for 0 and -1, and PID 1
		// is never a pane process.
		if pid, err := strconv.Atoi(f[0]); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	return pids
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
			if paneProcessExists(pid) {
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
