# compliance-engine

NexWallet's compliance service, in Go. It replaces the bank's former `compliance` module
and adds what that module did not do: it **approves or refuses every money movement of
the bank** in real time, from the customer's history.

- **Transaction screening.** Before any balance changes, the bank asks the engine for a
  decision over RabbitMQ (request/reply). The engine scores the movement 0–100:

  | Score  | Decision | What the bank does |
  | ------ | -------- | ------------------ |
  | 0–50   | `REJECTED` | Refuses the movement (HTTP 403). |
  | 51–80  | `REVIEW`   | Refuses it for now and opens a case for a compliance analyst. The bank keeps the request (HTTP 202) and, once the case is approved, executes it with the case id as `preApprovalId`: the same movement goes through, once, within 24 h. |
  | 81–100 | `APPROVED` | Moves the money. |

  No answer within 2 s (engine down, overloaded or failing) means **no**: the bank fails
  closed (HTTP 503).
- **KYC**: CPF/CNPJ check-digit validation (`/kyc/...`, same API as before).
- **Credit score** (300–1000), unchanged from the bank.
- **AML**: every executed movement of R$10.000 or more raises a flag for review (COAF
  threshold); analysts clear it or report it.

## How it fits together

```
          ┌──────────────── RabbitMQ ─────────────────┐
 bank ────┤ compliance.screening   (request → reply)  ├──── compliance-engine ── PostgreSQL
 (Java)   │ nexwallet.events topic:                   │       (Go)              (its own)
          │   user.created, account.opened,           │
          │   account.balance-changed      ──────────►│ history, projections, AML
          │◄── compliance.*  (kyc-completed,          │
          │     transaction-held/-rejected,           │
          │     review-decided, aml-flagged, ...)     │
          └───────────────────────────────────────────┘
 bank audit log ◄── compliance.* events
```

- The bank screens inside `AccountFundsService`, the only place balances change, so no
  payment flow (PIX, boleto, card, transfers, loans, investments, savings) can bypass it.
- The engine never reads the bank's database. It learns users, accounts and every
  executed balance change from the bank's events, and keeps that history in its own
  PostgreSQL.
- Both sides use a **transactional outbox** (events are stored with the change and sent
  after commit, with publisher confirms and mandatory routing) and **idempotent
  consumers** (`processed_events`). Screening requests are idempotent by `eventId`: a
  redelivered request gets the stored decision.
- Every message is the shared envelope
  `{eventId, eventType, version, occurredAt, correlationId, causationId, payload}`;
  the contract is in [`internal/events/events.go`](internal/events/events.go) and the
  bank's `EventTypes.java`. Change both together.

### Risk rules

Each side of a movement starts at 100 and loses points; the movement gets the lower side
score. Rules live in [`internal/risk/policy.go`](internal/risk/policy.go) (pure, table-tested).

**Split payments.** A request may carry `credits: [{accountId, userId, accountOpenedAt,
balance, amount}, ...]` instead of `credit`: one payer, up to 20 recipients, amounts
adding up to `amount`. The payer is scored on the whole amount (splitting a payment does
not slip it under the COAF threshold) and each recipient on what it receives; the payment
gets the lowest score and one decision. The recipients are stored in `screening_credits`,
and an analyst's approval pre-approves only the same payer, total and split.

| Rule | Side | Points |
| ---- | ---- | ------ |
| Both accounts belong to the same user (savings, investments) | both | score 100, approved |
| No approved KYC | payer / payee (≥ R$1.000) | 20 |
| Account opened < 7 days / < 30 days | payer | 10 / 5 |
| First outgoing movement in 90 days, ≥ R$1.000 | payer | 10 |
| Amount > 3× / > 10× the 90-day average debit | payer | 15 / 25 |
| ≥ R$10.000 (COAF) / ≥ R$50.000 | both | 15 / 30 |
| ≥ 5 / ≥ 10 approved payments in the last hour | payer | 15 / 30 |
| > R$20.000 sent today including this one | payer | 15 |
| Pending AML flag / already reported to COAF | both | 10 / 50 |
| Takes ≥ 90% of the balance, ≥ R$1.000 | payer | 10 |
| 22h–6h São Paulo time, ≥ R$1.000 | payer | 10 |
| Account < 7 days receiving ≥ R$5.000 (mule pattern) | payee | 15 |

Bands and time zone are configuration (`RISK_REJECT_MAX`, `RISK_REVIEW_MAX`, `RISK_TIMEZONE`).

## Running it

It starts together with the bank: from `../backend`, `docker compose up --build`. That
brings up the engine (port 8090), its PostgreSQL (port 5434), and a gateway on port 8000
that sends `/kyc/*` and `/compliance/*` to the engine and everything else to the bank,
so clients keep one base URL. On Kubernetes the bank's overlays include
[`deploy/k8s/base`](deploy/k8s/base) (see `../backend/k8s/README.md`).

On its own:

```bash
cp .env.example .env      # point it at a PostgreSQL and a RabbitMQ
make run
make test                 # unit tests
make test-integration     # + PostgreSQL integration tests (throwaway container)
make lint                 # golangci-lint
make docker               # distroless image, ~30 MB, non-root
```

## HTTP API

All endpoints take the bank's bearer token (HS256, same `JWT_SECRET`). A user token only
reaches its own data; client tokens reach any user, as in the bank. Errors use the bank's
`{status, error, message, path, timestamp}` shape.

