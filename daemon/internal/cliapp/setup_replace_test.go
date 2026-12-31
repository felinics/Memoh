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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	replaceOldWS   = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	replaceNewWS   = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	replaceThirdWS = "wks_01j9bjq7rkf0tbgt3a5c7w2ncf"
	replaceOrph1WS = "wks_01j9bjq7rkf0tbgt3a5c7w2ncg"
	replaceOrph2WS = "wks_01j9bjq7rkf0tbgt3a5c7w2nch"
)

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
	failSave         bool
	failUnregister   bool
	failActivate     bool
	failRemoveOldErr error
	manageCalls      int

	// memVault backs vault hooks on platforms without a local file vault.
	memVault map[vault.Target]string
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
		memVault:      make(map[vault.Target]string),
	}
	f.wireHooks()
	return f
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
	f.wireVaultHooks()
	f.wireManageHook()
}

func (f *replaceFixture) wireVaultHooks() {
	if usesCredentialFile() {
		f.local.check = vault.CheckAvailable
		f.local.inspectVault = vault.Inspect
		f.local.save = func(target vault.Target, ctx context.Context, token string) error {
			f.mu.Lock()
			fail := f.failSave
			f.events = append(f.events, "save")
			f.mu.Unlock()
			if fail {
				return vault.ErrUnavailable
			}
			return target.Store(ctx, token)
		}
		f.local.load = vault.Target.Load
		f.local.removeCredentialIfUnchanged = func(ctx context.Context, target vault.Target, expected vault.Version) error {
			f.mu.Lock()
			failErr := f.failRemoveOldErr
			f.events = append(f.events, "remove_old")
			f.mu.Unlock()
			if failErr != nil {
				return failErr
			}
			return target.RemoveIfUnchanged(ctx, expected)
		}
		return
	}
	f.local.check = func(context.Context) error { return nil }
	f.local.inspectVault = func(context.Context) (vault.Inventory, error) {
		return vault.Inventory{}, nil
	}
	f.local.save = func(target vault.Target, _ context.Context, token string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "save")
		if f.failSave {
			return vault.ErrUnavailable
		}
		if _, exists := f.memVault[target]; exists {
			return vault.ErrExists
		}
		f.memVault[target] = token
		return nil
	}
	f.local.load = func(target vault.Target, _ context.Context) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		tok, ok := f.memVault[target]
		if !ok {
			return "", vault.ErrNotFound
		}
		return tok, nil
	}
	f.local.removeCredentialIfUnchanged = func(_ context.Context, target vault.Target, _ vault.Version) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "remove_old")
		if f.failRemoveOldErr != nil {
			return f.failRemoveOldErr
		}
		delete(f.memVault, target)
		return nil
	}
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

