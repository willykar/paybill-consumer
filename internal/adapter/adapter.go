// Package adapter translates each provider's callback body into a payment.Incoming.
//
// To add a bank, write a Parser in internal/adapter/<bank>/, wrap it in a Bank with the bank's
// authentication and acknowledgement, and register it in cmd/paybill. The worker and the ledger never change.
package adapter

import (
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/willykar/paybill-consumer/internal/payment"
)

// Parser turns a raw request body into a payment. It must not touch the network or the database.
type Parser func(body []byte) (payment.Incoming, error)

// ErrIgnored marks a well-formed notification that must not credit anything: a failed card payment,
// a debit on the account. It is stored and acknowledged, never enqueued. Wrap it with the reason.
var ErrIgnored = errors.New("ignored")

// ErrUnauthorized is returned by an Auth check that fails.
var ErrUnauthorized = errors.New("unauthorized")

// Bank is everything the HTTP layer needs to serve one provider at /webhook/{secret}/{name}.
type Bank struct {
	Parse Parser

	// Auth runs on the raw request before anything is stored. nil = rely on the secret path and the
	// IP allowlist only.
	Auth func(r *http.Request, body []byte) error

	// Ack is the body returned for an accepted, duplicate or ignored notification. nil = {"status":"accepted"}.
	Ack func(p payment.Incoming) any

	// AcceptUnparseable answers a body we could not parse with Ack and 200 (it is kept in webhook_events
	// for a human). Banks retry every non-2xx, so a bad body would otherwise be redelivered forever.
	// false = answer 400, which suits our own systems calling the generic endpoint.
	AcceptUnparseable bool
}

// BasicAuth checks HTTP Basic credentials in constant time.
func BasicAuth(user, pass string) func(*http.Request, []byte) error {
	return func(r *http.Request, _ []byte) error {
		u, p, ok := r.BasicAuth()
		uOK := subtle.ConstantTimeCompare([]byte(u), []byte(user)) == 1
		pOK := subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
		if !ok || !uOK || !pOK {
			return ErrUnauthorized
		}
		return nil
	}
}
