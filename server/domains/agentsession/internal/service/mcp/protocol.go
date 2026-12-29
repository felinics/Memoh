// Package mcp implements MCP server management, Streamable HTTP and Workspace Stdio
// JSON-RPC 2.0 protocol clients, tool discovery caching, and on-demand tool execution.
package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
)

const (
	jsonRPCVersion     = "2.0"
	mcpProtocolVersion = "2025-03-26"
	mcpClientName      = "memoh"
	mcpClientVersion   = "2.0"
	maxListToolPages   = 32
	maxListedTools     = 512
	maxMCPBodyBytes    = 4 << 20
	maxResponseFrames  = 1024
)

var (
	errInvalidFrame = errors.New("mcp: invalid JSON-RPC response")
	errResponseSize = errors.New("mcp: response exceeds byte limit")
	errFrameLimit   = errors.New("mcp: response exceeds frame limit")
)

// A client owns a single sequential handshake and operation. Zero is reserved
// for notifications and omitted on the wire.
type rpcClient struct {
	nextID       int64
	exchange     func(context.Context, []byte, int64, *responseBudget) (jsontext.Value, error)
	closeSession func(context.Context)
}

// All pages of one tools/list share a budget, including intervening notifications.
type responseBudget struct {
	bytes  int
	frames int
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitzero"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitzero"`
}

type jsonRPCResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Method  jsontext.Value `json:"method"`
	Params  jsontext.Value `json:"params"`
	Result  jsontext.Value `json:"result"`
	Error   jsontext.Value `json:"error"`
}

type implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    struct{}       `json:"capabilities"`
	ClientInfo      implementation `json:"clientInfo"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	ServerInfo      implementation `json:"serverInfo"`
	Capabilities    struct {
		Tools jsontext.Value `json:"tools"`
	} `json:"capabilities"`
	Instructions string `json:"instructions"`
}

type listToolsParams struct {
	Cursor string `json:"cursor"`
}

type wireTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  jsontext.Value `json:"inputSchema"`
	OutputSchema jsontext.Value `json:"outputSchema"`
}

type listToolsResult struct {
	Tools      jsontext.Value `json:"tools"`
	NextCursor string         `json:"nextCursor"`
}

type callToolParams struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
}

type wireCallToolResult struct {
	Content           jsontext.Value `json:"content"`
	StructuredContent jsontext.Value `json:"structuredContent"`
	IsError           bool           `json:"isError"`
}

// DiscoveryResult holds the server instructions and discovered tools from one MCP handshake.
type DiscoveryResult struct {
	Instructions string
	Tools        []mcppub.Tool
}

func (c *rpcClient) discover(ctx context.Context) (DiscoveryResult, error) {
	if c.closeSession != nil {
		defer c.closeSession(ctx)
	}
	initRes, err := c.initialize(ctx)
	if err != nil {
		return DiscoveryResult{}, err
	}
	tools, err := c.listAllTools(ctx)
	if err != nil {
		return DiscoveryResult{}, err
	}
	return DiscoveryResult{
		Instructions: strings.TrimSpace(initRes.Instructions),
		Tools:        domain.NormalizeMCPTools(tools),
	}, nil
}

func (c *rpcClient) callTool(
	ctx context.Context,
	serverID mcppub.ServerID,
	serverName, toolName string,
	argsJSON jsontext.Value,
) (mcppub.CallToolResult, error) {
	if c.closeSession != nil {
		defer c.closeSession(ctx)
	}
	if _, err := c.initialize(ctx); err != nil {
		return mcppub.CallToolResult{}, err
	}
	params := callToolParams{Name: toolName, Arguments: argsJSON}
	raw, err := c.call(ctx, "tools/call", params, &responseBudget{})
	if err != nil {
		return mcppub.CallToolResult{}, err
	}
	var wire wireCallToolResult
	if json.Unmarshal(raw, &wire) != nil || wire.Content.Kind() != '[' ||
		(wire.StructuredContent != nil && wire.StructuredContent.Kind() != '{') {
		return mcppub.CallToolResult{}, errors.New("mcp: invalid tools/call result")
	}
	return mcppub.CallToolResult{
		ServerID:          serverID,
		ServerName:        serverName,
		ToolName:          toolName,
		IsError:           wire.IsError,
		Content:           wire.Content,
		StructuredContent: wire.StructuredContent,
	}, nil
}

