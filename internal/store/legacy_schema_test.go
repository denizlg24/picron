package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"picron/internal/models"
	"picron/internal/store"
)

// The schema the binary created before resolver jobs existed.
const preResolverSchema = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	username TEXT UNIQUE NOT NULL,
	password_hash TEXT NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	expression TEXT NOT NULL,
	url TEXT NOT NULL,
	method TEXT NOT NULL DEFAULT 'GET',
	headers TEXT DEFAULT '{}',
	body TEXT DEFAULT '',
	enabled INTEGER DEFAULT 1,
	timeout INTEGER DEFAULT 30,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS executions (
	id TEXT PRIMARY KEY,
	job_id TEXT NOT NULL,
	status INTEGER DEFAULT 0,
	duration INTEGER DEFAULT 0,
	response TEXT DEFAULT '',
	error TEXT DEFAULT '',
	started_at DATETIME NOT NULL,
	FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_exec_job ON executions(job_id, started_at DESC);
CREATE TABLE IF NOT EXISTS scheduled_jobs (
	id TEXT PRIMARY KEY,
	url TEXT NOT NULL,
	method TEXT NOT NULL DEFAULT 'GET',
	headers TEXT DEFAULT '{}',
	body TEXT DEFAULT '',
	timeout INTEGER DEFAULT 30,
	run_at DATETIME NOT NULL,
	status TEXT DEFAULT 'pending',
	http_status INTEGER DEFAULT 0,
	response TEXT DEFAULT '',
	error TEXT DEFAULT '',
	duration INTEGER DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	executed_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_sched_pending ON scheduled_jobs(status, run_at);
`

func makeLegacyDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(preResolverSchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO jobs (id, name, expression, url, method, headers, body, enabled, timeout) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy-1", "ping home", "*/5 * * * *", "http://127.0.0.1:9/ping", "POST",
		`{"X-Token":"abc","Content-Type":"application/json"}`, `{"hello":"world"}`, 0, 45,
	); err != nil {
		t.Fatalf("insert legacy job: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO jobs (id, name, expression, url) VALUES (?, ?, ?, ?)`,
		"legacy-2", "defaults", "0 * * * *", "http://127.0.0.1:9/hourly",
	); err != nil {
		t.Fatalf("insert legacy job: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO executions (id, job_id, status, duration, response, error, started_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"exec-1", "legacy-1", 200, 12, "ok", "", "2026-11-01 10:00:00",
	); err != nil {
		t.Fatalf("insert legacy execution: %v", err)
	}
	return path
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.New(path)
	if err != nil {
		t.Fatalf("store.New on a pre-resolver database: %v", err)
	}
	return st
}

func TestPreResolverDatabaseOpensAndKeepsJobValues(t *testing.T) {
	path := makeLegacyDB(t)
	st := openStore(t, path)
	defer st.Close()

	j, err := st.GetJob("legacy-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if j == nil {
		t.Fatal("GetJob returned nil for an existing legacy job")
	}
	if j.Name != "ping home" || j.Expression != "*/5 * * * *" || j.URL != "http://127.0.0.1:9/ping" || j.Method != "POST" {
		t.Errorf("job identity changed: %+v", j)
	}
	if j.Body != `{"hello":"world"}` {
		t.Errorf("Body = %q, want %q", j.Body, `{"hello":"world"}`)
	}
	if len(j.Headers) != 2 || j.Headers["X-Token"] != "abc" || j.Headers["Content-Type"] != "application/json" {
		t.Errorf("Headers = %v", j.Headers)
	}
	if j.Enabled {
		t.Error("Enabled = true, want false (stored 0)")
	}
	if j.Timeout != 45 {
		t.Errorf("Timeout = %d, want 45", j.Timeout)
	}
	if j.ResolverURL != "" {
		t.Errorf("ResolverURL = %q, want empty for a legacy job", j.ResolverURL)
	}
}

func TestPreResolverJobsAllLoad(t *testing.T) {
	st := openStore(t, makeLegacyDB(t))
	defer st.Close()
	jobs, err := st.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("ListJobs returned %d jobs, want 2", len(jobs))
	}
	views, err := st.ListJobsWithStatus()
	if err != nil {
		t.Fatalf("ListJobsWithStatus: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("ListJobsWithStatus returned %d jobs, want 2", len(views))
	}
}

func TestPreResolverJobsGetDefaultsForNewFields(t *testing.T) {
	st := openStore(t, makeLegacyDB(t))
	defer st.Close()
	j, err := st.GetJob("legacy-2")
	if err != nil || j == nil {
		t.Fatalf("GetJob: (%v, %v)", j, err)
	}
	if j.Method != "GET" || j.Timeout != 30 || !j.Enabled {
		t.Errorf("column defaults lost: method=%q timeout=%d enabled=%v", j.Method, j.Timeout, j.Enabled)
	}
	if j.Timezone != models.DefaultTimezone {
		t.Errorf("Timezone = %q, want %q", j.Timezone, models.DefaultTimezone)
	}
	// README: jobs that existed before the concurrency field keep "allow".
	if j.Concurrency != models.ConcurrencyAllow {
		t.Errorf("Concurrency = %q, want %q for a pre-existing job", j.Concurrency, models.ConcurrencyAllow)
	}
	if j.Retry.Attempts != 0 {
		t.Errorf("Retry.Attempts = %d, want 0", j.Retry.Attempts)
	}
	if err := j.Validate(); err != nil {
		t.Errorf("a migrated legacy job fails validation: %v", err)
	}
}

func TestPreResolverExecutionsStillLoad(t *testing.T) {
	st := openStore(t, makeLegacyDB(t))
	defer st.Close()
	execs, err := st.GetExecutions("legacy-1", 50)
	if err != nil {
		t.Fatalf("GetExecutions: %v", err)
	}
	if len(execs) != 1 || execs[0].Status != 200 || execs[0].Response != "ok" {
		t.Fatalf("GetExecutions = %+v, want the one stored 200 row", execs)
	}
	if got := store.OutcomeOf(execs[0]); got != models.OutcomeSuccess {
		t.Errorf("OutcomeOf(old 200 row) = %q, want %q", got, models.OutcomeSuccess)
	}
}

func TestOpeningAMigratedDatabaseTwiceIsHarmless(t *testing.T) {
	path := makeLegacyDB(t)
	first := openStore(t, path)
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	second := openStore(t, path)
	defer second.Close()

	jobs, err := second.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs after second open: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("ListJobs after second open = %d jobs, want 2", len(jobs))
	}
	j, err := second.GetJob("legacy-1")
	if err != nil || j == nil || j.URL != "http://127.0.0.1:9/ping" || j.Timeout != 45 {
		t.Fatalf("legacy job after second open = (%+v, %v)", j, err)
	}
}

