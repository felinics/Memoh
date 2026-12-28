package terminals

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestUnconfiguredAndClosedStoreFailClosed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant, ws, id := uuid.NewV7(), public.NewWorkspaceID(), domain.NewExecutionID()
	cred := domain.NewCredentialID()
	for name, s := range map[string]*Store{"nil store": nil, "nil client": New(nil)} {
		if _, err := s.Register(ctx, sampleRegister(tenant, ws, id, cred)); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Register: %v", name, err)
		}
		if _, err := s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: 1, ConnectionEpoch: 1}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Claim: %v", name, err)
		}
		if _, _, err := s.Get(ctx, tenant, ws, id); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Get: %v", name, err)
		}
		if _, err := s.List(ctx, ListQuery{TenantID: tenant, WorkspaceID: ws}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s List: %v", name, err)
		}
		if _, err := s.Renew(ctx, RenewRequest{TenantID: tenant, WorkspaceID: ws, CredentialID: cred, BootSequence: 1, ConnectionEpoch: 1, LiveIDs: []domain.ExecutionID{id}}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Renew: %v", name, err)
		}
		if _, err := s.Finish(ctx, FinishRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: 1, EventID: "evt", Result: domain.ExecutionResult{Result: domain.ResultExit}}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Finish: %v", name, err)
		}
		if _, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, StopID: "stop-1"}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Stop: %v", name, err)
		}
		if _, err := s.Due(ctx, 0, 10); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Due: %v", name, err)
		}
		if _, err := s.Sweep(ctx, 0, 10); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Sweep: %v", name, err)
		}
		if _, err := s.Ack(ctx, tenant, ws, id, uuid.NewV7()); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s Ack: %v", name, err)
		}
	}

	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(ctx, tenant, ws, id); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("closed client Get: %v", err)
	}
}

func TestRegisterValidationPrecisionAndNoSecrets(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, id, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewExecutionID(), domain.NewCredentialID()
	proof := sha256.Sum256([]byte("secret-tool-token"))
	req := sampleRegister(tenant, ws, id, cred)
	req.Execution.BootSequence = uint64(1)<<62 + 7
	req.ConnectionEpoch = uint64(1)<<62 + 9
	req.AccessRevision = int64(1)<<62 + 11
	req.Execution.DisplayName = "Build job"
	req.Execution.ToolOrigin = domain.ToolOrigin{
		ProofHash:      sha256.Sum256(proof[:]),
		MemberID:       uuid.NewV7(),
		Revision:       req.AccessRevision,
		Kind:           "session",
		CredentialID:   "wcr_public",
		AgentSessionID: "sess_1",
	}

	// Reject invalid inputs before writing anything.
	bad := []func(*RegisterRequest){
		func(r *RegisterRequest) { r.Execution.ID = domain.ExecutionID{} },
		func(r *RegisterRequest) { r.Execution.TenantID = uuid.Nil() },
		func(r *RegisterRequest) { r.Execution.WorkspaceID = public.WorkspaceID{} },
		func(r *RegisterRequest) { r.Execution.CredentialID = domain.CredentialID{} },
		func(r *RegisterRequest) { r.Execution.Initiator = uuid.Nil() },
		func(r *RegisterRequest) { r.Execution.InitiatorType = "" },
		func(r *RegisterRequest) { r.Execution.BootSequence = 0 },
		func(r *RegisterRequest) { r.ConnectionEpoch = 0 },
		func(r *RegisterRequest) { r.AccessRevision = -1 },
		func(r *RegisterRequest) { r.ExpiresAt = time.Time{} },
		func(r *RegisterRequest) { r.Execution.SpawnMayHaveBeenSent = true },
		func(r *RegisterRequest) { r.Execution.Result = &domain.ExecutionResult{Result: domain.ResultExit} },
		func(r *RegisterRequest) { r.Execution.AccessRevokedAt = new(time.Now().UTC()) },
		func(r *RegisterRequest) { r.Execution.DisplayName = "bad\nname" },
	}
	for i, mutate := range bad {
		invalid := req
		mutate(&invalid)
		if _, err := s.Register(ctx, invalid); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("case %d: got %v, want ErrInvalidInput", i, err)
		}
	}

	// Expired claim window fails without leaving keys.
	expired := req
	expired.ExpiresAt = time.Now().UTC().Add(-time.Second)
	if _, err := s.Register(ctx, expired); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired register: %v", err)
	}

	rec, err := s.Register(ctx, req)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if !req.Execution.SameAttempt(rec.Execution) && rec.CreatedAt.IsZero() {
		t.Fatalf("missing CreatedAt: %+v", rec)
	}
	if rec.ConnectionEpoch != req.ConnectionEpoch || rec.LastEpoch != req.ConnectionEpoch ||
		rec.AccessRevision != req.AccessRevision || rec.BootSequence != req.Execution.BootSequence ||
		!rec.ToolOrigin.Matches(proof[:]) || rec.State != StateRegistered {
		t.Fatalf("unexpected registered record: %+v", rec)
	}

	// Duplicate ID collides.
	if _, err = s.Register(ctx, req); !errors.Is(err, ErrCollision) {
		t.Fatalf("collision register: %v", err)
	}

	// Audit raw Redis hash: contains no plaintext token or forbidden fields.
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	k := s.keysForScope(tenant, ws)
	fields, err := raw.Do(ctx, raw.B().Hgetall().Key(k.recKey(id)).Build()).AsStrMap()
	if err != nil {
		t.Fatal(err)
	}
	for field, val := range fields {
		if strings.Contains(val, "secret-tool-token") {
			t.Fatalf("secret leaked in field %s", field)
		}
		switch field {
		case "script", "env", "dir", "stdin", "stdout", "stderr", "pty", "kill_requested", "unresolved_reported", "stderr_offset":
			t.Fatalf("forbidden field stored: %s", field)
		}
	}

	// Deleting only rec while dedup key lives still blocks re-registration.
	if err = raw.Do(ctx, raw.B().Del().Key(k.recKey(id)).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Register(ctx, req); !errors.Is(err, ErrCollision) {
		t.Fatalf("dedup collision after rec removal: %v", err)
	}
}

