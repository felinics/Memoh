//go:build windows

package proc

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestTerminateReusedPIDWithRestrictedAccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		access   uint32
		staleErr error
	}{
		{"query only", windows.PROCESS_QUERY_LIMITED_INFORMATION, nil},
		{"query and wait", windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE, nil},
		{"cannot verify identity", windows.SYNCHRONIZE, windows.ERROR_ACCESS_DENIED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := heldForRecovery(t)
			id := p.Identity()
			// Restrict new opens to the specified owner rights. The original
			// creation handle can still observe the child independently.
			sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(A;;0x%x;;;OW)", tc.access))
			if err != nil {
				t.Fatal(err)
			}
			acl, _, err := sd.DACL()
			if err != nil {
				t.Fatal(err)
			}
			if err = windows.SetSecurityInfo(p.process, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
				t.Fatal(err)
			}

			stale := id
			stale.StartTime++
			if matched, err := Terminate(stale); !errors.Is(err, tc.staleErr) || matched {
				t.Fatalf("reused PID: matched = %t, error = %v, want false, %v", matched, err, tc.staleErr)
			}
			if _, err := Terminate(id); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("matching process: got %v, want access denied", err)
			}
			if state, err := windows.WaitForSingleObject(p.process, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
				t.Fatalf("restricted process did not survive: state = %d, error = %v", state, err)
			}
		})
	}
}

func TestTerminateRechecksIdentityAndWaitsForExit(t *testing.T) {
	t.Parallel()
	p := heldForRecovery(t)
	id := p.Identity()
	// Model a replacement between the initial query and the second open.
	stale := id
	stale.StartTime++
	if matched, err := terminateIfMatching(p.process, stale); err != nil || matched {
		t.Fatalf("replacement: matched = %t, error = %v", matched, err)
	}

	// Keep the process object addressable after the reaper closes its handles.
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(id.PID))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if matched, err := Terminate(id); err != nil || !matched {
		t.Fatalf("matching process: matched = %t, error = %v", matched, err)
	}
	if state, err := windows.WaitForSingleObject(h, 0); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("returned before exit: state = %d, error = %v", state, err)
	}
	if matched, err := Terminate(id); err != nil || matched {
		t.Fatalf("already exited: matched = %t, error = %v", matched, err)
	}
}

func TestTerminateDistinguishesExitRaceFromAccessDenied(t *testing.T) {
	t.Parallel()
	p := heldForRecovery(t)
	pid := p.Identity().PID
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	// This handle denies termination both before and after the child exits.
	if _, err = terminateAndWait(h, pid); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("live process: got %v, want access denied", err)
	}
	if err = p.Kill(); err != nil {
		t.Fatal(err)
	}
	if matched, err := terminateAndWait(h, pid); err != nil || matched {
		t.Fatalf("exit before termination: matched = %t, error = %v", matched, err)
	}
}

func heldForRecovery(t *testing.T) *Process {
	t.Helper()
	p, err := Start(t.Context(), Spec{Args: []string{os.Args[0], "-test.run=^$"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	return p
}
