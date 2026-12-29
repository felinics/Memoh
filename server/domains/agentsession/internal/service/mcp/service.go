package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	maxVisibleServers     = 200
	defaultCreateSyncWait = 10 * time.Second
	defaultReconnectWait  = 30 * time.Second
	defaultCallToolWait   = 60 * time.Second
)

var _ mcppub.Service = (*Service)(nil)

// Options configures MCP outbound HTTP security and timeouts.
type Options struct {
	ConnectTimeout time.Duration
	CallTimeout    time.Duration
}

// Dependencies supplies persistence, encryption, workspace stdio bridge, and observability handles.
type Dependencies struct {
	TenantTx       db.TenantTransactor
	Store          *store.Store
	Keyring        *crypto.Keyring
	ACPBridge      public.ACPBridge
	HTTPClient     *http.Client
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
	Logger         *slog.Logger
	Now            func() time.Time
}

// Service manages personal and team-scoped MCP servers, tool discovery, and on-demand tool execution.
type Service struct {
	opts       Options
	tenantTx   db.TenantTransactor
	store      *store.Store
	keyring    *crypto.Keyring
	acpBridge  public.ACPBridge
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time
}

// New constructs an MCP Service.
func New(opts Options, deps Dependencies) *Service {
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = defaultReconnectWait
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = defaultCallToolWait
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	httpClient := deps.HTTPClient
	if httpClient == nil {
		httpCfg := httpclient.DefaultUntrustedConfig()
		httpCfg.Timeout = opts.CallTimeout
		httpCfg.ResponseHeaderTimeout = min(opts.ConnectTimeout, opts.CallTimeout)
		httpCfg.DisableRedirects = true
		var otelOpts []otelhttp.Option
		if deps.MeterProvider != nil {
			otelOpts = append(otelOpts, otelhttp.WithMeterProvider(deps.MeterProvider))
		}
		if deps.TracerProvider != nil {
			otelOpts = append(otelOpts, otelhttp.WithTracerProvider(deps.TracerProvider))
		}
		httpClient = httpclient.NewUntrusted(httpCfg, otelOpts...)
	}
	return &Service{
		opts:       opts,
		tenantTx:   deps.TenantTx,
		store:      deps.Store,
		keyring:    deps.Keyring,
		acpBridge:  deps.ACPBridge,
		httpClient: httpClient,
		logger:     logger,
		now:        nowFn,
	}
}

// ListServers returns all MCP servers visible to params.Actor in the active tenant.
func (s *Service) ListServers(ctx context.Context, params mcppub.ListParams) ([]mcppub.Server, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if params.Actor.TenantID == uuid.Nil() {
		return nil, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "tenant scope is required")
	}
	var rows []store.MCPServerView
	err := s.tenantTx.WithinTenantRead(ctx, params.Actor.TenantID, func(rCtx context.Context, r db.Reader) error {
		var listErr error
		rows, listErr = s.store.ListVisibleMCPServers(rCtx, r, params.Actor.TenantID, optionalUserUUID(params.Actor.UserID), maxVisibleServers)
		return listErr
	})
	if err != nil {
		return nil, err
	}
	out := make([]mcppub.Server, 0, len(rows))
	for _, row := range rows {
		if params.OwnerScope != "" && row.OwnerScope != params.OwnerScope {
			continue
		}
		if params.Enabled != nil && row.Enabled != *params.Enabled {
			continue
		}
		srv, err := toServerProjection(row, params.Actor)
		if err != nil {
			return nil, err
		}
		out = append(out, srv)
	}
	return out, nil
}

// ListPromptSummaries loads lightweight enabled MCP server summaries for ContextPrefix injection.
// Safe to run under role_worker SELECT-only permissions.
func (s *Service) ListPromptSummaries(ctx context.Context, tenantID, userID uuid.UUID) ([]mcppub.ServerSummary, error) {
	if s == nil || s.tenantTx == nil || s.store == nil || tenantID == uuid.Nil() {
		return nil, nil
	}
	var rows []mcppub.ServerSummary
	err := s.tenantTx.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		var listErr error
		rows, listErr = s.store.ListMCPPromptIndex(rCtx, r, tenantID, userID)
		return listErr
	})
	return rows, err
}

