package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/adapter/coop"
	"github.com/willykar/paybill-consumer/internal/adapter/equity"
	"github.com/willykar/paybill-consumer/internal/adapter/kcb"
)

const equityIPN = `{"callbackType":"IPN","customer":{"name":"Jane","mobileNumber":"254700000000","reference":"x"},
 "transaction":{"date":"2026-12-08 10:00:00","reference":"EQ123","paymentMode":"MPESA","amount":1500,
 "currency":"KES","billNumber":"HSE12A","status":"SUCCESS"},"bank":{"reference":"EQ123"}}`

const coopIPN = `{"AcctNo":"011","Amount":"1500.0","Currency":"KES","CustMemoLine1":"HSE12A","EventType":"CREDIT",
 "TransactionDate":"2026-12-08+03:00","TransactionId":"CB1_08122026"}`

const kcbIPN = `{"transactionReference":"FT1","timestamp":"20261208100000","transactionAmount":"1500.00",
 "currency":"KES","customerReference":"HSE12A","customerName":"Jane","customerMobileNumber":"2547"}`

func bankServer(db *fakeDB) http.Handler {
	s, _ := newServer(db)
	s.EnableDaraja = false
	s.Adapters["equity"] = adapter.Bank{Parse: equity.Parse, Auth: adapter.BasicAuth("jenga", "a-long-password"),
		AcceptUnparseable: true}
	s.Adapters["coop"] = adapter.Bank{Parse: coop.Parse, Auth: adapter.BasicAuth("coop", "another-password"),
		Ack: coop.Ack, AcceptUnparseable: true}
	s.Adapters["kcb"] = adapter.Bank{Parse: kcb.Parse, Ack: kcb.Ack, AcceptUnparseable: true}
	return s.Routes()
}

func postAs(h http.Handler, path, body, user, pass string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestBankBasicAuthIsCheckedBeforeAnythingIsStored(t *testing.T) {
	db := &fakeDB{}
	h := bankServer(db)
	for _, c := range []struct{ user, pass string }{{"", ""}, {"jenga", "wrong"}, {"coop", "another-password"}} {
		if w := postAs(h, "/webhook/"+secret+"/equity", equityIPN, c.user, c.pass); w.Code != 401 {
			t.Fatalf("%v: status %d, want 401", c, w.Code)
		}
	}
	if db.logged != 0 {
		t.Fatalf("%d unauthenticated bodies were stored", db.logged)
	}
	if w := postAs(h, "/webhook/"+secret+"/equity", equityIPN, "jenga", "a-long-password"); w.Code != 200 || db.enqueued != 1 {
		t.Fatalf("status %d enqueued %d", w.Code, db.enqueued)
	}
}

func TestEquityFailedPaymentIsStoredButNotCredited(t *testing.T) {
	db := &fakeDB{}
	h := bankServer(db)
	body := strings.Replace(equityIPN, `"SUCCESS"`, `"FAILED"`, 1)
	if w := postAs(h, "/webhook/"+secret+"/equity", body, "jenga", "a-long-password"); w.Code != 200 {
		t.Fatalf("status %d: an ignored notification must still be acknowledged", w.Code)
	}
	if db.logged != 1 || db.enqueued != 0 {
		t.Fatalf("logged=%d enqueued=%d", db.logged, db.enqueued)
	}
}

func TestCoopAckShapeAndDuplicates(t *testing.T) {
	db := &fakeDB{}
	h := bankServer(db)
	for i := 0; i < 2; i++ {
		w := postAs(h, "/webhook/"+secret+"/coop", coopIPN, "coop", "another-password")
		var ack map[string]string
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ack) != nil || ack["MessageCode"] != "200" {
			t.Fatalf("status %d body %s", w.Code, w.Body)
		}
	}
	if db.enqueued != 1 {
		t.Fatalf("enqueued %d, want 1 (Co-op redelivers)", db.enqueued)
	}
	if w := postAs(h, "/webhook/"+secret+"/coop", strings.Replace(coopIPN, "CREDIT", "DEBIT", 1), "coop", "another-password"); w.Code != 200 || db.enqueued != 1 {
		t.Fatalf("a debit: status %d enqueued %d", w.Code, db.enqueued)
	}
}

func TestKCBAckAndUnparseableBodyIsKeptNotRetried(t *testing.T) {
	db := &fakeDB{}
	h := bankServer(db)
	w := postAs(h, "/webhook/"+secret+"/kcb", kcbIPN, "", "")
	var ack map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ack) != nil || ack["transactionID"] != "FT1" || ack["statusCode"] != 0.0 {
		t.Fatalf("status %d body %s", w.Code, w.Body)
	}
	w = postAs(h, "/webhook/"+secret+"/kcb", `{"garbage":`, "", "")
	if w.Code != 200 || db.parseErrors != 1 || db.logged != 2 {
		t.Fatalf("status %d parseErrors %d logged %d", w.Code, db.parseErrors, db.logged)
	}
}

func TestDarajaOffMeansNoDarajaRoutes(t *testing.T) {
	h := bankServer(&fakeDB{})
	if w := postAs(h, "/webhook/"+secret+"/daraja/confirmation", darajaBody, "", ""); w.Code != 404 {
		t.Fatalf("status %d, want 404 with Daraja disabled", w.Code)
	}
	if w := postAs(h, "/webhook/"+secret+"/unknownbank", kcbIPN, "", ""); w.Code != 404 {
		t.Fatalf("unregistered adapter: status %d", w.Code)
	}
}