func TestClaimSingleConsumptionAndIsolation(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, id, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewExecutionID(), domain.NewCredentialID()
	req := sampleRegister(tenant, ws, id, cred)
	req.Execution.BootSequence = uint64(1)<<62 + 1
	req.ConnectionEpoch = uint64(1)<<62 + 2
	req.AccessRevision = int64(1)<<62 + 3
	if _, err := s.Register(ctx, req); err != nil {
		t.Fatal(err)
	}

	baseClaim := ClaimRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id,
		CredentialID: cred, BootSequence: req.Execution.BootSequence,
		ConnectionEpoch: req.ConnectionEpoch, AccessRevision: req.AccessRevision,
	}
	// Missing key never creates a record.
	missing := baseClaim
	missing.ExecutionID = domain.NewExecutionID()
	if _, err := s.Claim(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing claim: %v", err)
	}
	if _, found, err := s.Get(ctx, tenant, ws, missing.ExecutionID); err != nil || found {
		t.Fatalf("claim created record: found=%v err=%v", found, err)
	}
	// Cross-tenant and binding mismatches fail closed.
	for name, mutate := range map[string]func(*ClaimRequest){
		"tenant":   func(c *ClaimRequest) { c.TenantID = uuid.NewV7() },
		"ws":       func(c *ClaimRequest) { c.WorkspaceID = public.NewWorkspaceID() },
		"cred":     func(c *ClaimRequest) { c.CredentialID = domain.NewCredentialID() },
		"boot":     func(c *ClaimRequest) { c.BootSequence-- },
		"epoch":    func(c *ClaimRequest) { c.ConnectionEpoch-- },
		"revision": func(c *ClaimRequest) { c.AccessRevision-- },
	} {
		other := baseClaim
		mutate(&other)
		_, err := s.Claim(ctx, other)
		if name == "tenant" || name == "ws" {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s mismatch: got %v, want ErrNotFound", name, err)
			}
		} else if !errors.Is(err, ErrBindingMismatch) {
			t.Errorf("%s mismatch: got %v, want ErrBindingMismatch", name, err)
		}
	}

	// Concurrent race: exactly one caller wins.
	var wins, dupes atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, err := s.Claim(ctx, baseClaim)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrAlreadyClaimed):
				dupes.Add(1)
			default:
				t.Errorf("unexpected claim err: %v", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 || dupes.Load() != 15 {
		t.Fatalf("claim race: wins=%d dupes=%d", wins.Load(), dupes.Load())
	}

	// Expired claim rejects without dispatching.
	expID := domain.NewExecutionID()
	expReq := sampleRegister(tenant, ws, expID, cred)
	expReq.ExpiresAt = time.Now().UTC().Add(150 * time.Millisecond)
	if _, err := s.Register(ctx, expReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(220 * time.Millisecond)
	if _, err := s.Claim(ctx, ClaimRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: expID,
		CredentialID: cred, BootSequence: expReq.Execution.BootSequence,
		ConnectionEpoch: expReq.ConnectionEpoch, AccessRevision: expReq.AccessRevision,
	}); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired claim: %v", err)
	}
}

