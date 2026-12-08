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
	EnableDaraja     bool // Safaricom Daraja C2B endpoints (default off: bank notifications only)
	EnableGeneric    bool // /webhook/{secret}/generic for your own systems (default on)

	// Banks. Each is served at /webhook/{secret}/<bank> only when configured.
	EnableKCB        bool   // KCB Buni IPN
	KCBPublicKeyFile string // optional: verify KCB's Signature header with this PEM key
	EquityUser       string // Equity Jenga IPN: the Basic-auth pair registered in JengaHQ
	EquityPassword   string
	CoopUser         string // Co-op Bank IPN: the Basic-auth pair given to Co-op
	CoopPassword     string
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
		EnableDaraja:     os.Getenv("ENABLE_DARAJA") == "true",
		EnableGeneric:    os.Getenv("ENABLE_GENERIC") != "false",
		EnableKCB:        os.Getenv("ENABLE_KCB") == "true" || os.Getenv("KCB_PUBLIC_KEY_FILE") != "",
		KCBPublicKeyFile: os.Getenv("KCB_PUBLIC_KEY_FILE"),
		EquityUser:       os.Getenv("EQUITY_IPN_USER"),
		EquityPassword:   os.Getenv("EQUITY_IPN_PASSWORD"),
		CoopUser:         os.Getenv("COOP_IPN_USER"),
		CoopPassword:     os.Getenv("COOP_IPN_PASSWORD"),
		AllowedIPs:       splitList(os.Getenv("ALLOWED_IPS")),
		TrustProxy:       os.Getenv("TRUST_PROXY") == "true",
		SSEPingEvery:     getDur("SSE_PING_EVERY", 20*time.Second),
	}
	switch {
	case c.DatabaseURL == "":
		return c, errors.New("DATABASE_URL is required")
	case len(c.WebhookSecret) < 16:
		return c, errors.New("WEBHOOK_SECRET must be at least 16 characters (it is part of the webhook URL)")
	case (c.EquityUser == "") != (c.EquityPassword == ""):
		return c, errors.New("set both EQUITY_IPN_USER and EQUITY_IPN_PASSWORD, or neither")
	case (c.CoopUser == "") != (c.CoopPassword == ""):
		return c, errors.New("set both COOP_IPN_USER and COOP_IPN_PASSWORD, or neither")
	case c.EquityPassword != "" && len(c.EquityPassword) < 12, c.CoopPassword != "" && len(c.CoopPassword) < 12:
		return c, errors.New("bank IPN passwords must be at least 12 characters")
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
