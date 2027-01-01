package cliapp

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"github.com/creack/pty"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	replaceOldWS   = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	replaceNewWS   = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	replaceThirdWS = "wks_01j9bjq7rkf0tbgt3a5c7w2ncf"
	replaceOrph1WS = "wks_01j9bjq7rkf0tbgt3a5c7w2ncg"
	replaceOrph2WS = "wks_01j9bjq7rkf0tbgt3a5c7w2nch"
)

// Release the previous holder when the first failed attempt starts the wait.
// Cancel as soon as a subsequent attempt has actually acquired the lock.
type cancelOnReacquire struct {
	context.Context
	previous *statelock.Lock
	dir      string
	cancel   context.CancelFunc
	released atomic.Bool
}

type replaceFixture struct {
	t          *testing.T
	base       string
	home       string
	project    string
	otherProj  string
	serviceDir string
	launcher   string
	local      *installation

	mu               sync.Mutex
	events           []string
	confirmCalls     int
	lastSummary      replacementSummary
	confirmErr       error
	serviceSnap      service.Snapshot
	serviceOnline    bool
	failUnregister   bool
	failActivate     bool
	failRemoveOldErr error
	manageCalls      int
	purgedTargets    []string
}

func (c *cancelOnReacquire) Deadline() (time.Time, bool) {
	_ = c.previous.Release()
	c.released.Store(true)
	return c.Context.Deadline()
}

func (c *cancelOnReacquire) Err() error {
	if c.released.Load() {
		lock, err := statelock.Acquire(c.dir)
		if errors.Is(err, statelock.ErrHeld) {
			c.cancel()
		} else if err == nil {
			_ = lock.Release()
		}
	}
	return c.Context.Err()
}

func newReplaceFixture(t *testing.T) *replaceFixture {
	t.Helper()
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	otherProj := filepath.Join(base, "other-project")
	binDir := filepath.Join(home, ".local", "bin")
	cfgHome := filepath.Join(home, ".config")
	stateHome := filepath.Join(home, ".local", "state")
	for _, d := range []string{home, project, otherProj, binDir, cfgHome, stateHome} {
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
	writeTestExecFile(t, launcher, []byte("native-memoh"))
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	local.hosting = hostingOps{
		nonSystemd:       false,
		stopWaitTimeout:  150 * time.Millisecond,
		stopPollInterval: 10 * time.Millisecond,
	}
	t.Cleanup(local.close)

	f := &replaceFixture{
		t:             t,
		base:          base,
		home:          home,
		project:       project,
		otherProj:     otherProj,
		serviceDir:    serviceDir,
		launcher:      launcher,
		local:         local,
		serviceSnap:   service.Snapshot{State: service.SnapshotAbsent},
		serviceOnline: true,
	}
	f.wireHooks()
	return f
}

func (f *replaceFixture) ensureOpenLocal() *installation {
	f.t.Helper()
	if f.local != nil && f.local.valid() {
		return f.local
	}
	local, err := openInstallation(f.launcher, f.serviceDir)
	if err != nil {
		f.t.Fatalf("reopen fixture installation: %v", err)
	}
	local.hosting = hostingOps{
		nonSystemd:       false,
		stopWaitTimeout:  150 * time.Millisecond,
		stopPollInterval: 10 * time.Millisecond,
	}
	f.t.Cleanup(local.close)
	f.local = local
	f.wireHooks()
	return f.local
}

func (f *replaceFixture) runSetup(ctx context.Context, p pairing, stdin *os.File, out, diag io.Writer) error {
	local := f.ensureOpenLocal()
	active, _, err := local.setupMachineReopen(ctx, withTestSession(p), stdin, out, diag)
	if active != nil && active != local {
		f.t.Cleanup(active.close)
		f.local = active
	}
	return err
}

func (f *replaceFixture) readReg() (registration, bool, error) {
	return readSavedRegistration(f.serviceDir)
}

func (f *replaceFixture) readStaged() (setupReplacementRecord, bool, error) {
	root, err := os.OpenRoot(f.serviceDir)
	if err != nil {
		return setupReplacementRecord{}, false, err
	}
	defer func() { _ = root.Close() }()
	return readReplacementFromRoot(root)
}

func (f *replaceFixture) wireHooks() {
	f.local.confirm = func(_ context.Context, s replacementSummary) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.confirmCalls++
		f.lastSummary = s
		f.events = append(f.events, "confirm")
		return f.confirmErr
	}
	f.local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.serviceSnap, nil
	}
	f.local.purgeLegacyTarget = func(_ context.Context, origin, workspaceID string) (vault.PurgeResult, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "purge_legacy")
		if f.failRemoveOldErr != nil {
			return vault.PurgeResult{}, f.failRemoveOldErr
		}
		f.purgedTargets = append(f.purgedTargets, origin+"|"+workspaceID)
		return vault.PurgeResult{Removed: true}, nil
	}
	f.wireManageHook()
}

func (f *replaceFixture) wireManageHook() {
	statusCmd, err := service.Parse("status", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.local.manage = func(cmd service.Command, _ context.Context, launcher string, _ io.Writer) error {
		f.mu.Lock()
		f.manageCalls++
		snap := f.serviceSnap
		failUnreg := f.failUnregister
		failAct := f.failActivate
		online := f.serviceOnline
		f.mu.Unlock()
		if launcher != f.launcher {
			return errors.New("launcher mismatch")
		}
		if cmd == service.CheckAbsent() {
			f.recordEvent("check_absent")
			if snap.State != service.SnapshotAbsent {
				return errors.New("another daemon service is registered; inspect it with memoh daemon status")
			}
			return nil
		}
		if cmd == statusCmd {
			f.recordEvent("status")
			if snap.State != service.SnapshotOwned {
				return errors.New("daemon service is not active")
			}
			return nil
		}
		if snap.State == service.SnapshotOwned && cmd == snap.Unregister() {
			f.recordEvent("unregister")
			if failUnreg {
				return errors.New("unregister failed")
			}
			f.mu.Lock()
			f.serviceSnap = service.Snapshot{State: service.SnapshotAbsent}
			f.mu.Unlock()
			return nil
		}
		server, id, root := cmd.Pairing()
		if id == "" {
			f.recordEvent("preflight")
			return nil
		}
		f.recordEvent("activate:" + id)
		if failAct {
			return errors.New("service activation failed")
		}
		stateDir := filepath.Join(f.serviceDir, id)
		f.mu.Lock()
		f.serviceSnap = service.Snapshot{
			State:       service.SnapshotOwned,
			Running:     true,
			Launcher:    f.launcher,
			Server:      server,
			WorkspaceID: id,
			Workdir:     root,
			FileRoot:    root,
			StateDir:    stateDir,
		}
		f.mu.Unlock()
		if online {
			if confirm := setupConfirmation(config{stateDir: stateDir, workspaceID: id, server: server}); confirm != nil {
				confirm()
			}
		}
		return nil
	}
}

func (f *replaceFixture) recordEvent(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *replaceFixture) seedBoundRegistration(r registration, withOwnedService bool) {
	f.t.Helper()
	local := f.ensureOpenLocal()
	if r.legacyNoFilesDisabled {
		raw := []byte(`{"server":` + jsonQuote(f.t, r.Server) +
			`,"connector":` + jsonQuote(f.t, r.Connector) +
			`,"workspace_id":` + jsonQuote(f.t, r.Workspace) +
			`,"workdir":` + jsonQuote(f.t, r.Workdir) +
			`,"no_files":true}`)
		if err := store.WriteAtomicPrivateDurable(local.root, registrationFile, raw); err != nil {
			f.t.Fatal(err)
		}
	} else if err := local.write(r); err != nil {
		f.t.Fatal(err)
	}
	if withOwnedService {
		fileRoot := r.Workdir
		if r.legacyNoFilesDisabled {
			fileRoot = ""
		}
		f.mu.Lock()
		f.serviceSnap = service.Snapshot{
			State:         service.SnapshotOwned,
			Running:       true,
			Launcher:      f.launcher,
			Server:        r.Connector,
			WorkspaceID:   r.Workspace,
			Workdir:       r.Workdir,
			FileRoot:      fileRoot,
			StateDir:      filepath.Join(f.serviceDir, r.Workspace),
			LegacyNoFiles: r.legacyNoFilesDisabled,
		}
		f.mu.Unlock()
	}
}

func newSequencedPairingServer(t *testing.T, ids ...string) (*fakePairingServer, *httptest.Server) {
	t.Helper()
	var idx atomic.Int32
	svc := &fakePairingServer{
		onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
			n := int(idx.Add(1)) - 1
			var wsID string
			if n < len(ids) {
				wsID = ids[n]
			} else {
				wsID = wspub.NewWorkspaceID().String()
			}
			return &workspacev1.RedeemWorkspaceEnrollmentResponse{
				WorkspaceId:   wsID,
				WorkspaceName: req.GetName(),
				TenantId:      testTeamID,
				OwnerScope:    req.GetOwnerScope(),
				AttemptId:     req.GetAttemptId(),
			}, nil
		},
	}
	return svc, enrollmentServer(t, svc, false)
}

func TestSetupReplacementFreshInstallNoPrompt(t *testing.T) {
	f := newReplaceFixture(t)
	svc, srv := newSequencedPairingServer(t, replaceNewWS)
	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    srv.URL,
		connector: "https://connector.example",
		name:      "fresh-box",
		workdir:   f.project,
	}
	var out bytes.Buffer
	if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &out); err != nil {
		t.Fatalf("fresh setup failed: %v", err)
	}
	if f.confirmCalls != 0 {
		t.Fatalf("fresh install called confirm %d times, want 0", f.confirmCalls)
	}
	if svc.calls.Load() != 1 {
		t.Fatalf("redemption calls = %d, want 1", svc.calls.Load())
	}
	got, ok, err := f.local.read()
	if err != nil || !ok || got.Workspace != replaceNewWS {
		t.Fatalf("registration = (%+v, %t, %v), want %s", got, ok, err, replaceNewWS)
	}
	if _, exists, rErr := f.local.readReplacement(); rErr != nil || exists {
		t.Fatalf("unexpected setup-replacement.json after fresh setup: exists=%t err=%v", exists, rErr)
	}
}

