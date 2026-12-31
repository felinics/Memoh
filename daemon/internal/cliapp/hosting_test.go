package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

type linuxHostingFixture struct {
	local      *installation
	base       string
	project    string
	serviceDir string
	launcher   string
	bootID     string
	uid        int

	mu           sync.Mutex
	probeResult  userManagerProbeResult
	liveProcs    map[int]liveProcessInfo
	ctrlAddrs    map[string]string
	peerOverride func(net.Conn) (peerCredentials, error)
	manageCalls  int
	detachedRuns int
	fgRuns       int
}

type requiredVersionServer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	minimum uint64
}

type stubHandoffDriver struct {
	cleanupCalled  bool
	activateCalled bool
}

func (s requiredVersionServer) GetIdentity(_ context.Context, _ *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
		MinimumRelease:  s.minimum,
		Identity: &linkv1.Identity{
			WorkspaceId:    testWorkspace,
			TenantId:       testTeamID,
			InstallationId: "inst_req",
		},
	}, nil
}

func (d *stubHandoffDriver) StartUpdater(context.Context, selfupdate.Transaction, string) error {
	return nil
}

func (d *stubHandoffDriver) WaitOldExit(context.Context, int) error { return nil }

func (d *stubHandoffDriver) ActivateService(context.Context, selfupdate.Installation, string, string) error {
	d.activateCalled = true
	return nil
}

func (d *stubHandoffDriver) CleanupUpdater(context.Context, string) error {
	d.cleanupCalled = true
	return nil
}

func writeTestExecFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // G302: owner-only test executable in private temp dir.
		t.Fatal(err)
	}
}

func newLinuxHostingFixture(t *testing.T) *linuxHostingFixture {
	t.Helper()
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
	t.Setenv("AppData", filepath.Join(home, "AppData"))
	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}

	launcher := filepath.Join(binDir, "memoh"+exeSuffix)
	writeTestExecFile(t, launcher, []byte("native-bin"))
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	local.confirm = func(context.Context, replacementSummary) error { return nonInteractiveConfirmationError() }
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	if !usesCredentialFile() {
		local.inspectVault = func(context.Context) (vault.Inventory, error) { return vault.Inventory{}, nil }
	}
	t.Cleanup(local.close)

	uid := os.Geteuid()
	if uid <= 0 {
		uid = 1000
	}
	f := &linuxHostingFixture{
		local:       local,
		base:        base,
		project:     project,
		serviceDir:  serviceDir,
		launcher:    launcher,
		bootID:      "boot-1111-2222-3333-4444",
		uid:         uid,
		probeResult: userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent},
		liveProcs:   make(map[int]liveProcessInfo),
		ctrlAddrs:   make(map[string]string),
	}
	local.hosting = hostingOps{
		nonSystemd: true,
		currentUID: func() int { return f.uid },
		bootID:     func() (string, error) { return f.bootID, nil },
		probe: func(context.Context, string) userManagerProbeResult {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.probeResult
		},
		inspectProc: func(pid int) (liveProcessInfo, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			info, ok := f.liveProcs[pid]
			if !ok {
				return liveProcessInfo{alive: false, pid: pid}, nil
			}
			return info, nil
		},
		probeLock: probeWorkspaceLock,
		dialControl: func(ctx context.Context, instanceID string) (net.Conn, error) {
			f.mu.Lock()
			addr := f.ctrlAddrs[instanceID]
			f.mu.Unlock()
			if addr == "" {
				return nil, errControlUnreachable
			}
			var d net.Dialer
			d.Timeout = controlSocketTimeout
			return d.DialContext(ctx, "tcp", addr)
		},
		peerCred: func(conn net.Conn) (peerCredentials, error) {
			f.mu.Lock()
			fn := f.peerOverride
			f.mu.Unlock()
			if fn != nil {
				return fn(conn)
			}
			return peerCredentials{uid: f.uid, pid: os.Getpid()}, nil
		},
		stopWaitTimeout:  2 * time.Second,
		stopPollInterval: 10 * time.Millisecond,
	}
	return f
}

func (f *linuxHostingFixture) setProbe(res userManagerProbeResult) {
	f.mu.Lock()
	f.probeResult = res
	f.mu.Unlock()
}

func (f *linuxHostingFixture) startFakeHostedDaemon(t *testing.T, r registration, mode hostingMode, instanceID string, pid int, startTicks int64, exeDev, exeIno uint64) func() {
	t.Helper()
	wsDir, err := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wLock, err := statelock.Acquire(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(wsDir, statelock.FileName)
	lockInfo, err := os.Lstat(lockPath)
	if err != nil {
		_ = wLock.Release()
		t.Fatal(err)
	}
	lockDev, lockIno, _ := fileDevIno(lockInfo)

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		_ = wLock.Release()
		t.Fatal(err)
	}
	var stopOnce sync.Once
	var srv *controlServer
	releaseAll := func() {
		stopOnce.Do(func() {
			f.mu.Lock()
			delete(f.liveProcs, pid)
			delete(f.ctrlAddrs, instanceID)
			f.mu.Unlock()
			_ = wLock.Release()
			if srv != nil {
				go srv.close()
			}
		})
	}
	srv = startControlServer(controlServerConfig{
		listener:   ln,
		instanceID: instanceID,
		mode:       mode,
		pid:        pid,
		uid:        f.uid,
		stateDir:   wsDir,
		lockHeld: func() bool {
			info, statErr := os.Lstat(lockPath)
			return statErr == nil && wLock.Matches(info)
		},
		peerCred: func(net.Conn) (peerCredentials, error) {
			return peerCredentials{uid: f.uid, pid: os.Getpid()}, nil
		},
		onStop: releaseAll,
	})
	t.Cleanup(func() {
		releaseAll()
		srv.close()
	})

	f.mu.Lock()
	f.liveProcs[pid] = liveProcessInfo{
		alive:      true,
		uid:        f.uid,
		pid:        pid,
		startTicks: startTicks,
		exeDev:     exeDev,
		exeIno:     exeIno,
	}
	f.ctrlAddrs[instanceID] = ln.Addr().String()
	f.peerOverride = func(net.Conn) (peerCredentials, error) {
		return peerCredentials{uid: f.uid, pid: pid}, nil
	}
	f.mu.Unlock()

	hostRec := hostingRecord{
		Schema:     runtimeRecordSchema,
		Mode:       mode,
		Workspace:  r.Workspace,
		Connector:  r.Connector,
		Workdir:    r.Workdir,
		Launcher:   f.launcher,
		Phase:      hostingPhaseReady,
		InstanceID: instanceID,
	}
	if err = writeHostingRecord(f.local.root, hostRec); err != nil {
		t.Fatal(err)
	}
	procRec := processRecord{
		Schema:     runtimeRecordSchema,
		InstanceID: instanceID,
		Mode:       mode,
		UID:        f.uid,
		PID:        pid,
		BootID:     f.bootID,
		StartTicks: startTicks,
		ExeDev:     exeDev,
		ExeIno:     exeIno,
		StateDir:   wsDir,
		LockDev:    lockDev,
		LockIno:    lockIno,
	}
	if err = writeProcessRecord(f.local.root, procRec); err != nil {
		t.Fatal(err)
	}
	return releaseAll
}