// GetServer returns one visible MCP server and its cached discovered tools.
func (s *Service) GetServer(ctx context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.ServerDetail, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.ServerDetail{}, err
	}
	rec, err := s.resolveVisibleRecord(ctx, actor, target, false)
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	srv, err := toServerProjection(rec.MCPServerView, actor)
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	return mcppub.ServerDetail{
		Server: srv,
		Tools:  decodeStoredTools(rec.ToolsJSON),
	}, nil
}

// CreateServer validates, encrypts credentials, persists, and attempts best-effort initial discovery when enabled.
func (s *Service) CreateServer(ctx context.Context, in mcppub.CreateInput) (mcppub.ServerDetail, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.ServerDetail{}, err
	}
	rec, err := newRecord(s.keyring, in, s.now().UTC())
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	var created store.MCPServerView
	err = s.tenantTx.WithinTenantTx(ctx, in.Actor.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var createErr error
		created, createErr = s.store.CreateMCPServer(txCtx, tx, rec)
		return createErr
	})
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	s.logger.InfoContext(ctx, "mcp_server_created",
		slog.String("tenant_id", in.Actor.TenantID.String()),
		slog.String("server_id", created.ID.String()),
		slog.String("owner_scope", string(created.OwnerScope)),
		slog.String("transport", string(created.Transport)),
	)
	if created.Enabled {
		rec.MCPServerView = created
		return s.refresh(ctx, in.Actor, rec, min(defaultCreateSyncWait, s.opts.ConnectTimeout))
	}
	srv, err := toServerProjection(created, in.Actor)
	return mcppub.ServerDetail{Server: srv, Tools: []mcppub.Tool{}}, err
}

func newRecord(keyring *crypto.Keyring, in mcppub.CreateInput, now time.Time) (store.MCPServerRecord, error) {
	var rec store.MCPServerRecord
	scope, ownerUserID, err := resolveWriteOwner(in.Actor, in.OwnerScope)
	if err != nil {
		return rec, err
	}
	name, err := domain.ValidateMCPName(in.Name)
	if err != nil {
		return rec, err
	}
	description, err := domain.ValidateMCPDescription(in.Description)
	if err != nil {
		return rec, err
	}
	rec.ID, rec.TenantID = mcppub.NewServerID(), in.Actor.TenantID
	rec.OwnerScope, rec.OwnerUserID = scope, ownerUserID
	rec.Name, rec.Description = name, description
	rec.CreatedAt = now
	rec.UpdatedAt = rec.CreatedAt
	rec.Enabled = in.Enabled == nil || *in.Enabled
	rec.Status = mcppub.ServerStatusDisabled
	if err = configure(keyring, &rec, in, domain.MCPSecrets{}); err != nil {
		return store.MCPServerRecord{}, err
	}
	return rec, nil
}

func configure(keyring *crypto.Keyring, rec *store.MCPServerRecord, in mcppub.CreateInput, existing domain.MCPSecrets) error {
	transport, cfg, headerNames, secrets, err := validateTransport(in, existing)
	if err != nil {
		return err
	}
	rec.ConfigJSON, err = json.Marshal(cfg)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to encode MCP server config")
	}
	rec.HeaderNames, rec.Transport = headerNames, transport
	rec.SecretCiphertext, err = domain.EncryptMCPSecrets(keyring, rec.TenantID, rec.ID, secrets)
	// A new endpoint or credential set invalidates the entire previous catalog.
	rec.ToolsJSON, rec.ToolsSyncedAt = []byte("[]"), nil
	rec.LastError, rec.ServerInstructions = "", ""
	if rec.Enabled {
		rec.Status = mcppub.ServerStatusIdle
	}
	return err
}

