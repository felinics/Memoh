package redis_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type brokerEvent struct {
	ConnID  uint64
	Kind    string
	Channel string
}

type fakeRESP3Server struct {
	addr            string
	mu              sync.Mutex
	closed          bool
	nextConnID      uint64
	conns           map[uint64]net.Conn
	writeMu         map[uint64]*sync.Mutex
	channelConns    map[string]map[uint64]struct{}
	published       []string
	events          []brokerEvent
	eventCh         chan struct{}
	onSubscribe     func(connID uint64, channel string) string
	onUnsubscribe   func(connID uint64, channel string)
	onPing          func(connID uint64) bool
	pubSubConnCount int
	wg              sync.WaitGroup
}

type ctxCheckHandler struct {
	onHandle func(context.Context, string)
}

type attemptCaptureHandler struct {
	inner     *captureRetryHandler
	onAttempt func(int64)
}

func startFakeRESP3Server(t *testing.T) *fakeRESP3Server {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake RESP3 server: %v", err)
	}
	s := &fakeRESP3Server{
		addr:         ln.Addr().String(),
		conns:        make(map[uint64]net.Conn),
		writeMu:      make(map[uint64]*sync.Mutex),
		channelConns: make(map[string]map[uint64]struct{}),
		eventCh:      make(chan struct{}, 1),
	}
	t.Cleanup(func() {
		_ = ln.Close()
		s.closeAll()
		s.wg.Wait()
	})
	s.wg.Go(func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = c.Close()
				return
			}
			s.nextConnID++
			id := s.nextConnID
			s.conns[id] = c
			s.writeMu[id] = &sync.Mutex{}
			s.mu.Unlock()
			s.wg.Go(func() { s.serveConn(id, c) })
		}
	})
	return s
}

func (s *fakeRESP3Server) serveConn(id uint64, c net.Conn) {
	isPubSub := false
	defer func() {
		_ = c.Close()
		s.mu.Lock()
		delete(s.conns, id)
		delete(s.writeMu, id)
		for channel, set := range s.channelConns {
			delete(set, id)
			if len(set) == 0 {
				delete(s.channelConns, channel)
			}
		}
		s.events = append(s.events, brokerEvent{ConnID: id, Kind: "cleaned"})
		s.mu.Unlock()
		s.notify()
	}()
	r := bufio.NewReader(c)
	for {
		args, err := readRESPCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		if !s.handleCommand(id, args, &isPubSub) {
			return
		}
	}
}

