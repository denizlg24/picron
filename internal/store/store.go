package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"picron/internal/auth"
	"picron/internal/models"
)

type Store struct {
	db *sql.DB
}

func New(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=synchronous(normal)&_pragma=foreign_keys(on)")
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
	return err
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
	headers, _ := json.Marshal(j.Headers)
	_, err := s.db.Exec(`INSERT INTO jobs (id, name, expression, url, method, headers, body, enabled, timeout, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Name, j.Expression, j.URL, j.Method, string(headers), j.Body, j.Enabled, j.Timeout, j.CreatedAt, j.UpdatedAt)
	return err
}

func (s *Store) GetJob(id string) (*models.Job, error) {
	j := &models.Job{}
	var headers string
	var enabled int
	err := s.db.QueryRow(`SELECT id, name, expression, url, method, headers, body, enabled, timeout, created_at, updated_at
		FROM jobs WHERE id = ?`, id).
		Scan(&j.ID, &j.Name, &j.Expression, &j.URL, &j.Method, &headers, &j.Body, &enabled, &j.Timeout, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return nil, err
	}
	j.Enabled = enabled == 1
	json.Unmarshal([]byte(headers), &j.Headers)
	return j, nil
}

func (s *Store) UpdateJob(j *models.Job) error {
	j.UpdatedAt = time.Now()
	headers, _ := json.Marshal(j.Headers)
	_, err := s.db.Exec(`UPDATE jobs SET name=?, expression=?, url=?, method=?, headers=?, body=?, enabled=?, timeout=?, updated_at=?
		WHERE id=?`,
		j.Name, j.Expression, j.URL, j.Method, string(headers), j.Body, j.Enabled, j.Timeout, j.UpdatedAt, j.ID)
	return err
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
	rows, err := s.db.Query(`SELECT id, name, expression, url, method, headers, body, enabled, timeout, created_at, updated_at
		FROM jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []models.Job
	for rows.Next() {
		var j models.Job
		var headers string
		var enabled int
		if err := rows.Scan(&j.ID, &j.Name, &j.Expression, &j.URL, &j.Method, &headers, &j.Body, &enabled, &j.Timeout, &j.CreatedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		j.Enabled = enabled == 1
		json.Unmarshal([]byte(headers), &j.Headers)
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func (s *Store) ListJobsWithStatus() ([]models.JobView, error) {
	rows, err := s.db.Query(`
		SELECT j.id, j.name, j.expression, j.url, j.method, j.headers, j.body, j.enabled, j.timeout, j.created_at, j.updated_at,
			e.status, e.started_at, e.error
		FROM jobs j
		LEFT JOIN executions e ON e.id = (
			SELECT id FROM executions WHERE job_id = j.id ORDER BY started_at DESC LIMIT 1
		)
		ORDER BY j.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var views []models.JobView
	for rows.Next() {
		var v models.JobView
		var headers string
		var enabled int
		var lastStatus sql.NullInt64
		var lastRun sql.NullTime
		var lastErr sql.NullString
		if err := rows.Scan(&v.ID, &v.Name, &v.Expression, &v.URL, &v.Method, &headers, &v.Body, &enabled,
			&v.Timeout, &v.CreatedAt, &v.UpdatedAt, &lastStatus, &lastRun, &lastErr); err != nil {
			return nil, err
		}
		v.Enabled = enabled == 1
		json.Unmarshal([]byte(headers), &v.Headers)
		if lastStatus.Valid {
			s := int(lastStatus.Int64)
			v.LastStatus = &s
		}
		if lastRun.Valid {
			v.LastRun = &lastRun.Time
		}
		if lastErr.Valid {
			v.LastError = lastErr.String
		}
		views = append(views, v)
	}
	return views, nil
}

// Executions

func (s *Store) LogExecution(e *models.Execution) error {
	e.ID = newID()
	_, err := s.db.Exec(`INSERT INTO executions (id, job_id, status, duration, response, error, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.JobID, e.Status, e.Duration, e.Response, e.Error, e.StartedAt)
	return err
}

func (s *Store) GetExecutions(jobID string, limit int) ([]models.Execution, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, job_id, status, duration, response, error, started_at
		FROM executions WHERE job_id = ? ORDER BY started_at DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var execs []models.Execution
	for rows.Next() {
		var e models.Execution
		if err := rows.Scan(&e.ID, &e.JobID, &e.Status, &e.Duration, &e.Response, &e.Error, &e.StartedAt); err != nil {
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
	s.db.QueryRow("SELECT COUNT(*) FROM executions WHERE (status < 200 OR status >= 400) AND started_at > ?",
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