func (f *replaceFixture) seedBoundRegistration(r registration, withCred, withOwnedService bool) vault.Target {
	f.t.Helper()
	if r.legacyNoFilesDisabled {
		raw := []byte(`{"server":` + jsonQuote(f.t, r.Server) +
			`,"connector":` + jsonQuote(f.t, r.Connector) +
			`,"workspace_id":` + jsonQuote(f.t, r.Workspace) +
			`,"workdir":` + jsonQuote(f.t, r.Workdir) +
			`,"no_files":true}`)
		if err := store.WriteAtomicPrivateDurable(f.local.root, registrationFile, raw); err != nil {
			f.t.Fatal(err)
		}
	} else if err := f.local.write(r); err != nil {
		f.t.Fatal(err)
	}
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	if withCred {
		token := machineCredential(f.t)
		if err = f.storeDirect(target, token); err != nil {
			f.t.Fatal(err)
		}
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
	return target
}

func (f *replaceFixture) storeDirect(target vault.Target, token string) error {
	if usesCredentialFile() {
		return target.Store(f.t.Context(), token)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memVault[target] = token
	return nil
}

func (f *replaceFixture) credentialExists(target vault.Target) bool {
	_, err := f.local.load(target, f.t.Context())
	return err == nil
}

func newSequencedPairingServer(t *testing.T, ids ...string) (*fakePairingServer, *httptest.Server) {
	t.Helper()
	var idx atomic.Int32
	svc := &fakePairingServer{
		onRedeem: func(req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
			n := int(idx.Add(1)) - 1
			var wsID string
			if n < len(ids) {
				wsID = ids[n]
			} else {
				wsID = wspub.NewWorkspaceID().String()
			}
			cred, _, _, err := crypto.GenerateStructuredToken("mc_wk_"+testPairEnv, 0)
			if err != nil {
				return nil, err
			}
			return &workspacev1.RedeemConnectTokenResponse{
				WorkspaceId:     wsID,
				WorkspaceName:   req.GetName(),
				TenantId:        testTeamID,
				CredentialToken: cred,
				OwnerScope:      req.GetOwnerScope(),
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
			if err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard); !errors.Is(err, ErrReplacementDeclined) {
				t.Fatalf("declined pending replacement = %v, want ErrReplacementDeclined", err)
			}
			unread, _ := io.ReadAll(stdin)
			if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 || f.confirmCalls != 1 {
				t.Fatalf("decline side effects: unreadMatch=%t calls=%d confirms=%d", string(unread) == rawCode+"\n", svc.calls.Load(), f.confirmCalls)
			}
			if f.lastSummary.Kind != existingKindPending {
				t.Fatalf("summary kind = %q, want pending", f.lastSummary.Kind)
			}
			if got, ok, err := f.local.read(); err != nil || !ok || got != pending {
				t.Fatalf("pending registration mutated on decline: %+v ok=%t err=%v", got, ok, err)
			}
			if _, exists, _ := f.local.readReplacement(); exists {
				t.Fatal("declined replacement wrote setup-replacement.json")
			}

			// Accept: 1 redemption, replaces cleanly.
			f.confirmErr = nil
			f.confirmCalls = 0
			var out bytes.Buffer
			if err := f.local.setup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &out); err != nil {
				t.Fatalf("accepted pending replacement failed: %v", err)
			}
			if f.confirmCalls != 1 || svc.calls.Load() != 1 {
				t.Fatalf("confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
			}
			got, ok, err := f.local.read()
			if err != nil || !ok || got.Workspace != replaceNewWS || got.Connector != targetConn || got.Workdir != targetDir {
				t.Fatalf("registration after pending replace = (%+v, %t, %v)", got, ok, err)
			}
			if _, exists, err := f.local.readReplacement(); err != nil || exists {
				t.Fatalf("setup-replacement.json remained after clean replacement: exists=%t err=%v", exists, err)
			}
		})
	}
}

func TestSetupReplacementBoundMatrixAndOrdering(t *testing.T) {
	cases := []struct {
		name          string
		sameTarget    bool
		withOldCred   bool
		legacyNoFiles bool
	}{
		{"same target", true, true, false},
		{"different target", false, true, false},
		{"missing old credential", true, false, false},
		{"legacy no_files true", true, true, true},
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
			oldTarget := f.seedBoundRegistration(oldReg, tc.withOldCred, true)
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
			if err := f.local.setup(t.Context(), p, stdin, io.Discard, io.Discard); !errors.Is(err, ErrReplacementDeclined) {
				t.Fatalf("declined bound replacement = %v, want ErrReplacementDeclined", err)
			}
			unread, _ := io.ReadAll(stdin)
			if string(unread) != rawCode+"\n" || svc.calls.Load() != 0 || f.confirmCalls != 1 {
				t.Fatalf("decline side effects: unreadMatch=%t calls=%d confirms=%d", string(unread) == rawCode+"\n", svc.calls.Load(), f.confirmCalls)
			}
			if f.lastSummary.Kind != existingKindRegistered || f.lastSummary.CurrentWorkspace != replaceOldWS || f.lastSummary.CurrentLegacyNoFiles != tc.legacyNoFiles {
				t.Fatalf("unexpected confirmation summary: %+v", f.lastSummary)
			}
			if tc.withOldCred && !f.credentialExists(oldTarget) {
				t.Fatal("decline removed old credential")
			}
			if f.serviceSnap.State != service.SnapshotOwned || f.serviceSnap.WorkspaceID != replaceOldWS {
				t.Fatal("decline mutated old service")
			}

			// Accept replaces cleanly with strict ordering:
			// confirm -> preflight -> save(new) -> unregister(old) -> check_absent -> activate(new) -> remove_old (only if old cred existed).
			f.confirmErr = nil
			f.confirmCalls = 0
			f.events = nil
			var out, diag bytes.Buffer
			if err := f.local.setup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &diag); err != nil {
				t.Fatalf("accepted bound replacement failed: %v", err)
			}
			if f.confirmCalls != 1 || svc.calls.Load() != 1 {
				t.Fatalf("confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
			}
			idxSave := slices.Index(f.events, "save")
			idxUnreg := slices.Index(f.events, "unregister")
			idxAbsent := slices.Index(f.events, "check_absent")
			idxAct := slices.Index(f.events, "activate:"+replaceNewWS)
			if idxSave < 0 || idxUnreg < 0 || idxAbsent < 0 || idxAct < 0 {
				t.Fatalf("missing required lifecycle events: %v", f.events)
			}
			if idxSave >= idxUnreg || idxUnreg >= idxAbsent || idxAbsent >= idxAct {
				t.Fatalf("invalid replacement order (save=%d unreg=%d absent=%d act=%d): %v", idxSave, idxUnreg, idxAbsent, idxAct, f.events)
			}
			if tc.withOldCred && usesCredentialFile() {
				idxRemove := slices.Index(f.events, "remove_old")
				if idxRemove <= idxAct {
					t.Fatalf("old credential removed before activation online receipt: %v", f.events)
				}
				if f.credentialExists(oldTarget) {
					t.Fatal("old credential still present after verified online replacement")
				}
			} else if !tc.withOldCred && slices.Contains(f.events, "remove_old") {
				t.Fatalf("attempted to remove nonexistent old credential: %v", f.events)
			}
			got, ok, err := f.local.read()
			if err != nil || !ok || got.Workspace != replaceNewWS || got.legacyNoFilesDisabled {
				t.Fatalf("new registration = (%+v, %t, %v)", got, ok, err)
			}
			rawReg, _ := f.local.root.ReadFile(registrationFile)
			if bytes.Contains(rawReg, []byte(`"no_files"`)) {
				t.Fatalf("new registration leaked legacy no_files: %q", rawReg)
			}
			newTarget, _ := vault.NewTarget(newConn, replaceNewWS)
			if !f.credentialExists(newTarget) {
				t.Fatal("new credential missing after replacement")
			}
			if _, exists, rErr := f.local.readReplacement(); rErr != nil || exists {
				t.Fatalf("setup-replacement.json left behind after clean replacement: exists=%t err=%v", exists, rErr)
			}
		})
	}
}

