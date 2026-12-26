package quarantine

import (
	"bytes"
	"crypto/rand"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

const (
	privateDetail = "mc_wk_private_detail"
	testTokenEnv  = "MEMOHD_TOKEN"
	testServerEnv = "MEMOHD_SERVER"
	testStateEnv  = "MEMOHD_STATE_DIR"
)

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, os.ErrClosed }

func quarantineCommand(t *testing.T, want int, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	if strings.Contains(stdout.String()+stderr.String(), privateDetail) {
		t.Fatal("the command disclosed private details")
	}
	if code != want || (code != 0 && (stderr.Len() == 0 || stdout.Len() > 0)) {
		t.Fatalf("exit %d, stdout %q, stderr %q, want %d", code, stdout.String(), stderr.String(), want)
	}
	return stdout.String() + stderr.String()
}

func privateStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openEventStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOfflineRequeueChangesOnlyOneQuarantineMarker(t *testing.T) {
	t.Setenv(testTokenEnv, privateDetail)
	t.Setenv(testServerEnv, "https://invalid.invalid")
	dir := privateStateDir(t)
	ctx := t.Context()
	st := openEventStore(t, dir)
	fp := store.CredentialFingerprint{42}
	if err := st.Bind(ctx, upstreamtest.DefaultIdentity, fp); err != nil {
		t.Fatal(err)
	}
	ev := upstream.Event{ID: "evt_" + rand.Text(), TerminalID: "trm_selected", Result: upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: &upstream.StartFailure{Reason: upstream.FailureOther, Message: privateDetail}}}
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	selected := store.Event{EventID: ev.ID, TerminalID: ev.TerminalID, Payload: data}
	if _, err = st.AddTombstone(ctx, ev.TerminalID, &selected); err != nil {
		t.Fatal(err)
	}
	if err = st.Quarantine(ctx, ev.ID, string(upstream.RejectUnavailable)); err != nil {
		t.Fatal(err)
	}
	broken := make([]store.Event, 0, 5)
	for i, payload := range []string{
		`{"id":"` + privateDetail, string(data), `{"id":"ID","terminal_id":"trm_x","result":{"kind":"unknown","exit_code":0}}`,
		`{"id":"ID","terminal_id":"trm_x","result":{"kind":"exit"}}`,
		`{"id":"ID","terminal_id":"trm_x","result":{"kind":"kill","exit_code":0,"output":{"stdout":-1,"stderr":0,"incomplete":false}}}`,
	} {
		id := "evt_" + rand.Text()
		terminalID := "trm_" + string(rune('a'+i))
		event := store.Event{EventID: id, TerminalID: terminalID, Payload: []byte(strings.NewReplacer("ID", id, "trm_x", terminalID).Replace(payload))}
		if _, err = st.AddTombstone(ctx, terminalID, &event); err != nil {
			t.Fatal(err)
		}
		if err = st.Quarantine(ctx, id, privateDetail); err != nil {
			t.Fatal(err)
		}
		broken = append(broken, event)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	out := quarantineCommand(t, 0, "list", "--state-dir", dir)
	if !strings.Contains(out, ev.ID) || !strings.Contains(out, "terminal_unavailable") || !strings.Contains(out, "invalid") {
		t.Fatalf("missing diagnostics: %q", out)
	}
	for _, bad := range broken {
		out = quarantineCommand(t, clikit.ExitDataErr, "requeue", "--state-dir", dir, bad.EventID)
		if !strings.Contains(out, "invalid") {
			t.Fatalf("expected invalid payload error: %q", out)
		}
	}
	quarantineCommand(t, clikit.ExitUsage, "requeue", "--state-dir", dir)
	quarantineCommand(t, clikit.ExitUsage, "requeue", "--state-dir", dir, ev.ID, broken[0].EventID)
	quarantineCommand(t, clikit.ExitUsage, "requeue", "--state-dir", dir, "--all")
	quarantineCommand(t, clikit.ExitUsage, "requeue", "--state-dir", dir, "--state-dir", dir, ev.ID)
	quarantineCommand(t, clikit.ExitUsage, "list", "--token="+privateDetail)
	quarantineCommand(t, clikit.ExitDataErr, "requeue", "--state-dir", dir, "evt_"+rand.Text())
	quarantineCommand(t, 0, "requeue", "--state-dir", dir, ev.ID)
	quarantineCommand(t, clikit.ExitDataErr, "requeue", "--state-dir", dir, ev.ID)
	st = openEventStore(t, dir)
	if owner, bound, readErr := st.Identity(ctx); readErr != nil || !bound || owner != upstreamtest.DefaultIdentity {
		t.Fatal("directory binding changed")
	}
	if ok, readErr := st.VerifiedCredential(ctx, fp); readErr != nil || !ok {
		t.Fatal("credential verification changed")
	}
	if ok, readErr := st.HasTombstone(ctx, ev.TerminalID); readErr != nil || !ok {
		t.Fatal("tombstone missing")
	}
	if got, readErr := st.PendingEvents(ctx); readErr != nil || len(got) != 1 || got[0].EventID != ev.ID || !bytes.Equal(got[0].Payload, data) {
		t.Fatal("pending event changed")
	}
	held, err := st.QuarantinedEvents(ctx)
	if err != nil || len(held) != len(broken) {
		t.Fatal("other quarantined events changed")
	}
	for i, got := range held {
		if got.EventID != broken[i].EventID || got.Reason != privateDetail || !bytes.Equal(got.Payload, broken[i].Payload) {
			t.Fatal("corrupt evidence changed")
		}
	}
}

