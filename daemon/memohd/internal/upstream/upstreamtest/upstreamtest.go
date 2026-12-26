// Package upstreamtest provides an in-memory server for testing the daemon
// against the upstream interfaces.
//
// The server assigns start sequences per daemon instance, keeps stored final
// events by event ID, and holds an output cache that appends a chunk only
// when its offset equals the cached length. Tests send commands on a
// connection, read the replies, and inject faults such as dropped
// connections and lost acknowledgements.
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

// Push faults.
const (
	// FaultNone stores the event and acknowledges it.
	FaultNone PushFault = iota
	// FaultDropBeforeStore closes the connection without storing the event,
	// as if the server stopped before writing it.
	FaultDropBeforeStore
	// FaultDropAfterStore stores the event and closes the connection without
	// acknowledging it, as if the acknowledgement was lost.
	FaultDropAfterStore
	// FaultReject rejects the event for good and keeps the connection.
	FaultReject
	// FaultRetry asks for the event again later and keeps the connection.
	FaultRetry
	// FaultNoAnswer never answers the event and keeps the connection.
	FaultNoAnswer
)

// DefaultIdentity is what a new server returns from Identify.
var DefaultIdentity = upstream.Identity{InstallationID: "installation", TenantID: "tenant", WorkspaceID: "wks_test"}

// PushFault selects what the server does with a pushed event.
type PushFault int

// Server is an in-memory server. Its methods are safe for concurrent use.
type Server struct {
	mu      sync.Mutex
	changed chan struct{}

	nextSeq int64
	seqs    map[string]int64
	conns   []*Conn

	events         map[string]upstream.Event
	pushes         map[string]int
	faults         []PushFault
	terminalFaults map[string]PushFault
	outputErrs     map[string]error
	identity       upstream.Identity
	onPush         func(upstream.Event)
	onHello        func(upstream.Hello)
	output         map[outputKey][]byte
	outputPushes   map[outputKey]int
	outputLimit    int
	dialError      error
}

// Conn is the server side of one connection.
type Conn struct {
	srv      *Server
	startSeq int64
	identity upstream.Identity
	index    int

	mu      sync.Mutex
	closed  bool
	hello   *upstream.Hello
	queue   []upstream.Command
	replies map[string]upstream.Reply
	nextID  int
	wake    chan struct{}
}

// daemonConn is the daemon side of a Conn.
type daemonConn struct {
	c *Conn
}

type outputKey struct {
	terminalID string
	channel    upstream.Channel
}

// NewServer returns a server whose first daemon instance gets start
// sequence firstSeq.
func NewServer(firstSeq int64) *Server {
	return &Server{
		changed:        make(chan struct{}),
		nextSeq:        firstSeq,
		identity:       DefaultIdentity,
		terminalFaults: make(map[string]PushFault),
		outputErrs:     make(map[string]error),
		seqs:           make(map[string]int64),
		events:         make(map[string]upstream.Event),
		pushes:         make(map[string]int),
		output:         make(map[outputKey][]byte),
		outputPushes:   make(map[outputKey]int),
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
	c := &Conn{
		srv:      s,
		startSeq: seq,
		identity: s.identity,
		index:    len(s.conns),
		replies:  make(map[string]upstream.Reply),
		wake:     make(chan struct{}),
	}
	s.conns = append(s.conns, c)
	s.notifyLocked()
	return &daemonConn{c: c}, nil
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

// SetTerminalFault makes every event of a terminal meet fault; FaultNone
// ends it.
func (s *Server) SetTerminalFault(terminalID string, fault PushFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.terminalFaults[terminalID] = fault
}

// FailOutput makes every chunk of a terminal fail with err; nil ends it.
func (s *Server) FailOutput(terminalID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outputErrs[terminalID] = err
}

// RefuseDials makes every later Identify and Dial fail with err; nil accepts
// again.
func (s *Server) RefuseDials(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialError = err
}

// InjectPushFaults makes the next pushed events meet the given faults in
// order; later events are stored and acknowledged.
func (s *Server) InjectPushFaults(faults ...PushFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, faults...)
}

// OnPushEvent registers f to run when an event push arrives, before the
// server handles it.
func (s *Server) OnPushEvent(f func(upstream.Event)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onPush = f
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

// Event returns the stored event of a terminal.
func (s *Server) Event(terminalID string) (upstream.Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventLocked(terminalID)
}

// Events returns the stored events ordered by event ID.
func (s *Server) Events() []upstream.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]upstream.Event, 0, len(s.events))
	for _, e := range s.events {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b upstream.Event) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	return out
}

// WaitEvent waits until an event of terminalID is stored and returns it.
func (s *Server) WaitEvent(tb testing.TB, terminalID string, timeout time.Duration) upstream.Event {
	tb.Helper()
	var ev upstream.Event
	ok := s.waitFor(timeout, func() bool {
		var found bool
		ev, found = s.eventLocked(terminalID)
		return found
	})
	if !ok {
		tb.Fatalf("server: no final event for %s within %s", terminalID, timeout)
	}
	return ev
}

// PushCount returns how many times an event ID was pushed, including pushes
// that met a fault.
func (s *Server) PushCount(eventID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pushes[eventID]
}

// Output returns the cached output of a terminal channel.
func (s *Server) Output(terminalID string, ch upstream.Channel) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.output[outputKey{terminalID, ch}])
}

