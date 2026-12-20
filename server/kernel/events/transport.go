package events

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"slices"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsingressv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1/eventsingressv1connect"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	// HeaderEventPeer identifies the calling peer on internal EventIngressService/Deliver RPCs.
	HeaderEventPeer = "X-Memoh-Event-Peer"
	// HeaderEventPeerAuth carries an optional per-peer shared secret on internal EventIngressService/Deliver RPCs.
	HeaderEventPeerAuth = "X-Memoh-Event-Peer-Token"

	ingressServiceShortName = "EventIngressService"
	codeIngressPeerDenied   = "events.ingress_peer_denied"
	codeIngressInvalidInput = "events.ingress_invalid_input"
	codeIngressUnavailable  = "events.ingress_unavailable"
	metricIngressReceived   = "events.ingress.received"
	attrPeer                = "peer"
	ingressOutcomeAccepted  = "accepted"
	ingressOutcomeDedup     = "deduplicated"
	ingressOutcomeDenied    = "denied"
	ingressOutcomeInvalid   = "invalid"
	ingressOutcomeFailed    = "failed"
)

var (
	_ EventTransport                                    = (*ConnectTransport)(nil)
	_ eventsingressv1connect.EventIngressServiceHandler = (*IngressHandler)(nil)

	// ErrTransportSubscribeUnsupported indicates a publish-only EventTransport was asked to register a subscription.
	ErrTransportSubscribeUnsupported = errors.New("events: transport does not support local subscriptions")
)

// TransportSubSpec configures an error-driven consumer subscription on an EventTransport.
type TransportSubSpec struct {
	// ConsumerName uniquely identifies the durable logical consumer.
	ConsumerName string
	// EventTypes lists the versioned CloudEvents types routed to the consumer.
	EventTypes []string
}

// EventTransport is the narrow 2-method error-driven cross-process event transport seam.
// Consumer callbacks communicate delivery outcomes strictly via their returned error:
//   - nil: acknowledge delivery
//   - IsTerminal(err): permanently reject/cancel without retry
//   - any other non-nil error: negative-acknowledge and schedule retry
type EventTransport interface {
	// Publish pushes a validated CloudEvent to the transport destination.
	Publish(ctx context.Context, evt StoredEvent) error
	// Subscribe attaches an error-driven consumer callback and returns a close function releasing resources.
	Subscribe(ctx context.Context, spec TransportSubSpec, handle func(context.Context, StoredEvent) error) (func(context.Context) error, error)
}

// ConnectTransportOption customizes ConnectTransport construction.
type ConnectTransportOption func(*connectTransportOptions)

type connectTransportOptions struct {
	httpClient    connecthttp.HTTPClient
	otelOpts      []otelconnect.Option
	localRegistry *SubscriberRegistry
}

// ConnectTransport implements EventTransport over the internal :19090 EventIngressService ConnectRPC endpoint.
type ConnectTransport struct {
	localPeerName string
	peerToken     string
	client        eventsingressv1connect.EventIngressServiceClient
	localRegistry *SubscriberRegistry
}

// IngressOption customizes IngressHandler construction.
type IngressOption func(*IngressHandler)

// IngressHandler serves :19090 EventIngressService/Deliver RPCs.
// It strictly enforces fail-closed peer authority allowlists and CloudEvents v1.0 invariants, then performs
// a fast idempotent enqueue into public.river_job (LocalOnly: true) without executing subscribers inline.
type IngressHandler struct {
	enqueuer        jobs.Enqueuer
	policies        map[string]IngressPeerPolicy
	subscribers     *SubscriberRegistry
	now             func() time.Time
	logger          *slog.Logger
	meterProvider   metric.MeterProvider
	receivedCounter metric.Int64Counter
}

// WithConnectHTTPClient overrides the HTTP client used by ConnectTransport outbound RPC calls.
func WithConnectHTTPClient(client connecthttp.HTTPClient) ConnectTransportOption {
	return func(o *connectTransportOptions) {
		if client != nil {
			o.httpClient = client
		}
	}
}

// WithConnectOTelOptions appends OpenTelemetry interceptor options to outbound ConnectTransport clients.
func WithConnectOTelOptions(opts ...otelconnect.Option) ConnectTransportOption {
	return func(o *connectTransportOptions) {
		o.otelOpts = append(o.otelOpts, opts...)
	}
}

