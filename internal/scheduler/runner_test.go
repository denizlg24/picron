package scheduler_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"picron/internal/metrics"
	"picron/internal/models"
	"picron/internal/oauth"
	"picron/internal/resolver"
	"picron/internal/scheduler"
	"picron/internal/store"
)

// ---- collaborators -------------------------------------------------------

type staticTokens struct{ token string }

func (s staticTokens) Token(context.Context) (string, error) { return s.token, nil }

// recorder forwards to the real store and keeps a copy of every row, so a test
// can assert on attempt rows without depending on the history read shape.
type recorder struct {
	st   *store.Store
	mu   sync.Mutex
	rows []models.Execution
}

func (r *recorder) LogExecution(e *models.Execution) error {
	r.mu.Lock()
	r.rows = append(r.rows, *e)
	r.mu.Unlock()
	return r.st.LogExecution(e)
}

func (r *recorder) all() []models.Execution {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]models.Execution(nil), r.rows...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Attempt < out[j].Attempt })
	return out
}

type sleepLog struct {
	mu     sync.Mutex
	sleeps []time.Duration
}

func (s *sleepLog) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	s.sleeps = append(s.sleeps, d)
	s.mu.Unlock()
	return nil
}

func (s *sleepLog) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.sleeps...)
}

type countingResolver struct{ calls atomic.Int32 }

func (c *countingResolver) Resolve(context.Context, string, string, int) (*resolver.Resolved, error) {
	c.calls.Add(1)
	return nil, &resolver.Error{Msg: "should not be called", Permanent: true}
}

// ---- servers -------------------------------------------------------------

type hit struct {
	method  string
	path    string
	query   string
	host    string
	headers http.Header
	body    string
}

type target struct {
	srv   *httptest.Server
	mu    sync.Mutex
	hits  []hit
	count atomic.Int32
}

func newTarget(t *testing.T, status int, respBody string) *target {
	t.Helper()
	tg := &target{}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		tg.mu.Lock()
		tg.hits = append(tg.hits, hit{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Clone(), string(b)})
		tg.mu.Unlock()
		tg.count.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(tg.srv.Close)
	return tg
}

func (tg *target) only(t *testing.T) hit {
	t.Helper()
	tg.mu.Lock()
	defer tg.mu.Unlock()
	if len(tg.hits) != 1 {
		t.Fatalf("target hit %d times, want 1", len(tg.hits))
	}
	return tg.hits[0]
}

type resolverCall struct {
	auth    string
	trigger string
	attempt int
}

type resolverSrv struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls []resolverCall
	// answer decides the response for the n-th (1-based) call.
	answer func(n int) (int, string)
}