// UpdateServer edits metadata, transport configuration, or credentials for one writable MCP server.
func (s *Service) UpdateServer(ctx context.Context, in mcppub.UpdateInput) (mcppub.Server, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.Server{}, err
	}
	resolved, err := s.resolveVisibleRecord(ctx, in.Actor, in.Target, true)
	if err != nil {
		return mcppub.Server{}, err
	}
	if err = requireWriteAuthority(in.Actor, resolved.MCPServerView); err != nil {
		return mcppub.Server{}, err
	}

	var updated store.MCPServerView
	err = s.tenantTx.WithinTenantTx(ctx, in.Actor.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetMCPServerForUpdate(txCtx, tx, in.Actor.TenantID, resolved.ID)
		if loadErr != nil {
			return loadErr
		}
		if authErr := requireWriteAuthority(in.Actor, rec.MCPServerView); authErr != nil {
			return authErr
		}
		if editErr := applyUpdate(s.keyring, &rec, in); editErr != nil {
			return editErr
		}
		rec.UpdatedAt = nextTimestamp(s.now().UTC(), rec.UpdatedAt)
		var upErr error
		updated, upErr = s.store.UpdateMCPServer(txCtx, tx, rec)
		return upErr
	})
	if err != nil {
		return mcppub.Server{}, err
	}
	if updated.Enabled && updated.Status == mcppub.ServerStatusIdle {
		detail, syncErr := s.Reconnect(ctx, in.Actor, mcppub.Target{ServerID: updated.ID})
		return detail.Server, syncErr
	}
	return toServerProjection(updated, in.Actor)
}

func applyUpdate(keyring *crypto.Keyring, rec *store.MCPServerRecord, in mcppub.UpdateInput) error {
	if in.Name != nil {
		name, valErr := domain.ValidateMCPName(*in.Name)
		if valErr != nil {
			return valErr
		}
		rec.Name = name
	}
	if in.Description != nil {
		desc, valErr := domain.ValidateMCPDescription(*in.Description)
		if valErr != nil {
			return valErr
		}
		rec.Description = desc
	}
	if in.Enabled != nil {
		rec.Enabled = *in.Enabled
		if !rec.Enabled {
			rec.Status = mcppub.ServerStatusDisabled
			rec.LastError = ""
		} else if rec.Status == mcppub.ServerStatusDisabled {
			rec.Status = mcppub.ServerStatusIdle
		}
	}
	if in.StreamableHTTP == nil && in.Stdio == nil {
		return nil
	}
	return replaceTransport(keyring, rec, in)
}

func replaceTransport(keyring *crypto.Keyring, rec *store.MCPServerRecord, in mcppub.UpdateInput) error {
	existing, err := domain.DecryptMCPSecrets(keyring, rec.TenantID, rec.ID, rec.SecretCiphertext)
	if err != nil {
		return err
	}
	// Never relay saved credentials to a replacement host or executable.
	old, err := decodeStoredConfig(rec.ConfigJSON)
	if err != nil {
		return err
	}
	if h := in.StreamableHTTP; h != nil && strings.TrimSpace(h.URL) != old.URL {
		existing = domain.MCPSecrets{}
	}
	if p := in.Stdio; p != nil && (p.WorkspaceID != old.WorkspaceID || p.Command != old.Command ||
		!slices.Equal(p.Args, old.Args) || p.WorkingDirectory != old.WorkingDirectory) {
		existing = domain.MCPSecrets{}
	}
	return configure(keyring, rec, mcppub.CreateInput{StreamableHTTP: in.StreamableHTTP, Stdio: in.Stdio}, existing)
}

// DeleteServer permanently removes one writable MCP server.
func (s *Service) DeleteServer(ctx context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.Server, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.Server{}, err
	}
	resolved, err := s.resolveVisibleRecord(ctx, actor, target, true)
	if err != nil {
		return mcppub.Server{}, err
	}
	if err = requireWriteAuthority(actor, resolved.MCPServerView); err != nil {
		return mcppub.Server{}, err
	}
	var deletedView store.MCPServerView
	err = s.tenantTx.WithinTenantTx(ctx, actor.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetMCPServerForUpdate(txCtx, tx, actor.TenantID, resolved.ID)
		if loadErr != nil {
			return loadErr
		}
		if authErr := requireWriteAuthority(actor, rec.MCPServerView); authErr != nil {
			return authErr
		}
		deleted, delErr := s.store.DeleteMCPServer(txCtx, tx, actor.TenantID, rec.ID)
		if delErr != nil {
			return delErr
		}
		if !deleted {
			return apperr.New(apperr.KindNotFound, mcppub.CodeServerNotFound, "MCP server not found")
		}
		deletedView = rec.MCPServerView
		return nil
	})
	if err != nil {
		return mcppub.Server{}, err
	}
	return toServerProjection(deletedView, actor)
}

