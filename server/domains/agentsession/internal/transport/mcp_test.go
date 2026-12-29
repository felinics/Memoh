package transport_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"
	"time"
	"uuid"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type stubMCPService struct {
	lastActor   mcppub.Actor
	lastTarget  mcppub.Target
	lastCreate  mcppub.CreateInput
	lastCall    mcppub.CallToolInput
	lastScope   mcppub.OwnerScope
	lastEnabled bool
	server      mcppub.Server
	tools       []mcppub.Tool
}

func (s *stubMCPService) ListServers(_ context.Context, p mcppub.ListParams) ([]mcppub.Server, error) {
	s.lastActor = p.Actor
	return []mcppub.Server{s.server}, nil
}

func (s *stubMCPService) GetServer(_ context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.ServerDetail, error) {
	s.lastActor = actor
	s.lastTarget = target
	return mcppub.ServerDetail{Server: s.server, Tools: s.tools}, nil
}

func (s *stubMCPService) CreateServer(_ context.Context, in mcppub.CreateInput) (mcppub.ServerDetail, error) {
	s.lastActor = in.Actor
	s.lastCreate = in
	return mcppub.ServerDetail{Server: s.server, Tools: s.tools}, nil
}

func (s *stubMCPService) UpdateServer(_ context.Context, in mcppub.UpdateInput) (mcppub.Server, error) {
	s.lastActor = in.Actor
	s.lastTarget = in.Target
	return s.server, nil
}

func (s *stubMCPService) DeleteServer(_ context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.Server, error) {
	s.lastActor = actor
	s.lastTarget = target
	return s.server, nil
}

func (s *stubMCPService) SetEnabled(_ context.Context, actor mcppub.Actor, target mcppub.Target, enabled bool) (mcppub.Server, error) {
	s.lastActor = actor
	s.lastTarget = target
	s.lastEnabled = enabled
	return s.server, nil
}

func (s *stubMCPService) Reconnect(_ context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.ServerDetail, error) {
	s.lastActor = actor
	s.lastTarget = target
	return mcppub.ServerDetail{Server: s.server, Tools: s.tools}, nil
}

func (s *stubMCPService) TransferScope(_ context.Context, actor mcppub.Actor, target mcppub.Target, targetScope mcppub.OwnerScope) (mcppub.Server, error) {
	s.lastActor = actor
	s.lastTarget = target
	s.lastScope = targetScope
	return s.server, nil
}

func (s *stubMCPService) CallTool(_ context.Context, in mcppub.CallToolInput) (mcppub.CallToolResult, error) {
	s.lastActor = in.Actor
	s.lastCall = in
	return mcppub.CallToolResult{
		ServerID:   s.server.ID,
		ServerName: s.server.Name,
		ToolName:   in.ToolName,
		Content:    jsontext.Value(`[{"type":"text","text":"ok"}]`),
	}, nil
}

