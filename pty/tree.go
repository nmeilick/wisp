package pty

// descendantsOf returns the processes in procs that descend from pid, breadth first.
func descendantsOf(pid int, procs []ProcInfo) []ProcInfo {
	children := make(map[int][]ProcInfo)
	for _, pi := range procs {
		if pi.Pid != pi.PPid {
			children[pi.PPid] = append(children[pi.PPid], pi)
		}
	}
	var out []ProcInfo
	seen := map[int]bool{pid: true}
	queue := []int{pid}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, c := range children[next] {
			if seen[c.Pid] {
				continue
			}
			seen[c.Pid] = true
			out = append(out, c)
			queue = append(queue, c.Pid)
		}
	}
	return out
}
