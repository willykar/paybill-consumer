// Package coop parses Co-operative Bank of Kenya account-event notifications (B2B IPN, "Core Banking
// Event Notification"): one POST for every debit or credit on the registered account, with HTTP Basic
// auth. Every value is a string; dates carry an offset and no time. Co-op redelivers on any non-2xx
// and expects {"MessageCode","Message"} back.
//
// Format: as integrators document it; Co-op shares the spec at registration.
//
//	{"AcctNo":"01134248358600","Amount":"22459.0","BookedBalance":"...","ClearedBalance":"...",
//	 "Currency":"KES","CustMemoLine1":"...","CustMemoLine2":"...","CustMemoLine3":"...",
//	 "EventType":"CREDIT","ExchangeRate":"...","Narration":"...","PaymentRef":"06112023_153977988",
//	 "PostingDate":"2023-11-06+03:00","ValueDate":"2023-11-06+03:00",
//	 "TransactionDate":"2023-11-06+03:00","TransactionId":"CB0045889_06112023"}
//
// The spec does not say which field carries the customer's own reference. This adapter takes the first
// non-empty of CustMemoLine1, CustMemoLine2, CustMemoLine3, Narration. If that is wrong for your account
// the payment is parked as "unmatched" with an alert (never lost): check one real notification in
// webhook_events and adjust refFields.
package coop

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
)

type event struct {
	AcctNo          string `json:"AcctNo"`
	Amount          string `json:"Amount"`
	Currency        string `json:"Currency"`
	CustMemoLine1   string `json:"CustMemoLine1"`
	CustMemoLine2   string `json:"CustMemoLine2"`
	CustMemoLine3   string `json:"CustMemoLine3"`
	EventType       string `json:"EventType"`
	Narration       string `json:"Narration"`
	PaymentRef      string `json:"PaymentRef"`
	TransactionDate string `json:"TransactionDate"`
	TransactionId   string `json:"TransactionId"`
}

func refFields(e event) []string {
	return []string{e.CustMemoLine1, e.CustMemoLine2, e.CustMemoLine3, e.Narration}
}

func Parse(raw []byte) (payment.Incoming, error) {
	var e event
	if err := json.Unmarshal(raw, &e); err != nil {
		return payment.Incoming{}, fmt.Errorf("not valid Co-op IPN JSON: %w", err)
	}
	p := payment.Incoming{TxID: strings.ToUpper(strings.TrimSpace(e.TransactionId)), Source: "coop",
		Raw: json.RawMessage(raw)}
	for _, f := range refFields(e) {
		if r := payment.NormalizeRef(f); r != "" {
			p.AccountRef = r
			break
		}
	}
	if !strings.EqualFold(strings.TrimSpace(e.EventType), "CREDIT") {
		return p, fmt.Errorf("%w: event type %q is not a credit", adapter.ErrIgnored, e.EventType)
	}
	if c := strings.ToUpper(strings.TrimSpace(e.Currency)); c != "" && c != "KES" {
		return p, fmt.Errorf("currency %q: only KES is credited", e.Currency)
	}
	cents, err := money.ParseKES(e.Amount)
	if err != nil {
		return p, fmt.Errorf("Amount: %w", err)
	}
	p.AmountCents = cents
	if d := strings.TrimSpace(e.TransactionDate); d != "" {
		if t, err := time.Parse("2006-01-02-07:00", d); err == nil { // "2023-11-06+03:00": a date only
			p.PaidAt = t
		}
	}
	return p, p.Validate()
}

// Ack is the acknowledgement Co-op expects.
func Ack(payment.Incoming) any {
	return map[string]string{"MessageCode": "200", "Message": "Successfully received data"}
}