func TestListOrderingCursorAndBatchRenew(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	otherTenant := uuid.NewV7()
	sameTime := time.UnixMicro(1_798_453_861_000_000).UTC()
	ids := make([]domain.ExecutionID, 0, 5)
	for i := range 5 {
		id := domain.NewExecutionID()
		req := sampleRegister(tenant, ws, id, cred)
		req.Execution.CreatedAt = sameTime.Add(time.Duration(i/2) * time.Second)
		if _, err := s.Register(ctx, req); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// Another tenant's execution must never appear.
	otherID := domain.NewExecutionID()
	if _, err := s.Register(ctx, sampleRegister(otherTenant, ws, otherID, cred)); err != nil {
		t.Fatal(err)
	}

	var got []domain.ExecutionID
	var cursor string
	for {
		page, err := s.List(ctx, ListQuery{TenantID: tenant, WorkspaceID: ws, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			got = append(got, item.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(got) != len(ids) {
		t.Fatalf("listed %d items, want %d", len(got), len(ids))
	}
	// Verify strict (CreatedAt DESC, ID DESC) ordering.
	expected := slices.Clone(ids)
	slices.SortFunc(expected, func(a, b domain.ExecutionID) int {
		ra, _, _ := s.Get(ctx, tenant, ws, a)
		rb, _, _ := s.Get(ctx, tenant, ws, b)
		if cmp := rb.CreatedAt.Compare(ra.CreatedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.String(), a.String())
	})
	if !slices.Equal(got, expected) {
		t.Fatalf("list order mismatch: got=%v want=%v", got, expected)
	}
	// Invalid cursor fails closed.
	if _, err := s.List(ctx, ListQuery{TenantID: tenant, WorkspaceID: ws, Cursor: "bad"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad cursor: %v", err)
	}

	// Claim and renew a 70-item batch (spans two 64-item Lua chunks), including an unclaimed ID and missing ID.
	live := make([]domain.ExecutionID, 0, 72)
	const boot = uint64(1)<<62 + 5
	const epoch = uint64(1)<<62 + 10
	for range 70 {
		id := domain.NewExecutionID()
		r := sampleRegister(tenant, ws, id, cred)
		r.Execution.BootSequence = boot
		r.ConnectionEpoch = epoch
		if _, err := s.Register(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: boot, ConnectionEpoch: epoch, AccessRevision: r.AccessRevision}); err != nil {
			t.Fatal(err)
		}
		live = append(live, id)
	}
	unclaimed := domain.NewExecutionID()
	ur := sampleRegister(tenant, ws, unclaimed, cred)
	ur.Execution.BootSequence = boot
	ur.ConnectionEpoch = epoch
	if _, err := s.Register(ctx, ur); err != nil {
		t.Fatal(err)
	}
	missing := domain.NewExecutionID()
	res, err := s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: boot, ConnectionEpoch: epoch + 1,
		LiveIDs: append(slices.Clone(live), unclaimed, missing),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Renewed) != 70 || len(res.Missed) != 2 {
		t.Fatalf("renew counts: renewed=%d missed=%d", len(res.Renewed), len(res.Missed))
	}
	firstRec, found, err := s.Get(ctx, tenant, ws, live[0])
	if err != nil || !found || firstRec.State != StateRunning || !firstRec.StartConfirmed || firstRec.LastEpoch != epoch+1 {
		t.Fatalf("renewed record: found=%v err=%v rec=%+v", found, err, firstRec)
	}
	firstStarted := firstRec.StartedAt
	// Stale epoch is rejected without changing StartedAt or LastEpoch.
	staleRes, err := s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: boot, ConnectionEpoch: epoch, LiveIDs: []domain.ExecutionID{live[0]},
	})
	if err != nil || len(staleRes.Renewed) != 0 || len(staleRes.Missed) != 1 {
		t.Fatalf("stale epoch renew: %+v %v", staleRes, err)
	}
	// Newer epoch preserves initial StartedAt.
	if _, err = s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: boot, ConnectionEpoch: epoch + 2, LiveIDs: []domain.ExecutionID{live[0]},
	}); err != nil {
		t.Fatal(err)
	}
	after, _, err := s.Get(ctx, tenant, ws, live[0])
	if err != nil || !after.StartedAt.Equal(firstStarted) || after.LastEpoch != epoch+2 {
		t.Fatalf("startedAt or epoch drifted: before=%v after=%+v", firstStarted, after)
	}
}

