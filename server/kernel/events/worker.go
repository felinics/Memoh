package events

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// DefaultDeliverTimeout is the default per-job timeout applied by event workers when none is configured.
	DefaultDeliverTimeout = 30 * time.Second
	// DefaultDeliverMaxAttempts is the default retry attempt budget for domain event relay and delivery jobs.
	DefaultDeliverMaxAttempts = 12

	metricEventsDiscarded   = "events.deliver.discarded"
	relayConsumerTag        = "kernel.event_relay"
	peerConsumerPrefix      = "peer:"
	defaultRelaySkewSnooze  = 5 * time.Second
	defaultMaxRelaySkewSnoz = 120
)

// Sentinel errors returned by event workers.
var (
	// ErrDeliverWorkerNotConfigured indicates DeliverWorker was constructed without a db.Transactor.
	ErrDeliverWorkerNotConfigured = errors.New("events: deliver worker requires a non-nil transactor")
	// ErrRelayWorkerNotConfigured indicates RelayWorker lacks the required transactor or enqueuer for dispatch.
	ErrRelayWorkerNotConfigured = errors.New("events: relay worker requires a non-nil transactor and enqueuer")
	// ErrPeerNotConfigured indicates PeerDeliverWorker received a job for an unknown outbound peer name.
	// It is intentionally retryable so rolling configuration updates converge without dropping events.
	ErrPeerNotConfigured = errors.New("events: outbound peer transport not configured")
)

// RelayWorkerOption customizes RelayWorker construction.
type RelayWorkerOption func(*RelayWorker)

// DeliverWorkerOption customizes DeliverWorker construction.
type DeliverWorkerOption func(*DeliverWorker)

// PeerDeliverWorkerOption customizes PeerDeliverWorker construction.
type PeerDeliverWorkerOption func(*PeerDeliverWorker)

// RelayWorker consumes canonical 1-to-1 OutboxEventJobArgs from QueueEventRelay and routes each event
// without performing any synchronous remote HTTP/RPC I/O:
//   - 0 targets: completes immediately with zero secondary writes.
//   - 1 local TxHandler/GlobalTxHandler target (with default retry budget) and 0 remote peers: executes inline in 1 hop.
//   - Otherwise: batch-enqueues isolated DeliverEventJobArgs and PeerDeliverJobArgs onto DefaultQueue.
type RelayWorker struct {
	transactor       db.Transactor
	enqueuer         jobs.Enqueuer
	subscribers      *SubscriberRegistry
	peers            []OutboundPeerConfig
	timeout          time.Duration
	skewSnoozeDelay  time.Duration
	maxSkewSnoozes   int
	logger           *slog.Logger
	meterProvider    metric.MeterProvider
	discardedCounter metric.Int64Counter
}

// DeliverWorker dispatches isolated per-subscriber DeliverEventJobArgs on DefaultQueue.
type DeliverWorker struct {
	transactor       db.Transactor
	subscribers      *SubscriberRegistry
	timeout          time.Duration
	logger           *slog.Logger
	meterProvider    metric.MeterProvider
	discardedCounter metric.Int64Counter
}

// PeerDeliverWorker pushes isolated per-peer PeerDeliverJobArgs on DefaultQueue via EventTransport.
type PeerDeliverWorker struct {
	peers            map[string]EventTransport
	timeout          time.Duration
	logger           *slog.Logger
	meterProvider    metric.MeterProvider
	discardedCounter metric.Int64Counter
}

// WithRelayTimeout overrides the per-job execution timeout for RelayWorker.
func WithRelayTimeout(timeout time.Duration) RelayWorkerOption {
	return func(w *RelayWorker) {
		if timeout > 0 {
			w.timeout = timeout
		}
	}
}

// WithRelayLogger attaches an optional structured logger for relay and discard observability.
func WithRelayLogger(logger *slog.Logger) RelayWorkerOption {
	return func(w *RelayWorker) {
		if logger != nil {
			w.logger = logger
		}
	}
}

