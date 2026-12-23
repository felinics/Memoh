package workspacedeps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/workspace/bridge"
	"github.com/felinics/memoh/internal/workspacedeps/catalog"
)

const (
	svcAgentYAML = `id: agent-x
name: Agent X
category: agent
source: managed
provides: [agent-x]
platforms:
  - { os: linux, arch: [amd64, arm64], libc: glibc }
  - { os: darwin, arch: [arm64, amd64] }
version:
  pin: "2.0.0"
scripts:
  install: install.sh
  update: update.sh
  remove: remove.sh
`
	svcToolYAML = `id: tool-y
name: Tool Y
category: tool
source: managed
provides: [tool-y]
platforms:
  - { os: linux, arch: [amd64, arm64], libc: glibc }
  - { os: darwin, arch: [arm64, amd64] }
scripts:
  install: install.sh
  remove: remove.sh
  check_update: check-update.sh
`
	svcImageYAML = `id: img-z
name: Image Z
category: runtime
source: image
provides: [z]
platforms:
  - { os: linux, arch: [amd64, arm64], libc: glibc }
  - { os: darwin, arch: [arm64, amd64] }
`
	svcMacOnlyYAML = `id: mac-only
name: Mac Only
category: tool
source: managed
provides: [mac-only]
platforms:
  - { os: darwin, arch: [arm64] }
scripts:
  install: install.sh
  remove: remove.sh
`
	svcToolInstallScript = "dep_log installing tool-y\n"
	svcToolRemoveScript  = "dep_log removing tool-y\n"
	svcToolCheckScript   = "dep_result '{\"installed\":\"1.0.0\",\"latest\":\"1.2.0\",\"update_available\":true}'\n"
)

func serviceCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	noop := "dep_log noop\n"
	fsys := fstest.MapFS{
		"agent-x/dependency.yaml":  &fstest.MapFile{Data: []byte(svcAgentYAML)},
		"agent-x/install.sh":       &fstest.MapFile{Data: []byte("dep_log install agent\n")},
		"agent-x/update.sh":        &fstest.MapFile{Data: []byte("dep_log update agent\n")},
		"agent-x/remove.sh":        &fstest.MapFile{Data: []byte(noop)},
		"tool-y/dependency.yaml":   &fstest.MapFile{Data: []byte(svcToolYAML)},
		"tool-y/install.sh":        &fstest.MapFile{Data: []byte(svcToolInstallScript)},
		"tool-y/remove.sh":         &fstest.MapFile{Data: []byte(svcToolRemoveScript)},
		"tool-y/check-update.sh":   &fstest.MapFile{Data: []byte(svcToolCheckScript)},
		"img-z/dependency.yaml":    &fstest.MapFile{Data: []byte(svcImageYAML)},
		"mac-only/dependency.yaml": &fstest.MapFile{Data: []byte(svcMacOnlyYAML)},
		"mac-only/install.sh":      &fstest.MapFile{Data: []byte(noop)},
		"mac-only/remove.sh":       &fstest.MapFile{Data: []byte(noop)},
	}
	cat, err := catalog.LoadFS(fsys)
	if err != nil {
		t.Fatalf("LoadFS: %v", err)
	}
	return cat
}

// fakeStore is an in-memory Store that records every status transition.
type fakeStore struct {
	mu      sync.Mutex
	now     func() time.Time
	records map[InstallationKey]Installation
	history map[InstallationKey][]Status
	writes  int
	nextID  int
}

func newFakeStore(now func() time.Time) *fakeStore {
	return &fakeStore{
		now:     now,
		records: make(map[InstallationKey]Installation),
		history: make(map[InstallationKey][]Status),
	}
}

func keyOf(rec Installation) InstallationKey {
	return InstallationKey{BotID: rec.BotID, DependencyID: rec.DependencyID}
}

// seed stores rec verbatim without counting it as a write.
func (f *fakeStore) seed(rec Installation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rec.ID == "" {
		f.nextID++
		rec.ID = "rec-" + strconv.Itoa(f.nextID)
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = f.now()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = rec.UpdatedAt
	}
	f.records[keyOf(rec)] = rec
}

func (f *fakeStore) get(key InstallationKey) (Installation, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[key]
	return rec, ok
}

func (f *fakeStore) statuses(key InstallationKey) []Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Status(nil), f.history[key]...)
}

func (f *fakeStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *fakeStore) Get(_ context.Context, key InstallationKey) (Installation, error) {
	rec, ok := f.get(key)
	if !ok {
		return Installation{}, ErrInstallationNotFound
	}
	return rec, nil
}

func (f *fakeStore) list(match func(Installation) bool) []Installation {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Installation
	for _, rec := range f.records {
		if match(rec) {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.BotID != b.BotID {
			return a.BotID < b.BotID
		}
		return a.DependencyID < b.DependencyID
	})
	return out
}

func (f *fakeStore) ListForBot(_ context.Context, botID string) ([]Installation, error) {
	return f.list(func(rec Installation) bool { return rec.BotID == botID }), nil
}

func (f *fakeStore) ListByStatus(_ context.Context, status Status) ([]Installation, error) {
	return f.list(func(rec Installation) bool { return rec.Status == status }), nil
}

func (f *fakeStore) ListStaleOperations(_ context.Context, olderThan time.Duration) ([]Installation, error) {
	now := f.now()
	return f.list(func(rec Installation) bool {
		return rec.Status.InProgress() && now.Sub(rec.UpdatedAt) >= olderThan
	}), nil
}

func (f *fakeStore) ClaimOperation(_ context.Context, in UpsertInstallation, operationID string) (Installation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, exists := f.records[in.InstallationKey]
	if exists && rec.Status.InProgress() {
		return Installation{}, ErrBusy
	}
	if !exists {
		f.nextID++
		rec = Installation{ID: "rec-" + strconv.Itoa(f.nextID), BotID: in.BotID, DependencyID: in.DependencyID, Source: in.Source, SourceURL: in.SourceURL, RegistryID: in.RegistryID, DefinitionRevision: in.DefinitionRevision, CreatedAt: f.now()}
	}
	rec.Status, rec.LastError, rec.LastErrorCode, rec.OperationID = in.Status, "", "", operationID
	rec.UpdatedAt = f.now()
	f.records[in.InstallationKey] = rec
	f.writes++
	f.history[in.InstallationKey] = append(f.history[in.InstallationKey], in.Status)
	return rec, nil
}

func (f *fakeStore) FinishOperation(_ context.Context, key InstallationKey, operationID string, terminal *Installation) (Installation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, exists := f.records[key]
	if !exists || rec.OperationID != operationID {
		return Installation{}, ErrBusy
	}
	f.writes++
	if terminal == nil {
		delete(f.records, key)
		return rec, nil
	}
	finished := *terminal
	finished.ID, finished.BotID, finished.DependencyID = rec.ID, rec.BotID, rec.DependencyID
	finished.CreatedAt, finished.UpdatedAt, finished.OperationID = rec.CreatedAt, f.now(), ""
	f.records[key] = finished
	f.history[key] = append(f.history[key], finished.Status)
	return finished, nil
}

func (f *fakeStore) Upsert(_ context.Context, in UpsertInstallation) (Installation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	rec, ok := f.records[in.InstallationKey]
	if ok && rec.OperationID != "" {
		return Installation{}, ErrBusy
	}
	if !ok {
		f.nextID++
		rec = Installation{ID: "rec-" + strconv.Itoa(f.nextID), BotID: in.BotID, DependencyID: in.DependencyID, CreatedAt: f.now()}
	}
	rec.Source = in.Source
	rec.Status = in.Status
	rec.InstalledVersion = in.InstalledVersion
	rec.ManifestDigest = in.ManifestDigest
	rec.LastError = ""
	rec.UpdatedAt = f.now()
	f.records[in.InstallationKey] = rec
	f.history[in.InstallationKey] = append(f.history[in.InstallationKey], in.Status)
	return rec, nil
}

func (f *fakeStore) SetStatus(_ context.Context, key InstallationKey, status Status, lastErrorCode string) (Installation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[key]
	if !ok {
		return Installation{}, ErrInstallationNotFound
	}
	if rec.OperationID != "" {
		return Installation{}, ErrBusy
	}
	f.writes++
	rec.Status = status
	rec.LastError, rec.LastErrorCode = "", lastErrorCode
	rec.UpdatedAt = f.now()
	f.records[key] = rec
	f.history[key] = append(f.history[key], status)
	return rec, nil
}

func (f *fakeStore) UpdateObserved(_ context.Context, key InstallationKey, upd ObservedUpdate) (Installation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[key]
	if !ok {
		return Installation{}, ErrInstallationNotFound
	}
	if rec.OperationID != "" {
		return Installation{}, ErrBusy
	}
	f.writes++
	if upd.Source != nil {
		rec.Source = *upd.Source
	}
	if upd.InstalledVersion != nil {
		rec.InstalledVersion = *upd.InstalledVersion
	}
	if upd.LatestVersion != nil {
		rec.LatestVersion = *upd.LatestVersion
	}
	if upd.UpdateAvailable != nil {
		rec.UpdateAvailable = *upd.UpdateAvailable
	}
	if upd.UpdateCheckedVersion != nil {
		rec.UpdateCheckedVersion = *upd.UpdateCheckedVersion
	}
	if upd.LastCheckedAt != nil {
		at := *upd.LastCheckedAt
		rec.LastCheckedAt = &at
	}
	if upd.LastError != nil {
		rec.LastError = *upd.LastError
	}
	if upd.LastErrorCode != nil {
		rec.LastErrorCode = *upd.LastErrorCode
	}
	if upd.ManifestDigest != nil {
		rec.ManifestDigest = *upd.ManifestDigest
	}
	rec.UpdatedAt = f.now()
	f.records[key] = rec
	return rec, nil
}

func (f *fakeStore) Delete(_ context.Context, key InstallationKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.records[key]; !ok {
		return ErrInstallationNotFound
	}
	f.writes++
	delete(f.records, key)
	return nil
}

// fakeWorkspace is a WorkspaceAccess over one bridge client and data root
// with per-target states.
type fakeWorkspace struct {
	mu          sync.Mutex
	client      *bridge.Client
	dataRoot    string
	states      map[string]WorkspaceState
	ensureErr   error
	ensureCalls []string
	resetFns    []func(string)
}

func newFakeWorkspace(client *bridge.Client, dataRoot string) *fakeWorkspace {
	return &fakeWorkspace{client: client, dataRoot: dataRoot, states: make(map[string]WorkspaceState)}
}

func (f *fakeWorkspace) setState(botID string, state WorkspaceState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[botID] = state
}

func (f *fakeWorkspace) Client(_ context.Context, _ string) (*bridge.Client, error) {
	return f.client, nil
}

func (f *fakeWorkspace) DataRoot(_ context.Context, _ string) (string, error) {
	return f.dataRoot, nil
}