func TestFinishOutOfOrderDuplicateAndStopSemantics(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	proof := sha256.Sum256([]byte("tool-secret"))

	// 1. Out-of-order exit arriving while state is dispatched (before Renew).
	id := domain.NewExecutionID()
	req := sampleRegister(tenant, ws, id, cred)
	req.Execution.ToolOrigin.ProofHash = sha256.Sum256(proof[:])
	if _, err := s.Register(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence, ConnectionEpoch: req.ConnectionEpoch, AccessRevision: req.AccessRevision}); err != nil {
		t.Fatal(err)
	}
	exitCode := int32(0)
	stdoutOff := int64(42)
	fin, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence,
		EventID: "ev-1", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode, StdoutOffset: &stdoutOff},
	})
	if err != nil || fin.Outcome != FinishRecorded || fin.Notification == nil || fin.Notification.EventID == uuid.Nil() {
		t.Fatalf("first finish: %+v %v", fin, err)
	}
	if fin.Record.Result == nil || fin.Record.Result.FinishedAt.IsZero() || fin.Record.ToolOrigin.Matches(proof[:]) {
		t.Fatalf("missing Redis TIME finish timestamp or retained tool proof: %+v", fin.Record)
	}
	// Exact duplicate returns FinishDuplicate without a new notification.
	dup, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence,
		EventID: "ev-1", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode, StdoutOffset: &stdoutOff},
	})
	if err != nil || dup.Outcome != FinishDuplicate || dup.Notification != nil {
		t.Fatalf("duplicate finish: %+v %v", dup, err)
	}
	// Conflicting second finish leaves the first outcome intact.
	otherCode := int32(9)
	second, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence,
		EventID: "ev-2", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &otherCode},
	})
	if err != nil || second.Outcome != FinishAlreadyFinished || second.Notification != nil || *second.Record.Result.ExitCode != 0 {
		t.Fatalf("second finish: %+v %v", second, err)
	}
	// Stop on already-terminal attempt never sends kill.
	stopTerm, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, StopID: "stop-after"})
	if err != nil || stopTerm.Outcome != StopAlreadyTerminal || stopTerm.ShouldSend {
		t.Fatalf("stop after finish: %+v %v", stopTerm, err)
	}

	// 2. Unclaimed Stop blocks Claim and records canceled with stable notification.
	cancelID := domain.NewExecutionID()
	creq := sampleRegister(tenant, ws, cancelID, cred)
	if _, err = s.Register(ctx, creq); err != nil {
		t.Fatal(err)
	}
	// Exit before Claim is rejected.
	if _, err = s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: cancelID, CredentialID: cred, BootSequence: creq.Execution.BootSequence,
		EventID: "bad-exit", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("exit on unclaimed attempt: %v", err)
	}
	stopUnclaimed, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: cancelID, StopID: "stop-1"})
	if err != nil || stopUnclaimed.Outcome != StopCanceled || stopUnclaimed.ShouldSend || stopUnclaimed.Notification == nil {
		t.Fatalf("stop unclaimed: %+v %v", stopUnclaimed, err)
	}
	if _, err = s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: cancelID, CredentialID: cred, BootSequence: creq.Execution.BootSequence, ConnectionEpoch: creq.ConnectionEpoch, AccessRevision: creq.AccessRevision}); !errors.Is(err, ErrTerminal) {
		t.Fatalf("claim after cancel: %v", err)
	}
	stopDup, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: cancelID, StopID: "stop-1"})
	if err != nil || stopDup.Outcome != StopDuplicate || stopDup.ShouldSend {
		t.Fatalf("duplicate stop on canceled: %+v %v", stopDup, err)
	}

	// 3. Stop on dispatched attempt revokes tool access once per stop ID without marking exited.
	liveID := domain.NewExecutionID()
	lreq := sampleRegister(tenant, ws, liveID, cred)
	lreq.Execution.ToolOrigin.ProofHash = sha256.Sum256(proof[:])
	if _, err = s.Register(ctx, lreq); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: liveID, CredentialID: cred, BootSequence: lreq.Execution.BootSequence, ConnectionEpoch: lreq.ConnectionEpoch, AccessRevision: lreq.AccessRevision}); err != nil {
		t.Fatal(err)
	}
	s1, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: liveID, StopID: "req-1"})
	if err != nil || s1.Outcome != StopDispatched || !s1.ShouldSend || !s1.Record.ToolRevoked ||
		s1.Record.ToolOrigin.Matches(proof[:]) || s1.Record.Result != nil || s1.Record.State != StateDispatched {
		t.Fatalf("first dispatched stop: %+v %v", s1, err)
	}
	s1Retry, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: liveID, StopID: "req-1"})
	if err != nil || s1Retry.Outcome != StopDuplicate || s1Retry.ShouldSend {
		t.Fatalf("duplicate dispatched stop: %+v %v", s1Retry, err)
	}
	s2, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: liveID, StopID: "req-2"})
	if err != nil || s2.Outcome != StopDispatched || !s2.ShouldSend {
		t.Fatalf("distinct second stop: %+v %v", s2, err)
	}
}