func TestSetupReplacementOfflineTimeoutRetainsOldCredential(t *testing.T) {
	if !usesCredentialFile() {
		return
	}
	f := newReplaceFixture(t)
	f.serviceOnline = false
	svc, srv := newSequencedPairingServer(t, replaceNewWS)
	oldReg := registration{
		Server:    srv.URL,
		Connector: "https://connector.example",
		Workspace: replaceOldWS,
		Workdir:   f.project,
	}
	oldTarget := f.seedBoundRegistration(oldReg, true, true)
	f.confirmErr = nil
	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    srv.URL,
		connector: oldReg.Connector,
		name:      "offline-box",
		workdir:   f.project,
	}
	var out, diag bytes.Buffer
	if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &diag); err != nil {
		t.Fatalf("offline timeout replacement failed: %v", err)
	}
	if svc.calls.Load() != 1 {
		t.Fatalf("redemption calls = %d, want 1", svc.calls.Load())
	}
	got, ok, err := f.local.read()
	if err != nil || !ok || got.Workspace != replaceNewWS {
		t.Fatalf("new registration not active: %+v ok=%t err=%v", got, ok, err)
	}
	if !f.credentialExists(oldTarget) {
		t.Fatal("old credential was deleted without positive online receipt")
	}
	if slices.Contains(f.events, "remove_old") {
		t.Fatalf("remove_old called without positive online receipt: %v", f.events)
	}
	rec, exists, rErr := f.local.readReplacement()
	if rErr != nil || !exists || !rec.OldCleanupPending || rec.NewWorkspaceID != replaceNewWS {
		t.Fatalf("setup-replacement.json = (%+v, exists=%t, err=%v), want OldCleanupPending=true", rec, exists, rErr)
	}
	if !strings.Contains(diag.String(), "online confirmation was not received") {
		t.Fatalf("missing offline retention note in diagnostics: %q", diag.String())
	}
}

