//go:build linux || darwin

package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
)

type minimumPeer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	scenario string
	probes   *os.File
}

// The test binary doubles as a native launcher. Preserve the real argv until
// this entry, then put the reserved option behind the testing flag separator.
func init() { //nolint:gochecknoinits // The test harness parses flags before running any test.
	if len(os.Args) > 1 && filepath.Base(os.Args[0]) == "memoh-client" && os.Args[1] == "--minimum-release" {
		os.Args = append([]string{os.Args[0], "-test.run=^TestDaemonUpgradeHandoff$", "--"}, os.Args[1:]...)
	}
}

func (minimumPeer) GetIdentity(_ context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	return &linkv1.GetIdentityResponse{
		Identity:        &linkv1.Identity{InstallationId: "install", TenantId: "tenant", WorkspaceId: testWorkspace},
		ProtocolVersion: testProtocol, Capabilities: req.GetCapabilities(), MinimumRelease: 8,
	}, nil
}

// Exercise the Connect HTTP handler in-process, without opening a listener.
// Only a fingerprint of each probe returns to the parent over the test pipe.
func (p minimumPeer) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() { _ = req.Body.Close() }()
	proof := sha256.Sum256([]byte(req.Header.Get("Authorization")))
	if _, err := p.probes.Write(proof[:]); err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	if p.scenario == "--minimum-release" {
		w.WriteHeader(http.StatusUnauthorized)
		return w.Result(), nil
	}
	const name = "../bin/memoh-client"
	switch p.scenario {
	case "changed launcher":
		// Overwrite the existing launcher in place, keeping its inode and execute bit.
		if err := os.WriteFile(name, []byte("#!/bin/sh\nexit 33\n"), 0o600); err != nil {
			return nil, err
		}
	case "identical replacement":
		if err := os.Rename(name+".other", name); err != nil {
			return nil, err
		}
	}
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, p)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	mux.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestDaemonUpgradeHandoff(t *testing.T) {
	// Both sides of the handoff use the test binary, never a real updater.
	if filepath.Base(os.Args[0]) == "memoh-client" || filepath.Base(os.Args[0]) == "memoh-client-core" {
		http.DefaultTransport = minimumPeer{scenario: flag.Arg(0), probes: os.NewFile(3, "probes")}
		a := flag.Args()
		if flag.Arg(0) != "--minimum-release" {
			release.Build = "7"
			os.Exit(Run(a[1:], os.Stdout, os.Stderr))
		}
		if !slices.Equal(a, []string{
			"--minimum-release", "8", "daemon", "run", "--server", "https://example.invalid",
			"--workspace", testWorkspace, "--state-dir", "private state",
		}) {
			t.Fatal("unexpected restart arguments")
		}
		release.Build = "8"
		os.Exit(Run(a[2:], os.Stdout, os.Stderr))
	}
	for _, name := range []string{"successor", "changed launcher", "identical replacement", "project launcher", "standalone"} {
		t.Run(name, func(t *testing.T) { checkHandoff(t, name) })
	}
}

func checkHandoff(t *testing.T, name string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(privateStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	launcher, core := fixtureClient(t, root)
	if name == "identical replacement" {
		data, readErr := os.ReadFile(launcher)
		if readErr != nil {
			t.Fatal(readErr)
		}
		writeExecutableFixture(t, launcher+".other", data)
	}
	token := machineCredential(t)
	probes, report, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probes.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, core, "-test.run=^TestDaemonUpgradeHandoff$", "--", //nolint:gosec // G204: only the copy of this test binary in a private fixture.
		name, "daemon", "run", "--server", "https://example.invalid", "--workspace", testWorkspace, "--state-dir", "private state")
	if name != "standalone" {
		cmd.Args[0] = launcher
	}
	if name == "project launcher" {
		cmd.Args = append(cmd.Args, "--workdir", root)
	}
	cmd.Dir = filepath.Join(root, "project")
	if err = os.Mkdir(cmd.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "PATH=" + root}
	cmd.Stdin = credentialPipe(t, token)
	cmd.ExtraFiles = []*os.File{report}
	out, _ := cmd.CombinedOutput()
	_ = report.Close()
	if cmd.ProcessState == nil || strings.Contains(string(out), token) {
		t.Fatal("client did not start or disclosed the credential")
	}
	got, err := io.ReadAll(probes)
	proof := sha256.Sum256([]byte("Bearer " + token))
	count, exit := 1, clikit.ExitConfig
	if name == "successor" {
		count, exit = 2, clikit.ExitNoPerm
	} else if !strings.Contains(string(out), "update manually") {
		t.Fatal("missing manual update instructions")
	}
	if err != nil || !bytes.Equal(got, bytes.Repeat(proof[:], count)) || cmd.ProcessState.ExitCode() != exit {
		t.Fatalf("exit %d after %d probes; expected %d authenticated probes and exit %d", cmd.ProcessState.ExitCode(), len(got)/sha256.Size, count, exit)
	}
}

func TestLauncherMustBelongToTheRunningRelease(t *testing.T) {
	root, err := filepath.EvalSymlinks(privateStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	launcher, core := fixtureClient(t, root)
	if launcherFor(core, launcher, 7) != launcher || launcherFor(core, launcher, 0) != "" || launcherFor(core, launcher, 8) != "" {
		t.Fatal("core must match the installed release number")
	}
	if service.OutsideProject(launcher, root, "") || service.OutsideProject(launcher, "", root) {
		t.Fatal("launcher inside the project was accepted")
	}
	t.Chdir(root)
	if service.OutsideProject(launcher, "", "") {
		t.Fatal("launcher inside the default working directory was accepted")
	}
	alias := filepath.Join(root, "memoh")
	if err := os.Rename(launcher, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias, launcher); err != nil {
		t.Fatal(err)
	}
	if launcherFor(core, launcher, 7) != "" || launcherFor(core, alias, 7) != "" {
		t.Fatal("a symlink or tool alias cannot select the launcher")
	}
}

func fixtureClient(t *testing.T, root string) (string, string) {
	t.Helper()
	launcher := filepath.Join(root, "bin", "memoh-client")
	core := filepath.Join(root, "versions", "7", "memoh-client-core")
	for _, path := range []string{launcher, core} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	writeExecutableFixture(t, core, data)
	writeExecutableFixture(t, launcher, data)
	return launcher, core
}

func writeExecutableFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(0o700)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
}