func TestSweepLossCorrectionTTLsCrashRedeliveryAndSameSlot(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	bucket := Bucket(tenant, ws)
	k := s.keysForScope(tenant, ws)
	id := domain.NewExecutionID()
	for _, key := range []string{k.recKey(id), k.stopKey(id), k.notifyKey(id), k.dedupKey(id), k.recent, k.due, k.pending, k.reap} {
		start := strings.IndexByte(key, '{')
		end := strings.IndexByte(key, '}')
		if start < 0 || end <= start {
			t.Fatalf("missing hash tag in %s", key)
		}
		if key[start:end+1] != fmt.Sprintf("{b%02d}", bucket) {
			t.Fatalf("bucket tag mismatch in %s", key)
		}
		if clusterSlot(key) != clusterSlot(fmt.Sprintf("{b%02d}", bucket)) {
			t.Fatalf("cluster slot mismatch in %s", key)
		}
	}

	req := sampleRegister(tenant, ws, id, cred)
	if _, err := s.Register(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, ClaimRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence, ConnectionEpoch: req.ConnectionEpoch, AccessRevision: req.AccessRevision}); err != nil {
		t.Fatal(err)
	}

	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nowMs := redisNowMs(ctx, t, raw)
	// Age due_ms to just past Redis TIME (simulating 60s inactivity without sleeping 60s).
	pastMember := fmt.Sprintf("%020d:%s:%s:%s", nowMs-1000, tenant, ws, id)
	if err = raw.Do(ctx, raw.B().Del().Key(k.due).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Zadd().Key(k.due).ScoreMember().ScoreMember(0, pastMember).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(k.recKey(id)).FieldValue().FieldValue("due_ms", fmt.Sprintf("%020d", nowMs-1000)).FieldValue("due_member", pastMember).Build()).Error(); err != nil {
		t.Fatal(err)
	}

	// Concurrent sweeps transition the overdue attempt to lost exactly once.
	var lostEvents []PendingNotification
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			sr, sweepErr := s.Sweep(ctx, bucket, 16)
			if sweepErr != nil {
				t.Errorf("sweep: %v", sweepErr)
				return
			}
			mu.Lock()
			lostEvents = append(lostEvents, sr.Lost...)
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(lostEvents) != 1 || lostEvents[0].ExecutionID != id || lostEvents[0].EventID == uuid.Nil() {
		t.Fatalf("expected exactly one lost transition, got %+v", lostEvents)
	}
	eventID := lostEvents[0].EventID

	// Verify separate TTLs: rec=600s, ded=86400s, ntf=-1 (persistent until Ack).
	recTTL, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(id)).Build()).AsInt64()
	dedTTL, _ := raw.Do(ctx, raw.B().Pttl().Key(k.dedupKey(id)).Build()).AsInt64()
	ntfTTL, _ := raw.Do(ctx, raw.B().Pttl().Key(k.notifyKey(id)).Build()).AsInt64()
	if recTTL <= 0 || recTTL > retentionMs || dedTTL <= retentionMs || dedTTL > dedupMs || ntfTTL != -1 {
		t.Fatalf("unexpected TTLs: rec=%d ded=%d ntf=%d", recTTL, dedTTL, ntfTTL)
	}

	// Immediate concurrent Due sees nothing (lease active until +15s).
	if ready, dueErr := s.Due(ctx, bucket, 16); dueErr != nil || len(ready) != 0 {
		t.Fatalf("leased notification re-claimed early: %+v %v", ready, dueErr)
	}

	// Simulate crash before Ack: move pending_member into the past and verify same stable EventID is redelivered.
	oldPending, _ := raw.Do(ctx, raw.B().Hget().Key(k.notifyKey(id)).Field("pending_member").Build()).ToString()
	pastPending := fmt.Sprintf("%020d:%s:%s:%s", nowMs-500, tenant, ws, id)
	if err = raw.Do(ctx, raw.B().Zrem().Key(k.pending).Member(oldPending).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Zadd().Key(k.pending).ScoreMember().ScoreMember(0, pastPending).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(k.notifyKey(id)).FieldValue().FieldValue("pending_member", pastPending).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	redelivered, err := s.Due(ctx, bucket, 16)
	if err != nil || len(redelivered) != 1 || redelivered[0].EventID != eventID || redelivered[0].Attempts != 2 {
		t.Fatalf("crash redelivery mismatch: %+v %v", redelivered, err)
	}

	// Ack rejects wrong EventID, succeeds for exact EventID, and is idempotent.
	if _, err = s.Ack(ctx, tenant, ws, id, uuid.NewV7()); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("wrong ack eventID: %v", err)
	}
	if acked, ackErr := s.Ack(ctx, tenant, ws, id, eventID); ackErr != nil || !acked {
		t.Fatalf("ack failed: %v %v", acked, ackErr)
	}
	if acked, ackErr := s.Ack(ctx, tenant, ws, id, eventID); ackErr != nil || acked {
		t.Fatalf("duplicate ack: %v %v", acked, ackErr)
	}

	// Late valid Finish corrects retained loss without extending TTL or emitting a second notification.
	beforeTTL, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(id)).Build()).AsInt64()
	exitCode := int32(0)
	corrected, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id, CredentialID: cred, BootSequence: req.Execution.BootSequence,
		EventID: "late-exit", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode},
	})
	if err != nil || corrected.Outcome != FinishCorrectedLoss || corrected.Notification != nil ||
		corrected.Record.State != StateFinished || corrected.Record.NotifyEventID != eventID || !corrected.Record.NotifyAcked {
		t.Fatalf("loss correction mismatch: %+v %v", corrected, err)
	}
	afterTTL, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(id)).Build()).AsInt64()
	if afterTTL > beforeTTL {
		t.Fatalf("loss correction extended retention TTL: before=%d after=%d", beforeTTL, afterTTL)
	}
	if pendingCount, _ := raw.Do(ctx, raw.B().Zcard().Key(k.pending).Build()).AsInt64(); pendingCount != 0 {
		t.Fatalf("loss correction re-queued notification: %d", pendingCount)
	}

	// Simulate metadata retention expiry while an unacknowledged notification remains deliverable.
	id2 := domain.NewExecutionID()
	r2 := sampleRegister(tenant, ws, id2, cred)
	if _, err = s.Register(ctx, r2); err != nil {
		t.Fatal(err)
	}
	fin2, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: id2, CredentialID: cred, BootSequence: r2.Execution.BootSequence,
		EventID: "ev-cancel", Result: domain.ExecutionResult{Result: domain.ResultCanceled},
	})
	if err != nil || fin2.Notification == nil {
		t.Fatalf("finish id2: %+v %v", fin2, err)
	}
	if err = raw.Do(ctx, raw.B().Del().Key(k.recKey(id2)).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	reapMembers, _ := raw.Do(ctx, raw.B().Zrange().Key(k.reap).Min("-").Max("+").Bylex().Build()).AsStrSlice()
	for _, m := range reapMembers {
		if strings.HasSuffix(m, ":"+id2.String()) {
			parts := strings.Split(m, ":")
			pastReap := fmt.Sprintf("%020d:%s", nowMs-1000, strings.Join(parts[1:], ":"))
			_ = raw.Do(ctx, raw.B().Zrem().Key(k.reap).Member(m).Build()).Error()
			_ = raw.Do(ctx, raw.B().Zadd().Key(k.reap).ScoreMember().ScoreMember(0, pastReap).Build()).Error()
		}
	}
	sr, err := s.Sweep(ctx, bucket, 16)
	if err != nil || sr.Reaped != 1 || len(sr.Notifications) != 1 || sr.Notifications[0].EventID != fin2.Notification.EventID {
		t.Fatalf("post-expiry sweep: %+v %v", sr, err)
	}
	if acked, ackErr := s.Ack(ctx, tenant, ws, id2, fin2.Notification.EventID); ackErr != nil || !acked {
		t.Fatalf("ack after rec expiry: %v %v", acked, ackErr)
	}
	if _, found, getErr := s.Get(ctx, tenant, ws, id2); getErr != nil || found {
		t.Fatalf("ack resurrected expired rec: found=%v err=%v", found, getErr)
	}
	if recentLeft, _ := raw.Do(ctx, raw.B().Zcard().Key(k.recent).Build()).AsInt64(); recentLeft != 1 {
		t.Fatalf("expected only id retained in recent after reaping id2, got %d", recentLeft)
	}
	if pendingLeft, _ := raw.Do(ctx, raw.B().Zcard().Key(k.pending).Build()).AsInt64(); pendingLeft != 0 {
		t.Fatalf("expected empty pending index after ack, got %d", pendingLeft)
	}

	// Unclaimed attempt that exceeds 60s transitions to lost, blocks Claim, and cannot be confirmed by Finish.
	unclaimedID := domain.NewExecutionID()
	unclaimedReq := sampleRegister(tenant, ws, unclaimedID, cred)
	if _, err = s.Register(ctx, unclaimedReq); err != nil {
		t.Fatal(err)
	}
	pastUnclaimed := fmt.Sprintf("%020d:%s:%s:%s", nowMs-1000, tenant, ws, unclaimedID)
	if err = raw.Do(ctx, raw.B().Del().Key(k.due).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Zadd().Key(k.due).ScoreMember().ScoreMember(0, pastUnclaimed).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(k.recKey(unclaimedID)).FieldValue().FieldValue("due_ms", fmt.Sprintf("%020d", nowMs-1000)).FieldValue("due_member", pastUnclaimed).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	srUnclaimed, err := s.Sweep(ctx, bucket, 16)
	if err != nil || len(srUnclaimed.Lost) != 1 || srUnclaimed.Lost[0].ExecutionID != unclaimedID {
		t.Fatalf("unclaimed sweep: %+v %v", srUnclaimed, err)
	}
	if _, err = s.Claim(ctx, ClaimRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: unclaimedID,
		CredentialID: cred, BootSequence: unclaimedReq.Execution.BootSequence,
		ConnectionEpoch: unclaimedReq.ConnectionEpoch, AccessRevision: unclaimedReq.AccessRevision,
	}); !errors.Is(err, ErrTerminal) {
		t.Fatalf("claim after unclaimed loss: %v", err)
	}
	if _, err = s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: unclaimedID,
		CredentialID: cred, BootSequence: unclaimedReq.Execution.BootSequence,
		EventID: "late-never-sent", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode},
	}); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("confirming never-sent loss should fail: %v", err)
	}
}

