package tmux

import "golang.org/x/sys/unix"

// parentPID returns the parent of pid, from the kern.proc.pid sysctl.
func parentPID(pid int) (int, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return int(kp.Eproc.Ppid), nil
}