func TestLinuxSetupModeSelectionAndNoFallback(t *testing.T) {
	t.Run("explicit unavailable selects detached once without writing unit", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		f.setProbe(userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent})
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, false)
		var savedToken string
		f.local.check = func(context.Context) error { return nil }
		f.local.save = func(_ vault.Target, _ context.Context, tok string) error { savedToken = tok; return nil }
		f.local.load = func(vault.Target, context.Context) (string, error) { return savedToken, nil }
		f.local.manage = func(service.Command, context.Context, string, io.Writer) error {
			f.manageCalls++
			return errors.New("systemd manage must not be called in detached mode")
		}
		f.local.hosting.startDetached = func(_ context.Context, inst *installation, r registration, instanceID, wsDir string) error {
			f.detachedRuns++
			hostRec := hostingRecord{
				Schema: runtimeRecordSchema, Mode: hostingModeDetached,
				Workspace: r.Workspace, Connector: r.Connector, Workdir: r.Workdir,
				Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: instanceID,
			}
			if err := writeHostingRecord(inst.root, hostRec); err != nil {
				return err
			}
			// Confirm online separately from handshake ready.
			if confirm := setupConfirmation(config{stateDir: wsDir, workspaceID: r.Workspace, server: r.Connector}); confirm != nil {
				confirm()
			}
			return nil
		}
		p := pairing{server: srv.URL, connector: "https://connector.example", name: "linux-box", workdir: f.project}
		rawCode := enrollmentToken(t)
		var out bytes.Buffer
		if err := f.local.setup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &out); err != nil {
			t.Fatalf("detached setup failed: %v", err)
		}
		if f.manageCalls != 0 || f.detachedRuns != 1 || svc.calls.Load() != 1 {
			t.Fatalf("manage=%d detached=%d redeem=%d, want 0/1/1", f.manageCalls, f.detachedRuns, svc.calls.Load())
		}
		if _, statErr := os.Lstat(filepath.Join(f.base, "home", ".config", "systemd", "user", "memohd.service")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("detached mode wrote systemd unit: %v", statErr)
		}
		hostRec, ok, err := readHostingRecord(f.local.root)
		if err != nil || !ok || hostRec.Mode != hostingModeDetached || hostRec.Phase != hostingPhaseReady {
			t.Fatalf("hosting.json = (%+v, ok=%t, err=%v), want detached ready", hostRec, ok, err)
		}
		text := out.String()
		if !strings.Contains(text, "Detached") || !strings.Contains(text, "Disabled") || !strings.Contains(text, "Automatic") {
			t.Fatalf("setup output missing detached mode notice: %q", text)
		}
		if strings.Contains(text, rawCode) || strings.Contains(text, savedToken) {
			t.Fatal("setup output leaked secret material")
		}
	})

	t.Run("probe error unknown foreign or owned unit never falls back and never consumes token", func(t *testing.T) {
		cases := []struct {
			name  string
			probe userManagerProbeResult
		}{
			{"manager error", userManagerProbeResult{status: userManagerError, reason: "systemctl_permission_denied", unitOwnership: unitAbsent}},
			{"manager unknown", userManagerProbeResult{status: userManagerUnknown, reason: "systemctl_unrecognized_error", unitOwnership: unitAbsent}},
			{"unavailable with foreign unit", userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitForeign}},
			{"unavailable with owned unit", userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitOwned}},
			{"available with owned unit", userManagerProbeResult{status: userManagerAvailable, reason: "available", unitOwnership: unitOwned}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newLinuxHostingFixture(t)
				f.setProbe(tc.probe)
				svc := &fakePairingServer{}
				srv := enrollmentServer(t, svc, false)
				f.local.check = func(context.Context) error { return nil }
				f.local.hosting.startDetached = func(context.Context, *installation, registration, string, string) error {
					f.detachedRuns++
					return nil
				}
				rawCode := enrollmentToken(t)
				stdin := credentialPipe(t, rawCode+"\n")
				p := pairing{server: srv.URL, connector: "https://connector.example", name: "linux-box", workdir: f.project}
				if err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard); err == nil {
					t.Fatalf("setup succeeded for %s, want failure", tc.name)
				}
				unread, readErr := io.ReadAll(stdin)
				if readErr != nil || string(unread) != rawCode+"\n" {
					t.Fatalf("setup consumed stdin on precheck failure: err=%v unread=%q", readErr, string(unread))
				}
				if svc.calls.Load() != 0 || f.detachedRuns != 0 {
					t.Fatalf("redeem=%d detached=%d, want 0/0", svc.calls.Load(), f.detachedRuns)
				}
			})
		}
	})

	t.Run("systemd activation error never falls back to detached", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		f.setProbe(userManagerProbeResult{status: userManagerAvailable, reason: "available", unitOwnership: unitAbsent})
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, false)
		var savedToken string
		f.local.check = func(context.Context) error { return nil }
		f.local.save = func(_ vault.Target, _ context.Context, tok string) error { savedToken = tok; return nil }
		f.local.load = func(vault.Target, context.Context) (string, error) { return savedToken, nil }
		calls := 0
		f.local.manage = func(service.Command, context.Context, string, io.Writer) error {
			calls++
			if calls == 1 {
				return nil // preflight passes
			}
			return errors.New("systemd user manager operation failed")
		}
		f.local.hosting.startDetached = func(context.Context, *installation, registration, string, string) error {
			f.detachedRuns++
			return nil
		}
		p := pairing{server: srv.URL, connector: "https://connector.example", name: "linux-box", workdir: f.project}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
			t.Fatal("expected setup to fail when systemd activation fails")
		}
		if f.detachedRuns != 0 || svc.calls.Load() != 1 {
			t.Fatalf("detachedRuns=%d redeem=%d, want 0/1 (no fallback)", f.detachedRuns, svc.calls.Load())
		}
	})

	t.Run("foreground setup redeems once without systemd and runs foreground callback", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		f.setProbe(userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent})
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, false)
		var savedToken string
		f.local.check = func(context.Context) error { return nil }
		f.local.save = func(_ vault.Target, _ context.Context, tok string) error { savedToken = tok; return nil }
		f.local.load = func(vault.Target, context.Context) (string, error) { return savedToken, nil }
		f.local.manage = func(service.Command, context.Context, string, io.Writer) error {
			f.manageCalls++
			return errors.New("manage must not run for foreground")
		}
		var gotCfg config
		var gotInstance string
		f.local.hosting.runForeground = func(_ context.Context, _ *installation, _ registration, cfg config, instanceID string, _ io.Writer, _ func(string) (string, bool)) error {
			f.fgRuns++
			gotCfg = cfg
			gotInstance = instanceID
			return nil
		}
		p := pairing{server: srv.URL, connector: "https://connector.example", name: "fg-box", workdir: f.project, foreground: true}
		var out bytes.Buffer
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &out); err != nil {
			t.Fatalf("foreground setup failed: %v", err)
		}
		if f.manageCalls != 0 || f.fgRuns != 1 || svc.calls.Load() != 1 || !validInstanceID(gotInstance) {
			t.Fatalf("manage=%d fg=%d redeem=%d instance=%q", f.manageCalls, f.fgRuns, svc.calls.Load(), gotInstance)
		}
		wantStateDir, _ := canonicalWorkspaceStateDir(f.serviceDir, testWorkspace)
		if gotCfg.stateDir != wantStateDir || gotCfg.fileRoot != f.project || gotCfg.token != savedToken {
			t.Fatalf("foreground cfg mismatch: stateDir=%q fileRoot=%q tokenMatch=%t", gotCfg.stateDir, gotCfg.fileRoot, gotCfg.token == savedToken)
		}
	})
}

