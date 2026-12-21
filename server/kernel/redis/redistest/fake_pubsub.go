package redistest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// FakePubSubServer is a minimal in-process RESP3 Pub/Sub responder for offline unit tests.
type FakePubSubServer struct {
	addr             string
	mu               sync.Mutex
	closed           bool
	nextConnID       uint64
	conns            map[uint64]net.Conn
	writeMu          map[uint64]*sync.Mutex
	channelConns     map[string]map[uint64]struct{}
	subAcks          []uint64
	ackNotifyCh      chan struct{}
	subscribeErr     string
	subscribeTries   int
	publishBlackhole bool
	wg               sync.WaitGroup
}

// StartFakePubSub starts a local RESP3 Pub/Sub server and registers tb.Cleanup to stop it.
func StartFakePubSub(tb testing.TB) *FakePubSubServer {
	tb.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen fake pubsub server: %v", err)
	}
	s := &FakePubSubServer{
		addr:         ln.Addr().String(),
		conns:        make(map[uint64]net.Conn),
		writeMu:      make(map[uint64]*sync.Mutex),
		channelConns: make(map[string]map[uint64]struct{}),
		ackNotifyCh:  make(chan struct{}, 1),
	}
	tb.Cleanup(func() {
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
			s.wg.Go(func() { s.serve(id, c) })
		}
	})
	return s
}

// DeadAddr returns a loopback host:port that refuses connections immediately.
func DeadAddr(tb testing.TB) string {
	tb.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen closed port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// Addr returns the host:port address of this fake server.
func (s *FakePubSubServer) Addr() string { return s.addr }

// CloseConn forcibly closes one client connection by ID to simulate a network drop.
func (s *FakePubSubServer) CloseConn(id uint64) {
	s.mu.Lock()
	c := s.conns[id]
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// ForceUnsubscribe pushes an unsolicited server-side unsubscribe frame for channel on conn id.
func (s *FakePubSubServer) ForceUnsubscribe(id uint64, channel string) bool {
	return s.handleUnsubscribe(id, []string{channel})
}

// SetSubscribeError configures an optional RESP error string (for example "NOPERM no permissions")
// returned to subsequent SUBSCRIBE commands; pass an empty string to restore normal SUBSCRIBE ACKs.
func (s *FakePubSubServer) SetSubscribeError(errMsg string) {
	s.mu.Lock()
	s.subscribeErr = errMsg
	s.mu.Unlock()
}

// SubscribeAttempts returns the total number of SUBSCRIBE channel requests received by this fake server.
func (s *FakePubSubServer) SubscribeAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscribeTries
}

// SetPublishBlackhole enables or disables silent dropping of PUBLISH replies to simulate a network blackhole.
func (s *FakePubSubServer) SetPublishBlackhole(enabled bool) {
	s.mu.Lock()
	s.publishBlackhole = enabled
	s.mu.Unlock()
}

// WaitSubscribeAck blocks until a SUBSCRIBE ACK is sent and returns its connection ID.
func (s *FakePubSubServer) WaitSubscribeAck(tb testing.TB) uint64 {
	tb.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if len(s.subAcks) > 0 {
			id := s.subAcks[0]
			s.subAcks = s.subAcks[1:]
			s.mu.Unlock()
			return id
		}
		s.mu.Unlock()
		select {
		case <-s.ackNotifyCh:
		case <-timer.C:
			tb.Fatal("timed out waiting for fake pubsub subscribe ACK")
			return 0
		case <-tb.Context().Done():
			tb.Fatal("test context canceled waiting for fake pubsub subscribe ACK")
			return 0
		}
	}
}

// Publish writes one RESP3 Pub/Sub payload frame to every connection subscribed to channel.
func (s *FakePubSubServer) Publish(channel, payload string) int {
	s.mu.Lock()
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

func (s *FakePubSubServer) closeAll() {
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

func (s *FakePubSubServer) writeConn(id uint64, b []byte) bool {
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

func (s *FakePubSubServer) serve(id uint64, c net.Conn) {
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
		s.mu.Unlock()
	}()
	r := bufio.NewReader(c)
	for {
		args, err := readRESPArgs(r)
		if err != nil || len(args) == 0 {
			return
		}
		if !s.handleCmd(id, args) {
			return
		}
	}
}

func (s *FakePubSubServer) handleCmd(id uint64, args []string) bool {
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		return s.writeConn(id, []byte("%2\r\n$5\r\nproto\r\n:3\r\n$7\r\nversion\r\n$5\r\n8.0.0\r\n"))
	case "SUBSCRIBE":
		return s.handleSubscribe(id, args[1:])
	case "UNSUBSCRIBE":
		return s.handleUnsubscribe(id, args[1:])
	case "PUBLISH":
		if len(args) < 3 {
			return false
		}
		s.mu.Lock()
		blackhole := s.publishBlackhole
		s.mu.Unlock()
		if blackhole {
			return true
		}
		return s.writeConn(id, fmt.Appendf(nil, ":%d\r\n", s.Publish(args[1], args[2])))
	case "PING":
		return s.writeConn(id, []byte("+PONG\r\n"))
	default:
		return s.writeConn(id, []byte("+OK\r\n"))
	}
}

func (s *FakePubSubServer) handleSubscribe(id uint64, channels []string) bool {
	for _, channel := range channels {
		s.mu.Lock()
		s.subscribeTries++
		subErr := s.subscribeErr
		if subErr == "" {
			if s.channelConns[channel] == nil {
				s.channelConns[channel] = make(map[uint64]struct{})
			}
			s.channelConns[channel][id] = struct{}{}
		}
		s.mu.Unlock()
		if subErr != "" {
			if !s.writeConn(id, fmt.Appendf(nil, "-%s\r\n", subErr)) {
				return false
			}
			continue
		}
		if !s.writeConn(id, fmt.Appendf(nil, ">3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(channel), channel)) {
			return false
		}
		s.mu.Lock()
		s.subAcks = append(s.subAcks, id)
		s.mu.Unlock()
		select {
		case s.ackNotifyCh <- struct{}{}:
		default:
		}
	}
	return true
}

func (s *FakePubSubServer) handleUnsubscribe(id uint64, channels []string) bool {
	for _, channel := range channels {
		s.mu.Lock()
		if set := s.channelConns[channel]; set != nil {
			delete(set, id)
			if len(set) == 0 {
				delete(s.channelConns, channel)
			}
		}
		s.mu.Unlock()
		if !s.writeConn(id, fmt.Appendf(nil, ">3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(channel), channel)) {
			return false
		}
	}
	return true
}

func readRESPArgs(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "*") {
		return nil, io.EOF
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 0 {
		return nil, io.EOF
	}
	args := make([]string, n)
	for i := range n {
		hdr, hErr := r.ReadString('\n')
		if hErr != nil || !strings.HasPrefix(hdr, "$") {
			return nil, io.EOF
		}
		sz, convErr := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if convErr != nil || sz < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, sz+2)
		if _, fErr := io.ReadFull(r, buf); fErr != nil {
			return nil, fErr
		}
		args[i] = string(buf[:sz])
	}
	return args, nil
}
