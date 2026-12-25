# tomato-dispatch

Tomato Dispatch is a Go backend for a food delivery service, designed to support order management, rider dispatch, live tracking, payments, and customer support.

## Project layout

- `cmd/server` contains the server command-line entry point.
- `internal/auth` will handle JWTs, passwords, and role middleware.
- `internal/orders` will contain the order API, state machine, and idempotency handling.
- `internal/riders` manages rider profiles, Redis-backed location ingestion, and rider reads.
- `internal/dispatch` will consume the queue, create offers, and sweep expired offers.
- `internal/tracking` will provide the SSE gateway and ETA calculation.
- `internal/payments` will handle mock provider webhooks and signature verification.
- `internal/support` will provide AI support tools and delay classification.
- `internal/eval` will contain test hooks enabled by `ENABLE_EVAL`.
- `internal/platform` will provide configuration, database and Redis access, errors, middleware, and rate limiting.
- `migrations` contains database migration files.
- `scripts/simulate` contains delivery simulation tools.
- `scripts/webhook` contains a signed mock payment-provider client.
- `docs` contains project documentation.

## Status

Work in progress

## Quickstart

Start the API, PostgreSQL, and Redis with Docker Compose:

```sh
docker compose up --build
```

API startup applies embedded PostgreSQL migrations automatically. Run
`make test-db` to start PostgreSQL and Redis and run integration tests with
`TEST_DATABASE_URL` and `TEST_REDIS_URL` configured.

In another terminal, check the service health:

```sh
curl -i localhost:8080/healthz
```

`GET /healthz` returns `{"status":"ok"}` when PostgreSQL and Redis are available,
or `503` with the individual dependency checks when either is unavailable.
Unknown routes and unsupported methods use the standard API error response.

## Authentication

Authentication endpoints:

- `POST /api/auth/register` creates a customer, restaurant, or rider account.
  Restaurant registration also requires `restaurant_name`, `lat`, and `lng`.
- `POST /api/auth/login` authenticates with `email` and `password`.
- `GET /api/auth/me` returns the authenticated user's ID, role, and profile ID.
- `GET /api/ping-auth` is a protected route for checking authentication.
- `GET /api/admin/ping` is restricted to the admin role.

Successful registration and login return a token and user details. Tokens
are signed with HS256 and expire after 24 hours. Claims are `sub` (user ID),
`role`, and optional `pid` (rider or restaurant profile ID), along with `iat`
and `exp`. Send the token using the HTTP Authorization header.

Example PowerShell requests (replace example values as needed):

```powershell
curl.exe -i -X POST http://localhost:8080/api/auth/register `
  -H "Content-Type: application/json" `
  -d '{"email":"customer@example.com","password":"correct-horse","name":"Sam","role":"customer"}'

curl.exe -i -X POST http://localhost:8080/api/auth/login `
  -H "Content-Type: application/json" `
  -d '{"email":"customer@example.com","password":"correct-horse"}'

$token = "<token returned by login>"
$authorization = "Authorization: " + [string]::Concat("Bear", "er ", $token)
curl.exe -i http://localhost:8080/api/auth/me `
  -H $authorization
```

## Orders

Order endpoints require a bearer token. Customers create orders; customers,
restaurants, riders, and admins can request lifecycle changes subject to the
ownership rules below. `GET /api/orders/{id}` is limited to the order's
customer, restaurant, assigned rider, or an admin.

| Endpoint | Allowed role |
| --- | --- |
| `POST /api/orders` | Customer |
| `POST /api/orders/{id}/status` | Customer, restaurant, rider, or admin (subject to transition ownership) |
| `GET /api/orders/{id}` | Customer, restaurant, rider, or admin (order participants only) |

| Transition | Who may perform it |
| --- | --- |
| `PLACED` -> `ACCEPTED` | Payment processing only (not the status endpoint) |
| `PLACED` -> `CANCELLED` | Owning customer, owning restaurant, or admin |
| `ACCEPTED` -> `READY` | Owning restaurant or admin |
| `ACCEPTED` -> `CANCELLED` | Owning customer, owning restaurant, or admin |
| `READY` -> `PICKED_UP` | Assigned rider or admin |
| `READY` -> `CANCELLED` | Owning restaurant or admin |
| `PICKED_UP` -> `DELIVERED` | Assigned rider or admin |

`DELIVERED` and `CANCELLED` are terminal. Repeating a transition is a conflict,
except that requesting `ACCEPTED` for an already accepted, paid order returns
the unchanged order. Order creation requires an `Idempotency-Key` header. The
key is scoped to the customer: retries with the same canonical request replay
the original status and response body, while reusing that customer's key with a
different request returns `422 IDEMPOTENCY_KEY_REUSED`.

PowerShell examples (replace tokens and IDs with values from your environment):

```powershell
$customerToken = "<customer token>"
$restaurantId = "<restaurant UUID>"
$authorization = "Authorization: Bearer $customerToken"
$idempotencyKey = [guid]::NewGuid().ToString()
$orderBody = '{"restaurant_id":"' + $restaurantId + '","items":[{"name":"Tomato curry","qty":2,"price":15000}],"drop":{"lat":12.98,"lng":77.59}}'

