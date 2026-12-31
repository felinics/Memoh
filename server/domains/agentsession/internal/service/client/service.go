// Package client implements tenant-scoped streaming LLM inference
// and live connectivity probes over resolved provider targets.
package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	probeMaxOutputTokens = 16
	probePromptText      = "Reply with OK."
	defaultProbeTimeout  = 60 * time.Second
)

var (
	_ llm.Client     = (*Service)(nil)
	_ llm.BoundModel = (*boundModel)(nil)
)

// WireExecutor streams inference on a resolved HTTP endpoint.
type WireExecutor interface {
	Stream(ctx context.Context, target domain.ResolvedTarget, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error)
}

type remoteCompactionWire interface {
	CompactRemoteV2(ctx context.Context, target domain.ResolvedTarget, req llm.StreamRequest) (llm.RemoteCompactionResult, error)
}

// Dependencies supplies persistence, encryption, wire execution, resolver, metering, and observability handles.
type Dependencies struct {
	TenantTx                   db.TenantTransactor
	Store                      *store.Store
	Redis                      *redis.Client
	Keyring                    *crypto.Keyring
	Wire                       WireExecutor
	TargetResolver             spi.TargetResolver
	Metering                   spi.UsageMeteringHook
	AllowInsecureCustomBaseURL bool
	ProbeTimeout               time.Duration
	Logger                     *slog.Logger
}

// Service implements llm.Client with host-first target resolution, tenant DB fallback, and metering hooks.
type Service struct {
	tenantTx      db.TenantTransactor
	store         *store.Store
	loadRecord    func(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error)
	redis         *redis.Client
	cache         *providerCache
	keyring       *crypto.Keyring
	hostResolver  spi.TargetResolver
	wire          WireExecutor
	metering      spi.UsageMeteringHook
	allowInsecure bool
	probeTimeout  time.Duration
	logger        *slog.Logger
}

type boundModel struct {
	svc      *Service
	tenantID uuid.UUID
	target   domain.ResolvedTarget
	profile  llm.ModelProfile
	used     atomic.Bool
}

type clientBinding struct{ *boundModel }

// New constructs a streaming LLM client service.
func New(deps Dependencies) *Service {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	probeTimeout := deps.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultProbeTimeout
	}
	return &Service{
		tenantTx:      deps.TenantTx,
		store:         deps.Store,
		redis:         deps.Redis,
		cache:         newProviderCache(deps.Redis),
		keyring:       deps.Keyring,
		hostResolver:  deps.TargetResolver,
		wire:          deps.Wire,
		metering:      deps.Metering,
		allowInsecure: deps.AllowInsecureCustomBaseURL,
		probeTimeout:  probeTimeout,
		logger:        logger,
	}
}

// BindModel authorizes resolution and returns a single-use binding. Dispatch
// may use a different context, so the binding also checks access at Stream.
func (s *Service) BindModel(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	model string,
) (llm.BoundModel, error) {
	if err := shared.AuthorizeProvider(ctx, tenantID, public.PermProvidersWrite); err != nil {
		return nil, err
	}
	bound, err := s.bindModel(ctx, tenantID, providerID, model, actorScopedAccess(ctx))
	if err != nil {
		return nil, err
	}
	return clientBinding{bound}, nil
}

// Stream resolves the active HTTP target, streams events from the configured wire adapter,
// and emits a normalized UsageEvent to any registered metering hook.
func (s *Service) Stream(
	ctx context.Context,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	if err := shared.AuthorizeProvider(ctx, req.TenantID, public.PermProvidersWrite); err != nil {
		return llm.StreamResult{}, err
	}
	bound, err := s.bindModel(ctx, req.TenantID, req.ProviderID, req.Model, actorScopedAccess(ctx))
	if err != nil {
		return llm.StreamResult{}, err
	}
	return bound.Stream(ctx, req, onEvent)
}

