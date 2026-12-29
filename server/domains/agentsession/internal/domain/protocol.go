package domain

import (
	"encoding/json/v2"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

// Default protocol base URLs, versioned path prefixes, and header defaults.
const (
	DefaultOpenAIBaseURL       = "https://api.openai.com/v1"
	DefaultAnthropicBaseURL    = "https://api.anthropic.com"
	DefaultAnthropicAPIVersion = "2023-06-01"
	DefaultGeminiBaseURL       = "https://generativelanguage.googleapis.com"

	anthropicVersionPrefix = "/v1"
	geminiVersionPrefix    = "/v1beta"

	maxDisplayNameLen     = 120
	maxTokenLen           = 128
	maxCommandLen         = 256
	maxArgLen             = 1024
	maxACPArgs            = 64
	maxACPOverrides       = 32
	maxACPOverrideValLen  = 1024
	maxACPCachedOptions   = 64
	maxACPCachedChoices   = 64
	maxBetaHeaders        = 16
	errMsgInvalidInputFmt = "contains control characters or exceeds maximum length"
)

// ResolvedEndpoint holds the normalized protocol, target base URL, default model,
// and whether the endpoint uses a custom user-supplied base_url (requiring untrusted SSRF protection).
type ResolvedEndpoint struct {
	Protocol           llm.Protocol
	BaseURL            string
	IsCustomBaseURL    bool
	DefaultModel       string
	DefaultStore       *bool
	CompactionStrategy llm.CompactionStrategy
	Organization       string
	APIVersion         string
	BetaHeaders        []string
}

// EndpointDigest identifies the upstream state namespace, not a revision of its
// configuration. Credentials and administrative fields never enter the digest.
func (ep ResolvedEndpoint) EndpointDigest() string {
	base, path, ok := normalizeEndpointURL(ep.BaseURL)
	if !ok {
		return ""
	}
	// The adapters add the version only when it isn't already present.
	switch ep.Protocol {
	case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses, llm.ProtocolChatCompletions:
		if ep.Organization != "" {
			base += "\x00" + ep.Organization
		}
	case llm.ProtocolMessages:
		base = ensureVersionSuffix(base, path, anthropicVersionPrefix)
	case llm.ProtocolGeminiInteractions:
		base = ensureVersionSuffix(base, path, geminiVersionPrefix)
	case llm.ProtocolACP:
		return ""
	}
	return crypto.SHA256Hex(base)
}

// NormalizeAndValidateProtocolConfig validates cfg, fills canonical protocol defaults,
// and enforces SSRF-safe base_url constraints unless allowInsecureCustomBaseURL is true.
func NormalizeAndValidateProtocolConfig(cfg llm.ProtocolConfig, allowInsecureCustomBaseURL bool) (llm.ProtocolConfig, error) {
	val, ok := llm.CanonicalProtocolConfig(cfg)
	if !ok {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_config is required", "protocol_config", apperr.ViolationRequired, "protocol_config is required")
	}
	switch c := applyProtocolDefaults(val).(type) {
	case llm.ResponsesConfig:
		return normalizeResponsesConfig(c, allowInsecureCustomBaseURL)
	case llm.DeepSeekResponsesConfig:
		var err error
		c.BaseURL, c.DefaultModel, c.CompactionStrategy, err = normalizeEndpointCommon(c, c.BaseURL, c.DefaultModel, c.CompactionStrategy, allowInsecureCustomBaseURL)
		if err != nil {
			return nil, err
		}
		return c, nil
	case llm.ChatCompletionsConfig:
		return normalizeChatCompletionsConfig(c, allowInsecureCustomBaseURL)
	case llm.MessagesConfig:
		return normalizeMessagesConfig(c, allowInsecureCustomBaseURL)
	case llm.GeminiInteractionsConfig:
		return normalizeGeminiInteractionsConfig(c, allowInsecureCustomBaseURL)
	case llm.ACPConfig:
		return normalizeACPConfig(c)
	default:
		return nil, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"unsupported protocol",
			"protocol",
			apperr.ViolationInvalidEnum,
			"choose a supported provider protocol",
		)
	}
}

// MarshalProtocolConfig encodes the concrete protocol configuration as JSONB bytes.
func MarshalProtocolConfig(cfg llm.ProtocolConfig) ([]byte, error) {
	val, ok := llm.CanonicalProtocolConfig(cfg)
	if !ok {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_config is required", "protocol_config", apperr.ViolationRequired, "protocol_config is required")
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode provider config")
	}
	return raw, nil
}

