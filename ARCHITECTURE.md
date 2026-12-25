# Architecture

## Overview

PostgreSQL is the source of truth for accounts, orders, payments, offers, order state, rider capacity, and dispatch scheduling timestamps. Redis stores current rider positions and online state, dispatch jobs, rate-limit buckets, and tracking notifications. The single server binary can run its API and worker together or as separate `api` and `worker` roles.

```mermaid
flowchart LR
    Clients[Customer, restaurant, rider, admin clients]
    Provider[Payment provider]
    API[HTTP API: Go and chi]
    PG[(PostgreSQL)]
    Redis[(Redis: Streams, GEO, ZSET, Pub/Sub)]
    Worker[Dispatch worker]
    Sweeper[Rider offline sweeper]
    Reconciler[Dispatch reconciler]
    Hub[SSE hub]
    LLM[Optional OpenAI-compatible LLM]

    Clients -->|HTTP requests| API
    Provider -->|signed payment webhook| API
    API -->|users, orders, events, offers| PG
    API -->|rider state, dispatch stream, rate buckets| Redis
    API -->|optional grounded rewrite| LLM
    Redis -->|dispatch:orders stream| Worker
    Worker -->|candidate locations, surge, active-order sets| Redis
    Worker -->|capacity, offers, order state| PG
    Worker --> Reconciler
    Reconciler -->|READY unassigned rows| PG
    Reconciler -->|re-enqueue due work| Redis
    Sweeper -->|stale rider keys| Redis
    Sweeper -->|rider status| PG
    API -->|order:<uuid> subscriptions| Hub
    Redis -->|Pub/Sub notifications| Hub
    Hub -->|SSE status, rider_location, eta| Clients
```

The API validates and authorizes a request before changing business state. PostgreSQL commits order transitions and offer reservations. For a READY transition, the handler enqueues a Redis Stream job; the worker performs candidate selection and offer creation. The Redis stream is not the authority for whether an order is still assignable.

## Order lifecycle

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

    Customer->>API: POST /api/orders + Idempotency-Key
    API->>PG: Store idempotency key, order, items, and ORDER_PLACED in one transaction
    PG-->>API: Created order (PLACED, payment PENDING)
    API-->>Customer: 201 order response
    Customer->>Provider: Pay order (outside this service)
    Provider->>API: POST /api/payments/webhook (signed payment.succeeded)
    API->>PG: Deduplicate event, lock order, verify amount, set PAID and ACCEPTED
    API->>Redis: Publish status notification
    Redis-->>Hub: order:<uuid> notification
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
    API->>PG: Guard offer expiry and assign unassigned READY order
    API->>Redis: Add order to rider active-order set; publish status
    Redis-->>Hub: Location/status channel notification
    Hub-->>Customer: SSE status and ETA events
    Rider->>API: POST /api/riders/{id}/location
    API->>Redis: Update GEO, last-seen ZSET, online SET
    API->>Redis: Publish rider_location for active orders
    Redis-->>Hub: rider_location notification
    Hub-->>Customer: SSE rider_location and changed ETA
    Rider->>API: POST /api/orders/{id}/status (PICKED_UP)
    API->>PG: Guard status transition and insert STATUS_CHANGED
    API->>Redis: Publish status notification
    Rider->>API: POST /api/orders/{id}/status (DELIVERED)
    API->>PG: Guard transition, insert event, release rider load
    API->>Redis: Publish status notification
    Hub-->>Customer: SSE status and final ETA; stream closes
```

The customer-to-provider payment step is external to this repository. This API accepts only the provider's signed callback; it does not initiate or settle a payment at the provider.

## Order state machine

```mermaid
stateDiagram-v2
    [*] --> PLACED: customer creates order
    PLACED --> ACCEPTED: payment.succeeded webhook / system
    PLACED --> CANCELLED: customer, restaurant, or admin
    ACCEPTED --> READY: owning restaurant or admin
    ACCEPTED --> CANCELLED: customer, restaurant, or admin
    READY --> PICKED_UP: assigned rider or admin
    READY --> CANCELLED: owning restaurant or admin
    PICKED_UP --> DELIVERED: assigned rider or admin
    DELIVERED --> [*]
    CANCELLED --> [*]