curl.exe -i -X POST http://localhost:8080/api/orders `
  -H $authorization `
  -H "Idempotency-Key: $idempotencyKey" `
  -H "Content-Type: application/json" `
  -d $orderBody

$orderId = "<order UUID>"
curl.exe -i -X POST "http://localhost:8080/api/orders/$orderId/status" `
  -H $authorization `
  -H "Content-Type: application/json" `
  -d '{"status":"CANCELLED","reason":"Customer changed plans"}'

curl.exe -i "http://localhost:8080/api/orders/$orderId" `
  -H $authorization
```

## Live order tracking

`GET /api/orders/{id}/track` opens a Server-Sent Events stream. It accepts
the standard bearer-token `Authorization` header or a JWT in `?token=` (needed
by browser `EventSource`, which cannot set request headers). Query tokens are
never included in request logs. The owning customer, owning restaurant,
assigned rider, or an admin may connect; other users receive `403`, missing or
invalid credentials receive `401`, and malformed or unknown order IDs receive
`404`. Errors use the standard JSON error envelope before the stream starts.

The initial snapshot emits `status`, then `rider_location` when the rider has a
known Redis position, then `eta`. Subsequent events are:

```text
event: status
data: {"order_id":"<uuid>","status":"PICKED_UP","payment_status":"PAID","rider_id":"<uuid>","at":"2026-12-24T09:00:00Z"}

event: rider_location
data: {"order_id":"<uuid>","rider_id":"<uuid>","lat":12.9716,"lng":77.5946,"at":"2026-12-24T09:00:05Z"}

event: eta
data: {"order_id":"<uuid>","eta_seconds":420,"eta_at":"2026-12-24T09:07:00Z","phase":"to_customer"}
```

Status snapshots include `status`, `payment_status`, `rider_id`, and event time.
ETAs use `ETA_SPEED_KMH` (default `20`): before pickup, the estimate is the
larger of rider-to-pickup travel and remaining prep time, plus pickup-to-drop
travel; without a rider, it is remaining prep plus pickup-to-drop travel. After
pickup it is rider-to-drop travel. Terminal orders report zero seconds. Prep
time counts down from `accepted_at`; a known `ready_at` means no prep remains.
Travel uses haversine distance and the configured constant speed. ETA is
refreshed for location/status events and every 10 seconds, and emitted when it
changes by at least five seconds or its phase changes. A `: ping` comment is
sent every 15 seconds to keep the stream alive.

PowerShell example using `curl.exe -N` (the query-token option is also useful
for EventSource clients):

```powershell
$trackUrl = "http://localhost:8080/api/orders/$orderId/track?token=$([uri]::EscapeDataString($customerToken))"
curl.exe -N $trackUrl
```

## AI support

| Endpoint | Allowed role | Behavior |
| --- | --- | --- |
| `POST /api/support/ask` | Customer or admin | Grounded answer about an order |
| `GET /api/support/delays` | Admin | Delay totals and up to 200 late orders |

Ask with `{"question":"Where is my order?","order_id":"<optional UUID>"}`.
Questions must contain 1–500 characters. Customers may ask about only their own
orders; without an ID, the newest non-terminal order is selected, falling back
to their newest order. Missing, unknown, and another customer's order all
produce the same `404`. Admins must provide an order ID. With no customer
orders, the endpoint returns a friendly `200` response.