func TestRenewOverdueDoesNotResurrectAndSweepMarksLost(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	bucket := Bucket(tenant, ws)
	k := s.keysForScope(tenant, ws)
	const boot = uint64(1)<<62 + 21
	const epoch = uint64(1)<<62 + 31

	dispatchedID := domain.NewExecutionID()
	runningOverdueID := domain.NewExecutionID()
	freshID := domain.NewExecutionID()
	for _, id := range []domain.ExecutionID{dispatchedID, runningOverdueID, freshID} {
		for _, key := range []string{k.recKey(id), k.stopKey(id), k.notifyKey(id), k.dedupKey(id), k.recent, k.due, k.pending, k.reap} {
			if clusterSlot(key) != clusterSlot(fmt.Sprintf("{b%02d}", bucket)) {
				t.Fatalf("cluster slot mismatch for %s", key)
			}
		}
		r := sampleRegister(tenant, ws, id, cred)
		r.Execution.BootSequence = boot
		r.ConnectionEpoch = epoch
		if _, regErr := s.Register(ctx, r); regErr != nil {
			t.Fatal(regErr)
		}
		if _, claimErr := s.Claim(ctx, ClaimRequest{
			TenantID: tenant, WorkspaceID: ws, ExecutionID: id,
			CredentialID: cred, BootSequence: boot, ConnectionEpoch: epoch, AccessRevision: r.AccessRevision,
		}); claimErr != nil {
			t.Fatal(claimErr)
		}
	}

	// Renew runningOverdueID and freshID once while unexpired to establish StartedAt and LastEpoch.
	initRenew, err := s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: boot, ConnectionEpoch: epoch,
		LiveIDs: []domain.ExecutionID{runningOverdueID, freshID},
	})
	if err != nil || len(initRenew.Renewed) != 2 || len(initRenew.Missed) != 0 {
		t.Fatalf("initial renew: %+v %v", initRenew, err)
	}
	freshBefore, _, err := s.Get(ctx, tenant, ws, freshID)
	if err != nil {
		t.Fatal(err)
	}
	runningBefore, _, err := s.Get(ctx, tenant, ws, runningOverdueID)
	if err != nil {
		t.Fatal(err)
	}
	dispatchedBefore, _, err := s.Get(ctx, tenant, ws, dispatchedID)
	if err != nil {
		t.Fatal(err)
	}

	// Age dispatchedID (past due_ms) and runningOverdueID (at or past due_ms) without running Sweep.
	nowMs := redisNowMs(ctx, t, raw)
	ageDue := func(id domain.ExecutionID, dueMs int64) string {
		oldMember, hgetErr := raw.Do(ctx, raw.B().Hget().Key(k.recKey(id)).Field("due_member").Build()).ToString()
		if hgetErr != nil {
			t.Fatal(hgetErr)
		}
		agedMember := fmt.Sprintf("%020d:%s:%s:%s", dueMs, tenant, ws, id)
		if zremErr := raw.Do(ctx, raw.B().Zrem().Key(k.due).Member(oldMember).Build()).Error(); zremErr != nil {
			t.Fatal(zremErr)
		}
		if zaddErr := raw.Do(ctx, raw.B().Zadd().Key(k.due).ScoreMember().ScoreMember(0, agedMember).Build()).Error(); zaddErr != nil {
			t.Fatal(zaddErr)
		}
		if hsetErr := raw.Do(ctx, raw.B().Hset().Key(k.recKey(id)).FieldValue().FieldValue("due_ms", fmt.Sprintf("%020d", dueMs)).FieldValue("due_member", agedMember).Build()).Error(); hsetErr != nil {
			t.Fatal(hsetErr)
		}
		return agedMember
	}
	dispatchedMember := ageDue(dispatchedID, nowMs-1000)
	runningMember := ageDue(runningOverdueID, nowMs)
	// Lower TTLs slightly so any accidental PEXPIRE extension in Renew becomes visible immediately.
	if err = raw.Do(ctx, raw.B().Pexpire().Key(k.recKey(dispatchedID)).Milliseconds(120_000).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Pexpire().Key(k.recKey(runningOverdueID)).Milliseconds(120_000).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	dispTTLBefore, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(dispatchedID)).Build()).AsInt64()
	runTTLBefore, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(runningOverdueID)).Build()).AsInt64()

	// Late higher-epoch Renew on the same boot must reject both overdue IDs while still renewing freshID.
	res, err := s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: boot, ConnectionEpoch: epoch + 2,
		LiveIDs: []domain.ExecutionID{dispatchedID, runningOverdueID, freshID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Renewed, []domain.ExecutionID{freshID}) ||
		!slices.Equal(res.Missed, []domain.ExecutionID{dispatchedID, runningOverdueID}) {
		t.Fatalf("expected only freshID renewed and overdue IDs missed, got %+v", res)
	}

	// Verify freshID renewed with the higher epoch while keeping its original StartedAt.
	freshAfter, _, err := s.Get(ctx, tenant, ws, freshID)
	if err != nil || freshAfter.LastEpoch != epoch+2 || !freshAfter.StartedAt.Equal(freshBefore.StartedAt) || !freshAfter.DueAt.After(freshBefore.DueAt) {
		t.Fatalf("freshID higher-epoch renew mismatch: before=%+v after=%+v err=%v", freshBefore, freshAfter, err)
	}

	// Verify overdue records, TTLs, and pending due-index entries were preserved untouched.
	dispAfter, _, err := s.Get(ctx, tenant, ws, dispatchedID)
	if err != nil || dispAfter.State != StateDispatched || dispAfter.StartConfirmed || !dispAfter.StartedAt.IsZero() || dispAfter.LastEpoch != dispatchedBefore.LastEpoch || !dispAfter.DueAt.Equal(time.UnixMilli(nowMs-1000).UTC()) {
		t.Fatalf("overdue dispatchedID mutated: before=%+v after=%+v err=%v", dispatchedBefore, dispAfter, err)
	}
	runAfter, _, err := s.Get(ctx, tenant, ws, runningOverdueID)
	if err != nil || runAfter.State != StateRunning || !runAfter.StartedAt.Equal(runningBefore.StartedAt) || runAfter.LastEpoch != runningBefore.LastEpoch || !runAfter.DueAt.Equal(time.UnixMilli(nowMs).UTC()) {
		t.Fatalf("overdue runningOverdueID mutated: before=%+v after=%+v err=%v", runningBefore, runAfter, err)
	}
	dispTTLAfter, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(dispatchedID)).Build()).AsInt64()
	runTTLAfter, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(runningOverdueID)).Build()).AsInt64()
	if dispTTLAfter > dispTTLBefore || runTTLAfter > runTTLBefore {
		t.Fatalf("overdue Renew extended TTL: disp=%d->%d run=%d->%d", dispTTLBefore, dispTTLAfter, runTTLBefore, runTTLAfter)
	}
	dueMembers, err := raw.Do(ctx, raw.B().Zrange().Key(k.due).Min("-").Max("+").Bylex().Build()).AsStrSlice()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dueMembers, dispatchedMember) || !slices.Contains(dueMembers, runningMember) || len(dueMembers) != 3 {
		t.Fatalf("overdue due members altered or missing: %v", dueMembers)
	}

	// Subsequent Sweep marks both overdue IDs lost and leaves freshID running.
	sr, err := s.Sweep(ctx, bucket, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(sr.Lost) != 2 {
		t.Fatalf("expected 2 lost transitions, got %+v", sr)
	}
	lostByID := make(map[domain.ExecutionID]uuid.UUID, 2)
	for _, n := range sr.Lost {
		lostByID[n.ExecutionID] = n.EventID
		if acked, ackErr := s.Ack(ctx, tenant, ws, n.ExecutionID, n.EventID); ackErr != nil || !acked {
			t.Fatalf("ack %s: acked=%v err=%v", n.ExecutionID, acked, ackErr)
		}
	}
	if lostByID[dispatchedID] == uuid.Nil() || lostByID[runningOverdueID] == uuid.Nil() {
		t.Fatalf("missing expected lost IDs: %+v", lostByID)
	}
	stillFresh, _, err := s.Get(ctx, tenant, ws, freshID)
	if err != nil || stillFresh.State != StateRunning {
		t.Fatalf("freshID should stay running after sweep: %+v %v", stillFresh, err)
	}

	// Late valid FinalEvent corrects each lost record without emitting a second notification or extending retention.
	exitCode := int32(0)
	for _, id := range []domain.ExecutionID{dispatchedID, runningOverdueID} {
		ttlBefore, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(id)).Build()).AsInt64()
		fin, finErr := s.Finish(ctx, FinishRequest{
			TenantID: tenant, WorkspaceID: ws, ExecutionID: id,
			CredentialID: cred, BootSequence: boot,
			EventID: "late-" + id.String(),
			Result:  domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode},
		})
		if finErr != nil || fin.Outcome != FinishCorrectedLoss || fin.Notification != nil ||
			fin.Record.State != StateFinished || fin.Record.NotifyEventID != lostByID[id] || !fin.Record.NotifyAcked {
			t.Fatalf("late finish %s: %+v %v", id, fin, finErr)
		}
		ttlAfter, _ := raw.Do(ctx, raw.B().Pttl().Key(k.recKey(id)).Build()).AsInt64()
		if ttlAfter > ttlBefore {
			t.Fatalf("late finish extended retention TTL for %s: before=%d after=%d", id, ttlBefore, ttlAfter)
		}
	}
	if pendingLeft, _ := raw.Do(ctx, raw.B().Zcard().Key(k.pending).Build()).AsInt64(); pendingLeft != 0 {
		t.Fatalf("expected zero queued notifications after late corrections, got %d", pendingLeft)
	}
}