// Probe executes a minimal live HTTP request against the provider to validate credentials, protocol, and TTFT.
// Non-HTTP providers such as ACP fail before model selection with CodeTransportUnsupported.
func (s *Service) Probe(ctx context.Context, in llm.ProbeProviderInput) (llm.ProbeResult, error) {
	if err := shared.AuthorizeProvider(ctx, in.TenantID, public.PermProvidersWrite); err != nil {
		return llm.ProbeResult{}, err
	}
	target, spec, err := s.resolveProbeTargetAndModel(ctx, in.TenantID, in.ProviderID, in.Model, actorScopedAccess(ctx))
	if err != nil {
		return llm.ProbeResult{}, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
	defer cancel()

	model := spec.ID
	probeMaxTokens := probeMaxOutputTokens
	if target.Endpoint.Protocol == llm.ProtocolGeminiInteractions {
		// A short probe budget can leave an interaction incomplete. Use the normal generation default.
		probeMaxTokens = 0
	} else if limit := spec.MaxOutputTokens; limit != nil && *limit > 0 && *limit < probeMaxOutputTokens {
		probeMaxTokens = int(*limit)
	}
	probeReq := llm.StreamRequest{
		TenantID:        in.TenantID,
		ProviderID:      in.ProviderID,
		Model:           model,
		Input:           []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: probePromptText}},
		MaxOutputTokens: probeMaxTokens,
	}
	if target.Capabilities.SupportsStore {
		probeReq.Store = new(false)
	}
	if capErr := EnforceStreamModelCapabilities(target.Endpoint.Protocol, spec, &probeReq); capErr != nil {
		return llm.ProbeResult{}, capErr
	}
	start := time.Now()
	res, runErr := s.wire.Stream(probeCtx, target, probeReq, func(llm.StreamEvent) error { return nil })
	elapsed := time.Since(start)
	if runErr != nil {
		wrapped := MapWireError(runErr)
		if !isLocalPreflightError(runErr) {
			s.emitUsage(ctx, buildUsageEvent(in.TenantID, target, model, spi.OperationProbe, res.Usage, res.TTFT, elapsed, runErr, wrapped))
		}
		return llm.ProbeResult{
			OK:      false,
			Model:   model,
			TTFT:    res.TTFT,
			Elapsed: elapsed,
			Message: sanitizeProbeFailure(wrapped),
		}, nil
	}
	s.emitUsage(ctx, buildUsageEvent(in.TenantID, target, res.Model, spi.OperationProbe, res.Usage, res.TTFT, res.Elapsed, nil, nil))
	return llm.ProbeResult{
		OK:      true,
		Model:   res.Model,
		TTFT:    res.TTFT,
		Elapsed: res.Elapsed,
		Message: "ok",
	}, nil
}

// SupportsRemoteCompaction reports whether the underlying wire executor supports Responses remote_v2 compaction.
func (s *Service) SupportsRemoteCompaction() bool {
	_, ok := s.wire.(remoteCompactionWire)
	return ok
}

func (s *Service) bindModel(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	model string,
	access targetAccess,
) (*boundModel, error) {
	target, resolvedModel, err := s.resolveTargetAndModel(ctx, tenantID, providerID, model, access)
	if err != nil {
		return nil, err
	}
	if err := validateBoundModelLimits(resolvedModel); err != nil {
		return nil, err
	}
	return &boundModel{
		svc:      s,
		tenantID: tenantID,
		target:   target,
		profile:  buildModelProfile(target, resolvedModel),
	}, nil
}

func validateBoundModelLimits(spec llm.ModelSpec) error {
	if err := domain.ValidateContextWindowEligible(spec); err != nil {
		return err
	}
	if spec.MaxOutputTokens != nil && *spec.MaxOutputTokens <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must be positive",
			"model", apperr.ViolationMinValue, "max_output_tokens must be positive when specified")
	}
	if spec.ContextWindow != nil && spec.InputTokenLimit != nil && *spec.InputTokenLimit > *spec.ContextWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must not exceed context_window",
			"model", apperr.ViolationMaxValue, "input_token_limit must not exceed context_window")
	}
	if spec.ContextWindow != nil && spec.MaxOutputTokens != nil && *spec.MaxOutputTokens > *spec.ContextWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not exceed context_window",
			"model", apperr.ViolationMaxValue, "max_output_tokens must not exceed context_window")
	}
	if spec.EffectiveContextWindowPercent != nil {
		if *spec.EffectiveContextWindowPercent < 1 {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effective_context_window_percent must be between 1 and 100",
				"model", apperr.ViolationMinValue, "effective_context_window_percent must be between 1 and 100 when specified")
		}
		if *spec.EffectiveContextWindowPercent > 100 {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effective_context_window_percent must be between 1 and 100",
				"model", apperr.ViolationMaxValue, "effective_context_window_percent must be between 1 and 100 when specified")
		}
	}
	if spec.AutoCompactionTokenLimit != nil && *spec.AutoCompactionTokenLimit <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "auto_compaction_token_limit must be positive",
			"model", apperr.ViolationMinValue, "auto_compaction_token_limit must be positive when specified")
	}
	return nil
}

