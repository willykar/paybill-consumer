// Package events fans PostgreSQL notifications out to the worker pool and to browsers.
//
// ONE dedicated connection runs LISTEN. Browsers subscribe to the in-memory Hub, not to PostgreSQL:
// with a pool of 8-10 connections on a 1 GB VM, one LISTEN connection per open browser tab would starve
// the payment workers after a handful of viewers.
package events

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hub delivers messages to every current subscriber. A subscriber that falls behind is dropped rather
// than allowed to block everyone else (its browser reconnects and re-reads the order).
type Hub struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[chan []byte]struct{}{}} }

// Subscribe returns a channel of messages and a function to unsubscribe.
func (h *Hub) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 16)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) Publish(msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default: // too slow: disconnect it instead of blocking the publisher
			delete(h.subs, ch)
			close(ch)
		}
	}
}

func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Listen keeps one connection LISTENing on newPaymentChan and orderPaidChan until ctx ends, reconnecting
// with backoff. New payments poke wake (non-blocking); order updates are published to hub.
func Listen(ctx context.Context, dbURL, newPaymentChan, orderPaidChan string, wake chan<- struct{}, hub *Hub, log *slog.Logger) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := listenOnce(ctx, dbURL, newPaymentChan, orderPaidChan, wake, hub)
		if ctx.Err() != nil {
			return
		}
		log.Error("listener disconnected, reconnecting", "err", err, "in", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func listenOnce(ctx context.Context, dbURL, newPaymentChan, orderPaidChan string, wake chan<- struct{}, hub *Hub) error {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	for _, ch := range []string{newPaymentChan, orderPaidChan} {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
			return err
		}
	}
	// After a reconnect, notifications sent while we were away are gone: wake the workers once so they
	// drain anything that arrived in the gap (the timed fallback would catch it too, just later).
	poke(wake)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		switch n.Channel {
		case newPaymentChan:
			poke(wake)
		case orderPaidChan:
			hub.Publish([]byte(n.Payload))
		}
	}
}

func poke(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default: // a wake-up is already pending; one is enough
	}
}