func TestSetupReplacementOrphanCredentialsRetained(t *testing.T) {
	if !usesCredentialFile() {
		return
	}
	for _, count := range []int{1, 2} {
		t.Run("orphans", func(t *testing.T) {
			f := newReplaceFixture(t)
			svc, srv := newSequencedPairingServer(t, replaceNewWS)
			orph1, _ := vault.NewTarget("https://orphan1.example", replaceOrph1WS)
			orph2, _ := vault.NewTarget("https://orphan2.example", replaceOrph2WS)
			if err := f.storeDirect(orph1, machineCredential(t)); err != nil {
				t.Fatal(err)
			}
			if count == 2 {
				if err := f.storeDirect(orph2, machineCredential(t)); err != nil {
					t.Fatal(err)
				}
			}
			p := pairing{
				scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				server:    srv.URL,
				connector: "https://new-conn.example",
				name:      "orphan-box",
				workdir:   f.project,
			}
			f.confirmErr = nil
			var out bytes.Buffer
			if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &out); err != nil {
				t.Fatalf("orphan replacement failed: %v", err)
			}
			if f.confirmCalls != 1 || f.lastSummary.Kind != existingKindOrphan || f.lastSummary.CurrentOrphanCount != count {
				t.Fatalf("unexpected orphan confirmation: calls=%d summary=%+v", f.confirmCalls, f.lastSummary)
			}
			if svc.calls.Load() != 1 || slices.Contains(f.events, "remove_old") {
				t.Fatalf("unexpected redeem=%d or remove_old in %v", svc.calls.Load(), f.events)
			}
			if !f.credentialExists(orph1) || (count == 2 && !f.credentialExists(orph2)) {
				t.Fatal("orphan local credential was deleted")
			}
			newTarget, _ := vault.NewTarget(p.connector, replaceNewWS)
			if !f.credentialExists(newTarget) {
				t.Fatal("new credential missing")
			}
			if _, exists, _ := f.local.readReplacement(); exists {
				t.Fatal("setup-replacement.json should be cleared after orphan replacement")
			}
		})
	}

	t.Run("bound replacement deletes only replaced old credential and retains extra orphan", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://old-conn.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		extraOrphan, _ := vault.NewTarget("https://extra-orphan.example", replaceOrph1WS)
		if err := f.storeDirect(extraOrphan, machineCredential(t)); err != nil {
			t.Fatal(err)
		}
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: "https://new-conn.example", name: "box", workdir: f.project}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("bound replacement with extra orphan failed: %v", err)
		}
		if svc.calls.Load() != 1 || f.credentialExists(oldTarget) || !f.credentialExists(extraOrphan) {
			t.Fatalf("calls=%d oldExists=%t extraOrphanExists=%t", svc.calls.Load(), f.credentialExists(oldTarget), f.credentialExists(extraOrphan))
		}
	})
}