func TestSetupReplacementPendingRegistration(t *testing.T) {
	for _, sameTarget := range []bool{true, false} {
		name := "different target"
		if sameTarget {
			name = "same target"
		}
		t.Run(name, func(t *testing.T) {
			f := newReplaceFixture(t)
			svc, srv := newSequencedPairingServer(t, replaceNewWS)
			pending := registration{
				Server:    srv.URL,
				Connector: "https://old-conn.example",
				Workspace: "",
				Workdir:   f.project,
			}
			if err := f.local.write(pending); err != nil {
				t.Fatal(err)
			}
			targetConn := "https://new-conn.example"
			targetDir := f.otherProj
			if sameTarget {
				targetConn = pending.Connector
				targetDir = pending.Workdir
			}
			p := pairing{
				scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				server:    srv.URL,
				connector: targetConn,
				name:      "pending-box",
				workdir:   targetDir,
			}

			// Decline: 0 RPCs, stdin untouched, pending intact.
			f.confirmErr = ErrReplacementDeclined
			rawCode := enrollmentToken(t)
			stdin := credentialPipe(t, rawCode+"\n")
			if err := f.runSetup(t.Context(), p, stdin, io.Discard, io.Discard); !errors.Is(err, ErrReplacementDeclined) {
				t.Fatalf("declined pending replacement = %v, want ErrReplacementDeclined", err)
			}
			unread, _ := io.ReadAll(stdin)
			if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 || f.confirmCalls != 1 {
				t.Fatalf("decline side effects: unreadMatch=%t calls=%d confirms=%d", string(unread) == rawCode+"\n", svc.calls.Load(), f.confirmCalls)
			}
			if f.lastSummary.Kind != existingKindPending {
				t.Fatalf("summary kind = %q, want pending", f.lastSummary.Kind)
			}
			if got, ok, err := f.readReg(); err != nil || !ok || got != pending {
				t.Fatalf("pending registration mutated on decline: %+v ok=%t err=%v", got, ok, err)
			}
			if _, exists, _ := f.readStaged(); exists {
				t.Fatal("declined replacement wrote setup-replacement.json")
			}

			// Accept: 1 redemption, replaces cleanly.
			f.confirmErr = nil
			f.confirmCalls = 0
			var out bytes.Buffer
			if err := f.runSetup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &out); err != nil {
				t.Fatalf("accepted pending replacement failed: %v", err)
			}
			if f.confirmCalls != 1 || svc.calls.Load() != 1 {
				t.Fatalf("confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
			}
			got, ok, err := f.readReg()
			if err != nil || !ok || got.Workspace != replaceNewWS || got.Connector != targetConn || got.Workdir != targetDir {
				t.Fatalf("registration after pending replace = (%+v, %t, %v)", got, ok, err)
			}
			if _, exists, err := f.readStaged(); err != nil || exists {
				t.Fatalf("setup-replacement.json remained after clean replacement: exists=%t err=%v", exists, err)
			}
		})
	}
}

func TestSetupReplacementBoundMatrixAndOrdering(t *testing.T) {
	cases := []struct {
		name          string
		sameTarget    bool
		legacyNoFiles bool
	}{
		{"same target", true, false},
		{"different target", false, false},
		{"legacy no_files true", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplaceFixture(t)
			svc, srv := newSequencedPairingServer(t, replaceNewWS)
			oldReg := registration{
				Server:                srv.URL,
				Connector:             "https://old-conn.example",
				Workspace:             replaceOldWS,
				Workdir:               f.project,
				legacyNoFilesDisabled: tc.legacyNoFiles,
			}
			f.seedBoundRegistration(oldReg, true)
			newConn := "https://new-conn.example"
			newDir := f.otherProj
			if tc.sameTarget {
				newConn = oldReg.Connector
				newDir = oldReg.Workdir
			}
			p := pairing{
				scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT,
				server:    srv.URL,
				connector: newConn,
				name:      "replaced-box",
				workdir:   newDir,
			}

			// Decline leaves everything untouched.
			f.confirmErr = ErrReplacementDeclined
			rawCode := enrollmentToken(t)
			stdin := credentialPipe(t, rawCode+"\n")
			if err := f.runSetup(t.Context(), p, stdin, io.Discard, io.Discard); !errors.Is(err, ErrReplacementDeclined) {
				t.Fatalf("declined bound replacement = %v, want ErrReplacementDeclined", err)
			}
			unread, _ := io.ReadAll(stdin)
			if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 || f.confirmCalls != 1 {
				t.Fatalf("decline side effects: unreadMatch=%t calls=%d confirms=%d", string(unread) == rawCode+"\n", svc.calls.Load(), f.confirmCalls)
			}
			if f.lastSummary.Kind != existingKindRegistered || f.lastSummary.CurrentWorkspace != replaceOldWS || f.lastSummary.CurrentLegacyNoFiles != tc.legacyNoFiles {
				t.Fatalf("unexpected confirmation summary: %+v", f.lastSummary)
			}
			if f.serviceSnap.State != service.SnapshotOwned || f.serviceSnap.WorkspaceID != replaceOldWS {
				t.Fatal("decline mutated old service")
			}

			// Accept replaces cleanly with strict ordering:
			// confirm -> preflight -> unregister(old) -> check_absent -> activate(new) -> purge_legacy.
			f.confirmErr = nil
			f.confirmCalls = 0
			f.events = nil
			var out, diag bytes.Buffer
			if err := f.runSetup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &diag); err != nil {
				t.Fatalf("accepted bound replacement failed: %v", err)
			}
			if f.confirmCalls != 1 || svc.calls.Load() != 1 {
				t.Fatalf("confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
			}
			idxUnreg := slices.Index(f.events, "unregister")
			idxAbsent := slices.Index(f.events, "check_absent")
			idxAct := slices.Index(f.events, "activate:"+replaceNewWS)
			idxPurge := slices.Index(f.events, "purge_legacy")
			if idxUnreg < 0 || idxAbsent < 0 || idxAct < 0 || idxPurge < 0 {
				t.Fatalf("missing required lifecycle events: %v", f.events)
			}
			if idxUnreg >= idxAbsent || idxAbsent >= idxAct || idxAct >= idxPurge {
				t.Fatalf("invalid replacement order (unreg=%d absent=%d act=%d purge=%d): %v", idxUnreg, idxAbsent, idxAct, idxPurge, f.events)
			}
			got, ok, err := f.readReg()
			if err != nil || !ok || got.Workspace != replaceNewWS || got.TenantID != testTeamID || got.OwnerScope != scopeTenantValue || got.legacyNoFilesDisabled {
				t.Fatalf("new registration = (%+v, %t, %v)", got, ok, err)
			}
			rawReg, _ := f.local.root.ReadFile(registrationFile)
			if bytes.Contains(rawReg, []byte(`"no_files"`)) {
				t.Fatalf("new registration leaked legacy no_files: %q", rawReg)
			}
			if _, exists, rErr := f.readStaged(); rErr != nil || exists {
				t.Fatalf("setup-replacement.json left behind after clean replacement: exists=%t err=%v", exists, rErr)
			}
		})
	}
}

func TestSetupReplacementReleasesLockGAndFreezesSameOriginWorkspaceBinding(t *testing.T) {
	f := newReplaceFixture(t)
	svc, srv := newSequencedPairingServer(t, replaceNewWS)
	oldReg := registration{
		Server:    srv.URL,
		Connector: srv.URL,
		Workspace: replaceOldWS,
		Workdir:   f.project,
	}
	f.seedBoundRegistration(oldReg, true)
	seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_old_native_1")

	var lockFreeDuringConfirm bool
	f.local.confirm = func(context.Context, replacementSummary) error {
		probe, err := openInstallation(f.launcher, f.serviceDir)
		if err == nil {
			lockFreeDuringConfirm = true
			probe.close()
		}
		return nil
	}
	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    srv.URL,
		connector: oldReg.Connector,
		name:      "same-origin-replace",
		workdir:   f.project,
	}
	var out, diag bytes.Buffer
	active, outcome, err := f.local.setupMachineReopen(t.Context(), withTestSession(p), credentialPipe(t, enrollmentToken(t)+"\n"), &out, &diag)
	if active != nil && active != f.local {
		t.Cleanup(active.close)
		f.local = active
	}
	if err != nil {
		t.Fatalf("same-origin workspace replacement failed: %v", err)
	}
	if !lockFreeDuringConfirm {
		t.Fatal("registration lock G was not released during interactive replacement confirmation")
	}
	if svc.calls.Load() != 1 {
		t.Fatalf("redemption calls = %d, want 1", svc.calls.Load())
	}
	sum, found, err := ownerauth.ReadStateSummary(f.serviceDir)
	if err != nil || !found || sum.Mode != owneripc.ModeActive || sum.LinkBinding != nil {
		t.Fatalf("same-origin workspace replacement must freeze old LinkBinding while keeping valid root session: (%+v, %t, %v)", sum, found, err)
	}
	if outcome.replaceSessionWorkspaceID != replaceOldWS || outcome.replaceSessionCredentialID != "wcr_old_native_1" {
		t.Fatalf("expected frozen old native binding metadata in outcome, got %+v", outcome)
	}
}

