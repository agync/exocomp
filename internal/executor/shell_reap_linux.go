//go:build linux

package executor

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// killGroupOnExit waits for pid to exit without reaping it (WNOWAIT) so the
// zombie pins its PGID against reuse, then kills the process group before
// cmd.Wait reaps the leader. Descendants that called setsid escape the group;
// cgroup-capped jobs additionally run cgroup.kill in JobCgroup.Remove.
func killGroupOnExit(pid int) {
	if pid <= 0 {
		return
	}
	for {
		err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EINTR) {
			return
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
