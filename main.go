package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"picron/internal/auth"
	"picron/internal/config"
	"picron/internal/metrics"
	"picron/internal/oauth"
	"picron/internal/resolver"
	"picron/internal/scheduler"
	"picron/internal/server"
	"picron/internal/store"
)

func main() {
	cfg := config.Load()

	db, err := store.New(cfg.DBPath)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer db.Close()

	authenticator := auth.New(cfg.JWTSecret)

	if err := db.EnsureUser(cfg.AdminUser, cfg.AdminPass, authenticator); err != nil {
		log.Fatalf("setup user: %v", err)
	}

	if cfg.ResolverOrigin != "" {
		if _, err := resolver.NormalizeOrigin(cfg.ResolverOrigin); err != nil {
			log.Printf("PICRON_RESOLVER_ORIGIN is invalid (%v); resolver jobs are disabled", err)
			cfg.ResolverOrigin = ""
		}
	}

	registry := metrics.New()
	client := scheduler.NewHTTPClient()
	tokens := oauth.NewTokenSource(oauth.ConfigFromEnv(os.Getenv), client, time.Now)
	runner := scheduler.NewRunner(client, &resolver.Client{HTTP: client, Tokens: tokens, Origin: cfg.ResolverOrigin}, db, registry)

	sched := scheduler.New(db, runner)
	if err := sched.LoadJobs(); err != nil {
		log.Fatalf("load jobs: %v", err)
	}
	sched.Start()
	defer sched.Stop()

	srv := server.New(db, sched, authenticator, cfg, registry)

	httpSrv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      srv,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("picron listening on :%s", cfg.Port)
		if err := httpSrv.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("shutting down...")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpSrv.Shutdown(ctx)
}