func (f *fakeWorkspace) State(_ context.Context, botID string) (WorkspaceState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if state, ok := f.states[botID]; ok {
		return state, nil
	}
	return WorkspaceRunning, nil
}

func (f *fakeWorkspace) EnsureRunning(_ context.Context, botID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls = append(f.ensureCalls, botID)
	if f.ensureErr != nil {
		return f.ensureErr
	}
	f.states[botID] = WorkspaceRunning
	return nil
}

func (f *fakeWorkspace) OnBridgeReset(fn func(botID string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetFns = append(f.resetFns, fn)
}

func (f *fakeWorkspace) reset(botID string) {
	f.mu.Lock()
	fns := slices.Clone(f.resetFns)
	f.mu.Unlock()
	for _, fn := range fns {
		fn(botID)
	}
}

// serviceFixture wires a Service to fakes. The bridge client is real (an
// in-process bridgesvc over a temporary data root) so state.json and shim
// writes are exercised for real, while probe, discovery, and script runs are
// replaced by the fixture's functions.
type serviceFixture struct {
	t        *testing.T
	now      time.Time
	store    *fakeStore
	ws       *fakeWorkspace
	cat      *catalog.Catalog
	svc      *Service
	platform Platform
	dataRoot string
	client   *bridge.Client

	mu            sync.Mutex
	observed      map[string]Observed
	discoverCalls int
	runs          []RunSpec
	runFn         func(RunSpec) (Result, error)
	env           []string
}

const (
	testBot    = "bot-a"
	testTarget = "native"
)

func newServiceFixture(t *testing.T) *serviceFixture {
	t.Helper()
	f := &serviceFixture{
		t:        t,
		now:      time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC),
		cat:      serviceCatalog(t),
		observed: make(map[string]Observed),
	}
	f.client = newExecTestClient(t)
	f.dataRoot = t.TempDir()
	f.platform = Platform{OS: "linux", Arch: "amd64", Libc: "glibc", TmpDir: t.TempDir()}
	now := func() time.Time { return f.now }
	f.store = newFakeStore(now)
	f.ws = newFakeWorkspace(f.client, f.dataRoot)
	f.svc = NewService(Options{
		Workspace: f.ws,
		Store:     f.store,
		Catalog:   f.cat,
		Logger:    slog.New(slog.DiscardHandler),
		Now:       now,
		ScriptEnv: func(context.Context) []string { return f.env },

		LauncherCommands: map[string]string{"codex": "codex", "claude-code": "claude", "grok": "grok"},
	})
	f.svc.probe = func(context.Context, *bridge.Client) (Platform, error) { return f.platform, nil }
	f.svc.discover = func(_ context.Context, _ *bridge.Client, _ *catalog.Catalog, _ string, ids []string, _ Platform) (map[string]Observed, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.discoverCalls++
		out := make(map[string]Observed, len(ids))
		for _, id := range ids {
			if obs, ok := f.observed[id]; ok {
				out[id] = obs
			} else {
				out[id] = Observed{DepID: id}
			}
		}
		return out, nil
	}
	f.svc.run = func(_ context.Context, _ *bridge.Client, spec RunSpec, _ LogSink) (Result, error) {
		f.mu.Lock()
		f.runs = append(f.runs, spec)
		fn := f.runFn
		f.mu.Unlock()
		if fn == nil {
			return Result{}, nil
		}
		return fn(spec)
	}
	return f
}

func (f *serviceFixture) ctx() context.Context {
	return testContext(f.t)
}

func (*serviceFixture) key(depID string) InstallationKey {
	return InstallationKey{BotID: testBot, DependencyID: depID}
}

func (f *serviceFixture) home(depID string) string {
	return Home(f.dataRoot, depID)
}

// present marks depID as discovered.
func (f *serviceFixture) present(depID string, source Source, version string, state *State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	command := filepath.Join(f.home(depID), "current", "bin", depID)
	f.observed[depID] = Observed{
		DepID:       depID,
		Present:     true,
		Source:      source,
		Version:     version,
		Command:     command,
		Entrypoints: map[string]string{depID: command},
		State:       state,
		Candidates:  []Candidate{{Source: source, Path: command, Version: version}},
	}
}

// presentCandidates marks depID as discovered with several copies, the first
// of which is the discovery winner (discovery lists managed, then toolkit,
// then PATH).
func (f *serviceFixture) presentCandidates(depID string, state *State, candidates ...Candidate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	winner := candidates[0]
	f.observed[depID] = Observed{
		DepID:       depID,
		Present:     true,
		Source:      winner.Source,
		Version:     winner.Version,
		Command:     winner.Path,
		Entrypoints: map[string]string{depID: winner.Path},
		State:       state,
		Candidates:  candidates,
	}
}

func (f *serviceFixture) absent(depID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.observed, depID)
}

func (f *serviceFixture) setRun(fn func(RunSpec) (Result, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runFn = fn
}

func (f *serviceFixture) runSpecs() []RunSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]RunSpec(nil), f.runs...)
}

func (f *serviceFixture) discovered() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.discoverCalls
}

func (f *serviceFixture) seed(depID string, status Status, version string) {
	f.store.seed(Installation{BotID: testBot, DependencyID: depID, Source: InstallationSourceManaged, Status: status, InstalledVersion: version})
}

func (*serviceFixture) entry(t *testing.T, result ListResult, depID string) Entry {
	t.Helper()
	for _, entry := range result.Entries {
		if entry.Dependency.ID == depID {
			return entry
		}
	}
	t.Fatalf("no entry for %s in %+v", depID, result.Entries)
	return Entry{}
}

