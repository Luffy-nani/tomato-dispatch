# Engineering guide

This guide follows the code paths a reviewer can trace in the repository. PostgreSQL owns durable business state; Redis provides fast location state, dispatch delivery, rate-limit buckets, and tracking notifications.

## Request-to-code map

### Place and pay an order

1. `platform.NewRouter` in `../internal/platform/server.go` mounts `POST /api/orders` to `orders.NewHandler`.
2. `Handler.create` in `../internal/orders/handlers.go` checks `Idempotency-Key`, validates and normalizes the body, hashes the canonical request, and opens a PostgreSQL transaction.
3. The transaction claims `(key,user_id)`, then `Service.CreateOrder` in `../internal/orders/service.go` loads the restaurant, calculates item totals, and writes the order, items, and `ORDER_PLACED` event.
4. `Handler.create` stores the response in `idempotency_keys` and commits. A retry with the same body replays that JSON response; reuse with a different body is rejected.
5. The payment provider calls `payments.Handler.webhook` in `../internal/payments/handler.go`. The handler verifies the raw-body signature, then `processEvent` inserts the event ID, locks the order, checks the amount, and records `PAID` plus `ACCEPTED` for a successful payment.
6. `orders.Service.ApplyTransition` writes the guarded status transition and event in the same transaction. Tracking notification is sent through the order notifier.

### Dispatch and accept

1. The restaurant changes an eligible order to `READY` through `orders.Handler.changeStatus` in `../internal/orders/handlers.go`.
2. `Service.ApplyTransition` in `../internal/orders/service.go` performs `UPDATE orders ... WHERE status = ... RETURNING` and inserts `STATUS_CHANGED` transactionally.
3. After sending the status response, the handler calls the `Enqueuer`; `RedisEnqueuer.Enqueue` issues `XADD dispatch:orders`.
4. `dispatch.Worker.Run` in `../internal/dispatch/worker.go` creates/uses the `dispatchers` consumer group. `consume` reads new jobs with `XREADGROUP` and reclaims pending jobs with `XAUTOCLAIM`.
5. `Worker.DispatchOrder` rechecks the order and existing live offers, uses `LocationStore.Nearest` for nearby candidates, then calls `tryOffer`.
6. `tryOffer` reserves capacity with a conditional `UPDATE riders`, inserts an offer, verifies the order under `FOR SHARE`, writes an offer event, and commits. The partial unique index ensures at most one live offer per order.
7. `riders.Handler.offers` returns live pending offers. `acceptOffer` first performs a time-guarded offer update, then conditionally assigns the still-READY order in the same transaction.
8. `Worker.ExpireOnce` claims due offers with `FOR UPDATE SKIP LOCKED`, expires them, releases load, writes events, and re-enqueues the order.

### Rider ping

1. `platform.NewRouter` mounts `POST /api/riders/{id}/location` to `riders.Handler.location`.
2. The handler checks that the JWT profile ID matches the path ID and validates coordinates.
3. `LocationStore.RecordPing` in `../internal/riders/location.go` uses `TxPipeline` with `GEOADD`, `ZADD`, and `SADD` operations and reads the rider's active-order set.
4. PostgreSQL is updated when Redis reports a new online transition; a steady ping does not issue a PostgreSQL update.
5. If the rider has active orders, the handler publishes a `rider_location` JSON message to each `order:<uuid>` channel.

### Live tracking

1. `tracking.Handler.track` in `../internal/tracking/handler.go` accepts a bearer token; `queryToken` also maps `?token=` to the bearer header when no Authorization header is present.
2. The handler subscribes to the per-order topic through `tracking.Hub`, reads the order, and checks that the user is an order participant or admin.
3. `writeSnapshot` emits `status`, an available `rider_location`, and `eta` as SSE events.
4. The loop forwards Pub/Sub changes, refreshes order facts after status messages, recalculates ETA, emits heartbeats, and ends after `DELIVERED` or `CANCELLED`.
5. `tracking.OrderChangeNotifier` in `../internal/tracking/publisher.go` publishes status notifications; rider location publishing is wired from the rider handler.

### Support question

1. `platform.NewRouter` mounts `POST /api/support/ask` to `support.Handler.ask` in `../internal/support/handler.go`.
2. The handler validates the question and finds the supplied order, or a customer's most recent non-terminal order via `mostRecentOrder` in `../internal/support/tools.go`.
3. It enforces customer ownership, then calls `getOrder` and `getRiderETA` to build facts.
4. For a `why_late` intent, it also calls `getOrderTimeline` and `classifyDelay`.
5. `templateAnswer` creates the response. When configured, `LLMClient.Rewrite` may rewrite it; `validLLMAnswer` rejects ungrounded status and minute claims.
6. `askResponse` returns the answer, order ID, intent, facts, tool names, and whether an LLM rewrite was accepted.

## Features

### Authentication and roles

#### What it does

Registers customers, restaurants, and riders; logs users in; issues and verifies JWTs; and restricts protected routes by role and profile ownership. Admin users are seeded from configuration, not through public registration.

