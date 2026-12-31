package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	stdruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	ownerDirName         = "owner"
	ownerStateFileName   = "state.json"
	registrationFileName = "registration.json"
	replacementFileName  = "setup-replacement.json"
	enrollmentFileName   = "setup-enrollment.json"
	daemonConfigDirName  = "memohd"
	serviceDirName       = "service"
	leaseRefreshMargin   = 5 * time.Second
)

var (
	_ clikit.AccessTokenProvider = (*ownerLeaseProvider)(nil)

	extraReadOnlyProcedures = map[string]bool{
		"/memoh.agentsession.v1.AgentObservationService/CountConversationHistory": true,
		"/memoh.agentsession.v1.AgentObservationService/QuerySessionSQL":          true,
		"/memoh.agentsession.v1.AgentObservationService/AwaitEvent":               true,
		"/memoh.workspace.v1.ProcessControlService/ReadOutput":                    true,
	}
)

type ownerLeaseProvider struct {
	provider         OwnerProvider
	audience         ownercontract.Audience
	expectedRevision uint64
	requestedTeamID  string

	mu       sync.Mutex
	lease    ownercontract.AccessResponse
	hasLease bool
}

// HasExplicitOwnerProvider reports whether an OwnerProvider was explicitly injected.
func (rt *Runtime) HasExplicitOwnerProvider() bool {
	return rt.ownerProvider != nil
}

// OwnerClient returns the local owner IPC client for inv and whether local
// native owner state, a local workspace registration, or a pending enrollment/
// replacement attempt exists under the daemon service directory.
func (rt *Runtime) OwnerClient(inv *clikit.Invocation) (OwnerProvider, bool) {
	serviceDirs := rt.resolveServiceDirs(inv)
	hasState := hasOwnerSelectionRecord(serviceDirs)
	if rt.ownerProvider != nil {
		return rt.ownerProvider, hasState
	}
	if hasState || hasAnyOwnerEndpointRecord(serviceDirs) {
		return nil, true
	}
	return nil, false
}

// Resolve resolves and caches the immutable per-invocation authentication context
// following the strict four-level precedence order:
//  1. Managed markers (MEMOHD_TOOL_SOCKET, MEMOHD_EXECUTION_ID, MEMOH_NO_PROFILE=1)
//  2. Explicit compatibility overrides (--token / MEMOH_TOKEN, --profile / MEMOH_PROFILE)
//  3. Local owner daemon native authorization (online status or persisted owner state record)
//  4. Unmigrated legacy profile store
func (rt *Runtime) Resolve(ctx context.Context, inv *clikit.Invocation) (*ResolvedContext, error) {
	if inv != nil {
		if cached, ok := inv.Value(resolvedContextKey{}); ok {
			if rc, typed := cached.(*ResolvedContext); typed && rc != nil {
				return rc, nil
			}
		}
	}
	rc, err := rt.resolveFresh(ctx, inv)
	if err != nil {
		return nil, err
	}
	if inv != nil {
		inv.SetValue(resolvedContextKey{}, rc)
	}
	return rc, nil
}

// VerifyRevision confirms that the local owner daemon is still active on the exact
// same revision, session, and user that were resolved at invocation start.
// Non-owner auth sources return nil.
func (rt *Runtime) VerifyRevision(ctx context.Context, inv *clikit.Invocation) error {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return err
	}
	if rc.Source != AuthSourceOwnerDaemon {
		return nil
	}
	if rc.OwnerUnavailable || rc.AccessProvider == nil {
		return MapOwnerError(rc.OwnerErr)
	}
	st, statusErr := rc.AccessProvider.Status(ctx, ownercontract.StatusRequest{})
	if statusErr != nil {
		return MapOwnerError(statusErr)
	}
	return checkRevisionSnapshot(rc, st)
}

