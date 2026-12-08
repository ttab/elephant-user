# elephant-user — operations

For whoever is holding the pager or bringing up an environment: what the
service depends on, how it is deployed, what its data flows cost when they
stop, the order things have to happen in, and the failure modes with the
signal that shows each one. It does not explain how the code is built
([`architecture.md`](architecture.md)) or define the metrics
([`observability.md`](observability.md)).

| Document | What it settles |
|---|---|
| [`../README.md`](../README.md) | What the repository holds, how to build and run it, every configuration flag. |
| [`architecture.md`](architecture.md) | How the service is built: process model, data flow, subsystems, RPC surface and scopes. |
| [`observability.md`](observability.md) | Every metric the service exports and what a change in it means. |
| [`../CONTEXT.md`](../CONTEXT.md) | What the words mean: the service's own vocabulary. |
| [`adr/`](adr/0001-inbox-shared-row-with-per-reader-state.md) | Why a decision went the way it did, and what must not be reintroduced. |

## What the service is

One process with three halves that fail independently:

- **The API** — the Twirp and Connect services for settings documents, key-value properties,
  and system messages, and the Connect-only comments on repository
  documents, schema configuration, inbox and notification feed, the feed
  with its long-lived streams, all against Postgres. Stateless; every replica serves everything,
  and an open stream is held by the replica it landed on until it ends.
  The comments RPCs also ask elephant-repository for the caller's permission
  on the document, the one call the service makes to another service; without
  it they refuse and everything else keeps working.
- **The LISTEN connection** — one per replica, on a direct Postgres
  connection, waking long-poll handlers, notification streams and the schema
  validator. Without it the API keeps working but every long-poll takes its
  full timeout, streams send nothing live, and a schema change takes up to
  five minutes to reach the replica.
- **The retention cleaner** — one replica at a time, under a job lock,
  deleting old messages, feed rows and expired subscriptions twice a day.
  Without it nothing is lost; tables grow.

A cleaner failure stops the process, which is restarted rather than left
serving without retention. The LISTEN connection is restarted in place with a
5 s backoff when it fails, so a database blip does not take every replica
down at once.

## Components

| Repository | What it is to us |
|---|---|
| `ttab/elephant-user` | this service |
| `ttab/elephant-api` | the protobuf definitions and the generated Twirp and Connect code for the `user` package; the elephant client's TypeScript client is generated from the same source |
| `ttab/elephantine` | the shared framework: API server, auth middleware, job lock, LISTEN subscriber, metrics, graceful shutdown |
| `ttab/revisor` | the newsdoc schema validator the settings documents, messages and comment bodies are checked with |
| `ttab/elephant-repository` | the document platform; its `Documents.GetPermissions`, called with the caller's token, decides who may read and write a comment thread |
| `ttab/elephant-platform` | `setup db migrate`, the tool that applies this repository's migrations in hosted environments |
| Keycloak | the OIDC provider that issues the JWTs and defines the scopes |

## Deployment shape

| Role | Configuration | Runs |
|---|---|---|
| API replica | `CONN_STRING` (direct), optional `BOUNCER_CONN_STRING`, `DB_MAX_CONNS` (16), `OIDC_CONFIG`, `REPOSITORY_ENDPOINT`, `CORS_HOSTS`, TLS paths | the API, its own LISTEN connection, and a candidate for the cleaner lock |

There is one role. Replicas scale RPC throughput and long-poll fan-out; each
replica adds one LISTEN session to the direct database. The cleaner does not
scale — exactly one replica holds the `cleaner` lock and the rest wait — and
does not need to.

## Runtime dependencies

| Dependency | Needed for | Without it |
|---|---|---|
| Postgres, direct connection (`CONN_STRING`) | LISTEN/NOTIFY, and all queries unless a bouncer is configured | startup fails on the initial ping; at runtime every query fails and the `postgres` readiness entry reports it, but the probe stays green (see below) |
| Postgres via PgBouncer (`BOUNCER_CONN_STRING`, optional) | all queries when configured | same as above for queries; LISTEN is unaffected because it never goes through the bouncer |
| OIDC provider (`OIDC_CONFIG`) | discovery document and JWKS at startup, key refresh afterwards | startup fails; a running replica keeps validating with cached keys until a key rotates |
| elephant-repository (`REPOSITORY_ENDPOINT`, optional) | the caller's permissions on a document, for every `CommentsService` RPC but `ListMentions` | unset, those RPCs answer `permission_denied`; unreachable, `internal`, counted in `elephant_user_permission_lookups_total{outcome="error"}` |
| An active config generation with all three usages | validating `UpdateDocument`, `SendMessage`, `CreateComment`, `UpdateComment` | an RPC whose usage has no active schema fails as `internal`; readiness reports `schemas` failing but stays green |

Truly required to start: Postgres and the OIDC provider. Truly required to
serve every RPC: an active config generation and, for the comments RPCs, a
reachable repository. No readiness entry covers the repository; its signal is
the lookup counter.

## Endpoints and ports

