package schedule

import (
	"math"
	"testing"
	"time"
)

func TestScheduleNextInstant(t *testing.T) {
	for _, tc := range []struct{ cron, after, want string }{
		{"Asia/Shanghai 0 9 * * 1-5", "2026-12-25T01:00:00Z", "2026-12-28T01:00:00Z"},
		{"UTC 0 0 29 feb *", "2096-03-01T00:00:00Z", "2104-02-29T00:00:00Z"},
		{"UTC 0 0 */30 2 MON", "2027-02-01T00:00:00Z", "2038-02-01T00:00:00Z"},
		{"UTC 0 0 31 1 */7", "2027-01-31T00:00:00Z", "2038-01-31T00:00:00Z"},
		{"America/New_York 0 0 1 APR *", "2026-03-01T12:00:00Z", "2026-04-01T04:00:00Z"},
		{"UTC 0 0 1 * fri", "2026-12-24T00:00:00Z", "2026-12-25T00:00:00Z"},
		{"UTC 5/20 1,2 * JAN-DEC 7", "2026-12-27T01:25:00Z", "2026-12-27T01:45:00Z"},
		{"America/New_York 30 2 * * *", "2026-03-08T05:00:00Z", "2026-03-09T06:30:00Z"},
		{"America/New_York 30 1 * * *", "2026-11-01T05:29:59.999999999Z", "2026-11-01T05:30:00Z"},
		{"America/New_York 30 1 * * *", "2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"},
		{"Australia/Lord_Howe 40 1 * * *", "2026-04-04T14:40:00Z", "2026-04-04T15:10:00Z"},
		{"Pacific/Apia 0 0 * * *", "2011-12-29T10:00:00Z", "2011-12-30T10:00:00Z"},
	} {
		at, err := time.Parse(time.RFC3339Nano, tc.after)
		if err != nil {
			t.Fatal(err)
		}
		rule := Trigger{Cron: "CRON_TZ=" + tc.cron}
		got, err := rule.Resolve(at)
		if err != nil || got.TriggerAt.Format(time.RFC3339Nano) != tc.want || got.Cron != rule.Cron {
			t.Errorf("%s after %v: got %+v (%v), want %s", tc.cron, at, got, err, tc.want)
		}
	}
}

func TestScheduleRejectsInvalidRules(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, cron := range []string{
		"0 1 * * *", "CRON_TZ= * * * * *", "CRON_TZ=Local * * * * *", "CRON_TZ=Unknown/X * * * * *", "CRON_TZ=./UTC * * * * *",
		"CRON_TZ=UTC 0 0 31 FEB *", "CRON_TZ=UTC 0-60 * * * *", "CRON_TZ=UTC 1/0 * * * *",
		"CRON_TZ=UTC 0 0 * * FRI-MON", "CRON_TZ=UTC 2,,3 0 * * *", "CRON_TZ=UTC * * * * * *",
	} {
		trigger := Trigger{Cron: cron}
		if _, err := trigger.Resolve(now); err == nil {
			t.Errorf("accepted %q", cron)
		}
	}
	for _, trigger := range []Trigger{
		{},
		{At: "2026-02-01T10:00:00"},
		{At: "2027-01-01T09:00:00+00:60"},
		{At: "2027-01-01T09:00:00-24:00"},
		{At: "2027-01-01T09:00:00.0000010001Z"},
		{At: "2027-01-01T9:00:00Z"},
		{At: "2026-01-01T00:00:00Z"},
		{DelaySeconds: new(int64(0))},
		{DelaySeconds: new(int64(-1))},
		{DelaySeconds: new(int64(math.MaxInt64))},
		{DelaySeconds: new(int64(5)), Cron: "CRON_TZ=UTC * * * * *"},
	} {
		if _, err := trigger.Resolve(now); err == nil {
			t.Errorf("accepted %+v", trigger)
		}
	}
}

func TestSchedulePauseRescheduleAndResume(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	original := now.Add(-time.Hour)
	item := ScheduleTime{At: original, TriggerAt: original}
	edit := func(rule *Trigger, enabled *bool) {
		t.Helper()
		var err error
		item, err = item.Change(now, rule, enabled)
		if err != nil {
			t.Fatal(err)
		}
	}
	edit(nil, nil)
	if !item.TriggerAt.Before(now) {
		t.Fatal("editing moved the overdue trigger")
	}
	edit(nil, new(false))
	if !item.TriggerAt.IsZero() || item.At != original {
		t.Fatal("paused one-shot lost the original rule")
	}
	edit(nil, new(true))
	if !item.TriggerAt.Equal(now) || item.At != original {
		t.Fatal("overdue one-shot not immediately eligible")
	}
	edit(nil, new(false))
	edit(&Trigger{Cron: "CRON_TZ=UTC 0 9 * * *"}, nil)
	if !item.TriggerAt.IsZero() || !item.At.IsZero() || item.Cron == "" {
		t.Fatal("rescheduling resumed the schedule")
	}
	now = now.Add(3*24*time.Hour + 9*time.Hour)
	edit(nil, new(true))
	if !item.TriggerAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatal("resuming cron must skip the paused interval")
	}
	edit(&Trigger{At: "2026-01-05T09:00:00.0000001+08:00"}, nil)
	if item.Cron != "" || item.TriggerAt.Format(time.RFC3339Nano) != "2026-01-05T01:00:00.000001Z" {
		t.Fatalf("wrong one-shot conversion: %+v", item)
	}
}