// WithRelayMeterProvider overrides the OTel MeterProvider used by RelayWorker discard metrics.
func WithRelayMeterProvider(mp metric.MeterProvider) RelayWorkerOption {
	return func(w *RelayWorker) {
		if mp != nil {
			w.meterProvider = mp
		}
	}
}

// WithRelayPeers configures outbound peer routing policies evaluated by RelayWorker for non-LocalOnly events.
func WithRelayPeers(peers []OutboundPeerConfig) RelayWorkerOption {
	return func(w *RelayWorker) {
		if len(peers) == 0 {
			w.peers = nil
			return
		}
		cloned := make([]OutboundPeerConfig, len(peers))
		for i, peer := range peers {
			cloned[i] = peer.resolve()
		}
		w.peers = cloned
	}
}

// WithRelaySkewSnooze overrides the snooze interval and maximum snooze count applied when RelayWorker
// encounters an OutboxEventJobArgs whose expected consumers or peers are not yet registered locally.
func WithRelaySkewSnooze(delay time.Duration, maxSnoozes int) RelayWorkerOption {
	return func(w *RelayWorker) {
		if delay > 0 {
			w.skewSnoozeDelay = delay
		}
		if maxSnoozes >= 0 {
			w.maxSkewSnoozes = maxSnoozes
		}
	}
}

