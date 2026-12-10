package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"picron/internal/models"
	"picron/internal/resolver"
	"picron/internal/scheduler"
)

const (
	externalPrefix   = "/api/jobs/by-external-id/"
	defaultTimeoutMs = 30000
	defaultBackoffMs = 30000
	maxHistoryLimit  = 500
)

// The {id}/history and by-external-id/{x} patterns collide in ServeMux, so these routes are
// dispatched by hand. The id arrives URL-encoded and its slashes must not split the path.
func (s *Server) serveExternal(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), externalPrefix)
	segments := strings.Split(rest, "/")

	action := ""
	if last := segments[len(segments)-1]; len(segments) > 1 && (last == "trigger" || last == "history") {
		action = last
		segments = segments[:len(segments)-1]
	}
	externalID, err := url.PathUnescape(strings.Join(segments, "/"))
	if err != nil || externalID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid external id"})
		return
	}

	var handler http.HandlerFunc
	switch {
	case action == "" && r.Method == http.MethodPut:
		handler = s.apiUpsertExternal
	case action == "" && r.Method == http.MethodGet:
		handler = s.apiGetExternal
	case action == "" && r.Method == http.MethodDelete:
		handler = s.apiDeleteExternal
	case action == "trigger" && r.Method == http.MethodPost:
		handler = s.apiTriggerExternal
	case action == "history" && r.Method == http.MethodGet:
		handler = s.apiHistoryExternal
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.apiAuth(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("externalId", externalID)
		handler(w, r)
	})(w, r)
}

type upsertRequest struct {
	Name        string        `json:"name"`
	Expression  string        `json:"expression"`
	Timezone    string        `json:"timezone"`
	Enabled     *bool         `json:"enabled"`
	TimeoutMs   int           `json:"timeout_ms"`
	Concurrency string        `json:"concurrency"`
	Retry       *models.Retry `json:"retry"`
	ResolverURL string        `json:"resolver_url"`
}

// jobFromUpsert validates the request and builds the job it describes.
func jobFromUpsert(req upsertRequest, resolverOrigin string) (*models.Job, error) {
	if req.Name == "" || req.Expression == "" || req.ResolverURL == "" {
		return nil, errors.New("name, expression and resolver_url are required")
	}
	if resolverOrigin == "" {
		return nil, errors.New("PICRON_RESOLVER_ORIGIN is not set; resolver jobs cannot be created")
	}
	if _, err := resolver.NormalizeOrigin(req.ResolverURL); err != nil {
		return nil, errors.New("resolver_url must be an http(s) url")
	}
	if !resolver.SameOrigin(resolverOrigin, req.ResolverURL) {
		return nil, errors.New("resolver_url origin does not match PICRON_RESOLVER_ORIGIN")
	}
	if strings.Contains(req.Expression, "TZ=") {
		return nil, errors.New("expression must not contain CRON_TZ or TZ; use the timezone field")
	}
	timeoutMs := req.TimeoutMs
	if timeoutMs == 0 {
		timeoutMs = defaultTimeoutMs
	}

	job := &models.Job{
		Name:        req.Name,
		Expression:  req.Expression,
		Method:      http.MethodGet,
		Enabled:     req.Enabled == nil || *req.Enabled,
		Timeout:     (timeoutMs + 999) / 1000,
		TimeoutMs:   timeoutMs,
		Timezone:    req.Timezone,
		Concurrency: req.Concurrency,
		ResolverURL: req.ResolverURL,
	}
	if job.Concurrency == "" {
		job.Concurrency = models.ConcurrencySkip
	}
	if req.Retry != nil {
		job.Retry = *req.Retry
		if job.Retry.Attempts > 0 && job.Retry.BackoffMs == 0 {
			job.Retry.BackoffMs = defaultBackoffMs
		}
	}
	job.ApplyDefaults()
	if err := job.Validate(); err != nil {
		return nil, err
	}
	if err := scheduler.ValidateSchedule(job.Expression, job.Timezone); err != nil {
		return nil, errors.New("invalid cron expression: " + err.Error())
	}
	return job, nil
}

func (s *Server) apiUpsertExternal(w http.ResponseWriter, r *http.Request) {
	var req upsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	job, err := jobFromUpsert(req, s.cfg.ResolverOrigin)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	created, err := s.store.UpsertByExternalID(r.PathValue("externalId"), job)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if job.Enabled {
		if err := s.scheduler.Add(*job); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	} else {
		s.scheduler.Remove(job.ID)
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, job)
}

func (s *Server) apiGetExternal(w http.ResponseWriter, r *http.Request) {
	view, err := s.store.GetJobViewByExternalID(r.PathValue("externalId"))
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	view.NextRun = s.scheduler.NextRun(view.ID)
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) apiDeleteExternal(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	job, err := s.store.GetJobByExternalID(r.PathValue("externalId"))
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.scheduler.Remove(job.ID)
	if err := s.store.DeleteJob(job.ID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiTriggerExternal(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJobByExternalID(r.PathValue("externalId"))
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.writeTrigger(w, *job)
}

func (s *Server) apiHistoryExternal(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJobByExternalID(r.PathValue("externalId"))
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	runs, err := s.store.GetRuns(job.ID, ParseLimit(r.URL.Query().Get("limit")))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

// ParseLimit reads a history limit: 50 when absent or invalid, at most 500.
func ParseLimit(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 50
	}
	return min(n, maxHistoryLimit)
}

func (s *Server) writeTrigger(w http.ResponseWriter, job models.Job) {
	if !s.scheduler.Trigger(job) {
		writeJSON(w, http.StatusConflict, map[string]string{"status": "skipped"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "triggered"})
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// forwardedHeaders mark a request that came through a proxy such as the Cloudflare
// tunnel, whose connection to picron is loopback whatever the real client is.
var forwardedHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip", "Cf-Connecting-Ip", "Cf-Ray"}

// IsInternalRequest reports whether the request came straight from loopback, a private
// range or CGNAT (Tailscale), and not via a proxy.
func IsInternalRequest(r *http.Request) bool {
	for _, h := range forwardedHeaders {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := addr.Addr().Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip)
}

func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if !IsInternalRequest(r) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.WriteText(w)
}
