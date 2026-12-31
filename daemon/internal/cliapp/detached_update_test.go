package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

type fakeWatcherDriver struct {
	mu           sync.Mutex
	startErr     error
	exited       bool
	doneCh       chan struct{}
	startCalls   int
	cleanupCalls int
	lastTx       selfupdate.Transaction
	lastUpdater  string
	onStart      func(selfupdate.Transaction, string)
}

type detachedFakeIAMServer struct {
	iamv1connect.UnimplementedNativeSessionServiceHandler
}

func (d *fakeWatcherDriver) StartUpdater(_ context.Context, tx selfupdate.Transaction, updaterExe string) error {
	d.mu.Lock()
	d.startCalls++
	d.lastTx = tx
	d.lastUpdater = updaterExe
	onStart := d.onStart
	err := d.startErr
	d.mu.Unlock()
	if onStart != nil {
		onStart(tx, updaterExe)
	}
	return err
}

func (d *fakeWatcherDriver) WaitOldExit(context.Context, int) error { return nil }

func (d *fakeWatcherDriver) ActivateService(context.Context, selfupdate.Installation, string, string) error {
	return nil
}

func (d *fakeWatcherDriver) CleanupUpdater(context.Context, string) error {
	d.mu.Lock()
	d.cleanupCalls++
	d.mu.Unlock()
	return nil
}

func (d *fakeWatcherDriver) UpdaterDone(string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.doneCh
}

func (d *fakeWatcherDriver) UpdaterExited(string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.exited
}

func TestDetachedEnvForwardsLiteralNoAutoUpdateOnly(t *testing.T) {
	baseEnv := map[string]string{
		"HOME":              "/home/alice",
		"PATH":              "/usr/bin:/bin",
		"XDG_CONFIG_HOME":   "/home/alice/.config",
		"XDG_STATE_HOME":    "/home/alice/.local/state",
		"MEMOH_SETUP_TOKEN": enrollmentToken(t),
		tokenEnv:            machineCredential(t),
		"HTTPS_PROXY":       "http://proxy.local:8080",
	}
	lookupWith := func(val string, present bool) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k == selfupdate.NoAutoUpdateEnv {
				return val, present
			}
			v, ok := baseEnv[k]
			return v, ok
		}
	}

	env := detachedChildEnv(lookupWith("1", true))
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, selfupdate.NoAutoUpdateEnv+"=1") {
		t.Fatalf("expected literal %s=1 in env: %q", selfupdate.NoAutoUpdateEnv, joined)
	}
	for _, secret := range []string{tokenEnv, "MEMOH_SETUP_TOKEN", "HTTPS_PROXY"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("unexpected variable %q leaked into detached env: %q", secret, joined)
		}
	}

	for _, badVal := range []string{"", "0", "true", "1 ", "1\nEXTRA=1", machineCredential(t)} {
		got := strings.Join(detachedChildEnv(lookupWith(badVal, true)), "\n")
		if strings.Contains(got, selfupdate.NoAutoUpdateEnv) {
			t.Fatalf("detachedChildEnv forwarded non-literal value %q: %q", badVal, got)
		}
	}
	absent := strings.Join(detachedChildEnv(lookupWith("", false)), "\n")
	if strings.Contains(absent, selfupdate.NoAutoUpdateEnv) {
		t.Fatalf("detachedChildEnv added absent %s: %q", selfupdate.NoAutoUpdateEnv, absent)
	}
}

