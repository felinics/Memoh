package store_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// crashHelperEnv makes the test binary act as a daemon that commits records
// to the store at the given path, reports it, and then waits to be killed.
const crashHelperEnv = "MEMOHD_STORE_TEST_CRASH_PATH"

const committedLine = "committed"

var (
	crashedIdentity = proc.Identity{PID: 4242, StartTime: 1_700_000_000_123_456}
	endedEvent      = store.Event{EventID: "evt_ended", TerminalID: "trm_ended", Payload: []byte("ended")}
	canceledEvent   = store.Event{EventID: "evt_canceled", TerminalID: "trm_canceled", Payload: []byte("canceled")}
)

func TestMain(m *testing.M) {
	if path := os.Getenv(crashHelperEnv); path != "" {
		os.Exit(runCrashHelper(path))
	}
	os.Exit(m.Run())
}

// runCrashHelper commits records in several states, a tombstone, and
// pending events, prints committedLine, and blocks until it is killed.
func runCrashHelper(path string) int {
	ctx := context.Background()
	st, err := store.Open(ctx, path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open store: %v\n", err)
		return 1
	}
	steps := []func() error{
		func() error { return st.Insert(ctx, "trm_running", 3) },
		func() error { return st.SetIdentity(ctx, "trm_running", crashedIdentity) },
		func() error { return st.Insert(ctx, "trm_pending", 4) },
		func() error { return st.MarkReleased(ctx, "trm_running") },
		func() error { return st.Insert(ctx, "trm_ended", 3) },
		func() error { return st.SetIdentity(ctx, "trm_ended", crashedIdentity) },
		func() error { return st.MarkReleased(ctx, "trm_ended") },
		func() error { return st.Finish(ctx, "trm_ended", []byte("exit 0"), endedEvent) },
		func() error {
			_, err := st.AddTombstone(ctx, "trm_canceled", &canceledEvent)
			return err
		},
	}
	for _, step := range steps {
		if err := step(); err != nil {
			fmt.Fprintf(os.Stderr, "write store: %v\n", err)
			return 1
		}
	}
	if _, err := fmt.Fprintln(os.Stdout, committedLine); err != nil {
		return 1
	}
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	return 0
}

func TestCredentialWithoutDirectoryIdentityPreventsBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "memohd.db")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	original := store.CredentialFingerprint{1}
	id := upstream.Identity{InstallationID: "server", TenantID: "tenant", WorkspaceID: "wks_first"}
	if err = st.Bind(ctx, id, original); err != nil {
		t.Fatal(err)
	}
	// Simulate a partial restore that lost the directory owner but kept the credential.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(ctx, `DELETE FROM directory_identity`); err != nil {
		t.Fatal(err)
	}
	id.WorkspaceID = "wks_second"
	if err = st.Bind(ctx, id, store.CredentialFingerprint{2}); !errors.Is(err, store.ErrUnboundHistory) {
		t.Fatalf("Bind = %v, want ErrUnboundHistory", err)
	}
	if _, bound, readErr := st.Identity(ctx); readErr != nil || bound {
		t.Fatalf("expected an unbound directory, got bound=%t, error=%v", bound, readErr)
	}
	if matched, readErr := st.VerifiedCredential(ctx, original); readErr != nil || !matched {
		t.Fatalf("expected the original fingerprint, got matched=%t, error=%v", matched, readErr)
	}
}

