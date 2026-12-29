package transport

import (
	"context"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const serviceMcpName = "McpService"

var _ agentsessionv1connect.McpServiceHandler = (*MCPHandler)(nil)

// MCPHandler mounts customer-plane memoh.agentsession.v1.McpService RPCs.
type MCPHandler struct {
	svc mcppub.Service
}

// NewMCPHandler constructs an MCPHandler backed by svc.
func NewMCPHandler(svc mcppub.Service) *MCPHandler {
	return &MCPHandler{svc: svc}
}

// RegisterPublic mounts memoh.agentsession.v1.McpService onto reg and router.
func (h *MCPHandler) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := v1.File_memoh_agentsession_v1_mcp_proto.Services().ByName(serviceMcpName)
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		agentsessionv1connect.RegisterMcpServiceHandler(srv, h)
	})
}

func mcpActor(ctx context.Context) (mcppub.Actor, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return mcppub.Actor{}, err
	}
	var userID uuid.UUID
	if ac.IsUserPrincipal() {
		userID = ac.ActorID
	}
	return mcppub.Actor{
		TenantID:       ac.TenantID,
		UserID:         userID,
		CanWriteTenant: slices.Contains(ac.Permissions, public.PermProvidersWrite),
	}, nil
}

// Only the service can authorize the resolved owner of an unscoped selector.
// Reject explicit team writes, transfers and tenant-key writes before dispatch.
func mcpWriteActor(ctx context.Context, scope v1.McpOwnerScope) (mcppub.Actor, error) {
	actor, err := mcpActor(ctx)
	if err != nil {
		return mcppub.Actor{}, err
	}
	if !actor.CanWriteTenant && (actor.UserID == uuid.Nil() || scope == v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT) {
		return mcppub.Actor{}, apperr.New(apperr.KindPermissionDenied, mcppub.CodeForbidden, "tenant MCP write permission required")
	}
	return actor, nil
}