// SetEnabled toggles whether an MCP server is enabled.
func (s *Service) SetEnabled(ctx context.Context, actor mcppub.Actor, target mcppub.Target, enabled bool) (mcppub.Server, error) {
	return s.UpdateServer(ctx, mcppub.UpdateInput{
		Actor:   actor,
		Target:  target,
		Enabled: &enabled,
	})
}

// Reconnect performs a live handshake and refreshes cached tools for an enabled MCP server.
func (s *Service) Reconnect(ctx context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.ServerDetail, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.ServerDetail{}, err
	}
	rec, err := s.resolveVisibleRecord(ctx, actor, target, true)
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	if err = requireWriteAuthority(actor, rec.MCPServerView); err != nil {
		return mcppub.ServerDetail{}, err
	}
	if !rec.Enabled {
		return mcppub.ServerDetail{}, apperr.New(apperr.KindPrecondition, mcppub.CodeServerDisabled, "MCP server is disabled; enable it before reconnecting")
	}
	return s.refresh(ctx, actor, rec, s.opts.ConnectTimeout)
}

// TransferScope moves an MCP server between personal (user) and shared team (tenant) ownership.
func (s *Service) TransferScope(
	ctx context.Context,
	actor mcppub.Actor,
	target mcppub.Target,
	targetScope mcppub.OwnerScope,
) (mcppub.Server, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.Server{}, err
	}
	if !targetScope.Valid() {
		return mcppub.Server{}, apperr.FieldError(mcppub.CodeInvalidInput, "invalid target_scope", "target_scope", apperr.ViolationInvalidFormat, "target_scope must be user or tenant")
	}
	if !actor.CanWriteTenant {
		return mcppub.Server{}, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "team provider write permission is required to transfer MCP server scope")
	}
	if targetScope == mcppub.OwnerScopeUser && actor.UserID == uuid.Nil() {
		return mcppub.Server{}, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "a human member identity is required to transfer an MCP server to personal scope")
	}
	resolved, err := s.resolveVisibleRecord(ctx, actor, target, true)
	if err != nil {
		return mcppub.Server{}, err
	}
	if err = requireWriteAuthority(actor, resolved.MCPServerView); err != nil {
		return mcppub.Server{}, err
	}

	var ownerUserID *uuid.UUID
	if targetScope == mcppub.OwnerScopeUser {
		uid := actor.UserID
		ownerUserID = &uid
	}

	var transferred store.MCPServerView
	err = s.tenantTx.WithinTenantTx(ctx, actor.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetMCPServerForUpdate(txCtx, tx, actor.TenantID, resolved.ID)
		if loadErr != nil {
			return loadErr
		}
		if authErr := requireWriteAuthority(actor, rec.MCPServerView); authErr != nil {
			return authErr
		}
		if rec.OwnerScope == targetScope {
			transferred = rec.MCPServerView
			return nil
		}
		ts := nextTimestamp(s.now().UTC(), rec.UpdatedAt)
		var trErr error
		transferred, trErr = s.store.TransferMCPServerScope(txCtx, tx, actor.TenantID, rec.ID, targetScope, ownerUserID, ts)
		return trErr
	})
	if err != nil {
		return mcppub.Server{}, err
	}
	return toServerProjection(transferred, actor)
}

// CallTool invokes one MCP tool on demand against an enabled visible MCP server.
func (s *Service) CallTool(ctx context.Context, in mcppub.CallToolInput) (mcppub.CallToolResult, error) {
	if err := s.requireStore(); err != nil {
		return mcppub.CallToolResult{}, err
	}
	toolName := strings.TrimSpace(in.ToolName)
	if toolName == "" || len(toolName) > 256 || strings.ContainsRune(toolName, 0) {
		return mcppub.CallToolResult{}, apperr.FieldError(mcppub.CodeInvalidInput, "invalid tool_name", "tool_name", apperr.ViolationRequired, "tool_name is required")
	}
	argsJSON, err := normalizeToolArguments(in.ArgumentsJSON)
	if err != nil {
		return mcppub.CallToolResult{}, err
	}
	rec, err := s.resolveVisibleRecord(ctx, in.Actor, in.Target, false)
	if err != nil {
		return mcppub.CallToolResult{}, err
	}
	if !rec.Enabled {
		return mcppub.CallToolResult{}, apperr.New(apperr.KindPrecondition, mcppub.CodeServerDisabled, "MCP server is disabled")
	}
	if !slices.ContainsFunc(decodeStoredTools(rec.ToolsJSON), func(t mcppub.Tool) bool { return t.Name == toolName }) {
		return mcppub.CallToolResult{}, apperr.New(apperr.KindNotFound, mcppub.CodeToolNotFound, "tool not found; reconnect to refresh the catalog")
	}
	return s.invoke(ctx, rec, in.Actor, toolName, argsJSON)
}

