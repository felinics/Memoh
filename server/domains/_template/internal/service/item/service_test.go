package item_test

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/service/item"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type fakeItemRepo struct {
	items []public.Item
}

type fakeMetricsRecorder struct {
	createdCount int
}

func (f *fakeItemRepo) InsertItem(_ context.Context, _ db.Tx, it public.Item) (public.Item, error) {
	f.items = append(f.items, it)
	return it, nil
}

func (f *fakeItemRepo) CountItems(_ context.Context, _ db.Reader, tenantID uuid.UUID) (int64, error) {
	var n int64
	for _, it := range f.items {
		if it.TenantID == tenantID {
			n++
		}
	}
	return n, nil
}

func (f *fakeItemRepo) ListItems(_ context.Context, _ db.Reader, tenantID uuid.UUID, _ int32) ([]public.Item, error) {
	var out []public.Item
	for _, it := range f.items {
		if it.TenantID == tenantID {
			out = append(out, it)
		}
	}
	return out, nil
}

func (f *fakeMetricsRecorder) RecordItemCreated(_ context.Context) {
	f.createdCount++
}

func TestCreateAndListItems(t *testing.T) {
	t.Parallel()

	tx := &dbtest.FakeTenantTransactor{}
	pub := &eventstest.FakePublisher{}
	enq := &jobstest.FakeEnqueuer{}
	rec := &fakeMetricsRecorder{}
	flagStore := flags.NewStore(nil, []flags.ReleaseRule{
		{Key: item.FlagEnableTemplateWrites, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints},
	})
	repo := &fakeItemRepo{}
	fixedNow := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

	svc := item.New(
		item.Options{MaxItemsPerTenant: 1},
		item.Dependencies{
			TenantTx: tx,
			Repo:     repo,
			Events:   pub,
			Jobs:     enq,
			Flags:    flagStore,
			Metrics:  rec,
			Now:      func() time.Time { return fixedNow },
		},
	)

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	created, err := svc.CreateItem(t.Context(), public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "  Starter Agent  ",
	})
	if err != nil {
		t.Fatalf("CreateItem failed: %v", err)
	}
	if created.Name != "Starter Agent" || created.ID.IsZero() || !created.CreatedAt.Equal(fixedNow) {
		t.Fatalf("unexpected created item: %+v", created)
	}
	if rec.createdCount != 1 {
		t.Fatalf("createdCount = %d, want 1", rec.createdCount)
	}
	if len(tx.WriteCalls) != 1 || tx.WriteCalls[0].TenantID != tenantID {
		t.Fatalf("expected 1 WithinTenantTx call for tenant %s, got %+v", tenantID, tx.WriteCalls)
	}
	if len(pub.Events) != 1 || pub.Events[0].Type != public.EventItemCreatedV1 {
		t.Fatalf("expected published event %s, got %+v", public.EventItemCreatedV1, pub.Events)
	}
	if len(enq.Items) != 1 || enq.Items[0].Opts.Queue != ports.QueueName {
		t.Fatalf("expected 1 enqueued job on %s, got %+v", ports.QueueName, enq.Items)
	}

	_, dupErr := svc.CreateItem(t.Context(), public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "Second Agent",
	})
	_ = apperrtest.RequireCode(t, dupErr, public.CodeQuotaExceeded)

	_, negLimitErr := svc.ListItems(t.Context(), tenantID, -1)
	_ = apperrtest.RequireError(t, negLimitErr, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_ = apperrtest.RequireViolationWithParam(t, negLimitErr, "page_size", apperr.ViolationMinValue, "min", "0")

	listed, err := svc.ListItems(t.Context(), tenantID, 20)
	if err != nil {
		t.Fatalf("ListItems failed: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("unexpected listed items: %+v", listed)
	}
}

func TestHandleItemCreatedTx(t *testing.T) {
	t.Parallel()

	repo := &fakeItemRepo{}
	svc := item.New(item.Options{}, item.Dependencies{Repo: repo})

	tenantID := uuid.NewV7()
	payload, err := json.Marshal(public.ItemCreatedV1{
		ItemID:   uuid.NewV7(),
		TenantID: tenantID,
		Name:     "Demo",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	if handleErr := svc.HandleItemCreatedTx(t.Context(), dbtest.FakeTx(), events.StoredEvent{
		ID:       uuid.NewV7(),
		Type:     public.EventItemCreatedV1,
		TenantID: tenantID,
		Payload:  payload,
	}); handleErr != nil {
		t.Fatalf("HandleItemCreatedTx valid event failed: %v", handleErr)
	}

	err = svc.HandleItemCreatedTx(t.Context(), dbtest.FakeTx(), events.StoredEvent{
		ID:      uuid.NewV7(),
		Type:    public.EventItemCreatedV1,
		Payload: []byte("{invalid"),
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "payload", apperr.ViolationInvalidSyntax)

	err = svc.HandleItemCreatedTx(t.Context(), dbtest.FakeTx(), events.StoredEvent{
		ID:   uuid.NewV7(),
		Type: public.EventItemCreatedV1,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "tenant_id", apperr.ViolationRequired)
}