func (f *serviceFixture) writeState(t *testing.T, depID string, state State) {
	t.Helper()
	home := f.home(depID)
	if err := os.MkdirAll(home, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", home, err)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := os.WriteFile(StatePath(home), data, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

func (f *serviceFixture) readState(t *testing.T, depID string) State {
	t.Helper()
	data, err := os.ReadFile(StatePath(f.home(depID)))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if strings.Contains(strings.TrimSpace(string(data)), "\n") {
		t.Errorf("state.json must be a single line, got %q", data)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode state.json %q: %v", data, err)
	}
	return state
}

func (f *serviceFixture) shimPath(name string) string {
	return filepath.Join(ShimDir(f.dataRoot), name)
}

// writeShim plants a pre-existing shim, as a previous install would have.
func (f *serviceFixture) writeShim(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(ShimDir(f.dataRoot), 0o750); err != nil {
		t.Fatalf("mkdir shim dir: %v", err)
	}
	writeExecutable(t, ShimDir(f.dataRoot), name, "exit 0\n")
}

// installResult is the result an install-like fake run reports.
func (f *serviceFixture) installResult(depID, version string) Result {
	return Result{Version: version, Entrypoints: map[string]string{depID: filepath.Join(f.home(depID), "current", "bin", depID)}}
}

func actionsOf(entry Entry) string {
	parts := make([]string, 0, len(entry.Actions))
	for _, action := range entry.Actions {
		parts = append(parts, string(action))
	}
	return strings.Join(parts, ",")
}

func statusesEqual(got []Status, want ...Status) bool {
	return slices.Equal(got, want)
}

func TestListReconcilesThreeStatesAndCaches(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("agent-x", StatusInstalled, "1.9.0")
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.present("agent-x", SourceManaged, "2.0.0", &State{Version: "2.0.0", ManifestDigest: "sha256:aaa"})
	f.present("img-z", SourceToolkit, "22.0.0", nil)

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if result.Workspace != WorkspaceRunning || result.Platform != f.platform {
		t.Errorf("result = %+v, want running on %+v", result, f.platform)
	}

	agent := f.entry(t, result, "agent-x")
	if agent.Status != StatusInstalled || agent.InstalledVersion != "2.0.0" || agent.LatestVersion != "" || agent.UpdateAvailable || agent.Overlay || agent.ImageVersion != "" {
		t.Errorf("agent-x entry = %+v", agent)
	}
	if rec, _ := f.store.get(f.key("agent-x")); rec.InstalledVersion != "2.0.0" || rec.LatestVersion != "" || rec.ManifestDigest != "sha256:aaa" {
		t.Errorf("agent-x record not corrected: %+v", rec)
	}
	if got := actionsOf(agent); got != "update,reinstall,remove" {
		t.Errorf("agent-x actions = %s", got)
	}

	tool := f.entry(t, result, "tool-y")
	if tool.Status != StatusMissing || tool.InstalledVersion != "1.0.0" {
		t.Errorf("tool-y entry = %+v, want missing", tool)
	}
	if got := actionsOf(tool); got != "install,remove" {
		t.Errorf("tool-y actions = %s", got)
	}

	image := f.entry(t, result, "img-z")
	if image.Status != StatusInstalled || image.Installation == nil || image.Installation.Source != InstallationSourceImage || image.InstalledVersion != "22.0.0" {
		t.Errorf("img-z entry = %+v, want adopted as image", image)
	}
	if image.ImageVersion != "22.0.0" || image.Overlay {
		t.Errorf("img-z baseline = %+v, want the toolkit copy as image version and no overlay", image)
	}
	if len(image.Actions) != 0 {
		t.Errorf("img-z actions = %v, want none without an install script", image.Actions)
	}

	mac := f.entry(t, result, "mac-only")
	if mac.Status != "" || mac.Installation != nil || mac.PlatformSupported || actionsOf(mac) != "install" {
		t.Errorf("mac-only entry = %+v", mac)
	}

	if f.discovered() != 1 {
		t.Fatalf("discover calls = %d, want 1", f.discovered())
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List (cached): %v", err)
	}
	if f.discovered() != 1 {
		t.Errorf("discover calls after cached List = %d, want 1", f.discovered())
	}
	if _, err := f.svc.Refresh(f.ctx(), testBot); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if f.discovered() != 2 {
		t.Errorf("discover calls after Refresh = %d, want 2", f.discovered())
	}
	f.ws.reset(testBot)
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List after bridge reset: %v", err)
	}
	if f.discovered() != 3 {
		t.Errorf("discover calls after bridge reset = %d, want 3", f.discovered())
	}
}

func TestListLeavesInProgressAndFailedRecordsAlone(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("agent-x", StatusInstalling, "")
	f.store.seed(Installation{BotID: testBot, DependencyID: "tool-y", Source: InstallationSourceManaged, Status: StatusFailed, InstalledVersion: "1.0.0", LastError: "boom"})
	f.present("agent-x", SourceManaged, "1.9.0", nil)
	f.present("tool-y", SourceManaged, "1.0.1", nil)
	before := f.store.writeCount()

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	agent := f.entry(t, result, "agent-x")
	if agent.Status != StatusInstalling || len(agent.Actions) != 0 || agent.InstalledVersion != "1.9.0" {
		t.Errorf("in-progress entry = %+v", agent)
	}
	if rec, _ := f.store.get(f.key("agent-x")); rec.InstalledVersion != "" {
		t.Errorf("in-progress record was written: %+v", rec)
	}
	tool := f.entry(t, result, "tool-y")
	if tool.Status != StatusFailed || tool.InstalledVersion != "1.0.1" || tool.Installation.LastError != "boom" {
		t.Errorf("failed entry = %+v", tool)
	}
	if rec, _ := f.store.get(f.key("tool-y")); rec.Status != StatusFailed || rec.InstalledVersion != "1.0.1" {
		t.Errorf("failed record = %+v, want facts corrected and status kept", rec)
	}
	if f.store.writeCount() != before+1 {
		t.Errorf("store writes = %d, want exactly one (tool-y facts)", f.store.writeCount()-before)
	}

	f.absent("tool-y")
	f.svc.cache.Invalidate(testBot)
	result, err = f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if tool := f.entry(t, result, "tool-y"); tool.Status != StatusFailed || actionsOf(tool) != "install,remove" {
		t.Errorf("failed+absent entry = %+v", tool)
	}
}

// TestListImageBaselineAndOverlay covers the two shapes an installable
// dependency the image also ships can take: image copy only (a baseline the
// panel offers to install over) and a managed overlay on top of it (what
// remove clears along with the managed copy).
func TestListImageBaselineAndOverlay(t *testing.T) {
	f := newServiceFixture(t)
	f.present("agent-x", SourceToolkit, "1.9.0", nil)
	f.store.seed(Installation{BotID: testBot, DependencyID: "tool-y", Source: InstallationSourceManaged, Status: StatusInstalled, InstalledVersion: "1.0.0", LatestVersion: "1.2.0", UpdateAvailable: true, UpdateCheckedVersion: "1.0.0"})
	managedTool := Candidate{Source: SourceManaged, Path: filepath.Join(f.home("tool-y"), "current", "bin", "tool-y"), Version: "1.0.0"}
	imageTool := Candidate{Source: SourceToolkit, Path: "/opt/memoh/toolkit/bin/tool-y", Version: "0.9.0"}
	f.presentCandidates("tool-y", &State{Version: "1.0.0", PreviousVersion: "0.9.5"}, managedTool, imageTool)

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	agent := f.entry(t, result, "agent-x")
	if agent.InstalledVersion != "1.9.0" || agent.ImageVersion != "1.9.0" || agent.Overlay || agent.Installation.Source != InstallationSourceImage {
		t.Errorf("agent-x entry = %+v, want the image copy as baseline", agent)
	}
	if got := actionsOf(agent); got != "install,remove" {
		t.Errorf("agent-x actions = %s, want install and remove", got)
	}
	tool := f.entry(t, result, "tool-y")
	if !tool.Overlay || tool.InstalledVersion != "1.0.0" || tool.ImageVersion != "0.9.0" || tool.Installation.Source != InstallationSourceManaged {
		t.Errorf("tool-y entry = %+v, want the managed overlay in effect over the image copy", tool)
	}
	if !tool.UpdateAvailable || tool.LatestVersion != "1.2.0" {
		t.Errorf("tool-y update state = %+v", tool)
	}
	if got := actionsOf(tool); got != "update,reinstall,remove,rollback,check_update" {
		t.Errorf("tool-y actions = %s", got)
	}

	// Removing the dependency clears both copies; discovery has nothing left
	// to adopt and the installed list must drop the row.
	f.writeState(t, "tool-y", State{Version: "1.0.0", Entrypoints: map[string]string{"tool-y": managedTool.Path}})
	if _, err := f.svc.Remove(f.ctx(), testBot, "tool-y", nil); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	f.absent("tool-y")
	result, err = f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	tool = f.entry(t, result, "tool-y")
	if tool.Status != "" || tool.InstalledVersion != "" || tool.Installation != nil || tool.Observed.Present {
		t.Errorf("tool-y entry after remove = %+v, want an absent dependency", tool)
	}
	if got := actionsOf(tool); got != "install" {
		t.Errorf("tool-y actions after remove = %s", got)
	}
}

func TestListWhenWorkspaceUnavailable(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	for _, state := range []WorkspaceState{WorkspaceNotRunning, WorkspaceMissing} {
		f.ws.setState(testBot, state)
		result, err := f.svc.List(f.ctx(), testBot)
		if err != nil {
			t.Fatalf("List(%s): %v", state, err)
		}
		if result.Workspace != state || len(result.Entries) != len(f.cat.List()) {
			t.Errorf("List(%s) = %+v", state, result)
		}
		tool := f.entry(t, result, "tool-y")
		if tool.Status != StatusInstalled || tool.InstalledVersion != "1.0.0" || len(tool.Actions) != 0 || !tool.PlatformSupported {
			t.Errorf("offline entry = %+v", tool)
		}
		if agent := f.entry(t, result, "agent-x"); agent.Status != "" || agent.Installation != nil || agent.ImageVersion != "" || agent.Overlay {
			t.Errorf("offline agent entry = %+v, want no discovery facts", agent)
		}
	}
	if f.discovered() != 0 {
		t.Errorf("discover ran %d times on an unavailable workspace", f.discovered())
	}
	if len(f.ws.ensureCalls) != 0 {
		t.Errorf("List started the workspace: %v", f.ws.ensureCalls)
	}
}

func TestPreflight(t *testing.T) {
	f := newServiceFixture(t)
	f.present("agent-x", SourceManaged, "2.0.0", nil)

	result, err := f.svc.Preflight(f.ctx(), testBot, []string{"agent-x", "tool-y", "mac-only", "nope"})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if result.Workspace != WorkspaceRunning || len(result.Items) != 4 {
		t.Fatalf("Preflight = %+v", result)
	}
	want := map[string]PreflightItem{
		"agent-x":  {DependencyID: "agent-x", Name: "Agent X", Satisfied: true, InstalledVersion: "2.0.0"},
		"tool-y":   {DependencyID: "tool-y", Name: "Tool Y", Reason: PreflightReasonMissing},
		"mac-only": {DependencyID: "mac-only", Name: "Mac Only", Reason: PreflightReasonPlatformUnsupported},
		"nope":     {DependencyID: "nope", Reason: PreflightReasonUnknownDependency},
	}
	for _, item := range result.Items {
		if item != want[item.DependencyID] {
			t.Errorf("item = %+v, want %+v", item, want[item.DependencyID])
		}
	}

	// Any present copy satisfies preflight; there is no version to match.
	f.present("agent-x", SourceManaged, "1.9.0", nil)
	f.svc.cache.Invalidate(testBot)
	result, err = f.svc.Preflight(f.ctx(), testBot, []string{"agent-x"})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if item := result.Items[0]; !item.Satisfied || item.Reason != "" || item.InstalledVersion != "1.9.0" {
		t.Errorf("older copy item = %+v, want satisfied", item)
	}

	f.ws.setState(testBot, WorkspaceMissing)
	result, err = f.svc.Preflight(f.ctx(), testBot, []string{"agent-x"})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if result.Workspace != WorkspaceMissing || len(result.Items) != 0 {
		t.Errorf("Preflight on missing workspace = %+v", result)
	}
	if len(f.ws.ensureCalls) != 0 {
		t.Errorf("Preflight started the workspace: %v", f.ws.ensureCalls)
	}
}

func TestInstallSucceeds(t *testing.T) {
	f := newServiceFixture(t)
	f.env = []string{"NPM_MIRROR=https://mirror"}
	f.setRun(func(spec RunSpec) (Result, error) { return f.installResult(spec.DepID, "1.0.0"), nil })
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	sink := newRecordingSink()

	result, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", sink)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if result.DependencyID != "tool-y" || result.Action != catalog.ActionInstall || result.Version != "1.0.0" || result.Installation.Status != StatusInstalled {
		t.Errorf("result = %+v", result)
	}
	specs := f.runSpecs()
	if len(specs) != 1 {
		t.Fatalf("runs = %d, want 1", len(specs))
	}
	spec := specs[0]
	if spec.Action != catalog.ActionInstall || spec.Script != svcToolInstallScript || spec.Home != f.home("tool-y") || spec.ShimDir != ShimDir(f.dataRoot) || spec.Version != "" || spec.Platform != f.platform {
		t.Errorf("spec = %+v", spec)
	}
	if spec.Timeout != time.Duration(catalog.DefaultInstallTimeout)*time.Second || len(spec.ExtraEnv) != 1 || spec.ExtraEnv[0] != "NPM_MIRROR=https://mirror" {
		t.Errorf("spec timeout/env = %v %v", spec.Timeout, spec.ExtraEnv)
	}

	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusInstalling, StatusInstalled) {
		t.Errorf("status history = %v", got)
	}
	rec, _ := f.store.get(f.key("tool-y"))
	dep := f.cat.MustGet("tool-y")
	if rec.Source != InstallationSourceManaged || rec.InstalledVersion != "1.0.0" || rec.ManifestDigest != dep.ManifestDigest {
		t.Errorf("record = %+v", rec)
	}

	state := f.readState(t, "tool-y")
	if state.DependencyID != "tool-y" || state.Version != "1.0.0" || state.ManifestDigest != dep.ManifestDigest || !state.InstalledAt.Equal(f.now) || state.PreviousVersion != "" {
		t.Errorf("state.json = %+v", state)
	}
	if state.Entrypoints["tool-y"] != result.Entrypoints["tool-y"] {
		t.Errorf("entrypoints = %v vs %v", state.Entrypoints, result.Entrypoints)
	}
	info, err := os.Stat(f.shimPath("tool-y"))
	if err != nil {
		t.Fatalf("shim: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Errorf("shim mode = %v, want executable", info.Mode())
	}

	if f.discovered() != 1 {
		t.Fatalf("discover calls = %d", f.discovered())
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	if f.discovered() != 2 {
		t.Errorf("cache was not invalidated after install (discover calls = %d)", f.discovered())
	}

	if _, err := f.svc.Install(f.ctx(), testBot, "agent-x", "", nil); err != nil {
		t.Fatalf("Install agent: %v", err)
	}
	if agentSpec := f.runSpecs()[1]; agentSpec.Version != "2.0.0" {
		t.Errorf("agent spec version = %q, want the manifest pin when none is requested", agentSpec.Version)
	}
	shim, err := os.ReadFile(f.shimPath("agent-x"))
	if err != nil {
		t.Fatalf("agent shim: %v", err)
	}
	if !strings.Contains(string(shim), "SSL_CERT_FILE") {
		t.Errorf("agent shim = %q, want the CA bundle export", shim)
	}
}

// TestInstallRequestedVersion pins the version contract: the requested
// version reaches the script as MEMOH_DEP_VERSION (over a manifest pin), and
// the version recorded is the one the script reports, not the request.
func TestInstallRequestedVersion(t *testing.T) {
	f := newServiceFixture(t)
	f.setRun(func(spec RunSpec) (Result, error) { return f.installResult(spec.DepID, "1.3.1"), nil })

	result, err := f.svc.Install(f.ctx(), testBot, "tool-y", " 1.3 ", nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if spec := f.runSpecs()[0]; spec.Version != "1.3" {
		t.Errorf("MEMOH_DEP_VERSION = %q, want the trimmed request", spec.Version)
	}
	if result.Version != "1.3.1" || result.Installation.InstalledVersion != "1.3.1" || f.readState(t, "tool-y").Version != "1.3.1" {
		t.Errorf("recorded version = %+v, want the script's 1.3.1", result)
	}

	if _, err := f.svc.Update(f.ctx(), testBot, "agent-x", "2.5.0", nil); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if spec := f.runSpecs()[1]; spec.Version != "2.5.0" {
		t.Errorf("update MEMOH_DEP_VERSION = %q, want the request over the pin", spec.Version)
	}
	if _, err := f.svc.Reinstall(f.ctx(), testBot, "tool-y", "1.4.0", nil); err != nil {
		t.Fatalf("Reinstall: %v", err)
	}
	specs := f.runSpecs()
	if len(specs) != 3 || specs[2].Action != catalog.ActionReinstall || specs[2].Version != "1.4.0" {
		t.Errorf("reinstall specs = %+v", specs)
	}

	// A script that reports no version falls back to the request; with
	// neither the install fails rather than recording an empty version.
	f.setRun(func(RunSpec) (Result, error) {
		return Result{Entrypoints: map[string]string{"tool-y": "/x"}}, nil
	})
	if result, err := f.svc.Install(f.ctx(), testBot, "tool-y", "9.9.9", nil); err != nil || result.Version != "9.9.9" {
		t.Errorf("Install without reported version = %+v, %v", result, err)
	}
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); err == nil || !strings.Contains(err.Error(), "no version") {
		t.Errorf("Install latest without reported version error = %v", err)
	}
}

func TestInstallFailureRecordsError(t *testing.T) {
	f := newServiceFixture(t)
	f.setRun(func(RunSpec) (Result, error) {
		return Result{ExitCode: 3}, &ExitError{Code: 3, StderrTail: "boom " + strings.Repeat("x", 4000)}
	})

	_, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Install error = %v, want *ExitError", err)
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusInstalling, StatusFailed) {
		t.Errorf("status history = %v", got)
	}
	rec, _ := f.store.get(f.key("tool-y"))
	if rec.LastError != "" || rec.LastErrorCode != string(apperror.CodeWorkspaceDependencyOperationFailed) {
		t.Errorf("failure record = %q/%q, want the operation-failed code and no text", rec.LastErrorCode, rec.LastError)
	}
	if _, err := os.Stat(StatePath(f.home("tool-y"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state.json must not be written on failure (stat err = %v)", err)
	}

	f.setRun(func(RunSpec) (Result, error) { return Result{Version: "1.0.0"}, nil })
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); err == nil || !strings.Contains(err.Error(), "entrypoints") {
		t.Errorf("Install without entrypoints error = %v", err)
	}
	if rec, _ := f.store.get(f.key("tool-y")); rec.Status != StatusFailed {
		t.Errorf("record = %+v, want failed", rec)
	}
}

func TestInstallBusy(t *testing.T) {
	f := newServiceFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.setRun(func(spec RunSpec) (Result, error) {
		if spec.DepID == "tool-y" {
			once.Do(func() { close(started) })
			<-release
		}
		return f.installResult(spec.DepID, "1.0.0"), nil
	})

	done := make(chan error, 1)
	go func() {
		_, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil)
		done <- err
	}()
	<-started
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); !errors.Is(err, ErrBusy) {
		t.Errorf("concurrent Install error = %v, want ErrBusy", err)
	}
	if _, err := f.svc.Remove(f.ctx(), testBot, "tool-y", nil); !errors.Is(err, ErrBusy) {
		t.Errorf("concurrent Remove error = %v, want ErrBusy", err)
	}
	// Another dependency of the same bot is not blocked.
	if _, err := f.svc.Install(f.ctx(), testBot, "agent-x", "", nil); err != nil {
		t.Errorf("Install of another dependency: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first Install: %v", err)
	}
	if len(f.runSpecs()) != 2 {
		t.Errorf("runs = %d, want 2 (the busy calls never ran a script)", len(f.runSpecs()))
	}

	// The prelude's lock (another Server instance) is also reported as busy.
	// That instance owns the record, so the row goes back to what it said
	// before this call marked it: installed, by the first Install above.
	f.setRun(func(RunSpec) (Result, error) { return Result{ExitCode: exitCodeLocked}, ErrLocked })
	if _, err := f.svc.Update(f.ctx(), testBot, "tool-y", "", nil); !errors.Is(err, ErrBusy) {
		t.Errorf("locked Update error = %v, want ErrBusy", err)
	}
	if rec, _ := f.store.get(f.key("tool-y")); rec.Status != StatusInstalled || rec.LastError != "" {
		t.Errorf("record after locked run = %+v, want the pre-operation record restored", rec)
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusInstalling, StatusInstalled, StatusUpdating, StatusInstalled) {
		t.Errorf("status history = %v", got)
	}
}

