package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"picron/internal/oauth"
)

const (
	requestTimeout = 15 * time.Second
	maxBody        = 1 << 20
	maxTimeoutMs   = 900000
)

type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Resolved is the request the control plane wants fired. It lives in memory only.
type Resolved struct {
	URL       string
	Method    string
	Headers   map[string]string
	Body      string
	TimeoutMs int
}

// Error separates answers a retry cannot fix (Permanent) from transient ones.
type Error struct {
	Msg       string
	Permanent bool
}

func (e *Error) Error() string { return e.Msg }

type Client struct {
	HTTP   Doer
	Tokens oauth.TokenSource
	// Origin is the only scheme+host+port a resolver_url may point at.
	Origin string
}

// NormalizeOrigin returns scheme://host:port in lower case with default ports made explicit.
func NormalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("not an http(s) url")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), nil
}

// SameOrigin is false when either side is empty or invalid.
func SameOrigin(origin, rawURL string) bool {
	want, err := NormalizeOrigin(origin)
	if err != nil {
		return false
	}
	got, err := NormalizeOrigin(rawURL)
	return err == nil && got == want
}

type request struct {
	Trigger string `json:"trigger"`
	Attempt int    `json:"attempt"`
}

type response struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	Body      *string           `json:"body"`
	TimeoutMs int               `json:"timeoutMs"`
}

func (c *Client) Resolve(ctx context.Context, resolverURL, trigger string, attempt int) (*Resolved, error) {
	if c.Origin == "" {
		return nil, &Error{Msg: "PICRON_RESOLVER_ORIGIN is not set", Permanent: true}
	}
	if !SameOrigin(c.Origin, resolverURL) {
		return nil, &Error{Msg: "resolver_url origin does not match PICRON_RESOLVER_ORIGIN", Permanent: true}
	}
	token, err := c.Tokens.Token(ctx)
	if err != nil {
		var oerr *oauth.Error
		permanent := !errors.As(err, &oerr) || !oerr.Temporary
		return nil, &Error{Msg: "token: " + err.Error(), Permanent: permanent}
	}

	payload, _ := json.Marshal(request{Trigger: trigger, Attempt: attempt})
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolverURL, bytes.NewReader(payload))
	if err != nil {
		return nil, &Error{Msg: "build resolver request: " + err.Error(), Permanent: true}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, &Error{Msg: "resolver request failed: " + describeNetErr(err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))

	switch {
	case resp.StatusCode >= 500:
		return nil, &Error{Msg: fmt.Sprintf("resolver returned %d", resp.StatusCode)}
	case resp.StatusCode >= 400:
		return nil, &Error{Msg: fmt.Sprintf("resolver returned %d: %s", resp.StatusCode, snippet(body)), Permanent: true}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, &Error{Msg: fmt.Sprintf("resolver returned unexpected %d", resp.StatusCode), Permanent: true}
	}
	return Parse(body)
}

// Parse validates a resolver answer. Its errors never echo the answer, which carries secrets.
func Parse(body []byte) (*Resolved, error) {
	var r response
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, &Error{Msg: "resolver answer is not valid JSON", Permanent: true}
	}
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &Error{Msg: "resolver answer has no usable http(s) url", Permanent: true}
	}
	method := strings.ToUpper(strings.TrimSpace(r.Method))
	if method == "" {
		method = http.MethodGet
	}
	if !validMethod(method) {
		return nil, &Error{Msg: "resolver answer has an invalid method", Permanent: true}
	}
	out := &Resolved{URL: r.URL, Method: method, Headers: r.Headers}
	if r.Body != nil {
		out.Body = *r.Body
	}
	if r.TimeoutMs > 0 {
		out.TimeoutMs = min(r.TimeoutMs, maxTimeoutMs)
	}
	return out, nil
}

func validMethod(m string) bool {
	for _, c := range m {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// describeNetErr drops the URL that *url.Error prefixes.
func describeNetErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return "timeout"
		}
		return ue.Err.Error()
	}
	return err.Error()
}
