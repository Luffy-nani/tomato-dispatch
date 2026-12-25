# Tomato Dispatch

## Overview

Tomato Dispatch is a Go backend and HTTP API for food ordering, restaurant status updates, rider dispatch, live tracking, payments, and support. PostgreSQL is the source of truth for users, orders, payments, offers, and state transitions. Redis holds rider location and online state, the dispatch work stream, and tracking Pub/Sub. Run the single server binary as an API, worker, or both.

## Architecture

```mermaid
flowchart LR
    Clients[Customers, restaurants, riders] --> API[Go API / chi]
    API --> PG[(PostgreSQL)]
    API --> Redis[(Redis: Streams, GEO, Pub/Sub)]
    Redis --> Workers[Dispatch and maintenance workers]
    Workers --> PG
    Workers --> Redis
    Redis --> SSE[Tracking subscriber / SSE]
    SSE --> Clients
```

HTTP handlers validate and authorize requests, persist business state in PostgreSQL, and enqueue dispatch work. The dispatch worker consumes Redis Streams, finds nearby riders from Redis GEO data, and creates offers in PostgreSQL. Tracking changes are published through Redis Pub/Sub and streamed to authorized clients as server-sent events.

## Quickstart

Requirements: Go 1.25 (see `go.mod`), Docker Compose, PostgreSQL, and Redis.

```sh
docker compose up -d postgres redis
export DATABASE_URL='postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable'
export REDIS_URL='redis://127.0.0.1:6380/0'
export JWT_SECRET='replace-with-at-least-16-characters'
export WEBHOOK_SECRET='replace-with-a-private-webhook-secret'
go run ./cmd/server --role=all
```

The API listens on port `8080` by default. `--role=api` runs only the API and `--role=worker` runs only workers. Database migrations run at API startup. Visit `/docs` for interactive API documentation or `/openapi.yaml` for the raw specification.

## Dispatch assignment

Dispatch can prefer a rider already carrying a nearby order when pickup and drop locations fit the configured batch distances. This is a ranking preference only: the same database load reservation and one-live-offer-per-order unique index continue to decide whether an offer can be created. A batched offer includes `"batched":true` in the rider offer list and records a `BATCH_OFFER` order event.

The worker monitors ready unassigned demand against online rider capacity every five seconds. When demand exceeds the configured threshold, surge widens the search radius (still capped by `DISPATCH_MAX_RADIUS_METERS`) and dispatches the longest-waiting ready orders first. Surge does not change order totals, delivery fees, or payment amounts because the payment webhook verifies the amount against the order total. Offer TTL and the database concurrency safeguards are unchanged. Admins can inspect the current level at `GET /api/dispatch/surge`.

