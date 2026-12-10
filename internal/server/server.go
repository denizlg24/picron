package server

import (
	"context"
	"embed"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	"sync"

	"picron/internal/auth"
	"picron/internal/config"
	"picron/internal/metrics"
	"picron/internal/scheduler"
	"picron/internal/store"
)

//go:embed all:templates
var templateFS embed.FS

//go:embed all:static
var staticFS embed.FS

type Server struct {
	store     *store.Store
	scheduler *scheduler.Scheduler
	auth      *auth.Auth
	cfg       *config.Config
	tmpl      *template.Template
	mux       *http.ServeMux
	metrics   *metrics.Registry
	// writeMu spans each job write and the scheduler change that follows it.
	writeMu sync.Mutex
}

type contextKey string

const claimsKey contextKey = "claims"

func New(st *store.Store, sc *scheduler.Scheduler, a *auth.Auth, cfg *config.Config, m *metrics.Registry) *Server {
	s := &Server{
		store:     st,
		scheduler: sc,
		auth:      a,
		cfg:       cfg,
		mux:       http.NewServeMux(),
		metrics:   m,
	}

	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{
		"statusClass": func(code *int) string {
			if code == nil {
				return "none"
			}
			if *code >= 200 && *code < 400 {
				return "ok"
			}
			return "err"
		},
	}).ParseFS(templateFS, "templates/*.html"))

	staticSub, _ := fs.Sub(staticFS, "static")

	// API
	s.mux.HandleFunc("POST /api/login", s.apiLogin)
	s.mux.HandleFunc("GET /api/jobs", s.apiAuth(s.apiListJobs))
	s.mux.HandleFunc("POST /api/jobs", s.apiAuth(s.apiCreateJob))
	s.mux.HandleFunc("GET /api/jobs/{id}", s.apiAuth(s.apiGetJob))
	s.mux.HandleFunc("PUT /api/jobs/{id}", s.apiAuth(s.apiUpdateJob))
	s.mux.HandleFunc("DELETE /api/jobs/{id}", s.apiAuth(s.apiDeleteJob))
	s.mux.HandleFunc("POST /api/jobs/{id}/trigger", s.apiAuth(s.apiTriggerJob))
	s.mux.HandleFunc("GET /api/jobs/{id}/history", s.apiAuth(s.apiJobHistory))
	s.mux.HandleFunc("GET /api/stats", s.apiAuth(s.apiGetStats))

	s.mux.HandleFunc("GET /metrics", s.metricsHandler)

	// Scheduled jobs API
	s.mux.HandleFunc("POST /api/schedules", s.apiAuth(s.apiCreateSchedule))
	s.mux.HandleFunc("GET /api/schedules", s.apiAuth(s.apiListSchedules))
	s.mux.HandleFunc("GET /api/schedules/{id}", s.apiAuth(s.apiGetSchedule))
	s.mux.HandleFunc("DELETE /api/schedules/{id}", s.apiAuth(s.apiCancelSchedule))

	// Web
	s.mux.HandleFunc("GET /login", s.webLogin)
	s.mux.HandleFunc("POST /login", s.webLoginSubmit)
	s.mux.HandleFunc("GET /logout", s.webLogout)
	s.mux.HandleFunc("GET /", s.webAuth(s.webDashboard))
	s.mux.HandleFunc("POST /jobs", s.webAuth(s.webCreateJob))
	s.mux.HandleFunc("POST /jobs/{id}/toggle", s.webAuth(s.webToggleJob))
	s.mux.HandleFunc("POST /jobs/{id}/delete", s.webAuth(s.webDeleteJob))
	s.mux.HandleFunc("POST /jobs/{id}/trigger", s.webAuth(s.webTriggerJob))
	s.mux.HandleFunc("GET /jobs/{id}/history", s.webAuth(s.webHistory))

	// Static
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticSub)))

	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.EscapedPath(), externalPrefix) {
		s.serveExternal(w, r)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) apiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = h[7:]
		}
		if token == "" {
			if c, err := r.Cookie("token"); err == nil {
				token = c.Value
			}
		}
		if token == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		claims, err := s.auth.ValidateToken(token)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) webAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("token")
		if err != nil || c.Value == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if _, err := s.auth.ValidateToken(c.Value); err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}