// ValidateModelName trims and validates an optional model identifier against length and control-character limits.
func ValidateModelName(raw, field string) (string, error) {
	return validateOptionalToken(raw, field)
}

// ValidateTenantAndProvider enforces non-nil tenant_id and non-zero provider_id across domain services.
func ValidateTenantAndProvider(tenantID uuid.UUID, providerID llm.ProviderID) error {
	v := apperr.NewValidator(llm.CodeProviderInvalidInput, "tenant_id and provider_id are required")
	if tenantID == uuid.Nil() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if providerID.IsZero() {
		v.Add("provider_id", apperr.ViolationRequired, "provider_id is required")
	}
	return v.Err()
}

// UnmarshalProtocolConfig decodes persisted JSONB bytes into the concrete ProtocolConfig branch for protocol.
func UnmarshalProtocolConfig(protocol llm.Protocol, raw []byte) (llm.ProtocolConfig, error) {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	switch protocol {
	case llm.ProtocolResponses:
		return unmarshalProtocolBranch[llm.ResponsesConfig](raw, "invalid stored Responses provider config")
	case llm.ProtocolDeepSeekResponses:
		return unmarshalProtocolBranch[llm.DeepSeekResponsesConfig](raw, "invalid stored DeepSeek Responses provider config")
	case llm.ProtocolChatCompletions:
		return unmarshalProtocolBranch[llm.ChatCompletionsConfig](raw, "invalid stored Chat Completions provider config")
	case llm.ProtocolMessages:
		return unmarshalProtocolBranch[llm.MessagesConfig](raw, "invalid stored Messages provider config")
	case llm.ProtocolGeminiInteractions:
		return unmarshalProtocolBranch[llm.GeminiInteractionsConfig](raw, "invalid stored Gemini Interactions provider config")
	case llm.ProtocolACP:
		return unmarshalProtocolBranch[llm.ACPConfig](raw, "invalid stored ACP provider config")
	default:
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown stored provider protocol")
	}
}

// ResolveEndpoint derives effective runtime HTTP protocol, base URL, and custom-URL classification from cfg.
// ACP configurations do not execute over HTTP and return CodeTransportUnsupported.
func ResolveEndpoint(cfg llm.ProtocolConfig) (ResolvedEndpoint, error) {
	// Invalid configurations canonicalize to nil and hit the unsupported branch.
	val, _ := llm.CanonicalProtocolConfig(cfg)
	switch c := applyProtocolDefaults(val).(type) {
	case llm.ResponsesConfig:
		ep := buildBaseEndpoint(c, c.BaseURL, DefaultOpenAIBaseURL, "", c.DefaultModel, c.CompactionStrategy)
		ep.Organization = strings.TrimSpace(c.Organization)
		return ep, nil
	case llm.DeepSeekResponsesConfig:
		return buildBaseEndpoint(c, c.BaseURL, llm.DeepSeekBaseURL, "", c.DefaultModel, c.CompactionStrategy), nil
	case llm.ChatCompletionsConfig:
		if c.BaseURL == "" {
			return ResolvedEndpoint{}, missingChatEndpoint()
		}
		ep := buildBaseEndpoint(c, c.BaseURL, "", "", c.DefaultModel, c.CompactionStrategy)
		ep.Organization = strings.TrimSpace(c.Organization)
		return ep, nil
	case llm.MessagesConfig:
		ep := buildBaseEndpoint(c, c.BaseURL, DefaultAnthropicBaseURL, anthropicVersionPrefix, c.DefaultModel, c.CompactionStrategy)
		ep.APIVersion = c.APIVersion
		ep.BetaHeaders = slices.Clone(c.BetaHeaders)
		return ep, nil
	case llm.GeminiInteractionsConfig:
		ep := buildBaseEndpoint(c, c.BaseURL, DefaultGeminiBaseURL, geminiVersionPrefix, c.DefaultModel, c.CompactionStrategy)
		ep.DefaultStore = cloneOptionalBool(c.Store)
		return ep, nil
	case llm.ACPConfig:
		return ResolvedEndpoint{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "ACP provider executes over device transport, not HTTP")
	default:
		return ResolvedEndpoint{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported provider protocol")
	}
}

func applyProtocolDefaults(cfg llm.ProtocolConfig) llm.ProtocolConfig {
	switch c := cfg.(type) {
	case llm.MessagesConfig:
		c.APIVersion = strings.TrimSpace(c.APIVersion)
		if c.APIVersion == "" {
			c.APIVersion = DefaultAnthropicAPIVersion
		}
		return c
	default:
		return cfg
	}
}

func unmarshalProtocolBranch[T llm.ProtocolConfig](raw []byte, errMsg string) (llm.ProtocolConfig, error) {
	var out T
	if err := json.Unmarshal(raw, &out, json.RejectUnknownMembers(true)); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, errMsg)
	}
	return applyProtocolDefaults(out), nil
}

