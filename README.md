# Tomato Dispatch

Backend for a food-delivery platform in Go. It takes orders, confirms payment through a signed webhook, finds the nearest free rider, tracks the delivery live, and answers "where is my order?" from real data. Postgres is the source of truth, and Redis holds locations, the dispatch queue and live updates.

| | |
|---|---|
| Live service | https://rare-ambition-production-055066e7.up.railway.app |
| Interactive API docs | https://rare-ambition-production-055066e7.up.railway.app/docs |
| OpenAPI file | https://rare-ambition-production-055066e7.up.railway.app/openapi.yaml (source: [`internal/platform/openapi.yaml`](./internal/platform/openapi.yaml)) |
| Architecture | [`ARCHITECTURE.md`](./ARCHITECTURE.md) |
| Engineering guide | [`docs/`](./docs) |

## Feature status

| Requirement | Status | Where in the code | How to verify |
| --- | --- | --- | --- |
| **M1** Auth and roles (customer, restaurant, rider, admin, JWT), validation, one error format | Done | `internal/auth`, `internal/platform` (`errors.go`, `validate.go`) | `go test ./internal/auth/...` |
| **M2** Order state machine and idempotent creation | Done | `internal/orders` (`statemachine.go`, `service.go`, `handlers.go`) | `go test ./internal/orders/...` |
| **M3** Rider locations in Redis GEO, offline after 60 seconds | Done | `internal/riders` (`location.go`, `sweeper.go`, `handlers.go`) | `go test ./internal/riders/...` |
| **M4** Dispatch to the nearest free rider, 30 second accept window, safe under parallel workers | Done | `internal/dispatch/worker.go`, `internal/riders/handlers.go` | `go test ./internal/dispatch/...` |
| **M5** Live tracking over SSE with an updating ETA | Done | `internal/tracking` (`handler.go`, `hub.go`, `eta.go`) | `curl -N .../api/orders/{id}/track` |
| **M6** Signed payment webhook, replay protection, order accepted only after payment | Done | `internal/payments` (`handler.go`, `signature.go`) | `go test ./internal/payments/...` |
| **M7** AI support grounded in order data through tool calls, plus delay classification | Done | `internal/support` (`handler.go`, `tools.go`, `delay.go`, `llm.go`) | `POST /api/support/ask`, `GET /api/support/delays` |
| **G1** Integration tests for dispatch races | Done | `internal/dispatch/worker_integration_test.go`, `internal/riders` tests | `go test ./internal/dispatch/... ./internal/riders/...` |
| **G2** Simulator: 100 riders, 300 orders | Done | `scripts/simulate/main.go` | `go run ./scripts/simulate` |
| **Bonus** Batching two orders on one rider | Done (distance heuristic, not a route optimizer) | `internal/dispatch/batching.go` | `go test ./internal/dispatch -run Batching` |
| **Bonus** Surge-aware assignment | Done (changes search radius and order priority, never price) | `internal/dispatch/surge.go` | `GET /api/dispatch/surge` (admin) |
| **Bonus** Rate limiting | Done (Redis token bucket) | `internal/platform/ratelimit.go` | `go test ./internal/platform -run RateLimiter` |
| OpenAPI documentation at `/docs` | Done (a test checks every route is documented) | `internal/platform/openapi.yaml` | open `/docs` |

