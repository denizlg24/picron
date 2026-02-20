# PiCron

Self-hosted cron job scheduler. Runs as a single binary. Fires HTTP requests on a cron schedule or as one-off scheduled jobs at a specific time.

## Running

```bash
JWT_SECRET=your-secret ADMIN_USER=admin ADMIN_PASS=yourpass ./picron
```

| Variable     | Default              | Description                     |
|--------------|----------------------|---------------------------------|
| `PORT`       | `8080`               | HTTP listen port                |
| `DB_PATH`    | `./data/picron.db`   | SQLite database path            |
| `JWT_SECRET` | *(required)*         | Secret for signing JWT tokens   |
| `ADMIN_USER` | `admin`              | Initial admin username          |
| `ADMIN_PASS` | `admin`              | Initial admin password          |

## Build

```bash
make build                  # local binary
make pi                     # cross-compile for Raspberry Pi Zero W (ARMv6)
```

---

## API Reference

All API endpoints are prefixed with `/api`. Authenticated endpoints require:

```
Authorization: Bearer <token>
```

---

### Auth

#### `POST /api/login`

**Request**
```json
{
  "username": "string",
  "password": "string"
}
```

**Response `200`**
```json
{
  "token": "string"
}
```

**Response `401`**
```json
{
  "error": "invalid credentials"
}
```

---

### Jobs

#### `GET /api/jobs`

Returns all jobs with last execution status and next scheduled run.

**Response `200`**
```json
[
  {
    "id": "string",
    "name": "string",
    "expression": "string",
    "url": "string",
    "method": "string",
    "headers": { "string": "string" },
    "body": "string",
    "enabled": true,
    "timeout": 30,
    "created_at": "2006-01-02T15:04:05Z",
    "updated_at": "2006-01-02T15:04:05Z",
    "last_status": 200,
    "last_run": "2006-01-02T15:04:05Z",
    "last_error": "string",
    "next_run": "2006-01-02T15:04:05Z"
  }
]
```

`last_status`, `last_run`, `next_run` are `null` if the job has never run or is disabled.

---

#### `POST /api/jobs`

**Request**
```json
{
  "name": "string",
  "expression": "string",
  "url": "string",
  "method": "GET",
  "headers": { "string": "string" },
  "body": "string",
  "timeout": 30
}
```

`name`, `expression`, `url` are required. `method` defaults to `GET`. `timeout` defaults to `30` (seconds).

**Response `201`**
```json
{
  "id": "string",
  "name": "string",
  "expression": "string",
  "url": "string",
  "method": "string",
  "headers": { "string": "string" },
  "body": "string",
  "enabled": true,
  "timeout": 30,
  "created_at": "2006-01-02T15:04:05Z",
  "updated_at": "2006-01-02T15:04:05Z"
}
```

**Response `400`**
```json
{
  "error": "name, expression, and url are required"
}
```
```json
{
  "error": "invalid cron expression: <detail>"
}
```

---

#### `GET /api/jobs/{id}`

**Response `200`**
```json
{
  "id": "string",
  "name": "string",
  "expression": "string",
  "url": "string",
  "method": "string",
  "headers": { "string": "string" },
  "body": "string",
  "enabled": true,
  "timeout": 30,
  "created_at": "2006-01-02T15:04:05Z",
  "updated_at": "2006-01-02T15:04:05Z"
}
```

**Response `404`**
```json
{
  "error": "job not found"
}
```

---

#### `PUT /api/jobs/{id}`

Partial update — only fields present in the request body are applied. `enabled` is always applied.

**Request**
```json
{
  "name": "string",
  "expression": "string",
  "url": "string",
  "method": "string",
  "headers": { "string": "string" },
  "body": "string",
  "enabled": true,
  "timeout": 30
}
```

**Response `200`** — updated job object (same schema as `GET /api/jobs/{id}`)

**Response `404`**
```json
{
  "error": "job not found"
}
```

**Response `400`**
```json
{
  "error": "invalid cron expression"
}
```

---

#### `DELETE /api/jobs/{id}`

**Response `200`**
```json
{
  "status": "deleted"
}
```