func buildBaseEndpoint(
	cfg llm.ProtocolConfig,
	configuredURL, defaultURL, defaultVersionPrefix, defaultModel string,
	compaction *llm.CompactionStrategy,
) ResolvedEndpoint {
	baseURL, custom := resolveBaseURL(configuredURL, defaultURL, defaultVersionPrefix)
	return ResolvedEndpoint{
		Protocol:           cfg.Protocol(),
		BaseURL:            baseURL,
		IsCustomBaseURL:    custom,
		DefaultModel:       strings.TrimSpace(defaultModel),
		CompactionStrategy: resolveCompactionStrategy(compaction),
	}
}

func resolveCompactionStrategy(cfg *llm.CompactionStrategy) llm.CompactionStrategy {
	if cfg == nil || cfg.Mode == "" {
		return llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto}
	}
	return llm.CompactionStrategy{
		Mode:         cfg.Mode,
		SummaryModel: strings.TrimSpace(cfg.SummaryModel),
	}
}

func normalizeEndpointCommon(cfg llm.ProtocolConfig, baseURL, defaultModel string, strategy *llm.CompactionStrategy, allowInsecure bool) (string, string, *llm.CompactionStrategy, error) {
	prefix := string(cfg.Protocol())
	normURL, err := validateOptionalBaseURL(baseURL, prefix+".base_url", allowInsecure)
	if err != nil {
		return "", "", nil, err
	}
	model, err := validateOptionalToken(defaultModel, prefix+".default_model")
	if err != nil {
		return "", "", nil, err
	}
	if strategy != nil {
		strategy, err = normalizeCompactionStrategy(*strategy, prefix+".compaction_strategy")
		if err != nil {
			return "", "", nil, err
		}
	}
	return normURL, model, strategy, nil
}

func normalizeResponsesConfig(in llm.ResponsesConfig, allowInsecure bool) (llm.ProtocolConfig, error) {
	var err error
	in.BaseURL, in.DefaultModel, in.CompactionStrategy, err = normalizeEndpointCommon(in, in.BaseURL, in.DefaultModel, in.CompactionStrategy, allowInsecure)
	if err != nil {
		return nil, err
	}
	in.Organization, err = validateOptionalToken(in.Organization, "responses.organization")
	if err != nil {
		return nil, err
	}
	return in, nil
}

func missingChatEndpoint() error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "Chat Completions requires a custom endpoint", "chat_completions.base_url", apperr.ViolationRequired, "base_url is required")
}

func normalizeChatCompletionsConfig(in llm.ChatCompletionsConfig, allowInsecure bool) (llm.ProtocolConfig, error) {
	var err error
	in.BaseURL, in.DefaultModel, in.CompactionStrategy, err = normalizeEndpointCommon(in, in.BaseURL, in.DefaultModel, in.CompactionStrategy, allowInsecure)
	if err != nil {
		return nil, err
	}
	if in.BaseURL == "" {
		return nil, missingChatEndpoint()
	}
	in.Organization, err = validateOptionalToken(in.Organization, "chat_completions.organization")
	if err != nil {
		return nil, err
	}
	return in, nil
}

func normalizeMessagesConfig(in llm.MessagesConfig, allowInsecure bool) (llm.ProtocolConfig, error) {
	var err error
	in.BaseURL, in.DefaultModel, in.CompactionStrategy, err = normalizeEndpointCommon(in, in.BaseURL, in.DefaultModel, in.CompactionStrategy, allowInsecure)
	if err != nil {
		return nil, err
	}
	in.APIVersion, err = validateOptionalToken(in.APIVersion, "messages.api_version")
	if err != nil {
		return nil, err
	}
	in.BetaHeaders, err = validateBetaHeaders(in.BetaHeaders)
	if err != nil {
		return nil, err
	}
	return in, nil
}