// WatchRevision derives a child context that cancels immediately when the local
// owner daemon signs out, expires, revokes, switches identity, or advances past
// the invocation's resolved auth revision. Callers must invoke the returned stop
// function to release background resources.
func (rt *Runtime) WatchRevision(ctx context.Context, inv *clikit.Invocation) (context.Context, func()) {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil || rc.Source != AuthSourceOwnerDaemon || rc.AccessProvider == nil || rc.OwnerUnavailable {
		return ctx, func() {}
	}
	watchCtx, cancelCause := context.WithCancelCause(ctx)
	pollCtx, stopPoll := context.WithCancel(watchCtx)
	done := make(chan struct{})
	timeout := rt.effectiveWatchTimeout()

	go rt.runRevisionWatchLoop(pollCtx, rc, timeout, cancelCause, done)

	return watchCtx, func() {
		stopPoll()
		<-done
		cancelCause(nil)
	}
}

// WatchContextError returns the cancellation cause from WatchRevision when watchCtx
// was canceled due to an auth revision change or daemon teardown, otherwise err.
func WatchContextError(watchCtx context.Context, err error) error {
	if watchCtx == nil {
		return err
	}
	if cause := context.Cause(watchCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// CheckOwnerServerMatch verifies that an explicit --server/MEMOH_SERVER matches
// the owner daemon's canonical API base URL.
func CheckOwnerServerMatch(explicitServer, ownerServer string) error {
	if strings.TrimSpace(explicitServer) == "" {
		return nil
	}
	normExplicit, ok := normalizeCanonicalServerURL(explicitServer)
	if !ok {
		return clikit.ConfigWithHint(
			"invalid server URL",
			"provide a full http:// or https:// URL without embedded credentials, query, or fragment",
		)
	}
	normOwner, ownerOK := normalizeCanonicalServerURL(ownerServer)
	if !ownerOK || normExplicit != normOwner {
		return clikit.ConfigWithHint(
			"explicit --server does not match the active owner daemon server",
			"omit --server to use the signed-in owner session, pass --token/--profile for another server, or sign out and sign in to the target server",
		)
	}
	return nil
}

// NormalizeCanonicalServerURL normalizes an http(s) server base URL (origin plus
// trimmed path) and reports whether raw was valid.
func NormalizeCanonicalServerURL(raw string) (string, bool) {
	return normalizeCanonicalServerURL(raw)
}

// OwnerModeError maps a non-active owner daemon mode into a clear CLI error.
func OwnerModeError(mode ownercontract.Mode, revision uint64) error {
	switch mode {
	case ownercontract.ModeSignedOut, ownercontract.ModeAuthorizing:
		return &clikit.ExitError{
			Code: clikit.ExitConfig,
			Err:  fmt.Errorf("not signed in (owner daemon session is signed out): %w", ownercontract.ErrSignedOut),
			Hint: fmt.Sprintf("run '%s config login' to sign in", AppName),
		}
	case ownercontract.ModeExpired:
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("owner session has expired: %w", ownercontract.ErrExpired),
			Hint: fmt.Sprintf("run '%s config login' to sign in again", AppName),
		}
	case ownercontract.ModeRevoked, ownercontract.ModeRevoking:
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("owner session has been revoked: %w", ownercontract.ErrRevoked),
			Hint: fmt.Sprintf("run '%s config login' to sign in again", AppName),
		}
	default:
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err:  fmt.Errorf("owner daemon is in unexpected mode %q (revision %d): %w", mode, revision, ownercontract.ErrInternal),
			Hint: fmt.Sprintf("check '%s config status' or restart the local daemon", AppName),
		}
	}
}

// MapOwnerError maps an owner contract error into a structured, secret-free CLI error.
func MapOwnerError(err error) error {
	if err == nil {
		return nil
	}
	if mapped := mapOwnerAuthSentinel(err); mapped != nil {
		return mapped
	}
	return mapOwnerControlSentinel(err)
}

func (rt *Runtime) resolveFresh(ctx context.Context, inv *clikit.Invocation) (*ResolvedContext, error) {
	// Priority 1: managed environment markers strictly isolate from owner IPC and profiles.
	if marker := rt.ManagedMarker(inv); marker != "" {
		return rt.resolveManaged(inv, marker)
	}
	// Priority 2: explicit --token / MEMOH_TOKEN or --profile / MEMOH_PROFILE.
	explicitToken := rt.ExplicitToken(inv)
	explicitProfile := rt.ProfileName(inv)
	if explicitToken != "" || explicitProfile != "" {
		source := AuthSourceExplicitProfile
		if explicitToken != "" {
			source = AuthSourceExplicitToken
		}
		return rt.resolveLegacy(inv, source)
	}
	// Priority 3: local owner daemon native authorization.
	if rc, ok := rt.tryResolveOwner(ctx, inv); ok {
		return rc, nil
	}
	// Priority 4: unmigrated installation legacy profile fallback.
	return rt.resolveLegacy(inv, AuthSourceLegacyProfile)
}

