package httpapi

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/adapter/generic"
	"github.com/willykar/paybill-consumer/internal/events"
	"github.com/willykar/paybill-consumer/internal/payment"
	"github.com/willykar/paybill-consumer/internal/store"
)

type fakeDB struct {
	logged, enqueued int
	parseErrors      int
	seenTx           map[string]bool
	logFails         bool
	knownRefs        map[string]bool
}

func (f *fakeDB) LogWebhook(context.Context, string, string, []byte) (int64, error) {
	if f.logFails {
		return 0, errors.New("db down")
	}
	f.logged++
	return int64(f.logged), nil
}
func (f *fakeDB) MarkWebhook(_ context.Context, _ int64, _ string, perr error) error {
	if perr != nil {
		f.parseErrors++
	}
	return nil
}
func (f *fakeDB) EnqueuePayment(_ context.Context, p payment.Incoming) (bool, error) {
	if f.seenTx == nil {
		f.seenTx = map[string]bool{}
	}
	if f.seenTx[p.TxID] {
		return false, nil
	}
	f.seenTx[p.TxID] = true
	f.enqueued++
	return true, nil
}
func (f *fakeDB) GetOrder(_ context.Context, ref string) (store.Order, error) {
	if f.knownRefs[payment.NormalizeRef(ref)] {
		return store.Order{Reference: payment.NormalizeRef(ref), Status: "PENDING"}, nil
	}
	return store.Order{}, store.ErrNotFound
}
func (f *fakeDB) CreateOrder(_ context.Context, ref string, c int64) (store.Order, error) {
	return store.Order{Reference: payment.NormalizeRef(ref), AmountExpectedCents: c, Status: "PENDING"}, nil
}
func (f *fakeDB) OrderAcceptsPayment(_ context.Context, ref string) (bool, error) {
	return f.knownRefs[payment.NormalizeRef(ref)], nil
}
func (f *fakeDB) Ping(context.Context) error { return nil }

const secret = "test-secret-1234567890"

const darajaBody = `{"TransactionType":"Pay Bill","TransID":"RKT1","TransTime":"20261207143005",
"TransAmount":"1500.00","BusinessShortCode":"600638","BillRefNumber":"hse12a","MSISDN":"254700000000",
"FirstName":"Jane","MiddleName":"","LastName":"Doe"}`