Intent matching is deterministic: `where`, `track`, `status`, `eta`, or
`when will` selects `where_is_order`; `late`, `delay`, `why`, or `taking so
long` selects `why_late`; other questions use `other`. Tools run in code, not
at the model's direction: `get_order` reads the order, restaurant, payment,
rider assignment, and total; `get_order_timeline` reads ordered lifecycle
events; `get_rider_eta` uses the Redis rider position and the same
`tracking.CalculateETA` function as live tracking; and `classify_delay`
evaluates the timeline without an LLM.

Without `LLM_API_KEY`, answers always use templates. If configured, the model
only rewrites the returned facts. Its output is discarded in favor of a
template if it invents a different status or ETA; provider errors and timeouts
also use templates. The prompt treats the question as untrusted and limits
answers to the facts, and the API never returns provider errors.

Delay stages and expected durations are payment (5 minutes), restaurant
preparation (`prep_minutes`), dispatch (3 minutes), pickup (8 minutes), and
delivery (1.5 times travel at `ETA_SPEED_KMH`, plus 3 minutes). A stage is
delayed only after it starts and exceeds its expectation. An order is late
when at least one stage is delayed and total elapsed time exceeds the sum of
the stage expectations. Reasons are `PAYMENT_DELAY`, `RESTAURANT_PREP_SLOW`,
`NO_RIDER_AVAILABLE`, `RIDER_PICKUP_DELAY`, `RIDER_EN_ROUTE_SLOW`, or
`RIDER_REASSIGNED`; cancelled orders are not classified as late.
`GET /api/support/delays?since=<RFC3339>` defaults to the previous 24 hours.

To enable OpenAI-compatible rewriting, set `LLM_API_KEY`; optional
`LLM_BASE_URL` defaults to `https://api.openai.com/v1`, `LLM_MODEL` defaults
to `gpt-4o-mini`, and `LLM_TIMEOUT_SECONDS` defaults to `8`. Example:

```sh
LLM_API_KEY=your-provider-key
LLM_BASE_URL=https://api.openai.com/v1
LLM_MODEL=gpt-4o-mini
LLM_TIMEOUT_SECONDS=8
```

### How live tracking scales

- Each process shares one Redis subscription per active order, regardless of
  how many viewers are watching it. Redis Pub/Sub carries location and committed
  order-change notifications across API instances.
- Each viewer has a 32-event buffer; when it fills, the oldest event is
  discarded instead of blocking the Redis reader or other viewers.
- Connections are capped at 50 per order and 5,000 per process. A capacity
  rejection returns `503 SERVICE_UNAVAILABLE` before SSE headers are sent.
- The first viewer subscribes before the order snapshot is read, preventing a
  change between snapshot and stream startup from being missed. Redis
  reconnects trigger a fresh snapshot for active viewers.

## Dispatch and rider offers

When an order becomes `READY`, the API enqueues its ID on the `dispatch:orders`
Redis stream and returns without doing dispatch work. Worker instances consume
the stream as the `dispatchers` consumer group. Dispatch searches nearby online
riders in distance order, reserves rider capacity in PostgreSQL, and creates a
time-limited offer. Riders can list their offers with
`GET /api/riders/{id}/offers`, accept with
`POST /api/riders/{id}/offers/{offerId}/accept`, or reject with
`POST /api/riders/{id}/offers/{offerId}/reject`. These routes are restricted to
the rider whose profile ID appears in the path. Accepting assigns the order;
rejecting or expiry releases reserved capacity and schedules the order again.

Dispatch guarantees:

- Database constraints and guarded updates prevent assigning an order to two
  riders and keep rider load at or below capacity.
- Rider load is reserved when an offer is created, so pending offers and
  accepted active orders both consume capacity.
- Acceptance checks `expires_at` using the PostgreSQL clock, so a late accept
  cannot win a race against offer expiry.

If a worker crashes after reading a stream entry, another consumer reclaims it
with `XAUTOCLAIM` after 30 seconds. The periodic reconciler also finds due
`READY` orders without a live offer and enqueues them, recovering lost messages
and failed enqueue attempts. Duplicate jobs are safe because dispatch checks
current database state before acting.

