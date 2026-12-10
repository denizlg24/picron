package models

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

const (
	ConcurrencySkip  = "skip"
	ConcurrencyAllow = "allow"

	TriggerSchedule = "schedule"
	TriggerManual   = "manual"

	OutcomeSuccess       = "success"
	OutcomeFailed        = "failed"
	OutcomeResolveFailed = "resolve_failed"
	OutcomeSkipped       = "skipped"

	DefaultTimezone  = "UTC"
	MaxRetryAttempts = 3

	MinTimeoutMs = 1000
	MaxTimeoutMs = 900000
	MinBackoffMs = 1000
	MaxBackoffMs = 600000
)

type Retry struct {
	Attempts  int `json:"attempts"`
	BackoffMs int `json:"backoff_ms"`
}

type Job struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Expression string            `json:"expression"`
	URL        string            `json:"url"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	Enabled    bool              `json:"enabled"`
	Timeout    int               `json:"timeout"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`

	ExternalID  *string `json:"external_id,omitempty"`
	Timezone    string  `json:"timezone"`
	Concurrency string  `json:"concurrency"`
	Retry       Retry   `json:"retry"`
	ResolverURL string  `json:"resolver_url,omitempty"`
	// TimeoutMs overrides Timeout (seconds) when positive.
	TimeoutMs int `json:"timeout_ms"`
}

// ApplyDefaults fills the zero values of the fields added after the original schema.
func (j *Job) ApplyDefaults() {
	if j.Timezone == "" {
		j.Timezone = DefaultTimezone
	}
	if j.Concurrency == "" {
		j.Concurrency = ConcurrencyAllow
	}
}

// MetricLabel identifies the job in metrics: the external id, else the job id. Never the name.
func (j *Job) MetricLabel() string {
	if j.ExternalID != nil && *j.ExternalID != "" {
		return *j.ExternalID
	}
	return j.ID
}

func (j *Job) Validate() error {
	if j.Concurrency != ConcurrencySkip && j.Concurrency != ConcurrencyAllow {
		return fmt.Errorf("concurrency must be %q or %q", ConcurrencySkip, ConcurrencyAllow)
	}
	if j.Retry.Attempts < 0 || j.Retry.Attempts > MaxRetryAttempts {
		return fmt.Errorf("retry.attempts must be between 0 and %d", MaxRetryAttempts)
	}
	if j.Retry.BackoffMs < 0 || j.Retry.BackoffMs > MaxBackoffMs ||
		(j.Retry.Attempts > 0 && j.Retry.BackoffMs < MinBackoffMs) {
		return fmt.Errorf("retry.backoff_ms must be between %d and %d", MinBackoffMs, MaxBackoffMs)
	}
	if j.TimeoutMs != 0 && (j.TimeoutMs < MinTimeoutMs || j.TimeoutMs > MaxTimeoutMs) {
		return fmt.Errorf("timeout_ms must be between %d and %d", MinTimeoutMs, MaxTimeoutMs)
	}
	if _, err := time.LoadLocation(j.Timezone); err != nil {
		return fmt.Errorf("unknown timezone %q", j.Timezone)
	}
	if _, err := cron.ParseStandard(strings.TrimSpace(j.Expression)); err != nil {
		return fmt.Errorf("invalid cron expression: %w", err)
	}
	return nil
}

// EffectiveTimeout is the per-attempt request timeout.
func (j *Job) EffectiveTimeout() time.Duration {
	if j.TimeoutMs > 0 {
		return time.Duration(j.TimeoutMs) * time.Millisecond
	}
	if j.Timeout > 0 {
		return time.Duration(j.Timeout) * time.Second
	}
	return 30 * time.Second
}

type JobView struct {
	Job
	LastOutcome string     `json:"last_outcome,omitempty"`
	LastStatus  *int       `json:"last_status"`
	LastRun     *time.Time `json:"last_run"`
	LastError   string     `json:"last_error"`
	NextRun     *time.Time `json:"next_run,omitempty"`
}

type Execution struct {
	ID        string    `json:"id"`
	JobID     string    `json:"job_id"`
	Status    int       `json:"status"`
	Duration  int64     `json:"duration_ms"`
	Response  string    `json:"response"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Attempt   int       `json:"attempt"`
	Trigger   string    `json:"trigger"`
	Outcome   string    `json:"outcome"`
	RunID     string    `json:"run_id"`
}

// Run is the history shape served for externally managed jobs.
type Run struct {
	ID         string    `json:"id"`
	StartedAt  time.Time `json:"started_at"`
	Duration   int64     `json:"duration_ms"`
	Status     string    `json:"status"`
	HTTPStatus int       `json:"http_status"`
	Error      string    `json:"error"`
	Attempt    int       `json:"attempt"`
	Trigger    string    `json:"trigger"`
	Response   string    `json:"response"`
	// Attempts is set on a run (id is the run id); each attempt has its own row.
	Attempts []Run `json:"attempts,omitempty"`
}

type ScheduledJob struct {
	ID         string            `json:"id"`
	URL        string            `json:"url"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	Timeout    int               `json:"timeout"`
	RunAt      time.Time         `json:"run_at"`
	Status     string            `json:"status"`
	HTTPStatus int               `json:"http_status"`
	Response   string            `json:"response,omitempty"`
	Error      string            `json:"error,omitempty"`
	Duration   int64             `json:"duration_ms"`
	CreatedAt  time.Time         `json:"created_at"`
	ExecutedAt *time.Time        `json:"executed_at,omitempty"`
}

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
}

type Stats struct {
	TotalJobs      int `json:"total_jobs"`
	ActiveJobs     int `json:"active_jobs"`
	TotalExecs     int `json:"total_executions"`
	FailedExecs24h int `json:"failed_executions_24h"`
}
