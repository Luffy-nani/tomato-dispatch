# Architecture

Live deployment: https://rare-ambition-production-055066e7.up.railway.app (API docs at `/docs`)

## 1. Overview

Tomato Dispatch is a single Go binary with clear internal modules. It handles order placement, payment confirmation, rider location ingestion, dispatch, live tracking and AI support for one city.

- **PostgreSQL is the source of truth.** It holds accounts, orders, offers, payments, rider capacity and dispatch scheduling. Every correctness rule (no double assignment, capacity, idempotency, legal state changes) is enforced there.
- **Redis holds fast, disposable data.** It stores rider positions and online state, the dispatch job stream, rate-limit buckets and tracking notifications. Losing Redis never loses an order.
- **The same binary runs in three roles.** `--role=api` serves HTTP, `--role=worker` runs dispatch and the sweepers, and `--role=all` (the default) does both. Instances keep no business state in memory, so any number of them can run side by side.
- **HTTP handlers never dispatch.** A handler validates, writes to Postgres and, for `READY`, enqueues a job. The worker does candidate selection and offer creation.

## 2. System diagram

```mermaid
flowchart LR
    Clients["Customers, restaurants, riders, admin"] -->|HTTPS| API["Go API (chi router)"]
    Provider["Payment provider"] -->|"signed webhook"| API
    API --> PG[("PostgreSQL")]
    API --> RedisNode[("Redis")]
    subgraph Binary["One binary, roles api and worker"]
        API
        Worker["Dispatch worker"]
        Expiry["Offer expiry sweeper"]
        Recon["Reconciler"]
        Offline["Offline rider sweeper"]
        Surge["Surge monitor"]
        Hub["SSE hub"]
    end
    Worker --> PG
    Expiry --> PG
    Recon --> PG
    Offline --> PG
    RedisNode -->|"Stream dispatch:orders"| Worker
    Recon -->|XADD| RedisNode
    Expiry -->|XADD| RedisNode
    Offline --> RedisNode
    Surge --> RedisNode
    RedisNode -->|"Pub/Sub order channels"| Hub
    Hub -->|SSE| Clients
    API -.->|"optional, rewrites facts only"| LLM["LLM provider"]
```

## 3. Request flows

### 3.1 Order lifecycle

```mermaid
sequenceDiagram
    autonumber
    actor Customer
    actor Restaurant
    actor Rider
    participant API as Go API
    participant PG as PostgreSQL
    participant Provider as Payment provider
    participant Redis as Redis
    participant Worker as Dispatch worker
    participant Hub as SSE hub

    Customer->>API: POST /api/orders with Idempotency-Key
    API->>PG: Store idempotency key, order, items and ORDER_PLACED in one transaction
    PG-->>API: Created order (PLACED, payment PENDING)
    API-->>Customer: 201 order response
    Customer->>Provider: Pay order (outside this service)
    Provider->>API: POST /api/payments/webhook (signed payment.succeeded)
    API->>PG: Deduplicate event, lock order, verify amount, set PAID and ACCEPTED
    API->>Redis: Publish status notification
    Redis-->>Hub: Order channel notification
    Hub-->>Customer: SSE status event
    Restaurant->>API: POST /api/orders/{id}/status (READY)
    API->>PG: Guard status transition and insert STATUS_CHANGED
    API->>Redis: XADD dispatch:orders
    Redis-->>Worker: Stream job
    Worker->>Redis: GEOSEARCH nearby riders
    Worker->>PG: Reserve capacity and insert a pending offer
    Worker->>PG: Insert OFFER_CREATED
    Rider->>API: GET /api/riders/{id}/offers
    Rider->>API: POST /api/riders/{id}/offers/{offerId}/accept
    API->>PG: Guard offer expiry and assign the unassigned READY order
    API->>Redis: Add order to rider active-order set and publish status
    Redis-->>Hub: Status notification
    Hub-->>Customer: SSE status and ETA events
    Rider->>API: POST /api/riders/{id}/location
    API->>Redis: Update GEO, last-seen ZSET and online SET
    API->>Redis: Publish rider_location for active orders
    Redis-->>Hub: rider_location notification
    Hub-->>Customer: SSE rider_location and changed ETA
    Rider->>API: POST /api/orders/{id}/status (PICKED_UP)
    API->>PG: Guard status transition and insert STATUS_CHANGED
    API->>Redis: Publish status notification
    Rider->>API: POST /api/orders/{id}/status (DELIVERED)
    API->>PG: Guard transition, insert event and release rider load
    API->>Redis: Publish status notification
    Hub-->>Customer: SSE status and final ETA, then the stream closes
```

