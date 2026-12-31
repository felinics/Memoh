//go:build linux

package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	json "encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

const (
	e2eTrailerPrefix   = "\nMEMOH_DETACHED_E2E:"
	e2eCAFileName      = ".e2e-ca.pem"
	e2eBehaviorOK      = "ok"
	e2eBehaviorFail    = "fail_start"
	e2eBehaviorHold    = "hold_no_receipt"
	e2eInstallDummySHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type e2eLinkServer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	minimumRelease uint64
	workspaceID    string
	mu             sync.Mutex
	identified     []uint64
	connected      atomic.Int32
}

func (s *e2eLinkServer) GetIdentity(_ context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	s.mu.Lock()
	s.identified = append(s.identified, req.GetClientRelease())
	s.mu.Unlock()
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
		Capabilities:    req.GetCapabilities(),
		MinimumRelease:  s.minimumRelease,
		Identity: &linkv1.Identity{
			WorkspaceId:    s.workspaceID,
			TenantId:       testTeamID,
			InstallationId: "inst_e2e_detached",
		},
	}, nil
}

func (s *e2eLinkServer) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	msg, err := stream.Receive()
	if err != nil {
		return err
	}
	handshake := msg.GetHandshake()
	if handshake == nil {
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "expected handshake")
	}
	welcome := &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_Welcome{
			Welcome: &linkv1.Welcome{
				StartSequence:   1,
				Epoch:           1,
				ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
				Capabilities:    handshake.GetCapabilities(),
				Identity: &linkv1.Identity{
					WorkspaceId:    s.workspaceID,
					TenantId:       testTeamID,
					InstallationId: "inst_e2e_detached",
				},
			},
		},
	}
	if err = stream.Send(welcome); err != nil {
		return err
	}
	s.connected.Add(1)
	for {
		if _, rErr := stream.Receive(); rErr != nil {
			return rErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func RunLinuxDetachedE2EMain() (int, bool) {
	version, behavior, ok := readSelfE2ESpec()
	if !ok {
		return 0, false
	}
	clientversion.Build = version
	defaultProbeUserManager = func(context.Context, string) userManagerProbeResult {
		return userManagerProbeResult{
			status:        userManagerUnavailable,
			reason:        "no_systemd_pid1",
			unitOwnership: unitAbsent,
		}
	}
	installE2ETestCAIfPresent()
	return dispatchE2EHelper(os.Args[1:], behavior), true
}

func dispatchE2EHelper(args []string, behavior string) int {
	if len(args) == 0 {
		return clikit.ExitUsage
	}
	switch args[0] {
	case "version":
		if len(args) == 2 && args[1] == jsonFlag {
			return printVersion([]string{jsonFlag}, os.Stdout, os.Stderr)
		}
		return printVersion(nil, os.Stdout, os.Stderr)
	case detachedRunCommand:
		if behavior == e2eBehaviorFail {
			return clikit.ExitFailure
		}
		if behavior == e2eBehaviorHold {
			return runE2EHoldNoReceiptChild(args[1:])
		}
		return runDetachedChild(args[1:], os.Stderr)
	case updateCommand:
		return runUpdateCommand(args[1:], os.Stderr)
	default:
		return clikit.ExitUsage
	}
}

func readSelfE2ESpec() (string, string, bool) {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", "", false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return "", "", false
	}
	tailLen := min(info.Size(), int64(256))
	buf := make([]byte, tailLen)
	if _, err = f.ReadAt(buf, info.Size()-tailLen); err != nil {
		return "", "", false
	}
	_, after, found := bytes.CutLast(buf, []byte(e2eTrailerPrefix))
	if !found {
		return "", "", false
	}
	rest := string(after)
	line, _, _ := strings.Cut(rest, "\n")
	version, behavior, hasSep := strings.Cut(strings.TrimSpace(line), ":")
	if !hasSep || version == "" || behavior == "" {
		return "", "", false
	}
	return version, behavior, true
}

func installE2ETestCAIfPresent() {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return
	}
	caPath := filepath.Join(filepath.Dir(serviceDir), e2eCAFileName)
	raw, err := os.ReadFile(caPath)
	if err != nil {
		return
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(raw) {
		return
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	cloned := base.Clone()
	cloned.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	http.DefaultTransport = cloned
}

func runE2EHoldNoReceiptChild(args []string) int {
	instanceID, err := parseDetachedChildArgs(args)
	if err != nil {
		return clikit.ExitUsage
	}
	native := installedExecutable()
	if native == "" {
		return clikit.ExitConfig
	}
	handshakeConn, err := inheritDetachedHandshakeConn()
	if err != nil {
		return clikit.ExitConfig
	}
	defer func() { _ = handshakeConn.Close() }()

	ctx, stop := foregroundSignalContext()
	defer stop()
	cfg, serviceDir, err := loadDetachedChildConfig(ctx, native, instanceID)
	if err != nil {
		return clikit.ExitConfig
	}
	if err = os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return clikit.ExitFailure
	}
	lock, err := statelock.Acquire(cfg.stateDir)
	if err != nil {
		return clikit.ExitConfig
	}
	defer func() { _ = lock.Release() }()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	srv, procRec, err := publishHostedProcess(runCtx, serviceDir, instanceID, hostingModeDetached, cfg.stateDir, lock, updatePolicyAuto, cancelRun)
	if err != nil {
		return clikit.ExitFailure
	}
	defer srv.close()

	if _, err = runChildHandshakeWithCommit(runCtx, handshakeConn, instanceID, procRec.PID, procRec.StartTicks); err != nil {
		cleanupProcessRecord(serviceDir, instanceID)
		return clikit.ExitFailure
	}
	_ = handshakeConn.Close()
	// Intentionally withhold health-receipt.json while staying live and responsive
	// to authenticated cooperative stop on the control socket.
	<-runCtx.Done()
	return clikit.ExitOK
}

func buildE2EBinary(t *testing.T, dstPath, version, behavior string) ([]byte, string) {
	t.Helper()
	selfData, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatalf("read /proc/self/exe: %v", err)
	}
	trailer := []byte(e2eTrailerPrefix + version + ":" + behavior + "\n")
	combined := make([]byte, 0, len(selfData)+len(trailer))
	combined = append(combined, selfData...)
	combined = append(combined, trailer...)
	writeE2EExecFile(t, dstPath, combined)
	sum := sha256.Sum256(combined)
	return combined, hex.EncodeToString(sum[:])
}