func (s *fakeRESP3Server) handleCommand(id uint64, args []string, isPubSub *bool) bool {
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		return s.writeConn(id, []byte("%2\r\n$5\r\nproto\r\n:3\r\n$7\r\nversion\r\n$5\r\n8.0.0\r\n"))
	case "SUBSCRIBE":
		if !*isPubSub {
			*isPubSub = true
			s.mu.Lock()
			s.pubSubConnCount++
			s.mu.Unlock()
		}
		for _, channel := range args[1:] {
			s.mu.Lock()
			onSub := s.onSubscribe
			s.mu.Unlock()
			if onSub != nil {
				if errReply := onSub(id, channel); errReply != "" {
					if !s.writeConn(id, []byte(errReply)) {
						return false
					}
					continue
				}
			}
			s.mu.Lock()
			if s.channelConns[channel] == nil {
				s.channelConns[channel] = make(map[uint64]struct{})
			}
			s.channelConns[channel][id] = struct{}{}
			cnt := len(s.channelConns)
			s.events = append(s.events, brokerEvent{ConnID: id, Kind: "subscribe_ack", Channel: channel})
			s.mu.Unlock()
			if !s.writeConn(id, fmt.Appendf(nil, ">3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(channel), channel, cnt)) {
				return false
			}
			s.notify()
		}
		return true
	case "UNSUBSCRIBE":
		for _, channel := range args[1:] {
			s.mu.Lock()
			onUnsub := s.onUnsubscribe
			s.mu.Unlock()
			if onUnsub != nil {
				onUnsub(id, channel)
			}
			s.mu.Lock()
			if set := s.channelConns[channel]; set != nil {
				delete(set, id)
				if len(set) == 0 {
					delete(s.channelConns, channel)
				}
			}
			s.events = append(s.events, brokerEvent{ConnID: id, Kind: "unsubscribe", Channel: channel})
			s.mu.Unlock()
			if !s.writeConn(id, fmt.Appendf(nil, ">3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(channel), channel)) {
				return false
			}
			s.notify()
		}
		return true
	case "PING":
		s.mu.Lock()
		onPing := s.onPing
		s.mu.Unlock()
		if onPing != nil && !onPing(id) {
			return true
		}
		return s.writeConn(id, []byte("+PONG\r\n"))
	case "PUBLISH":
		if len(args) < 3 {
			return false
		}
		return s.writeConn(id, fmt.Appendf(nil, ":%d\r\n", s.publishDirect(args[1], args[2])))
	default:
		return s.writeConn(id, []byte("+OK\r\n"))
	}
}

func (s *fakeRESP3Server) writeConn(id uint64, b []byte) bool {
	s.mu.Lock()
	c, wmu := s.conns[id], s.writeMu[id]
	s.mu.Unlock()
	if c == nil || wmu == nil {
		return false
	}
	wmu.Lock()
	_, err := c.Write(b)
	wmu.Unlock()
	return err == nil
}

func (s *fakeRESP3Server) publishDirect(channel, payload string) int {
	s.mu.Lock()
	s.published = append(s.published, channel)
	ids := make([]uint64, 0, len(s.channelConns[channel]))
	for id := range s.channelConns[channel] {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	frame := fmt.Appendf(nil, ">3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(channel), channel, len(payload), payload)
	delivered := 0
	for _, id := range ids {
		if s.writeConn(id, frame) {
			delivered++
		}
	}
	return delivered
}

func (s *fakeRESP3Server) sendMessageToConn(id uint64, channel, payload string) {
	_ = s.writeConn(id, fmt.Appendf(nil, ">3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(channel), channel, len(payload), payload))
}

func (s *fakeRESP3Server) forceUnsubscribe(id uint64, channel string) bool {
	s.mu.Lock()
	if set := s.channelConns[channel]; set != nil {
		delete(set, id)
		if len(set) == 0 {
			delete(s.channelConns, channel)
		}
	}
	s.mu.Unlock()
	return s.writeConn(id, fmt.Appendf(nil, ">3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(channel), channel))
}

func (s *fakeRESP3Server) closeConn(id uint64) {
	s.mu.Lock()
	c := s.conns[id]
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (s *fakeRESP3Server) closeAll() {
	s.mu.Lock()
	s.closed = true
	list := make([]net.Conn, 0, len(s.conns))
	for _, c := range s.conns {
		list = append(list, c)
	}
	s.mu.Unlock()
	for _, c := range list {
		_ = c.Close()
	}
}

func (s *fakeRESP3Server) pubSubConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pubSubConnCount
}

func (s *fakeRESP3Server) publishedChannels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.published)
}

func (s *fakeRESP3Server) notify() {
	select {
	case s.eventCh <- struct{}{}:
	default:
	}
}

func (s *fakeRESP3Server) waitNotify(t *testing.T, desc string, check func() bool) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if check() {
			return
		}
		select {
		case <-s.eventCh:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", desc)
		case <-t.Context().Done():
			t.Fatalf("test context canceled waiting for %s", desc)
		}
	}
}

func (s *fakeRESP3Server) waitForEvent(t *testing.T, pred func(brokerEvent) bool) brokerEvent {
	t.Helper()
	var found brokerEvent
	s.waitNotify(t, "fake RESP3 server event", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, ev := range s.events {
			if pred(ev) {
				found = ev
				return true
			}
		}
		return false
	})
	return found
}

func (s *fakeRESP3Server) waitForZeroConns(t *testing.T) {
	t.Helper()
	s.waitNotify(t, "zero server conns", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.conns) == 0
	})
}