#### Where it lives (files)

- `../internal/auth/handlers.go`
- `../internal/auth/service.go`
- `../internal/auth/token.go`
- `../internal/auth/middleware.go`
- `../internal/platform/server.go`

#### Engineering concepts used

Bcrypt password hashes, normalized unique email addresses, HS256 JWTs, registered JWT claims, role middleware, and profile IDs that distinguish a user from its restaurant or rider record.

#### How it is implemented

1. `auth.Handler` validates register/login JSON with `DecodeAndValidate`.
2. `Service.Register` lowercases and trims email, hashes the password with bcrypt cost `10`, and uses `INSERT INTO users ... RETURNING`.
3. For a restaurant or rider, registration inserts a linked row into `restaurants` or `riders` in the same transaction.
4. `TokenIssuer.Issue` signs `sub`, `role`, optional `pid`, `iat`, and `exp` claims with HS256. The token lifetime is 24 hours.
5. `TokenIssuer.Parse` accepts only HS256. `Authenticate` extracts the bearer token and attaches the principal to the request context.
6. `RequireRole` enforces role membership. Handlers additionally compare the profile or user ID against the path/order owner.
7. `Service.SeedAdmin` inserts an admin only if both admin variables are set; `ON CONFLICT (email) DO NOTHING` leaves an existing password unchanged.

#### How it is tested

`TestRegisterAndLoginRoles`, `TestConcurrentDuplicateRegistrationAndCredentialErrors`, `TestAuthRoleAndAdminValidation`, `TestSeedAdminDoesNotOverwriteExistingPassword`, and the JWT tests in `../internal/auth/token_test.go`. Database integration tests use `TEST_DATABASE_URL`.

#### Explain it in 30 seconds

User accounts have bcrypt hashes and one of four roles. A signed JWT carries the user ID and, for rider or restaurant accounts, its profile ID. Middleware verifies the token and role; the endpoint then checks the caller's relationship to the requested resource.

### Order state machine

#### What it does

Allows only the configured order transitions and permits only the relevant customer, restaurant, assigned rider, admin, or payment system to initiate them.

#### Where it lives (files)

- `../internal/orders/statemachine.go`
- `../internal/orders/handlers.go`
- `../internal/orders/service.go`
- `../migrations/00003_orders.sql`

#### Engineering concepts used

Explicit finite-state transitions, ownership authorization, conditional updates, append-only order events, and database constraints.

#### How it is implemented

1. `CanTransition` in `statemachine.go` defines `PLACED -> ACCEPTED/CANCELLED`, `ACCEPTED -> READY/CANCELLED`, `READY -> PICKED_UP/CANCELLED`, and `PICKED_UP -> DELIVERED`.
2. `mayPerformTransition` in `handlers.go` checks the actor role and relevant customer, restaurant, or rider ID. Admin may perform any legal transition.
3. Successful payment invokes `ApplyTransition` as the `system` actor for `PLACED -> ACCEPTED`.
4. `ApplyTransition` chooses the timestamp column and executes `UPDATE orders ... WHERE id = $1 AND status = $3 RETURNING id`.
5. It writes `STATUS_CHANGED` in the same transaction. Delivery and cancellation also release load and cancel live offers as applicable.
6. `orders.status` and `payment_status` have database CHECK constraints; terminal statuses have no outgoing transition.

#### How it is tested

`TestCanTransitionTable` and the transition permissions/lifecycle, READY race, and cancel/READY race subtests in `TestOrderAPIIntegration` at `../internal/orders/integration_test.go`.

#### Explain it in 30 seconds

The state machine defines which edges exist, and the handler checks who may request an edge. PostgreSQL's conditional `UPDATE` is the final concurrency check; the matching event is committed with it, so stale reads cannot win a second transition.

### Idempotent order creation

#### What it does

Makes a repeated order-create request from the same customer and idempotency key return the original response instead of creating another order.

#### Where it lives (files)

- `../internal/orders/handlers.go`
- `../internal/orders/service.go`
- `../migrations/00005_idempotency_payments.sql`
- `../internal/orders/integration_test.go`

#### Engineering concepts used

Composite uniqueness, canonical request hashing, transactional key claiming, replayable responses, and customer-scoped idempotency.

#### How it is implemented

1. `Handler.create` requires `Idempotency-Key` with one to 255 characters.
2. The validated request is marshaled to canonical JSON and SHA-256 hashed.
3. In one transaction, it executes `INSERT INTO idempotency_keys ... ON CONFLICT (key, user_id) DO NOTHING`.
4. If the claim succeeds, `Service.CreateOrder` inserts the order, items, and initial event. The response status/body are stored in the key row before commit.
5. If the claim conflicts, `replayOrReject` compares `request_hash`. A match returns the saved response with `Idempotent-Replayed: true`; a different request returns `IDEMPOTENCY_KEY_REUSED`.
6. Because order creation and key claim share the transaction, an unsuccessful create does not leave a claimed key with no response.

