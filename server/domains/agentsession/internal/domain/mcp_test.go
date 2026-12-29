package domain_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const mcpTestURL = "https://example.com/mcp"

func TestMCPMountableName(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "-option", "two words", "x/y", "list", " HeLp ", "TOOL", "Mcp", "session", strings.Repeat("a", 65)} {
		name, err := domain.ValidateMCPName(raw)
		if name != "" || !isErrCode(err, mcppub.CodeInvalidInput) || domain.IsMountableMCPName(raw) {
			t.Errorf("expected rejection for %q: name=%q err=%v", raw, name, err)
		}
	}
	for _, raw := range []string{" 1.server_name-a ", strings.Repeat("b", 64)} {
		name, err := domain.ValidateMCPName(raw)
		if err != nil || name != strings.TrimSpace(raw) || !domain.IsMountableMCPName(name) {
			t.Errorf("valid name %q: name=%q err=%v", raw, name, err)
		}
	}
}

func TestMCPRejectsUnsafeURLs(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		mcpTestURL + "?token=secret", mcpTestURL + "?", mcpTestURL + "#fragment", mcpTestURL + "#",
		"https://user:secret@example.com", "https://@example.com", "https://example.com/a b",
	} {
		for _, in := range []mcppub.StreamableHTTPInput{
			{URL: raw},
			{URL: mcpTestURL, OAuth: &mcppub.OAuthInput{AuthorizationEndpoint: raw}},
			{URL: mcpTestURL, OAuth: &mcppub.OAuthInput{TokenEndpoint: raw}},
			{URL: mcpTestURL, OAuth: &mcppub.OAuthInput{RedirectURI: raw}},
			{URL: mcpTestURL, OAuth: &mcppub.OAuthInput{Resource: raw}},
		} {
			_, _, _, err := domain.ValidateMCPStreamableHTTP(in, domain.MCPSecrets{}, true)
			if !isErrCode(err, mcppub.CodeInvalidInput) {
				t.Errorf("accepted unsafe URL %q even with insecure mode: %v", raw, err)
			}
		}
	}
	for _, raw := range []string{"", "http://example.com", "https://127.0.0.1", "https://169.254.169.254"} {
		_, _, _, err := domain.ValidateMCPStreamableHTTP(mcppub.StreamableHTTPInput{URL: raw}, domain.MCPSecrets{}, false)
		if !isErrCode(err, mcppub.CodeInvalidInput) {
			t.Errorf("expected outbound policy rejection for %q: %v", raw, err)
		}
	}
}

func TestMCPRejectsHeaderInjection(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"aUthorization", "Accept", "content-TYPE", "Host", "Content-Length", "Connection",
		"Transfer-Encoding", "MCP-Protocol-Version", "mcp-session-id", "Proxy-Authorization",
		"Origin", "Cookie", "TE", "Upgrade", "Trailer", "X-Test\r\n", "bad:name",
	} {
		values := map[string]string{name: "value"}
		for _, in := range []mcppub.StreamableHTTPInput{
			{URL: mcpTestURL, Headers: values},
			{URL: mcpTestURL, KeepHeaderNames: []string{name}},
		} {
			_, _, _, err := domain.ValidateMCPStreamableHTTP(in, domain.MCPSecrets{Headers: values}, false)
			if !isErrCode(err, mcppub.CodeInvalidInput) {
				t.Errorf("expected rejection for header %q: %v", name, err)
			}
		}
	}
	for _, in := range []mcppub.StreamableHTTPInput{
		{URL: mcpTestURL, Headers: map[string]string{"X-Test": "x\r\nAuthorization: value"}},
		{URL: mcpTestURL, Headers: map[string]string{"x-test": "1", "X-Test": "2"}},
		{URL: mcpTestURL, KeepHeaderNames: []string{"X-Test"}},
		{URL: mcpTestURL, BearerToken: new("value\n")},
		{URL: mcpTestURL, OAuth: &mcppub.OAuthInput{ClientSecret: new("secret")}},
	} {
		existing := domain.MCPSecrets{Headers: map[string]string{"x-test": "invalid\x00value"}}
		_, _, _, err := domain.ValidateMCPStreamableHTTP(in, existing, false)
		if !isErrCode(err, mcppub.CodeInvalidInput) {
			t.Errorf("expected invalid HTTP config: %v", err)
		}
	}
}

