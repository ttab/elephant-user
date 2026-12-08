# Observability

Every metric elephant-user exports and what a change in it means. How to read
them together during an incident is in [`ops.md`](ops.md#what-to-watch-in-order);
what the subsystems are is in [`architecture.md`](architecture.md).

The service declares its own collectors in one place, `internal/metrics.go`
(`NewMetrics(reg)`), and `TestMetricsLint` runs the Prometheus linter over the
full set. Everything else comes from elephantine and keeps that library's
names; the service registers its pool collectors where the pools are created
(`cmd/user/main.go`) and passes the registerer to the job lock, the RPC hooks
and the err-group. All of it is served on `GET /metrics` on the profile port
(default `:1081`).

Names are prefixed `elephant_user_` rather than the convention's `user_`. They
are live in production, and renaming a metric breaks dashboards, so they stay.
New metrics keep the existing prefix for consistency.

## Schema validation

The pair to watch: `elephant_user_deprecations_total` by `label` against the
list in `GetDeprecations`. A label that has stopped counting is one whose
deprecation can be enforced; a label that keeps counting after being enforced
means a client is now being refused.

- `elephant_user_deprecations_total{label}` — uses of a deprecated schema
  construct that were allowed because the label is not enforced. Rising is not
  wrong by itself; it names the clients that have not moved. Enforced labels
  do not count here: their uses become validation errors and show up as
  `invalid_argument` responses instead.
- `elephant_user_docs_with_deprecations_total{doc_type}` — documents that
  used at least one deprecated construct, by document type. The same signal
  grouped by what is being written rather than by which rule it broke.

Validator reload failures are not a metric. They are logged at error level
with the elephantine count keys `elephant_user_schema_refresh_failure_count`
and `elephant_user_deprecation_refresh_failure_count`, which the log pipeline
turns into counts. A run of them means the active generation cannot be loaded
and the replica is validating against the previous one.

## RPC

From elephantine; identical labels on every service in the fleet. `service`
is the short name (`Settings`, `Messages`, `CommentsService`,
`ConfigurationService`, `NotificationsService`, `InboxService`), `method` the RPC,
`customer` the empty string (this service runs in an isolated environment per
customer and does not label by org).

- `rpc_requests_total{service,method,customer}` — calls that reached a
  handler. A refused authentication is not counted here.
- `rpc_responses_total{service,method,status,customer}` — every response,
  including the ones the authentication middleware refuses. `status="401"`
  growing without a deploy is a client with an expired or wrong token;
  `status="403"` is a client without the scope; `status="500"` is ours.
  Long-polls answer `200` on timeout as well as on data, so their volume is
  driven by client count, not by writes.
- `rpc_duration_seconds{service,method,customer}` — histogram. `PollEventLog`,
  `PollMessages` and `GetActiveConfigGeneration` are
  long-polls and legitimately sit at their timeouts (30 s; 10 s for
  `GetActiveConfigGeneration`); read their p50 as
  "how often something happened", not as latency. Every other method should
  be milliseconds, except that a comments RPC that misses the permission cache
  also waits for the repository. `Stream` is not in it.
- `rpc_streams_active{service,method}`: gauge of the streams open on the
  replica, `method="Stream"` here. It follows the number of open clients;
  the service keeps no count of its own.
  It moves between replicas at every deploy as drained streams reconnect; a
  value that does not fall when the clients go away is a leak.
- `rpc_stream_duration_seconds{service,method,customer}`: histogram of how
  long a stream was open, buckets out to about four and a half hours. A
  stream ends at token expiry at the latest, so the bulk sitting at the token
  lifetime is normal; a bulk at about 60 s is the ingress idle timeout
  cutting quiet streams, which means keepalives are not getting through.
  Streams are counted in `rpc_requests_total` when they open and in the
  response counters when they close, with the code that ended them:
  `unauthenticated` for an expired token, `unavailable` for a drain,
  `canceled` for a client that went away.
- `rpc_protocol_responses_total{service,method,protocol,code,client_id}` —
  the same responses broken down by RPC code and by the calling application
  (the token's client id, empty for anonymous or refused calls). `protocol`
  is `twirp` or `connect`; `protocol="twirp"` going to zero for a method is
  what says its Twirp mount can be retired.
  `code` is where to look for the error breakdown `status` cannot give.

## Repository permissions

Document permission lookups against elephant-repository, made only when
`REPOSITORY_ENDPOINT` is set.

- `elephant_user_permission_lookups_total{outcome}`: one per lookup.
  `hit` is an answer served from the 30 s cache, `miss` one the repository
  gave, `denied` a token the repository refused for lacking a document scope
  (cached, and answered as nothing granted), `not_found` a document the
  repository does not know, `error` a lookup that failed and was surfaced as
  `internal`. A rising `error` rate is the repository unreachable or failing;
  a rising `denied` rate is callers whose tokens lack `doc_read` or another
  document scope. The hit ratio says how much the cache is saving the
  repository.
- `client_requests_total{client="repository",code,method}`,
  `client_request_duration_seconds{client="repository"}` and
  `client_in_flight_requests{client="repository"}`: from elephantine's HTTP
  client instrumentation, the transport view of the same calls. A slow
  repository shows here before it shows as `error`, at the 5 s client
  timeout.
- `dns_duration_seconds{event}` and `tls_duration_seconds{event}`: registered
  by the same instrumentation, without a client label. The repository client
  is the only instrumented client, so they are its connection setup; a TLS
  series exists only for an `https` endpoint.

## Notification feed

The feed store's writes, what the streams send, and the cleaner's share of
it.

- `elephant_user_notifications_written_total{family}`: one per feed row
  written, which is one per event and key, by the family the event came from:
  `ingest`, `comments`, `settings`, `inbox`, `messages`, or `other` for a
  value the metric does not know. Three families produce rows today:
  `ingest`, from `Ingest`, and `comments` and `inbox`, from every comment or
  inbox write that changes something; the other values are reserved for
  producers not yet wired. A repeated event writes nothing and is not
  counted. A family that stops counting has stopped producing notifications;
  a jump in `ingest` is a producer sending more, or a document with more
  subscribers.
- `elephant_user_cleaner_deletions_total{item}`: rows the retention cleaner
  deleted, `item="subscription"` for expired subscriptions and
  `item="notification"` for feed rows past `NOTIFICATION_RETENTION`. Most
  expired subscriptions are the thread subscriptions comment writes make, so
  `subscription` follows the comment volume of `THREAD_SUBSCRIPTION_TTL`
  earlier. It moves
  once per sweep on the replica holding the `cleaner` lock. Flat for longer
  than the cleanup interval while rows are written means the cleaner is not
  running; read it with `pg_job_lock_held{name="cleaner"}`.
- `elephant_user_stream_notifications_sent_total{reason}`: rows sent on
  streams. `replay` is rows after the cursor when a stream opens, `live` rows
  sent as they were written, re-reads after a dropped wakeup or a LISTEN
  reconnect included. One
  row is counted once per stream it reaches, so live runs at about
  `notifications_written` times the open streams per key. `live` flat while
  rows are written and streams are open means the streams are not being woken:
  look at the LISTEN connection (`task_restarts_total{task="pubsub"}`). A
  `replay` jump right after a deploy is every drained client catching up.
- `elephant_user_stream_keepalives_total`: keepalives sent on quiet streams,
  about three a minute per quiet stream at the default 20 s. Zero while
  streams are open and the feed is quiet means quiet streams are left to the
  ingress idle timeout.
- `elephant_user_stream_wakeups_dropped_total`: wakeups a stream had no room
  for, each followed by a re-read of that stream's keys, so nothing is lost,
  but every one costs a query per key. Anything but rare means streams cannot
  keep up with the feed, a burst of rows under one key or a stream stuck on a
  slow client.

## Database

From the `pg.PoolStatCollector` that elephantine's `pg.NewPools` registers for
each pool it creates, one series set per pool: `main` always, `pubsub` only
when a bouncer connection string is configured and differs from
`CONN_STRING`. A `BOUNCER_CONN_STRING` that is empty or equal to
`CONN_STRING` is ignored, and the service runs on the direct pool alone; the
`created connection pools` startup log line reports `bouncer=true` and the
two pool sizes when the split is active. `pgxpool_max_conns` is the configured size: `DB_MAX_CONNS`
(default 16) for the query pool, 2 for a dedicated LISTEN pool.

- `pgxpool_acquired_conns{pool}` against `pgxpool_max_conns{pool}` — the
  saturation pair. `acquired` sitting at `max` while
  `pgxpool_empty_acquire_wait_seconds_total` climbs means requests are queuing
  for connections; long-polls do not hold a connection while waiting, so this
  is write or read volume, not client count.
- `pgxpool_empty_acquires_total{pool}` and
  `pgxpool_empty_acquire_wait_seconds_total{pool}` — how often and how long
  callers waited for a free connection. Lag, not loss.
- `pgxpool_canceled_acquires_total{pool}` — callers that gave up waiting;
  each one was an RPC that failed.
- `pgxpool_new_conns_total`, `pgxpool_max_lifetime_destroys_total`,
  `pgxpool_max_idle_destroys_total` — connection churn; a steady rate is the
  pool's normal lifecycle, a spike is the database dropping connections.
- `pgxpool_total_conns`, `pgxpool_idle_conns`, `pgxpool_constructing_conns` —
  state gauges for the above.

## Background tasks

- `task_restarts_total{task="pubsub"}` — the LISTEN subscriber returned an
  error and was restarted after a backoff of about 5 s. It is the only task that is
  restarted in place, so it is the only label value that exists. A steady rate
  means the direct database connection is being reset repeatedly; long-polls
  fall back to their timeouts between restarts. The server and the cleaner are
  not counted here: their failure exits the process, which shows as a pod
  restart.
- `pg_job_lock_held{name="cleaner"}` — 1 on the replica that owns the
  retention cleaner, 0 elsewhere. Summed across replicas it should be exactly
  1; 0 for more than a minute means no replica is cleaning, more than 1 is a
  stale lock being stolen.
- `pg_job_lock_transitions_total{name,state}` — lock state changes
  (`held`, `lost`, `released`). A sustained rate is lock churn: the lock
  ping-ponging between replicas or a replica repeatedly losing its database
  connection.
- `pg_job_lock_restarts_total{name="cleaner"}` — the cleaner function
  returned an error and was restarted with backoff. The function returns nil
  on cancellation and never returns otherwise, so any increment here is
  unexpected and worth reading the logs for. A failed sweep is retried on the
  next tick without counting here.

## Readiness

- `health_check_up{name}` — 1 while the named readiness check passes. Both
  checks are optional: they are reported in the `/health/ready` body and never
  turn the probe red, so a replica is only pulled from the load balancer when
  the process itself is gone. `name="postgres"` at 0 means the query pool
  cannot reach the database or is starved; `name="schemas"` at 0 means the
  active generation lacks a `settings`, `messages` or `comments` schema and
  the validated writes of that usage are failing. Alert on both. There is no
  entry for the repository; `elephant_user_permission_lookups_total` is its
  signal.

## State gauges

`pgxpool_*` gauges are read on scrape from the pool's own statistics.
`pg_job_lock_held` is set on every lock state change and reports 0 on a
replica that does not hold the lock, not absence; the sum across replicas is
the meaningful number. `health_check_up` is set each time the readiness
handler runs, so it lags the underlying state by one probe interval.

## Not in place yet

There is no metric for how long pollers waited or how often a poll returned
on the timeout rather than on a notification, so a LISTEN connection that is
alive but not delivering shows only as `rpc_duration_seconds` for the poll
methods flattening against their timeouts. There is no eventlog lag or size
gauge. The log-derived validator reload counts are the only reload signal.

For the notification feed there is no gauge of rows or subscriptions held, no
measure of how far a subject's cursor trails its key, and no count of
`Ingest` calls that found no subscriber and wrote nothing: such a call
succeeds and counts nowhere but `rpc_protocol_responses_total`.