func TestLinuxPreRedemptionChecksAndExistingRegistrationNeverConsumeToken(t *testing.T) {
	t.Run("rollback_required blocks setup before reading stdin", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		if err := selfupdate.SaveState(f.local.root, selfupdate.State{
			Schema: 1, State: selfupdate.StateRollbackRequired, ErrorCode: selfupdate.ErrCodeRollbackRequired,
		}); err != nil {
			t.Fatal(err)
		}
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, false)
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		p := pairing{server: srv.URL, connector: "https://connector.example", name: "linux-box", workdir: f.project}
		if err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard); err == nil {
			t.Fatal("setup accepted rollback_required state")
		}
		unread, _ := io.ReadAll(stdin)
		if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 {
			t.Fatalf("setup consumed token despite rollback_required: unread=%q calls=%d", string(unread), svc.calls.Load())
		}
	})

	t.Run("existing registration does not consume new token", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: testWorkspace, Workdir: f.project}
		if err := f.local.write(r); err != nil {
			t.Fatal(err)
		}
		f.local.load = func(vault.Target, context.Context) (string, error) { return machineCredential(t), nil }
		f.local.hosting.startDetached = func(context.Context, *installation, registration, string, string) error {
			f.detachedRuns++
			return nil
		}
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		var out bytes.Buffer
		p := pairing{server: r.Server, connector: r.Connector, workdir: r.Workdir}
		if err := f.local.setup(t.Context(), p, stdin, &out, &out); clikit.ExitCode(err) != clikit.ExitConfig {
			t.Fatalf("setup on existing registration without confirmation = %v, want config error", err)
		}
		unread, _ := io.ReadAll(stdin)
		if string(unread) != rawCode+"\n" {
			t.Fatalf("existing registration setup consumed stdin: %q", string(unread))
		}
		if f.detachedRuns != 0 {
			t.Fatalf("detachedRuns = %d, want 0", f.detachedRuns)
		}
	})
}

func TestDetachedHandshakeAbortBeforeCommitAndLostAck(t *testing.T) {
	t.Run("parent abort before COMMIT aborts child before upstream dial and releases W", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		var dials atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			dials.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		parentConn, childConn := net.Pipe()
		defer func() { _ = parentConn.Close() }()
		defer func() { _ = childConn.Close() }()

		instanceID, err := newInstanceID()
		if err != nil {
			t.Fatal(err)
		}
		wsDir, err := canonicalWorkspaceStateDir(f.serviceDir, testWorkspace)
		if err != nil {
			t.Fatal(err)
		}
		cfg := config{
			server:      srv.URL,
			workspaceID: testWorkspace,
			workdir:     f.project,
			fileRoot:    f.project,
			stateDir:    wsDir,
			token:       machineCredential(t),
		}

		// Parent reads READY then disconnects without sending COMMIT.
		parentDone := make(chan struct{})
		go func() {
			defer close(parentDone)
			var msg handshakeMessage
			_ = readJSONLine(parentConn, maxHandshakeMsgBytes, &msg)
			_ = parentConn.Close()
		}()

		hooks := serveHooks{
			onLocalReadyErr: func(readyCtx context.Context, _ *statelock.Lock) error {
				return runChildHandshake(readyCtx, childConn, instanceID, os.Getpid(), 42)
			},
		}
		serveErr := serveWithHooks(t.Context(), f.launcher, cfg, slog.New(slog.DiscardHandler), nil, os.LookupEnv, hooks)
		<-parentDone
		if !errors.Is(serveErr, errHandshakeAborted) {
			t.Fatalf("serveErr = %v, want errHandshakeAborted", serveErr)
		}
		if dials.Load() != 0 {
			t.Fatalf("upstream dialed %d times despite handshake abort before COMMIT", dials.Load())
		}
		if st, _, _, lockErr := probeWorkspaceLock(wsDir); lockErr != nil || st != lockProbeFree {
			t.Fatalf("workspace lock not released after abort: state=%v err=%v", st, lockErr)
		}
	})

	t.Run("COMMIT sent with lost ACK yields unknown outcome keeps records and blocks duplicate", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: testWorkspace, Workdir: f.project}
		if err := f.local.write(r); err != nil {
			t.Fatal(err)
		}
		f.local.load = func(vault.Target, context.Context) (string, error) { return machineCredential(t), nil }

		var recordedInstance string
		f.local.hosting.startDetached = func(ctx context.Context, inst *installation, reg registration, instanceID, _ string) error {
			recordedInstance = instanceID
			parentConn, childConn := net.Pipe()
			defer func() { _ = parentConn.Close() }()
			defer func() { _ = childConn.Close() }()

			go func() {
				_ = writeJSONLine(childConn, handshakeMessage{Type: handshakeTypeReady, InstanceID: instanceID, PID: 12345, StartTicks: 99})
				var commit handshakeMessage
				_ = readJSONLine(childConn, maxHandshakeMsgBytes, &commit)
				// Drop connection after receiving COMMIT without sending ACK.
				_ = childConn.Close()
			}()
			hostReady := hostingRecord{
				Schema: runtimeRecordSchema, Mode: hostingModeDetached,
				Workspace: reg.Workspace, Connector: reg.Connector, Workdir: reg.Workdir,
				Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: instanceID,
			}
			return runParentHandshake(ctx, parentConn, instanceID, 12345, nil, func() error {
				return writeHostingRecord(inst.root, hostReady)
			})
		}
		err := f.local.launchDetached(t.Context(), r)
		if clikit.ExitCode(err) != clikit.ExitUnavailable {
			t.Fatalf("launchDetached lost ACK = %v, want ExitUnavailable", err)
		}
		hostRec, ok, readErr := readHostingRecord(f.local.root)
		if readErr != nil || !ok || hostRec.InstanceID != recordedInstance || hostRec.Phase != hostingPhaseReady {
			t.Fatalf("hosting.json must be preserved on lost ACK: got=(%+v, ok=%t, err=%v)", hostRec, ok, readErr)
		}
	})
}

