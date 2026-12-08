// Package daraja parses Safaricom Daraja C2B callbacks (Paybill and Till).
//
// Daraja calls two URLs you register:
//   - validation (optional, must be enabled by Safaricom): sent BEFORE the money moves; you may reject.
//   - confirmation: sent AFTER the money has moved; you must accept and record it.
//
// Both expect a JSON reply: {"ResultCode": 0, "ResultDesc": "Accepted"} to accept, or a C2B error code
// such as "C2B00012" (invalid account number) to reject at validation.
package daraja

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
)

// Callback is the C2B body. Amounts and times arrive as strings.
type Callback struct {
	TransactionType   string `json:"TransactionType"`
	TransID           string `json:"TransID"`
	TransTime         string `json:"TransTime"` // YYYYMMDDHHmmss, Kenyan time
	TransAmount       string `json:"TransAmount"`
	BusinessShortCode string `json:"BusinessShortCode"`
	BillRefNumber     string `json:"BillRefNumber"` // the account number the customer typed
	InvoiceNumber     string `json:"InvoiceNumber"`
	OrgAccountBalance string `json:"OrgAccountBalance"`
	ThirdPartyTransID string `json:"ThirdPartyTransID"`
	MSISDN            string `json:"MSISDN"` // Safaricom may mask or hash this
	FirstName         string `json:"FirstName"`
	MiddleName        string `json:"MiddleName"`
	LastName          string `json:"LastName"`
}

// EAT is Kenyan time (UTC+3, no daylight saving). A fixed zone avoids depending on the OS tz database.
var EAT = time.FixedZone("EAT", 3*60*60)

// Reply bodies Daraja understands.
var (
	Accepted          = map[string]any{"ResultCode": 0, "ResultDesc": "Accepted"}
	RejectInvalidAcct = map[string]any{"ResultCode": "C2B00012", "ResultDesc": "Rejected"}
)

// Parse converts a C2B callback body into a payment.
func Parse(body []byte) (payment.Incoming, error) {
	var c Callback
	if err := json.Unmarshal(body, &c); err != nil {
		return payment.Incoming{}, fmt.Errorf("not valid C2B JSON: %w", err)
	}
	if strings.TrimSpace(c.TransID) == "" {
		return payment.Incoming{}, errors.New("missing TransID")
	}
	cents, err := money.ParseKES(c.TransAmount)
	if err != nil {
		return payment.Incoming{}, fmt.Errorf("TransAmount: %w", err)
	}
	var paidAt time.Time
	if c.TransTime != "" {
		paidAt, err = time.ParseInLocation("20060102150405", c.TransTime, EAT)
		if err != nil {
			return payment.Incoming{}, fmt.Errorf("TransTime %q: %w", c.TransTime, err)
		}
	}
	p := payment.Incoming{
		TxID:        strings.ToUpper(strings.TrimSpace(c.TransID)),
		AccountRef:  payment.NormalizeRef(c.BillRefNumber),
		AmountCents: cents,
		MSISDN:      strings.TrimSpace(c.MSISDN),
		PayerName:   strings.Join(strings.Fields(c.FirstName+" "+c.MiddleName+" "+c.LastName), " "),
		PaidAt:      paidAt,
		Source:      "daraja",
		Raw:         json.RawMessage(body),
	}
	return p, p.Validate()
}