func (s *Service) resolveTargetAndModel(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	reqModel string,
	access targetAccess,
) (domain.ResolvedTarget, llm.ModelSpec, error) {
	if err := domain.ValidateTenantAndProvider(tenantID, providerID); err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	if s == nil || s.wire == nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM wire executor is not configured")
	}
	target, err := s.resolveActiveTarget(ctx, tenantID, providerID, access)
	if err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	model, err := target.BindModel(reqModel)
	if err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	return target, model, nil
}

func (s *Service) resolveProbeTargetAndModel(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	reqModel string,
	access targetAccess,
) (domain.ResolvedTarget, llm.ModelSpec, error) {
	if err := domain.ValidateTenantAndProvider(tenantID, providerID); err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	if s == nil || s.wire == nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM wire executor is not configured")
	}
	target, err := s.resolveActiveTarget(ctx, tenantID, providerID, access)
	if err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	modelName, err := domain.ValidateModelName(reqModel, "model")
	if err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	if modelName == "" && target.Endpoint.DefaultModel == "" && len(target.Models) > 0 {
		modelName = firstProbeModelID(target.Endpoint.Protocol, target.Models)
	}
	model, err := target.BindModel(modelName)
	if err != nil {
		return domain.ResolvedTarget{}, llm.ModelSpec{}, err
	}
	return target, model, nil
}

func firstProbeModelID(protocol llm.Protocol, models []llm.ModelSpec) string {
	if len(models) == 0 {
		return ""
	}
	if protocol == llm.ProtocolDeepSeekResponses {
		for _, m := range models {
			if _, err := m.ResolveDeepSeekEffort(""); err == nil {
				return m.ID
			}
		}
	}
	return models[0].ID
}

func (s *Service) resolveActiveTarget(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	access targetAccess,
) (domain.ResolvedTarget, error) {
	raw, handled, err := s.hostTarget(ctx, tenantID, providerID)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	if handled {
		return s.prepareHostTarget(raw)
	}
	return s.resolveStoredTarget(ctx, tenantID, providerID, access)
}

func (s *Service) emitUsage(ctx context.Context, ev spi.UsageEvent) {
	if s.metering == nil {
		return
	}
	// Detach metering from transient caller cancellation while preserving OTel trace context.
	emitCtx := context.WithoutCancel(ctx)
	defer func() {
		if r := recover(); r != nil {
			s.logger.ErrorContext(emitCtx, "llmrequests_metering_hook_panic",
				slog.String("tenant_id", ev.TenantID.String()),
				slog.String("provider_id", ev.ProviderID.String()),
			)
		}
	}()
	s.metering.RecordUsage(emitCtx, ev)
}

func (b clientBinding) Stream(ctx context.Context, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	if err := shared.AuthorizeProvider(ctx, b.tenantID, public.PermProvidersWrite); err != nil {
		return llm.StreamResult{}, err
	}
	return b.boundModel.Stream(ctx, req, onEvent)
}

// CompactRemoteV2 authorizes and executes one OpenAI Responses remote_v2 compaction request.
func (b clientBinding) CompactRemoteV2(ctx context.Context, req llm.StreamRequest) (llm.RemoteCompactionResult, error) {
	if err := shared.AuthorizeProvider(ctx, b.tenantID, public.PermProvidersWrite); err != nil {
		return llm.RemoteCompactionResult{}, err
	}
	return b.boundModel.CompactRemoteV2(ctx, req)
}

