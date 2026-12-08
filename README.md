# paybill-consumer

A small, reliable consumer for **bank payment notifications** (KCB, Equity, Co-op: customers paying
through the banks' M-Pesa paybills) and, optionally, Safaricom Daraja C2B, in **Go + PostgreSQL**, built to run on a
single 1 GB VM (Oracle Cloud Always Free) with nothing else: no Redis, no Kafka, no queue service.
PostgreSQL is the database, the job queue (`FOR UPDATE SKIP LOCKED`) and the event bus (`LISTEN/NOTIFY`).

```
KCB / Equity / Co-op ──HTTPS──▶ Caddy ──▶ webhook handler ──▶ webhook_events (raw body, always)
                                                   │
                                                   └─▶ payment_jobs  (INSERT … ON CONFLICT (tx_id) DO NOTHING)
                                                            │ pg_notify('new_payment')
                                                            ▼
                                   worker pool ── one transaction per job ──▶ orders (balance, status)
                                                            │                   receipt_outbox (alerts)
                                                            │ pg_notify('order_paid')
                                                            ▼
                     one LISTEN connection ──▶ in-memory hub ──▶ GET /events (SSE to browsers)
```

## What it guarantees

- **A payment is credited exactly once.** Banks retry notifications; the bank's transaction id is a
  unique key, so a retry is recognised and acknowledged without touching the balance.
- **Nothing the provider sends is lost.** The raw body is written to `webhook_events` before any parsing.
  A body that cannot be parsed is kept for a human and still acknowledged; if the database is down the
  handler returns 503 so the provider retries later.
- **Workers can run in parallel safely.** Each worker claims a job with `SKIP LOCKED` and locks the order
  row, and claim + balance update + job status + alerts commit in one transaction. A crash rolls the
  whole thing back and the job is simply claimed again: no stuck "processing" rows, no reaper needed.
- **Money is never a float.** Amounts arrive as strings and are parsed straight to integer cents.
- **Partial and over-payments are handled.** Payments accumulate (`PENDING → PARTIAL → PAID`); any excess
  is recorded and raises an alert instead of disappearing.
- **Unknown account numbers are parked, not dropped.** The job becomes `unmatched` and an alert is queued.
- **Failures end.** A job that keeps erroring stops after `MAX_ATTEMPTS` with status `failed` and the
  last error stored.

## Project layout

```
cmd/paybill/              main: HTTP server, worker pool, outbox sender, LISTEN bridge; `paybill migrate`
internal/
  adapter/                Parser type: provider JSON -> payment.Incoming
    kcb/                  KCB Buni IPN (+ optional RSA Signature check)
    equity/               Equity Jenga IPN (Basic auth; failed transactions ignored)
    coop/                 Co-op Bank account-event IPN (Basic auth; debits ignored)
    generic/              our own simple JSON format, for your own systems
    daraja/               Safaricom C2B confirmation/validation (off unless ENABLE_DARAJA=true)
  payment/                provider-neutral payment, reference normalisation, ledger rules (Apply)
  money/                  "1,500.00" <-> 150000 cents, no floats
  store/                  PostgreSQL: enqueue, ProcessNext, outbox, orders (integration-tested)
  worker/                 worker pool (wake on NOTIFY, poll as a fallback), outbox sender
  events/                 single LISTEN connection with reconnect + SSE fan-out hub
  httpapi/                routes, webhook guard (secret path + IP allowlist), SSE
  config/                 environment variables
migrations/001_init.sql   schema (safe to re-run)
deploy/                   Caddyfile, systemd unit, PostgreSQL 1 GB tuning, backup script
```

## Quick start (local)

```bash
createdb paybill
cp .env.example .env                       # set DATABASE_URL and WEBHOOK_SECRET
set -a; . ./.env; set +a
go run ./cmd/paybill migrate
go run ./cmd/paybill
```

Create an order, pay it, watch it:

```bash
# 1. an order expecting KES 1,500
curl -X POST localhost:8080/orders -H "Authorization: Bearer $ADMIN_TOKEN" \
     -d '{"reference":"HSE12A","amount":"1500.00"}'

# 2. in another terminal: live updates for that order
curl -N "localhost:8080/events?ref=HSE12A"

# 3. an Equity IPN (needs EQUITY_IPN_USER/PASSWORD set; send it twice: the second is a duplicate)
curl -u "$EQUITY_IPN_USER:$EQUITY_IPN_PASSWORD" -X POST "localhost:8080/webhook/$WEBHOOK_SECRET/equity" -d '{
  "callbackType":"IPN","customer":{"name":"John Doe","mobileNumber":"254712345678"},
  "transaction":{"date":"2026-12-08 14:30:00","reference":"328411183176","paymentMode":"MPESA",
  "amount":1500,"currency":"KES","billNumber":"hse 12a","status":"SUCCESS"},
  "bank":{"reference":"328411183176"}}'
# -> {"status":"accepted"}

# 4. the order
curl localhost:8080/orders/HSE12A
```

## HTTP API

| Method | Path | Purpose |
|---|---|---|
| POST | `/webhook/{secret}/kcb` | KCB Buni IPN (`ENABLE_KCB=true`) |
| POST | `/webhook/{secret}/equity` | Equity Jenga IPN, Basic auth (`EQUITY_IPN_USER/PASSWORD`) |
| POST | `/webhook/{secret}/coop` | Co-op Bank IPN, Basic auth (`COOP_IPN_USER/PASSWORD`) |
| POST | `/webhook/{secret}/generic` | our own JSON format (`ENABLE_GENERIC`, on by default) |
| POST | `/webhook/{secret}/daraja/confirmation`, `/validation` | Safaricom C2B (`ENABLE_DARAJA=true`) |
| POST | `/orders` | create an order (Bearer `ADMIN_TOKEN`) |
| GET | `/orders/{ref}` | order status and amounts |
| GET | `/events?ref=` | Server-Sent Events stream of order updates |
| GET | `/healthz`, `/readyz` | liveness, and readiness (database reachable) |

A wrong `{secret}` returns 404, so the endpoint does not reveal itself. A bank that is not configured has
no endpoint at all. Bank credentials are checked **before** anything is stored.

## Banks

| | KCB (Buni IPN) | Equity (Jenga IPN) | Co-op (account-event IPN) |
|---|---|---|---|
| Sign-up | email a signed request letter to KCB Buni with your account/till and HTTPS URL | JengaHQ > Settings > IPN: URL + username + password | registered with Co-op; you give them URL + credentials |
| Authentication | `Signature` header (RSA, KCB's key; optional here) + secret path | HTTP Basic | HTTP Basic |
| Transaction id (dedupe key) | `transactionReference` | `transaction.reference` | `TransactionId` |
| Customer's reference | `customerReference` | `transaction.billNumber` | first of `CustMemoLine1-3`, `Narration` (unconfirmed) |
| Amount | string `"100.00"` | JSON number `150` (read as text, never a float) | string `"22459.0"` |
| Not credited | - | `status` other than `SUCCESS` | `EventType` other than `CREDIT` |
| Reply | `{"transactionID","statusCode":0,"statusMessage"}` | `{"status":"accepted"}` | `{"MessageCode":"200","Message"}` |

**Where the formats come from.** Equity's is Jenga's published IPN spec. KCB and Co-op hand their specs
to merchants at registration; these adapters follow the formats integrators document. Before going live
with any bank, send one real (sandbox or small) payment and read it in `webhook_events`:

- **Co-op**: the spec does not say which field carries the customer's reference. If yours is elsewhere,
  payments park as `unmatched` with an alert (nothing is lost); change `refFields` in
  `internal/adapter/coop/coop.go`.
- **KCB**: get KCB's public key and confirm the signature scheme (assumed: base64 RSA PKCS#1 v1.5 over
  SHA-256 of the raw body) before setting `KCB_PUBLIC_KEY_FILE`, or genuine notifications will be refused.
  Without it, KCB is protected by the secret path, HTTPS and `ALLOWED_IPS`.

A body that cannot be parsed is stored and still acknowledged, because banks redeliver anything that is
not a 2xx. Failed payments and debits are stored and acknowledged, never credited.

### Adding another bank

Write a `Parse(body []byte) (payment.Incoming, error)` in `internal/adapter/<bank>/` (return an error
wrapping `adapter.ErrIgnored` for notifications that must not be credited), wrap it in an `adapter.Bank`
with its auth and reply in `bankAdapters` in `cmd/paybill/main.go`, and give the bank
`https://<domain>/webhook/<secret>/<bank>`. Nothing past the adapter knows any bank's field names.

## Configuration

All settings are environment variables; see [.env.example](.env.example). Required: `DATABASE_URL`,
`WEBHOOK_SECRET` (16+ characters).

## Tests

```bash
go test ./...                                                  # unit + HTTP tests, no database needed
TEST_DATABASE_URL=postgresql://localhost/paybill_test go test -p 1 ./internal/store/
```

The store tests **drop and recreate the tables** in the database you point them at, so use a throwaway
database. They cover duplicate callbacks, partial → paid → overpaid, unmatched references, the retry
limit, the outbox, raw-body logging, NOTIFY delivery after commit, and six concurrent workers draining
200 jobs with every job applied exactly once.

## Deploying to a 1 GB VM

1. **Swap**: `sudo fallocate -l 1G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile`
   (add it to `/etc/fstab`).
2. **PostgreSQL**: install, create the `paybill` user and database, copy `deploy/postgresql-1gb.conf`
   into `conf.d/`, restart. It listens on localhost only.
3. **Binary**: build for the VM (`GOOS=linux GOARCH=arm64 go build -o paybill ./cmd/paybill` for Ampere,
   `amd64` for the micro shape) and copy it with `migrations/` and `deploy/` to `/opt/paybill`.
4. **Service**: create the `paybill` system user, put `.env` in `/opt/paybill` (mode 600), install
   `deploy/paybill.service`, `systemctl enable --now paybill`. Migrations run on every start.
5. **HTTPS**: install Caddy, use `deploy/Caddyfile` with your domain.
6. **Open ports 80 and 443 in both firewalls**: the Oracle Cloud security list / NSG *and* the VM's own
   iptables (Oracle's Ubuntu images block everything but 22 by default). Never open 5432.
7. **Backups**: install `deploy/backup.sh` in the postgres user's cron and copy the dumps off the VM.
8. **Banks**: register `https://<domain>/webhook/<secret>/<bank>` with each bank, send one small real
   payment, and confirm it appears in `webhook_events`, then `payment_jobs`, then on the order.

## Operations

```sql
-- payments that need a human
SELECT tx_id, account_ref, amount_cents, status, last_error FROM payment_jobs
 WHERE status IN ('unmatched','failed') ORDER BY created_at DESC;

-- callbacks that could not be parsed
SELECT id, source, received_at, parse_error, raw_body FROM webhook_events
 WHERE parse_error IS NOT NULL ORDER BY id DESC;

-- re-run a failed job after fixing the cause
UPDATE payment_jobs SET status = 'pending', attempts = 0 WHERE tx_id = 'RKTQDM7W6S';
```

After fixing a typo'd reference, update `account_ref` on the `unmatched` job and set it back to
`pending`; the next worker credits the right order.
