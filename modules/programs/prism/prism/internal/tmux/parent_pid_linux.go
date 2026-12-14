package tmux

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// parentPID returns the parent of pid, from /proc/<pid>/stat.
func parentPID(pid int) (int, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	// The command name is in parentheses and can hold spaces and
	// parentheses, so the fields start after the last ')'.
	s := string(data)
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return 0, fmt.Errorf("/proc/%d/stat has no command name", pid)
	}
	f := strings.Fields(s[end+1:])
	if len(f) < 2 {
		return 0, fmt.Errorf("/proc/%d/stat has no parent field", pid)
	}
	return strconv.Atoi(f[1])
}