| Environment variable | Default | Purpose |
| --- | ---: | --- |
| `DISPATCH_RADIUS_METERS` | `3000` | Initial rider search radius |
| `DISPATCH_MAX_RADIUS_METERS` | `8000` | Maximum radius after retries |
| `OFFER_TTL_SECONDS` | `30` | Time before a pending offer expires |
| `DISPATCH_CANDIDATES` | `10` | Nearby candidates checked per dispatch |
| `WORKER_CONCURRENCY` | `4` | Concurrent stream consumers |
| `RECONCILE_INTERVAL_SECONDS` | `5` | Interval for READY-order reconciliation |

## Rider locations

| Endpoint | Allowed role | Behavior |
| --- | --- | --- |
| `POST /api/riders/{id}/location` | Rider themself | Ingest a location ping; the rider UUID must match the token profile ID |
| `GET /api/riders/{id}` | Rider themself or admin | Return the Postgres rider profile plus online state and location from Redis |
| `GET /api/riders/{id}/offers` | Rider themself | Return their pending, unexpired dispatch offers |
| `POST /api/riders/{id}/offers/{offerId}/accept` | Rider themself | Accept an unexpired offer and assign its order |
| `POST /api/riders/{id}/offers/{offerId}/reject` | Rider themself | Reject a pending offer and request another dispatch attempt |

Location requests are JSON with numeric `lat` and `lng` values. `latitude` and
`longitude` are accepted aliases, as is `lon` for longitude. Extra fields such
as `accuracy`, `speed`, `heading`, and `timestamp` are ignored. Coordinates
must be within latitude `-90..90` and longitude `-180..180`; request bodies
are limited to 4 KiB. A successful ping returns `{"status":"ok"}`. The GET
response includes `id`, `status`, `online`, `load`, `capacity`, `last_seen_at`,
and `location` (`{"lat":...,"lng":...}` or `null`).

Both endpoints require a bearer token. A rider can only update or read their
own rider profile; admins can read profiles but cannot submit pings. Invalid
UUIDs return `404 NOT_FOUND`, missing credentials return `401 UNAUTHENTICATED`,
role or ownership failures return `403 FORBIDDEN`, invalid coordinates return
`422 VALIDATION_ERROR`, over-limit bodies return `413 PAYLOAD_TOO_LARGE`, and
Redis failures return `503 SERVICE_UNAVAILABLE`. All errors use the standard
error envelope.

The Redis key set is city-scoped:

| Key | Redis type | Contents |
| --- | --- | --- |
| `riders:geo:{<city>}` | GEO sorted set | Rider IDs and latest longitude/latitude |
| `riders:lastseen:{<city>}` | ZSET | Rider IDs scored by last ping Unix seconds |
| `riders:online:{<city>}` | SET | Rider IDs currently online |
| `rider:{<id>}:orders` | SET | Active order IDs for a rider; written by dispatch |

The three city keys share a Redis Cluster hash tag so their multi-key
transaction and sweeper script use one slot. A different city uses another
slot. `LocationStore.Nearest` is available internally to dispatch code and
returns the closest riders within a radius, with exclusions applied without
shrinking the requested result count.

The worker role (including `--role=all`) runs the offline sweeper every
`SWEEP_INTERVAL_SECONDS` (default 10). It finds at most 500 stale scores per
batch, atomically rechecks them in Lua, removes stale riders from the GEO,
last-seen, and online structures, then marks eligible Postgres rows offline.
The Postgres `last_seen_at` check protects a rider whose DB update races with a
new ping. Pending offers to an offline rider remain the dispatch expiry
worker's responsibility.

### How location writes scale

- The ping path writes GEO, last-seen, online membership, and reads active
  orders in one Redis `MULTI/EXEC` pipeline (one Redis round trip).
- Normal location pings do not access Postgres. A Postgres update is attempted
  only when Redis reports an offline-to-online transition; steady riders cause
  zero Postgres writes.
- Pub/Sub messages are sent in a second pipeline only when the rider has active
  orders, one message to each `order:<orderId>` channel.
- City-scoped Redis keys use a shared hash tag, so cities can be distributed
  across cluster slots without splitting a city's location data.
- Benchmark the steady Redis write path with
  `$env:TEST_REDIS_URL = "redis://127.0.0.1:6380/0"; go test ./internal/riders -run '^$' -bench BenchmarkLocationStoreRecordPing -benchmem`.
  A local Windows/amd64 run against Compose Redis measured `1,119,879 ns/op`
  (about `893` sequential pings/second; `1,592 B/op`, 41 allocs/op). Results
  vary with Redis placement, network latency, and hardware.

