// Package adapter translates each provider's callback body into a payment.Incoming.
//
// To add a bank (KCB Buni, Equity Jenga, Co-op, I&M ...) or an SMS/email-alert parser, write one
// function with this signature and register it in cmd/paybill. The worker and the ledger never change.
package adapter

import "github.com/willykar/paybill-consumer/internal/payment"

// Parser turns a raw request body into a payment. It must not touch the network or the database.
type Parser func(body []byte) (payment.Incoming, error)