```

The API checks participant identity and role before attempting a transition. Admin may perform any transition listed above. There are no transitions out of `DELIVERED` or `CANCELLED`. A request to set `ACCEPTED` through the status API is only an idempotent success when the order is already accepted and paid; payment success is what performs the initial `PLACED` to `ACCEPTED` transition.

## Data model

```mermaid
erDiagram
    USERS {
        uuid id PK
        text email UK
        text password_hash
        text role
        text name
        timestamptz created_at
    }
    RESTAURANTS {
        uuid id PK
        uuid user_id FK
        text name
        double lat
        double lng
    }
    RIDERS {
        uuid id PK
        uuid user_id FK
        int capacity
        int load
        text status
        timestamptz last_seen_at
        timestamptz created_at
    }
    ORDERS {
        uuid id PK
        uuid customer_id FK
        uuid restaurant_id FK
        uuid rider_id FK
        text status
        text payment_status
        bigint total_paise
        bigint delivery_fee_paise
        int prep_minutes
        double pickup_lat
        double pickup_lng
        double drop_lat
        double drop_lng
        int dispatch_attempts
        timestamptz next_dispatch_at
        text cancel_reason
        timestamptz created_at
        timestamptz accepted_at
        timestamptz ready_at
        timestamptz picked_up_at
        timestamptz delivered_at
        timestamptz cancelled_at
        timestamptz updated_at
    }
    ORDER_ITEMS {
        uuid id PK
        uuid order_id FK
        text name
        int qty
        bigint price_paise
        int position
    }
    ORDER_EVENTS {
        bigint id PK
        uuid order_id FK
        text type
        jsonb payload
        timestamptz created_at
    }
    OFFERS {
        uuid id PK
        uuid order_id FK
        uuid rider_id FK
        text status
        timestamptz expires_at
        timestamptz created_at
        timestamptz responded_at
    }
    IDEMPOTENCY_KEYS {
        text key PK
        uuid user_id PK
        text request_hash
        int response_status
        jsonb response_body
        timestamptz created_at
    }
    PAYMENT_EVENTS {
        text event_id PK
        uuid order_id FK
        bigint amount_paise
        timestamptz received_at
    }

    USERS ||--o| RESTAURANTS : owns
    USERS ||--o| RIDERS : owns
    USERS ||--o{ ORDERS : places
    RESTAURANTS ||--o{ ORDERS : receives
    RIDERS o|--o{ ORDERS : assigned
    ORDERS ||--o{ ORDER_ITEMS : contains
    ORDERS ||--o{ ORDER_EVENTS : records
    ORDERS ||--o{ OFFERS : offered_for
    RIDERS ||--o{ OFFERS : receives
    USERS ||--o{ IDEMPOTENCY_KEYS : scopes
    ORDERS ||--o{ PAYMENT_EVENTS : receives
```

Constraints and indexes in [`migrations`](./migrations):

- `users.email` is unique and must be lowercase. `users.role` is one of `customer`, `restaurant`, `rider`, or `admin`.
- `restaurants.user_id` and `riders.user_id` are unique foreign keys to `users`. `idempotency_keys` uses the composite primary key `(key, user_id)`, with `user_id` also a foreign key to `users`.
- `riders.capacity > 0`; `riders.load` must be between zero and capacity; rider status is `online`, `offline`, or `busy`.
- Order status is `PLACED`, `ACCEPTED`, `READY`, `PICKED_UP`, `DELIVERED`, or `CANCELLED`; payment status is `PENDING`, `PAID`, or `FAILED`.
- Order totals and delivery fees are non-negative; prep minutes are positive; dispatch attempts are non-negative.
- Item quantity is positive and price is non-negative; `(order_id, position)` is unique.
- Offer status is `PENDING`, `ACCEPTED`, `EXPIRED`, `REJECTED`, or `CANCELLED`.
- `one_live_offer_per_order` is a partial unique index on `offers(order_id)` while status is `PENDING` or `ACCEPTED`.
- `(key, user_id)` is the idempotency key primary key. `payment_events.event_id` is the payment event primary key; payment amount is non-negative.

## Redis key layout

| Key or channel pattern | Type | Purpose | Writers | Readers |
| --- | --- | --- | --- | --- |
| `riders:geo:{<city>}` | GEO sorted set | Current rider coordinates and proximity search. | Rider location handler; offline sweeper removes stale members. | Dispatch candidate lookup; rider and tracking reads. |
| `riders:lastseen:{<city>}` | ZSET | Last ping Unix timestamp per rider. | Rider location handler. | Offline sweeper and stale-rider Lua script. |
| `riders:online:{<city>}` | SET | Online rider membership. | Rider location handler; offline sweeper removes stale members. | Dispatch, surge monitor, rider status API. |
| `rider:{<rider-id>}:orders` | SET | Orders currently associated with a rider for location fan-out and batching. | Offer acceptance; terminal order cleanup. | Rider ping, batching candidate ranking. |
| `dispatch:orders` | STREAM | Dispatch work and retry jobs. | READY handler, reject/expiry paths, and reconciler. | Dispatch consumer group `dispatchers`. |
| `dispatch:surge` | String containing JSON | Short-lived demand/supply and surge state. | Worker surge monitor. | Dispatch worker and admin surge endpoint. |
| `order:<order-uuid>` | Pub/Sub channel | Order status and rider location notifications. | Order, payment, and rider handlers. | Tracking hub subscription. |
| `ratelimit:{<identity>}:<class>` | HASH | Token count and last refill time for one rate-limit bucket. | Rate-limit Lua script. | Rate-limit Lua script. |

The `{...}` city tag puts the three shared city location keys in one Redis Cluster hash slot. Rider active-order keys instead use a rider-ID tag; they do not share that slot. The configured application uses a single Redis connection target, and a cluster deployment must account for multi-key operations that cross slots.

## Consistency and concurrency guarantees

| Guarantee | Mechanism | Code location |
| --- | --- | --- |
| No two riders can hold a live offer for one order. | The partial unique index allows only one `PENDING`/`ACCEPTED` offer per order; offer insertion and load reservation share a PostgreSQL transaction. | [`migrations/00004_offers.sql`](./migrations/00004_offers.sql), [`internal/dispatch/worker.go`](./internal/dispatch/worker.go) |
| A rider's reserved load cannot exceed capacity. | `UPDATE riders SET load = load + 1 WHERE ... load < capacity` arbitrates reservation; `load_within_capacity` is a database CHECK constraint. | [`internal/dispatch/worker.go`](./internal/dispatch/worker.go), [`migrations/00002_riders_restaurants.sql`](./migrations/00002_riders_restaurants.sql) |
| A late offer acceptance cannot win against expiry. | The acceptance `UPDATE` requires `status = 'PENDING' AND expires_at > now()` using PostgreSQL's clock; a miss returns `409 OFFER_EXPIRED`. | [`internal/riders/handlers.go`](./internal/riders/handlers.go) |
| Concurrent order creates with the same key replay one result. | `(key,user_id)` primary key, normalized request hash, response JSONB, and order creation are committed in one transaction. | [`internal/orders/handlers.go`](./internal/orders/handlers.go), [`migrations/00005_idempotency_payments.sql`](./migrations/00005_idempotency_payments.sql) |
| Webhook forgery and replay are rejected. | HMAC-SHA256 over timestamp and exact body, constant-time `hmac.Equal`, five-minute timestamp tolerance, and `payment_events.event_id` primary key. | [`internal/payments/signature.go`](./internal/payments/signature.go), [`internal/payments/handler.go`](./internal/payments/handler.go), [`migrations/00005_idempotency_payments.sql`](./migrations/00005_idempotency_payments.sql) |
| Dispatch jobs can be delivered at least once without duplicate offers. | Consumer group messages are acknowledged only after dispatch returns successfully; idle pending messages are reclaimed, and worker logic rechecks PostgreSQL before creating an offer. | [`internal/dispatch/worker.go`](./internal/dispatch/worker.go) |
| Lost READY enqueue or due retry can be recovered. | Reconciliation selects due READY/unassigned rows without live offers and writes new Stream jobs; `FOR UPDATE SKIP LOCKED` separates concurrent reconciler batches. | [`internal/dispatch/worker.go`](./internal/dispatch/worker.go) |
| A stale sweep cannot remove a concurrently refreshed rider. | The sweeper script rechecks the ZSET score before removing GEO, ZSET, and online-set entries; PostgreSQL status update also checks `last_seen_at`. | [`internal/riders/sweeper.go`](./internal/riders/sweeper.go) |
| Order state transitions have a single database winner. | `UPDATE orders ... WHERE id = $1 AND status = $3 RETURNING` guards the prior state and is committed with the event insert. | [`internal/orders/service.go`](./internal/orders/service.go) |

## Failure modes

| Failure | Effect | How the system recovers |
| --- | --- | --- |
| Dispatch worker crashes while processing a Stream message. | The message remains pending in the consumer group. A committed offer may exist even though the Stream entry was not acknowledged. | Another consumer claims idle pending entries with `XAUTOCLAIM` after 30 seconds. Reprocessing checks for a live offer and does not create a second one. The reconciler also enqueues due READY orders without a live offer. |
| Redis restarts. | Rider GEO/online state, queued stream entries, surge state, and Pub/Sub connections may be lost. PostgreSQL order and offer state remains. Existing SSE notifications are transient. | The hub receives Redis subscription reconnection notifications and sends a fresh database-backed snapshot. Workers recreate the consumer group as needed; reconciliation re-enqueues due READY work. Riders become discoverable again after pings. |
| PostgreSQL fails over. | Requests and worker transactions can fail during the outage; a transaction without a successful commit is not considered applied by this service. | The application uses the configured PostgreSQL URL and surfaces database errors; it does not implement failover orchestration or claim transparent recovery. After the database is available, requests and stream processing can retry. |
| Application restarts mid-request. | The client may not know whether the request committed if the response was not delivered. | Order create retries with the same customer/key replay the saved response. Payment retries use the event ID. State transitions are re-read/guarded by current database status. |
| Duplicate webhook arrives. | A repeat with the same event ID must not apply payment twice. | `payment_events.event_id` deduplicates it and the endpoint returns `{"status":"duplicate"}`. |
| Webhooks arrive out of order with different event IDs. | The order row serializes processing, but there is no provider sequence number or event-time ordering check. A later-arriving supported event can update payment state based on current state. | Duplicate IDs are ignored; supported events are applied according to arrival order and current order/payment status. The system does not reorder different event IDs. |
| SSE client is slow. | A viewer's event buffer can fill while its HTTP response is blocked. | Hub forwarding uses a bounded queue and `sendLatest` drops the oldest buffered event to make room for a newer message. A Redis subscription reconnect causes a database-backed snapshot; there is no durable per-client event log. |

## Scaling notes

- Each rider ping sends a Redis transaction pipeline for GEO position, last-seen ZSET, online SET, and active-order membership. PostgreSQL is not written for every steady ping; the handler updates the rider row on the online transition and handles the race with an offline sweep.
- If `N` riders each ping every five seconds, the incoming location rate is `N/5` pings per second. This is a rate relationship, not a measured capacity claim.
- API instances share PostgreSQL and Redis and do not keep the business state in process-local maps. `--role=api` and `--role=worker` allow separate process scaling.
- Dispatch uses Redis Streams consumer group `dispatchers`; worker concurrency is configurable. `XAUTOCLAIM` recovers stale pending jobs.
- Each API process has its own SSE hub, while notifications are published through Redis Pub/Sub so tracking clients connected to different API processes can receive the same order notifications.
- Location keys include a city tag, allowing city namespaces and co-location of those city keys in Redis Cluster. This code does not implement multi-city orchestration or shard assignment.
- In the latest checked-in simulator report, 300 orders were created and delivered, 99 riders were used, dispatch latency was p50 `0.69` seconds and p95 `2.15` seconds (max `6.83`), end-to-end delivery was p50 `85.94` seconds and p95 `130.21` seconds, and measured ping throughput was `18.28` per second. These are the report's workload results, not a production capacity benchmark.

## Trade-offs and decisions

- **SSE instead of WebSocket:** tracking is a server-to-client event stream; clients do not need a bidirectional tracking connection. SSE supports event names, streaming response bodies, and simple `curl -N` checks.
- **Redis Streams written directly:** dispatch uses `XADD`, a consumer group, `XREADGROUP`, `XAUTOCLAIM`, and `XACK` directly. This makes pending-message and acknowledgment behavior explicit, while requiring the application to own reconciliation and idempotency.
- **Hand-written OpenAPI with a drift test:** the document is embedded from `internal/platform/openapi.yaml`; route registration and spec drift are checked by tests rather than generated from source annotations.
- **Surge changes dispatch search, not price:** surge adjusts radius and which ready order is considered first. It does not alter `orders.total_paise`; webhook success requires the paid amount to equal that order total.
- **Batching is a distance heuristic:** candidates may be preferred when pickup/drop separations fit configured bounds. The detour estimate is a simple distance sum, not a road-network route optimizer.
- **One Redis service and Cluster hash tags:** the app configures one Redis client target. City location keys share a city hash tag, but the rider active-order key uses a rider tag; transactions/pipelines that span slots are not generally Cluster-safe.
- **Evaluation route scope:** `/api/eval/actors` exists only with `ENABLE_EVAL=true`; the documented graded deployment enables it, while normal deployments should leave it disabled.
- **Database decides dispatch correctness:** Redis provides locations and work delivery; PostgreSQL's unique index, guarded capacity update, offer state, and order assignment decide whether an offer or assignment is valid.