func normalizeGeminiInteractionsConfig(in llm.GeminiInteractionsConfig, allowInsecure bool) (llm.ProtocolConfig, error) {
	var err error
	in.BaseURL, in.DefaultModel, in.CompactionStrategy, err = normalizeEndpointCommon(in, in.BaseURL, in.DefaultModel, in.CompactionStrategy, allowInsecure)
	if err != nil {
		return nil, err
	}
	in.Store = cloneOptionalBool(in.Store)
	return in, nil
}

func normalizeACPConfig(in llm.ACPConfig) (llm.ProtocolConfig, error) {
	envID, err := validateRequiredToken(in.EnvironmentID, "acp.environment_id", maxTokenLen)
	if err != nil {
		return nil, err
	}
	cmd, err := validateRequiredToken(in.Command, "acp.command", maxCommandLen)
	if err != nil {
		return nil, err
	}
	args, err := validateACPArgs(in.Args)
	if err != nil {
		return nil, err
	}
	var overrides map[string]string
	if len(in.DefaultConfigOverrides) > 0 {
		overrides, err = validateACPOverrides(in.DefaultConfigOverrides)
		if err != nil {
			return nil, err
		}
	}
	cachedOpts, err := validateACPCachedConfigOptions(in.CachedConfigOptions)
	if err != nil {
		return nil, err
	}
	var probedCaps *llm.ACPProbedCapabilities
	if in.ProbedCapabilities != nil {
		probedCaps, err = validateACPProbedCapabilities(in.ProbedCapabilities)
		if err != nil {
			return nil, err
		}
	}
	var lastProbe *llm.ACPProbeStatus
	if in.LastProbe != nil {
		lastProbe, err = validateACPProbeStatus(in.LastProbe)
		if err != nil {
			return nil, err
		}
	}
	return llm.ACPConfig{
		EnvironmentID:          envID,
		Command:                cmd,
		Args:                   args,
		DefaultConfigOverrides: overrides,
		CachedConfigOptions:    cachedOpts,
		ProbedCapabilities:     probedCaps,
		LastProbe:              lastProbe,
		EnvironmentName:        in.EnvironmentName,
		EnvironmentOnline:      in.EnvironmentOnline,
	}, nil
}

func normalizeCompactionStrategy(in llm.CompactionStrategy, field string) (*llm.CompactionStrategy, error) {
	if !in.Mode.Valid() {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid compaction_strategy mode", field+".mode", apperr.ViolationInvalidEnum, "mode must be auto or disabled")
	}
	summaryModel, err := validateOptionalToken(in.SummaryModel, field+".summary_model")
	if err != nil {
		return nil, err
	}
	return &llm.CompactionStrategy{
		Mode:         in.Mode,
		SummaryModel: summaryModel,
	}, nil
}

