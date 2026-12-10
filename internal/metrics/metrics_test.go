package metrics_test

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"picron/internal/metrics"
)

type sample struct {
	name   string
	labels map[string]string
	value  float64
}

func parseExposition(t *testing.T, text string) []sample {
	t.Helper()
	var out []sample
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		if sp < 0 {
			t.Fatalf("malformed sample line %q", line)
		}
		v, err := strconv.ParseFloat(line[sp+1:], 64)
		if err != nil {
			t.Fatalf("malformed value in %q: %v", line, err)
		}
		series := line[:sp]
		s := sample{labels: map[string]string{}, value: v}
		open := strings.IndexByte(series, '{')
		if open < 0 {
			s.name = series
			out = append(out, s)
			continue
		}
		s.name = series[:open]
		body := strings.TrimSuffix(series[open+1:], "}")
		for len(body) > 0 {
			eq := strings.IndexByte(body, '=')
			if eq < 0 || len(body) < eq+2 || body[eq+1] != '"' {
				t.Fatalf("malformed labels in %q", line)
			}
			key := body[:eq]
			rest := body[eq+2:]
			var val strings.Builder
			i := 0
			for ; i < len(rest); i++ {
				c := rest[i]
				if c == '\\' && i+1 < len(rest) {
					i++
					switch rest[i] {
					case 'n':
						val.WriteByte('\n')
					default:
						val.WriteByte(rest[i])
					}
					continue
				}
				if c == '"' {
					break
				}
				val.WriteByte(c)
			}
			s.labels[key] = val.String()
			body = strings.TrimPrefix(rest[i+1:], ",")
		}
		out = append(out, s)
	}
	return out
}

func find(samples []sample, name string, labels map[string]string) (float64, bool) {
	for _, s := range samples {
		if s.name != name || len(s.labels) != len(labels) {
			continue
		}
		match := true
		for k, v := range labels {
			if s.labels[k] != v {
				match = false
				break
			}
		}
		if match {
			return s.value, true
		}
	}
	return 0, false
}

func render(t *testing.T, r *metrics.Registry) []sample {
	t.Helper()
	var b bytes.Buffer
	r.WriteText(&b)
	return parseExposition(t, b.String())
}

func expectValue(t *testing.T, samples []sample, name string, labels map[string]string, want float64) {
	t.Helper()
	got, ok := find(samples, name, labels)
	if !ok {
		t.Errorf("series %s%v missing", name, labels)
		return
	}
	if got != want {
		t.Errorf("%s%v = %v, want %v", name, labels, got, want)
	}
}

func TestRunsAreCountedByJobAndOutcome(t *testing.T) {
	r := metrics.New()
	r.IncRun("backup", "success")
	r.IncRun("backup", "success")
	r.IncRun("backup", "failed")
	r.IncRun("digest", "skipped")
	s := render(t, r)

	expectValue(t, s, "picron_job_runs_total", map[string]string{"job": "backup", "outcome": "success"}, 2)
	expectValue(t, s, "picron_job_runs_total", map[string]string{"job": "backup", "outcome": "failed"}, 1)
	expectValue(t, s, "picron_job_runs_total", map[string]string{"job": "digest", "outcome": "skipped"}, 1)
}

func TestResolveFailuresAreCountedPerJob(t *testing.T) {
	r := metrics.New()
	r.IncResolveFailure("backup")
	r.IncResolveFailure("backup")
	r.IncResolveFailure("backup")
	expectValue(t, render(t, r), "picron_resolve_failures_total", map[string]string{"job": "backup"}, 3)
}

func TestDurationHistogramIsExposed(t *testing.T) {
	r := metrics.New()
	r.ObserveDuration("backup", 0.25)
	r.ObserveDuration("backup", 0.75)
	s := render(t, r)
	expectValue(t, s, "picron_job_duration_seconds_count", map[string]string{"job": "backup"}, 2)
	expectValue(t, s, "picron_job_duration_seconds_sum", map[string]string{"job": "backup"}, 1.0)
	expectValue(t, s, "picron_job_duration_seconds_bucket", map[string]string{"job": "backup", "le": "+Inf"}, 2)
}

func TestLagHistogramIsExposed(t *testing.T) {
	r := metrics.New()
	r.ObserveLag("backup", 1.5)
	s := render(t, r)
	expectValue(t, s, "picron_job_lag_seconds_count", map[string]string{"job": "backup"}, 1)
	expectValue(t, s, "picron_job_lag_seconds_sum", map[string]string{"job": "backup"}, 1.5)
	expectValue(t, s, "picron_job_lag_seconds_bucket", map[string]string{"job": "backup", "le": "+Inf"}, 1)
}

func TestHistogramBucketsAreCumulative(t *testing.T) {
	r := metrics.New()
	for _, v := range []float64{0.001, 0.5, 3, 120} {
		r.ObserveDuration("j", v)
	}
	var prev float64 = -1
	n := 0
	for _, s := range render(t, r) {
		if s.name != "picron_job_duration_seconds_bucket" || s.labels["job"] != "j" {
			continue
		}
		n++
		if s.value < prev {
			t.Errorf("bucket le=%s value %v below previous %v", s.labels["le"], s.value, prev)
		}
		prev = s.value
	}
	if n < 2 {
		t.Fatalf("found %d buckets, want several", n)
	}
	if prev != 4 {
		t.Fatalf("last bucket = %v, want 4 (all observations)", prev)
	}
}

func TestEscapeLabelFollowsPrometheusRules(t *testing.T) {
	cases := map[string]string{
		`plain`:      `plain`,
		`a"b`:        `a\"b`,
		`a\b`:        `a\\b`,
		"line\nnext": `line\nnext`,
	}
	for in, want := range cases {
		if got := metrics.EscapeLabel(in); got != want {
			t.Errorf("EscapeLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJobLabelRoundTripsThroughEscaping(t *testing.T) {
	r := metrics.New()
	name := "say \"hi\" \\ there\nnow"
	r.IncRun(name, "success")
	expectValue(t, render(t, r), "picron_job_runs_total", map[string]string{"job": name, "outcome": "success"}, 1)
}
