package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"picron/internal/oauth"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type tokenRequest struct {
	method      string
	contentType string
	user, pass  string
	basicOK     bool
	grantType   string
	resource    string
}

type tokenServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []tokenRequest
	count    atomic.Int32
	status   int
	expires  int
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	ts := &tokenServer{status: http.StatusOK, expires: 3600}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ts.count.Add(1)
		_ = r.ParseForm()
		user, pass, ok := r.BasicAuth()
		ts.mu.Lock()
		ts.requests = append(ts.requests, tokenRequest{
			method:      r.Method,
			contentType: r.Header.Get("Content-Type"),
			user:        user,
			pass:        pass,
			basicOK:     ok,
			grantType:   r.PostForm.Get("grant_type"),
			resource:    r.PostForm.Get("resource"),
		})
		status, expires := ts.status, ts.expires
		ts.mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"nope"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		payload := map[string]any{"access_token": fmt.Sprintf("tok-%d", n), "token_type": "Bearer"}
		if expires >= 0 {
			payload["expires_in"] = expires
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *tokenServer) setStatus(code int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.status = code
}

func (ts *tokenServer) lastRequest(t *testing.T) tokenRequest {
	t.Helper()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) == 0 {
		t.Fatal("token endpoint was never called")
	}
	return ts.requests[len(ts.requests)-1]
}

func writeSecret(t *testing.T, secret string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fullConfig(t *testing.T, ts *tokenServer) oauth.Config {
	return oauth.Config{
		TokenURL:   ts.srv.URL + "/token",
		ClientID:   "picron-client",
		SecretFile: writeSecret(t, "s3cret-value"),
		Resource:   "https://api.example.test",
	}
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
}

func TestConfigFromEnvReadsThePicronOAuthVariables(t *testing.T) {
	env := map[string]string{
		"PICRON_OAUTH_TOKEN_URL":          "https://auth.example.test/token",
		"PICRON_OAUTH_CLIENT_ID":          "cid",
		"PICRON_OAUTH_CLIENT_SECRET_FILE": "/run/credentials/secret",
		"PICRON_OAUTH_RESOURCE":           "https://api.example.test",
	}
	cfg := oauth.ConfigFromEnv(func(k string) string { return env[k] })
	want := oauth.Config{
		TokenURL:   "https://auth.example.test/token",
		ClientID:   "cid",
		SecretFile: "/run/credentials/secret",
		Resource:   "https://api.example.test",
	}
	if cfg != want {
		t.Fatalf("ConfigFromEnv = %+v, want %+v", cfg, want)
	}
	if missing := cfg.Missing(); len(missing) != 0 {
		t.Fatalf("Missing() = %v for a complete config, want none", missing)
	}
}

func TestMissingListsEachUnsetSetting(t *testing.T) {
	empty := oauth.ConfigFromEnv(func(string) string { return "" })
	if got := len(empty.Missing()); got != 4 {
		t.Fatalf("Missing() on empty config has %d entries (%v), want 4", got, empty.Missing())
	}
	partial := oauth.Config{TokenURL: "https://x.test/token", ClientID: "c", SecretFile: "/s"}
	if got := len(partial.Missing()); got != 1 {
		t.Fatalf("Missing() with only resource unset = %v, want exactly one entry", partial.Missing())
	}
}

func TestTokenRequestUsesClientCredentialsWithBasicAndResource(t *testing.T) {
	ts := newTokenServer(t)
	cfg := fullConfig(t, ts)
	src := oauth.NewClientCredentials(cfg, &http.Client{}, newClock().Now)

	tok, err := src.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "tok-1" {
		t.Fatalf("Token = %q, want tok-1", tok)
	}
	req := ts.lastRequest(t)
	if req.method != http.MethodPost {
		t.Errorf("method = %s, want POST", req.method)
	}
	if req.grantType != "client_credentials" {
		t.Errorf("grant_type = %q, want client_credentials", req.grantType)
	}
	if req.resource != "https://api.example.test" {
		t.Errorf("resource = %q, want https://api.example.test", req.resource)
	}
	if !req.basicOK || req.user != "picron-client" || req.pass != "s3cret-value" {
		t.Errorf("basic auth = (%q, %q, ok=%v), want (picron-client, s3cret-value, true)", req.user, req.pass, req.basicOK)
	}
}

func TestTokenIsReusedUntilThirtySecondsBeforeExpiry(t *testing.T) {
	ts := newTokenServer(t)
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	ctx := context.Background()

	first, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// expires_in 3600: at +3569 s the token still has 31 s left.
	clock.Advance(3569 * time.Second)
	again, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again != first || ts.count.Load() != 1 {
		t.Fatalf("at 31 s before expiry got %q after %d requests, want reuse of %q with 1 request", again, ts.count.Load(), first)
	}
}

func TestTokenIsRefreshedWithinThirtySecondsOfExpiry(t *testing.T) {
	ts := newTokenServer(t)
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	ctx := context.Background()

	if _, err := src.Token(ctx); err != nil {
		t.Fatal(err)
	}
	// 29 s before expiry.
	clock.Advance(3571 * time.Second)
	tok, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "tok-2" || ts.count.Load() != 2 {
		t.Fatalf("at 29 s before expiry got %q after %d requests, want a fresh tok-2 with 2 requests", tok, ts.count.Load())
	}
}

func TestConcurrentCallersShareOneRefresh(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var count atomic.Int32
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		once.Do(func() { close(started) })
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "shared", "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	cfg := oauth.Config{TokenURL: srv.URL, ClientID: "c", SecretFile: writeSecret(t, "s"), Resource: "https://r.test"}
	src := oauth.NewClientCredentials(cfg, &http.Client{}, newClock().Now)

	const callers = 16
	var wg sync.WaitGroup
	results := make([]string, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = src.Token(context.Background())
		}(i)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no token request arrived")
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	for i := range results {
		if errs[i] != nil || results[i] != "shared" {
			t.Fatalf("caller %d got (%q, %v), want (shared, nil)", i, results[i], errs[i])
		}
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("token endpoint called %d times by %d concurrent callers, want 1", got, callers)
	}
}

func TestTokenEndpoint4xxIsPermanent(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		ts := newTokenServer(t)
		ts.setStatus(code)
		src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, newClock().Now)
		_, err := src.Token(context.Background())
		var oe *oauth.Error
		if !errors.As(err, &oe) {
			t.Fatalf("status %d: error %v is not *oauth.Error", code, err)
		}
		if oe.Temporary {
			t.Errorf("status %d: Temporary = true, want false", code)
		}
	}
}