func validateACPCachedConfigOptions(raw []llm.ACPConfigOption) ([]llm.ACPConfigOption, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxACPCachedOptions {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many ACP cached_config_options", "acp.cached_config_options", apperr.ViolationMaxLength, "at most 64 cached ACP config options allowed")
	}
	out := make([]llm.ACPConfigOption, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, opt := range raw {
		norm, err := normalizeOneACPOption(opt, seen)
		if err != nil {
			return nil, err
		}
		out = append(out, norm)
	}
	return out, nil
}

func normalizeOneACPOption(opt llm.ACPConfigOption, seen map[string]struct{}) (llm.ACPConfigOption, error) {
	id, err := validateRequiredToken(opt.ID, "acp.cached_config_options.id", maxTokenLen)
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	if _, dup := seen[id]; dup {
		return llm.ACPConfigOption{}, apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate ACP config option id", "acp.cached_config_options.id", apperr.ViolationNotAllowed, "option ids must be unique")
	}
	seen[id] = struct{}{}
	name, err := validateOptionalDisplayName(opt.Name, "acp.cached_config_options.name")
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	category, err := validateOptionalToken(opt.Category, "acp.cached_config_options.category")
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	optType, err := validateOptionalToken(opt.Type, "acp.cached_config_options.type")
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	curVal, err := validateOptionalToken(opt.CurrentValue, "acp.cached_config_options.current_value")
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	choices, err := validateACPOptionChoices(opt.Choices)
	if err != nil {
		return llm.ACPConfigOption{}, err
	}
	return llm.ACPConfigOption{
		ID:           id,
		Name:         name,
		Category:     category,
		Type:         optType,
		CurrentValue: curVal,
		Choices:      choices,
	}, nil
}

func validateACPProbedCapabilities(in *llm.ACPProbedCapabilities) (*llm.ACPProbedCapabilities, error) {
	if in.ProtocolVersion < 0 {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_version must be non-negative", "acp.probed_capabilities.protocol_version", apperr.ViolationMinValue, "must be >= 0")
	}
	var cmds []string
	if len(in.AvailableCommands) > 0 {
		if len(in.AvailableCommands) > maxACPCachedOptions {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many available_commands", "acp.probed_capabilities.available_commands", apperr.ViolationMaxLength, "at most 64 commands allowed")
		}
		seen := make(map[string]struct{}, len(in.AvailableCommands))
		for _, raw := range in.AvailableCommands {
			cmd, err := validateRequiredToken(raw, "acp.probed_capabilities.available_commands", maxTokenLen)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[cmd]; dup {
				continue
			}
			seen[cmd] = struct{}{}
			cmds = append(cmds, cmd)
		}
	}
	return &llm.ACPProbedCapabilities{
		ProtocolVersion:            in.ProtocolVersion,
		SupportsLoadSession:        in.SupportsLoadSession,
		SupportsResumeSession:      in.SupportsResumeSession,
		SupportsSystemPromptAppend: in.SupportsSystemPromptAppend,
		SupportsCompact:            in.SupportsCompact,
		AvailableCommands:          cmds,
	}, nil
}

func validateACPProbeStatus(in *llm.ACPProbeStatus) (*llm.ACPProbeStatus, error) {
	status := in.Status
	if status == "" {
		status = llm.ACPProbeHealthUnknown
	}
	if !status.Valid() {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid ACP probe status", "acp.last_probe.status", apperr.ViolationInvalidEnum, "unsupported probe status")
	}
	latency := max(in.LatencyMS, 0)
	var probedAt *time.Time
	if in.ProbedAt != nil && !in.ProbedAt.IsZero() {
		t := in.ProbedAt.UTC()
		probedAt = &t
	}
	cwd := strings.TrimSpace(in.WorkingDirectory)
	if len(cwd) > 4096 || strings.ContainsRune(cwd, 0) {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid ACP probe working_directory", "acp.last_probe.working_directory", apperr.ViolationInvalidFormat, "must be a valid path")
	}
	return &llm.ACPProbeStatus{
		Status:           status,
		ProbedAt:         probedAt,
		LatencyMS:        latency,
		Message:          llm.SanitizeDiagnosticText(in.Message),
		WorkingDirectory: cwd,
	}, nil
}

func validateACPOptionChoices(raw []llm.ACPConfigChoice) ([]llm.ACPConfigChoice, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxACPCachedChoices {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many ACP option choices", "acp.cached_config_options.choices", apperr.ViolationMaxLength, "at most 64 choices allowed per option")
	}
	out := make([]llm.ACPConfigChoice, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, ch := range raw {
		val, err := validateRequiredToken(ch.Value, "acp.cached_config_options.choices.value", maxTokenLen)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[val]; dup {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate ACP option choice value", "acp.cached_config_options.choices.value", apperr.ViolationNotAllowed, "choice values must be unique within an option")
		}
		seen[val] = struct{}{}
		name, err := validateOptionalDisplayName(ch.Name, "acp.cached_config_options.choices.name")
		if err != nil {
			return nil, err
		}
		desc, err := validateOptionalDisplayName(ch.Description, "acp.cached_config_options.choices.description")
		if err != nil {
			return nil, err
		}
		out = append(out, llm.ACPConfigChoice{
			Value:       val,
			Name:        name,
			Description: desc,
		})
	}
	return out, nil
}

func validateRequiredToken(raw, field string, maxLen int) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationInvalidFormat, errMsgInvalidInputFmt)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, field+" is required", field, apperr.ViolationRequired, field+" is required")
	}
	if len(trimmed) > maxLen {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationMaxLength, errMsgInvalidInputFmt)
	}
	return trimmed, nil
}

