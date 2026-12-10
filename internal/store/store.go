package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"picron/internal/auth"
	"picron/internal/models"
)

type Store struct {
	db       *sql.DB
	upsertMu sync.Mutex
}

func New(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=synchronous(normal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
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
	`)
	if err != nil {
		return err
	}
	return s.migrateColumns()
}

type columnAdd struct {
	table, name, ddl string
}

// Additive only: existing rows take the column defaults, nothing is rewritten.
// Existing jobs keep 'allow' so overlapping runs behave as they always did.
var columnAdds = []columnAdd{
	{"jobs", "external_id", "TEXT"},
	{"jobs", "timezone", "TEXT NOT NULL DEFAULT 'UTC'"},
	{"jobs", "concurrency", "TEXT NOT NULL DEFAULT 'allow'"},
	{"jobs", "retry_attempts", "INTEGER NOT NULL DEFAULT 0"},
	{"jobs", "retry_backoff_ms", "INTEGER NOT NULL DEFAULT 0"},
	{"jobs", "resolver_url", "TEXT"},
	{"jobs", "timeout_ms", "INTEGER NOT NULL DEFAULT 0"},
	{"executions", "attempt", "INTEGER NOT NULL DEFAULT 1"},
	{"executions", "trigger_kind", "TEXT NOT NULL DEFAULT 'schedule'"},
	{"executions", "outcome", "TEXT NOT NULL DEFAULT ''"},
	{"executions", "run_id", "TEXT NOT NULL DEFAULT ''"},
}

func (s *Store) migrateColumns() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, c := range columnAdds {
		has, err := columnExists(tx, c.table, c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + c.table + " ADD COLUMN " + c.name + " " + c.ddl); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.name, err)
		}
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_jobs_external_id
		ON jobs(external_id) WHERE external_id IS NOT NULL`); err != nil {
		return err
	}
	return tx.Commit()
}

func columnExists(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) EnsureUser(username, password string, a *auth.Auth) error {
	var exists bool
	s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM users WHERE username = ?)", username).Scan(&exists)
	if exists {
		return nil
	}
	hash, err := a.HashPassword(password)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO users (id, username, password_hash) VALUES (?, ?, ?)",
		newID(), username, hash)
	return err
}

func (s *Store) GetUser(username string) (*models.User, error) {
	u := &models.User{}
	err := s.db.QueryRow("SELECT id, username, password_hash, created_at FROM users WHERE username = ?", username).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.CreatedAt)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// Jobs

const jobColumns = `id, name, expression, url, method, headers, body, enabled, timeout, created_at, updated_at,
	external_id, timezone, concurrency, retry_attempts, retry_backoff_ms, resolver_url, timeout_ms`

type rowScanner interface {
	Scan(dest ...any) error
}

// jobDest returns scan targets for jobColumns, and a finish func that decodes the staged values into j.
func jobDest(j *models.Job) ([]any, func()) {
	var headers string
	var enabled int
	var externalID, resolverURL sql.NullString
	dest := []any{&j.ID, &j.Name, &j.Expression, &j.URL, &j.Method, &headers, &j.Body, &enabled, &j.Timeout,
		&j.CreatedAt, &j.UpdatedAt, &externalID, &j.Timezone, &j.Concurrency, &j.Retry.Attempts,
		&j.Retry.BackoffMs, &resolverURL, &j.TimeoutMs}
	finish := func() {
		j.Enabled = enabled == 1
		json.Unmarshal([]byte(headers), &j.Headers)
		if externalID.Valid {
			j.ExternalID = &externalID.String
		}
		j.ResolverURL = resolverURL.String
	}
	return dest, finish
}

func scanJob(r rowScanner) (*models.Job, error) {
	j := &models.Job{}
	dest, finish := jobDest(j)
	if err := r.Scan(dest...); err != nil {
		return nil, err
	}
	finish()
	return j, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Store) CreateJob(j *models.Job) error {
	j.ID = newID()
	j.CreatedAt = time.Now()
	j.UpdatedAt = j.CreatedAt
	if j.Method == "" {
		j.Method = "GET"
	}
	if j.Timeout == 0 {
		j.Timeout = 30
	}
	j.ApplyDefaults()
	headers, _ := json.Marshal(j.Headers)
	var externalID any
	if j.ExternalID != nil {
		externalID = *j.ExternalID
	}
	_, err := s.db.Exec(`INSERT INTO jobs (`+jobColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Name, j.Expression, j.URL, j.Method, string(headers), j.Body, j.Enabled, j.Timeout, j.CreatedAt, j.UpdatedAt,
		externalID, j.Timezone, j.Concurrency, j.Retry.Attempts, j.Retry.BackoffMs, nullable(j.ResolverURL), j.TimeoutMs)
	return err
}