func (s *Service) refresh(ctx context.Context, actor mcppub.Actor, rec store.MCPServerRecord, timeout time.Duration) (mcppub.ServerDetail, error) {
	cfg, err := decodeStoredConfig(rec.ConfigJSON)
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	secrets, err := domain.DecryptMCPSecrets(s.keyring, actor.TenantID, rec.ID, rec.SecretCiphertext)
	if err != nil {
		return mcppub.ServerDetail{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	disc, probeErr := s.discover(probeCtx, actor, rec.Transport, cfg, secrets)
	return s.saveDiscovery(ctx, actor, rec.MCPServerView, disc, probeErr)
}

func (s *Service) invoke(ctx context.Context, rec store.MCPServerRecord, actor mcppub.Actor, toolName string, argsJSON jsontext.Value) (mcppub.CallToolResult, error) {
	cfg, err := decodeStoredConfig(rec.ConfigJSON)
	if err != nil {
		return mcppub.CallToolResult{}, err
	}
	secrets, err := domain.DecryptMCPSecrets(s.keyring, actor.TenantID, rec.ID, rec.SecretCiphertext)
	if err != nil {
		return mcppub.CallToolResult{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, s.opts.CallTimeout)
	defer cancel()

	switch rec.Transport {
	case mcppub.TransportStreamableHTTP:
		client, clientErr := newStreamableHTTPClient(s.httpClient, cfg.URL, secrets, false)
		if clientErr != nil {
			return mcppub.CallToolResult{}, apperr.Wrap(clientErr, apperr.KindPrecondition, mcppub.CodeInvalidInput, "MCP server URL violates outbound URL policy")
		}
		res, callErr := client.callTool(callCtx, rec.ID, rec.Name, toolName, argsJSON)
		if callErr != nil {
			return mcppub.CallToolResult{}, apperr.Wrap(callErr, apperr.KindDependency, mcppub.CodeUpstreamFailed, "MCP tool call failed")
		}
		return res, nil
	case mcppub.TransportStdio:
		client, clientErr := openWorkspaceStdioClient(callCtx, s.acpBridge, actor.TenantID, actor.UserID, cfg, secrets)
		if clientErr != nil {
			return mcppub.CallToolResult{}, apperr.Wrap(clientErr, apperr.KindDependency, mcppub.CodeUpstreamFailed, "failed to connect to workspace stdio MCP server")
		}
		defer client.close(callCtx)
		res, callErr := client.callTool(callCtx, rec.ID, rec.Name, toolName, argsJSON)
		if callErr != nil {
			return mcppub.CallToolResult{}, apperr.Wrap(callErr, apperr.KindDependency, mcppub.CodeUpstreamFailed, "MCP stdio tool call failed")
		}
		return res, nil
	default:
		return mcppub.CallToolResult{}, apperr.New(apperr.KindInternal, mcppub.CodeStoreFailed, "unsupported MCP transport")
	}
}

func (s *Service) discover(
	ctx context.Context,
	actor mcppub.Actor,
	transport mcppub.Transport,
	cfg domain.StoredMCPConfig,
	secrets domain.MCPSecrets,
) (DiscoveryResult, error) {
	switch transport {
	case mcppub.TransportStreamableHTTP:
		client, clientErr := newStreamableHTTPClient(s.httpClient, cfg.URL, secrets, false)
		if clientErr != nil {
			return DiscoveryResult{}, clientErr
		}
		return client.discover(ctx)
	case mcppub.TransportStdio:
		client, clientErr := openWorkspaceStdioClient(ctx, s.acpBridge, actor.TenantID, actor.UserID, cfg, secrets)
		if clientErr != nil {
			return DiscoveryResult{}, clientErr
		}
		defer client.close(ctx)
		return client.discover(ctx)
	default:
		return DiscoveryResult{}, apperr.New(apperr.KindInternal, mcppub.CodeStoreFailed, "unsupported MCP transport")
	}
}

func (s *Service) saveDiscovery(ctx context.Context, actor mcppub.Actor, original store.MCPServerView, disc DiscoveryResult, probeErr error) (mcppub.ServerDetail, error) {
	serverID := original.ID
	now := s.now().UTC()
	status := mcppub.ServerStatusHealthy
	lastErr := ""
	text := []rune(strings.ReplaceAll(disc.Instructions, "\x00", ""))
	instructions := string(text[:min(len(text), 4096)])
	tools := disc.Tools
	var syncedAt *time.Time
	if probeErr != nil {
		status = mcppub.ServerStatusFailed
		lastErr = domain.SanitizeMCPError(probeErr)
	} else {
		t := now
		syncedAt = &t
	}

	var saved store.MCPServerView
	txErr := s.tenantTx.WithinTenantTx(ctx, actor.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetMCPServerForUpdate(txCtx, tx, actor.TenantID, serverID)
		if loadErr != nil {
			return loadErr
		}
		// Network I/O is outside the transaction. A transfer, edit or disable
		// must not publish a stale response into a different configuration.
		if !canWriteServer(actor, rec.MCPServerView) || !rec.Enabled || !rec.UpdatedAt.Equal(original.UpdatedAt) {
			return apperr.New(apperr.KindConflict, mcppub.CodeStoreFailed, "MCP server changed during discovery")
		}
		toolsJSON := rec.ToolsJSON
		if probeErr == nil {
			encoded, marErr := json.Marshal(tools)
			if marErr != nil {
				return apperr.Wrap(marErr, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to encode discovered MCP tools")
			}
			toolsJSON = encoded
		} else {
			instructions = rec.ServerInstructions
			syncedAt = rec.ToolsSyncedAt
		}
		ts := nextTimestamp(now, rec.UpdatedAt)
		var upErr error
		saved, upErr = s.store.UpdateMCPServerRuntimeState(txCtx, tx, actor.TenantID, serverID, status, lastErr, instructions, toolsJSON, syncedAt, ts)
		return upErr
	})
	if txErr != nil {
		return mcppub.ServerDetail{}, txErr
	}
	srv, projErr := toServerProjection(saved, actor)
	if projErr != nil {
		return mcppub.ServerDetail{}, projErr
	}
	return mcppub.ServerDetail{
		Server: srv,
		Tools:  decodeStoredTools(saved.ToolsJSON),
	}, nil
}

func validateTransport(in mcppub.CreateInput, existing domain.MCPSecrets) (mcppub.Transport, domain.StoredMCPConfig, []string, domain.MCPSecrets, error) {
	if in.StreamableHTTP != nil && in.Stdio != nil {
		return "", domain.StoredMCPConfig{}, nil, domain.MCPSecrets{}, apperr.FieldError(
			mcppub.CodeInvalidInput,
			"conflicting transport configuration",
			"transport_config",
			apperr.ViolationConflict,
			"specify either streamable_http or stdio, not both",
		)
	}
	if in.StreamableHTTP != nil {
		cfg, names, secrets, err := domain.ValidateMCPStreamableHTTP(*in.StreamableHTTP, existing, false)
		return mcppub.TransportStreamableHTTP, cfg, names, secrets, err
	}
	if in.Stdio != nil {
		cfg, names, secrets, err := domain.ValidateMCPStdio(*in.Stdio, existing)
		return mcppub.TransportStdio, cfg, names, secrets, err
	}
	return "", domain.StoredMCPConfig{}, nil, domain.MCPSecrets{}, apperr.FieldError(
		mcppub.CodeInvalidInput,
		"transport configuration is required",
		"transport_config",
		apperr.ViolationRequired,
		"must specify either streamable_http or stdio",
	)
}

func (s *Service) resolveVisibleRecord(
	ctx context.Context,
	actor mcppub.Actor,
	target mcppub.Target,
	strictAmbiguity bool,
) (store.MCPServerRecord, error) {
	if actor.TenantID == uuid.Nil() {
		return store.MCPServerRecord{}, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "tenant scope is required")
	}
	if !target.ServerID.IsZero() {
		var rec store.MCPServerRecord
		err := s.tenantTx.WithinTenantRead(ctx, actor.TenantID, func(rCtx context.Context, r db.Reader) error {
			var getErr error
			rec, getErr = s.store.GetMCPServerByID(rCtx, r, actor.TenantID, target.ServerID)
			return getErr
		})
		if err != nil {
			return store.MCPServerRecord{}, err
		}
		if !isVisibleTo(rec.MCPServerView, actor) || (target.OwnerScope != "" && rec.OwnerScope != target.OwnerScope) {
			return store.MCPServerRecord{}, apperr.New(apperr.KindNotFound, mcppub.CodeServerNotFound, "MCP server not found")
		}
		return rec, nil
	}
	name := strings.TrimSpace(target.Name)
	if name == "" {
		return store.MCPServerRecord{}, apperr.FieldError(mcppub.CodeInvalidInput, "server target is required", "target", apperr.ViolationRequired, "specify server_id or name")
	}
	var matches []store.MCPServerRecord
	err := s.tenantTx.WithinTenantRead(ctx, actor.TenantID, func(rCtx context.Context, r db.Reader) error {
		var findErr error
		matches, findErr = s.store.FindVisibleMCPServersByName(rCtx, r, actor.TenantID, optionalUserUUID(actor.UserID), name)
		return findErr
	})
	if err != nil {
		return store.MCPServerRecord{}, err
	}
	return selectByScope(matches, target.OwnerScope, strictAmbiguity)
}

func selectByScope(matches []store.MCPServerRecord, scope mcppub.OwnerScope, strictAmbiguity bool) (store.MCPServerRecord, error) {
	if scope != "" {
		matches = slices.DeleteFunc(matches, func(r store.MCPServerRecord) bool {
			return r.OwnerScope != scope
		})
	}
	switch len(matches) {
	case 0:
		return store.MCPServerRecord{}, apperr.New(apperr.KindNotFound, mcppub.CodeServerNotFound, "MCP server not found")
	case 1:
		return matches[0], nil
	default:
		if strictAmbiguity {
			return store.MCPServerRecord{}, apperr.New(apperr.KindConflict, mcppub.CodeServerAmbiguous, "both personal and team MCP servers share this name; specify --scope user or --scope tenant")
		}
		// For reads and tool calls, personal server takes precedence over tenant server of the same name.
		for _, m := range matches {
			if m.OwnerScope == mcppub.OwnerScopeUser {
				return m, nil
			}
		}
		return matches[0], nil
	}
}

func (s *Service) requireStore() error {
	if s == nil || s.tenantTx == nil || s.store == nil {
		return apperr.New(apperr.KindInternal, mcppub.CodeStoreFailed, "MCP server store is not configured")
	}
	return nil
}

func resolveWriteOwner(actor mcppub.Actor, requested mcppub.OwnerScope) (mcppub.OwnerScope, *uuid.UUID, error) {
	if actor.TenantID == uuid.Nil() {
		return "", nil, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "tenant scope is required")
	}
	scope := requested
	if scope == "" {
		if actor.UserID != uuid.Nil() {
			scope = mcppub.OwnerScopeUser
		} else {
			scope = mcppub.OwnerScopeTenant
		}
	}
	if !scope.Valid() {
		return "", nil, apperr.FieldError(mcppub.CodeInvalidInput, "invalid owner_scope", "owner_scope", apperr.ViolationInvalidFormat, "owner_scope must be user or tenant")
	}
	if scope == mcppub.OwnerScopeTenant {
		if !actor.CanWriteTenant {
			return "", nil, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "team provider write permission is required to manage team MCP servers")
		}
		return mcppub.OwnerScopeTenant, nil, nil
	}
	if actor.UserID == uuid.Nil() {
		return "", nil, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "a human member identity is required to manage personal MCP servers")
	}
	uid := actor.UserID
	return mcppub.OwnerScopeUser, &uid, nil
}

