package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	"golang.org/x/net/http/httpguts"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	mcpKeyringPurpose        = "agentsession.mcp.credential.v1"
	mcpSecretEnvelopeVersion = 1

	maxMCPDescriptionLen = 500
	maxMCPURLLen         = 2048
	maxMCPHeaders        = 32
	maxMCPHeaderNameLen  = 128
	maxMCPHeaderValLen   = 8192
	maxMCPCommandLen     = 1024
	maxMCPArgs           = 64
	maxMCPArgLen         = 1024
	maxMCPWorkDirLen     = 512
	maxMCPEnvVars        = 64
	maxMCPEnvKeyLen      = 128
	maxMCPEnvValLen      = 8192
	maxMCPOAuthScopes    = 32
	maxMCPOAuthFieldLen  = 1024
	maxMCPToolsPerServer = 512
)

var (
	validMCPNameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	validMCPEnvKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

	// ReservedMCPNames are built-in top-level CLI namespaces that cannot be mounted
	// directly as dynamic MCP server commands under `memoh tool`.
	ReservedMCPNames = map[string]bool{
		"acp":      true,
		"agent":    true,
		"ask":      true,
		"auth":     true,
		"call":     true,
		"config":   true,
		"daemon":   true,
		"event":    true,
		"help":     true,
		"inspect":  true,
		"launcher": true,
		"list":     true,
		"mcp":      true,
		"provider": true,
		"schedule": true,
		"script":   true,
		"session":  true,
		"tool":     true,
	}
)

// MCPSecrets holds decrypted sensitive values for one MCP server.
type MCPSecrets struct {
	Version           uint8             `json:"version"`
	BearerToken       string            `json:"bearer_token,omitzero"`
	Headers           map[string]string `json:"headers,omitzero"`
	OAuthClientSecret string            `json:"oauth_client_secret,omitzero"`
	OAuthAccessToken  string            `json:"oauth_access_token,omitzero"`
	OAuthRefreshToken string            `json:"oauth_refresh_token,omitzero"`
	StdioEnv          map[string]string `json:"stdio_env,omitzero"`
}

// StoredMCPConfig is the non-secret JSONB config_json document stored on public.agent_mcp_servers.
type StoredMCPConfig struct {
	// Streamable HTTP fields.
	URL            string              `json:"url,omitzero"`
	HasBearerToken bool                `json:"has_bearer_token,omitzero"`
	OAuth          *mcppub.OAuthConfig `json:"oauth,omitzero"`

	// Stdio fields.
	WorkspaceID      string   `json:"workspace_id,omitzero"`
	Command          string   `json:"command,omitzero"`
	Args             []string `json:"args,omitzero"`
	WorkingDirectory string   `json:"working_directory,omitzero"`
}

// IsEmpty reports whether s contains no secret material.
func (s MCPSecrets) IsEmpty() bool {
	return s.BearerToken == "" &&
		len(s.Headers) == 0 &&
		s.OAuthClientSecret == "" &&
		s.OAuthAccessToken == "" &&
		s.OAuthRefreshToken == "" &&
		len(s.StdioEnv) == 0
}

// IsMountableMCPName reports whether name can be exposed directly in `memoh tool list`
// without colliding with built-in CLI commands.
func IsMountableMCPName(name string) bool {
	_, err := ValidateMCPName(name)
	return err == nil
}

// ValidateMCPName trims and validates an MCP server name.
func ValidateMCPName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if !validMCPNameRE.MatchString(name) {
		return "", apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid MCP server name",
			"name",
			apperr.ViolationInvalidFormat,
			"name must be 1-64 characters starting with an ASCII letter or digit and containing only letters, digits, '.', '_' or '-'",
		)
	}
	if ReservedMCPNames[strings.ToLower(name)] {
		return "", apperr.FieldError(mcppub.CodeInvalidInput, "reserved MCP server name", "name", apperr.ViolationNotAllowed, "name conflicts with a built-in command")
	}
	return name, nil
}

// ValidateMCPDescription trims and checks description bounds.
func ValidateMCPDescription(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid MCP server description",
			"description",
			apperr.ViolationInvalidFormat,
			"description must not contain NUL bytes",
		)
	}
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > maxMCPDescriptionLen {
		return "", apperr.FieldError(
			mcppub.CodeInvalidInput,
			"description exceeds maximum length",
			"description",
			apperr.ViolationMaxLength,
			"description must be at most 500 characters",
		)
	}
	return trimmed, nil
}

