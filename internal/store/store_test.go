package store

// Integration tests against a real, disposable PostgreSQL. Skipped unless TEST_DATABASE_URL is set.
// WARNING: they drop and recreate every table in that database.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/willykar/paybill-consumer/internal/payment"
)

func testDB(t *testing.T) (*Store, string) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run database tests")
	}
	ctx := context.Background()
	s, err := Connect(ctx, url, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.Pool.Exec(ctx, `DROP TABLE IF EXISTS receipt_outbox, payment_jobs, webhook_events, orders CASCADE`); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join("..", "..", "migrations", "*.sql"))
	sort.Strings(files)
	for _, f := range files {
		sql, _ := os.ReadFile(f)
		if _, err := s.Pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	return s, url
}

func pay(tx, ref string, cents int64) payment.Incoming {
	return payment.Incoming{TxID: tx, AccountRef: ref, AmountCents: cents, Source: "test",
		Raw: json.RawMessage(fmt.Sprintf(`{"tx":%q}`, tx))}
}

func drain(t *testing.T, s *Store) {
	t.Helper()
	for {
		_, found, err := s.ProcessNext(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			return
		}
	}
}

func TestDuplicateCallbacksCreditOnce(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	s.CreateOrder(ctx, "hse12a", 150000)
	for i := 0; i < 3; i++ { // the provider retries the same callback
		inserted, err := s.EnqueuePayment(ctx, pay("RKT1", " hse 12a", 150000))
		if err != nil || inserted != (i == 0) {
			t.Fatalf("attempt %d: inserted=%v err=%v", i, inserted, err)
		}
	}
	drain(t, s)
	o, _ := s.GetOrder(ctx, "HSE12A")
	if o.AmountPaidCents != 150000 || o.Status != "PAID" || o.PaidAt == nil {
		t.Fatalf("order %+v: must be credited exactly once", o)
	}
}

func TestPartialThenPaidThenOverpaid(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	s.CreateOrder(ctx, "INV1", 150000)
	steps := []struct {
		cents  int64
		status string
	}{{50000, "PARTIAL"}, {100000, "PAID"}, {2000, "PAID"}}
	for i, st := range steps {
		s.EnqueuePayment(ctx, pay(fmt.Sprintf("TX%d", i), "INV1", st.cents))
		drain(t, s)
		if o, _ := s.GetOrder(ctx, "INV1"); o.Status != st.status {
			t.Fatalf("step %d: status %s, want %s", i, o.Status, st.status)
		}
	}
	var alerts int
	s.Pool.QueryRow(ctx, `SELECT count(*) FROM receipt_outbox WHERE kind = 'overpayment_alert'`).Scan(&alerts)
	if alerts != 1 {
		t.Fatalf("overpayment alerts = %d, want 1", alerts)
	}
}

func TestUnmatchedIsParkedWithAnAlert(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	s.EnqueuePayment(ctx, pay("TYPO1", "HSE99", 5000))
	drain(t, s)
	var status string
	var alerts int
	s.Pool.QueryRow(ctx, `SELECT status FROM payment_jobs WHERE tx_id = 'TYPO1'`).Scan(&status)
	s.Pool.QueryRow(ctx, `SELECT count(*) FROM receipt_outbox WHERE kind = 'unmatched_alert'`).Scan(&alerts)
	if status != "unmatched" || alerts != 1 {
		t.Fatalf("status=%s alerts=%d", status, alerts)
	}
	if _, found, _ := s.ProcessNext(ctx); found {
		t.Fatal("an unmatched job must not be retried")
	}
}

