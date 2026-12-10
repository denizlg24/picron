package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"picron/internal/server"
)

func (e *env) metricsFrom(remote string, header map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = remote
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

var internalSources = []string{
	"127.0.0.1:50000",
	"127.8.9.10:50000",
	"[::1]:50000",
	"10.0.0.5:50000",
	"10.255.255.254:50000",
	"172.16.0.1:50000",
	"172.31.255.254:50000",
	"192.168.1.20:50000",
	"100.64.0.1:50000",
	"100.100.100.100:50000",
	"100.127.255.254:50000",
}

var publicSources = []string{
	"8.8.8.8:50000",
	"1.1.1.1:50000",
	"192.0.2.1:50000",
	"172.15.255.254:50000",
	"172.32.0.1:50000",
	"100.63.255.254:50000",
	"100.128.0.1:50000",
	"11.0.0.1:50000",
	"[2001:4860:4860::8888]:50000",
}

func TestMetricsIsServedWithoutAuthToInternalSources(t *testing.T) {
	e := newEnv(t)
	for _, src := range internalSources {
		rec := e.metricsFrom(src, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET /metrics from %s = %d, want 200", src, rec.Code)
			continue
		}
		if !strings.Contains(rec.Body.String(), "picron_") {
			t.Errorf("GET /metrics from %s body has no picron_ series:\n%s", src, rec.Body.String())
		}
	}
}

func TestMetricsIsHiddenFromPublicSources(t *testing.T) {
	e := newEnv(t)
	for _, src := range publicSources {
		if rec := e.metricsFrom(src, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET /metrics from %s = %d, want 404", src, rec.Code)
		}
	}
}

func TestMetricsIsHiddenBehindAnyProxyHeader(t *testing.T) {
	e := newEnv(t)
	headers := map[string]string{
		"X-Forwarded-For":  "10.0.0.9",
		"Forwarded":        "for=10.0.0.9",
		"X-Real-Ip":        "10.0.0.9",
		"Cf-Connecting-Ip": "10.0.0.9",
		"Cf-Ray":           "8c0ffee-LIS",
	}
	for k, v := range headers {
		if rec := e.metricsFrom("127.0.0.1:50000", map[string]string{k: v}); rec.Code != http.StatusNotFound {
			t.Errorf("GET /metrics from loopback with %s = %d, want 404", k, rec.Code)
		}
	}
}

func TestIsInternalRequest(t *testing.T) {
	for _, src := range internalSources {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.RemoteAddr = src
		if !server.IsInternalRequest(r) {
			t.Errorf("IsInternalRequest(%s) = false, want true", src)
		}
	}
	for _, src := range publicSources {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.RemoteAddr = src
		if server.IsInternalRequest(r) {
			t.Errorf("IsInternalRequest(%s) = true, want false", src)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.RemoteAddr = "10.0.0.5:1"
	r.Header.Set("Cf-Ray", "x")
	if server.IsInternalRequest(r) {
		t.Error("IsInternalRequest with Cf-Ray from a private address = true, want false")
	}
}

func TestMetricsAfterRunsUseTheExternalIDAndNoURLs(t *testing.T) {
	e := newEnv(t)
	tg := newHeld(t, "ok", 0)
	tg.open()
	e.control.set(func(int) (int, string) { return http.StatusOK, answerFor(t, tg.srv.URL+"/hook") })
	e.mustPut("proj/metrics-job", e.putBody("Same Name"))
	e.authed(http.MethodPost, extPath("proj/metrics-job")+"/trigger", nil)
	waitFor(t, "the run to finish", func() bool {
		runs := e.history("proj/metrics-job", "")
		return len(runs) == 1 && runs[0].Status != ""
	})

	e.control.set(func(int) (int, string) { return http.StatusForbidden, `{}` })
	e.mustPut("proj/denied", e.putBody("Same Name"))
	e.authed(http.MethodPost, extPath("proj/denied")+"/trigger", nil)
	waitFor(t, "the denied run to finish", func() bool { return len(e.history("proj/denied", "")) == 1 })

	text := e.metricsFrom("127.0.0.1:1", nil).Body.String()
	checks := []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"picron_job_runs_total", map[string]string{"job": "proj/metrics-job", "outcome": "success"}, 1},
		{"picron_job_runs_total", map[string]string{"job": "proj/denied", "outcome": "resolve_failed"}, 1},
		{"picron_resolve_failures_total", map[string]string{"job": "proj/denied"}, 1},
		{"picron_job_duration_seconds_count", map[string]string{"job": "proj/metrics-job"}, 1},
	}
	for _, c := range checks {
		got, ok := findSample(t, text, c.name, c.labels)
		if !ok || got != c.want {
			t.Errorf("%s%v = (%v, found=%v), want %v\n%s", c.name, c.labels, got, ok, c.want, text)
		}
	}
	if !strings.Contains(text, "picron_job_lag_seconds") {
		t.Errorf("no lag series declared:\n%s", text)
	}
	if strings.Contains(text, `job="Same Name"`) {
		t.Errorf("a series is labelled with the job name:\n%s", text)
	}
	for _, leak := range []string{"http://", "https://", strings.TrimPrefix(tg.srv.URL, "http://"), strings.TrimPrefix(e.control.srv.URL, "http://")} {
		if strings.Contains(text, leak) {
			t.Errorf("metrics output contains %q", leak)
		}
	}
}