// NewRelayWorker constructs a worker that relays canonical OutboxEventJobArgs to local subscribers and remote peers.
func NewRelayWorker(
	transactor db.Transactor,
	enqueuer jobs.Enqueuer,
	subscribers *SubscriberRegistry,
	opts ...RelayWorkerOption,
) *RelayWorker {
	w := &RelayWorker{
		transactor:      transactor,
		enqueuer:        enqueuer,
		subscribers:     subscribers,
		timeout:         DefaultDeliverTimeout,
		skewSnoozeDelay: defaultRelaySkewSnooze,
		maxSkewSnoozes:  defaultMaxRelaySkewSnoz,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	w.discardedCounter = newDiscardedCounter(w.meterProvider)
	return w
}

// RegisterRelayTask constructs a RelayWorker and registers its guarded jobs.TaskSpec on reg.
// When queue is zero, QueueEventRelay is defined with fast polling if absent.
func RegisterRelayTask(
	reg *jobs.Registry,
	queue jobs.Queue,
	transactor db.Transactor,
	enqueuer jobs.Enqueuer,
	subscribers *SubscriberRegistry,
	opts ...RelayWorkerOption,
) {
	NewRelayWorker(transactor, enqueuer, subscribers, opts...).Register(reg, queue)
}

// Timeout returns the per-job timeout covering RelayWorker and any inline transactional subscriber override.
func (w *RelayWorker) Timeout() time.Duration {
	base := DefaultDeliverTimeout
	if w != nil && w.timeout > 0 {
		base = w.timeout
	}
	if w != nil && w.subscribers != nil {
		if subMax := w.subscribers.maxTimeout(true); subMax > base {
			return subMax
		}
	}
	return base
}

// TaskSpec builds the guarded jobs.TaskSpec for OutboxEventJobArgs with RecoveryOnDiscard.
func (w *RelayWorker) TaskSpec() jobs.TaskSpec[OutboxEventJobArgs] {
	return jobs.TaskSpec[OutboxEventJobArgs]{
		Timeout:   w.Timeout(),
		Recovery:  jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle:    w.Handle,
		OnDiscard: w.OnDiscard,
	}
}

// Register attaches RelayWorker to reg using jobs.RegisterTask (ensuring QueueEventRelay exists when queue is zero).
func (w *RelayWorker) Register(reg *jobs.Registry, queue jobs.Queue) {
	if reg == nil {
		return
	}
	if queue.IsZero() {
		reg.DefineQueueWithConfigIfAbsent(QueueEventRelay, jobs.QueueConfig{
			MaxWorkers:        DefaultRelayQueueWorkers,
			FetchPollInterval: DefaultRelayFetchPollInterval,
			FetchCooldown:     DefaultRelayFetchCooldown,
		})
	}
	jobs.RegisterTask(reg, w.TaskSpec())
}

// Handle routes job.Args to local subscribers and configured remote peers without performing remote network I/O.
func (w *RelayWorker) Handle(ctx context.Context, job jobs.Job[OutboxEventJobArgs]) error {
	if w == nil {
		return ErrRelayWorkerNotConfigured
	}
	evt, err := storedEventFromOutboxArgs(ctx, job.Args)
	if err != nil {
		return jobs.Cancel(Terminal(err))
	}
	if err := evt.Validate(); err != nil {
		return jobs.Cancel(Terminal(err))
	}

	localSubs := w.subscribers.SubscribersFor(evt.Type)
	var matchingPeers []OutboundPeerConfig
	if !job.Args.LocalOnly {
		matchingPeers = w.matchingPeers(evt.Type)
	}
	if missingConsumers, missingPeers := findMissingRelayTargets(job.Args, localSubs, matchingPeers); len(missingConsumers) > 0 || len(missingPeers) > 0 {
		return w.handleTopologySkew(ctx, job, evt.Payload, localSubs, matchingPeers, missingConsumers, missingPeers)
	}

	if len(localSubs) == 0 && len(matchingPeers) == 0 {
		return nil
	}

	if len(localSubs) == 1 && len(matchingPeers) == 0 && canExecuteRelayInline(localSubs[0]) {
		return w.handleInlineTx(ctx, localSubs[0], evt)
	}

	if w.enqueuer == nil {
		return ErrRelayWorkerNotConfigured
	}
	items := buildRelayFanoutItems(job.Args, evt.Payload, localSubs, matchingPeers)
	if _, err := w.enqueuer.InsertMany(ctx, items); err != nil {
		return fmt.Errorf("events: fanout relay deliveries (%s): %w", evt.Type, err)
	}
	if w.logger != nil {
		w.logger.InfoContext(ctx, "domain_event_relayed",
			slog.String("event_id", evt.ID.String()),
			slog.String("event_type", evt.Type),
			slog.String("scope", evt.Scope.String()),
			slog.String("tenant_id", evt.TenantID.String()),
			slog.Bool("local_only", job.Args.LocalOnly),
			slog.Int("local_targets", len(localSubs)),
			slog.Int("peer_targets", len(matchingPeers)),
		)
	}
	return nil
}

// OnDiscard emits a structured error log and increments events.deliver.discarded when an outbox relay job
// permanently exhausts retries or is cancelled.
func (w *RelayWorker) OnDiscard(ctx context.Context, job jobs.Job[OutboxEventJobArgs], lastErr error) error {
	if w == nil {
		return nil
	}
	recordDiscardMetric(ctx, w.discardedCounter, relayConsumerTag, job.Args.EventType)
	if w.logger != nil {
		attrs := []slog.Attr{
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("scope", job.Args.Scope.String()),
			slog.String("tenant_id", job.Args.TenantID.String()),
			slog.Bool("local_only", job.Args.LocalOnly),
			slog.Int64("job_id", job.ID),
			slog.Int("attempt", job.Attempt),
			slog.Int("max_attempts", job.MaxAttempts),
		}
		if lastErr != nil {
			attrs = append(attrs, slog.String("error", lastErr.Error()))
		}
		w.logger.LogAttrs(ctx, slog.LevelError, "domain_event_relay_discarded", attrs...)
	}
	return nil
}

func (w *RelayWorker) handleTopologySkew(
	ctx context.Context,
	job jobs.Job[OutboxEventJobArgs],
	payload []byte,
	localSubs []Subscriber,
	matchingPeers []OutboundPeerConfig,
	missingConsumers, missingPeers []string,
) error {
	snoozes := parseRiverSnoozeCount(job.Metadata)
	if w.logger != nil {
		w.logger.WarnContext(ctx, "domain_event_relay_topology_skew",
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("missing_consumers", strings.Join(missingConsumers, ",")),
			slog.String("missing_peers", strings.Join(missingPeers, ",")),
			slog.Int("local_targets", len(localSubs)),
			slog.Int("peer_targets", len(matchingPeers)),
			slog.Int("snoozes", snoozes),
			slog.Int("max_snoozes", w.maxSkewSnoozes),
		)
	}
	if snoozes < w.maxSkewSnoozes {
		delay := w.skewSnoozeDelay
		if delay <= 0 {
			delay = defaultRelaySkewSnooze
		}
		return jobs.Snooze(delay)
	}
	// Once the rollout snooze grace window is exhausted, idempotently fan out all currently
	// registered local subscribers and outbound peers before returning ErrRelayTopologySkew so
	// intentional subscriber/peer removal or a cluster rollback never starves live targets.
	if len(localSubs) > 0 || len(matchingPeers) > 0 {
		if w.enqueuer == nil {
			return ErrRelayWorkerNotConfigured
		}
		items := buildRelayFanoutItems(job.Args, payload, localSubs, matchingPeers)
		if _, err := w.enqueuer.InsertMany(ctx, items); err != nil {
			return fmt.Errorf("events: fanout partial relay deliveries under topology skew (%s): %w", job.Args.EventType, err)
		}
	}
	return fmt.Errorf("%w: event_type=%s missing_consumers=%v missing_peers=%v", ErrRelayTopologySkew, job.Args.EventType, missingConsumers, missingPeers)
}

func findMissingRelayTargets(
	args OutboxEventJobArgs,
	localSubs []Subscriber,
	matchingPeers []OutboundPeerConfig,
) ([]string, []string) {
	var missingConsumers []string
	if len(args.ExpectedConsumers) > 0 {
		present := make(map[string]struct{}, len(localSubs))
		for _, sub := range localSubs {
			present[sub.Name] = struct{}{}
		}
		for _, want := range args.ExpectedConsumers {
			name := strings.TrimSpace(want)
			if name == "" {
				continue
			}
			if _, ok := present[name]; !ok {
				missingConsumers = append(missingConsumers, name)
			}
		}
	}
	var missingPeers []string
	if !args.LocalOnly && len(args.ExpectedPeers) > 0 {
		present := make(map[string]struct{}, len(matchingPeers))
		for _, peer := range matchingPeers {
			present[peer.Name] = struct{}{}
		}
		for _, want := range args.ExpectedPeers {
			name := strings.TrimSpace(want)
			if name == "" {
				continue
			}
			if _, ok := present[name]; !ok {
				missingPeers = append(missingPeers, name)
			}
		}
	}
	return missingConsumers, missingPeers
}

func parseRiverSnoozeCount(rawMeta []byte) int {
	if len(rawMeta) == 0 {
		return 0
	}
	var meta struct {
		Snoozes int `json:"snoozes"`
	}
	if err := json.Unmarshal(rawMeta, &meta); err != nil || meta.Snoozes < 0 {
		return 0
	}
	return meta.Snoozes
}

func (w *RelayWorker) matchingPeers(eventType string) []OutboundPeerConfig {
	if len(w.peers) == 0 {
		return nil
	}
	var matched []OutboundPeerConfig
	for _, peer := range w.peers {
		if peer.MatchesType(eventType) {
			matched = append(matched, peer)
		}
	}
	return matched
}

func (w *RelayWorker) handleInlineTx(ctx context.Context, sub Subscriber, evt StoredEvent) error {
	if w.transactor == nil {
		return ErrRelayWorkerNotConfigured
	}
	runCtx, cancel := withOptionalTimeout(ctx, sub.Timeout)
	defer cancel()

	executed, err := dispatchSubscriberWithTelemetry(
		runCtx,
		w.transactor,
		sub,
		evt,
		w.subscribers.telemetry,
		w.subscribers.InboxSchema(),
	)
	if err != nil {
		if IsTerminal(err) {
			return jobs.Cancel(err)
		}
		return err
	}
	if w.logger != nil {
		w.logger.InfoContext(ctx, "domain_event_delivered",
			slog.String("consumer_name", sub.Name),
			slog.String("event_id", evt.ID.String()),
			slog.String("event_type", evt.Type),
			slog.String("scope", evt.Scope.String()),
			slog.String("tenant_id", evt.TenantID.String()),
			slog.Bool("executed", executed),
			slog.Bool("inline_relay", true),
		)
	}
	return nil
}

func canExecuteRelayInline(sub Subscriber) bool {
	if sub.Mode() != HandlerModeTx && sub.Mode() != HandlerModeGlobalTx {
		return false
	}
	return sub.MaxAttempts == 0 || sub.MaxAttempts == DefaultDeliverMaxAttempts
}

func buildRelayFanoutItems(
	args OutboxEventJobArgs,
	payload []byte,
	localSubs []Subscriber,
	matchingPeers []OutboundPeerConfig,
) []jobs.BatchItem {
	items := make([]jobs.BatchItem, 0, len(localSubs)+len(matchingPeers))
	for _, sub := range localSubs {
		opts := &jobs.InsertOpts{
			Queue:  DefaultQueue,
			Unique: fanoutUniqueOpts(),
		}
		if sub.MaxAttempts > 0 {
			opts.MaxAttempts = sub.MaxAttempts
		}
		items = append(items, jobs.BatchItem{
			Args: DeliverEventJobArgs{
				ConsumerName: sub.Name,
				EventID:      args.EventID,
				Source:       args.Source,
				EventType:    args.EventType,
				Scope:        args.Scope,
				TenantID:     args.TenantID,
				Subject:      args.Subject,
				OccurredAt:   args.OccurredAt,
				TraceParent:  args.TraceParent,
				TraceState:   args.TraceState,
				RequestID:    args.RequestID,
				Payload:      jsontext.Value(slices.Clone(payload)),
			},
			Opts: opts,
		})
	}
	for _, peer := range matchingPeers {
		opts := &jobs.InsertOpts{
			Queue:  DefaultQueue,
			Unique: fanoutUniqueOpts(),
		}
		if peer.MaxAttempts > 0 {
			opts.MaxAttempts = peer.MaxAttempts
		}
		items = append(items, jobs.BatchItem{
			Args: PeerDeliverJobArgs{
				PeerName:    peer.Name,
				EventID:     args.EventID,
				Source:      args.Source,
				EventType:   args.EventType,
				Scope:       args.Scope,
				TenantID:    args.TenantID,
				Subject:     args.Subject,
				OccurredAt:  args.OccurredAt,
				TraceParent: args.TraceParent,
				TraceState:  args.TraceState,
				RequestID:   args.RequestID,
				Payload:     jsontext.Value(slices.Clone(payload)),
			},
			Opts: opts,
		})
	}
	return items
}

func fanoutUniqueOpts() *jobs.UniqueOpts {
	return &jobs.UniqueOpts{
		ByArgs: true,
		ByState: []jobs.JobState{
			jobs.JobStateAvailable,
			jobs.JobStateCompleted,
			jobs.JobStatePending,
			jobs.JobStateRetryable,
			jobs.JobStateRunning,
			jobs.JobStateScheduled,
		},
	}
}

// WithDeliverTimeout overrides the default per-job execution timeout for DeliverWorker.
func WithDeliverTimeout(timeout time.Duration) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if timeout > 0 {
			w.timeout = timeout
		}
	}
}

