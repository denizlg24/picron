package scheduler_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"picron/internal/models"
	"picron/internal/scheduler"
)

type gate struct {
	srv      *httptest.Server
	release  chan struct{}
	once     sync.Once
	inFlight atomic.Int32
	total    atomic.Int32
}

// newGate is a target that holds every request until open is called.
func newGate(t *testing.T) *gate {
	t.Helper()
	return newGateHolding(t, 10*time.Second)
}

func newGateHolding(t *testing.T, hold time.Duration) *gate {
	t.Helper()
	g := &gate{release: make(chan struct{})}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.total.Add(1)
		g.inFlight.Add(1)
		defer g.inFlight.Add(-1)
		select {
		case <-g.release:
		case <-time.After(hold):
		}
		_, _ = w.Write([]byte("done"))
	}))
	t.Cleanup(g.srv.Close)
	t.Cleanup(g.open)
	return g
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForWithin(t, 5*time.Second, what, cond)
}

func waitForWithin(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func countOutcome(rows []models.Execution, outcome, trigger string) int {
	n := 0
	for _, r := range rows {
		if r.Outcome == outcome && (trigger == "" || r.Trigger == trigger) {
			n++
		}
	}
	return n
}

func (h *harness) gatedJob(t *testing.T, g *gate, concurrency, expression string) models.Job {
	t.Helper()
	j := &models.Job{
		Name: "gated", Expression: expression, URL: g.srv.URL, Method: http.MethodGet,
		Enabled: true, Timeout: 150, Timezone: "UTC", Concurrency: concurrency,
	}
	if err := h.st.CreateJob(j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return *j
}

func startScheduler(t *testing.T, h *harness) *scheduler.Scheduler {
	t.Helper()
	sc := scheduler.New(h.st, h.runner)
	sc.Start()
	t.Cleanup(sc.Stop)
	return sc
}

func TestManualTriggerWhileRunningIsSkippedUnderSkip(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	g := newGate(t)
	sc := startScheduler(t, h)
	j := h.gatedJob(t, g, models.ConcurrencySkip, "0 0 1 1 *")

	if !sc.Trigger(j) {
		t.Fatal("first Trigger reported skipped, want started")
	}
	waitFor(t, "first run to reach the target", func() bool { return g.inFlight.Load() == 1 })
	if sc.Trigger(j) {
		t.Fatal("second Trigger while running reported started, want skipped")
	}
	waitFor(t, "a skipped row", func() bool { return countOutcome(h.rec.all(), models.OutcomeSkipped, models.TriggerManual) == 1 })
	if got := g.total.Load(); got != 1 {
		t.Fatalf("target received %d requests, want 1", got)
	}

	g.open()
	waitFor(t, "the first run to finish", func() bool { return countOutcome(h.rec.all(), models.OutcomeSuccess, "") == 1 })
	if !sc.Trigger(j) {
		t.Fatal("Trigger after the run finished reported skipped, want started")
	}
	waitFor(t, "the third trigger to run", func() bool { return g.total.Load() == 2 })
}

func TestOverlappingTriggersBothRunUnderAllow(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	g := newGate(t)
	sc := startScheduler(t, h)
	j := h.gatedJob(t, g, models.ConcurrencyAllow, "0 0 1 1 *")

	if !sc.Trigger(j) || !sc.Trigger(j) {
		t.Fatal("Trigger under allow reported skipped")
	}
	waitFor(t, "two concurrent runs", func() bool { return g.inFlight.Load() == 2 })
	g.open()
	waitFor(t, "both runs to finish", func() bool { return countOutcome(h.rec.all(), models.OutcomeSuccess, "") == 2 })
	if n := countOutcome(h.rec.all(), models.OutcomeSkipped, ""); n != 0 {
		t.Fatalf("recorded %d skipped rows under allow, want 0", n)
	}
}

// The scheduler fires at most once per wall-clock minute, so a held run needs
// a second minute boundary to see a skipped tick: up to two minutes of wall time.
func TestScheduledTickWhileRunningIsSkippedUnderSkip(t *testing.T) {
	if os.Getenv("PICRON_SLOW_TESTS") == "" {
		t.Skip("set PICRON_SLOW_TESTS=1 to wait for two real minute ticks")
	}
	h := newHarness(t, staticTokens{"t"})
	g := newGateHolding(t, 150*time.Second)
	sc := startScheduler(t, h)
	j := h.gatedJob(t, g, models.ConcurrencySkip, "* * * * *")
	if err := sc.Add(j); err != nil {
		t.Fatalf("Add: %v", err)
	}
	waitForWithin(t, 70*time.Second, "the first scheduled tick", func() bool { return g.inFlight.Load() == 1 })
	waitForWithin(t, 70*time.Second, "the next tick to be skipped", func() bool {
		return countOutcome(h.rec.all(), models.OutcomeSkipped, models.TriggerSchedule) >= 1
	})
	if got := g.total.Load(); got != 1 {
		t.Fatalf("target received %d requests while the first run was held, want 1", got)
	}
}

func TestStopWaitsForAnInFlightManualRun(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	g := newGate(t)
	sc := scheduler.New(h.st, h.runner)
	sc.Start()
	j := h.gatedJob(t, g, models.ConcurrencyAllow, "0 0 1 1 *")

	if !sc.Trigger(j) {
		t.Fatal("Trigger reported skipped")
	}
	waitFor(t, "the run to reach the target", func() bool { return g.inFlight.Load() == 1 })

	stopped := make(chan struct{})
	go func() {
		sc.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a manual run was still in flight")
	case <-time.After(300 * time.Millisecond):
	}

	g.open()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the run finished")
	}
	if n := countOutcome(h.rec.all(), models.OutcomeSuccess, models.TriggerManual); n != 1 {
		t.Fatalf("after Stop returned, %d success rows were recorded, want 1", n)
	}
}

// ---- DST -----------------------------------------------------------------

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%s): %v", name, err)
	}
	return loc
}

