// Package upstreamtest provides an in-memory server for testing the daemon
// against the upstream interfaces.
package upstreamtest

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// DefaultIdentity is what a new server returns from Identify.
var DefaultIdentity = upstream.Identity{InstallationID: "installation", TenantID: "tenant", WorkspaceID: "wks_test"}

// Server is an in-memory server. Its methods are safe for concurrent use.
type Server struct {
	mu      sync.Mutex
	changed chan struct{}

	nextSeq int64
	seqs    map[string]int64
	conns   []*Conn

	events    []upstream.Event
	eventErr  error
	identity  upstream.Identity
	onEvent   func(upstream.Event)
	onHello   func(upstream.Hello)
	dialError error
}

// Conn is the server side of one connection.
type Conn struct {
	srv      *Server
	startSeq int64
	identity upstream.Identity
	index    int

	mu         sync.Mutex
	closed     bool
	cancel     context.CancelFunc
	hello      *upstream.Hello
	liveSource func() []string
	queue      []upstream.Command
	replies    map[string]upstream.Reply
	nextID     int
	wake       chan struct{}
}

type daemonConn struct {
	c   *Conn
	ctx context.Context
}

// NewServer returns a server whose first daemon instance gets start
// sequence firstSeq.
func NewServer(firstSeq int64) *Server {
	return &Server{
		changed:  make(chan struct{}),
		nextSeq:  firstSeq,
		identity: DefaultIdentity,
		seqs:     make(map[string]int64),
	}
}

// Dial implements upstream.Dialer.
func (s *Server) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dialError != nil {
		return nil, s.dialError
	}
	seq, ok := s.seqs[instanceID]
	if !ok {
		seq = s.nextSeq
		s.nextSeq++
		s.seqs[instanceID] = seq
	}
	linkCtx, cancel := context.WithCancel(ctx)
	c := &Conn{
		srv:      s,
		cancel:   cancel,
		startSeq: seq,
		identity: s.identity,
		index:    len(s.conns),
		replies:  make(map[string]upstream.Reply),
		wake:     make(chan struct{}),
	}
	s.conns = append(s.conns, c)
	s.notifyLocked()
	return &daemonConn{c: c, ctx: linkCtx}, nil
}

// Identify implements upstream.Dialer.
func (s *Server) Identify(ctx context.Context) (upstream.Identity, error) {
	if err := ctx.Err(); err != nil {
		return upstream.Identity{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dialError != nil {
		return upstream.Identity{}, s.dialError
	}
	return s.identity, nil
}

// SetIdentity changes the identity given to daemons and new connections.
func (s *Server) SetIdentity(id upstream.Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity = id
}

// RefuseDials makes every later Identify and Dial fail with err; nil accepts
// again.
func (s *Server) RefuseDials(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialError = err
}

// SetEventError makes SendEvent fail with err until cleared with nil.
func (s *Server) SetEventError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventErr = err
}

// OnEvent registers f to run when a FinalEvent arrives.
func (s *Server) OnEvent(f func(upstream.Event)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onEvent = f
}

// OnHello registers f to run when a Hello arrives, before the server accepts
// it.
func (s *Server) OnHello(f func(upstream.Hello)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onHello = f
}

// WaitConn waits for the zero-based connection at index to deliver its Hello.
func (s *Server) WaitConn(tb testing.TB, index int, timeout time.Duration) *Conn {
	tb.Helper()
	var conn *Conn
	ok := s.waitFor(timeout, func() bool {
		if index >= len(s.conns) {
			return false
		}
		c := s.conns[index]
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.hello == nil {
			return false
		}
		conn = c
		return true
	})
	if !ok {
		tb.Fatalf("server: connection %d did not deliver a Hello within %s", index, timeout)
	}
	return conn
}

// ConnCount returns the number of connections dialed so far.
func (s *Server) ConnCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Event returns the first recorded event for this execution.
func (s *Server) Event(executionID string) (upstream.Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.ExecutionID == executionID {
			return e, true
		}
	}
	return upstream.Event{}, false
}

// EventCount returns how many events were received for this execution.
func (s *Server) EventCount(executionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	for _, e := range s.events {
		if e.ExecutionID == executionID {
			n++
		}
	}
	return n
}

// Events returns all received events in arrival order.
func (s *Server) Events() []upstream.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// WaitEvent waits until an event of executionID arrives and returns it.
func (s *Server) WaitEvent(tb testing.TB, executionID string, timeout time.Duration) upstream.Event {
	tb.Helper()
	var ev upstream.Event
	ok := s.waitFor(timeout, func() bool {
		for _, e := range s.events {
			if e.ExecutionID == executionID {
				ev = e
				return true
			}
		}
		return false
	})
	if !ok {
		tb.Fatalf("server: no final event for %s within %s", executionID, timeout)
	}
	return ev
}

// StartSeq returns the start sequence assigned to the connection.
func (c *Conn) StartSeq() int64 { return c.startSeq }

// Identity returns the identity given to the daemon on the connection.
func (c *Conn) Identity() upstream.Identity { return c.identity }

