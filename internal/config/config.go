// Package config reads settings from the environment. Defaults suit a 1 GB VM.
package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL      string
	ListenAddr       string
	WebhookSecret    string
	AdminToken       string
	Workers          int
	PollInterval     time.Duration
	MaxAttempts      int
	DBMaxConns       int32
	AlertWebhookURL  string
	EnableValidation bool
	AllowedIPs       []string
	TrustProxy       bool
	SSEPingEvery     time.Duration
}

func FromEnv() (Config, error) {
	c := Config{
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		ListenAddr:       get("LISTEN_ADDR", "127.0.0.1:8080"), // only Caddy should reach it
		WebhookSecret:    os.Getenv("WEBHOOK_SECRET"),
		AdminToken:       os.Getenv("ADMIN_TOKEN"),
		Workers:          getInt("WORKERS", 3),
		PollInterval:     getDur("POLL_INTERVAL", 5*time.Second),
		MaxAttempts:      getInt("MAX_ATTEMPTS", 5),
		DBMaxConns:       int32(getInt("DB_MAX_CONNS", 8)),
		AlertWebhookURL:  os.Getenv("ALERT_WEBHOOK_URL"),
		EnableValidation: os.Getenv("ENABLE_VALIDATION") == "true",
		AllowedIPs:       splitList(os.Getenv("ALLOWED_IPS")),
		TrustProxy:       os.Getenv("TRUST_PROXY") == "true",
		SSEPingEvery:     getDur("SSE_PING_EVERY", 20*time.Second),
	}
	switch {
	case c.DatabaseURL == "":
		return c, errors.New("DATABASE_URL is required")
	case len(c.WebhookSecret) < 16:
		return c, errors.New("WEBHOOK_SECRET must be at least 16 characters (it is part of the webhook URL)")
	}
	return c, nil
}

func get(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func getInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n > 0 {
		return n
	}
	return def
}

func getDur(k string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(k)); err == nil && d > 0 {
		return d
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