The customer-to-provider payment step is outside this repository. The API accepts only the provider's signed callback. It does not start or settle a payment.

### 3.2 Offer timeout and re-dispatch

```mermaid
sequenceDiagram
    autonumber
    participant Worker as Dispatch worker
    participant PG as PostgreSQL
    participant Sweeper as Offer expiry sweeper
    participant Redis as Redis stream
    actor RiderA as Rider A
    actor RiderB as Rider B

    Worker->>PG: Reserve capacity for Rider A and insert PENDING offer (30 s)
    Note over RiderA: Rider A does nothing
    Sweeper->>PG: Mark expired offers EXPIRED and release Rider A load (SKIP LOCKED)
    Sweeper->>Redis: XADD the order again
    Redis-->>Worker: Stream job
    Worker->>PG: Exclude Rider A, reserve capacity for Rider B, insert offer
    RiderA->>PG: Accept after the deadline
    PG-->>RiderA: 409 OFFER_EXPIRED (expires_at compared with the database clock)
    RiderB->>PG: Accept in time
    PG-->>RiderB: 200 accepted
```

## 4. Order state machine

```mermaid
stateDiagram-v2
    [*] --> PLACED: customer creates order
    PLACED --> ACCEPTED: payment webhook succeeds
    PLACED --> CANCELLED: customer, restaurant or admin
    ACCEPTED --> READY: restaurant or admin
    ACCEPTED --> CANCELLED: customer, restaurant or admin
    READY --> PICKED_UP: assigned rider or admin
    READY --> CANCELLED: restaurant or admin
    PICKED_UP --> DELIVERED: assigned rider or admin
    DELIVERED --> [*]
    CANCELLED --> [*]
```

| Transition | Who may perform it | Notes |
|---|---|---|
| PLACED to ACCEPTED | The payment webhook (system) | Not available through the status endpoint. A restaurant request for ACCEPTED returns 409 `PAYMENT_REQUIRED` before payment and 200 unchanged after it |
| ACCEPTED to READY | Owning restaurant, admin | Commits, then enqueues the dispatch job |
| READY to PICKED_UP | Assigned rider, admin | A rider who is not assigned gets 403 |
| PICKED_UP to DELIVERED | Assigned rider, admin | Releases one unit of rider load in the same transaction |
| Cancel from PLACED or ACCEPTED | Owning customer, owning restaurant, admin | Cancels live offers and releases load |
| Cancel from READY | Owning restaurant, admin | Customers cannot cancel once the order is READY |

Every transition is `UPDATE orders SET status = $new WHERE id = $1 AND status = $expected RETURNING ...`. If two requests race, one row changes and the other gets 409 `ILLEGAL_TRANSITION`. DELIVERED and CANCELLED have no outgoing transitions.

## 5. Data model

```mermaid
erDiagram
    USERS ||--o| RESTAURANTS : "has profile"
    USERS ||--o| RIDERS : "has profile"
    USERS ||--o{ ORDERS : "places"
    RESTAURANTS ||--o{ ORDERS : "receives"
    RIDERS ||--o{ ORDERS : "delivers"
    ORDERS ||--|{ ORDER_ITEMS : "contains"
    ORDERS ||--o{ ORDER_EVENTS : "timeline"
    ORDERS ||--o{ OFFERS : "offered through"
    RIDERS ||--o{ OFFERS : "receives"
    USERS ||--o{ IDEMPOTENCY_KEYS : "scopes"
    ORDERS ||--o{ PAYMENT_EVENTS : "paid by"

    USERS {
        uuid id PK
        text email UK
        text password_hash
        text role
    }
    RESTAURANTS {
        uuid id PK
        uuid user_id FK
        float lat
        float lng
    }
    RIDERS {
        uuid id PK
        uuid user_id FK
        int capacity
        int load
        text status
        timestamptz last_seen_at
    }
    ORDERS {
        uuid id PK
        uuid customer_id FK
        uuid restaurant_id FK
        uuid rider_id FK
        text status
        text payment_status
        bigint total_paise
        int dispatch_attempts
        timestamptz next_dispatch_at
    }
    ORDER_ITEMS {
        uuid id PK
        uuid order_id FK
        int position
        int qty
        bigint price_paise
    }
    ORDER_EVENTS {
        bigint id PK
        uuid order_id FK
        text type
        jsonb payload
    }
    OFFERS {
        uuid id PK
        uuid order_id FK
        uuid rider_id FK
        text status
        timestamptz expires_at
    }
    IDEMPOTENCY_KEYS {
        text key PK
        uuid user_id PK
        text request_hash
        jsonb response_body
    }
    PAYMENT_EVENTS {
        text event_id PK
        uuid order_id FK
        bigint amount_paise
    }
```

