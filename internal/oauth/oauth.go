package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	refreshMargin = 30 * time.Second
	failureTTL    = 10 * time.Second
	defaultTTL    = 60 * time.Second
)

type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Error says whether a retry could succeed: missing config and 4xx answers cannot.
type Error struct {
	Msg       string
	Temporary bool
}

func (e *Error) Error() string { return e.Msg }

type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type Config struct {
	TokenURL   string
	ClientID   string
	SecretFile string
	Resource   string
}

// ConfigFromEnv reads the PICRON_OAUTH_* variables.
func ConfigFromEnv(getenv func(string) string) Config {
	return Config{
		TokenURL:   getenv("PICRON_OAUTH_TOKEN_URL"),
		ClientID:   getenv("PICRON_OAUTH_CLIENT_ID"),
		SecretFile: getenv("PICRON_OAUTH_CLIENT_SECRET_FILE"),
		Resource:   getenv("PICRON_OAUTH_RESOURCE"),
	}
}

func (c Config) Missing() []string {
	var missing []string
	if c.TokenURL == "" {
		missing = append(missing, "PICRON_OAUTH_TOKEN_URL")
	}
	if c.ClientID == "" {
		missing = append(missing, "PICRON_OAUTH_CLIENT_ID")
	}
	if c.SecretFile == "" {
		missing = append(missing, "PICRON_OAUTH_CLIENT_SECRET_FILE")
	}
	if c.Resource == "" {
		missing = append(missing, "PICRON_OAUTH_RESOURCE")
	}
	return missing
}

// NewTokenSource never fails: an incomplete config yields a source whose every call errors,
// so the process still starts and legacy jobs keep running.
func NewTokenSource(cfg Config, client Doer, now func() time.Time) TokenSource {
	if missing := cfg.Missing(); len(missing) > 0 {
		return unconfigured{err: &Error{Msg: "oauth token source not configured, missing " + strings.Join(missing, ", ")}}
	}
	return NewClientCredentials(cfg, client, now)
}

type unconfigured struct{ err error }

func (u unconfigured) Token(context.Context) (string, error) { return "", u.err }

type ClientCredentials struct {
	cfg    Config
	client Doer
	now    func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time

	failErr   error
	failUntil time.Time
}

func NewClientCredentials(cfg Config, client Doer, now func() time.Time) *ClientCredentials {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	return &ClientCredentials{cfg: cfg, client: client, now: now}
}

// Token returns the cached token until 30 s before expiry. The mutex is held across the
// fetch, so concurrent callers share one refresh.
func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.token != "" && c.now().Add(refreshMargin).Before(c.expires) {
		return c.token, nil
	}
	if c.failErr != nil && c.now().Before(c.failUntil) {
		return "", c.failErr
	}
	token, expires, err := c.fetch(ctx)
	if err != nil {
		c.failErr, c.failUntil = err, c.now().Add(failureTTL)
		return "", err
	}
	c.failErr = nil
	c.token, c.expires = token, expires
	return token, nil
}

func (c *ClientCredentials) fetch(ctx context.Context) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	secretBytes, err := os.ReadFile(c.cfg.SecretFile)
	if err != nil {
		return "", time.Time{}, &Error{Msg: "read oauth client secret file: " + err.Error()}
	}
	secret := strings.TrimSpace(string(secretBytes))
	if secret == "" {
		return "", time.Time{}, &Error{Msg: "oauth client secret file is empty"}
	}

	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {c.cfg.Resource},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, &Error{Msg: "build token request: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(secret))

	resp, err := c.client.Do(req)
	if err != nil {
		return "", time.Time{}, &Error{Msg: "token request failed: " + err.Error(), Temporary: true}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	if resp.StatusCode >= 500 {
		return "", time.Time{}, &Error{Msg: fmt.Sprintf("token endpoint returned %d", resp.StatusCode), Temporary: true}
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, &Error{Msg: fmt.Sprintf("token endpoint returned %d", resp.StatusCode)}
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", time.Time{}, &Error{Msg: "token endpoint returned no access_token"}
	}
	// The refresh margin is subtracted on reuse, so an unspecified lifetime is
	// padded by it to keep the token usable for the full default.
	ttl := defaultTTL + refreshMargin
	if parsed.ExpiresIn > 0 {
		ttl = time.Duration(parsed.ExpiresIn) * time.Second
	}
	return parsed.AccessToken, c.now().Add(ttl), nil
}