func TestPIDIdentityVerificationAndCooperativeStop(t *testing.T) {
	f := newLinuxHostingFixture(t)
	r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: testWorkspace, Workdir: f.project}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}
	wsDir, err := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("verified instance with upgraded-on-disk binary still safely stops via recorded exe dev+ino", func(t *testing.T) {
		instanceID, idErr := newInstanceID()
		if idErr != nil {
			t.Fatal(idErr)
		}
		_ = f.startFakeHostedDaemon(t, r, hostingModeDetached, instanceID, 4242, 777, 11, 2222)
		// Replace binary on disk (simulating manual upgrade / deleted old inode).
		writeTestExecFile(t, f.launcher, []byte("upgraded-binary-v2"))
		report, _, statusErr := f.local.linuxStatusReport(t.Context(), os.LookupEnv)
		if statusErr != nil || report.Service != string(instanceStateRunning) || report.Mode != string(hostingModeDetached) || report.AutoStart || report.UpdatePolicy != string(updatePolicyAuto) {
			t.Fatalf("status with upgraded disk binary = (%+v, err=%v), want running detached auto", report, statusErr)
		}
		if stopErr := f.local.linuxStop(t.Context(), io.Discard); stopErr != nil {
			t.Fatalf("cooperative stop failed: %v", stopErr)
		}
		if st, _, _, lErr := probeWorkspaceLock(wsDir); lErr != nil || st != lockProbeFree {
			t.Fatalf("workspace lock still held after stop: state=%v err=%v", st, lErr)
		}
		after, _, _ := f.local.linuxStatusReport(t.Context(), os.LookupEnv)
		if after.Service != string(instanceStateStopped) {
			t.Fatalf("status after stop = %+v, want stopped", after)
		}
	})

	t.Run("mismatched start_ticks exe or uid reports unknown and never sends stop", func(t *testing.T) {
		instanceID, idErr := newInstanceID()
		if idErr != nil {
			t.Fatal(idErr)
		}
		release := f.startFakeHostedDaemon(t, r, hostingModeDetached, instanceID, 5151, 888, 12, 3333)
		defer release()

		for name, mutate := range map[string]func(*liveProcessInfo){
			"start_ticks mismatch": func(p *liveProcessInfo) { p.startTicks = 999 },
			"exe ino mismatch":     func(p *liveProcessInfo) { p.exeIno = 9999 },
			"uid mismatch":         func(p *liveProcessInfo) { p.uid = f.uid + 1 },
		} {
			t.Run(name, func(t *testing.T) {
				f.mu.Lock()
				orig := f.liveProcs[5151]
				mut := orig
				mutate(&mut)
				f.liveProcs[5151] = mut
				f.mu.Unlock()
				defer func() {
					f.mu.Lock()
					f.liveProcs[5151] = orig
					f.mu.Unlock()
				}()

				report, _, _ := f.local.linuxStatusReport(t.Context(), os.LookupEnv)
				if report.Service != string(instanceStateUnknown) {
					t.Fatalf("%s: status = %+v, want unknown", name, report)
				}
				if stopErr := f.local.linuxStop(t.Context(), io.Discard); stopErr == nil {
					t.Fatalf("%s: stop succeeded on mismatched identity", name)
				}
				// Original daemon must STILL hold W (never signaled or stopped).
				if st, _, _, _ := probeWorkspaceLock(wsDir); st != lockProbeHeld {
					t.Fatalf("%s: lock was released despite identity mismatch", name)
				}
			})
		}
	})

	t.Run("stale record cleanup allowed only when W is free", func(t *testing.T) {
		instanceID, idErr := newInstanceID()
		if idErr != nil {
			t.Fatal(idErr)
		}
		if err = os.MkdirAll(wsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wLock, lockErr := statelock.Acquire(wsDir)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		if err = writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: r.Workspace, Connector: r.Connector,
			Workdir: r.Workdir, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instanceID,
		}); err != nil {
			_ = wLock.Release()
			t.Fatal(err)
		}
		if err = writeProcessRecord(f.local.root, processRecord{
			Schema: 1, InstanceID: instanceID, Mode: hostingModeDetached, UID: f.uid, PID: 999999,
			BootID: f.bootID, StartTicks: 100, ExeDev: 1, ExeIno: 2, StateDir: wsDir,
		}); err != nil {
			_ = wLock.Release()
			t.Fatal(err)
		}
		// Dead PID while W is held -> unknown, refuse stop/cleanup.
		if stopErr := f.local.linuxStop(t.Context(), io.Discard); stopErr == nil {
			_ = wLock.Release()
			t.Fatal("stop cleaned stale record while W was held")
		}
		if _, hasProc, _ := readProcessRecord(f.local.root); !hasProc {
			_ = wLock.Release()
			t.Fatal("process.json removed while W was held")
		}
		// Release W -> dead PID is confirmed stopped and stale record can be cleaned.
		if relErr := wLock.Release(); relErr != nil {
			t.Fatal(relErr)
		}
		if stopErr := f.local.linuxStop(t.Context(), io.Discard); stopErr != nil {
			t.Fatalf("stop on dead PID with free W failed: %v", stopErr)
		}
		if _, hasProc, _ := readProcessRecord(f.local.root); hasProc {
			t.Fatal("stale process.json remained after cleanup with free W")
		}
	})
}