Constraints and indexes that carry the guarantees (see [`migrations/`](migrations)):

- `one_live_offer_per_order` is a **partial unique index** on `offers(order_id)` where status is `PENDING` or `ACCEPTED`. An order can be re-offered after an expiry but can never have two live offers.
- `load_within_capacity` is a `CHECK` that keeps `0 <= load <= capacity`. It is the last line of defence behind the guarded `UPDATE`.
- `idempotency_keys` has the composite primary key `(key, user_id)`. Response columns are nullable so a request can claim the key before it has a response.
- `payment_events.event_id` is the primary key, which makes webhook processing idempotent.
- Status columns (`orders.status`, `orders.payment_status`, `offers.status`, `riders.status`, `users.role`) carry `CHECK` constraints listing the allowed values.
- Money is stored as integer paise and checked to be non-negative. `(order_id, position)` is unique on `order_items`.
- `users.email` is unique and stored lowercase. Rider and restaurant rows are unique per user.
- Riders have no latitude or longitude column. Live positions exist only in Redis.

## 6. Redis key layout

| Key or channel | Type | Purpose | Writers | Readers |
|---|---|---|---|---|
| `riders:geo:{<city>}` | GEO sorted set | Current rider coordinates and proximity search | Rider location handler, offline sweeper (removal) | Dispatch candidate lookup, rider and tracking reads |
| `riders:lastseen:{<city>}` | ZSET | Last ping time (unix seconds) per rider | Rider location handler | Offline sweeper |
| `riders:online:{<city>}` | SET | Riders currently online | Rider location handler, offline sweeper (removal) | Dispatch, surge monitor, rider status API |
| `rider:{<rider-id>}:orders` | SET | Active orders of a rider, used for location fan-out and batching | Offer acceptance, terminal order cleanup | Rider ping, batching ranking |
| `dispatch:orders` | STREAM | Dispatch jobs and retries, consumer group `dispatchers` | READY handler, reject and expiry paths, reconciler | Dispatch workers |
| `dispatch:surge` | String (JSON) | Short-lived demand, supply and surge level | Surge monitor | Dispatch worker, admin surge endpoint |
| `order:<order-uuid>` | Pub/Sub channel | Order status and rider location notifications | Order, payment and rider handlers | SSE hub |
| `ratelimit:{<identity>}:<class>` | HASH | Token count and last refill time for one bucket | Rate-limit Lua script | Rate-limit Lua script |

The `{<city>}` hash tag places the three city location keys in one Redis Cluster slot, so a multi-key script or transaction over them works on a cluster. The rider active-order key uses the rider id as its tag, so it lives in a different slot.

## 7. Consistency and concurrency guarantees

| Guarantee | Mechanism | Code location |
|---|---|---|
| No two riders hold a live offer for one order | The partial unique index allows one `PENDING` or `ACCEPTED` offer per order. Offer insertion and load reservation share one transaction | `migrations/00004_offers.sql`, `internal/dispatch/worker.go` |
| A rider's load never exceeds capacity | `UPDATE riders SET load = load + 1 WHERE ... load < capacity` arbitrates the reservation, and the `load_within_capacity` check backs it up | `internal/dispatch/worker.go`, `migrations/00002_riders_restaurants.sql` |
| A late accept cannot win against expiry | The accept `UPDATE` requires `status = 'PENDING' AND expires_at > now()` using PostgreSQL's clock. A miss returns 409 `OFFER_EXPIRED` | `internal/riders/handlers.go` |
| Concurrent creates with one key replay one result | `(key, user_id)` primary key, normalized request hash and order creation commit in one transaction | `internal/orders/handlers.go`, `migrations/00005_idempotency_payments.sql` |
| Webhook forgery and replay are rejected | HMAC-SHA256 over timestamp and exact body bytes, `hmac.Equal`, a five-minute window and the `event_id` primary key | `internal/payments/signature.go`, `internal/payments/handler.go` |
| Dispatch jobs may arrive more than once without duplicate offers | Messages are acknowledged only after handling, idle ones are reclaimed, and the handler re-checks Postgres before creating an offer | `internal/dispatch/worker.go` |
| A lost enqueue or a due retry is recovered | The reconciler finds READY, unassigned orders with no live offer and re-adds them to the stream (`FOR UPDATE SKIP LOCKED`) | `internal/dispatch/worker.go` |
| A refreshed rider is never swept offline | A Lua script re-checks the rider's last-seen score before removing them, and the Postgres update also checks `last_seen_at` | `internal/riders/sweeper.go` |
| One winner for each state change | `UPDATE orders ... WHERE status = $expected RETURNING` commits together with the event insert | `internal/orders/service.go` |

