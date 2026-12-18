package ports

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// TeamPurgeJobKind is the River job kind for hard-purging teams past their deletion grace window.
	TeamPurgeJobKind = "iam.team.purge"
	// TeamPurgeSweeperID is the periodic fanout scanner identifier that recovers overdue PENDING_DELETION teams.
	TeamPurgeSweeperID = "iam.team_purge_sweeper"
	// TeamPurgeMaxAttempts is the retry budget for deferred team deletion purge jobs.
	TeamPurgeMaxAttempts = 4
	// TeamPurgeUniquePeriod bounds poison-pill re-enqueue cooldown for the team purge recovery sweeper.
	TeamPurgeUniquePeriod = time.Hour
	// CleanupJobID is the periodic cleanup task identifier for expired IAM operational state.
	CleanupJobID = "iam.cleanup"
)

var (
	_ jobs.JobArgs       = TeamPurgeJobArgs{}
	_ jobs.ScopedJobArgs = TeamPurgeJobArgs{}
)

// TeamPurgeCursor tracks the keyset pagination cursor (delete_after, id) when scanning expired teams.
type TeamPurgeCursor struct {
	DeleteAfter time.Time
	TeamID      uuid.UUID
}

// ExpiredPendingDeletionTeam holds the minimal identifier and deadline for an overdue PENDING_DELETION team.
type ExpiredPendingDeletionTeam struct {
	TeamID      public.TeamID
	DeleteAfter time.Time
}

// TeamPurgeJobArgs is the pure JSON payload for scheduled post-grace team purge jobs.
type TeamPurgeJobArgs struct {
	TeamID uuid.UUID `json:"team_id"`
}

// Kind returns the stable job kind identifier for TeamPurgeJobArgs.
func (TeamPurgeJobArgs) Kind() string {
	return TeamPurgeJobKind
}

// LogScope exposes the non-zero tenant team identifier for worker trace attributes and structured logs.
func (a TeamPurgeJobArgs) LogScope() (string, string) {
	if a.TeamID == uuid.Nil() {
		return "", ""
	}
	return a.TeamID.String(), ""
}

// InsertPolicy returns the canonical River queue, attempt budget, and poison-pill cooldown uniqueness policy for TeamPurgeJobArgs.
func (TeamPurgeJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       jobs.QueueDefault,
		MaxAttempts: TeamPurgeMaxAttempts,
		Unique: &jobs.UniqueOpts{
			ByArgs:   true,
			ByPeriod: TeamPurgeUniquePeriod,
			ByQueue:  true,
			ByState:  jobs.SweeperCooldownUniqueStates(),
		},
	}
}