func isVisibleTo(v store.MCPServerView, actor mcppub.Actor) bool {
	if v.TenantID != actor.TenantID {
		return false
	}
	if v.OwnerScope == mcppub.OwnerScopeTenant {
		return true
	}
	return v.OwnerUserID != nil && actor.UserID != uuid.Nil() && *v.OwnerUserID == actor.UserID
}

func canWriteServer(actor mcppub.Actor, v store.MCPServerView) bool {
	if v.TenantID != actor.TenantID {
		return false
	}
	if v.OwnerScope == mcppub.OwnerScopeTenant {
		return actor.CanWriteTenant
	}
	return v.OwnerUserID != nil && actor.UserID != uuid.Nil() && *v.OwnerUserID == actor.UserID
}

func requireWriteAuthority(actor mcppub.Actor, v store.MCPServerView) error {
	if !canWriteServer(actor, v) {
		return apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "insufficient permissions to modify this MCP server")
	}
	return nil
}

func toServerProjection(v store.MCPServerView, actor mcppub.Actor) (mcppub.Server, error) {
	cfg, err := decodeStoredConfig(v.ConfigJSON)
	if err != nil {
		return mcppub.Server{}, err
	}
	if len(v.ToolsJSON) != 0 {
		v.ToolCount = int32(min(len(decodeStoredTools(v.ToolsJSON)), 512))
	}
	srv := mcppub.Server{
		ID:                 v.ID,
		TenantID:           v.TenantID,
		OwnerScope:         v.OwnerScope,
		OwnerUserID:        v.OwnerUserID,
		ReadOnly:           !canWriteServer(actor, v),
		Name:               v.Name,
		Description:        v.Description,
		Transport:          v.Transport,
		Enabled:            v.Enabled,
		Status:             v.Status,
		LastError:          v.LastError,
		ServerInstructions: v.ServerInstructions,
		ToolCount:          v.ToolCount,
		ToolsSyncedAt:      v.ToolsSyncedAt,
		CreatedAt:          v.CreatedAt,
		UpdatedAt:          v.UpdatedAt,
	}
	names := slices.Clone(v.HeaderNames)
	if names == nil {
		names = []string{}
	}
	switch v.Transport {
	case mcppub.TransportStreamableHTTP:
		srv.StreamableHTTP = &mcppub.StreamableHTTPConfig{
			URL:            cfg.URL,
			HeaderNames:    names,
			HasBearerToken: cfg.HasBearerToken,
			OAuth:          cfg.OAuth,
		}
	case mcppub.TransportStdio:
		srv.Stdio = &mcppub.StdioConfig{
			WorkspaceID:      cfg.WorkspaceID,
			Command:          cfg.Command,
			Args:             slices.Clone(cfg.Args),
			WorkingDirectory: cfg.WorkingDirectory,
			EnvNames:         names,
		}
	}
	return srv, nil
}

