package scheduler

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"picron/internal/models"
	"picron/internal/store"
)

type Scheduler struct {
	cron       *cron.Cron
	store      *store.Store
	runner     *Runner
	entries    map[string]cron.EntryID
	mu         sync.Mutex
	dispatchCh chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	runMu    sync.Mutex
	running  map[string]bool
	lastWall map[string]string
	closed   bool
	wg       sync.WaitGroup
}

const shutdownGrace = 30 * time.Second

func New(s *store.Store, runner *Runner) *Scheduler {
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		cron:       cron.New(),
		store:      s,
		runner:     runner,
		entries:    make(map[string]cron.EntryID),
		dispatchCh: make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		running:    make(map[string]bool),
		lastWall:   make(map[string]string),
	}
}

func (sc *Scheduler) Start() {
	sc.cron.Start()
	// Prune old executions daily
	sc.cron.AddFunc("0 3 * * *", func() {
		if n, err := sc.store.PruneExecutions(7 * 24 * time.Hour); err == nil && n > 0 {
			log.Printf("pruned %d old executions", n)
		}
	})
	sc.startDispatcher()
}

func (sc *Scheduler) Stop() {
	sc.runMu.Lock()
	sc.closed = true
	sc.runMu.Unlock()
	sc.stopDispatcher()
	sc.cron.Stop()

	done := make(chan struct{})
	go func() {
		sc.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		log.Printf("shutdown: runs still active after %s, cancelling", shutdownGrace)
		sc.cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	sc.cancel()
}

// track registers a run goroutine; false once Stop has begun.
func (sc *Scheduler) track() bool {
	sc.runMu.Lock()
	defer sc.runMu.Unlock()
	if sc.closed {
		return false
	}
	sc.wg.Add(1)
	return true
}

func (sc *Scheduler) LoadJobs() error {
	jobs, err := sc.store.ListJobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.Enabled {
			if err := sc.Add(j); err != nil {
				log.Printf("failed to schedule job %s (%s): %v", j.Name, j.ID, err)
			}
		}
	}
	log.Printf("loaded %d jobs", len(jobs))
	return nil
}

// CronSpec prefixes the expression with its time zone unless it already names one.
func CronSpec(expression, timezone string) string {
	if strings.HasPrefix(expression, "CRON_TZ=") || strings.HasPrefix(expression, "TZ=") {
		return expression
	}
	if timezone == "" {
		timezone = models.DefaultTimezone
	}
	return "CRON_TZ=" + timezone + " " + expression
}

// ValidateSchedule checks the expression and zone without scheduling anything.
func ValidateSchedule(expression, timezone string) error {
	if _, err := time.LoadLocation(timezone); err != nil {
		return fmt.Errorf("unknown timezone %q", timezone)
	}
	_, err := cron.ParseStandard(CronSpec(expression, timezone))
	return err
}

func (sc *Scheduler) Add(j models.Job) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	if old, ok := sc.entries[j.ID]; ok {
		sc.cron.Remove(old)
		delete(sc.entries, j.ID)
	}

	entryID, err := sc.cron.AddFunc(CronSpec(j.Expression, j.Timezone), func() {
		sc.tick(j)
	})
	if err != nil {
		return err
	}
	sc.entries[j.ID] = entryID
	return nil
}

func (sc *Scheduler) Remove(jobID string) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if id, ok := sc.entries[jobID]; ok {
		sc.cron.Remove(id)
		delete(sc.entries, jobID)
	}
	sc.runMu.Lock()
	delete(sc.lastWall, jobID)
	sc.runMu.Unlock()
}

func (sc *Scheduler) NextRun(jobID string) *time.Time {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if id, ok := sc.entries[jobID]; ok {
		entry := sc.cron.Entry(id)
		if !entry.Next.IsZero() {
			t := entry.Next
			return &t
		}
	}
	return nil
}