func TestDetachedCommitProtocolRoundTripAndValidation(t *testing.T) {
	txID := selfupdate.NewTransactionID()
	instID, err := newInstanceID()
	if err != nil {
		t.Fatal(err)
	}

	validCases := []struct {
		name   string
		commit detachedCommitMsg
	}{
		{name: "normal start keeps commit empty", commit: detachedCommitMsg{}},
		{name: "update target", commit: detachedCommitMsg{TransactionID: txID, ActivationKind: activationKindUpdateTarget}},
		{name: "update rollback", commit: detachedCommitMsg{TransactionID: txID, ActivationKind: activationKindUpdateRollback}},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			parentConn, childConn := net.Pipe()
			defer func() { _ = parentConn.Close() }()
			defer func() { _ = childConn.Close() }()

			type childRes struct {
				commit detachedCommitMsg
				err    error
			}
			ch := make(chan childRes, 1)
			go func() {
				c, cErr := runChildHandshakeWithCommit(t.Context(), childConn, instID, 4242, 777)
				ch <- childRes{commit: c, err: cErr}
			}()
			if hsErr := runParentHandshakeWithCommit(t.Context(), parentConn, instID, 4242, tc.commit, nil, nil); hsErr != nil {
				t.Fatalf("runParentHandshakeWithCommit failed: %v", hsErr)
			}
			res := <-ch
			if res.err != nil || res.commit != tc.commit {
				t.Fatalf("child handshake = (%+v, %v), want (%+v, nil)", res.commit, res.err, tc.commit)
			}
		})
	}

	invalidCases := []detachedCommitMsg{
		{TransactionID: txID, ActivationKind: ""},
		{TransactionID: "", ActivationKind: activationKindUpdateTarget},
		{TransactionID: "bad-id!", ActivationKind: activationKindUpdateTarget},
		{TransactionID: "", ActivationKind: activationKindUpdateRollback},
		{TransactionID: txID, ActivationKind: "unexpected_kind"},
	}
	for _, bad := range invalidCases {
		if validDetachedCommit(bad) {
			t.Fatalf("validDetachedCommit(%+v) = true, want false", bad)
		}
		parentConn, childConn := net.Pipe()
		if hsErr := runParentHandshakeWithCommit(t.Context(), parentConn, instID, 4242, bad, nil, nil); !errors.Is(hsErr, errHandshakeAborted) {
			_ = parentConn.Close()
			_ = childConn.Close()
			t.Fatalf("parent accepted invalid commit %+v: %v", bad, hsErr)
		}
		_ = parentConn.Close()
		_ = childConn.Close()

		p2, c2 := net.Pipe()
		go func() {
			var ready handshakeMessage
			_ = readJSONLine(p2, maxHandshakeMsgBytes, &ready)
			_ = writeJSONLine(p2, handshakeMessage{
				Type:           handshakeTypeCommit,
				InstanceID:     instID,
				TransactionID:  bad.TransactionID,
				ActivationKind: bad.ActivationKind,
			})
			_ = p2.Close()
		}()
		if _, cErr := runChildHandshakeWithCommit(t.Context(), c2, instID, 4242, 777); !errors.Is(cErr, errHandshakeAborted) {
			_ = c2.Close()
			t.Fatalf("child accepted raw invalid commit %+v: %v", bad, cErr)
		}
		_ = c2.Close()
	}
}