// WithConnectSubscriberRegistry binds a local SubscriberRegistry so ConnectTransport.Subscribe
// registers error-driven consumers executed by the receiver's RelayWorker and DeliverWorker.
func WithConnectSubscriberRegistry(reg *SubscriberRegistry) ConnectTransportOption {
	return func(o *connectTransportOptions) {
		o.localRegistry = reg
	}
}

// NewConnectTransport constructs a ConnectRPC-backed EventTransport targeting peerCfg's :19090 EventIngressService.
func NewConnectTransport(localPeerName string, peerCfg OutboundPeerConfig, opts ...ConnectTransportOption) (*ConnectTransport, error) {
	peerName := strings.TrimSpace(localPeerName)
	if peerName == "" {
		return nil, errors.New("events: ConnectTransport requires non-empty localPeerName")
	}
	resolved := peerCfg.resolve()
	if err := resolved.Client.Validate(); err != nil {
		return nil, fmt.Errorf("events: invalid outbound peer client config (%s): %w", resolved.Name, err)
	}
	if resolved.Client.SharedSecret.IsEmpty() {
		return nil, fmt.Errorf("events: outbound peer (%s) requires non-empty client.shared_secret", resolved.Name)
	}
	var cfg connectTransportOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	httpClient := cfg.httpClient
	if httpClient == nil {
		httpClient = rpckit.NewHTTPClient(resolved.Client)
	}
	interceptor := rpckit.NewClientInterceptor(resolved.Client, cfg.otelOpts...)
	connectClient := rpckit.NewClientWithInterceptors(
		httpClient,
		resolved.Client.BaseURL,
		[]connect.ClientInterceptor{interceptor},
	)
	return &ConnectTransport{
		localPeerName: peerName,
		peerToken:     resolved.PeerToken.ExposeSecret(),
		client:        eventsingressv1connect.NewEventIngressServiceClient(connectClient),
		localRegistry: cfg.localRegistry,
	}, nil
}

// NewPeerTransports constructs a map of peer name -> EventTransport from configured outbound peers.
func NewPeerTransports(localPeerName string, peers []OutboundPeerConfig, opts ...ConnectTransportOption) (map[string]EventTransport, error) {
	if len(peers) == 0 {
		return map[string]EventTransport{}, nil
	}
	out := make(map[string]EventTransport, len(peers))
	for _, peer := range peers {
		resolved := peer.resolve()
		if resolved.Name == "" {
			return nil, errors.New("events: outbound peer name must not be empty")
		}
		if _, dup := out[resolved.Name]; dup {
			return nil, fmt.Errorf("events: duplicate outbound peer name %q", resolved.Name)
		}
		tr, err := NewConnectTransport(localPeerName, resolved, opts...)
		if err != nil {
			return nil, err
		}
		out[resolved.Name] = tr
	}
	return out, nil
}

// Publish validates evt and pushes it to the remote :19090 EventIngressService/Deliver RPC.
// Permanent protocol or authorization rejections (InvalidArgument, PermissionDenied, FailedPrecondition)
// are wrapped with Terminal so callers cancel without futile retries.
func (t *ConnectTransport) Publish(ctx context.Context, evt StoredEvent) error {
	if t == nil || t.client == nil {
		return errors.New("events: ConnectTransport is not configured")
	}
	if err := evt.Validate(); err != nil {
		return Terminal(err)
	}
	if strings.TrimSpace(evt.Source) == "" {
		return Terminal(fmt.Errorf("%w: event source is required", ErrInvalidEvent))
	}
	req, err := deliverRequestFromStoredEvent(evt)
	if err != nil {
		return Terminal(err)
	}
	callCtx := attachPeerHeaders(ctx, t.localPeerName, t.peerToken)
	if _, err := t.client.Deliver(callCtx, req); err != nil {
		return classifyConnectPublishError(err)
	}
	return nil
}

// Subscribe attaches an error-driven consumer callback to the transport's local SubscriberRegistry.
// Publish-only ConnectTransports constructed without WithConnectSubscriberRegistry return ErrTransportSubscribeUnsupported.
func (t *ConnectTransport) Subscribe(
	_ context.Context,
	spec TransportSubSpec,
	handle func(context.Context, StoredEvent) error,
) (func(context.Context) error, error) {
	if t == nil || t.localRegistry == nil {
		return nil, ErrTransportSubscribeUnsupported
	}
	name := strings.TrimSpace(spec.ConsumerName)
	if name == "" {
		return nil, errors.New("events: Subscribe requires non-empty ConsumerName")
	}
	if handle == nil {
		return nil, errors.New("events: Subscribe requires non-nil handler")
	}
	if len(spec.EventTypes) == 0 {
		return nil, errors.New("events: Subscribe requires at least one EventType")
	}
	t.localRegistry.Register(Subscriber{
		Name:       name,
		EventTypes: slices.Clone(spec.EventTypes),
		Handler:    EffectHandler(handle),
	})
	return func(context.Context) error {
		t.localRegistry.Unregister(name)
		return nil
	}, nil
}