func TestControlServerRejectsWrongUIDWrongInstanceAndForegroundStop(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var stopped atomic.Bool
	uid := 1000
	peerUID := atomic.Int64{}
	peerUID.Store(int64(uid))
	instanceID, _ := newInstanceID()
	srv := startControlServer(controlServerConfig{
		listener:   ln,
		instanceID: instanceID,
		mode:       hostingModeForeground,
		pid:        321,
		uid:        uid,
		stateDir:   "/tmp/ws",
		lockHeld:   func() bool { return true },
		peerCred: func(net.Conn) (peerCredentials, error) {
			return peerCredentials{uid: int(peerUID.Load()), pid: 999}, nil
		},
		onStop: func() { stopped.Store(true) },
	})
	t.Cleanup(srv.close)

	dial := func() net.Conn {
		var d net.Dialer
		c, dErr := d.DialContext(t.Context(), "tcp", ln.Addr().String())
		if dErr != nil {
			t.Fatal(dErr)
		}
		return c
	}
	clientPeer := func(net.Conn) (peerCredentials, error) { return peerCredentials{uid: uid, pid: 321}, nil }

	// 1. Inspect succeeds on matching UID + instance.
	resp, err := callControlConn(dial(), uid, 321, clientPeer, controlRequest{Command: controlCmdInspect, InstanceID: instanceID})
	if err != nil || !resp.OK || resp.Mode != hostingModeForeground {
		t.Fatalf("foreground inspect = (%+v, %v), want OK", resp, err)
	}
	// 2. Stop refused on foreground mode.
	resp, err = callControlConn(dial(), uid, 321, clientPeer, controlRequest{Command: controlCmdStop, InstanceID: instanceID})
	if err != nil || resp.OK || resp.Error != controlErrForegroundManaged || stopped.Load() {
		t.Fatalf("foreground stop = (%+v, %v, stopped=%t), want refusal", resp, err, stopped.Load())
	}
	// 3. Wrong instance ID refused.
	resp, err = callControlConn(dial(), uid, 321, clientPeer, controlRequest{Command: controlCmdInspect, InstanceID: "00000000000000000000000000000000"})
	if err != nil || resp.OK || resp.Error != controlErrInstanceMismatch {
		t.Fatalf("wrong instance = (%+v, %v), want mismatch", resp, err)
	}
	// 4. Unknown command refused.
	resp, err = callControlConn(dial(), uid, 321, clientPeer, controlRequest{Command: "exec", InstanceID: instanceID})
	if err != nil || resp.OK || resp.Error != controlErrUnsupportedCommand {
		t.Fatalf("unsupported cmd = (%+v, %v), want unsupported", resp, err)
	}
	// 5. Wrong peer UID rejected immediately (connection closed).
	peerUID.Store(int64(uid + 1))
	if _, uidErr := callControlConn(dial(), uid, 321, clientPeer, controlRequest{Command: controlCmdInspect, InstanceID: instanceID}); uidErr == nil {
		t.Fatal("wrong peer UID was accepted")
	}
}

