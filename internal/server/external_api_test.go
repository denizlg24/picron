package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"picron/internal/models"
	"picron/internal/server"
)

// ---- auth ----------------------------------------------------------------

func TestAdminRoutesRequireLogin(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	routes := []struct{ method, path string }{
		{http.MethodPut, extPath("p/job")},
		{http.MethodGet, extPath("p/job")},
		{http.MethodDelete, extPath("p/job")},
		{http.MethodPost, extPath("p/job") + "/trigger"},
		{http.MethodGet, extPath("p/job") + "/history"},
		{http.MethodGet, "/api/jobs?external=1"},
		{http.MethodPost, "/api/jobs"},
	}
	for _, r := range routes {
		for _, token := range []string{"", "not-a-jwt"} {
			rec := e.do(r.method, r.path, e.putBody("job"), token)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with token %q = %d, want 401", r.method, r.path, token, rec.Code)
			}
		}
	}
	if got := e.jobsWithExternalID("p/job"); got != 1 {
		t.Fatalf("unauthenticated requests changed the job count to %d", got)
	}
}

// ---- upsert --------------------------------------------------------------

func TestPutCreatesWith201ThenUpdatesWith200(t *testing.T) {
	e := newEnv(t)
	if rec := e.put("p/job", e.putBody("first")); rec.Code != http.StatusCreated {
		t.Fatalf("first PUT = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if rec := e.put("p/job", e.putBody("first")); rec.Code != http.StatusOK {
		t.Fatalf("second PUT = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := e.jobsWithExternalID("p/job"); got != 1 {
		t.Fatalf("after two PUTs there are %d jobs with the id, want 1", got)
	}
}

func TestPutReplacesTheStoredFields(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("first"))
	body := e.putBody("renamed")
	body["expression"] = "15 4 * * 1"
	body["timezone"] = "America/New_York"
	body["timeout_ms"] = 60000
	body["retry"] = map[string]any{"attempts": 3, "backoff_ms": 5000}
	body["resolver_url"] = e.control.srv.URL + "/other"
	if rec := e.put("p/job", body); rec.Code != http.StatusOK {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	got := e.storedJob("p/job")
	if got.Name != "renamed" || got.Expression != "15 4 * * 1" || got.Timezone != "America/New_York" ||
		got.TimeoutMs != 60000 || got.Retry != (models.Retry{Attempts: 3, BackoffMs: 5000}) ||
		got.ResolverURL != e.control.srv.URL+"/other" {
		t.Fatalf("stored job after update = %+v", got)
	}
}

func TestExternalIDWithEncodedSlashesRoundTrips(t *testing.T) {
	e := newEnv(t)
	id := "proj/env/nightly-digest"
	path := "/api/jobs/by-external-id/proj%2Fenv%2Fnightly-digest"
	if rec := e.authed(http.MethodPut, path, e.putBody("digest")); rec.Code != http.StatusCreated {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	j := e.storedJob(id)
	if j.ExternalID == nil || *j.ExternalID != id {
		t.Fatalf("stored external id = %v, want %q", j.ExternalID, id)
	}
	rec := e.authed(http.MethodGet, path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	var v models.JobView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.ExternalID == nil || *v.ExternalID != id {
		t.Fatalf("GET external_id = %v, want %q", v.ExternalID, id)
	}
	if rec := e.authed(http.MethodGet, "/api/jobs/by-external-id/proj", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET of the prefix 'proj' = %d, want 404", rec.Code)
	}
}

func TestPutRequiresNameExpressionAndResolverURL(t *testing.T) {
	shared := newEnv(t)
	for _, field := range []string{"name", "expression", "resolver_url"} {
		t.Run(field, func(t *testing.T) {
			e := shared.in(t)
			before := e.jobCount()
			body := e.putBody("job")
			delete(body, field)
			if rec := e.put("p/missing-"+field, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT without %s = %d %s, want 400", field, rec.Code, rec.Body.String())
			}
			if n := e.jobCount(); n != before {
				t.Fatalf("rejected PUT changed the job count from %d to %d", before, n)
			}
		})
	}
}

func invalidPutCases(e *env) map[string]func(map[string]any) {
	return map[string]func(map[string]any){
		"bad cron":              func(b map[string]any) { b["expression"] = "every day at nine" },
		"out of range cron":     func(b map[string]any) { b["expression"] = "0 24 * * *" },
		"bad zone":              func(b map[string]any) { b["timezone"] = "Mars/Olympus_Mons" },
		"CRON_TZ in expression": func(b map[string]any) { b["expression"] = "CRON_TZ=Asia/Tokyo 0 3 * * *" },
		"TZ in expression":      func(b map[string]any) { b["expression"] = "TZ=Asia/Tokyo 0 3 * * *" },
		"attempts above three":  func(b map[string]any) { b["retry"] = map[string]any{"attempts": 4, "backoff_ms": 1000} },
		"negative attempts":     func(b map[string]any) { b["retry"] = map[string]any{"attempts": -1, "backoff_ms": 1000} },
		"backoff below 1000":    func(b map[string]any) { b["retry"] = map[string]any{"attempts": 1, "backoff_ms": 999} },
		"backoff above 600000":  func(b map[string]any) { b["retry"] = map[string]any{"attempts": 1, "backoff_ms": 600001} },
		"timeout below 1000":    func(b map[string]any) { b["timeout_ms"] = 999 },
		"timeout above 900000":  func(b map[string]any) { b["timeout_ms"] = 900001 },
		"unknown concurrency":   func(b map[string]any) { b["concurrency"] = "sometimes" },
		"resolver other origin": func(b map[string]any) { b["resolver_url"] = "http://127.0.0.1:1/resolve" },
		"resolver other scheme": func(b map[string]any) {
			b["resolver_url"] = strings.Replace(e.control.srv.URL, "http://", "https://", 1) + "/r"
		},
		"resolver userinfo host": func(b map[string]any) { b["resolver_url"] = e.control.srv.URL + "@evil.test/r" },
		"resolver not a url":     func(b map[string]any) { b["resolver_url"] = "::nope" },
	}
}

func TestPutRejectsInvalidInputAndWritesNothing(t *testing.T) {
	shared := newEnv(t)
	for name, mutate := range invalidPutCases(shared) {
		t.Run(name, func(t *testing.T) {
			e := shared.in(t)
			before := e.jobCount()
			body := e.putBody("job")
			mutate(body)
			if rec := e.put("p/new-"+name, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if n := e.jobCount(); n != before {
				t.Fatalf("rejected PUT changed the job count from %d to %d", before, n)
			}
		})
	}
}

func TestInvalidPutLeavesAnExistingJobUnchanged(t *testing.T) {
	shared := newEnv(t)
	for name, mutate := range invalidPutCases(shared) {
		t.Run(name, func(t *testing.T) {
			e := shared.in(t)
			id := "p/existing-" + name
			e.mustPut(id, e.putBody("original"))
			before := e.storedJob(id)
			body := e.putBody("changed")
			mutate(body)
			if rec := e.put(id, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT = %d %s, want 400", rec.Code, rec.Body.String())
			}
			after := e.storedJob(id)
			if after.Name != before.Name || after.Expression != before.Expression || after.Timezone != before.Timezone ||
				after.Retry != before.Retry || after.TimeoutMs != before.TimeoutMs || after.ResolverURL != before.ResolverURL ||
				after.Concurrency != before.Concurrency {
				t.Fatalf("rejected PUT changed the job: before %+v, after %+v", before, after)
			}
		})
	}
}

func TestPutAcceptsTheBoundaryValues(t *testing.T) {
	cases := map[string]func(map[string]any){
		"timeout 1000":           func(b map[string]any) { b["timeout_ms"] = 1000 },
		"timeout 900000":         func(b map[string]any) { b["timeout_ms"] = 900000 },
		"attempts 3 backoff max": func(b map[string]any) { b["retry"] = map[string]any{"attempts": 3, "backoff_ms": 600000} },
		"attempts 1 backoff min": func(b map[string]any) { b["retry"] = map[string]any{"attempts": 1, "backoff_ms": 1000} },
		"no retry no backoff":    func(b map[string]any) { b["retry"] = map[string]any{"attempts": 0, "backoff_ms": 0} },
		"skip concurrency":       func(b map[string]any) { b["concurrency"] = "skip" },
	}
	shared := newEnv(t)
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := shared.in(t)
			body := e.putBody("job")
			mutate(body)
			if rec := e.put("p/boundary-"+name, body); rec.Code != http.StatusCreated {
				t.Fatalf("PUT = %d %s, want 201", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPutWithoutAConfiguredOriginIsRejected(t *testing.T) {
	e := newEnvWith(t, envOptions{noOrigin: true})
	if rec := e.put("p/job", e.putBody("job")); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT with PICRON_RESOLVER_ORIGIN unset = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if n := e.jobCount(); n != 0 {
		t.Fatalf("rejected PUT wrote %d jobs", n)
	}
}

func TestPutDefaultsConcurrencyToSkip(t *testing.T) {
	e := newEnv(t)
	body := e.putBody("job")
	delete(body, "concurrency")
	e.mustPut("p/job", body)
	if got := e.storedJob("p/job").Concurrency; got != models.ConcurrencySkip {
		t.Fatalf("concurrency = %q, want skip", got)
	}
}

func TestPutWithEnabledFalseIsNotScheduled(t *testing.T) {
	e := newEnv(t)
	body := e.putBody("job")
	body["enabled"] = false
	if rec := e.put("p/off", body); rec.Code != http.StatusCreated {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	j := e.storedJob("p/off")
	if j.Enabled {
		t.Fatal("stored job is enabled, want disabled")
	}
	if next := e.sc.NextRun(j.ID); next != nil {
		t.Fatalf("disabled job has next run %v, want none", next)
	}
	if v := e.view("p/off"); v.Enabled || v.NextRun != nil {
		t.Fatalf("GET = enabled %v next_run %v, want false and none", v.Enabled, v.NextRun)
	}
}

func TestPutWithEnabledTrueIsScheduled(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/on", e.putBody("job"))
	j := e.storedJob("p/on")
	if next := e.sc.NextRun(j.ID); next == nil {
		t.Fatal("enabled job has no next run")
	}
}

func TestPutDisablingAScheduledJobUnschedulesIt(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	body := e.putBody("job")
	body["enabled"] = false
	e.mustPut("p/job", body)
	if next := e.sc.NextRun(e.storedJob("p/job").ID); next != nil {
		t.Fatalf("job disabled by update still has next run %v", next)
	}
}

func TestScheduledNextRunIsInTheJobsZone(t *testing.T) {
	e := newEnv(t)
	body := e.putBody("job")
	body["expression"] = "0 9 * * *"
	body["timezone"] = "Asia/Tokyo"
	e.mustPut("p/tokyo", body)
	next := e.sc.NextRun(e.storedJob("p/tokyo").ID)
	if next == nil {
		t.Fatal("no next run")
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(tokyo)
	want := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, tokyo)
	if !want.After(now) {
		want = want.AddDate(0, 0, 1)
	}
	if !next.Equal(want) {
		t.Fatalf("next run = %v, want %v (09:00 Tokyo)", next.UTC(), want.UTC())
	}
}

// ---- get / delete --------------------------------------------------------

func TestGetUnknownExternalIDIs404(t *testing.T) {
	e := newEnv(t)
	if rec := e.authed(http.MethodGet, extPath("no/such/job"), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET unknown = %d, want 404", rec.Code)
	}
}

func TestDeleteIs204AndRemovesTheJob(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	id := e.storedJob("p/job").ID
	if rec := e.authed(http.MethodDelete, extPath("p/job"), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", rec.Code)
	}
	if rec := e.authed(http.MethodGet, extPath("p/job"), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE = %d, want 404", rec.Code)
	}
	if next := e.sc.NextRun(id); next != nil {
		t.Fatalf("deleted job still scheduled at %v", next)
	}
}

func TestDeleteOfAnUnknownIDIs204(t *testing.T) {
	e := newEnv(t)
	if rec := e.authed(http.MethodDelete, extPath("no/such/job"), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE unknown = %d, want 204", rec.Code)
	}
}

// ---- trigger -------------------------------------------------------------

func TestTriggerStartsARunNow(t *testing.T) {
	e := newEnv(t)
	tg := newHeld(t, "ok", 0)
	tg.open()
	e.control.set(func(int) (int, string) { return http.StatusOK, answerFor(t, tg.srv.URL) })
	e.mustPut("p/job", e.putBody("job"))
	if rec := e.authed(http.MethodPost, extPath("p/job")+"/trigger", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("trigger = %d %s, want 202", rec.Code, rec.Body.String())
	}
	waitFor(t, "the target to be fired", func() bool { return tg.hits.Load() == 1 })
}

func TestTriggerWhileRunningUnderSkipReportsSkipped(t *testing.T) {
	e := newEnv(t)
	tg := newHeld(t, "ok", 0)
	e.control.set(func(int) (int, string) { return http.StatusOK, answerFor(t, tg.srv.URL) })
	body := e.putBody("job")
	body["concurrency"] = "skip"
	e.mustPut("p/job", body)

	if rec := e.authed(http.MethodPost, extPath("p/job")+"/trigger", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("first trigger = %d, want 202", rec.Code)
	}
	waitFor(t, "the first run to be in flight", func() bool { return tg.hits.Load() == 1 })
	rec := e.authed(http.MethodPost, extPath("p/job")+"/trigger", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second trigger = %d %s, want 409", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Status != "skipped" {
		t.Fatalf("second trigger body = %q, want {\"status\":\"skipped\"}", rec.Body.String())
	}
	tg.open()
	waitFor(t, "a skipped run in history", func() bool {
		for _, r := range e.history("p/job", "") {
			if r.Status == models.OutcomeSkipped && r.Trigger == models.TriggerManual {
				return true
			}
		}
		return false
	})
	if got := tg.hits.Load(); got != 1 {
		t.Fatalf("target fired %d times, want 1", got)
	}
}

// ---- history -------------------------------------------------------------

func TestHistoryShowsARunWithItsAttemptsNested(t *testing.T) {
	e := newEnv(t)
	big := strings.Repeat("0123456789abcdef", 320) // 5120 bytes
	tg := newHeld(t, big, 60*time.Millisecond)
	tg.open()
	e.control.set(func(n int) (int, string) {
		if n == 1 {
			return http.StatusServiceUnavailable, `{}`
		}
		return http.StatusOK, answerFor(t, tg.srv.URL)
	})
	body := e.putBody("job")
	body["retry"] = map[string]any{"attempts": 2, "backoff_ms": 1000}
	e.mustPut("p/job", body)
	if rec := e.authed(http.MethodPost, extPath("p/job")+"/trigger", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("trigger = %d", rec.Code)
	}

	var runs []models.Run
	waitFor(t, "the run to finish", func() bool {
		runs = e.history("p/job", "")
		return len(runs) == 1 && runs[0].Status == models.OutcomeSuccess
	})
	r := runs[0]
	if r.ID == "" {
		t.Error("run has no id")
	}
	if r.Trigger != models.TriggerManual {
		t.Errorf("trigger = %q, want manual", r.Trigger)
	}
	if r.Attempt != 2 {
		t.Errorf("attempt (count) = %d, want 2", r.Attempt)
	}
	if r.HTTPStatus != http.StatusOK {
		t.Errorf("http_status = %d, want 200", r.HTTPStatus)
	}
	if len(r.Attempts) != 2 || r.Attempts[0].Attempt != 1 || r.Attempts[1].Attempt != 2 {
		t.Fatalf("attempts = %+v, want attempts 1 then 2", r.Attempts)
	}
	if r.Attempts[0].Status == models.OutcomeSuccess || r.Attempts[1].Status != models.OutcomeSuccess {
		t.Errorf("attempt statuses = %q, %q; want a failure then success", r.Attempts[0].Status, r.Attempts[1].Status)
	}
	if r.Duration < 50 {
		t.Errorf("duration_ms = %d, want at least the target's 60 ms", r.Duration)
	}
	if sum := r.Attempts[0].Duration + r.Attempts[1].Duration; r.Duration != sum {
		t.Errorf("run duration_ms = %d, want the attempts' sum %d", r.Duration, sum)
	}
	if r.Response != big[:2048] {
		t.Errorf("response is %d bytes, want the first 2048 bytes of the target's body", len(r.Response))
	}
	if r.Attempts[1].Response != big[:2048] {
		t.Errorf("attempt 2 response is %d bytes, want the first 2048", len(r.Attempts[1].Response))
	}
}

func TestHistoryOfAFullyFailedRunHasEveryAttempt(t *testing.T) {
	e := newEnv(t)
	e.control.set(func(int) (int, string) { return http.StatusOK, answerFor(t, "http://127.0.0.1:1/dead") })
	body := e.putBody("job")
	body["retry"] = map[string]any{"attempts": 3, "backoff_ms": 1000}
	e.mustPut("p/job", body)
	e.authed(http.MethodPost, extPath("p/job")+"/trigger", nil)
	var runs []models.Run
	waitFor(t, "the run to finish", func() bool {
		runs = e.history("p/job", "")
		return len(runs) == 1 && len(runs[0].Attempts) == 4
	})
	if runs[0].Status != models.OutcomeFailed || runs[0].Attempt != 4 {
		t.Fatalf("run = status %q attempt %d, want failed after 4", runs[0].Status, runs[0].Attempt)
	}
	for i, a := range runs[0].Attempts {
		if a.Attempt != i+1 {
			t.Errorf("attempts[%d].attempt = %d, want %d", i, a.Attempt, i+1)
		}
	}
}

func (e *env) logRun(jobID, runID, outcome string, attempts int, at time.Time) {
	e.t.Helper()
	for a := 1; a <= attempts; a++ {
		status := 200
		if outcome != models.OutcomeSuccess {
			status = 500
		}
		if err := e.st.LogExecution(&models.Execution{
			ID: fmt.Sprintf("%s-a%d", runID, a), JobID: jobID, RunID: runID, Status: status, Duration: 10,
			StartedAt: at.Add(time.Duration(a) * time.Millisecond), Attempt: a, Trigger: models.TriggerSchedule, Outcome: outcome,
		}); err != nil {
			e.t.Fatalf("LogExecution: %v", err)
		}
	}
}

func TestHistoryLimitCountsRunsNotAttempts(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	id := e.storedJob("p/job").ID
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		e.logRun(id, fmt.Sprintf("run-%d", i), models.OutcomeFailed, 2, base.Add(time.Duration(i)*time.Minute))
	}
	runs := e.history("p/job", "?limit=2")
	if len(runs) != 2 {
		t.Fatalf("limit=2 returned %d runs, want 2", len(runs))
	}
	if runs[0].ID != "run-2" || runs[1].ID != "run-1" {
		t.Errorf("run ids = %q, %q; want run-2, run-1 (newest first)", runs[0].ID, runs[1].ID)
	}
	for _, r := range runs {
		if len(r.Attempts) != 2 {
			t.Errorf("run %s has %d attempts, want 2", r.ID, len(r.Attempts))
		}
	}
}

func TestHistoryLimitDefaultsTo50AndCapsAt500(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	id := e.storedJob("p/job").ID
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 520; i++ {
		e.logRun(id, fmt.Sprintf("run-%03d", i), models.OutcomeSuccess, 1, base.Add(time.Duration(i)*time.Minute))
	}
	cases := map[string]int{"": 50, "?limit=7": 7, "?limit=500": 500, "?limit=501": 500, "?limit=100000": 500, "?limit=abc": 50}
	for q, want := range cases {
		if got := len(e.history("p/job", q)); got != want {
			t.Errorf("history%s returned %d runs, want %d", q, got, want)
		}
	}
	runs := e.history("p/job", "?limit=500")
	if runs[0].ID != "run-519" {
		t.Errorf("first run = %q, want the newest run-519", runs[0].ID)
	}
	for i := 1; i < len(runs); i++ {
		if !runs[i].StartedAt.Before(runs[i-1].StartedAt) {
			t.Fatalf("runs not newest first at %d: %v then %v", i, runs[i-1].StartedAt, runs[i].StartedAt)
		}
	}
}

func TestParseLimit(t *testing.T) {
	cases := map[string]int{"": 50, "abc": 50, "1": 1, "50": 50, "499": 499, "500": 500, "501": 500, "99999": 500}
	for in, want := range cases {
		if got := server.ParseLimit(in); got != want {
			t.Errorf("ParseLimit(%q) = %d, want %d", in, got, want)
		}
	}
}

// ---- last run ignores skipped runs ---------------------------------------

func TestSkippedRunNeverBecomesTheLastRun(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("job"))
	id := e.storedJob("p/job").ID
	failedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := e.st.LogExecution(&models.Execution{
		ID: "real-a1", JobID: id, RunID: "real", Status: 502, Error: "bad gateway", Duration: 15,
		StartedAt: failedAt, Attempt: 1, Trigger: models.TriggerSchedule, Outcome: models.OutcomeFailed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LogExecution(&models.Execution{
		ID: "skip-a1", JobID: id, RunID: "skip", StartedAt: failedAt.Add(time.Minute),
		Attempt: 1, Trigger: models.TriggerSchedule, Outcome: models.OutcomeSkipped,
	}); err != nil {
		t.Fatal(err)
	}

	v := e.view("p/job")
	if v.LastStatus == nil || *v.LastStatus != 502 {
		t.Errorf("last_status = %v, want 502 from the last non-skipped run", v.LastStatus)
	}
	if v.LastError != "bad gateway" {
		t.Errorf("last_error = %q, want %q", v.LastError, "bad gateway")
	}
	if v.LastOutcome != models.OutcomeFailed {
		t.Errorf("last_outcome = %q, want failed", v.LastOutcome)
	}
	if v.LastRun == nil || !v.LastRun.Equal(failedAt) {
		t.Errorf("last_run = %v, want %v", v.LastRun, failedAt)
	}

	rec := e.authed(http.MethodGet, "/api/jobs?external=1", nil)
	var list []models.JobView
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list = %s (%v)", rec.Body.String(), err)
	}
	if list[0].LastStatus == nil || *list[0].LastStatus != 502 || list[0].LastError != "bad gateway" {
		t.Errorf("listed last_status=%v last_error=%q, want 502 and bad gateway", list[0].LastStatus, list[0].LastError)
	}
	if runs := e.history("p/job", ""); len(runs) != 2 || runs[0].Status != models.OutcomeSkipped {
		t.Errorf("history = %+v, want the skipped run listed first", runs)
	}
}

// ---- listing and the legacy create route ---------------------------------

func legacyBody(target string) map[string]any {
	return map[string]any{"name": "legacy", "expression": "0 3 * * *", "url": target, "method": "POST", "timeout": 30}
}

func TestExternalListingShowsOnlyResolverJobs(t *testing.T) {
	e := newEnv(t)
	e.mustPut("p/job", e.putBody("resolver"))
	if rec := e.authed(http.MethodPost, "/api/jobs", legacyBody("http://127.0.0.1:1/hook")); rec.Code != http.StatusCreated {
		t.Fatalf("legacy create = %d %s", rec.Code, rec.Body.String())
	}
	var ext []models.JobView
	rec := e.authed(http.MethodGet, "/api/jobs?external=1", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &ext); err != nil {
		t.Fatal(err)
	}
	if len(ext) != 1 || ext[0].ResolverURL == "" {
		t.Fatalf("external listing = %+v, want only the resolver job", ext)
	}
	var all []models.JobView
	rec = e.authed(http.MethodGet, "/api/jobs", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("full listing has %d jobs, want 2", len(all))
	}
}

func TestLegacyCreateHonoursEnabledFalse(t *testing.T) {
	e := newEnv(t)
	body := legacyBody("http://127.0.0.1:1/hook")
	body["enabled"] = false
	rec := e.authed(http.MethodPost, "/api/jobs", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var j models.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if j.Enabled {
		t.Error("response says enabled, want disabled")
	}
	stored, err := e.st.GetJob(j.ID)
	if err != nil || stored == nil || stored.Enabled {
		t.Fatalf("stored job = (%+v, %v), want disabled", stored, err)
	}
	if next := e.sc.NextRun(j.ID); next != nil {
		t.Fatalf("disabled legacy job scheduled at %v", next)
	}
}

func TestLegacyCreateWithoutEnabledIsEnabledAndAllow(t *testing.T) {
	e := newEnv(t)
	rec := e.authed(http.MethodPost, "/api/jobs", legacyBody("http://127.0.0.1:1/hook"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var j models.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	stored, err := e.st.GetJob(j.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !stored.Enabled {
		t.Error("omitted enabled stored as disabled")
	}
	if e.sc.NextRun(j.ID) == nil {
		t.Error("enabled legacy job is not scheduled")
	}
	if stored.Concurrency != models.ConcurrencyAllow {
		t.Errorf("concurrency = %q, want allow", stored.Concurrency)
	}
}

func TestLegacyCreateNeverMakesAResolverJob(t *testing.T) {
	e := newEnv(t)
	body := legacyBody("http://127.0.0.1:1/hook")
	body["resolver_url"] = e.control.srv.URL + "/resolve"
	rec := e.authed(http.MethodPost, "/api/jobs", body)
	switch rec.Code {
	case http.StatusBadRequest:
		if n := e.jobCount(); n != 0 {
			t.Fatalf("rejected create wrote %d jobs", n)
		}
	case http.StatusCreated:
		var j models.Job
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatal(err)
		}
		stored, err := e.st.GetJob(j.ID)
		if err != nil || stored == nil || stored.ResolverURL != "" {
			t.Fatalf("legacy create stored resolver_url %q", stored.ResolverURL)
		}
		views, err := e.st.ListResolverJobsWithStatus()
		if err != nil || len(views) != 0 {
			t.Fatalf("resolver listing = %d jobs (%v), want 0", len(views), err)
		}
	default:
		t.Fatalf("create with resolver_url = %d %s, want 400 or 201 without the resolver", rec.Code, rec.Body.String())
	}
}

func TestLegacyCreateAppliesRetryAndTimeoutBounds(t *testing.T) {
	cases := map[string]func(map[string]any){
		"attempts above three": func(b map[string]any) { b["retry"] = map[string]any{"attempts": 4, "backoff_ms": 1000} },
		"backoff below 1000":   func(b map[string]any) { b["retry"] = map[string]any{"attempts": 1, "backoff_ms": 999} },
		"timeout_ms below":     func(b map[string]any) { b["timeout_ms"] = 999 },
		"timeout_ms above":     func(b map[string]any) { b["timeout_ms"] = 900001 },
		"bad zone":             func(b map[string]any) { b["timezone"] = "Mars/Olympus_Mons" },
		"bad concurrency":      func(b map[string]any) { b["concurrency"] = "sometimes" },
	}
	shared := newEnv(t)
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := shared.in(t)
			body := legacyBody("http://127.0.0.1:1/hook")
			mutate(body)
			if rec := e.authed(http.MethodPost, "/api/jobs", body); rec.Code != http.StatusBadRequest {
				t.Fatalf("create = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if n := e.jobCount(); n != 0 {
				t.Fatalf("rejected create wrote %d jobs", n)
			}
		})
	}
}
