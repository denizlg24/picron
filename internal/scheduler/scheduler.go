package scheduler

import (
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"picron/internal/models"
	"picron/internal/store"
)

const maxResponseBody = 1024

type httpTask struct {
	URL     string
	Method  string
	Headers map[string]string
	Body    string
	Timeout int
}

type httpResult struct {
	Status   int
	Response string
	Error    string
	Duration int64
}

type Scheduler struct {
	cron       *cron.Cron
	store      *store.Store
	entries    map[string]cron.EntryID
	client     *http.Client
	mu         sync.Mutex
	dispatchCh chan struct{}
}

func New(s *store.Store) *Scheduler {
	return &Scheduler{
		cron:  cron.New(),
		store: s,
		entries: make(map[string]cron.EntryID),
		client: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        10,
				IdleConnTimeout:     30 * time.Second,
				DisableKeepAlives:   false,
				MaxConnsPerHost:     5,
			},
		},
		dispatchCh: make(chan struct{}),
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
	sc.stopDispatcher()
	ctx := sc.cron.Stop()
	<-ctx.Done()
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

func (sc *Scheduler) Add(j models.Job) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	if old, ok := sc.entries[j.ID]; ok {
		sc.cron.Remove(old)
	}

	entryID, err := sc.cron.AddFunc(j.Expression, func() {
		sc.execute(j)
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

func (sc *Scheduler) Trigger(j models.Job) {
	go sc.execute(j)
}

func (sc *Scheduler) doHTTP(task httpTask) httpResult {
	start := time.Now()

	timeout := time.Duration(task.Timeout) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var bodyReader io.Reader
	if task.Body != "" {
		bodyReader = strings.NewReader(task.Body)
	}

	req, err := http.NewRequestWithContext(ctx, task.Method, task.URL, bodyReader)
	if err != nil {
		return httpResult{Error: err.Error(), Duration: time.Since(start).Milliseconds()}
	}

	for k, v := range task.Headers {
		req.Header.Set(k, v)
	}

	resp, err := sc.client.Do(req)
	duration := time.Since(start).Milliseconds()

	if err != nil {
		return httpResult{Error: err.Error(), Duration: duration}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	result := httpResult{
		Status:   resp.StatusCode,
		Response: string(body),
		Duration: duration,
	}
	if resp.StatusCode >= 400 {
		result.Error = resp.Status
	}
	return result
}

func (sc *Scheduler) execute(j models.Job) {
	start := time.Now()

	result := sc.doHTTP(httpTask{
		URL:     j.URL,
		Method:  j.Method,
		Headers: j.Headers,
		Body:    j.Body,
		Timeout: j.Timeout,
	})

	exec := &models.Execution{
		JobID:     j.ID,
		StartedAt: start,
		Status:    result.Status,
		Duration:  result.Duration,
		Response:  result.Response,
		Error:     result.Error,
	}

	if result.Error != "" && result.Status == 0 {
		log.Printf("job %s failed: %s", j.Name, result.Error)
	} else if result.Status >= 400 {
		log.Printf("job %s returned %d", j.Name, result.Status)
	}

	sc.store.LogExecution(exec)
}

func (sc *Scheduler) executeScheduled(j models.ScheduledJob) {
	if err := sc.store.MarkScheduledJobRunning(j.ID); err != nil {
		return
	}

	result := sc.doHTTP(httpTask{
		URL:     j.URL,
		Method:  j.Method,
		Headers: j.Headers,
		Body:    j.Body,
		Timeout: j.Timeout,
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
		go sc.executeScheduled(j)
	}
}

func (sc *Scheduler) stopDispatcher() {
	close(sc.dispatchCh)
}