func TestMigratedDatabaseAcceptsNewJobsAndExecutions(t *testing.T) {
	st := openStore(t, makeLegacyDB(t))
	defer st.Close()
	ext := "proj/a/nightly"
	j := &models.Job{
		Name:        "resolver job",
		Expression:  "0 3 * * *",
		Enabled:     true,
		Timezone:    "Europe/Lisbon",
		Concurrency: models.ConcurrencySkip,
		Retry:       models.Retry{Attempts: 2, BackoffMs: 500},
		ResolverURL: "http://127.0.0.1:9/resolve",
		TimeoutMs:   5000,
	}
	created, err := st.UpsertByExternalID(ext, j)
	if err != nil || !created {
		t.Fatalf("UpsertByExternalID = (%v, %v), want (true, nil)", created, err)
	}
	got, err := st.GetJobByExternalID(ext)
	if err != nil || got == nil {
		t.Fatalf("GetJobByExternalID = (%v, %v)", got, err)
	}
	if got.ExternalID == nil || *got.ExternalID != ext || got.Timezone != "Europe/Lisbon" ||
		got.Concurrency != models.ConcurrencySkip || got.Retry != (models.Retry{Attempts: 2, BackoffMs: 500}) ||
		got.ResolverURL != "http://127.0.0.1:9/resolve" || got.TimeoutMs != 5000 {
		t.Fatalf("stored resolver job = %+v", got)
	}
	if err := st.LogExecution(&models.Execution{
		ID: "new-exec", JobID: got.ID, Status: 204, Duration: 5, StartedAt: time.Now().UTC(),
		Attempt: 1, Trigger: models.TriggerManual, Outcome: models.OutcomeSuccess,
	}); err != nil {
		t.Fatalf("LogExecution: %v", err)
	}
	runs, err := st.GetRuns(got.ID, 10)
	if err != nil || len(runs) != 1 || runs[0].Attempt != 1 || runs[0].Trigger != models.TriggerManual || runs[0].Status != models.OutcomeSuccess {
		t.Fatalf("GetRuns = (%+v, %v)", runs, err)
	}
}