func newServer(db *fakeDB) (*Server, http.Handler) {
	s := &Server{DB: db, Hub: events.NewHub(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		WebhookSecret: secret, AdminToken: "admin-token", PingEvery: time.Hour, EnableDaraja: true,
		Adapters: map[string]adapter.Bank{"generic": {Parse: generic.Parse}}}
	return s, s.Routes()
}

func do(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDarajaConfirmationAcceptsAndIsIdempotent(t *testing.T) {
	db := &fakeDB{}
	_, h := newServer(db)
	for i := 0; i < 3; i++ { // Daraja retrying the same callback
		rec := do(h, "POST", "/webhook/"+secret+"/daraja/confirmation", darajaBody, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ResultDesc":"Accepted"`) {
			t.Fatalf("status %d body %s", rec.Code, rec.Body)
		}
	}
	if db.logged != 3 || db.enqueued != 1 {
		t.Fatalf("logged=%d enqueued=%d: every callback is logged, the payment only once", db.logged, db.enqueued)
	}
}

func TestWrongSecretIs404AndNothingIsStored(t *testing.T) {
	db := &fakeDB{}
	_, h := newServer(db)
	if rec := do(h, "POST", "/webhook/guess/daraja/confirmation", darajaBody, nil); rec.Code != 404 {
		t.Fatalf("status %d", rec.Code)
	}
	if db.logged != 0 {
		t.Fatal("an unauthenticated request was stored")
	}
}

func TestMalformedConfirmationIsKeptAndAccepted(t *testing.T) {
	db := &fakeDB{}
	_, h := newServer(db)
	rec := do(h, "POST", "/webhook/"+secret+"/daraja/confirmation", `{"TransID":"X","TransAmount":"abc"}`, nil)
	if rec.Code != 200 || db.logged != 1 || db.parseErrors != 1 || db.enqueued != 0 {
		t.Fatalf("status=%d logged=%d parseErrors=%d enqueued=%d", rec.Code, db.logged, db.parseErrors, db.enqueued)
	}
}

func TestDatabaseDownMakesDarajaRetry(t *testing.T) {
	_, h := newServer(&fakeDB{logFails: true})
	if rec := do(h, "POST", "/webhook/"+secret+"/daraja/confirmation", darajaBody, nil); rec.Code != 503 {
		t.Fatalf("status %d, want 503 so the provider retries", rec.Code)
	}
}

func TestValidationRejectsUnknownAccount(t *testing.T) {
	s, h := newServer(&fakeDB{knownRefs: map[string]bool{"HSE12A": true}})
	s.EnableValidation = true
	ok := do(h, "POST", "/webhook/"+secret+"/daraja/validation", darajaBody, nil)
	bad := do(h, "POST", "/webhook/"+secret+"/daraja/validation", strings.Replace(darajaBody, "hse12a", "nope", 1), nil)
	if !strings.Contains(ok.Body.String(), "Accepted") || !strings.Contains(bad.Body.String(), "C2B00012") {
		t.Fatalf("known: %s / unknown: %s", ok.Body, bad.Body)
	}
}

func TestIPAllowlist(t *testing.T) {
	s, h := newServer(&fakeDB{})
	s.AllowedIPs, s.TrustProxy = []string{"196.201.214.200"}, true
	blocked := do(h, "POST", "/webhook/"+secret+"/daraja/confirmation", darajaBody, map[string]string{"X-Forwarded-For": "1.2.3.4"})
	allowed := do(h, "POST", "/webhook/"+secret+"/daraja/confirmation", darajaBody, map[string]string{"X-Forwarded-For": "196.201.214.200"})
	if blocked.Code != 403 || allowed.Code != 200 {
		t.Fatalf("blocked=%d allowed=%d", blocked.Code, allowed.Code)
	}
}

func TestGenericAdapterAndBadInput(t *testing.T) {
	db := &fakeDB{}
	_, h := newServer(db)
	good := do(h, "POST", "/webhook/"+secret+"/generic", `{"tx_id":"SMS1","account_ref":"hse 12a","amount":"750"}`, nil)
	bad := do(h, "POST", "/webhook/"+secret+"/generic", `{"tx_id":"SMS2","account_ref":"x","amount":"7.505"}`, nil)
	none := do(h, "POST", "/webhook/"+secret+"/unknown-bank", `{}`, nil)
	if good.Code != 200 || bad.Code != 400 || none.Code != 404 || db.enqueued != 1 {
		t.Fatalf("good=%d bad=%d none=%d enqueued=%d", good.Code, bad.Code, none.Code, db.enqueued)
	}
}

func TestOrdersEndpoints(t *testing.T) {
	_, h := newServer(&fakeDB{knownRefs: map[string]bool{"HSE12A": true}})
	if rec := do(h, "GET", "/orders/hse12a", "", nil); rec.Code != 200 {
		t.Fatalf("get known: %d", rec.Code)
	}
	if rec := do(h, "GET", "/orders/missing", "", nil); rec.Code != 404 {
		t.Fatalf("get missing: %d", rec.Code)
	}
	if rec := do(h, "POST", "/orders", `{"reference":"a1","amount":"1500"}`, nil); rec.Code != 401 {
		t.Fatalf("create without token: %d", rec.Code)
	}
	rec := do(h, "POST", "/orders", `{"reference":"a1","amount":"1500"}`, map[string]string{"Authorization": "Bearer admin-token"})
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"amount_expected_cents":150000`) {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
}

func TestSSEStreamsOnlyTheRequestedOrder(t *testing.T) {
	s, h := newServer(&fakeDB{})
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events?ref=hse12a", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for s.Hub.Subscribers() == 0 { // wait until the stream is subscribed
		time.Sleep(10 * time.Millisecond)
	}
	s.Hub.Publish([]byte(`{"reference":"OTHER","status":"PAID"}`))
	s.Hub.Publish([]byte(`{"reference":"HSE12A","status":"PAID"}`))
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			if !strings.Contains(line, "HSE12A") {
				t.Fatalf("stream leaked another order: %s", line)
			}
			return
		}
	}
	t.Fatal("no event received")
}