## 8. Security model

- **JWT (HS256).** Claims are `sub` (user id), `role` and `pid` (rider or restaurant profile id). Other algorithms, including `none`, are rejected. The `pid` claim lets the location endpoint authorize a ping without a database lookup.
- **Roles** are `customer`, `restaurant`, `rider` and `admin`. Admin is allowed only where a route lists it, and it cannot be self-registered.
- **Ownership checks.** Customers read and track only their own orders and ask support only about their own orders. Riders act only on their own offers. Another user's order returns 404 or 403 and reveals nothing.
- **Webhook.** The raw body is verified before it is parsed.
- **Passwords** use bcrypt. Login returns the same error for an unknown email and a wrong password.
- **Errors** always use `{"error":{"code","message","details"}}`. Internal causes are logged and never sent to the client.
- **Rate limiting** is a Redis token bucket. It fails open if Redis is unavailable.

## 9. Failure modes

| Failure | Effect | How the system recovers |
|---|---|---|
| Dispatch worker crashes mid-job | The stream message stays pending. A committed offer may already exist | `XAUTOCLAIM` hands idle messages to another worker after 30 seconds. The handler sees the live offer and creates no second one. The reconciler also re-queues due READY orders |
| Redis restarts | Rider positions, queued jobs, surge state and subscriptions are lost. Postgres state is intact | Riders reappear within one ping interval (5 seconds). The reconciler re-queues READY orders. The SSE hub resubscribes and sends a fresh snapshot from the database |
| PostgreSQL becomes unavailable | Requests and worker transactions fail during the outage. An uncommitted transaction is never treated as applied | The service surfaces database errors and retries on the next request or poll. It does not orchestrate failover |
| App restarts mid-request | The client may not know whether the request committed | Order creation retried with the same key replays the saved result. Payment retries reuse the event id. State changes re-read the current status |
| Duplicate webhook | Must not apply payment twice | `payment_events.event_id` deduplicates it and the endpoint returns `{"status":"duplicate"}` |
| Webhooks arrive out of order with different event ids | The order row serializes them, but there is no provider sequence number | Each event is applied according to arrival order and the current order and payment state |
| Rider stops pinging | Offers to that rider cannot be accepted | The rider is swept offline after 60 seconds. Pending offers expire normally and are re-dispatched |
| Slow SSE client | Its buffer can fill | A bounded buffer drops the oldest event so a newer one fits. A subscription reconnect triggers a database snapshot. Other viewers are unaffected |
| LLM call fails or contradicts the facts | The support answer could be wrong or missing | The answer falls back to a template built from the same facts, with `llm_used: false` |

## 10. Scaling notes

- **Location writes.** Each ping is one Redis transaction (GEO, last-seen ZSET, online SET and the active-order read). Postgres is written only when a rider comes online, so a steady rider costs zero database writes. With N riders pinging every 5 seconds the load is N/5 pings per second. That is a rate relationship, not a measured capacity.
- **Stateless API.** Instances share Postgres and Redis and keep no business state in memory. `--role=api` and `--role=worker` scale separately.
- **Dispatch.** A Redis Streams consumer group spreads jobs across workers, and the unique index and guarded updates keep concurrent workers correct.
- **Tracking.** Each process has one hub with one Redis subscription per watched order, shared by all its viewers. Publishing through Pub/Sub lets viewers on different instances receive the same events. Pings publish only for riders with active orders.
- **Sharding.** Location keys carry a city tag, so a second city uses different keys and can sit on a different node. Multi-city orchestration is not implemented.
- **Workload scale.** 50,000 orders a day is about 0.6 orders per second on average.