Integration and simulator checks need Postgres and Redis, described under [Testing](#testing).

## Quickstart

Prerequisites: Go (version in [`go.mod`](./go.mod)), Docker Compose, PowerShell or a Bash shell.

```sh
docker compose up --build -d
```

Compose publishes Postgres on host port `5433` and Redis on `6380` (to avoid clashing with local installs). The API listens on `8080`.

PowerShell:

```powershell
curl.exe -i http://localhost:8080/healthz
curl.exe -i http://localhost:8080/readyz
```

Bash:

```bash
curl -i http://localhost:8080/healthz
curl -i http://localhost:8080/readyz
```

`/healthz` checks Postgres and Redis. `/readyz` also requires the migrations to be finished. The binary has three roles: `--role=all` (default), `--role=api` and `--role=worker`.

To use the evaluation hook locally, start the stack with `ENABLE_EVAL=true`:

```powershell
$env:ENABLE_EVAL = "true"
docker compose up --build -d
```

## Configuration

All variables are listed with placeholders in [`.env.example`](./.env.example) and read in [`internal/platform/config.go`](./internal/platform/config.go). Go does not load `.env` files by itself. Set the variables in the process environment, or use Compose (which passes a subset to the app container).

| Variable | Required | Default | Purpose |
| --- | --- | --- | --- |
| `DATABASE_URL` | Yes | none | Postgres URL (`postgres` or `postgresql` scheme). |
| `REDIS_URL` | Yes | none | Redis URL (`redis` or `rediss` scheme). |
| `JWT_SECRET` | Yes | none | HS256 signing secret, at least 16 characters. |
| `WEBHOOK_SECRET` | Yes | none | HMAC secret for the payment webhook. The graded deployment uses `whsec_aiopen_r2_test`. |
| `PORT` | No | `8080` | HTTP port. |
| `ADMIN_EMAIL` | No | empty | Admin account seeded at startup (needs both admin variables). |
| `ADMIN_PASSWORD` | No | empty | Password for the seeded admin, 8 to 72 characters. |
| `ENABLE_EVAL` | No | `false` | Registers `POST /api/eval/actors` when `true`. |
| `LOCATION_CITY` | No | `default` | City label in the Redis location keys. |
| `OFFLINE_AFTER_SECONDS` | No | `60` | A rider silent this long is marked offline. |
| `SWEEP_INTERVAL_SECONDS` | No | `10` | Offline sweep interval. |
| `DISPATCH_RADIUS_METERS` | No | `3000` | Initial search radius. |
| `DISPATCH_MAX_RADIUS_METERS` | No | `8000` | Maximum search radius. |
| `OFFER_TTL_SECONDS` | No | `30` | How long a rider has to accept an offer. |
| `DISPATCH_CANDIDATES` | No | `10` | Configured candidate count (the worker asks the location store for a larger set so batching can rank them). |
| `WORKER_CONCURRENCY` | No | `4` | Dispatch consumers per process. |
| `RECONCILE_INTERVAL_SECONDS` | No | `5` | Reconciler interval. |
| `BATCHING_ENABLED` | No | `true` | Prefer riders whose current order fits the new one. |
| `BATCH_MAX_PICKUP_KM` | No | `1.5` | Maximum pickup separation for a batch. |
| `BATCH_MAX_DROP_KM` | No | `3` | Maximum drop separation for a batch. |
| `SURGE_ENABLED` | No | `true` | Surge-aware radius and ordering. |
| `SURGE_THRESHOLD` | No | `1.5` | Demand to supply ratio where surge starts. |
| `SURGE_MAX_MULTIPLIER` | No | `2` | Upper limit of the radius multiplier. |
| `ETA_SPEED_KMH` | No | `20` | Travel speed used for ETA. |
| `LLM_API_KEY` | No | empty | Enables the optional LLM rewrite of support answers. |
| `LLM_BASE_URL` | No | `https://api.openai.com/v1` | OpenAI-compatible API base URL. |
| `LLM_MODEL` | No | `gpt-4o-mini` | Model name. |
| `LLM_TIMEOUT_SECONDS` | No | `8` | LLM request timeout. |
| `LOG_LEVEL` | No | `info` | `debug`, `info`, `warn` or `error`. |
| `RATE_LIMIT_ENABLED` | No | `true` | Turns rate limiting on or off. |
| `TRUST_PROXY` | No | `false` | Use the first `X-Forwarded-For` address as the client IP. Set `true` behind a proxy such as Railway. |
| `RATE_LIMIT_GENERAL_RPS` / `_BURST` | No | `50` / `100` | Authenticated requests. |
| `RATE_LIMIT_LOCATION_RPS` / `_BURST` | No | `5` / `20` | Rider location pings. |
| `RATE_LIMIT_UNAUTHENTICATED_RPS` / `_BURST` | No | `20` / `40` | Register and login, by client IP. |
| `RATE_LIMIT_SUPPORT_RPS` / `_BURST` | No | `2` / `10` | Support questions. |

Startup validates numbers and booleans and fails with a message that names the bad variable.

## Test hooks

These endpoints are used by the automated evaluation and are kept exactly as specified.

### `POST /api/eval/actors`

Public. It exists only when `ENABLE_EVAL=true` (otherwise the route returns the normal 404). It creates real users and profile rows in one transaction and returns a JWT for each.

```http
POST /api/eval/actors
Content-Type: application/json

{"riders":2,"restaurants":1,"customers":1,"near":{"lat":17.385,"lng":78.4867},"rider_capacity":2}
```

```json
{
  "riders": [{"id": "<RIDER_ID>", "token": "<JWT>", "capacity": 2}],
  "restaurants": [{"id": "<RESTAURANT_ID>", "token": "<JWT>"}],
  "customers": [{"id": "<CUSTOMER_ID>", "token": "<JWT>"}]
}
```

What the ids are: a rider `id` is the rider profile id (the `:id` in `/api/riders/:id/...`), a restaurant `id` is the restaurant profile id (used as `restaurant_id` when ordering), and a customer `id` is the user id. Counts are limited to 500 per type, `rider_capacity` defaults to 2, restaurants are placed within about 2 km of `near` and riders within about 3 km. Riders start offline until they send a location.

```powershell
$u = "http://localhost:8080"
$a = Invoke-RestMethod -Method Post -Uri "$u/api/eval/actors" -ContentType "application/json" -Body '{"riders":1,"restaurants":1,"customers":1,"near":{"lat":17.385,"lng":78.4867},"rider_capacity":2}'
```

### `GET /api/riders/:id/offers`

Rider token for that rider only.

```json
{"offers": [{"offer_id": "<OFFER_ID>", "order_id": "<ORDER_ID>"}]}
```

Only pending, unexpired offers are listed. An offer created by batching also carries `"batched": true`.

### `POST /api/payments/webhook`

Public, authenticated only by the signature.

```json
{"id": "evt_123", "type": "payment.succeeded", "data": {"order_id": "<ORDER_ID>", "amount": 50000}}
```

Header: `X-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>`. The signature covers the exact raw bytes of the body, the timestamp must be within five minutes, and `amount` must equal the order `total`. The secret on the graded deployment is `whsec_aiopen_r2_test`. A helper signs and sends events:

```powershell
go run ./scripts/webhook -url "$u/api/payments/webhook" -secret whsec_aiopen_r2_test -order "<ORDER_ID>" -amount <ORDER_TOTAL>
```

Responses: `200 {"status":"processed"}`, `200 {"status":"duplicate"}` for a repeated event id, `401` for a bad or stale signature, `422` for an amount mismatch, `404` for an unknown order.

## Test logins

- **Customer, restaurant, rider:** use `/api/eval/actors` (above) or `POST /api/auth/register` with role `customer`, `restaurant` or `rider`. A restaurant also needs `restaurant_name`, `lat` and `lng`. Registration returns `{"token": "...", "user": {...}}`.
- **Admin:** cannot be self-registered. It is seeded at startup from `ADMIN_EMAIL` and `ADMIN_PASSWORD`, and used through `POST /api/auth/login`. Local Compose defaults are `admin@tomato.local` and `admin12345`, which are for local use only. **The live deployment's admin email and password are given in the submission form and are not stored in this repository.**
- Tokens last 24 hours and go in the `Authorization: Bearer <token>` header.

```powershell
$login = '{"email":"admin@tomato.local","password":"admin12345"}'
$admin = Invoke-RestMethod -Method Post -Uri "$u/api/auth/login" -ContentType "application/json" -Body $login
```

## End-to-end walkthrough

A complete delivery with the evaluation actors (PowerShell). Run the `$a` command from the previous section first.

```powershell
$rid = $a.riders[0].id
$rh = @{Authorization = "Bearer $($a.riders[0].token)"}
$ch = @{Authorization = "Bearer $($a.customers[0].token)"}
$sh = @{Authorization = "Bearer $($a.restaurants[0].token)"}

# 1. the rider comes online
Invoke-RestMethod -Method Post -Uri "$u/api/riders/$rid/location" -Headers $rh -ContentType "application/json" -Body '{"lat":17.3851,"lng":78.4868}'

# 2. the customer places an order (Idempotency-Key is required)
$body = '{"restaurant_id":"' + $a.restaurants[0].id + '","items":[{"name":"Biryani","qty":1,"price":20000}],"drop":{"lat":17.40,"lng":78.50}}'
$h = @{Authorization = "Bearer $($a.customers[0].token)"; "Idempotency-Key" = [guid]::NewGuid().ToString()}
$o = Invoke-RestMethod -Method Post -Uri "$u/api/orders" -Headers $h -ContentType "application/json" -Body $body

# 3. the payment provider confirms payment (order becomes ACCEPTED)
go run ./scripts/webhook -url "$u/api/payments/webhook" -secret whsec_aiopen_r2_test -order $o.id -amount $o.total

# 4. the restaurant marks it READY, dispatch offers it to the nearest rider
Invoke-RestMethod -Method Post -Uri "$u/api/orders/$($o.id)/status" -Headers $sh -ContentType "application/json" -Body '{"status":"READY"}'
Start-Sleep -Seconds 3

# 5. the rider accepts, picks up and delivers
$off = (Invoke-RestMethod -Uri "$u/api/riders/$rid/offers" -Headers $rh).offers[0].offer_id
Invoke-RestMethod -Method Post -Uri "$u/api/riders/$rid/offers/$off/accept" -Headers $rh
Invoke-RestMethod -Method Post -Uri "$u/api/orders/$($o.id)/status" -Headers $rh -ContentType "application/json" -Body '{"status":"PICKED_UP"}'
Invoke-RestMethod -Method Post -Uri "$u/api/orders/$($o.id)/status" -Headers $rh -ContentType "application/json" -Body '{"status":"DELIVERED"}'

# 6. the customer asks support
Invoke-RestMethod -Method Post -Uri "$u/api/support/ask" -Headers $ch -ContentType "application/json" -Body ('{"question":"where is my order?","order_id":"' + $o.id + '"}')
```

To watch it live, open the stream in a second window before step 4: `curl.exe -N "$u/api/orders/<ORDER_ID>/track?token=<CUSTOMER_JWT>"`.

## API overview

Every error uses one shape, with a correct HTTP status:

```json
{"error":{"code":"OFFER_EXPIRED","message":"offer is no longer available","details":{}}}
```

| Method | Path | Role / access | Purpose |
| --- | --- | --- | --- |
| `POST` | `/api/auth/register` | Public | Register a customer, restaurant or rider. |
| `POST` | `/api/auth/login` | Public | Log in and get a JWT. |
| `GET` | `/api/auth/me` | Any authenticated | Current user and profile id. |
| `GET` | `/api/ping-auth` | Any authenticated | Check a token. |
| `GET` | `/api/admin/ping` | Admin | Check admin access. |
| `POST` | `/api/orders` | Customer | Create an order (needs `Idempotency-Key`). |
| `POST` | `/api/orders/{id}/status` | Participant or admin | Change order status (state machine rules apply). |
| `GET` | `/api/orders/{id}` | Customer, restaurant or rider of the order, admin | Read an order, including ETA. |
| `GET` | `/api/orders/{id}/track` | Order participant or admin | SSE stream of status, rider location and ETA. |
| `POST` | `/api/riders/{id}/location` | That rider | Location ping (every 5 seconds). |
| `GET` | `/api/riders/{id}` | That rider or admin | Rider state and latest location. |
| `GET` | `/api/riders/{id}/offers` | That rider | Pending offers. |
| `POST` | `/api/riders/{id}/offers/{offerId}/accept` | That rider | Accept an offer. |
| `POST` | `/api/riders/{id}/offers/{offerId}/reject` | That rider | Reject an offer. |
| `GET` | `/api/dispatch/surge` | Admin | Demand, supply and surge level. |
| `POST` | `/api/payments/webhook` | Public, valid signature | Payment events. |
| `POST` | `/api/support/ask` | Customer or admin | Grounded support answer. |
| `GET` | `/api/support/delays` | Admin | Delay report grouped by reason. |
| `POST` | `/api/eval/actors` | Public, only when `ENABLE_EVAL=true` | Create test actors. |
| `GET` | `/healthz`, `/readyz` | Public | Health and readiness. |
| `GET` | `/docs`, `/openapi.yaml` | Public | Swagger UI and the spec. |

Routes are registered in [`internal/platform/server.go`](./internal/platform/server.go), and the contract is [`internal/platform/openapi.yaml`](./internal/platform/openapi.yaml).

### Order state machine

`PLACED` to `ACCEPTED` (payment webhook only) to `READY` (restaurant) to `PICKED_UP` and `DELIVERED` (assigned rider). Cancellation is allowed from `PLACED` and `ACCEPTED` by the customer or restaurant, and from `READY` by the restaurant or admin. Illegal transitions return `409 ILLEGAL_TRANSITION`. Asking for `ACCEPTED` before payment returns `409 PAYMENT_REQUIRED`.

## Live tracking

`GET /api/orders/{id}/track` is a Server-Sent Events stream. Browsers cannot set headers on `EventSource`, so the JWT may also be passed as `?token=`.

```powershell
curl.exe -N -H "Authorization: Bearer <JWT>" "$u/api/orders/<ORDER_ID>/track"
```

The stream starts with a snapshot, then sends changes. It ends after the final `DELIVERED` or `CANCELLED` status.

```text
event: status
data: {"order_id":"<ORDER_ID>","status":"PICKED_UP","payment_status":"PAID","rider_id":"<RIDER_ID>","at":"2026-12-27T06:00:00Z"}

event: rider_location
data: {"order_id":"<ORDER_ID>","rider_id":"<RIDER_ID>","lat":17.39,"lng":78.49,"at":"2026-12-27T06:00:05Z"}

event: eta
data: {"order_id":"<ORDER_ID>","eta_seconds":394,"eta_at":"2026-12-27T06:06:39Z","phase":"to_customer"}
```

The ETA is the straight-line distance divided by `ETA_SPEED_KMH`, plus the remaining preparation time before pickup. `phase` is `to_pickup`, `to_customer` or `none`. A `: ping` comment is sent every 15 seconds to keep the connection open.

## AI support

`POST /api/support/ask` answers questions such as "where is my order?" and "why is it late?" from real data.

```http
POST /api/support/ask
Authorization: Bearer <JWT>
Content-Type: application/json

{"question":"Why is my order late?","order_id":"<ORDER_ID>"}
```

```json
{
  "answer": "Your order status is PICKED_UP (picked up). There is no classified delay at this time. The estimated time is about 7 minutes.",
  "order_id": "<ORDER_ID>",
  "intent": "why_late",
  "facts": {"get_order": {}, "get_rider_eta": {}, "get_order_timeline": [], "classify_delay": {}},
  "tools_used": ["get_order", "get_rider_eta", "get_order_timeline", "classify_delay"],
  "llm_used": false
}
```

How it stays grounded:

- **Code gets the facts.** Four tool functions read the order, its timeline and the rider ETA: `get_order`, `get_order_timeline`, `get_rider_eta` and `classify_delay`. Intent is picked by keyword rules (`where_is_order`, `why_late`, `other`), and the model never chooses tools.
- **Delay reasons come from rules, not a model.** `classify_delay` compares each stage (payment, restaurant, dispatch, pickup, delivery) with its expected duration and returns one of `PAYMENT_DELAY`, `RESTAURANT_PREP_SLOW`, `NO_RIDER_AVAILABLE`, `RIDER_PICKUP_DELAY`, `RIDER_EN_ROUTE_SLOW`, `RIDER_REASSIGNED` or `NONE`. `GET /api/support/delays` (admin) groups orders by these reasons for operations.
- **Answers start from templates** built from those facts. If `LLM_API_KEY` is set, a model may only rephrase them. Its output is rejected, and the template is used, when it names a different status or different minutes. A model error or timeout also falls back to the template.
- **No key needed.** Without `LLM_API_KEY` every answer is a grounded template.
- **Ownership.** A customer can ask only about their own orders. Another customer's order returns 404.

## Simulator

`scripts/simulate` drives a running server over HTTP. It creates actors, releases orders over a time window, pays each one with a signed webhook, and runs rider workflows. Riders ping, accept, ignore some offers and accept some too late on purpose, then pick up and deliver. It also sends duplicate creates and duplicate webhooks, follows ten orders over SSE, and checks the invariants listed below. It writes `simulate-report.md` and exits non-zero if anything fails.

```powershell
# local, the full size (100 riders, 300 orders, 2 minutes)
go run ./scripts/simulate -url http://localhost:8080

# against the live deployment (needs ENABLE_EVAL=true there)
go run ./scripts/simulate -url https://rare-ambition-production-055066e7.up.railway.app -riders 20 -orders 40 -duration 1m
```

Flags: `-riders`, `-orders`, `-duration`, `-capacity`, `-secret` (default `whsec_aiopen_r2_test`), `-lat`, `-lng`, `-radius-km`, `-seed`.

**Local run, 100 riders and 300 orders over 2 minutes** (see [`simulate-report.md`](./simulate-report.md)):

| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 300 / 300 / 0 |
| Riders used | 99 |
| Dispatch latency p50 / p95 / max (s) | 0.69 / 2.15 / 6.83 |
| End-to-end delivery p50 / p95 (s) | 85.94 / 130.21 |
| Accept success rate | 300 / 317 (94.6%) |
| Offers expired | 67 |
| Pings per second achieved | 18.28 |
| Average ETA events per tracked order | 15.40 |
| 5xx / 429 responses | 0 / 0 |

The 17 accepts that did not succeed are the simulator's deliberate late accepts, each answered with `409 OFFER_EXPIRED`. The 67 expired offers were all re-dispatched. After the run the database held exactly one accepted offer per order and no rider with leftover load.

**Live deployment on Railway, 20 riders and 40 orders over 1 minute:**

| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 40 / 40 / 0 |
| Riders used | 17 |
| Dispatch latency p50 / p95 / max (s) | 1.25 / 2.22 / 2.87 |
| End-to-end delivery p50 / p95 (s) | 77.44 / 119.70 |
| 5xx / 429 responses | 0 / 0 |

Invariants checked in both runs (all pass): no order accepted by two riders, rider load never above capacity, every order delivered, duplicate creates replayed the same order, duplicate webhooks reported as duplicates, late accepts got `409 OFFER_EXPIRED`, tracking streams ended on `DELIVERED`, no 5xx, no 429, and no workflow errors.

## Testing

```sh
go vet ./...
go test ./...
```

Tests that need Postgres or Redis read `TEST_DATABASE_URL` and `TEST_REDIS_URL` and skip when they are unset. With Compose's host ports:

```powershell
docker compose up -d postgres redis
$env:TEST_DATABASE_URL = "postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable"
$env:TEST_REDIS_URL = "redis://127.0.0.1:6380/0"
go test ./... -count=1
```

```bash
export TEST_DATABASE_URL='postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable'
export TEST_REDIS_URL='redis://127.0.0.1:6380/0'
go test ./... -count=1 -race
```

`make test-db` starts both services and runs the suite. CI runs `go vet`, `go test -race` against Postgres and Redis services, and a container build.

Concurrency and race tests:

| Test | What it proves |
| --- | --- |
| `TestConcurrentDuplicateRegistrationAndCredentialErrors` | Concurrent registrations of one email give one account and conflicts for the rest. |
| `TestOrderAPIIntegration`, subtest `concurrent create idempotency` | Concurrent creates with one key make one order and return the same response. |
| `TestOrderAPIIntegration`, subtests `status race dispatch exactly once` and `cancel and ready race` | Conditional updates pick one winner, and READY enqueues one job. |
| `TestConcurrentDispatchCreatesOnlyOneLiveOffer` | Parallel dispatch attempts create one live offer per order. |
| `TestConcurrentOrdersNeverExceedRiderCapacity` | Parallel orders can never reserve more than a rider's capacity. |
| `TestRiderOfferListAndAcceptIntegration` | Repeated accepts never assign the order twice. |
| `TestPaymentWebhookIntegration`, subtest `concurrent identical delivery is idempotent` | A webhook delivered concurrently is processed once. |
| `TestConcurrentSweepersAndPingRace` | Sweepers never remove a rider who just pinged. |
| `TestConcurrentLocationPingsKeepRedisStructuresConsistent` | Concurrent pings keep the GEO, last-seen and online sets consistent. |
| `TestRateLimiterRedisBehavior` | The Lua token bucket applies limits atomically under concurrency. |
| `TestRiderLoadCapacityRace` | The database rejects over-capacity updates even under 50 concurrent writers. |

## Project layout

- `cmd/server` entry point, role selection, wiring and graceful shutdown.
- `internal/auth` registration, login, JWT, middleware and roles.
- `internal/orders` order creation, idempotency, ownership checks and the state machine.
- `internal/riders` rider endpoints, Redis locations, offers and the offline sweeper.
- `internal/dispatch` stream worker, offers, expiry, retries, reconciler, batching and surge.
- `internal/tracking` Redis Pub/Sub hub, SSE handler and ETA.
- `internal/payments` webhook signature verification and event processing.
- `internal/support` grounded support tools, delay classification, templates and the optional LLM rewrite.
- `internal/eval` the evaluation actor endpoint.
- `internal/platform` configuration, router, errors, validation, rate limiting, migrations runner and OpenAPI.
- `migrations` embedded Goose SQL migrations.
- `scripts/simulate`, `scripts/webhook` the simulator and the webhook helper.
- `docs` engineering documentation.

## Deployment (Railway)

1. Create PostgreSQL and Redis services in the project and reference them from the app service as `${{Postgres.DATABASE_URL}}` and `${{Redis.REDIS_URL}}`.
2. Deploy from the repository `Dockerfile`. The default command runs the API and the workers in one process, and migrations run at startup behind an advisory lock.
3. Set `JWT_SECRET` (a long random value), `WEBHOOK_SECRET`, `ADMIN_EMAIL` and `ADMIN_PASSWORD`.
4. Set `TRUST_PROXY=true` so rate limiting sees real client addresses behind Railway's proxy.
5. The graded deployment sets `ENABLE_EVAL=true` and `WEBHOOK_SECRET=whsec_aiopen_r2_test` because the automated tests depend on both. Leave `ENABLE_EVAL` off in any normal deployment.
6. Generate a public domain, set the health check path to `/healthz`, then check `/healthz`, `/readyz` and `/docs`.

For separate scaling, run the API with `--role=api` and a second service with `--role=worker`. The API role applies the migrations, so start it first.