// begin takes the job's run slot. Under concurrency "skip" a held slot records a skipped run and returns false.
func (sc *Scheduler) begin(j models.Job, trigger string) (release func(), ok bool) {
	if j.Concurrency != models.ConcurrencySkip {
		return func() {}, true
	}
	sc.runMu.Lock()
	if sc.running[j.ID] {
		sc.runMu.Unlock()
		sc.runner.RecordSkipped(j, trigger)
		return nil, false
	}
	sc.running[j.ID] = true
	sc.runMu.Unlock()
	return func() {
		sc.runMu.Lock()
		delete(sc.running, j.ID)
		sc.runMu.Unlock()
	}, true
}

// WallMinute names the wall-clock minute of t in its own zone; the zone's repeated hour at
// a fall-back change yields the same key twice.
func WallMinute(t time.Time) string {
	return t.Format("2006-01-02 15:04")
}

// firstOfWallMinute is false when the job already fired for this wall-clock minute in its zone.
func (sc *Scheduler) firstOfWallMinute(j models.Job) bool {
	loc, err := time.LoadLocation(j.Timezone)
	if err != nil {
		return true
	}
	key := WallMinute(sc.runner.Now().In(loc))
	sc.runMu.Lock()
	defer sc.runMu.Unlock()
	if sc.lastWall[j.ID] == key {
		return false
	}
	sc.lastWall[j.ID] = key
	return true
}

func (sc *Scheduler) tick(j models.Job) {
	if !sc.track() {
		return
	}
	defer sc.wg.Done()
	if !sc.firstOfWallMinute(j) {
		log.Printf("job %s: duplicate wall-clock minute in %s, not fired", j.Name, j.Timezone)
		return
	}
	release, ok := sc.begin(j, models.TriggerSchedule)
	if !ok {
		return
	}
	defer release()
	if lag, ok := sc.lag(j.ID); ok {
		sc.runner.Metrics.ObserveLag(j.MetricLabel(), lag.Seconds())
	}
	sc.runner.Run(sc.ctx, j, models.TriggerSchedule)
}

func (sc *Scheduler) lag(jobID string) (time.Duration, bool) {
	sc.mu.Lock()
	id, ok := sc.entries[jobID]
	sc.mu.Unlock()
	if !ok {
		return 0, false
	}
	prev := sc.cron.Entry(id).Prev
	if prev.IsZero() {
		return 0, false
	}
	return sc.runner.Now().Sub(prev), true
}

// Trigger starts a run now and returns false when concurrency "skip" dropped it.
func (sc *Scheduler) Trigger(j models.Job) bool {
	if !sc.track() {
		return false
	}
	release, ok := sc.begin(j, models.TriggerManual)
	if !ok {
		sc.wg.Done()
		return false
	}
	go func() {
		defer sc.wg.Done()
		defer release()
		sc.runner.Run(sc.ctx, j, models.TriggerManual)
	}()
	return true
}

func (sc *Scheduler) executeScheduled(j models.ScheduledJob) {
	if err := sc.store.MarkScheduledJobRunning(j.ID); err != nil {
		return
	}

	result := sc.runner.fire(sc.ctx, httpTask{
		URL:         j.URL,
		Method:      j.Method,
		Headers:     j.Headers,
		Body:        j.Body,
		Timeout:     time.Duration(j.Timeout) * time.Second,
		MaxResponse: legacyMaxResponse,
	})

	status := "completed"
	if result.Error != "" {
		status = "failed"
		log.Printf("scheduled job %s failed: %s", j.ID, result.Error)
	}

	sc.store.UpdateScheduledJobResult(j.ID, status, result.Status, result.Response, result.Error, result.Duration)
}

func (sc *Scheduler) startDispatcher() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		// Run once immediately on start
		sc.pollAndExecute()

		for {
			select {
			case <-ticker.C:
				sc.pollAndExecute()
			case <-sc.dispatchCh:
				return
			}
		}
	}()
}

func (sc *Scheduler) pollAndExecute() {
	jobs, err := sc.store.PollDueJobs()
	if err != nil {
		log.Printf("poll scheduled jobs: %v", err)
		return
	}
	for _, j := range jobs {
		if !sc.track() {
			return
		}
		go func() {
			defer sc.wg.Done()
			sc.executeScheduled(j)
		}()
	}
}

func (sc *Scheduler) stopDispatcher() {
	close(sc.dispatchCh)
}