// WithIngressClock overrides the clock used by IngressHandler when occurred_at is omitted.
func WithIngressClock(now func() time.Time) IngressOption {
	return func(h *IngressHandler) {
		if now != nil {
			h.now = now
		}
	}
}

// WithIngressLogger attaches an optional structured logger to IngressHandler.
func WithIngressLogger(logger *slog.Logger) IngressOption {
	return func(h *IngressHandler) {
		if logger != nil {
			h.logger = logger
		}
	}
}

// WithIngressMeterProvider overrides the OTel MeterProvider used by IngressHandler metrics.
func WithIngressMeterProvider(mp metric.MeterProvider) IngressOption {
	return func(h *IngressHandler) {
		if mp != nil {
			h.meterProvider = mp
		}
	}
}

// WithIngressTopology binds a local SubscriberRegistry so IngressHandler stamps sorted
// ExpectedConsumers onto enqueued LocalOnly OutboxEventJobArgs for rolling-upgrade skew protection.
func WithIngressTopology(subscribers *SubscriberRegistry) IngressOption {
	return func(h *IngressHandler) {
		if subscribers != nil {
			h.subscribers = subscribers
		}
	}
}

// NewIngressHandler constructs a fail-closed EventIngressService handler backed by enqueuer.
// Passing an empty policies slice rejects every inbound peer with PermissionDenied.
func NewIngressHandler(enqueuer jobs.Enqueuer, policies []IngressPeerPolicy, opts ...IngressOption) *IngressHandler {
	h := &IngressHandler{
		enqueuer: enqueuer,
		policies: cloneIngressPolicies(policies),
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	mp := h.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(eventsScopeName).Int64Counter(
		metricIngressReceived,
		metric.WithUnit(metricUnitEvent),
		metric.WithDescription("Count of inbound cross-process domain event ingress RPCs by peer and outcome."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("events: create ingress counter: %w", err))
	} else {
		h.receivedCounter = cnt
	}
	return h
}

// RegisterInternal mounts memoh.events.ingress.v1.EventIngressService onto an internal-plane ServiceRegistrar and Router,
// satisfying app.InternalMounter for container-driven bootstrap assembly.
func (h *IngressHandler) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	MountIngressService(reg, router, h)
}

// MountIngressService mounts memoh.events.ingress.v1.EventIngressService onto an internal-plane ServiceRegistrar and Router.
func MountIngressService(reg *rpckit.ServiceRegistrar, router *httpkit.Router, handler *IngressHandler) {
	if reg == nil || router == nil || handler == nil {
		return
	}
	sd := (&eventsingressv1.DeliverRequest{}).ProtoReflect().Descriptor().ParentFile().Services().ByName(ingressServiceShortName)
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		eventsingressv1connect.RegisterEventIngressServiceHandler(srv, handler)
	})
}

