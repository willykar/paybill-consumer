package coop

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
)

const sample = `{"AcctNo":"01134248358600","Amount":"22459.0","BookedBalance":"xx.9","ClearedBalance":"xx.9",
 "Currency":"KES","CustMemoLine1":"hse 12a","CustMemoLine2":"","CustMemoLine3":"","EventType":"CREDIT",
 "ExchangeRate":"1","Narration":"MPESA C2B 254700000000","PaymentRef":"06112023_153977988",
 "PostingDate":"2023-11-06+03:00","ValueDate":"2023-11-06+03:00","TransactionDate":"2023-11-06+03:00",
 "TransactionId":"CB0045889_06112023"}`

func TestParse(t *testing.T) {
	p, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p.TxID != "CB0045889_06112023" || p.AccountRef != "HSE12A" || p.AmountCents != 2245900 || p.Source != "coop" {
		t.Fatalf("%+v", p)
	}
	if want := time.Date(2023, 11, 5, 21, 0, 0, 0, time.UTC); !p.PaidAt.Equal(want) {
		t.Fatalf("paid_at %v, want %v", p.PaidAt, want)
	}
}

func TestReferenceFallsBackToNarration(t *testing.T) {
	p, err := Parse([]byte(strings.Replace(sample, `"CustMemoLine1":"hse 12a"`, `"CustMemoLine1":" "`, 1)))
	if err != nil || p.AccountRef != "MPESAC2B254700000000" {
		t.Fatalf("ref=%q err=%v", p.AccountRef, err)
	}
}

func TestDebitIsIgnored(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(sample, `"CREDIT"`, `"DEBIT"`, 1)))
	if !errors.Is(err, adapter.ErrIgnored) {
		t.Fatalf("a debit must be ignored, got %v", err)
	}
}

func TestRejects(t *testing.T) {
	for name, body := range map[string]string{
		"not json": `{`,
		"no id":    strings.Replace(sample, `"CB0045889_06112023"`, `""`, 1),
		"usd":      strings.Replace(sample, `"KES"`, `"USD"`, 1),
		"garbled":  strings.Replace(sample, `"22459.0"`, `"22,459.0.0"`, 1),
	} {
		if _, err := Parse([]byte(body)); err == nil || errors.Is(err, adapter.ErrIgnored) {
			t.Errorf("%s: expected a parse error, got %v", name, err)
		}
	}
}