func validateMCPURL(field, raw string, allowInsecure bool) error {
	// The public config exposes these URLs. Reject even empty query and fragment delimiters.
	if len(raw) > maxMCPURLLen || strings.ContainsAny(raw, "?#") || strings.ContainsFunc(raw, unicode.IsSpace) ||
		httpclient.ValidateExternalURL(raw, allowInsecure) != nil {
		return apperr.FieldError(mcppub.CodeInvalidInput, "invalid MCP URL", field, apperr.ViolationInvalidFormat,
			"must be a valid external URL without whitespace, credentials, query, or fragment")
	}
	return nil
}

func mcpHTTPSecret(value *string, clearExisting bool, existing, field string) (string, error) {
	if value == nil {
		if clearExisting {
			return "", nil
		}
		return existing, nil
	}
	if len(*value) > maxMCPHeaderValLen || strings.ContainsFunc(*value, unicode.IsControl) {
		return "", apperr.FieldError(mcppub.CodeInvalidInput, "invalid MCP credential", field, apperr.ViolationInvalidFormat,
			"credential must not contain control characters or exceed 8192 bytes")
	}
	return strings.TrimSpace(*value), nil
}

// ValidateMCPStreamableHTTP validates Streamable HTTP settings, enforces SSRF/external URL policy,
// and produces the non-secret config, sorted header names, and updated secret payload.
func ValidateMCPStreamableHTTP(
	in mcppub.StreamableHTTPInput,
	existing MCPSecrets,
	allowInsecure bool,
) (StoredMCPConfig, []string, MCPSecrets, error) {
	rawURL := strings.TrimSpace(in.URL)
	if err := validateMCPURL("streamable_http.url", rawURL, allowInsecure); err != nil {
		return StoredMCPConfig{}, nil, MCPSecrets{}, err
	}
	token, err := mcpHTTPSecret(in.BearerToken, in.ClearBearerToken, existing.BearerToken, "streamable_http.bearer_token")
	if err != nil {
		return StoredMCPConfig{}, nil, MCPSecrets{}, err
	}
	secrets := MCPSecrets{Version: mcpSecretEnvelopeVersion, BearerToken: token}
	headers, headerNames, err := mergeMCPHeaders(in.Headers, in.KeepHeaderNames, existing.Headers)
	if err != nil {
		return StoredMCPConfig{}, nil, MCPSecrets{}, err
	}
	if len(headers) > 0 {
		secrets.Headers = headers
	}

	var oauthCfg *mcppub.OAuthConfig
	if in.OAuth != nil {
		oauthCfg, secrets.OAuthClientSecret, err = validateMCPOAuth(*in.OAuth, existing.OAuthClientSecret, allowInsecure)
		if err != nil {
			return StoredMCPConfig{}, nil, MCPSecrets{}, err
		}
		if oauthCfg != nil {
			secrets.OAuthAccessToken = existing.OAuthAccessToken
			secrets.OAuthRefreshToken = existing.OAuthRefreshToken
		}
	}

	cfg := StoredMCPConfig{
		URL:            rawURL,
		HasBearerToken: secrets.BearerToken != "",
		OAuth:          oauthCfg,
	}
	return cfg, headerNames, secrets, nil
}