// ListMcpServers returns all team-shared and caller-owned personal MCP servers in the active tenant.
func (h *MCPHandler) ListMcpServers(
	ctx context.Context,
	req *v1.ListMcpServersRequest,
) (*v1.ListMcpServersResponse, error) {
	actor, err := mcpActor(ctx)
	if err != nil {
		return nil, err
	}
	scope, err := fromProtoMCPOwnerScopeOptional(req.GetOwnerScope())
	if err != nil {
		return nil, err
	}
	items, err := h.svc.ListServers(ctx, mcppub.ListParams{
		Actor:      actor,
		OwnerScope: scope,
		Enabled:    req.Enabled,
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	out := make([]*v1.McpServer, 0, len(items))
	for _, item := range items {
		out = append(out, toProtoMCPServer(item))
	}
	return &v1.ListMcpServersResponse{Items: out}, nil
}

// GetMcpServer returns one visible MCP server along with its cached discovered tools.
func (h *MCPHandler) GetMcpServer(
	ctx context.Context,
	req *v1.GetMcpServerRequest,
) (*v1.GetMcpServerResponse, error) {
	actor, err := mcpActor(ctx)
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	detail, err := h.svc.GetServer(ctx, actor, target)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.GetMcpServerResponse{
		Server: toProtoMCPServer(detail.Server),
		Tools:  toProtoMCPTools(detail.Tools),
	}, nil
}

// CreateMcpServer registers a new personal or team-scoped MCP server.
func (h *MCPHandler) CreateMcpServer(
	ctx context.Context,
	req *v1.CreateMcpServerRequest,
) (*v1.CreateMcpServerResponse, error) {
	actor, err := mcpWriteActor(ctx, req.GetOwnerScope())
	if err != nil {
		return nil, err
	}
	scope, err := fromProtoMCPOwnerScopeOptional(req.GetOwnerScope())
	if err != nil {
		return nil, err
	}
	in := mcppub.CreateInput{
		Actor:       actor,
		Name:        req.GetName(),
		Description: req.GetDescription(),
		OwnerScope:  scope,
		Enabled:     req.Enabled,
	}
	switch cfg := req.GetTransportConfig().(type) {
	case *v1.CreateMcpServerRequest_StreamableHttp:
		in.StreamableHTTP = fromProtoMCPStreamableHTTPInput(cfg.StreamableHttp)
	case *v1.CreateMcpServerRequest_Stdio:
		in.Stdio = fromProtoMCPStdioInput(cfg.Stdio)
	default:
		return nil, apperr.FieldError(mcppub.CodeInvalidInput, "transport_config is required", "transport_config", apperr.ViolationRequired, "specify streamable_http or stdio")
	}
	detail, err := h.svc.CreateServer(ctx, in)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.CreateMcpServerResponse{
		Server: toProtoMCPServer(detail.Server),
		Tools:  toProtoMCPTools(detail.Tools),
	}, nil
}

// UpdateMcpServer modifies metadata, transport settings, or encrypted credentials of an MCP server.
func (h *MCPHandler) UpdateMcpServer(
	ctx context.Context,
	req *v1.UpdateMcpServerRequest,
) (*v1.UpdateMcpServerResponse, error) {
	actor, err := mcpWriteActor(ctx, req.GetTarget().GetOwnerScope())
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	in := mcppub.UpdateInput{
		Actor:       actor,
		Target:      target,
		Name:        req.Name,
		Description: req.Description,
		Enabled:     req.Enabled,
	}
	switch cfg := req.GetTransportConfig().(type) {
	case *v1.UpdateMcpServerRequest_StreamableHttp:
		in.StreamableHTTP = fromProtoMCPStreamableHTTPInput(cfg.StreamableHttp)
	case *v1.UpdateMcpServerRequest_Stdio:
		in.Stdio = fromProtoMCPStdioInput(cfg.Stdio)
	}
	updated, err := h.svc.UpdateServer(ctx, in)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.UpdateMcpServerResponse{Server: toProtoMCPServer(updated)}, nil
}

// DeleteMcpServer removes an MCP server configuration.
func (h *MCPHandler) DeleteMcpServer(
	ctx context.Context,
	req *v1.DeleteMcpServerRequest,
) (*v1.DeleteMcpServerResponse, error) {
	actor, err := mcpWriteActor(ctx, req.GetTarget().GetOwnerScope())
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	deleted, err := h.svc.DeleteServer(ctx, actor, target)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.DeleteMcpServerResponse{
		ServerId: deleted.ID.String(),
		Name:     deleted.Name,
	}, nil
}

// SetMcpServerEnabled toggles whether an MCP server is enabled.
func (h *MCPHandler) SetMcpServerEnabled(
	ctx context.Context,
	req *v1.SetMcpServerEnabledRequest,
) (*v1.SetMcpServerEnabledResponse, error) {
	actor, err := mcpWriteActor(ctx, req.GetTarget().GetOwnerScope())
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	updated, err := h.svc.SetEnabled(ctx, actor, target, req.GetEnabled())
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.SetMcpServerEnabledResponse{Server: toProtoMCPServer(updated)}, nil
}

// ReconnectMcpServer performs a live handshake and refreshes the cached MCP tool catalog.
func (h *MCPHandler) ReconnectMcpServer(
	ctx context.Context,
	req *v1.ReconnectMcpServerRequest,
) (*v1.ReconnectMcpServerResponse, error) {
	actor, err := mcpWriteActor(ctx, req.GetTarget().GetOwnerScope())
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	detail, err := h.svc.Reconnect(ctx, actor, target)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.ReconnectMcpServerResponse{
		Server: toProtoMCPServer(detail.Server),
		Tools:  toProtoMCPTools(detail.Tools),
	}, nil
}

// TransferMcpServerScope moves an MCP server between personal (user) and shared team (tenant) ownership.
func (h *MCPHandler) TransferMcpServerScope(
	ctx context.Context,
	req *v1.TransferMcpServerScopeRequest,
) (*v1.TransferMcpServerScopeResponse, error) {
	actor, err := mcpWriteActor(ctx, v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT)
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	scope, err := fromProtoMCPOwnerScopeRequired(req.GetTargetScope())
	if err != nil {
		return nil, err
	}
	updated, err := h.svc.TransferScope(ctx, actor, target, scope)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.TransferMcpServerScopeResponse{Server: toProtoMCPServer(updated)}, nil
}

// CallMcpTool invokes one MCP tool on demand and returns its structured result.
func (h *MCPHandler) CallMcpTool(
	ctx context.Context,
	req *v1.CallMcpToolRequest,
) (*v1.CallMcpToolResponse, error) {
	actor, err := mcpActor(ctx)
	if err != nil {
		return nil, err
	}
	target, err := fromProtoMCPTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	res, err := h.svc.CallTool(ctx, mcppub.CallToolInput{
		Actor:         actor,
		Target:        target,
		ToolName:      req.GetToolName(),
		ArgumentsJSON: jsontext.Value(req.GetArgumentsJson()),
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &v1.CallMcpToolResponse{
		ServerId:              res.ServerID.String(),
		ServerName:            res.ServerName,
		ToolName:              res.ToolName,
		IsError:               res.IsError,
		ContentJson:           string(res.Content),
		StructuredContentJson: string(res.StructuredContent),
	}, nil
}

func fromProtoMCPTarget(sel *v1.McpServerSelector) (mcppub.Target, error) {
	if sel == nil {
		return mcppub.Target{}, apperr.FieldError(mcppub.CodeInvalidInput, "target is required", "target", apperr.ViolationRequired, "specify server_id or name")
	}
	scope, err := fromProtoMCPOwnerScopeOptional(sel.GetOwnerScope())
	if err != nil {
		return mcppub.Target{}, err
	}
	var serverID mcppub.ServerID
	if rawID := strings.TrimSpace(sel.GetServerId()); rawID != "" {
		parsed, parseErr := mcppub.ParseServerID(rawID)
		if parseErr != nil {
			return mcppub.Target{}, apperr.FieldError(mcppub.CodeInvalidInput, "invalid server_id", "target.server_id", apperr.ViolationInvalidFormat, "server_id must be a valid mcps_ identifier")
		}
		serverID = parsed
	}
	name := strings.TrimSpace(sel.GetName())
	if serverID.IsZero() && name == "" {
		return mcppub.Target{}, apperr.FieldError(mcppub.CodeInvalidInput, "target is required", "target", apperr.ViolationRequired, "specify server_id or name")
	}
	return mcppub.Target{
		ServerID:   serverID,
		Name:       name,
		OwnerScope: scope,
	}, nil
}

func fromProtoMCPOwnerScopeOptional(raw v1.McpOwnerScope) (mcppub.OwnerScope, error) {
	switch raw {
	case v1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED:
		return "", nil
	case v1.McpOwnerScope_MCP_OWNER_SCOPE_USER:
		return mcppub.OwnerScopeUser, nil
	case v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT:
		return mcppub.OwnerScopeTenant, nil
	default:
		return "", apperr.FieldError(mcppub.CodeInvalidInput, "invalid owner_scope", "owner_scope", apperr.ViolationInvalidFormat, "owner_scope must be user or tenant")
	}
}

func fromProtoMCPOwnerScopeRequired(raw v1.McpOwnerScope) (mcppub.OwnerScope, error) {
	scope, err := fromProtoMCPOwnerScopeOptional(raw)
	if err != nil {
		return "", err
	}
	if scope == "" {
		return "", apperr.FieldError(mcppub.CodeInvalidInput, "target_scope is required", "target_scope", apperr.ViolationRequired, "target_scope must be user or tenant")
	}
	return scope, nil
}

func fromProtoMCPStreamableHTTPInput(in *v1.McpStreamableHttpInput) *mcppub.StreamableHTTPInput {
	if in == nil {
		return nil
	}
	out := &mcppub.StreamableHTTPInput{
		URL:              in.GetUrl(),
		BearerToken:      in.BearerToken,
		ClearBearerToken: in.GetClearBearerToken(),
		Headers:          in.GetHeaders(),
		KeepHeaderNames:  slices.Clone(in.GetKeepHeaderNames()),
	}
	if oauth := in.GetOauth(); oauth != nil {
		out.OAuth = &mcppub.OAuthInput{
			Enabled:               oauth.GetEnabled(),
			ClientID:              oauth.GetClientId(),
			ClientSecret:          oauth.ClientSecret,
			ClearClientSecret:     oauth.GetClearClientSecret(),
			RedirectURI:           oauth.GetRedirectUri(),
			AuthorizationEndpoint: oauth.GetAuthorizationEndpoint(),
			TokenEndpoint:         oauth.GetTokenEndpoint(),
			Resource:              oauth.GetResource(),
			Scopes:                slices.Clone(oauth.GetScopes()),
		}
	}
	return out
}

func fromProtoMCPStdioInput(in *v1.McpStdioInput) *mcppub.StdioInput {
	if in == nil {
		return nil
	}
	return &mcppub.StdioInput{
		WorkspaceID:      in.GetWorkspaceId(),
		Command:          in.GetCommand(),
		Args:             slices.Clone(in.GetArgs()),
		WorkingDirectory: in.GetWorkingDirectory(),
		Env:              in.GetEnv(),
		KeepEnvNames:     slices.Clone(in.GetKeepEnvNames()),
	}
}

func toProtoMCPServer(srv mcppub.Server) *v1.McpServer {
	out := &v1.McpServer{
		Id:                 srv.ID.String(),
		Name:               srv.Name,
		Description:        srv.Description,
		OwnerScope:         toProtoMCPOwnerScope(srv.OwnerScope),
		ReadOnly:           srv.ReadOnly,
		Transport:          toProtoMCPTransport(srv.Transport),
		Enabled:            srv.Enabled,
		Status:             toProtoMCPServerStatus(srv.Status),
		LastError:          srv.LastError,
		ServerInstructions: srv.ServerInstructions,
		ToolCount:          srv.ToolCount,
		CreatedAt:          timestamppb.New(srv.CreatedAt),
		UpdatedAt:          timestamppb.New(srv.UpdatedAt),
	}
	if srv.OwnerUserID != nil && *srv.OwnerUserID != uuid.Nil() {
		out.OwnerUserId = srv.OwnerUserID.String()
	}
	if srv.ToolsSyncedAt != nil {
		out.ToolsSyncedAt = timestamppb.New(*srv.ToolsSyncedAt)
	}
	if srv.StreamableHTTP != nil {
		httpCfg := &v1.McpStreamableHttpConfig{
			Url:            srv.StreamableHTTP.URL,
			HeaderNames:    slices.Clone(srv.StreamableHTTP.HeaderNames),
			HasBearerToken: srv.StreamableHTTP.HasBearerToken,
		}
		if srv.StreamableHTTP.OAuth != nil {
			httpCfg.Oauth = &v1.McpOAuthConfig{
				Enabled:               srv.StreamableHTTP.OAuth.Enabled,
				ClientId:              srv.StreamableHTTP.OAuth.ClientID,
				HasClientSecret:       srv.StreamableHTTP.OAuth.HasClientSecret,
				RedirectUri:           srv.StreamableHTTP.OAuth.RedirectURI,
				AuthorizationEndpoint: srv.StreamableHTTP.OAuth.AuthorizationEndpoint,
				TokenEndpoint:         srv.StreamableHTTP.OAuth.TokenEndpoint,
				Resource:              srv.StreamableHTTP.OAuth.Resource,
				Scopes:                slices.Clone(srv.StreamableHTTP.OAuth.Scopes),
			}
		}
		out.TransportConfig = &v1.McpServer_StreamableHttp{StreamableHttp: httpCfg}
	} else if srv.Stdio != nil {
		out.TransportConfig = &v1.McpServer_Stdio{
			Stdio: &v1.McpStdioConfig{
				WorkspaceId:      srv.Stdio.WorkspaceID,
				Command:          srv.Stdio.Command,
				Args:             slices.Clone(srv.Stdio.Args),
				WorkingDirectory: srv.Stdio.WorkingDirectory,
				EnvNames:         slices.Clone(srv.Stdio.EnvNames),
			},
		}
	}
	return out
}

func toProtoMCPTools(tools []mcppub.Tool) []*v1.McpTool {
	out := make([]*v1.McpTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, &v1.McpTool{
			Name:             t.Name,
			Description:      t.Description,
			InputSchemaJson:  string(t.InputSchema),
			OutputSchemaJson: string(t.OutputSchema),
		})
	}
	return out
}

func toProtoMCPOwnerScope(scope mcppub.OwnerScope) v1.McpOwnerScope {
	switch scope {
	case mcppub.OwnerScopeUser:
		return v1.McpOwnerScope_MCP_OWNER_SCOPE_USER
	case mcppub.OwnerScopeTenant:
		return v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT
	default:
		return v1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED
	}
}

func toProtoMCPTransport(t mcppub.Transport) v1.McpTransport {
	switch t {
	case mcppub.TransportStreamableHTTP:
		return v1.McpTransport_MCP_TRANSPORT_STREAMABLE_HTTP
	case mcppub.TransportStdio:
		return v1.McpTransport_MCP_TRANSPORT_STDIO
	default:
		return v1.McpTransport_MCP_TRANSPORT_UNSPECIFIED
	}
}

func toProtoMCPServerStatus(st mcppub.ServerStatus) v1.McpServerStatus {
	switch st {
	case mcppub.ServerStatusIdle:
		return v1.McpServerStatus_MCP_SERVER_STATUS_IDLE
	case mcppub.ServerStatusHealthy:
		return v1.McpServerStatus_MCP_SERVER_STATUS_HEALTHY
	case mcppub.ServerStatusFailed:
		return v1.McpServerStatus_MCP_SERVER_STATUS_FAILED
	case mcppub.ServerStatusDisabled:
		return v1.McpServerStatus_MCP_SERVER_STATUS_DISABLED
	default:
		return v1.McpServerStatus_MCP_SERVER_STATUS_UNSPECIFIED
	}
}