func TestCommittedRecordsSurviveDaemonCrash(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "memohd.db")
	daemon := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // G204: re-executes this test binary as a helper daemon.
	daemon.Env = append(os.Environ(), crashHelperEnv+"="+path)
	daemon.Stderr = os.Stderr
	stdin, err := daemon.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if startErr := daemon.Start(); startErr != nil {
		t.Fatalf("start helper daemon: %v", startErr)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != committedLine {
		_ = daemon.Process.Kill()
		_ = daemon.Wait()
		t.Fatalf("helper daemon did not report committed records: line %q, err %v", line, err)
	}
	if killErr := daemon.Process.Kill(); killErr != nil {
		t.Fatalf("kill helper daemon: %v", killErr)
	}
	_ = daemon.Wait()

	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen store after crash: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	running, err := st.Get(t.Context(), "trm_running")
	if err != nil {
		t.Fatalf("Get(trm_running) after crash: %v", err)
	}
	if running.StartSeq != 3 || running.Identity == nil || *running.Identity != crashedIdentity ||
		!running.Released || running.Ended {
		t.Fatalf("trm_running after crash = %+v (identity %v), want start seq 3, identity %+v, released, not ended",
			running, running.Identity, crashedIdentity)
	}
	pending, err := st.Get(t.Context(), "trm_pending")
	if err != nil {
		t.Fatalf("Get(trm_pending) after crash: %v", err)
	}
	if pending.StartSeq != 4 || pending.Identity != nil || pending.Released {
		t.Fatalf("trm_pending after crash = %+v, want start seq 4, no identity, not released", pending)
	}
	ended, err := st.Get(t.Context(), "trm_ended")
	if err != nil {
		t.Fatalf("Get(trm_ended) after crash: %v", err)
	}
	if !ended.Ended || string(ended.Result) != "exit 0" {
		t.Fatalf("trm_ended after crash = %+v, want ended with result %q", ended, "exit 0")
	}
	tomb, err := st.HasTombstone(t.Context(), "trm_canceled")
	if err != nil || !tomb {
		t.Fatalf("HasTombstone(trm_canceled) after crash = %t, %v; want true", tomb, err)
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil {
		t.Fatalf("PendingEvents after crash: %v", err)
	}
	if !slices.EqualFunc(events, []store.Event{endedEvent, canceledEvent}, eventEqual) {
		t.Fatalf("pending events after crash = %+v, want %+v then %+v", events, endedEvent, canceledEvent)
	}
	records, err := st.List(t.Context())
	if err != nil {
		t.Fatalf("List after crash: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("List after crash returned %d records, want 3", len(records))
	}
	if _, err := st.Get(t.Context(), "trm_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get(trm_missing) error = %v, want ErrNotFound", err)
	}
}

// Each terminal gets one result and one final event: ending a terminal
// twice fails without queuing a second event, and a terminal killed twice
// keeps its first tombstone and event.
func TestEachTerminalQueuesAtMostOneFinalEvent(t *testing.T) {
	t.Parallel()

	st := openTempStore(t)
	ctx := t.Context()

	if err := st.Insert(ctx, "trm_a", 1); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	first := store.Event{EventID: "evt_1", TerminalID: "trm_a", Payload: []byte("exit")}
	if err := st.Finish(ctx, "trm_a", []byte("exit"), first); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	second := store.Event{EventID: "evt_2", TerminalID: "trm_a", Payload: []byte("kill")}
	if err := st.Finish(ctx, "trm_a", []byte("kill"), second); err == nil {
		t.Fatal("second Finish of the same terminal succeeded")
	}
	if err := st.Finish(ctx, "trm_missing", []byte("exit"), store.Event{EventID: "evt_3", TerminalID: "trm_missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Finish of a terminal without a record: error = %v, want ErrNotFound", err)
	}

	canceled := store.Event{EventID: "evt_4", TerminalID: "trm_b", Payload: []byte("canceled")}
	added, err := st.AddTombstone(ctx, "trm_b", &canceled)
	if err != nil || !added {
		t.Fatalf("first AddTombstone = %t, %v; want a new tombstone", added, err)
	}
	again := store.Event{EventID: "evt_5", TerminalID: "trm_b", Payload: []byte("canceled")}
	added, err = st.AddTombstone(ctx, "trm_b", &again)
	if err != nil || added {
		t.Fatalf("second AddTombstone = %t, %v; want the existing tombstone", added, err)
	}

	events, err := st.PendingEvents(ctx)
	if err != nil {
		t.Fatalf("PendingEvents: %v", err)
	}
	if !slices.EqualFunc(events, []store.Event{first, canceled}, eventEqual) {
		t.Fatalf("pending events = %+v, want %+v then %+v", events, first, canceled)
	}
	rec, err := st.Get(ctx, "trm_a")
	if err != nil || string(rec.Result) != "exit" {
		t.Fatalf("trm_a = %+v, %v; want the first result", rec, err)
	}

	for range 2 {
		if err = st.AcknowledgeOutput(ctx, first.EventID, time.Now()); err != nil {
			t.Fatalf("acknowledge event: %v", err)
		}
	}
	events, err = st.PendingEvents(ctx)
	if err != nil {
		t.Fatalf("PendingEvents: %v", err)
	}
	if !slices.EqualFunc(events, []store.Event{canceled}, eventEqual) {
		t.Fatalf("pending events after delete = %+v, want %+v", events, canceled)
	}
}

// The release mark is written only for a record whose process identity is
// already committed.
func TestMarkReleasedRequiresProcessIdentity(t *testing.T) {
	t.Parallel()

	st := openTempStore(t)
	ctx := t.Context()

	if err := st.Insert(ctx, "trm_a", 1); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := st.MarkReleased(ctx, "trm_a"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("MarkReleased without identity: error = %v, want ErrNotFound", err)
	}
	if err := st.SetIdentity(ctx, "trm_a", crashedIdentity); err != nil {
		t.Fatalf("SetIdentity: %v", err)
	}
	if err := st.MarkReleased(ctx, "trm_a"); err != nil {
		t.Fatalf("MarkReleased: %v", err)
	}
	rec, err := st.Get(ctx, "trm_a")
	if err != nil || !rec.Released {
		t.Fatalf("record after MarkReleased = %+v, %v; want released", rec, err)
	}
}

func openTempStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "memohd.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func eventEqual(a, b store.Event) bool {
	return a.EventID == b.EventID && a.TerminalID == b.TerminalID && string(a.Payload) == string(b.Payload)
}

func TestViewerHistoryIsPrivateToOneTerminalAndEndsWithIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	open := func() *store.ViewerHistory {
		t.Helper()
		h, err := store.OpenViewerHistory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	first, second := open(), open()
	const id = "viewer"
	detached := store.ViewerMark{Session: 2, Seq: 4, Detached: true}
	expired := store.ViewerMark{Session: 1, Seq: 3, Size: proc.Size{Rows: 24, Cols: 80}}
	if err := first.Save(ctx, id, detached); err != nil {
		t.Fatal(err)
	}
	if err := second.Save(ctx, id, expired); err != nil {
		t.Fatal(err)
	}
	if got, err := first.Lookup(ctx, id); err != nil || got != detached {
		t.Fatal("another terminal changed the detach", got, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := second.Lookup(ctx, id); err != nil || got != expired {
		t.Fatal("closing one PTY affected another", got, err)
	}
	if got, err := open().Lookup(ctx, id); err != nil || got != (store.ViewerMark{}) {
		t.Fatal("new terminal inherited a stale lease", got, err)
	}
}