func mergeMCPHeaders(
	supplied map[string]string,
	keepNames []string,
	existing map[string]string,
) (map[string]string, []string, error) {
	merged := make(map[string]string, len(supplied)+len(keepNames))
	for _, rawKeep := range keepNames {
		if err := validateHTTPHeaderName(rawKeep); err != nil {
			return nil, nil, err
		}
		canonical := textproto.CanonicalMIMEHeaderKey(rawKeep)
		if val, ok := lookupCaseInsensitive(existing, canonical); ok {
			merged[canonical] = val
		}
	}
	seen := make(map[string]bool, len(supplied))
	for rawName, rawVal := range supplied {
		if err := validateHTTPHeaderName(rawName); err != nil {
			return nil, nil, err
		}
		name := textproto.CanonicalMIMEHeaderKey(rawName)
		if seen[name] {
			return nil, nil, apperr.FieldError(mcppub.CodeInvalidInput, "duplicate HTTP header", "streamable_http.headers", apperr.ViolationConflict, "header names must be unique ignoring case")
		}
		seen[name] = true
		merged[name] = rawVal
	}
	for _, val := range merged {
		if len(val) > maxMCPHeaderValLen || !httpguts.ValidHeaderFieldValue(val) {
			return nil, nil, apperr.FieldError(
				mcppub.CodeInvalidInput,
				"invalid HTTP header value",
				"streamable_http.headers",
				apperr.ViolationInvalidFormat,
				"invalid HTTP header value or length exceeds 8192 bytes",
			)
		}
	}
	if len(merged) > maxMCPHeaders {
		return nil, nil, apperr.FieldError(
			mcppub.CodeInvalidInput,
			"too many HTTP headers",
			"streamable_http.headers",
			apperr.ViolationMaxLength,
			"at most 32 custom HTTP headers are allowed",
		)
	}
	names := slices.Sorted(maps.Keys(merged))
	if names == nil {
		names = []string{}
	}
	return merged, names, nil
}

func validateHTTPHeaderName(name string) error {
	if len(name) > maxMCPHeaderNameLen || !httpguts.ValidHeaderFieldName(name) {
		return apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid HTTP header name",
			"streamable_http.headers",
			apperr.ViolationInvalidFormat,
			"header name must be 1-128 valid HTTP token characters",
		)
	}
	switch strings.ToLower(name) {
	case "host", "authorization", "cookie", "origin", "accept", "accept-encoding", "content-type", "content-encoding",
		"content-length", "transfer-encoding", "connection", "keep-alive", "upgrade", "te", "trailer", "expect",
		"proxy-authorization", "proxy-authenticate", "proxy-connection", "forwarded", "x-forwarded-host", "x-forwarded-for",
		"x-forwarded-proto", "mcp-session-id", "mcp-protocol-version", "last-event-id":
		return apperr.FieldError(
			mcppub.CodeInvalidInput,
			"reserved HTTP header name",
			"streamable_http.headers",
			apperr.ViolationNotAllowed,
			"transport-managed HTTP headers cannot be overridden",
		)
	}
	return nil
}

func validateMCPOAuth(
	in mcppub.OAuthInput,
	existingSecret string,
	allowInsecure bool,
) (*mcppub.OAuthConfig, string, error) {
	cfg := &mcppub.OAuthConfig{
		Enabled:               in.Enabled,
		ClientID:              strings.TrimSpace(in.ClientID),
		RedirectURI:           strings.TrimSpace(in.RedirectURI),
		AuthorizationEndpoint: strings.TrimSpace(in.AuthorizationEndpoint),
		TokenEndpoint:         strings.TrimSpace(in.TokenEndpoint),
		Resource:              strings.TrimSpace(in.Resource),
	}
	if !cfg.Enabled && cfg.ClientID == "" && in.ClientSecret == nil && cfg.RedirectURI == "" &&
		cfg.AuthorizationEndpoint == "" && cfg.TokenEndpoint == "" && cfg.Resource == "" && len(in.Scopes) == 0 {
		return nil, "", nil
	}
	secret, err := mcpHTTPSecret(in.ClientSecret, in.ClearClientSecret, existingSecret, "streamable_http.oauth.client_secret")
	if err != nil {
		return nil, "", err
	}
	cfg.HasClientSecret = secret != ""
	if err = validateMCPOAuthConfig(cfg, allowInsecure); err != nil {
		return nil, "", err
	}
	cfg.Scopes, err = validateMCPOAuthScopes(in.Scopes)
	if err != nil {
		return nil, "", err
	}
	return cfg, secret, nil
}