// TestBusyVerdictRestoresRecord pins what "the lock holder owns the record"
// means for the row this instance already marked: it is put back exactly,
// whatever it said, and removed again when this operation created it. A
// stale in-progress row from a killed run is left for the reaper, not marked
// failed on the strength of a lock we do not understand.
func TestBusyVerdictRestoresRecord(t *testing.T) {
	f := newServiceFixture(t)
	f.setRun(func(RunSpec) (Result, error) { return Result{ExitCode: exitCodeLocked}, ErrLocked })
	f.store.seed(Installation{BotID: testBot, DependencyID: "tool-y", Source: InstallationSourceManaged, Status: StatusFailed, InstalledVersion: "1.0.0", LastError: "boom"})
	f.store.seed(Installation{BotID: testBot, DependencyID: "mac-only", Source: InstallationSourceManaged, Status: StatusInstalling, UpdatedAt: f.now.Add(-time.Hour)})
	before := f.store.writeCount()

	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("Install error = %v, want ErrBusy", err)
	}
	if rec, _ := f.store.get(f.key("tool-y")); rec.Status != StatusFailed || rec.LastError != "boom" || rec.InstalledVersion != "1.0.0" {
		t.Errorf("failed record after busy verdict = %+v, want it restored verbatim", rec)
	}

	if _, err := f.svc.Install(f.ctx(), testBot, "agent-x", "", nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("Install error = %v, want ErrBusy", err)
	}
	if rec, ok := f.store.get(f.key("agent-x")); ok {
		t.Errorf("record created for the busy operation survived: %+v", rec)
	}

	if _, err := f.svc.Remove(f.ctx(), testBot, "mac-only", nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("Remove error = %v, want ErrBusy", err)
	}
	if rec, _ := f.store.get(f.key("mac-only")); rec.Status != StatusInstalling || rec.LastError != "" {
		t.Errorf("stale in-progress record after busy verdict = %+v, want it left as it was", rec)
	}
	// Every mark was undone by exactly one write; no failed status was recorded.
	if got := f.store.writeCount() - before; got != 4 {
		t.Errorf("store writes = %d, want two claims/restores and no conflicting claim", got)
	}
	want := map[string][]Status{
		"tool-y":   {StatusInstalling, StatusFailed},
		"agent-x":  {StatusInstalling},
		"mac-only": {},
	}
	for dep, statuses := range want {
		if got := f.store.statuses(f.key(dep)); !statusesEqual(got, statuses...) {
			t.Errorf("%s status history = %v, want %v", dep, got, statuses)
		}
	}
}

// cancelSensitiveStore fails every write whose context is already done, the
// way a database driver does, so tests can prove that the writes recording an
// outcome are detached from the request that started the operation.
type cancelSensitiveStore struct {
	Store
}

func (s cancelSensitiveStore) Upsert(ctx context.Context, in UpsertInstallation) (Installation, error) {
	if err := ctx.Err(); err != nil {
		return Installation{}, err
	}
	return s.Store.Upsert(ctx, in)
}

func (s cancelSensitiveStore) SetStatus(ctx context.Context, key InstallationKey, status Status, lastError string) (Installation, error) {
	if err := ctx.Err(); err != nil {
		return Installation{}, err
	}
	return s.Store.SetStatus(ctx, key, status, lastError)
}

func (s cancelSensitiveStore) UpdateObserved(ctx context.Context, key InstallationKey, upd ObservedUpdate) (Installation, error) {
	if err := ctx.Err(); err != nil {
		return Installation{}, err
	}
	return s.Store.UpdateObserved(ctx, key, upd)
}

func (s cancelSensitiveStore) Delete(ctx context.Context, key InstallationKey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.Delete(ctx, key)
}