// Deliver authorizes the calling peer against its fail-closed allowlist, validates the CloudEvents v1.0
// envelope, and idempotently enqueues a single LocalOnly OutboxEventJobArgs into QueueEventRelay.
func (h *IngressHandler) Deliver(
	ctx context.Context,
	req *eventsingressv1.DeliverRequest,
) (*eventsingressv1.DeliverResponse, error) {
	if req == nil {
		h.recordMetric(ctx, "", "", ingressOutcomeInvalid)
		return nil, apperr.FieldError(codeIngressInvalidInput, "deliver request is required", "request", apperr.ViolationRequired, "request is required")
	}

	peerName, peerToken := extractPeerHeaders(ctx)
	if err := h.authorizePeer(peerName, peerToken, req.GetSource(), req.GetEventType()); err != nil {
		h.recordMetric(ctx, peerName, req.GetEventType(), ingressOutcomeDenied)
		if h.logger != nil {
			h.logger.WarnContext(ctx, "domain_event_ingress_denied",
				slog.String("peer_name", peerName),
				slog.String("event_source", strings.TrimSpace(req.GetSource())),
				slog.String("event_type", strings.TrimSpace(req.GetEventType())),
			)
		}
		return nil, err
	}

	args, err := h.parseDeliverRequest(ctx, req)
	if err != nil {
		h.recordMetric(ctx, peerName, req.GetEventType(), ingressOutcomeInvalid)
		return nil, err
	}
	if h.enqueuer == nil {
		h.recordMetric(ctx, peerName, args.EventType, ingressOutcomeFailed)
		return nil, apperr.New(apperr.KindDependency, codeIngressUnavailable, "event ingress enqueuer is not configured").WithRetryable(true)
	}

	res, err := h.enqueuer.Insert(ctx, args, ingressInsertOpts())
	if err != nil {
		h.recordMetric(ctx, peerName, args.EventType, ingressOutcomeFailed)
		return nil, apperr.Wrap(err, apperr.KindDependency, codeIngressUnavailable, "failed to enqueue inbound domain event").WithRetryable(true)
	}

	outcome := ingressOutcomeAccepted
	if res.Deduplicated {
		outcome = ingressOutcomeDedup
	}
	h.recordMetric(ctx, peerName, args.EventType, outcome)
	if h.logger != nil {
		h.logger.InfoContext(ctx, "domain_event_ingress_accepted",
			slog.String("peer_name", peerName),
			slog.String("event_id", args.EventID.String()),
			slog.String("event_type", args.EventType),
			slog.String("scope", args.Scope.String()),
			slog.Bool("deduplicated", res.Deduplicated),
		)
	}
	return &eventsingressv1.DeliverResponse{
		Deduplicated: res.Deduplicated,
	}, nil
}

func (h *IngressHandler) authorizePeer(peerName, peerToken, source, eventType string) error {
	if peerName == "" {
		return apperr.New(apperr.KindPermissionDenied, codeIngressPeerDenied, "event ingress peer identity header is required")
	}
	policy, ok := h.policies[peerName]
	if !ok {
		return apperr.New(apperr.KindPermissionDenied, codeIngressPeerDenied, "event ingress peer is not authorized")
	}
	if !policy.SharedSecret.IsEmpty() {
		expected := []byte(policy.SharedSecret.ExposeSecret())
		if subtle.ConstantTimeCompare([]byte(peerToken), expected) != 1 {
			return apperr.New(apperr.KindPermissionDenied, codeIngressPeerDenied, "event ingress peer token is invalid")
		}
	}
	if !policy.Authorizes(source, eventType) {
		return apperr.New(apperr.KindPermissionDenied, codeIngressPeerDenied, "event ingress peer is not authorized for source or event type")
	}
	return nil
}

func (h *IngressHandler) parseDeliverRequest(
	ctx context.Context,
	req *eventsingressv1.DeliverRequest,
) (OutboxEventJobArgs, error) {
	eventID, source, eventType, err := validateDeliverMetadata(req)
	if err != nil {
		return OutboxEventJobArgs{}, err
	}
	scope, tenantID, scopeErr := parseProtoScopeAndTenant(req.GetScope(), req.GetTenantId())
	if scopeErr != nil {
		return OutboxEventJobArgs{}, scopeErr
	}
	payload, payloadErr := validateDeliverPayload(req.GetPayloadJson())
	if payloadErr != nil {
		return OutboxEventJobArgs{}, payloadErr
	}
	occurredAt := h.now().UTC()
	if ts := req.GetOccurredAt(); ts != nil && ts.IsValid() {
		occurredAt = ts.AsTime().UTC()
	}

	return OutboxEventJobArgs{
		EventID:           eventID,
		Source:            source,
		EventType:         eventType,
		Scope:             scope,
		TenantID:          tenantID,
		Subject:           strings.TrimSpace(req.GetSubject()),
		OccurredAt:        occurredAt,
		TraceParent:       CaptureTraceParent(ctx, req.GetTraceParent()),
		TraceState:        CaptureTraceState(ctx, req.GetTraceState()),
		RequestID:         captureRequestID(ctx, req.GetRequestId()),
		LocalOnly:         true,
		ExpectedConsumers: expectedConsumersFor(h.subscribers, eventType),
		Payload:           payload,
	}, nil
}