func openPubSubTestClient(t *testing.T, addr string, pingInterval, ioTimeout time.Duration) *redis.Client {
	t.Helper()
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.PingInterval = pingInterval
	cfg.IOTimeout = ioTimeout
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func mustSubSignal(t *testing.T, client *redis.Client, channel string) *redis.SignalSubscription {
	t.Helper()
	sub, err := client.PubSub().SubscribeSignal(t.Context(), channel)
	if err != nil {
		t.Fatalf("SubscribeSignal(%q): %v", channel, err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}

func waitSignal(t *testing.T, sub *redis.SignalSubscription) redis.Signal {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sig, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("SignalSubscription.Next: %v", err)
	}
	return sig
}

func TestPubSubCoreMultiplexingAndSingleflight(t *testing.T) {
	t.Parallel()

	broker := startFakeRESP3Server(t)
	var dials atomic.Int64
	firstDial, releaseDial := make(chan struct{}), make(chan struct{})
	closeReleaseDial := sync.OnceFunc(func() { close(releaseDial) })
	var dialOnce sync.Once
	t.Cleanup(closeReleaseDial)

	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{broker.addr}
	client, err := redis.OpenWithDialerForTest(cfg, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		dialOnce.Do(func() {
			close(firstDial)
			<-releaseDial
		})
		var nd net.Dialer
		return nd.DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatalf("OpenWithDialerForTest: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// Validation & lazy dial: invalid channels must not open any connection.
	for _, bad := range []string{"", " ", " channel", "channel "} {
		if _, subErr := client.PubSub().SubscribeSignal(t.Context(), bad); !errors.Is(subErr, redis.ErrInvalidChannel) {
			t.Fatalf("SubscribeSignal(%q) = %v, want ErrInvalidChannel", bad, subErr)
		}
	}
	if dials.Load() != 0 {
		t.Fatalf("dials before first subscribe = %d, want 0", dials.Load())
	}

	// Concurrent cold-start subscribes coalesce into 1 physical dial and 1 shared connection.
	var wg sync.WaitGroup
	subs := make([]*redis.SignalSubscription, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() {
			subs[i], errs[i] = client.PubSub().SubscribeSignal(t.Context(), fmt.Sprintf("channel-%d", i%2))
		})
	}
	<-firstDial
	closeReleaseDial()
	wg.Wait()
	for i, sErr := range errs {
		if sErr != nil {
			t.Fatalf("cold-start subscribe %d failed: %v", i, sErr)
		}
	}
	if got := broker.pubSubConns(); dials.Load() != 1 || got != 1 {
		t.Fatalf("dials=%d pubSubConns=%d, want 1 and 1", dials.Load(), got)
	}

	// Coalesced delivery + refcount UNSUBSCRIBE + Next closed/bus-closed/concurrent rejection.
	for range 3 {
		broker.publishDirect("channel-0", "p")
	}
	for total := uint64(0); total < 3; {
		sig := waitSignal(t, subs[0])
		if sig.Reconnected {
			t.Fatalf("unexpected Reconnected on healthy conn: %+v", sig)
		}
		total += sig.Messages
	}
	_ = subs[0].Close()
	if _, err := subs[0].Next(t.Context()); !errors.Is(err, redis.ErrSubscriptionClosed) {
		t.Fatalf("closed Next err = %v, want ErrSubscriptionClosed", err)
	}
	if got := broker.publishDirect("channel-0", "still-active"); got != 1 {
		t.Fatalf("channel-0 dropped prematurely while peer sub active: %d", got)
	}
	_ = subs[2].Close()
	broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "unsubscribe" && ev.Channel == "channel-0" })

	// Concurrent Next rejection while blocked idle.
	waitCtx, cancelWait := context.WithCancel(t.Context())
	defer cancelWait()
	nextErrs := make(chan error, 2)
	for range 2 {
		go func() {
			_, nErr := subs[1].Next(waitCtx)
			nextErrs <- nErr
		}()
	}
	if firstErr := <-nextErrs; !errors.Is(firstErr, redis.ErrConcurrentNext) {
		t.Fatalf("concurrent Next = %v, want ErrConcurrentNext", firstErr)
	}
	cancelWait()
	if secondErr := <-nextErrs; !errors.Is(secondErr, context.Canceled) {
		t.Fatalf("canceled Next = %v, want context.Canceled", secondErr)
	}

	_ = client.Close()
	if _, err := subs[1].Next(t.Context()); !errors.Is(err, redis.ErrPubSubBusClosed) {
		t.Fatalf("post-Client.Close Next = %v, want ErrPubSubBusClosed", err)
	}
	broker.waitForZeroConns(t)
}

func TestPubSubReconnectGateAndFatalError(t *testing.T) {
	t.Parallel()

	t.Run("ping_probe_timeout_and_reconnect_ack_gate", func(t *testing.T) {
		t.Parallel()
		broker := startFakeRESP3Server(t)
		client := openPubSubTestClient(t, broker.addr, 30*time.Millisecond, 80*time.Millisecond)

		var firstConnID atomic.Uint64
		reconnSeen, releaseAck := make(chan struct{}), make(chan struct{})
		closeReleaseAck := sync.OnceFunc(func() { close(releaseAck) })
		var reconnOnce sync.Once
		t.Cleanup(closeReleaseAck)
		broker.mu.Lock()
		broker.onPing = func(connID uint64) bool { return connID != firstConnID.Load() }
		broker.onSubscribe = func(connID uint64, channel string) string {
			if channel == "channel-rec" && firstConnID.Load() != 0 && connID > firstConnID.Load() {
				reconnOnce.Do(func() { close(reconnSeen) })
				<-releaseAck
			}
			return ""
		}
		broker.mu.Unlock()

		sub1 := mustSubSignal(t, client, "channel-rec")
		ack1 := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "channel-rec" })
		firstConnID.Store(ack1.ConnID)

		// PONG timeout triggers reconnect; while reconnect ACK is unconfirmed, new subscribe must wait.
		<-reconnSeen
		shortCtx, cancelShort := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancelShort()
		if _, err := client.PubSub().SubscribeSignal(shortCtx, "channel-rec"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("SubscribeSignal during reconnect outage = %v, want DeadlineExceeded", err)
		}
		closeReleaseAck()

		if sig := waitSignal(t, sub1); !sig.Reconnected || sig.Messages != 0 {
			t.Fatalf("post-pong-timeout signal = %+v, want {0 true}", sig)
		}
		broker.publishDirect("channel-rec", "alive")
		if sig := waitSignal(t, sub1); sig.Messages != 1 || sig.Reconnected {
			t.Fatalf("post-recovery signal = %+v, want {1 false}", sig)
		}
	})

	t.Run("fatal_noperm_terminates_confirmed_subscriber", func(t *testing.T) {
		t.Parallel()
		broker := startFakeRESP3Server(t)
		client := openPubSubTestClient(t, broker.addr, time.Minute, 5*time.Second)

		sub1 := mustSubSignal(t, client, "channel-acl")
		ack1 := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "channel-acl" })
		broker.mu.Lock()
		broker.onSubscribe = func(connID uint64, channel string) string {
			if channel == "channel-acl" && connID > ack1.ConnID {
				return "-NOPERM no permissions\r\n"
			}
			return ""
		}
		broker.mu.Unlock()

		broker.closeConn(ack1.ConnID)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if _, err := sub1.Next(ctx); err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("Next after NOPERM = %v, want NOPERM", err)
		}
		broker.mu.Lock()
		broker.onSubscribe = nil
		broker.mu.Unlock()
		sub2 := mustSubSignal(t, client, "channel-acl")
		broker.publishDirect("channel-acl", "ok")
		if sig := waitSignal(t, sub2); sig.Messages != 1 {
			t.Fatalf("re-subscribe signal = %+v, want Messages=1", sig)
		}
	})
}