func writeE2EExecFile(t *testing.T, dstPath string, data []byte) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(dstPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	base := filepath.Base(dstPath)
	tmpName := "." + base + ".tmp"
	_ = root.Remove(tmpName)
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(0o700)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(tmpName, base)
	}
	if err != nil {
		_ = root.Remove(tmpName)
		t.Fatal(err)
	}
}

func startE2EReleaseServer(t *testing.T, serviceDir, version, platform string, binData []byte, binSHA string) *httptest.Server {
	t.Helper()
	_, relNum, err := clientdist.ValidateVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := make(map[string]clientdist.Artifact, 6)
	for _, p := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"} {
		suffix := ""
		if strings.HasPrefix(p, "windows-") {
			suffix = ".exe"
		}
		fileName := clientdist.ProductName + "-" + version + "-" + p + suffix
		if p == platform {
			artifacts[p] = clientdist.Artifact{File: fileName, Size: int64(len(binData)), SHA256: binSHA}
		} else {
			artifacts[p] = clientdist.Artifact{File: fileName, Size: 1024, SHA256: e2eInstallDummySHA}
		}
	}
	manifest := clientdist.Manifest{
		Schema:        clientdist.SchemaVersion,
		Product:       clientdist.ProductName,
		Channel:       clientdist.ChannelStable,
		Version:       version,
		ClientRelease: strconv.FormatUint(relNum, 10),
		Commit:        strings.Repeat("a", 40),
		Artifacts:     artifacts,
		Installers: clientdist.Installers{
			POSIX:      clientdist.Artifact{File: "install-" + version + ".sh", Size: 64, SHA256: e2eInstallDummySHA},
			PowerShell: clientdist.Artifact{File: "install-" + version + ".ps1", Size: 64, SHA256: e2eInstallDummySHA},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	targetFile := artifacts[platform].File
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cli/latest.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(manifestBytes)
		case "/cli/" + targetFile:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(binData)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caPath := filepath.Join(filepath.Dir(serviceDir), e2eCAFileName)
	if err = os.MkdirAll(filepath.Dir(caPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	prevTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prevTransport })
	installE2ETestCAIfPresent()
	return srv
}

func setupDetachedE2EWorkspace(t *testing.T, v1Version, v2Version, v2Behavior string, minRelease uint64) (
	string, string, registration, *e2eLinkServer, string, []byte,
) {
	t.Helper()
	prevProbe := defaultProbeUserManager
	defaultProbeUserManager = func(context.Context, string) userManagerProbeResult {
		return userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent}
	}
	t.Cleanup(func() { defaultProbeUserManager = prevProbe })

	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	binDir := filepath.Join(home, ".local", "bin")
	cfgHome := filepath.Join(home, ".config")
	stateHome := filepath.Join(home, ".local", "state")
	for _, d := range []string{home, project, binDir, cfgHome, stateHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv(selfupdate.NoAutoUpdateEnv, "")

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(binDir, "memoh")
	v1Data, _ := buildE2EBinary(t, launcher, v1Version, e2eBehaviorOK)
	v2Stage := filepath.Join(base, "v2-memoh")
	v2Data, v2SHA := buildE2EBinary(t, v2Stage, v2Version, v2Behavior)

	platform, _, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	relSrv := startE2EReleaseServer(t, serviceDir, v2Version, platform, v2Data, v2SHA)

	linkHandler := &e2eLinkServer{minimumRelease: minRelease, workspaceID: testWorkspace}
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, linkHandler)
	iamv1connect.RegisterNativeSessionServiceHandler(rpc, &detachedFakeIAMServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	linkSrv := httptest.NewServer(mux)
	t.Cleanup(linkSrv.Close)

	reg := registration{
		Server:    linkSrv.URL,
		Connector: linkSrv.URL,
		Workspace: testWorkspace,
		Workdir:   project,
	}
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.write(reg); err != nil {
		local.close()
		t.Fatal(err)
	}
	inst := selfupdate.Installation{
		Schema:     1,
		Source:     selfupdate.SourceOSSHTTPS,
		BaseURL:    relSrv.URL + "/cli",
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     launcher,
		AutoUpdate: true,
	}
	if err = selfupdate.Save(local.root, inst); err != nil {
		local.close()
		t.Fatal(err)
	}
	local.close()
	seedTestOwnerLinkBinding(t, serviceDir, linkSrv.URL, testWorkspace, "wcr_detached_e2e")

	return serviceDir, launcher, reg, linkHandler, v2SHA, v1Data
}

func stopDetachedE2ECleanup(t *testing.T, launcher, serviceDir string) {
	t.Helper()
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		return
	}
	defer local.close()
	_ = local.linuxStop(t.Context(), io.Discard)
}