func TestLinuxLifecycleAndStatusJSONStates(t *testing.T) {
	f := newLinuxHostingFixture(t)
	r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: testWorkspace, Workdir: f.project}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}
	f.local.load = func(vault.Target, context.Context) (string, error) { return machineCredential(t), nil }
	prevDiscover := discoverInstallationFunc
	t.Cleanup(func() { discoverInstallationFunc = prevDiscover })
	platform, _, _ := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	discoverInstallationFunc = func(string, string, bool) (selfupdate.Installation, error) {
		return selfupdate.Installation{
			Schema: 1, Source: selfupdate.SourceOSSHTTPS, BaseURL: "https://cdn.example/cli",
			Channel: clientdist.ChannelStable, Platform: platform, Native: f.launcher, AutoUpdate: true,
		}, nil
	}

	readStatusJSON := func(t *testing.T) (daemonStatusJSON, int) {
		t.Helper()
		var out, diag bytes.Buffer
		code := f.local.statusJSON(t.Context(), f.launcher, &out, &diag)
		var payload daemonStatusJSON
		if err := json.Unmarshal(out.Bytes(), &payload, json.RejectUnknownMembers(true)); err != nil {
			t.Fatalf("invalid status JSON %q: %v", out.String(), err)
		}
		return payload, code
	}

	// 1. Unmanaged -> stopped, exit non-zero.
	st, code := readStatusJSON(t)
	if code != clikit.ExitUnavailable || st.Service != "stopped" || st.Mode != "unmanaged" || st.AutoStart || st.UpdatePolicy != "manual" {
		t.Fatalf("unmanaged status = (%+v, code=%d)", st, code)
	}

	// 2. Starting & stopping states distinguished in status --json.
	instID, _ := newInstanceID()
	for _, phase := range []string{hostingPhaseStarting, hostingPhaseStopping} {
		if err := writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: r.Workspace, Connector: r.Connector,
			Workdir: r.Workdir, Launcher: f.launcher, Phase: phase, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		st, code = readStatusJSON(t)
		if code != clikit.ExitUnavailable || st.Service != phase || st.Mode != "detached" {
			t.Fatalf("phase %s status = (%+v, code=%d)", phase, st, code)
		}
	}

	// 3. Detached running: start is idempotent, register does NOT auto-migrate even when systemd appears!
	release := f.startFakeHostedDaemon(t, r, hostingModeDetached, instID, 6262, 500, 1, 2)
	st, code = readStatusJSON(t)
	if code != clikit.ExitOK || st.Service != "running" || st.Mode != "detached" || st.AutoStart || st.UpdatePolicy != "auto" {
		t.Fatalf("detached running status = (%+v, code=%d)", st, code)
	}
	var out, diag bytes.Buffer
	if c := f.local.linuxResumeInstallation(t.Context(), []string{"start"}, &out, &diag); c != clikit.ExitOK {
		t.Fatalf("idempotent start failed: code=%d stderr=%q", c, diag.String())
	}
	// Systemd later becomes available -> register must stay detached without migrating!
	f.setProbe(userManagerProbeResult{status: userManagerAvailable, reason: "available", unitOwnership: unitAbsent})
	f.local.manage = func(service.Command, context.Context, string, io.Writer) error {
		f.manageCalls++
		return errors.New("must not migrate detached to systemd")
	}
	out.Reset()
	diag.Reset()
	if c := f.local.linuxResumeInstallation(t.Context(), []string{registerCommand}, &out, &diag); c != clikit.ExitOK || f.manageCalls != 0 {
		t.Fatalf("register migrated detached to systemd: code=%d manageCalls=%d stderr=%q", c, f.manageCalls, diag.String())
	}
	// Unpair refused while detached hosting exists.
	if unpairErr := f.local.unpair(t.Context(), pairing{connector: r.Connector, workspace: r.Workspace}); unpairErr == nil {
		t.Fatal("unpair succeeded while detached hosting was active")
	}
	// Unregister stops detached instance and clears hosting/process state while keeping registration.
	if unregErr := f.local.linuxUnregister(t.Context(), io.Discard); unregErr != nil {
		t.Fatalf("detached unregister failed: %v", unregErr)
	}
	release()
	if _, hasHost, _ := readHostingRecord(f.local.root); hasHost {
		t.Fatal("hosting.json remained after unregister")
	}
	if _, hasReg, _ := f.local.read(); !hasReg {
		t.Fatal("registration.json was removed by unregister")
	}

	// 3b. Detached restart: stops cleanly then starts once; failed stop NEVER spawns a second instance!
	instRestart, _ := newInstanceID()
	releaseRestart := f.startFakeHostedDaemon(t, r, hostingModeDetached, instRestart, 6363, 510, 1, 3)
	f.setProbe(userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent})
	f.detachedRuns = 0
	f.local.hosting.startDetached = func(_ context.Context, inst *installation, reg registration, newID, _ string) error {
		f.detachedRuns++
		return writeHostingRecord(inst.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: reg.Workspace, Connector: reg.Connector,
			Workdir: reg.Workdir, Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: newID,
		})
	}
	// Break control socket so stop outcome is unknown -> restart MUST fail and NOT launch a duplicate!
	f.mu.Lock()
	savedAddr := f.ctrlAddrs[instRestart]
	delete(f.ctrlAddrs, instRestart)
	f.mu.Unlock()
	out.Reset()
	diag.Reset()
	if c := f.local.linuxResumeInstallation(t.Context(), []string{restartCommand}, &out, &diag); c == clikit.ExitOK || f.detachedRuns != 0 {
		releaseRestart()
		t.Fatalf("restart spawned duplicate despite unknown stop: code=%d runs=%d", c, f.detachedRuns)
	}
	// Restore control socket -> restart stops cleanly, confirms W released, and launches once!
	f.mu.Lock()
	f.ctrlAddrs[instRestart] = savedAddr
	f.mu.Unlock()
	out.Reset()
	diag.Reset()
	if c := f.local.linuxResumeInstallation(t.Context(), []string{restartCommand}, &out, &diag); c != clikit.ExitOK || f.detachedRuns != 1 {
		releaseRestart()
		t.Fatalf("detached restart failed: code=%d runs=%d stderr=%q", c, f.detachedRuns, diag.String())
	}
	releaseRestart()
	_ = removeHostingRecord(f.local.root)
	_ = removeProcessRecord(f.local.root)

	// 4. Foreground active: start/stop/restart/register/unregister all refuse to hijack or stop remotely.
	fgID, _ := newInstanceID()
	releaseFG := f.startFakeHostedDaemon(t, r, hostingModeForeground, fgID, 7373, 600, 3, 4)
	f.setProbe(userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd_pid1", unitOwnership: unitAbsent})
	st, code = readStatusJSON(t)
	if code != clikit.ExitOK || st.Service != "running" || st.Mode != "foreground" || st.AutoStart || st.UpdatePolicy != "manual" {
		t.Fatalf("foreground running status = (%+v, code=%d)", st, code)
	}
	for _, action := range []string{"start", restartCommand, registerCommand} {
		diag.Reset()
		if c := f.local.linuxResumeInstallation(t.Context(), []string{action}, &out, &diag); c == clikit.ExitOK {
			t.Fatalf("foreground %s unexpectedly succeeded", action)
		}
	}
	if stopErr := f.local.linuxStop(t.Context(), io.Discard); stopErr == nil {
		t.Fatal("foreground stop unexpectedly succeeded")
	}
	if unregErr := f.local.linuxUnregister(t.Context(), io.Discard); unregErr == nil {
		t.Fatal("foreground unregister succeeded while live")
	}
	// After foreground exits and releases W, unregister clears hosting record and unpair succeeds!
	releaseFG()
	if unregErr := f.local.linuxUnregister(t.Context(), io.Discard); unregErr != nil {
		t.Fatalf("foreground unregister after exit failed: %v", unregErr)
	}
	// Unpair refuses when W is still held by another process.
	wsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
	if mkErr := os.MkdirAll(wsDir, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	heldW, lockErr := statelock.Acquire(wsDir)
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	if unpairErr := f.local.unpair(t.Context(), pairing{connector: r.Connector, workspace: r.Workspace}); unpairErr == nil {
		_ = heldW.Release()
		t.Fatal("unpair succeeded while W was held")
	}
	_ = heldW.Release()

	if usesCredentialFile() {
		target, _ := vault.NewTarget(r.Connector, r.Workspace)
		_ = target.Store(t.Context(), machineCredential(t))
		if unpairErr := f.local.unpair(t.Context(), pairing{connector: r.Connector, workspace: r.Workspace}); unpairErr != nil {
			t.Fatalf("unpair after unregister failed: %v", unpairErr)
		}
		if _, hasReg, _ := f.local.read(); hasReg {
			t.Fatal("registration.json remained after unpair")
		}
	}

	// 5. Legacy --pending unpair preserved on Linux when systemd is unavailable.
	pendingReg := registration{Server: "https://api.example", Connector: "https://connector.example", Workdir: f.project}
	if writeErr := f.local.write(pendingReg); writeErr != nil {
		t.Fatal(writeErr)
	}
	if unpairErr := f.local.unpair(t.Context(), pairing{connector: pendingReg.Connector, pending: true}); unpairErr != nil {
		t.Fatalf("pending unpair on non-systemd Linux failed: %v", unpairErr)
	}
	if _, hasReg, _ := f.local.read(); hasReg {
		t.Fatal("pending registration remained after unpair")
	}
}

func TestRuntimeRecordSecurityAndLegacySystemdResolution(t *testing.T) {
	f := newLinuxHostingFixture(t)
	r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: testWorkspace, Workdir: f.project}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}
	// Legacy install without hosting.json + owned systemd unit -> resolves as SystemService.
	f.setProbe(userManagerProbeResult{
		status: userManagerAvailable, reason: "available", unitOwnership: unitOwned,
		activeState: "active", mainPID: "1234",
	})
	report, _, err := f.local.linuxStatusReport(t.Context(), os.LookupEnv)
	if err != nil || report.Mode != string(hostingModeSystemd) || report.Service != string(instanceStateRunning) || !report.AutoStart {
		t.Fatalf("legacy systemd status = (%+v, err=%v), want systemd running auto_start=true", report, err)
	}

	// Strict runtime record validation: unknown field, loose mode 0644, and symlink are rejected.
	rtRoot, _, err := openRuntimeRoot(f.local.root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtRoot.Close() }()
	unknownJSON := []byte(`{"schema":1,"mode":"detached","workspace":"` + testWorkspace + `","connector":"https://connector.example","workdir":` + jsonQuote(t, f.project) + `,"launcher":` + jsonQuote(t, f.launcher) + `,"phase":"ready","instance_id":"0123456789abcdef0123456789abcdef","extra":true}`)
	if err = store.WriteAtomicPrivate(rtRoot, hostingFileName, unknownJSON); err != nil {
		t.Fatal(err)
	}
	if _, _, readErr := readHostingRecord(f.local.root); readErr == nil {
		t.Fatal("readHostingRecord accepted unknown JSON field")
	}
	if runtime.GOOS != windowsOS {
		hostPath := filepath.Join(f.serviceDir, runtimeDirName, hostingFileName)
		instID, _ := newInstanceID()
		if err = writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: "https://connector.example",
			Workdir: f.project, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(hostPath, 0o644); err != nil { //nolint:gosec // G302: test loose permission rejection.
			t.Fatal(err)
		}
		if _, _, readErr := readHostingRecord(f.local.root); readErr == nil {
			t.Fatal("readHostingRecord accepted mode 0644")
		}
		_ = os.Remove(hostPath)
		target := filepath.Join(f.base, "outside.json")
		_ = os.WriteFile(target, []byte("{}"), 0o600)
		if err = os.Symlink(target, hostPath); err != nil {
			t.Fatal(err)
		}
		if _, _, readErr := readHostingRecord(f.local.root); readErr == nil {
			t.Fatal("readHostingRecord accepted symlink")
		}
	}
}

