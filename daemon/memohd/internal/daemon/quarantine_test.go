//go:build linux || darwin

package daemon_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

// syncBuffer is a log destination read while the daemon writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) contains(s string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Contains(b.buf.Bytes(), []byte(s))
}

// A rejected event is not stored by the server, so the daemon must keep it:
// it stays on disk with its payload, tombstone, and output, is not sent
// again even after a restart, and is reported in every Hello.
func TestRejectedEventIsKeptButNotSentAgain(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	srv.SetTerminalFault("trm_rejected", upstreamtest.FaultReject)
	first := startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	requireStatus(t, conn.Call(t, spawnCmd("trm_rejected", firstSeq, `printf kept`), settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.Call(t, spawnCmd("trm_next", firstSeq, `exit 0`), settleTimeout), upstream.ReplyOK)
	srv.WaitEvent(t, "trm_next", settleTimeout)
	quarantined := waitQuarantined(t, first.st, 1)[0]
	if conn.Closed() {
		t.Fatal("a rejected event ended the connection")
	}

	conn.Drop()
	hello := srv.WaitConn(t, 1, settleTimeout).Hello()
	requireQuarantinedInHello(t, hello, quarantined.EventID, "trm_rejected")
	first.stop()
	srv.SetTerminalFault("trm_rejected", upstreamtest.FaultNone)
	second := startDaemon(t, srv, dir, daemonOptions{})
	conn = srv.WaitConn(t, 2, settleTimeout)
	requireQuarantinedInHello(t, conn.Hello(), quarantined.EventID, "trm_rejected")
	if proctest.Eventually(quietWindow, func() bool { return srv.PushCount(quarantined.EventID) > 1 }) {
		t.Fatal("the quarantined event was sent again")
	}

	kept := waitQuarantined(t, second.st, 1)[0]
	if !bytes.Equal(kept.Payload, quarantined.Payload) || kept.Reason != string(upstream.RejectUnavailable) {
		t.Fatalf("quarantined event after restart = %+v, want payload %q and its reason", kept, quarantined.Payload)
	}
	requireStatus(t, conn.Call(t, spawnCmd("trm_rejected", conn.StartSeq(), `exit 0`), settleTimeout), upstream.ReplyFinal)
	if out := requireRead(t, conn, "trm_rejected", upstream.ChannelStdout, 0); string(out.Data) != "kept" {
		t.Fatalf("output after the rejection = %q, want kept", out.Data)
	}
}

// Manual recovery changes only the delivery state. Restart must not launch
// the original command, even when the server loses its first acknowledgement.
func TestRequeuedResultSurvivesRestartAndLostAcknowledgement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	srv.SetTerminalFault("trm_recover", upstreamtest.FaultReject)
	first := startDaemon(t, srv, dir, daemonOptions{})
	c := srv.WaitConn(t, 0, settleTimeout)
	requireStatus(t, c.Call(t, spawnCmd("trm_recover", firstSeq, `printf saved`), settleTimeout), upstream.ReplyOK)
	held := waitQuarantined(t, first.st, 1)[0]
	srv.SetTerminalFault("trm_untouched", upstreamtest.FaultReject)
	requireStatus(t, c.Call(t, killCmd("trm_untouched"), settleTimeout), upstream.ReplyOK)
	other := waitQuarantined(t, first.st, 2)[1]
	first.stop()
	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	if err := st.Requeue(t.Context(), held.EventID, daemon.ValidateQuarantinedEvent); err != nil {
		t.Fatal(err)
	}
	closeStore(t, st)
	srv.SetTerminalFault("trm_recover", upstreamtest.FaultNone)
	srv.SetTerminalFault("trm_untouched", upstreamtest.FaultNone)
	srv.InjectPushFaults(upstreamtest.FaultDropAfterStore)
	second := startDaemon(t, srv, dir, daemonOptions{})
	for _, i := range []int{1, 2} {
		hello := srv.WaitConn(t, i, settleTimeout).Hello()
		if len(hello.Quarantined) != 1 || hello.Quarantined[0].EventID != other.EventID || srv.PushCount(other.EventID) != 1 {
			t.Fatal("requeue released another terminal's event")
		}
		pending := hello.Pending
		if len(pending) != 1 || pending[0].EventID != held.EventID || pending[0].TerminalID != held.TerminalID {
			t.Fatal("reconnected with a different event")
		}
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		events, err := second.st.PendingEvents(t.Context())
		return err == nil && len(events) == 0
	}) {
		t.Fatal("matching acknowledgement did not remove the event")
	}
	if srv.PushCount(held.EventID) != 3 || len(eventsOf(srv, held.TerminalID)) != 1 {
		t.Fatal("recovery duplicated or lost the result")
	}
	c = srv.WaitConn(t, 2, settleTimeout)
	requireStatus(t, c.Call(t, spawnCmd(held.TerminalID, c.StartSeq(), `printf repeated`), settleTimeout), upstream.ReplyFinal)
	if out := requireRead(t, c, held.TerminalID, upstream.ChannelStdout, 0); string(out.Data) != "saved" {
		t.Fatal("original output was lost or the command ran again")
	}
}