| Port | Default | What is on it |
|---|---|---|
| API | `:1080` (`ADDR`) | `POST /twirp/elephant.user.<Service>/<Method>` (Twirp) and `POST /elephant.user.<Service>/<Method>` (Connect, also gRPC) for `Settings` and `Messages`; Connect only for the four v1 services (below); `GET /health/alive`, `GET /version` |
| API, TLS | `:1443` (`TLS_ADDR`), only when `TLS_CERT_PATH` is set | the same, over TLS |
| Profile | `:1081` (`PROFILE_ADDR`) | `GET /health/ready`, `GET /metrics`, `/debug/pprof/*`, `/debug/vars`, `/debug/bom` |

`CommentsService`, `ConfigurationService`, `NotificationsService` and
`InboxService` are served on Connect only, at
`POST /elephant.user.v1.CommentsService/<Method>`,
`POST /elephant.user.v1.ConfigurationService/<Method>`,
`POST /elephant.user.v1.NotificationsService/<Method>` and
`POST /elephant.user.v1.InboxService/<Method>`.

The plain listener speaks HTTP/1.1 and HTTP/2. An ingress in front of the
service has to route both the `/twirp/` prefix and the bare
`/elephant.user.` prefix (which covers `/elephant.user.v1.`), or Connect callers get the ingress's 404. The
profile port is internal and unauthenticated; it must not be exposed.

## Long-lived connections