func newResolverSrv(t *testing.T, answer func(n int) (int, string)) *resolverSrv {
	t.Helper()
	rs := &resolverSrv{answer: answer}
	rs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Trigger string `json:"trigger"`
			Attempt int    `json:"attempt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rs.mu.Lock()
		rs.calls = append(rs.calls, resolverCall{r.Header.Get("Authorization"), body.Trigger, body.Attempt})
		n := len(rs.calls)
		rs.mu.Unlock()
		code, payload := rs.answer(n)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

func (rs *resolverSrv) all() []resolverCall {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]resolverCall(nil), rs.calls...)
}

func answerJSON(t *testing.T, url, method string, headers map[string]string, body *string, timeoutMs int) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"url": url, "method": method, "headers": headers, "body": body, "timeoutMs": timeoutMs})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func always(code int, payload string) func(int) (int, string) {
	return func(int) (int, string) { return code, payload }
}

func closedURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	return u
}

// ---- harness -------------------------------------------------------------

type harness struct {
	st     *store.Store
	dbPath string
	rec    *recorder
	reg    *metrics.Registry
	sleeps *sleepLog
	res    *resolver.Client
	runner *scheduler.Runner
}

func newHarness(t *testing.T, tokens oauth.TokenSource) *harness {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "picron.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	h := &harness{st: st, dbPath: dbPath, rec: &recorder{st: st}, reg: metrics.New(), sleeps: &sleepLog{}}
	t.Cleanup(func() { _ = h.st.Close() })
	h.res = &resolver.Client{HTTP: &http.Client{}, Tokens: tokens}
	h.runner = scheduler.NewRunner(&http.Client{}, h.res, h.rec, h.reg)
	h.runner.Sleep = h.sleeps.sleep
	return h
}

func (h *harness) legacyJob(t *testing.T, url, method string, headers map[string]string, body string) models.Job {
	t.Helper()
	j := &models.Job{
		Name: "legacy", Expression: "0 0 1 1 *", URL: url, Method: method, Headers: headers, Body: body,
		Enabled: true, Timeout: 5, Timezone: "UTC", Concurrency: models.ConcurrencyAllow,
	}
	if err := h.st.CreateJob(j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return *j
}

// resolverJob stores a resolver job and pins the client's origin to its URL.
func (h *harness) resolverJob(t *testing.T, externalID, resolverURL string, retry models.Retry) models.Job {
	t.Helper()
	h.res.Origin = originOf(t, resolverURL)
	j := &models.Job{
		Name: "resolver", Expression: "0 0 1 1 *", Enabled: true, Timezone: "UTC",
		Concurrency: models.ConcurrencyAllow, Retry: retry, ResolverURL: resolverURL, TimeoutMs: 5000,
	}
	if _, err := h.st.UpsertByExternalID(externalID, j); err != nil {
		t.Fatalf("UpsertByExternalID: %v", err)
	}
	got, err := h.st.GetJobByExternalID(externalID)
	if err != nil || got == nil {
		t.Fatalf("GetJobByExternalID: (%v, %v)", got, err)
	}
	return *got
}

func originOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		t.Fatalf("fixture URL %q has no explicit port", raw)
	}
	return u.Scheme + "://" + u.Host
}

func (h *harness) metricsText() string {
	var b bytes.Buffer
	h.reg.WriteText(&b)
	return b.String()
}

// dumpDB closes the store and returns every stored cell plus the raw bytes of
// the database files, so a secret anywhere on disk is found.
func (h *harness) dumpDB(t *testing.T) string {
	t.Helper()
	if err := h.st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var all strings.Builder
	tables, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		if err := tables.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	tables.Close()
	for _, name := range names {
		rows, err := db.Query(fmt.Sprintf(`SELECT * FROM "%s"`, name))
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				fmt.Fprintf(&all, "%s\n", v)
			}
		}
		rows.Close()
	}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		if b, err := os.ReadFile(h.dbPath + suffix); err == nil {
			all.Write(b)
		}
	}
	return all.String()
}

// ---- legacy jobs ---------------------------------------------------------

func TestLegacyJobFiresItsStoredRequest(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	res := &countingResolver{}
	h.runner.Resolver = res
	tg := newTarget(t, http.StatusOK, "ok")
	j := h.legacyJob(t, tg.srv.URL+"/hook?x=1", http.MethodPatch, map[string]string{"X-Api-Key": "k1"}, `{"a":1}`)

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeSuccess {
		t.Fatalf("outcome = %q, want success", out)
	}
	got := tg.only(t)
	if got.method != http.MethodPatch || got.path != "/hook" || got.query != "x=1" || got.body != `{"a":1}` || got.headers.Get("X-Api-Key") != "k1" {
		t.Fatalf("target received %+v", got)
	}
	if res.calls.Load() != 0 {
		t.Fatalf("resolver called %d times for a legacy job, want 0", res.calls.Load())
	}
}

func TestLegacyJobRunsWithoutOAuthConfig(t *testing.T) {
	tokens := oauth.NewTokenSource(oauth.Config{}, &http.Client{}, time.Now)
	h := newHarness(t, tokens)
	tg := newTarget(t, http.StatusOK, "ok")
	j := h.legacyJob(t, tg.srv.URL, http.MethodGet, nil, "")
	if out := h.runner.Run(context.Background(), j, models.TriggerSchedule); out != models.OutcomeSuccess {
		t.Fatalf("outcome = %q, want success", out)
	}
	if tg.count.Load() != 1 {
		t.Fatalf("target hit %d times, want 1", tg.count.Load())
	}
}

// ---- resolver jobs: the happy path ---------------------------------------

func TestResolverJobPostsTriggerAndAttemptWithBearer(t *testing.T) {
	h := newHarness(t, staticTokens{"tok-abc"})
	tg := newTarget(t, http.StatusOK, "ok")
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, tg.srv.URL, "POST", nil, nil, 5000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})

	h.runner.Run(context.Background(), j, models.TriggerSchedule)
	calls := rs.all()
	if len(calls) != 1 {
		t.Fatalf("resolver called %d times, want 1", len(calls))
	}
	if calls[0] != (resolverCall{auth: "Bearer tok-abc", trigger: "schedule", attempt: 1}) {
		t.Fatalf("resolver call = %+v", calls[0])
	}
}

func TestResolverJobFiresExactlyTheResolvedRequest(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	body := `{"payload":true}`
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, tg.srv.URL+"/deliver?sig=1", "PUT",
		map[string]string{"X-Signature": "sig-value", "Content-Type": "application/json"}, &body, 5000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeSuccess {
		t.Fatalf("outcome = %q, want success", out)
	}
	got := tg.only(t)
	if got.method != "PUT" || got.path != "/deliver" || got.query != "sig=1" || got.body != body {
		t.Errorf("target received method=%s path=%s query=%s body=%q", got.method, got.path, got.query, got.body)
	}
	if got.headers.Get("X-Signature") != "sig-value" || got.headers.Get("Content-Type") != "application/json" {
		t.Errorf("target headers = %v", got.headers)
	}
}

func TestResolverNullBodyFiresAnEmptyBody(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, tg.srv.URL, "POST", map[string]string{}, nil, 5000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})
	h.runner.Run(context.Background(), j, models.TriggerManual)
	if got := tg.only(t); got.body != "" {
		t.Fatalf("body = %q, want empty", got.body)
	}
}

func TestResolvedHostHeaderReachesTheTarget(t *testing.T) {
	for _, key := range []string{"Host", "host", "HOST"} {
		t.Run(key, func(t *testing.T) {
			h := newHarness(t, staticTokens{"t"})
			tg := newTarget(t, http.StatusOK, "ok")
			rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, tg.srv.URL, "GET",
				map[string]string{key: "virtual.example.test"}, nil, 5000)))
			j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})
			h.runner.Run(context.Background(), j, models.TriggerManual)
			if got := tg.only(t); got.host != "virtual.example.test" {
				t.Fatalf("target saw Host %q, want virtual.example.test", got.host)
			}
		})
	}
}

func TestResolvedTimeoutBoundsTheFire(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(4 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, slow.URL, "GET", nil, nil, 1000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})

	start := time.Now()
	out := h.runner.Run(context.Background(), j, models.TriggerManual)
	if out != models.OutcomeFailed {
		t.Fatalf("outcome = %q, want failed for a fire past its 1000 ms timeoutMs", out)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("run took %v; the 1000 ms timeoutMs was not applied", el)
	}
}

// ---- permanent resolve failures ------------------------------------------

func TestResolver4xxEndsResolveFailedWithoutRetry(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			h := newHarness(t, staticTokens{"t"})
			rs := newResolverSrv(t, always(code, `{"error":"no"}`))
			j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 1000})

			if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
				t.Fatalf("outcome = %q, want resolve_failed", out)
			}
			if n := len(rs.all()); n != 1 {
				t.Fatalf("resolver called %d times, want exactly 1", n)
			}
			if s := h.sleeps.all(); len(s) != 0 {
				t.Fatalf("backoff slept %v, want no retry", s)
			}
			rows := h.rec.all()
			if len(rows) != 1 || rows[0].Attempt != 1 || rows[0].Outcome != models.OutcomeResolveFailed {
				t.Fatalf("recorded rows = %+v, want one attempt-1 resolve_failed row", rows)
			}
		})
	}
}

func TestInvalidResolverAnswerEndsResolveFailedWithoutRetry(t *testing.T) {
	answers := map[string]string{
		"not json":     `not json at all`,
		"no url":       `{"method":"POST","headers":{},"body":null,"timeoutMs":1000}`,
		"numeric body": `{"url":"http://127.0.0.1:1/x","method":"POST","headers":{},"body":5,"timeoutMs":1000}`,
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, staticTokens{"t"})
			rs := newResolverSrv(t, always(http.StatusOK, answer))
			j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 1000})
			if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
				t.Fatalf("outcome = %q, want resolve_failed", out)
			}
			if n := len(rs.all()); n != 1 {
				t.Fatalf("resolver called %d times, want exactly 1", n)
			}
		})
	}
}

// ---- transient failures --------------------------------------------------

func attemptsOf(rows []models.Execution) []int {
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = r.Attempt
	}
	return out
}

func TestResolver5xxIsRetriedWithDoublingBackoffThenResolveFailed(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	rs := newResolverSrv(t, always(http.StatusServiceUnavailable, `{"error":"later"}`))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 2, BackoffMs: 1000})

	if out := h.runner.Run(context.Background(), j, models.TriggerSchedule); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed (last attempt failed in the resolve step)", out)
	}
	calls := rs.all()
	if len(calls) != 3 {
		t.Fatalf("resolver called %d times, want 3 (1 + 2 retries)", len(calls))
	}
	for i, c := range calls {
		if c.attempt != i+1 || c.trigger != "schedule" {
			t.Errorf("call %d sent attempt=%d trigger=%q, want attempt=%d trigger=schedule", i, c.attempt, c.trigger, i+1)
		}
	}
	if got, want := h.sleeps.all(), []time.Duration{time.Second, 2 * time.Second}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("backoff sleeps = %v, want %v", got, want)
	}
	rows := h.rec.all()
	if fmt.Sprint(attemptsOf(rows)) != "[1 2 3]" {
		t.Fatalf("recorded attempts = %v, want [1 2 3]", attemptsOf(rows))
	}
}

func TestResolverNetworkErrorIsRetriedThenResolveFailed(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	j := h.resolverJob(t, "p/job", closedURL(t), models.Retry{Attempts: 1, BackoffMs: 1000})
	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if fmt.Sprint(attemptsOf(h.rec.all())) != "[1 2]" {
		t.Fatalf("recorded attempts = %v, want [1 2]", attemptsOf(h.rec.all()))
	}
	if got := h.sleeps.all(); len(got) != 1 || got[0] != time.Second {
		t.Fatalf("backoff sleeps = %v, want [1s]", got)
	}
}

func TestFailedFireIsRetriedThenFailed(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	dead := closedURL(t)
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, dead, "POST", nil, nil, 2000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 1000})

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeFailed {
		t.Fatalf("outcome = %q, want failed", out)
	}
	if n := len(rs.all()); n != 4 {
		t.Fatalf("resolver called %d times, want 4 (resolved before each attempt)", n)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if got := h.sleeps.all(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("backoff sleeps = %v, want %v", got, want)
	}
	rows := h.rec.all()
	if fmt.Sprint(attemptsOf(rows)) != "[1 2 3 4]" {
		t.Fatalf("recorded attempts = %v, want [1 2 3 4]", attemptsOf(rows))
	}
	for _, r := range rows {
		if r.Outcome != models.OutcomeFailed || r.Trigger != models.TriggerManual {
			t.Errorf("attempt %d row outcome=%q trigger=%q, want failed/manual", r.Attempt, r.Outcome, r.Trigger)
		}
	}
}

func TestTarget5xxIsAFailedAttempt(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusInternalServerError, "boom")
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, tg.srv.URL, "POST", nil, nil, 2000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 1, BackoffMs: 1000})
	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeFailed {
		t.Fatalf("outcome = %q, want failed", out)
	}
	if tg.count.Load() != 2 {
		t.Fatalf("target hit %d times, want 2", tg.count.Load())
	}
}

func TestTransientFailureThenSuccessSucceeds(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	ok := answerJSON(t, tg.srv.URL, "POST", nil, nil, 2000)
	rs := newResolverSrv(t, func(n int) (int, string) {
		if n == 1 {
			return http.StatusBadGateway, `{}`
		}
		return http.StatusOK, ok
	})
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 1000})
	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeSuccess {
		t.Fatalf("outcome = %q, want success", out)
	}
	rows := h.rec.all()
	if len(rows) != 2 || rows[0].Attempt != 1 || rows[1].Attempt != 2 || rows[1].Outcome != models.OutcomeSuccess {
		t.Fatalf("rows = %+v, want attempt 1 failed, attempt 2 success", rows)
	}
	if rows[0].Outcome == models.OutcomeSuccess {
		t.Fatalf("attempt 1 recorded as success after a resolver 502")
	}
}

func TestRetryBackoffIsCappedAtTenMinutes(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	rs := newResolverSrv(t, always(http.StatusInternalServerError, `{}`))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 400_000})
	h.runner.Run(context.Background(), j, models.TriggerManual)
	want := []time.Duration{400 * time.Second, 10 * time.Minute, 10 * time.Minute}
	if got := h.sleeps.all(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("backoff sleeps = %v, want %v", got, want)
	}
}

// ---- token failures ------------------------------------------------------

func TestMissingOAuthConfigEndsResolveFailedNamingIt(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := oauth.Config{ClientID: "c", SecretFile: secret, Resource: "https://r.test"}
	h := newHarness(t, oauth.NewTokenSource(cfg, &http.Client{}, time.Now))
	rs := newResolverSrv(t, always(http.StatusOK, `{}`))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 2, BackoffMs: 1000})

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if n := len(rs.all()); n != 0 {
		t.Fatalf("resolver called %d times without a token, want 0", n)
	}
	rows := h.rec.all()
	if len(rows) != 1 {
		t.Fatalf("recorded %d rows, want 1 (a permanent failure is not retried)", len(rows))
	}
	if !strings.Contains(rows[0].Error, "PICRON_OAUTH_TOKEN_URL") {
		t.Fatalf("error %q does not name the missing PICRON_OAUTH_TOKEN_URL", rows[0].Error)
	}
}

func tokenEndpoint(t *testing.T, code int) (oauth.TokenSource, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"error":"x"}`))
	}))
	t.Cleanup(srv.Close)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := oauth.Config{TokenURL: srv.URL, ClientID: "c", SecretFile: secret, Resource: "https://r.test"}
	return oauth.NewClientCredentials(cfg, &http.Client{}, time.Now), &n
}