func (rt *Runtime) resolveManaged(inv *clikit.Invocation, marker string) (*ResolvedContext, error) {
	if isManagedTerminalMarker(marker) {
		return &ResolvedContext{
			Source:        AuthSourceManaged,
			ManagedMarker: marker,
		}, nil
	}
	if rt.ProfileName(inv) != "" {
		return nil, clikit.Configf("personal profiles are disabled by %s=1", EnvNoProfile)
	}
	explicitServer := rt.ExplicitServerURL(inv)
	baseURL := explicitServer
	if baseURL == "" {
		baseURL = DefaultServerURL
	}
	teamID := rt.ExplicitTeamID(inv)
	return &ResolvedContext{
		Source:          AuthSourceManaged,
		APIBase:         baseURL,
		TeamID:          teamID,
		StaticToken:     rt.ExplicitToken(inv),
		RequestedTeamID: teamID,
		ExplicitServer:  explicitServer,
		ManagedMarker:   marker,
	}, nil
}

func (rt *Runtime) resolveLegacy(inv *clikit.Invocation, source AuthSource) (*ResolvedContext, error) {
	store, err := rt.Store(inv)
	if err != nil {
		return nil, err
	}
	cfg, err := store.Load()
	if err != nil {
		return nil, err
	}
	profileName := cfg.ResolveName(rt.ProfileName(inv))
	return &ResolvedContext{
		Source:          source,
		APIBase:         rt.ServerURL(inv, cfg),
		TeamID:          rt.TenantID(inv, cfg),
		ProfileName:     profileName,
		StaticToken:     rt.Token(inv, cfg),
		RequestedTeamID: rt.ExplicitTeamID(inv),
		ExplicitServer:  rt.ExplicitServerURL(inv),
	}, nil
}

func (rt *Runtime) tryResolveOwner(ctx context.Context, inv *clikit.Invocation) (*ResolvedContext, bool) {
	provider, hasState := rt.OwnerClient(inv)
	if provider == nil {
		if hasState {
			return &ResolvedContext{
				Source:           AuthSourceOwnerDaemon,
				RequestedTeamID:  rt.ExplicitTeamID(inv),
				ExplicitServer:   rt.ExplicitServerURL(inv),
				OwnerUnavailable: true,
				OwnerErr:         ownercontract.ErrDaemonUnavailable,
			}, true
		}
		return nil, false
	}
	st, err := provider.Status(ctx, ownercontract.StatusRequest{})
	if err == nil {
		return &ResolvedContext{
			Source:            AuthSourceOwnerDaemon,
			APIBase:           strings.TrimSpace(st.Server),
			ConnectorBase:     strings.TrimSpace(st.Connector),
			UserID:            strings.TrimSpace(st.UserID),
			TeamID:            strings.TrimSpace(st.TeamID),
			SessionID:         strings.TrimSpace(st.SessionID),
			Revision:          st.Revision,
			AccessProvider:    provider,
			ContextGeneration: st.ContextGeneration,
			RequestedTeamID:   rt.ExplicitTeamID(inv),
			ExplicitServer:    rt.ExplicitServerURL(inv),
			OwnerMode:         st.Mode,
			OwnerExpiresAt:    cloneTimePtr(st.ExpiresAt),
			OwnerLinkBound:    st.LinkBound,
			LocalWorkspace:    cloneLocalWorkspace(st.LocalWorkspace),
		}, true
	}
	if !hasState && !isOwnerAuthModeError(err) {
		return nil, false
	}
	return &ResolvedContext{
		Source:           AuthSourceOwnerDaemon,
		AccessProvider:   provider,
		RequestedTeamID:  rt.ExplicitTeamID(inv),
		ExplicitServer:   rt.ExplicitServerURL(inv),
		OwnerUnavailable: errors.Is(err, ownercontract.ErrDaemonUnavailable),
		OwnerErr:         err,
	}, true
}

