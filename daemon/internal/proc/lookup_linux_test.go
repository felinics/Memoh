//go:build linux

package proc

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
)

type restrictedProc struct {
	fstest.MapFS
	failures map[string]error
}

func (p restrictedProc) ReadFile(name string) ([]byte, error) {
	if err := p.failures[name]; err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return p.MapFS.ReadFile(name)
}

func statFile(throughSession string) *fstest.MapFile {
	// Pad fields 7 through 21 before the start time.
	return &fstest.MapFile{Data: []byte(throughSession + strings.Repeat(" 0", 15) + " 123\n")}
}

func TestSessionScanAfterLeaderExitWithHiddenProcesses(t *testing.T) {
	t.Parallel()
	procs := restrictedProc{
		MapFS: fstest.MapFS{
			"10/stat": {}, "11/stat": {}, "12/stat": {}, "13/stat": {}, "40/stat": {},
			"41/stat": statFile("41 (live ) child) S 1 41 40"),
			"42/stat": statFile("42 (zombie) Z 1 41 40"),
			"43/stat": statFile("43 (other) R 1 43 43"),
		},
		failures: map[string]error{
			"10/stat": syscall.EACCES, "11/stat": syscall.EPERM, "12/stat": syscall.EPERM,
			"13/stat": syscall.ESRCH, "40/stat": syscall.ENOENT,
		},
	}
	members, err := scanSession(procs, 40, func(pid int) (int, error) {
		switch pid {
		case 10, 11:
			return 10, nil
		case 12:
			return -1, syscall.ESRCH
		default:
			t.Fatalf("unexpected getsid(%d)", pid)
			return 0, nil
		}
	})
	if err != nil || !slices.Equal(members, []int{41}) {
		t.Fatalf("session members = %v, %v; want [41], nil", members, err)
	}
}

func TestSessionScanRejectsIncompleteResults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		path    string
		readErr error
		sidErr  error
		want    error
	}{
		{"hidden leader", "40/stat", syscall.EACCES, nil, syscall.EACCES},
		{"hidden member", "41/stat", syscall.EPERM, nil, syscall.EPERM},
		{"unknown session", "41/stat", syscall.EACCES, syscall.EPERM, syscall.EPERM},
		{"read failure", "41/stat", syscall.EIO, nil, syscall.EIO},
		{"malformed stat", "41/stat", nil, nil, errMalformedStat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			procs := restrictedProc{
				MapFS: fstest.MapFS{
					"40/stat": statFile("40 (leader) R 1 40 40"),
					"41/stat": {Data: []byte("41 (truncated) S 1 40 40")},
				},
				failures: map[string]error{tc.path: tc.readErr},
			}
			members, err := scanSession(procs, 40, func(pid int) (int, error) {
				if pid != 41 || !errors.Is(tc.readErr, fs.ErrPermission) {
					t.Fatalf("unexpected getsid(%d)", pid)
				}
				return 40, tc.sidErr
			})
			if members != nil || !errors.Is(err, tc.want) || errors.Is(err, ErrNotFound) {
				t.Fatalf("session members = %v, %v; want nil, %v", members, err, tc.want)
			}
		})
	}
}

func TestSessionSweepLeavesReusedLeaderPIDAlone(t *testing.T) {
	t.Parallel()
	p, err := Start(t.Context(), Spec{Args: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	stale := p.Identity()
	if members, err := sessionMembers(stale.PID); err != nil || !slices.Equal(members, []int{stale.PID}) {
		t.Fatalf("session members = %v, %v; want [%d], nil", members, err, stale.PID)
	}
	stale.StartTime++
	if err := terminateSession(stale); err != nil {
		t.Fatal(err)
	}
	if live, err := Lookup(stale.PID); err != nil || live != p.Identity() {
		t.Fatalf("replacement leader = %+v, %v; want %+v, nil", live, err, p.Identity())
	}
}