func TestSetupReplacementFailureMatrix(t *testing.T) {
	t.Run("bad code after confirm preserves existing binding and zero rpc", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.runSetup(t.Context(), p, credentialPipe(t, "not-a-valid-code\n"), io.Discard, io.Discard)
		if clikit.ExitCode(err) != clikit.ExitDataErr || svc.calls.Load() != 0 {
			t.Fatalf("bad code = (err=%v calls=%d), want ExitDataErr and 0 calls", err, svc.calls.Load())
		}
		if got, ok, rErr := f.readReg(); rErr != nil || !ok || got != oldReg {
			t.Fatalf("old binding damaged after bad code: %+v ok=%t err=%v", got, ok, rErr)
		}
		if _, exists, _ := f.readStaged(); exists {
			t.Fatal("bad code wrote setup-replacement.json")
		}
	})

	t.Run("server 4xx refusal removes attempt and restores superseded prior note", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc := &fakePairingServer{onRedeem: func(*workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
			return nil, connectrpc.NewError(connectrpc.CodeUnauthenticated, "expired")
		}}
		srv := enrollmentServer(t, svc, false)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		priorNote := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			Previous:           buildPreviousRecord(oldReg, true),
			RequestedServer:    srv.URL,
			RequestedConnector: "https://prior-attempt.example",
			RequestedWorkdir:   f.project,
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
		}
		if err := f.local.writeReplacement(priorNote); err != nil {
			t.Fatal(err)
		}
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: "https://new-attempt.example", name: "box", workdir: f.project}
		if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
			t.Fatal("expected refusal error")
		}
		if svc.calls.Load() != 1 {
			t.Fatalf("calls=%d", svc.calls.Load())
		}
		if !strings.Contains(f.lastSummary.PriorPendingAttempt, "https://prior-attempt.example") {
			t.Fatalf("confirmation summary missed prior attempt: %+v", f.lastSummary)
		}
		restored, exists, err := f.readStaged()
		if err != nil || !exists || !restored.equal(priorNote) {
			t.Fatalf("prior note not restored after 4xx refusal: got=%+v exists=%t err=%v", restored, exists, err)
		}
		got, ok, _ := f.readReg()
		if !ok || got != oldReg || f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatal("old registration or service mutated on refusal")
		}
	})

	t.Run("uncertain dropped reply keeps setup-replacement.json and preserves old binding", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, true)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "not confirmed") {
			t.Fatalf("dropped reply error = %v, want uncertain error", err)
		}
		rec, exists, rErr := f.readStaged()
		if rErr != nil || !exists || rec.NewWorkspaceID != "" || rec.ReceiptConfirmed || rec.AttemptID == "" {
			t.Fatalf("uncertain setup-replacement.json = (%+v, exists=%t, err=%v)", rec, exists, rErr)
		}
		if got, ok, _ := f.readReg(); !ok || got != oldReg || f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatal("old binding mutated on uncertain reply")
		}
	})

	t.Run("old service stop failure preserves confirmed receipt and guides resume", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failUnregister = true
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(hintOf(err), "--resume-replacement "+replaceNewWS) {
			t.Fatalf("stop failure err=%v hint=%q, want --resume-replacement hint", err, hintOf(err))
		}
		if svc.calls.Load() != 1 || slices.Contains(f.events, "activate:"+replaceNewWS) {
			t.Fatalf("stop failure started new instance: calls=%d events=%v", svc.calls.Load(), f.events)
		}
		rec, exists, _ := f.readStaged()
		if !exists || rec.NewWorkspaceID != replaceNewWS || !rec.ReceiptConfirmed {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t), want ReceiptConfirmed=true", rec, exists)
		}
		if got, ok, _ := f.readReg(); !ok || got != oldReg {
			t.Fatalf("registration.json changed despite stop failure: %+v", got)
		}
	})

	t.Run("activation failure keeps new registration and guides resume", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failActivate = true
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(hintOf(err), "--resume-replacement "+replaceNewWS) {
			t.Fatalf("activation failure err=%v hint=%q", err, hintOf(err))
		}
		if svc.calls.Load() != 1 || slices.Contains(f.events, "purge_legacy") {
			t.Fatalf("activation failure purged old legacy cred or replayed RPC: calls=%d events=%v", svc.calls.Load(), f.events)
		}
		got, ok, _ := f.readReg()
		if !ok || got.Workspace != replaceNewWS {
			t.Fatalf("registration = %+v, want %s", got, replaceNewWS)
		}
		rec, exists, _ := f.readStaged()
		if !exists || !rec.ReceiptConfirmed || rec.NewWorkspaceID != replaceNewWS {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t)", rec, exists)
		}
	})

	t.Run("legacy credential purge failure keeps new service in standby and sets old_cleanup_pending", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failRemoveOldErr = vault.ErrUnavailable
		_, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		var out, diag bytes.Buffer
		if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &diag); err != nil {
			t.Fatalf("cleanup failure should not fail running replacement: %v", err)
		}
		rec, exists, err := f.readStaged()
		if err != nil || !exists || !rec.OldCleanupPending {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t, err=%v), want OldCleanupPending=true", rec, exists, err)
		}
		if !strings.Contains(diag.String(), "Warning:") || !strings.Contains(diag.String(), replaceOldWS) {
			t.Fatalf("missing cleanup warning in diagnostics: %q", diag.String())
		}
	})

	t.Run("receipt scope mismatch and dirty new state dir fail closed before stopping old service", func(t *testing.T) {
		for _, mode := range []string{"scope_mismatch", "same_workspace_id", "dirty_state_dir"} {
			t.Run(mode, func(t *testing.T) {
				f := newReplaceFixture(t)
				svc := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
					wsID := replaceNewWS
					scope := workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
					if mode == "scope_mismatch" {
						scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
					}
					if mode == "same_workspace_id" {
						wsID = replaceOldWS
					}
					return &workspacev1.RedeemWorkspaceEnrollmentResponse{
						WorkspaceId:   wsID,
						WorkspaceName: "bad-receipt",
						TenantId:      testTeamID,
						OwnerScope:    scope,
						AttemptId:     req.GetAttemptId(),
					}, nil
				}}
				srv := enrollmentServer(t, svc, false)
				oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
				f.seedBoundRegistration(oldReg, true)
				if mode == "dirty_state_dir" {
					dirtyDir := filepath.Join(f.serviceDir, replaceNewWS)
					if err := os.MkdirAll(dirtyDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dirtyDir, "extra.txt"), []byte("dirty"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				f.confirmErr = nil
				p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
				if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
					t.Fatalf("expected error for %s", mode)
				}
				if slices.Contains(f.events, "unregister") {
					t.Fatalf("%s stopped old service: %v", mode, f.events)
				}
				if got, ok, _ := f.readReg(); !ok || got != oldReg {
					t.Fatal("old binding mutated on bad receipt")
				}
				rec, exists, _ := f.readStaged()
				if !exists || rec.ReceiptConfirmed || rec.AttemptID == "" {
					t.Fatalf("setup-replacement.json should preserve attempt evidence: %+v exists=%t", rec, exists)
				}
			})
		}
	})
}

