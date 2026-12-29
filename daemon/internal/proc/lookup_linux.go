//go:build linux

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// Field positions in /proc/<pid>/stat, counted from the state field (field
// 3 of the file) because the command name before it may contain spaces.
const (
	statSessionField = 6 - 3
	statStartField   = 22 - 3
)

var errMalformedStat = errors.New("proc: malformed /proc stat")

type procStat struct {
	live      bool
	session   int
	startTime int64
}

// Lookup returns the identity of the live process with pid. The start time is
// the starttime field of /proc/<pid>/stat, in clock ticks since boot.
func Lookup(pid int) (Identity, error) {
	st, err := readStat(os.DirFS("/proc"), pid)
	if err != nil {
		return Identity{}, err
	}
	if !st.live {
		return Identity{}, ErrNotFound
	}
	return Identity{PID: pid, StartTime: st.startTime}, nil
}

// sessionMembers returns the PIDs of live processes in session sid.
func sessionMembers(sid int) ([]int, error) {
	return scanSession(os.DirFS("/proc"), sid, unix.Getsid)
}

func scanSession(procs fs.FS, sid int, getsid func(int) (int, error)) ([]int, error) {
	entries, err := fs.ReadDir(procs, ".")
	if err != nil {
		return nil, fmt.Errorf("proc: list processes: %w", err)
	}
	var out []int
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil {
			continue
		}
		st, statErr := readStat(procs, pid)
		if errors.Is(statErr, ErrNotFound) {
			continue
		}
		// With hidepid=1, /proc lists other users' PIDs but denies stat.
		// Only skip a hidden process if it exited or belongs elsewhere.
		// A session ID alone never proves identity or liveness.
		if pid != sid && errors.Is(statErr, fs.ErrPermission) {
			session, sidErr := getsid(pid)
			if errors.Is(sidErr, syscall.ESRCH) || sidErr == nil && session != sid {
				continue
			}
			if sidErr != nil {
				return nil, fmt.Errorf("proc: getsid %d: %w", pid, sidErr)
			}
		}
		if statErr != nil {
			return nil, statErr
		}
		if st.live && st.session == sid {
			out = append(out, pid)
		}
	}
	return out, nil
}

func readStat(procs fs.FS, pid int) (procStat, error) {
	if pid <= 0 {
		return procStat{}, ErrNotFound
	}
	data, err := fs.ReadFile(procs, strconv.Itoa(pid)+"/stat")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return procStat{}, ErrNotFound
	}
	if err != nil {
		return procStat{}, fmt.Errorf("proc: read stat of %d: %w", pid, err)
	}
	return parseStat(data)
}

func parseStat(data []byte) (procStat, error) {
	_, rest, found := bytes.CutLast(data, []byte(")"))
	if !found {
		return procStat{}, errMalformedStat
	}
	fields := bytes.Fields(rest)
	if len(fields) <= statStartField {
		return procStat{}, errMalformedStat
	}
	session, err := strconv.Atoi(string(fields[statSessionField]))
	if err != nil {
		return procStat{}, fmt.Errorf("%w: %w", errMalformedStat, err)
	}
	start, err := strconv.ParseInt(string(fields[statStartField]), 10, 64)
	if err != nil {
		return procStat{}, fmt.Errorf("%w: %w", errMalformedStat, err)
	}
	state := string(fields[0])
	live := state != "Z" && state != "X" && state != "x"
	return procStat{live: live, session: session, startTime: start}, nil
}
