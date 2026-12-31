package selfupdate

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clientdist"
)

func testSchedulerInstall(t *testing.T) (Installation, string) {
	t.Helper()
	platform, _, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return Installation{
		Schema:     1,
		Source:     SourceOSSHTTPS,
		BaseURL:    "https://cdn.example.com/cli",
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		AutoUpdate: true,
	}, platform
}

func TestSchedulerSuppressesRejectedVersionAndAllowsNewer(t *testing.T) {
	inst, platform := testSchedulerInstall(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(State{
		Schema:          stateSchema,
		State:           StateBackoff,
		CurrentVersion:  "2.0.0",
		TargetVersion:   "2.0.1",
		RejectedVersion: "2.0.1",
		FailureCount:    1,
		ErrorCode:       ErrCodeRestartFailed,
		NextAttemptAt:   now.Add(-time.Second).Format(time.RFC3339),
	}, func() time.Time { return now }, func() float64 { return 0 })

	rel201 := makeRelease(t, inst.BaseURL, "2.0.1", []byte("bin201"), platform)
	dec, ran := sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel201, nil
	})
	if !ran || dec.Plan != nil {
		t.Fatalf("rejected version 2.0.1 was not suppressed: ran=%t dec=%+v", ran, dec)
	}
	if dec.State.State != StateIdle || dec.State.RejectedVersion != "2.0.1" {
		t.Fatalf("unexpected state after periodic rejection suppression: %+v", dec.State)
	}

	// Candidate older than RejectedVersion must also remain suppressed.
	rel201Snap := makeRelease(t, inst.BaseURL, "2.0.1-SNAPSHOT.9", []byte("snap201"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel201Snap, nil
	})
	if !ran || dec.Plan != nil || dec.State.RejectedVersion != "2.0.1" {
		t.Fatalf("version <= rejected must remain suppressed: ran=%t dec=%+v", ran, dec)
	}

	// Strictly newer version (> RejectedVersion) must be planned immediately.
	rel202 := makeRelease(t, inst.BaseURL, "2.0.2", []byte("bin202"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel202, nil
	})
	if !ran || dec.Plan == nil || dec.Plan.TargetVersion != "2.0.2" || dec.Plan.Mandatory {
		t.Fatalf("strictly newer version 2.0.2 was not planned: ran=%t dec=%+v", ran, dec)
	}

	// Successful update clears RejectedVersion and resets FailureCount.
	st := sched.RecordSuccess("2.0.2")
	if st.State != StateHealthy || st.RejectedVersion != "" || st.FailureCount != 0 || st.CurrentVersion != "2.0.2" {
		t.Fatalf("RecordSuccess did not clear rejection state: %+v", st)
	}
}

func TestSchedulerSuppressesRejectedVersionUnderMandatoryFloor(t *testing.T) {
	inst, platform := testSchedulerInstall(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(State{
		Schema:          stateSchema,
		State:           StateBackoff,
		CurrentVersion:  "2.0.0",
		TargetVersion:   "2.0.1",
		RejectedVersion: "2.0.1",
		RequiredRelease: "2000000000001",
		FailureCount:    1,
		ErrorCode:       ErrCodeRestartFailed,
		NextAttemptAt:   now.Add(-time.Second).Format(time.RFC3339),
	}, func() time.Time { return now }, func() float64 { return 0 })

	rel201 := makeRelease(t, inst.BaseURL, "2.0.1", []byte("bin201"), platform)
	dec, ran := sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel201, nil
	})
	if !ran || dec.Plan != nil {
		t.Fatalf("mandatory rejected version 2.0.1 must not loop: ran=%t dec=%+v", ran, dec)
	}
	if dec.State.State != StateBackoff || dec.State.RejectedVersion != "2.0.1" || dec.State.NextAttemptAt == "" {
		t.Fatalf("mandatory rejection suppression should back off cleanly: %+v", dec.State)
	}

	// Immediately retrying before backoff elapses is throttled.
	if _, ranAgain := sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		t.Fatal("fetch should not run during mandatory rejection backoff")
		return clientdist.ResolvedRelease{}, nil
	}); ranAgain {
		t.Fatal("Check ran while still in backoff")
	}

	// Once backoff elapses and a strictly newer release is published, mandatory upgrade proceeds.
	now = now.Add(5 * time.Minute)
	rel202 := makeRelease(t, inst.BaseURL, "2.0.2", []byte("bin202"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel202, nil
	})
	if !ran || dec.Plan == nil || !dec.Plan.Mandatory || dec.Plan.TargetVersion != "2.0.2" {
		t.Fatalf("mandatory upgrade to 2.0.2 not planned: ran=%t dec=%+v", ran, dec)
	}
}

