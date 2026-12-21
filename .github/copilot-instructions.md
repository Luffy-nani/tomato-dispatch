# Project: Tomato food delivery backend (Go)

Scale target: 50,000 orders/day in one city, riders ping location every 5s.
Only the backend and API are graded. There is no frontend.

## Stack (do not substitute)
- Go 1.22+, router: chi, Postgres via pgx/v5 (pool), Redis via go-redis/v9
- Migrations: goose, SQL files in /migrations, embedded and run at startup
- Auth: golang-jwt/v5 + bcrypt. Roles: customer, restaurant, rider, admin
- Validation: go-playground/validator
- Config via environment variables only
- One binary: cmd/server/main.go with flag --role=all|api|worker (default all)

## Layout
cmd/server, internal/{auth,orders,riders,dispatch,tracking,payments,support,eval,platform}, migrations, scripts/simulate

## Rules
- Postgres is the source of truth. Redis holds hot data (locations, queue, timers, pubsub).
- Never do dispatch work inside an HTTP handler. Handlers only enqueue.
- Correctness under concurrency is enforced by the database (unique indexes,
  conditional UPDATE ... WHERE status = ... RETURNING), never by in-memory locks.
- Money is stored as integer paise. IDs are UUIDs. Timestamps are timestamptz in UTC.
- ALL errors use this JSON shape and nothing else:
  {"error":{"code":"UPPER_SNAKE","message":"human text","details":{}}}
  with correct HTTP status codes. Use one shared helper in internal/platform.
- Every new feature must come with tests. Keep functions small, add short comments
  explaining WHY on any concurrency-sensitive code.
- Keep the README updated with any new endpoint or env var.