func TestSetupReplaceOwnerBindingDriftAndFailClosedInspection(t *testing.T) {
	t.Run("owner_binding_drift_during_confirmation_aborts_without_consuming_code", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: srv.URL,
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_before_confirm")

		mutateBinding := func() {
			_ = os.RemoveAll(filepath.Join(f.serviceDir, ownerauth.OwnerDirName))
			seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_after_confirm")
		}
		f.local.confirm = func(_ context.Context, _ replacementSummary) error {
			mutateBinding()
			return nil
		}
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: srv.URL,
			name:      "drift-box",
			workdir:   f.otherProj,
		}
		err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
			t.Fatalf("expected owner binding drift error, got %v", err)
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("owner binding drift must abort before redeeming enrollment code, calls=%d", svc.calls.Load())
		}
		sum, found, sumErr := ownerauth.ReadStateSummary(f.serviceDir)
		if sumErr != nil || !found || sum.LinkBinding == nil || sum.LinkBinding.CredentialID != "wcr_after_confirm" {
			t.Fatalf("new owner binding must remain untouched on drift abort: (%+v, found=%t, err=%v)", sum, found, sumErr)
		}
	})

	t.Run("corrupt_owner_state_fails_closed_before_confirmation", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: srv.URL,
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		ownerDir := filepath.Join(f.serviceDir, ownerauth.OwnerDirName)
		if err := os.MkdirAll(ownerDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ownerDir, ownerauth.StateFileName), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}

		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: srv.URL,
			name:      "corrupt-owner-box",
			workdir:   f.otherProj,
		}
		err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "owner session binding state") {
			t.Fatalf("expected fail-closed owner state inspection error, got %v", err)
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("corrupt owner state must fail closed before redeeming code, calls=%d", svc.calls.Load())
		}
	})

	t.Run("binding_drift_during_redeem_rpc_refuses_to_clear_new_binding_under_O_lock", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: srv.URL,
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_before_redeem")

		origRedeem := svc.onRedeem
		svc.onRedeem = func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
			// Mutate owner binding concurrently AFTER verifyNoSetupDrift passed and during redeem RPC.
			_ = os.RemoveAll(filepath.Join(f.serviceDir, ownerauth.OwnerDirName))
			seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_during_redeem")
			return origRedeem(req)
		}
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: srv.URL,
			name:      "redeem-drift-box",
			workdir:   f.otherProj,
		}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "refusing to clear the updated binding") {
			t.Fatalf("expected freeze CAS drift error, got %v", err)
		}
		sum, found, sumErr := ownerauth.ReadStateSummary(f.serviceDir)
		if sumErr != nil || !found || sum.LinkBinding == nil || sum.LinkBinding.CredentialID != "wcr_during_redeem" {
			t.Fatalf("updated binding must NOT be cleared on freeze CAS drift: (%+v, found=%t, err=%v)", sum, found, sumErr)
		}
		if _, hasMig, _ := readPendingBindingMigration(f.serviceDir); hasMig {
			t.Fatal("pending_binding_migration.json must NOT be written when freeze CAS fails")
		}

		// Follow the recovery hint with --resume-replacement: alreadyPublished resume
		// must NOT fabricate pending_binding_migration.json from stale pre-freeze IDs
		// and must keep the updated live binding untouched.
		if resumeErr := f.runSetup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard); resumeErr != nil {
			t.Fatalf("resume-replacement after freeze CAS drift failed: %v", resumeErr)
		}
		if _, hasMig, _ := readPendingBindingMigration(f.serviceDir); hasMig {
			t.Fatal("resume-replacement after freeze CAS drift must NOT write pending_binding_migration.json with stale IDs")
		}
		sumAfter, foundAfter, sumAfterErr := ownerauth.ReadStateSummary(f.serviceDir)
		if sumAfterErr != nil || !foundAfter || sumAfter.LinkBinding == nil || sumAfter.LinkBinding.CredentialID != "wcr_during_redeem" {
			t.Fatalf("updated binding must remain intact after resume-replacement: (%+v, found=%t, err=%v)", sumAfter, foundAfter, sumAfterErr)
		}
	})

	t.Run("write_before_clear_failure_aborts_without_clearing_old_binding", func(t *testing.T) {
		f := newReplaceFixture(t)
		_, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: srv.URL,
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_must_survive")
		// Force writePendingBindingMigration to fail by creating a directory at target path.
		if err := os.Mkdir(filepath.Join(f.serviceDir, pendingBindingMigrationFile), 0o700); err != nil {
			t.Fatal(err)
		}
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: srv.URL,
			name:      "write-fail-box",
			workdir:   f.otherProj,
		}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
			t.Fatal("expected replacement to fail when pending_binding_migration.json cannot be written")
		}
		sum, found, sumErr := ownerauth.ReadStateSummary(f.serviceDir)
		if sumErr != nil || !found || sum.LinkBinding == nil || sum.LinkBinding.CredentialID != "wcr_must_survive" {
			t.Fatalf("old binding must NOT be cleared when pending migration write fails: (%+v, found=%t, err=%v)", sum, found, sumErr)
		}
	})

	t.Run("already_published_resume_rebuilds_pending_binding_migration_before_removing_replacement", func(t *testing.T) {
		f := newReplaceFixture(t)
		_, srv := newSequencedPairingServer(t, replaceNewWS)
		newReg := registration{
			Server:     srv.URL,
			Connector:  srv.URL,
			Workspace:  replaceNewWS,
			Workdir:    f.otherProj,
			TenantID:   testTeamID,
			OwnerScope: scopeUserValue,
		}
		if err := f.local.write(newReg); err != nil {
			t.Fatal(err)
		}
		staged := setupReplacementRecord{
			Schema: setupReplacementSchema,
			Previous: &replacementPreviousRecord{
				Server:             srv.URL,
				Connector:          srv.URL,
				Workspace:          replaceOldWS,
				Workdir:            f.project,
				TenantID:           testTeamID,
				OwnerScope:         scopeUserValue,
				NativeCredentialID: "wcr_old_published",
				NativeLinkTenantID: testTeamID,
			},
			RequestedServer:    srv.URL,
			RequestedConnector: srv.URL,
			RequestedWorkdir:   f.otherProj,
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
			NewWorkspaceID:     replaceNewWS,
			NewTenantID:        testTeamID,
			NewOwnerScope:      scopeUserValue,
			ReceiptConfirmed:   true,
			OldBindingFrozen:   true,
		}
		if err := f.local.writeReplacement(staged); err != nil {
			t.Fatal(err)
		}
		// Simulate missing pending_binding_migration.json on alreadyPublished resume.
		removePendingBindingMigrationInRoot(f.local.root)
		if err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("alreadyPublished resume failed: %v", err)
		}
		mig, hasMig, migErr := readPendingBindingMigration(f.serviceDir)
		if migErr != nil || !hasMig || mig.TargetWorkspaceID != replaceNewWS || mig.PreviousWorkspaceID != replaceOldWS || mig.PreviousCredentialID != "wcr_old_published" {
			t.Fatalf("expected rebuilt pending_binding_migration.json, got (%+v, ok=%t, err=%v)", mig, hasMig, migErr)
		}
		if _, hasRep, _ := f.local.readReplacement(); hasRep {
			t.Fatal("expected setup-replacement.json to be removed after rebuilding migration record and activating")
		}
	})

	t.Run("resume_replacement_succeeds_when_own_pending_binding_migration_is_present_after_activation_failure", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:     srv.URL,
			Connector:  srv.URL,
			Workspace:  replaceOldWS,
			Workdir:    f.project,
			TenantID:   testTeamID,
			OwnerScope: scopeUserValue,
		}
		f.seedBoundRegistration(oldReg, true)
		seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_old_resume_ok")
		// First attempt freezes old binding and persists pending_binding_migration.json,
		// then fails during formal daemon activation.
		f.failActivate = true
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: srv.URL, name: "resume-own-mig", workdir: f.otherProj}
		if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
			t.Fatal("expected initial activation failure")
		}
		if svc.calls.Load() != 1 {
			t.Fatalf("redeem calls after initial failure = %d, want 1", svc.calls.Load())
		}
		migBefore, hasMigBefore, migErr := readPendingBindingMigration(f.serviceDir)
		if migErr != nil || !hasMigBefore || migBefore.PreviousCredentialID != "wcr_old_resume_ok" || migBefore.TargetWorkspaceID != replaceNewWS {
			t.Fatalf("expected own pending_binding_migration.json preserved on failure, got (%+v, ok=%t, err=%v)", migBefore, hasMigBefore, migErr)
		}
		// Without deleting pending_binding_migration.json, resuming the exact same A -> B
		// replacement must succeed with zero extra redeem calls and keep the migration CAS.
		f.failActivate = false
		if err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("same-target resume-replacement with own migration file failed: %v", err)
		}
		if svc.calls.Load() != 1 {
			t.Fatalf("resume-replacement must not re-redeem: calls = %d, want 1", svc.calls.Load())
		}
		migAfter, hasMigAfter, migErr := readPendingBindingMigration(f.serviceDir)
		if migErr != nil || !hasMigAfter || migAfter != migBefore {
			t.Fatalf("expected own pending_binding_migration.json intact after resume, got (%+v, ok=%t, err=%v)", migAfter, hasMigAfter, migErr)
		}
		if _, hasRep, _ := f.local.readReplacement(); hasRep {
			t.Fatal("expected setup-replacement.json removed after resumed activation succeeded")
		}
	})

	t.Run("foreground_setup_removes_pending_enrollment_before_releasing_lock_G", func(t *testing.T) {
		f := newReplaceFixture(t)
		_, srv := newSequencedPairingServer(t, replaceNewWS)
		f.local.hosting = hostingOps{
			nonSystemd: true,
			probe: func(context.Context, string) userManagerProbeResult {
				return userManagerProbeResult{status: userManagerUnavailable, reason: "no_systemd", unitOwnership: unitAbsent}
			},
			probeLock: func(string) (lockProbeState, uint64, uint64, error) {
				return lockProbeFree, 0, 0, nil
			},
			runForeground: func(_ context.Context, local *installation, _ registration, _ config, _ string, _ io.Writer, _ func(string) (string, bool)) error {
				if _, hasPending, pErr := local.readPendingEnrollment(); pErr != nil || !hasPending {
					t.Errorf("expected pending_enrollment.json to still exist before foreground local-ready cleanup: has=%t err=%v", hasPending, pErr)
				}
				return finalizeForegroundLocalReady(local)
			},
		}
		p := pairing{
			scope:      workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:     srv.URL,
			connector:  srv.URL,
			name:       "fg-clean-box",
			workdir:    f.project,
			foreground: true,
		}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("foreground setup failed: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(f.serviceDir, pendingEnrollmentFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted before foreground release of G, lstat err=%v", pendingEnrollmentFile, statErr)
		}
	})

	t.Run("chained_replacement_B_to_C_refused_while_pending_binding_migration_exists", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceThirdWS)
		regB := registration{
			Server:     srv.URL,
			Connector:  srv.URL,
			Workspace:  replaceNewWS,
			Workdir:    f.project,
			TenantID:   testTeamID,
			OwnerScope: scopeUserValue,
		}
		f.seedBoundRegistration(regB, true)
		origMig := pendingBindingMigrationRecord{
			Schema:                  pendingBindingMigrationSchema,
			TargetWorkspaceID:       replaceNewWS,
			TargetServerOrigin:      srv.URL,
			TargetConnectorOrigin:   srv.URL,
			PreviousWorkspaceID:     replaceOldWS,
			PreviousCredentialID:    "wcr_from_A",
			PreviousLinkTenantID:    testTeamID,
			PreviousServerOrigin:    srv.URL,
			PreviousConnectorOrigin: srv.URL,
		}
		if err := writePendingBindingMigration(f.local.root, origMig); err != nil {
			t.Fatal(err)
		}
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: srv.URL,
			name:      "chained-C-box",
			workdir:   f.otherProj,
		}
		err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "migration") {
			t.Fatalf("expected chained replacement refusal while pending migration exists, got %v", err)
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("chained replacement refusal must make 0 redeem RPCs, got %d", svc.calls.Load())
		}
		unread, _ := io.ReadAll(stdin)
		if string(unread) != rawCode+"\n" {
			t.Fatal("chained replacement refusal must not consume enrollment code from stdin")
		}
		gotMig, hasMig, migErr := readPendingBindingMigration(f.serviceDir)
		if migErr != nil || !hasMig || gotMig != origMig {
			t.Fatalf("pending_binding_migration.json must remain intact after refusal: (%+v, ok=%t, err=%v)", gotMig, hasMig, migErr)
		}
		gotReg, hasReg, regErr := f.local.read()
		if regErr != nil || !hasReg || gotReg.Workspace != replaceNewWS {
			t.Fatalf("existing registration B must remain intact: (%+v, ok=%t, err=%v)", gotReg, hasReg, regErr)
		}
	})
}

func TestResumeUnloadedReplacementPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		return
	}
	const helper = "MEMOH_TEST_RESUME_UNLOADED"
	if os.Getenv(helper) == "1" {
		resumeUnloadedReplacement(t)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestResumeUnloadedReplacementPTY$") //nolint:gosec // G204: re-executes only the current test binary.
	cmd.Env = append(os.Environ(), helper+"=1")
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	master, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close() }()
	var prompt strings.Builder
	var buf [512]byte
	for !strings.Contains(prompt.String(), confirmationPromptLine) {
		n, readErr := master.Read(buf[:])
		prompt.Write(buf[:n])
		if readErr != nil {
			break
		}
	}
	if _, err = master.WriteString("y\r"); err != nil {
		cancel()
	}
	// Darwin can block closing the slave until the echoed answer is read.
	_, _ = io.Copy(io.Discard, master)
	if waitErr := cmd.Wait(); waitErr != nil || err != nil || !strings.Contains(prompt.String(), confirmationPromptLine) {
		t.Fatalf("PTY resume: write=%v wait=%v, prompt=%q, child=%s", err, waitErr, prompt.String(), log.String())
	}
}