func (s *Store) GetJob(id string) (*models.Job, error) {
	return scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
}

func (s *Store) GetJobByExternalID(externalID string) (*models.Job, error) {
	return scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE external_id = ?`, externalID))
}

func (s *Store) UpdateJob(j *models.Job) error {
	j.UpdatedAt = time.Now()
	headers, _ := json.Marshal(j.Headers)
	_, err := s.db.Exec(`UPDATE jobs SET name=?, expression=?, url=?, method=?, headers=?, body=?, enabled=?, timeout=?, updated_at=?,
		timezone=?, concurrency=?, retry_attempts=?, retry_backoff_ms=?, resolver_url=?, timeout_ms=?
		WHERE id=?`,
		j.Name, j.Expression, j.URL, j.Method, string(headers), j.Body, j.Enabled, j.Timeout, j.UpdatedAt,
		j.Timezone, j.Concurrency, j.Retry.Attempts, j.Retry.BackoffMs, nullable(j.ResolverURL), j.TimeoutMs, j.ID)
	return err
}

// UpsertByExternalID creates the job, or replaces every field of the one that owns externalID.
func (s *Store) UpsertByExternalID(externalID string, j *models.Job) (created bool, err error) {
	s.upsertMu.Lock()
	defer s.upsertMu.Unlock()

	j.ExternalID = &externalID
	existing, err := s.GetJobByExternalID(externalID)
	if err == sql.ErrNoRows {
		return true, s.CreateJob(j)
	}
	if err != nil {
		return false, err
	}
	j.ID = existing.ID
	j.CreatedAt = existing.CreatedAt
	j.ApplyDefaults()
	return false, s.UpdateJob(j)
}

func (s *Store) ToggleJob(id string) error {
	_, err := s.db.Exec("UPDATE jobs SET enabled = 1 - enabled, updated_at = ? WHERE id = ?", time.Now(), id)
	return err
}

func (s *Store) DeleteJob(id string) error {
	_, err := s.db.Exec("DELETE FROM jobs WHERE id = ?", id)
	return err
}

func (s *Store) ListJobs() ([]models.Job, error) {
	rows, err := s.db.Query(`SELECT ` + jobColumns + ` FROM jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []models.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *j)
	}
	return jobs, nil
}