#### How it is tested

The replay, different-body rejection, cross-customer scope, and 50-request concurrent create cases in `TestOrderAPIIntegration` at `../internal/orders/integration_test.go`.

#### Explain it in 30 seconds

The unique key is scoped to the customer. The server stores a hash of the normalized request and the original response in the same transaction as the order. Retries either replay that response or fail if the request changed.

### Payment webhook

#### What it does

Accepts signed payment success and failure events, verifies the amount for a successful payment, deduplicates provider event IDs, and records order/payment events.

#### Where it lives (files)

- `../internal/payments/handler.go`
- `../internal/payments/signature.go`
- `../scripts/webhook/main.go`
- `../migrations/00005_idempotency_payments.sql`

#### Engineering concepts used

HMAC-SHA256, constant-time signature comparison, a bounded replay window, raw-body signing, primary-key deduplication, row locking, and atomic payment/order changes.

#### How it is implemented

1. `Handler.webhook` reads a body capped at 64 KiB, then calls `verifySignature` before parsing event data.
2. `verifySignature` parses `t` and one or more `v1` values, checks that the timestamp is within five minutes, calculates HMAC over `<timestamp>.<raw body>`, and compares with `hmac.Equal`.
3. `parseWebhookEvent` validates the event ID, type, UUID, and non-negative integer paise amount.
4. Unsupported event types return `{"status":"ignored"}` without inserting a payment event.
5. `processEvent` inserts `payment_events` with `ON CONFLICT (event_id) DO NOTHING`. A conflict commits and returns `duplicate`.
6. New supported events read the order with `SELECT ... FOR UPDATE`; `payment.succeeded` must match `orders.total_paise`.
7. `applyPaymentSucceeded` marks payment paid and, for `PLACED`, uses `ApplyTransition` to accept the paid order. `applyPaymentFailed` changes a pending payment to failed. Events and state commit together.
8. `payments.Sign` and the `scripts/webhook` program provide a local signed request helper.

#### How it is tested

`TestVerifySignature` and `TestVerifySignatureUsesExactRawBody`; webhook integration tests cover concurrent duplicate delivery, forged signature, tampered body, expired timestamp, wrong amount rollback, duplicate payment, and payment failure. Integration tests use `TEST_DATABASE_URL`.

#### Explain it in 30 seconds

The provider signs the timestamp and exact bytes of the body. The API validates the HMAC and freshness before parsing, then uses the provider event ID as a database deduplication key and locks the order while applying payment state.

### Rider locations

#### What it does

Stores the latest rider position and online state in Redis, returns the rider's state, and publishes position updates for orders assigned to that rider.

#### Where it lives (files)

- `../internal/riders/handlers.go`
- `../internal/riders/location.go`
- `../internal/riders/keys.go`
- `../internal/platform/ratelimit.go`

#### Engineering concepts used

Redis GEO indexes, sorted sets, sets, transaction pipelines, city namespaces, database/Redis division of responsibility, and per-rider location rate limits.

#### How it is implemented

1. `Handler.location` validates the path UUID, requires a rider JWT whose `pid` matches the path, and validates latitude/longitude.
2. `LocationStore.RecordPing` issues `GEOADD` for the coordinate, `ZADD` for last-seen time, `SADD` to online membership, and `SMEMBERS` for active order IDs via `TxPipeline`.
3. It uses `online.Val() == 1` to detect the first transition to online. Only then does the handler update the PostgreSQL rider row; a guarded second update handles a sweep race.
4. For active orders, the handler publishes one `rider_location` payload to each `order:<uuid>` channel.
5. `LocationStore.Position` uses `GEOPOS`; `Nearest` uses `GEOSEARCH` sorted by distance.
6. `CityKeys` scopes the shared GEO, last-seen, and online keys by `LOCATION_CITY`.

#### How it is tested

`TestLocationStoreRecordsAndFindsPositions`, `TestLocationStoreNearestRiders`, `TestConcurrentLocationPingsKeepRedisStructuresConsistent`, and `TestRiderLocationPingIntegration`. Redis tests require `TEST_REDIS_URL`; rider handler integration also requires `TEST_DATABASE_URL`.

#### Explain it in 30 seconds

Pings update hot location indexes in Redis, not a database row for every ping. Redis GEO finds nearby riders, and active-order membership controls whether the ping is fanned out to tracking subscribers.

### Offline detection

#### What it does

Removes riders from Redis online/location indexes after they have not pinged within the configured timeout and marks their PostgreSQL status offline.

#### Where it lives (files)

- `../internal/riders/sweeper.go`
- `../internal/riders/location.go`
- `../internal/platform/config.go`

#### Engineering concepts used

Periodic sweepers, cutoff queries, Lua atomicity, race rechecks, guarded database updates, and bounded batch processing.

#### How it is implemented