func TestMCPHTTPSecretUpdates(t *testing.T) {
	t.Parallel()
	existing := domain.MCPSecrets{
		BearerToken:       "bearer-secret",
		Headers:           map[string]string{"x-a": "a-secret", "X-B": "old", "X-Drop": "drop"},
		OAuthClientSecret: "client-secret",
	}
	in := mcppub.StreamableHTTPInput{
		URL:             mcpTestURL,
		Headers:         map[string]string{"x-b": "b-secret"},
		KeepHeaderNames: []string{"X-B", "X-A"},
		OAuth:           &mcppub.OAuthInput{Enabled: true, ClientID: "client", Scopes: []string{" read ", "read", "write"}},
	}
	cfg, names, secrets, err := domain.ValidateMCPStreamableHTTP(in, existing, false)
	if err != nil || !cfg.HasBearerToken || cfg.OAuth == nil || !cfg.OAuth.HasClientSecret || !slices.Equal(cfg.OAuth.Scopes, []string{"read", "write"}) {
		t.Fatalf("unexpected HTTP config: %+v %v", cfg, err)
	}
	if !slices.Equal(names, []string{"X-A", "X-B"}) || !maps.Equal(secrets.Headers, map[string]string{"X-A": "a-secret", "X-B": "b-secret"}) ||
		secrets.BearerToken != existing.BearerToken || secrets.OAuthClientSecret != existing.OAuthClientSecret {
		t.Fatal("credentials were not merged as requested")
	}
	raw, err := json.Marshal(cfg)
	if err != nil || bytes.Contains(raw, []byte("-secret")) {
		t.Fatalf("unexpected public config: %s %v", raw, err)
	}
	in.Headers, in.KeepHeaderNames = nil, nil
	in.ClearBearerToken, in.OAuth.ClearClientSecret = true, true
	cfg, names, secrets, err = domain.ValidateMCPStreamableHTTP(in, secrets, false)
	if err != nil || cfg.HasBearerToken || cfg.OAuth.HasClientSecret || len(names) != 0 || !secrets.IsEmpty() {
		t.Fatalf("failed to clear credentials: %+v %v", cfg, err)
	}
}

func TestMCPStdioEnv(t *testing.T) {
	t.Parallel()
	in := mcppub.StdioInput{WorkspaceID: workspace.NewWorkspaceID().String(), Command: "node app.js"}
	for _, key := range []string{"memoh_token", "MEMOH_CONFIG", "Memoh_Profile", "MEMOH_NO_PROFILE", "memohd_tool_socket", "MEMOHD_CUSTOM", "MEMOH_SERVER", "MEMOH_TEAM", "MEMOH_TENANT", "bad=name"} {
		in.Env = map[string]string{key: "value"}
		_, _, _, err := domain.ValidateMCPStdio(in, domain.MCPSecrets{})
		if !isErrCode(err, mcppub.CodeInvalidInput) {
			t.Errorf("accepted env %q: %v", key, err)
		}
		existing := domain.MCPSecrets{StdioEnv: in.Env}
		in.Env, in.KeepEnvNames = nil, []string{key}
		_, _, _, err = domain.ValidateMCPStdio(in, existing)
		if !isErrCode(err, mcppub.CodeInvalidInput) {
			t.Errorf("retained env %q: %v", key, err)
		}
		in.KeepEnvNames = nil
	}
	in.Env, in.KeepEnvNames = map[string]string{"ABC": "new"}, []string{"XYZ"}
	existing := domain.MCPSecrets{StdioEnv: map[string]string{"XYZ": "kept", "DROP": "dropped"}}
	cfg, names, secrets, err := domain.ValidateMCPStdio(in, existing)
	if err != nil || cfg.WorkspaceID != in.WorkspaceID || !slices.Equal(names, []string{"ABC", "XYZ"}) ||
		!maps.Equal(secrets.StdioEnv, map[string]string{"ABC": "new", "XYZ": "kept"}) {
		t.Fatalf("unexpected stdio config or credentials: %+v %v", cfg, err)
	}
	in.Env = map[string]string{"xyz": "ambiguous"}
	_, _, secrets, err = domain.ValidateMCPStdio(in, existing)
	if !isErrCode(err, mcppub.CodeInvalidInput) || !secrets.IsEmpty() {
		t.Fatalf("expected case-insensitive env conflict: %v", err)
	}
}

