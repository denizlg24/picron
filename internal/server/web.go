package server

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"

	"picron/internal/models"
)

func (s *Server) webLogin(w http.ResponseWriter, r *http.Request) {
	s.render(w, "login.html", nil)
}

func (s *Server) webLoginSubmit(w http.ResponseWriter, r *http.Request) {
	username := r.FormValue("username")
	password := r.FormValue("password")

	user, err := s.store.GetUser(username)
	if err != nil || !s.auth.CheckPassword(user.PasswordHash, password) {
		s.render(w, "login.html", map[string]any{"Error": "Invalid credentials"})
		return
	}

	token, err := s.auth.GenerateToken(user.ID, user.Username)
	if err != nil {
		s.render(w, "login.html", map[string]any{"Error": "Internal error"})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) webLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:   "token",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) webDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	jobs, err := s.store.ListJobsWithStatus()
	if err != nil {
		http.Error(w, "Failed to load jobs", http.StatusInternalServerError)
		return
	}
	for i := range jobs {
		jobs[i].NextRun = s.scheduler.NextRun(jobs[i].ID)
	}

	stats, _ := s.store.GetStats()

	s.render(w, "dashboard.html", map[string]any{
		"Jobs":  jobs,
		"Stats": stats,
	})
}

func (s *Server) webCreateJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	timeout, _ := strconv.Atoi(r.FormValue("timeout"))
	if timeout <= 0 {
		timeout = 30
	}

	var headers map[string]string
	if h := r.FormValue("headers"); h != "" && h != "{}" {
		json.Unmarshal([]byte(h), &headers)
	}

	job := models.Job{
		Name:       r.FormValue("name"),
		Expression: r.FormValue("expression"),
		URL:        r.FormValue("url"),
		Method:     r.FormValue("method"),
		Headers:    headers,
		Body:       r.FormValue("body"),
		Timeout:    timeout,
		Enabled:    true,
	}

	if job.Name == "" || job.Expression == "" || job.URL == "" {
		http.Redirect(w, r, "/?error=missing+fields", http.StatusSeeOther)
		return
	}

	if err := s.store.CreateJob(&job); err != nil {
		log.Printf("create job error: %v", err)
		http.Redirect(w, r, "/?error=create+failed", http.StatusSeeOther)
		return
	}
	if err := s.scheduler.Add(job); err != nil {
		s.store.DeleteJob(job.ID)
		http.Redirect(w, r, "/?error=invalid+cron+expression", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) webToggleJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	id := r.PathValue("id")
	s.store.ToggleJob(id)

	job, err := s.store.GetJob(id)
	if err == nil {
		if job.Enabled {
			s.scheduler.Add(*job)
		} else {
			s.scheduler.Remove(id)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) webDeleteJob(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	id := r.PathValue("id")
	s.scheduler.Remove(id)
	s.store.DeleteJob(id)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) webTriggerJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.PathValue("id"))
	if err == nil {
		s.scheduler.Trigger(*job)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) webHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.store.GetJob(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	execs, _ := s.store.GetExecutions(id, 100)
	s.render(w, "history.html", map[string]any{
		"Job":        job,
		"Executions": execs,
	})
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template error: %v", err)
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}
