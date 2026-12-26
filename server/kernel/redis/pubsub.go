package redis

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/rueidis"
)

var (
	// ErrInvalidChannel indicates an empty or whitespace-padded Pub/Sub channel name.
	ErrInvalidChannel = errors.New("redis: invalid pubsub channel")
	// ErrSubscriptionClosed indicates Next was called after the subscription handle was closed.
	ErrSubscriptionClosed = errors.New("redis: pubsub subscription closed")
	// ErrPubSubBusClosed indicates the owning Client has been closed.
	ErrPubSubBusClosed = errors.New("redis: pubsub bus closed")
	// ErrConcurrentNext indicates two goroutines called Next concurrently on the same subscription handle.
	ErrConcurrentNext = errors.New("redis: concurrent Next call on pubsub subscription")
)

// Signal summarizes coalesced Pub/Sub activity since the previous Next call on a SignalSubscription.
type Signal struct {
	// Messages is the exact number of inbound payloads coalesced since the previous Next call.
	Messages uint64
	// Reconnected reports that the shared Pub/Sub connection recovered after a disconnect or server-side
	// unsubscribe since the previous wakeup.
	Reconnected bool
}

// SignalWatchError describes a recoverable Pub/Sub subscribe or mid-stream error observed by WatchSignal.
type SignalWatchError struct {
	// Err is the underlying subscribe or stream error.
	Err error
	// Category is the low-cardinality sanitized ErrorCategory classification of Err.
	Category string
	// Attempt is the 1-based consecutive failure count since the last healthy subscription window.
	Attempt int
	// RetryDelay is the jittered exponential backoff duration waited before the next retry attempt.
	RetryDelay time.Duration
	// Interrupted reports that an already-confirmed subscription failed mid-stream rather than during SubscribeSignal.
	Interrupted bool
	// ShouldWarn reports whether this failure should emit a rate-limited warning log
	// (true on first failure, stream interruption, error-category change, or after the 60s warn interval).
	ShouldWarn bool
}

// WatchSignalOptions configures callbacks for PubSubBus.WatchSignal.
type WatchSignalOptions struct {
	// OnError is invoked on every recoverable subscribe or mid-stream error before sleeping RetryDelay.
	OnError func(ctx context.Context, ev SignalWatchError)
}

type pubSubWarnThrottle struct {
	lastAt       time.Time
	lastCategory string
}

type channelEntry struct {
	subs      map[*busSubscriber]struct{}
	acked     bool
	everAcked bool
	stopping  bool
	cancel    context.CancelFunc
	doneCh    chan struct{}
}

type busSubscriber struct {
	wireName string

	// Owned under bus.mu during registration and confirmation:
	confirmed bool
	readyErr  error
	readyCh   chan struct{}

	// Owned under sub.mu (never nested with bus.mu):
	mu             sync.Mutex
	closed         bool
	closeErr       error
	closeCh        chan struct{}
	notifyCh       chan struct{}
	sigMessages    uint64
	sigReconnected bool
	inNext         atomic.Bool
}

// SignalSubscription receives coalesced message counts and reconnect wakeups for one channel.
// Next must be called sequentially by a single consumer; Close may be called concurrently.
type SignalSubscription struct {
	bus       *PubSubBus
	sub       *busSubscriber
	closeOnce sync.Once
}

// PubSubBus multiplexes local channel subscribers over the owning Client's shared rueidis RESP3 connection.
// Connections are opened lazily on the first active subscription and closed solely by Client.Close.
type PubSubBus struct {
	client *Client

	mu       sync.RWMutex
	closed   bool
	channels map[string]*channelEntry
	closeCh  chan struct{}
	wg       sync.WaitGroup
}

// SubscribeSignal registers a coalescing invalidation/reconnect listener on channel, waiting until
// Redis confirms SUBSCRIBE (or reusing an already-confirmed active subscription on the shared connection).
func (b *PubSubBus) SubscribeSignal(ctx context.Context, channel string) (*SignalSubscription, error) {
	wireName, err := b.validateChannel(ctx, channel)
	if err != nil {
		return nil, err
	}
	rc, err := b.client.ensureClient(ctx)
	if err != nil {
		if errors.Is(err, ErrClientClosed) {
			return nil, ErrPubSubBusClosed
		}
		return nil, err
	}
	sub := newBusSubscriber(wireName)
	fastReady, err := b.attachSubscriber(ctx, rc, sub)
	if err != nil {
		return nil, err
	}
	if !fastReady {
		if _, err := b.awaitSubscriber(ctx, sub); err != nil {
			return nil, err
		}
	}
	return &SignalSubscription{bus: b, sub: sub}, nil
}

