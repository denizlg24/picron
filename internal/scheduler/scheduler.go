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

type Scheduler struct {
	cron    *cron.Cron
	store   *store.Store
	entries map[string]cron.EntryID
	client  *http.Client
	mu      sync.Mutex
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
}

func (sc *Scheduler) Stop() {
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

func (sc *Scheduler) execute(j models.Job) {
	start := time.Now()
	exec := &models.Execution{
		JobID:     j.ID,
		StartedAt: start,
	}

	timeout := time.Duration(j.Timeout) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var bodyReader io.Reader
	if j.Body != "" {
		bodyReader = strings.NewReader(j.Body)
	}

	req, err := http.NewRequestWithContext(ctx, j.Method, j.URL, bodyReader)
	if err != nil {
		exec.Error = err.Error()
		sc.store.LogExecution(exec)
		return
	}

	for k, v := range j.Headers {
		req.Header.Set(k, v)
	}

	resp, err := sc.client.Do(req)
	exec.Duration = time.Since(start).Milliseconds()

	if err != nil {
		exec.Error = err.Error()
		sc.store.LogExecution(exec)
		log.Printf("job %s failed: %v", j.Name, err)
		return
	}
	defer resp.Body.Close()

	exec.Status = resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	exec.Response = string(body)

	if resp.StatusCode >= 400 {
		exec.Error = resp.Status
		log.Printf("job %s returned %d", j.Name, resp.StatusCode)
	}

	sc.store.LogExecution(exec)
}