func TestTokenEndpoint4xxEndsResolveFailedWithoutRetry(t *testing.T) {
	src, _ := tokenEndpoint(t, http.StatusUnauthorized)
	h := newHarness(t, src)
	rs := newResolverSrv(t, always(http.StatusOK, `{}`))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 3, BackoffMs: 1000})
	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if rows := h.rec.all(); len(rows) != 1 {
		t.Fatalf("recorded %d rows, want 1", len(rows))
	}
	if n := len(rs.all()); n != 0 {
		t.Fatalf("resolver called %d times, want 0", n)
	}
}

func TestTokenEndpoint5xxIsRetriedThenResolveFailed(t *testing.T) {
	src, _ := tokenEndpoint(t, http.StatusServiceUnavailable)
	h := newHarness(t, src)
	rs := newResolverSrv(t, always(http.StatusOK, `{}`))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 2, BackoffMs: 1000})
	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if got := attemptsOf(h.rec.all()); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("recorded attempts = %v, want [1 2 3]", got)
	}
}

// ---- secrets -------------------------------------------------------------

const (
	secretHeader = "hdr-s3cr3t-7f2a"
	secretBody   = "body-s3cr3t-91bc"
	secretQuery  = "url-s3cr3t-c4d1"
)

func assertNoSecrets(t *testing.T, dump string, resolvedURL string) {
	t.Helper()
	for _, s := range []string{secretHeader, secretBody, secretQuery, resolvedURL} {
		if strings.Contains(dump, s) {
			t.Errorf("database contains %q", s)
		}
	}
}