// Hello returns the Hello delivered on the connection.
func (c *Conn) Hello() upstream.Hello {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hello == nil {
		return upstream.Hello{}
	}
	return *c.hello
}

// LiveSample invokes the daemon's heartbeat live source registered on c.
func (c *Conn) LiveSample() []string {
	c.mu.Lock()
	fn := c.liveSource
	c.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// Send queues a command for the daemon and returns its ID.
func (c *Conn) Send(cmd upstream.Command) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cmd.ID == "" {
		c.nextID++
		cmd.ID = "cmd_" + strconv.Itoa(c.index) + "_" + strconv.Itoa(c.nextID)
	}
	c.queue = append(c.queue, cmd)
	c.wakeLocked()
	return cmd.ID
}

// Reply returns the reply to a command if one has arrived.
func (c *Conn) Reply(commandID string) (upstream.Reply, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.replies[commandID]
	return r, ok
}

// WaitReply waits for the reply to a command.
func (c *Conn) WaitReply(tb testing.TB, commandID string, timeout time.Duration) upstream.Reply {
	tb.Helper()
	var r upstream.Reply
	ok := c.srv.waitFor(timeout, func() bool {
		var found bool
		r, found = c.Reply(commandID)
		return found
	})
	if !ok {
		tb.Fatalf("server: no reply to %s within %s", commandID, timeout)
	}
	return r
}

// Call sends a command and waits for its reply.
func (c *Conn) Call(tb testing.TB, cmd upstream.Command, timeout time.Duration) upstream.Reply {
	tb.Helper()
	return c.WaitReply(tb, c.Send(cmd), timeout)
}

// Drop closes the connection, as a network failure would.
func (c *Conn) Drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

// Closed reports whether the connection is closed.
func (c *Conn) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (s *Server) waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		done := cond()
		changed := s.changed
		s.mu.Unlock()
		if done {
			return true
		}
		select {
		case <-changed:
		case <-tick.C:
		case <-deadline.C:
			s.mu.Lock()
			defer s.mu.Unlock()
			return cond()
		}
	}
}

func (s *Server) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *Server) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyLocked()
}

func (c *Conn) wakeLocked() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func (c *Conn) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	c.cancel()
	c.wakeLocked()
	go c.srv.notify()
}

func (d *daemonConn) Context() context.Context { return d.ctx }

func (d *daemonConn) StartSeq() int64 { return d.c.startSeq }

func (d *daemonConn) Identity() upstream.Identity { return d.c.identity }

func (d *daemonConn) SetLiveSource(fn func() []string) {
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	d.c.liveSource = fn
}

func (d *daemonConn) SendHello(_ context.Context, h upstream.Hello) error {
	d.c.srv.mu.Lock()
	onHello := d.c.srv.onHello
	d.c.srv.mu.Unlock()
	if onHello != nil {
		onHello(h)
	}
	d.c.mu.Lock()
	if d.c.closed {
		d.c.mu.Unlock()
		return upstream.ErrClosed
	}
	if d.c.hello != nil {
		d.c.mu.Unlock()
		return fmt.Errorf("upstreamtest: second Hello on connection %d", d.c.index)
	}
	h.Live = slices.Clone(h.Live)
	d.c.hello = &h
	d.c.mu.Unlock()
	d.c.srv.notify()
	return nil
}

func (d *daemonConn) Recv(ctx context.Context) (upstream.Command, error) {
	for {
		d.c.mu.Lock()
		if d.c.closed {
			d.c.mu.Unlock()
			return upstream.Command{}, upstream.ErrClosed
		}
		if d.c.hello != nil && len(d.c.queue) > 0 {
			cmd := d.c.queue[0]
			d.c.queue = d.c.queue[1:]
			d.c.mu.Unlock()
			return cmd, nil
		}
		wake := d.c.wake
		d.c.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return upstream.Command{}, ctx.Err()
		}
	}
}

func (d *daemonConn) Reply(_ context.Context, r upstream.Reply) error {
	d.c.mu.Lock()
	if d.c.closed {
		d.c.mu.Unlock()
		return upstream.ErrClosed
	}
	if _, dup := d.c.replies[r.CommandID]; dup {
		d.c.mu.Unlock()
		return fmt.Errorf("upstreamtest: second reply to %s", r.CommandID)
	}
	d.c.replies[r.CommandID] = r
	d.c.mu.Unlock()
	d.c.srv.notify()
	return nil
}

func (d *daemonConn) SendEvent(_ context.Context, e upstream.Event) error {
	d.c.mu.Lock()
	closed := d.c.closed
	d.c.mu.Unlock()
	if closed {
		return upstream.ErrClosed
	}
	s := d.c.srv
	s.mu.Lock()
	onEvent := s.onEvent
	eventErr := s.eventErr
	s.mu.Unlock()
	if eventErr != nil {
		return eventErr
	}
	if onEvent != nil {
		onEvent(e)
	}
	s.mu.Lock()
	s.events = append(s.events, e)
	s.notifyLocked()
	s.mu.Unlock()
	return nil
}

func (d *daemonConn) Close() error {
	d.c.Drop()
	return nil
}
