package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

type retentionExecCall struct {
	sql  string
	args []any
}

type fakeRetentionTx struct {
	pgx.Tx
	rowsPerCall []int64
	err         error
	calls       []retentionExecCall
}

type fakeRetentionTransactor struct {
	db.Transactor
	tx          *fakeRetentionTx
	globalCalls int
}

func (f *fakeRetentionTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	idx := len(f.calls)
	f.calls = append(f.calls, retentionExecCall{sql: sql, args: slices.Clone(args)})
	if f.err != nil {
		return pgconn.CommandTag{}, f.err
	}
	var rows int64
	if idx < len(f.rowsPerCall) {
		rows = f.rowsPerCall[idx]
	}
	return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", rows)), nil
}

func (*fakeRetentionTransactor) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	return errors.New("unexpected WithinTenantTx call during retention purge")
}

func (f *fakeRetentionTransactor) WithinGlobalTx(
	ctx context.Context,
	_ *db.TxOptions,
	fn func(context.Context, db.GlobalTx) error,
) error {
	f.globalCalls++
	return fn(ctx, raw.NewGlobalTx(f.tx))
}

func TestRegisterRetentionCleanupSpecDefaultsAndOverrides(t *testing.T) {
	t.Parallel()

	defaultSpec := retentionCleanupSpec(nil)
	if defaultSpec.ID != PeriodicPurgeInboxID {
		t.Fatalf("default spec ID = %q, want %q", defaultSpec.ID, PeriodicPurgeInboxID)
	}
	if defaultSpec.RunOnStart != nil {
		t.Fatalf("default spec RunOnStart = %v, want nil (defaults to true)", defaultSpec.RunOnStart)
	}
	if defaultSpec.Interval != time.Hour || defaultSpec.Timeout != defaultRetentionTimeout ||
		defaultSpec.BatchLimit != 2000 || defaultSpec.MaxBatches != 25 {
		t.Fatalf("unexpected default cleanup spec parameters: %+v", defaultSpec)
	}

	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	customSpec := retentionCleanupSpec(
		nil,
		WithRetentionQueue("maintenance"),
		WithRetentionInboxSchema("agent_core"),
		WithRetentionWindow(30*24*time.Hour),
		WithRetentionInterval(12*time.Hour),
		WithRetentionClock(func() time.Time { return fixedNow }),
	)
	if customSpec.ID != PeriodicPurgeInboxID || customSpec.Queue != "maintenance" || customSpec.RunOnStart != nil ||
		customSpec.Interval != 12*time.Hour || customSpec.Timeout != defaultRetentionTimeout ||
		customSpec.BatchLimit != 2000 || customSpec.MaxBatches != 25 {
		t.Fatalf("unexpected custom cleanup spec parameters: %+v", customSpec)
	}

	// Nil registry is a safe no-op.
	RegisterRetentionCleanup(nil, nil)

	reg := jobs.NewRegistry()
	reg.DefineQueue("maintenance", 2)
	RegisterRetentionCleanup(reg, nil, WithRetentionQueue("maintenance"), WithRetentionWindow(30*24*time.Hour))

	if err := reg.Validate(5 * time.Minute); err != nil {
		t.Fatalf("registry validate: %v", err)
	}
	ids := reg.PeriodicIDs()
	if !slices.Equal(ids, []string{PeriodicPurgeInboxID}) {
		t.Fatalf("PeriodicIDs() = %v, want only [%s]", ids, PeriodicPurgeInboxID)
	}
}

