package npmupdate

import (
	"context"
	"crypto/rand"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
)

const (
	firstCheckMin = 5 * time.Minute
	firstCheckMax = 15 * time.Minute
	checkInterval = 6 * time.Hour
)

// Plan describes an approved update action returned by the scheduler.
type Plan struct {
	TargetVersion   string
	TargetRelease   uint64
	RequiredRelease uint64
	Mandatory       bool
}

// Decision summarizes the result of a single registry check cycle.
type Decision struct {
	Plan  *Plan
	State State
}

// Scheduler coordinates single-flight periodic checks, mandatory floor merging,
// and persisted exponential backoff across daemon restarts.
type Scheduler struct {
	now    func() time.Time
	jitter func() float64

	mu              sync.Mutex
	inFlight        bool
	requiredRelease uint64
	state           State
}

// NewScheduler initializes a Scheduler from previously persisted state.
func NewScheduler(initial State, now func() time.Time, jitter func() float64) *Scheduler {
	if now == nil {
		now = time.Now
	}
	if jitter == nil {
		jitter = randomJitter
	}
	if initial.Schema == 0 {
		initial.Schema = stateSchema
	}
	if initial.State == "" {
		initial.State = StateIdle
	}
	var req uint64
	if initial.RequiredRelease != "" {
		req, _ = strconv.ParseUint(initial.RequiredRelease, 10, 64)
	}
	return &Scheduler{
		now:             now,
		jitter:          jitter,
		requiredRelease: req,
		state:           initial,
	}
}

// FirstCheckDelay returns a randomized initial delay between 5 and 15 minutes.
func FirstCheckDelay() time.Duration {
	span := int64(firstCheckMax - firstCheckMin)
	n, err := rand.Int(rand.Reader, big.NewInt(span+1))
	if err != nil {
		return firstCheckMin
	}
	return firstCheckMin + time.Duration(n.Int64())
}

// NextCheckDelay returns the 6h periodic interval adjusted by jitter in [-0.2, +0.2].
func (s *Scheduler) NextCheckDelay() time.Duration {
	j := s.jitter()
	if j < -jitterFraction {
		j = -jitterFraction
	}
	if j > jitterFraction {
		j = jitterFraction
	}
	return time.Duration(float64(checkInterval) * (1.0 + j))
}

// State returns a snapshot of the current persisted update state.
func (s *Scheduler) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// RecordRequired merges a server-enforced minimum release by keeping the maximum.
func (s *Scheduler) RecordRequired(minimum uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if minimum > s.requiredRelease {
		s.requiredRelease = minimum
		s.state.RequiredRelease = strconv.FormatUint(minimum, 10)
	}
	return s.requiredRelease
}

// RecordManualRequired transitions state to manual_update_required when auto-update is disabled.
func (s *Scheduler) RecordManualRequired(currentVersion string, minimum uint64) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if minimum > s.requiredRelease {
		s.requiredRelease = minimum
		s.state.RequiredRelease = strconv.FormatUint(minimum, 10)
	}
	s.state.State = StateManualUpdateRequired
	s.state.CurrentVersion = currentVersion
	s.state.ErrorCode = ""
	s.state.NextAttemptAt = ""
	return s.state
}

// RecordFailure increments failure count and records the next exponential backoff timestamp.
func (s *Scheduler) RecordFailure(targetVersion, errorCode string) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	if targetVersion != "" && s.state.TargetVersion != targetVersion {
		s.state.FailureCount = 0
		s.state.TargetVersion = targetVersion
	}
	s.state.FailureCount++
	s.state.State = StateBackoff
	s.state.ErrorCode = errorCode
	s.state.LastAttemptAt = now.Format(time.RFC3339)
	s.state.NextAttemptAt = now.Add(BackoffDelay(s.state.FailureCount, s.jitter())).Format(time.RFC3339)
	return s.state
}