func TestUpdatePolicyBoundariesAndSelfUpdateEligibilityGate(t *testing.T) {
	t.Run("manual policy never creates updater, never writes health receipt, and RequiredError safely records manual_update_required", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		prevBuild := clientversion.Build
		clientversion.Build = "1.0.0"
		t.Cleanup(func() { clientversion.Build = prevBuild })

		platform, _, _ := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
		if err := selfupdate.Save(f.local.root, selfupdate.Installation{
			Schema: 1, Source: selfupdate.SourceOSSHTTPS, BaseURL: "https://cdn.example/cli",
			Channel: clientdist.ChannelStable, Platform: platform, Native: f.launcher, AutoUpdate: true,
		}); err != nil {
			t.Fatal(err)
		}
		if u := openDaemonUpdater(f.launcher, updatePolicyManual, os.LookupEnv); u != nil {
			u.close()
			t.Fatal("manual update policy must not open daemonUpdater")
		}

		// Create a restarting transaction to verify detached/foreground never writes a health receipt or cleans it up.
		txID := selfupdate.NewTransactionID()
		txDir := selfupdate.TxDir(f.serviceDir, txID)
		if err := os.MkdirAll(txDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := selfupdate.SaveTransaction(txDir, selfupdate.Transaction{
			Schema: 1, ID: txID, Phase: selfupdate.PhaseRestarting, TargetVersion: clientversion.SemVer(),
		}); err != nil {
			t.Fatal(err)
		}

		rpc := connectrpc.NewServer()
		linkv1connect.RegisterLinkServiceHandler(rpc, requiredVersionServer{minimum: clientversion.Number() + 1})
		mux := http.NewServeMux()
		connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		wsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, testWorkspace)
		instID, _ := newInstanceID()
		if err := writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: srv.URL,
			Workdir: f.project, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		cfg := config{
			server: srv.URL, workspaceID: testWorkspace, workdir: f.project, fileRoot: f.project,
			stateDir: wsDir, token: machineCredential(t),
		}
		hooks := serveHooks{
			onManualRequired: func(minimum uint64, lockStillHeld func() bool) {
				recordManualUpdateRequiredIfOwned(f.serviceDir, instID, hostingModeDetached, minimum, lockStillHeld)
			},
		}
		// First run with active tx present -> must NOT write health receipt AND must NOT overwrite state while active tx exists!
		serveErr := serveWithHooks(t.Context(), f.launcher, cfg, slog.New(slog.DiscardHandler), nil, os.LookupEnv, hooks)
		if _, req := errors.AsType[*clientversion.RequiredError](serveErr); !req {
			t.Fatalf("serveErr = %v, want *clientversion.RequiredError", serveErr)
		}
		if selfupdate.VerifyHealthReceipt(txDir, txID, clientversion.SemVer()) {
			t.Fatal("manual-update run wrote health receipt")
		}
		st, err := selfupdate.LoadState(f.local.root)
		if err != nil || st.State == selfupdate.StateManualUpdateRequired {
			t.Fatalf("update state overwritten despite active tx: %+v err=%v", st, err)
		}

		// Remove active tx, test rollback_required protection: must NOT overwrite rollback_required!
		_ = os.RemoveAll(txDir)
		if err = selfupdate.SaveState(f.local.root, selfupdate.State{
			Schema: 1, State: selfupdate.StateRollbackRequired, ErrorCode: selfupdate.ErrCodeRollbackRequired,
		}); err != nil {
			t.Fatal(err)
		}
		_ = serveWithHooks(t.Context(), f.launcher, cfg, slog.New(slog.DiscardHandler), nil, os.LookupEnv, hooks)
		st, _ = selfupdate.LoadState(f.local.root)
		if st.State != selfupdate.StateRollbackRequired {
			t.Fatalf("rollback_required was overwritten: %+v", st)
		}

		// Clean idle state -> RequiredError safely records manual_update_required and exits ExitUnavailable.
		if err = selfupdate.SaveState(f.local.root, selfupdate.State{Schema: 1, State: selfupdate.StateIdle}); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		code := serveWithUpdatesContext(t.Context(), f.launcher, runPolicy{mode: hostingModeForeground, update: updatePolicyManual}, true, cfg, &stderr, os.LookupEnv)
		if code != clikit.ExitUnavailable {
			t.Fatalf("manual RequiredError exit code = %d, want ExitUnavailable (%d)", code, clikit.ExitUnavailable)
		}
		st, err = selfupdate.LoadState(f.local.root)
		if err != nil || st.State != selfupdate.StateManualUpdateRequired {
			t.Fatalf("update state after clean RequiredError = (%+v, err=%v), want manual_update_required", st, err)
		}
	})

	t.Run("self-update gate rejects non-systemd without mutating tx backups or calling CleanupUpdater", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		platform, _, _ := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
		newBin := []byte("new-native-binary-v2")
		sum := sha256.Sum256(newBin)
		inst := selfupdate.Installation{
			Schema: 1, Source: selfupdate.SourceOSSHTTPS, BaseURL: "https://cdn.example/cli",
			Channel: clientdist.ChannelStable, Platform: platform, Native: f.launcher, AutoUpdate: true,
		}
		rel := clientdist.ResolvedRelease{
			BaseURL: inst.BaseURL,
			Manifest: clientdist.Manifest{
				Schema:        clientdist.SchemaVersion,
				Product:       clientdist.ProductName,
				Version:       "2.0.1",
				Channel:       clientdist.ChannelStable,
				ClientRelease: "2000000000001",
			},
		}
		tx, txDir, err := selfupdate.CreateTransaction(
			f.local.root, inst, "2.0.0",
			selfupdate.Plan{TargetVersion: "2.0.1", TargetRelease: 2_000_000_000_001, RequiredRelease: 2_000_000_000_001, Mandatory: true, Release: rel},
			0, "",
		)
		if err != nil {
			t.Fatal(err)
		}
		dl := func(_ context.Context, _ clientdist.ResolvedRelease, _, dst string) (int64, string, error) {
			writeTestExecFile(t, dst, newBin)
			return int64(len(newBin)), hex.EncodeToString(sum[:]), nil
		}
		verifyOK := func(context.Context, string, string, uint64) error { return nil }
		if _, err = selfupdate.Stage(t.Context(), txDir, &tx, rel, dl, verifyOK); err != nil {
			t.Fatal(err)
		}
		if err = selfupdate.Backup(txDir, &tx); err != nil {
			t.Fatal(err)
		}
		tx.Phase = selfupdate.PhaseHandingOff
		if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
			t.Fatal(err)
		}
		// Mark detached hosting active -> gate must reject!
		instID, _ := newInstanceID()
		if err = writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: "https://connector.example",
			Workdir: f.project, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		driver := &stubHandoffDriver{}
		gate := func(ctx context.Context, loaded selfupdate.Transaction) error {
			return checkLinuxUpdaterEligibility(ctx, f.serviceDir, loaded, func(context.Context, string) userManagerProbeResult {
				return userManagerProbeResult{status: userManagerAvailable, unitOwnership: unitOwned}
			}, nil)
		}
		if runErr := selfupdate.RunUpdaterTransactionWithGate(t.Context(), f.serviceDir, tx.ID, driver, verifyOK, gate); runErr == nil {
			t.Fatal("updater gate accepted detached hosting")
		}
		if driver.cleanupCalled || driver.activateCalled {
			t.Fatalf("driver mutated on gate rejection: cleanup=%t activate=%t", driver.cleanupCalled, driver.activateCalled)
		}
		gotBin, _ := os.ReadFile(f.launcher)
		if string(gotBin) != "native-bin" {
			t.Fatalf("native binary modified on gate rejection: %q", string(gotBin))
		}
	})
}