// WatchSignal subscribes to channel and delivers coalesced signals to onSignal until ctx is canceled
// or the bus/channel reaches a terminal state (ErrPubSubBusClosed, ErrInvalidChannel, ErrSubscriptionClosed).
// After each confirmed subscription, WatchSignal delivers an initial Signal{Reconnected: true} catch-up
// wakeup before streaming live signals. Recoverable subscribe or mid-stream errors are retried with
// jittered exponential backoff, invoking opts.OnError before each backoff wait.
func (b *PubSubBus) WatchSignal(
	ctx context.Context,
	channel string,
	onSignal func(context.Context, Signal),
	opts *WatchSignalOptions,
) error {
	if _, err := b.validateChannel(ctx, channel); err != nil {
		return err
	}
	var (
		attempt int
		warn    pubSubWarnThrottle
	)
	for {
		sub, err := b.SubscribeSignal(ctx, channel)
		if err != nil {
			if stop, termErr := b.handleWatchFailure(ctx, err, false, &attempt, &warn, opts); stop {
				return termErr
			}
			continue
		}
		warn.reset()
		subscribedAt := b.client.currentTime()
		progressed, nextErr := consumeWatchedSignal(ctx, sub, onSignal)
		_ = sub.Close()
		if progressed || b.client.currentTime().Sub(subscribedAt) >= subscribeRetryResetGap {
			attempt = 0
		}
		if stop, termErr := b.handleWatchFailure(ctx, nextErr, true, &attempt, &warn, opts); stop {
			return termErr
		}
	}
}

// Next blocks until at least one inbound message or reconnect notification is ready, returning the
// accumulated message count and reconnect flag atomically while resetting both for the next turn.
func (s *SignalSubscription) Next(ctx context.Context) (Signal, error) {
	if s == nil || s.sub == nil {
		return Signal{}, ErrSubscriptionClosed
	}
	return s.sub.nextSignal(ctx)
}

// Drain atomically consumes any already-accumulated messages or reconnect notifications without
// blocking so burst coalescing does not immediately re-trigger a redundant Next wakeup.
func (s *SignalSubscription) Drain() Signal {
	if s == nil || s.sub == nil {
		return Signal{}
	}
	return s.sub.drainSignal()
}

// Close idempotently detaches this subscription locally and unsubscribes on Redis once no subscribers remain.
func (s *SignalSubscription) Close() error {
	if s == nil || s.bus == nil || s.sub == nil {
		return nil
	}
	s.closeOnce.Do(func() { s.bus.detachSubscriber(s.sub) })
	return nil
}

func newPubSubBus(client *Client) *PubSubBus {
	return &PubSubBus{
		client:   client,
		channels: make(map[string]*channelEntry),
		closeCh:  make(chan struct{}),
	}
}

func (b *PubSubBus) beginClose() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	var subs []*busSubscriber
	for ch, entry := range b.channels {
		if entry.cancel != nil {
			entry.cancel()
		}
		for sub := range entry.subs {
			if !sub.confirmed && sub.readyErr == nil {
				sub.readyErr = ErrPubSubBusClosed
				close(sub.readyCh)
			}
			subs = append(subs, sub)
		}
		delete(b.channels, ch)
	}
	b.mu.Unlock()

	close(b.closeCh)
	for _, sub := range subs {
		sub.terminate(ErrPubSubBusClosed)
	}
}

func (b *PubSubBus) waitClosed() {
	b.wg.Wait()
}

func (b *PubSubBus) validateChannel(ctx context.Context, channel string) (string, error) {
	if b == nil || b.client == nil {
		return "", ErrPubSubBusClosed
	}
	if !isValidChannel(channel) {
		return "", ErrInvalidChannel
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return "", ErrPubSubBusClosed
	}
	return b.client.pubSubChannel(channel), nil
}