1. `Sweeper.Run` calls `SweepOnce` every `SWEEP_INTERVAL_SECONDS`.
2. `LocationStore.staleRiders` queries the last-seen ZSET with `ZRANGEBYSCORE` for scores older than the cutoff, in batches of up to 500.
3. `removeStaleScript` checks each member's current `ZSCORE` against the cutoff again. Only then does it issue `ZREM` for the GEO and last-seen indexes and `SREM` for online membership.
4. For removed IDs, `SweepOnce` runs `UPDATE riders SET status = 'offline' ...` only if the database `last_seen_at` is still stale and status is not already offline.
5. The sweeper loops until no stale IDs remain.

#### How it is tested

`TestRiderOfflineSweeperIntegration`, `TestConcurrentSweepersAndPingRace`, and `TestSweeperDrainsBatchesOfMoreThan500` in `../internal/riders/sweeper_integration_test.go`.

#### Explain it in 30 seconds

The sorted set finds likely stale riders, but the Lua script rechecks each timestamp atomically before removing location state. A second timestamp guard protects the PostgreSQL status update, so a fresh ping is not simply overwritten by a stale sweep.

### Dispatch

#### What it does

Consumes READY-order jobs, finds eligible nearby riders, reserves rider capacity, creates offers, retries with backoff, and repairs missed queue entries.

#### Where it lives (files)

- `../internal/dispatch/worker.go`
- `../internal/dispatch/surge.go`
- `../internal/riders/location.go`
- `../migrations/00004_offers.sql`
- `../migrations/00007_dispatch_schedule.sql`

#### Engineering concepts used

Redis Streams consumer groups, at-least-once delivery, guarded SQL updates, partial unique indexes, capacity reservation, `FOR UPDATE SKIP LOCKED`, reconciliation, and retry scheduling.

#### How it is implemented

1. `Worker.Run` creates the `dispatchers` group on `dispatch:orders`, starts configured consumers, and starts reconciliation, expiry, and surge ticker goroutines.
2. `consume` uses `XAUTOCLAIM` for pending entries idle at least 30 seconds and `XREADGROUP` for new entries. `handleMessage` runs `DispatchOrder` and calls `XACK` only after success.
3. `DispatchOrder` reads a due order, checks `READY` and unassigned status, excludes riders already offered, reads surge state, then searches nearby locations with `GEOSEARCH`.
4. `tryOffer` conditionally increments rider load only when rider status is online and `load < capacity`. It inserts a pending offer, confirms the order remains READY/unassigned, writes an event, and commits.
5. The partial unique index `one_live_offer_per_order` arbitrates concurrent attempts. If no rider can be offered, `scheduleRetry` conditionally increments `dispatch_attempts`, sets `next_dispatch_at`, and writes a retry event.
6. `ReconcileOnce` uses `FOR UPDATE OF o SKIP LOCKED` to find up to 100 eligible orders and `XADD`s them. Duplicate work is safe because the worker checks the database.
7. `ExpireOnce` locks up to 100 due pending offers with `FOR UPDATE SKIP LOCKED`, marks them expired, releases rider load, writes events, and re-enqueues their orders.

#### How it is tested

`TestConcurrentDispatchCreatesOnlyOneLiveOffer`, `TestDuplicateNoCandidateJobsScheduleOneRetry`, and `TestConcurrentOrdersNeverExceedRiderCapacity` in `../internal/dispatch/worker_integration_test.go`. These require `TEST_DATABASE_URL` and `TEST_REDIS_URL`.

#### Explain it in 30 seconds

Redis delivers dispatch work, but PostgreSQL decides whether a rider can receive it. Capacity updates and offer uniqueness are guarded by the database. Stream redelivery and reconciliation make missed or repeated jobs safe.

### Accept and expiry

#### What it does

Lists pending offers, lets only the targeted rider accept or reject them, assigns the order on acceptance, and expires timed-out offers while releasing capacity.

#### Where it lives (files)

- `../internal/riders/handlers.go`
- `../internal/dispatch/worker.go`
- `../migrations/00004_offers.sql`

#### Engineering concepts used

Conditional updates, PostgreSQL clock authority, transactional assignment, idempotent repeated acceptance, offer expiry, and capacity cleanup.

#### How it is implemented

1. `Handler.offers` selects that rider's `PENDING` offers whose `expires_at > now()`.
2. `Handler.acceptOffer` updates only a matching rider's `PENDING` offer with `expires_at > now()` and returns its order ID.
3. In the same transaction, the handler runs `UPDATE orders SET rider_id = $2 ... WHERE id = $1 AND rider_id IS NULL AND status = 'READY' RETURNING id`.
4. It inserts `OFFER_ACCEPTED` and commits. The active-order Redis set is updated after commit, then checked against current order state.
5. A repeated acceptance of an already accepted offer returns the accepted response and restores/validates active-order membership; an expired or unavailable offer returns a conflict.
6. `Worker.ExpireOnce` uses database time and guarded offer updates, frees reserved load, records `OFFER_EXPIRED`, and puts the order back on the Stream.
7. Reject uses `UPDATE offers ... WHERE status = 'PENDING' RETURNING`, releases load, records `OFFER_REJECTED`, and enqueues dispatch.