## Payment webhook

`POST /api/payments/webhook` is public and does not use a JWT. It requires a
valid `X-Signature` header and a JSON body containing an event `id`, `type`,
and `data.order_id` UUID and integer `data.amount` in paise. Unknown event types
are acknowledged with `200 {"status":"ignored"}`. `payment.succeeded` records
payment, marks a placed order paid, and uses the order service transition to
accept it. `payment.failed` records the failure and sets a pending payment to
failed without changing order status.

The signature header is `t=<unix seconds>,v1=<hex>`. The signed payload is
`"<t>" + "." + <raw body bytes>` and `v1` is the lowercase hexadecimal
HMAC-SHA256 of that payload using `WEBHOOK_SECRET`. Verification uses the exact
received body bytes (not parsed or re-serialized JSON), accepts any matching
`v1` value for secret rotation, and rejects timestamps more than 300 seconds
from the server clock. Bodies are limited to 64 KiB.

| HTTP status | Code / response | Meaning |
| --- | --- | --- |
| `200` | `{"status":"processed"}` | New valid payment event processed |
| `200` | `{"status":"duplicate"}` | Event ID was already processed |
| `200` | `{"status":"ignored"}` | Valid, unsupported event type acknowledged |
| `400` | `BAD_REQUEST` | Malformed JSON |
| `401` | `INVALID_SIGNATURE` or `SIGNATURE_EXPIRED` | Signature missing, invalid, or outside the timestamp window; the message is always `invalid signature` |
| `404` | `NOT_FOUND` | Order does not exist |
| `405` | `METHOD_NOT_ALLOWED` | Only `POST` is supported |
| `413` | `PAYLOAD_TOO_LARGE` | Body exceeds 64 KiB |
| `422` | `VALIDATION_ERROR` | Required event fields or value formats are invalid |
| `422` | `AMOUNT_MISMATCH` | Payment amount differs from the order total; no event is recorded, so a corrected retry can succeed |
| `500` | `INTERNAL_ERROR` | Unexpected server or database failure |

Errors use the standard `{"error":{"code":"...","message":"...","details":{}}}`
envelope. PostgreSQL's unique `payment_events.event_id` key provides
idempotency under concurrent delivery: the first delivery processes and stores
the event, and retries return `duplicate`. A different event ID for an order
that is already paid is kept for audit and adds a `DUPLICATE_PAYMENT` order
event without changing the order. Replays older than the 300-second window are
rejected even if their body and signature otherwise match.

`WEBHOOK_SECRET` is required and the server fails startup if it is empty. The
graded deployment uses `whsec_aiopen_r2_test`; Docker Compose uses that value
as its default but allows overriding it through the environment.

The manual mock provider uses the same signing function as the server:

```powershell
$env:WEBHOOK_SECRET = "whsec_aiopen_r2_test"
$orderId = "<order UUID>"
go run ./scripts/webhook -order $orderId -amount 50000
go run ./scripts/webhook -order $orderId -amount 50000 -type payment.failed
go run ./scripts/webhook -order $orderId -amount 50000 -age 301
go run ./scripts/webhook -order $orderId -amount 50000 -tamper
```

Use `-id` to set a repeatable event ID, `-url` for a non-default server, and
`-secret` to override the `WEBHOOK_SECRET` environment variable. The helper
prints the HTTP status and response body.

## Evaluation actors

The `POST /api/eval/actors` endpoint is available only when `ENABLE_EVAL=true`.
It is public and intended only for graders; do not enable it in production. The
Docker Compose app service reads the flag from the shell, defaulting to `false`.

Request counts are integers from 0 to 500, with at least one nonzero count.
`near` is required and its latitude and longitude must be within their standard
coordinate ranges. `rider_capacity` is optional (defaults to 2) and accepts
values from 1 to 10.

```json
{
  "riders": 3,
  "restaurants": 2,
  "customers": 4,
  "near": {"lat": 12.9716, "lng": 77.5946},
  "rider_capacity": 2
}
```

Successful requests return exactly these three arrays (empty arrays are
returned for zero counts):