func decodeStoredConfig(raw []byte) (domain.StoredMCPConfig, error) {
	if len(raw) == 0 {
		return domain.StoredMCPConfig{}, nil
	}
	var cfg domain.StoredMCPConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.StoredMCPConfig{}, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "corrupt stored MCP server config")
	}
	return cfg, nil
}

func decodeStoredTools(raw []byte) []mcppub.Tool {
	if len(raw) == 0 {
		return []mcppub.Tool{}
	}
	var tools []mcppub.Tool
	if err := json.Unmarshal(raw, &tools); err != nil || tools == nil {
		return []mcppub.Tool{}
	}
	return tools
}

func normalizeToolArguments(raw jsontext.Value) (jsontext.Value, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return jsontext.Value(`{}`), nil
	}
	val := jsontext.Value(trimmed)
	if !val.IsValid() || val.Kind() != '{' {
		return nil, apperr.FieldError(mcppub.CodeInvalidInput, "tool arguments must be a JSON object", "arguments_json", apperr.ViolationInvalidFormat, "arguments_json must be a valid JSON object")
	}
	return val, nil
}

func optionalUserUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil() {
		return nil
	}
	v := id
	return &v
}

func nextTimestamp(now, prev time.Time) time.Time {
	ts := now.UTC().Truncate(time.Microsecond)
	if !ts.After(prev) {
		return prev.Add(time.Microsecond)
	}
	return ts
}