func (rt *Runtime) ownerRPC(
	ctx context.Context,
	inv *clikit.Invocation,
	rc *ResolvedContext,
	audience ownercontract.Audience,
	requireAuth bool,
) (*clikit.RPC, error) {
	if err := validateActiveOwnerContext(rc, requireAuth); err != nil {
		return nil, err
	}
	if !requireAuth && (rc.OwnerUnavailable || rc.OwnerMode != ownercontract.ModeActive) {
		return rt.PublicRPC(ctx, inv)
	}
	if err := CheckOwnerServerMatch(rc.ExplicitServer, rc.APIBase); err != nil {
		return nil, err
	}
	rev := rc.Revision
	resp, err := rc.AccessProvider.Access(ctx, ownercontract.AccessRequest{
		Audience:         audience,
		ExpectedRevision: &rev,
		TeamID:           rc.RequestedTeamID,
	})
	if err != nil {
		return nil, MapOwnerError(err)
	}
	targetBase, confirmedTeamID, err := validateAccessTarget(rc, audience, resp)
	if err != nil {
		return nil, err
	}
	return rt.buildOwnerRPC(inv, rc, audience, targetBase, confirmedTeamID, resp)
}

func (rt *Runtime) buildOwnerRPC(
	inv *clikit.Invocation,
	rc *ResolvedContext,
	audience ownercontract.Audience,
	targetBase, confirmedTeamID string,
	initial ownercontract.AccessResponse,
) (*clikit.RPC, error) {
	headers := map[string]string{}
	if confirmedTeamID != "" {
		headers[httpkit.DefaultTenantHeader] = confirmedTeamID
	}
	cfg := clikit.ClientConfig{
		BaseURL:        targetBase,
		TokenProvider:  newOwnerLeaseProvider(rc.AccessProvider, audience, rc.Revision, rc.RequestedTeamID, initial),
		MethodReadOnly: isReadOnlyProcedure,
		Headers:        headers,
		UserAgent:      AppName + "/" + rt.version,
		HTTPClient:     rt.newHTTPClient(),
	}
	if inv == nil {
		return clikit.NewRPC(cfg)
	}
	return inv.NewRPC(cfg)
}

func (rt *Runtime) resolveServiceDirs(inv *clikit.Invocation) []string {
	if rt.ownerServiceDir != "" {
		return []string{rt.ownerServiceDir}
	}
	return defaultServiceDirs(inv)
}

func (rt *Runtime) effectiveWatchTimeout() time.Duration {
	if rt.statusWatchTimeout > 0 {
		return min(rt.statusWatchTimeout, ownercontract.MaxStatusWaitTimeout)
	}
	return ownercontract.DefaultStatusWaitTimeout
}

func (rt *Runtime) runRevisionWatchLoop(
	pollCtx context.Context,
	rc *ResolvedContext,
	timeout time.Duration,
	cancelCause context.CancelCauseFunc,
	done chan struct{},
) {
	defer close(done)
	for pollCtx.Err() == nil {
		rev := rc.Revision
		st, err := rc.AccessProvider.Status(pollCtx, ownercontract.StatusRequest{
			WaitAfterRevision: &rev,
			Timeout:           timeout,
		})
		if err != nil {
			if pollCtx.Err() != nil {
				return
			}
			cancelCause(MapOwnerError(err))
			return
		}
		if driftErr := checkRevisionSnapshot(rc, st); driftErr != nil {
			cancelCause(driftErr)
			return
		}
	}
}

func newOwnerLeaseProvider(
	provider OwnerProvider,
	audience ownercontract.Audience,
	expectedRevision uint64,
	requestedTeamID string,
	initial ownercontract.AccessResponse,
) *ownerLeaseProvider {
	return &ownerLeaseProvider{
		provider:         provider,
		audience:         audience,
		expectedRevision: expectedRevision,
		requestedTeamID:  requestedTeamID,
		lease:            initial,
		hasLease:         strings.TrimSpace(initial.AccessToken) != "",
	}
}

