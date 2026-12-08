// Package store is all PostgreSQL access: the raw webhook log, the payment queue, the ledger and the outbox.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/willykar/paybill-consumer/internal/payment"
)

// Channels used with LISTEN/NOTIFY. Payloads stay small (ids and statuses): PostgreSQL caps them at 8000 bytes.
const (
	ChanNewPayment = "new_payment"
	ChanOrderPaid  = "order_paid"
)

// ErrNotFound is returned when an order reference does not exist.
var ErrNotFound = errors.New("not found")

type Store struct{ Pool *pgxpool.Pool }

func Connect(ctx context.Context, url string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns // keep low on a 1 GB VM; the LISTEN connection is separate
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{Pool: pool}, nil
}

func (s *Store) Close()                         { s.Pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.Pool.Ping(ctx) }

// LogWebhook stores a callback exactly as received, before any parsing. It returns the event id.
func (s *Store) LogWebhook(ctx context.Context, source, remoteAddr string, body []byte) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO webhook_events (source, remote_addr, raw_body) VALUES ($1, $2, $3) RETURNING id`,
		source, remoteAddr, string(body)).Scan(&id)
	return id, err
}

// MarkWebhook records the outcome of parsing an event: the tx id when it parsed, or why it did not.
func (s *Store) MarkWebhook(ctx context.Context, eventID int64, txID string, parseErr error) error {
	var msg *string
	if parseErr != nil {
		m := parseErr.Error()
		msg = &m
	}
	var tx *string
	if txID != "" {
		tx = &txID
	}
	_, err := s.Pool.Exec(ctx, `UPDATE webhook_events SET tx_id = $2, parse_error = $3 WHERE id = $1`, eventID, tx, msg)
	return err
}

// EnqueuePayment inserts the payment job and notifies the workers in ONE statement-level transaction.
// A duplicate tx_id (provider retry) changes nothing: inserted=false.
func (s *Store) EnqueuePayment(ctx context.Context, p payment.Incoming) (inserted bool, err error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var paidAt *time.Time
	if !p.PaidAt.IsZero() {
		paidAt = &p.PaidAt
	}
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO payment_jobs (tx_id, account_ref, amount_cents, msisdn, payer_name, paid_at, source, raw_payload)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8)
		ON CONFLICT (tx_id) DO NOTHING
		RETURNING id`,
		p.TxID, payment.NormalizeRef(p.AccountRef), p.AmountCents, p.MSISDN, p.PayerName, paidAt, p.Source, []byte(p.Raw)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ChanNewPayment, fmt.Sprint(id)); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx) // NOTIFY is delivered only if this commit succeeds
}

// Order is the public view of an order.
type Order struct {
	Reference           string     `json:"reference"`
	AmountExpectedCents int64      `json:"amount_expected_cents"`
	AmountPaidCents     int64      `json:"amount_paid_cents"`
	Status              string     `json:"status"`
	PaidAt              *time.Time `json:"paid_at,omitempty"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

func (s *Store) CreateOrder(ctx context.Context, reference string, expectedCents int64) (Order, error) {
	var o Order
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO orders (reference, amount_expected_cents) VALUES ($1, $2)
		RETURNING reference, amount_expected_cents, amount_paid_cents, status, paid_at, updated_at`,
		payment.NormalizeRef(reference), expectedCents).
		Scan(&o.Reference, &o.AmountExpectedCents, &o.AmountPaidCents, &o.Status, &o.PaidAt, &o.UpdatedAt)
	return o, err
}

func (s *Store) GetOrder(ctx context.Context, reference string) (Order, error) {
	var o Order
	err := s.Pool.QueryRow(ctx, `
		SELECT reference, amount_expected_cents, amount_paid_cents, status, paid_at, updated_at
		FROM orders WHERE reference = $1`, payment.NormalizeRef(reference)).
		Scan(&o.Reference, &o.AmountExpectedCents, &o.AmountPaidCents, &o.Status, &o.PaidAt, &o.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, ErrNotFound
	}
	return o, err
}