#### How it is tested

`TestRiderOfferListAndAcceptIntegration` races 100 accept requests, checks the database assignment and repeated accepts; dispatch tests cover expiry/retry paths. See `../internal/riders/handlers_integration_test.go` and `../internal/dispatch/worker_integration_test.go`.

#### Explain it in 30 seconds

Acceptance and expiration both compete through SQL predicates using PostgreSQL's clock. The accept path assigns only a still-unassigned READY order. If the offer is expired, the handler does not accept it; expiry releases capacity and retries dispatch.

### Live tracking and ETA

#### What it does

Provides an authenticated event stream with current order status, rider location when available, and an estimated time. It uses no WebSocket endpoint.

#### Where it lives (files)

- `../internal/tracking/handler.go`
- `../internal/tracking/hub.go`
- `../internal/tracking/publisher.go`
- `../internal/tracking/eta.go`
- `../internal/orders/service.go`

#### Engineering concepts used

Server-Sent Events, Redis Pub/Sub, per-process fan-out, bounded queues, re-subscription snapshots, participant authorization, and haversine distance.

#### How it is implemented

1. `tracking.Handler.track` authorizes the order participant/admin and subscribes to `order:<uuid>` through `Hub.SubscribeOrder`.
2. `Hub` shares one Redis subscription per order within that API process, forwards messages to each viewer, and enforces per-order and overall connection caps.
3. `writeSnapshot` emits `status`, optional `rider_location`, and `eta`. The event loop sends `: ping` comments as heartbeats.
4. Rider location is published by `riders.Handler.location`; order/payment state changes use `OrderChangeNotifier.OrderChanged`.
5. A status notification causes the handler to reload order facts. A rider message is ignored if its rider ID does not match the order's assigned rider.
6. `CalculateETA` uses the current stage, prep time, optional rider position, configured speed, and the haversine calculation in `distanceMeters`.
7. ETA is emitted at the 10-second ticker only when it changes by at least five seconds or its phase changes. Terminal order status closes the stream.
8. `sendLatest` discards the oldest buffered message when the bounded viewer queue is full. A Pub/Sub reconnect notification causes the handler to reload and send a fresh snapshot.

#### How it is tested

`TestTrackingSSEIntegration`, ETA calculation tests, and hub tests for shared subscriptions, slow-viewer behavior, reconnect notifications, and per-order limits. See `../internal/tracking/handler_integration_test.go`, `../internal/tracking/eta_test.go`, and `../internal/tracking/hub_test.go`.

#### Explain it in 30 seconds

The server sends status, location, and ETA as SSE events. Redis Pub/Sub carries changes between API processes, while each process fans a channel out to its own clients. The stream begins with a current snapshot and ends on delivery or cancellation.

### AI support

#### What it does

Answers order location and delay questions using stored order data, rider position, event history, and a deterministic delay classifier. An optional compatible LLM may rewrite the grounded response.

#### Where it lives (files)

- `../internal/support/handler.go`
- `../internal/support/tools.go`
- `../internal/support/delay.go`
- `../internal/support/answer_templates.go`
- `../internal/support/llm.go`
- `../internal/tracking/eta.go`

#### Engineering concepts used

Rule-based intent detection, narrowly scoped tool functions, fact grounding, deterministic classification, prompt injection handling, bounded LLM requests, and output validation.

#### How it is implemented

1. `Handler.ask` validates the question and resolves an explicit order or a customer's most recent non-terminal order.
2. It hides another customer's order as not found. Admins must send an `order_id`.
3. `getOrder` reads stored order facts; `getRiderETA` calls `tracking.CalculateETA`.
4. `detectIntent` matches a location/status keyword first, then a delay keyword; other queries become `other`.
5. Only `why_late` loads `getOrderTimeline` and calls `classifyDelay`. The classifier estimates stages from order timestamps and event history.
6. `templateAnswer` produces a deterministic answer. If `LLM_API_KEY` is set, `OpenAIClient.Rewrite` sends the facts and untrusted question to the configured `/chat/completions` endpoint.
7. `validLLMAnswer` rejects a response with a different recognized order status or unsupported ETA/delay minute count. A provider error, timeout, or rejected answer leaves the template in place.
8. The response includes tool names, facts, and `llm_used`.

#### How it is tested

`TestDetectIntent`, `TestValidLLMAnswerRejectsUnfoundedStatusAndETA`, delay reason tests, and support integration tests for ownership, no-key template answers, rewrite error, timeout, and response contract. See `../internal/support/llm_test.go`, `../internal/support/delay_test.go`, and `../internal/support/handler_integration_test.go`.

#### Explain it in 30 seconds

The application gets status and ETA from PostgreSQL and Redis, then writes an answer from templates. The optional model can rephrase those facts, but it is not used to look up status and its status/minute claims are checked before returning.

### Rate limiting