// Token returns the active cached lease when still fresh, or requests a fresh
// short-lived ticket from the local owner daemon (invalidating rejectedLeaseID).
func (p *ownerLeaseProvider) Token(ctx context.Context, rejectedLeaseID string) (clikit.AccessLease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.canReuseLocked(rejectedLeaseID) {
		return clikit.AccessLease{
			AccessToken: p.lease.AccessToken,
			LeaseID:     p.lease.LeaseID,
		}, nil
	}
	rev := p.expectedRevision
	resp, err := p.provider.Access(ctx, ownercontract.AccessRequest{
		Audience:         p.audience,
		ExpectedRevision: &rev,
		RejectedLeaseID:  strings.TrimSpace(rejectedLeaseID),
		TeamID:           p.requestedTeamID,
	})
	if err != nil {
		p.hasLease = false
		return clikit.AccessLease{}, MapOwnerError(err)
	}
	if strings.TrimSpace(resp.AccessToken) == "" {
		p.hasLease = false
		return clikit.AccessLease{}, clikit.Configf("owner daemon returned an empty access token")
	}
	if resp.Revision != 0 && p.expectedRevision != 0 && resp.Revision != p.expectedRevision {
		p.hasLease = false
		return clikit.AccessLease{}, MapOwnerError(ownercontract.ErrRevisionMismatch)
	}
	p.lease = resp
	p.hasLease = true
	return clikit.AccessLease{
		AccessToken: resp.AccessToken,
		LeaseID:     resp.LeaseID,
	}, nil
}

func (p *ownerLeaseProvider) canReuseLocked(rejectedLeaseID string) bool {
	if !p.hasLease || strings.TrimSpace(p.lease.AccessToken) == "" {
		return false
	}
	if rejectedLeaseID != "" && p.lease.LeaseID == rejectedLeaseID {
		return false
	}
	if !p.lease.ExpiresAt.IsZero() && !time.Now().Add(leaseRefreshMargin).Before(p.lease.ExpiresAt) {
		return false
	}
	return true
}