// While one event waits to be sent again, events of other terminals are
// delivered, and the event keeps its ID.
func TestDeferredEventDoesNotHoldBackOtherTerminals(t *testing.T) {
	t.Parallel()

	for name, fault := range map[string]upstreamtest.PushFault{"retry": upstreamtest.FaultRetry, "no answer": upstreamtest.FaultNoAnswer} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := upstreamtest.NewServer(firstSeq)
			srv.SetTerminalFault("trm_deferred", fault)
			d := startDaemon(t, srv, t.TempDir(), daemonOptions{answerTimeout: 50 * time.Millisecond})
			conn := srv.WaitConn(t, 0, settleTimeout)
			requireStatus(t, conn.Call(t, killCmd("trm_deferred"), settleTimeout), upstream.ReplyOK)
			pending, err := d.st.PendingEvents(t.Context())
			if err != nil || len(pending) != 1 {
				t.Fatalf("PendingEvents = (%v, %v), want the deferred event", pending, err)
			}
			id := pending[0].EventID
			if !proctest.Eventually(settleTimeout, func() bool { return srv.PushCount(id) >= 2 }) {
				t.Fatal("the deferred event was not sent again")
			}
			requireStatus(t, conn.Call(t, killCmd("trm_other"), settleTimeout), upstream.ReplyOK)
			srv.WaitEvent(t, "trm_other", settleTimeout)

			srv.SetTerminalFault("trm_deferred", upstreamtest.FaultNone)
			if ev := srv.WaitEvent(t, "trm_deferred", settleTimeout); ev.ID != id {
				t.Fatalf("event sent again as %q, want %q", ev.ID, id)
			}
			if conn.Closed() {
				t.Fatal("a deferred event ended the connection")
			}
		})
	}
}

// An event the daemon cannot read is kept and reported like a rejected one.
func TestUnreadableEventIsQuarantinedLocally(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	if err := st.Bind(t.Context(), upstreamtest.DefaultIdentity, store.CredentialFingerprint{}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	for _, ev := range []store.Event{
		{EventID: "evt_broken", TerminalID: "trm_broken", Payload: []byte("{")},
		{EventID: "evt_swapped", TerminalID: "trm_swapped", Payload: []byte(`{"id":"evt_x","terminal_id":"trm_swapped","result":{"kind":"canceled","exit_code":0}}`)},
		{EventID: "evt_missing", TerminalID: "trm_missing", Payload: []byte(`{"id":"evt_missing","terminal_id":"trm_missing","result":{"kind":"exit"}}`)},
		{EventID: "evt_overflow", TerminalID: "trm_overflow", Payload: []byte(`{"id":"evt_overflow","terminal_id":"trm_overflow","result":{"kind":"exit","exit_code":4294967296}}`)},
		{EventID: "evt_good", TerminalID: "trm_good", Payload: []byte(`{"id":"evt_good","terminal_id":"trm_good","result":{"kind":"canceled","exit_code":0}}`)},
	} {
		if _, err := st.AddTombstone(t.Context(), ev.TerminalID, &ev); err != nil {
			t.Fatalf("AddTombstone: %v", err)
		}
	}
	closeStore(t, st)

	srv := upstreamtest.NewServer(firstSeq)
	d := startDaemon(t, srv, dir, daemonOptions{})
	srv.WaitEvent(t, "trm_good", settleTimeout)
	for _, id := range []string{"evt_missing", "evt_overflow"} {
		if srv.PushCount(id) != 0 {
			t.Fatalf("sent an invalid exit code for %s", id)
		}
	}
	waitQuarantined(t, d.st, 4)
	if n := len(srv.Events()); n != 1 {
		t.Fatalf("server holds %d events, want only the readable one", n)
	}
}

// The server takes a terminal that a complete Hello leaves out for lost, so a
// shortened list must not be called complete.
func TestHelloIsCompleteOnlyIfItListsEveryEvent(t *testing.T) {
	t.Parallel()

	const limit = 10_000
	for name, tc := range map[string]struct {
		events, quarantined int
		want                bool
	}{
		"at the limits":           {events: 2 * limit, quarantined: limit, want: true},
		"too many pending events": {events: limit + 1},
		"too many quarantined":    {events: limit + 1, quarantined: limit + 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seedEvents(t, filepath.Join(dir, daemon.StateFile), tc.events, tc.quarantined)
			srv := upstreamtest.NewServer(firstSeq)
			startDaemon(t, srv, dir, daemonOptions{})
			hello := srv.WaitConn(t, 0, settleTimeout).Hello()
			if len(hello.Overflow)+len(hello.Pending)+len(hello.Quarantined) != tc.events {
				t.Fatalf("evidence missing from pages: %d + %d + %d", len(hello.Overflow), len(hello.Pending), len(hello.Quarantined))
			}
			if hello.Complete != tc.want || len(hello.Pending) > limit || len(hello.Quarantined) > limit {
				t.Fatalf("Hello lists %d pending and %d quarantined events, complete %t, want complete %t", len(hello.Pending), len(hello.Quarantined), hello.Complete, tc.want)
			}
		})
	}
}