// The heart of the design: many workers, one queue, every payment applied exactly once.
func TestConcurrentWorkersApplyEachPaymentExactlyOnce(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	const orders, perOrder = 10, 20
	for o := 0; o < orders; o++ {
		s.CreateOrder(ctx, fmt.Sprintf("ACC%d", o), 1_000_000)
		for p := 0; p < perOrder; p++ {
			s.EnqueuePayment(ctx, pay(fmt.Sprintf("T%d-%d", o, p), fmt.Sprintf("ACC%d", o), 100))
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[int64]int{}
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				res, found, err := s.ProcessNext(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if !found {
					return
				}
				mu.Lock()
				seen[res.JobID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != orders*perOrder {
		t.Fatalf("processed %d distinct jobs, want %d", len(seen), orders*perOrder)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("job %d processed %d times", id, n)
		}
	}
	var total int64
	s.Pool.QueryRow(ctx, `SELECT sum(amount_paid_cents) FROM orders`).Scan(&total)
	if total != orders*perOrder*100 {
		t.Fatalf("ledger total %d, want %d", total, orders*perOrder*100)
	}
}

func TestNotifyArrivesOnlyAfterCommit(t *testing.T) {
	s, url := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	conn.Exec(ctx, "LISTEN "+ChanNewPayment)
	conn.Exec(ctx, "LISTEN "+ChanOrderPaid)
	s.CreateOrder(ctx, "N1", 100)
	s.EnqueuePayment(ctx, pay("NT1", "N1", 100))
	if n, err := conn.WaitForNotification(ctx); err != nil || n.Channel != ChanNewPayment {
		t.Fatalf("first notification: %v %v", n, err)
	}
	drain(t, s)
	n, err := conn.WaitForNotification(ctx)
	if err != nil || n.Channel != ChanOrderPaid {
		t.Fatalf("second notification: %v %v", n, err)
	}
	var m map[string]any
	if json.Unmarshal([]byte(n.Payload), &m) != nil || m["reference"] != "N1" || m["status"] != "PAID" {
		t.Fatalf("payload %s", n.Payload)
	}
}

func TestFailuresEndInFailedNotForever(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	s.EnqueuePayment(ctx, pay("BAD1", "X", 100))
	var id int64
	s.Pool.QueryRow(ctx, `SELECT id FROM payment_jobs WHERE tx_id = 'BAD1'`).Scan(&id)
	for i := 0; i < 3; i++ {
		s.RecordFailure(ctx, id, fmt.Errorf("boom %d", i), 3)
	}
	var status string
	var attempts int
	s.Pool.QueryRow(ctx, `SELECT status, attempts FROM payment_jobs WHERE id = $1`, id).Scan(&status, &attempts)
	if status != "failed" || attempts != 3 {
		t.Fatalf("status=%s attempts=%d", status, attempts)
	}
}

func TestOutboxSendsOnceAndRetriesFailures(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	s.EnqueuePayment(ctx, pay("U1", "NOPE", 100))
	drain(t, s) // creates one unmatched_alert
	calls := 0
	failing := func(OutboxItem) (string, error) { calls++; return "", fmt.Errorf("alert endpoint down") }
	if found, err := s.ClaimOutbox(ctx, 5, failing); !found || err != nil {
		t.Fatalf("found=%v err=%v", found, err)
	}
	ok := func(OutboxItem) (string, error) { calls++; return "sent", nil }
	s.ClaimOutbox(ctx, 5, ok)
	if found, _ := s.ClaimOutbox(ctx, 5, ok); found {
		t.Fatal("a sent item was claimed again")
	}
	var status string
	var attempts int
	s.Pool.QueryRow(ctx, `SELECT status, attempts FROM receipt_outbox`).Scan(&status, &attempts)
	if status != "sent" || attempts != 1 || calls != 2 {
		t.Fatalf("status=%s attempts=%d calls=%d", status, attempts, calls)
	}
}

func TestWebhookLogKeepsInvalidBodies(t *testing.T) {
	s, _ := testDB(t)
	ctx := context.Background()
	id, err := s.LogWebhook(ctx, "daraja_confirmation", "1.2.3.4", []byte(`{not json`))
	if err != nil {
		t.Fatal(err)
	}
	s.MarkWebhook(ctx, id, "", fmt.Errorf("not valid C2B JSON"))
	var raw, perr string
	s.Pool.QueryRow(ctx, `SELECT raw_body, parse_error FROM webhook_events WHERE id = $1`, id).Scan(&raw, &perr)
	if raw != `{not json` || perr == "" {
		t.Fatalf("raw=%q perr=%q", raw, perr)
	}
}