func prefixed(prefix, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = prefix + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

const lastExecJoin = `
	LEFT JOIN executions e ON e.id = (
		SELECT id FROM executions WHERE job_id = j.id AND outcome != 'skipped' ORDER BY started_at DESC LIMIT 1
	)`

func (s *Store) ListJobsWithStatus() ([]models.JobView, error) {
	return s.listViews("", "ORDER BY j.name")
}

// ListResolverJobsWithStatus lists only jobs that resolve their request at fire time.
func (s *Store) ListResolverJobsWithStatus() ([]models.JobView, error) {
	return s.listViews("WHERE j.resolver_url IS NOT NULL", "ORDER BY j.name")
}

func (s *Store) GetJobViewByExternalID(externalID string) (*models.JobView, error) {
	views, err := s.listViews("WHERE j.external_id = ?", "", externalID)
	if err != nil {
		return nil, err
	}
	if len(views) == 0 {
		return nil, sql.ErrNoRows
	}
	return &views[0], nil
}

func (s *Store) listViews(where, order string, args ...any) ([]models.JobView, error) {
	rows, err := s.db.Query(`SELECT `+prefixed("j.", jobColumns)+`, e.status, e.started_at, e.error, e.outcome
		FROM jobs j`+lastExecJoin+` `+where+` `+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	views := []models.JobView{}
	for rows.Next() {
		var v models.JobView
		dest, finish := jobDest(&v.Job)
		var lastStatus sql.NullInt64
		var lastRun sql.NullTime
		var lastErr, lastOutcome sql.NullString
		if err := rows.Scan(append(dest, &lastStatus, &lastRun, &lastErr, &lastOutcome)...); err != nil {
			return nil, err
		}
		finish()
		if lastStatus.Valid {
			s := int(lastStatus.Int64)
			v.LastStatus = &s
		}
		if lastRun.Valid {
			v.LastRun = &lastRun.Time
		}
		v.LastError = lastErr.String
		v.LastOutcome = lastOutcome.String
		views = append(views, v)
	}
	return views, nil
}

// Executions

func (s *Store) LogExecution(e *models.Execution) error {
	e.ID = newID()
	if e.Attempt == 0 {
		e.Attempt = 1
	}
	if e.Trigger == "" {
		e.Trigger = models.TriggerSchedule
	}
	if e.RunID == "" {
		e.RunID = e.ID
	}
	_, err := s.db.Exec(`INSERT INTO executions (id, job_id, status, duration, response, error, started_at, attempt, trigger_kind, outcome, run_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.JobID, e.Status, e.Duration, e.Response, e.Error, e.StartedAt, e.Attempt, e.Trigger, e.Outcome, e.RunID)
	return err
}

// OutcomeOf classifies a row written before outcomes were recorded.
func OutcomeOf(e models.Execution) string {
	if e.Outcome != "" {
		return e.Outcome
	}
	if e.Status >= 200 && e.Status < 400 && e.Error == "" {
		return models.OutcomeSuccess
	}
	return models.OutcomeFailed
}

const runIDExpr = "COALESCE(NULLIF(run_id, ''), id)"

func runOf(e models.Execution) models.Run {
	return models.Run{
		ID: e.ID, StartedAt: e.StartedAt, Duration: e.Duration, Status: OutcomeOf(e),
		HTTPStatus: e.Status, Error: e.Error, Attempt: e.Attempt, Trigger: e.Trigger, Response: e.Response,
	}
}

// GetRuns returns the newest runs first, each with its attempts. limit counts runs.
// A run reports its final attempt's status, error and response, the first attempt's start,
// and the summed duration.
func (s *Store) GetRuns(jobID string, limit int) ([]models.Run, error) {
	if limit <= 0 {
		limit = 50
	}
	idRows, err := s.db.Query(`SELECT `+runIDExpr+` AS rid FROM executions WHERE job_id = ?
		GROUP BY rid ORDER BY MIN(started_at) DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for idRows.Next() {
		var id string
		if err := idRows.Scan(&id); err != nil {
			idRows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	idRows.Close()

	runs := make([]models.Run, 0, len(ids))
	for _, id := range ids {
		rows, err := s.db.Query(`SELECT id, job_id, status, duration, response, error, started_at, attempt, trigger_kind, outcome, run_id
			FROM executions WHERE job_id = ? AND `+runIDExpr+` = ? ORDER BY attempt ASC, started_at ASC`, jobID, id)
		if err != nil {
			return nil, err
		}
		var attempts []models.Run
		for rows.Next() {
			var e models.Execution
			if err := rows.Scan(&e.ID, &e.JobID, &e.Status, &e.Duration, &e.Response, &e.Error, &e.StartedAt, &e.Attempt, &e.Trigger, &e.Outcome, &e.RunID); err != nil {
				rows.Close()
				return nil, err
			}
			attempts = append(attempts, runOf(e))
		}
		rows.Close()
		if len(attempts) == 0 {
			continue
		}
		run := attempts[len(attempts)-1]
		run.ID = id
		run.StartedAt = attempts[0].StartedAt
		run.Attempt = len(attempts)
		run.Duration = 0
		for _, a := range attempts {
			run.Duration += a.Duration
		}
		run.Attempts = attempts
		runs = append(runs, run)
	}
	return runs, nil
}

func (s *Store) GetExecutions(jobID string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, job_id, status, duration, response, error, started_at, attempt, trigger_kind, outcome, run_id
		FROM executions WHERE job_id = ? ORDER BY started_at DESC, attempt DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var execs []models.Execution
	for rows.Next() {
		var e models.Execution
		if err := rows.Scan(&e.ID, &e.JobID, &e.Status, &e.Duration, &e.Response, &e.Error, &e.StartedAt, &e.Attempt, &e.Trigger, &e.Outcome, &e.RunID); err != nil {
			return nil, err
		}
		execs = append(execs, e)
	}
	return execs, nil
}

func (s *Store) GetStats() (*models.Stats, error) {
	st := &models.Stats{}
	s.db.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&st.TotalJobs)
	s.db.QueryRow("SELECT COUNT(*) FROM jobs WHERE enabled = 1").Scan(&st.ActiveJobs)
	s.db.QueryRow("SELECT COUNT(*) FROM executions").Scan(&st.TotalExecs)
	s.db.QueryRow("SELECT COUNT(*) FROM executions WHERE (status < 200 OR status >= 400) AND outcome != 'skipped' AND started_at > ?",
		time.Now().Add(-24*time.Hour)).Scan(&st.FailedExecs24h)
	return st, nil
}

func (s *Store) PruneExecutions(maxAge time.Duration) (int64, error) {
	cutoff := time.Now().Add(-maxAge)
	result, err := s.db.Exec("DELETE FROM executions WHERE started_at < ?", cutoff)
	if err != nil {
		return 0, err
	}
	execRows, _ := result.RowsAffected()

	result2, err := s.db.Exec("DELETE FROM scheduled_jobs WHERE status IN ('completed','failed','cancelled') AND created_at < ?", cutoff)
	if err != nil {
		return execRows, err
	}
	schedRows, _ := result2.RowsAffected()
	return execRows + schedRows, nil
}

// Scheduled Jobs

func (s *Store) CreateScheduledJob(j *models.ScheduledJob) error {
	j.ID = newID()
	j.CreatedAt = time.Now()
	j.Status = "pending"
	if j.Method == "" {
		j.Method = "GET"
	}
	if j.Timeout == 0 {
		j.Timeout = 30
	}
	headers, _ := json.Marshal(j.Headers)
	_, err := s.db.Exec(`INSERT INTO scheduled_jobs (id, url, method, headers, body, timeout, run_at, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.URL, j.Method, string(headers), j.Body, j.Timeout, j.RunAt, j.Status, j.CreatedAt)
	return err
}

func (s *Store) GetScheduledJob(id string) (*models.ScheduledJob, error) {
	j := &models.ScheduledJob{}
	var headers string
	var executedAt sql.NullTime
	err := s.db.QueryRow(`SELECT id, url, method, headers, body, timeout, run_at, status, http_status, response, error, duration, created_at, executed_at
		FROM scheduled_jobs WHERE id = ?`, id).
		Scan(&j.ID, &j.URL, &j.Method, &headers, &j.Body, &j.Timeout, &j.RunAt, &j.Status, &j.HTTPStatus, &j.Response, &j.Error, &j.Duration, &j.CreatedAt, &executedAt)
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(headers), &j.Headers)
	if executedAt.Valid {
		j.ExecutedAt = &executedAt.Time
	}
	return j, nil
}

func (s *Store) ListScheduledJobs(status string) ([]models.ScheduledJob, error) {
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = s.db.Query(`SELECT id, url, method, headers, body, timeout, run_at, status, http_status, response, error, duration, created_at, executed_at
			FROM scheduled_jobs WHERE status = ? ORDER BY run_at DESC`, status)
	} else {
		rows, err = s.db.Query(`SELECT id, url, method, headers, body, timeout, run_at, status, http_status, response, error, duration, created_at, executed_at
			FROM scheduled_jobs ORDER BY run_at DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []models.ScheduledJob
	for rows.Next() {
		var j models.ScheduledJob
		var headers string
		var executedAt sql.NullTime
		if err := rows.Scan(&j.ID, &j.URL, &j.Method, &headers, &j.Body, &j.Timeout, &j.RunAt, &j.Status, &j.HTTPStatus, &j.Response, &j.Error, &j.Duration, &j.CreatedAt, &executedAt); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(headers), &j.Headers)
		if executedAt.Valid {
			j.ExecutedAt = &executedAt.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func (s *Store) CancelScheduledJob(id string) error {
	result, err := s.db.Exec("UPDATE scheduled_jobs SET status = 'cancelled' WHERE id = ? AND status = 'pending'", id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) PollDueJobs() ([]models.ScheduledJob, error) {
	rows, err := s.db.Query(`SELECT id, url, method, headers, body, timeout, run_at, status, created_at
		FROM scheduled_jobs WHERE status = 'pending' AND run_at <= ? ORDER BY run_at`, time.Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []models.ScheduledJob
	for rows.Next() {
		var j models.ScheduledJob
		var headers string
		if err := rows.Scan(&j.ID, &j.URL, &j.Method, &headers, &j.Body, &j.Timeout, &j.RunAt, &j.Status, &j.CreatedAt); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(headers), &j.Headers)
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func (s *Store) UpdateScheduledJobResult(id, status string, httpStatus int, response, errMsg string, duration int64) error {
	now := time.Now()
	_, err := s.db.Exec(`UPDATE scheduled_jobs SET status=?, http_status=?, response=?, error=?, duration=?, executed_at=? WHERE id=?`,
		status, httpStatus, response, errMsg, duration, now, id)
	return err
}

func (s *Store) MarkScheduledJobRunning(id string) error {
	_, err := s.db.Exec("UPDATE scheduled_jobs SET status = 'running' WHERE id = ? AND status = 'pending'", id)
	return err
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
