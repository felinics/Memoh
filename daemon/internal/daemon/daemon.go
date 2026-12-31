// Package daemon connects to the server and supervises in-memory single-script
// PTY terminals for one daemon boot.
package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/acp"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	defaultRedialDelay   = time.Second
	defaultReadLimit     = 64 << 10
	maxReadLimit         = 1 << 20
	defaultAnswerTimeout = 30 * time.Second
	finishedSweepEvery   = time.Minute
)

// ErrLocalUpdateDrain signals that a periodic local update waited for the daemon
// to become idle and drained gracefully without a server UpgradeRequired frame.
var ErrLocalUpdateDrain = errors.New("daemon: draining for scheduled local update")

// Config configures a Daemon.
type Config struct {
	// WorkDir sets the default command directory independently of file access.
	WorkDir string
	// FileRoot pins the directory exposed to scoped file operations. It is
	// required; when WorkDir is also set, WorkDir must remain inside FileRoot.
	FileRoot string
	// ProfilePath keeps the daemon configuration inaccessible through file
	// operations; it does not need to live physically outside the home directory.
	ProfilePath string
	// PrivateDirs lists additional directories that must remain inaccessible
	// through file operations.
	PrivateDirs []string
	// StateDir is the private directory holding the lock and identity binding.
	StateDir string
	// ServerURL is the validated server origin returned to terminal tool calls over IPC.
	ServerURL string
	// Store holds the directory's verified identity binding; the caller closes it after Run returns.
	Store *store.Store
	// Dialer opens connections to the server.
	Dialer upstream.Dialer
	// WorkspaceID is the Workspace the daemon is configured for.
	WorkspaceID string
	// Start creates held processes; nil uses execution.StartProcess.
	Start execution.StartFunc
	// Logger receives operational logs; nil discards them.
	Logger *slog.Logger
	// RedialDelay is the first wait after a failed connection attempt.
	RedialDelay time.Duration
	// AnswerTimeout bounds one-shot server calls such as Identify and FinalEvent sends.
	AnswerTimeout time.Duration
	// DrainSignal requests a local idle drain for periodic updates when closed.
	DrainSignal <-chan struct{}
	// OnLocalReady runs once after the local project root and private boundaries
	// are pinned, before any server identity check or link handshake.
	OnLocalReady func()
	// OnLocalReadyErr runs once after the local project root and private boundaries
	// are pinned, before any server identity check or link handshake. If it returns
	// a non-nil error, Run returns immediately without calling confirmIdentity or
	// dialing the server.
	OnLocalReadyErr func(context.Context) error
	// AuthStopSignal immediately tears down the active link, cancels in-flight tool
	// delegations and executions, and exits the reconnect loop when closed (used when
	// a native owner session logs out or is revoked).
	AuthStopSignal <-chan struct{}
	// Project optionally supplies a pre-opened, private-boundary-verified local
	// project root held open across standby and reconnect cycles by the caller.
	// When non-nil, Run reuses Project without closing it on exit.
	Project *Project
}

// Project holds an opened and private-boundary-verified local project root
// handle shared across daemon standby and connected lifecycles.
type Project struct {
	files   *filesystem.Files
	workDir string
}

// Daemon supervises in-memory terminal executions for one daemon boot.
type Daemon struct {
	files      *filesystem.Files
	ownsFiles  bool
	cfg        Config
	log        *slog.Logger
	mgr        *execution.Manager
	acpMgr     *acp.Manager
	instanceID string
	identity   upstream.Identity

	mu       sync.Mutex
	startSeq int64
	conn     upstream.Conn
}