func TestOfflineCommandsRequireExclusiveExistingState(t *testing.T) {
	dir := privateStateDir(t)
	missing := filepath.Join(dir, "missing")
	t.Setenv(testStateEnv, dir)
	quarantineCommand(t, clikit.ExitUsage, "list")
	quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", missing)
	quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", dir)
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("inspection created state")
	}
	st := openEventStore(t, dir)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", dir)
	lock, err := statelock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	for _, args := range [][]string{{"list", "--state-dir", dir}, {"requeue", "--state-dir", dir, "evt_" + rand.Text()}} {
		if out := quarantineCommand(t, clikit.ExitConfig, args...); !strings.Contains(out, "in use") {
			t.Fatal(out)
		}
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(privateStateDir(t), daemon.StateFile)
		if err := os.Symlink(filepath.Join(dir, daemon.StateFile), alias); err != nil {
			t.Fatal(err)
		}
		quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", filepath.Dir(alias))
	}
}

func seedQuarantinedEvent(t *testing.T, dir, id string) {
	t.Helper()
	ctx := t.Context()
	st := openEventStore(t, dir)
	if err := st.Bind(ctx, upstreamtest.DefaultIdentity, store.CredentialFingerprint{}); err != nil {
		t.Fatal(err)
	}
	ev := upstream.Event{ID: id, TerminalID: "trm_example", Result: upstream.Result{Kind: upstream.ResultCanceled}}
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.AddTombstone(ctx, ev.TerminalID, &store.Event{EventID: id, TerminalID: ev.TerminalID, Payload: data}); err != nil {
		t.Fatal(err)
	}
	if err = st.Quarantine(ctx, id, string(upstream.RejectUnavailable)); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineRequeueReportsCommitEvenWhenOutputFails(t *testing.T) {
	dir, id := privateStateDir(t), "evt_"+rand.Text()
	seedQuarantinedEvent(t, dir, id)
	var stderr bytes.Buffer
	code := Run([]string{"requeue", "--state-dir", dir, id}, brokenOutput{}, &stderr)
	pending, err := openEventStore(t, dir).PendingEvents(t.Context())
	if err != nil || len(pending) != 1 || pending[0].EventID != id {
		t.Fatalf("not pending: %v %v", pending, err)
	}
	if code != clikit.ExitOK || !strings.Contains(stderr.String(), "queued") || !strings.Contains(stderr.String(), "stdout") {
		t.Fatalf("committed but exit=%d stderr=%q", code, stderr.String())
	}
}