func validateACPArgs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxACPArgs {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many ACP args", "acp.args", apperr.ViolationMaxLength, "at most 64 ACP arguments allowed")
	}
	out := make([]string, len(raw))
	for i, arg := range raw {
		if len(arg) > maxArgLen || strings.ContainsRune(arg, '\x00') {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid ACP arg", "acp.args", apperr.ViolationInvalidFormat, "ACP args must not contain NUL bytes or exceed maximum length")
		}
		out[i] = arg
	}
	return out, nil
}

func validateACPOverrides(raw map[string]string) (map[string]string, error) {
	if len(raw) > maxACPOverrides {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many ACP default_config_overrides", "acp.default_config_overrides", apperr.ViolationMaxLength, "at most 32 ACP default config overrides allowed")
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		normKey, err := validateRequiredToken(k, "acp.default_config_overrides", maxTokenLen)
		if err != nil {
			return nil, err
		}
		if _, dup := out[normKey]; dup {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate ACP override key", "acp.default_config_overrides", apperr.ViolationNotAllowed, "override keys must be unique after trimming")
		}
		if len(v) > maxACPOverrideValLen || strings.ContainsRune(v, '\x00') {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid ACP override value", "acp.default_config_overrides", apperr.ViolationInvalidFormat, "override values must not contain NUL bytes or exceed maximum length")
		}
		out[normKey] = v
	}
	return out, nil
}

func validateOptionalBaseURL(raw, field string, allowInsecure bool) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.ContainsFunc(raw, unicode.IsSpace) {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid base_url", field, apperr.ViolationInvalidFormat, "base_url must not contain whitespace")
	}
	if err := httpclient.ValidateExternalURL(raw, allowInsecure); err != nil {
		return "", apperr.WrapFieldError(err, llm.CodeProviderInvalidInput, "invalid base_url", field, apperr.ViolationInvalidFormat, "must be a valid external HTTPS URL")
	}
	// Adapters append paths to the base URL. Even a bare '?' or '#' would
	// turn that path into a query or fragment instead of an endpoint.
	if strings.ContainsAny(raw, "?#") {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "base_url must not contain query parameters or fragments", field, apperr.ViolationInvalidFormat, "query parameters and URL fragments are not allowed in base_url")
	}
	return raw, nil
}

func validateOptionalToken(raw, field string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationInvalidFormat, errMsgInvalidInputFmt)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxTokenLen {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationInvalidFormat, errMsgInvalidInputFmt)
	}
	return trimmed, nil
}

func validateBetaHeaders(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxBetaHeaders {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many beta_headers", "messages.beta_headers", apperr.ViolationMaxLength, "at most 16 beta headers allowed")
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" || len(trimmed) > maxTokenLen || strings.ContainsAny(trimmed, ",\r\n") || strings.ContainsFunc(trimmed, unicode.IsControl) {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid beta header token", "messages.beta_headers", apperr.ViolationInvalidFormat, "beta headers must be non-empty printable tokens without commas")
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func resolveBaseURL(configured, defaultURL, defaultVersionPrefix string) (string, bool) {
	if configured == "" {
		return defaultURL, false
	}
	normCfg, _, ok := normalizeEndpointURL(configured)
	normDefault, _, defOK := normalizeEndpointURL(defaultURL)
	if !ok || !defOK {
		return configured, true
	}
	if normCfg == normDefault || (defaultVersionPrefix != "" && normCfg == normDefault+defaultVersionPrefix) {
		return configured, false
	}
	return configured, true
}

func normalizeEndpointURL(raw string) (string, string, bool) {
	if raw == "" || strings.ContainsAny(raw, "?#") || strings.ContainsFunc(raw, unicode.IsSpace) {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || !isUsableEndpointURL(u) {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	default:
		return "", "", false
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + host + path, path, true
}

func isUsableEndpointURL(u *url.URL) bool {
	if u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	return !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && u.RawFragment == ""
}

func ensureVersionSuffix(base, path, prefix string) string {
	if strings.HasSuffix(path, prefix) {
		return base
	}
	return base + prefix
}

// CanReplayAnthropicThinking reports whether a native thinking block has
// redacted data or a signature. A signed block may have empty text.
func CanReplayAnthropicThinking(item llm.ReasoningItem) bool {
	return item.RedactedData != "" || strings.TrimSpace(item.Signature) != ""
}