// RecordSuccess clears failure counters after a confirmed update.
func (s *Scheduler) RecordSuccess(version string) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.state.State = StateHealthy
	s.state.CurrentVersion = version
	s.state.TargetVersion = ""
	s.state.ErrorCode = ""
	s.state.FailureCount = 0
	s.state.LastAttemptAt = now.Format(time.RFC3339)
	s.state.NextAttemptAt = ""
	if rel, err := clientversion.Encode(version); err == nil && rel >= s.requiredRelease {
		s.requiredRelease = 0
		s.state.RequiredRelease = ""
	}
	return s.state
}

// WaitUntilAllowed reports whether the persisted backoff window has elapsed.
func (s *Scheduler) WaitUntilAllowed() (bool, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.State != StateBackoff || s.state.NextAttemptAt == "" {
		return true, time.Time{}
	}
	next, err := time.Parse(time.RFC3339, s.state.NextAttemptAt)
	if err != nil {
		return true, time.Time{}
	}
	now := s.now().UTC()
	if !now.Before(next) {
		return true, time.Time{}
	}
	return false, next
}

// Check queries the registry if single-flight and backoff permit, then returns a decision.
func (s *Scheduler) Check(ctx context.Context, inst Installation, workDir, currentVersion string, currentRelease uint64, run Runner) (Decision, bool) {
	if !s.beginCheck(currentVersion) {
		return Decision{State: s.State()}, false
	}
	defer s.endCheck()

	latestVersion, latestRelease, err := LatestVersion(ctx, inst, workDir, run)
	if err != nil {
		return Decision{State: s.RecordFailure("", ErrCodeNpmCheckFailed)}, true
	}
	return s.decide(currentVersion, currentRelease, latestVersion, latestRelease), true
}

func (s *Scheduler) beginCheck(currentVersion string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight {
		return false
	}
	if s.state.State == StateBackoff && s.state.NextAttemptAt != "" {
		if next, err := time.Parse(time.RFC3339, s.state.NextAttemptAt); err == nil && s.now().UTC().Before(next) {
			return false
		}
	}
	s.inFlight = true
	s.state.State = StateChecking
	s.state.CurrentVersion = currentVersion
	s.state.LastCheckAt = s.now().UTC().Format(time.RFC3339)
	return true
}

func (s *Scheduler) endCheck() {
	s.mu.Lock()
	s.inFlight = false
	s.mu.Unlock()
}

func (s *Scheduler) decide(currentVersion string, currentRelease uint64, latestVersion string, latestRelease uint64) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := s.requiredRelease
	mandatory := req > currentRelease

	if !mandatory && latestRelease <= currentRelease {
		s.resetIdleLocked(currentVersion)
		return Decision{State: s.state}
	}
	if mandatory && latestRelease < req {
		s.recordMinNotPublishedLocked(latestVersion)
		return Decision{State: s.state}
	}
	if s.state.TargetVersion != latestVersion {
		s.state.FailureCount = 0
		s.state.NextAttemptAt = ""
	}
	s.state.State = StateAvailable
	s.state.CurrentVersion = currentVersion
	s.state.TargetVersion = latestVersion
	s.state.ErrorCode = ""
	plan := &Plan{
		TargetVersion:   latestVersion,
		TargetRelease:   latestRelease,
		RequiredRelease: req,
		Mandatory:       mandatory,
	}
	return Decision{Plan: plan, State: s.state}
}

func (s *Scheduler) resetIdleLocked(currentVersion string) {
	s.state.State = StateIdle
	s.state.CurrentVersion = currentVersion
	s.state.TargetVersion = ""
	s.state.ErrorCode = ""
	s.state.FailureCount = 0
	s.state.NextAttemptAt = ""
}

func (s *Scheduler) recordMinNotPublishedLocked(latestVersion string) {
	now := s.now().UTC()
	if s.state.TargetVersion != latestVersion {
		s.state.FailureCount = 0
		s.state.TargetVersion = latestVersion
	}
	s.state.FailureCount++
	s.state.State = StateBackoff
	s.state.ErrorCode = ErrCodeMinimumNotPublished
	s.state.LastAttemptAt = now.Format(time.RFC3339)
	s.state.NextAttemptAt = now.Add(BackoffDelay(s.state.FailureCount, s.jitter())).Format(time.RFC3339)
}
