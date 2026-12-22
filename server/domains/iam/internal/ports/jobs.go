package ports

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// TenantPurgeJobKind is the River job kind for hard-purging tenants past their deletion grace window.
	TenantPurgeJobKind = "iam.tenant.purge"
	// TenantPurgeSweeperID is the periodic fanout scanner identifier that recovers overdue PENDING_DELETION tenants.
	TenantPurgeSweeperID = "iam.tenant_purge_sweeper"
	// TenantPurgeMaxAttempts is the retry budget for deferred tenant deletion purge jobs.
	TenantPurgeMaxAttempts = 4
	// TenantPurgeUniquePeriod bounds poison-pill re-enqueue cooldown for the tenant purge recovery sweeper.
	TenantPurgeUniquePeriod = time.Hour
	// CleanupJobID is the periodic cleanup task identifier for expired IAM operational state.
	CleanupJobID = "iam.cleanup"
	// AvatarDeleteJobKind is the River job kind for reliable idempotent deletion of superseded or erased avatar objects.
	AvatarDeleteJobKind = "iam.avatar.delete"
	// AvatarDeleteMaxAttempts is the retry budget for asynchronous avatar object deletions.
	AvatarDeleteMaxAttempts = 12
	// AvatarDeleteUniquePeriod bounds duplicate deletion job suppression for the same avatar object key.
	AvatarDeleteUniquePeriod = time.Hour
)

var (
	_ jobs.JobArgs       = TenantPurgeJobArgs{}
	_ jobs.ScopedJobArgs = TenantPurgeJobArgs{}
	_ jobs.JobArgs       = AvatarDeleteJobArgs{}
)

// TenantPurgeCursor tracks the keyset pagination cursor (delete_after, id) when scanning expired tenants.
type TenantPurgeCursor struct {
	DeleteAfter time.Time
	TenantID    uuid.UUID
}

// ExpiredPendingDeletionTenant holds the minimal identifier and deadline for an overdue PENDING_DELETION tenant.
type ExpiredPendingDeletionTenant struct {
	TenantID    public.TenantID
	DeleteAfter time.Time
}

// TenantPurgeJobArgs is the pure JSON payload for scheduled post-grace tenant purge jobs.
type TenantPurgeJobArgs struct {
	TenantID uuid.UUID `json:"tenant_id"`
}

// AvatarDeleteJobArgs is the pure JSON payload for reliable asynchronous deletion of superseded or erased avatar objects.
type AvatarDeleteJobArgs struct {
	ObjectKey string `json:"object_key"`
}

// Kind returns the stable job kind identifier for TenantPurgeJobArgs.
func (TenantPurgeJobArgs) Kind() string {
	return TenantPurgeJobKind
}

// LogScope exposes the non-zero tenant identifier for worker trace attributes and structured logs.
func (a TenantPurgeJobArgs) LogScope() (string, string) {
	if a.TenantID == uuid.Nil() {
		return "", ""
	}
	return a.TenantID.String(), ""
}

// InsertPolicy returns the canonical River queue, attempt budget, and poison-pill cooldown uniqueness policy for TenantPurgeJobArgs.
func (TenantPurgeJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       jobs.QueueDefault,
		MaxAttempts: TenantPurgeMaxAttempts,
		Unique: &jobs.UniqueOpts{
			ByArgs:   true,
			ByPeriod: TenantPurgeUniquePeriod,
			ByQueue:  true,
			ByState:  jobs.SweeperCooldownUniqueStates(),
		},
	}
}

// Kind returns the stable job kind identifier for AvatarDeleteJobArgs.
func (AvatarDeleteJobArgs) Kind() string {
	return AvatarDeleteJobKind
}

// InsertPolicy returns the canonical River queue, attempt budget, and deduplication policy for AvatarDeleteJobArgs.
func (AvatarDeleteJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       jobs.QueueDefault,
		MaxAttempts: AvatarDeleteMaxAttempts,
		Unique: &jobs.UniqueOpts{
			ByArgs:   true,
			ByPeriod: AvatarDeleteUniquePeriod,
			ByQueue:  true,
		},
	}
}