// TestCancelledOperationRecordsFailure covers the user closing the dialog (or
// the connection dropping) while the script runs: the record must end up
// failed with a last_error that says why, not stay in progress for the reaper.
func TestCancelledOperationRecordsFailure(t *testing.T) {
	f := newServiceFixture(t)
	f.svc.store = cancelSensitiveStore{f.store}
	ctx, cancel := context.WithCancel(f.ctx())
	defer cancel()
	f.svc.run = func(ctx context.Context, _ *bridge.Client, spec RunSpec, _ LogSink) (Result, error) {
		cancel()
		<-ctx.Done()
		return Result{}, fmt.Errorf("workspacedeps: script for %s interrupted: %w", spec.DepID, ctx.Err())
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}

	_, err := f.svc.Install(ctx, testBot, "tool-y", "", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Install error = %v, want context.Canceled", err)
	}
	rec, ok := f.store.get(f.key("tool-y"))
	if !ok || rec.Status != StatusFailed {
		t.Fatalf("record after cancelled install = %+v (found %v), want failed", rec, ok)
	}
	// The row outlives the request that started it: what it records is that
	// the operation was cut short, not that some caller went away.
	if rec.LastError != "" || rec.LastErrorCode != string(apperror.CodeWorkspaceDependencyOperationInterrupted) {
		t.Errorf("record = %q/%q, want the interrupted code and no text", rec.LastErrorCode, rec.LastError)
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusInstalling, StatusFailed) {
		t.Errorf("status history = %v", got)
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	if f.discovered() != 2 {
		t.Errorf("discovery cache not invalidated after the failure (discover calls = %d)", f.discovered())
	}
}

// TestCancelledRequestStillCommitsFinishedScript covers the other side of the
// window: the script has already succeeded when the request goes away. The
// workspace state, the shims, and the record are still written, and a remove
// still drops its record.
func TestCancelledRequestStillCommitsFinishedScript(t *testing.T) {
	f := newServiceFixture(t)
	f.svc.store = cancelSensitiveStore{f.store}
	ctx, cancel := context.WithCancel(f.ctx())
	defer cancel()
	f.svc.run = func(_ context.Context, _ *bridge.Client, spec RunSpec, _ LogSink) (Result, error) {
		cancel()
		if spec.Action == catalog.ActionRemove {
			return Result{}, nil
		}
		return f.installResult(spec.DepID, "1.0.0"), nil
	}

	result, err := f.svc.Install(ctx, testBot, "tool-y", "", nil)
	if err != nil {
		t.Fatalf("Install after the request went away: %v", err)
	}
	if result.Version != "1.0.0" || result.Installation.Status != StatusInstalled {
		t.Errorf("result = %+v", result)
	}
	if rec, _ := f.store.get(f.key("tool-y")); rec.Status != StatusInstalled || rec.InstalledVersion != "1.0.0" {
		t.Errorf("record = %+v, want installed", rec)
	}
	if state := f.readState(t, "tool-y"); state.Version != "1.0.0" {
		t.Errorf("state.json = %+v", state)
	}
	if _, err := os.Stat(f.shimPath("tool-y")); err != nil {
		t.Errorf("shim missing after commit: %v", err)
	}

	ctx, cancel = context.WithCancel(f.ctx())
	defer cancel()
	if _, err := f.svc.Remove(ctx, testBot, "tool-y", nil); err != nil {
		t.Fatalf("Remove after the request went away: %v", err)
	}
	if rec, ok := f.store.get(f.key("tool-y")); ok {
		t.Errorf("record survived remove: %+v", rec)
	}
	if _, err := os.Stat(f.shimPath("tool-y")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shim survived remove (err = %v)", err)
	}
}

// TestListReclaimsInterruptedOperations covers the read-time recovery of
// An in-progress record is marked failed at once only when
// nothing can still be running it.
func TestListReclaimsInterruptedOperations(t *testing.T) {
	cases := []struct {
		name          string
		age           func(dep catalog.Dependency) time.Duration
		lockHeld      bool
		lockAbandoned bool
		localLock     bool
		want          Status
	}{
		{name: "stale without lock", age: func(catalog.Dependency) time.Duration { return 2 * time.Minute }, want: StatusFailed},
		{name: "fresh without lock", age: func(catalog.Dependency) time.Duration { return 30 * time.Second }, want: StatusInstalling},
		{name: "stale with lock held", age: func(catalog.Dependency) time.Duration { return 2 * time.Minute }, lockHeld: true, want: StatusInstalling},
		{name: "stale but running in this process", age: func(catalog.Dependency) time.Duration { return 2 * time.Minute }, localLock: true, want: StatusInstalling},
		{name: "beyond its budget with lock held", age: func(dep catalog.Dependency) time.Duration {
			return dep.Timeouts.Duration(catalog.ActionReinstall) + time.Hour
		}, lockHeld: true, want: StatusInstalling},
		{name: "dead owner recovers immediately", age: func(catalog.Dependency) time.Duration { return time.Second }, lockAbandoned: true, want: StatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newServiceFixture(t)
			dep := f.cat.MustGet("tool-y")
			f.store.seed(Installation{BotID: testBot, DependencyID: "tool-y", Source: InstallationSourceManaged, Status: StatusInstalling, OperationID: strings.Repeat("a", 32), UpdatedAt: f.now.Add(-tc.age(dep))})
			if tc.lockHeld || tc.lockAbandoned {
				f.mu.Lock()
				f.observed["tool-y"] = Observed{DepID: "tool-y", LockHeld: tc.lockHeld, LockAbandoned: tc.lockAbandoned, Receipt: &OperationReceipt{ID: strings.Repeat("a", 32), DependencyID: "tool-y"}}
				f.mu.Unlock()
			}
			if tc.localLock {
				key := f.key("tool-y")
				f.svc.locks.tryLock(key)
				defer f.svc.locks.unlock(key)
			}

			result, err := f.svc.List(f.ctx(), testBot)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			entry := f.entry(t, result, "tool-y")
			rec, _ := f.store.get(f.key("tool-y"))
			if entry.Status != tc.want || rec.Status != tc.want {
				t.Fatalf("entry status = %s, record status = %s, want %s", entry.Status, rec.Status, tc.want)
			}
			if tc.want == StatusFailed {
				if rec.LastErrorCode != string(apperror.CodeWorkspaceDependencyOperationInterrupted) || actionsOf(entry) != "install,remove" {
					t.Errorf("reclaimed record = %+v, actions = %s", rec, actionsOf(entry))
				}
				return
			}
			if rec.LastError != "" || len(entry.Actions) != 0 || f.store.writeCount() != 0 {
				t.Errorf("in-progress record was touched: %+v, actions = %v, writes = %d", rec, entry.Actions, f.store.writeCount())
			}
		})
	}
}

// TestListReclaimOnlyTrustsSnapshotsTakenAfterTheOperation guards the cached
// snapshot: one discovered before the operation started cannot vouch for the
// lock's absence, so the record waits for a fresh discovery.
func TestListReclaimOnlyTrustsSnapshotsTakenAfterTheOperation(t *testing.T) {
	f := newServiceFixture(t)
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	f.store.seed(Installation{BotID: testBot, DependencyID: "tool-y", Source: InstallationSourceManaged, Status: StatusInstalling, OperationID: strings.Repeat("b", 32), UpdatedAt: f.now})
	f.now = f.now.Add(2 * time.Minute)

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if entry := f.entry(t, result, "tool-y"); entry.Status != StatusInstalling {
		t.Errorf("entry from the stale snapshot = %+v, want still installing", entry)
	}
	if f.discovered() != 1 {
		t.Fatalf("discover calls = %d, want the cached snapshot reused", f.discovered())
	}

	result, err = f.svc.Refresh(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if entry := f.entry(t, result, "tool-y"); entry.Status != StatusFailed || entry.Installation.LastErrorCode != string(apperror.CodeWorkspaceDependencyOperationInterrupted) {
		t.Errorf("entry after a fresh discovery = %+v, want interrupted → failed", entry)
	}
}

// TestListDegradesWhenDiscoveryFails covers a discovery exec that is killed
// or times out: the list still answers from the records and reports the
// problem instead of failing, nothing is cached, and the paths that need
// facts (preflight, update checks) do not pretend to have them.
func TestListDegradesWhenDiscoveryFails(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.store.seed(Installation{BotID: testBot, DependencyID: "agent-x", Source: InstallationSourceManaged, Status: StatusFailed, LastError: "boom"})
	f.svc.discover = func(context.Context, *bridge.Client, *catalog.Catalog, string, []string, Platform) (map[string]Observed, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.discoverCalls++
		return nil, errors.New("workspacedeps: discovery script exited 137 before finishing: ")
	}

	var logs bytes.Buffer
	f.svc.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := strings.Count(logs.String(), "exited 137"); got != 1 || strings.Count(logs.String(), "workspace dependency discovery failed") != 1 {
		t.Errorf("discovery cause recorded %d times, want one event: %s", got, logs.String())
	}
	if result.Workspace != WorkspaceRunning || !result.DiscoveryFailed || len(result.Entries) != len(f.cat.List()) {
		t.Fatalf("result = %+v", result)
	}
	tool := f.entry(t, result, "tool-y")
	if tool.Status != StatusInstalled || tool.InstalledVersion != "1.0.0" || tool.Observed.Present || len(tool.Actions) != 0 {
		t.Errorf("tool-y entry = %+v, want the record alone", tool)
	}
	agent := f.entry(t, result, "agent-x")
	if agent.Status != StatusFailed || agent.Installation == nil || agent.Installation.LastError != "boom" {
		t.Errorf("agent-x entry = %+v", agent)
	}
	if f.store.writeCount() != 0 {
		t.Errorf("records were written without facts: %d writes", f.store.writeCount())
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	if f.discovered() != 2 {
		t.Errorf("discover calls = %d, want a failed discovery not to be cached", f.discovered())
	}

	if _, err := f.svc.Preflight(f.ctx(), testBot, []string{"tool-y"}); err == nil {
		t.Error("Preflight must not answer without discovery facts")
	}
	checked, err := f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil || !checked.DiscoveryFailed || len(f.runSpecs()) != 0 {
		t.Errorf("CheckUpdates = %+v, %v (runs = %d); want the degraded list and no checks", checked.DiscoveryFailed, err, len(f.runSpecs()))
	}

	// A request that went away is not a discovery failure to report.
	ctx, cancel := context.WithCancel(f.ctx())
	cancel()
	f.svc.discover = func(ctx context.Context, _ *bridge.Client, _ *catalog.Catalog, _ string, _ []string, _ Platform) (map[string]Observed, error) {
		return nil, ctx.Err()
	}
	if _, err := f.svc.List(ctx, testBot); !errors.Is(err, context.Canceled) {
		t.Errorf("List on a cancelled request = %v, want context.Canceled", err)
	}
}

func TestInstallGuards(t *testing.T) {
	f := newServiceFixture(t)
	f.setRun(func(spec RunSpec) (Result, error) { return f.installResult(spec.DepID, "1.0.0"), nil })

	if _, err := f.svc.Install(f.ctx(), testBot, "img-z", "", nil); !errors.Is(err, ErrActionUnsupported) {
		t.Errorf("image install error = %v", err)
	}
	if _, err := f.svc.Install(f.ctx(), testBot, "nope", "", nil); !errors.Is(err, ErrDependencyNotFound) {
		t.Errorf("unknown install error = %v", err)
	}
	if _, err := f.svc.Install(f.ctx(), testBot, "mac-only", "", nil); !errors.Is(err, ErrPlatformUnsupported) {
		t.Errorf("unsupported platform install error = %v", err)
	}
	if _, err := f.svc.Remove(f.ctx(), testBot, "mac-only", nil); err != nil {
		t.Errorf("Remove does not need platform support: %v", err)
	}
	if _, ok := f.store.get(f.key("mac-only")); ok {
		t.Error("remove of an unrecorded dependency left a record behind")
	}

	f.ws.setState(testBot, WorkspaceMissing)
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); !errors.Is(err, ErrWorkspaceMissing) {
		t.Errorf("missing workspace install error = %v", err)
	}
	f.ws.setState(testBot, WorkspaceMissing)
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); !errors.Is(err, ErrWorkspaceMissing) {
		t.Errorf("missing workspace install error = %v", err)
	}
	if len(f.ws.ensureCalls) != 0 {
		t.Errorf("guards must not start anything: %v", f.ws.ensureCalls)
	}

	f.ws.setState(testBot, WorkspaceNotRunning)
	if _, err := f.svc.Install(f.ctx(), testBot, "tool-y", "", nil); err != nil {
		t.Fatalf("install on stopped native workspace: %v", err)
	}
	if len(f.ws.ensureCalls) != 1 || f.ws.ensureCalls[0] != testBot {
		t.Errorf("EnsureRunning calls = %v", f.ws.ensureCalls)
	}

	f.ws.setState(testBot, WorkspaceNotRunning)
	f.ws.ensureErr = errors.New("containerd down")
	_, err := f.svc.Install(f.ctx(), testBot, "agent-x", "", nil)
	if !errors.Is(err, ErrWorkspaceNotRunning) || !strings.Contains(err.Error(), "containerd down") {
		t.Errorf("failed start error = %v", err)
	}
	if _, ok := f.store.get(f.key("agent-x")); ok {
		t.Error("a refused install must not create a record")
	}
}