#### What it does

Applies configurable token-bucket limits to authenticated general requests, rider location, unauthenticated registration/login, and support questions.

#### Where it lives (files)

- `../internal/platform/ratelimit.go`
- `../internal/platform/config.go`
- `../internal/auth/middleware.go`
- `../internal/platform/server.go`

#### Engineering concepts used

Token buckets, Redis Lua atomicity, identity-based keys, proxy-aware client IPs, request headers, and fail-open behavior when Redis rate-limit evaluation fails.

#### How it is implemented

1. `Config.LoadConfig` supplies defaults for four rate-limit policies and parses optional environment overrides.
2. `RateLimiter.Allow` runs `tokenBucketScript` against `ratelimit:{<identity>}:<class>`.
3. The script obtains Redis server time with `TIME`, reads the token and timestamp with `HGET`, refills up to burst, spends one token, then writes `HSET` and `PEXPIRE`.
4. `Middleware` chooses the authenticated user ID from context or the client IP. It uses `X-Forwarded-For` only when `TRUST_PROXY=true`.
5. Limited responses include `Retry-After`, `X-RateLimit-Limit`, and `X-RateLimit-Remaining`, plus the shared JSON error envelope.
6. If Redis evaluation fails, middleware logs a rate-limited warning and allows the request to continue.

#### How it is tested

`TestRateLimiterRedisBehavior` tests refill and concurrent atomic behavior; `TestRateLimiterFailsOpenAndUsesProxyIPOnlyWhenTrusted` checks Redis failure and proxy identity. See `../internal/platform/ratelimit_test.go`.

#### Explain it in 30 seconds

Each identity and request class gets a Redis hash bucket. One Lua script reads the server clock, refills and spends a token atomically, and reports remaining capacity. The middleware returns standard 429 responses when empty.

### Batching

#### What it does

Ranks a rider with a compatible active order before a nearer unbatched rider when the current order fits pickup and drop distance bounds.

#### Where it lives (files)

- `../internal/dispatch/batching.go`
- `../internal/dispatch/worker.go`
- `../internal/dispatch/batching_test.go`

#### Engineering concepts used

Candidate pre-ranking, database validation of cached Redis membership, haversine distance, deterministic tie-breaking, and keeping capacity enforcement separate from ranking.

#### How it is implemented

1. `Worker.DispatchOrder` calls `rankBatchCandidates` when `BATCHING_ENABLED` and candidates exist.
2. The ranker pipelines `SMEMBERS rider:{<id>}:orders`, then joins rider/order rows from PostgreSQL. Database rows validate Redis entries and supply missing fallback orders.
3. `batchFit` checks the configured pickup and drop distances. A `PICKED_UP` order requires the rider's current location near the new pickup; `ACCEPTED` or `READY` compares pickup locations.
4. The distance function uses haversine distance. The detour score is rider-to-new-pickup plus new-pickup-to-new-drop.
5. Compatible batch candidates sort first by detour, followed by other candidates by rider distance. `tryOffer` still uses the normal conditional capacity update.
6. A created batch offer writes `BATCH_OFFER`; the offers endpoint detects that event and returns `batched:true`.

#### How it is tested

`TestBatchFitRequiresCompatiblePickupAndDrop`, `TestBatchFitPickedUpOrderRequiresNearbyRider`, and `TestBatchingPrefersCompatibleRiderButKeepsCapacityGuard`. The worker integration test requires both test service URLs.

#### Explain it in 30 seconds

Batching is a preference in candidate order, not a separate assignment path. It checks a small set of distance conditions and uses a simple detour score. The ordinary database capacity and offer constraints still decide whether the offer can be created.

### Surge

#### What it does

Measures ready unassigned orders against online riders with free capacity and can widen the dispatch radius and prioritize older READY orders.

#### Where it lives (files)

- `../internal/dispatch/surge.go`
- `../internal/dispatch/worker.go`
- `../internal/platform/config.go`

#### Engineering concepts used

Periodic demand/supply snapshots, short-lived Redis state, bounded multipliers, retry scheduling, and separating dispatch priority from price.

#### How it is implemented

1. `Worker.Run` schedules `updateSurge` every five seconds.
2. `updateSurge` counts READY unassigned orders from PostgreSQL and counts online Redis-member riders who have `load < capacity`.
3. `surgeLevel` starts at `1` until demand/supply exceeds `SURGE_THRESHOLD`; it caps the result using `SURGE_MAX_MULTIPLIER`.
4. The JSON state is written to `dispatch:surge` with a 15-second TTL. The worker reads it for dispatch; an admin reads it through `GET /api/dispatch/surge`.
5. `DispatchOrder` multiplies the initial radius by the retry expansion and surge level, then caps it at `DISPATCH_MAX_RADIUS_METERS`.
6. `ReconcileOnce` orders due READY rows by `ready_at` when surge is active. No surge code changes the order total or payment amount.

#### How it is tested

