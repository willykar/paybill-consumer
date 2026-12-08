// paybill is the whole service in one binary: webhook ingestion, the worker pool, the outbox sender,
// the LISTEN/NOTIFY bridge and the SSE endpoint, against PostgreSQL on localhost.
//
//	paybill            run the service
//	paybill migrate    apply migrations/*.sql (safe to repeat)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/adapter/coop"
	"github.com/willykar/paybill-consumer/internal/adapter/equity"
	"github.com/willykar/paybill-consumer/internal/adapter/generic"
	"github.com/willykar/paybill-consumer/internal/adapter/kcb"
	"github.com/willykar/paybill-consumer/internal/config"
	"github.com/willykar/paybill-consumer/internal/events"
	"github.com/willykar/paybill-consumer/internal/httpapi"
	"github.com/willykar/paybill-consumer/internal/store"
	"github.com/willykar/paybill-consumer/internal/worker"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.FromEnv()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := migrate(ctx, db, "migrations"); err != nil {
			log.Error("migrate", "err", err)
			os.Exit(1)
		}
		log.Info("migrations applied")
		return
	}

	hub := events.NewHub()
	wake := make(chan struct{}, 1)
	var bg sync.WaitGroup
	start := func(f func()) { bg.Add(1); go func() { defer bg.Done(); f() }() }

	start(func() { events.Listen(ctx, cfg.DatabaseURL, store.ChanNewPayment, store.ChanOrderPaid, wake, hub, log) })
	start(func() {
		worker.Pool{DB: db, Workers: cfg.Workers, PollInterval: cfg.PollInterval, MaxAttempts: cfg.MaxAttempts,
			Wake: wake, Log: log}.Run(ctx)
	})
	start(func() {
		worker.OutboxSender{DB: db, Send: alertSender(cfg.AlertWebhookURL), Every: 10 * time.Second,
			MaxAttempts: cfg.MaxAttempts, Log: log}.Run(ctx)
	})

	adapters, err := bankAdapters(cfg)
	if err != nil {
		log.Error("adapters", "err", err)
		os.Exit(2)
	}
	api := &httpapi.Server{
		DB: db, Hub: hub, Log: log, WebhookSecret: cfg.WebhookSecret, AdminToken: cfg.AdminToken,
		AllowedIPs: cfg.AllowedIPs, TrustProxy: cfg.TrustProxy, EnableValidation: cfg.EnableValidation,
		EnableDaraja: cfg.EnableDaraja, PingEvery: cfg.SSEPingEvery, Adapters: adapters,
	}
	srv := &http.Server{Addr: cfg.ListenAddr, Handler: api.Routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second} // no WriteTimeout: SSE streams stay open
	go func() {
		names := make([]string, 0, len(adapters))
		for n := range adapters {
			names = append(names, n)
		}
		sort.Strings(names)
		log.Info("listening", "addr", cfg.ListenAddr, "workers", cfg.Workers, "adapters", names, "daraja", cfg.EnableDaraja)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down: closing HTTP first, then letting in-flight payments commit")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	bg.Wait()
	log.Info("stopped cleanly")
}

// bankAdapters builds the providers served at /webhook/{secret}/{name}. A bank is served only when it is
// configured, so an unused bank has no endpoint at all.
func bankAdapters(cfg config.Config) (map[string]adapter.Bank, error) {
	m := map[string]adapter.Bank{}
	if cfg.EnableGeneric {
		m["generic"] = adapter.Bank{Parse: generic.Parse}
	}
	if cfg.EquityUser != "" {
		m["equity"] = adapter.Bank{Parse: equity.Parse, Auth: adapter.BasicAuth(cfg.EquityUser, cfg.EquityPassword),
			AcceptUnparseable: true}
	}
	if cfg.CoopUser != "" {
		m["coop"] = adapter.Bank{Parse: coop.Parse, Auth: adapter.BasicAuth(cfg.CoopUser, cfg.CoopPassword),
			Ack: coop.Ack, AcceptUnparseable: true}
	}
	if cfg.EnableKCB {
		b := adapter.Bank{Parse: kcb.Parse, Ack: kcb.Ack, AcceptUnparseable: true}
		if cfg.KCBPublicKeyFile != "" {
			pemBytes, err := os.ReadFile(cfg.KCBPublicKeyFile)
			if err != nil {
				return nil, fmt.Errorf("KCB_PUBLIC_KEY_FILE: %w", err)
			}
			if b.Auth, err = kcb.VerifySignature(pemBytes); err != nil {
				return nil, err
			}
		}
		m["kcb"] = b
	}
	return m, nil
}

// alertSender posts outbox alerts as JSON to ALERT_WEBHOOK_URL (any HTTP endpoint: a Slack or Discord
// incoming webhook, an email relay, your own service). With no URL set, items are marked "skipped".
func alertSender(url string) func(store.OutboxItem) (string, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	return func(it store.OutboxItem) (string, error) {
		if url == "" {
			return "skipped", nil
		}
		body, _ := json.Marshal(map[string]any{"kind": it.Kind, "payload": it.Payload,
			"text": fmt.Sprintf("Paybill %s: %s", it.Kind, it.Payload)})
		resp, err := client.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("alert webhook returned %d", resp.StatusCode)
		}
		return "sent", nil
	}
}

func migrate(ctx context.Context, db *store.Store, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if _, err := db.Pool.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	return nil
}