func (b *boundModel) Profile() llm.ModelProfile {
	profile := b.profile
	profile.Model = domain.CloneModelSpec(profile.Model)
	return profile
}

func (b *boundModel) Stream(
	ctx context.Context,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	target, err := b.acquireTarget(req.TenantID, req.ProviderID, req.Model)
	if err != nil {
		return llm.StreamResult{}, err
	}
	model := b.profile.Model.ID
	req.TenantID = b.tenantID
	req.ProviderID = target.ProviderID
	req.Model = model
	if req.Store == nil && target.Endpoint.DefaultStore != nil && target.Capabilities.SupportsStore {
		req.Store = new(*target.Endpoint.DefaultStore)
	}
	if err := EnforceStreamModelCapabilities(target.Endpoint.Protocol, b.profile.Model, &req); err != nil {
		return llm.StreamResult{}, err
	}

	start := time.Now()
	res, runErr := b.svc.wire.Stream(ctx, target, req, wrapUsageEventCallback(onEvent))
	if runErr != nil {
		wrapped := MapWireError(runErr)
		if !isLocalPreflightError(runErr) {
			elapsed := res.Elapsed
			if elapsed <= 0 {
				elapsed = time.Since(start)
			}
			b.svc.emitUsage(ctx, buildUsageEvent(b.tenantID, target, model, spi.OperationStream, res.Usage, res.TTFT, elapsed, runErr, wrapped))
		}
		return llm.StreamResult{}, wrapped
	}
	b.svc.emitUsage(ctx, buildUsageEvent(b.tenantID, target, res.Model, spi.OperationStream, res.Usage, res.TTFT, res.Elapsed, nil, nil))
	return res, nil
}

// CompactRemoteV2 executes one OpenAI Responses remote_v2 compaction call using the bound target.
func (b *boundModel) CompactRemoteV2(ctx context.Context, req llm.StreamRequest) (llm.RemoteCompactionResult, error) {
	compactor, ok := b.svc.wire.(remoteCompactionWire)
	if !ok || b.profile.Protocol != llm.ProtocolResponses {
		return llm.RemoteCompactionResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider does not support Responses remote_v2 compaction")
	}
	target, err := b.acquireTarget(req.TenantID, req.ProviderID, req.Model)
	if err != nil {
		return llm.RemoteCompactionResult{}, err
	}
	req.TenantID = b.tenantID
	req.ProviderID = target.ProviderID
	req.Model = b.profile.Model.ID
	if err := EnforceStreamModelCapabilities(target.Endpoint.Protocol, b.profile.Model, &req); err != nil {
		return llm.RemoteCompactionResult{}, err
	}
	res, runErr := compactor.CompactRemoteV2(ctx, target, req)
	if runErr != nil {
		return llm.RemoteCompactionResult{}, MapWireError(runErr)
	}
	return res, nil
}

func (b *boundModel) acquireTarget(tenantID uuid.UUID, providerID llm.ProviderID, model string) (domain.ResolvedTarget, error) {
	if tenantID != uuid.Nil() && tenantID != b.tenantID {
		return domain.ResolvedTarget{}, boundFieldMismatch("tenant_id")
	}
	if !providerID.IsZero() && providerID != b.target.ProviderID {
		return domain.ResolvedTarget{}, boundFieldMismatch("provider_id")
	}
	normModel, err := domain.ValidateModelName(model, "model")
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	if normModel != "" && normModel != b.profile.Model.ID {
		return domain.ResolvedTarget{}, boundFieldMismatch("model")
	}
	if !b.used.CompareAndSwap(false, true) {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderInvalidInput, "bound model may only be used for a single operation")
	}
	target := b.target
	b.target.Credential = spi.ResolvedCredential{}
	return target, nil
}

func boundFieldMismatch(field string) error {
	return apperr.FieldError(
		llm.CodeProviderInvalidInput,
		"request "+field+" does not match bound model",
		field,
		apperr.ViolationMismatch,
		field+" must be empty or match the bound model",
	)
}