func resumeUnloadedReplacement(t *testing.T) {
	t.Helper()
	// Keep all service and credential hooks from the fixture across reopen.
	// Only confirmation uses the real controlling terminal.
	f := newReplaceFixture(t)
	f.local.confirm = confirmReplacement
	svc, srv := newSequencedPairingServer(t, replaceNewWS)
	old := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
	f.seedBoundRegistration(old, true)
	f.serviceSnap.Running = false
	staged := setupReplacementRecord{
		Schema: setupReplacementSchema, Previous: buildPreviousRecord(old, true),
		RequestedServer: old.Server, RequestedConnector: old.Connector,
		RequestedWorkdir: f.otherProj, RequestedHosting: platformDefaultHostingMode(),
		RequestedScope: scopeUserValue, NewOwnerScope: scopeUserValue,
		NewWorkspaceID: replaceNewWS, NewTenantID: testTeamID, ReceiptConfirmed: true,
	}
	if err := f.local.writeReplacement(staged); err != nil {
		t.Fatal(err)
	}
	plan, err := service.Prepare(old.Connector, f.otherProj, f.serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	registerNew, err := plan.Bind(replaceNewWS, registerCommand)
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.Parse("status", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Read-only preflight and status surround the entire service handoff.
	want := []service.Command{plan.Replacing(f.serviceSnap), f.serviceSnap.Unregister(), service.CheckAbsent(), registerNew, status}
	var calls []service.Command
	manage := f.local.manage
	f.local.manage = func(cmd service.Command, ctx context.Context, launcher string, out io.Writer) error {
		calls = append(calls, cmd)
		if cmd == registerNew {
			if lock, lockErr := statelock.Acquire(filepath.Join(f.serviceDir, replaceOldWS)); !errors.Is(lockErr, statelock.ErrHeld) {
				if lock != nil {
					_ = lock.Release()
				}
				t.Fatalf("old lock not held during activation: %v", lockErr)
			}
		}
		return manage(cmd, ctx, launcher, out)
	}
	p, err := parsePairing(setupCommand, []string{"--resume-replacement", replaceNewWS})
	if err != nil {
		t.Fatal(err)
	}
	active, outcome, err := f.local.setupMachineReopen(t.Context(), withTestSession(p), os.Stdin, io.Discard, io.Discard)
	if active != nil {
		defer active.close()
	}
	if err != nil || !outcome.wasResumeReplacement || !outcome.stagedCleanupComplete || outcome.workspaceID != replaceNewWS {
		t.Fatalf("resume returned %+v, %v", outcome, err)
	}
	if svc.calls.Load() != 0 || !slices.Equal(calls, want) {
		t.Fatalf("unexpected redemption or service actions: redeems=%d events=%v", svc.calls.Load(), f.events)
	}
	if reg, ok, readErr := f.readReg(); readErr != nil || !ok || reg.Workspace != replaceNewWS || reg.Workdir != f.otherProj {
		t.Fatalf("registration after resume: %+v, %v, %v", reg, ok, readErr)
	}
	if _, ok, readErr := f.readStaged(); readErr != nil || ok {
		t.Fatalf("staging record after resume: present=%v, err=%v", ok, readErr)
	}
	lock, err := statelock.Acquire(filepath.Join(f.serviceDir, replaceOldWS))
	if err != nil {
		t.Fatalf("old lock not released: %v", err)
	}
	_ = lock.Release()
}

func TestReplacementHandoffOwnedService(t *testing.T) {
	for _, stage := range []string{"wait for exit", "cancel lock", "cancel stop", "cancel inspect"} {
		t.Run(stage, func(t *testing.T) {
			f := newReplaceFixture(t)
			old := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
			f.seedBoundRegistration(old, true)
			f.serviceSnap.Running = false
			rc := replacementContext{hasOldReg: true, oldReg: old, priorSnap: f.serviceSnap}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			switch stage {
			case "cancel inspect":
				f.local.inspectService = func(context.Context, string) (service.Snapshot, error) {
					cancel()
					return service.Snapshot{State: service.SnapshotUnknown}, errors.New("inspection interrupted")
				}
				err = f.local.inspectPlatformServiceForSetup(ctx, &setupInspection{})
			case "cancel stop":
				f.local.manage = func(service.Command, context.Context, string, io.Writer) error {
					cancel()
					return errors.New("stop interrupted")
				}
				_, err = f.local.handoffOldInstance(ctx, rc)
			default:
				lock, lockErr := f.local.acquireReplacementOldLock(ctx, replaceOldWS, false)
				if lockErr != nil {
					t.Fatal(lockErr)
				}
				defer func() { _ = lock.Release() }()
				f.local.hosting.stopWaitTimeout = time.Second
				timer := time.AfterFunc(40*time.Millisecond, func() {
					if stage == "cancel lock" {
						cancel()
					} else {
						_ = lock.Release()
					}
				})
				defer timer.Stop()
				var release func()
				release, err = f.local.handoffOldInstance(ctx, rc)
				if release != nil {
					defer release()
				}
				if !slices.Equal(f.events, []string{"unregister", "check_absent"}) {
					t.Fatalf("unexpected handoff events: %v", f.events)
				}
				if stage == "wait for exit" {
					if err != nil || release == nil {
						t.Fatalf("failed to acquire old lock after exit: %v", err)
					}
					return
				}
			}
			if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted {
				t.Fatalf("interrupted handoff returned %v, exit %d", err, clikit.ExitCode(err))
			}
		})
	}
}

func TestCanceledReplacementPreservesRegistration(t *testing.T) {
	for _, stage := range []string{"free lock", "reacquire", "before write"} {
		t.Run(stage, func(t *testing.T) {
			f := newReplaceFixture(t)
			old := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
			f.seedBoundRegistration(old, true)
			next := old
			next.Workspace = replaceNewWS
			rc := replacementContext{hasOldReg: true, oldReg: old, newReg: next, priorSnap: f.serviceSnap}
			dir := filepath.Join(f.serviceDir, replaceOldWS)
			lock, err := f.local.acquireReplacementOldLock(t.Context(), replaceOldWS, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Release() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch stage {
			case "free lock":
				if err = lock.Release(); err != nil {
					t.Fatal(err)
				}
				cancel()
				_, err = f.local.handoffAndActivateReplacement(ctx, rc, io.Discard, io.Discard)
			case "reacquire":
				waitCtx := &cancelOnReacquire{Context: ctx, previous: lock, dir: dir, cancel: cancel}
				_, err = f.local.handoffAndActivateReplacement(waitCtx, rc, io.Discard, io.Discard)
				if !waitCtx.released.Load() {
					t.Fatal("handoff did not wait for the previous lock")
				}
			case "before write":
				cancel()
				err = f.local.publishNewRegistration(ctx, &rc, func() { _ = lock.Release() })
			}
			if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted {
				t.Fatalf("interrupted handoff returned %v, exit %d", err, clikit.ExitCode(err))
			}
			if got, ok, readErr := f.readReg(); readErr != nil || !ok || got != old {
				t.Fatalf("registration changed after cancellation: %+v, %v", got, readErr)
			}
			probe, err := statelock.Acquire(dir)
			if err != nil {
				t.Fatalf("old lock leaked: %v", err)
			}
			_ = probe.Release()
		})
	}
}

func TestSetupResumeReplacement(t *testing.T) {
	t.Run("flag validation enforces mutual exclusion and valid workspace ID", func(t *testing.T) {
		if _, err := parsePairing(setupCommand, []string{"--resume-replacement", replaceNewWS}); err != nil {
			t.Fatalf("valid --resume-replacement rejected: %v", err)
		}
		badArgs := [][]string{
			{"--resume-replacement", "not-a-workspace"},
			{"--resume-replacement", replaceNewWS, "--server", "https://api.example"},
			{"--resume-replacement", replaceNewWS, "--workdir", "/tmp"},
			{"--resume-replacement", replaceNewWS, "--scope", "tenant"},
			{"--resume-replacement", replaceNewWS, "--name", "box"},
			{"--resume-replacement", replaceNewWS, "--connector", "https://conn.example"},
		}
		for _, args := range badArgs {
			if _, err := parsePairing(setupCommand, args); err == nil {
				t.Fatalf("expected parsePairing(%v) to fail", args)
			}
		}
		f := newReplaceFixture(t)
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceNewWS}, stdin, io.Discard, io.Discard)
		if clikit.ExitCode(err) != clikit.ExitUsage || f.confirmCalls != 0 {
			t.Fatalf("piped stdin with --resume-replacement = (err=%v confirms=%d), want ExitUsage/0", err, f.confirmCalls)
		}
		unread, _ := io.ReadAll(stdin)
		if string(unread) != rawCode+"\n" {
			t.Fatal("--resume-replacement consumed stdin pipe")
		}
	})

	t.Run("resumes after stop failure and after activation failure with zero RPC", func(t *testing.T) {
		for _, failStage := range []string{"stop", "activate"} {
			t.Run(failStage, func(t *testing.T) {
				f := newReplaceFixture(t)
				if failStage == "stop" {
					f.failUnregister = true
				} else {
					f.failActivate = true
				}
				svc, srv := newSequencedPairingServer(t, replaceNewWS)
				oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
				f.seedBoundRegistration(oldReg, true)
				f.confirmErr = nil
				p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
				if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
					t.Fatalf("expected %s failure", failStage)
				}
				if svc.calls.Load() != 1 {
					t.Fatalf("initial redeem calls = %d, want 1", svc.calls.Load())
				}

				// Fix failure and test wrong workspace ID is refused.
				f.failUnregister = false
				f.failActivate = false
				f.confirmCalls = 0
				if err := f.runSetup(t.Context(), pairing{resumeReplacement: replaceThirdWS}, nil, io.Discard, io.Discard); err == nil {
					t.Fatal("mismatched --resume-replacement workspace ID succeeded")
				}
				if f.confirmCalls != 0 {
					t.Fatal("mismatched workspace ID prompted confirmation")
				}

				// Resume with exact workspace ID: requires 1 confirmation, 0 RPCs, finishes cleanly.
				var out bytes.Buffer
				if err := f.runSetup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, &out, &out); err != nil {
					t.Fatalf("resume replacement (%s) failed: %v", failStage, err)
				}
				if f.confirmCalls != 1 || svc.calls.Load() != 1 {
					t.Fatalf("resume confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
				}
				got, ok, err := f.readReg()
				if err != nil || !ok || got.Workspace != replaceNewWS {
					t.Fatalf("registration after resume = (%+v, %t, %v)", got, ok, err)
				}
				if _, exists, _ := f.readStaged(); exists {
					t.Fatal("setup-replacement.json remained after resume completion")
				}
			})
		}
	})

	t.Run("resumes after cleanup failure without another RPC and rejects legacy non-receipt records", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failRemoveOldErr = vault.ErrUnavailable
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		if err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("initial replacement failed: %v", err)
		}
		f.failRemoveOldErr = nil
		f.confirmCalls = 0
		if err := f.runSetup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("resume after cleanup failure failed: %v", err)
		}
		if f.confirmCalls != 1 || svc.calls.Load() != 1 {
			t.Fatalf("post-cleanup-resume: confirms=%d calls=%d", f.confirmCalls, svc.calls.Load())
		}
		if _, exists, _ := f.readStaged(); exists {
			t.Fatal("setup-replacement.json remained after cleanup resume")
		}

		legacyRec := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			RequestedServer:    srv.URL,
			RequestedConnector: oldReg.Connector,
			RequestedWorkdir:   f.project,
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
			NewWorkspaceID:     replaceThirdWS,
			CredentialSaved:    true,
		}
		if err := f.ensureOpenLocal().writeReplacement(legacyRec); err != nil {
			t.Fatal(err)
		}
		if err := f.runSetup(t.Context(), pairing{resumeReplacement: replaceThirdWS}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "legacy") {
			t.Fatalf("legacy CredentialSaved-only record must refuse auto-resume, got: %v", err)
		}
	})

	t.Run("post-confirm drift fails closed without second prompt or RPC", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, false)
		f.local.confirm = func(context.Context, replacementSummary) error {
			f.mu.Lock()
			f.confirmCalls++
			f.mu.Unlock()
			other, err := openInstallation(f.launcher, f.serviceDir)
			if err != nil {
				return err
			}
			defer other.close()
			drifted := oldReg
			drifted.Workspace = replaceThirdWS
			return other.write(drifted)
		}
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
			t.Fatalf("drift error = %v, want drift refusal", err)
		}
		if f.confirmCalls != 1 || svc.calls.Load() != 0 {
			t.Fatalf("drift caused extra confirm or RPC: confirms=%d calls=%d", f.confirmCalls, svc.calls.Load())
		}
	})
}

