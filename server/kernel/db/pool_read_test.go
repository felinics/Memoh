package db

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSingleScopedReadGuardsAndSpans(t *testing.T) {
	t.Parallel()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	p := &Pool{
		poolName: "test",
		tracer:   tp.Tracer(dbScopeName),
	}

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	nestedCtx := markInTx(t.Context())

	if err := SingleTenantRead(t.Context(), p, uuid.Nil(), func(context.Context, Reader) error { return nil }); !errors.Is(err, ErrInvalidTenantID) {
		t.Fatalf("SingleTenantRead(nil) = %v, want ErrInvalidTenantID", err)
	}
	if err := SingleTenantRead(nestedCtx, p, tenantID, func(context.Context, Reader) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("SingleTenantRead(nested) = %v, want ErrNestedTx", err)
	}
	if err := SingleActorRead(t.Context(), p, uuid.Nil(), func(context.Context, GlobalReader) error { return nil }); !errors.Is(err, ErrInvalidActorID) {
		t.Fatalf("SingleActorRead(nil) = %v, want ErrInvalidActorID", err)
	}
	if err := SingleActorRead(nestedCtx, p, actorID, func(context.Context, GlobalReader) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("SingleActorRead(nested) = %v, want ErrNestedTx", err)
	}
	if err := SingleGlobalRead(nestedCtx, p, nil, func(context.Context, GlobalReader) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("SingleGlobalRead(nested) = %v, want ErrNestedTx", err)
	}

	spans := memExp.GetSpans()
	wantNames := []string{
		"db.WithinTenantRead",
		"db.WithinTenantRead",
		"db.WithinActorRead",
		"db.WithinActorRead",
		"db.WithinGlobalRead",
	}
	if len(spans) != len(wantNames) {
		t.Fatalf("spans = %d, want %d", len(spans), len(wantNames))
	}
	for i, want := range wantNames {
		if spans[i].Name != want {
			t.Fatalf("span[%d].Name = %q, want %q", i, spans[i].Name, want)
		}
	}
}

func TestReadOnlyBeginSQL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		iso  pgx.TxIsoLevel
		want string
	}{
		{"", beginReadOnlySQL},
		{pgx.ReadCommitted, beginReadCommittedReadOnlySQL},
		{pgx.RepeatableRead, beginRepeatableReadReadOnlySQL},
		{pgx.Serializable, beginSerializableReadOnlySQL},
	}
	for _, tc := range cases {
		if got := readOnlyBeginSQL(tc.iso); got != tc.want {
			t.Fatalf("readOnlyBeginSQL(%q) = %q, want %q", tc.iso, got, tc.want)
		}
	}
}
