// Package httpapi is the HTTP surface: provider webhooks, order status, a live SSE stream and health checks.
//
// The webhook handlers do no business logic. They (1) store the raw body, (2) parse it, (3) enqueue the
// payment idempotently, and (4) answer the provider immediately. Balances are only touched by the workers.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/adapter/daraja"
	"github.com/willykar/paybill-consumer/internal/events"
	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
	"github.com/willykar/paybill-consumer/internal/store"
)

// DB is the part of the store the HTTP layer needs (an interface so handlers can be tested without PostgreSQL).
type DB interface {
	LogWebhook(ctx context.Context, source, remoteAddr string, body []byte) (int64, error)
	MarkWebhook(ctx context.Context, eventID int64, txID string, parseErr error) error
	EnqueuePayment(ctx context.Context, p payment.Incoming) (bool, error)
	GetOrder(ctx context.Context, reference string) (store.Order, error)
	CreateOrder(ctx context.Context, reference string, expectedCents int64) (store.Order, error)
	OrderAcceptsPayment(ctx context.Context, reference string) (bool, error)
	Ping(ctx context.Context) error
}

type Server struct {
	DB               DB
	Hub              *events.Hub
	Log              *slog.Logger
	WebhookSecret    string                  // part of every webhook URL; Daraja does not sign callbacks
	AdminToken       string                  // Bearer token for POST /orders
	AllowedIPs       []string                // optional allowlist for webhooks (e.g. Safaricom's published IPs)
	TrustProxy       bool                    // true behind Caddy: read the client IP from X-Forwarded-For
	EnableDaraja     bool                    // serve the Safaricom Daraja C2B endpoints (off for bank-only setups)
	EnableValidation bool                    // answer Daraja's validation callback by checking the reference
	PingEvery        time.Duration           // SSE keep-alive comment interval
	Adapters         map[string]adapter.Bank // served at /webhook/{secret}/{name}
}

const maxBody = 64 << 10

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", s.readyz)
	if s.EnableDaraja {
		mux.HandleFunc("POST /webhook/{secret}/daraja/confirmation", s.guard(s.darajaConfirmation))
		mux.HandleFunc("POST /webhook/{secret}/daraja/validation", s.guard(s.darajaValidation))
	}
	mux.HandleFunc("POST /webhook/{secret}/{adapter}", s.guard(s.bankWebhook))
	mux.HandleFunc("GET /orders/{ref}", s.getOrder)
	mux.HandleFunc("POST /orders", s.createOrder)
	mux.HandleFunc("GET /events", s.events)
	return mux
}

// guard checks the secret path segment (constant-time) and the optional IP allowlist.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.PathValue("secret")), []byte(s.WebhookSecret)) != 1 {
			http.NotFound(w, r) // do not reveal that the path exists
			return
		}
		if len(s.AllowedIPs) > 0 && !contains(s.AllowedIPs, s.clientIP(r)) {
			s.Log.Warn("webhook from unlisted IP", "ip", s.clientIP(r))
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if s.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1]) // the address Caddy itself saw
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ingest is shared by every webhook: log raw, parse, enqueue. ok=false means the provider should retry.
// A parse error wrapping adapter.ErrIgnored (a failed payment, a debit) is stored but never enqueued.
func (s *Server) ingest(r *http.Request, source string, body []byte, parse adapter.Parser) (p payment.Incoming, parseErr error, ok bool) {
	eventID, err := s.DB.LogWebhook(r.Context(), source, s.clientIP(r), body)
	if err != nil {
		s.Log.Error("could not store webhook", "source", source, "err", err)
		return p, nil, false // nothing was saved: make the provider retry
	}
	p, parseErr = parse(body)
	if errors.Is(parseErr, adapter.ErrIgnored) {
		s.Log.Info("notification stored, not credited", "event_id", eventID, "source", source, "reason", parseErr)
		_ = s.DB.MarkWebhook(r.Context(), eventID, p.TxID, parseErr)
		return p, parseErr, true
	}
	if parseErr != nil {
		s.Log.Warn("unparseable webhook kept for review", "event_id", eventID, "source", source, "err", parseErr)
		_ = s.DB.MarkWebhook(r.Context(), eventID, "", parseErr)
		return p, parseErr, true
	}
	inserted, err := s.DB.EnqueuePayment(r.Context(), p)
	if err != nil {
		s.Log.Error("could not enqueue payment", "tx_id", p.TxID, "err", err)
		return p, nil, false
	}
	_ = s.DB.MarkWebhook(r.Context(), eventID, p.TxID, nil)
	s.Log.Info("payment received", "tx_id", p.TxID, "ref", p.AccountRef, "amount", money.FormatKES(p.AmountCents),
		"duplicate", !inserted, "source", source)
	return p, nil, true
}