func TestResolvedRequestIsNeverPersistedOnSuccess(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "accepted")
	resolvedURL := tg.srv.URL + "/deliver/abc?token=" + secretQuery
	body := secretBody
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, resolvedURL, "POST",
		map[string]string{"Authorization": "Bearer " + secretHeader}, &body, 2000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeSuccess {
		t.Fatalf("outcome = %q, want success", out)
	}
	assertNoSecrets(t, h.dumpDB(t), resolvedURL)
}

func TestFailedFireErrorNeverContainsTheResolvedRequest(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	resolvedURL := closedURL(t) + "/deliver/abc?token=" + secretQuery
	body := secretBody
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, resolvedURL, "POST",
		map[string]string{"Authorization": "Bearer " + secretHeader}, &body, 2000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{Attempts: 1, BackoffMs: 1000})

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeFailed {
		t.Fatalf("outcome = %q, want failed", out)
	}
	rows := h.rec.all()
	if len(rows) == 0 || rows[0].Error == "" {
		t.Fatalf("rows = %+v, want a recorded error", rows)
	}
	for _, r := range rows {
		host := strings.TrimPrefix(resolvedURL, "http://")
		host = host[:strings.IndexByte(host, '/')]
		if strings.Contains(r.Error, secretQuery) || strings.Contains(r.Error, "/deliver/abc") || strings.Contains(r.Error, host) {
			t.Errorf("attempt %d error %q leaks the resolved URL", r.Attempt, r.Error)
		}
	}
	assertNoSecrets(t, h.dumpDB(t), resolvedURL)
}

