package session

// ProcessGroupMembers returns the PID of each process in the process group
// pgid that has not exited. A zombie does not count.
func ProcessGroupMembers(pgid int) ([]int, error) {
	members, err := liveGroupMembers(pgid)
	if err != nil {
		return nil, err
	}
	pids := make([]int, len(members))
	for i, m := range members {
		pids[i] = m.pid
	}
	return pids, nil
}