func validateDeliverMetadata(req *eventsingressv1.DeliverRequest) (uuid.UUID, string, string, error) {
	if sv := strings.TrimSpace(req.GetSpecVersion()); sv != "" && sv != CloudEventsSpecVersion {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "unsupported CloudEvents spec_version", "spec_version", apperr.ViolationInvalidFormat, "must be 1.0")
	}
	if dct := strings.TrimSpace(req.GetDataContentType()); dct != "" {
		mediaType, _, parseErr := mime.ParseMediaType(dct)
		if parseErr != nil || !strings.EqualFold(mediaType, CloudEventsDataContentType) {
			return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "unsupported CloudEvents data_content_type", "data_content_type", apperr.ViolationInvalidFormat, "must be application/json")
		}
	}
	eventID, err := uuid.Parse(strings.TrimSpace(req.GetEventId()))
	if err != nil || eventID == uuid.Nil() {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "invalid CloudEvents event_id", "event_id", apperr.ViolationInvalidFormat, "must be a non-nil UUID")
	}
	source := req.GetSource()
	trimmedSource := strings.TrimSpace(source)
	if trimmedSource == "" {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "missing CloudEvents source", "source", apperr.ViolationRequired, "source is required")
	}
	if source != trimmedSource {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "invalid CloudEvents source", "source", apperr.ViolationInvalidFormat, "source must not contain leading or trailing whitespace")
	}
	eventType := req.GetEventType()
	trimmedType := strings.TrimSpace(eventType)
	if trimmedType == "" {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "missing CloudEvents event_type", "event_type", apperr.ViolationRequired, "event_type is required")
	}
	if eventType != trimmedType {
		return uuid.Nil(), "", "", apperr.FieldError(codeIngressInvalidInput, "invalid CloudEvents event_type", "event_type", apperr.ViolationInvalidFormat, "event_type must not contain leading or trailing whitespace")
	}
	return eventID, source, eventType, nil
}

func validateDeliverPayload(raw []byte) (jsontext.Value, error) {
	if len(raw) > MaxPayloadBytes {
		return nil, apperr.FieldError(codeIngressInvalidInput, "event payload exceeds thin event ceiling", "payload_json", apperr.ViolationMaxLength, "payload must not exceed 4096 bytes")
	}
	if len(raw) == 0 {
		return nil, nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	rootComplete := false
	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			if !rootComplete {
				return nil, apperr.FieldError(codeIngressInvalidInput, "event payload must be valid JSON", "payload_json", apperr.ViolationInvalidSyntax, "payload_json must be valid JSON")
			}
			compacted, compactErr := compactJSONPayload(jsontext.Value(raw))
			if compactErr != nil {
				return nil, apperr.FieldError(codeIngressInvalidInput, "event payload must be valid JSON", "payload_json", apperr.ViolationInvalidSyntax, "payload_json must be valid JSON")
			}
			return jsontext.Value(compacted), nil
		}
		if err != nil {
			return nil, apperr.FieldError(codeIngressInvalidInput, "event payload must be valid JSON", "payload_json", apperr.ViolationInvalidSyntax, "payload_json must be valid JSON")
		}
		if rootComplete {
			return nil, apperr.FieldError(codeIngressInvalidInput, "event payload must contain a single JSON value", "payload_json", apperr.ViolationInvalidCharacters, "payload_json must not contain trailing tokens")
		}
		if tok.Kind() == jsontext.KindString && strings.IndexByte(tok.String(), 0) >= 0 {
			return nil, apperr.FieldError(codeIngressInvalidInput, "event payload must not contain NUL characters", "payload_json", apperr.ViolationInvalidCharacters, "payload_json must not contain NUL bytes")
		}
		if dec.StackDepth() == 0 {
			rootComplete = true
		}
	}
}

func (h *IngressHandler) recordMetric(ctx context.Context, peer, eventType, outcome string) {
	if h == nil || h.receivedCounter == nil || ctx == nil {
		return
	}
	h.receivedCounter.Add(
		ctx,
		1,
		metric.WithAttributes(
			attribute.String(attrPeer, peer),
			attribute.String(attrEventType, strings.TrimSpace(eventType)),
			attribute.String(attrOutcome, outcome),
		),
	)
}