// darajaConfirmation: the money has already moved. Accept everything we managed to store (even a body we
// could not parse is kept in webhook_events for a human), and ask Daraja to retry only if storing failed.
func (s *Server) darajaConfirmation(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		http.Error(w, "body too large or unreadable", http.StatusBadRequest)
		return
	}
	if _, _, ok := s.ingest(r, "daraja_confirmation", body, daraja.Parse); !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ResultCode": 1, "ResultDesc": "Temporarily unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, daraja.Accepted)
}

// darajaValidation runs BEFORE the money moves (only if Safaricom enabled validation for the shortcode).
// Reject unknown account numbers so the customer gets an error on their phone instead of paying into limbo.
func (s *Server) darajaValidation(w http.ResponseWriter, r *http.Request) {
	if !s.EnableValidation {
		writeJSON(w, http.StatusOK, daraja.Accepted)
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeJSON(w, http.StatusOK, daraja.Accepted) // never block a payment because of our own read error
		return
	}
	var c daraja.Callback
	if json.Unmarshal(body, &c) != nil {
		writeJSON(w, http.StatusOK, daraja.Accepted)
		return
	}
	ok, err := s.DB.OrderAcceptsPayment(r.Context(), c.BillRefNumber)
	if err != nil || ok { // on a database error, accept: the confirmation path will park it as unmatched
		writeJSON(w, http.StatusOK, daraja.Accepted)
		return
	}
	s.Log.Info("validation rejected unknown account", "ref", payment.NormalizeRef(c.BillRefNumber))
	writeJSON(w, http.StatusOK, daraja.RejectInvalidAcct)
}

// bankWebhook serves every registered adapter: KCB, Equity, Co-op, generic. Authentication runs on the
// raw request before anything is stored, so a forged call leaves no trace in the ledger tables.
func (s *Server) bankWebhook(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("adapter")
	bank, found := s.Adapters[name]
	if !found {
		http.NotFound(w, r)
		return
	}
	body, err := readBody(r)
	if err != nil {
		http.Error(w, "body too large or unreadable", http.StatusBadRequest)
		return
	}
	if bank.Auth != nil {
		if err := bank.Auth(r, body); err != nil {
			s.Log.Warn("webhook failed authentication", "adapter", name, "ip", s.clientIP(r))
			w.Header().Set("WWW-Authenticate", `Basic realm="paybill"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	p, parseErr, ok := s.ingest(r, name, body, bank.Parse)
	switch {
	case !ok:
		http.Error(w, "temporarily unavailable, retry", http.StatusServiceUnavailable)
	case parseErr != nil && !errors.Is(parseErr, adapter.ErrIgnored) && !bank.AcceptUnparseable:
		http.Error(w, parseErr.Error(), http.StatusBadRequest) // stored for review; do not retry
	case bank.Ack != nil:
		writeJSON(w, http.StatusOK, bank.Ack(p))
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
	}
}

func readBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
}

func (s *Server) getOrder(w http.ResponseWriter, r *http.Request) {
	o, err := s.DB.GetOrder(r.Context(), r.PathValue("ref"))
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "order not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) createOrder(w http.ResponseWriter, r *http.Request) {
	if s.AdminToken == "" || subtle.ConstantTimeCompare(
		[]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), []byte(s.AdminToken)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		Reference string `json:"reference"`
		Amount    string `json:"amount"` // "1500.00"
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	cents, err := money.ParseKES(in.Amount)
	if err != nil || payment.NormalizeRef(in.Reference) == "" {
		http.Error(w, "reference and a positive amount are required", http.StatusBadRequest)
		return
	}
	o, err := s.DB.CreateOrder(r.Context(), in.Reference, cents)
	if err != nil {
		http.Error(w, "could not create order (duplicate reference?)", http.StatusConflict)
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

// events streams order updates as Server-Sent Events. ?ref=HSE12A limits the stream to one order.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	only := payment.NormalizeRef(r.URL.Query().Get("ref"))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()

	msgs, unsubscribe := s.Hub.Subscribe()
	defer unsubscribe()
	ping := time.NewTicker(s.PingEvery)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n") // keeps Caddy and Cloudflare from closing an idle stream
			fl.Flush()
		case m, open := <-msgs:
			if !open {
				return // dropped for being slow; the browser's EventSource reconnects by itself
			}
			if only != "" && !refMatches(m, only) {
				continue
			}
			fmt.Fprintf(w, "event: order\ndata: %s\n\n", m)
			fl.Flush()
		}
	}
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.DB.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func refMatches(msg []byte, ref string) bool {
	var m struct {
		Reference string `json:"reference"`
	}
	return json.Unmarshal(msg, &m) == nil && m.Reference == ref
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