## Environment variables

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port. |
| `DATABASE_URL` | Required | PostgreSQL connection URL. |
| `REDIS_URL` | Required | Redis connection URL. |
| `JWT_SECRET` | Required | JWT signing key; must contain at least 16 characters. |
| `WEBHOOK_SECRET` | Required | HMAC secret for payment webhook verification. |
| `ADMIN_EMAIL` | Empty | Optional email for the seeded administrator. |
| `ADMIN_PASSWORD` | Empty | Optional administrator password; when provided it must be 8–72 characters. |
| `LOCATION_CITY` | `default` | City namespace used in Redis rider location keys. |
| `OFFLINE_AFTER_SECONDS` | `60` | Time without a ping before a rider is marked offline. |
| `SWEEP_INTERVAL_SECONDS` | `10` | Rider-offline sweep interval. |
| `DISPATCH_RADIUS_METERS` | `3000` | Initial rider search radius. |
| `DISPATCH_MAX_RADIUS_METERS` | `8000` | Maximum expanded search radius. |
| `BATCHING_ENABLED` | `true` | Prefer riders with a compatible active order when ranking dispatch candidates. |
| `BATCH_MAX_PICKUP_KM` | `1.5` | Maximum distance between pickups for a batch candidate. |
| `BATCH_MAX_DROP_KM` | `3` | Maximum distance between drops for a batch candidate. |
| `SURGE_ENABLED` | `true` | Enables demand-aware radius and dispatch-priority adjustments. |
| `SURGE_THRESHOLD` | `1.5` | Demand-to-available-rider ratio above which surge begins. |
| `SURGE_MAX_MULTIPLIER` | `2.0` | Maximum surge multiplier applied to dispatch radius. |
| `OFFER_TTL_SECONDS` | `30` | Lifetime of a rider offer. |
| `DISPATCH_CANDIDATES` | `10` | Maximum nearby riders checked for an order. |
| `WORKER_CONCURRENCY` | `4` | Redis Stream dispatch consumers. |
| `RECONCILE_INTERVAL_SECONDS` | `5` | Dispatch reconciliation interval. |
| `ETA_SPEED_KMH` | `20` | Constant speed used by ETA estimates. |
| `ENABLE_EVAL` | `false` | Registers the public evaluation actor test hook. |
| `LLM_API_KEY` | Empty | Optional key for an OpenAI-compatible support answer rewrite. |
| `LLM_BASE_URL` | `https://api.openai.com/v1` | OpenAI-compatible API base URL. |
| `LLM_MODEL` | `gpt-4o-mini` | Model used for grounded support answer rewrites. |
| `LLM_TIMEOUT_SECONDS` | `8` | Maximum duration of an LLM request. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |
| `RATE_LIMIT_ENABLED` | `true` | Enables Redis-backed API rate limits. |
| `TRUST_PROXY` | `false` | When true, use the first `X-Forwarded-For` address for unauthenticated identity. Enable this behind Railway's trusted proxy. |
| `RATE_LIMIT_GENERAL_RPS` | `50` | Sustained authenticated request rate per user. |
| `RATE_LIMIT_GENERAL_BURST` | `100` | Authenticated request burst per user. |
| `RATE_LIMIT_LOCATION_RPS` | `5` | Sustained location-ping rate per rider. |
| `RATE_LIMIT_LOCATION_BURST` | `20` | Location-ping burst per rider. |
| `RATE_LIMIT_UNAUTHENTICATED_RPS` | `20` | Sustained registration and login rate per client IP. |
| `RATE_LIMIT_UNAUTHENTICATED_BURST` | `40` | Registration and login burst per client IP. |
| `RATE_LIMIT_SUPPORT_RPS` | `2` | Sustained support-question rate per user. |
| `RATE_LIMIT_SUPPORT_BURST` | `10` | Support-question burst per user. |

`RATE_LIMIT_*_RPS` and `RATE_LIMIT_*_BURST` values must be positive. Rate-limited responses include `Retry-After`, `X-RateLimit-Limit`, and `X-RateLimit-Remaining`. Health, readiness, docs, the payment webhook, evaluation actor creation, and established tracking streams are exempt.

## API summary

| Method | Endpoint | Role / access |
| --- | --- | --- |
| `POST` | `/api/auth/register` | Public; creates customer, restaurant, or rider account. |
| `POST` | `/api/auth/login` | Public. |
| `GET` | `/api/auth/me` | Any authenticated role. |
| `GET` | `/api/ping-auth` | Any authenticated role; auth test hook. |
| `GET` | `/api/admin/ping` | Admin. |
| `POST` | `/api/orders` | Customer; requires `Idempotency-Key`. |
| `POST` | `/api/orders/{id}/status` | Restaurant, rider, customer, or admin; authorization and state rules apply. |
| `GET` | `/api/orders/{id}` | Restaurant, rider, customer, or admin; relationship checked. |
| `GET` | `/api/orders/{id}/track` | Authorized order participant; optional tracking token; SSE. |
| `POST` | `/api/riders/{id}/location` | Matching rider. |
| `GET` | `/api/riders/{id}` | Matching rider or admin. |
| `GET` | `/api/riders/{id}/offers` | Matching rider. |
| `GET` | `/api/dispatch/surge` | Admin; current surge demand, supply, ratio, and level. |
| `POST` | `/api/riders/{id}/offers/{offerId}/accept` | Matching rider. |
| `POST` | `/api/riders/{id}/offers/{offerId}/reject` | Matching rider. |
| `POST` | `/api/payments/webhook` | Public, valid `X-Signature` required. |
| `POST` | `/api/support/ask` | Customer or admin; admin supplies `order_id`. |
| `GET` | `/api/support/delays` | Admin. |
| `POST` | `/api/eval/actors` | Public; only registered when `ENABLE_EVAL=true`. |
| `GET` | `/healthz` | Public. |
| `GET` | `/readyz` | Public. |
| `GET` | `/openapi.yaml` | Public OpenAPI 3.0.3 specification. |
| `GET` | `/docs` | Public Swagger UI. |

All API errors use `{"error":{"code":"UPPER_SNAKE","message":"human text","details":{}}}`. See the embedded OpenAPI document for request and response schemas.

## Test hooks

Enable the actor hook with `ENABLE_EVAL=true`. Its exact request shape is:

```http
POST /api/eval/actors
Content-Type: application/json

{"riders":1,"restaurants":1,"customers":1,"near":{"lat":12.9716,"lng":77.5946},"rider_capacity":2}
```

