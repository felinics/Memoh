// Package daemon connects the daemon to the server and carries out its
// commands on local terminals, keeping terminal records, tombstones, and
// final events durable so that a restarted daemon still reports every
// result.
package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Names inside the state directory.
const (
	// StateFile is the SQLite database of local records.
	StateFile = "memohd.db"
	// OutputDir holds one directory of output files per terminal.
	OutputDir = "output"
)

const (
	defaultRedialDelay  = time.Second
	defaultOutputPoll   = 200 * time.Millisecond
	defaultReadLimit    = 64 << 10
	maxReadLimit        = 1 << 20
	defaultPushChunkLen = 32 << 10
	// defaultAnswerTimeout bounds the wait for the answer to one message, so
	// that a message the server never answers cannot block the others.
	defaultAnswerTimeout = 30 * time.Second
)

// Config configures a Daemon.
type Config struct {
	// WorkDir sets the default command directory independently of file access.
	WorkDir string
	// FileRoot opts in to scoped file operations. When enabled, WorkDir must be inside it.
	FileRoot string
	// ProfilePath locates the private credentials independently of the state directory.
	ProfilePath string
	// Store keeps the local records; the caller closes it after Run returns.
	Store *store.Store
	// Dialer opens connections to the server.
	Dialer upstream.Dialer
	// WorkspaceID is the Workspace the daemon is configured for. It is
	// required and must match the credential and the state directory.
	WorkspaceID string
	// CredentialFingerprint identifies the configured server and credential.
	// Without it a revocation at startup cannot authorize local recovery.
	CredentialFingerprint store.CredentialFingerprint
	// OutputDir is the directory of output files.
	OutputDir string
	// Output limits apply to the combined stdout and stderr of a command and
	// to all stored files respectively. Zero disables each limit.
	MaxOutputBytes, MaxStoredOutputBytes int64
	// OutputRetention expires local files after server acknowledgement. Zero keeps them.
	OutputRetention time.Duration
	// Start creates held processes; nil uses terminal.StartProcess.
	Start terminal.StartFunc
	// Logger receives operational logs; nil discards them.
	Logger *slog.Logger
	// RedialDelay is the first wait after a failure to connect or to deliver
	// an event; later waits grow.
	RedialDelay time.Duration
	// AnswerTimeout is how long to wait for the answer to an event or an
	// output chunk before sending it again.
	AnswerTimeout time.Duration
	// OutputPollInterval is how often running commands' output files are
	// checked for new output to push.
	OutputPollInterval time.Duration
}

// Daemon runs terminals for the server.
type Daemon struct {
	files      *filesystem.Files
	initialDir os.FileInfo
	cfg        Config
	log        *slog.Logger
	mgr        *terminal.Manager
	instanceID string
	// identity is confirmed before the connection loop starts.
	identity upstream.Identity

	// startSeq is the start sequence of this run, known once the first
	// connection is established.
	mu       sync.Mutex
	startSeq int64
	conn     upstream.Conn

	// eventsChanged wakes the event sender; outputs tracks output pushes.
	eventsChanged chan struct{}
	outputs       *outputPusher
}