func TestPubSubUnsubscribeSafety(t *testing.T) {
	t.Parallel()

	t.Run("cancel_before_first_ack_unsubscribes", func(t *testing.T) {
		t.Parallel()
		broker := startFakeRESP3Server(t)
		client := openPubSubTestClient(t, broker.addr, time.Minute, 5*time.Second)

		seen, release := make(chan struct{}), make(chan struct{})
		closeRelease := sync.OnceFunc(func() { close(release) })
		var once sync.Once
		t.Cleanup(closeRelease)
		broker.mu.Lock()
		broker.onSubscribe = func(_ uint64, channel string) string {
			if channel == "ghost" {
				once.Do(func() { close(seen) })
				<-release
			}
			return ""
		}
		broker.mu.Unlock()

		subCtx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, sErr := client.PubSub().SubscribeSignal(subCtx, "ghost")
			errCh <- sErr
		}()
		<-seen
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel before ACK err = %v, want context.Canceled", err)
		}
		closeRelease()
		broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "unsubscribe" && ev.Channel == "ghost" })
		if got := broker.publishDirect("ghost", "x"); got != 0 {
			t.Fatalf("ghost subscription remained: publishDirect = %d", got)
		}
	})

	t.Run("stalled_unsubscribe_fences_until_ping_probe_timeout", func(t *testing.T) {
		t.Parallel()
		broker := startFakeRESP3Server(t)
		client := openPubSubTestClient(t, broker.addr, 40*time.Millisecond, 120*time.Millisecond)

		oldSub := mustSubSignal(t, client, "stall")
		ack1 := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "stall" })
		entered, release := make(chan struct{}), make(chan struct{})
		closeRelease := sync.OnceFunc(func() { close(release) })
		var once sync.Once
		t.Cleanup(closeRelease)
		broker.mu.Lock()
		broker.onUnsubscribe = func(connID uint64, channel string) {
			if connID == ack1.ConnID && channel == "stall" {
				once.Do(func() { close(entered) })
				<-release
			}
		}
		broker.onPing = func(connID uint64) bool { return connID != ack1.ConnID }
		broker.mu.Unlock()

		_ = oldSub.Close()
		<-entered
		newSub := mustSubSignal(t, client, "stall")
		broker.waitForEvent(t, func(ev brokerEvent) bool {
			return ev.ConnID > ack1.ConnID && ev.Kind == "subscribe_ack" && ev.Channel == "stall"
		})
		broker.publishDirect("stall", "ok")
		if sig := waitSignal(t, newSub); sig.Messages != 1 {
			t.Fatalf("newSub after stalled UNSUBSCRIBE = %+v, want Messages=1", sig)
		}
	})

	t.Run("inflight_message_flood_during_unsubscribe_does_not_deadlock", func(t *testing.T) {
		t.Parallel()
		broker := startFakeRESP3Server(t)
		client := openPubSubTestClient(t, broker.addr, time.Minute, 5*time.Second)

		otherSub := mustSubSignal(t, client, "other")
		floodSub := mustSubSignal(t, client, "flood")
		ack := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "flood" })
		var once sync.Once
		broker.mu.Lock()
		broker.onUnsubscribe = func(connID uint64, channel string) {
			if connID == ack.ConnID && channel == "flood" {
				once.Do(func() {
					for i := range 48 {
						broker.sendMessageToConn(connID, "flood", fmt.Sprintf("m-%d", i))
					}
				})
			}
		}
		broker.mu.Unlock()

		_ = floodSub.Close()
		broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "unsubscribe" && ev.Channel == "flood" })
		broker.publishDirect("other", "alive")
		if sig := waitSignal(t, otherSub); sig.Messages != 1 {
			t.Fatalf("otherSub = %+v, want Messages=1", sig)
		}
		resub := mustSubSignal(t, client, "flood")
		broker.publishDirect("flood", "fresh")
		if sig := waitSignal(t, resub); sig.Messages != 1 {
			t.Fatalf("resub = %+v, want Messages=1", sig)
		}
	})
}

func TestPubSubRetryLogDetachesCallerContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	logged := make(chan bool, 1)
	logger := slog.New(&ctxCheckHandler{onHandle: func(ctx context.Context, msg string) {
		if msg == "redis_pubsub_connection_failed" {
			select {
			case logged <- ctx.Value(ctxKey{}) != nil:
			default:
			}
		}
	}})
	broker := startFakeRESP3Server(t)
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{broker.addr}
	cfg.DialTimeout = 200 * time.Millisecond
	cfg.Logger = logger
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	callerCtx := context.WithValue(t.Context(), ctxKey{}, "req-123")
	sub, err := client.PubSub().SubscribeSignal(callerCtx, "ch")
	if err != nil {
		t.Fatalf("SubscribeSignal: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	ack := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "ch" })
	broker.closeConn(ack.ConnID)

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case leaked := <-logged:
		if leaked {
			t.Fatal("retry log leaked caller context value from first dial caller")
		}
	case <-timer.C:
		t.Fatal("timed out waiting for redis_pubsub_connection_failed log record")
	case <-t.Context().Done():
		t.Fatal("test context canceled waiting for redis_pubsub_connection_failed log record")
	}
}

func (h *ctxCheckHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *ctxCheckHandler) Handle(ctx context.Context, r slog.Record) error {
	h.onHandle(ctx, r.Message)
	return nil
}
func (h *ctxCheckHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ctxCheckHandler) WithGroup(string) slog.Handler      { return h }

