package equity

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
)

// The example from Jenga's IPN documentation, with paymentMode and status filled in.
const sample = `{"callbackType":"IPN",
 "customer":{"name":"John Doe","mobileNumber":"254712345678","reference":"071648816466242"},
 "transaction":{"date":"2023-10-11 14:15:20","reference":"328411183176","paymentMode":"MPESA",
   "amount":150,"currency":"KES","billNumber":"invzcf","servedBy":"EQ","additionalInfo":"MPESA",
   "orderAmount":150,"serviceCharge":5.25,"orderCurrency":"KES","status":"SUCCESS","remarks":"00:Approved"},
 "bank":{"reference":"328411183176","transactionType":"C","account":null}}`

func TestParseDocumentedSample(t *testing.T) {
	p, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p.TxID != "328411183176" || p.AccountRef != "INVZCF" || p.AmountCents != 15000 ||
		p.MSISDN != "254712345678" || p.PayerName != "John Doe" || p.Source != "equity" {
		t.Fatalf("%+v", p)
	}
	if want := time.Date(2023, 10, 11, 11, 15, 20, 0, time.UTC); !p.PaidAt.Equal(want) {
		t.Fatalf("paid_at %v, want %v (EAT is UTC+3)", p.PaidAt, want)
	}
}

func TestDecimalAndStringAmounts(t *testing.T) {
	for in, want := range map[string]int64{`150.5`: 15050, `"1500.00"`: 150000, `0.01`: 1} {
		p, err := Parse([]byte(strings.Replace(sample, `"amount":150,`, `"amount":`+in+`,`, 1)))
		if err != nil || p.AmountCents != want {
			t.Errorf("amount %s: got %d, %v; want %d", in, p.AmountCents, err, want)
		}
	}
}

func TestFailedTransactionIsIgnored(t *testing.T) {
	p, err := Parse([]byte(strings.Replace(sample, `"status":"SUCCESS"`, `"status":"FAILED"`, 1)))
	if !errors.Is(err, adapter.ErrIgnored) || p.TxID == "" {
		t.Fatalf("err=%v tx=%q: a failed payment must be ignored, with its id kept", err, p.TxID)
	}
}

func TestRejects(t *testing.T) {
	for name, body := range map[string]string{
		"not json":     `{oops`,
		"usd":          strings.Replace(sample, `"currency":"KES"`, `"currency":"USD"`, 1),
		"no bill":      strings.Replace(sample, `"billNumber":"invzcf"`, `"billNumber":""`, 1),
		"zero":         strings.Replace(sample, `"amount":150,`, `"amount":0,`, 1),
		"three places": strings.Replace(sample, `"amount":150,`, `"amount":1.005,`, 1),
	} {
		if _, err := Parse([]byte(body)); err == nil || errors.Is(err, adapter.ErrIgnored) {
			t.Errorf("%s: expected a parse error, got %v", name, err)
		}
	}
}