func validateMCPOAuthConfig(cfg *mcppub.OAuthConfig, allowInsecure bool) error {
	if len(cfg.ClientID) > maxMCPOAuthFieldLen || strings.ContainsFunc(cfg.ClientID, unicode.IsControl) {
		return apperr.FieldError(mcppub.CodeInvalidInput, "invalid oauth client_id", "streamable_http.oauth.client_id", apperr.ViolationInvalidFormat, "client_id contains invalid characters")
	}
	if cfg.HasClientSecret && cfg.ClientID == "" {
		return apperr.FieldError(mcppub.CodeInvalidInput, "oauth client_secret requires client_id", "streamable_http.oauth.client_id", apperr.ViolationRequired, "client_id is required when client_secret is set")
	}
	for _, item := range []struct {
		field string
		raw   string
	}{
		{"streamable_http.oauth.authorization_endpoint", cfg.AuthorizationEndpoint},
		{"streamable_http.oauth.token_endpoint", cfg.TokenEndpoint},
		{"streamable_http.oauth.redirect_uri", cfg.RedirectURI},
		{"streamable_http.oauth.resource", cfg.Resource},
	} {
		if item.raw == "" {
			continue
		}
		if err := validateMCPURL(item.field, item.raw, allowInsecure); err != nil {
			return err
		}
	}
	return nil
}

func validateMCPOAuthScopes(raw []string) ([]string, error) {
	if len(raw) > maxMCPOAuthScopes {
		return nil, apperr.FieldError(mcppub.CodeInvalidInput, "too many oauth scopes", "streamable_http.oauth.scopes", apperr.ViolationMaxLength, "at most 32 OAuth scopes are allowed")
	}
	scopes := make([]string, 0, len(raw))
	for _, sc := range raw {
		trimmed := strings.TrimSpace(sc)
		if trimmed == "" {
			continue
		}
		if len(trimmed) > 256 || strings.ContainsFunc(trimmed, unicode.IsControl) {
			return nil, apperr.FieldError(mcppub.CodeInvalidInput, "invalid oauth scope", "streamable_http.oauth.scopes", apperr.ViolationInvalidFormat, "oauth scope contains invalid characters")
		}
		if !slices.Contains(scopes, trimmed) {
			scopes = append(scopes, trimmed)
		}
	}
	return scopes, nil
}

// ValidateMCPStdio validates workspace-bound stdio MCP settings and merges encrypted env vars.
func ValidateMCPStdio(in mcppub.StdioInput, existing MCPSecrets) (StoredMCPConfig, []string, MCPSecrets, error) {
	wsRaw := strings.TrimSpace(in.WorkspaceID)
	wsID, err := workspace.ParseWorkspaceID(wsRaw)
	if err != nil || wsID.IsZero() {
		return StoredMCPConfig{}, nil, MCPSecrets{}, apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid workspace_id",
			"stdio.workspace_id",
			apperr.ViolationInvalidFormat,
			"workspace_id must be a valid wks_* identifier",
		)
	}
	if err = validateMCPCommand(in.Command, in.Args); err != nil {
		return StoredMCPConfig{}, nil, MCPSecrets{}, err
	}
	workDir := strings.TrimSpace(in.WorkingDirectory)
	if len(workDir) > maxMCPWorkDirLen || strings.ContainsAny(in.WorkingDirectory, "\r\n\x00") {
		return StoredMCPConfig{}, nil, MCPSecrets{}, apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid working_directory",
			"stdio.working_directory",
			apperr.ViolationInvalidFormat,
			"working_directory must be a single line without NUL bytes",
		)
	}
	env, err := mergeMCPEnv(in, existing.StdioEnv)
	if err != nil {
		return StoredMCPConfig{}, nil, MCPSecrets{}, err
	}
	cfg := StoredMCPConfig{
		WorkspaceID:      wsID.String(),
		Command:          strings.TrimSpace(in.Command),
		Args:             slices.Clone(in.Args),
		WorkingDirectory: workDir,
	}
	secrets := MCPSecrets{Version: mcpSecretEnvelopeVersion}
	if len(env) == 0 {
		return cfg, []string{}, secrets, nil
	}
	secrets.StdioEnv = env
	return cfg, slices.Sorted(maps.Keys(env)), secrets, nil
}