// Rejected or deferred output stops only its own terminal's pushes.
func TestRefusedOutputDoesNotHoldBackOtherOutputOrEvents(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	srv.FailOutput("trm_rejected", &upstream.RejectedError{Reason: upstream.RejectUnavailable})
	srv.FailOutput("trm_deferred", upstream.ErrRetry)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	for _, id := range []string{"trm_rejected", "trm_deferred", "trm_plain"} {
		requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, `printf data`), settleTimeout), upstream.ReplyOK)
	}
	srv.WaitOutput(t, "trm_plain", upstream.ChannelStdout, "data", settleTimeout)
	for _, id := range []string{"trm_rejected", "trm_deferred", "trm_plain"} {
		srv.WaitEvent(t, id, settleTimeout)
	}
	srv.FailOutput("trm_deferred", nil)
	srv.WaitOutput(t, "trm_deferred", upstream.ChannelStdout, "data", settleTimeout)
	if n := srv.OutputPushCount("trm_rejected", upstream.ChannelStdout); n != 1 {
		t.Fatalf("rejected output was offered %d times, want once", n)
	}
	if out := requireRead(t, conn, "trm_rejected", upstream.ChannelStdout, 0); string(out.Data) != "data" {
		t.Fatalf("local output after the rejection = %q, want data", out.Data)
	}
}

// A state directory belongs to one installation, tenant, and Workspace. The
// daemon checks it before it touches the leftovers of the previous run.
func TestStateDirectoryOfAnotherIdentityIsRefusedBeforeRecovery(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := writePIDScript("$$", "$1") + `; exec sleep 60`
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawnCmd("trm_left", firstSeq, script, pidFile), settleTimeout), upstream.ReplyOK)
	pid := proctest.WaitForPID(t, pidFile, settleTimeout)
	first.stop()

	for name, change := range map[string]func(*upstream.Identity){
		"installation": func(id *upstream.Identity) { id.InstallationID = "other" },
		"tenant":       func(id *upstream.Identity) { id.TenantID = "other" },
		"Workspace":    func(id *upstream.Identity) { id.WorkspaceID = "wks_other" },
	} {
		identity := upstreamtest.DefaultIdentity
		change(&identity)
		srv.SetIdentity(identity)
		if err := runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, store.ErrIdentityMismatch) {
			t.Fatalf("Run with another %s = %v, want ErrIdentityMismatch", name, err)
		}
	}
	srv.RefuseDials(errors.New("server unavailable"))
	if err := runOnce(t, srv, dir, "wks_other"); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("Run configured for another Workspace = %v, want ErrIdentityMismatch without asking the server", err)
	}
	if !proctest.Running(t, pid) {
		t.Fatal("a refused daemon terminated the command of the state directory's owner")
	}
	if n := srv.ConnCount(); n != 1 {
		t.Fatalf("connections = %d, want only the first daemon's", n)
	}

	srv.RefuseDials(nil)
	srv.SetIdentity(upstreamtest.DefaultIdentity)
	startDaemon(t, srv, dir, daemonOptions{workspaceID: upstreamtest.DefaultIdentity.WorkspaceID})
	srv.WaitEvent(t, "trm_left", settleTimeout)
}