// WithDeliverLogger attaches an optional structured logger for delivery and discard observability.
func WithDeliverLogger(logger *slog.Logger) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if logger != nil {
			w.logger = logger
		}
	}
}

// WithDeliverMeterProvider overrides the OTel MeterProvider used by DeliverWorker discard metrics.
func WithDeliverMeterProvider(mp metric.MeterProvider) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if mp != nil {
			w.meterProvider = mp
		}
	}
}

// NewDeliverWorker constructs a worker that delivers transactional domain events to registered subscribers.
func NewDeliverWorker(transactor db.Transactor, subscribers *SubscriberRegistry, opts ...DeliverWorkerOption) *DeliverWorker {
	w := &DeliverWorker{
		transactor:  transactor,
		subscribers: subscribers,
		timeout:     DefaultDeliverTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	w.discardedCounter = newDiscardedCounter(w.meterProvider)
	return w
}

// RegisterDeliverTask constructs a DeliverWorker and registers its guarded jobs.TaskSpec on reg.
// When queue is zero, DefaultQueue (domain_events) is defined automatically if absent.
func RegisterDeliverTask(
	reg *jobs.Registry,
	queue jobs.Queue,
	transactor db.Transactor,
	subscribers *SubscriberRegistry,
	opts ...DeliverWorkerOption,
) {
	NewDeliverWorker(transactor, subscribers, opts...).Register(reg, queue)
}

// Timeout returns the per-job delivery timeout covering DeliverWorker and any registered subscriber override.
func (w *DeliverWorker) Timeout() time.Duration {
	base := DefaultDeliverTimeout
	if w != nil && w.timeout > 0 {
		base = w.timeout
	}
	if w != nil && w.subscribers != nil {
		if subMax := w.subscribers.maxTimeout(false); subMax > base {
			return subMax
		}
	}
	return base
}

// TaskSpec builds the guarded jobs.TaskSpec for DeliverEventJobArgs with RecoveryOnDiscard.
func (w *DeliverWorker) TaskSpec() jobs.TaskSpec[DeliverEventJobArgs] {
	return jobs.TaskSpec[DeliverEventJobArgs]{
		Timeout:   w.Timeout(),
		Recovery:  jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle:    w.Handle,
		OnDiscard: w.OnDiscard,
	}
}

// Register attaches DeliverWorker to reg using jobs.RegisterTask (ensuring domain_events exists when queue is zero).
func (w *DeliverWorker) Register(reg *jobs.Registry, queue jobs.Queue) {
	if reg == nil {
		return
	}
	if queue.IsZero() {
		reg.DefineQueueIfAbsent(DefaultQueue, DefaultDeliverQueueWorkers)
	}
	jobs.RegisterTask(reg, w.TaskSpec())
}

// Handle resolves and dispatches the targeted subscriber for job.Args idempotently.
// Terminal handler errors cancel the River job immediately via jobs.Cancel; transient errors and
// ErrSubscriberNotFound remain retryable for rolling upgrades.
func (w *DeliverWorker) Handle(ctx context.Context, job jobs.Job[DeliverEventJobArgs]) error {
	if w == nil || w.transactor == nil {
		return ErrDeliverWorkerNotConfigured
	}
	var subTimeout time.Duration
	if w.subscribers != nil {
		if sub, ok := w.subscribers.Lookup(job.Args.ConsumerName, job.Args.EventType); ok {
			subTimeout = sub.Timeout
		}
	}
	runCtx, cancel := withOptionalTimeout(ctx, subTimeout)
	defer cancel()

	executed, err := DeliverSubscriberEvent(runCtx, w.transactor, w.subscribers, job.Args)
	if err != nil {
		if IsTerminal(err) {
			return jobs.Cancel(err)
		}
		return err
	}
	if w.logger != nil {
		w.logger.InfoContext(ctx, "domain_event_delivered",
			slog.String("consumer_name", job.Args.ConsumerName),
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("scope", job.Args.Scope.String()),
			slog.String("tenant_id", job.Args.TenantID.String()),
			slog.Bool("executed", executed),
		)
	}
	return nil
}

// OnDiscard emits a structured error log and increments events.deliver.discarded when a delivery job
// permanently exhausts retries or is cancelled.
func (w *DeliverWorker) OnDiscard(ctx context.Context, job jobs.Job[DeliverEventJobArgs], lastErr error) error {
	if w == nil {
		return nil
	}
	recordDiscardMetric(ctx, w.discardedCounter, job.Args.ConsumerName, job.Args.EventType)
	if w.logger != nil {
		attrs := []slog.Attr{
			slog.String("consumer_name", job.Args.ConsumerName),
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("scope", job.Args.Scope.String()),
			slog.String("tenant_id", job.Args.TenantID.String()),
			slog.Int64("job_id", job.ID),
			slog.Int("attempt", job.Attempt),
			slog.Int("max_attempts", job.MaxAttempts),
		}
		if lastErr != nil {
			attrs = append(attrs, slog.String("error", lastErr.Error()))
		}
		w.logger.LogAttrs(ctx, slog.LevelError, "domain_event_delivery_discarded", attrs...)
	}
	return nil
}

// WithPeerDeliverTimeout overrides the per-job execution timeout for PeerDeliverWorker.
func WithPeerDeliverTimeout(timeout time.Duration) PeerDeliverWorkerOption {
	return func(w *PeerDeliverWorker) {
		if timeout > 0 {
			w.timeout = timeout
		}
	}
}

// WithPeerDeliverLogger attaches an optional structured logger for outbound peer delivery observability.
func WithPeerDeliverLogger(logger *slog.Logger) PeerDeliverWorkerOption {
	return func(w *PeerDeliverWorker) {
		if logger != nil {
			w.logger = logger
		}
	}
}

// WithPeerDeliverMeterProvider overrides the OTel MeterProvider used by PeerDeliverWorker discard metrics.
func WithPeerDeliverMeterProvider(mp metric.MeterProvider) PeerDeliverWorkerOption {
	return func(w *PeerDeliverWorker) {
		if mp != nil {
			w.meterProvider = mp
		}
	}
}

// NewPeerDeliverWorker constructs a worker that pushes isolated per-peer events through EventTransport.
func NewPeerDeliverWorker(peers map[string]EventTransport, opts ...PeerDeliverWorkerOption) *PeerDeliverWorker {
	w := &PeerDeliverWorker{
		peers:   maps.Clone(peers),
		timeout: DefaultDeliverTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	w.discardedCounter = newDiscardedCounter(w.meterProvider)
	return w
}

// RegisterPeerDeliverTask constructs a PeerDeliverWorker and registers its guarded jobs.TaskSpec on reg.
// When queue is zero, DefaultQueue (domain_events) is defined automatically if absent.
func RegisterPeerDeliverTask(
	reg *jobs.Registry,
	queue jobs.Queue,
	peers map[string]EventTransport,
	opts ...PeerDeliverWorkerOption,
) {
	NewPeerDeliverWorker(peers, opts...).Register(reg, queue)
}

// Timeout returns the configured per-job peer delivery timeout (defaulting to DefaultDeliverTimeout).
func (w *PeerDeliverWorker) Timeout() time.Duration {
	if w != nil && w.timeout > 0 {
		return w.timeout
	}
	return DefaultDeliverTimeout
}

// TaskSpec builds the guarded jobs.TaskSpec for PeerDeliverJobArgs with RecoveryOnDiscard.
func (w *PeerDeliverWorker) TaskSpec() jobs.TaskSpec[PeerDeliverJobArgs] {
	return jobs.TaskSpec[PeerDeliverJobArgs]{
		Timeout:   w.Timeout(),
		Recovery:  jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle:    w.Handle,
		OnDiscard: w.OnDiscard,
	}
}

// Register attaches PeerDeliverWorker to reg using jobs.RegisterTask (ensuring domain_events exists when queue is zero).
func (w *PeerDeliverWorker) Register(reg *jobs.Registry, queue jobs.Queue) {
	if reg == nil {
		return
	}
	if queue.IsZero() {
		reg.DefineQueueIfAbsent(DefaultQueue, DefaultDeliverQueueWorkers)
	}
	jobs.RegisterTask(reg, w.TaskSpec())
}

// Handle pushes job.Args to the configured peer transport.
// Terminal rejections cancel immediately via jobs.Cancel; transient transport failures and missing peer
// configurations remain retryable.
func (w *PeerDeliverWorker) Handle(ctx context.Context, job jobs.Job[PeerDeliverJobArgs]) error {
	if w == nil {
		return ErrPeerNotConfigured
	}
	if job.Args.EventID == uuid.Nil() {
		return jobs.Cancel(Terminal(fmt.Errorf("%w: non-nil event_id is required", ErrInvalidEvent)))
	}
	peer, ok := w.peers[job.Args.PeerName]
	if !ok || peer == nil {
		return fmt.Errorf("%w: %q", ErrPeerNotConfigured, job.Args.PeerName)
	}
	evt, err := storedEventFromPeerArgs(ctx, job.Args)
	if err != nil {
		return jobs.Cancel(Terminal(err))
	}
	if err := evt.Validate(); err != nil {
		return jobs.Cancel(Terminal(err))
	}
	if err := peer.Publish(ctx, evt); err != nil {
		if IsTerminal(err) {
			return jobs.Cancel(err)
		}
		return err
	}
	if w.logger != nil {
		w.logger.InfoContext(ctx, "domain_event_peer_delivered",
			slog.String("peer_name", job.Args.PeerName),
			slog.String("event_id", evt.ID.String()),
			slog.String("event_type", evt.Type),
			slog.String("scope", evt.Scope.String()),
			slog.String("tenant_id", evt.TenantID.String()),
		)
	}
	return nil
}

// OnDiscard emits a structured error log and increments events.deliver.discarded when a peer delivery job
// permanently exhausts retries or is cancelled.
func (w *PeerDeliverWorker) OnDiscard(ctx context.Context, job jobs.Job[PeerDeliverJobArgs], lastErr error) error {
	if w == nil {
		return nil
	}
	recordDiscardMetric(ctx, w.discardedCounter, peerConsumerPrefix+job.Args.PeerName, job.Args.EventType)
	if w.logger != nil {
		attrs := []slog.Attr{
			slog.String("peer_name", job.Args.PeerName),
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("scope", job.Args.Scope.String()),
			slog.String("tenant_id", job.Args.TenantID.String()),
			slog.Int64("job_id", job.ID),
			slog.Int("attempt", job.Attempt),
			slog.Int("max_attempts", job.MaxAttempts),
		}
		if lastErr != nil {
			attrs = append(attrs, slog.String("error", lastErr.Error()))
		}
		w.logger.LogAttrs(ctx, slog.LevelError, "domain_event_peer_delivery_discarded", attrs...)
	}
	return nil
}

func newDiscardedCounter(mp metric.MeterProvider) metric.Int64Counter {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(eventsScopeName).Int64Counter(
		metricEventsDiscarded,
		metric.WithUnit(metricUnitEvent),
		metric.WithDescription("Count of domain event delivery jobs permanently discarded after exhausting retries or cancellation."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("events: create discarded counter: %w", err))
		return nil
	}
	return cnt
}

func recordDiscardMetric(ctx context.Context, counter metric.Int64Counter, consumer, eventType string) {
	if counter == nil || ctx == nil {
		return
	}
	counter.Add(
		ctx,
		1,
		metric.WithAttributes(
			attribute.String(attrConsumer, consumer),
			attribute.String(attrEventType, eventType),
		),
	)
}

func withOptionalTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}