// OpenProject opens fileRoot, validates private directory boundaries, and
// resolves the canonical working directory before local readiness or update
// health receipts are emitted. Callers must call Close when exiting.
func OpenProject(fileRoot, stateDir, workDir, profilePath string, privateDirs ...string) (*Project, error) {
	if fileRoot == "" {
		return nil, errors.New("daemon: no project root configured")
	}
	if workDir != "" {
		path, err := filesystem.WorkingDirectory(workDir)
		if err != nil {
			return nil, fmt.Errorf("daemon: open working directory: %w", err)
		}
		workDir = path
	}
	files, err := filesystem.Open(fileRoot, stateDir, workDir, profilePath, privateDirs...)
	if err != nil {
		return nil, fmt.Errorf("daemon: open project root: %w", err)
	}
	base, err := files.Base()
	if err != nil {
		return nil, errors.Join(err, files.Close())
	}
	return &Project{
		files:   files,
		workDir: base,
	}, nil
}

// WorkDir returns the verified canonical working directory inside the project root.
func (p *Project) WorkDir() string {
	if p == nil {
		return ""
	}
	return p.workDir
}

// Close releases the pinned project root handle.
func (p *Project) Close() error {
	if p == nil || p.files == nil {
		return nil
	}
	err := p.files.Close()
	p.files = nil
	return err
}

// New returns a Daemon for cfg.
func New(cfg Config) *Daemon {
	if cfg.Start == nil {
		cfg.Start = execution.StartProcess
	}
	if cfg.RedialDelay <= 0 {
		cfg.RedialDelay = defaultRedialDelay
	}
	if cfg.AnswerTimeout <= 0 {
		cfg.AnswerTimeout = defaultAnswerTimeout
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	d := &Daemon{
		cfg:        cfg,
		log:        log,
		acpMgr:     acp.NewManager(cfg.WorkDir),
		instanceID: "inst_" + rand.Text(),
	}
	d.mgr = execution.NewManager(d.start)
	return d
}

// Run pins the configured project root and private boundaries, notifies
// OnLocalReady, verifies the directory binding with the server, and then
// connects and serves commands until ctx ends or a terminal error occurs.
//
// A required upgrade stops dispatch and drains running executions without
// signaling them before returning *clientversion.RequiredError. Revocation and takeover
// terminate all active terminals and revoke all tool credentials immediately.
func (d *Daemon) Run(ctx context.Context) error {
	d.mgr.SetObserver(execution.Observer{
		FinalEvent: func(ev upstream.Event) {
			d.sendFinalEvent(ctx, ev)
		},
		Error: func(executionID string, err error) {
			d.log.ErrorContext(ctx, "execution failed", slog.String("execution_id", executionID), slog.Any("error", err))
		},
	})
	defer func() {
		if d.ownsFiles && d.files != nil {
			_ = d.files.Close()
		}
		d.files = nil
		d.ownsFiles = false
	}()
	defer d.mgr.Close(ctx)
	defer d.acpMgr.CloseAll()
	if err := d.openProject(); err != nil {
		return err
	}
	d.acpMgr.SetWorkDir(d.cfg.WorkDir)
	if d.cfg.OnLocalReady != nil {
		d.cfg.OnLocalReady()
	}
	if d.cfg.OnLocalReadyErr != nil {
		if err := d.cfg.OnLocalReadyErr(ctx); err != nil {
			return err
		}
	}
	if err := d.confirmIdentity(ctx); err != nil {
		return err
	}

	sweepCtx, stopSweep := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(finishedSweepEvery)
		defer tick.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-tick.C:
				d.mgr.SweepFinished()
			}
		}
	})

	err := d.serve(ctx)
	stopSweep()
	wg.Wait()
	if d.authStopped() {
		return errors.Join(upstream.ErrRevoked, d.killAll(context.WithoutCancel(ctx)))
	}
	if _, ok := errors.AsType[*clientversion.RequiredError](err); ok || errors.Is(err, ErrLocalUpdateDrain) {
		if drainErr := d.mgr.Drain(ctx); drainErr != nil {
			return drainErr
		}
	}
	return err
}

// ActiveCount reports how many terminal or ACP executions are currently live.
func (d *Daemon) ActiveCount() int {
	return len(d.mgr.Live()) + len(d.acpMgr.LiveExecutionIDs())
}