`NotificationsService.Stream` holds one connection per open client for as
long as the client keeps it, the first RPC here that does. How it works is in
[architecture.md](architecture.md#the-notification-stream); what follows is
what it asks of the infrastructure.

- **The ingress idle timeout.** The hosted API ingress is an AWS ALB with the
  default 60 s idle timeout; nothing in helm-elib or helm-elephant sets
  `load-balancer-attributes`, and it does not buffer responses. `/` is routed
  as a prefix, so the Connect path needs no ingress change.
- **The keepalive is what keeps a quiet stream open.** A stream with nothing
  to send sends a `Keepalive` after `STREAM_KEEPALIVE` (20 s) of silence,
  well inside the 60 s. If the interval is raised past the idle timeout, or
  something in front of the service has a shorter one, quiet streams are cut
  by the proxy and the client sees the connection drop with no code.
- **A deploy drains the streams.** On shutdown the API server cancels every
  open stream before it stops listening, and each ends with `unavailable`; the
  client reopens it against another replica and replays from its cursor. The
  server then waits up to 10 s for the handlers to return. A rolling deploy
  therefore shows as every stream on the old pod reconnecting at once:
  `rpc_streams_active` drops on that pod and rises on the others, and
  `elephant_user_stream_notifications_sent_total{reason="replay"}` jumps.
- **A token expiring ends its stream** with `unauthenticated`, and the client
  reopens it with a fresh token. Streams therefore last at most a token
  lifetime; `rpc_stream_duration_seconds` clustered at that lifetime is normal.
- **Watch the first stage rollout from a browser.** It is the live check of
  the ingress: open the elephant client, leave a stream quiet for ten
  minutes, and confirm in the network panel that it is still open and
  receiving keepalives. If it drops, the fix is an idle timeout annotation on
  the ingress group, not a code change.

## Data flows

### 1. A settings write, and the client that sees it

```
elephant client ── UpdateDocument ──► replica A
                                       │ scope user (+ doc_admin for shared owner)
                                       │ validate against the settings schema
                                       │ BEGIN
                                       │   upsert user, upsert document (version+1)
                                       │   UPDATE sequence_counter 'eventlog' +1 RETURNING  ← row lock
                                       │   INSERT eventlog (id, owner, kind, key, version)
                                       │   pg_notify('event_log_update', {id, owner})
                                       │ COMMIT ── notification delivered to every LISTENer
                                       ▼
   Postgres ──NOTIFY──► replica B's subscriber ──► FanOut ──► the PollEventLog handler
                                                              whose owner set contains the owner
                                                              and whose cursor is below the id
                                                              └─ re-reads eventlog, returns entries
```

The operational weight is on the counter row: every settings and property
write in the whole system serialises on it for the tail of its transaction.
That is microseconds at this service's volume, and it is what makes the
`after_id` cursor safe. If writes ever back up, this lock is the first thing
to look at in `pg_stat_activity`.

The notification is a wakeup only. Replica B re-reads before answering, so a
lost notification costs one 30-second wait and nothing else.

### 2. An inbox send

```
sender ── InboxService.SendMessage(recipient, payload) ──► replica
                                              │ scope user; unit/org recipient: doc_admin + membership
                                              │ validate against the inbox schema
                                              │ SELECT id FROM inbox_message WHERE (recipient, uuid)   ← retry? answer that id
                                              │ BEGIN
                                              │   UPDATE sequence_counter ... WHERE name = 'inbox' RETURNING  ← first lock
                                              │   SELECT ... WHERE (recipient, uuid)                  ← lost a race? answer that id
                                              │   INSERT inbox_message (id, uuid, recipient, payload)
                                              │   upsert notification_sequence(recipient)              ← last lock
                                              │   INSERT notification (received, meta id); pg_notify('notification_update')
                                              │ COMMIT
                                              ▼
                                   readers list with ListMessages, newest first,
                                   across their sub, org and units, and follow
                                   the received rows on Stream
```

Every send serialises on the one counter row, which is what makes the
`(recipient, uuid)` check race-free and the ids commit-ordered across all
recipients. A retried send after a lost response is answered with the
existing message; the same uuid with a different payload is refused. A
`SetReadState` or `HideMessage` by one member writes that member's
`inbox_message_state` row on the one message the id names, and only when the
state changes; then, in the same transaction, it takes the member's own
sequence row and writes a `read`, `unread` or `hidden` feed row under it,
carrying the message id. Readers are woken only through the feed: there is
no inbox poll and no inbox NOTIFY channel of its own.

### 3. Schema activation

```
operator (schema_admin) ── RegisterConfigGeneration(schemas, activate) ──► any replica
                                                                            │ dry-run build a validator per usage
                                                                            │ store schemas + generation (idempotent on the set)
                                                                            │ if activate: flip the single active row
                                                                            │ pg_notify('schema_update')
   every replica's validator reload loop ── wakes ── loads active schemas ── swaps validators
                                          (or the 5-minute recheck, if the notification was missed)
```

Activation is atomic across the fleet in the sense that every replica swaps
to the same generation; it is not simultaneous. For up to five minutes, in
the worst case, two replicas can validate against different generations.

### 4. Retention

```
every CLEANUP_INTERVAL (12h), on the replica holding job lock "cleaner":
  DELETE FROM message        WHERE created < now() - 2 weeks
  DELETE FROM inbox_message  WHERE created < now() - 6 months
  DELETE FROM notification_subscription WHERE expires_at <= now()
  DELETE FROM notification   WHERE created < now() - NOTIFICATION_RETENTION (180 days)
    (the two feed steps 1000 rows a statement, repeated until one deletes fewer)
```

The first sweep runs as soon as a replica acquires the lock, so a deploy
never postpones retention. `message_write_lock` rows are never deleted, so a
recipient's ids keep counting up after their old messages are gone. Consumers should not treat
`after_id` gaps at the low end as missing messages. The same holds for
`notification_sequence`: never deleted, so a key's ids never restart. The
feed steps count what they delete in
`elephant_user_cleaner_deletions_total{item}`.

Comment writes make thread subscriptions, one per author and mentioned user
per thread (flow 5), so `notification_subscription` grows with comment
traffic and shrinks only as they expire after `THREAD_SUBSCRIPTION_TTL`. The
subscription deletions in `elephant_user_cleaner_deletions_total{item}`
should follow the comment volume about that long later, and
`ListSubscriptions` for a heavy commenter shows whether the growth stays
bounded.

### 5. A comment write

```
editor ── CreateComment(uuid, thread_uuid, document_uuid, payload) ──► replica
                          │ scope user
                          │ thread exists? its document decides; else document_uuid
                          │ GetPermissions(document) on elephant-repository   ← caller's token,
                          │   write granted? else permission_denied              cached 30 s
                          │ validate against the comments schema, inline id check
                          │ BEGIN
                          │   SELECT comment_thread FOR UPDATE                  ← the only row lock
                          │     missing: INSERT ... ON CONFLICT DO NOTHING, lock again
                          │   INSERT comment ON CONFLICT DO NOTHING             ← retry? answer it
                          │   bump thread updated (reopen if resolved)
                          │   upsert thread subscriptions: author + mentions     ← row writes, subject order
                          │   keys per event: matching subscribers + mentions - actor
                          │   insertNotifications, created (then reopened)      ← sequence rows, sorted, last
                          │ COMMIT                                              ← feed rows commit with it
                          ▼
              notification_update {key, id} per row; streams of those keys send it
```

The weight here is outside the database: every comments RPC but
`ListMentions` waits for the repository on a cache miss, so a slow repository
is a slow comments API. Posts to one thread serialise on its row, which is
microseconds. Nothing is retained or swept: comments and deleted comments stay
until something else removes them.

A post subscribes its author and the users it mentions to the thread for
`THREAD_SUBSCRIPTION_TTL` (`--thread-subscription-ttl`, 14 days), refreshed
on every later post or mention; an edit refreshes its author and subscribes
the newly mentioned. An explicit unsubscribe from the thread therefore holds
until they next post, edit a comment or are mentioned. The cleaner skips a subscription row a post is refreshing and
gets it on its next sweep; the cleaner never waits on a post, so the two
cannot deadlock.

### 6. An ingested event, and the stream that delivers it

```
producer (user_notify) ── Ingest(document_uuid, kind, event_uuid, recipient?) ──► replica A
                          │ recipient set? keys = [recipient]
                          │ else keys = live subscribers matching kind and refs  ← may be none: nothing written
                          │ BEGIN
                          │   drop keys that already have event_uuid             ← retry? nothing new
                          │   upsert notification_sequence per key, sorted       ← row locks, last
                          │   INSERT notification per key
                          │   pg_notify('notification_update', {key, id}) per row
                          │ COMMIT
                          ▼
   every replica's LISTEN ──► FanOut ──► Stream handlers whose key set contains the key
                                          └─ read that row, send it, bump notification_cursor
```

A row is written whether or not anyone has a stream open, and a stream that
was not open gets it from its next replay or the client's list. Writers to
different keys never wait for each other; writers to one key serialise on its
sequence row for the tail of their transaction. A busy document fans out to
its subscriber count in rows, all in one transaction.

## Single-leader work

| Lock | Does | When nobody holds it |
|---|---|---|
| `cleaner` | the retention sweep above, feed rows and expired subscriptions included | tables grow; nothing is lost; `sum(pg_job_lock_held{name="cleaner"})` is 0 |

## Where state lives

Everything is in Postgres and Postgres is authoritative for all of it.

| Table | Holds | Notes |
|---|---|---|
| `user` | every settings owner and system-message recipient ever seen, with its kind | FK target for `message`; inbox rows do not reference it; rows are never deleted |
| `document`, `property` | settings state | current version only, no history |
| `eventlog` | the change stream over documents and properties | ids from `sequence_counter`; never contains payloads |
| `sequence_counter` | the `eventlog` and `inbox` id counters | one row each; `eventlog` must equal `MAX(eventlog.id)` after migration 004 |
| `message` | system messages by `(recipient, id)` | retention 2 weeks |
| `inbox_message` | one row per inbox message, `id` global, unique `(recipient, uuid)` | retention 6 months |
| `inbox_message_state` | one reader's `is_read`/`hidden` per message | absent means unread and visible; cascades with the message |
| `comment_thread` | one row per thread, keyed by the client's uuid, with the repository document it is on | no FK to the document; never deleted |
| `comment` | one row per comment, payload and derived `mentioned` | a deleted comment keeps its row and payload; no retention |
| `message_write_lock` | per-recipient id counters for `message` | never cleaned |
| `notification` | the feed: one row per event and key (user, unit or org uri), unique `(key, event_uuid)` | ids per key from `notification_sequence`; retention `NOTIFICATION_RETENTION` (180 days) |
| `notification_sequence` | per-key id counters for `notification` | never cleaned |
| `notification_cursor` | a subject's delivered position per key | moves forward only; set to the key's last sequence id when a unit or org key is first streamed; rows for keys a token no longer carries are left |
| `notification_subscription` | a subject's interest in a document, keyed on subject, document, kind prefix, ref uuid and `doc_only`; `expires_at` null for permanent | expired rows deleted by the cleaner; comment writes add thread subscriptions |
| `document_schema`, `config_generation`, `config_generation_schema`, `deprecation` | schema configuration | exactly one generation is active |
| `job_lock` | the cleaner lock | rows are transient |
| `schema_version` | tern's migration marker | |

Two things are cached in the process: the validators, rebuilt from
`document_schema` on every reload, and the repository's permission answers,
kept 30 s per subject and document and lost on restart.

## Migrations

Migrations live in `schema/` as tern files and are applied by elephant-platform
(`go run ./cmd/setup db migrate`) in hosted environments and by `mage
sql:migrate` locally. **The service never migrates its own schema.** The
migrations are embedded in the binary for the tests and the platform tooling,
and nothing in the service reads them at startup. The `--migrate-db` flag that
did was removed in v1.6.0.

`schema/004_sequence_counter.sql` (v1.4.0) is the one migration that needs a
service window, because old and new code cannot share the schema in either
direction: old code inserts without an id and fails on the new table, new
code inserts an explicit id and fails on the old identity column.

```
1. scale the deployment to 0
2. go run ./cmd/setup db migrate                       (elephant-platform)
3. gate:
     SELECT version FROM schema_version;               -- 4
     SELECT value = (SELECT COALESCE(MAX(id), 0) FROM eventlog)
     FROM sequence_counter WHERE name = 'eventlog';    -- true
4. deploy the new version, scale up
5. smoke-test: one settings write, one PollEventLog
```

The gate in step 3 exists because a counter seeded below the real maximum
wedges every eventlog write permanently (each one retries the same duplicate
id). The migration takes the table lock before seeding, so it cannot happen
when nothing is writing; the check is belt and braces. Rollback (`mage
sql:rollback 3` locally, the platform equivalent hosted) needs a window for
the same reason. Rehearse both directions on staging in one session.

`schema/005_inbox_broadcast.sql` (v1.7.0) drops and recreates `inbox_message`
with a global id and a `(recipient, uuid)` key, adds `inbox_message_state`,
seeds `sequence_counter('inbox')` at 0 and removes the inbox rows from
`message_write_lock`. **Every existing inbox row is discarded**: the old
per-recipient ids cannot be renumbered into one id space without inventing
an order, and the inbox has had no callers. Before running it in production:

```
SELECT count(*) FROM inbox_message;                    -- expected 0
```

A non-zero count is a conversation, not a blocker, since nothing reads
those rows. Run the migration before the deploy; no service window is
needed because no caller is affected, but old code cannot write the new
table, so do not deploy first. Rollback recreates the old table, empty.

`schema/006_comments.sql` (v1.9.0) adds the `comment_thread` and `comment`
tables and the `comments` value of `schema_usage`. It touches no existing
row and old code ignores what it adds: run it before the deploy, no service
window. Deployed without it, every comments write and read fails as
`internal`. Postgres cannot drop an enum value, so a rollback drops the two
tables, and every comment with them, and leaves `comments` in the type; the
migration adds it with `IF NOT EXISTS` and can run again on top of it.

`schema/007_notifications.sql` (v1.11.0) adds the notification feed tables:
`notification`, `notification_sequence`, `notification_cursor` and
`notification_subscription`. It touches no existing row and old code ignores
what it adds: run it before the deploy, no service window. A rollback drops
the four tables, and every notification, subscription and cursor with them.

`schema/008_notification_key_created.sql` (v1.11.0) adds the index
`notification_key_created_idx` on `notification (key, created DESC, id
DESC)`, which serves `ListNotifications`. It changes no row and no code
depends on it: run it before or after the deploy, no service window. A
rollback drops the index.

`schema/009_subscription_dimensions.sql` (v1.11.0) adds the `kind_prefix`,
`ref_uuid` and `doc_only` columns to `notification_subscription` and widens
its primary key to them. The defaults keep every existing row a broad
subscription, every event on its document. Run it before the deploy, no
service window: deployed without it, the subscription RPCs, `Ingest`
without a recipient and every comment write fail as `internal`. A rollback
first deletes every narrowed subscription, since the old primary key cannot
hold two rows for one subject and document, then restores the key and drops
the columns. A build older than this release cannot subscribe once 009 has
run, since its upsert targets the old primary key, which matters only where
a feed build was already running.

`schema/010_inbox_usage.sql` (v1.12.0) renames the `messages` value of
`schema_usage` to `inbox`, in place: every registered schema with that usage
keeps it under the new name, so every generation, the active one included,
keeps working and nothing has to be registered again. Run it right before the
deploy; no service window, but the old build misbehaves until the new one is
up, since it still asks for usage `messages`: `RegisterConfigGeneration`
refuses any generation that carries the inbox schema, which is every
generation (a re-registration of the stored schema is `invalid_argument`, a
new version `internal`), the config reads report the inbox schema's usage
as unspecified, and at its next schema reload, a NOTIFY or the five-minute
recheck, an old pod loses its inbox validator and answers inbox sends with
`internal` until it is replaced. Settings and comments validation are
unaffected. Register nothing between the migration and the rollout. A
rollback renames the value back, with the same effects mirrored on the new
build.

A local development database written by a pre-release build of the feed may
hold mention refs with the user uri in `uuid`, which the service refuses to
read; recreate it (`mage sql:dropDB && mage sql:db && mage sql:migrate`)
rather than expect the service to read them.

The `job_lock` table is elephantine's; `schema/vendor.json` declares that and
`001_messages.sql` asserts it created the table by hand
(`-- covers:`). `go test ./schema/` fails when elephantine ships a migration
this service has not taken.

## Bootstrap order — read this before starting a new environment

1. Postgres exists and the migrations are applied (`go run ./cmd/setup db
   migrate` in elephant-platform, or `mage sql:db && mage sql:migrate`
   locally).
2. Keycloak knows the scopes: `user`, `doc_admin`, `schema_admin`,
   `schema_read`, `user_notify`. Grant `user_notify` to the client-credentials
   clients of the producers that ingest notification events, such as
   elephant-wires, and to nothing else: it is the only scope `Ingest` accepts,
   and a token holding it can write a row under any key. Commenting also needs a repository document scope on the
   caller's token, since the repository refuses `GetPermissions` without one:
   a client on client credentials that is to comment, such as an agent, needs
   `doc_read` or a broader document scope as well as `user`.
3. `REPOSITORY_ENDPOINT` points at elephant-repository and is reachable from
   the pods. The repository needs nothing for this: the caller's own token is
   forwarded, and this service holds no credentials of its own.
4. Deploy. The service starts with no active generation; `/health/ready` is
   green with `schemas` reported as failing.
5. Register and activate the initial generation with a `schema_admin` token:
   `RegisterConfigGeneration` with the three seed schemas
   `se.ecms.user.settings@v1.1.0`, `se.ecms.user.inbox@v1.0.0` and
   `se.ecms.user.comments@v1.0.0` (the versions are in
   `EmbeddedConfigSchemas`, the specs are the embedded files in `internal/`)
   and `activate: true`. See
   [Common operations](#common-operations).
6. Route traffic.

Out of order: traffic before step 5 means every `UpdateDocument`,
`SendMessage`, `CreateComment` and `UpdateComment` fails with an internal
error until the generation is active. Nothing is lost, since the writes are
refused rather than dropped, but the elephant client shows failed saves.
Without step 3, every comments RPC but `ListMentions` answers
`permission_denied`.

## Failure modes

### Settings saves fail with an internal error, everything else works

`UpdateDocument` and `SendMessage` return `internal` and the log says
`no active schema for usage "settings"` (or `"inbox"`). No generation is
active, or the active one lacks a usage. `CreateComment` and `UpdateComment`
fail the same way with `"comments"`. The `schemas` readiness entry requires
all three usages, so an environment whose active generation predates the
comments schema reports it as failing until a generation with
`se.ecms.user.comments` is activated.

Signal: `health_check_up{name="schemas"} == 0`; `rpc_responses_total{method="UpdateDocument",status="500"}`.

Action: `GetActiveConfigGeneration` to see what is active;
`ListConfigGenerations` to find the intended one; `ActivateConfigGeneration`
or register a generation that covers every usage.

### Every comments RPC is refused with `permission_denied`

The service is not asking the repository, or the repository refuses the
token. With `REPOSITORY_ENDPOINT` empty no lookup is made at all and every
document check fails closed. A token without a repository document scope
(`doc_read`, `doc_read_all`, `doc_write`, `doc_delete`, `doc_admin`) is
refused by the repository before it reads the ACL, and that refusal is
answered as nothing granted; typical for an agent or another client on client
credentials that has `user` only. If neither, the ACL really does not grant
the caller the document.

Signal: `elephant_user_permission_lookups_total` not moving while
`rpc_requests_total{service="CommentsService"}` does means the endpoint is unset;
`outcome="denied"` rising means tokens without a document scope.

Action: set `REPOSITORY_ENDPOINT`, or grant the client `doc_read` (or the
document scope it should have) in Keycloak. A refusal is cached for 30 s, so
a fixed token is let in within that window.

### CommentsService RPCs fail with an internal error while the rest of the API works

The permission lookup is failing: the repository is down, unreachable,
answering errors, or slower than the 5 s client timeout. Failed lookups are
not cached, so every call retries the repository and the RPCs recover as soon
as it does. `ListMentions` keeps working because it checks no document.

Signal: `elephant_user_permission_lookups_total{outcome="error"}` rising;
`client_requests_total{client="repository"}` by `code` and
`client_request_duration_seconds{client="repository"}` say whether it is
refusing or slow.

Action: this is the repository's incident, not this service's; check
`REPOSITORY_ENDPOINT` resolves from the pod if the repository itself is
healthy.

### A user who was just given access to a document still cannot comment

Permission answers, refusals included, are cached for 30 s per subject and
document and not extended by use. An ACL change reaches the comments RPCs
within that window, in both directions: a user who lost access keeps it for
as long. Expected; nothing to do but wait 30 s. A restart clears the cache of
that replica only.

### A settings change does not show up in another tab for 30 seconds

Long-polls are returning on timeout instead of on notification. Either the
replica's LISTEN connection is down (the subscriber logs `listener ping
timeout, reconnecting` and recovers by itself within 7 minutes), or the
subscriber is going through PgBouncer in transaction-pooling mode, where
LISTEN never works.

Signal: `rpc_duration_seconds{method="PollEventLog"}` p50 pinned at 30 s
across all pollers while writes are happening; `pg_job_lock_transitions_total`
churning at the same time points at the database connection rather than the
listener.

Action: check that `CONN_STRING` is a direct connection and not the bouncer's.
If it is, restart the replica; if the ping timeouts recur, the network path
between the replica and Postgres is dropping idle connections.

### A schema was activated and one replica still rejects the new type

The replica missed the `schema_update` notification and has not hit its
5-minute recheck yet. Expected for up to five minutes; a problem after that.

Signal: `elephant_user_schema_refresh_failure_count` in the logs for that
replica means the reload runs and fails (the generation cannot be loaded);
nothing in the logs means the reload never ran, which is the LISTEN failure
above.

Action: wait out five minutes, then treat as the LISTEN failure. If reloads
fail, the generation itself is broken; the dry-run at registration should
have prevented it, so read the error — it names the schema.

### The `postgres` readiness entry is failing

The replica cannot ping the database it runs queries against, or cannot get a
connection out of its pool in time. The probe stays 200 on purpose: readiness
checks here are all optional. A starved pool would otherwise fail the probe on
every replica at once and pull the whole service out of the load balancer
while it was still answering most requests, which has happened elsewhere in
the fleet. The check is a signal, not a gate.

Signal: `health_check_up{name="postgres"} == 0`; `pgxpool_canceled_acquires_total`
and `pgxpool_empty_acquire_wait_seconds_total` rising alongside it say
starvation, a flat pool says the database or network.

Action: starvation means the pool is too small for the load — raise
`DB_MAX_CONNS` (default 16) and check the bouncer's per-client limit. If the
pool is idle, this is Postgres or the network, not the service; if only one
replica shows it, its node.

### Readiness is green but the pod keeps restarting

The cleaner task returned an error (the job lock could not be created or gave
up), or the API server itself failed to listen. The process exits by design so
the failure is loud.

Signal: pod restart count; the last log line before exit, `failed to run
application`, names the task. `task_restarts_total` does not move for these:
it counts only the subscriber, which is restarted in place.

Action: read that log line. `run cleaner job lock` errors are the job lock's
ping or acquire failing against the database.

### Long-polls time out in bursts and `task_restarts_total{task="pubsub"}` climbs

The LISTEN connection keeps failing with an error the subscriber does not
reconnect from by itself (a reset connection rather than a silent one), and
the err-group restarts it every 5 s. Between restarts, pollers on this replica
wait out their timeouts. Usually a database failover or restart in progress.

Signal: `task_restarts_total{task="pubsub"}` rate; `listener` errors in the
log; `pgxpool_new_conns_total` spiking at the same time.

Action: none if it stops within a minute of the database recovering. If it
continues, the direct connection string points at something that keeps
dropping sessions.

### Every write is failing with a duplicate key on `eventlog_pkey`

The `sequence_counter` value is below `MAX(eventlog.id)`. This can only
happen if a migration was run against a live database without the window, or
someone edited the counter. It is permanent until fixed: each write retries
the same duplicate id.

Signal: `rpc_responses_total{status="500"}` for `UpdateDocument`,
`SetProperties`, `DeleteDocument`, `DeleteProperties` all at once; logs say
`duplicate key value violates unique constraint "eventlog_pkey"`.

Action:

```sql
UPDATE sequence_counter SET value = (SELECT COALESCE(MAX(id), 0) FROM eventlog)
WHERE name = 'eventlog';
```

### A client gets 401 where it used to get 403

Since v1.4.0 an invalid or missing token is `unauthenticated` (401);
`permission_denied` (403) is reserved for a valid token without the scope.
An ingress rule, dashboard or client retry policy keyed on 403 for bad tokens
reads 401 now. Not a fault; a contract change to update the consumer for.

### Two admins edited the same shared document and one edit vanished

`UpdateDocument` is last-writer-wins with no version check. The second save
overwrote the first; the eventlog shows both versions. Known limitation; an
`if_match_version` request field is the fix if shared-document editing grows.

### Notification streams drop about once a minute

Something in front of the service closes quiet connections before the
keepalive arrives: `STREAM_KEEPALIVE` raised past the ingress idle timeout
(60 s on the ALB), or a proxy with a shorter one. The client sees the stream
cut without an RPC code and reopens it, so delivery still works, but every
reopen is a replay.

Signal: `rpc_stream_duration_seconds{method="Stream"}` bunched at about the
idle timeout instead of at the token lifetime; `elephant_user_stream_keepalives_total`
at zero with streams open means no keepalive is being sent at all.

Action: keep `STREAM_KEEPALIVE` well under the shortest idle timeout on the
path, or raise the ingress idle timeout with an annotation on the ingress
group. No code change.

### Every stream on a replica reconnects at once

A deploy or a scale-down drained the replica: its streams ended with
`unavailable` and the clients reopened them elsewhere. Expected on every
rollout. Streams also end with `unauthenticated` when their token expires,
spread over time rather than at once.

Signal: `rpc_streams_active{method="Stream"}` falling on one pod and rising on
the others; `elephant_user_stream_notifications_sent_total{reason="replay"}`
jumping; `rpc_protocol_responses_total{method="Stream",code="unavailable"}`.

Action: none. Streams that end with `internal` instead are a failed query or
send; read the log for the handler's error.

### A subscribed user gets no notification for a document

Work from the write back. A producer that is refused never writes:
`Ingest` without `user_notify` is `permission_denied`. An `Ingest` for a
document with no live, matching subscriber writes nothing and still
succeeds, so an expired subscription, or a narrowed one the event does not
match (another kind prefix, a ref on an event to a document-only
subscription), looks exactly like a producer that sent nothing. The rule is
under [The notification feed](architecture.md#the-notification-feed). The
actor of a comment write never gets a row for their own change. If the row
exists, it reached the list; a row the stream did not push is the LISTEN
connection, below.

Signal: `elephant_user_notifications_written_total{family}` for the producer;
`rpc_protocol_responses_total{method="Ingest"}` by `code` and `client_id`;
`ListSubscriptions` for the user, with a `doc_admin` token for someone else.

Action: check the subscription exists, has not expired and matches the
event's kind and refs, then that the producer's client holds `user_notify`.

### Notifications show in the list but never arrive live

The streams on a replica are not being woken: its LISTEN connection is down
or flapping, the same failure that pins long-polls at their timeout. Rows are
written and listed; only the push is missing. Each reconnect makes the open
streams re-read their keys, so what was missed is sent once the connection is
back.

Signal: `elephant_user_stream_notifications_sent_total{reason="live"}` flat
while `elephant_user_notifications_written_total` counts and streams are open;
`task_restarts_total{task="pubsub"}`.

Action: as for the long-polls under
[A settings change does not show up in another tab for 30 seconds](#a-settings-change-does-not-show-up-in-another-tab-for-30-seconds).

## What to watch, in order

1. `rpc_responses_total{status="500"}` rate — the service's own failures;
   everything in the catalogue above shows up here first.
2. `health_check_up{name="schemas"}` — 0 means validated writes are failing
   while the pod looks healthy.
3. `sum(pg_job_lock_held{name="cleaner"})` — must be 1; 0 for long means the
   cleaner is not running anywhere.
4. `rpc_duration_seconds{method=~"Poll.*"}` p50 against the 30 s timeout —
   pinned at the timeout while writes flow means notifications are not
   arriving; `task_restarts_total{task="pubsub"}` says whether the subscriber
   is fighting to reconnect.
5. `pgxpool_empty_acquire_wait_seconds_total{pool="main"}` — connection
   queuing; the pool is 16 by default, and this is the number that says
   whether that is right for the load.
6. `rpc_streams_active{method="Stream"}`: open notification streams per
   replica. It should follow the number of open clients; one that does not
   fall after the pods it was on are gone is a leak.

## Common operations

**Register and activate the seed schemas.** Needs a token with `schema_admin`.
The request is a `RegisterConfigGenerationRequest` with the three embedded
constraint sets as `spec` strings, `usage` set to `SCHEMA_USAGE_SETTINGS`,
`SCHEMA_USAGE_INBOX` and `SCHEMA_USAGE_COMMENTS`, and `activate: true`:

```sh
curl -sS -X POST "$USER_API/elephant.user.v1.ConfigurationService/RegisterConfigGeneration" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d @generation.json
```

Registering the same set again returns the existing generation; it is safe to
re-run.

**Change a registered schema.** A schema is immutable per name and version:
registering a different spec under an existing pair is refused as
`invalid_argument` (schema mismatch). So an edit to an embedded file comes
with a version bump in `EmbeddedConfigSchemas`, and the release notes say
which schema moved. After deploying that release, register a generation that
lists every schema the new one should cover: the changed schema with its new
version and its spec, and each unchanged schema by name and version only (a
stored schema needs no spec). Activate it, or `ActivateConfigGeneration`
afterwards. Documents are validated against the active generation on write
only; a document's own `schema_version` is the client's label and is not
checked, so existing documents are unaffected until they are next written.
Until the new generation is active, writes that need the new declarations are
refused as validation errors. Give the generation a `description` that says which
schema moved to which version and why (`settings v1.1.0: core/wire-title-display
meta block on wire panes`): it is set once at registration, is not part of the
generation's identity, and the list is the only history there is. Generation ids
are an identity column and are not dense: they differ between clusters and can
jump by 32 after an unclean Postgres restart (sequence WAL pre-allocation), so
always activate an id read back from `ListConfigGenerations`, never one
remembered from another environment.

**See what is active.** `GetActiveConfigGeneration` with an empty request
(`schema_read` suffices); `ListConfigGenerations` for the history.

**Enforce a deprecation.** Check `elephant_user_deprecations_total{label}` has
been flat for as long as you need, then `UpdateDeprecation{label, enforced:
true}`. Uses of the construct become validation errors on every replica
within seconds (notification) or five minutes (recheck).

**Run a migration.** See [Migrations](#migrations); 004 needs a window.

**Change how often retention runs.** `CLEANUP_INTERVAL` (a Go duration,
default `12h`). The sweep is cheap; there is no reason to make it more
frequent than hourly.

## Security

Inbound: every RPC needs a bearer JWT from the configured OIDC provider.
Scopes and what they grant:

| Scope | Grants |
|---|---|
| `user` | `Settings`, `Messages` and `InboxService` on the caller's own data, shared docs and inbox messages to its org or units; sending messages to a user; `CommentsService`, with a document permission; `NotificationsService` but `Ingest` |
| `doc_admin` | writing settings documents owned by, and sending inbox messages to, an org or unit the caller belongs to; deleting another author's comment on a document the caller may write |
| `schema_admin` | registering and activating config generations, toggling deprecations |
| `schema_read` | reading generations, schemas and deprecations |
| `user_notify` | `Ingest` only: writing feed rows for a document's subscribers or under a named user, unit or org key; no other scope does |

The scopes do not decide comment access: the repository does, from the
document's ACL and the caller's own document scopes, so a token that is to
comment needs a repository document scope such as `doc_read` beside `user`
(see [Bootstrap order](#bootstrap-order--read-this-before-starting-a-new-environment)).
A `schema_admin` token also administers schemas on elephant-repository; the
scope is shared by design. Identity is claims only — the service has no
directory and trusts `org` and `units` as the token states them. Sent
and pushed messages record the token's `sub` as `created_by`, so a sender
cannot impersonate another sender, but any `user` token can send to any user
recipient.

Outbound: the OIDC discovery document and JWKS at startup and on key
rotation, and, when `REPOSITORY_ENDPOINT` is set, `GetPermissions` calls to
elephant-repository carrying the caller's own bearer token. The service holds
no token of its own for the repository. Nothing else leaves the process.
Secrets are the database connection strings and, if a confidential client is
configured, the OIDC client secret; all arrive as environment variables. The profile port is
unauthenticated and internal only.

## Not in place yet

- **A retried `PushMessage` duplicates.** System messages carry no identity
  a retry could be matched on; the RPC is frozen and goes away with the
  notification stream. `SendMessage` is idempotent on the payload uuid.
- **A row written as a stream starts can wait for the next one.** The
  stream's fan-out listener registers on its own goroutine while the replay
  reads the cursors. A row committed after the replay has read its key but
  before the listener is in place, a window of microseconds, gets no wakeup
  on that stream. It is not lost: the next wakeup on the key reads forward
  and sends it, and a reconnect replays it. Closing the window needs a
  synchronous registration call on elephantine's fan-out, whose `Listen`
  registers and then blocks, so that the stream can register before the
  replay. Not done yet.
- **No mute.** Unsubscribing from a thread holds only until the user posts
  or is mentioned there again, which subscribes them anew; there is no way
  to decline a thread or a document for good.
- **One event cannot reach both a ref subscriber and a document-only
  subscriber.** Any ref makes an event miss document-only
  subscriptions, so a producer picks one audience per event; see
  [ADR-0004](adr/0004-subscriptions-narrow-on-the-document.md).
- **Unit and org keys carry only inbox sends and `Ingest`.** Settings and
  system messages write no feed rows yet; the only unit or org rows come from
  an inbox send to the unit or org, or an `Ingest` that names the key.
- **No acks.** A push that never reached the client is not resent on that
  stream; the client lists on start, and that is the recovery.
- **No readiness entry for the repository.** An unset or unreachable
  `REPOSITORY_ENDPOINT` shows only in the comments RPCs and
  `elephant_user_permission_lookups_total`.
- **Twirp is still served** for `Settings` and `Messages`. The `/twirp/`
  mount goes in the next major release, once `rpc_protocol_responses_total{protocol="twirp"}` is zero for
  every method and the remaining `client_id`s have been told.
