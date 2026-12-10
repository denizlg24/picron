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

Resolver jobs (see below) fetch a bearer with the OAuth `client_credentials` grant. All four are optional; without them resolver runs fail as `resolve_failed` while jobs without a `resolver_url` keep running.

| Variable                           | Description                                                        |
|------------------------------------|--------------------------------------------------------------------|
| `PICRON_OAUTH_TOKEN_URL`           | Token endpoint                                                     |
| `PICRON_OAUTH_CLIENT_ID`           | Client id (sent as HTTP Basic with the secret)                     |
| `PICRON_OAUTH_CLIENT_SECRET_FILE`  | Path of a file holding the client secret (e.g. systemd `LoadCredential=`), read on each token fetch |
| `PICRON_OAUTH_RESOURCE`            | Sent as the RFC 8707 `resource` parameter                          |
| `PICRON_RESOLVER_ORIGIN`           | Scheme+host+port every `resolver_url` must have (e.g. `http://10.0.0.5:3000`). Unset: resolver jobs cannot be created, and stored ones fail as `resolve_failed` |

The token is cached in memory until 30 s before it expires (60 s when the endpoint omits `expires_in`); concurrent runs share one refresh. A failed fetch is cached for 10 s so waiting runs fail fast.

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

### Job fields

Every job also carries:

| Field          | Default  | Notes                                                                                   |
|----------------|----------|-----------------------------------------------------------------------------------------|
| `timezone`     | `UTC`    | IANA zone the cron expression is evaluated in                                           |
| `concurrency`  | `allow`  | `skip` drops a tick or trigger that arrives while the job still runs and records it as `skipped`; `allow` runs them in parallel. Only the by-external-id route defaults to `skip` |
| `retry`        | `{attempts: 0, backoff_ms: 0}` | `attempts` 0..3 extra tries after a failed one; wait is `backoff_ms`, doubling each retry, capped at 10 min |
| `resolver_url` | none     | Makes this a resolver job; settable only through the by-external-id routes              |
| `timeout_ms`   | `0`      | Overrides `timeout` (seconds) when positive                                             |
| `external_id`  | none     | Set only through the by-external-id routes; unique                                      |

`retry` and `timeout_ms` (1000..900000) are bounded the same on every route; `backoff_ms` is 1000..600000 when `attempts` > 0. `POST /api/jobs` and `PUT /api/jobs/{id}` reject `resolver_url`.

`POST /api/jobs` honours `"enabled": false` (a disabled job is stored and not scheduled); omitted means enabled.

`GET /api/jobs?external=1` lists only resolver jobs.

### Resolver jobs

A job with `resolver_url` stores no request. Before each attempt picron `POST`s `{"trigger": "schedule"|"manual", "attempt": n}` to `resolver_url` with `Authorization: Bearer <token>` (nothing is cached between runs) and fires the answer:

```json
{ "url": "http://…", "method": "POST", "headers": { "…": "…" }, "body": "…" | null, "timeoutMs": 30000 }
```

- `resolver_url` must have the origin in `PICRON_RESOLVER_ORIGIN`; this is checked on write and again at every fire.
- Resolver 4xx: the run fails as `resolve_failed`, no retry.
- Resolver 5xx or a network error, and token failures: a failed attempt, retried per `retry`. If the last attempt failed in the resolve or token step the run's outcome is `resolve_failed`; `failed` means the resolved request itself failed.
- A resolved `Host` header sets the request's Host.
- The resolved url, headers and body are never written to SQLite or logs. History keeps status, duration, error, attempt, trigger and the first 2 KB of the response.

### By external id

Behind the same login JWT. `{externalId}` is URL-encoded (it contains slashes).

| Route | Result |
|-------|--------|
| `PUT /api/jobs/by-external-id/{externalId}` | Upsert; `201` created, `200` updated. Body `{ name, expression, timezone, enabled, timeout_ms, concurrency, retry: { attempts, backoff_ms }, resolver_url }`; `name`, `expression`, `resolver_url` required |
| `GET /api/jobs/by-external-id/{externalId}` | The job plus `last_run`, `last_status`, `last_outcome`, `next_run`; `404` if unknown |
| `DELETE /api/jobs/by-external-id/{externalId}` | `204`, also when it does not exist |
| `POST /api/jobs/by-external-id/{externalId}/trigger` | `202` started; `409 {"status":"skipped"}` when `concurrency` is `skip` and a run is in progress |
| `GET /api/jobs/by-external-id/{externalId}/history?limit=50` | Runs, newest first (`limit` counts runs, max 500): `{ id (run id), started_at, duration_ms (summed), status, http_status, error, attempt (attempt count), trigger, response, attempts: [...] }`; the run fields are the final attempt's, `attempts` holds one entry per attempt in order. `status` is `success`, `failed`, `resolve_failed` or `skipped` |

---

### Time zones and DST

Cron is evaluated in the job's `timezone`; the by-external-id route rejects `CRON_TZ=`/`TZ=` in the expression. At a fall-back change a job fires once per wall-clock minute, not twice. At a spring-forward change a fire time inside the skipped hour does not run. `scheduler.DSTGaps(expression, timezone, from, days)` lists those skipped and repeated times.

---

### Metrics

#### `GET /metrics`

Prometheus text format, no auth. Answered only for requests that reach picron directly from loopback, a private range or CGNAT (100.64.0.0/10); anything else, and any request carrying `X-Forwarded-For`, `Forwarded`, `X-Real-Ip`, `Cf-Connecting-Ip` or `Cf-Ray` (i.e. via the tunnel), gets `404`.

`picron_job_runs_total{job,outcome}`, `picron_job_duration_seconds{job}` (histogram), `picron_job_lag_seconds{job}` (histogram, scheduled runs only), `picron_resolve_failures_total{job}`. `job` is the external id, or the job id for jobs without one; never the name. Counters reset on restart.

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