It returns `riders`, `restaurants`, and `customers` arrays. Rider entries include `id`, `token`, and `capacity`; restaurant and customer entries include `id` and `token`. These issued credentials can be used against the regular API.

Example response shape (the returned IDs and JWT values are generated for each call):

```json
{"riders":[{"id":"<rider-uuid>","token":"<rider-jwt>","capacity":2}],"restaurants":[{"id":"<restaurant-uuid>","token":"<restaurant-jwt>"}],"customers":[{"id":"<customer-uuid>","token":"<customer-jwt>"}]}
```

Use `GET /api/riders/{id}/offers` with the rider token to inspect currently pending offers. The response is `{"offers":[{"offer_id":"<uuid>","order_id":"<uuid>"}]}`.

Payment webhooks require `WEBHOOK_SECRET`. Sign the exact raw body with HMAC-SHA256 over `unix_timestamp + "." + raw_body`; send `X-Signature: t=<unix_timestamp>,v1=<lowercase_hex_digest>`. Timestamps outside five minutes are rejected. The JSON body contains `id`, `type`, and `data` with `order_id` and integer `amount` in paise.

## Running the simulator

Start the server with `ENABLE_EVAL=true` and set `WEBHOOK_SECRET` to the simulator's `-secret` value. In PowerShell, run the local default workload (100 riders, 300 orders, released over two minutes):

```powershell
go run ./scripts/simulate -url http://localhost:8080 -riders 100 -orders 300 -duration 2m
```

For a deployed server, set `-url` to its base URL:

```powershell
go run ./scripts/simulate -url https://tomato.example.com -riders 100 -orders 300 -duration 2m
```

The simulator prints invariant results and writes the same report to `simulate-report.md`.

Example output from a 40-order local run:

The three stuck orders in this run were caused by the existing dispatch expiry worker failing with a PostgreSQL parameter type error. The simulator leaves backend code unchanged and reports the failed invariants.

```text
| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 40 / 37 / 3 |
| Stuck order details | 5dc4a05e-4f4f-414f-8b28-b29999589097 (READY, age 3m9s); 9a98660b-3eaf-4cf6-8625-e291acdb51e7 (READY, age 3m11s); f788fd7d-a0d9-415e-b179-731387b5fb42 (READY, age 3m5s) |
| Riders used | 10 |
| Dispatch latency p50 / p95 / max (s) | 3.34 / 81.69 / 82.24 |
| End-to-end delivery p50 / p95 (s) | 79.62 / 144.72 |
| Accept success rate | 37 / 38 (97.4%) |
| Offers expired | 3 |
| Pings per second achieved | 1.79 |
| Average ETA events per tracked order | 12.80 |
| 70209514-be6d-485b-b982-e1641cbd28dc | 11 ETA, 6 status, 6 rider_location; ended DELIVERED=true |
| 5dc4a05e-4f4f-414f-8b28-b29999589097 | 2 ETA, 3 status, 0 rider_location; ended DELIVERED=false |
| 74766511-7d04-4077-a90e-163c9c0a84ca | 11 ETA, 6 status, 6 rider_location; ended DELIVERED=true |
| 919d71b3-97ac-4793-bf4c-c5bc7cb27fee | 14 ETA, 6 status, 10 rider_location; ended DELIVERED=true |
| 15be3a4d-d855-47db-8196-1cb2f1d1f28e | 13 ETA, 6 status, 8 rider_location; ended DELIVERED=true |
| 7f86ae51-7243-4ff6-9074-acc5fac27492 | 9 ETA, 6 status, 4 rider_location; ended DELIVERED=true |
| 6121d262-5cde-490d-9e22-96e34baa8c7c | 12 ETA, 6 status, 7 rider_location; ended DELIVERED=true |
| df4645b2-0fd5-426e-aad7-e148b5f66aab | 20 ETA, 6 status, 15 rider_location; ended DELIVERED=true |
| d459fb5e-35d0-46a5-977e-099c060fb670 | 19 ETA, 6 status, 14 rider_location; ended DELIVERED=true |
| 687d1251-1207-4fd0-bb54-eff885e1035f | 17 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| 5xx responses | 0 |
| 429 responses | 0 |

| Invariant | Result |
|---|---|
| No order accepted by two riders | PASS |
| Rider load never exceeded capacity | PASS |
| Every order reached DELIVERED | FAIL |
| Duplicate creates replayed the same order id | PASS |
| Duplicate webhooks returned duplicate | PASS |
| Late accepts returned 409 OFFER_EXPIRED | PASS |
| Tracking streams ended on DELIVERED | FAIL |
| Zero 5xx responses | PASS |
| Zero 429 responses | PASS |
| No workflow errors | PASS |
```