func TestMCPHandlerActorMappingAndRPCs(t *testing.T) {
	t.Parallel()
	tenantID, userID := uuid.NewV7(), uuid.NewV7()
	now := time.Date(2026, time.December, 29, 16, 0, 0, 0, time.UTC)
	srvID := mcppub.NewServerID()
	stub := &stubMCPService{
		server: mcppub.Server{
			ID:          srvID,
			TenantID:    tenantID,
			OwnerScope:  mcppub.OwnerScopeTenant,
			Name:        "github",
			Description: "GitHub MCP",
			Transport:   mcppub.TransportStreamableHTTP,
			StreamableHTTP: &mcppub.StreamableHTTPConfig{
				URL:            "https://mcp.github.example/mcp",
				HeaderNames:    []string{"X-Test"},
				HasBearerToken: true,
			},
			Enabled:   true,
			Status:    mcppub.ServerStatusHealthy,
			ToolCount: 1,
			CreatedAt: now,
			UpdatedAt: now,
		},
		tools: []mcppub.Tool{{
			Name:        "list_issues",
			Description: "List issues",
			InputSchema: jsontext.Value(`{"type":"object"}`),
		}},
	}
	h := transport.NewMCPHandler(stub)

	memberCtx := authctxtest.WithCustomer(t.Context(), userID, tenantID, public.PermChatUse)
	adminCtx := authctxtest.WithCustomer(t.Context(), userID, tenantID, public.PermChatUse, public.PermProvidersWrite)
	tenantKeyCtx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.PermChatUse, public.PermProvidersWrite)

	listResp, err := h.ListMcpServers(memberCtx, &v1.ListMcpServersRequest{})
	if err != nil || len(listResp.GetItems()) != 1 || stub.lastActor.CanWriteTenant || stub.lastActor.UserID != userID {
		t.Fatalf("member ListMcpServers mismatch: resp=%+v actor=%+v err=%v", listResp, stub.lastActor, err)
	}

	bearer := "tok"
	createResp, err := h.CreateMcpServer(adminCtx, &v1.CreateMcpServerRequest{
		Name:       "github",
		OwnerScope: v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT,
		TransportConfig: &v1.CreateMcpServerRequest_StreamableHttp{
			StreamableHttp: &v1.McpStreamableHttpInput{
				Url:         "https://mcp.github.example/mcp",
				BearerToken: &bearer,
			},
		},
	})
	if err != nil || !stub.lastActor.CanWriteTenant || createResp.GetServer().GetName() != "github" || len(createResp.GetTools()) != 1 {
		t.Fatalf("admin CreateMcpServer mismatch: resp=%+v actor=%+v err=%v", createResp, stub.lastActor, err)
	}

	if _, err = h.TransferMcpServerScope(tenantKeyCtx, &v1.TransferMcpServerScopeRequest{
		Target:      &v1.McpServerSelector{Name: "github"},
		TargetScope: v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT,
	}); err != nil || stub.lastActor.UserID != uuid.Nil() || !stub.lastActor.CanWriteTenant || stub.lastScope != mcppub.OwnerScopeTenant {
		t.Fatalf("tenantKey TransferMcpServerScope mismatch: actor=%+v scope=%q err=%v", stub.lastActor, stub.lastScope, err)
	}

	callResp, err := h.CallMcpTool(memberCtx, &v1.CallMcpToolRequest{
		Target:        &v1.McpServerSelector{Name: "github"},
		ToolName:      "list_issues",
		ArgumentsJson: `{"repo":"ragdoll"}`,
	})
	if err != nil || callResp.GetToolName() != "list_issues" || callResp.GetContentJson() != `[{"type":"text","text":"ok"}]` {
		t.Fatalf("CallMcpTool mismatch: resp=%+v err=%v", callResp, err)
	}
}

func TestMCPHandlerWritePermissions(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	member := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermChatUse, public.PermProvidersRead)
	key := authctxtest.WithMachine(t.Context(), uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.PermChatUse)
	stub := &stubMCPService{}
	h := transport.NewMCPHandler(stub)
	team := &v1.McpServerSelector{Name: "shared", OwnerScope: v1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT}
	personal := &v1.McpServerSelector{Name: "private", OwnerScope: v1.McpOwnerScope_MCP_OWNER_SCOPE_USER}
	checkDenied := func(op string, err error) {
		t.Helper()
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindPermissionDenied || ae.Code != mcppub.CodeForbidden || stub.lastActor != (mcppub.Actor{}) {
			t.Fatalf("%s: expected rejection before dispatch, actor=%+v err=%v", op, stub.lastActor, err)
		}
	}
	req := &v1.CreateMcpServerRequest{
		Name:       "shared",
		OwnerScope: team.GetOwnerScope(),
		TransportConfig: &v1.CreateMcpServerRequest_StreamableHttp{
			StreamableHttp: &v1.McpStreamableHttpInput{Url: "https://example.com/mcp"},
		},
	}
	_, err := h.CreateMcpServer(member, req)
	checkDenied("create", err)
	_, err = h.UpdateMcpServer(member, &v1.UpdateMcpServerRequest{Target: team})
	checkDenied("update", err)
	_, err = h.DeleteMcpServer(member, &v1.DeleteMcpServerRequest{Target: team})
	checkDenied("delete", err)
	_, err = h.SetMcpServerEnabled(member, &v1.SetMcpServerEnabledRequest{Target: team})
	checkDenied("set enabled", err)
	_, err = h.ReconnectMcpServer(member, &v1.ReconnectMcpServerRequest{Target: team})
	checkDenied("reconnect", err)
	_, err = h.TransferMcpServerScope(member, &v1.TransferMcpServerScopeRequest{Target: personal, TargetScope: team.GetOwnerScope()})
	checkDenied("transfer", err)
	req.OwnerScope = v1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED
	_, err = h.CreateMcpServer(key, req)
	checkDenied("implicit team create", err)
	_, err = h.CreateMcpServer(member, req)
	if err != nil || stub.lastActor.CanWriteTenant || stub.lastActor.UserID == uuid.Nil() {
		t.Fatalf("personal create: actor=%+v err=%v", stub.lastActor, err)
	}
}
