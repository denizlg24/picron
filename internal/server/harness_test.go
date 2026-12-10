package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"picron/internal/auth"
	"picron/internal/config"
	"picron/internal/metrics"
	"picron/internal/models"
	"picron/internal/resolver"
	"picron/internal/scheduler"
	"picron/internal/server"
	"picron/internal/store"
)

type staticTokens struct{ token string }

func (s staticTokens) Token(context.Context) (string, error) { return s.token, nil }

// control is the resolver the env's origin is pinned to.
type control struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  int
	answer func(n int) (int, string)
}

func (c *control) set(answer func(n int) (int, string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answer = answer
	c.calls = 0
}

type env struct {
	t       *testing.T
	srv     *server.Server
	st      *store.Store
	sc      *scheduler.Scheduler
	reg     *metrics.Registry
	control *control
	token   string
}

type envOptions struct {
	noOrigin bool
}

func newEnv(t *testing.T) *env { return newEnvWith(t, envOptions{}) }

func newEnvWith(t *testing.T, opts envOptions) *env {
	t.Helper()
	ctl := &control{answer: func(int) (int, string) { return http.StatusInternalServerError, `{}` }}
	ctl.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctl.mu.Lock()
		ctl.calls++
		n, answer := ctl.calls, ctl.answer
		ctl.mu.Unlock()
		code, body := answer(n)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ctl.srv.Close)

	origin := ctl.srv.URL
	if opts.noOrigin {
		origin = ""
	}
	cfg := &config.Config{JWTSecret: "test-jwt-secret", AdminUser: "admin", AdminPass: "correct horse", ResolverOrigin: origin}
	st, err := store.New(filepath.Join(t.TempDir(), "picron.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	a := auth.New(cfg.JWTSecret)
	if err := st.EnsureUser(cfg.AdminUser, cfg.AdminPass, a); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	reg := metrics.New()
	res := &resolver.Client{HTTP: &http.Client{}, Tokens: staticTokens{"tok"}, Origin: origin}
	runner := scheduler.NewRunner(&http.Client{}, res, st, reg)
	runner.Sleep = func(context.Context, time.Duration) error { return nil }
	sc := scheduler.New(st, runner)
	sc.Start()
	t.Cleanup(func() {
		sc.Stop()
		_ = st.Close()
	})

	e := &env{t: t, srv: server.New(st, sc, a, cfg, reg), st: st, sc: sc, reg: reg, control: ctl}
	rec := e.do(http.MethodPost, "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	var login struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &login); err != nil || login.Token == "" {
		t.Fatalf("login body %q: %v", rec.Body.String(), err)
	}
	e.token = login.Token
	return e
}

// in rebinds the env to a subtest so failures are reported on it.
func (e *env) in(t *testing.T) *env {
	c := *e
	c.t = t
	return &c
}

func (e *env) do(method, path string, body any, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *env) authed(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.do(method, path, body, e.token)
}

func extPath(id string) string {
	return "/api/jobs/by-external-id/" + url.PathEscape(id)
}

// putBody is a complete, valid external upsert pointing at the env's resolver.
func (e *env) putBody(name string) map[string]any {
	return map[string]any{
		"name":         name,
		"expression":   "0 3 * * *",
		"timezone":     "Europe/Lisbon",
		"enabled":      true,
		"timeout_ms":   30000,
		"concurrency":  "allow",
		"retry":        map[string]any{"attempts": 0, "backoff_ms": 0},
		"resolver_url": e.control.srv.URL + "/resolve",
	}
}

func (e *env) put(id string, body map[string]any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.authed(http.MethodPut, extPath(id), body)
}

func (e *env) mustPut(id string, body map[string]any) {
	e.t.Helper()
	rec := e.put(id, body)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		e.t.Fatalf("PUT %s = %d %s", id, rec.Code, rec.Body.String())
	}
}

func (e *env) jobsWithExternalID(id string) int {
	e.t.Helper()
	jobs, err := e.st.ListJobs()
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, j := range jobs {
		if j.ExternalID != nil && *j.ExternalID == id {
			n++
		}
	}
	return n
}

func (e *env) jobCount() int {
	e.t.Helper()
	jobs, err := e.st.ListJobs()
	if err != nil {
		e.t.Fatal(err)
	}
	return len(jobs)
}

func (e *env) view(id string) models.JobView {
	e.t.Helper()
	rec := e.authed(http.MethodGet, extPath(id), nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET %s = %d %s", id, rec.Code, rec.Body.String())
	}
	var v models.JobView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		e.t.Fatalf("decode view: %v", err)
	}
	return v
}

func (e *env) history(id, query string) []models.Run {
	e.t.Helper()
	rec := e.authed(http.MethodGet, extPath(id)+"/history"+query, nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("history %s = %d %s", id, rec.Code, rec.Body.String())
	}
	var runs []models.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &runs); err != nil {
		e.t.Fatalf("decode history: %v", err)
	}
	return runs
}

func (e *env) storedJob(id string) models.Job {
	e.t.Helper()
	j, err := e.st.GetJobByExternalID(id)
	if err != nil || j == nil {
		e.t.Fatalf("GetJobByExternalID(%q) = (%v, %v)", id, j, err)
	}
	return *j
}

type held struct {
	srv     *httptest.Server
	release chan struct{}
	once    sync.Once
	hits    atomic.Int32
}

func newHeld(t *testing.T, respBody string, delay time.Duration) *held {
	t.Helper()
	h := &held{release: make(chan struct{})}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		select {
		case <-h.release:
		case <-time.After(10 * time.Second):
		}
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(h.srv.Close)
	t.Cleanup(h.open)
	return h
}

func (h *held) open() { h.once.Do(func() { close(h.release) }) }

func answerFor(t *testing.T, target string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"url": target, "method": "POST", "headers": map[string]string{}, "body": nil, "timeoutMs": 5000})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