func wall(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04")
}

func TestDSTGapsReportsTheRepeatedFireAtFallBack(t *testing.T) {
	lisbon := mustZone(t, "Europe/Lisbon")
	// 2026-10-25 02:00 WEST falls back to 01:00 WET, so 01:30 happens twice.
	got := scheduler.DSTGaps("30 1 * * *", "Europe/Lisbon", time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), 10)
	if len(got) != 1 {
		t.Fatalf("DSTGaps = %+v, want exactly one anomaly", got)
	}
	if got[0].Kind != scheduler.DSTDoubled {
		t.Errorf("Kind = %q, want %q", got[0].Kind, scheduler.DSTDoubled)
	}
	if w := wall(got[0].At, lisbon); w != "2026-10-25 01:30" {
		t.Errorf("At = %s in Lisbon, want 2026-10-25 01:30", w)
	}
}

func TestDSTGapsReportsTheSkippedFireAtSpringForward(t *testing.T) {
	lisbon := mustZone(t, "Europe/Lisbon")
	// 2026-03-29 01:00 WET jumps to 02:00 WEST, so 01:30 never happens.
	got := scheduler.DSTGaps("30 1 * * *", "Europe/Lisbon", time.Date(2026, 3, 25, 0, 0, 0, 0, time.UTC), 10)
	if len(got) != 1 {
		t.Fatalf("DSTGaps = %+v, want exactly one anomaly", got)
	}
	if got[0].Kind != scheduler.DSTSkipped {
		t.Errorf("Kind = %q, want %q", got[0].Kind, scheduler.DSTSkipped)
	}
	// A nonexistent wall time has no canonical instant; accept either normalisation.
	if w := wall(got[0].At, lisbon); w != "2026-03-29 01:30" && w != "2026-03-29 02:30" && w != "2026-03-29 00:30" {
		t.Errorf("At = %s in Lisbon, want the skipped 2026-03-29 01:30", w)
	}
}

