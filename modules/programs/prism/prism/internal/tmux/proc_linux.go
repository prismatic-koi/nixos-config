package tmux

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// procStatFields returns the fields of /proc/<pid>/stat after the command
// name: state, ppid, and so on. The command name is in parentheses and can
// hold spaces and parentheses, so the fields start after the last ')'.
func procStatFields(pid int) ([]string, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil, err
	}
	s := string(data)
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return nil, fmt.Errorf("/proc/%d/stat has no command name", pid)
	}
	f := strings.Fields(s[end+1:])
	if len(f) < 2 {
		return nil, fmt.Errorf("/proc/%d/stat has no parent field", pid)
	}
	return f, nil
}

// parentPID returns the parent of pid, from /proc/<pid>/stat.
func parentPID(pid int) (int, error) {
	f, err := procStatFields(pid)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(f[1])
}

// isZombie reports whether pid exited and waits for its parent to reap it.
func isZombie(pid int) bool {
	f, err := procStatFields(pid)
	return err == nil && (f[0] == "Z" || f[0] == "X")
}