func TestPubSubConcurrent(t *testing.T) {
	t.Parallel()

	broker := startFakeRESP3Server(t)
	client := openPubSubTestClient(t, broker.addr, 40*time.Millisecond, 400*time.Millisecond)
	longSig := mustSubSignal(t, client, "channel-long")
	ackLong := broker.waitForEvent(t, func(ev brokerEvent) bool { return ev.Kind == "subscribe_ack" && ev.Channel == "channel-long" })

	startCh := make(chan struct{})
	var (
		wg         sync.WaitGroup
		shortSubOK atomic.Int64
	)
	for id := range 8 {
		wg.Go(func() {
			<-startCh
			channel := fmt.Sprintf("channel-w-%d", id%4)
			for range 3 {
				subCtx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				s, sErr := client.PubSub().SubscribeSignal(subCtx, channel)
				cancel()
				if sErr == nil {
					shortSubOK.Add(1)
					_ = s.Close()
					_ = s.Close()
				}
			}
		})
	}
	wg.Go(func() {
		<-startCh
		for i := range 20 {
			broker.publishDirect("channel-long", fmt.Sprintf("c-%d", i))
		}
	})
	wg.Go(func() {
		<-startCh
		broker.closeConn(ackLong.ConnID)
	})
	close(startCh)
	wg.Wait()

	if shortSubOK.Load() == 0 {
		t.Fatal("expected at least one short-lived subscriber to succeed during churn")
	}
	broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.ConnID > ackLong.ConnID && ev.Kind == "subscribe_ack" && ev.Channel == "channel-long"
	})
	for reconnected := false; !reconnected; {
		reconnected = waitSignal(t, longSig).Reconnected
	}
	if got := broker.publishDirect("channel-long", "sentinel"); got != 1 {
		t.Fatalf("publishDirect(sentinel) = %d, want 1", got)
	}
	if sig := waitSignal(t, longSig); sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("post-churn live signal = %+v, want {Messages:1 Reconnected:false}", sig)
	}

	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Go(func() { _ = client.Close() })
	}
	closeWG.Wait()
	broker.waitForZeroConns(t)
}

func TestPubSubSlowConsumerDoesNotBlockPeersOrCommands(t *testing.T) {
	t.Parallel()

	broker := startFakeRESP3Server(t)
	client := openPubSubTestClient(t, broker.addr, time.Minute, 5*time.Second)

	slowSub := mustSubSignal(t, client, "slow")
	fastSub := mustSubSignal(t, client, "fast")

	// Flood far beyond rueidis's 16-slot per-subscription channel buffer without calling slowSub.Next().
	const floodCount = 500
	for i := range floodCount {
		if n := broker.publishDirect("slow", fmt.Sprintf("flood-%d", i)); n != 1 {
			t.Fatalf("publishDirect(slow, %d) = %d, want 1", i, n)
		}
	}

	// Same shared connection must still deliver peer channel messages and low-latency commands.
	if n := broker.publishDirect("fast", "barrier"); n != 1 {
		t.Fatalf("publishDirect(fast) = %d, want 1", n)
	}
	if sig := waitSignal(t, fastSub); sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("fastSub signal = %+v, want {Messages:1 Reconnected:false}", sig)
	}
	pingCtx, cancelPing := context.WithTimeout(t.Context(), time.Second)
	defer cancelPing()
	if err := client.Ping(pingCtx); err != nil {
		t.Fatalf("client.Ping while slow consumer idle failed: %v", err)
	}

	// Because fastSub's frame followed all 500 slow frames on the same TCP stream, slowSub must coalesce all 500.
	if sig := waitSignal(t, slowSub); sig.Messages != floodCount || sig.Reconnected {
		t.Fatalf("slowSub coalesced signal = %+v, want {Messages:%d Reconnected:false}", sig, floodCount)
	}
}

