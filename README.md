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