func buildModelProfile(target domain.ResolvedTarget, modelSpec llm.ModelSpec) llm.ModelProfile {
	return llm.ModelProfile{
		Protocol:       target.Endpoint.Protocol,
		EndpointDigest: target.EndpointDigest,
		Model:          domain.CloneModelSpec(modelSpec),
		Stateful:       target.Capabilities.SupportsContinuation && (target.Endpoint.DefaultStore == nil || *target.Endpoint.DefaultStore),
		Capabilities:   target.Capabilities,
		Compaction:     target.Endpoint.CompactionStrategy,
	}
}

func wrapUsageEventCallback(onEvent func(llm.StreamEvent) error) func(llm.StreamEvent) error {
	if onEvent == nil {
		return nil
	}
	return func(ev llm.StreamEvent) error {
		switch v := ev.(type) {
		case llm.UsageEvent:
			v.Usage = cloneUsage(v.Usage)
			ev = v
		case *llm.UsageEvent:
			if v != nil {
				copied := *v
				copied.Usage = cloneUsage(v.Usage)
				ev = &copied
			}
		}
		return onEvent(ev)
	}
}

func buildUsageEvent(
	tenantID uuid.UUID,
	target domain.ResolvedTarget,
	model string,
	op spi.Operation,
	usage llm.Usage,
	ttft, elapsed time.Duration,
	rawErr, wrappedErr error,
) spi.UsageEvent {
	ev := spi.UsageEvent{
		TenantID:   tenantID,
		ProviderID: target.ProviderID,
		Protocol:   target.Endpoint.Protocol,
		Model:      model,
		Operation:  op,
		Usage:      cloneUsage(usage),
		TTFT:       ttft,
		Elapsed:    elapsed,
	}
	if isConsumerError(rawErr) {
		ev.ErrorCode = llm.CodeConsumerAborted
		return ev
	}
	if pe, ok := errors.AsType[*llm.ProtocolError](wrappedErr); ok {
		ev.StatusCode = pe.StatusCode
	}
	if wrappedErr != nil || rawErr != nil {
		if ae, ok := errors.AsType[*apperr.Error](wrappedErr); ok {
			ev.ErrorCode = ae.Code
		} else {
			ev.ErrorCode = llm.CodeUpstreamFailed
		}
	}
	return ev
}

func cloneUsage(in llm.Usage) llm.Usage {
	return llm.Usage{
		InputTokens:         cloneTokenCount(in.InputTokens),
		OutputTokens:        cloneTokenCount(in.OutputTokens),
		CachedTokens:        cloneTokenCount(in.CachedTokens),
		CacheCreationTokens: cloneTokenCount(in.CacheCreationTokens),
		ReasoningTokens:     cloneTokenCount(in.ReasoningTokens),
		TotalTokens:         cloneTokenCount(in.TotalTokens),
	}
}

// Preserve reported zero while mapping missing and negative upstream sentinels to nil.
func cloneTokenCount(v *int64) *int64 {
	if v == nil || *v < 0 {
		return nil
	}
	return new(*v)
}

func isConsumerError(err error) bool {
	_, ok := errors.AsType[*domain.ConsumerError](err)
	return ok
}

func isLocalPreflightError(err error) bool {
	if isConsumerError(err) {
		return false
	}
	_, ok := errors.AsType[*apperr.Error](err)
	return ok
}

// MapWireError maps inference and catalog failures to application errors,
// preserving consumer errors and the upstream retry policy.
func MapWireError(err error) error {
	if err == nil {
		return nil
	}
	if ce, ok := errors.AsType[*domain.ConsumerError](err); ok {
		return ce.Err
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return ae
	}
	if errors.Is(err, context.Canceled) {
		return apperr.Wrap(err, apperr.KindCanceled, llm.CodeUpstreamFailed, "LLM request canceled")
	}
	if domain.IsTimeout(err) {
		return apperr.Wrap(err, apperr.KindTimeout, llm.CodeUpstreamFailed, "LLM request timed out").WithRetryable(true)
	}
	pe, isProtocol := errors.AsType[*llm.ProtocolError](err)
	if isProtocol {
		if pe.ContinuationUnsupported {
			return apperr.Wrap(pe, apperr.KindPrecondition, llm.CodeContinuationUnsupported, "upstream does not support continuation")
		}
		if pe.ContinuationExpired {
			return apperr.Wrap(pe, apperr.KindPrecondition, llm.CodeContinuationExpired, "upstream LLM continuation expired or not found")
		}
		if pe.ContextWindowExceeded {
			return apperr.Wrap(pe, apperr.KindPrecondition, llm.CodeContextWindowExceeded, "prompt exceeds model context window")
		}
		if pe.StatusCode == http.StatusTooManyRequests {
			return apperr.Wrap(pe, apperr.KindRateLimited, llm.CodeUpstreamFailed, "upstream LLM rate limit exceeded").WithRetryable(pe.Retryable)
		}
		return apperr.Wrap(pe, apperr.KindDependency, llm.CodeUpstreamFailed, "upstream LLM request failed").WithRetryable(pe.Retryable)
	}
	return apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "upstream LLM transport error").WithRetryable(true)
}