func TestPurgeEventInboxBatchSQLArgsZeroRowsLimitDefaultAndCustomSchema(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	if _, err := PurgeEventInboxBatch(ctx, nil, time.Now().UTC(), 10); !errors.Is(err, ErrRetentionNotConfigured) {
		t.Fatalf("PurgeEventInboxBatch(nil) err = %v, want ErrRetentionNotConfigured", err)
	}

	loc := time.FixedZone("UTC+8", 8*3600)
	cutoffLocal := time.Date(2026, 9, 1, 8, 30, 0, 0, loc)
	wantUTC := cutoffLocal.UTC()

	// 1. PurgeEventInboxBatch: limit <= 0 falls back to defaultRetentionBatchLimit, handles zero/non-zero rows and explicit limits.
	inboxTx := &fakeRetentionTx{rowsPerCall: []int64{0, 7, 12}}
	inboxTr := &fakeRetentionTransactor{tx: inboxTx}

	n0, err := PurgeEventInboxBatch(ctx, inboxTr, cutoffLocal, 0)
	if err != nil || n0 != 0 {
		t.Fatalf("PurgeEventInboxBatch(zero rows, limit=0) = (%d, %v), want (0, nil)", n0, err)
	}
	n1, err := PurgeEventInboxBatch(ctx, inboxTr, cutoffLocal, -5)
	if err != nil || n1 != 7 {
		t.Fatalf("PurgeEventInboxBatch(7 rows, limit=-5) = (%d, %v), want (7, nil)", n1, err)
	}
	n2, err := PurgeEventInboxBatch(ctx, inboxTr, cutoffLocal, 250)
	if err != nil || n2 != 12 {
		t.Fatalf("PurgeEventInboxBatch(12 rows, limit=250) = (%d, %v), want (12, nil)", n2, err)
	}
	if inboxTr.globalCalls != 3 || len(inboxTx.calls) != 3 {
		t.Fatalf("inbox calls = (%d, %d), want (3, 3)", inboxTr.globalCalls, len(inboxTx.calls))
	}
	wantLimits := []int{defaultRetentionBatchLimit, defaultRetentionBatchLimit, 250}
	for i, c := range inboxTx.calls {
		if !strings.Contains(c.sql, `DELETE FROM "public"."sys_event_inbox"`) || !strings.Contains(c.sql, "processed_at < $1") {
			t.Fatalf("inbox call[%d] unexpected SQL: %s", i, c.sql)
		}
		gotTS, okTS := c.args[0].(time.Time)
		gotLim, okLim := c.args[1].(int)
		if !okTS || !gotTS.Equal(wantUTC) || gotTS.Location() != time.UTC || !okLim || gotLim != wantLimits[i] {
			t.Fatalf("inbox call[%d] args = %#v, want [%v(UTC), %d]", i, c.args, wantUTC, wantLimits[i])
		}
	}

	// 2. Custom inbox schema targeting and invalid schema rejection.
	customTx := &fakeRetentionTx{rowsPerCall: []int64{4}}
	customTr := &fakeRetentionTransactor{tx: customTx}
	nCustom, err := PurgeEventInboxBatchInSchema(ctx, customTr, "agent_core", wantUTC, 50)
	if err != nil || nCustom != 4 {
		t.Fatalf("PurgeEventInboxBatchInSchema(agent_core) = (%d, %v), want (4, nil)", nCustom, err)
	}
	if !strings.Contains(customTx.calls[0].sql, `DELETE FROM "agent_core"."sys_event_inbox"`) {
		t.Fatalf("custom schema SQL = %s, want agent_core.sys_event_inbox", customTx.calls[0].sql)
	}
	if _, err := PurgeEventInboxBatchInSchema(ctx, customTr, "bad;schema", wantUTC, 50); err == nil {
		t.Fatal("expected invalid schema identifier to fail PurgeEventInboxBatchInSchema")
	}

	// 3. SQL execution errors propagate cleanly.
	boom := errors.New("simulated pg error")
	errTr := &fakeRetentionTransactor{tx: &fakeRetentionTx{err: boom}}
	if _, err := PurgeEventInboxBatch(ctx, errTr, wantUTC, 10); !errors.Is(err, boom) {
		t.Fatalf("PurgeEventInboxBatch error = %v, want %v", err, boom)
	}

	// 4. Registered periodic cleanup executes via RunPeriodic with computed cutoff (now - retention).
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	window := 30 * 24 * time.Hour
	periodicTx := &fakeRetentionTx{rowsPerCall: []int64{3}}
	periodicTr := &fakeRetentionTransactor{tx: periodicTx}
	reg := jobs.NewRegistry()
	reg.DefineQueue(jobs.QueueDefault, 2)
	RegisterRetentionCleanup(
		reg,
		periodicTr,
		WithRetentionInboxSchema("agent_core"),
		WithRetentionWindow(window),
		WithRetentionClock(func() time.Time { return fixedNow }),
	)
	if err := reg.RunPeriodic(ctx, PeriodicPurgeInboxID); err != nil {
		t.Fatalf("RunPeriodic(%s): %v", PeriodicPurgeInboxID, err)
	}
	if len(periodicTx.calls) != 1 {
		t.Fatalf("periodic cleanup exec calls = %d, want 1", len(periodicTx.calls))
	}
	if !strings.Contains(periodicTx.calls[0].sql, `DELETE FROM "agent_core"."sys_event_inbox"`) {
		t.Fatalf("periodic custom schema SQL = %s, want agent_core.sys_event_inbox", periodicTx.calls[0].sql)
	}
	wantCutoff := fixedNow.Add(-window)
	gotCutoff, _ := periodicTx.calls[0].args[0].(time.Time)
	if !gotCutoff.Equal(wantCutoff) {
		t.Fatalf("periodic call[0] cutoff = %v, want %v", gotCutoff, wantCutoff)
	}
}
