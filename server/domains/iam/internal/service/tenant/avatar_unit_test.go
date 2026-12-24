package tenant

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

func TestEnqueueAvatarDeleteTxImmediateVsDelayed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	enq := jobstest.NewFakeEnqueuer(nil)
	svc := New(Deps{Jobs: enq})

	delayedKey := "tenants/" + public.NewTenantID().String() + "/" + uuid.NewV7().String() + ".webp"
	immediateKey := "tenants/" + public.NewTenantID().String() + "/" + uuid.NewV7().String() + ".webp"

	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, delayedKey, now.Add(shared.AvatarReplaceDeleteDelay)); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(delayed) failed: %v", err)
	}
	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, immediateKey, time.Time{}); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(immediate) failed: %v", err)
	}
	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, "", now.Add(shared.AvatarReplaceDeleteDelay)); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(empty key) failed: %v", err)
	}

	items := enq.Enqueued()
	if len(items) != 2 {
		t.Fatalf("enqueued %d jobs, want 2", len(items))
	}
	if args, ok := items[0].Args.(shared.AvatarDeleteJobArgs); !ok || args.ObjectKey != delayedKey {
		t.Fatalf("job[0] args = %#v, want %q", items[0].Args, delayedKey)
	}
	if items[0].Opts == nil || !items[0].Opts.ScheduledAt.Equal(now.Add(shared.AvatarReplaceDeleteDelay)) {
		t.Fatalf("job[0] Opts = %+v, want ScheduledAt=%v", items[0].Opts, now.Add(shared.AvatarReplaceDeleteDelay))
	}
	if args, ok := items[1].Args.(shared.AvatarDeleteJobArgs); !ok || args.ObjectKey != immediateKey {
		t.Fatalf("job[1] args = %#v, want %q", items[1].Args, immediateKey)
	}
	if items[1].Opts != nil && !items[1].Opts.ScheduledAt.IsZero() {
		t.Fatalf("job[1] Opts = %+v, want immediate (zero ScheduledAt)", items[1].Opts)
	}
}