func TestStateDirectoryWithHistoryButNoIdentityIsRefused(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"record", "tombstone", "output"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			st := openStore(t, filepath.Join(dir, daemon.StateFile))
			var err error
			switch kind {
			case "record":
				err = st.Insert(t.Context(), "trm_a", 1)
			case "tombstone":
				_, err = st.AddTombstone(t.Context(), "trm_a", nil)
			case "output":
				err = os.MkdirAll(filepath.Join(dir, daemon.OutputDir, "trm_a"), 0o700)
			}
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			closeStore(t, st)
			srv := upstreamtest.NewServer(firstSeq)
			if err = runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, store.ErrUnboundHistory) {
				t.Fatalf("Run = %v, want ErrUnboundHistory", err)
			}
			if srv.ConnCount() != 0 {
				t.Fatal("the daemon connected")
			}
		})
	}
}

// The server behind the address can change while the daemon runs. The daemon
// stops without sending that server anything about its terminals.
func TestDaemonStopsWhenTheServerIsReplaced(t *testing.T) {
	t.Parallel()

	other := upstreamtest.DefaultIdentity
	other.InstallationID = "other"
	for want, change := range map[error]func(*upstreamtest.Server){
		store.ErrIdentityMismatch: func(srv *upstreamtest.Server) { srv.SetIdentity(other) },
		upstream.ErrIncompatible:  func(srv *upstreamtest.Server) { srv.RefuseDials(upstream.ErrIncompatible) },
	} {
		srv := upstreamtest.NewServer(firstSeq)
		var hellos atomic.Int32
		srv.OnHello(func(upstream.Hello) { hellos.Add(1) })
		done := make(chan error, 1)
		dir := t.TempDir()
		go func() { done <- runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID) }()
		conn := srv.WaitConn(t, 0, settleTimeout)
		change(srv)
		conn.Drop()
		if err := <-done; !errors.Is(err, want) {
			t.Fatalf("Run = %v, want %v", err, want)
		}
		if n := hellos.Load(); n != 1 {
			t.Fatalf("Hellos = %d, want only the first server's", n)
		}
	}
}

// A revoked daemon that starts again must still end what its previous run
// left behind.
func TestRevokedCredentialAtStartStillTerminatesLeftovers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := writePIDScript("$$", "$1") + `; exec sleep 60`
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawnCmd("trm_left", firstSeq, script, pidFile), settleTimeout), upstream.ReplyOK)
	pid := proctest.WaitForPID(t, pidFile, settleTimeout)
	first.stop()
	srv.RefuseDials(upstream.ErrRevoked)
	if err := runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, upstream.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
	if proctest.Running(t, pid) {
		t.Fatal("the leftover command survived the revocation")
	}
}

func TestRevocationWithoutAVerifiedCredentialLeavesHistoryAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, daemon.StateFile)
	st := openStore(t, path)
	if err := st.Bind(t.Context(), upstreamtest.DefaultIdentity, store.CredentialFingerprint{}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := st.Insert(t.Context(), "trm_pending", firstSeq); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	closeStore(t, st)

	srv := upstreamtest.NewServer(firstSeq)
	srv.RefuseDials(upstream.ErrRevoked)
	if err := runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, upstream.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
	st = openStore(t, path)
	defer closeStore(t, st)
	if _, err := st.Get(t.Context(), "trm_pending"); err != nil {
		t.Fatalf("recovery removed a previous run's record: %v", err)
	}
}

func TestCredentialErrorsAtStartStopTheDaemon(t *testing.T) {
	t.Parallel()
	for _, want := range []error{upstream.ErrUnauthorized, upstream.ErrIncompatible} {
		srv := upstreamtest.NewServer(firstSeq)
		srv.RefuseDials(want)
		if err := runOnce(t, srv, t.TempDir(), upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, want) {
			t.Fatalf("Run = %v, want %v", err, want)
		}
	}
}