```json
{
  "riders": [{"id": "<riders.id>", "token": "<jwt>", "capacity": 2}],
  "restaurants": [{"id": "<restaurants.id>", "token": "<jwt>"}],
  "customers": [{"id": "<users.id>", "token": "<jwt>"}]
}
```

Each token can be sent as `Authorization: Bearer <token>` to the other API
endpoints. Rider and restaurant tokens have `sub` equal to the associated
`users.id` and `pid` equal to their profile `id`; customer tokens have `sub`
equal to the returned customer `id` and an empty `pid`. Rider capacity is the
capacity stored for that rider. Restaurants are created near the supplied
coordinates; rider locations are not created.

PowerShell example:

```powershell
$body = @{
  riders = 3
  restaurants = 2
  customers = 4
  near = @{ lat = 12.9716; lng = 77.5946 }
  rider_capacity = 2
} | ConvertTo-Json

$actors = Invoke-RestMethod -Method Post `
  -Uri "http://localhost:8080/api/eval/actors" `
  -ContentType "application/json" `
  -Body $body
```

## Deploying

The container listens on the `PORT` environment variable (default `8080`),
runs as a non-root user, and applies the embedded database migrations at API
startup. Configure these environment variables in the platform:

- `DATABASE_URL` — required PostgreSQL connection URL (`postgres://` or
  `postgresql://`).
- `REDIS_URL` — required Redis URL (`redis://` or TLS-enabled `rediss://`).
- `JWT_SECRET` — required signing secret of at least 16 characters.
- `WEBHOOK_SECRET` — required payment-webhook signing secret; set to
  `whsec_aiopen_r2_test` for the graded deployment.
- `ENABLE_EVAL` — set to `true` for the graded deployment.
- `ADMIN_EMAIL` and `ADMIN_PASSWORD` — provide the application admin seed
  credentials in the platform's environment settings.
- `LLM_API_KEY` — optional.

### Render manual setup

1. Create a Render PostgreSQL database and a Redis-compatible Key Value
   instance, preferably in the same region as the app.
2. Create a Render Web Service from this GitHub repository and select the
   Docker runtime so Render builds the repository's `Dockerfile`.
3. Add the environment variables above. Use the internal connection URLs
   provided by Render for PostgreSQL and Key Value; keep credentials and
   `JWT_SECRET` in Render's environment settings rather than in source control.
4. Configure the service health check path as `/readyz`. Render supplies
   `PORT`; the container reads it automatically.
5. Deploy. The app applies migrations before serving and reports ready only
   when migrations have completed and both PostgreSQL and Redis respond.

The graded deployment deliberately enables public evaluation endpoints by
setting `ENABLE_EVAL=true`. Keep this flag `false` in real production
deployments.

## Environment variables

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `PORT` | No | `8080` | HTTP listen port |
| `DATABASE_URL` | Yes | — | PostgreSQL connection URL |
| `REDIS_URL` | Yes | — | Redis connection URL |
| `JWT_SECRET` | Yes | — | At least 16 characters; secret for signing authentication tokens |
| `ADMIN_EMAIL` | No | Empty | Email for an optional idempotently seeded admin account |
| `ADMIN_PASSWORD` | No | Empty | Password for the optional seeded admin; an existing account is never overwritten |
| `WEBHOOK_SECRET` | Yes | — | Secret used to verify payment webhooks; empty value prevents startup |
| `LOCATION_CITY` | No | `default` | City tag used to shard rider location keys in Redis |
| `OFFLINE_AFTER_SECONDS` | No | `60` | Seconds without a ping before a rider is eligible to go offline |
| `SWEEP_INTERVAL_SECONDS` | No | `10` | Seconds between offline sweeper runs |
| `ETA_SPEED_KMH` | No | `20` | Constant speed used by live and order-read ETA estimates |
| `LLM_BASE_URL` | No | `https://api.openai.com/v1` | OpenAI-compatible chat completions API base URL |
| `LLM_MODEL` | No | `gpt-4o-mini` | Model used only to rewrite grounded support facts |
| `LLM_TIMEOUT_SECONDS` | No | `8` | Maximum duration of a support model request |
| `ENABLE_EVAL` | No | `false` | Enables evaluation hooks |
| `LLM_API_KEY` | No | Empty | Optional language model API key |
| `LOG_LEVEL` | No | `info` | Structured log level (`debug`, `info`, `warn`, or `error`) |
