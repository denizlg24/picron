package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

var durationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 900}
var lagBuckets = []float64{0.01, 0.05, 0.1, 0.5, 1, 2.5, 5, 10, 30, 60}

type histogram struct {
	bounds []float64
	counts []uint64
	sum    float64
	count  uint64
}

func newHistogram(bounds []float64) *histogram {
	return &histogram{bounds: bounds, counts: make([]uint64, len(bounds))}
}

func (h *histogram) observe(v float64) {
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.count++
}

type runKey struct{ job, outcome string }

// Registry holds in-memory series; they reset when the process restarts.
type Registry struct {
	mu       sync.Mutex
	runs     map[runKey]uint64
	resolve  map[string]uint64
	duration map[string]*histogram
	lag      map[string]*histogram
}

func New() *Registry {
	return &Registry{
		runs:     map[runKey]uint64{},
		resolve:  map[string]uint64{},
		duration: map[string]*histogram{},
		lag:      map[string]*histogram{},
	}
}

func (r *Registry) IncRun(job, outcome string) {
	r.mu.Lock()
	r.runs[runKey{job, outcome}]++
	r.mu.Unlock()
}

func (r *Registry) IncResolveFailure(job string) {
	r.mu.Lock()
	r.resolve[job]++
	r.mu.Unlock()
}

func (r *Registry) ObserveDuration(job string, seconds float64) {
	r.observe(r.duration, durationBuckets, job, seconds)
}

func (r *Registry) ObserveLag(job string, seconds float64) {
	r.observe(r.lag, lagBuckets, job, seconds)
}

func (r *Registry) observe(set map[string]*histogram, bounds []float64, job string, v float64) {
	if v < 0 {
		v = 0
	}
	r.mu.Lock()
	h, ok := set[job]
	if !ok {
		h = newHistogram(bounds)
		set[job] = h
	}
	h.observe(v)
	r.mu.Unlock()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func EscapeLabel(v string) string { return labelEscaper.Replace(v) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// WriteText renders the Prometheus text exposition format.
func (r *Registry) WriteText(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()

	fmt.Fprintln(w, "# HELP picron_job_runs_total Completed runs by final outcome.")
	fmt.Fprintln(w, "# TYPE picron_job_runs_total counter")
	runKeys := make([]runKey, 0, len(r.runs))
	for k := range r.runs {
		runKeys = append(runKeys, k)
	}
	sort.Slice(runKeys, func(i, j int) bool {
		if runKeys[i].job != runKeys[j].job {
			return runKeys[i].job < runKeys[j].job
		}
		return runKeys[i].outcome < runKeys[j].outcome
	})
	for _, k := range runKeys {
		fmt.Fprintf(w, "picron_job_runs_total{job=\"%s\",outcome=\"%s\"} %d\n", EscapeLabel(k.job), EscapeLabel(k.outcome), r.runs[k])
	}

	writeHistograms(w, "picron_job_duration_seconds", "Run duration excluding retry backoff.", r.duration)
	writeHistograms(w, "picron_job_lag_seconds", "Delay between the scheduled instant and the start of a scheduled run.", r.lag)

	fmt.Fprintln(w, "# HELP picron_resolve_failures_total Failed resolver or token calls.")
	fmt.Fprintln(w, "# TYPE picron_resolve_failures_total counter")
	for _, job := range sortedKeys(r.resolve) {
		fmt.Fprintf(w, "picron_resolve_failures_total{job=\"%s\"} %d\n", EscapeLabel(job), r.resolve[job])
	}
}

func writeHistograms(w io.Writer, name, help string, set map[string]*histogram) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, job := range sortedKeys(set) {
		h := set[job]
		l := EscapeLabel(job)
		for i, b := range h.bounds {
			fmt.Fprintf(w, "%s_bucket{job=\"%s\",le=\"%g\"} %d\n", name, l, b, h.counts[i])
		}
		fmt.Fprintf(w, "%s_bucket{job=\"%s\",le=\"+Inf\"} %d\n", name, l, h.count)
		fmt.Fprintf(w, "%s_sum{job=\"%s\"} %g\n", name, l, h.sum)
		fmt.Fprintf(w, "%s_count{job=\"%s\"} %d\n", name, l, h.count)
	}
}