func TestTimedOutFireErrorNeverContainsTheResolvedURL(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(4 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	resolvedURL := slow.URL + "/deliver/abc?token=" + secretQuery
	rs := newResolverSrv(t, always(http.StatusOK, answerJSON(t, resolvedURL, "GET", nil, nil, 1000)))
	j := h.resolverJob(t, "p/job", rs.srv.URL, models.Retry{})
	h.runner.Run(context.Background(), j, models.TriggerManual)
	assertNoSecrets(t, h.dumpDB(t), resolvedURL)
}

func TestRedactedErrorDropsURLAndAddress(t *testing.T) {
	dead := closedURL(t) + "/p?token=" + secretQuery
	_, err := http.Get(dead)
	if err == nil {
		t.Fatal("want a dial error")
	}
	msg := scheduler.RedactedError(err)
	host := strings.TrimPrefix(dead, "http://")
	host = host[:strings.IndexByte(host, '/')]
	if msg == "" || strings.Contains(msg, secretQuery) || strings.Contains(msg, host) {
		t.Fatalf("RedactedError = %q, still contains the URL or address %q", msg, host)
	}
}

// ---- metrics -------------------------------------------------------------

func TestRunsAreCountedByExternalIDAndOutcome(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	okAnswer := answerJSON(t, tg.srv.URL+"/x", "POST", nil, nil, 2000)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(okAnswer))
	}))
	t.Cleanup(control.Close)
	okJob := h.resolverJob(t, "proj/ok", control.URL+"/ok", models.Retry{})
	badJob := h.resolverJob(t, "proj/bad", control.URL+"/bad", models.Retry{})

	h.runner.Run(context.Background(), okJob, models.TriggerManual)
	h.runner.Run(context.Background(), okJob, models.TriggerManual)
	h.runner.Run(context.Background(), badJob, models.TriggerManual)
	text := h.metricsText()

	for _, want := range []struct {
		name   string
		labels map[string]string
		value  float64
	}{
		{"picron_job_runs_total", map[string]string{"job": "proj/ok", "outcome": "success"}, 2},
		{"picron_job_runs_total", map[string]string{"job": "proj/bad", "outcome": "resolve_failed"}, 1},
		{"picron_resolve_failures_total", map[string]string{"job": "proj/bad"}, 1},
		{"picron_job_duration_seconds_count", map[string]string{"job": "proj/ok"}, 2},
	} {
		got, ok := findSample(t, text, want.name, want.labels)
		if !ok {
			t.Errorf("series %s%v missing in:\n%s", want.name, want.labels, text)
		} else if got != want.value {
			t.Errorf("%s%v = %v, want %v", want.name, want.labels, got, want.value)
		}
	}
	for _, leak := range []string{"http://", "https://", strings.TrimPrefix(tg.srv.URL, "http://"), strings.TrimPrefix(control.URL, "http://")} {
		if strings.Contains(text, leak) {
			t.Errorf("metrics output contains %q", leak)
		}
	}
}