func TestLinuxDetachedSelfUpdateEndToEndSuccess(t *testing.T) {
	const (
		v1Version = "1.0.0"
		v2Version = "1.0.1"
	)
	_, v2Release, _ := clientdist.ValidateVersion(v2Version)
	serviceDir, launcher, reg, linkHandler, v2SHA, _ := setupDetachedE2EWorkspace(
		t, v1Version, v2Version, e2eBehaviorOK, v2Release,
	)
	t.Cleanup(func() { stopDetachedE2ECleanup(t, launcher, serviceDir) })

	origRegBytes, err := os.ReadFile(filepath.Join(serviceDir, registrationFile))
	if err != nil {
		t.Fatal(err)
	}
	origOwnerBytes, err := os.ReadFile(ownerauth.StateFilePath(serviceDir))
	if err != nil {
		t.Fatal(err)
	}

	// Launch v1 detached daemon; release G immediately so the detached updater can acquire G during handoff.
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.launchDetached(t.Context(), reg); err != nil {
		local.close()
		t.Fatalf("launchDetached v1 failed: %v", err)
	}
	oldHost, _, _ := readHostingRecord(local.root)
	oldProc, _, _ := readProcessRecord(local.root)
	local.close()

	// Wait for the detached self-update pipeline to complete end-to-end and bring v2 online.
	deadline := time.Now().Add(30 * time.Second)
	var finalState selfupdate.State
	for time.Now().Before(deadline) {
		ro, roErr := openLinuxStatusInstallation(launcher)
		if roErr == nil {
			st, stErr := selfupdate.LoadState(ro.root)
			ro.close()
			if stErr == nil && st.State == selfupdate.StateHealthy && st.CurrentVersion == v2Version && linkHandler.connected.Load() > 0 {
				finalState = st
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if finalState.State != selfupdate.StateHealthy || finalState.CurrentVersion != v2Version {
		t.Fatalf("detached self-update did not reach healthy %s: got %+v (connected=%d)", v2Version, finalState, linkHandler.connected.Load())
	}

	// Verify single workspace lock holder, new instance identity, healthy status, and untouched registration/credentials.
	ro, err := openLinuxStatusInstallation(launcher)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.close()
	newHost, hasHost, err := readHostingRecord(ro.root)
	if err != nil || !hasHost || newHost.InstanceID == oldHost.InstanceID || newHost.Mode != hostingModeDetached || newHost.Phase != hostingPhaseReady {
		t.Fatalf("post-update hosting.json = (%+v, ok=%t, err=%v), old=%+v", newHost, hasHost, err, oldHost)
	}
	newProc, hasProc, err := readProcessRecord(ro.root)
	if err != nil || !hasProc || newProc.InstanceID != newHost.InstanceID || newProc.PID == oldProc.PID {
		t.Fatalf("post-update process.json = (%+v, ok=%t, err=%v), old=%+v", newProc, hasProc, err, oldProc)
	}
	report, _, err := ro.linuxStatusReport(t.Context(), os.LookupEnv)
	if err != nil || report.Service != "running" || report.Mode != "detached" || report.AutoStart || report.UpdatePolicy != "auto" {
		t.Fatalf("post-update status = (%+v, err=%v)", report, err)
	}
	gotDigest, err := fileSHA256Hex(launcher)
	if err != nil || gotDigest != v2SHA {
		t.Fatalf("post-update launcher digest = (%q, %v), want %q", gotDigest, err, v2SHA)
	}
	wsDir, _ := canonicalWorkspaceStateDir(serviceDir, reg.Workspace)
	if _, lockErr := statelock.Acquire(wsDir); !errors.Is(lockErr, statelock.ErrHeld) {
		t.Fatalf("workspace lock W must be held by single live v2 daemon, got %v", lockErr)
	}
	afterReg, _ := os.ReadFile(filepath.Join(serviceDir, registrationFile))
	afterOwner, _ := os.ReadFile(ownerauth.StateFilePath(serviceDir))
	if !bytes.Equal(afterReg, origRegBytes) || !bytes.Equal(afterOwner, origOwnerBytes) {
		t.Fatal("registration or owner state file was mutated during detached self-update")
	}
}

func TestLinuxDetachedSelfUpdateFailedCandidateRollsBackAndRejectsVersion(t *testing.T) {
	t.Run("startup crash rolls back to v1 and records rejected version without restart loop", func(t *testing.T) {
		const (
			v1Version = "1.0.0"
			v2Version = "1.0.1"
		)
		_, v2Release, _ := clientdist.ValidateVersion(v2Version)
		serviceDir, launcher, reg, _, _, v1Data := setupDetachedE2EWorkspace(
			t, v1Version, v2Version, e2eBehaviorFail, v2Release,
		)
		t.Cleanup(func() { stopDetachedE2ECleanup(t, launcher, serviceDir) })
		origRegBytes, err := os.ReadFile(filepath.Join(serviceDir, registrationFile))
		if err != nil {
			t.Fatal(err)
		}
		origOwnerBytes, err := os.ReadFile(ownerauth.StateFilePath(serviceDir))
		if err != nil {
			t.Fatal(err)
		}
		v1Sum := sha256.Sum256(v1Data)
		v1SHA := hex.EncodeToString(v1Sum[:])

		local, err := openInstallation(launcher, serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		if err = local.launchDetached(t.Context(), reg); err != nil {
			local.close()
			t.Fatalf("launchDetached v1 failed: %v", err)
		}
		local.close()

		deadline := time.Now().Add(30 * time.Second)
		var st selfupdate.State
		for time.Now().Before(deadline) {
			ro, roErr := openLinuxStatusInstallation(launcher)
			if roErr == nil {
				loaded, lErr := selfupdate.LoadState(ro.root)
				ro.close()
				if lErr == nil && loaded.State == selfupdate.StateBackoff && loaded.RejectedVersion == v2Version {
					st = loaded
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if st.State != selfupdate.StateBackoff || st.RejectedVersion != v2Version || st.CurrentVersion != v1Version {
			t.Fatalf("expected rollback backoff with RejectedVersion=%s CurrentVersion=%s, got %+v", v2Version, v1Version, st)
		}
		gotDigest, err := fileSHA256Hex(launcher)
		if err != nil || gotDigest != v1SHA {
			t.Fatalf("launcher digest after rollback = (%q, %v), want v1 %q", gotDigest, err, v1SHA)
		}
		ro, err := openLinuxStatusInstallation(launcher)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.close()
		report, _, err := ro.linuxStatusReport(t.Context(), os.LookupEnv)
		if err != nil || report.Service != "running" || report.Mode != "detached" {
			t.Fatalf("restored v1 status = (%+v, err=%v), want running detached", report, err)
		}
		restoredProc, _, _ := readProcessRecord(ro.root)
		// Confirm no infinite restart loop occurs once backoff + RejectedVersion are loaded.
		time.Sleep(500 * time.Millisecond)
		laterProc, _, _ := readProcessRecord(ro.root)
		if laterProc.PID != restoredProc.PID || laterProc.InstanceID != restoredProc.InstanceID {
			t.Fatalf("restored v1 entered restart loop: before=%+v after=%+v", restoredProc, laterProc)
		}
		afterReg, _ := os.ReadFile(filepath.Join(serviceDir, registrationFile))
		afterOwner, _ := os.ReadFile(ownerauth.StateFilePath(serviceDir))
		if !bytes.Equal(afterReg, origRegBytes) || !bytes.Equal(afterOwner, origOwnerBytes) {
			t.Fatal("registration or owner state file mutated during rollback")
		}
	})

	t.Run("BeforeRollback cooperatively stops live candidate holding W before restoring v1", func(t *testing.T) {
		const (
			v1Version = "1.0.0"
			v2Version = "1.0.1"
		)
		serviceDir, launcher, reg, _, _, v1Data := setupDetachedE2EWorkspace(
			t, v1Version, v2Version, e2eBehaviorHold, 0,
		)
		t.Cleanup(func() { stopDetachedE2ECleanup(t, launcher, serviceDir) })
		wsDir, _ := canonicalWorkspaceStateDir(serviceDir, reg.Workspace)

		// Stage a v2 hold_no_receipt binary into launcher and launch it via detachedUpdateDriver.ActivateService.
		baseDir := filepath.Dir(filepath.Dir(launcher))
		v2Path := filepath.Join(baseDir, "v2-hold")
		v2Data, _ := buildE2EBinary(t, v2Path, v2Version, e2eBehaviorHold)
		writeE2EExecFile(t, launcher, v2Data)

		local, err := openInstallation(launcher, serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		defer local.close()

		oldInstID, _ := newInstanceID()
		txID := selfupdate.NewTransactionID()
		txDir := selfupdate.TxDir(serviceDir, txID)
		if err = os.MkdirAll(txDir, 0o700); err != nil {
			t.Fatal(err)
		}
		inst, _, err := selfupdate.Load(local.root)
		if err != nil {
			t.Fatal(err)
		}
		tx := selfupdate.Transaction{
			Schema:             1,
			ID:                 txID,
			Phase:              selfupdate.PhaseRestarting,
			FromVersion:        v1Version,
			TargetVersion:      v2Version,
			TargetRelease:      "1000000000001",
			DetachedInstanceID: oldInstID,
			Installation:       inst,
		}
		if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
			t.Fatal(err)
		}

		driver := newDetachedUpdateDriverForUpdater(local, os.LookupEnv)
		driver.reg = reg
		driver.tx = tx
		driver.stateDir = wsDir

		if err = driver.ActivateService(t.Context(), inst, launcher, launcher); err != nil {
			t.Fatalf("ActivateService(v2 hold_no_receipt) failed: %v", err)
		}
		if driver.candidate == nil || driver.candidateHost == nil {
			t.Fatal("expected driver to capture live candidate record")
		}
		if st, _, _, lErr := probeWorkspaceLock(wsDir); lErr != nil || st != lockProbeHeld {
			t.Fatalf("candidate did not hold W before rollback: state=%v err=%v", st, lErr)
		}

		// BeforeRollback must cooperatively stop the live candidate via control socket and wait until W is free.
		if err = driver.BeforeRollback(t.Context(), tx); err != nil {
			t.Fatalf("BeforeRollback failed to stop live candidate: %v", err)
		}
		if !driver.restoring {
			t.Fatal("BeforeRollback did not mark driver.restoring = true")
		}
		if st, _, _, lErr := probeWorkspaceLock(wsDir); lErr != nil || st != lockProbeFree {
			t.Fatalf("workspace lock W remained held after BeforeRollback: state=%v err=%v", st, lErr)
		}

		// Restore v1 binary and verify restoring ActivateService brings v1 up cleanly without writing a target receipt.
		writeE2EExecFile(t, launcher, v1Data)
		tx.Phase = selfupdate.PhaseRolledBack
		if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
			t.Fatal(err)
		}
		if err = driver.ActivateService(t.Context(), inst, launcher, launcher); err != nil {
			t.Fatalf("restoring ActivateService(v1) failed: %v", err)
		}
		if selfupdate.VerifyHealthReceipt(txDir, txID, v2Version) {
			t.Fatal("restored v1 unexpectedly wrote target health receipt")
		}
	})
}
