# Tomato Dispatch

Tomato Dispatch is a Go API and worker for restaurant orders, payments, rider dispatch, and delivery tracking.

Service: `<LIVE_URL>` · Interactive API docs: `<LIVE_URL>/docs` · OpenAPI endpoint: `<LIVE_URL>/openapi.yaml` · Source: [`internal/platform/openapi.yaml`](./internal/platform/openapi.yaml)

## Feature status

| Requirement | Status | Where in the code | How to verify |
| --- | --- | --- | --- |
| M1 — Authentication and roles | Implemented: registration, login, JWT verification, role and profile checks, seeded admin. | `internal/auth` — `service.go`, `token.go`, `middleware.go`, `handlers.go` | `go test ./internal/auth/...` |
| M2 — Order creation and lifecycle | Implemented: customer-scoped idempotency, guarded state transitions, and order event history. | `internal/orders` — `handlers.go`, `service.go`, `statemachine.go` | `go test ./internal/orders/...` |
| M3 — Payment webhook | Implemented: signed success/failure events, amount verification, and event-ID deduplication. | `internal/payments` — `handler.go`, `signature.go` | `go test ./internal/payments/...` |
| M4 — Rider location and offers | Implemented: Redis location state, offline sweeping, offer listing, accept, and reject. | `internal/riders` — `handlers.go`, `location.go`, `sweeper.go` | `go test ./internal/riders/...` |
| M5 — Dispatch worker | Implemented: stream consumers, capacity reservation, offer expiry, retries, and reconciliation. | `internal/dispatch/worker.go` | `go test ./internal/dispatch/...` |
| M6 — Live tracking and ETA | Implemented: authorized server-sent events for status, rider location, and ETA. | `internal/tracking` — `handler.go`, `hub.go`, `publisher.go`, `eta.go` | `GET /api/orders/{id}/track` |
| M7 — Grounded AI support | Implemented: rule-based tools and answer templates; optional LLM rewrite is disabled without a key. | `internal/support` — `handler.go`, `tools.go`, `delay.go`, `llm.go` | `go test ./internal/support/...` |
| G1 — API documentation and rate limiting | Implemented: router endpoints are checked against the hand-maintained OpenAPI document; rate limits use Redis token buckets. | `internal/platform` — `server.go`, `openapi.yaml`, `ratelimit.go`, `openapi_integration_test.go` | `go test ./internal/platform/...` |
| G2 — Delivery simulator | Implemented: creates actors and orders, drives rider workflows, checks invariants, and writes `simulate-report.md`. | `scripts/simulate/main.go` | `go test ./scripts/simulate/...` |
| Bonus — Batching | Implemented as a candidate-ranking distance heuristic; it does not optimize a complete route. | `internal/dispatch/batching.go`, `internal/dispatch/worker.go` | `go test ./internal/dispatch -run TestBatchingPrefersCompatibleRiderButKeepsCapacityGuard` |
| Bonus — Surge-aware assignment | Implemented: adjusts search radius and dispatch ordering; does not alter order price. | `internal/dispatch/surge.go`, `internal/dispatch/worker.go` | `GET /api/dispatch/surge` |
| Bonus — Rate limiting | Implemented: Redis Lua token bucket middleware, configurable policies, and response headers. | `internal/platform/ratelimit.go`, `internal/platform/config.go` | `go test ./internal/platform -run TestRateLimiterRedisBehavior` |