func sanitizeProbeFailure(err error) string {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		if ae.Kind == apperr.KindCanceled {
			return "probe canceled"
		}
		if ae.Kind == apperr.KindTimeout {
			return "probe timed out"
		}
	}
	if _, ok := errors.AsType[*llm.ProtocolError](err); ok {
		return llm.FormatUpstreamFailureSummary(err)
	}
	return "upstream connection failed"
}

// EnforceStreamModelCapabilities validates input and resolves request controls
// against the exact model selected for this operation.
func EnforceStreamModelCapabilities(protocol llm.Protocol, spec llm.ModelSpec, req *llm.StreamRequest) error {
	if err := validateModelOptions(protocol, spec, req); err != nil {
		return err
	}
	if spec.SupportsTools != nil && !*spec.SupportsTools && len(req.Tools) > 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "selected model does not support function tools", "tools", apperr.ViolationNotAllowed, "model catalog declares supports_tools=false")
	}
	if spec.SupportsVision != nil && !*spec.SupportsVision && inputHasVision(req.Input) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "selected model does not support image/vision inputs", "input", apperr.ViolationNotAllowed, "model catalog declares supports_vision=false")
	}
	return enforceCatalogMaxOutputTokens(protocol, spec.MaxOutputTokens, req)
}

func validateModelOptions(protocol llm.Protocol, spec llm.ModelSpec, req *llm.StreamRequest) error {
	tier := req.ServiceTier
	if !tier.ValidFor(protocol) || tier.IsExplicit() && !slices.Contains(spec.ServiceTiers, tier) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported service tier for selected model", "service_tier", apperr.ViolationNotAllowed, "select an advertised tier or use standard routing")
	}
	if protocol == llm.ProtocolDeepSeekResponses {
		if req.Temperature != nil {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "DeepSeek Responses does not support temperature", "temperature", apperr.ViolationNotAllowed, "omit temperature")
		}
		effort, err := spec.ResolveDeepSeekEffort(req.ReasoningEffort)
		if err != nil {
			return err
		}
		req.ReasoningEffort = effort
		return nil
	}
	if spec.SupportsReasoning != nil && !*spec.SupportsReasoning && hasReasoningControl(*req) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "selected model does not support reasoning controls", "reasoning_effort", apperr.ViolationNotAllowed, "model catalog declares supports_reasoning=false")
	}
	effort := req.ReasoningEffort
	if effort != "" && effort != llm.ReasoningEffortAuto && spec.Effort != nil && !slices.Contains(spec.Effort.SupportedLevels, effort) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported reasoning level for selected model", "reasoning_effort", apperr.ViolationNotAllowed, "select an advertised reasoning level")
	}
	return nil
}

func enforceCatalogMaxOutputTokens(protocol llm.Protocol, limit *int64, req *llm.StreamRequest) error {
	effective, err := req.EffectiveMaxOutputTokens(protocol, limit)
	if err != nil {
		return err
	}
	req.MaxOutputTokens = effective
	return nil
}

func hasReasoningControl(req llm.StreamRequest) bool {
	if req.ThinkingBudgetTokens > 0 || req.IncludeEncryptedReasoning || req.ReasoningSummary != "" {
		return true
	}
	return req.ReasoningEffort != "" && req.ReasoningEffort != llm.ReasoningEffortAuto
}

