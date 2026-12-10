package resolver_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"picron/internal/oauth"
	"picron/internal/resolver"
)

type staticTokens struct{ token string }

func (s staticTokens) Token(context.Context) (string, error) { return s.token, nil }

type failingTokens struct{ err error }

func (f failingTokens) Token(context.Context) (string, error) { return "", f.err }

type captured struct {
	method string
	auth   string
	body   []byte
}

func resolverServer(t *testing.T, status int, answer string) (*httptest.Server, func() []captured) {
	t.Helper()
	var mu sync.Mutex
	var calls []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, captured{method: r.Method, auth: r.Header.Get("Authorization"), body: b})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []captured {
		mu.Lock()
		defer mu.Unlock()
		return append([]captured(nil), calls...)
	}
}

const goodAnswer = `{"url":"http://127.0.0.1:1/hook?k=v","method":"PUT","headers":{"X-Secret":"abc","Content-Type":"text/plain"},"body":"hello","timeoutMs":1234}`

func TestResolvePostsTriggerAndAttemptWithBearer(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	c := newClient(srv.URL, staticTokens{"tok-xyz"})

	if _, err := c.Resolve(context.Background(), srv.URL+"/resolve", "manual", 2); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	got := calls()
	if len(got) != 1 {
		t.Fatalf("resolver called %d times, want 1", len(got))
	}
	if got[0].method != http.MethodPost {
		t.Errorf("method = %s, want POST", got[0].method)
	}
	if got[0].auth != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want %q", got[0].auth, "Bearer tok-xyz")
	}
	var body map[string]any
	if err := json.Unmarshal(got[0].body, &body); err != nil {
		t.Fatalf("request body %q is not JSON: %v", got[0].body, err)
	}
	if len(body) != 2 || body["trigger"] != "manual" || body["attempt"] != float64(2) {
		t.Errorf("request body = %v, want exactly {trigger: manual, attempt: 2}", body)
	}
}