func validateActiveOwnerContext(rc *ResolvedContext, requireAuth bool) error {
	if rc.OwnerUnavailable {
		if !requireAuth {
			return nil
		}
		return MapOwnerError(rc.OwnerErr)
	}
	if rc.OwnerErr != nil {
		return MapOwnerError(rc.OwnerErr)
	}
	if rc.OwnerMode != ownercontract.ModeActive {
		if !requireAuth {
			return nil
		}
		return OwnerModeError(rc.OwnerMode, rc.Revision)
	}
	if rc.AccessProvider == nil {
		return MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	return nil
}

func validateAccessTarget(
	rc *ResolvedContext,
	audience ownercontract.Audience,
	resp ownercontract.AccessResponse,
) (string, string, error) {
	if strings.TrimSpace(resp.AccessToken) == "" {
		return "", "", clikit.Configf("owner daemon returned an empty access token")
	}
	if err := validateAccessIdentity(rc, resp); err != nil {
		return "", "", err
	}
	apiBase := strings.TrimSpace(resp.BaseURL)
	if apiBase == "" {
		apiBase = rc.APIBase
	}
	if rc.APIBase != "" && apiBase != "" {
		if err := CheckOwnerServerMatch(apiBase, rc.APIBase); err != nil {
			return "", "", err
		}
	}
	confirmedTeamID := strings.TrimSpace(resp.TeamID)
	if rc.RequestedTeamID != "" && confirmedTeamID == "" {
		return "", "", clikit.Configf("owner daemon did not confirm a team ID for the requested --team override")
	}
	if audience != ownercontract.AudienceConnector {
		return apiBase, confirmedTeamID, nil
	}
	connBase := strings.TrimSpace(resp.ConnectorBaseURL)
	if connBase != "" && rc.ConnectorBase != "" {
		if err := CheckOwnerServerMatch(connBase, rc.ConnectorBase); err != nil {
			return "", "", clikit.Configf("owner daemon returned a mismatched connector URL")
		}
	}
	if connBase == "" {
		connBase = rc.ConnectorBase
	}
	if connBase == "" {
		connBase = apiBase
	}
	return connBase, confirmedTeamID, nil
}

func validateAccessIdentity(rc *ResolvedContext, resp ownercontract.AccessResponse) error {
	if resp.Revision != 0 && rc.Revision != 0 && resp.Revision != rc.Revision {
		return MapOwnerError(ownercontract.ErrRevisionMismatch)
	}
	if resp.SessionID != "" && rc.SessionID != "" && strings.TrimSpace(resp.SessionID) != rc.SessionID {
		return MapOwnerError(ownercontract.ErrRevisionMismatch)
	}
	if resp.UserID != "" && rc.UserID != "" && strings.TrimSpace(resp.UserID) != rc.UserID {
		return MapOwnerError(ownercontract.ErrRevisionMismatch)
	}
	if rc.RequestedTeamID == "" && rc.TeamID != "" && strings.TrimSpace(resp.TeamID) != "" &&
		strings.TrimSpace(resp.TeamID) != rc.TeamID {
		return MapOwnerError(ownercontract.ErrRevisionMismatch)
	}
	return nil
}

func checkRevisionSnapshot(rc *ResolvedContext, st ownercontract.StatusResponse) error {
	if st.Mode != ownercontract.ModeActive {
		return OwnerModeError(st.Mode, st.Revision)
	}
	if st.Revision != rc.Revision ||
		(rc.SessionID != "" && st.SessionID != rc.SessionID) ||
		(rc.UserID != "" && st.UserID != rc.UserID) ||
		(rc.TeamID != "" && st.TeamID != "" && st.TeamID != rc.TeamID) {
		return &clikit.ExitError{
			Code: clikit.ExitDataErr,
			Err:  fmt.Errorf("authentication context changed (expected revision %d, current %d): %w", rc.Revision, st.Revision, ownercontract.ErrRevisionMismatch),
			Hint: fmt.Sprintf("re-check '%s config status' and retry the operation", AppName),
		}
	}
	return nil
}

func isReadOnlyProcedure(procedure string) bool {
	if extraReadOnlyProcedures[procedure] {
		return true
	}
	if !strings.HasPrefix(procedure, "/") {
		return false
	}
	trimmed := strings.TrimPrefix(procedure, "/")
	service, method, ok := strings.Cut(trimmed, "/")
	if !ok || service == "" || method == "" || strings.Contains(method, "/") {
		return false
	}
	return strings.HasPrefix(method, "Get") || strings.HasPrefix(method, "List")
}

func defaultServiceDirs(inv *clikit.Invocation) []string {
	if inv == nil || inv.App == nil || inv.App.Getenv == nil {
		dir, err := os.UserConfigDir()
		if err != nil || !filepath.IsAbs(dir) {
			return nil
		}
		return []string{
			filepath.Join(dir, daemonConfigDirName, serviceDirName),
			filepath.Join(dir, AppName, serviceDirName),
		}
	}
	return serviceDirsFromGetenv(inv.Getenv)
}

func serviceDirsFromGetenv(getenv func(string) string) []string {
	var base string
	switch stdruntime.GOOS {
	case "darwin":
		if home := strings.TrimSpace(getenv("HOME")); home != "" && filepath.IsAbs(home) {
			base = filepath.Join(home, "Library", "Application Support")
		}
	case "windows":
		if appData := strings.TrimSpace(getenv("AppData")); appData != "" && filepath.IsAbs(appData) {
			base = appData
		}
	}
	if base == "" {
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			base = xdg
		} else if home := strings.TrimSpace(getenv("HOME")); home != "" && filepath.IsAbs(home) {
			base = filepath.Join(home, ".config")
		}
	}
	if base == "" {
		return nil
	}
	return []string{
		filepath.Join(base, daemonConfigDirName, serviceDirName),
		filepath.Join(base, AppName, serviceDirName),
	}
}

func hasOwnerSelectionRecord(serviceDirs []string) bool {
	for _, serviceDir := range serviceDirs {
		if hasPathRecord(filepath.Join(serviceDir, ownerDirName, ownerStateFileName)) ||
			hasPathRecord(filepath.Join(serviceDir, registrationFileName)) ||
			hasPathRecord(filepath.Join(serviceDir, replacementFileName)) ||
			hasPathRecord(filepath.Join(serviceDir, enrollmentFileName)) {
			return true
		}
	}
	return false
}

