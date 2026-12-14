package tmux

import "golang.org/x/sys/unix"

// szomb is the p_stat value of a zombie process (SZOMB in <sys/proc.h>).
const szomb = 5

// parentPID returns the parent of pid, from the kern.proc.pid sysctl.
func parentPID(pid int) (int, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return int(kp.Eproc.Ppid), nil
}

// isZombie reports whether pid exited and waits for its parent to reap it.
func isZombie(pid int) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && kp.Proc.P_stat == szomb
}