func TestDSTGapsIsEmptyAwayFromTheChangedHour(t *testing.T) {
	for _, from := range []time.Time{
		time.Date(2026, 3, 25, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
	} {
		if got := scheduler.DSTGaps("30 3 * * *", "Europe/Lisbon", from, 10); len(got) != 0 {
			t.Errorf("DSTGaps(30 3 * * *, Lisbon, %v) = %+v, want none", from, got)
		}
		if got := scheduler.DSTGaps("30 1 * * *", "UTC", from, 10); len(got) != 0 {
			t.Errorf("DSTGaps(30 1 * * *, UTC, %v) = %+v, want none", from, got)
		}
	}
}

func TestDSTGapsCountsEveryFireInTheChangedHour(t *testing.T) {
	fall := scheduler.DSTGaps("*/15 * * * *", "Europe/Lisbon", time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC), 3)
	if len(fall) != 4 {
		t.Errorf("fall-back anomalies for */15 = %d (%+v), want 4 (01:00, 01:15, 01:30, 01:45)", len(fall), fall)
	}
	for _, a := range fall {
		if a.Kind != scheduler.DSTDoubled {
			t.Errorf("fall-back anomaly kind %q, want doubled", a.Kind)
		}
	}
	spring := scheduler.DSTGaps("*/15 * * * *", "Europe/Lisbon", time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC), 3)
	if len(spring) != 4 {
		t.Errorf("spring-forward anomalies for */15 = %d (%+v), want 4", len(spring), spring)
	}
	for _, a := range spring {
		if a.Kind != scheduler.DSTSkipped {
			t.Errorf("spring-forward anomaly kind %q, want skipped", a.Kind)
		}
	}
}

func TestDSTGapsFollowsTheJobsZone(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	// 2026-11-01 02:00 EDT falls back to 01:00 EST.
	fall := scheduler.DSTGaps("30 1 * * *", "America/New_York", time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), 7)
	if len(fall) != 1 || fall[0].Kind != scheduler.DSTDoubled || wall(fall[0].At, ny) != "2026-11-01 01:30" {
		t.Errorf("New York fall-back = %+v, want one doubled 2026-11-01 01:30", fall)
	}
	// 2026-03-08 02:00 EST jumps to 03:00 EDT.
	spring := scheduler.DSTGaps("30 2 * * *", "America/New_York", time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC), 7)
	if len(spring) != 1 || spring[0].Kind != scheduler.DSTSkipped {
		t.Errorf("New York spring-forward = %+v, want one skipped", spring)
	}
	// The Lisbon change week is quiet in New York.
	if got := scheduler.DSTGaps("30 1 * * *", "America/New_York", time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), 7); len(got) != 0 {
		t.Errorf("New York during Lisbon's change = %+v, want none", got)
	}
}

func TestWallMinuteIsTheSameForTheRepeatedHour(t *testing.T) {
	lisbon := mustZone(t, "Europe/Lisbon")
	first := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(lisbon)  // 01:30 WEST
	second := time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC).In(lisbon) // 01:30 WET
	if scheduler.WallMinute(first) != scheduler.WallMinute(second) {
		t.Fatalf("WallMinute differs across the repeated hour: %q vs %q", scheduler.WallMinute(first), scheduler.WallMinute(second))
	}
	next := time.Date(2026, 10, 25, 1, 31, 0, 0, time.UTC).In(lisbon)
	if scheduler.WallMinute(next) == scheduler.WallMinute(second) {
		t.Fatalf("WallMinute is the same one minute apart: %q", scheduler.WallMinute(next))
	}
	if scheduler.WallMinute(first.UTC()) == scheduler.WallMinute(second.UTC()) {
		t.Fatalf("WallMinute equal for two different UTC minutes")
	}
}