func TestUpdateFallsBackToInstallScriptAndKeepsPrevious(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.writeState(t, "tool-y", State{DependencyID: "tool-y", Version: "1.0.0", Entrypoints: map[string]string{"tool-y": "/old"}})
	f.setRun(func(spec RunSpec) (Result, error) { return f.installResult(spec.DepID, "1.1.0"), nil })

	result, err := f.svc.Update(f.ctx(), testBot, "tool-y", "", nil)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if result.Action != catalog.ActionUpdate || result.Version != "1.1.0" {
		t.Errorf("result = %+v", result)
	}
	spec := f.runSpecs()[0]
	if spec.Action != catalog.ActionUpdate || spec.Script != svcToolInstallScript || spec.CurrentVersion != "1.0.0" {
		t.Errorf("spec = %+v, want update action with the install script and current version", spec)
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusUpdating, StatusInstalled) {
		t.Errorf("status history = %v", got)
	}
	state := f.readState(t, "tool-y")
	if state.Version != "1.1.0" || state.PreviousVersion != "1.0.0" {
		t.Errorf("state.json = %+v", state)
	}

	// Updating to the same version keeps the older fallback.
	if _, err := f.svc.Update(f.ctx(), testBot, "tool-y", "", nil); err != nil {
		t.Fatalf("Update again: %v", err)
	}
	if state := f.readState(t, "tool-y"); state.Version != "1.1.0" || state.PreviousVersion != "1.0.0" {
		t.Errorf("state.json after same-version update = %+v", state)
	}

	// The agent update script is used when the manifest has one.
	if _, err := f.svc.Update(f.ctx(), testBot, "agent-x", "", nil); err != nil {
		t.Fatalf("Update agent: %v", err)
	}
	if spec := f.runSpecs()[2]; spec.Script != "dep_log update agent\n" || spec.Version != "2.0.0" {
		t.Errorf("agent update spec = %+v", spec)
	}
}

func TestReinstallPreservesWorkingCopyAndRollbackChain(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.writeState(t, "tool-y", State{Version: "1.0.0", PreviousVersion: "0.9.0", Previous: &PreviousInstallation{Version: "0.9.0", ManifestDigest: "previous-digest"}, Entrypoints: map[string]string{"tool-y": "/x", "obsolete": "/y"}})
	f.writeShim(t, "tool-y")
	f.writeShim(t, "obsolete")
	f.setRun(func(spec RunSpec) (Result, error) {
		if spec.Action != catalog.ActionReinstall || spec.Script != svcToolInstallScript {
			t.Errorf("unsafe reinstall script: %+v", spec)
		}
		return f.installResult(spec.DepID, "1.0.0"), nil
	})
	result, err := f.svc.Reinstall(f.ctx(), testBot, "tool-y", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != catalog.ActionReinstall {
		t.Errorf("action = %s", result.Action)
	}
	if state := f.readState(t, "tool-y"); state.PreviousVersion != "0.9.0" || state.Previous.ManifestDigest != "previous-digest" {
		t.Errorf("rollback chain lost: %+v", state)
	}
	if _, err := os.Stat(f.shimPath("obsolete")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("obsolete shim survived: %v", err)
	}
	f.setRun(func(RunSpec) (Result, error) {
		return Result{}, &ExitError{Code: 1, StderrTail: "download unavailable"}
	})
	if _, err := f.svc.Reinstall(f.ctx(), testBot, "tool-y", "", nil); err == nil {
		t.Fatal("expected failed download")
	}
	if state := f.readState(t, "tool-y"); state.Version != "1.0.0" || state.PreviousVersion != "0.9.0" {
		t.Errorf("failed reinstall removed working state: %+v", state)
	}
	if _, err := os.Stat(f.shimPath("tool-y")); err != nil {
		t.Errorf("working shim disappeared: %v", err)
	}
}

func TestRemoveDeletesShimsAndRecord(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.present("tool-y", SourceManaged, "1.0.0", nil)
	f.writeState(t, "tool-y", State{Version: "1.0.0", Entrypoints: map[string]string{"tool-y": "/x"}})
	f.writeShim(t, "tool-y")
	f.writeShim(t, "other")
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}

	result, err := f.svc.Remove(f.ctx(), testBot, "tool-y", nil)
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if result.Action != catalog.ActionRemove || result.Version != "" || result.DependencyID != "tool-y" {
		t.Errorf("result = %+v", result)
	}
	if spec := f.runSpecs()[0]; spec.Action != catalog.ActionRemove || spec.Timeout != time.Duration(catalog.DefaultRemoveTimeout)*time.Second {
		t.Errorf("spec = %+v", spec)
	}
	preview, err := f.svc.ScriptPreviewDetails(f.ctx(), testBot, "tool-y", catalog.ActionRemove)
	if err != nil {
		t.Fatal(err)
	}
	if spec := f.runSpecs()[0]; preview.Script != WrapScript(spec.Script) || previewEnv(t, preview, "MEMOH_DEP_WORKSPACE_TARGET").Value != "native" {
		t.Fatal("remove preview differs from execution")
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusRemoving) {
		t.Errorf("status history = %v", got)
	}
	if _, ok := f.store.get(f.key("tool-y")); ok {
		t.Error("record survived remove")
	}
	if _, err := os.Stat(f.shimPath("tool-y")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shim survived remove (err = %v)", err)
	}
	if _, err := os.Stat(f.shimPath("other")); err != nil {
		t.Errorf("unrelated shim was deleted: %v", err)
	}
	if f.discovered() != 1 {
		t.Fatalf("discover calls = %d", f.discovered())
	}
	if _, err := f.svc.List(f.ctx(), testBot); err != nil {
		t.Fatalf("List: %v", err)
	}
	if f.discovered() != 2 {
		t.Errorf("cache was not invalidated after remove")
	}
}