func (d *Daemon) sendFinalEvent(ctx context.Context, ev upstream.Event) {
	conn := d.currentConn()
	if conn == nil {
		d.log.WarnContext(ctx, "final event dropped while disconnected",
			slog.String("event_id", ev.ID), slog.String("execution_id", ev.ExecutionID))
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, d.cfg.AnswerTimeout)
	defer cancel()
	if err := conn.SendEvent(sendCtx, ev); err != nil {
		d.log.WarnContext(ctx, "final event delivery failed",
			slog.String("event_id", ev.ID), slog.String("execution_id", ev.ExecutionID), slog.Any("error", err))
	}
}

func (d *Daemon) openProject() error {
	if d.cfg.Project != nil {
		if d.cfg.Project.files == nil {
			return errors.New("daemon: project root handle is closed")
		}
		base, err := d.cfg.Project.files.Base()
		if err != nil {
			return fmt.Errorf("daemon: verify pre-opened project root: %w", err)
		}
		d.cfg.WorkDir = base
		d.files = d.cfg.Project.files
		d.ownsFiles = false
		return nil
	}
	proj, err := OpenProject(d.cfg.FileRoot, d.cfg.StateDir, d.cfg.WorkDir, d.cfg.ProfilePath, d.cfg.PrivateDirs...)
	if err != nil {
		return err
	}
	d.cfg.WorkDir = proj.workDir
	d.files = proj.files
	d.ownsFiles = true
	return nil
}

func upgradeError(err error) error {
	required, ok := errors.AsType[*clientversion.RequiredError](err)
	if !ok {
		return nil
	}
	if required == nil || required.Minimum <= clientversion.Number() {
		return errors.New("daemon: invalid minimum release")
	}
	return required
}