**Response `500`**
```json
{
  "error": "string"
}
```

---

#### `POST /api/jobs/{id}/trigger`

Runs the job immediately regardless of schedule.

**Response `200`**
```json
{
  "status": "triggered"
}
```

**Response `404`**
```json
{
  "error": "job not found"
}
```

---

#### `GET /api/jobs/{id}/history`

Returns up to 50 most recent executions, newest first.

**Response `200`**
```json
[
  {
    "id": "string",
    "job_id": "string",
    "status": 200,
    "duration_ms": 142,
    "response": "string",
    "error": "string",
    "started_at": "2006-01-02T15:04:05Z"
  }
]
```

`status` is `0` and `error` is set when the request failed to send (network error, timeout). Otherwise `status` is the HTTP response code.

---

### Scheduled Jobs (One-Off)

Fire a single HTTP request at a specific future time. Jobs are polled every 30 seconds, so execution may be delayed by up to 30s. Completed/failed/cancelled jobs are automatically pruned after 7 days.

#### `POST /api/schedules`

**Request**
```json
{
  "url": "string",
  "method": "GET",
  "headers": { "string": "string" },
  "body": "string",
  "timeout": 30,
  "run_at": "2006-01-02T15:04:05Z"
}
```

`url` and `run_at` are required. `run_at` must be RFC3339 format and within 31 days. `method` defaults to `GET`. `timeout` defaults to `30` (seconds). Past times are allowed and will execute on the next poll cycle.

**Response `201`**
```json
{
  "id": "string",
  "url": "string",
  "method": "GET",
  "timeout": 30,
  "run_at": "2006-01-02T15:04:05Z",
  "status": "pending",
  "http_status": 0,
  "duration_ms": 0,
  "created_at": "2006-01-02T15:04:05Z"
}
```

**Response `400`**
```json
{ "error": "url and run_at are required" }
{ "error": "run_at must be RFC3339 format" }
{ "error": "run_at must be within 31 days" }
```

---

#### `GET /api/schedules`

Returns all scheduled jobs, newest first. Optional query param `?status=pending|running|completed|failed|cancelled`.

**Response `200`**
```json
[
  {
    "id": "string",
    "url": "string",
    "method": "GET",
    "headers": { "string": "string" },
    "body": "string",
    "timeout": 30,
    "run_at": "2006-01-02T15:04:05Z",
    "status": "completed",
    "http_status": 200,
    "response": "string",
    "duration_ms": 142,
    "created_at": "2006-01-02T15:04:05Z",
    "executed_at": "2006-01-02T15:04:05Z"
  }
]
```

---

#### `GET /api/schedules/{id}`

Returns a single scheduled job with full execution result.

**Response `200`** — same schema as list item above

**Response `404`**
```json
{ "error": "scheduled job not found" }
```

---

#### `DELETE /api/schedules/{id}`

Cancels a scheduled job. Only works if status is `pending`.

**Response `200`**
```json
{ "status": "cancelled" }
```

**Response `400`**
```json
{ "error": "job not found or not pending" }
```

---

### Stats

#### `GET /api/stats`

**Response `200`**
```json
{
  "total_jobs": 5,
  "active_jobs": 4,
  "total_executions": 1024,
  "failed_executions_24h": 2
}
```

A failed execution is any with `status < 200` or `status >= 400`, including network errors (`status = 0`).

---

## Cron Expression Format

Standard 5-field cron: `minute hour day-of-month month day-of-week`

```
*  *  *  *  *
│  │  │  │  └── day of week (0=Sun .. 6=Sat)
│  │  │  └───── month (1-12)
│  │  └──────── day of month (1-31)
│  └─────────── hour (0-23)
└────────────── minute (0-59)
```

| Expression     | Schedule                  |
|----------------|---------------------------|
| `* * * * *`    | Every minute              |
| `*/5 * * * *`  | Every 5 minutes           |
| `0 * * * *`    | Every hour                |
| `0 9 * * *`    | Daily at 09:00            |
| `0 9 * * 1`    | Every Monday at 09:00     |
| `0 0 1 * *`    | First of every month      |