The simulator-backed and Redis/database integration checks require the test service URLs described under [Testing](#testing). `/api/eval/actors` is registered only when `ENABLE_EVAL=true`.

## Quickstart

Prerequisites: Go as specified by [`go.mod`](./go.mod), Docker Compose, and PowerShell or a Bash shell. Compose publishes PostgreSQL on host port `5433` and Redis on host port `6380`; the API listens on `8080` by default.

Start the database, Redis, and API:

```sh
docker compose up --build -d
```

PowerShell health checks:

```powershell
curl.exe -i http://localhost:8080/healthz
Invoke-RestMethod -Method Get -Uri http://localhost:8080/readyz
```

Bash health checks:

```bash
curl -i http://localhost:8080/healthz
curl -i http://localhost:8080/readyz
```

`/healthz` checks PostgreSQL and Redis. `/readyz` also requires migrations to have completed. The single binary supports `--role=all` (default), `--role=api`, and `--role=worker`.

## Configuration

See [`.env.example`](./.env.example). The server reads these variables in [`internal/platform/config.go`](./internal/platform/config.go). Go does not load `.env` files itself. Compose interpolates a root `.env`, but [`docker-compose.yml`](./docker-compose.yml) passes only a subset of these settings to the app container; for other settings, configure the container environment or run the binary with those variables in its process environment.

| Variable | Required | Default | Purpose |
| --- | --- | --- | --- |
| `DATABASE_URL` | Yes | None | PostgreSQL connection URL; accepts `postgres` or `postgresql` schemes. |
| `REDIS_URL` | Yes | None | Redis connection URL; accepts `redis` or `rediss` schemes. |
| `JWT_SECRET` | Yes | None | HS256 JWT signing secret; at least 16 characters. |
| `WEBHOOK_SECRET` | Yes | None | Payment webhook HMAC secret. |
| `PORT` | No | `8080` | HTTP listen port. |
| `ADMIN_EMAIL` | No | Empty | Email for the startup-seeded admin; no admin is seeded unless both admin fields are set. |
| `ADMIN_PASSWORD` | No | Empty | Password for the startup-seeded admin; 8–72 characters when set. |
| `LOCATION_CITY` | No | `default` | City label in rider location Redis keys. |
| `OFFLINE_AFTER_SECONDS` | No | `60` | Age after which a rider ping is stale. |
| `SWEEP_INTERVAL_SECONDS` | No | `10` | Rider offline sweep interval. |
| `DISPATCH_RADIUS_METERS` | No | `3000` | Initial rider search radius. |
| `DISPATCH_MAX_RADIUS_METERS` | No | `8000` | Maximum search radius. Must be at least the initial radius. |
| `OFFER_TTL_SECONDS` | No | `30` | Offer validity duration. |
| `DISPATCH_CANDIDATES` | No | `10` | Configured candidate count; the current worker asks the location store for at least 500 candidates. |
| `WORKER_CONCURRENCY` | No | `4` | Number of dispatch stream consumers. |
| `RECONCILE_INTERVAL_SECONDS` | No | `5` | Interval between dispatch reconciliations. |
| `BATCHING_ENABLED` | No | `true` | Enables batch candidate ranking. |
| `BATCH_MAX_PICKUP_KM` | No | `1.5` | Maximum pickup separation for a batch candidate. |
| `BATCH_MAX_DROP_KM` | No | `3` | Maximum drop separation for a batch candidate. |
| `SURGE_ENABLED` | No | `true` | Enables surge-aware dispatch radius and ordering. |
| `SURGE_THRESHOLD` | No | `1.5` | Demand/supply ratio at which surge begins. |
| `SURGE_MAX_MULTIPLIER` | No | `2` | Upper limit used for the surge radius multiplier; must be at least `1`. |
| `ETA_SPEED_KMH` | No | `20` | Constant travel speed used in ETA calculations. |
| `ENABLE_EVAL` | No | `false` | Registers the public evaluation actor endpoint when true. |
| `LLM_API_KEY` | No | Empty | Enables the optional support answer rewrite when non-empty. |
| `LLM_BASE_URL` | No | `https://api.openai.com/v1` | OpenAI-compatible API base URL. |
| `LLM_MODEL` | No | `gpt-4o-mini` | Model name sent to the compatible API. |
| `LLM_TIMEOUT_SECONDS` | No | `8` | Timeout for an LLM rewrite request. |
| `LOG_LEVEL` | No | `info` | Log level; recognized values are `debug`, `warn`, `warning`, and `error`; other values use info. |
| `RATE_LIMIT_ENABLED` | No | `true` | Enables Redis-backed rate limiting. |
| `TRUST_PROXY` | No | `false` | Uses the first `X-Forwarded-For` address for unauthenticated rate-limit identity when true. |
| `RATE_LIMIT_GENERAL_RPS` | No | `50` | Authenticated general request refill rate. |
| `RATE_LIMIT_GENERAL_BURST` | No | `100` | Authenticated general request bucket capacity. |
| `RATE_LIMIT_LOCATION_RPS` | No | `5` | Rider location request refill rate. |
| `RATE_LIMIT_LOCATION_BURST` | No | `20` | Rider location request bucket capacity. |
| `RATE_LIMIT_UNAUTHENTICATED_RPS` | No | `20` | Registration and login refill rate. |
| `RATE_LIMIT_UNAUTHENTICATED_BURST` | No | `40` | Registration and login bucket capacity. |
| `RATE_LIMIT_SUPPORT_RPS` | No | `2` | Support question refill rate. |
| `RATE_LIMIT_SUPPORT_BURST` | No | `10` | Support question bucket capacity. |

Positive-number, positive-integer, and boolean settings are validated at startup. `ADMIN_EMAIL` and `ADMIN_PASSWORD` are read by the configuration and used by the admin seed path, but they are optional.

## Test hooks

The evaluation actor endpoint is public and exists only when `ENABLE_EVAL=true`. It creates users and profile rows and returns role tokens. `riders[].id` is a rider profile UUID; `restaurants[].id` is a restaurant profile UUID; `customers[].id` is the customer user UUID. Each token represents the corresponding role. Rider entries also include `capacity`.

For a local Compose server, enable the hook before starting the app:

```powershell
$env:ENABLE_EVAL = 'true'
docker compose up --build -d app
```

Request:

```http
POST /api/eval/actors
Content-Type: application/json

{"riders":1,"restaurants":1,"customers":1,"near":{"lat":12.9716,"lng":77.5946},"rider_capacity":2}
```

Response shape:

```json
{
  "riders": [{"id": "<RIDER_PROFILE_UUID>", "token": "<RIDER_JWT>", "capacity": 2}],
  "restaurants": [{"id": "<RESTAURANT_PROFILE_UUID>", "token": "<RESTAURANT_JWT>"}],
  "customers": [{"id": "<CUSTOMER_USER_UUID>", "token": "<CUSTOMER_JWT>"}]
}
```

PowerShell request:

```powershell
$actors = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/eval/actors -ContentType 'application/json' -Body '{"riders":1,"restaurants":1,"customers":1,"near":{"lat":12.9716,"lng":77.5946},"rider_capacity":2}'
```

The returned tokens are in `$actors.riders[0].token`, `$actors.restaurants[0].token`, and `$actors.customers[0].token`.

To list live offers:

```powershell
$riderId = $actors.riders[0].id
Invoke-RestMethod -Method Get -Uri "http://localhost:8080/api/riders/$riderId/offers" -Headers @{ Authorization = "Bearer $($actors.riders[0].token)" }
```

The response is `{"offers":[{"offer_id":"<OFFER_UUID>","order_id":"<ORDER_UUID>"}]}`; a batch offer may also include `"batched":true`.

Payment webhook request body:

```json
{"id":"evt-example","type":"payment.succeeded","data":{"order_id":"<ORDER_UUID>","amount":<ORDER_TOTAL_PAISE>}}
```

Sign the exact raw request body. `X-Signature` has the form `t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>`. The signature timestamp must be within five minutes. The documented test secret is `whsec_aiopen_r2_test`. The helper at [`scripts/webhook/main.go`](./scripts/webhook/main.go) signs and sends a request:

```powershell
go run ./scripts/webhook -url http://localhost:8080/api/payments/webhook -order "<ORDER_UUID>" -amount "<ORDER_TOTAL_PAISE>" -secret whsec_aiopen_r2_test
```

## Test logins

For a customer, restaurant, or rider, use `POST /api/auth/register`; successful registration returns a `token` and `user`. Registration accepts roles `customer`, `restaurant`, or `rider`. A restaurant registration also needs `restaurant_name`, `lat`, and `lng`. Alternatively, use `/api/eval/actors` when the evaluation hook is enabled.

PowerShell examples:

```powershell
$customer = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/auth/register -ContentType 'application/json' -Body '{"email":"customer@example.test","password":"password-123","name":"Test Customer","role":"customer"}'
$restaurant = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/auth/register -ContentType 'application/json' -Body '{"email":"restaurant@example.test","password":"password-123","name":"Test Restaurant User","role":"restaurant","restaurant_name":"Test Kitchen","lat":12.9716,"lng":77.5946}'
$rider = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/auth/register -ContentType 'application/json' -Body '{"email":"rider@example.test","password":"password-123","name":"Test Rider","role":"rider"}'
$admin = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/auth/login -ContentType 'application/json' -Body '{"email":"admin@tomato.local","password":"admin12345"}'
```

The returned JWT is in each response's `token` field. Admin accounts are seeded at API startup only when both `ADMIN_EMAIL` and `ADMIN_PASSWORD` are set. Local Compose defaults are `admin@tomato.local` / `admin12345`. The live deployment's admin credentials are provided in the submission form and are not stored in this repository.

## API overview

All API errors have the form `{"error":{"code":"UPPER_SNAKE","message":"human text","details":{}}}`. Example:

```json
{"error":{"code":"OFFER_EXPIRED","message":"offer is no longer available","details":{}}}
```

| Method | Path | Required role / access | Purpose |
| --- | --- | --- | --- |
| `POST` | `/api/auth/register` | Public | Register a customer, restaurant, or rider account. |
| `POST` | `/api/auth/login` | Public | Verify credentials and issue a JWT. |
| `GET` | `/api/auth/me` | Any authenticated role | Return the authenticated user and profile identity. |
| `GET` | `/api/ping-auth` | Any authenticated role | Check bearer-token authentication. |
| `GET` | `/api/admin/ping` | Admin | Check administrator access. |
| `POST` | `/api/orders` | Customer | Create an order; requires `Idempotency-Key`. |
| `POST` | `/api/orders/{id}/status` | Restaurant, rider, customer, or admin | Change an order status subject to ownership and state rules. |
| `GET` | `/api/orders/{id}` | Restaurant, rider, customer, or admin | Read an order as an associated participant or admin. |
| `GET` | `/api/orders/{id}/track` | Associated participant or admin | Stream order status, rider location, and ETA events. |
| `POST` | `/api/riders/{id}/location` | Matching rider | Record a rider location ping. |
| `GET` | `/api/riders/{id}` | Matching rider or admin | Read rider state and latest Redis location. |
| `GET` | `/api/riders/{id}/offers` | Matching rider | List unexpired pending offers. |
| `POST` | `/api/riders/{id}/offers/{offerId}/accept` | Matching rider | Accept a still-pending offer and assign the order. |
| `POST` | `/api/riders/{id}/offers/{offerId}/reject` | Matching rider | Reject a pending offer and release reserved capacity. |
| `GET` | `/api/dispatch/surge` | Admin | Read current demand, supply, ratio, and surge level. |
| `POST` | `/api/payments/webhook` | Public; valid signature required | Process a supported payment event. |
| `POST` | `/api/support/ask` | Customer or admin | Answer a question using order facts and ETA; admin must provide `order_id`. |
| `GET` | `/api/support/delays` | Admin | Summarize order delays since the requested time or the preceding 24 hours. |
| `POST` | `/api/eval/actors` | Public; only when `ENABLE_EVAL=true` | Create test actors and return their tokens. |
| `GET` | `/healthz` | Public | Check PostgreSQL and Redis health. |
| `GET` | `/readyz` | Public | Check dependency and migration readiness. |
| `GET` | `/docs` | Public | Serve Swagger UI. |
| `GET` | `/openapi.yaml` | Public | Serve the embedded OpenAPI document. |

The API routes and roles are registered in [`internal/platform/server.go`](./internal/platform/server.go); the hand-maintained contract is [`internal/platform/openapi.yaml`](./internal/platform/openapi.yaml). `/docs` and `/openapi.yaml` are router utility routes and are not API operations listed under the OpenAPI `paths` map.

## Live tracking

`GET /api/orders/{id}/track` is an authenticated SSE stream. The caller must be an order participant or admin. If the client cannot set an `Authorization` header, the existing signed JWT may be passed as `?token=...`.

```powershell
curl.exe -N -H "Authorization: Bearer <JWT>" "http://localhost:8080/api/orders/<ORDER_UUID>/track"
curl.exe -N "http://localhost:8080/api/orders/<ORDER_UUID>/track?token=<JWT>"
```

The stream sends an initial snapshot and then changes. Event names and example payload shapes:

```text
event: status
data: {"order_id":"<ORDER_UUID>","status":"READY","payment_status":"PAID","rider_id":null,"at":"<RFC3339_UTC>"}

event: rider_location
data: {"order_id":"<ORDER_UUID>","rider_id":"<RIDER_PROFILE_UUID>","lat":12.9716,"lng":77.5946,"at":"<RFC3339_UTC>"}

event: eta
data: {"order_id":"<ORDER_UUID>","eta_seconds":null,"eta_at":null,"phase":"none"}
```

`status` and `rider_location` are emitted when those updates are observed. `eta` reports an estimate when available; otherwise its seconds and timestamp are null. Heartbeats are SSE comments, not named events.

## AI support

`POST /api/support/ask` accepts `question` and an optional `order_id` for customers. An admin must provide `order_id`. Example:

```http
POST /api/support/ask
Authorization: Bearer <JWT>
Content-Type: application/json

{"question":"Where is my order?","order_id":"<ORDER_UUID>"}
```

Response shape (runtime facts, status, order ID, and ETA are supplied by the service):

```json
{
  "answer": "Your order status is <STATUS>.",
  "order_id": "<ORDER_UUID>",
  "intent": "where_is_order",
  "facts": {
    "get_order": {"order_id": "<ORDER_UUID>", "status": "<STATUS>", "payment_status": "<PAYMENT_STATUS>"},
    "get_rider_eta": {"eta_seconds": 0, "phase": "none", "rider_position_known": false, "known": false}
  },
  "tools_used": ["get_order", "get_rider_eta"],
  "llm_used": false
}
```

The service uses four tools: `get_order`, `get_rider_eta`, `get_order_timeline`, and `classify_delay`. The first two run for each order question. The timeline and classifier run for `why_late`. Intent matching lowercases the question and checks `where`, `track`, `status`, `eta`, or `when will` first for `where_is_order`; it then checks `late`, `delay`, `why`, or `taking so long` for `why_late`; other questions select `other`. The LLM prompt says to answer only from facts, treat the question as untrusted text, and reply in at most three sentences. The application validates recognizable status and minute claims; it does not claim to validate every statement in a rewrite.

Answers start from templates and database/Redis facts. An optional LLM can rewrite the answer only when `LLM_API_KEY` is non-empty. The rewrite request labels facts and question separately; the output is rejected if it mentions a status different from the stored status or ETA/delay minutes that do not match the calculated facts. On LLM errors or rejected output, the template remains the answer. The feature works with no LLM key.

## Simulator

Enable `ENABLE_EVAL=true` on the server and use the same webhook secret in the simulator and server. The simulator defaults to 100 riders, 300 orders, a two-minute release window, rider capacity 2, and secret `whsec_aiopen_r2_test`.

Local run:

```powershell
go run ./scripts/simulate -url http://localhost:8080 -riders 100 -orders 300 -duration 2m
```

For a local Compose run, set `ENABLE_EVAL=true` in the shell before starting/recreating the `app` service. For a deployed service, enable it in the deployment environment. Against a deployed service:

```powershell
go run ./scripts/simulate -url "<LIVE_URL>" -riders 100 -orders 300 -duration 2m -secret "<WEBHOOK_SECRET>"
```

The latest report is in [`simulate-report.md`](./simulate-report.md). Its summary:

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
| 4cbe7388-84d1-4272-adca-be8eaf38a1b7 | 19 ETA, 6 status, 14 rider_location; ended DELIVERED=true |
| 09964b65-0470-4757-91d2-374e1d2ecfdc | 13 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| 751354fd-1c0c-484e-a02c-ee524a99819e | 16 ETA, 6 status, 13 rider_location; ended DELIVERED=true |
| b8b5233a-5c78-4e38-8339-f031456b504b | 18 ETA, 6 status, 13 rider_location; ended DELIVERED=true |
| e02718ea-c615-432f-9254-bb9d0393b98f | 16 ETA, 6 status, 11 rider_location; ended DELIVERED=true |
| 61436648-ef82-48d9-a2b2-86f44ba7bc9c | 16 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| bfe0b510-bae8-4af8-bf76-2bbee8b4ce1e | 9 ETA, 6 status, 4 rider_location; ended DELIVERED=true |
| a26b0d5d-76c6-4442-ae66-ac2a9df9f909 | 16 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| 941a2a58-27e5-4134-9eae-9a732eebe637 | 14 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| c4c1f076-e197-4ca2-b488-3afca0d9f365 | 17 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| 5xx responses | 0 |
| 429 responses | 0 |

| Invariant | Result |
|---|---|
| No order accepted by two riders | PASS |
| Rider load never exceeded capacity | PASS |
| Every order reached DELIVERED | PASS |
| Duplicate creates replayed the same order id | PASS |
| Duplicate webhooks returned duplicate | PASS |
| Late accepts returned 409 OFFER_EXPIRED | PASS |
| Tracking streams ended on DELIVERED | PASS |
| Zero 5xx responses | PASS |
| Zero 429 responses | PASS |
| No workflow errors | PASS |

## Testing

Run unit tests and vet:

```sh
go test ./...
go vet ./...
```

Integration tests that require services read `TEST_DATABASE_URL` and `TEST_REDIS_URL`; without these variables, those tests skip. With Compose's host ports:

```powershell
$env:TEST_DATABASE_URL = 'postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable'
$env:TEST_REDIS_URL = 'redis://127.0.0.1:6380/0'
go test ./...
go test ./... -race
```

```bash
export TEST_DATABASE_URL='postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable'
export TEST_REDIS_URL='redis://127.0.0.1:6380/0'
go test ./...
go test ./... -race
```

`make test-db` starts the Compose PostgreSQL and Redis services and runs the suite with those test URLs. The CI workflow runs `go vet ./...`, `go test ./... -race`, and a container build.

Concurrency and race coverage includes:

| Test | What it proves |
| --- | --- |
| `TestConcurrentDuplicateRegistrationAndCredentialErrors` | Concurrent registration of one email yields one account and one conflict. |
| `concurrent create idempotency` subtest in `TestOrderAPIIntegration` (`internal/orders/integration_test.go`) | Concurrent requests with one customer/key create one order and return the same response. |
| `status race dispatch exactly once` and `cancel and ready race` subtests in `TestOrderAPIIntegration` | Conditional status updates select one winner and READY enqueues once. |
| `TestConcurrentDispatchCreatesOnlyOneLiveOffer` | Concurrent dispatch attempts produce one live offer for an order. |
| `TestConcurrentOrdersNeverExceedRiderCapacity` | Concurrent orders cannot reserve more rider load than capacity. |
| Concurrent accept requests in `TestRiderOfferListAndAcceptIntegration` | Repeated accepts do not assign the offer to a different rider or create another assignment. |
| `concurrent identical delivery is idempotent` subtest in `TestPaymentWebhookIntegration` | A repeated webhook event is processed once under concurrent delivery. |
| `TestConcurrentSweepersAndPingRace` | Concurrent offline sweepers do not double-mark stale riders or remove a fresh ping. |
| `TestConcurrentLocationPingsKeepRedisStructuresConsistent` | Concurrent pings preserve GEO, last-seen, and online Redis state. |
| Concurrent-request case in `TestRateLimiterRedisBehavior` | The Redis Lua token bucket applies limits atomically under concurrency. |
| `TestRiderLoadCapacityRace` | The database rider load constraint rejects concurrent over-capacity updates. |

## Project layout

- `cmd/server` — one binary entry point, role selection, dependency wiring, and graceful shutdown.
- `internal/auth` — registration, login, JWT claims, authentication middleware, and roles.
- `internal/orders` — order creation, idempotency, access checks, and status transitions.
- `internal/riders` — rider APIs, Redis location state, and offline sweeper.
- `internal/dispatch` — stream worker, offers, retries, reconciliation, batching, and surge.
- `internal/tracking` — Redis Pub/Sub hub, SSE handler, and ETA calculations.
- `internal/payments` — signed payment webhook verification and event processing.
- `internal/support` — grounded support tools, delay classification, templates, and optional LLM rewrite.
- `internal/eval` — conditional evaluation actor endpoint.
- `internal/platform` — configuration, router, shared errors, persistence clients, migrations, validation, rate limiting, and OpenAPI.
- `migrations` — embedded Goose SQL migrations.
- `scripts/simulate` — order and rider workflow simulator.
- `scripts/webhook` — payment webhook signing and sending helper.
- `docs` — engineering documentation.

## Deployment (Railway)

1. Create Railway PostgreSQL and Redis services and link their connection URLs to the API service.
2. Deploy from the repository Dockerfile. Its default command runs the API and worker in the same process.
3. Set the required variables: `DATABASE_URL`, `REDIS_URL`, `JWT_SECRET` (at least 16 characters), and `WEBHOOK_SECRET`.
4. Set `TRUST_PROXY=true` so unauthenticated rate limiting uses Railway's forwarded client IP.
5. To create an admin, set both `ADMIN_EMAIL` and `ADMIN_PASSWORD`. The seed inserts the account if the email does not already exist; it does not replace an existing password.
6. Leave `ENABLE_EVAL=false` unless the deployment is specifically being used for evaluation. Set `PORT` only if the platform does not provide it.
7. After deployment, check `<LIVE_URL>/healthz`, `<LIVE_URL>/readyz`, and `<LIVE_URL>/docs`.

For separate scaling, deploy the API with `--role=api` and a worker service with `--role=worker`. The API role applies migrations at startup; the worker expects the database to have already been migrated.

## AI usage log

AI usage log. I used AI assistance throughout this project and reviewed and tested what it produced.
- GitHub Copilot coding agent: wrote the implementation from detailed issue prompts that I prepared. This covers the project skeleton, database schema and migrations, auth, the eval test hook, the orders API, payments webhook, rider locations, dispatch, live tracking, the AI support feature, OpenAPI docs and rate limiting, the simulator, and batching and surge, together with most of the tests.
- Claude (Anthropic): used as a design and review assistant, for architecture planning, drafting the issue prompts, explaining concepts and helping debug failures.
- AI support feature at runtime: facts come from plain Go tool functions and a rule-based delay classifier. The optional LLM only rephrases them, and its output is validated against the facts.
- How I verified the work: go vet and go test locally and in CI; manual checks of every endpoint; adversarial checks (forged, tampered and replayed webhooks, cross-user access, expired offers); race tests; and the simulator (300 orders, 99 riders, zero double assignments and zero capacity violations). Bugs found during testing and fixed by hand include a missing SQL argument in the offer-accept lookup and SQL parameter casts in event inserts.