func inputHasVision(items []llm.InputItem) bool {
	return slices.ContainsFunc(items, itemHasVision)
}

func itemHasVision(raw llm.InputItem) bool {
	switch it := raw.(type) {
	case llm.MessageItem:
		return slices.ContainsFunc(it.Parts, llm.ContentPart.IsImage)
	case *llm.MessageItem:
		return it != nil && slices.ContainsFunc(it.Parts, llm.ContentPart.IsImage)
	case llm.ToolResultItem:
		return slices.ContainsFunc(it.Parts, llm.ContentPart.IsImage)
	case *llm.ToolResultItem:
		return it != nil && slices.ContainsFunc(it.Parts, llm.ContentPart.IsImage)
	case llm.UnknownItem:
		return unknownItemHasVision(it)
	case *llm.UnknownItem:
		return it != nil && unknownItemHasVision(*it)
	default:
		return false
	}
}

func unknownItemHasVision(item llm.UnknownItem) bool {
	if len(item.Raw) == 0 {
		return false
	}
	switch {
	case item.Protocol.IsResponses():
		return responsesUnknownHasVision(item.Raw)
	case item.Protocol == llm.ProtocolMessages:
		return messagesUnknownHasVision(item.Raw)
	case item.Protocol == llm.ProtocolGeminiInteractions:
		return interactionsUnknownHasVision(item.Raw)
	default:
		return false
	}
}

func responsesUnknownHasVision(raw jsontext.Value) bool {
	var msg struct {
		Type    string         `json:"type"`
		Content jsontext.Value `json:"content"`
		Output  jsontext.Value `json:"output"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return false
	}
	var field jsontext.Value
	switch msg.Type {
	case "message":
		field = msg.Content
	case "function_call_output":
		field = msg.Output
	default:
		return false
	}
	if field.Kind() != '[' {
		return false
	}
	type rawPart struct {
		Type     string `json:"type"`
		FileURL  string `json:"file_url"`
		FileData string `json:"file_data"`
	}
	var parts []rawPart
	if json.Unmarshal(field, &parts) != nil {
		return false
	}
	return slices.ContainsFunc(parts, func(p rawPart) bool {
		if p.Type == "input_image" {
			return true
		}
		if p.Type != "input_file" {
			return false
		}
		return (llm.ContentPart{
			Type: llm.ContentPartTypeFile,
			URL:  p.FileURL,
			Data: p.FileData,
		}).IsImage()
	})
}

func messagesUnknownHasVision(raw jsontext.Value) bool {
	var blk struct {
		Type   string `json:"type"`
		Source struct {
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if json.Unmarshal(raw, &blk) != nil {
		return false
	}
	if blk.Type == "image" {
		return true
	}
	if blk.Type != "document" {
		return false
	}
	return (llm.ContentPart{
		Type:     llm.ContentPartTypeFile,
		MIMEType: blk.Source.MediaType,
		Data:     blk.Source.Data,
		URL:      blk.Source.URL,
	}).IsImage()
}

func interactionsUnknownHasVision(raw jsontext.Value) bool {
	var step struct {
		Type    string         `json:"type"`
		Content jsontext.Value `json:"content"`
		Result  jsontext.Value `json:"result"`
	}
	if json.Unmarshal(raw, &step) != nil {
		return false
	}
	var field jsontext.Value
	switch step.Type {
	case "user_input", "model_output":
		field = step.Content
	case "function_result":
		field = step.Result
	default:
		return false
	}
	if field.Kind() != '[' {
		return false
	}
	type rawPart struct {
		Type     string `json:"type"`
		MIMEType string `json:"mime_type"`
		URI      string `json:"uri"`
		Data     string `json:"data"`
	}
	var parts []rawPart
	if json.Unmarshal(field, &parts) != nil {
		return false
	}
	return slices.ContainsFunc(parts, func(p rawPart) bool {
		if p.Type == "image" {
			return true
		}
		if p.Type != "document" && p.Type != "file" {
			return false
		}
		return (llm.ContentPart{
			Type:     llm.ContentPartTypeFile,
			MIMEType: p.MIMEType,
			Data:     p.Data,
			URL:      p.URI,
		}).IsImage()
	})
}