// WaitOutput waits until the cached output of a terminal channel equals want.
func (s *Server) WaitOutput(tb testing.TB, terminalID string, ch upstream.Channel, want string, timeout time.Duration) {
	tb.Helper()
	ok := s.waitFor(timeout, func() bool {
		return string(s.output[outputKey{terminalID, ch}]) == want
	})
	if !ok {
		tb.Fatalf("server: cached %s of %s = %q, want %q within %s",
			ch, terminalID, s.Output(terminalID, ch), want, timeout)
	}
}

// SetOutputLimit rejects chunks that would exceed limit bytes in one channel.
// Zero leaves output unbounded.
func (s *Server) SetOutputLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outputLimit = limit
}

// OutputPushCount returns how many chunks were offered for a terminal channel.
func (s *Server) OutputPushCount(terminalID string, ch upstream.Channel) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputPushes[outputKey{terminalID, ch}]
}

// EvictOutput drops the cached output of a terminal channel.
func (s *Server) EvictOutput(terminalID string, ch upstream.Channel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.output, outputKey{terminalID, ch})
	s.notifyLocked()
}

// StartSeq returns the start sequence assigned to the connection.
func (c *Conn) StartSeq() int64 {
	return c.startSeq
}

// Identity returns the identity given to the daemon on the connection.
func (c *Conn) Identity() upstream.Identity {
	return c.identity
}

// Hello returns the Hello delivered on the connection.
func (c *Conn) Hello() upstream.Hello {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hello == nil {
		return upstream.Hello{}
	}
	return *c.hello
}

// Send queues a command for the daemon and returns its ID. An empty
// cmd.ID is replaced by a fresh ID.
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

func (s *Server) eventLocked(terminalID string) (upstream.Event, bool) {
	for _, e := range s.events {
		if e.TerminalID == terminalID {
			return e, true
		}
	}
	return upstream.Event{}, false
}

// waitFor evaluates cond with s.mu held each time the server state changes,
// until cond returns true or timeout elapses.
func (s *Server) waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	// Connection-level state changes also notify the server, but a short
	// poll keeps waits robust against missed wake-ups.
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

func (s *Server) takeFault() PushFault {
	if len(s.faults) == 0 {
		return FaultNone
	}
	f := s.faults[0]
	s.faults = s.faults[1:]
	return f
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
	c.wakeLocked()
	go c.srv.notify()
}

func (d *daemonConn) StartSeq() int64 {
	return d.c.startSeq
}

func (d *daemonConn) Identity() upstream.Identity {
	return d.c.identity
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
	h.Pending = slices.Clone(h.Pending)
	h.Quarantined = slices.Clone(h.Quarantined)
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

func (d *daemonConn) PushEvent(ctx context.Context, e upstream.Event) error {
	if err := d.requireOpen(); err != nil {
		return err
	}
	s := d.c.srv
	s.mu.Lock()
	onPush := s.onPush
	s.mu.Unlock()
	if onPush != nil {
		onPush(e)
	}
	s.mu.Lock()
	s.pushes[e.ID]++
	fault := s.terminalFaults[e.TerminalID]
	if fault == FaultNone {
		fault = s.takeFault()
	}
	if fault == FaultNone || fault == FaultDropAfterStore {
		if _, dup := s.events[e.ID]; !dup {
			s.events[e.ID] = e
		}
	}
	s.notifyLocked()
	s.mu.Unlock()
	return d.answerFault(ctx, fault)
}

func (d *daemonConn) PushOutput(_ context.Context, c upstream.Chunk) (upstream.OutputAck, error) {
	if err := d.requireOpen(); err != nil {
		return upstream.OutputAck{}, err
	}
	s := d.c.srv
	s.mu.Lock()
	defer s.mu.Unlock()
	key := outputKey{c.TerminalID, c.Channel}
	cached := s.output[key]
	s.outputPushes[key]++
	if err := s.outputErrs[c.TerminalID]; err != nil {
		s.notifyLocked()
		return upstream.OutputAck{}, err
	}
	if c.Offset != int64(len(cached)) || (s.outputLimit > 0 && len(cached)+len(c.Data) > s.outputLimit) {
		s.notifyLocked()
		return upstream.OutputAck{Accepted: false, Length: int64(len(cached))}, nil
	}
	s.output[key] = append(cached, c.Data...)
	s.notifyLocked()
	return upstream.OutputAck{Accepted: true, Length: int64(len(s.output[key]))}, nil
}

func (d *daemonConn) Close() error {
	d.c.Drop()
	return nil
}

// answerFault answers a pushed event. Without a fault the event is stored
// and acknowledged, even if the connection closes while the acknowledgement
// is returned.
func (d *daemonConn) answerFault(ctx context.Context, fault PushFault) error {
	switch fault {
	case FaultReject:
		return &upstream.RejectedError{Reason: upstream.RejectUnavailable}
	case FaultRetry:
		return upstream.ErrRetry
	case FaultNoAnswer:
		<-ctx.Done()
		return ctx.Err()
	case FaultDropBeforeStore, FaultDropAfterStore:
		d.c.Drop()
		return upstream.ErrClosed
	case FaultNone:
	}
	return nil
}

func (d *daemonConn) requireOpen() error {
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	if d.c.closed {
		return upstream.ErrClosed
	}
	return nil
}
