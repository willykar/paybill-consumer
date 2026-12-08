// Package payment holds the provider-neutral payment record and the ledger rules applied to it.
// Bank and Daraja adapters translate their own JSON into Incoming at the edge; nothing past the
// webhook handler ever sees a provider's field names.
package payment

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Incoming is one payment as every adapter must produce it.
type Incoming struct {
	TxID        string // provider receipt code, e.g. M-Pesa "RKTQDM7W6S": the idempotency key
	AccountRef  string // the account number the customer typed
	AmountCents int64  // always cents
	MSISDN      string // may be masked or hashed by the provider
	PayerName   string
	PaidAt      time.Time       // provider's transaction time (zero if unknown)
	Source      string          // adapter name, e.g. "daraja"
	Raw         json.RawMessage // the exact payload, kept for audit
}

// NormalizeRef trims, upper-cases and removes inner spaces, so "  hse 12a " matches "HSE12A".
func NormalizeRef(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), ""))
}

// Validate checks the fields every adapter must fill.
func (p Incoming) Validate() error {
	switch {
	case strings.TrimSpace(p.TxID) == "":
		return errors.New("missing transaction id")
	case NormalizeRef(p.AccountRef) == "":
		return errors.New("missing account reference")
	case p.AmountCents <= 0:
		return errors.New("amount must be greater than zero")
	case len(p.Raw) == 0:
		return errors.New("missing raw payload")
	}
	return nil
}

// Status of an order.
type Status string

const (
	Pending Status = "PENDING"
	Partial Status = "PARTIAL"
	Paid    Status = "PAID"
)

// Apply adds an incoming amount to an order and returns the new paid total, the new status and any
// overpayment. Partial payments accumulate; anything above the expected amount is reported, not lost.
func Apply(expectedCents, paidCents, incomingCents int64) (newPaid int64, status Status, overpaidCents int64) {
	newPaid = paidCents + incomingCents
	switch {
	case newPaid >= expectedCents:
		return newPaid, Paid, newPaid - expectedCents
	case newPaid > 0:
		return newPaid, Partial, 0
	default:
		return newPaid, Pending, 0
	}
}