func TestLegacyJobMetricsUseTheJobIDAndKeepSameNamedJobsApart(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	a := h.legacyJob(t, tg.srv.URL, http.MethodGet, nil, "")
	b := h.legacyJob(t, tg.srv.URL, http.MethodGet, nil, "")
	if a.ID == b.ID || a.Name != b.Name {
		t.Fatalf("fixture: want two jobs sharing a name, got %q/%q and %q/%q", a.ID, a.Name, b.ID, b.Name)
	}
	h.runner.Run(context.Background(), a, models.TriggerManual)
	h.runner.Run(context.Background(), b, models.TriggerManual)
	h.runner.Run(context.Background(), b, models.TriggerManual)
	text := h.metricsText()

	for id, want := range map[string]float64{a.ID: 1, b.ID: 2} {
		got, ok := findSample(t, text, "picron_job_runs_total", map[string]string{"job": id, "outcome": "success"})
		if !ok || got != want {
			t.Errorf("runs_total{job=%q,outcome=success} = (%v, found=%v), want %v\n%s", id, got, ok, want, text)
		}
	}
	if _, ok := findSample(t, text, "picron_job_runs_total", map[string]string{"job": a.Name, "outcome": "success"}); ok {
		t.Errorf("a series is labelled with the job name %q", a.Name)
	}
}

