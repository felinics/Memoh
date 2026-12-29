package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type fakeStdioBridge struct {
	mu      sync.Mutex
	lastReq public.ACPOpenRequest
	sess    *fakeStdioSession
}

type fakeStdioSession struct {
	mu     sync.Mutex
	out    chan string
	closed bool
}

func TestStreamableHTTPClientJSONAndSSE(t *testing.T) {
	t.Parallel()

	for _, sse := range []bool{false, true} {
		name := "json"
		if sse {
			name = "sse"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var (
				mu             sync.Mutex
				gotSessionIDs  []string
				gotMethods     []string
				closedSessions int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				if r.Header.Get("Authorization") != "Bearer tok_secret" || r.Header.Get("X-Custom-Key") != "val_secret" ||
					r.Header.Get(headerMCPProtocolVersion) != mcpProtocolVersion {
					t.Errorf("missing credentials or protocol header on %s", r.Method)
				}
				sid := r.Header.Get(headerMCPSessionID)
				if sid != "" {
					gotSessionIDs = append(gotSessionIDs, sid)
				}
				mu.Unlock()

				if r.Method == http.MethodDelete {
					mu.Lock()
					if sid == "sess-123" {
						closedSessions++
					}
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				}

				body, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var req struct {
					ID     any            `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err = json.Unmarshal(body, &req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				gotMethods = append(gotMethods, req.Method)
				mu.Unlock()

				if req.Method == "notifications/initialized" {
					w.WriteHeader(http.StatusAccepted)
					return
				}

				var result any
				switch req.Method {
				case "initialize":
					w.Header().Set(headerMCPSessionID, "sess-123")
					result = map[string]any{
						"protocolVersion": mcpProtocolVersion,
						"serverInfo":      map[string]string{"name": "github", "version": "1"},
						"instructions":    "Use GitHub tools carefully.",
						"capabilities":    map[string]any{"tools": map[string]any{}},
					}
				case "tools/list":
					cursor, _ := req.Params["cursor"].(string)
					if cursor == "" {
						result = map[string]any{
							"tools": []map[string]any{
								{
									"name":        "list_issues",
									"description": "List repository issues",
									"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"repo": map[string]any{"type": "string"}}},
								},
							},
							"nextCursor": "page-2",
						}
					} else {
						result = map[string]any{
							"tools": []map[string]any{
								{
									"name":        "create_issue",
									"description": "Create an issue",
									"inputSchema": map[string]any{"type": "object"},
								},
							},
						}
					}
				case "tools/call":
					toolName, _ := req.Params["name"].(string)
					result = map[string]any{
						"content":           []map[string]any{{"type": "text", "text": "called " + toolName}},
						"structuredContent": map[string]any{"ok": true},
						"isError":           false,
					}
				default:
					http.Error(w, "unknown method", http.StatusBadRequest)
					return
				}

				respBytes, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  result,
				})
				if err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if sse {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, ": keepalive\n\nevent: message\ndata: %s\n\n", string(respBytes))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(respBytes)
			}))
			t.Cleanup(srv.Close)

			secrets := domain.MCPSecrets{
				BearerToken: "tok_secret",
				Headers:     map[string]string{"X-Custom-Key": "val_secret"},
			}
			// Reject loopback when allowInsecure=false (SSRF guard).
			if _, err := newStreamableHTTPClient(srv.Client(), srv.URL, secrets, false); err == nil {
				t.Fatal("expected loopback URL to be rejected when allowInsecure=false")
			}

			client, err := newStreamableHTTPClient(srv.Client(), srv.URL, secrets, true)
			if err != nil {
				t.Fatalf("newStreamableHTTPClient: %v", err)
			}
			disc, err := client.discover(t.Context())
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if disc.Instructions != "Use GitHub tools carefully." {
				t.Fatal("unexpected server instructions")
			}
			if len(disc.Tools) != 2 || disc.Tools[0].Name != "create_issue" || disc.Tools[1].Name != "list_issues" {
				t.Fatal("unexpected discovered tools")
			}

			callClient, err := newStreamableHTTPClient(srv.Client(), srv.URL, secrets, true)
			if err != nil {
				t.Fatalf("newStreamableHTTPClient(call): %v", err)
			}
			res, err := callClient.callTool(t.Context(), mcppub.NewServerID(), "github", "list_issues", jsontext.Value(`{"repo":"memoh"}`))
			if err != nil {
				t.Fatalf("callTool: %v", err)
			}
			if res.IsError || !strings.Contains(string(res.Content), "called list_issues") || !strings.Contains(string(res.StructuredContent), `"ok":true`) {
				t.Fatal("unexpected call result")
			}

			mu.Lock()
			defer mu.Unlock()
			want := []string{"initialize", "notifications/initialized", "tools/list", "tools/list", "initialize", "notifications/initialized", "tools/call"}
			if !slices.Equal(gotMethods, want) {
				t.Fatalf("unexpected request sequence: %v", gotMethods)
			}
			if closedSessions != 2 || len(gotSessionIDs) != len(want) {
				t.Fatalf("expected session propagation and two DELETEs, session headers=%d closed=%d", len(gotSessionIDs), closedSessions)
			}
		})
	}
}

func (b *fakeStdioBridge) OpenACP(_ context.Context, req public.ACPOpenRequest) (public.ACPSession, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastReq = req
	s := &fakeStdioSession{out: make(chan string, 16)}
	b.sess = s
	return s, nil
}

func (s *fakeStdioSession) SendLine(_ context.Context, line string) error {
	var req struct {
		ID     *int64         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return err
	}
	if req.ID == nil {
		return nil
	}
	// Emit a stray non-matching notification before every response to verify skipping.
	s.out <- `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`
	var res any
	switch req.Method {
	case "initialize":
		res = map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"serverInfo":      map[string]string{"name": "memory", "version": "1"},
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"instructions":    "Local stdio server",
		}
	case "tools/list":
		res = map[string]any{
			"tools": []map[string]any{
				{"name": "run_query", "description": "Execute query", "inputSchema": map[string]any{"type": "object"}},
			},
		}
	case "tools/call":
		res = map[string]any{
			"content": []map[string]any{{"type": "text", "text": "ok-stdio"}},
		}
	default:
		return errors.New("unexpected method: " + req.Method)
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": res})
	if err != nil {
		return err
	}
	s.out <- string(raw)
	return nil
}

func (s *fakeStdioSession) RecvLine(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case line := <-s.out:
		return line, nil
	}
}

func (s *fakeStdioSession) Close(_ context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func TestWorkspaceStdioClientDiscoverAndCall(t *testing.T) {
	t.Parallel()
	bridge := &fakeStdioBridge{}
	wsID := workspace.NewWorkspaceID()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	cfg := domain.StoredMCPConfig{
		WorkspaceID:      wsID.String(),
		Command:          `npx -y "@modelcontextprotocol/server-memory"`,
		WorkingDirectory: "/repo",
	}
	secrets := domain.MCPSecrets{
		StdioEnv: map[string]string{"B_VAR": "2", "A_VAR": "1"},
	}

	client, err := openWorkspaceStdioClient(t.Context(), bridge, tenantID, actorID, cfg, secrets)
	if err != nil {
		t.Fatalf("openWorkspaceStdioClient: %v", err)
	}
	disc, err := client.discover(t.Context())
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	client.close(t.Context())

	if bridge.lastReq.Command != "npx" || len(bridge.lastReq.Args) != 2 || bridge.lastReq.Args[0] != "-y" || bridge.lastReq.Args[1] != "@modelcontextprotocol/server-memory" {
		t.Fatal("unexpected parsed command or arguments")
	}
	if len(bridge.lastReq.Env) != 2 || bridge.lastReq.Env[0] != "A_VAR=1" || bridge.lastReq.Env[1] != "B_VAR=2" {
		t.Fatal("unexpected sorted environment")
	}
	if disc.Instructions != "Local stdio server" || len(disc.Tools) != 1 || disc.Tools[0].Name != "run_query" {
		t.Fatal("unexpected stdio discovery")
	}
	if !bridge.sess.closed {
		t.Fatal("expected stdio session to be closed")
	}

	callClient, err := openWorkspaceStdioClient(t.Context(), bridge, tenantID, actorID, cfg, secrets)
	if err != nil {
		t.Fatalf("openWorkspaceStdioClient(call): %v", err)
	}
	defer callClient.close(t.Context())
	res, err := callClient.callTool(t.Context(), mcppub.NewServerID(), "memory", "run_query", jsontext.Value(`{}`))
	if err != nil {
		t.Fatalf("stdio callTool: %v", err)
	}
	if res.IsError || !strings.Contains(string(res.Content), "ok-stdio") {
		t.Fatal("unexpected stdio call result")
	}
}

func TestResolveWriteOwnerAndPermissions(t *testing.T) {
	t.Parallel()
	tenantID, userID := uuid.NewV7(), uuid.NewV7()
	member := mcppub.Actor{TenantID: tenantID, UserID: userID, CanWriteTenant: false}
	admin := mcppub.Actor{TenantID: tenantID, UserID: userID, CanWriteTenant: true}
	apiKey := mcppub.Actor{TenantID: tenantID, CanWriteTenant: true}

	scope, owner, err := resolveWriteOwner(member, "")
	if err != nil || scope != mcppub.OwnerScopeUser || owner == nil || *owner != userID {
		t.Fatalf("member default scope = (%q, %v, %v)", scope, owner, err)
	}
	if _, _, err = resolveWriteOwner(member, mcppub.OwnerScopeTenant); err == nil {
		t.Fatal("expected member tenant write to be denied")
	}
	scope, owner, err = resolveWriteOwner(admin, mcppub.OwnerScopeTenant)
	if err != nil || scope != mcppub.OwnerScopeTenant || owner != nil {
		t.Fatalf("admin tenant scope = (%q, %v, %v)", scope, owner, err)
	}
	scope, owner, err = resolveWriteOwner(apiKey, "")
	if err != nil || scope != mcppub.OwnerScopeTenant || owner != nil {
		t.Fatalf("apiKey default scope = (%q, %v, %v)", scope, owner, err)
	}
	if _, _, err = resolveWriteOwner(apiKey, mcppub.OwnerScopeUser); err == nil {
		t.Fatal("expected apiKey personal scope to be denied")
	}
}

func TestRPCRejectsInvalidResponses(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"id":1,"result":{}}`,
		`{"jsonrpc":"1.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":"1","result":{}}`,
		`{"jsonrpc":"2.0","id":2,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`,
		`{"jsonrpc":"2.0","id":1,"result":null}`,
		`{"jsonrpc":"2.0","id":1,"result":{},"error":null}`,
		`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":1,"message":"sensitive"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"message":"sensitive"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"sensitive","data":"sensitive"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{}} sensitive`,
		`{"jsonrpc":"2.0","method":"notifications/progress"}`,
	} {
		result, err := readJSONResponse(strings.NewReader(body), 1, &responseBudget{})
		if err == nil || result != nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("invalid or failed JSON-RPC response was accepted or leaked data")
		}
	}
}

func TestInitializeFailureClosesAuthenticatedSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		result string
	}{
		{"wrong-version", 200, `{"protocolVersion":"other","serverInfo":{"name":"n","version":"1"},"capabilities":{"tools":{}}}`},
		{"missing-server", 200, `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}}}`},
		{"no-tools", 200, `{"protocolVersion":"2025-03-26","serverInfo":{"name":"n","version":"1"},"capabilities":{}}`},
		{"bad-payload", 200, `{"sensitive":`},
		{"bad-status", 403, `"sensitive"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var methods []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				methods = append(methods, r.Method)
				mu.Unlock()
				if r.Method == http.MethodDelete {
					if r.Header.Get("Authorization") != "Custom token" || r.Header.Get(headerMCPSessionID) != "active" {
						t.Error("unauthenticated session deletion")
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(headerMCPSessionID, "active")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, tc.result)
			}))
			t.Cleanup(srv.Close)
			secrets := domain.MCPSecrets{BearerToken: "ignored", Headers: map[string]string{"Authorization": "Custom token"}}
			client, err := newStreamableHTTPClient(srv.Client(), srv.URL, secrets, true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.discover(t.Context())
			if err == nil || strings.Contains(err.Error(), "sensitive") {
				t.Fatal("failed initialization was accepted or leaked data")
			}
			want := []string{http.MethodPost}
			if tc.status == http.StatusOK {
				want = append(want, http.MethodDelete)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(methods, want) {
				t.Fatalf("requests after failed initialization: %v", methods)
			}
		})
	}
}

func TestSSEFramingAndLimits(t *testing.T) {
	t.Parallel()
	const (
		reply  = "data: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":1,\"result\":{}}\r\n\r\n"
		notice = "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"
	)
	stream := notice + reply
	budget := responseBudget{bytes: maxMCPBodyBytes - len(stream)}
	got, err := parseSSERPCResponse(strings.NewReader(stream), 1, &budget)
	if err != nil || string(got) != "{}" || budget.bytes != maxMCPBodyBytes {
		t.Fatal("expected a complete multiline event at the exact byte limit")
	}
	for _, invalid := range []string{
		strings.TrimSuffix(reply, "\r\n"),
		"data: sensitive\n\n" + reply,
		strings.Repeat(notice, maxResponseFrames) + reply,
		":" + strings.Repeat(" ", maxMCPBodyBytes-len(reply)-2) + "\n\n" + reply,
	} {
		_, parseErr := parseSSERPCResponse(strings.NewReader(invalid), 1, &responseBudget{})
		if parseErr == nil || strings.Contains(parseErr.Error(), "sensitive") {
			t.Fatal("invalid or oversized SSE stream was accepted or leaked data")
		}
	}
}

func TestStdioFramingAndLimits(t *testing.T) {
	t.Parallel()
	const notice = `{"jsonrpc":"2.0","method":"notifications/progress"}`
	for _, frames := range [][]string{
		{"sensitive"},
		{strings.Repeat(" ", maxMCPBodyBytes) + notice},
		{notice, strings.Repeat(" ", maxMCPBodyBytes-len(notice)) + notice},
		slices.Repeat([]string{notice}, maxResponseFrames),
	} {
		session := &fakeStdioSession{out: make(chan string, len(frames)+2)}
		for _, frame := range frames {
			session.out <- frame
		}
		client := &stdioClient{sess: session}
		_, err := client.sendLine(t.Context(), []byte(`{"id":1,"method":"initialize"}`), 1, &responseBudget{})
		if err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("invalid or oversized stdio stream was accepted or leaked data")
		}
	}
}

func TestListToolsRejectsPartialDiscovery(t *testing.T) {
	t.Parallel()
	const first = `{"tools":[{"name":"ok","inputSchema":{}}],"nextCursor":"next"}`
	for _, tc := range []struct {
		name string
		page func(int64) string
	}{
		{"loop", func(int64) string { return first }},
		{"pages", func(id int64) string { return fmt.Sprintf(`{"tools":[],"nextCursor":"%d"}`, id) }},
		{"bytes", func(int64) string { return strings.Repeat(" ", maxMCPBodyBytes-64) + `{"tools":[]}` }},
		{"tools", func(int64) string {
			return `{"tools":[` + strings.Repeat(`{"name":"n","inputSchema":{}},`, maxListedTools-1) + `{"name":"last","inputSchema":{}}]}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := rpcClient{exchange: func(_ context.Context, _ []byte, id int64, budget *responseBudget) (jsontext.Value, error) {
				page := first
				if id != 1 {
					page = tc.page(id)
				}
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, id, page)
				return readJSONResponse(strings.NewReader(body), id, budget)
			}}
			tools, err := client.listAllTools(t.Context())
			if err == nil || tools != nil {
				t.Fatal("accepted partial tools/list results")
			}
		})
	}
}