func validateMCPCommand(raw string, args []string) error {
	cmd := strings.TrimSpace(raw)
	if cmd == "" || len(cmd) > maxMCPCommandLen || strings.ContainsAny(raw, "\r\n\x00") {
		return apperr.FieldError(
			mcppub.CodeInvalidInput,
			"invalid stdio command",
			"stdio.command",
			apperr.ViolationInvalidFormat,
			"command must be a non-empty single-line executable or command string without NUL bytes",
		)
	}
	if len(args) == 0 {
		_, parsed, err := SplitMCPCommandLine(cmd)
		if err != nil {
			return apperr.FieldError(mcppub.CodeInvalidInput, "malformed stdio command line", "stdio.command", apperr.ViolationInvalidFormat, "command requires an executable and balanced quotes and escapes")
		}
		args = parsed
	}
	if len(args) > maxMCPArgs {
		return apperr.FieldError(
			mcppub.CodeInvalidInput,
			"too many stdio args",
			"stdio.args",
			apperr.ViolationMaxLength,
			"at most 64 command arguments are allowed",
		)
	}
	for _, a := range args {
		if len(a) > maxMCPArgLen || strings.ContainsRune(a, 0) {
			return apperr.FieldError(
				mcppub.CodeInvalidInput,
				"invalid stdio arg",
				"stdio.args",
				apperr.ViolationInvalidFormat,
				"arguments must not contain NUL bytes or exceed 1024 bytes",
			)
		}
	}
	return nil
}

func validateMCPEnvName(key string) error {
	if len(key) > maxMCPEnvKeyLen || !validMCPEnvKeyRE.MatchString(key) {
		return apperr.FieldError(mcppub.CodeInvalidInput, "invalid stdio env key", "stdio.env", apperr.ViolationInvalidFormat, "environment variable names must match ^[A-Za-z_][A-Za-z0-9_]*$")
	}
	upper := strings.ToUpper(key)
	if toolipc.ReservedEnv(upper) || upper == "MEMOH_SERVER" || upper == "MEMOH_TENANT" || upper == "MEMOH_TEAM" {
		return apperr.FieldError(mcppub.CodeInvalidInput, "reserved stdio env key", "stdio.env", apperr.ViolationNotAllowed, "daemon settings and login controls cannot be overridden")
	}
	return nil
}

func mergeMCPEnv(in mcppub.StdioInput, existing map[string]string) (map[string]string, error) {
	mergedEnv := make(map[string]string, len(in.Env)+len(in.KeepEnvNames))
	for _, key := range in.KeepEnvNames {
		if err := validateMCPEnvName(key); err != nil {
			return nil, err
		}
		if val, ok := existing[key]; ok {
			mergedEnv[key] = val
		}
	}
	for key, val := range in.Env {
		if err := validateMCPEnvName(key); err != nil {
			return nil, err
		}
		mergedEnv[key] = val
	}
	seen := make(map[string]bool, len(mergedEnv))
	for name, val := range mergedEnv {
		key := strings.ToUpper(name)
		if seen[key] {
			return nil, apperr.FieldError(mcppub.CodeInvalidInput, "duplicate stdio env key", "stdio.env", apperr.ViolationConflict, "environment variable names must be unique ignoring case")
		}
		seen[key] = true
		if len(val) > maxMCPEnvValLen || strings.ContainsRune(val, 0) {
			return nil, apperr.FieldError(
				mcppub.CodeInvalidInput,
				"invalid stdio env value",
				"stdio.env",
				apperr.ViolationInvalidFormat,
				"environment variable values must not contain NUL bytes",
			)
		}
	}
	if len(mergedEnv) > maxMCPEnvVars {
		return nil, apperr.FieldError(
			mcppub.CodeInvalidInput,
			"too many stdio env vars",
			"stdio.env",
			apperr.ViolationMaxLength,
			"at most 64 environment variables are allowed",
		)
	}
	return mergedEnv, nil
}

// SplitMCPCommandLine parses a single-line command into executable + args without invoking a shell.
// Supports POSIX single quotes, double quotes, and backslash escapes.
func SplitMCPCommandLine(raw string) (string, []string, error) {
	tokens, err := tokenizeMCPCommand(raw)
	if err != nil {
		return "", nil, err
	}
	if len(tokens) == 0 || tokens[0] == "" {
		return "", nil, errors.New("empty MCP command")
	}
	return tokens[0], tokens[1:], nil
}

func tokenizeMCPCommand(raw string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	var quote rune
	var escaped, hasToken bool

	for _, r := range raw {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'', r == '"':
			quote = r
		case unicode.IsSpace(r):
			if hasToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		default:
			cur.WriteRune(r)
		}
		hasToken = true
	}
	if quote != 0 || escaped {
		return nil, errors.New("unterminated quote or escape in MCP command")
	}
	if hasToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