func TestSetupReplacementLinuxForegroundAndDetached(t *testing.T) {
	t.Run("active foreground refuses before confirmation and stdin", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		r := registration{Server: "https://api.example", Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		if err := f.local.write(r); err != nil {
			t.Fatal(err)
		}
		wsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
		if err := os.MkdirAll(wsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wLock, err := statelock.Acquire(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wLock.Release() }()
		instID := "11112222333344445555666677778888"
		if err = writeHostingRecord(f.local.root, hostingRecord{
			Schema: runtimeRecordSchema, Mode: hostingModeForeground, Workspace: r.Workspace,
			Connector: r.Connector, Workdir: r.Workdir, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		lockInfo, _ := os.Lstat(filepath.Join(wsDir, statelock.FileName))
		lockDev, lockIno, _ := fileDevIno(lockInfo)
		if err = writeProcessRecord(f.local.root, processRecord{
			Schema: runtimeRecordSchema, InstanceID: instID, Mode: hostingModeForeground,
			UID: f.uid, PID: 4242, BootID: f.bootID, StartTicks: 9001, ExeDev: 1, ExeIno: 2,
			StateDir: wsDir, LockDev: lockDev, LockIno: lockIno,
		}); err != nil {
			t.Fatal(err)
		}
		f.liveProcs[4242] = liveProcessInfo{alive: true, uid: f.uid, pid: 4242, startTicks: 9001, exeDev: 1, exeIno: 2}
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctrl := startControlServer(controlServerConfig{
			listener: ln, instanceID: instID, mode: hostingModeForeground, pid: 4242, uid: f.uid, stateDir: wsDir,
			lockHeld: func() bool { return true },
			peerCred: func(net.Conn) (peerCredentials, error) { return peerCredentials{uid: f.uid, pid: 4242}, nil },
		})
		t.Cleanup(ctrl.close)
		f.ctrlAddrs[instID] = ln.Addr().String()
		f.peerOverride = func(net.Conn) (peerCredentials, error) { return peerCredentials{uid: f.uid, pid: 4242}, nil }

		confirms := 0
		f.local.confirm = func(context.Context, replacementSummary) error {
			confirms++
			return nil
		}
		rawCode := enrollmentToken(t)
		stdin := credentialPipe(t, rawCode+"\n")
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: r.Connector, name: "box", workdir: f.project}
		err = f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "foreground daemon is active") {
			t.Fatalf("active foreground err = %v, want foreground active refusal", err)
		}
		unread, _ := io.ReadAll(stdin)
		if confirms != 0 || string(unread) != rawCode+"\n" || svc.calls.Load() != 0 {
			t.Fatalf("active foreground side effects: confirms=%d unreadMatch=%t calls=%d", confirms, string(unread) == rawCode+"\n", svc.calls.Load())
		}
	})

	t.Run("stopped foreground retires cleanly during replacement", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		r := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		if err := f.local.write(r); err != nil {
			t.Fatal(err)
		}
		instID := "aaaabbbbccccddddeeeeffff11112222"
		wsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, r.Workspace)
		if err := writeHostingRecord(f.local.root, hostingRecord{
			Schema: runtimeRecordSchema, Mode: hostingModeForeground, Workspace: r.Workspace,
			Connector: r.Connector, Workdir: r.Workdir, Launcher: f.launcher, Phase: hostingPhaseStopped, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		if err := writeProcessRecord(f.local.root, processRecord{
			Schema: runtimeRecordSchema, InstanceID: instID, Mode: hostingModeForeground,
			UID: f.uid, PID: 98765, BootID: f.bootID, StartTicks: 100, ExeDev: 1, ExeIno: 2, StateDir: wsDir, ExitReason: exitReasonStopped,
		}); err != nil {
			t.Fatal(err)
		}
		f.local.hosting.startDetached = func(_ context.Context, inst *installation, nr registration, id, dir string) error {
			f.detachedRuns++
			_ = writeHostingRecord(inst.root, hostingRecord{
				Schema: runtimeRecordSchema, Mode: hostingModeDetached, Workspace: nr.Workspace,
				Connector: nr.Connector, Workdir: nr.Workdir, Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: id,
			})
			if confirm := setupConfirmation(config{stateDir: dir, workspaceID: nr.Workspace, server: nr.Connector}); confirm != nil {
				confirm()
			}
			return nil
		}
		confirms := 0
		f.local.confirm = func(_ context.Context, s replacementSummary) error {
			confirms++
			if s.CurrentHosting != "foreground (stopped)" {
				t.Errorf("CurrentHosting = %q, want foreground (stopped)", s.CurrentHosting)
			}
			return nil
		}
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: r.Connector, name: "box", workdir: f.project}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("stopped foreground replacement failed: %v", err)
		}
		if confirms != 1 || svc.calls.Load() != 1 || f.detachedRuns != 1 {
			t.Fatalf("confirms=%d redeem=%d detached=%d", confirms, svc.calls.Load(), f.detachedRuns)
		}
		rootCheck, err := os.OpenRoot(f.serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rootCheck.Close() }()
		host, ok, err := readHostingRecord(rootCheck)
		if err != nil || !ok || host.Mode != hostingModeDetached || host.Workspace != replaceNewWS {
			t.Fatalf("hosting.json after stopped foreground replace = (%+v, %t, %v)", host, ok, err)
		}
	})

	t.Run("running detached instance is cooperatively stopped and replaced cleanly", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		if err := f.local.write(oldReg); err != nil {
			t.Fatal(err)
		}
		oldWsDir, _ := canonicalWorkspaceStateDir(f.serviceDir, oldReg.Workspace)
		if err := os.MkdirAll(oldWsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wOld, err := statelock.Acquire(oldWsDir)
		if err != nil {
			t.Fatal(err)
		}
		instID := "1234567890abcdef1234567890abcdef"
		if err = writeHostingRecord(f.local.root, hostingRecord{
			Schema: runtimeRecordSchema, Mode: hostingModeDetached, Workspace: oldReg.Workspace,
			Connector: oldReg.Connector, Workdir: oldReg.Workdir, Launcher: f.launcher, Phase: hostingPhaseReady, InstanceID: instID,
		}); err != nil {
			t.Fatal(err)
		}
		lockInfo, _ := os.Lstat(filepath.Join(oldWsDir, statelock.FileName))
		lockDev, lockIno, _ := fileDevIno(lockInfo)
		if err = writeProcessRecord(f.local.root, processRecord{
			Schema: runtimeRecordSchema, InstanceID: instID, Mode: hostingModeDetached,
			UID: f.uid, PID: 5150, BootID: f.bootID, StartTicks: 7777, ExeDev: 1, ExeIno: 2,
			StateDir: oldWsDir, LockDev: lockDev, LockIno: lockIno,
		}); err != nil {
			t.Fatal(err)
		}
		f.liveProcs[5150] = liveProcessInfo{alive: true, uid: f.uid, pid: 5150, startTicks: 7777, exeDev: 1, exeIno: 2}
		var stoppedOld atomic.Bool
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctrl := startControlServer(controlServerConfig{
			listener: ln, instanceID: instID, mode: hostingModeDetached, pid: 5150, uid: f.uid, stateDir: oldWsDir,
			lockHeld: func() bool { return !stoppedOld.Load() },
			peerCred: func(net.Conn) (peerCredentials, error) { return peerCredentials{uid: f.uid, pid: 5150}, nil },
			onStop: func() {
				stoppedOld.Store(true)
				_ = wOld.Release()
				f.mu.Lock()
				f.liveProcs[5150] = liveProcessInfo{alive: false, pid: 5150}
				f.mu.Unlock()
			},
		})
		t.Cleanup(ctrl.close)
		f.ctrlAddrs[instID] = ln.Addr().String()
		f.peerOverride = func(net.Conn) (peerCredentials, error) { return peerCredentials{uid: f.uid, pid: 5150}, nil }

		f.local.confirm = func(_ context.Context, s replacementSummary) error {
			if s.CurrentHosting != "detached (running)" {
				t.Errorf("CurrentHosting = %q, want detached (running)", s.CurrentHosting)
			}
			return nil
		}
		f.local.hosting.startDetached = func(_ context.Context, inst *installation, nr registration, id, dir string) error {
			f.detachedRuns++
			_ = writeHostingRecord(inst.root, hostingRecord{
				Schema: runtimeRecordSchema, Mode: hostingModeDetached, Workspace: nr.Workspace,
				Connector: nr.Connector, Workdir: nr.Workdir, Launcher: inst.launcher, Phase: hostingPhaseReady, InstanceID: id,
			})
			if confirm := setupConfirmation(config{stateDir: dir, workspaceID: nr.Workspace, server: nr.Connector}); confirm != nil {
				confirm()
			}
			return nil
		}
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "det-new", workdir: f.project}
		if setupErr := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); setupErr != nil {
			t.Fatalf("running detached replacement failed: %v", setupErr)
		}
		if !stoppedOld.Load() || svc.calls.Load() != 1 || f.detachedRuns != 1 {
			t.Fatalf("stoppedOld=%t redeem=%d detached=%d", stoppedOld.Load(), svc.calls.Load(), f.detachedRuns)
		}
		rootCheck2, err := os.OpenRoot(f.serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rootCheck2.Close() }()
		host, ok, hErr := readHostingRecord(rootCheck2)
		if hErr != nil || !ok || host.Mode != hostingModeDetached || host.Workspace != replaceNewWS {
			t.Fatalf("new hosting.json = (%+v, %t, %v)", host, ok, hErr)
		}
	})

	t.Run("foreground replacement cleans legacy target under G before starting foreground standby", func(t *testing.T) {
		f := newLinuxHostingFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		if err := f.local.write(oldReg); err != nil {
			t.Fatal(err)
		}
		var purged bool
		f.local.purgeLegacyTarget = func(_ context.Context, origin, wsID string) (vault.PurgeResult, error) {
			if origin == oldReg.Connector && wsID == oldReg.Workspace {
				purged = true
			}
			return vault.PurgeResult{Removed: true}, nil
		}
		var fgStarted bool
		f.local.confirm = func(context.Context, replacementSummary) error { return nil }
		f.local.hosting.runForeground = func(_ context.Context, inst *installation, _ registration, _ config, _ string, _ io.Writer, _ func(string) (string, bool)) error {
			fgStarted = true
			if !purged {
				t.Error("expected legacy purge completed before foreground start")
			}
			if _, statErr := os.Lstat(filepath.Join(f.serviceDir, setupReplacementFile)); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("setup-replacement.json remained when foreground started: %v", statErr)
			}
			inst.close()
			return nil
		}
		var diag bytes.Buffer
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "fg", workdir: f.project, foreground: true}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, &diag); err != nil {
			t.Fatalf("foreground replacement setup failed: %v", err)
		}
		if svc.calls.Load() != 1 || !fgStarted || !purged {
			t.Fatalf("redeem=%d fgStarted=%t purged=%t", svc.calls.Load(), fgStarted, purged)
		}
	})
}

