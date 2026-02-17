package models

import "time"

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
}

type JobView struct {
	Job
	LastStatus *int       `json:"last_status"`
	LastRun    *time.Time `json:"last_run"`
	LastError  string     `json:"last_error"`
	NextRun    *time.Time `json:"next_run,omitempty"`
}

type Execution struct {
	ID        string    `json:"id"`
	JobID     string    `json:"job_id"`
	Status    int       `json:"status"`
	Duration  int64     `json:"duration_ms"`
	Response  string    `json:"response"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at"`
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
