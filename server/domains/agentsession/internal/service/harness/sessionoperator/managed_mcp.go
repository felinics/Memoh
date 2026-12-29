package sessionoperator

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	mcp "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	managedMCPList          = "mcp list"
	managedMCPStatus        = "mcp status"
	managedMCPAdd           = "mcp add"
	managedMCPRemove        = "mcp remove"
	managedMCPEnable        = "mcp enable"
	managedMCPDisable       = "mcp disable"
	managedMCPReconnect     = "mcp reconnect"
	managedMCPTransferScope = "mcp transfer-scope"
	managedMCPToolHelp      = "mcp tool help"
	managedMCPToolCall      = "mcp tool call"
)

// Managed output is visible to terminal viewers. Never serialize the provider
// configuration, endpoint, command line, or credentials into these receipts.
type managedMCPServer struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	OwnerScope mcp.OwnerScope   `json:"owner_scope"`
	Transport  mcp.Transport    `json:"transport"`
	Enabled    bool             `json:"enabled"`
	Status     mcp.ServerStatus `json:"status"`
	ToolCount  int32            `json:"tool_count"`
	ReadOnly   bool             `json:"read_only"`
}

type managedMCPTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitzero"`
}

// WithManagedMCP connects execution-scoped commands to the MCP registry.
func (s *Operator) WithManagedMCP(svc mcp.Service) *Operator {
	s.mcp = svc
	return s
}

// ListManagedMCPNames supplies the dynamic portion of the terminal directory.
func (s *Operator) ListManagedMCPNames(ctx context.Context, caller op.ManagedAskCaller) ([]string, error) {
	if s.mcp == nil || !managedToolCredential(ctx, caller, managedMCPList) {
		return nil, managedAskDenied()
	}
	items, err := s.mcp.ListServers(ctx, mcp.ListParams{
		Actor: mcp.Actor{TenantID: caller.TenantID, UserID: caller.ActorID}, Enabled: new(true),
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (s *Operator) managedMCP(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	if s.mcp == nil {
		return nil, managedAskDenied()
	}
	actor := mcp.Actor{TenantID: caller.TenantID, UserID: caller.ActorID, CanWriteTenant: req.CanWriteTenant}
	target := mcp.Target{Name: req.MCPServer, OwnerScope: mcp.OwnerScope(req.MCPScope)}
	if id, err := mcp.ParseServerID(req.MCPServer); err == nil {
		target.ServerID, target.Name = id, ""
	}
	switch req.Path {
	case managedMCPList:
		return s.managedMCPList(ctx, mcp.ListParams{Actor: actor, OwnerScope: target.OwnerScope, Enabled: req.Enabled})
	case managedMCPStatus, managedMCPToolHelp:
		detail, err := s.mcp.GetServer(ctx, actor, target)
		if err != nil {
			return nil, err
		}
		return mcpCatalog(detail, req.MCPTool)
	case managedMCPToolCall:
		return s.managedMCPCall(ctx, mcp.CallToolInput{Actor: actor, Target: target, ToolName: req.MCPTool, ArgumentsJSON: jsontext.Value(req.Message)})
	case managedMCPAdd:
		return s.managedMCPAdd(ctx, actor, req)
	case managedMCPRemove:
		return mcpReceipt(s.mcp.DeleteServer(ctx, actor, target))
	case managedMCPEnable, managedMCPDisable:
		return mcpReceipt(s.mcp.SetEnabled(ctx, actor, target, req.Path == managedMCPEnable))
	case managedMCPReconnect:
		detail, err := s.mcp.Reconnect(ctx, actor, target)
		return mcpReceipt(detail.Server, err)
	case managedMCPTransferScope:
		return mcpReceipt(s.mcp.TransferScope(ctx, actor, target, mcp.OwnerScope(req.MCPTargetScope)))
	default:
		return nil, managedAskDenied()
	}
}

func (s *Operator) managedMCPList(ctx context.Context, params mcp.ListParams) ([]byte, error) {
	items, err := s.mcp.ListServers(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]managedMCPServer, 0, len(items))
	for _, item := range items {
		out = append(out, mcpSummary(item))
	}
	return json.Marshal(struct {
		Items []managedMCPServer `json:"items"`
	}{out})
}

func (s *Operator) managedMCPCall(ctx context.Context, in mcp.CallToolInput) ([]byte, error) {
	result, err := s.mcp.CallTool(ctx, in)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Server            string         `json:"server"`
		Tool              string         `json:"tool"`
		IsError           bool           `json:"is_error"`
		Content           jsontext.Value `json:"content"`
		StructuredContent jsontext.Value `json:"structured_content,omitzero"`
	}{result.ServerName, result.ToolName, result.IsError, result.Content, result.StructuredContent})
}

func (s *Operator) managedMCPAdd(ctx context.Context, actor mcp.Actor, req op.ManagedRequest) ([]byte, error) {
	in := mcp.CreateInput{
		Actor: actor, Name: req.MCPServer, Description: req.Description,
		OwnerScope: mcp.OwnerScope(req.MCPScope), Enabled: new(!req.MCPDisabled),
	}
	if req.MCPURL != "" {
		headers, err := parseKeyValuePairs(req.MCPHeaders, "header")
		if err != nil {
			return nil, err
		}
		in.StreamableHTTP = &mcp.StreamableHTTPInput{URL: req.MCPURL, BearerToken: &req.MCPBearer, Headers: headers}
	} else {
		env, err := parseKeyValuePairs(req.MCPEnvVars, "env_var")
		if err != nil {
			return nil, err
		}
		in.Stdio = &mcp.StdioInput{WorkspaceID: req.Env, Command: req.Command, Args: req.Args, WorkingDirectory: req.Cwd, Env: env}
	}
	detail, err := s.mcp.CreateServer(ctx, in)
	return mcpReceipt(detail.Server, err)
}

func mcpSummary(srv mcp.Server) managedMCPServer {
	return managedMCPServer{
		ID: srv.ID.String(), Name: srv.Name, OwnerScope: srv.OwnerScope,
		ReadOnly: srv.ReadOnly, Transport: srv.Transport, Enabled: srv.Enabled, Status: srv.Status, ToolCount: srv.ToolCount,
	}
}

func mcpReceipt(srv mcp.Server, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	return json.Marshal(mcpSummary(srv))
}

func mcpCatalog(detail mcp.ServerDetail, name string) ([]byte, error) {
	if name != "" {
		for _, tool := range detail.Tools {
			if tool.Name == name {
				return json.Marshal(tool)
			}
		}
		return nil, apperr.New(apperr.KindNotFound, mcp.CodeToolNotFound, "tool not found on MCP server")
	}
	out := struct {
		Server managedMCPServer `json:"server"`
		Tools  []managedMCPTool `json:"tools"`
	}{Server: mcpSummary(detail.Server)}
	for _, tool := range detail.Tools {
		description := []rune(tool.Description)
		out.Tools = append(out.Tools, managedMCPTool{tool.Name, string(description[:min(160, len(description))])})
	}
	data, err := json.Marshal(out)
	if len(data) < toolipc.MaxStream {
		return data, err
	}
	for i := range out.Tools {
		out.Tools[i].Description = ""
	}
	return json.Marshal(out)
}

func parseKeyValuePairs(pairs []string, field string) (map[string]string, error) {
	out := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, apperr.FieldError(mcp.CodeInvalidInput, "expected KEY=VALUE pair", field, apperr.ViolationInvalidFormat, "must use KEY=VALUE format")
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}