func (c *rpcClient) initialize(ctx context.Context) (initializeResult, error) {
	params := initializeParams{
		ProtocolVersion: mcpProtocolVersion,
		ClientInfo:      implementation{Name: mcpClientName, Version: mcpClientVersion},
	}
	raw, err := c.call(ctx, "initialize", params, &responseBudget{})
	if err != nil {
		return initializeResult{}, err
	}
	var res initializeResult
	if json.Unmarshal(raw, &res) != nil || res.ProtocolVersion != mcpProtocolVersion ||
		strings.TrimSpace(res.ServerInfo.Name) == "" || strings.TrimSpace(res.ServerInfo.Version) == "" ||
		res.Capabilities.Tools.Kind() != '{' {
		return initializeResult{}, errors.New("mcp: incompatible initialize result")
	}
	_, err = c.send(ctx, jsonRPCRequest{Method: "notifications/initialized"}, nil)
	return res, err
}

func (c *rpcClient) listAllTools(ctx context.Context) ([]mcppub.Tool, error) {
	var (
		budget responseBudget
		all    []mcppub.Tool
		params any
	)
	seen := make(map[string]bool)
	for range maxListToolPages {
		raw, err := c.call(ctx, "tools/list", params, &budget)
		if err != nil {
			return nil, err
		}
		var page listToolsResult
		if json.Unmarshal(raw, &page) != nil || page.Tools.Kind() != '[' {
			return nil, errors.New("mcp: invalid tools/list result")
		}
		all, err = appendTools(all, page.Tools)
		if err != nil {
			return nil, err
		}
		if page.NextCursor == "" {
			return all, nil
		}
		if seen[page.NextCursor] {
			return nil, errors.New("mcp: repeated tools/list cursor")
		}
		seen[page.NextCursor] = true
		params = listToolsParams{Cursor: page.NextCursor}
	}
	return nil, errors.New("mcp: tools/list exceeds page limit")
}

// Enforce the catalog limit before allocating a slice for an untrusted array.
func appendTools(tools []mcppub.Tool, raw jsontext.Value) ([]mcppub.Tool, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.ReadToken(); err != nil {
		return nil, errors.New("mcp: invalid tools array")
	}
	for dec.PeekKind() != ']' {
		if len(tools) >= maxListedTools {
			return nil, errors.New("mcp: tool count exceeds limit")
		}
		var tool wireTool
		if json.UnmarshalDecode(dec, &tool) != nil || strings.TrimSpace(tool.Name) == "" ||
			tool.InputSchema.Kind() != '{' || (tool.OutputSchema != nil && tool.OutputSchema.Kind() != '{') {
			return nil, errors.New("mcp: invalid tool definition")
		}
		tools = append(tools, mcppub.Tool(tool))
	}
	return tools, nil
}

func (c *rpcClient) call(ctx context.Context, method string, params any, budget *responseBudget) (jsontext.Value, error) {
	c.nextID++
	return c.send(ctx, jsonRPCRequest{ID: c.nextID, Method: method, Params: params}, budget)
}

func (c *rpcClient) send(ctx context.Context, req jsonRPCRequest, budget *responseBudget) (jsontext.Value, error) {
	req.JSONRPC = jsonRPCVersion
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > maxMCPBodyBytes {
		return nil, errors.New("mcp: invalid or oversized request")
	}
	return c.exchange(ctx, payload, req.ID, budget)
}

// A nil result without an error denotes a notification, never a response.
// Errors cross the persistence boundary; never include peer-provided text.
func decodeRPCFrame(body []byte, wantID int64) (jsontext.Value, error) {
	var resp jsonRPCResponse
	if json.Unmarshal(body, &resp, json.RejectUnknownMembers(true)) != nil || resp.JSONRPC != jsonRPCVersion {
		return nil, errInvalidFrame
	}
	if resp.Method != nil {
		return nil, validateNotification(resp)
	}
	var id int64
	if resp.ID.Kind() != '0' || json.Unmarshal(resp.ID, &id) != nil || id != wantID ||
		resp.Params != nil || (resp.Result == nil) == (resp.Error == nil) {
		return nil, errInvalidFrame
	}
	if resp.Error != nil {
		return nil, decodeRPCError(resp.Error)
	}
	if resp.Result.Kind() != '{' {
		return nil, errInvalidFrame
	}
	return resp.Result, nil
}

func validateNotification(resp jsonRPCResponse) error {
	var method string
	if resp.ID != nil || resp.Result != nil || resp.Error != nil ||
		json.Unmarshal(resp.Method, &method) != nil || strings.TrimSpace(method) == "" ||
		(resp.Params != nil && resp.Params.Kind() != '{') {
		return errInvalidFrame
	}
	return nil
}

func decodeRPCError(raw jsontext.Value) error {
	var failure struct {
		Code    *int64         `json:"code"`
		Message *string        `json:"message"`
		Data    jsontext.Value `json:"data"`
	}
	if json.Unmarshal(raw, &failure, json.RejectUnknownMembers(true)) != nil || failure.Code == nil || failure.Message == nil {
		return errInvalidFrame
	}
	return errors.New("mcp: upstream JSON-RPC error")
}