func (b *PubSubBus) attachSubscriber(ctx context.Context, rc rueidis.Client, sub *busSubscriber) (bool, error) {
	for {
		doneCh, fastReady, err := b.tryAttachSubscriber(ctx, rc, sub)
		if doneCh == nil {
			return fastReady, err
		}
		select {
		case <-doneCh:
		case <-ctx.Done():
			return false, ctx.Err()
		case <-b.closeCh:
			return false, ErrPubSubBusClosed
		}
	}
}

func (b *PubSubBus) tryAttachSubscriber(
	ctx context.Context,
	rc rueidis.Client,
	sub *busSubscriber,
) (<-chan struct{}, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil, false, ErrPubSubBusClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	entry := b.channels[sub.wireName]
	if entry != nil && entry.stopping {
		return entry.doneCh, false, nil
	}
	if entry == nil {
		chCtx, cancel := context.WithCancel(context.Background())
		entry = &channelEntry{
			subs:   map[*busSubscriber]struct{}{sub: {}},
			cancel: cancel,
			doneCh: make(chan struct{}),
		}
		b.channels[sub.wireName] = entry
		b.wg.Add(1)
		//nolint:contextcheck // shared channel lifecycle must stay detached from the first subscriber's request context
		go b.runChannel(chCtx, rc, sub.wireName, entry)
		return nil, false, nil
	}
	entry.subs[sub] = struct{}{}
	if entry.acked {
		sub.confirmed = true
		close(sub.readyCh)
		return nil, true, nil
	}
	return nil, false, nil
}

func (b *PubSubBus) awaitSubscriber(ctx context.Context, sub *busSubscriber) (*busSubscriber, error) {
	select {
	case <-sub.readyCh:
		b.mu.Lock()
		readyErr, closed := sub.readyErr, b.closed
		if readyErr == nil && (closed || ctx.Err() != nil) {
			b.removeSubscriberLocked(sub)
			b.mu.Unlock()
			if closed {
				return nil, ErrPubSubBusClosed
			}
			return nil, ctx.Err()
		}
		b.mu.Unlock()
		if readyErr != nil {
			return nil, readyErr
		}
		return sub, nil
	case <-ctx.Done():
		b.detachSubscriber(sub)
		return nil, ctx.Err()
	case <-b.closeCh:
		b.detachSubscriber(sub)
		return nil, ErrPubSubBusClosed
	}
}

func (b *PubSubBus) detachSubscriber(sub *busSubscriber) {
	b.mu.Lock()
	b.removeSubscriberLocked(sub)
	b.mu.Unlock()
	sub.terminate(ErrSubscriptionClosed)
}

func (b *PubSubBus) removeSubscriberLocked(sub *busSubscriber) {
	entry := b.channels[sub.wireName]
	if entry == nil {
		return
	}
	if _, ok := entry.subs[sub]; !ok {
		return
	}
	delete(entry.subs, sub)
	if len(entry.subs) == 0 && !entry.stopping {
		entry.stopping = true
		entry.cancel()
	}
}

func (b *PubSubBus) runChannel(chCtx context.Context, rc rueidis.Client, wireName string, entry *channelEntry) {
	defer b.wg.Done()

	var (
		unsubWire    rueidis.CommandClient
		unsubAttempt int
		lastUnsubAt  time.Time
	)
	subCtx := b.channelReceiveContext(chCtx, wireName, entry, &unsubWire)

	var err error
	for {
		unsubWire = nil
		err = rc.Receive(subCtx, rc.B().Subscribe().Channel(wireName).Build(), func(rueidis.PubSubMessage) {
			b.fanOutMessage(entry)
		})
		if err != nil || !b.shouldResubscribeAfterServerUnsubscribe(chCtx, entry) {
			break
		}
		if waitErr := b.waitServerUnsubscribeRetry(chCtx, wireName, &unsubAttempt, &lastUnsubAt); waitErr != nil {
			err = waitErr
			break
		}
	}
	b.sendUnsubscribeFence(chCtx, wireName, unsubWire)
	b.finishChannel(chCtx, wireName, entry, err)
}

func (b *PubSubBus) channelReceiveContext(
	chCtx context.Context,
	wireName string,
	entry *channelEntry,
	unsubWire *rueidis.CommandClient,
) context.Context {
	subCtx := rueidis.WithOnSubscriptionHook(chCtx, func(s rueidis.PubSubSubscription) {
		if s.Kind == "subscribe" && s.Channel == wireName {
			b.onChannelAck(entry)
		}
	})
	return rueidis.WithOnReceiveReturnHook(subCtx, func(err error, c rueidis.CommandClient) error {
		b.mu.Lock()
		if chCtx.Err() == nil && !entry.stopping {
			entry.acked = false
		} else if !b.closed {
			*unsubWire = c
		}
		b.mu.Unlock()
		return err
	})
}