// New returns a Daemon for cfg.
func New(cfg Config) *Daemon {
	if cfg.Start == nil {
		cfg.Start = terminal.StartProcess
	}
	if cfg.RedialDelay <= 0 {
		cfg.RedialDelay = defaultRedialDelay
	}
	if cfg.OutputPollInterval <= 0 {
		cfg.OutputPollInterval = defaultOutputPoll
	}
	if cfg.AnswerTimeout <= 0 {
		cfg.AnswerTimeout = defaultAnswerTimeout
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	d := &Daemon{
		cfg:           cfg,
		log:           log,
		instanceID:    "inst_" + rand.Text(),
		eventsChanged: make(chan struct{}, 1),
	}
	d.mgr = terminal.NewManager(cfg.Store, d.start, cfg.OutputDir)
	d.outputs = newOutputPusher(d.mgr, log, cfg.OutputPollInterval, cfg.AnswerTimeout, d.newBackoff)
	return d
}

// Run confirms with the server that the state directory belongs to this
// Workspace, handles the records of the previous run, then connects
// and serves commands until ctx ends. When ctx ends, Run stops recording
// anything more for unbounded commands. The next run handles them. Commands
// using timed execution or bounded capture are stopped and recorded before orderly shutdown.
//
// Revocation ends this run's terminals and returns upstream.ErrRevoked.
// At startup only the last verified credential may trigger that cleanup.
// A replaced instance ends its own terminals before returning
// upstream.ErrSuperseded, since its successor may run on a different machine.
// Run also leaves unbounded terminals for recovery when
// the server no longer speaks this protocol version or is no longer the one
// the state directory belongs to.
func (d *Daemon) Run(ctx context.Context) error {
	if d.cfg.MaxOutputBytes < 0 || d.cfg.MaxStoredOutputBytes < 0 || d.cfg.OutputRetention < 0 {
		return errors.New("daemon: negative output limit or retention")
	}
	d.mgr.SetObserver(terminal.Observer{
		Started:     d.outputs.add,
		Ended:       d.outputs.end,
		EventQueued: d.wakeEvents,
		Error: func(terminalID string, err error) {
			d.log.ErrorContext(ctx, "terminal failed", slog.String("terminal_id", terminalID), slog.Any("error", err))
		},
	})
	defer d.mgr.Close(ctx)
	if err := d.confirmIdentity(ctx); err != nil {
		return err
	}
	// Identity is verified. A removed project must not strand processes from
	// the previous run, but must still prevent accepting new work.
	if err := d.mgr.Recover(ctx); err != nil {
		return fmt.Errorf("daemon: recover previous run: %w", err)
	}
	if err := d.openProject(); err != nil {
		return err
	}
	if d.files != nil {
		defer func() { _ = d.files.Close() }()
	}

	if err := d.mgr.SetOutputLimits(d.cfg.MaxOutputBytes, d.cfg.MaxStoredOutputBytes, d.cfg.OutputRetention > 0); err != nil {
		return fmt.Errorf("daemon: configure output limits: %w", err)
	}
	var wg sync.WaitGroup
	pushCtx, stopPushing := context.WithCancel(ctx)
	if d.cfg.OutputRetention > 0 {
		d.trimOutput(pushCtx)
		wg.Go(func() {
			tick := time.NewTicker(min(time.Hour, max(time.Second, d.cfg.OutputRetention/2)))
			defer tick.Stop()
			for {
				select {
				case <-pushCtx.Done():
					return
				case <-tick.C:
					d.trimOutput(pushCtx)
				}
			}
		})
	}
	wg.Go(func() { d.sendEvents(pushCtx) })
	wg.Go(func() { d.outputs.run(pushCtx, d.currentConn) })
	err := d.serve(ctx)
	stopPushing()
	wg.Wait()
	return err
}

// openProject sets the command directory independently of file access.
func (d *Daemon) openProject() error {
	if d.cfg.WorkDir != "" {
		path, err := filesystem.WorkingDirectory(d.cfg.WorkDir)
		if err != nil {
			return fmt.Errorf("daemon: open working directory: %w", err)
		}
		d.cfg.WorkDir = path
		d.initialDir, err = os.Stat(path)
		if err != nil {
			return err
		}
	}
	if d.cfg.FileRoot != "" {
		files, err := filesystem.Open(d.cfg.FileRoot, filepath.Dir(d.cfg.OutputDir), d.cfg.WorkDir, d.cfg.ProfilePath)
		if err != nil {
			return fmt.Errorf("daemon: open project root: %w", err)
		}
		d.cfg.WorkDir, err = files.Base()
		if err != nil {
			return errors.Join(err, files.Close())
		}
		d.files = files
	}
	return nil
}

func (d *Daemon) trimOutput(ctx context.Context) {
	if err := d.mgr.TrimOutput(ctx, time.Now().Add(-d.cfg.OutputRetention)); err != nil && ctx.Err() == nil {
		d.log.WarnContext(ctx, "retained output cleanup failed", slog.Any("error", err))
	}
}

// serve keeps one connection adopted at a time until ctx ends or connecting
// again cannot help.
func (d *Daemon) serve(ctx context.Context) error {
	retry := d.newBackoff()
	for {
		conn, err := d.cfg.Dialer.Dial(ctx, d.instanceID)
		if err == nil {
			err = d.handle(ctx, conn, retry)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, upstream.ErrRevoked) {
			d.log.ErrorContext(ctx, "credential revoked, terminating every terminal", slog.Any("error", err))
			return errors.Join(err, d.killAll(ctx))
		}
		if errors.Is(err, upstream.ErrSuperseded) {
			d.log.ErrorContext(ctx, "superseded by a newer daemon, terminating every terminal", slog.Any("error", err))
			return errors.Join(err, d.killAll(ctx))
		}
		if errors.Is(err, upstream.ErrIncompatible) || errors.Is(err, store.ErrIdentityMismatch) {
			return err
		}
		// Even a refused credential is tried again: the results on this
		// machine can be delivered once the server accepts it.
		d.log.WarnContext(ctx, "connection ended", slog.Any("error", err))
		if err := retry.wait(ctx); err != nil {
			return err
		}
	}
}

// killAll terminates every running terminal. No command is being executed
// when serve calls it, so no terminal can start meanwhile.
func (d *Daemon) killAll(ctx context.Context) error {
	var errs []error
	for _, id := range d.mgr.Live() {
		if err := d.mgr.Kill(ctx, id, true); err != nil {
			errs = append(errs, fmt.Errorf("daemon: terminate %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// handle adopts conn: it sends the Hello and then serves commands until the
// connection fails. The server may still refuse the connection after the
// Hello, so retry is reset only by a command or by a connection that lasts.
func (d *Daemon) handle(ctx context.Context, conn upstream.Conn, retry *backoff) error {
	defer func() { _ = conn.Close() }()
	if got := conn.Identity(); got != d.identity {
		return fmt.Errorf("daemon: connected to %+v instead of %+v: %w", got, d.identity, store.ErrIdentityMismatch)
	}
	if err := d.bindStartSeq(conn.StartSeq()); err != nil {
		return err
	}
	hello, err := d.hello(ctx)
	if err != nil {
		return err
	}
	if err := conn.SendHello(ctx, hello); err != nil {
		return fmt.Errorf("daemon: send Hello: %w", err)
	}
	adopted := time.Now()
	defer func() {
		if time.Since(adopted) >= stableAfter*d.cfg.RedialDelay {
			retry.reset()
		}
	}()
	d.setConn(conn)
	defer d.setConn(nil)
	d.outputs.resync()
	d.wakeEvents()
	return d.serveCommands(ctx, conn, retry)
}

// Commands for one terminal run in arrival order. Stop file operations on
// disconnect and wait for all handlers before releasing the connection.
func (d *Daemon) serveCommands(ctx context.Context, conn upstream.Conn, retry *backoff) error {
	var running sync.WaitGroup
	defer running.Wait()
	queues := newTerminalQueues()
	fileCtx, stopFiles := context.WithCancel(ctx)
	defer stopFiles()
	fileSlots := make(chan struct{}, 8)
	for {
		cmd, err := conn.Recv(ctx)
		if err != nil {
			return fmt.Errorf("daemon: receive: %w", err)
		}
		retry.reset()
		if cmd.File != nil {
			select {
			case fileSlots <- struct{}{}:
				running.Go(func() {
					defer func() { <-fileSlots }()
					d.reply(fileCtx, conn, cmd)
				})
			default:
				if err = conn.Reply(ctx, upstream.Reply{CommandID: cmd.ID, File: &filesystem.Result{}, FileError: filesystem.ErrLimit}); err != nil {
					return err
				}
			}
			continue
		}
		queues.run(cmd.TerminalID, &running, func() { d.reply(ctx, conn, cmd) })
	}
}

func (d *Daemon) reply(ctx context.Context, conn upstream.Conn, cmd upstream.Command) {
	reply := d.execute(ctx, cmd)
	reply.CommandID = cmd.ID
	if err := conn.Reply(ctx, reply); err != nil {
		d.log.WarnContext(ctx, "reply not sent", slog.String("command_id", cmd.ID), slog.Any("error", err))
	}
}

// hello describes the terminals of this run and the events not yet
// acknowledged. A terminal leaves the live list only after its final event
// is queued, so reading the live list first lists every terminal in at least
// one of the two lists.
func (d *Daemon) hello(ctx context.Context) (upstream.Hello, error) {
	live := d.mgr.Live()
	events, quarantined, err := d.cfg.Store.EventHeaders(ctx)
	if err != nil {
		return upstream.Hello{}, fmt.Errorf("daemon: list event headers: %w", err)
	}
	h := upstream.Hello{StartSeq: d.seq(), Live: live, Complete: true}
	if omitted := len(quarantined) - maxReportedEvents; omitted > 0 {
		for _, ev := range quarantined[:omitted] {
			h.Overflow = append(h.Overflow, ev.TerminalID)
		}
		d.log.WarnContext(ctx, "older quarantined events left out of the Hello", slog.Int("omitted", omitted))
		quarantined = quarantined[omitted:]
		h.Complete = false
	}
	if omitted := len(events) - maxReportedEvents; omitted > 0 {
		for _, ev := range events[maxReportedEvents:] {
			h.Overflow = append(h.Overflow, ev.TerminalID)
		}
		d.log.WarnContext(ctx, "newer pending events left out of the Hello", slog.Int("omitted", omitted))
		events = events[:maxReportedEvents]
		h.Complete = false
	}
	for _, ev := range quarantined {
		h.Quarantined = append(h.Quarantined, upstream.PendingEvent{EventID: ev.EventID, TerminalID: ev.TerminalID})
	}
	for _, ev := range events {
		h.Pending = append(h.Pending, upstream.PendingEvent{EventID: ev.EventID, TerminalID: ev.TerminalID})
	}
	return h, nil
}

// execute carries out one command and returns its reply.
func (d *Daemon) execute(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.File != nil {
		if d.files == nil {
			return upstream.Reply{File: &filesystem.Result{}, FileError: errors.ErrUnsupported}
		}
		result, err := d.files.Do(ctx, *cmd.File)
		return upstream.Reply{File: &result, FileError: err}
	}
	switch cmd.Kind {
	case upstream.CommandSpawn, upstream.CommandSpawnPTY:
		return d.spawn(ctx, cmd)
	case upstream.CommandUpdateViewer, upstream.CommandReadViewer:
		return d.viewer(ctx, cmd)
	case upstream.CommandKill:
		if err := terminal.ValidateID(cmd.TerminalID); err != nil {
			return errorReply(err)
		}
		if err := d.mgr.Kill(ctx, cmd.TerminalID, cmd.StartSeq == d.seq()); err != nil {
			return errorReply(err)
		}
		return upstream.Reply{Status: upstream.ReplyOK}
	case upstream.CommandReadOutput:
		return d.readOutput(ctx, cmd)
	case upstream.CommandWriteStdin, upstream.CommandCloseStdin:
		return d.writeStdin(ctx, cmd)
	default:
		return upstream.Reply{Status: upstream.ReplyError, Message: fmt.Sprintf("unknown command kind %d", cmd.Kind)}
	}
}

// Validate the selected directory inside the durable start attempt. A rejected
// directory must produce a final start failure even if the reply is lost.
func (d *Daemon) start(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
	if d.files != nil {
		if _, err := d.files.Base(); err != nil {
			return nil, &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: err}
		}
	} else if d.initialDir != nil {
		now, err := os.Stat(d.cfg.WorkDir)
		if err != nil || !os.SameFile(d.initialDir, now) {
			return nil, &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: os.ErrPermission}
		}
	}
	return d.cfg.Start(ctx, spec)
}

func (d *Daemon) spawn(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.StartSeq != d.seq() {
		return upstream.Reply{Status: upstream.ReplyStaleBoot}
	}
	spec, err := processSpec(cmd.Spawn, d.cfg.WorkDir)
	if err != nil && !errors.Is(err, os.ErrInvalid) {
		return errorReply(err)
	}
	req := terminal.Request{
		InvalidDirectory: err != nil,
		Timeout:          cmd.Spawn.Timeout,
		TerminalID:       cmd.TerminalID,
		StartSeq:         cmd.StartSeq,
		Spec:             spec,
	}
	spawn := d.mgr.Spawn
	if cmd.Kind == upstream.CommandSpawnPTY {
		size, sizeErr := ptySize(cmd.Size)
		if sizeErr != nil {
			return errorReply(sizeErr)
		}
		req.Spec.TTY = &size
		spawn = d.mgr.SpawnWithFeed
	}
	res, err := spawn(ctx, req)
	if err != nil {
		return errorReply(err)
	}
	switch res.Status {
	case terminal.SpawnStarted:
		return upstream.Reply{Status: upstream.ReplyOK}
	case terminal.SpawnStartFailed:
		return upstream.Reply{Status: upstream.ReplyStartFailed, StartFailure: res.StartFailure}
	case terminal.SpawnFinal:
		return upstream.Reply{Status: upstream.ReplyFinal}
	default:
		return upstream.Reply{Status: upstream.ReplyError, Message: "unknown spawn outcome"}
	}
}

// writeStdin applies input only for terminals of this run. For an earlier run
// it cannot tell what was applied, which the server reads from staleboot.
func (d *Daemon) writeStdin(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.StartSeq != d.seq() {
		return upstream.Reply{Status: upstream.ReplyStaleBoot}
	}
	if cmd.Kind == upstream.CommandCloseStdin {
		err := d.mgr.CloseStdin(ctx, cmd.TerminalID)
		switch {
		case err == nil:
			return upstream.Reply{Status: upstream.ReplyOK}
		case errors.Is(err, terminal.ErrUnknownTerminal):
			return upstream.Reply{Status: upstream.ReplyNotFound}
		case errors.Is(err, terminal.ErrNoStdin):
			return upstream.Reply{Status: upstream.ReplyNotApplied}
		default:
			return upstream.Reply{Status: upstream.ReplyUnknown}
		}
	}
	status, err := d.mgr.Write(ctx, cmd.TerminalID, cmd.Write.ID, cmd.Write.Data)
	if err != nil {
		return errorReply(err)
	}
	switch status {
	case terminal.WriteApplied:
		return upstream.Reply{Status: upstream.ReplyOK}
	case terminal.WriteNotApplied:
		return upstream.Reply{Status: upstream.ReplyNotApplied}
	default:
		return upstream.Reply{Status: upstream.ReplyUnknown}
	}
}

func (d *Daemon) readOutput(ctx context.Context, cmd upstream.Command) upstream.Reply {
	limit := cmd.Read.Limit
	if limit <= 0 {
		limit = defaultReadLimit
	}
	limit = min(limit, maxReadLimit)
	data, sealed, err := d.mgr.ReadOutput(ctx, cmd.TerminalID, cmd.Read.Channel, cmd.Read.Offset, limit)
	if errors.Is(err, terminal.ErrUnknownTerminal) {
		return upstream.Reply{Status: upstream.ReplyNotFound}
	}
	if err != nil {
		return errorReply(err)
	}
	return upstream.Reply{Status: upstream.ReplyOK, Output: &upstream.OutputData{Data: data, Sealed: sealed}}
}

func (d *Daemon) wakeEvents() {
	select {
	case d.eventsChanged <- struct{}{}:
	default:
	}
}

// bindStartSeq records the start sequence of this run from the first
// connection; a later connection with another sequence means the server no
// longer treats this process as the same run.
func (d *Daemon) bindStartSeq(seq int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.startSeq == 0 {
		d.startSeq = seq
		return nil
	}
	if d.startSeq != seq {
		return fmt.Errorf("daemon: server assigned start sequence %d to this run, which has %d", seq, d.startSeq)
	}
	return nil
}

func (d *Daemon) seq() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startSeq
}

func (d *Daemon) setConn(conn upstream.Conn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conn = conn
}

func (d *Daemon) currentConn() upstream.Conn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn
}

func errorReply(err error) upstream.Reply {
	return upstream.Reply{Status: upstream.ReplyError, Message: err.Error()}
}