func TestMCPCommandLine(t *testing.T) {
	t.Parallel()
	cmd, args, err := domain.SplitMCPCommandLine(` "my app" 'one\two' "" a\ b "c\"d" pre'fix' `)
	if err != nil || cmd != "my app" || !slices.Equal(args, []string{`one\two`, "", "a b", `c"d`, "prefix"}) {
		t.Fatalf("command=%q args=%q err=%v", cmd, args, err)
	}
	for _, raw := range []string{"", `"" arg`, `node 'file`, `node "file`, `node file\`} {
		if _, _, parseErr := domain.SplitMCPCommandLine(raw); parseErr == nil {
			t.Errorf("accepted invalid command %q", raw)
		}
	}
}

func TestMCPSecretsBoundToTenantAndServer(t *testing.T) {
	t.Parallel()
	kr, err := crypto.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	tenant, server := uuid.NewV7(), mcppub.NewServerID()
	want := domain.MCPSecrets{BearerToken: "private-bearer-token", StdioEnv: map[string]string{"APP_KEY": "private-env-value"}}
	blob, err := domain.EncryptMCPSecrets(kr, tenant, server, want)
	if err != nil || len(blob) == 0 || bytes.Contains(blob, []byte(want.BearerToken)) || bytes.Contains(blob, []byte(want.StdioEnv["APP_KEY"])) {
		t.Fatalf("invalid credential envelope: %v", err)
	}
	got, err := domain.DecryptMCPSecrets(kr, tenant, server, blob)
	if err != nil || got.BearerToken != want.BearerToken || !maps.Equal(got.StdioEnv, want.StdioEnv) {
		t.Fatalf("round trip failed: %v", err)
	}
	for _, other := range []struct {
		tenant uuid.UUID
		server mcppub.ServerID
	}{
		{uuid.NewV7(), server},
		{tenant, mcppub.NewServerID()},
	} {
		got, err = domain.DecryptMCPSecrets(kr, other.tenant, other.server, blob)
		if !isErrCode(err, mcppub.CodeStoreFailed) || !got.IsEmpty() {
			t.Errorf("wrong AAD did not fail closed: %v", err)
		}
	}
	_, err = domain.DecryptMCPSecrets(nil, tenant, server, blob)
	if !isErrCode(err, mcppub.CodeEncryptionUnavailable) {
		t.Fatalf("decryption without keyring: %v", err)
	}
	_, err = domain.EncryptMCPSecrets(nil, tenant, server, want)
	if !isErrCode(err, mcppub.CodeEncryptionUnavailable) {
		t.Fatalf("encryption without keyring: %v", err)
	}
	blob, err = domain.EncryptMCPSecrets(nil, tenant, server, domain.MCPSecrets{})
	if err != nil || blob != nil {
		t.Fatalf("empty credentials should require no keyring: %v", err)
	}
}

func TestMCPToolNormalization(t *testing.T) {
	t.Parallel()
	tools := domain.NormalizeMCPTools([]mcppub.Tool{
		{Name: " z ", Description: " first ", InputSchema: jsontext.Value("{"), OutputSchema: jsontext.Value("invalid")},
		{Name: "z", Description: "duplicate"},
		{Name: " "},
		{Name: "a", InputSchema: jsontext.Value(`{"type":"object"}`)},
	})
	if len(tools) != 2 || tools[0].Name != "a" || tools[1].Name != "z" || tools[1].Description != "first" ||
		!tools[1].InputSchema.IsValid() || len(tools[1].OutputSchema) != 0 {
		t.Fatalf("unexpected normalized tools: %+v", tools)
	}
}

func TestMCPSanitizeError(t *testing.T) {
	t.Parallel()
	if domain.SanitizeMCPError(nil) != "" {
		t.Fatal("nil error should not produce a diagnostic")
	}
	for _, raw := range []string{"unstructured private content", "Authorization: Bearer secret\ninternal endpoint"} {
		if got := domain.SanitizeMCPError(errors.New(raw)); got != "MCP server request failed" {
			t.Fatal("diagnostic must be independent of upstream text")
		}
	}
}
