package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"picron/internal/metrics"
	"picron/internal/models"
	"picron/internal/resolver"
)

const (
	legacyMaxResponse   = 1024
	resolverMaxResponse = 2048
	maxBackoff          = 10 * time.Minute
)

type Recorder interface {
	LogExecution(e *models.Execution) error
}

type Resolver interface {
	Resolve(ctx context.Context, resolverURL, trigger string, attempt int) (*resolver.Resolved, error)
}

// Runner executes one job run, retries included. Every collaborator is injectable.
type Runner struct {
	Client   resolver.Doer
	Resolver Resolver
	Recorder Recorder
	Metrics  *metrics.Registry
	Now      func() time.Time
	Sleep    func(ctx context.Context, d time.Duration) error
}

func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:    10,
			IdleConnTimeout: 30 * time.Second,
			MaxConnsPerHost: 5,
		},
	}
}

func SleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func NewRunner(client resolver.Doer, res Resolver, rec Recorder, m *metrics.Registry) *Runner {
	return &Runner{Client: client, Resolver: res, Recorder: rec, Metrics: m, Now: time.Now, Sleep: SleepContext}
}

type httpTask struct {
	URL         string
	Method      string
	Headers     map[string]string
	Body        string
	Timeout     time.Duration
	MaxResponse int
	// Redact keeps the request URL out of error text; set for resolved requests.
	Redact bool
}

type httpResult struct {
	Status   int
	Response string
	Error    string
	Duration int64
}

type attemptResult struct {
	httpResult
	Outcome   string
	Permanent bool
}

func newRunID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Backoff is the wait before retry number n (1-based): base, then doubling, capped.
func Backoff(baseMs, n int) time.Duration {
	if baseMs <= 0 || n < 1 {
		return 0
	}
	d := time.Duration(baseMs) * time.Millisecond
	for i := 1; i < n; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return min(d, maxBackoff)
}

// Run executes the job with its retry policy and returns the final outcome.
func (r *Runner) Run(ctx context.Context, j models.Job, trigger string) string {
	total := j.Retry.Attempts + 1
	var spentMs int64
	outcome := models.OutcomeFailed
	runID := newRunID()

	for n := 1; n <= total; n++ {
		started := r.Now()
		res := r.attempt(ctx, j, trigger, n)
		r.record(j, trigger, runID, n, started, res)
		spentMs += res.Duration
		outcome = res.Outcome

		if outcome == models.OutcomeSuccess || res.Permanent || n == total {
			break
		}
		if err := r.Sleep(ctx, Backoff(j.Retry.BackoffMs, n)); err != nil {
			break
		}
	}

	label := j.MetricLabel()
	r.Metrics.IncRun(label, outcome)
	r.Metrics.ObserveDuration(label, float64(spentMs)/1000)
	return outcome
}

// RecordSkipped logs a tick or trigger that was dropped because the job was still running.
func (r *Runner) RecordSkipped(j models.Job, trigger string) {
	r.Recorder.LogExecution(&models.Execution{
		JobID:     j.ID,
		StartedAt: r.Now(),
		Error:     "skipped: previous run still in progress",
		Trigger:   trigger,
		Attempt:   1,
		Outcome:   models.OutcomeSkipped,
		RunID:     newRunID(),
	})
	r.Metrics.IncRun(j.MetricLabel(), models.OutcomeSkipped)
}

func (r *Runner) record(j models.Job, trigger, runID string, attempt int, started time.Time, res attemptResult) {
	r.Recorder.LogExecution(&models.Execution{
		JobID:     j.ID,
		StartedAt: started,
		Status:    res.Status,
		Duration:  res.Duration,
		Response:  res.Response,
		Error:     res.Error,
		Attempt:   attempt,
		Trigger:   trigger,
		Outcome:   res.Outcome,
		RunID:     runID,
	})
}

func (r *Runner) attempt(ctx context.Context, j models.Job, trigger string, n int) attemptResult {
	if j.ResolverURL == "" {
		res := r.fire(ctx, httpTask{
			URL:         j.URL,
			Method:      j.Method,
			Headers:     j.Headers,
			Body:        j.Body,
			Timeout:     j.EffectiveTimeout(),
			MaxResponse: legacyMaxResponse,
		})
		if res.Error != "" && res.Status == 0 {
			log.Printf("job %s failed: %s", j.Name, res.Error)
		} else if res.Status >= 400 {
			log.Printf("job %s returned %d", j.Name, res.Status)
		}
		return attemptResult{httpResult: res, Outcome: fireOutcome(res)}
	}

	resolveStart := r.Now()
	resolved, err := r.Resolver.Resolve(ctx, j.ResolverURL, trigger, n)
	if err != nil {
		r.Metrics.IncResolveFailure(j.MetricLabel())
		log.Printf("job %s: resolve failed: %v", j.Name, err)
		permanent := false
		var rerr *resolver.Error
		if errors.As(err, &rerr) {
			permanent = rerr.Permanent
		}
		return attemptResult{
			httpResult: httpResult{Error: err.Error(), Duration: r.Now().Sub(resolveStart).Milliseconds()},
			Outcome:    models.OutcomeResolveFailed,
			Permanent:  permanent,
		}
	}

	timeout := j.EffectiveTimeout()
	if resolved.TimeoutMs > 0 {
		timeout = time.Duration(resolved.TimeoutMs) * time.Millisecond
	}
	res := r.fire(ctx, httpTask{
		URL:         resolved.URL,
		Method:      resolved.Method,
		Headers:     resolved.Headers,
		Body:        resolved.Body,
		Timeout:     timeout,
		MaxResponse: resolverMaxResponse,
		Redact:      true,
	})
	if res.Error != "" && res.Status == 0 {
		log.Printf("job %s failed: %s", j.Name, res.Error)
	} else if res.Status >= 400 {
		log.Printf("job %s returned %d", j.Name, res.Status)
	}
	return attemptResult{httpResult: res, Outcome: fireOutcome(res)}
}

func fireOutcome(res httpResult) string {
	if res.Error != "" {
		return models.OutcomeFailed
	}
	return models.OutcomeSuccess
}

func (r *Runner) fire(ctx context.Context, task httpTask) httpResult {
	start := r.Now()
	elapsed := func() int64 { return r.Now().Sub(start).Milliseconds() }

	timeout := task.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if task.Body != "" {
		bodyReader = strings.NewReader(task.Body)
	}

	req, err := http.NewRequestWithContext(ctx, task.Method, task.URL, bodyReader)
	if err != nil {
		return httpResult{Error: r.errText(err, task.Redact), Duration: elapsed()}
	}
	for k, v := range task.Headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := r.Client.Do(req)
	if err != nil {
		return httpResult{Error: r.errText(err, task.Redact), Duration: elapsed()}
	}
	defer resp.Body.Close()

	limit := task.MaxResponse
	if limit <= 0 {
		limit = legacyMaxResponse
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	result := httpResult{Status: resp.StatusCode, Response: string(body), Duration: elapsed()}
	if resp.StatusCode >= 400 {
		result.Error = resp.Status
	}
	return result
}

func (r *Runner) errText(err error, redact bool) string {
	if !redact {
		return err.Error()
	}
	return RedactedError(err)
}

// RedactedError describes a transport failure without the request URL or dialled address.
func RedactedError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "request timed out"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return "request failed: " + errno.Error()
	}
	return "request failed"
}