func TestRecordSkippedLogsASkippedRow(t *testing.T) {
	h := newHarness(t, staticTokens{"t"})
	tg := newTarget(t, http.StatusOK, "ok")
	j := h.legacyJob(t, tg.srv.URL, http.MethodGet, nil, "")
	h.runner.RecordSkipped(j, models.TriggerSchedule)
	rows := h.rec.all()
	if len(rows) != 1 || rows[0].Outcome != models.OutcomeSkipped || rows[0].Trigger != models.TriggerSchedule || rows[0].JobID != j.ID {
		t.Fatalf("rows = %+v, want one skipped schedule row for the job", rows)
	}
	if tg.count.Load() != 0 {
		t.Fatalf("target hit %d times by a skipped run", tg.count.Load())
	}
}

// ---- origin pinning at fire time -----------------------------------------

type countingTokens struct{ n atomic.Int32 }

func (c *countingTokens) Token(context.Context) (string, error) {
	c.n.Add(1)
	return "t", nil
}

func TestStoredResolverOutsideTheOriginFailsWithoutTokenOrRequest(t *testing.T) {
	tokens := &countingTokens{}
	h := newHarness(t, tokens)
	rs := newResolverSrv(t, always(http.StatusOK, `{}`))
	allowed := newResolverSrv(t, always(http.StatusOK, `{}`))
	j := h.resolverJob(t, "p/moved", rs.srv.URL, models.Retry{Attempts: 2, BackoffMs: 1000})
	h.res.Origin = originOf(t, allowed.srv.URL)

	if out := h.runner.Run(context.Background(), j, models.TriggerSchedule); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if tokens.n.Load() != 0 {
		t.Errorf("token fetched %d times, want 0", tokens.n.Load())
	}
	if n := len(rs.all()); n != 0 {
		t.Errorf("disallowed resolver received %d requests, want 0", n)
	}
	if n := len(allowed.all()); n != 0 {
		t.Errorf("allowed-origin server received %d requests, want 0", n)
	}
}

func TestStoredResolverWithNoOriginConfiguredFailsWithoutTokenOrRequest(t *testing.T) {
	tokens := &countingTokens{}
	h := newHarness(t, tokens)
	rs := newResolverSrv(t, always(http.StatusOK, `{}`))
	j := h.resolverJob(t, "p/unpinned", rs.srv.URL, models.Retry{})
	h.res.Origin = ""

	if out := h.runner.Run(context.Background(), j, models.TriggerManual); out != models.OutcomeResolveFailed {
		t.Fatalf("outcome = %q, want resolve_failed", out)
	}
	if tokens.n.Load() != 0 || len(rs.all()) != 0 {
		t.Fatalf("tokens=%d requests=%d, want 0 and 0", tokens.n.Load(), len(rs.all()))
	}
}
