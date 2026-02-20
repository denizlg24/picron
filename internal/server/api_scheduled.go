package server

import (
	"encoding/json"
	"net/http"
	"time"

	"picron/internal/models"
)

func (s *Server) apiCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string            `json:"url"`
		Method  string            `json:"method"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
		Timeout int               `json:"timeout"`
		RunAt   string            `json:"run_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if req.URL == "" || req.RunAt == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url and run_at are required"})
		return
	}

	runAt, err := time.Parse(time.RFC3339, req.RunAt)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run_at must be RFC3339 format"})
		return
	}
	if runAt.Before(time.Now()) {
		// Allow past times — they'll execute on next poll cycle
	}
	if runAt.After(time.Now().Add(31 * 24 * time.Hour)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run_at must be within 31 days"})
		return
	}

	job := &models.ScheduledJob{
		URL:     req.URL,
		Method:  req.Method,
		Headers: req.Headers,
		Body:    req.Body,
		Timeout: req.Timeout,
		RunAt:   runAt,
	}

	if err := s.store.CreateScheduledJob(job); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) apiListSchedules(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	jobs, err := s.store.ListScheduledJobs(status)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if jobs == nil {
		jobs = []models.ScheduledJob{}
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) apiGetSchedule(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetScheduledJob(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "scheduled job not found"})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) apiCancelSchedule(w http.ResponseWriter, r *http.Request) {
	if err := s.store.CancelScheduledJob(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job not found or not pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}