`TestSurgeLevelThresholdAndCap`, `TestSurgeWidensRadiusAndAdminCanReadLevel`, and `TestSurgeReconcilerQueuesOldestReadyOrdersFirst`. Integration tests require both test service URLs.

#### Explain it in 30 seconds

The worker periodically compares READY demand with online free rider supply. When the ratio crosses its threshold, the worker searches farther and processes older orders first. The amount due remains the order's stored total.

### Simulator

#### What it does

Runs customer, restaurant, and rider workflows through the HTTP API, exercises payment webhooks and tracking, and reports workflow and concurrency invariants.

#### Where it lives (files)

- `../scripts/simulate/main.go`
- `../scripts/simulate/main_test.go`
- `../simulate-report.md`
- `../internal/eval/handlers.go`

#### Engineering concepts used

End-to-end load generation, seeded randomness, concurrent actors, workflow invariant checking, percentiles, HTTP status accounting, and reproducible command-line parameters.

#### How it is implemented

1. `parseFlags` configures the server URL, rider/order counts, release duration, rider capacity, webhook secret, coordinate origin/radius, and random seed.
2. `simulator.run` creates actors using `POST /api/eval/actors`, starts rider pings, creates orders with idempotency keys, and drives restaurant status and signed payment webhook requests.
3. Rider goroutines poll `/api/riders/{id}/offers`, choose accept/reject actions, and move through pickup and delivery updates.
4. Selected order streams are checked for status, location, and ETA events.
5. `report` collects counts, latency percentiles, accept rate, throughput, errors, and invariant results. The process writes the report to `simulate-report.md` in its current working directory and exits unsuccessfully when invariants fail.

#### How it is tested

`TestStepTowards` and `TestPercentile` in `../scripts/simulate/main_test.go`. The latest checked-in report is `../simulate-report.md`; it records 300 created and delivered orders, 99 riders used, and 18.28 pings per second achieved.

#### Explain it in 30 seconds

The simulator drives the same public API paths as clients and riders. It checks that orders finish, capacity is respected, duplicate creates and webhooks are safe, and tracking closes on delivery. Its output describes that run, not a general performance guarantee.

## Glossary

### Idempotency key

A client-provided `Idempotency-Key` identifies one create-order attempt per customer. `idempotency_keys` stores the normalized request hash and original response so exact retries replay the same result.

Where: `../internal/orders/handlers.go`, `../migrations/00005_idempotency_payments.sql`.

### Conditional UPDATE and optimistic concurrency

An update includes the expected prior state in its `WHERE` clause and returns a row only if the state still matches. A stale read therefore cannot silently overwrite a concurrent state transition.

Where: `Service.ApplyTransition` in `../internal/orders/service.go`; offer accept and rider capacity reservation in `../internal/riders/handlers.go` and `../internal/dispatch/worker.go`.

### Partial unique index

A unique index can apply only to rows matching a predicate. Here `one_live_offer_per_order` guarantees at most one offer per order while its status is `PENDING` or `ACCEPTED`, while retaining old rejected/expired offers.

Where: `../migrations/00004_offers.sql`.

### CHECK constraints

Checks are enforced by PostgreSQL for every writer, not only HTTP validation. They constrain user role, order/payment/offer/rider status, rider capacity and load, prices, quantities, and dispatch counters.

Where: `../migrations/00001_users.sql`, `../migrations/00002_riders_restaurants.sql`, `../migrations/00003_orders.sql`, and `../migrations/00004_offers.sql`.

### Transactions and SELECT FOR UPDATE SKIP LOCKED

Transactions keep related writes together, such as order-plus-idempotency response or offer-plus-load reservation. `SKIP LOCKED` lets concurrent expiry/reconciliation batches take different rows without waiting on rows another worker has claimed.

Where: `../internal/orders/handlers.go`, `../internal/dispatch/worker.go`, and `../internal/payments/handler.go`.

### Consumer groups and at-least-once delivery

Redis Streams consumer groups track delivered-but-unacknowledged entries. A worker acknowledges only after handling succeeds; a different consumer may reclaim an idle pending entry, so handlers must tolerate duplicates.

Where: `Worker.consume`, `Worker.handleMessage`, and `Worker.DispatchOrder` in `../internal/dispatch/worker.go`.

### Reconciler pattern

A periodic query compares durable database state with queued work and re-enqueues eligible rows. It repairs a missed Redis enqueue or a lost/delayed dispatch message without treating the queue as the source of truth.

Where: `Worker.ReconcileOnce` in `../internal/dispatch/worker.go`.

### Exponential backoff

Repeated no-candidate attempts are delayed progressively to avoid immediately retrying the same unassignable order. The current schedule is explicitly `2`, `4`, `8`, then `15` seconds; it is capped at the final interval rather than growing forever.

Where: `Worker.scheduleRetry` in `../internal/dispatch/worker.go`.

### Token bucket

A bucket has a refill rate and burst capacity. A request consumes one token; when no token remains, the API returns 429 and a retry interval.