// OrderAcceptsPayment is for Daraja's validation callback: does this reference belong to an order?
func (s *Store) OrderAcceptsPayment(ctx context.Context, reference string) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM orders WHERE reference = $1)`,
		payment.NormalizeRef(reference)).Scan(&ok)
	return ok, err
}

// Result of processing one job, for logs and metrics.
type Result struct {
	JobID     int64
	TxID      string
	Outcome   string // done, unmatched
	Reference string
	Status    payment.Status
	Overpaid  int64
}

// ProcessNext claims ONE pending job with FOR UPDATE SKIP LOCKED and settles it in the SAME transaction:
// the order is credited, the job marked done (or unmatched), side effects queued in the outbox, and
// order_paid notified, all committed together or not at all. found=false means the queue is empty.
// Because the claim and the work share one transaction, a crash simply releases the row lock: there is
// no "processing" state that can get stuck.
func (s *Store) ProcessNext(ctx context.Context) (res Result, found bool, err error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return res, false, err
	}
	defer tx.Rollback(ctx)

	var amount int64
	var ref string
	err = tx.QueryRow(ctx, `
		SELECT id, tx_id, account_ref, amount_cents FROM payment_jobs
		WHERE status = 'pending'
		ORDER BY created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1`).Scan(&res.JobID, &res.TxID, &ref, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, false, tx.Commit(ctx)
	}
	if err != nil {
		return res, false, err
	}
	ref = payment.NormalizeRef(ref) // tolerate a reference fixed by hand before re-queueing
	res.Reference = ref

	var orderID, expected, paid int64
	err = tx.QueryRow(ctx, `
		SELECT id, amount_expected_cents, amount_paid_cents FROM orders
		WHERE reference = $1 FOR UPDATE`, ref).Scan(&orderID, &expected, &paid)
	if errors.Is(err, pgx.ErrNoRows) {
		// Customer mistyped the account number: park it for a human, never retry forever.
		res.Outcome = "unmatched"
		if _, err := tx.Exec(ctx, `UPDATE payment_jobs SET status = 'unmatched', processed_at = now() WHERE id = $1`, res.JobID); err != nil {
			return res, true, err
		}
		if err := queueOutbox(ctx, tx, res.JobID, "unmatched_alert", map[string]any{
			"tx_id": res.TxID, "account_ref": ref, "amount_cents": amount}); err != nil {
			return res, true, err
		}
		return res, true, tx.Commit(ctx)
	}
	if err != nil {
		return res, true, err
	}

	newPaid, status, over := payment.Apply(expected, paid, amount)
	res.Outcome, res.Status, res.Overpaid = "done", status, over
	if _, err := tx.Exec(ctx, `
		UPDATE orders SET amount_paid_cents = $2, status = $3, updated_at = now(),
		       paid_at = CASE WHEN $3 = 'PAID' AND paid_at IS NULL THEN now() ELSE paid_at END
		WHERE id = $1`, orderID, newPaid, string(status)); err != nil {
		return res, true, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payment_jobs SET status = 'done', order_id = $2, processed_at = now() WHERE id = $1`,
		res.JobID, orderID); err != nil {
		return res, true, err
	}
	if over > 0 {
		if err := queueOutbox(ctx, tx, res.JobID, "overpayment_alert", map[string]any{
			"tx_id": res.TxID, "reference": ref, "overpaid_cents": over}); err != nil {
			return res, true, err
		}
	}
	note, _ := json.Marshal(map[string]any{
		"reference": ref, "status": status, "amount_paid_cents": newPaid, "amount_expected_cents": expected})
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ChanOrderPaid, string(note)); err != nil {
		return res, true, err
	}
	return res, true, tx.Commit(ctx)
}

// RecordFailure counts a failed attempt outside the rolled-back transaction; after maxAttempts the job
// is marked failed so one poisoned row cannot block the queue or loop forever.
func (s *Store) RecordFailure(ctx context.Context, jobID int64, cause error, maxAttempts int) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE payment_jobs
		SET attempts = attempts + 1, last_error = $2,
		    status = CASE WHEN attempts + 1 >= $3 THEN 'failed' ELSE status END,
		    processed_at = CASE WHEN attempts + 1 >= $3 THEN now() ELSE processed_at END
		WHERE id = $1 AND status = 'pending'`, jobID, cause.Error(), maxAttempts)
	return err
}

func queueOutbox(ctx context.Context, tx pgx.Tx, jobID int64, kind string, payload map[string]any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO receipt_outbox (payment_job_id, kind, payload) VALUES ($1, $2, $3)`, jobID, kind, b)
	return err
}

// OutboxItem is one queued side effect.
type OutboxItem struct {
	ID      int64
	Kind    string
	Payload json.RawMessage
}

// ClaimOutbox takes one pending item (SKIP LOCKED) and hands it to send; the outcome is saved in the
// same transaction. send returning an error leaves it pending until maxAttempts, then failed.
func (s *Store) ClaimOutbox(ctx context.Context, maxAttempts int, send func(OutboxItem) (status string, err error)) (found bool, err error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var it OutboxItem
	err = tx.QueryRow(ctx, `
		SELECT id, kind, payload FROM receipt_outbox WHERE status = 'pending'
		ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&it.ID, &it.Kind, &it.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	status, sendErr := send(it)
	if sendErr != nil {
		_, err = tx.Exec(ctx, `
			UPDATE receipt_outbox SET attempts = attempts + 1, last_error = $2,
			       status = CASE WHEN attempts + 1 >= $3 THEN 'failed' ELSE 'pending' END
			WHERE id = $1`, it.ID, sendErr.Error(), maxAttempts)
	} else {
		_, err = tx.Exec(ctx, `UPDATE receipt_outbox SET status = $2, sent_at = now() WHERE id = $1`, it.ID, status)
	}
	if err != nil {
		return true, err
	}
	return true, tx.Commit(ctx)
}
