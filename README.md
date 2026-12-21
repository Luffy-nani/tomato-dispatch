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