func TestDetachedEligibilityGateAcceptsAndRejectsWithoutMutation(t *testing.T) {
	setupDetachedTx := func(t *testing.T) (*linuxHostingFixture, registration, selfupdate.Transaction, string, func()) {
		t.Helper()
		f := newLinuxHostingFixture(t)
		r := registration{
			Server:    "https://api.example",
			Connector: "https://connector.example",
			Workspace: testWorkspace,
			Workdir:   f.project,
		}
		if err := f.local.write(r); err != nil {
			t.Fatal(err)
		}
		platform, _, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
		if !ok {
			t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
		}
		inst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://cdn.example/cli",
			Channel:    clientdist.ChannelStable,
			Platform:   platform,
			Native:     f.launcher,
			AutoUpdate: true,
		}
		if err := selfupdate.Save(f.local.root, inst); err != nil {
			t.Fatal(err)
		}
		launcherInfo, err := os.Stat(f.launcher)
		if err != nil {
			t.Fatal(err)
		}
		exeDev, exeIno, _ := fileDevIno(launcherInfo)
		instID, err := newInstanceID()
		if err != nil {
			t.Fatal(err)
		}
		release := f.startFakeHostedDaemon(t, r, hostingModeDetached, instID, 4242, 777, exeDev, exeIno)
		newBin := []byte("new-native-binary-v2")
		sum := sha256.Sum256(newBin)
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
			4242, "",
		)
		if err != nil {
			release()
			t.Fatal(err)
		}
		tx.DetachedInstanceID = instID
		if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
			release()
			t.Fatal(err)
		}
		dl := func(_ context.Context, _ clientdist.ResolvedRelease, _, dst string) (int64, string, error) {
			writeTestExecFile(t, dst, newBin)
			return int64(len(newBin)), hex.EncodeToString(sum[:]), nil
		}
		verifyOK := func(context.Context, string, string, uint64) error { return nil }
		if _, err = selfupdate.Stage(t.Context(), txDir, &tx, rel, dl, verifyOK); err != nil {
			release()
			t.Fatal(err)
		}
		if err = selfupdate.Backup(txDir, &tx); err != nil {
			release()
			t.Fatal(err)
		}
		tx.Phase = selfupdate.PhaseHandingOff
		if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
			release()
			t.Fatal(err)
		}
		return f, r, tx, txDir, release
	}

	t.Run("accepts valid detached state with unitAbsent under unavailable or available manager", func(t *testing.T) {
		for _, status := range []userManagerStatus{userManagerUnavailable, userManagerAvailable} {
			f, _, tx, _, release := setupDetachedTx(t)
			defer release()
			f.setProbe(userManagerProbeResult{status: status, reason: "test", unitOwnership: unitAbsent})
			res, err := checkLinuxDetachedUpdaterEligibility(
				t.Context(), f.local.root, f.launcher, tx, f.local.hosting, nil, 99999,
			)
			if err != nil {
				t.Fatalf("status=%s: eligibility failed: %v", status, err)
			}
			if res.proc.PID != 4242 || res.host.InstanceID != tx.DetachedInstanceID {
				t.Fatalf("captured result mismatch: %+v", res)
			}
		}
	})

	rejectCases := []struct {
		name   string
		mutate func(*testing.T, *linuxHostingFixture, registration, *selfupdate.Transaction, string, func()) func(string) (string, bool)
	}{
		{
			name: "foreground hosting mode rejected",
			mutate: func(t *testing.T, f *linuxHostingFixture, r registration, tx *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				t.Helper()
				if err := writeHostingRecord(f.local.root, hostingRecord{
					Schema: 1, Mode: hostingModeForeground, Workspace: r.Workspace, Connector: r.Connector,
					Workdir: r.Workdir, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: tx.DetachedInstanceID,
				}); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "owned systemd unit rejected without migration",
			mutate: func(_ *testing.T, f *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				f.setProbe(userManagerProbeResult{status: userManagerAvailable, unitOwnership: unitOwned})
				return nil
			},
		},
		{
			name: "manager probe error rejected",
			mutate: func(_ *testing.T, f *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				f.setProbe(userManagerProbeResult{status: userManagerError, reason: "dbus_denied", unitOwnership: unitAbsent})
				return nil
			},
		},
		{
			name: "unknown unit ownership rejected",
			mutate: func(_ *testing.T, f *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				f.setProbe(userManagerProbeResult{status: userManagerUnavailable, unitOwnership: unitUnknown})
				return nil
			},
		},
		{
			name: "non-detached transaction rejected",
			mutate: func(t *testing.T, _ *linuxHostingFixture, _ registration, tx *selfupdate.Transaction, txDir string, _ func()) func(string) (string, bool) {
				t.Helper()
				tx.DetachedInstanceID = ""
				if err := selfupdate.SaveTransaction(txDir, *tx); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "non-empty ServiceDefPath rejected",
			mutate: func(_ *testing.T, _ *linuxHostingFixture, _ registration, tx *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				tx.ServiceDefPath = "/tmp/memohd.service"
				return nil
			},
		},
		{
			name: "MEMOH_NO_AUTO_UPDATE=1 rejected",
			mutate: func(_ *testing.T, _ *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				return func(k string) (string, bool) {
					return "1", k == selfupdate.NoAutoUpdateEnv
				}
			},
		},
		{
			name: "dead old process rejected",
			mutate: func(_ *testing.T, _ *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, release func()) func(string) (string, bool) {
				release()
				return nil
			},
		},
		{
			name: "modified native binary digest rejected",
			mutate: func(t *testing.T, f *linuxHostingFixture, _ registration, _ *selfupdate.Transaction, _ string, _ func()) func(string) (string, bool) {
				t.Helper()
				writeTestExecFile(t, f.launcher, []byte("tampered-native-bin"))
				return nil
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			f, r, tx, txDir, release := setupDetachedTx(t)
			defer release()
			lookupEnv := tc.mutate(t, f, r, &tx, txDir, release)
			origBin, _ := os.ReadFile(f.launcher)

			driver := &stubHandoffDriver{}
			verifyOK := func(context.Context, string, string, uint64) error { return nil }
			gate := func(ctx context.Context, loaded selfupdate.Transaction) error {
				if tx.ServiceDefPath != "" {
					loaded.ServiceDefPath = tx.ServiceDefPath
				}
				_, gErr := checkLinuxDetachedUpdaterEligibility(ctx, f.local.root, f.launcher, loaded, f.local.hosting, lookupEnv, 99999)
				return gErr
			}
			if err := selfupdate.RunUpdaterTransactionWithGate(t.Context(), f.serviceDir, tx.ID, driver, verifyOK, gate); err == nil {
				t.Fatalf("%s: updater gate unexpectedly succeeded", tc.name)
			}
			if driver.cleanupCalled || driver.activateCalled {
				t.Fatalf("%s: driver mutated on rejection: cleanup=%t activate=%t", tc.name, driver.cleanupCalled, driver.activateCalled)
			}
			afterBin, _ := os.ReadFile(f.launcher)
			if string(afterBin) != string(origBin) {
				t.Fatalf("%s: native binary mutated on gate rejection", tc.name)
			}
			if _, statErr := os.Lstat(tx.BackupPath); statErr != nil {
				t.Fatalf("%s: backup binary was removed on gate rejection: %v", tc.name, statErr)
			}
			afterTx, loadErr := selfupdate.LoadTransaction(txDir)
			if loadErr != nil || afterTx.Phase != selfupdate.PhaseHandingOff {
				t.Fatalf("%s: transaction mutated on gate rejection: (%+v, %v)", tc.name, afterTx, loadErr)
			}
		})
	}

	t.Run("systemd gate rejects detached transaction", func(t *testing.T) {
		f, _, tx, _, release := setupDetachedTx(t)
		defer release()
		if err := checkLinuxUpdaterEligibility(t.Context(), f.serviceDir, tx, func(context.Context, string) userManagerProbeResult {
			return userManagerProbeResult{status: userManagerAvailable, unitOwnership: unitOwned}
		}, nil); err == nil {
			t.Fatal("systemd eligibility gate accepted a detached transaction")
		}
	})
}

func TestLifecycleCommandsRejectActiveUpdateWithoutMutation(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T, *linuxHostingFixture) func()
	}{
		{
			name: "active durable transaction",
			setup: func(t *testing.T, f *linuxHostingFixture) func() {
				t.Helper()
				txID := selfupdate.NewTransactionID()
				txDir := selfupdate.TxDir(f.serviceDir, txID)
				if err := os.MkdirAll(txDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := selfupdate.SaveTransaction(txDir, selfupdate.Transaction{
					Schema: 1, ID: txID, Phase: selfupdate.PhaseHandingOff, TargetVersion: "2.0.1",
				}); err != nil {
					t.Fatal(err)
				}
				return func() {}
			},
		},
		{
			name: "held update lock U",
			setup: func(t *testing.T, f *linuxHostingFixture) func() {
				t.Helper()
				held := make(chan struct{})
				done := make(chan struct{})
				releaseU := make(chan struct{})
				go func() {
					defer close(done)
					_ = selfupdate.WithUpdateLock(f.local.root, func() error {
						close(held)
						<-releaseU
						return nil
					})
				}()
				<-held
				return func() {
					close(releaseU)
					<-done
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLinuxHostingFixture(t)
			r := registration{
				Server:    "https://api.example",
				Connector: "https://connector.example",
				Workspace: testWorkspace,
				Workdir:   f.project,
			}
			if err := f.local.write(r); err != nil {
				t.Fatal(err)
			}
			instID, _ := newInstanceID()
			releaseDaemon := f.startFakeHostedDaemon(t, r, hostingModeDetached, instID, 4343, 999, 1, 2)
			defer releaseDaemon()

			var credFile string
			var origCred []byte
			_ = credFile
			_ = origCred

			origHost, _ := os.ReadFile(filepath.Join(f.serviceDir, runtimeDirName, hostingFileName))
			origProc, _ := os.ReadFile(filepath.Join(f.serviceDir, runtimeDirName, processFileName))
			origReg, _ := os.ReadFile(filepath.Join(f.serviceDir, registrationFile))

			cleanupUpdate := tc.setup(t, f)
			defer cleanupUpdate()

			if err := f.local.linuxStop(t.Context(), io.Discard); err == nil {
				t.Fatalf("%s: linuxStop succeeded during active update", tc.name)
			}
			if err := f.local.linuxUnregister(t.Context(), io.Discard); err == nil {
				t.Fatalf("%s: linuxUnregister succeeded during active update", tc.name)
			}
			if err := f.local.setup(t.Context(), pairing{server: r.Server, connector: r.Connector, workdir: r.Workdir}, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
				t.Fatalf("%s: setup succeeded during active update", tc.name)
			}
			if err := checkNoActiveUpdate(f.local.root); err == nil {
				t.Fatalf("%s: checkNoActiveUpdate returned nil", tc.name)
			}

			wsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
			if st, _, _, lockErr := probeWorkspaceLock(wsDir); lockErr != nil || st != lockProbeHeld {
				t.Fatalf("%s: workspace lock altered during active update guard: state=%v err=%v", tc.name, st, lockErr)
			}
			gotHost, _ := os.ReadFile(filepath.Join(f.serviceDir, runtimeDirName, hostingFileName))
			gotProc, _ := os.ReadFile(filepath.Join(f.serviceDir, runtimeDirName, processFileName))
			gotReg, _ := os.ReadFile(filepath.Join(f.serviceDir, registrationFile))
			if !bytes.Equal(gotHost, origHost) || !bytes.Equal(gotProc, origProc) || !bytes.Equal(gotReg, origReg) {
				t.Fatalf("%s: runtime or registration files were mutated during active update", tc.name)
			}
			if credFile != "" {
				gotCred, _ := os.ReadFile(credFile)
				if !bytes.Equal(gotCred, origCred) {
					t.Fatalf("%s: credential file was mutated during active update", tc.name)
				}
			}
		})
	}
}

func TestDetachedNoAutoUpdateStatusPolicyAndMandatoryExit(t *testing.T) {
	f := newLinuxHostingFixture(t)
	prevBuild := clientversion.Build
	clientversion.Build = "1.0.0"
	t.Cleanup(func() { clientversion.Build = prevBuild })

	r := registration{
		Server:    "https://api.example",
		Connector: "https://connector.example",
		Workspace: testWorkspace,
		Workdir:   f.project,
	}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}
	platform, _, _ := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if err := selfupdate.Save(f.local.root, selfupdate.Installation{
		Schema: 1, Source: selfupdate.SourceOSSHTTPS, BaseURL: "https://cdn.example/cli",
		Channel: clientdist.ChannelStable, Platform: platform, Native: f.launcher, AutoUpdate: true,
	}); err != nil {
		t.Fatal(err)
	}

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
	t.Cleanup(func() { _ = wLock.Release() })

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	instID, _ := newInstanceID()
	lockPath := filepath.Join(wsDir, statelock.FileName)
	srv := startControlServer(controlServerConfig{
		listener:     ln,
		instanceID:   instID,
		mode:         hostingModeDetached,
		pid:          5555,
		uid:          f.uid,
		stateDir:     wsDir,
		updatePolicy: updatePolicyDisabled,
		lockHeld: func() bool {
			info, statErr := os.Lstat(lockPath)
			return statErr == nil && wLock.Matches(info)
		},
		peerCred: func(net.Conn) (peerCredentials, error) {
			return peerCredentials{uid: f.uid, pid: os.Getpid()}, nil
		},
	})
	t.Cleanup(srv.close)

	lockInfo, _ := os.Lstat(lockPath)
	lockDev, lockIno, _ := fileDevIno(lockInfo)
	f.mu.Lock()
	f.liveProcs[5555] = liveProcessInfo{alive: true, uid: f.uid, pid: 5555, startTicks: 100, exeDev: 7, exeIno: 8}
	f.ctrlAddrs[instID] = ln.Addr().String()
	f.peerOverride = func(net.Conn) (peerCredentials, error) {
		return peerCredentials{uid: f.uid, pid: 5555}, nil
	}
	f.mu.Unlock()
	if err = writeHostingRecord(f.local.root, hostingRecord{
		Schema: 1, Mode: hostingModeDetached, Workspace: r.Workspace, Connector: r.Connector,
		Workdir: r.Workdir, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
	}); err != nil {
		t.Fatal(err)
	}
	if err = writeProcessRecord(f.local.root, processRecord{
		Schema: 1, InstanceID: instID, Mode: hostingModeDetached, UID: f.uid, PID: 5555,
		BootID: f.bootID, StartTicks: 100, ExeDev: 7, ExeIno: 8, StateDir: wsDir, LockDev: lockDev, LockIno: lockIno,
	}); err != nil {
		t.Fatal(err)
	}

	// Status reports the daemon's real running policy ("disabled"), not the status caller's shell env.
	report, _, statusErr := f.local.linuxStatusReport(t.Context(), func(string) (string, bool) { return "", false })
	if statusErr != nil || report.Service != "running" || report.Mode != "detached" || report.AutoStart || report.UpdatePolicy != string(updatePolicyDisabled) {
		t.Fatalf("status with disabled running daemon = (%+v, err=%v), want running detached auto_start=false update_policy=disabled", report, statusErr)
	}

	// Read-only status inspection works even while registration lock G is held.
	roLocal, err := openLinuxStatusInstallation(f.launcher)
	if err != nil {
		t.Fatalf("openLinuxStatusInstallation while G held failed: %v", err)
	}
	defer roLocal.close()
	roLocal.hosting = f.local.hosting
	var out, diag bytes.Buffer
	code := roLocal.statusJSON(t.Context(), f.launcher, &out, &diag)
	var payload daemonStatusJSON
	if uErr := json.Unmarshal(out.Bytes(), &payload, json.RejectUnknownMembers(true)); uErr != nil {
		t.Fatalf("unmarshal read-only status JSON %q: %v", out.String(), uErr)
	}
	if code != clikit.ExitOK || payload.Mode != "detached" || payload.AutoStart || payload.UpdatePolicy != "disabled" || payload.Update.State != selfupdate.StateIdle {
		t.Fatalf("read-only status JSON = (%+v, code=%d)", payload, code)
	}

	if err = wLock.Release(); err != nil {
		t.Fatal(err)
	}
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, requiredVersionServer{minimum: clientversion.Number() + 1})
	iamv1connect.RegisterNativeSessionServiceHandler(rpc, &detachedFakeIAMServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	reqSrv := httptest.NewServer(mux)
	t.Cleanup(reqSrv.Close)

	seedTestOwnerLinkBinding(t, f.serviceDir, reqSrv.URL, testWorkspace, "wcr_detached_1")
	cfg := config{
		server: reqSrv.URL, apiServer: reqSrv.URL, workspaceID: testWorkspace, workdir: f.project, fileRoot: f.project,
		stateDir: wsDir, serviceDir: f.serviceDir,
	}
	var errBuf bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- serveWithUpdatesContext(
			t.Context(), f.launcher, runPolicy{mode: hostingModeDetached, update: updatePolicyManual}, true, cfg, &errBuf,
			func(k string) (string, bool) { return "1", k == selfupdate.NoAutoUpdateEnv },
		)
	}()
	select {
	case exitCode := <-doneCh:
		if exitCode != clikit.ExitUnavailable {
			t.Fatalf("disabled detached mandatory exit code = %d, want ExitUnavailable (%d)", exitCode, clikit.ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disabled detached mandatory handler hung instead of exiting ExitUnavailable")
	}
	st, err := selfupdate.LoadState(f.local.root)
	if err != nil || st.State != selfupdate.StateManualUpdateRequired {
		t.Fatalf("update state after disabled mandatory exit = (%+v, err=%v), want manual_update_required", st, err)
	}

	var cardOut bytes.Buffer
	setupCard{
		name: "detached-optout", dir: f.project, account: "alice",
		localReady: true, mode: hostingModeDetached, updatePolicy: updatePolicyDisabled,
	}.print(&cardOut)
	if !strings.Contains(cardOut.String(), "Disabled") || !strings.Contains(cardOut.String(), selfupdate.NoAutoUpdateEnv+"=1") {
		t.Fatalf("setupCard disabled output missing notice: %q", cardOut.String())
	}
}

func TestDaemonUpdaterLockSerializationAndWaitReadyReconciliation(t *testing.T) {
	newUpdaterFixture := func(t *testing.T) (*linuxHostingFixture, *daemonUpdater, *fakeWatcherDriver, selfupdate.Plan) {
		t.Helper()
		f := newLinuxHostingFixture(t)
		prevBuild := clientversion.Build
		clientversion.Build = "2.0.0"
		t.Cleanup(func() { clientversion.Build = prevBuild })

		platform, _, _ := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
		inst := selfupdate.Installation{
			Schema: 1, Source: selfupdate.SourceOSSHTTPS, BaseURL: "https://cdn.example/cli",
			Channel: clientdist.ChannelStable, Platform: platform, Native: f.launcher, AutoUpdate: true,
		}
		if err := selfupdate.Save(f.local.root, inst); err != nil {
			t.Fatal(err)
		}
		instID, _ := newInstanceID()
		if err := writeHostingRecord(f.local.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: testWorkspace, Connector: "https://connector.example",
			Workdir: f.project, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		f.local.close()

		root, err := os.OpenRoot(f.serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		driver := &fakeWatcherDriver{}
		u := newDaemonUpdaterWithDriver(f.serviceDir, root, f.launcher, inst, driver, "", instID, nil)
		u.readyTimeout = 150 * time.Millisecond
		newBin := []byte("v2-binary-bytes")
		sum := sha256.Sum256(newBin)
		u.downloader = func(_ context.Context, _ clientdist.ResolvedRelease, _, dst string) (int64, string, error) {
			writeTestExecFile(t, dst, newBin)
			return int64(len(newBin)), hex.EncodeToString(sum[:]), nil
		}
		u.verifier = func(context.Context, string, string, uint64) error { return nil }
		plan := selfupdate.Plan{
			TargetVersion:   "2.0.1",
			TargetRelease:   2_000_000_000_001,
			RequiredRelease: 0,
			Release: clientdist.ResolvedRelease{
				BaseURL: inst.BaseURL,
				Manifest: clientdist.Manifest{
					Schema:        clientdist.SchemaVersion,
					Product:       clientdist.ProductName,
					Version:       "2.0.1",
					Channel:       clientdist.ChannelStable,
					ClientRelease: "2000000000001",
				},
			},
		}
		return f, u, driver, plan
	}

	t.Run("contended G lock defers cleanly without blocking or mutating state", func(t *testing.T) {
		f, u, _, plan := newUpdaterFixture(t)
		heldG, err := openInstallation(f.launcher, f.serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		defer heldG.close()

		if hErr := u.handoff(t.Context(), plan); !errors.Is(hErr, errUpdateDeferred) {
			t.Fatalf("handoff while G held = %v, want errUpdateDeferred", hErr)
		}
		st, err := selfupdate.LoadState(u.serviceRoot)
		if err != nil || st.State != selfupdate.StateIdle {
			t.Fatalf("state mutated while G held: (%+v, %v)", st, err)
		}
	})

	t.Run("WaitReady timeout with unproven updater exit fails closed preserving recovery evidence", func(t *testing.T) {
		_, u, driver, plan := newUpdaterFixture(t)
		driver.exited = false
		hErr := u.handoff(t.Context(), plan)
		if !errors.Is(hErr, errHandoffUncertain) {
			t.Fatalf("handoff unproven timeout = %v, want errHandoffUncertain", hErr)
		}
		txDir := selfupdate.TxDir(u.serviceDir, driver.lastTx.ID)
		tx, err := selfupdate.LoadTransaction(txDir)
		if err != nil || tx.Phase != selfupdate.PhaseHandingOff {
			t.Fatalf("tx mutated on uncertain handoff: (%+v, %v)", tx, err)
		}
		if _, statErr := os.Lstat(tx.BackupPath); statErr != nil {
			t.Fatalf("backup removed on uncertain handoff: %v", statErr)
		}
		st, err := selfupdate.LoadState(u.serviceRoot)
		if err != nil || st.State != selfupdate.StateHandingOff {
			t.Fatalf("state overwritten on uncertain handoff: (%+v, %v)", st, err)
		}
	})

	t.Run("WaitReady timeout with proven exited updater reclaims tx and cleans only owned artifacts", func(t *testing.T) {
		f, u, driver, plan := newUpdaterFixture(t)
		unrelatedFile := filepath.Join(filepath.Dir(f.launcher), ".memoh.unrelated.keep")
		if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		doneCh := make(chan struct{})
		close(doneCh)
		driver.doneCh = doneCh
		driver.exited = true

		hErr := u.handoff(t.Context(), plan)
		if hErr == nil || errors.Is(hErr, errHandoffUncertain) {
			t.Fatalf("handoff proven-exited timeout = %v, want recoverable handoff error", hErr)
		}
		txDir := selfupdate.TxDir(u.serviceDir, driver.lastTx.ID)
		tx, err := selfupdate.LoadTransaction(txDir)
		if err != nil || tx.Phase != selfupdate.PhaseRolledBack {
			t.Fatalf("reclaimed tx = (%+v, %v), want rolled_back", tx, err)
		}
		if _, statErr := os.Lstat(tx.BackupPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("owned backup file not removed after reclaim: %v", statErr)
		}
		if _, statErr := os.Lstat(tx.StagedPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("owned staged file not removed after reclaim: %v", statErr)
		}
		if _, statErr := os.Lstat(unrelatedFile); statErr != nil {
			t.Fatalf("unrelated sibling file was removed during reclaim: %v", statErr)
		}
		st, err := selfupdate.LoadState(u.serviceRoot)
		if err != nil || st.State != selfupdate.StateBackoff {
			t.Fatalf("state after reclaim = (%+v, %v), want backoff", st, err)
		}
	})

	t.Run("reloadState picks up finalized rejected version and handleDetachedMandatory returns cleanly when disabled", func(t *testing.T) {
		_, u, _, _ := newUpdaterFixture(t)
		if err := selfupdate.SaveState(u.serviceRoot, selfupdate.State{
			Schema: 1, State: selfupdate.StateBackoff, CurrentVersion: "2.0.0",
			TargetVersion: "2.0.1", RejectedVersion: "2.0.1",
			NextAttemptAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
		u.reloadState()
		if got := u.scheduler().State().RejectedVersion; got != "2.0.1" {
			t.Fatalf("reloadState RejectedVersion = %q, want 2.0.1", got)
		}
		u.enabled = false
		if handedOff, code := u.handleDetachedMandatory(t.Context(), 2_000_000_000_001, io.Discard); handedOff || code != clikit.ExitUnavailable {
			t.Fatalf("disabled handleDetachedMandatory = (%t, %d), want (false, ExitUnavailable)", handedOff, code)
		}
	})
}

func TestLaunchDetachedForUpdateValidationAndCommitKind(t *testing.T) {
	f := newLinuxHostingFixture(t)
	r := registration{
		Server:    "https://api.example",
		Connector: "https://connector.example",
		Workspace: testWorkspace,
		Workdir:   f.project,
	}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}

	txID := selfupdate.NewTransactionID()
	oldInstID, _ := newInstanceID()
	badTx := selfupdate.Transaction{ID: txID, Installation: selfupdate.Installation{Native: f.launcher}}
	if _, _, err := f.local.launchDetachedForUpdate(t.Context(), r, badTx, false); err == nil {
		t.Fatal("launchDetachedForUpdate accepted transaction without DetachedInstanceID")
	}

	goodTx := selfupdate.Transaction{
		ID:                 txID,
		DetachedInstanceID: oldInstID,
		Installation:       selfupdate.Installation{Native: f.launcher},
	}
	var gotCommits []detachedCommitMsg
	f.local.hosting.startDetachedWithCommit = func(_ context.Context, inst *installation, reg registration, newID, wsDir string, commit detachedCommitMsg) error {
		gotCommits = append(gotCommits, commit)
		if err := writeHostingRecord(inst.root, hostingRecord{
			Schema: 1, Mode: hostingModeDetached, Workspace: reg.Workspace, Connector: reg.Connector,
			Workdir: reg.Workdir, Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: newID,
		}); err != nil {
			return err
		}
		return writeProcessRecord(inst.root, processRecord{
			Schema: 1, InstanceID: newID, Mode: hostingModeDetached, UID: f.uid, PID: 7070,
			BootID: f.bootID, StartTicks: 100, ExeDev: 1, ExeIno: 2, StateDir: wsDir,
		})
	}

	for _, restoring := range []bool{false, true} {
		hostRec, procRec, err := f.local.launchDetachedForUpdate(t.Context(), r, goodTx, restoring)
		if err != nil || hostRec.Phase != hostingPhaseReady || procRec.InstanceID != hostRec.InstanceID {
			t.Fatalf("launchDetachedForUpdate(restoring=%t) = (%+v, %+v, %v)", restoring, hostRec, procRec, err)
		}
	}
	if len(gotCommits) != 2 ||
		gotCommits[0] != (detachedCommitMsg{TransactionID: txID, ActivationKind: activationKindUpdateTarget}) ||
		gotCommits[1] != (detachedCommitMsg{TransactionID: txID, ActivationKind: activationKindUpdateRollback}) {
		t.Fatalf("got commits = %+v", gotCommits)
	}
}

func TestAfterCloseBlocksHandoffOnDrainStoreCloseError(t *testing.T) {
	closeErr := errors.New("flush failed")
	got := afterClose(daemon.ErrLocalUpdateDrain, closeErr)
	if !errors.Is(got, closeErr) || errors.Is(got, daemon.ErrLocalUpdateDrain) {
		t.Fatalf("afterClose(ErrLocalUpdateDrain, closeErr) = %v, want closeErr without ErrLocalUpdateDrain", got)
	}
}

func (*detachedFakeIAMServer) IssueNativeTicket(_ context.Context, req *iamv1.IssueNativeTicketRequest) (*iamv1.IssueNativeTicketResponse, error) {
	return &iamv1.IssueNativeTicketResponse{
		AccessToken:       "mc_ntl_test_ticket",
		TicketId:          "tkt_detached_1",
		TenantId:          req.GetTenantId(),
		ContextGeneration: req.GetExpectedContextGeneration(),
		ExpiresAt:         timestamppb.New(time.Now().Add(5 * time.Minute)),
	}, nil
}