func TestSecretHygieneAcrossChildEnvRuntimeRecordsAndProtocols(t *testing.T) {
	sentinelEnroll := enrollmentToken(t)
	sentinelMachine := machineCredential(t)
	envMap := map[string]string{
		"HOME":              "/home/alice",
		"PATH":              "/usr/bin:/bin",
		"XDG_CONFIG_HOME":   "/home/alice/.config",
		"XDG_STATE_HOME":    "/home/alice/.local/state",
		"XDG_RUNTIME_DIR":   "/run/user/1000",
		"LANG":              "C.UTF-8",
		"LC_ALL":            "C",
		"TZ":                "UTC",
		tokenEnv:            sentinelMachine,
		"MEMOH_SETUP_TOKEN": sentinelEnroll,
		"SSH_AUTH_SOCK":     "/tmp/ssh-agent.sock",
		"HTTPS_PROXY":       "http://user:pass@proxy.local:8080",
		toolipc.SocketEnv:   "/tmp/tool.sock",
		"UNRELATED_SECRET":  sentinelMachine,
	}
	childEnv := detachedChildEnv(func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	})
	joined := strings.Join(childEnv, "\n")
	for _, forbidden := range []string{sentinelEnroll, sentinelMachine, "SSH_AUTH_SOCK", "HTTPS_PROXY", tokenEnv, toolipc.SocketEnv, "UNRELATED_SECRET"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("detachedChildEnv leaked %q in %q", forbidden, joined)
		}
	}
	for _, allowed := range []string{"HOME=/home/alice", "PATH=/usr/bin:/bin", "XDG_CONFIG_HOME=/home/alice/.config", "TZ=UTC"} {
		if !strings.Contains(joined, allowed) {
			t.Fatalf("detachedChildEnv dropped allowlisted entry %q", allowed)
		}
	}

	// Runtime records refuse any secret material in fields.
	f := newLinuxHostingFixture(t)
	instID, _ := newInstanceID()
	if err := writeHostingRecord(f.local.root, hostingRecord{
		Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: "https://connector.example",
		Workdir: filepath.Join(f.base, sentinelMachine), Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
	}); err == nil {
		t.Fatal("writeHostingRecord accepted secret material in workdir")
	}
	if err := writeProcessRecord(f.local.root, processRecord{
		Schema: 1, InstanceID: instID, Mode: hostingModeDetached, UID: f.uid, PID: 100,
		BootID: f.bootID, StartTicks: 10, StateDir: filepath.Join(f.serviceDir, testWorkspace),
		ExitReason: sentinelEnroll,
	}); err == nil {
		t.Fatal("writeProcessRecord accepted secret material in exit_reason")
	}
	// Valid runtime records contain zero secrets.
	if err := writeHostingRecord(f.local.root, hostingRecord{
		Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: "https://connector.example",
		Workdir: f.project, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeProcessRecord(f.local.root, processRecord{
		Schema: 1, InstanceID: instID, Mode: hostingModeDetached, UID: f.uid, PID: 100,
		BootID: f.bootID, StartTicks: 10, StateDir: filepath.Join(f.serviceDir, testWorkspace),
		ExitReason: exitReasonStopped,
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{hostingFileName, processFileName} {
		raw, readErr := os.ReadFile(filepath.Join(f.serviceDir, runtimeDirName, name))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if containsSecretMaterial(string(raw)) || strings.Contains(string(raw), sentinelEnroll) || strings.Contains(string(raw), sentinelMachine) {
			t.Fatalf("%s leaked secret material: %q", name, string(raw))
		}
	}
}