func clusterSlot(key string) uint16 {
	start := strings.IndexByte(key, '{')
	if start >= 0 {
		if end := strings.IndexByte(key[start+1:], '}'); end > 0 {
			key = key[start+1 : start+1+end]
		}
	}
	var crc uint16
	for i := range len(key) {
		crc ^= uint16(key[i]) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc % 16384
}

func redisNowMs(ctx context.Context, t *testing.T, raw rueidis.Client) int64 {
	t.Helper()
	parts, err := raw.Do(ctx, raw.B().Time().Build()).AsStrSlice()
	if err != nil || len(parts) != 2 {
		t.Fatalf("redis TIME: %v %v", parts, err)
	}
	sec, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	usec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return sec*1000 + usec/1000
}

func sampleRegister(tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, cred domain.CredentialID) RegisterRequest {
	return RegisterRequest{
		Execution: domain.Execution{
			ID:            id,
			TenantID:      tenant,
			WorkspaceID:   ws,
			Initiator:     uuid.NewV7(),
			InitiatorType: "customer",
			CredentialID:  cred,
			BootSequence:  1,
		},
		ConnectionEpoch: 1,
		AccessRevision:  1,
		ExpiresAt:       time.Now().UTC().Add(30 * time.Second),
	}
}

func TestRenewReturnsOnlyActiveUnrevokedToolProofHashes(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	s := New(client)
	ctx := t.Context()

	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	activeID := domain.NewExecutionID()
	noToolID := domain.NewExecutionID()
	stoppedID := domain.NewExecutionID()
	corruptRevokedID := domain.NewExecutionID()
	finishedID := domain.NewExecutionID()
	activeHash := sha256.Sum256([]byte("active-tool"))
	stoppedHash := sha256.Sum256([]byte("stopped-tool"))
	corruptHash := sha256.Sum256([]byte("corrupt-revoked-tool"))
	finishedHash := sha256.Sum256([]byte("finished-tool"))

	registerAndClaim := func(id domain.ExecutionID, hash [sha256.Size]byte) {
		t.Helper()
		req := sampleRegister(tenant, ws, id, cred)
		req.Execution.ToolOrigin = domain.ToolOrigin{ProofHash: hash}
		if _, err := s.Register(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Claim(ctx, ClaimRequest{
			TenantID: tenant, WorkspaceID: ws, ExecutionID: id,
			CredentialID: cred, BootSequence: 1, ConnectionEpoch: 1, AccessRevision: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	registerAndClaim(activeID, activeHash)
	registerAndClaim(noToolID, [sha256.Size]byte{})
	registerAndClaim(stoppedID, stoppedHash)
	registerAndClaim(corruptRevokedID, corruptHash)
	registerAndClaim(finishedID, finishedHash)

	if _, err := s.Stop(ctx, StopRequest{TenantID: tenant, WorkspaceID: ws, ExecutionID: stoppedID, StopID: "stop-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(ctx, FinishRequest{
		TenantID: tenant, WorkspaceID: ws, ExecutionID: finishedID,
		CredentialID: cred, BootSequence: 1, EventID: "evt-1",
		Result: domain.ExecutionResult{Result: domain.ResultExit, FinishedAt: time.Now().UTC()},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a revoked record that unexpectedly still carries a proof hash.
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	k := s.keysForScope(tenant, ws)
	if err = raw.Do(ctx, raw.B().Hset().Key(k.recKey(corruptRevokedID)).FieldValue().FieldValue("tool_revoked", "1").Build()).Error(); err != nil {
		t.Fatal(err)
	}

	res, err := s.Renew(ctx, RenewRequest{
		TenantID: tenant, WorkspaceID: ws, CredentialID: cred,
		BootSequence: 1, ConnectionEpoch: 2,
		LiveIDs: []domain.ExecutionID{activeID, noToolID, stoppedID, corruptRevokedID, finishedID},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTools := []RenewedTool{{ExecutionID: activeID, ProofHash: activeHash}}
	if !slices.Equal(res.RenewedTools, wantTools) {
		t.Fatalf("RenewedTools = %+v, want %+v", res.RenewedTools, wantTools)
	}
}