func (b *PubSubBus) shouldResubscribeAfterServerUnsubscribe(chCtx context.Context, entry *channelEntry) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || entry.stopping || chCtx.Err() != nil {
		return false
	}
	entry.acked = false
	return true
}

func (b *PubSubBus) waitServerUnsubscribeRetry(
	chCtx context.Context,
	wireName string,
	attempt *int,
	lastAt *time.Time,
) error {
	now := b.client.currentTime()
	if lastAt.IsZero() || now.Sub(*lastAt) > subscribeRetryResetGap {
		*attempt = 1
	} else {
		*attempt++
	}
	*lastAt = now
	delay := jitteredBackoff(*attempt, subscribeInitialBackoff, subscribeMaxBackoff)
	if logger := b.client.Logger(); logger != nil {
		logger.WarnContext(
			chCtx,
			"redis_pubsub_server_unsubscribed",
			slog.String("channel", wireName),
			slog.Int("attempt", *attempt),
			slog.Duration("retry_delay", delay),
		)
	}
	return b.waitRetryDelay(chCtx, delay)
}

func (b *PubSubBus) sendUnsubscribeFence(chCtx context.Context, wireName string, unsubWire rueidis.CommandClient) {
	if unsubWire == nil {
		return
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return
	}
	unsubCtx, cancel := b.client.withCloseCancel(context.WithoutCancel(chCtx))
	_ = unsubWire.Do(unsubCtx, unsubWire.B().Unsubscribe().Channel(wireName).Build())
	cancel()
}

func (b *PubSubBus) handleWatchFailure(
	ctx context.Context,
	err error,
	interrupted bool,
	attempt *int,
	warn *pubSubWarnThrottle,
	opts *WatchSignalOptions,
) (bool, error) {
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if isTerminalWatchError(err) {
		return true, err
	}
	*attempt++
	delay := jitteredBackoff(*attempt, subscribeInitialBackoff, subscribeMaxBackoff)
	category := ErrorCategory(err)
	shouldWarn := warn.shouldWarn(b.client.currentTime(), category, interrupted)
	if opts != nil && opts.OnError != nil {
		opts.OnError(ctx, SignalWatchError{
			Err:         err,
			Category:    category,
			Attempt:     *attempt,
			RetryDelay:  delay,
			Interrupted: interrupted,
			ShouldWarn:  shouldWarn,
		})
	}
	if waitErr := b.waitRetryDelay(ctx, delay); waitErr != nil {
		return true, waitErr
	}
	return false, nil
}

func (b *PubSubBus) waitRetryDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closeCh:
		return ErrPubSubBusClosed
	case <-timer.C:
		return nil
	}
}

func (b *PubSubBus) onChannelAck(entry *channelEntry) {
	var reconnectTargets []*busSubscriber
	b.mu.Lock()
	if b.closed || entry.stopping {
		b.mu.Unlock()
		return
	}
	wasEverAcked := entry.everAcked
	entry.acked = true
	entry.everAcked = true
	for sub := range entry.subs {
		if !sub.confirmed {
			sub.confirmed = true
			close(sub.readyCh)
			continue
		}
		if wasEverAcked {
			reconnectTargets = append(reconnectTargets, sub)
		}
	}
	b.mu.Unlock()

	for _, sub := range reconnectTargets {
		sub.deliverReconnect()
	}
}

func (b *PubSubBus) fanOutMessage(entry *channelEntry) {
	b.mu.RLock()
	if b.closed || entry.stopping || !entry.acked {
		b.mu.RUnlock()
		return
	}
	if len(entry.subs) == 1 {
		var single *busSubscriber
		for sub := range entry.subs {
			if sub.confirmed {
				single = sub
			}
		}
		b.mu.RUnlock()
		if single != nil {
			single.deliverMessage()
		}
		return
	}
	targets := make([]*busSubscriber, 0, len(entry.subs))
	for sub := range entry.subs {
		if sub.confirmed {
			targets = append(targets, sub)
		}
	}
	b.mu.RUnlock()

	for _, sub := range targets {
		sub.deliverMessage()
	}
}