func TestResolveSendsScheduleTrigger(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	c := newClient(srv.URL, staticTokens{"t"})
	if _, err := c.Resolve(context.Background(), srv.URL, "schedule", 1); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(calls()[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if body["trigger"] != "schedule" || body["attempt"] != float64(1) {
		t.Fatalf("request body = %v, want {trigger: schedule, attempt: 1}", body)
	}
}

func TestResolveReturnsTheAnsweredRequest(t *testing.T) {
	srv, _ := resolverServer(t, http.StatusOK, goodAnswer)
	c := newClient(srv.URL, staticTokens{"t"})
	got, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.URL != "http://127.0.0.1:1/hook?k=v" || got.Method != "PUT" || got.Body != "hello" || got.TimeoutMs != 1234 {
		t.Errorf("Resolved = %+v", got)
	}
	if len(got.Headers) != 2 || got.Headers["X-Secret"] != "abc" || got.Headers["Content-Type"] != "text/plain" {
		t.Errorf("Headers = %v, want X-Secret=abc and Content-Type=text/plain", got.Headers)
	}
}

func TestParseAcceptsNullBody(t *testing.T) {
	got, err := resolver.Parse([]byte(`{"url":"http://127.0.0.1:1/x","method":"GET","headers":{},"body":null,"timeoutMs":1000}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Body != "" || got.Method != "GET" || got.URL != "http://127.0.0.1:1/x" {
		t.Fatalf("Parse = %+v, want GET http://127.0.0.1:1/x with empty body", got)
	}
}

func TestParseRejectsInvalidAnswers(t *testing.T) {
	cases := map[string]string{
		"not json":       `<html>oops</html>`,
		"empty object":   `{}`,
		"empty url":      `{"url":"","method":"POST","headers":{},"body":null,"timeoutMs":1000}`,
		"unparsable url": `{"url":"::not a url","method":"POST","headers":{},"body":null,"timeoutMs":1000}`,
		"numeric body":   `{"url":"http://127.0.0.1:1/x","method":"POST","headers":{},"body":123,"timeoutMs":1000}`,
		"headers array":  `{"url":"http://127.0.0.1:1/x","method":"POST","headers":["a"],"body":null,"timeoutMs":1000}`,
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := resolver.Parse([]byte(answer)); err == nil {
				t.Fatalf("Parse(%s) = nil error, want error", answer)
			}
		})
	}
}

func TestParseErrorsNeverEchoTheAnswer(t *testing.T) {
	answer := `{"url":"http://leak-host.test/p?token=URLSECRET","method":"POST","headers":{"Authorization":"Bearer HEADERSECRET"},"body":42,"timeoutMs":"x"}`
	_, err := resolver.Parse([]byte(answer))
	if err == nil {
		t.Fatal("want a parse error")
	}
	for _, secret := range []string{"URLSECRET", "HEADERSECRET", "leak-host.test"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("parse error %q echoes %q", err.Error(), secret)
		}
	}
}

func TestResolver4xxIsPermanent(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity} {
		srv, _ := resolverServer(t, code, `{"error":"no"}`)
		c := newClient(srv.URL, staticTokens{"t"})
		_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
		var re *resolver.Error
		if !errors.As(err, &re) {
			t.Fatalf("status %d: error %v is not *resolver.Error", code, err)
		}
		if !re.Permanent {
			t.Errorf("status %d: Permanent = false, want true", code)
		}
	}
}

func TestResolver5xxIsTransient(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		srv, _ := resolverServer(t, code, `{"error":"later"}`)
		c := newClient(srv.URL, staticTokens{"t"})
		_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
		if err == nil {
			t.Fatalf("status %d: want an error", code)
		}
		var re *resolver.Error
		if errors.As(err, &re) && re.Permanent {
			t.Errorf("status %d: Permanent = true, want transient", code)
		}
	}
}

func TestResolverNetworkErrorIsTransient(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := newClient(url, staticTokens{"t"})
	_, err := c.Resolve(context.Background(), url, "manual", 1)
	if err == nil {
		t.Fatal("want an error for a closed resolver")
	}
	var re *resolver.Error
	if errors.As(err, &re) && re.Permanent {
		t.Fatalf("network error marked permanent: %v", err)
	}
}

func TestInvalidAnswerFromResolverIsPermanent(t *testing.T) {
	srv, _ := resolverServer(t, http.StatusOK, `{"method":"POST"}`)
	c := newClient(srv.URL, staticTokens{"t"})
	_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
	var re *resolver.Error
	if !errors.As(err, &re) || !re.Permanent {
		t.Fatalf("error %v: want a permanent *resolver.Error", err)
	}
}

func TestPermanentTokenFailureIsPermanentAndSkipsResolver(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	c := newClient(srv.URL, failingTokens{&oauth.Error{Msg: "token endpoint returned 401", Temporary: false}})
	_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
	var re *resolver.Error
	if !errors.As(err, &re) || !re.Permanent {
		t.Fatalf("error %v: want a permanent *resolver.Error", err)
	}
	if n := len(calls()); n != 0 {
		t.Fatalf("resolver called %d times without a token, want 0", n)
	}
}

func TestTemporaryTokenFailureIsTransient(t *testing.T) {
	srv, _ := resolverServer(t, http.StatusOK, goodAnswer)
	c := newClient(srv.URL, failingTokens{&oauth.Error{Msg: "token endpoint returned 503", Temporary: true}})
	_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
	if err == nil {
		t.Fatal("want an error")
	}
	var re *resolver.Error
	if errors.As(err, &re) && re.Permanent {
		t.Fatalf("temporary token failure marked permanent: %v", err)
	}
}

// ---- origin pinning ------------------------------------------------------

// originOf is scheme://host:port of an httptest URL, which always carries a port.
func originOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		t.Fatalf("fixture URL %q has no explicit port", raw)
	}
	return u.Scheme + "://" + u.Host
}

func newClient(resolverURL string, tokens oauth.TokenSource) *resolver.Client {
	u, _ := url.Parse(resolverURL)
	return &resolver.Client{HTTP: &http.Client{}, Tokens: tokens, Origin: u.Scheme + "://" + u.Host}
}

type countingTokens struct{ n atomic.Int32 }

func (c *countingTokens) Token(context.Context) (string, error) {
	c.n.Add(1)
	return "t", nil
}

func TestResolverURLOutsideTheOriginIsPermanentAndSendsNothing(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	other, _ := resolverServer(t, http.StatusOK, goodAnswer)
	tokens := &countingTokens{}
	c := &resolver.Client{HTTP: &http.Client{}, Tokens: tokens, Origin: originOf(t, other.URL)}

	_, err := c.Resolve(context.Background(), srv.URL+"/resolve", "manual", 1)
	var re *resolver.Error
	if !errors.As(err, &re) || !re.Permanent {
		t.Fatalf("error %v: want a permanent *resolver.Error", err)
	}
	if tokens.n.Load() != 0 {
		t.Errorf("token fetched %d times for a disallowed origin, want 0", tokens.n.Load())
	}
	if n := len(calls()); n != 0 {
		t.Errorf("disallowed resolver received %d requests, want 0", n)
	}
}

func TestResolverWithNoOriginConfiguredIsPermanentAndSendsNothing(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	tokens := &countingTokens{}
	c := &resolver.Client{HTTP: &http.Client{}, Tokens: tokens}
	_, err := c.Resolve(context.Background(), srv.URL, "manual", 1)
	var re *resolver.Error
	if !errors.As(err, &re) || !re.Permanent {
		t.Fatalf("error %v: want a permanent *resolver.Error", err)
	}
	if tokens.n.Load() != 0 || len(calls()) != 0 {
		t.Fatalf("tokens=%d requests=%d with no origin configured, want 0 and 0", tokens.n.Load(), len(calls()))
	}
}

func TestResolverURLInsideTheOriginIsAllowed(t *testing.T) {
	srv, calls := resolverServer(t, http.StatusOK, goodAnswer)
	c := &resolver.Client{HTTP: &http.Client{}, Tokens: staticTokens{"t"}, Origin: originOf(t, srv.URL)}
	if _, err := c.Resolve(context.Background(), srv.URL+"/a/deeper/path?x=1", "manual", 1); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(calls()) != 1 {
		t.Fatalf("resolver received %d requests, want 1", len(calls()))
	}
}

func TestNormalizeOriginLowercasesAndMakesDefaultPortsExplicit(t *testing.T) {
	cases := map[string]string{
		"http://Example.COM":       "http://example.com:80",
		"HTTPS://api.example.test": "https://api.example.test:443",
		"http://10.0.0.5:3000":     "http://10.0.0.5:3000",
		"https://x.test:8443":      "https://x.test:8443",
	}
	for in, want := range cases {
		got, err := resolver.NormalizeOrigin(in)
		if err != nil || got != want {
			t.Errorf("NormalizeOrigin(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
}

func TestNormalizeOriginRejectsNonOrigins(t *testing.T) {
	for _, in := range []string{"", "not a url", "10.0.0.5:3000", "ftp://x.test"} {
		if got, err := resolver.NormalizeOrigin(in); err == nil {
			t.Errorf("NormalizeOrigin(%q) = %q, want an error", in, got)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		origin, raw string
		want        bool
	}{
		{"http://a.test", "http://a.test/resolve", true},
		{"http://a.test", "http://A.TEST:80/resolve?x=1", true},
		{"https://a.test", "https://a.test:443/r", true},
		{"http://a.test", "https://a.test/r", false},
		{"http://a.test:3000", "http://a.test:3001/r", false},
		{"http://a.test", "http://a.test.evil.test/r", false},
		{"http://a.test", "http://a.test@evil.test/r", false},
		{"http://a.test", "http://evil.test/r?next=http://a.test", false},
		{"", "http://a.test/r", false},
		{"http://a.test", "", false},
		{"http://a.test", "::bad", false},
	}
	for _, c := range cases {
		if got := resolver.SameOrigin(c.origin, c.raw); got != c.want {
			t.Errorf("SameOrigin(%q, %q) = %v, want %v", c.origin, c.raw, got, c.want)
		}
	}
}