func TestSetupReplacementFailureMatrix(t *testing.T) {
	t.Run("bad code after confirm preserves existing binding and zero rpc", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, "not-a-valid-code\n"), io.Discard, io.Discard)
		if clikit.ExitCode(err) != clikit.ExitDataErr || svc.calls.Load() != 0 {
			t.Fatalf("bad code = (err=%v calls=%d), want ExitDataErr and 0 calls", err, svc.calls.Load())
		}
		if got, ok, rErr := f.local.read(); rErr != nil || !ok || got != oldReg || !f.credentialExists(oldTarget) {
			t.Fatalf("old binding damaged after bad code: %+v ok=%t err=%v", got, ok, rErr)
		}
		if _, exists, _ := f.local.readReplacement(); exists {
			t.Fatal("bad code wrote setup-replacement.json")
		}
	})

	t.Run("server 4xx refusal removes attempt and restores superseded prior note", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc := &fakePairingServer{onRedeem: func(*workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
			return nil, connectrpc.NewError(connectrpc.CodeUnauthenticated, "expired")
		}}
		srv := enrollmentServer(t, svc, false)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		priorNote := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			Previous:           buildPreviousRecord(oldReg, true, true),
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
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
			t.Fatal("expected refusal error")
		}
		if svc.calls.Load() != 1 || !f.credentialExists(oldTarget) {
			t.Fatalf("calls=%d oldCred=%t", svc.calls.Load(), f.credentialExists(oldTarget))
		}
		if !strings.Contains(f.lastSummary.PriorPendingAttempt, "https://prior-attempt.example") {
			t.Fatalf("confirmation summary missed prior attempt: %+v", f.lastSummary)
		}
		restored, exists, err := f.local.readReplacement()
		if err != nil || !exists || !restored.equal(priorNote) {
			t.Fatalf("prior note not restored after 4xx refusal: got=%+v exists=%t err=%v", restored, exists, err)
		}
		got, ok, _ := f.local.read()
		if !ok || got != oldReg || f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatal("old registration or service mutated on refusal")
		}
	})

	t.Run("uncertain dropped reply keeps setup-replacement.json and preserves old binding", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc := &fakePairingServer{}
		srv := enrollmentServer(t, svc, true)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "not confirmed") {
			t.Fatalf("dropped reply error = %v, want uncertain error", err)
		}
		rec, exists, rErr := f.local.readReplacement()
		if rErr != nil || !exists || rec.NewWorkspaceID != "" || rec.CredentialSaved {
			t.Fatalf("uncertain setup-replacement.json = (%+v, exists=%t, err=%v)", rec, exists, rErr)
		}
		if got, ok, _ := f.local.read(); !ok || got != oldReg || !f.credentialExists(oldTarget) || f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatal("old binding mutated on uncertain reply")
		}
	})

	t.Run("new credential store failure keeps old service running and records issued ID", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failSave = true
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), replaceNewWS) {
			t.Fatalf("store failure err = %v, want issued workspace ID", err)
		}
		if svc.calls.Load() != 1 || slices.Contains(f.events, "unregister") {
			t.Fatalf("store failure stopped old service or replayed RPC: calls=%d events=%v", svc.calls.Load(), f.events)
		}
		rec, exists, rErr := f.local.readReplacement()
		if rErr != nil || !exists || rec.NewWorkspaceID != replaceNewWS || rec.CredentialSaved {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t, err=%v)", rec, exists, rErr)
		}
		if got, ok, _ := f.local.read(); !ok || got != oldReg || !f.credentialExists(oldTarget) || f.serviceSnap.WorkspaceID != replaceOldWS {
			t.Fatal("old binding mutated on credential store failure")
		}
	})

	t.Run("old service stop failure preserves both credentials and guides resume", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failUnregister = true
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(hintOf(err), "--resume-replacement "+replaceNewWS) {
			t.Fatalf("stop failure err=%v hint=%q, want --resume-replacement hint", err, hintOf(err))
		}
		if svc.calls.Load() != 1 || slices.Contains(f.events, "activate:"+replaceNewWS) {
			t.Fatalf("stop failure started new instance: calls=%d events=%v", svc.calls.Load(), f.events)
		}
		rec, exists, _ := f.local.readReplacement()
		if !exists || rec.NewWorkspaceID != replaceNewWS || !rec.CredentialSaved {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t), want CredentialSaved=true", rec, exists)
		}
		newTarget, _ := vault.NewTarget(oldReg.Connector, replaceNewWS)
		if !f.credentialExists(oldTarget) || !f.credentialExists(newTarget) {
			t.Fatal("both old and new credentials must be preserved after stop failure")
		}
		if got, ok, _ := f.local.read(); !ok || got != oldReg {
			t.Fatalf("registration.json changed despite stop failure: %+v", got)
		}
	})

	t.Run("activation failure keeps new registration and retains old credential", func(t *testing.T) {
		f := newReplaceFixture(t)
		f.failActivate = true
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if err == nil || !strings.Contains(hintOf(err), "--resume-replacement "+replaceNewWS) {
			t.Fatalf("activation failure err=%v hint=%q", err, hintOf(err))
		}
		if svc.calls.Load() != 1 || slices.Contains(f.events, "remove_old") {
			t.Fatalf("activation failure removed old cred or replayed RPC: calls=%d events=%v", svc.calls.Load(), f.events)
		}
		got, ok, _ := f.local.read()
		if !ok || got.Workspace != replaceNewWS {
			t.Fatalf("registration = %+v, want %s", got, replaceNewWS)
		}
		newTarget, _ := vault.NewTarget(oldReg.Connector, replaceNewWS)
		if !f.credentialExists(oldTarget) || !f.credentialExists(newTarget) {
			t.Fatal("both credentials must exist after activation failure")
		}
		rec, exists, _ := f.local.readReplacement()
		if !exists || !rec.CredentialSaved || rec.NewWorkspaceID != replaceNewWS {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t)", rec, exists)
		}
	})

	t.Run("old credential cleanup failure keeps new service running and sets old_cleanup_pending", func(t *testing.T) {
		if !usesCredentialFile() {
			return
		}
		f := newReplaceFixture(t)
		f.failRemoveOldErr = vault.ErrChanged
		_, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		var out, diag bytes.Buffer
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &diag); err != nil {
			t.Fatalf("cleanup failure should not fail running replacement: %v", err)
		}
		if !f.credentialExists(oldTarget) {
			t.Fatal("old credential disappeared despite ErrChanged")
		}
		rec, exists, err := f.local.readReplacement()
		if err != nil || !exists || !rec.OldCleanupPending {
			t.Fatalf("setup-replacement.json = (%+v, exists=%t, err=%v), want OldCleanupPending=true", rec, exists, err)
		}
		if !strings.Contains(diag.String(), "Warning:") || !strings.Contains(diag.String(), replaceOldWS) {
			t.Fatalf("missing cleanup warning in diagnostics: %q", diag.String())
		}
	})

	t.Run("receipt scope mismatch and dirty new state dir fail closed before saving or stopping old service", func(t *testing.T) {
		for _, mode := range []string{"scope_mismatch", "same_workspace_id", "dirty_state_dir"} {
			t.Run(mode, func(t *testing.T) {
				f := newReplaceFixture(t)
				svc := &fakePairingServer{onRedeem: func(*workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
					wsID := replaceNewWS
					scope := workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
					if mode == "scope_mismatch" {
						scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
					}
					if mode == "same_workspace_id" {
						wsID = replaceOldWS
					}
					return &workspacev1.RedeemConnectTokenResponse{
						WorkspaceId:     wsID,
						WorkspaceName:   "bad-receipt",
						TenantId:        testTeamID,
						CredentialToken: machineCredential(t),
						OwnerScope:      scope,
					}, nil
				}}
				srv := enrollmentServer(t, svc, false)
				oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
				oldTarget := f.seedBoundRegistration(oldReg, true, true)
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
				if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
					t.Fatalf("expected error for %s", mode)
				}
				if slices.Contains(f.events, "save") || slices.Contains(f.events, "unregister") {
					t.Fatalf("%s saved credential or stopped old service: %v", mode, f.events)
				}
				if got, ok, _ := f.local.read(); !ok || got != oldReg || !f.credentialExists(oldTarget) {
					t.Fatal("old binding mutated on bad receipt")
				}
				rec, exists, _ := f.local.readReplacement()
				if !exists || rec.CredentialSaved || rec.NewWorkspaceID == "" {
					t.Fatalf("setup-replacement.json should preserve issued ID evidence: %+v exists=%t", rec, exists)
				}
			})
		}
	})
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
				oldTarget := f.seedBoundRegistration(oldReg, true, true)
				f.confirmErr = nil
				p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
				if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err == nil {
					t.Fatalf("expected %s failure", failStage)
				}
				if svc.calls.Load() != 1 {
					t.Fatalf("initial redeem calls = %d, want 1", svc.calls.Load())
				}

				// Fix failure and test wrong workspace ID is refused.
				f.failUnregister = false
				f.failActivate = false
				f.confirmCalls = 0
				if err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceThirdWS}, nil, io.Discard, io.Discard); err == nil {
					t.Fatal("mismatched --resume-replacement workspace ID succeeded")
				}
				if f.confirmCalls != 0 {
					t.Fatal("mismatched workspace ID prompted confirmation")
				}

				// Resume with exact workspace ID: requires 1 confirmation, 0 RPCs, finishes cleanly.
				var out bytes.Buffer
				if err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, &out, &out); err != nil {
					t.Fatalf("resume replacement (%s) failed: %v", failStage, err)
				}
				if f.confirmCalls != 1 || svc.calls.Load() != 1 {
					t.Fatalf("resume confirm=%d redeem=%d, want 1/1", f.confirmCalls, svc.calls.Load())
				}
				got, ok, err := f.local.read()
				if err != nil || !ok || got.Workspace != replaceNewWS {
					t.Fatalf("registration after resume = (%+v, %t, %v)", got, ok, err)
				}
				newTarget, _ := vault.NewTarget(oldReg.Connector, replaceNewWS)
				if !f.credentialExists(newTarget) || (usesCredentialFile() && f.credentialExists(oldTarget)) {
					t.Fatalf("post-resume credentials: new=%t old=%t, want true/false", f.credentialExists(newTarget), f.credentialExists(oldTarget))
				}
				if _, exists, _ := f.local.readReplacement(); exists {
					t.Fatal("setup-replacement.json remained after resume completion")
				}
			})
		}
	})

	t.Run("resumes after cleanup failure and removes only old credential without another RPC", func(t *testing.T) {
		if !usesCredentialFile() {
			return
		}
		f := newReplaceFixture(t)
		f.failRemoveOldErr = vault.ErrChanged
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		oldTarget := f.seedBoundRegistration(oldReg, true, true)
		f.confirmErr = nil
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("initial replacement failed: %v", err)
		}
		f.failRemoveOldErr = nil
		f.confirmCalls = 0
		if err := f.local.setup(t.Context(), pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("resume after cleanup failure failed: %v", err)
		}
		newTarget, _ := vault.NewTarget(oldReg.Connector, replaceNewWS)
		if f.confirmCalls != 1 || svc.calls.Load() != 1 || !f.credentialExists(newTarget) || f.credentialExists(oldTarget) {
			t.Fatalf("post-cleanup-resume: confirms=%d calls=%d new=%t old=%t", f.confirmCalls, svc.calls.Load(), f.credentialExists(newTarget), f.credentialExists(oldTarget))
		}
		if _, exists, _ := f.local.readReplacement(); exists {
			t.Fatal("setup-replacement.json remained after cleanup resume")
		}
	})

	t.Run("post-confirm drift fails closed without second prompt or RPC", func(t *testing.T) {
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		f.seedBoundRegistration(oldReg, true, false)
		f.local.confirm = func(context.Context, replacementSummary) error {
			f.mu.Lock()
			f.confirmCalls++
			f.mu.Unlock()
			// Simulate drift after confirmation: registration switches to another workspace.
			drifted := oldReg
			drifted.Workspace = replaceThirdWS
			return f.local.write(drifted)
		}
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "box", workdir: f.project}
		err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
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
		var savedTok string
		f.local.check = func(context.Context) error { return nil }
		f.local.save = func(_ vault.Target, _ context.Context, tok string) error { savedTok = tok; return nil }
		f.local.load = func(vault.Target, context.Context) (string, error) { return savedTok, nil }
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
		host, ok, err := readHostingRecord(f.local.root)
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

		var savedTok string
		f.local.check = func(context.Context) error { return nil }
		f.local.save = func(_ vault.Target, _ context.Context, tok string) error { savedTok = tok; return nil }
		f.local.load = func(vault.Target, context.Context) (string, error) { return savedTok, nil }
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
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
			t.Fatalf("running detached replacement failed: %v", err)
		}
		if !stoppedOld.Load() || svc.calls.Load() != 1 || f.detachedRuns != 1 {
			t.Fatalf("stoppedOld=%t redeem=%d detached=%d", stoppedOld.Load(), svc.calls.Load(), f.detachedRuns)
		}
		host, ok, hErr := readHostingRecord(f.local.root)
		if hErr != nil || !ok || host.Mode != hostingModeDetached || host.Workspace != replaceNewWS {
			t.Fatalf("new hosting.json = (%+v, %t, %v)", host, ok, hErr)
		}
	})

	t.Run("foreground replacement onFirstOnline cleans old credential only after online and handles busy lock", func(t *testing.T) {
		if !usesCredentialFile() {
			return
		}
		f := newLinuxHostingFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{Server: srv.URL, Connector: "https://connector.example", Workspace: replaceOldWS, Workdir: f.project}
		if err := f.local.write(oldReg); err != nil {
			t.Fatal(err)
		}
		oldTarget, _ := vault.NewTarget(oldReg.Connector, oldReg.Workspace)
		if err := oldTarget.Store(t.Context(), machineCredential(t)); err != nil {
			t.Fatal(err)
		}
		var capturedCallback func()
		f.local.confirm = func(context.Context, replacementSummary) error { return nil }
		f.local.hosting.runForeground = func(_ context.Context, inst *installation, _ registration, _ config, _ string, _ io.Writer, _ func(string) (string, bool)) error {
			capturedCallback = inst.takeForegroundOnFirstOnline()
			inst.close()
			return nil
		}
		var diag bytes.Buffer
		p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, server: srv.URL, connector: oldReg.Connector, name: "fg", workdir: f.project, foreground: true}
		if err := f.local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, &diag); err != nil {
			t.Fatalf("foreground replacement setup failed: %v", err)
		}
		if svc.calls.Load() != 1 || capturedCallback == nil {
			t.Fatalf("redeem=%d callbackNil=%t", svc.calls.Load(), capturedCallback == nil)
		}
		// Before onFirstOnline fires, old credential must still exist.
		if _, err := oldTarget.Load(t.Context()); err != nil {
			t.Fatalf("old credential removed before foreground online: %v", err)
		}
		// Hold Wold while firing a separate callback call -> retains old cred and warns.
		oldDir, _ := canonicalWorkspaceStateDir(f.serviceDir, replaceOldWS)
		wLock, err := statelock.Acquire(oldDir)
		if err != nil {
			t.Fatal(err)
		}
		var busyDiag bytes.Buffer
		inv, _ := vault.Inspect(t.Context())
		oldVer, _ := inv.Lookup(oldTarget)
		newTarget, _ := vault.NewTarget(oldReg.Connector, replaceNewWS)
		rc := replacementContext{
			newReg:        registration{Server: srv.URL, Connector: oldReg.Connector, Workspace: replaceNewWS, Workdir: f.project},
			newTarget:     newTarget,
			oldReg:        oldReg,
			oldTarget:     oldTarget,
			oldVersion:    oldVer,
			hasOldVersion: true,
		}
		runForegroundDeferredCleanup(t.Context(), f.launcher, f.serviceDir, rc, removeVaultCredentialIfUnchanged, &busyDiag)
		_ = wLock.Release()
		if _, loadErr := oldTarget.Load(t.Context()); loadErr != nil {
			t.Fatalf("old credential removed while Wold busy: %v", loadErr)
		}
		if !strings.Contains(busyDiag.String(), "Warning:") {
			t.Fatalf("expected busy cleanup warning, got %q", busyDiag.String())
		}
		// Now Wold and G are free: firing capturedCallback deletes old credential and clears setup-replacement.json.
		capturedCallback()
		if _, loadErr := oldTarget.Load(t.Context()); !errors.Is(loadErr, vault.ErrNotFound) {
			t.Fatalf("old credential after foreground online cleanup = %v, want ErrNotFound", loadErr)
		}
		if _, statErr := os.Lstat(filepath.Join(f.serviceDir, setupReplacementFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("setup-replacement.json remained after foreground online cleanup: %v", statErr)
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
			f.seedBoundRegistration(oldReg, true, false)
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
		u := newDaemonUpdaterWithDriver(f.serviceDir, root, f.launcher, inst, service.UpdateDriver(f.launcher), service.ServiceDefPath(), "", os.LookupEnv)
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
	oldTarget := f.seedBoundRegistration(oldReg, true, false)
	token, err := f.local.load(oldTarget, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	oldStateDir, err := canonicalWorkspaceStateDir(f.serviceDir, oldReg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	// Build a saved-registration daemon config before replacement happens.
	staleCfg := config{
		server:            oldReg.Connector,
		workspaceID:       oldReg.Workspace,
		workdir:           oldReg.Workdir,
		fileRoot:          oldReg.Workdir,
		stateDir:          oldStateDir,
		serviceDir:        f.serviceDir,
		token:             token,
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
	f.seedBoundRegistration(oldReg, true, false)
	// Write a staged replacement candidate for replaceNewWS; normal daemon commands must ignore it and never prompt.
	staged := setupReplacementRecord{
		Schema:             setupReplacementSchema,
		Previous:           buildPreviousRecord(oldReg, true, true),
		RequestedServer:    oldReg.Server,
		RequestedConnector: oldReg.Connector,
		RequestedWorkdir:   f.otherProj,
		RequestedScope:     scopeUserValue,
		RequestedHosting:   platformDefaultHostingMode(),
		NewWorkspaceID:     replaceNewWS,
		CredentialSaved:    true,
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
	lf.local.load = func(vault.Target, context.Context) (string, error) { return machineCredential(t), nil }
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
		f.seedBoundRegistration(oldReg, true, true)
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
		err := f.local.setup(ctx, p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard)
		if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted || errors.Is(err, ErrReplacementDeclined) {
			t.Fatalf("post-confirm cancel err = %v (exit=%d), want ExitError(130, context.Canceled) without ErrReplacementDeclined", err, clikit.ExitCode(err))
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("canceled replacement redeemed %d times, want 0", svc.calls.Load())
		}
		if got, ok, rErr := f.local.read(); rErr != nil || !ok || got != oldReg {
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
		f.seedBoundRegistration(oldReg, true, true)
		newTarget, err := vault.NewTarget(oldReg.Connector, replaceNewWS)
		if err != nil {
			t.Fatal(err)
		}
		if saveErr := f.local.save(newTarget, t.Context(), machineCredential(t)); saveErr != nil {
			t.Fatal(saveErr)
		}
		staged := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			Previous:           buildPreviousRecord(oldReg, true, true),
			RequestedServer:    oldReg.Server,
			RequestedConnector: oldReg.Connector,
			RequestedWorkdir:   f.otherProj,
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
			NewWorkspaceID:     replaceNewWS,
			CredentialSaved:    true,
		}
		if wErr := f.local.writeReplacement(staged); wErr != nil {
			t.Fatal(wErr)
		}
		ctx, cancel := context.WithCancel(t.Context())
		f.local.confirm = func(context.Context, replacementSummary) error {
			cancel()
			return nil
		}
		resumeErr := f.local.setup(ctx, pairing{resumeReplacement: replaceNewWS}, nil, io.Discard, io.Discard)
		if !errors.Is(resumeErr, context.Canceled) || clikit.ExitCode(resumeErr) != exitCodeInterrupted || errors.Is(resumeErr, ErrReplacementDeclined) {
			t.Fatalf("resume post-confirm cancel err = %v (exit=%d), want ExitError(130, context.Canceled) without ErrReplacementDeclined", resumeErr, clikit.ExitCode(resumeErr))
		}
		if got, ok, rErr := f.local.read(); rErr != nil || !ok || got != oldReg {
			t.Fatalf("old registration mutated after resume cancel: (%+v, %t, %v)", got, ok, rErr)
		}
	})

	t.Run("verifyNoSetupDrift_canceled_ctx_returns_130_not_declined", func(t *testing.T) {
		f := newReplaceFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := f.local.verifyNoSetupDrift(ctx, setupInspection{}, false)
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
				f.seedBoundRegistration(oldReg, true, true)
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