func TestQuarantineIsLoggedAsAnError(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	srv.SetTerminalFault("trm_logged", upstreamtest.FaultReject)
	logs := &syncBuffer{}
	st := openStore(t, filepath.Join(t.TempDir(), daemon.StateFile))
	d := daemon.New(daemon.Config{
		Store: st, Dialer: srv, OutputDir: t.TempDir(), WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID, RedialDelay: 10 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	srv.WaitConn(t, 0, settleTimeout).Send(killCmd("trm_logged"))
	if !proctest.Eventually(settleTimeout, func() bool { return logs.contains("trm_logged") && logs.contains("terminal_unavailable") }) {
		t.Error("the quarantined event was not logged as an error")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("daemon Run: %v", err)
	}
	closeStore(t, st)
}

// runOnce runs a daemon that is expected to stop by itself.
func runOnce(t *testing.T, srv *upstreamtest.Server, dir, workspaceID string) error {
	t.Helper()
	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	defer closeStore(t, st)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	return daemon.New(daemon.Config{
		Store: st, Dialer: srv, OutputDir: filepath.Join(dir, daemon.OutputDir), WorkspaceID: workspaceID, RedialDelay: 10 * time.Millisecond,
		CredentialFingerprint: store.CredentialFingerprint{1},
	}).Run(ctx)
}

func waitQuarantined(t *testing.T, st *store.Store, n int) []store.QuarantinedEvent {
	t.Helper()
	var events []store.QuarantinedEvent
	if !proctest.Eventually(settleTimeout, func() bool {
		var err error
		events, err = st.QuarantinedEvents(t.Context())
		return err == nil && len(events) == n
	}) {
		t.Fatalf("quarantined events = %+v, want %d", events, n)
	}
	return events
}

func requireQuarantinedInHello(t *testing.T, hello upstream.Hello, eventID, terminalID string) {
	t.Helper()
	if len(hello.Pending) != 0 || len(hello.Quarantined) != 1 || hello.Quarantined[0] != (upstream.PendingEvent{EventID: eventID, TerminalID: terminalID}) {
		t.Fatalf("Hello lists pending %v and quarantined %v, want only quarantined %s of %s", hello.Pending, hello.Quarantined, eventID, terminalID)
	}
}

// seedEvents stores events as an earlier run would, the first ones
// quarantined.
func seedEvents(t *testing.T, path string, events, quarantined int) {
	t.Helper()
	st := openStore(t, path)
	if err := st.Bind(t.Context(), upstreamtest.DefaultIdentity, store.CredentialFingerprint{}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	closeStore(t, st)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	defer func() { _ = db.Close() }()
	const numbers = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) `
	if _, err := db.ExecContext(t.Context(), numbers+`INSERT INTO events (event_id, terminal_id, payload)
		SELECT 'evt_' || i, 'trm_' || i, CAST('{"id":"evt_' || i || '","terminal_id":"trm_' || i || '","result":{"kind":"canceled","exit_code":0}}' AS BLOB) FROM n`, events); err != nil {
		t.Fatalf("seed events: %v", err)
	}
	if quarantined == 0 {
		return
	}
	if _, err := db.ExecContext(t.Context(), numbers+`INSERT INTO quarantined_events (event_id, reason) SELECT 'evt_' || i, 'invalid' FROM n`, quarantined); err != nil {
		t.Fatalf("seed quarantined events: %v", err)
	}
}

func TestDeliveryPagesPreserveOrderAndReleaseTheStoreBeforeACK(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), daemon.StateFile)
	seedEvents(t, path, 310, 2)
	st := openStore(t, path)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	n := 2
	err := st.VisitPending(ctx, func(ev store.Event) error {
		n++
		if want := "evt_" + strconv.Itoa(n); ev.EventID != want {
			t.Fatalf("got %q, want %q", ev.EventID, want)
		}
		return st.AcknowledgeOutput(ctx, ev.EventID, time.Now())
	})
	if err != nil || n != 310 {
		t.Fatalf("last delivered event %d, error %v", n, err)
	}
	if err = st.AcknowledgeOutput(ctx, "evt_1", time.Now()); err != nil {
		t.Fatalf("late acknowledgement for a quarantined event: %v", err)
	}
	pending, held, err := st.EventHeaders(ctx)
	if err != nil || len(pending) != 0 || len(held) != 2 || held[0].EventID != "evt_1" || held[1].EventID != "evt_2" || len(held[0].Payload) != 0 {
		t.Fatalf("reconnect snapshot: %v %v %v", pending, held, err)
	}
}

func TestRetentionDoesNotTouchUnconfirmedOrReplacedOutput(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	srv.SetTerminalFault("trm_pending", upstreamtest.FaultRetry)
	srv.SetTerminalFault("trm_held", upstreamtest.FaultReject)
	opts := daemonOptions{retention: 300 * time.Millisecond}
	first := startDaemon(t, srv, dir, opts)
	conn := srv.WaitConn(t, 0, settleTimeout)
	for _, id := range []string{"trm_pending", "trm_held", "trm_replaced", "trm_gc"} {
		requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, `printf data`), settleTimeout), upstream.ReplyOK)
	}
	srv.WaitEvent(t, "trm_gc", settleTimeout)
	srv.WaitEvent(t, "trm_replaced", settleTimeout)
	waitQuarantined(t, first.st, 1)
	if !proctest.Eventually(settleTimeout, func() bool {
		p, _, err := first.st.EventHeaders(t.Context())
		return err == nil && len(p) == 1 && p[0].TerminalID == "trm_pending"
	}) {
		t.Fatal("events were not settled independently")
	}
	first.stop()
	path := func(id string) string { return filepath.Join(dir, daemon.OutputDir, id, "stdout") }
	if err := os.Rename(path("trm_replaced"), path("trm_replaced")+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path("trm_replaced"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A whole page with invalid ownership must not starve a later valid receipt.
	db, err := sql.Open("sqlite", filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<128)
 INSERT INTO output_receipts(terminal_id,stdout_key,stderr_key,acked_at) SELECT 'bad.'||i,'x','y',1 FROM n;
 INSERT INTO tombstones(terminal_id) SELECT terminal_id FROM output_receipts WHERE acked_at=1`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(opts.retention)
	next := startDaemon(t, srv, dir, opts)
	srv.WaitConn(t, 1, settleTimeout)
	if _, err = os.Stat(path("trm_gc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("valid receipt not processed: %v", err)
	}
	for id, want := range map[string]string{"trm_pending": "data", "trm_held": "data", "trm_replaced": "mine"} {
		data, readErr := os.ReadFile(path(id))
		if readErr != nil || string(data) != want {
			t.Fatalf("unexpected cleanup of %s: %q, %v", id, data, readErr)
		}
	}
	pending, held, err := next.st.EventHeaders(t.Context())
	if err != nil || len(pending) != 1 || len(held) != 1 {
		t.Fatalf("lost event evidence: %v %v %v", pending, held, err)
	}
}

func TestOutputAckWhileCleanupDisabledSurvivesAnInterruptedCleanup(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	const id = "trm_later"
	srv.SetTerminalFault(id, upstreamtest.FaultRetry)
	opts := daemonOptions{retention: 100 * time.Millisecond, maxStored: 4}
	first := startDaemon(t, srv, dir, opts)
	conn := srv.WaitConn(t, 0, settleTimeout)
	requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, "printf data"), settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool { p, err := first.st.PendingEvents(t.Context()); return err == nil && len(p) == 1 }) {
		t.Fatal("no pending output event")
	}
	first.stop()
	srv.SetTerminalFault(id, upstreamtest.FaultNone)
	second := startDaemon(t, srv, dir, daemonOptions{})
	srv.WaitEvent(t, id, settleTimeout)
	var files []store.OutputFiles
	if !proctest.Eventually(settleTimeout, func() bool {
		var err error
		files, err = second.st.ExpiredOutput(t.Context(), time.Now(), store.OutputFiles{})
		return err == nil && len(files) == 1
	}) {
		t.Fatal("lost the acknowledgement while cleanup disabled")
	}
	second.stop()
	output := filepath.Join(dir, daemon.OutputDir, id)
	stage := filepath.Join(output, ".expire-"+files[0].Stage)
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(output, "stdout"), filepath.Join(stage, "stdout")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(opts.retention)
	startDaemon(t, srv, dir, opts)
	srv.WaitConn(t, 2, settleTimeout)
	if _, err := os.Stat(filepath.Join(stage, "stdout")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted cleanup left output: %v", err)
	}
}

func TestMissingWorkDirStillRecoversVerifiedState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := writePIDScript("$$", "$1") + `; exec sleep 60`
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawnCmd("trm_old", firstSeq, script, pidFile), settleTimeout), upstream.ReplyOK)
	pid := proctest.WaitForPID(t, pidFile, settleTimeout)
	first.stop()
	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	defer closeStore(t, st)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	err := daemon.New(daemon.Config{Store: st, Dialer: srv, WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID, CredentialFingerprint: store.CredentialFingerprint{1}, OutputDir: filepath.Join(dir, daemon.OutputDir), WorkDir: filepath.Join(dir, "missing")}).Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "open working directory") || srv.ConnCount() != 1 {
		t.Fatalf("invalid project admitted a new run: %v", err)
	}
	events, err := st.PendingEvents(ctx)
	if err != nil || len(events) != 1 || events[0].TerminalID != "trm_old" || proctest.Running(t, pid) {
		t.Fatalf("old run not recovered: events=%d, err=%v", len(events), err)
	}
}