// EncryptMCPSecrets seals non-empty MCP secrets under tenant+server AAD.
func EncryptMCPSecrets(
	keyring *crypto.Keyring,
	tenantID uuid.UUID,
	serverID mcppub.ServerID,
	secrets MCPSecrets,
) ([]byte, error) {
	if secrets.IsEmpty() {
		return nil, nil
	}
	if keyring == nil {
		return nil, apperr.New(
			apperr.KindInternal,
			mcppub.CodeEncryptionUnavailable,
			"MCP server secret encryption key is not configured",
		)
	}
	secrets.Version = mcpSecretEnvelopeVersion
	payload, err := json.Marshal(secrets)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to encode MCP server credentials")
	}
	env, err := keyring.Encrypt(mcpKeyringPurpose, payload, mcpSecretAAD(tenantID, serverID))
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to encrypt MCP server credentials")
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to serialize encrypted MCP server credentials")
	}
	return encoded, nil
}

// DecryptMCPSecrets opens an AEAD-sealed MCP secrets blob bound to (tenantID, serverID).
func DecryptMCPSecrets(
	keyring *crypto.Keyring,
	tenantID uuid.UUID,
	serverID mcppub.ServerID,
	ciphertext []byte,
) (MCPSecrets, error) {
	if len(ciphertext) == 0 {
		return MCPSecrets{Version: mcpSecretEnvelopeVersion}, nil
	}
	if keyring == nil {
		return MCPSecrets{}, apperr.New(
			apperr.KindInternal,
			mcppub.CodeEncryptionUnavailable,
			"MCP server secret encryption key is not configured",
		)
	}
	var env crypto.SealedEnvelope
	if err := json.Unmarshal(ciphertext, &env); err != nil || env.IsZero() {
		return MCPSecrets{}, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "invalid encrypted MCP server credentials")
	}
	plaintext, err := keyring.Decrypt(mcpKeyringPurpose, env, mcpSecretAAD(tenantID, serverID))
	if err != nil {
		return MCPSecrets{}, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "failed to decrypt MCP server credentials")
	}
	var secrets MCPSecrets
	if err := json.Unmarshal(plaintext, &secrets, json.RejectUnknownMembers(true)); err != nil {
		return MCPSecrets{}, apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, "invalid stored MCP server credentials")
	}
	if secrets.Version != mcpSecretEnvelopeVersion {
		return MCPSecrets{}, apperr.New(apperr.KindInternal, mcppub.CodeStoreFailed, "unsupported stored MCP server credential version")
	}
	return secrets, nil
}

// NormalizeMCPTools validates and bounds discovered tools before storing them in tools_json.
func NormalizeMCPTools(tools []mcppub.Tool) []mcppub.Tool {
	if len(tools) == 0 {
		return []mcppub.Tool{}
	}
	seen := make(map[string]bool, len(tools))
	out := make([]mcppub.Tool, 0, min(len(tools), maxMCPToolsPerServer))
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		schema := t.InputSchema
		if len(schema) == 0 || !schema.IsValid() {
			schema = jsontext.Value(`{"type":"object","properties":{}}`)
		}
		var outSchema jsontext.Value
		if len(t.OutputSchema) > 0 && t.OutputSchema.IsValid() {
			outSchema = t.OutputSchema
		}
		out = append(out, mcppub.Tool{
			Name:         name,
			Description:  strings.TrimSpace(t.Description),
			InputSchema:  schema,
			OutputSchema: outSchema,
		})
		if len(out) >= maxMCPToolsPerServer {
			break
		}
	}
	slices.SortFunc(out, func(a, b mcppub.Tool) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// SanitizeMCPError never persists or displays untrusted upstream diagnostics.
func SanitizeMCPError(err error) string {
	if err == nil {
		return ""
	}
	return "MCP server request failed"
}

func mcpSecretAAD(tenantID uuid.UUID, serverID mcppub.ServerID) string {
	return tenantID.String() + "\x00" + serverID.UUID().String()
}

func lookupCaseInsensitive(m map[string]string, target string) (string, bool) {
	for k, v := range m {
		if strings.EqualFold(k, target) {
			return v, true
		}
	}
	return "", false
}
