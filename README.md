# tomato-dispatch

Tomato Dispatch is a Go backend for a food delivery service, designed to support order management, rider dispatch, live tracking, payments, and customer support.

## Project layout

- `cmd/server` contains the server command-line entry point.
- `internal/auth` will handle JWTs, passwords, and role middleware.
- `internal/orders` will contain the order API, state machine, and idempotency handling.
- `internal/riders` will manage rider profiles, location ingestion, and offers endpoints.
- `internal/dispatch` will consume the queue, create offers, and sweep expired offers.
- `internal/tracking` will provide the SSE gateway and ETA calculation.
- `internal/payments` will handle mock provider webhooks and signature verification.
- `internal/support` will provide AI support tools and delay classification.
- `internal/eval` will contain test hooks enabled by `ENABLE_EVAL`.
- `internal/platform` will provide configuration, database and Redis access, errors, middleware, and rate limiting.
- `migrations` contains database migration files.
- `scripts/simulate` contains delivery simulation tools.
- `docs` contains project documentation.

## Status

Work in progress

## Quickstart

Start the API, PostgreSQL, and Redis with Docker Compose:

```sh
docker compose up --build
```

API startup applies embedded PostgreSQL migrations automatically. For integration
tests that need PostgreSQL, run `make test-db`; it starts only the database and
runs the test suite with `TEST_DATABASE_URL` set.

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
- `WEBHOOK_SECRET` — set to `whsec_aiopen_r2_test` for the graded deployment.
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
| `WEBHOOK_SECRET` | No | Empty | Secret used to verify payment webhooks |
| `ENABLE_EVAL` | No | `false` | Enables evaluation hooks |
| `LLM_API_KEY` | No | Empty | Optional language model API key |
| `LOG_LEVEL` | No | `info` | Structured log level (`debug`, `info`, `warn`, or `error`) |