func TestSchedulerClearsRejectedVersionOnManualInstall(t *testing.T) {
	inst, platform := testSchedulerInstall(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	rel201 := makeRelease(t, inst.BaseURL, "2.0.1", []byte("bin201"), platform)

	// User manually installed a different version (1.9.9) while 2.0.1 was previously rejected on 2.0.0.
	sched := NewScheduler(State{
		Schema:          stateSchema,
		State:           StateBackoff,
		CurrentVersion:  "2.0.0",
		TargetVersion:   "2.0.1",
		RejectedVersion: "2.0.1",
		FailureCount:    2,
		ErrorCode:       ErrCodeRestartFailed,
		NextAttemptAt:   now.Add(time.Hour).Format(time.RFC3339),
	}, func() time.Time { return now }, func() float64 { return 0 })

	dec, ran := sched.Check(t.Context(), inst, "1.9.9", 1_000_009_000_009, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel201, nil
	})
	if !ran || dec.Plan == nil || dec.Plan.TargetVersion != "2.0.1" || dec.State.RejectedVersion != "" {
		t.Fatalf("manual install of different version did not clear rejection: ran=%t dec=%+v", ran, dec)
	}

	// Running RejectedVersion itself with unset CurrentVersion also clears RejectedVersion.
	sched2 := NewScheduler(State{
		Schema:          stateSchema,
		State:           StateIdle,
		RejectedVersion: "2.0.1",
	}, func() time.Time { return now }, func() float64 { return 0 })
	dec, ran = sched2.Check(t.Context(), inst, "2.0.1", 2_000_000_000_001, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel201, nil
	})
	if !ran || dec.Plan != nil || dec.State.RejectedVersion != "" {
		t.Fatalf("running rejected version directly did not clear RejectedVersion: ran=%t dec=%+v", ran, dec)
	}
}

func TestSchedulerSnapshotZeroReleaseCannotSatisfyMandatoryFloor(t *testing.T) {
	inst, platform := testSchedulerInstall(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(State{Schema: stateSchema, State: StateIdle}, func() time.Time { return now }, func() float64 { return 0 })
	sched.RecordRequired(2_000_000_000_001)

	// Snapshot has higher SemVer core (3.0.0-SNAPSHOT.1) but ClientRelease == 0, so it cannot satisfy minRelease > 0.
	relSnap := makeRelease(t, inst.BaseURL, "3.0.0-SNAPSHOT.1", []byte("snap300"), platform)
	dec, ran := sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return relSnap, nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateBackoff || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("snapshot release=0 must not satisfy positive mandatory floor: ran=%t dec=%+v", ran, dec)
	}

	// Running a snapshot with release == 0 cannot clear positive required floor either.
	if st := sched.RecordSuccess("3.0.0-SNAPSHOT.1"); st.RequiredRelease != "2000000000001" {
		t.Fatalf("snapshot RecordSuccess cleared positive required floor: %+v", st)
	}

	// A stable release meeting the positive floor does satisfy it.
	now = now.Add(5 * time.Minute)
	relStable := makeRelease(t, inst.BaseURL, "2.0.1", []byte("bin201"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return relStable, nil
	})
	if !ran || dec.Plan == nil || !dec.Plan.Mandatory || dec.Plan.TargetVersion != "2.0.1" {
		t.Fatalf("stable release meeting floor was not planned: ran=%t dec=%+v", ran, dec)
	}
}