func TestSetupReplacementBlocksUnsafeStatesBeforeConfirmAndSerializesUpdates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *replaceFixture, oldReg registration)
	}{
		{
			name: "active update transaction",
			setup: func(t *testing.T, f *replaceFixture, _ registration) {
				t.Helper()
				txID := selfupdate.NewTransactionID()
				txDir := filepath.Join(f.serviceDir, selfupdate.UpdateDir, txID)
				if err := os.MkdirAll(txDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := selfupdate.SaveTransaction(txDir, selfupdate.Transaction{
					Schema: 1, ID: txID, Phase: selfupdate.PhaseStaging,
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "rollback_required state",
			setup: func(t *testing.T, f *replaceFixture, _ registration) {
				t.Helper()
				if err := selfupdate.SaveState(f.local.root, selfupdate.State{
					Schema: 1, State: selfupdate.StateRollbackRequired, ErrorCode: selfupdate.ErrCodeRollbackRequired,
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "foreign service",
			setup: func(_ *testing.T, f *replaceFixture, _ registration) {
				f.serviceSnap = service.Snapshot{State: service.SnapshotForeign, Err: errors.New("foreign service")}
			},
		},
		{
			name: "mismatched owned service binding",
			setup: func(_ *testing.T, f *replaceFixture, oldReg registration) {
				f.serviceSnap = service.Snapshot{
					State:       service.SnapshotOwned,
					Running:     true,
					Launcher:    f.launcher,
					Server:      oldReg.Connector,
					WorkspaceID: replaceThirdWS,
					Workdir:     oldReg.Workdir,
					FileRoot:    oldReg.Workdir,
					StateDir:    filepath.Join(f.serviceDir, replaceThirdWS),
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplaceFixture(t)
			svc, srv := newSequencedPairingServer(t, replaceNewWS)
			oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
			f.seedBoundRegistration(oldReg, false)
			tc.setup(t, f, oldReg)
			f.confirmErr = nil
			rawCode := enrollmentToken(t)
			stdin := credentialPipe(t, rawCode+"\n")
			p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
			if err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard); err == nil {
				t.Fatalf("expected setup refusal for %s", tc.name)
			}
			unread, _ := io.ReadAll(stdin)
			if f.confirmCalls != 0 || string(unread) != rawCode+"\n" || svc.calls.Load() != 0 {
				t.Fatalf("%s side effects: confirms=%d unreadMatch=%t calls=%d", tc.name, f.confirmCalls, string(unread) == rawCode+"\n", svc.calls.Load())
			}
		})
	}

	t.Run("daemonUpdater prepareTransaction defers while G is held or replacement is active and releases G immediately after reservation", func(t *testing.T) {
		f := newReplaceFixture(t)
		platform, _, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
		if !ok {
			t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
		}
		inst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://releases.example/cli",
			Channel:    clientdist.ChannelStable,
			Platform:   platform,
			Native:     f.launcher,
			AutoUpdate: true,
		}
		root, err := os.OpenRoot(f.serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		u := newDaemonUpdaterWithDriver(f.serviceDir, root, f.launcher, inst, &stubHandoffDriver{}, filepath.Join(f.base, "service.def"), "", os.LookupEnv)
		plan := selfupdate.Plan{
			TargetVersion: "2.0.1",
			TargetRelease: 2_000_000_000_001,
		}
		// f.local currently holds G -> prepareTransaction must defer with errUpdateDeferred.
		if _, _, _, rErr := u.prepareTransaction(t.Context(), plan); !errors.Is(rErr, errUpdateDeferred) {
			t.Fatalf("prepareTransaction while G held = %v, want errUpdateDeferred", rErr)
		}
		// Release G, but leave an active replacement note -> reserveTransactionLocked must also defer.
		note := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			RequestedServer:    "https://new.example",
			RequestedConnector: "https://new.example",
			RequestedWorkdir:   f.project,
			RequestedScope:     "user",
			RequestedHosting:   string(hostingModeSystemd),
		}
		if wErr := f.local.writeReplacement(note); wErr != nil {
			t.Fatal(wErr)
		}
		f.local.close()
		if _, _, _, rErr := u.prepareTransaction(t.Context(), plan); !errors.Is(rErr, errUpdateDeferred) {
			t.Fatalf("prepareTransaction while replacement active = %v, want errUpdateDeferred", rErr)
		}
		// Remove replacement note -> reserveTransactionLocked reserves tx and G is released before staging runs.
		reopenedForClean, openCleanErr := openInstallation(f.launcher, f.serviceDir)
		if openCleanErr != nil {
			t.Fatal(openCleanErr)
		}
		if rmErr := reopenedForClean.removeReplacement(); rmErr != nil {
			reopenedForClean.close()
			t.Fatal(rmErr)
		}
		reopenedForClean.close()

		prevBuild := clientversion.Build
		clientversion.Build = "1.0.0"
		t.Cleanup(func() { clientversion.Build = prevBuild })
		var tx selfupdate.Transaction
		rErr := selfupdate.WithUpdateLock(root, func() error {
			var resErr error
			tx, _, resErr = u.reserveTransactionLocked(plan)
			return resErr
		})
		if rErr != nil || tx.ID == "" {
			t.Fatalf("reserveTransactionLocked after G release = (%+v, %v)", tx, rErr)
		}
		reopened, openErr := openInstallation(f.launcher, f.serviceDir)
		if openErr != nil {
			t.Fatalf("G remained held after reserveTransactionLocked: %v", openErr)
		}
		defer reopened.close()
		if checkErr := checkNoActiveUpdate(reopened.root); checkErr == nil {
			t.Fatal("reserved update transaction was not visible to checkNoActiveUpdate")
		}
	})
}

func TestStalePreloadedDaemonRevalidatesRegistrationUnderW(t *testing.T) {
	f := newReplaceFixture(t)
	var dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dials.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	oldReg := registration{
		Server:    srv.URL,
		Connector: srv.URL,
		Workspace: replaceOldWS,
		Workdir:   f.project,
	}
	f.seedBoundRegistration(oldReg, false)
	oldStateDir, err := canonicalWorkspaceStateDir(f.serviceDir, oldReg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	// Build a saved-registration daemon config before replacement happens.
	staleCfg := config{
		server:            oldReg.Connector,
		apiServer:         oldReg.Server,
		workspaceID:       oldReg.Workspace,
		workdir:           oldReg.Workdir,
		fileRoot:          oldReg.Workdir,
		stateDir:          oldStateDir,
		serviceDir:        f.serviceDir,
		savedRegistration: true,
	}

	// Simulate completed replacement: registration.json now points to replaceNewWS.
	newReg := registration{
		Server:    srv.URL,
		Connector: srv.URL,
		Workspace: replaceNewWS,
		Workdir:   f.project,
	}
	if err = f.local.write(newReg); err != nil {
		t.Fatal(err)
	}

	// Stale pre-loaded daemon acquires Wold, re-reads registration.json, and refuses before opening store or dialing.
	serveErr := serveWithHooks(t.Context(), f.launcher, staleCfg, slog.New(slog.DiscardHandler), nil, os.LookupEnv, serveHooks{})
	if serveErr == nil || clikit.ExitCode(serveErr) != clikit.ExitConfig {
		t.Fatalf("stale daemon serveErr = %v, want config error", serveErr)
	}
	if dials.Load() != 0 {
		t.Fatalf("stale daemon dialed server %d times after replacement", dials.Load())
	}
	if _, statErr := os.Lstat(filepath.Join(oldStateDir, store.IdentityFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale daemon opened/bound store after replacement: %v", statErr)
	}
}

func TestNormalDaemonLifecycleNeverPromptsOrActivatesStagedReplacement(t *testing.T) {
	f := newReplaceFixture(t)
	oldReg := registration{
		Server:    "https://api.example",
		Connector: "https://connector.example",
		Workspace: replaceOldWS,
		Workdir:   f.project,
	}
	f.seedBoundRegistration(oldReg, false)
	// Write a staged replacement candidate for replaceNewWS; normal daemon commands must ignore it and never prompt.
	staged := setupReplacementRecord{
		Schema:             setupReplacementSchema,
		Previous:           buildPreviousRecord(oldReg, true),
		RequestedServer:    oldReg.Server,
		RequestedConnector: oldReg.Connector,
		RequestedWorkdir:   f.otherProj,
		RequestedScope:     scopeUserValue,
		RequestedHosting:   platformDefaultHostingMode(),
		NewWorkspaceID:     replaceNewWS,
		ReceiptConfirmed:   true,
	}
	if err := f.local.writeReplacement(staged); err != nil {
		t.Fatal(err)
	}
	f.local.confirm = func(context.Context, replacementSummary) error {
		t.Fatal("normal daemon lifecycle must never invoke replacement confirmation")
		return nil
	}

	for _, action := range []string{registerCommand, "start", restartCommand} {
		var out bytes.Buffer
		if err := f.local.resume(t.Context(), action, "", &out); err != nil {
			t.Fatalf("resume(%s) failed: %v", action, err)
		}
		if f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatalf("resume(%s) activated workspace %q, want %q", action, f.serviceSnap.WorkspaceID, replaceOldWS)
		}
	}

	// Unregister & unpair old workspace must also never invoke confirm.
	f.serviceSnap = service.Snapshot{State: service.SnapshotAbsent}
	if err := f.local.unpair(t.Context(), pairing{connector: oldReg.Connector, workspace: oldReg.Workspace}); err != nil {
		t.Fatalf("unpair failed: %v", err)
	}

	// Linux normal lifecycle actions also never invoke confirm.
	lf := newLinuxHostingFixture(t)
	if err := lf.local.write(oldReg); err != nil {
		t.Fatal(err)
	}
	if err := lf.local.writeReplacement(staged); err != nil {
		t.Fatal(err)
	}
	lf.local.confirm = func(context.Context, replacementSummary) error {
		t.Fatal("Linux normal daemon lifecycle must never invoke replacement confirmation")
		return nil
	}
	lf.local.hosting.startDetached = func(_ context.Context, inst *installation, r registration, instanceID, _ string) error {
		if r.Workspace != replaceOldWS {
			t.Fatalf("detached register activated %q instead of %q", r.Workspace, replaceOldWS)
		}
		return writeHostingRecord(inst.root, hostingRecord{
			Schema: runtimeRecordSchema, Mode: hostingModeDetached, Workspace: r.Workspace,
			Connector: r.Connector, Workdir: r.Workdir, Launcher: inst.launcher, Phase: hostingPhaseStopped, InstanceID: instanceID,
		})
	}
	var out, errBuf bytes.Buffer
	if code := lf.local.linuxResumeInstallation(t.Context(), []string{registerCommand}, &out, &errBuf); code != clikit.ExitOK {
		t.Fatalf("linuxResumeInstallation(register) = %d stderr=%q", code, errBuf.String())
	}
	if err := lf.local.linuxUnregister(t.Context(), &out); err != nil {
		t.Fatalf("linuxUnregister failed: %v", err)
	}
}

func TestSetupReplacementRecordStrictSchemaAndNoSecrets(t *testing.T) {
	f := newReplaceFixture(t)
	badPayloads := map[string][]byte{
		"unknown member": []byte(`{"schema":1,"requested_server":"https://api.example","requested_connector":"https://api.example","requested_workdir":` + jsonQuote(t, f.project) + `,"requested_scope":"user","requested_hosting":"launchd","new_workspace_id":"","credential_saved":false,"old_cleanup_pending":false,"extra":true}`),
		"secret marker":  []byte(`{"schema":1,"requested_server":"https://api.example","requested_connector":"https://api.example","requested_workdir":"/tmp/mc_wk_test_leak","requested_scope":"user","requested_hosting":"launchd","new_workspace_id":"","credential_saved":false,"old_cleanup_pending":false}`),
		"saved no id":    []byte(`{"schema":1,"requested_server":"https://api.example","requested_connector":"https://api.example","requested_workdir":` + jsonQuote(t, f.project) + `,"requested_scope":"user","requested_hosting":"launchd","new_workspace_id":"","credential_saved":true,"old_cleanup_pending":false}`),
	}
	for name, payload := range badPayloads {
		t.Run(name, func(t *testing.T) {
			if err := store.WriteAtomicPrivateDurable(f.local.root, setupReplacementFile, payload); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.local.readReplacement(); err == nil {
				t.Fatalf("readReplacement accepted %s", name)
			}
		})
	}
	valid := setupReplacementRecord{
		Schema:             setupReplacementSchema,
		RequestedServer:    "https://api.example",
		RequestedConnector: "https://api.example",
		RequestedWorkdir:   f.project,
		RequestedScope:     scopeUserValue,
		RequestedHosting:   platformDefaultHostingMode(),
	}
	if err := f.local.writeReplacement(valid); err != nil {
		t.Fatalf("writeReplacement valid failed: %v", err)
	}
	if runtime.GOOS != windowsOS {
		info, err := f.local.root.Lstat(setupReplacementFile)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("setup-replacement.json mode = (%v, %v), want 0600", info, err)
		}
	}
	raw, err := f.local.root.ReadFile(setupReplacementFile)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err = json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["schema"] != float64(1) {
		t.Fatalf("unexpected schema: %v", parsed["schema"])
	}
}

func TestSetupReplacementInterruptAndConfirmErrorClassification(t *testing.T) {
	t.Run("post_confirm_cancel_in_verifyNoSetupDrift_returns_130_not_declined_and_zero_redeem", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: "https://connector.example",
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		ctx, cancel := context.WithCancel(t.Context())
		f.local.confirm = func(context.Context, replacementSummary) error {
			cancel()
			return nil
		}
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: oldReg.Connector,
			name:      "cancel-box",
			workdir:   f.otherProj,
		}
		err := f.runSetup(ctx, p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted || errors.Is(err, ErrReplacementDeclined) {
			t.Fatalf("post-confirm cancel err = %v (exit=%d), want ExitError(130, context.Canceled) without ErrReplacementDeclined", err, clikit.ExitCode(err))
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("canceled replacement redeemed %d times, want 0", svc.calls.Load())
		}
		if got, ok, rErr := f.readReg(); rErr != nil || !ok || got != oldReg {
			t.Fatalf("old registration mutated after cancel: (%+v, %t, %v)", got, ok, rErr)
		}
	})

	t.Run("post_confirm_cancel_in_resumeReplacementSetup_returns_130_not_declined", func(t *testing.T) {
		f := newReplaceFixture(t)
		oldReg := registration{
			Server:    "https://api.example",
			Connector: "https://connector.example",
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, true)
		staged := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			Previous:           buildPreviousRecord(oldReg, true),
			RequestedServer:    oldReg.Server,
			RequestedConnector: oldReg.Connector,
			RequestedWorkdir:   f.otherProj,
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
			NewWorkspaceID:     replaceNewWS,
			NewTenantID:        testTeamID,
			NewOwnerScope:      scopeUserValue,
			ReceiptConfirmed:   true,
		}
		if wErr := f.local.writeReplacement(staged); wErr != nil {
			t.Fatal(wErr)
		}
		ctx, cancel := context.WithCancel(t.Context())
		f.local.confirm = func(context.Context, replacementSummary) error {
			cancel()
			return nil
		}
		resumeErr := f.runSetup(ctx, pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard)
		if !errors.Is(resumeErr, context.Canceled) || clikit.ExitCode(resumeErr) != exitCodeInterrupted || errors.Is(resumeErr, ErrReplacementDeclined) {
			t.Fatalf("resume post-confirm cancel err = %v (exit=%d), want ExitError(130, context.Canceled) without ErrReplacementDeclined", resumeErr, clikit.ExitCode(resumeErr))
		}
		if got, ok, rErr := f.readReg(); rErr != nil || !ok || got != oldReg {
			t.Fatalf("old registration mutated after resume cancel: (%+v, %t, %v)", got, ok, rErr)
		}
	})

	t.Run("verifyNoSetupDrift_canceled_ctx_returns_130_not_declined", func(t *testing.T) {
		f := newReplaceFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := f.local.verifyNoSetupDrift(ctx, setupInspection{}, false, nil)
		if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted || errors.Is(err, ErrReplacementDeclined) {
			t.Fatalf("verifyNoSetupDrift canceled err = %v (exit=%d), want ExitError(130, context.Canceled)", err, clikit.ExitCode(err))
		}
	})

	t.Run("confirm_eof_invalid_input_and_tty_error_never_redeem_or_wrap_declined", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			rawErr error
			wantIs error
		}{
			{"eof", io.EOF, io.EOF},
			{"invalid_input", memohcli.ErrConfirmationInvalidInput, memohcli.ErrConfirmationInvalidInput},
			{"tty_io", errTTYIO, errTTYIO},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newReplaceFixture(t)
				svc, srv := newSequencedPairingServer(t, replaceNewWS)
				oldReg := registration{
					Server:    srv.URL,
					Connector: "https://connector.example",
					Workspace: replaceOldWS,
					Workdir:   f.project,
				}
				f.seedBoundRegistration(oldReg, true)
				f.confirmErr = mapReplacementPromptError(tc.rawErr)
				rawCode := enrollmentToken(t)
				stdin := credentialPipe(t, rawCode+"\n")
				p := pairing{
					scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
					server:    srv.URL,
					connector: oldReg.Connector,
					name:      "err-box",
					workdir:   f.otherProj,
				}
				err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard)
				if !errors.Is(err, tc.wantIs) || errors.Is(err, ErrReplacementDeclined) {
					t.Fatalf("%s setup err = %v, want %v without ErrReplacementDeclined", tc.name, err, tc.wantIs)
				}
				unread, _ := io.ReadAll(stdin)
				if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 {
					t.Fatalf("%s side effects: unreadMatch=%t calls=%d", tc.name, string(unread) == rawCode+"\n", svc.calls.Load())
				}
			})
		}
	})
}
