# paybill-consumer

A small, reliable M-Pesa Paybill / bank payment consumer in **Go + PostgreSQL**, built to run on a
single 1 GB VM (Oracle Cloud Always Free) with nothing else: no Redis, no Kafka, no queue service.
PostgreSQL is the database, the job queue (`FOR UPDATE SKIP LOCKED`) and the event bus (`LISTEN/NOTIFY`).

```
Safaricom Daraja / bank ──HTTPS──▶ Caddy ──▶ webhook handler ──▶ webhook_events (raw body, always)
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

- **A payment is credited exactly once.** Providers retry callbacks; the receipt code (`TransID`) is a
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
    daraja/               Safaricom C2B confirmation/validation (EAT timestamps, string amounts)
    generic/              a simple JSON format for banks / your own systems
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

# 3. a Daraja C2B confirmation (send it twice: the second is recognised as a duplicate)
curl -X POST "localhost:8080/webhook/$WEBHOOK_SECRET/daraja/confirmation" -d '{
  "TransactionType":"Pay Bill","TransID":"RKTQDM7W6S","TransTime":"20261207143000",
  "TransAmount":"1500.00","BusinessShortCode":"600000","BillRefNumber":"hse 12a",
  "MSISDN":"2547XXXXXX89","FirstName":"JOHN"}'
# -> {"ResultCode":0,"ResultDesc":"Accepted"}

# 4. the order
curl localhost:8080/orders/HSE12A
```

## HTTP API

| Method | Path | Purpose |
|---|---|---|
| POST | `/webhook/{secret}/daraja/confirmation` | Daraja C2B confirmation (money has moved) |
| POST | `/webhook/{secret}/daraja/validation` | Daraja C2B validation (rejects unknown references when `ENABLE_VALIDATION=true`) |
| POST | `/webhook/{secret}/{adapter}` | other providers, e.g. `/generic` |
| POST | `/orders` | create an order (Bearer `ADMIN_TOKEN`) |
| GET | `/orders/{ref}` | order status and amounts |
| GET | `/events?ref=` | Server-Sent Events stream of order updates |
| GET | `/healthz`, `/readyz` | liveness, and readiness (database reachable) |

A wrong `{secret}` returns 404, so the endpoint does not reveal itself. Daraja does not sign its callbacks,
which is why the secret path, HTTPS and an optional IP allowlist (`ALLOWED_IPS`) are the protection.

### Adding a bank

Write a `func(body []byte) (payment.Incoming, error)` in `internal/adapter/<bank>/`, register it in
`cmd/paybill/main.go` (`Adapters: {"kcb": kcb.Parse}`), and give the bank
`https://<domain>/webhook/<secret>/kcb`. Nothing past the adapter knows any provider's field names.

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
8. **Daraja**: register the confirmation and validation URLs (sandbox first), send a test payment,
   and confirm it appears in `webhook_events`, then `payment_jobs`, then on the order.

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
