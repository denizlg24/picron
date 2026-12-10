package server

import (
	"encoding/json"
	"net/http"

	"picron/internal/models"
	"picron/internal/scheduler"
)

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	user, err := s.store.GetUser(req.Username)
	if err != nil || !s.auth.CheckPassword(user.PasswordHash, req.Password) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	token, err := s.auth.GenerateToken(user.ID, user.Username)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "token generation failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

func (s *Server) apiListJobs(w http.ResponseWriter, r *http.Request) {
	list := s.store.ListJobsWithStatus
	if r.URL.Query().Get("external") == "1" {
		list = s.store.ListResolverJobsWithStatus
	}
	jobs, err := list()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for i := range jobs {
		jobs[i].NextRun = s.scheduler.NextRun(jobs[i].ID)
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) apiCreateJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var req struct {
		models.Job
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	job := req.Job
	if job.ResolverURL != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "resolver_url can only be set through the by-external-id routes"})
		return
	}
	if job.Name == "" || job.Expression == "" || job.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name, expression, and url are required"})
		return
	}
	job.Enabled = req.Enabled == nil || *req.Enabled
	job.ExternalID = nil
	job.ApplyDefaults()
	if err := job.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := scheduler.ValidateSchedule(job.Expression, job.Timezone); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cron expression: " + err.Error()})
		return
	}
	if err := s.store.CreateJob(&job); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if job.Enabled {
		if err := s.scheduler.Add(job); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cron expression: " + err.Error()})
			s.store.DeleteJob(job.ID)
			return
		}
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) apiGetJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) apiUpdateJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	id := r.PathValue("id")
	existing, err := s.store.GetJob(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	var update models.Job
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if update.ResolverURL != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "resolver_url can only be set through the by-external-id routes"})
		return
	}

	if update.Name != "" {
		existing.Name = update.Name
	}
	if update.Expression != "" {
		existing.Expression = update.Expression
	}
	if update.URL != "" {
		existing.URL = update.URL
	}
	if update.Method != "" {
		existing.Method = update.Method
	}
	if update.Headers != nil {
		existing.Headers = update.Headers
	}
	if update.Body != "" {
		existing.Body = update.Body
	}
	if update.Timeout > 0 {
		existing.Timeout = update.Timeout
		existing.TimeoutMs = 0
	}
	if update.TimeoutMs != 0 {
		existing.TimeoutMs = update.TimeoutMs
	}
	if update.Retry != (models.Retry{}) {
		existing.Retry = update.Retry
	}
	if err := existing.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	existing.Enabled = update.Enabled

	if err := s.store.UpdateJob(existing); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if existing.Enabled {
		if err := s.scheduler.Add(*existing); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cron expression"})
			return
		}
	} else {
		s.scheduler.Remove(id)
	}

	writeJSON(w, http.StatusOK, existing)
}

func (s *Server) apiDeleteJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	id := r.PathValue("id")
	s.scheduler.Remove(id)
	if err := s.store.DeleteJob(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) apiTriggerJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	if !s.scheduler.Trigger(*job) {
		writeJSON(w, http.StatusConflict, map[string]string{"status": "skipped"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "triggered"})
}

func (s *Server) apiJobHistory(w http.ResponseWriter, r *http.Request) {
	execs, err := s.store.GetExecutions(r.PathValue("id"), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if execs == nil {
		execs = []models.Execution{}
	}
	writeJSON(w, http.StatusOK, execs)
}

func (s *Server) apiGetStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.GetStats()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