| Method and path | Who | |
| --------------- | --- | - |
| `POST /kyc/submit` `{userId, document}` | any | Validate CPF/CNPJ, approve KYC (201) |
| `GET /kyc/{userId}` | any | KYC status |
| `GET /kyc/credit-score/{userId}` | any | `{"score": n}` |
| `GET /kyc/aml/flags?status=PENDING_REVIEW` | analyst | AML flags |
| `PATCH /kyc/aml/flags/{id}/clear` · `/report` | analyst | Decide a flag |
| `GET /compliance/reviews` | analyst | Held movements awaiting a decision |
| `GET /compliance/screenings/{id}` | analyst | One decision with its reasons |
| `POST /compliance/reviews/{id}/approve` · `/reject` `{note}` | analyst | Decide a case |
| `GET /health/liveness` · `/health/readiness` · `/metrics` | public | Probes, Prometheus |

**Analysts** are the OAuth clients listed in `ANALYST_CLIENT_IDS` (default
`nexwallet-backoffice`, which the bank seeds with `BACKOFFICE_CLIENT_SECRET`). User tokens
are never analysts, so a customer cannot approve their own held payment.

```bash
TOKEN=$(curl -s -X POST localhost:8000/oauth/token \
  -d 'grant_type=client_credentials&client_id=nexwallet-backoffice&client_secret=nexwallet-backoffice-secret' | jq -r .accessToken)
curl -s localhost:8000/compliance/reviews -H "Authorization: Bearer $TOKEN" | jq
curl -s -X POST localhost:8000/compliance/reviews/<case-id>/approve -H "Authorization: Bearer $TOKEN" -d '{"note":"customer confirmed"}'
```

## Configuration

| Variable | Default | |
| -------- | ------- | - |
| `DATABASE_URL` | required | The engine's own PostgreSQL |
| `AMQP_URL` | required | RabbitMQ |
| `JWT_SECRET` | required | The bank's token secret (≥ 32 bytes) |
| `ANALYST_CLIENT_IDS` | empty | Comma-separated analyst client ids; empty disables analyst endpoints |
| `HTTP_ADDR` | `:8090` | |
| `RISK_REJECT_MAX` / `RISK_REVIEW_MAX` | `50` / `80` | Score bands |
| `RISK_TIMEZONE` | `America/Sao_Paulo` | "Today" and "night" |
| `PRE_APPROVAL_TTL` | `24h` | How long an approved case waits for the bank to execute the movement |
| `SCREENING_CONCURRENCY` | `16` | Screening requests decided at once |
| `SCREENING_MAX_AGE` | `10s` | Older requests are dropped (the bank gave up on them) |
| `EVENT_CONCURRENCY` / `EVENT_MAX_ATTEMPTS` | `4` / `3` | Bank events; then dead-lettered |
| `OUTBOX_*` | | Batch size, poll interval, backoff, confirm timeout, retention |
| `MIGRATE_ON_START` | `true` | Run embedded migrations at startup (advisory-locked) |
| `CORS_ALLOWED_ORIGINS`, `LOG_LEVEL`, `SHUTDOWN_TIMEOUT` | | |

## Operations

- **Dead letters**: bank events that keep failing land in `compliance-engine.events.dlq`;
  compliance events the bank cannot record land in `bank.compliance-events.dlq`.
- **Metrics**: `compliance_screenings_total{decision}`, `compliance_screening_score`,
  `compliance_screening_duration_seconds`, `compliance_events_consumed_total`,
  `compliance_outbox_*`, `compliance_broker_connected`, `compliance_http_*`.
- **Logs**: JSON (`log/slog`) with `correlationId`, the same id the bank logs for the flow.
- **Shutdown**: on SIGTERM it stops taking messages, finishes the ones in hand, then
  stops HTTP.

### Moving the bank's existing compliance data

The bank's V6 migration re-publishes every existing user and account, so the engine's
projections start complete. KYC records and AML flags created by the old Java module are
copied once (from `../backend`):

```bash
docker compose exec -T database psql -qU docker -d nexwallet -c "\copy (
  SELECT k.user_id, k.status,
         CASE WHEN length(regexp_replace(u.document, '\D', '', 'g')) = 14 THEN 'CNPJ' ELSE 'CPF' END,
         coalesce(k.submitted_at, now()), k.reviewed_at, k.rejection_reason
    FROM kyc_records k JOIN users u ON u.id = k.user_id) TO STDOUT WITH CSV" |
docker compose exec -T compliance-database psql -qU compliance -d compliance -c "\copy kyc_records
  (user_id, status, document_type, submitted_at, reviewed_at, rejection_reason) FROM STDIN WITH CSV"

docker compose exec -T database psql -qU docker -d nexwallet -c "\copy (
  SELECT f.account_id, a.user_id, f.transaction_id, f.reason, f.amount, f.status,
         coalesce(f.created_at, now()), f.reviewed_at
    FROM aml_flags f JOIN accounts a ON a.id = f.account_id) TO STDOUT WITH CSV" |
docker compose exec -T compliance-database psql -qU compliance -d compliance -c "\copy aml_flags
  (account_id, user_id, transaction_id, reason, amount, status, created_at, reviewed_at) FROM STDIN WITH CSV"
```

Past balance changes are not replayed: history (averages, velocity) starts with the
engine, so existing customers look new for the "first large payment" rule.

## Layout

```
cmd/compliance-engine/   main: config, wiring, graceful shutdown, container healthcheck
internal/risk/           scoring rules (pure)
internal/kyc/            CPF/CNPJ validation (pure)
internal/creditscore/    credit score (pure)
internal/compliance/     application service: screening, reviews, KYC, AML, projections
internal/events/         message contract shared with the bank
internal/messaging/      RabbitMQ: screening server, event consumer, outbox relay, reconnects
internal/postgres/       pgx store, SQL, embedded goose migrations
internal/httpapi/        net/http API, JWT auth, middleware
internal/observability/  Prometheus metrics
deploy/k8s/base/         Deployment, Service, PDB (included by the bank's overlays)
```