func TestTokenEndpoint5xxIsTransient(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		ts := newTokenServer(t)
		ts.setStatus(code)
		src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, newClock().Now)
		_, err := src.Token(context.Background())
		var oe *oauth.Error
		if !errors.As(err, &oe) {
			t.Fatalf("status %d: error %v is not *oauth.Error", code, err)
		}
		if !oe.Temporary {
			t.Errorf("status %d: Temporary = false, want true", code)
		}
	}
}

func TestFailedFetchFailsFastForTenSeconds(t *testing.T) {
	ts := newTokenServer(t)
	ts.setStatus(http.StatusServiceUnavailable)
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("want an error from a 503 token endpoint")
	}
	ts.setStatus(http.StatusOK)

	clock.Advance(5 * time.Second)
	if tok, err := src.Token(context.Background()); err == nil {
		t.Fatalf("5 s after a failed fetch Token = %q, want a fast failure", tok)
	}
	if n := ts.count.Load(); n != 1 {
		t.Fatalf("token endpoint called %d times within 10 s of a failure, want 1", n)
	}
}

func TestFailedFetchIsRetriedAfterTenSeconds(t *testing.T) {
	ts := newTokenServer(t)
	ts.setStatus(http.StatusServiceUnavailable)
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("want an error from a 503 token endpoint")
	}
	ts.setStatus(http.StatusOK)
	clock.Advance(11 * time.Second)
	tok, err := src.Token(context.Background())
	if err != nil || tok != "tok-2" {
		t.Fatalf("11 s after a failure Token = (%q, %v), want (tok-2, nil)", tok, err)
	}
}

func TestFailedFetchFastFailureKeepsItsKind(t *testing.T) {
	ts := newTokenServer(t)
	ts.setStatus(http.StatusUnauthorized)
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	_, _ = src.Token(context.Background())
	clock.Advance(2 * time.Second)
	_, err := src.Token(context.Background())
	var oe *oauth.Error
	if !errors.As(err, &oe) || oe.Temporary {
		t.Fatalf("cached 401 failure = %v, want a non-temporary *oauth.Error", err)
	}
}

func TestTokenWithoutExpiresInIsReusedForSixtySeconds(t *testing.T) {
	ts := newTokenServer(t)
	ts.mu.Lock()
	ts.expires = -1
	ts.mu.Unlock()
	clock := newClock()
	src := oauth.NewClientCredentials(fullConfig(t, ts), &http.Client{}, clock.Now)
	ctx := context.Background()

	first, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(59 * time.Second)
	if tok, err := src.Token(ctx); err != nil || tok != first || ts.count.Load() != 1 {
		t.Fatalf("at +59 s Token = (%q, %v) after %d requests, want reuse of %q with 1 request", tok, err, ts.count.Load(), first)
	}
	clock.Advance(2 * time.Second)
	if tok, err := src.Token(ctx); err != nil || tok != "tok-2" {
		t.Fatalf("at +61 s Token = (%q, %v), want a fresh tok-2", tok, err)
	}
}

func TestIncompleteConfigYieldsPermanentErrorsWithoutRequests(t *testing.T) {
	ts := newTokenServer(t)
	cfg := oauth.Config{TokenURL: ts.srv.URL, ClientID: "c"}
	src := oauth.NewTokenSource(cfg, &http.Client{}, newClock().Now)
	_, err := src.Token(context.Background())
	if err == nil {
		t.Fatal("Token with incomplete config = nil error, want error")
	}
	var oe *oauth.Error
	if !errors.As(err, &oe) || oe.Temporary {
		t.Fatalf("error %v: want a non-temporary *oauth.Error", err)
	}
	if ts.count.Load() != 0 {
		t.Fatalf("token endpoint called %d times with incomplete config, want 0", ts.count.Load())
	}
}

func TestCompleteConfigTokenSourceFetchesTokens(t *testing.T) {
	ts := newTokenServer(t)
	src := oauth.NewTokenSource(fullConfig(t, ts), &http.Client{}, newClock().Now)
	tok, err := src.Token(context.Background())
	if err != nil || tok != "tok-1" {
		t.Fatalf("Token = (%q, %v), want (tok-1, nil)", tok, err)
	}
}
