//go:build darwin

package proc

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// procStateZombie is SZOMB from <sys/proc.h>.
const procStateZombie = 5

// Lookup returns the identity of the live process with pid. The start time is
// p_starttime from sysctl kern.proc.pid, in microseconds since the Unix epoch.
func Lookup(pid int) (Identity, error) {
	if pid <= 0 {
		return Identity{}, ErrNotFound
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return Identity{}, fmt.Errorf("proc: sysctl kern.proc.pid %d: %w", pid, err)
	}
	if len(procs) == 0 || procs[0].Proc.P_stat == procStateZombie {
		return Identity{}, ErrNotFound
	}
	start := procs[0].Proc.P_starttime
	return Identity{PID: pid, StartTime: start.Sec*1_000_000 + int64(start.Usec)}, nil
}

// sessionMembers returns the PIDs of live processes in session sid.
func sessionMembers(sid int) ([]int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("proc: sysctl kern.proc.all: %w", err)
	}
	var out []int
	for i := range procs {
		if procs[i].Proc.P_stat == procStateZombie {
			continue
		}
		pid := int(procs[i].Proc.P_pid)
		got, sidErr := unix.Getsid(pid)
		if errors.Is(sidErr, unix.ESRCH) {
			continue
		}
		if sidErr != nil {
			return nil, fmt.Errorf("proc: getsid %d: %w", pid, sidErr)
		}
		if got == sid {
			out = append(out, pid)
		}
	}
	return out, nil
}