func hasAnyOwnerEndpointRecord(serviceDirs []string) bool {
	for _, serviceDir := range serviceDirs {
		if serviceDir == "" {
			continue
		}
		if hasPathRecord(ownercontract.EndpointRecordPath(serviceDir)) {
			return true
		}
	}
	return false
}

func hasPathRecord(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func normalizeCanonicalServerURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	origin, ok := clikit.ServerOrigin(trimmed)
	if !ok {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	return origin + strings.TrimRight(u.Path, "/"), true
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}

func cloneLocalWorkspace(ws *ownercontract.LocalWorkspaceInfo) *ownercontract.LocalWorkspaceInfo {
	if ws == nil {
		return nil
	}
	cp := *ws
	return &cp
}

func mapOwnerAuthSentinel(err error) error {
	switch {
	case errors.Is(err, ownercontract.ErrDaemonUnavailable):
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err:  fmt.Errorf("local %s daemon is unavailable: %w", AppName, err),
			Hint: fmt.Sprintf("start the daemon with '%s daemon start' or check '%s daemon status'", AppName, AppName),
		}
	case errors.Is(err, ownercontract.ErrDaemonUpgradeRequired):
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err:  fmt.Errorf("local %s daemon must be upgraded or restarted: %w", AppName, err),
			Hint: fmt.Sprintf("upgrade or restart the local daemon with '%s daemon restart'", AppName),
		}
	case errors.Is(err, ownercontract.ErrSignedOut):
		return &clikit.ExitError{
			Code: clikit.ExitConfig,
			Err:  fmt.Errorf("not signed in (owner daemon session is signed out): %w", err),
			Hint: fmt.Sprintf("run '%s config login' to sign in", AppName),
		}
	case errors.Is(err, ownercontract.ErrExpired):
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("owner session has expired: %w", err),
			Hint: fmt.Sprintf("run '%s config login' to sign in again", AppName),
		}
	case errors.Is(err, ownercontract.ErrRevoked):
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("owner session has been revoked: %w", err),
			Hint: fmt.Sprintf("run '%s config login' to sign in again", AppName),
		}
	case errors.Is(err, ownercontract.ErrPeerRejected):
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("local owner daemon rejected peer verification: %w", err),
			Hint: "verify local daemon directory ownership and permissions",
		}
	default:
		return nil
	}
}

func mapOwnerControlSentinel(err error) error {
	switch {
	case errors.Is(err, ownercontract.ErrRevisionMismatch):
		return &clikit.ExitError{
			Code: clikit.ExitDataErr,
			Err:  fmt.Errorf("authentication state changed concurrently: %w", err),
			Hint: fmt.Sprintf("check '%s config status' and retry", AppName),
		}
	case errors.Is(err, ownercontract.ErrTeamForbidden):
		return &clikit.ExitError{
			Code: clikit.ExitNoPerm,
			Err:  fmt.Errorf("requested team is forbidden for the active owner session: %w", err),
			Hint: fmt.Sprintf("inspect available teams with '%s team list'", AppName),
		}
	case errors.Is(err, ownercontract.ErrConflict):
		return &clikit.ExitError{
			Code: clikit.ExitTempFail,
			Err:  fmt.Errorf("owner authentication operation conflicts with current daemon state: %w", err),
			Hint: fmt.Sprintf("check '%s config status' and retry", AppName),
		}
	case errors.Is(err, ownercontract.ErrAudienceForbidden), errors.Is(err, ownercontract.ErrInvalidRequest):
		return &clikit.ExitError{
			Code: clikit.ExitConfig,
			Err:  fmt.Errorf("owner daemon rejected request: %w", err),
		}
	case errors.Is(err, ownercontract.ErrInternal):
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err:  fmt.Errorf("local owner daemon encountered an internal error: %w", err),
			Hint: fmt.Sprintf("check daemon logs or restart with '%s daemon restart'", AppName),
		}
	default:
		return err
	}
}
