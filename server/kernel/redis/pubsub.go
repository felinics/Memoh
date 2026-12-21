package redis

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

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
	// Reconnected reports that the shared Pub/Sub connection recovered after a disconnect since the previous wakeup.
	Reconnected bool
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

	mu       sync.Mutex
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

// Next blocks until at least one inbound message or reconnect notification is ready, returning the
// accumulated message count and reconnect flag atomically while resetting both for the next turn.
func (s *SignalSubscription) Next(ctx context.Context) (Signal, error) {
	if s == nil || s.sub == nil {
		return Signal{}, ErrSubscriptionClosed
	}
	return s.sub.nextSignal(ctx)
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
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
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

	var unsubWire rueidis.CommandClient
	subCtx := rueidis.WithOnSubscriptionHook(chCtx, func(s rueidis.PubSubSubscription) {
		if s.Kind == "subscribe" && s.Channel == wireName {
			b.onChannelAck(entry)
		}
	})
	subCtx = rueidis.WithOnReceiveReturnHook(subCtx, func(err error, c rueidis.CommandClient) error {
		b.mu.Lock()
		if chCtx.Err() == nil {
			entry.acked = false
		} else if !b.closed {
			unsubWire = c
		}
		b.mu.Unlock()
		return err
	})

	err := rc.Receive(subCtx, rc.B().Subscribe().Channel(wireName).Build(), func(msg rueidis.PubSubMessage) {
		b.fanOutMessage(entry, msg.Message)
	})
	if unsubWire != nil {
		b.mu.Lock()
		closed := b.closed
		b.mu.Unlock()
		if !closed {
			unsubCtx, cancel := b.client.withCloseCancel(context.WithoutCancel(chCtx))
			_ = unsubWire.Do(unsubCtx, unsubWire.B().Unsubscribe().Channel(wireName).Build())
			cancel()
		}
	}
	b.finishChannel(wireName, entry, err)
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

func (b *PubSubBus) fanOutMessage(entry *channelEntry, _ string) {
	b.mu.Lock()
	if b.closed || entry.stopping || !entry.acked {
		b.mu.Unlock()
		return
	}
	targets := make([]*busSubscriber, 0, len(entry.subs))
	for sub := range entry.subs {
		if sub.confirmed {
			targets = append(targets, sub)
		}
	}
	b.mu.Unlock()

	for _, sub := range targets {
		sub.deliverMessage()
	}
}

func (b *PubSubBus) finishChannel(wireName string, entry *channelEntry, err error) {
	b.mu.Lock()
	if b.channels[wireName] == entry {
		delete(b.channels, wireName)
	}
	entry.stopping = true
	cause := err
	switch {
	case b.closed:
		cause = ErrPubSubBusClosed
	case cause == nil:
		cause = ErrSubscriptionClosed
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
