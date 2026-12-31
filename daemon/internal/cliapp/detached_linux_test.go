//go:build linux

package cliapp

import (
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxProcessIdentityBootIDAndAbstractControlSocket(t *testing.T) {
	bootID, err := linuxBootID()
	if err != nil || bootID == "" {
		t.Fatalf("linuxBootID = (%q, %v)", bootID, err)
	}
	selfInfo, err := linuxInspectLiveProcess(os.Getpid())
	if err != nil || !selfInfo.alive || selfInfo.uid != os.Geteuid() || selfInfo.startTicks <= 0 || selfInfo.exeIno == 0 {
		t.Fatalf("linuxInspectLiveProcess(self) = (%+v, %v)", selfInfo, err)
	}
	instID, err := newInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := linuxListenControl(t.Context(), instID)
	if err != nil {
		t.Fatalf("linuxListenControl failed: %v", err)
	}
	srv := startControlServer(controlServerConfig{
		listener:   ln,
		instanceID: instID,
		mode:       hostingModeDetached,
		pid:        os.Getpid(),
		uid:        os.Geteuid(),
		stateDir:   t.TempDir(),
		lockHeld:   func() bool { return true },
		peerCred:   linuxPeerCred,
	})
	t.Cleanup(srv.close)

	conn, err := linuxDialControl(t.Context(), instID)
	if err != nil {
		t.Fatalf("linuxDialControl failed: %v", err)
	}
	resp, err := callControlConn(conn, os.Geteuid(), os.Getpid(), linuxPeerCred, controlRequest{
		Command:    controlCmdInspect,
		InstanceID: instID,
	})
	if err != nil || !resp.OK || resp.InstanceID != instID || resp.PID != os.Getpid() {
		t.Fatalf("abstract socket inspect = (%+v, %v)", resp, err)
	}
}

func TestLinuxSetupForegroundFlagAndSocketpairHandshake(t *testing.T) {
	p, err := parsePairing(setupCommand, []string{"--server", "https://api.example", "--foreground"})
	if err != nil || !p.foreground {
		t.Fatalf("parsePairing --foreground on Linux = (%+v, %v), want foreground=true", p, err)
	}
	if _, badErr := parseDetachedChildArgs([]string{"--instance-id", "mc_wk_secret"}); badErr == nil {
		t.Fatal("parseDetachedChildArgs accepted secret argument")
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	pFile := os.NewFile(uintptr(fds[0]), "p")
	cFile := os.NewFile(uintptr(fds[1]), "c")
	pConn, err := net.FileConn(pFile)
	_ = pFile.Close()
	if err != nil {
		_ = cFile.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pConn.Close() })
	cConn, err := net.FileConn(cFile)
	_ = cFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cConn.Close() })

	instID, _ := newInstanceID()
	childErrCh := make(chan error, 1)
	go func() {
		childErrCh <- runChildHandshake(t.Context(), cConn, instID, os.Getpid(), 1234)
	}()
	if hsErr := runParentHandshake(t.Context(), pConn, instID, os.Getpid(), nil, nil); hsErr != nil {
		t.Fatalf("runParentHandshake over unix socketpair failed: %v", hsErr)
	}
	if cErr := <-childErrCh; cErr != nil {
		t.Fatalf("runChildHandshake over unix socketpair failed: %v", cErr)
	}
}