func TestRollback(t *testing.T) {
	f := newServiceFixture(t)
	entrypoints := map[string]string{"tool-y": filepath.Join(f.home("tool-y"), "current", "bin", "tool-y")}
	f.seed("tool-y", StatusInstalled, "1.1.0")

	_, err := f.svc.Rollback(f.ctx(), testBot, "tool-y")
	if !errors.Is(err, ErrRollbackUnavailable) {
		t.Errorf("Rollback without state error = %v", err)
	}
	f.writeState(t, "tool-y", State{Version: "1.1.0", Entrypoints: entrypoints})
	if _, err := f.svc.Rollback(f.ctx(), testBot, "tool-y"); !errors.Is(err, ErrRollbackUnavailable) {
		t.Errorf("Rollback without previous version error = %v", err)
	}
	f.writeState(t, "tool-y", State{Version: "1.1.0", PreviousVersion: "1.0.0", ManifestDigest: "sha256:old", Entrypoints: entrypoints})
	if _, err := f.svc.Rollback(f.ctx(), testBot, "tool-y"); !errors.Is(err, ErrRollbackUnavailable) {
		t.Errorf("Rollback with missing versions dir error = %v", err)
	}
	if len(f.runSpecs()) != 0 {
		t.Fatalf("unavailable rollbacks ran scripts: %+v", f.runSpecs())
	}
	if got := f.store.statuses(f.key("tool-y")); len(got) != 0 {
		t.Errorf("unavailable rollbacks changed status: %v", got)
	}

	if err := os.MkdirAll(filepath.Join(VersionsDir(f.home("tool-y")), "1.0.0"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	result, err := f.svc.Rollback(f.ctx(), testBot, "tool-y")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if result.Action != ActionRollback || result.Version != "1.0.0" || result.Installation.InstalledVersion != "1.0.0" || result.Entrypoints["tool-y"] != entrypoints["tool-y"] {
		t.Errorf("result = %+v", result)
	}
	specs := f.runSpecs()
	if len(specs) != 1 {
		t.Fatalf("runs = %d, want 1", len(specs))
	}
	if spec := specs[0]; spec.Action != ActionRollback || spec.Script != rollbackScript || spec.Version != "1.0.0" || spec.CurrentVersion != "1.1.0" || spec.Timeout != rollbackTimeout {
		t.Errorf("spec = %+v", spec)
	}
	if got := f.store.statuses(f.key("tool-y")); !statusesEqual(got, StatusUpdating, StatusInstalled) {
		t.Errorf("status history = %v", got)
	}
	state := f.readState(t, "tool-y")
	if state.Version != "1.0.0" || state.PreviousVersion != "1.1.0" || state.ManifestDigest != "sha256:old" || state.Entrypoints["tool-y"] != entrypoints["tool-y"] || !state.InstalledAt.Equal(f.now) {
		t.Errorf("state.json = %+v", state)
	}
}

func TestReapStaleUsesWorkspaceLiveness(t *testing.T) {
	f := newServiceFixture(t)
	for _, bot := range []string{"live", "dead", "stopped", "offline", "local"} {
		f.store.seed(Installation{BotID: bot, DependencyID: "agent-x", Status: StatusInstalling, OperationID: strings.Repeat("c", 32), UpdatedAt: f.now.Add(-48 * time.Hour)})
	}
	f.ws.setState("stopped", WorkspaceNotRunning)
	f.ws.setState("offline", WorkspaceMissing)
	local := InstallationKey{BotID: "local", DependencyID: "agent-x"}
	f.svc.locks.tryLock(local)
	defer f.svc.locks.unlock(local)
	// Every reachable workspace reports a live owner. Even a 48-hour-old row
	// must remain in progress while its owner is alive.
	f.mu.Lock()
	f.observed["agent-x"] = Observed{DepID: "agent-x", LockHeld: true}
	f.mu.Unlock()
	recovered, err := f.svc.ReapStale(f.ctx())
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 0 {
		t.Errorf("recovered = %d, want no unreachable or live workspace reclaimed", recovered)
	}
	for _, bot := range []string{"live", "dead", "stopped", "offline", "local"} {
		recs, _ := f.store.ListForBot(f.ctx(), bot)
		if recs[0].Status != StatusInstalling {
			t.Errorf("%s: incorrectly expired live/unknown owner", bot)
		}
	}
	f.mu.Lock()
	f.observed["agent-x"] = Observed{DepID: "agent-x", LockAbandoned: true}
	f.mu.Unlock()
	recovered, err = f.svc.ReapStale(f.ctx())
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 2 {
		t.Errorf("recovered = %d, want the two dead owners", recovered)
	}
}

func TestActionSupportedFollowsScripts(t *testing.T) {
	f := newServiceFixture(t)
	want := map[string]string{
		"agent-x":  "install,update,reinstall,remove,rollback",
		"tool-y":   "install,update,reinstall,remove,rollback,check_update",
		"img-z":    "",
		"mac-only": "install,update,reinstall,remove,rollback",
	}
	result, err := f.svc.Catalog(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range result.Items {
		parts := make([]string, 0, len(UserActions))
		for _, action := range SupportedActions(dep) {
			parts = append(parts, string(action))
		}
		if got := strings.Join(parts, ","); got != want[dep.ID] {
			t.Errorf("%s supported actions = %q, want %q", dep.ID, got, want[dep.ID])
		}
	}
	if len(result.Items) != len(f.cat.List()) {
		t.Errorf("Catalog() = %d entries, want the whole catalog", len(result.Items))
	}
	if ActionSupported(catalog.Dependency{}, catalog.ActionVersion) || !ActionSupported(catalog.Dependency{Scripts: catalog.Scripts{Version: "v.sh"}}, catalog.ActionVersion) {
		t.Error("version action must follow scripts.version")
	}
	if ActionSupported(catalog.Dependency{}, catalog.Action("bogus")) {
		t.Error("unknown actions are never supported")
	}
}

func TestScriptPreview(t *testing.T) {
	f := newServiceFixture(t)
	preview, err := f.svc.ScriptPreview(t.Context(), "tool-y", catalog.ActionInstall)
	if err != nil {
		t.Fatalf("ScriptPreview: %v", err)
	}
	if preview != WrapScript(svcToolInstallScript) || !strings.HasPrefix(preview, prelude) {
		t.Errorf("install preview = %q", preview)
	}
	if preview, err := f.svc.ScriptPreview(t.Context(), "tool-y", catalog.ActionUpdate); err != nil || preview != WrapScript(svcToolInstallScript) {
		t.Errorf("update preview without script = %q, %v; want the install script", preview, err)
	}
	preview, err = f.svc.ScriptPreview(t.Context(), "tool-y", catalog.ActionReinstall)
	if err != nil {
		t.Fatalf("reinstall preview: %v", err)
	}
	if preview != WrapScript(svcToolInstallScript) {
		t.Errorf("reinstall preview = %q", preview)
	}
	if preview, err := f.svc.ScriptPreview(t.Context(), "agent-x", ActionRollback); err != nil || !strings.Contains(preview, `dep_switch "$MEMOH_DEP_HOME/versions/$MEMOH_DEP_VERSION"`) {
		t.Errorf("rollback preview = %q, %v", preview, err)
	}
	if _, err := f.svc.ScriptPreview(t.Context(), "agent-x", catalog.ActionCheckUpdate); !errors.Is(err, ErrActionUnsupported) {
		t.Errorf("agent check_update preview error = %v", err)
	}
	if _, err := f.svc.ScriptPreview(t.Context(), "img-z", catalog.ActionInstall); !errors.Is(err, ErrActionUnsupported) {
		t.Errorf("image preview error = %v", err)
	}
	if _, err := f.svc.ScriptPreview(t.Context(), "nope", catalog.ActionInstall); !errors.Is(err, ErrDependencyNotFound) {
		t.Errorf("unknown preview error = %v", err)
	}
}

func TestCheckUpdates(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.present("tool-y", SourceManaged, "1.0.0", &State{Version: "1.0.0"})
	f.present("agent-x", SourceManaged, "1.9.0", nil)
	f.setRun(func(spec RunSpec) (Result, error) {
		if spec.Action != catalog.ActionCheckUpdate {
			t.Errorf("unexpected run %+v", spec)
		}
		return Result{Raw: json.RawMessage(`{"installed":"1.0.0","latest":"1.2.0","update_available":true}`)}, nil
	})

	result, err := f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	specs := f.runSpecs()
	if len(specs) != 1 || specs[0].DepID != "tool-y" || specs[0].CurrentVersion != "1.0.0" || specs[0].Timeout != time.Duration(catalog.DefaultCheckUpdateTimeout)*time.Second {
		t.Errorf("runs = %+v, want one check_update of tool-y", specs)
	}
	tool := f.entry(t, result, "tool-y")
	if !tool.UpdateAvailable || tool.LatestVersion != "1.2.0" || tool.Installation.LastCheckedAt == nil || !tool.Installation.LastCheckedAt.Equal(f.now) {
		t.Errorf("tool-y entry = %+v", tool)
	}
	// A pinned dependency without a check_update script is never checked.
	if agent := f.entry(t, result, "agent-x"); agent.LatestVersion != "" || agent.UpdateAvailable {
		t.Errorf("agent-x entry = %+v", agent)
	}
	if f.discovered() != 1 {
		t.Errorf("discover calls = %d, want a single forced discovery", f.discovered())
	}

	f.now = f.now.Add(time.Hour)
	f.setRun(func(RunSpec) (Result, error) { return Result{}, errors.New("registry unreachable") })
	result, err = f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	tool = f.entry(t, result, "tool-y")
	if tool.Status != StatusInstalled || tool.LatestVersion != "1.2.0" || tool.Installation.LastErrorCode != string(apperror.CodeWorkspaceDependencyOperationFailed) || !tool.Installation.LastCheckedAt.Equal(f.now) {
		t.Errorf("tool-y entry after failed check = %+v / %+v", tool, tool.Installation)
	}

	// A busy verdict (another operation holds the dependency) is not a check
	// result: the record keeps its last check untouched.
	before, _ := f.store.get(f.key("tool-y"))
	f.now = f.now.Add(time.Hour)
	f.setRun(func(RunSpec) (Result, error) { return Result{ExitCode: exitCodeLocked}, ErrLocked })
	if _, err := f.svc.CheckUpdates(f.ctx(), testBot); err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	after, _ := f.store.get(f.key("tool-y"))
	if after.LastError != before.LastError || after.LatestVersion != before.LatestVersion || !after.LastCheckedAt.Equal(*before.LastCheckedAt) {
		t.Errorf("record after busy check = %+v, want %+v untouched", after, before)
	}

	f.ws.setState(testBot, WorkspaceNotRunning)
	result, err = f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil || result.Workspace != WorkspaceNotRunning || len(f.runSpecs()) != 3 {
		t.Errorf("CheckUpdates on stopped workspace = %+v, %v (runs = %d)", result.Workspace, err, len(f.runSpecs()))
	}
}

// checkableCatalog is a catalog of n tools that each have a check_update
// script, for exercising checks that run side by side.
func checkableCatalog(t *testing.T, n int) (*catalog.Catalog, []string) {
	t.Helper()
	fsys := fstest.MapFS{}
	ids := make([]string, 0, n)
	for i := range n {
		id := fmt.Sprintf("tool-%d", i)
		ids = append(ids, id)
		fsys[id+"/dependency.yaml"] = &fstest.MapFile{Data: []byte(strings.ReplaceAll(strings.ReplaceAll(svcToolYAML, "tool-y", id), "Tool Y", "Tool "+strconv.Itoa(i)))}
		fsys[id+"/install.sh"] = &fstest.MapFile{Data: []byte(svcToolInstallScript)}
		fsys[id+"/remove.sh"] = &fstest.MapFile{Data: []byte(svcToolRemoveScript)}
		fsys[id+"/check-update.sh"] = &fstest.MapFile{Data: []byte(svcToolCheckScript)}
	}
	cat, err := catalog.LoadFS(fsys)
	if err != nil {
		t.Fatalf("LoadFS: %v", err)
	}
	return cat, ids
}

func TestCheckUpdatesRunsChecksConcurrently(t *testing.T) {
	f := newServiceFixture(t)
	cat, ids := checkableCatalog(t, 3*updateCheckConcurrency)
	f.svc.catalog = cat
	for _, id := range ids {
		f.seed(id, StatusInstalled, "1.0.0")
		f.present(id, SourceManaged, "1.0.0", &State{Version: "1.0.0"})
	}
	var running, peak atomic.Int32
	release := make(chan struct{})
	go func() {
		// Hold every check until the pool is full, then let them all finish.
		deadline := time.Now().Add(5 * time.Second)
		for running.Load() < updateCheckConcurrency && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		close(release)
	}()
	f.setRun(func(RunSpec) (Result, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		return Result{Raw: json.RawMessage(checkPayload)}, nil
	})

	result, err := f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if got := peak.Load(); got != updateCheckConcurrency {
		t.Errorf("peak concurrent checks = %d, want %d", got, updateCheckConcurrency)
	}
	if result.ChecksIncomplete {
		t.Error("ChecksIncomplete set although every check finished")
	}
	for _, id := range ids {
		if entry := f.entry(t, result, id); entry.LatestVersion != "1.2.0" {
			t.Errorf("%s entry = %+v, want the recorded check", id, entry)
		}
	}
}

func TestCheckUpdatesBudgetLeavesUnfinishedRecordsUntouched(t *testing.T) {
	f := newServiceFixture(t)
	cat, ids := checkableCatalog(t, 2)
	f.svc.catalog = cat
	f.svc.updateCheckBudget = 50 * time.Millisecond
	fast, slow := ids[0], ids[1]
	for _, id := range ids {
		f.seed(id, StatusInstalled, "1.0.0")
		f.present(id, SourceManaged, "1.0.0", &State{Version: "1.0.0"})
	}
	run := f.svc.run
	f.svc.run = func(ctx context.Context, client *bridge.Client, spec RunSpec, sink LogSink) (Result, error) {
		if spec.DepID == slow {
			<-ctx.Done()
			return Result{}, ctx.Err()
		}
		return run(ctx, client, spec, sink)
	}
	f.setRun(func(RunSpec) (Result, error) { return Result{Raw: json.RawMessage(checkPayload)}, nil })

	result, err := f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if !result.ChecksIncomplete {
		t.Error("ChecksIncomplete not set after the budget ran out")
	}
	if entry := f.entry(t, result, fast); entry.LatestVersion != "1.2.0" {
		t.Errorf("%s entry = %+v, want its finished check recorded", fast, entry)
	}
	rec, _ := f.store.get(f.key(slow))
	if rec.LastCheckedAt != nil || rec.LastError != "" || rec.LatestVersion != "" {
		t.Errorf("%s record = %+v, want it untouched by a check the budget cut short", slow, rec)
	}
}

func TestCheckUpdatesOutlivesTheRequest(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.present("tool-y", SourceManaged, "1.0.0", &State{Version: "1.0.0"})
	ctx, cancel := context.WithCancel(f.ctx())
	f.setRun(func(RunSpec) (Result, error) {
		// The proxy gives up while the check runs.
		cancel()
		return Result{Raw: json.RawMessage(checkPayload)}, nil
	})

	result, err := f.svc.CheckUpdates(ctx, testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if tool := f.entry(t, result, "tool-y"); tool.LatestVersion != "1.2.0" || result.ChecksIncomplete {
		t.Errorf("tool-y entry = %+v (incomplete %v), want the check recorded", tool, result.ChecksIncomplete)
	}
}

// refreshRecordingCatalog serves a fixed catalog and remembers whether any
// caller asked for a registry refresh.
type refreshRecordingCatalog struct {
	snapshotCatalog
	refreshed atomic.Bool
}

func (p *refreshRecordingCatalog) Snapshot(ctx context.Context, refresh bool) (CatalogResult, error) {
	if refresh {
		p.refreshed.Store(true)
	}
	return p.snapshotCatalog.Snapshot(ctx, refresh)
}

// The background refresher keeps the catalog current; a manual check must not
// wait on, or report the availability of, the registry.
func TestCheckUpdatesReadsTheCachedCatalog(t *testing.T) {
	f := newServiceFixture(t)
	provider := &refreshRecordingCatalog{snapshotCatalog: snapshotCatalog{cat: f.cat}}
	f.svc.provider, f.svc.catalog = provider, catalog.Empty()
	f.seed("tool-y", StatusInstalled, "1.0.0")
	f.present("tool-y", SourceManaged, "1.0.0", &State{Version: "1.0.0"})
	f.setRun(func(RunSpec) (Result, error) { return Result{Raw: json.RawMessage(checkPayload)}, nil })

	result, err := f.svc.CheckUpdates(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if provider.refreshed.Load() {
		t.Error("CheckUpdates forced a catalog refresh")
	}
	if tool := f.entry(t, result, "tool-y"); tool.LatestVersion != "1.2.0" {
		t.Errorf("tool-y entry = %+v", tool)
	}
}

// End-to-end: real prelude, real scripts, real discovery over the in-process
// bridge. Only the platform probe is pinned so the runner's temporary files
// land in the test's directory.
const e2eFooYAML = `id: foo
name: Foo
category: tool
source: managed
provides: [foo]
platforms:
  - { os: linux, arch: [amd64, arm64], libc: glibc }
  - { os: darwin, arch: [arm64, amd64] }
timeouts:
  install: 60
  remove: 30
scripts:
  install: install.sh
  remove: remove.sh
`

// e2eFooInstall builds a fake CLI that prints its version, switches
// `current`, and reports the entrypoint. MEMOH_DEP_VERSION carries the approved requested version.
const e2eFooInstall = `version="${MEMOH_DEP_VERSION:-1.0.0}"
target="$MEMOH_DEP_HOME/versions/$version"
mkdir -p "$target/bin"
printf '#!/bin/sh\necho "foo %s"\n' "$version" > "$target/bin/foo"
chmod 0755 "$target/bin/foo"
dep_log "installed foo $version"
dep_switch "$target"
dep_result "{\"version\":\"$version\",\"entrypoints\":{\"foo\":\"$MEMOH_DEP_HOME/current/bin/foo\"}}"
`

const e2eFooRemove = `case "$MEMOH_DEP_HOME" in "" | / | */ ) exit 1 ;; esac
rm -rf "$MEMOH_DEP_HOME"
dep_result '{}'
`

func TestInstallUpdateRollbackRemoveEndToEnd(t *testing.T) {
	f := newServiceFixture(t)
	fsys := fstest.MapFS{
		"foo/dependency.yaml": &fstest.MapFile{Data: []byte(e2eFooYAML)},
		"foo/install.sh":      &fstest.MapFile{Data: []byte(e2eFooInstall)},
		"foo/remove.sh":       &fstest.MapFile{Data: []byte(e2eFooRemove)},
	}
	cat, err := catalog.LoadFS(fsys)
	if err != nil {
		t.Fatalf("LoadFS: %v", err)
	}
	f.cat = cat
	f.svc.catalog = cat
	f.svc.run = Run
	f.svc.discover = Discover
	platform, err := ProbePlatform(f.ctx(), f.client)
	if err != nil {
		t.Fatalf("ProbePlatform: %v", err)
	}
	platform.TmpDir = t.TempDir()
	f.platform = platform
	sink := newRecordingSink()

	result, err := f.svc.Install(f.ctx(), testBot, "foo", "1.0.0", sink)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if result.Version != "1.0.0" || !sink.has(StreamStderr, "installed foo 1.0.0") {
		t.Errorf("result = %+v, stderr = %q", result, sink.get(StreamStderr))
	}
	shim := f.shimPath("foo")
	assertShimPrints := func(want string) {
		t.Helper()
		out, err := exec.CommandContext(f.ctx(), shim).Output() //nolint:gosec // G204: executes the shim this test just wrote.
		if err != nil {
			t.Fatalf("run shim: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Errorf("shim printed %q, want %q", got, want)
		}
	}
	assertShimPrints("foo 1.0.0")
	if state := f.readState(t, "foo"); state.Version != "1.0.0" || state.Entrypoints["foo"] != filepath.Join(f.home("foo"), "current", "bin", "foo") {
		t.Errorf("state.json = %+v", state)
	}

	list, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	foo := f.entry(t, list, "foo")
	if foo.Status != StatusInstalled || foo.Observed.Source != SourceManaged || foo.InstalledVersion != "1.0.0" || foo.Observed.Err != "" {
		t.Errorf("discovered entry = %+v / %+v", foo, foo.Observed)
	}

	if _, err := f.svc.Update(f.ctx(), testBot, "foo", "1.1.0", nil); err != nil {
		t.Fatalf("Update: %v", err)
	}
	assertShimPrints("foo 1.1.0")
	if state := f.readState(t, "foo"); state.Version != "1.1.0" || state.PreviousVersion != "1.0.0" {
		t.Errorf("state.json after update = %+v", state)
	}
	list, err = f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if foo := f.entry(t, list, "foo"); foo.InstalledVersion != "1.1.0" || !strings.Contains(actionsOf(foo), "rollback") {
		t.Errorf("entry after update = %+v", foo)
	}

	rolled, err := f.svc.Rollback(f.ctx(), testBot, "foo")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rolled.Version != "1.0.0" {
		t.Errorf("rollback result = %+v", rolled)
	}
	assertShimPrints("foo 1.0.0")
	if state := f.readState(t, "foo"); state.Version != "1.0.0" || state.PreviousVersion != "1.1.0" {
		t.Errorf("state.json after rollback = %+v", state)
	}
	if rec, _ := f.store.get(f.key("foo")); rec.InstalledVersion != "1.0.0" || rec.Status != StatusInstalled {
		t.Errorf("record after rollback = %+v", rec)
	}

	if _, err := f.svc.Remove(f.ctx(), testBot, "foo", nil); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(f.home("foo")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dependency home survived remove (err = %v)", err)
	}
	if _, err := os.Stat(shim); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shim survived remove (err = %v)", err)
	}
	if _, ok := f.store.get(f.key("foo")); ok {
		t.Error("record survived remove")
	}
	list, err = f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if foo := f.entry(t, list, "foo"); foo.Status != "" || foo.Observed.Present || actionsOf(foo) != "install" {
		t.Errorf("entry after remove = %+v", foo)
	}
	leftovers, err := os.ReadDir(platform.TmpDir)
	if err != nil {
		t.Fatalf("read tmp dir: %v", err)
	}
	if len(leftovers) != 0 {
		t.Errorf("runner left files behind: %v", leftovers)
	}
}

// TestListFollowsLauncherCandidate pins the panel to the copy the launcher
// resolver runs: the managed copy wins over a toolkit copy
// whatever their versions, and Preflight reports the same copy.
func TestListFollowsLauncherCandidate(t *testing.T) {
	f := newServiceFixture(t)
	f.seed("agent-x", StatusInstalled, "1.9.0")
	f.seedCandidates(managed("1.9.0"), toolkit("2.0.0"))

	result, err := f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	agent := f.entry(t, result, "agent-x")
	if agent.InstalledVersion != "1.9.0" || agent.ImageVersion != "2.0.0" || !agent.Overlay || agent.Status != StatusInstalled {
		t.Errorf("agent-x entry = %+v, want the managed overlay in effect", agent)
	}
	if rec, ok := f.store.get(f.key("agent-x")); !ok || rec.InstalledVersion != "1.9.0" || rec.Source != InstallationSourceManaged {
		t.Errorf("agent-x record = %+v", rec)
	}
	pre, err := f.svc.Preflight(f.ctx(), testBot, []string{"agent-x"})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if item := pre.Items[0]; !item.Satisfied || item.InstalledVersion != "1.9.0" {
		t.Errorf("preflight item = %+v", item)
	}

	// Without a managed copy the toolkit copy runs and the record follows it.
	f.seedCandidates(toolkit("1.8.0"), onPath("3.0.0"))
	result, err = f.svc.List(f.ctx(), testBot)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if agent := f.entry(t, result, "agent-x"); agent.Overlay || agent.InstalledVersion != "1.8.0" || agent.ImageVersion != "1.8.0" || agent.Installation.Source != InstallationSourceImage {
		t.Errorf("agent-x entry = %+v, want the image copy in effect", agent)
	}
	pre, err = f.svc.Preflight(f.ctx(), testBot, []string{"agent-x"})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if item := pre.Items[0]; !item.Satisfied || item.InstalledVersion != "1.8.0" {
		t.Errorf("preflight item = %+v", item)
	}
}

func TestUpdateVerdictIsAuthoritativeAndVersionBound(t *testing.T) {
	f := newServiceFixture(t)
	key := seedInstalled(f, testBot, "tool-y", "2.9.0")
	f.present("tool-y", SourceManaged, "2.9.0", &State{Version: "2.9.0"})
	for _, tc := range []struct {
		latest    string
		available bool
	}{
		{"2.9.0-0", false},
		{"2.8.0", false},
		{"2.10.0", true},
		{"2.10.0", false},
	} {
		check := updateCheck{Latest: tc.latest, UpdateAvailable: &tc.available}
		if err := f.svc.recordCheck(f.ctx(), key, "2.9.0", check, nil); err != nil {
			t.Fatal(err)
		}
		rec, _ := f.store.get(key)
		if rec.UpdateAvailable != tc.available || rec.UpdateCheckedVersion != "2.9.0" {
			t.Fatalf("verdict not stored: %+v", rec)
		}
		obs := Observed{Present: true, Candidates: []Candidate{{Source: SourceManaged, Path: "/managed/tool-y", Version: "2.9.0"}}}
		if entry := buildEntry(Entry{}, catalog.Dependency{}, &rec, obs); entry.UpdateAvailable != tc.available {
			t.Fatalf("verdict recomputed: %+v", entry)
		}
		obs.Candidates[0].Version = "2.11.0"
		if entry := buildEntry(Entry{}, catalog.Dependency{}, &rec, obs); entry.UpdateAvailable {
			t.Fatalf("stale verdict reused: %+v", entry)
		}
	}
}

func TestOfflineEntryKeepsVersionBoundVerdict(t *testing.T) {
	rec := Installation{Status: StatusInstalled, InstalledVersion: "2.9.0-0", LatestVersion: "2.10.0-0", UpdateAvailable: true, UpdateCheckedVersion: "2.9.0-0"}
	if entry := offlineEntry(catalog.Dependency{}, &rec, Platform{}); !entry.UpdateAvailable {
		t.Fatalf("stopped workspace lost the update verdict: %+v", entry)
	}
	rec.UpdateCheckedVersion = "2.8.0"
	if entry := offlineEntry(catalog.Dependency{}, &rec, Platform{}); entry.UpdateAvailable {
		t.Fatalf("verdict for another version shown offline: %+v", entry)
	}
	if entry := offlineEntry(catalog.Dependency{}, nil, Platform{}); entry.UpdateAvailable {
		t.Fatalf("absent record reported an update: %+v", entry)
	}
}
