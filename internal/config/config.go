package config

import "os"

type Config struct {
	Port      string
	DBPath    string
	JWTSecret string
	AdminUser string
	AdminPass string
	// ResolverOrigin pins where resolver_url may point; empty disables resolver jobs.
	ResolverOrigin string
}

func Load() *Config {
	return &Config{
		Port:           env("PORT", "8080"),
		DBPath:         env("DB_PATH", "./data/picron.db"),
		JWTSecret:      env("JWT_SECRET", "change-me-in-production"),
		AdminUser:      env("ADMIN_USER", "admin"),
		AdminPass:      env("ADMIN_PASS", "admin"),
		ResolverOrigin: env("PICRON_RESOLVER_ORIGIN", ""),
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