func parseProtoScopeAndTenant(protoScope eventsingressv1.EventScope, rawTenantID string) (Scope, uuid.UUID, error) {
	trimmedTenant := strings.TrimSpace(rawTenantID)
	switch protoScope {
	case eventsingressv1.EventScope_EVENT_SCOPE_TENANT:
		parsed, err := uuid.Parse(trimmedTenant)
		if err != nil || parsed == uuid.Nil() {
			return ScopeUnspecified, uuid.Nil(), apperr.FieldError(codeIngressInvalidInput, "tenant event requires valid tenant_id", "tenant_id", apperr.ViolationInvalidFormat, "must be a non-nil UUID when scope is TENANT")
		}
		return ScopeTenant, parsed, nil
	case eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL:
		if trimmedTenant != "" {
			parsed, err := uuid.Parse(trimmedTenant)
			if err != nil || parsed != uuid.Nil() {
				return ScopeUnspecified, uuid.Nil(), apperr.FieldError(codeIngressInvalidInput, "global event must not carry tenant_id", "tenant_id", apperr.ViolationNotAllowed, "must be empty when scope is GLOBAL")
			}
		}
		return ScopeGlobal, uuid.Nil(), nil
	case eventsingressv1.EventScope_EVENT_SCOPE_UNSPECIFIED:
		return ScopeUnspecified, uuid.Nil(), apperr.FieldError(codeIngressInvalidInput, "explicit event scope is required", "scope", apperr.ViolationInvalidEnum, "must be EVENT_SCOPE_TENANT or EVENT_SCOPE_GLOBAL")
	default:
		return ScopeUnspecified, uuid.Nil(), apperr.FieldError(codeIngressInvalidInput, "unsupported event scope", "scope", apperr.ViolationInvalidEnum, "must be EVENT_SCOPE_TENANT or EVENT_SCOPE_GLOBAL")
	}
}

func deliverRequestFromStoredEvent(evt StoredEvent) (*eventsingressv1.DeliverRequest, error) {
	var (
		protoScope eventsingressv1.EventScope
		tenantID   string
	)
	switch evt.Scope {
	case ScopeTenant:
		protoScope = eventsingressv1.EventScope_EVENT_SCOPE_TENANT
		tenantID = evt.TenantID.String()
	case ScopeGlobal:
		protoScope = eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL
	case ScopeUnspecified:
		return nil, fmt.Errorf("%w: cannot encode unspecified scope", ErrInvalidScope)
	default:
		return nil, fmt.Errorf("%w: cannot encode scope %d", ErrInvalidScope, evt.Scope)
	}
	var occurred *timestamppb.Timestamp
	if !evt.OccurredAt.IsZero() {
		occurred = timestamppb.New(evt.OccurredAt.UTC())
	}
	return &eventsingressv1.DeliverRequest{
		SpecVersion:     CloudEventsSpecVersion,
		EventId:         evt.ID.String(),
		Source:          evt.Source,
		EventType:       evt.Type,
		Scope:           protoScope,
		TenantId:        tenantID,
		Subject:         evt.Subject,
		OccurredAt:      occurred,
		TraceParent:     evt.TraceParent,
		TraceState:      evt.TraceState,
		RequestId:       evt.RequestID,
		DataContentType: CloudEventsDataContentType,
		PayloadJson:     slices.Clone(evt.Payload),
	}, nil
}

func attachPeerHeaders(ctx context.Context, peerName, peerToken string) context.Context {
	info, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		ctx, info = connect.NewClientContext(ctx)
	}
	info.RequestHeader().Set(HeaderEventPeer, peerName)
	if peerToken != "" {
		info.RequestHeader().Set(HeaderEventPeerAuth, peerToken)
	}
	return ctx
}

func extractPeerHeaders(ctx context.Context) (string, string) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return "", ""
	}
	return strings.TrimSpace(info.RequestHeader().Get(HeaderEventPeer)), info.RequestHeader().Get(HeaderEventPeerAuth)
}

func classifyConnectPublishError(err error) error {
	code := connect.CodeOf(err)
	switch code {
	case connect.CodeInvalidArgument,
		connect.CodePermissionDenied,
		connect.CodeFailedPrecondition,
		connect.CodeUnimplemented:
		return Terminal(err)
	default:
		return err
	}
}

func ingressInsertOpts() *jobs.InsertOpts {
	return &jobs.InsertOpts{
		Queue:  QueueEventRelay,
		Unique: fanoutUniqueOpts(),
	}
}

// Unregister removes all subscriptions registered under consumerName from r.
func (r *SubscriberRegistry) Unregister(consumerName string) {
	if r == nil {
		return
	}
	name := strings.TrimSpace(consumerName)
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	kept := r.subscribers[:0]
	for _, sub := range r.subscribers {
		if sub.Name != name {
			kept = append(kept, sub)
			continue
		}
		for _, et := range sub.EventTypes {
			delete(r.byPair, subscriberPairKey(name, et))
			filtered := slices.DeleteFunc(r.byType[et], func(candidate Subscriber) bool {
				return candidate.Name == name
			})
			if len(filtered) == 0 {
				delete(r.byType, et)
			} else {
				r.byType[et] = filtered
			}
		}
	}
	r.subscribers = kept
}
