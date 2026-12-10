package scheduler_test

import (
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"picron/internal/scheduler"
)

func TestBackoffFirstRetryWaitsBase(t *testing.T) {
	if got := scheduler.Backoff(1500, 1); got != 1500*time.Millisecond {
		t.Fatalf("Backoff(1500, 1) = %v, want 1.5s", got)
	}
}

func TestBackoffDoublesEachRetry(t *testing.T) {
	cases := []struct {
		n    int
		want time.Duration
	}{
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
	}
	for _, c := range cases {
		if got := scheduler.Backoff(1000, c.n); got != c.want {
			t.Errorf("Backoff(1000, %d) = %v, want %v", c.n, got, c.want)
		}
	}
}

func TestBackoffIsCappedAtTenMinutes(t *testing.T) {
	limit := 10 * time.Minute
	cases := []struct {
		base, n int
		want    time.Duration
	}{
		{400_000, 1, 400 * time.Second},
		{400_000, 2, limit},
		{600_000, 1, limit},
		{900_000, 1, limit},
		{1000, 40, limit},
		{1000, 70, limit},
	}
	for _, c := range cases {
		if got := scheduler.Backoff(c.base, c.n); got != c.want {
			t.Errorf("Backoff(%d, %d) = %v, want %v", c.base, c.n, got, c.want)
		}
	}
}

func TestBackoffWithZeroBaseIsZero(t *testing.T) {
	if got := scheduler.Backoff(0, 3); got != 0 {
		t.Fatalf("Backoff(0, 3) = %v, want 0", got)
	}
}

func TestValidateScheduleAcceptsValidExpressionAndZone(t *testing.T) {
	cases := [][2]string{
		{"* * * * *", "UTC"},
		{"*/5 * * * *", "Europe/Lisbon"},
		{"0 9 * * 1", "America/New_York"},
	}
	for _, c := range cases {
		if err := scheduler.ValidateSchedule(c[0], c[1]); err != nil {
			t.Errorf("ValidateSchedule(%q, %q) = %v, want nil", c[0], c[1], err)
		}
	}
}

func TestValidateScheduleRejectsInvalidExpression(t *testing.T) {
	for _, expr := range []string{"", "not cron", "61 * * * *", "* 25 * * *", "* * * *"} {
		if err := scheduler.ValidateSchedule(expr, "UTC"); err == nil {
			t.Errorf("ValidateSchedule(%q, UTC) = nil, want error", expr)
		}
	}
}

func TestValidateScheduleRejectsInvalidZone(t *testing.T) {
	for _, zone := range []string{"Mars/Olympus_Mons", "Not A Zone", "UTC+99"} {
		if err := scheduler.ValidateSchedule("0 9 * * *", zone); err == nil {
			t.Errorf("ValidateSchedule(0 9 * * *, %q) = nil, want error", zone)
		}
	}
}

func TestCronSpecEvaluatesInTheJobsZone(t *testing.T) {
	from := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		zone string
		want time.Time
	}{
		// 09:00 in July: Lisbon is UTC+1, New York UTC-4, Tokyo UTC+9 (so 00:00 UTC on Jul 1 is already 09:00 Tokyo; next is Jul 2).
		{"UTC", time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)},
		{"Europe/Lisbon", time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)},
		{"America/New_York", time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC)},
		{"Asia/Tokyo", time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		spec := scheduler.CronSpec("0 9 * * *", c.zone)
		sched, err := cron.ParseStandard(spec)
		if err != nil {
			t.Fatalf("CronSpec(0 9 * * *, %q) = %q does not parse: %v", c.zone, spec, err)
		}
		if got := sched.Next(from).UTC(); !got.Equal(c.want) {
			t.Errorf("zone %s: next after %v = %v, want %v", c.zone, from, got, c.want)
		}
	}
}

func TestCronSpecWinterOffsetDiffersFromSummer(t *testing.T) {
	from := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	spec := scheduler.CronSpec("0 9 * * *", "America/New_York")
	sched, err := cron.ParseStandard(spec)
	if err != nil {
		t.Fatalf("parse %q: %v", spec, err)
	}
	want := time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC)
	if got := sched.Next(from).UTC(); !got.Equal(want) {
		t.Fatalf("next = %v, want %v (EST is UTC-5)", got, want)
	}
}