func TestPubSubServerUnsubscribeSelfHealsAndLogs(t *testing.T) {
	t.Parallel()

	var (
		logMu      sync.Mutex
		unsubLogs  int
		logNotify  = make(chan struct{}, 1)
		logHandler = &ctxCheckHandler{onHandle: func(_ context.Context, msg string) {
			if msg == "redis_pubsub_server_unsubscribed" {
				logMu.Lock()
				unsubLogs++
				logMu.Unlock()
				select {
				case logNotify <- struct{}{}:
				default:
				}
			}
		}}
	)

	broker := startFakeRESP3Server(t)
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{broker.addr}
	cfg.Logger = slog.New(logHandler)
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	sub := mustSubSignal(t, client, "evict")
	ack1 := broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.Kind == "subscribe_ack" && ev.Channel == "evict"
	})

	if !broker.forceUnsubscribe(ack1.ConnID, "evict") {
		t.Fatal("forceUnsubscribe failed")
	}

	// PubSubBus must log a warning, automatically resubscribe, and deliver Reconnected=true (never ErrSubscriptionClosed).
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-logNotify:
	case <-timer.C:
		t.Fatal("timed out waiting for redis_pubsub_server_unsubscribed log")
	case <-t.Context().Done():
		t.Fatal("test context canceled waiting for redis_pubsub_server_unsubscribed log")
	}

	broker.waitNotify(t, "second subscribe_ack after server unsubscribe", func() bool {
		broker.mu.Lock()
		defer broker.mu.Unlock()
		acks := 0
		for _, ev := range broker.events {
			if ev.Kind == "subscribe_ack" && ev.Channel == "evict" {
				acks++
			}
		}
		return acks >= 2
	})

	if sig := waitSignal(t, sub); !sig.Reconnected || sig.Messages != 0 {
		t.Fatalf("post-server-unsubscribe signal = %+v, want {Messages:0 Reconnected:true}", sig)
	}
	if n := broker.publishDirect("evict", "after-heal"); n != 1 {
		t.Fatalf("publishDirect after self-heal = %d, want 1", n)
	}
	if sig := waitSignal(t, sub); sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("post-heal live signal = %+v, want {Messages:1 Reconnected:false}", sig)
	}

	// Local Close() still returns ErrSubscriptionClosed exclusively.
	if err := sub.Close(); err != nil {
		t.Fatalf("sub.Close: %v", err)
	}
	if _, err := sub.Next(t.Context()); !errors.Is(err, redis.ErrSubscriptionClosed) {
		t.Fatalf("Next after local Close() = %v, want ErrSubscriptionClosed", err)
	}
}

func TestPubSubReconnectAttemptResetsAfterStableWindow(t *testing.T) {
	t.Parallel()

	logHandler := &captureRetryHandler{}
	notifyCh := make(chan int64, 8)
	wrapHandler := &attemptCaptureHandler{
		inner: logHandler,
		onAttempt: func(attempt int64) {
			notifyCh <- attempt
		},
	}

	broker := startFakeRESP3Server(t)
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{broker.addr}
	cfg.Logger = slog.New(wrapHandler)
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	)
	client.SetClockForTest(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	sub := mustSubSignal(t, client, "stable")
	ack1 := broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.Kind == "subscribe_ack" && ev.Channel == "stable"
	})

	// First disconnect: attempt=1.
	broker.closeConn(ack1.ConnID)
	if got := waitAttempt(t, notifyCh); got != 1 {
		t.Fatalf("first disconnect attempt = %d, want 1", got)
	}
	ack2 := broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.ConnID > ack1.ConnID && ev.Kind == "subscribe_ack" && ev.Channel == "stable"
	})
	_ = waitSignal(t, sub)

	// Immediate second disconnect within reset window: attempt=2.
	broker.closeConn(ack2.ConnID)
	if got := waitAttempt(t, notifyCh); got != 2 {
		t.Fatalf("second immediate disconnect attempt = %d, want 2", got)
	}
	ack3 := broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.ConnID > ack2.ConnID && ev.Kind == "subscribe_ack" && ev.Channel == "stable"
	})
	_ = waitSignal(t, sub)

	// Advance clock past 2*subscribeMaxBackoff (10s): effective attempt must reset to 1.
	clockMu.Lock()
	now = now.Add(15 * time.Second)
	clockMu.Unlock()

	broker.closeConn(ack3.ConnID)
	if got := waitAttempt(t, notifyCh); got != 1 {
		t.Fatalf("post-stable-window disconnect attempt = %d, want 1", got)
	}
	_ = waitSignal(t, sub)
}

