// Package kcb parses KCB Buni Instant Payment Notifications (IPN, account notification).
//
// Format: the flat account-notification payload as integrators document it; KCB's own spec sits on
// the Buni developer portal behind a login. Production URLs are registered by emailing KCB a signed
// request letter; KCB expects {"transactionID","statusCode":0,"statusMessage"} back.
//
//	{"transactionReference":"FT00026252","requestId":"c7d7...","channelCode":"202",
//	 "timestamp":"20211111103005","transactionAmount":"100.00","currency":"KES",
//	 "customerReference":"INV-0001","customerName":"John Doe","customerMobileNumber":"25471111111",
//	 "balance":"100000.00","narration":"Payment for goods","creditAccountIdentifier":"JD001",
//	 "organizationShortCode":"777777","tillNumber":"150150"}
package kcb

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/willykar/paybill-consumer/internal/adapter"
	"github.com/willykar/paybill-consumer/internal/money"
	"github.com/willykar/paybill-consumer/internal/payment"
)

var EAT = time.FixedZone("EAT", 3*3600)

type ipn struct {
	TransactionReference string `json:"transactionReference"`
	Timestamp            string `json:"timestamp"`
	TransactionAmount    string `json:"transactionAmount"`
	Currency             string `json:"currency"`
	CustomerReference    string `json:"customerReference"` // what the customer typed as the account
	CustomerName         string `json:"customerName"`
	CustomerMobileNumber string `json:"customerMobileNumber"`
}

func Parse(raw []byte) (payment.Incoming, error) {
	var n ipn
	if err := json.Unmarshal(raw, &n); err != nil {
		return payment.Incoming{}, fmt.Errorf("not valid KCB IPN JSON: %w", err)
	}
	p := payment.Incoming{TxID: strings.ToUpper(strings.TrimSpace(n.TransactionReference)), Source: "kcb",
		Raw: json.RawMessage(raw), AccountRef: payment.NormalizeRef(n.CustomerReference),
		MSISDN: strings.TrimSpace(n.CustomerMobileNumber), PayerName: strings.TrimSpace(n.CustomerName)}
	if c := strings.ToUpper(strings.TrimSpace(n.Currency)); c != "" && c != "KES" {
		return p, fmt.Errorf("currency %q: only KES is credited", n.Currency)
	}
	cents, err := money.ParseKES(n.TransactionAmount)
	if err != nil {
		return p, fmt.Errorf("transactionAmount: %w", err)
	}
	p.AmountCents = cents
	// YYYYMMDDHHmmss in Kenyan time. The time is informational, so an odd value is not a reason to
	// refuse money that has already moved: it is left zero and the raw payload keeps the original.
	if ts := strings.TrimSpace(n.Timestamp); len(ts) == 14 {
		if t, err := time.ParseInLocation("20060102150405", ts, EAT); err == nil {
			p.PaidAt = t
		}
	}
	return p, p.Validate()
}

// Ack is the acknowledgement KCB expects.
func Ack(p payment.Incoming) any {
	return map[string]any{"transactionID": p.TxID, "statusCode": 0, "statusMessage": "Notification received"}
}

// VerifySignature checks the Signature header as base64 RSA PKCS#1 v1.5 over SHA-256 of the raw body,
// using KCB's public key (PEM). KCB issues the key and confirms the exact scheme when a merchant goes
// live: confirm it before turning this on, or every genuine notification will be refused.
func VerifySignature(publicKeyPEM []byte) (func(*http.Request, []byte) error, error) {
	block, _ := pem.Decode(publicKeyPEM)
	if block == nil {
		return nil, errors.New("KCB public key: no PEM block found")
	}
	var pub *rsa.PublicKey
	if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		var ok bool
		if pub, ok = k.(*rsa.PublicKey); !ok {
			return nil, errors.New("KCB public key is not RSA")
		}
	} else if cert, cerr := x509.ParseCertificate(block.Bytes); cerr == nil {
		var ok bool
		if pub, ok = cert.PublicKey.(*rsa.PublicKey); !ok {
			return nil, errors.New("KCB certificate key is not RSA")
		}
	} else {
		return nil, fmt.Errorf("KCB public key: %w", err)
	}
	return func(r *http.Request, body []byte) error {
		sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(r.Header.Get("Signature")))
		if err != nil || len(sig) == 0 {
			return adapter.ErrUnauthorized
		}
		sum := sha256.Sum256(body)
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) != nil {
			return adapter.ErrUnauthorized
		}
		return nil
	}, nil
}