## How to run tests

Unit tests and integration tests that require external services can be run with:

```sh
go test ./...
go vet ./...
```

Set `TEST_DATABASE_URL` and `TEST_REDIS_URL` to enable database- and Redis-backed integration coverage. `make test-db` starts local Compose services and sets these variables for the suite. The GitHub Actions workflow also supplies service URLs and runs `go test ./... -race`.

## Deploying on Railway

Create PostgreSQL and Redis services, then configure `DATABASE_URL`, `REDIS_URL`, `JWT_SECRET`, and `WEBHOOK_SECRET` for the application. Start the API with the default command or `--role=api`; use a separate service with `--role=worker` if you want to scale workers independently. Set `TRUST_PROXY=true` when Railway's proxy is the trusted source of forwarded client IPs. Set `ENABLE_EVAL=true` only on the graded deployment and keep it disabled for normal production. Configure `PORT` through the platform and verify `/healthz` and `/readyz` after deployment.

## Design decisions and walkthrough answers

### How we prevent double assignment

The partial unique index `one_live_offer_per_order` permits one pending or accepted offer for an order.
Offer creation reserves rider capacity with a guarded database update.
Accepting an offer updates the offer and assigns the rider with conditional SQL.
Both changes are committed in one database transaction.
Redis Stream jobs can be delivered again, so workers recheck the order and live offers.
The worker acknowledges the job only after dispatch processing succeeds.
The reconciler finds ready, unassigned orders whose dispatch enqueue was missed.

### What happens when a rider accepts after the timeout

The accept statement compares `expires_at` with PostgreSQL's `now()`.
That database clock decides the race with the expiry worker.
An expired pending offer cannot be changed to accepted.
The handler returns HTTP 409 with code `OFFER_EXPIRED`.
The expiry worker releases the old rider's reserved load.
It enqueues the order for another dispatch attempt.
The next eligible rider may receive an offer before the old rider retries.

### How location writes scale

A ping validates the rider and writes location data to Redis rather than PostgreSQL.
One Redis transaction pipeline records GEO position, last-seen time, online membership, and active orders.
PostgreSQL records online status only when the rider transitions from offline.
Location Pub/Sub is published only when the rider has active orders.
Redis key names include the configured city so city data can be partitioned by key.
At 50,000 orders per day the average order arrival rate is about 0.6 per second.
With `N` active riders pinging every five seconds, the location write rate is about `N/5` pings per second.

### Idempotency and the state machine

Order creation requires an idempotency key scoped to the authenticated user.
The server stores a hash of the normalized request and the response in the creation transaction.
Repeating a key with the same request replays the saved response.
Reusing that key for a different request is rejected.
Order status changes must follow the explicitly listed transition table.
Database updates guard the previous status and insert the corresponding event transactionally.
The database, rather than a process-local lock, arbitrates concurrent state changes.

### Webhook security

The signature covers the exact raw request body, not a decoded and re-encoded JSON value.
HMAC-SHA256 signs `timestamp + "." + raw_body` using `WEBHOOK_SECRET`.
The server compares decoded signatures with a constant-time HMAC comparison.
The timestamp must be within five minutes of the server clock.
Every webhook event has a stable ID stored as the `payment_events` primary key.
Concurrent deliveries with the same ID cannot process the payment twice.
Malformed signatures and stale timestamps are rejected before processing event data.

### How AI support never invents a status

Support loads the order and ETA facts from the database and location store.
Delay questions also use stored order events and a deterministic delay classifier.
Without `LLM_API_KEY`, the response is generated entirely from templates.
When configured, the model can only rewrite those grounded facts.
The response validator rejects a rewrite that claims a different order status.
It also rejects ETA or delay minute values that do not match the computed facts.
Rejected rewrites fall back to the original template; the model is not the facts source.

### Known limitations

Redis is a single configured service; this application does not implement Redis cluster management.
Dispatch searches a bounded radius and candidate count, so assignment is not guaranteed when no candidate qualifies.
City key namespaces enable partitioning but are not an automatic multi-city sharding coordinator.
Support's LLM validation checks recognizable status and minute claims, not every possible unsupported sentence.
Payment event IDs deduplicate processed payment event types, while valid unsupported event types return `ignored`.
The public evaluation actor endpoint should only be enabled on the graded deployment.
The location pipeline and limits are configurable, but no production load benchmark is included.