func (h *attemptCaptureHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.inner.Enabled(ctx, lvl)
}

func (h *attemptCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	_ = h.inner.Handle(ctx, r)
	if r.Message == "redis_pubsub_connection_failed" {
		rec := h.inner.last()
		h.onAttempt(rec.attempt)
	}
	return nil
}

func (h *attemptCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *attemptCaptureHandler) WithGroup(string) slog.Handler      { return h }

func waitAttempt(t *testing.T, ch <-chan int64) int64 {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatal("timed out waiting for redis_pubsub_connection_failed attempt")
		return 0
	case <-t.Context().Done():
		t.Fatal("test context canceled waiting for attempt")
		return 0
	}
}

func TestPubSubWatchSignalThrottleAndTerminalExit(t *testing.T) {
	t.Parallel()

	broker := startFakeRESP3Server(t)
	var (
		subErrMu sync.Mutex
		subErr   = "-NOPERM no permissions\r\n"
	)
	broker.mu.Lock()
	broker.onSubscribe = func(_ uint64, _ string) string {
		subErrMu.Lock()
		defer subErrMu.Unlock()
		return subErr
	}
	broker.mu.Unlock()

	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{broker.addr}
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	)
	client.SetClockForTest(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	errEvents := make(chan redis.SignalWatchError, 16)
	signals := make(chan redis.Signal, 8)
	watchErrCh := make(chan error, 1)
	go func() {
		watchErrCh <- client.PubSub().WatchSignal(t.Context(), "watch:ch", func(_ context.Context, sig redis.Signal) {
			signals <- sig
		}, &redis.WatchSignalOptions{
			OnError: func(_ context.Context, ev redis.SignalWatchError) {
				errEvents <- ev
			},
		})
	}()

	waitEv := func() redis.SignalWatchError {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case ev := <-errEvents:
			return ev
		case <-timer.C:
			t.Fatal("timed out waiting for WatchSignal error event")
			return redis.SignalWatchError{}
		case <-t.Context().Done():
			t.Fatal("test context canceled waiting for WatchSignal error event")
			return redis.SignalWatchError{}
		}
	}

	// Attempt 1: NOPERM -> ShouldWarn=true.
	ev1 := waitEv()
	if ev1.Category != "redis_noperm" || ev1.Attempt != 1 || ev1.Interrupted || !ev1.ShouldWarn {
		t.Fatalf("ev1 = %+v, want category=redis_noperm attempt=1 interrupted=false shouldWarn=true", ev1)
	}
	// Attempt 2: same NOPERM within 60s -> ShouldWarn=false.
	ev2 := waitEv()
	if ev2.Category != "redis_noperm" || ev2.Attempt != 2 || ev2.ShouldWarn {
		t.Fatalf("ev2 = %+v, want throttled same-category attempt=2 shouldWarn=false", ev2)
	}

	// Category changes to WRONGPASS -> ShouldWarn=true immediately.
	subErrMu.Lock()
	subErr = "-WRONGPASS invalid credentials\r\n"
	subErrMu.Unlock()
	for {
		ev := waitEv()
		if ev.Category == "redis_wrongpass" {
			if !ev.ShouldWarn {
				t.Fatalf("category change ev = %+v, want ShouldWarn=true", ev)
			}
			break
		}
	}

	// Clear subscribe error -> WatchSignal connects and delivers initial Reconnected catch-up.
	subErrMu.Lock()
	subErr = ""
	subErrMu.Unlock()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case sig := <-signals:
		if !sig.Reconnected || sig.Messages != 0 {
			t.Fatalf("initial WatchSignal catch-up = %+v, want {Messages:0 Reconnected:true}", sig)
		}
	case <-timer.C:
		t.Fatal("timed out waiting for WatchSignal recovery")
	case <-t.Context().Done():
		t.Fatal("test context canceled waiting for WatchSignal recovery")
	}

	// Closing client ends WatchSignal cleanly with ErrPubSubBusClosed.
	_ = client.Close()
	if got := <-watchErrCh; !errors.Is(got, redis.ErrPubSubBusClosed) {
		t.Fatalf("WatchSignal exit = %v, want ErrPubSubBusClosed", got)
	}
}