func (b *PubSubBus) finishChannel(chCtx context.Context, wireName string, entry *channelEntry, err error) {
	b.mu.Lock()
	if b.channels[wireName] == entry {
		delete(b.channels, wireName)
	}
	entry.stopping = true
	cause := err
	switch {
	case b.closed:
		cause = ErrPubSubBusClosed
	case cause == nil && chCtx.Err() != nil:
		cause = chCtx.Err()
	}
	terminated := make([]*busSubscriber, 0, len(entry.subs))
	for sub := range entry.subs {
		if !sub.confirmed && sub.readyErr == nil {
			sub.readyErr = cause
			close(sub.readyCh)
		}
		terminated = append(terminated, sub)
		delete(entry.subs, sub)
	}
	b.mu.Unlock()

	for _, sub := range terminated {
		sub.terminate(cause)
	}
	close(entry.doneCh)
}

func newBusSubscriber(wireName string) *busSubscriber {
	return &busSubscriber{
		wireName: wireName,
		readyCh:  make(chan struct{}),
		closeCh:  make(chan struct{}),
		notifyCh: make(chan struct{}, 1),
	}
}

func (s *busSubscriber) deliverMessage() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.sigMessages++
	s.mu.Unlock()
	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

func (s *busSubscriber) deliverReconnect() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.sigReconnected = true
	s.mu.Unlock()
	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

func (s *busSubscriber) terminate(cause error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.closeErr = cause
	s.sigMessages = 0
	s.sigReconnected = false
	close(s.closeCh)
	s.mu.Unlock()
}

func (s *busSubscriber) drainSignal() Signal {
	s.mu.Lock()
	sig := Signal{Messages: s.sigMessages, Reconnected: s.sigReconnected}
	s.sigMessages = 0
	s.sigReconnected = false
	select {
	case <-s.notifyCh:
	default:
	}
	s.mu.Unlock()
	return sig
}

func (s *busSubscriber) nextSignal(ctx context.Context) (Signal, error) {
	if !s.inNext.CompareAndSwap(false, true) {
		return Signal{}, ErrConcurrentNext
	}
	defer s.inNext.Store(false)

	for {
		if err := ctx.Err(); err != nil {
			return Signal{}, err
		}
		s.mu.Lock()
		if s.closed {
			err := s.closeErr
			s.mu.Unlock()
			return Signal{}, err
		}
		if s.sigMessages > 0 || s.sigReconnected {
			sig := Signal{Messages: s.sigMessages, Reconnected: s.sigReconnected}
			s.sigMessages = 0
			s.sigReconnected = false
			s.mu.Unlock()
			return sig, nil
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return Signal{}, ctx.Err()
		case <-s.closeCh:
			s.mu.Lock()
			err := s.closeErr
			s.mu.Unlock()
			if err == nil {
				err = ErrSubscriptionClosed
			}
			return Signal{}, err
		case <-s.notifyCh:
		}
	}
}

func (t *pubSubWarnThrottle) reset() {
	t.lastAt = time.Time{}
	t.lastCategory = ""
}

func (t *pubSubWarnThrottle) shouldWarn(now time.Time, category string, force bool) bool {
	if force || t.lastAt.IsZero() || category != t.lastCategory || now.Sub(t.lastAt) >= subscribeWarnInterval {
		t.lastAt = now
		t.lastCategory = category
		return true
	}
	return false
}

func consumeWatchedSignal(
	ctx context.Context,
	sub *SignalSubscription,
	onSignal func(context.Context, Signal),
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if onSignal != nil {
		onSignal(ctx, Signal{Reconnected: true})
	}
	progressed := false
	for {
		sig, err := sub.Next(ctx)
		if err != nil {
			return progressed, err
		}
		progressed = true
		if onSignal != nil {
			onSignal(ctx, sig)
		}
	}
}

func isTerminalWatchError(err error) bool {
	return errors.Is(err, ErrPubSubBusClosed) ||
		errors.Is(err, ErrInvalidChannel) ||
		errors.Is(err, ErrSubscriptionClosed) ||
		errors.Is(err, ErrClientClosed) ||
		errors.Is(err, ErrClientNotConfigured)
}