func dispatchStop(ctx, linkCtx context.Context) error {
	if cause := context.Cause(linkCtx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func (d *Daemon) serve(ctx context.Context) error {
	linkCtx, cancelLink := d.watchAuthStop(ctx)
	defer cancelLink()
	retry := d.newBackoff()
	for {
		if d.authStopped() {
			return d.handleAuthStop(ctx)
		}
		conn, err := d.cfg.Dialer.Dial(linkCtx, d.instanceID)
		if err == nil {
			err = d.handle(linkCtx, conn, retry)
			err = errors.Join(err, dispatchStop(linkCtx, conn.Context()))
		}
		if stop, terminalErr := d.classifyServeTerminal(ctx, err); stop {
			return terminalErr
		}
		d.log.WarnContext(ctx, "connection ended", slog.Any("error", err))
		if waitErr := retry.wait(linkCtx); waitErr != nil {
			if d.authStopped() {
				return d.handleAuthStop(ctx)
			}
			return waitErr
		}
	}
}

func (d *Daemon) classifyServeTerminal(ctx context.Context, err error) (bool, error) {
	if d.authStopped() {
		return true, d.handleAuthStop(ctx)
	}
	if errors.Is(err, upstream.ErrRevoked) {
		d.log.ErrorContext(ctx, "credential revoked, terminating all running processes", slog.Any("error", err))
		return true, errors.Join(upstream.ErrRevoked, d.killAll(context.WithoutCancel(ctx)))
	}
	if errors.Is(err, upstream.ErrSuperseded) {
		d.log.ErrorContext(ctx, "superseded by a newer daemon, terminating all running processes", slog.Any("error", err))
		return true, errors.Join(upstream.ErrSuperseded, d.killAll(context.WithoutCancel(ctx)))
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if upgrade := upgradeError(err); upgrade != nil {
		return true, upgrade
	}
	if errors.Is(err, upstream.ErrIncompatible) || errors.Is(err, store.ErrIdentityMismatch) || errors.Is(err, ErrLocalUpdateDrain) {
		return true, err
	}
	if d.localUpdateIdle() {
		return true, ErrLocalUpdateDrain
	}
	return false, nil
}

func (d *Daemon) watchAuthStop(ctx context.Context) (context.Context, context.CancelFunc) {
	childCtx, cancel := context.WithCancel(ctx)
	if d.cfg.AuthStopSignal != nil {
		go func() {
			select {
			case <-d.cfg.AuthStopSignal:
				cancel()
			case <-childCtx.Done():
			}
		}()
	}
	return childCtx, cancel
}

func (d *Daemon) handleAuthStop(ctx context.Context) error {
	d.log.InfoContext(ctx, "owner session ended, closing link and terminating all running processes")
	return errors.Join(upstream.ErrRevoked, d.killAll(context.WithoutCancel(ctx)))
}

func (d *Daemon) authStopped() bool {
	if d.cfg.AuthStopSignal == nil {
		return false
	}
	select {
	case <-d.cfg.AuthStopSignal:
		return true
	default:
		return false
	}
}

func (d *Daemon) localUpdateIdle() bool {
	if d.cfg.DrainSignal == nil {
		return false
	}
	select {
	case <-d.cfg.DrainSignal:
		return d.ActiveCount() == 0
	default:
		return false
	}
}

func (d *Daemon) watchLocalUpdateDrain(connCtx context.Context, disconnect context.CancelFunc) {
	select {
	case <-d.cfg.DrainSignal:
	case <-connCtx.Done():
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if d.ActiveCount() == 0 {
			disconnect()
			return
		}
		select {
		case <-connCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Daemon) killAll(ctx context.Context) error {
	var errs []error
	for _, id := range d.mgr.Live() {
		if err := d.mgr.Kill(ctx, id, true); err != nil {
			errs = append(errs, fmt.Errorf("daemon: terminate %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Daemon) handle(ctx context.Context, conn upstream.Conn, retry *backoff) error {
	var running sync.WaitGroup
	defer running.Wait()
	defer func() { _ = conn.Close() }()
	if got := conn.Identity(); got != d.identity {
		return fmt.Errorf("daemon: connected to %+v instead of %+v: %w", got, d.identity, store.ErrIdentityMismatch)
	}
	if err := d.bindStartSeq(conn.StartSeq()); err != nil {
		return err
	}
	conn.SetLiveSource(d.liveExecutionIDs)
	hello := upstream.Hello{StartSeq: d.seq(), Live: d.liveExecutionIDs()}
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
	defer d.acpMgr.CloseAll()
	return d.serveCommands(ctx, conn.Context(), conn, retry, &running)
}

func (d *Daemon) serveCommands(ctx, linkCtx context.Context, conn upstream.Conn, retry *backoff, running *sync.WaitGroup) error {
	queues := newExecutionQueues()
	connCtx, disconnect := context.WithCancel(linkCtx)
	defer disconnect()
	if d.cfg.DrainSignal != nil {
		running.Go(func() {
			d.watchLocalUpdateDrain(connCtx, disconnect)
		})
	}
	fileSlots := make(chan struct{}, 8)
	for {
		if d.localUpdateIdle() {
			return ErrLocalUpdateDrain
		}
		cmd, err := conn.Recv(connCtx)
		if err != nil {
			if stop := dispatchStop(ctx, linkCtx); stop != nil {
				return stop
			}
			if d.localUpdateIdle() {
				return ErrLocalUpdateDrain
			}
			return fmt.Errorf("daemon: receive: %w", err)
		}
		if stop := dispatchStop(ctx, connCtx); stop != nil {
			return stop
		}
		retry.reset()
		if cmd.File != nil {
			select {
			case fileSlots <- struct{}{}:
				running.Go(func() {
					defer func() { <-fileSlots }()
					d.reply(connCtx, conn, cmd)
				})
			default:
				busy := upstream.Reply{CommandID: cmd.ID, File: &filesystem.Result{}, FileError: filesystem.ErrLimit}
				if err = conn.Reply(ctx, busy); err != nil {
					return err
				}
			}
			continue
		}
		if cmd.ACP != nil {
			running.Go(func() {
				d.handleACPCommand(connCtx, conn, cmd)
			})
			continue
		}
		queues.run(cmd.ExecutionID, running, func() { d.replyQueued(ctx, connCtx, conn, cmd) })
	}
}

func (d *Daemon) handleACPCommand(ctx context.Context, conn upstream.Conn, cmd upstream.Command) {
	req := cmd.ACP
	ack := &upstream.ACPAck{BridgeID: req.BridgeID, OK: true}
	var err error
	switch req.Action {
	case upstream.ACPOpen:
		sender, _ := conn.(upstream.ACPSender)
		baseEnv := acpBaseEnv(d.cfg.WorkDir, d.cfg.ProfilePath, d.cfg.StateDir)
		err = d.acpMgr.Open(ctx, req.BridgeID, acp.OpenSpec{
			Command:        req.Command,
			Args:           req.Args,
			Dir:            req.Dir,
			Directories:    req.Directories,
			BaseEnv:        baseEnv,
			Env:            req.Env,
			ToolCredential: req.ToolCredential,
			ExecutionID:    req.ExecutionID,
			ServerURL:      d.cfg.ServerURL,
			Identity:       d.identity,
		}, acp.Observer{
			OnLine: func(bridgeID, line string) {
				if sender != nil {
					_ = sender.SendACPEvent(ctx, upstream.ACPEvent{BridgeID: bridgeID, Line: line})
				}
			},
			OnExit: func(bridgeID string, exitCode *int32, message string) {
				if sender != nil {
					_ = sender.SendACPEvent(ctx, upstream.ACPEvent{BridgeID: bridgeID, Exited: true, ExitCode: exitCode, Message: message})
				}
			},
		})
	case upstream.ACPSend:
		err = d.acpMgr.Send(req.BridgeID, req.Line)
	case upstream.ACPClose:
		err = d.acpMgr.Close(req.BridgeID)
	default:
		err = fmt.Errorf("acp: unknown action %d", req.Action)
	}
	if err != nil {
		ack.OK = false
		ack.Error = err.Error()
	}
	if replyErr := conn.Reply(ctx, upstream.Reply{CommandID: cmd.ID, ACPAck: ack}); replyErr != nil {
		d.log.WarnContext(ctx, "acp reply not sent", slog.String("command_id", cmd.ID), slog.Any("error", replyErr))
	}
}

// A queued spawn must never start on a disconnected link, and release stays
// gated on the spawning link until the process begins running.
func (d *Daemon) replyQueued(runCtx, connCtx context.Context, conn upstream.Conn, cmd upstream.Command) {
	if cmd.Kind == upstream.CommandSpawn {
		if connCtx.Err() != nil {
			return
		}
		runCtx = connCtx
	}
	d.reply(runCtx, conn, cmd)
}

func (d *Daemon) reply(ctx context.Context, conn upstream.Conn, cmd upstream.Command) {
	reply := d.execute(ctx, cmd)
	reply.CommandID = cmd.ID
	if err := conn.Reply(ctx, reply); err != nil {
		d.log.WarnContext(ctx, "reply not sent", slog.String("command_id", cmd.ID), slog.Any("error", err))
	}
}

func (d *Daemon) execute(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.File != nil {
		if d.files == nil {
			return upstream.Reply{File: &filesystem.Result{}, FileError: errors.ErrUnsupported}
		}
		result, err := d.files.Do(ctx, *cmd.File)
		return upstream.Reply{File: &result, FileError: err}
	}
	switch cmd.Kind {
	case upstream.CommandSpawn:
		return d.spawn(ctx, cmd)
	case upstream.CommandKill:
		if err := execution.ValidateID(cmd.ExecutionID); err != nil {
			return errorReply(err)
		}
		if err := d.mgr.Kill(ctx, cmd.ExecutionID, cmd.StartSeq == d.seq()); err != nil {
			return errorReply(err)
		}
		return upstream.Reply{Status: upstream.ReplyOK}
	case upstream.CommandReadOutput:
		return d.readOutput(cmd)
	case upstream.CommandWriteStdin:
		return d.writeStdin(ctx, cmd)
	default:
		return upstream.Reply{Status: upstream.ReplyError, Message: fmt.Sprintf("unknown command kind %d", cmd.Kind)}
	}
}

func (d *Daemon) start(ctx context.Context, spec proc.Spec) (execution.Process, error) {
	if d.files == nil {
		return nil, &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: os.ErrPermission}
	}
	if _, err := d.files.Base(); err != nil {
		return nil, &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: err}
	}
	return d.cfg.Start(ctx, spec)
}

func (d *Daemon) spawn(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.StartSeq != d.seq() {
		return upstream.Reply{Status: upstream.ReplyStaleBoot}
	}
	if len(cmd.Spawn.ToolCredential) != 0 && (!upstream.SupportsCLI || !upstream.ValidToolCredential(cmd.Spawn.ToolCredential)) {
		return upstream.Reply{Status: upstream.ReplyError}
	}
	env, overrides, dir, err := processEnv(cmd.Spawn, d.cfg.WorkDir, d.cfg.ProfilePath, d.cfg.StateDir)
	if err != nil && !errors.Is(err, os.ErrInvalid) {
		return errorReply(err)
	}
	res, err := d.mgr.Spawn(ctx, execution.Request{
		InvalidDirectory: err != nil,
		ExecutionID:      cmd.ExecutionID,
		StartSeq:         cmd.StartSeq,
		Script:           cmd.Spawn.Script,
		TTY:              cmd.Spawn.TTY,
		Interpreter:      cmd.Spawn.Interpreter,
		Env:              env,
		Overrides:        overrides,
		Dir:              dir,
		ToolCredential:   cmd.Spawn.ToolCredential,
		ServerURL:        d.cfg.ServerURL,
		Identity:         d.identity,
		Timeout:          cmd.Spawn.Timeout,
	})
	if err != nil {
		return errorReply(err)
	}
	switch res.Status {
	case execution.SpawnStarted:
		return upstream.Reply{Status: upstream.ReplyOK}
	case execution.SpawnStartFailed:
		return upstream.Reply{Status: upstream.ReplyStartFailed}
	case execution.SpawnFinal:
		return upstream.Reply{Status: upstream.ReplyFinal}
	default:
		return upstream.Reply{Status: upstream.ReplyError, Message: "unknown spawn outcome"}
	}
}

func (d *Daemon) writeStdin(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.StartSeq != d.seq() {
		return upstream.Reply{Status: upstream.ReplyStaleBoot}
	}
	status, err := d.mgr.Write(ctx, cmd.ExecutionID, cmd.Write.ID, cmd.Write.Data, cmd.Write.CloseStdin)
	if err != nil {
		return errorReply(err)
	}
	switch status {
	case execution.WriteApplied:
		return upstream.Reply{Status: upstream.ReplyOK}
	case execution.WriteNotApplied:
		return upstream.Reply{Status: upstream.ReplyNotApplied}
	default:
		return upstream.Reply{Status: upstream.ReplyUnknown}
	}
}

func (d *Daemon) readOutput(cmd upstream.Command) upstream.Reply {
	limit := cmd.Read.Limit
	if limit <= 0 {
		limit = defaultReadLimit
	}
	limit = min(limit, maxReadLimit)
	r, err := d.mgr.ReadOutput(cmd.ExecutionID, cmd.Read.Offset, limit)
	if errors.Is(err, execution.ErrUnknownExecution) {
		return upstream.Reply{Status: upstream.ReplyNotFound}
	}
	if err != nil {
		return errorReply(err)
	}
	return upstream.Reply{
		Status: upstream.ReplyOK,
		OutputRange: &upstream.OutputRange{
			Data:     r.Data,
			Offset:   r.Offset,
			EOF:      r.EOF,
			Segments: r.Segments,
		},
	}
}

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

func (d *Daemon) liveExecutionIDs() []string {
	pty := d.mgr.LiveConfirmed()
	acpIDs := d.acpMgr.LiveExecutionIDs()
	if len(acpIDs) == 0 {
		return pty
	}
	if len(pty) == 0 {
		return acpIDs
	}
	merged := make([]string, 0, len(pty)+len(acpIDs))
	merged = append(merged, pty...)
	merged = append(merged, acpIDs...)
	slices.Sort(merged)
	return slices.Compact(merged)
}