Measured results from `scripts/simulate`:

| Run | Orders delivered | Riders used | Dispatch latency p50 / p95 / max | Delivery time p50 / p95 | Invariants |
|---|---|---|---|---|---|
| Local, 100 riders and 300 orders in 2 minutes | 300 of 300 | 99 | 0.69 / 2.15 / 6.83 s | 85.94 / 130.21 s | All pass, no 5xx, no 429 |
| Live on Railway, 20 riders and 40 orders in 1 minute | 40 of 40 | 17 | 1.25 / 2.22 / 2.87 s | 77.44 / 119.70 s | All pass, no 5xx, no 429 |

After the local run the database held exactly one accepted offer per order and no rider with leaked load. These are workload results, not a production capacity benchmark.

## 11. Trade-offs and decisions

| Decision | Why | What it costs | What we would change with more time |
|---|---|---|---|
| PostgreSQL decides correctness and Redis carries only locations and jobs | A unique index and guarded `UPDATE` statements stay correct even if Redis loses data or two workers race | Every offer and accept touches Postgres, which is fine at about 0.6 orders per second | Read replicas for tracking snapshots |
| Rider capacity is reserved when the offer is created | Parallel workers can never offer a rider more than their capacity | A rider with unanswered offers looks full for up to the 30 second window | Shorter windows for riders who rarely accept |
| Accept compares `expires_at` with the database clock | A late accept is rejected even if the sweeper has not run | The sweeper is still needed to release load and re-dispatch, so there is a short gap after expiry | None needed |
| Redis Streams used directly, without a queue library | Explicit acknowledgement, reclaiming and retries, with no extra dependency | We own the reconciler, backoff and idempotency code | Evaluate a library such as Asynq or River |
| Enqueue after commit, with a reconciler as the safety net | Simple, and a lost enqueue is repaired within one reconcile interval (5 seconds by default) | A lost job can wait up to that interval | A transactional outbox table |
| Locations only in Redis | A write every 5 seconds per rider would swamp Postgres | A Redis restart forgets positions for up to one ping interval, and there is no location history | Stream pings into a time-series store for history |
| Offers are pulled with `GET /offers` | It matches the required contract and works with any client | A rider sees a new offer up to one polling interval late | Push notifications |
| SSE instead of WebSocket | Tracking is one-way, SSE has named events, reconnects by itself and is easy to test with `curl -N` | No client-to-server messages on that connection | WebSocket if chat is ever added |
| Surge changes search radius and priority, never price | The webhook requires the paid amount to equal the order total, so changing the total would break payments | Surge improves assignment but does not influence demand | A visible surge fee included in the total when the order is placed |
| Batching is a distance heuristic | Cheap and explainable, and it only reorders candidates, so the capacity guard is unchanged | It is not a route optimizer and ignores roads and traffic | A routing service for real detour estimates |
| Hand-written OpenAPI with a drift test | Full control over the docs, and the test fails if a route is missing from the spec | The spec is written by hand | Generate it from the handlers |
| One Redis instance | Simple and enough for one city | The rider active-order key uses a different hash tag, so a multi-key transaction spanning it is not Cluster-safe | Make every key for one pipeline share one hash tag |
| AI support: code gathers facts, the LLM only rephrases | The answer can never contain a status the database does not have, and it works with no API key | Wording is plainer without a model | A larger set of question types |
| Eval endpoints behind `ENABLE_EVAL` | The graders need ready-made actors | Anyone can create test accounts while the flag is on | Leave it off in any normal deployment. The graded deployment enables it |
| Single Go binary with internal modules | One deployable, easy to run and test | Modules share a process, so they scale together unless split by role | Split the worker into its own service if load demands it |

## 12. Deployment

The graded deployment runs on Railway as one app service (`--role=all`) with managed PostgreSQL and Redis. Migrations are embedded in the binary and run at startup behind an advisory lock. Required variables are listed in `.env.example`. The graded deployment sets `ENABLE_EVAL=true`, `WEBHOOK_SECRET=whsec_aiopen_r2_test` and `TRUST_PROXY=true`. Admin credentials are supplied in the submission form and are not stored in this repository.
