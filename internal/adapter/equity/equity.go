// Package equity parses Equity Bank Jenga Instant Payment Notifications (IPN).
//
// Format: Jenga's published IPN spec (developer.jengahq.io, "Instant Payment Notifications").
// The IPN URL, username and password are registered in JengaHQ under Settings > IPN, and Jenga calls
// the URL with HTTP Basic auth. By default Jenga sends failed transactions too; those are ignored here.
//
//	{"callbackType":"IPN",
//	 "customer":{"name":"John Doe","mobileNumber":"254712345678","reference":"071648816466242"},
//	 "transaction":{"date":"2023-10-11 14:15:20","reference":"328411183176","paymentMode":"MPESA",
//	   "amount":150,"currency":"KES","billNumber":"INVZCF","status":"SUCCESS","remarks":"00:Approved", ...},
//	 "bank":{"reference":"328411183176","transactionType":"C","account":null}}
package equity

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
)

// EAT is Kenyan time; Jenga's transaction.date carries no zone.
var EAT = time.FixedZone("EAT", 3*3600)

type ipn struct {
	CallbackType string `json:"callbackType"`
	Customer     struct {
		Name         string `json:"name"`
		MobileNumber string `json:"mobileNumber"`
	} `json:"customer"`
	Transaction struct {
		Date        string      `json:"date"`
		Reference   string      `json:"reference"`
		PaymentMode string      `json:"paymentMode"`
		Amount      json.Number `json:"amount"` // a JSON number: kept as text so it never becomes a float
		Currency    string      `json:"currency"`
		BillNumber  string      `json:"billNumber"` // "the account number" the customer paid to
		Status      string      `json:"status"`
		Remarks     string      `json:"remarks"`
	} `json:"transaction"`
	Bank struct {
		Reference string `json:"reference"`
	} `json:"bank"`
}

func Parse(raw []byte) (payment.Incoming, error) {
	var n ipn
	if err := json.Unmarshal(raw, &n); err != nil {
		return payment.Incoming{}, fmt.Errorf("not valid Jenga IPN JSON: %w", err)
	}
	t := n.Transaction
	txID := strings.ToUpper(strings.TrimSpace(t.Reference))
	if txID == "" {
		txID = strings.ToUpper(strings.TrimSpace(n.Bank.Reference))
	}
	p := payment.Incoming{TxID: txID, Source: "equity", Raw: json.RawMessage(raw),
		AccountRef: payment.NormalizeRef(t.BillNumber), MSISDN: strings.TrimSpace(n.Customer.MobileNumber),
		PayerName: strings.TrimSpace(n.Customer.Name)}

	if !strings.EqualFold(strings.TrimSpace(t.Status), "SUCCESS") {
		return p, fmt.Errorf("%w: transaction status %q (%s)", adapter.ErrIgnored, t.Status, t.Remarks)
	}
	if c := strings.ToUpper(strings.TrimSpace(t.Currency)); c != "" && c != "KES" {
		return p, fmt.Errorf("currency %q: only KES is credited", t.Currency)
	}
	cents, err := money.ParseKES(t.Amount.String())
	if err != nil {
		return p, fmt.Errorf("transaction.amount: %w", err)
	}
	p.AmountCents = cents
	if t.Date != "" {
		if p.PaidAt, err = time.ParseInLocation("2006-01-02 15:04:05", t.Date, EAT); err != nil {
			return p, fmt.Errorf("transaction.date %q: %w", t.Date, err)
		}
	}
	return p, p.Validate()
}
