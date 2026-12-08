// Package generic parses this service's own simple JSON format. Use it for anything that has no
// dedicated adapter yet: an SMS-forwarder app, an IMAP email-alert parser, or manual test calls.
//
//	{"tx_id": "RKTQDM7W6S", "account_ref": "HSE12A", "amount": "1500.00",
//	 "msisdn": "2547...", "payer_name": "Jane Doe", "paid_at": "2026-12-07T14:30:05+03:00"}
package generic

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
)

type body struct {
	TxID       string `json:"tx_id"`
	AccountRef string `json:"account_ref"`
	Amount     string `json:"amount"` // a string, like the providers send, never a float
	MSISDN     string `json:"msisdn"`
	PayerName  string `json:"payer_name"`
	PaidAt     string `json:"paid_at"` // RFC 3339, optional
}

func Parse(raw []byte) (payment.Incoming, error) {
	var b body
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return payment.Incoming{}, fmt.Errorf("not valid JSON for this endpoint: %w", err)
	}
	cents, err := money.ParseKES(b.Amount)
	if err != nil {
		return payment.Incoming{}, fmt.Errorf("amount: %w", err)
	}
	var paidAt time.Time
	if b.PaidAt != "" {
		if paidAt, err = time.Parse(time.RFC3339, b.PaidAt); err != nil {
			return payment.Incoming{}, fmt.Errorf("paid_at: %w", err)
		}
	}
	p := payment.Incoming{
		TxID: strings.ToUpper(strings.TrimSpace(b.TxID)), AccountRef: payment.NormalizeRef(b.AccountRef),
		AmountCents: cents, MSISDN: strings.TrimSpace(b.MSISDN), PayerName: strings.TrimSpace(b.PayerName),
		PaidAt: paidAt, Source: "generic", Raw: json.RawMessage(raw),
	}
	return p, p.Validate()
}