Where: `RateLimiter` in `../internal/platform/ratelimit.go`; values are parsed in `../internal/platform/config.go`.

### Lua scripts for atomicity

Redis executes a Lua script as one atomic operation relative to other commands. This code uses Lua to refill/check a token bucket and to recheck stale rider scores while removing a rider from multiple Redis indexes.

Where: `../internal/platform/ratelimit.go` and `../internal/riders/sweeper.go`.

### Redis GEO

Redis GEO stores longitude/latitude members and supports distance-bounded searches. Dispatch uses the sorted-by-distance result to find nearby candidate riders.

Where: `LocationStore.RecordPing` and `LocationStore.Nearest` in `../internal/riders/location.go`.

### Hash tags

The substring inside Redis key braces is the Cluster hash tag. `riders:geo:{city}`, `riders:lastseen:{city}`, and `riders:online:{city}` share the city's slot; `rider:{rider-id}:orders` has a different tag.

Where: `CityKeys` and `RiderOrdersKey` in `../internal/riders/keys.go`.

### Pub/sub fan-out

Redis Pub/Sub sends ephemeral order notifications to subscribers. Each process-local tracking hub shares a subscription per order and fans messages out to its connected viewers.

Where: `../internal/tracking/publisher.go` and `../internal/tracking/hub.go`.

### Server-Sent Events

SSE is a long-lived HTTP response with `event:` and `data:` fields. This service emits named `status`, `rider_location`, and `eta` events and heartbeat comments.

Where: `../internal/tracking/handler.go`.

### HMAC and constant-time comparison

HMAC authenticates the timestamp and exact body bytes with a shared secret. `hmac.Equal` avoids comparing signature bytes with an early-exit equality operation.

Where: `../internal/payments/signature.go`.

### Replay window

A valid signature is accepted only when its Unix timestamp is within five minutes of the server time. Event-ID deduplication separately prevents repeated processing of the same signed event.

Where: `signatureTolerance` in `../internal/payments/signature.go` and `payment_events` in `../migrations/00005_idempotency_payments.sql`.

### Haversine distance

The haversine formula estimates great-circle distance from two latitude/longitude points. It is used for ETA and batching estimates, not for road routing.

Where: `distanceMeters` in `../internal/tracking/eta.go` and `distanceKM` in `../internal/dispatch/batching.go`.

### JWT claims (sub, role, pid)

`sub` is the user UUID, `role` is one of the account roles, and `pid` is the rider or restaurant profile UUID where applicable. Handlers use `pid` to enforce profile ownership.

Where: `Claims` and `TokenIssuer` in `../internal/auth/token.go`; principal conversion in `../internal/auth/middleware.go`.

### Graceful shutdown

The process listens for interrupt/SIGTERM, shuts down the HTTP server with a bounded context, cancels worker goroutines, and waits for them to exit.

Where: `run` in `../cmd/server/main.go`.

## Questions reviewers ask

### How is double assignment prevented?

The database owns the decision. A partial unique index prevents two live offers for one order. Rider load reservation is a conditional update in the offer transaction, and acceptance assigns only when `rider_id IS NULL` and the order is still `READY`. Concurrent losers receive no returned row or hit the unique index.

### What happens when a rider accepts after the timeout?

The offer update requires `expires_at > now()` using the PostgreSQL clock. Once expired, the update returns no row and the handler responds with HTTP 409 and code `OFFER_EXPIRED`. The expiry worker releases the old reservation and re-enqueues the order for dispatch.

### How do location writes scale?

Each ping updates Redis GEO position, last-seen ZSET, and online SET through a transaction pipeline. Steady pings avoid a PostgreSQL update; location is published only when the rider has active orders. If `N` riders ping every five seconds, the input rate is `N/5` pings per second; the checked-in simulator measured 18.28 pings per second in its reported run.

### What happens when a worker crashes?

An unacknowledged Stream message remains pending. Another consumer can reclaim it after 30 seconds with `XAUTOCLAIM`. The handler checks database state before creating an offer, and reconciliation re-enqueues eligible READY orders without a live offer.

### How does the webhook defend against forgery and replay?

It validates HMAC-SHA256 over the timestamp and exact raw body using constant-time comparison, rejects timestamps outside the five-minute window, and uses the event ID primary key to deduplicate a repeated event. A successful payment amount must match the stored order total.

### How does the AI avoid inventing an order status?

PostgreSQL and Redis provide the facts; templates produce the baseline answer. The optional LLM is only a rewrite. A rewrite that mentions a different recognized status or ETA/delay minutes not present in computed facts is rejected, leaving the template response.

### Why SSE?

Tracking is server-to-client updates, so a long-lived HTTP response is sufficient. SSE carries named events and works with standard HTTP tooling; clients do not need a bidirectional WebSocket connection for tracking.

### Why does surge not change the price?

Surge affects rider search radius and READY-order priority only. Payment success is checked against the already-stored `orders.total_paise`; changing that amount during dispatch would break the existing amount-verification rule.
