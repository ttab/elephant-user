# Changelog

All notable changes to elephant-user from v1.0.0 onwards are documented here.
Entries are derived from the release tags; the linked pull requests hold the
detail. Earlier history is not reconstructed.

## [v1.13.0] - Unreleased

**Breaking (comments and configuration API):** the eight comment RPCs and
the seven configuration RPCs are no longer served at
`/twirp/elephant.user.Comments/`, `/elephant.user.Comments/`,
`/twirp/elephant.user.Configuration/` or `/elephant.user.Configuration/`.
They are at `/elephant.user.v1.CommentsService/` and
`/elephant.user.v1.ConfigurationService/`, Connect (and gRPC) only, with the
same request and response shapes. Callers switch to the `userv1connect`
clients of elephant-api; the bootstrap call in
[Common operations](docs/ops.md#common-operations) and the bruno collection
follow. The `rpc_*` metrics label them `CommentsService` and
`ConfigurationService`.

Changes:

- `Comments` and `Configuration` move to `elephant.user.v1` as
  `CommentsService` and `ConfigurationService`, served on Connect only;
  `Settings` and `Messages` stay on both stacks. (#121)
- Dependency upgrades: elephant-api to v0.35.0 and the runtime image to
  alpine 3.25. (#121)

## [v1.12.0] - 2026-12-07

**Breaking (inbox API):** the inbox moves from the `Messages` service to
`elephant.user.v1.InboxService`, served on Connect only
(`POST /elephant.user.v1.InboxService/<Method>`, no Twirp mount):
`SendMessage`, `GetMessage`, `ListMessages`, `SetReadState` and
`HideMessage` replace `PushInboxMessage`, `ListInboxMessages`,
`UpdateInboxMessage` and `DeleteInboxMessage`. A message's handle is its
`id`, as `SendMessage` answers it, `ListMessages` lists it and a feed row's
meta carries it: `GetMessage`, `SetReadState` and `HideMessage` take `id`
and act on that one message. A document sent to two of a reader's owners,
say their unit and themselves, is two messages with two read states;
collapsing them on the payload uuid is the client's business. A `recipient`
that is not a user, unit or org uri is `invalid_argument`, as for `Ingest`.
A hidden message is `not_found` to `GetMessage` and `SetReadState`, and
hiding it again changes nothing. `PollInboxMessages` is gone without a
replacement RPC: clients follow the inbox on `NotificationsService.Stream`,
where a send, a read-state change and a hide each write a feed row (below).
The `inbox_message_update` and `inbox_state_update` NOTIFY channels are
gone. The inbox had no callers. See
[Inbox messages](docs/architecture.md#inbox-messages).

**Breaking (schemas):** the `messages` schema usage is renamed `inbox`
(`SCHEMA_USAGE_INBOX`, same number), and the seed schema
`se.ecms.user.messages` is now `se.ecms.user.inbox`. Registered generations
keep working through migration 010. A new environment registers
`se.ecms.user.inbox@v1.0.0` with `SCHEMA_USAGE_INBOX`. The new seed requires
the payload `uri` to be `core://inbox-message/<uuid>`, and an existing
environment adopts that rule when it registers and activates a generation
carrying `se.ecms.user.inbox`; see
[Bootstrap order](docs/ops.md#bootstrap-order--read-this-before-starting-a-new-environment).

**Migrations:**

- `schema/010_inbox_usage.sql` renames the `messages` value of
  `schema_usage` to `inbox` in place, so every registered generation keeps
  working. Run it right before the deploy; no service window, but until the
  new build is up the old one cannot register a config generation that
  carries the inbox schema, which is every generation, and loses its inbox
  validator at its next schema reload. Settings and comments are unaffected.
  Register nothing in between. A rollback renames it back. See
  [Migrations](docs/ops.md#migrations).

Changes:

- Inbox writes produce feed rows, family `inbox`, about the message uuid
  with the message id in `meta.id`: `se.ecms.user.inbox.received` under the
  recipient's key (a user, unit or org), and `se.ecms.user.inbox.read`,
  `.unread` and `.hidden` under the caller's own subject. A write that
  changes nothing, a retried send included, writes no row. See
  [Inbox messages](docs/architecture.md#inbox-messages).
- `ListNotifications` pages exactly with the new `before_key` and `before_id`
  fields, passed with `before` from the last row of the previous page; a page
  could previously skip rows sharing a timestamp. `before` alone keeps its
  meaning.
- Dependency upgrades: elephant-api to v0.34.0,
  eltest to v0.6.0, mage to v0.17.1, and the OpenTelemetry and Docker client
  libraries.

## [v1.11.0] - 2026-12-01

**Breaking (Comments):** `WaitForComments` is removed from the `Comments`
service on both stacks, and comment writes no longer send the
`comment_update` notification. Nothing called it. The `NotificationsService`
stream replaces it: comment writes now produce feed rows (below).

**New scope (notifications):** `user_notify` is the only scope
`NotificationsService.Ingest` accepts; a `user` token is refused. Define it in
Keycloak and grant it to the client-credentials clients of the producers that
ingest events, and to nothing else, since a token holding it can write a row
under any user, unit or org key. Every other `NotificationsService` RPC needs
`user`. See
[Bootstrap order](docs/ops.md#bootstrap-order--read-this-before-starting-a-new-environment).

**Behaviour change (comments):** comment writes subscribe the author and the
newly mentioned users to the thread, a thread subscription lasting 14 days
by default from their latest post, edit or mention in it, so they hear the
replies without a subscription to the document. Adjust the lifetime with
`--thread-subscription-ttl`. A user leaves a thread with `Unsubscribe`
naming the thread subscription in `items`, which holds until they next post,
edit a comment or are mentioned in it. See [Comments](docs/architecture.md#comments).

**Migrations:**

- `schema/007_notifications.sql` creates the notification feed tables:
  `notification`, `notification_sequence`, `notification_cursor` and
  `notification_subscription`. It touches no existing row. Run it before the
  deploy; no service window. A rollback drops the tables and every
  notification, subscription and cursor in them. (#104)
- `schema/008_notification_key_created.sql` adds an index on `notification
  (key, created DESC, id DESC)` for `ListNotifications`. Run it before or
  after the deploy; no service window. A rollback drops the index. (#112)
- `schema/009_subscription_dimensions.sql` adds `kind_prefix`, `ref_uuid`
  and `doc_only` to `notification_subscription` and makes them part of its
  primary key; the defaults keep existing rows broad subscriptions. Run it
  before the deploy, since without it the subscription RPCs, `Ingest`
  without a recipient and every comment write fail; no service window. A
  build older than this release cannot subscribe once 009 has run, since its
  upsert targets the old primary key, which matters only where a feed build
  was already running. A rollback deletes the narrowed subscriptions first. See [Migrations](docs/ops.md#migrations).

Changes:

- New Connect-only service `elephant.user.v1.NotificationsService`, without
  a Twirp mount: `Subscribe`, `Unsubscribe`, `ListSubscriptions`,
  `ListNotifications`, `Ingest` and the server stream `Stream`. Permissions
  and error codes are in [RPC APIs](docs/architecture.md#rpc-apis); the feed
  itself is under
  [The notification feed](docs/architecture.md#the-notification-feed).
  (#106, #107)
- A subscription narrows by a kind prefix, a ref uuid or document-only, and a
  user may hold several to one document beside the broad one; an event goes
  to each matching subscriber once, and subscribing again never shortens a
  subscription. `SubscriptionItem` and `Subscription` carry `kind_prefix`,
  `ref_uuid` and `doc_only`. The match rule is under
  [The notification feed](docs/architecture.md#the-notification-feed).
- `Unsubscribe` with `document_uuids` removes only the broad subscription on
  each document, and its new `items`, `SubscriptionSelector`s, remove
  subscriptions by exact tuple; one of the two is required. The argument
  rules and error codes of both RPCs are under
  [RPC APIs](docs/architecture.md#rpc-apis).
- A `mention` ref carries the mentioned user's uri in the new `Reference.uri`
  field and, in `uuid`, the uuidv5 of that uri in the URL namespace, which a
  client can derive from any uri it knows. `Ingest` refuses a ref with a `uri`
  as `invalid_argument` naming `refs.N.uri`, and a ref with the nil uuid
  naming `refs.N.uuid`.
- `Stream` replays the rows after the caller's server-held cursor for each of
  its keys, no older than `replay_window_seconds`, then sends live rows and a
  `Keepalive` when it has been quiet. It ends with `unauthenticated` when the
  token expires and `unavailable` on a deploy drain; a client reopens it in
  both cases. (#107)
- Comment writes produce feed rows: `se.ecms.user.comments.created`,
  `.updated`, `.deleted`, `.resolved` and `.reopened`, under the matching
  subscribers and each newly mentioned user, never the actor, with the
  thread, the comment and the newly mentioned users as refs. A post to a
  resolved thread writes `created` and then `reopened`. See
  [Comments](docs/architecture.md#comments). (#109, #112)
- A stream sends a row whose wakeup it missed, while its LISTEN connection
  was reconnecting or in the moment it opened, ahead of the next row on the
  key, and a reconnect makes every open stream re-read its keys. Delivery is
  at-least-once, and a client ignores a row at or below the last id it has
  seen for the key. (#112)
- New flags `--subscription-ttl` (`SUBSCRIPTION_TTL`, default `24h`), the
  lifetime of a notification subscription that gives none of its own, and
  `--notification-retention` (`NOTIFICATION_RETENTION`, default `4320h`, 180
  days), how long the cleaner keeps notification feed rows. The cleaner also
  deletes expired subscriptions. (#105)
- New flag `--thread-subscription-ttl` (`THREAD_SUBSCRIPTION_TTL`, default
  `336h`, 14 days), the lifetime of a comment write's thread subscription.
- New flags `--stream-keepalive` (`STREAM_KEEPALIVE`, default `20s`), how
  long a stream stays quiet before a keepalive, `--stream-replay-default`
  (`STREAM_REPLAY_DEFAULT`, default `24h`), the replay window of a request
  that asks for none, and `--stream-replay-max` (`STREAM_REPLAY_MAX`, default
  `168h`, 7 days), the cap on what a request may ask for. (#107)
- New metrics `elephant_user_notifications_written_total{family}` and
  `elephant_user_cleaner_deletions_total{item}`; see
  [docs/observability.md](docs/observability.md#notification-feed). (#105)
- New metrics `elephant_user_stream_notifications_sent_total{reason}`,
  `elephant_user_stream_keepalives_total` and
  `elephant_user_stream_wakeups_dropped_total`; see
  [docs/observability.md](docs/observability.md#notification-feed). The first
  stage rollout of the stream should be watched from a browser; see
  [long-lived connections](docs/ops.md#long-lived-connections). (#107)
- Dependency upgrades: Go to 1.27.4, elephant-api to v0.33.0, which
  carries `NotificationsService` with the subscription dimensions and
  `Reference.uri` (`WaitForComments` went in v0.30.0), elephantine to
  v0.33.0, pgx to v5.13.0, connect to v1.21.1 and the Prometheus client to
  v1.25.0. (#106, #112)
- From elephantine v0.33.0: a token bound to a key (a `cnf` claim) is
  refused, since this service does not verify DPoP proofs, and the `org`
  claim falls back to the nexus realm's `orgs` membership when a token has
  no `org`, which is what the org feed key reads. The LISTEN subscriber's
  reconnect hook now runs after the `LISTEN`s are in place. (#112)

## [v1.10.0] - 2026-11-16

**Behaviour change (comment kinds):** `CreateComment` accepted any string as
`kind`. A non-empty `kind` must now be reverse domain notation, matching
`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*){2,}$`, such as
`se.ecms.user.comments.factcheck`; anything else, `factcheck` included, is
refused with `invalid_argument` and argument `kind`, also on an existing
thread where the kind is otherwise ignored. An empty `kind` is still allowed.

Changes:

- Comment thread kinds are checked as reverse domain notation; the glossary
  and the [RPC error codes](docs/architecture.md#rpc-apis) give the rule. (#101)
- Dependency upgrades: elephant-api to v0.29.4, which documents the kind
  rule on the proto. (#101)

## [v1.9.0] - 2026-11-12

**New API (comments):** a fourth service, `Comments`, holds threads of
comments on repository documents: `CreateComment`, `UpdateComment`,
`DeleteComment`, `GetThread`, `ListThreads`, `ResolveThread`, `ReopenThread`,
`ListMentions` and `WaitForComments`, on the Twirp and Connect paths. Every
RPC needs the `user` scope and then read or write permission on the document
as elephant-repository answers it for the caller's own token, so a calling
token also needs a repository document scope such as `doc_read`; `ListMentions`
checks no document. `doc_admin` also lets a caller delete another author's
comment. `WaitForComments` has no cursor: list the threads before the first
wait. Permissions and error codes per RPC are in
[RPC APIs](docs/architecture.md#rpc-apis).

**Before first use (comments):** set `--repository-endpoint`
(`REPOSITORY_ENDPOINT`) to elephant-repository's base URL; without it every
`Comments` RPC but `ListMentions` answers `permission_denied`. Grant `doc_read`
to any client-credentials client that is to comment. After the deploy,
register and activate a generation that adds `se.ecms.user.comments@v1.0.0`;
until then `CreateComment` and `UpdateComment` fail as `internal`. See
[Bootstrap order](docs/ops.md#bootstrap-order--read-this-before-starting-a-new-environment).

**Behaviour change (readiness):** the optional `schemas` readiness entry now
also requires an active schema for the `comments` usage, so it reports failing
until a generation with the comments schema is active. The probe stays green.

**Migrations:**

- `schema/006_comments.sql` creates the `comment_thread` and `comment` tables
  and adds `comments` to the `schema_usage` enum. Run it before the deploy; no
  service window. A rollback drops the tables but cannot remove the enum
  value.

Changes:

- New `Comments` service: client-made thread and comment uuids with
  idempotent creates, mentions derived from the payload's `rel: mention`
  links, deleted comments kept in their thread without their payload, and a
  post to a resolved thread reopening it. Inline `<mention id>` and `<a id>`
  elements must be bound to a link with the same id in their block. (#100)
- New schema usage `comments` (`SCHEMA_USAGE_COMMENTS`), accepted by
  `RegisterConfigGeneration`, and a new embedded schema
  `se.ecms.user.comments@v1.0.0` declaring the `core/comment` body. (#100)
- New optional `--repository-endpoint` flag (`REPOSITORY_ENDPOINT`). Document
  permissions are cached for 30 s per caller and document, so an ACL change
  reaches comments within that window. (#100)
- New metric `elephant_user_permission_lookups_total{outcome}` and the
  `client_*` series for the `repository` client; see
  [Repository permissions](docs/observability.md#repository-permissions). (#100)
- Dependency upgrades: elephant-api to v0.29.0, the release carrying the
  `Comments` service and `SCHEMA_USAGE_COMMENTS`. (#100)
- Documentation: the comments vocabulary in `CONTEXT.md`, and
  [ADR-0002](docs/adr/0002-comment-access-follows-the-repository-document.md)
  on why comment access follows the repository document. (#100)

## [v1.8.0] - 2026-10-14

**Behaviour change (settings schema):** the embedded settings schema is now
`se.ecms.user.settings@v1.1.0`, declaring a `core/wire-title-display` meta
block on `core/wire-panes-setting` with `data.full` as a boolean string. A
panes document carrying that block was refused as undeclared and is accepted
once the new schema is active. Registered schemas are immutable per name and
version, so after the deploy register a generation with
`se.ecms.user.settings@v1.1.0` and the existing
`se.ecms.user.messages@v1.0.0` and activate it; see "Change a registered
schema" in `docs/ops.md`. Until then the service keeps validating against the
generation that is active, and chrome cannot save the title display toggle.

Changes:

- `core/wire-panes-setting` accepts one `core/wire-title-display` meta block
  with `data.full` set to `"true"` or `"false"`, for chrome's full-headline
  toggle on the wire list. (#92)

## [v1.7.0] - 2026-10-07

**Breaking (inbox API):** inbox messages can be addressed to a unit or an
org, and a reader sees everything addressed to their sub, org and units.
`PushInboxMessage` accepts `core://unit/<id>` and `core://org/<id>` as
`recipient`, requiring the `doc_admin` scope and membership of the target for
those, and now answers with the stored message's `id`. The payload document's
`uuid` identifies the message per recipient: pushing it again with the same
payload returns the existing id and stores nothing, so a retry after a lost
response is safe, and pushing it again with a different payload is
`already_exists`. `PollInboxMessages` and `ListInboxMessages` return messages
for all of the caller's owners in one id order, with `is_read` the caller's
own and messages the caller deleted omitted; `UpdateInboxMessage` sets the
caller's read state and `DeleteInboxMessage` hides the message for the caller
only, both answering `not_found` for a message not addressed to the caller.
`PollInboxMessagesRequest.size` is new, and `size` on both inbox calls is
clamped to 100 where the list was unbounded. Ids are assigned from one
counter across all recipients instead of per recipient, so an `after_id`
cursor saved before the upgrade does not carry over. The inbox had no callers.
Go callers need elephant-api v0.28.0 for the new fields.

**Behaviour change (settings):** `PollEventLogRequest.size` sets how many
events a poll returns, default 10 and clamped to 100 where it was fixed at
10. The `delete` event for a shared document records the acting user in
`updated_by` instead of the owner. A settings payload's `uuid` is validated
when present: it used to be replaced before validation, so any value passed,
and a malformed one is now `invalid_argument`. A payload without a uuid is
still accepted.

**Migrations:**

- `schema/005_inbox_broadcast.sql` drops and recreates `inbox_message` with a
  global `id`, the payload `uuid` and a unique `(recipient, uuid)`, adds
  `inbox_message_state` for per-reader read and hidden flags, seeds
  `sequence_counter('inbox')` and removes the inbox rows from
  `message_write_lock`. Existing inbox rows are discarded; count them first.
  Run it before the deploy. No service window: the inbox has no callers, but
  old code cannot write the new table. Rollback recreates the old table empty.

Changes:

- New NOTIFY channel `inbox_state_update`, emitted when a reader's read state
  changes or a message is hidden, with `{id, recipient, subject, created_by}`.
  Nothing consumes it yet; it is for the notification stream.
- Dependency upgrades: elephant-api to v0.28.0, the release carrying the inbox
  fields, and `urfave/cli` to v3.14.0.

## [v1.6.0] - 2026-09-29

**Breaking (`--migrate-db` removed):** the service no longer applies schema
migrations at startup, and the `--migrate-db` flag and `MIGRATE_DB` variable
are gone. A deployment that passes the flag fails to start on an unknown flag;
one that only sets the variable starts and silently skips the migration. Run
migrations as a deliberate step instead: `go run ./cmd/setup db migrate` from
elephant-platform in hosted environments, `mage sql:migrate` locally. The
migrations stay embedded in the binary for the tests and the platform tooling.

Changes:

- A database that can't be reached at startup is reported as `create database
  pools: create main pool: …` (or `create pubsub pool: …` for the direct pool
  behind a bouncer), where it was `direct database: …` or `bouncer database:
  …`. Behind a bouncer the bouncer pool is now created and pinged first.
- The `created connection pools` startup log line reports the sizes the pools
  were actually created with, so `max_conns` shows the pool's real size rather
  than the flag value when `DB_MAX_CONNS` is zero or less.
- The LISTEN subscriber is still restarted forever about every five seconds,
  now through elephantine's restart pacer with its backoff pinned flat at five
  seconds; the wait after a run that outlived five seconds is jittered between
  two and a half and five.
- Dependency upgrades: elephantine to v0.30.2, `ttab/mage` to v0.15.0,
  elephant-api to v0.26.0, eltest to v0.5.0 and `urfave/cli` to v3.13.0.
  Neither mage nor elephant-api changes anything in this service: the magefile
  imports only the `sql` and `docs` namespaces, and the elephant-api changes
  are the index fields and the new collab declaration, neither of which the
  `user` package touches. eltest now pulls the Postgres and minio test images
  from `ghcr.io/ttab/elephant-images` instead of Docker Hub, which is where a
  test runner has to be able to pull from.

## [v1.5.0] - 2026-09-16

**New API surface (Connect):** every RPC is also served on the Connect path
`POST /elephant.user.<Service>/<Method>`, as protobuf, JSON or gRPC, next to
the unchanged `/twirp/` paths. An ingress in front of the service must route
the new prefix. The Connect JSON spells field names in lowerCamelCase
(`schemaVersion`) where Twirp uses the proto names (`schema_version`); error
bodies are `{code, message, details}`; and `canceled`, `deadline_exceeded` and
`failed_precondition` map to 499, 504 and 400 instead of Twirp's 408, 408 and
412. A `Connect-Timeout-Ms` header becomes the handler's deadline. Go callers
use the `userconnect` clients from elephant-api v0.25.0. (#78)

Changes:

- The long polls (`PollEventLog`, `PollMessages`, `PollInboxMessages`,
  `GetActiveConfigGeneration`) answer `deadline_exceeded` when the caller's
  deadline runs out and `canceled` when the caller goes away. Twirp callers
  saw `canceled` for both, and a cancelled `GetActiveConfigGeneration` was
  reported as `internal`. (#78)
- Handlers construct their errors with the `elephantine/rpc` helpers and the
  Twirp mount translates them back, so a Twirp caller sees the same code,
  message and `meta` map as before. That equivalence is tested rather than
  asserted: the error paths (missing scope, not found, required and invalid
  argument, validation failure, wrong owner) run over both stacks against one
  server and are compared code by code and key by key, and golden files pin
  the raw error bodies of both. Every handler error now carries a code; the
  stored-payload and marshalling failures that returned a plain Go error, which
  Twirp reported as `internal`, return `internal` explicitly on both stacks.
  (#78)
- `RegisterConfigGeneration` names the offending request field in the
  `argument` error metadata for a duplicate name, an unknown usage, an
  undecodable spec and a missing spec for an unstored schema
  (`schemas.<i>.name`, `.usage`, `.spec`), the way its required-field errors
  already did. The message text of those four errors starts with the field
  path. (#78)
- `rpc_protocol_responses_total` reports `protocol="connect"` for calls on the
  Connect paths. (#78)
- Dependency upgrades: elephant-api to v0.25.0, ttab/mage to v0.14.0 (sqlc
  1.31.1), eltest to v0.4.2, revisor to v1.0.3, connect to v1.21.0, pgx to
  v5.11.0. (#78)

## [v1.4.0] - 2026-09-08

**Behaviour change (authentication):** a request with an invalid or missing
token is answered `unauthenticated` (HTTP 401) where it was answered
`permission_denied` (403). `permission_denied` now only means an identified
caller that lacks a scope. Anything keyed on 403 for a bad token, such as an
ingress rule, a dashboard panel or a client's retry logic, reads 401 after the
upgrade. Inherited from elephantine v0.29.0. (#76)

**Behaviour change (request bodies):** request bodies are capped at 8 MiB. A
request that declares a larger `Content-Length` is refused with 413 before it
reaches a handler; a chunked body fails on the read that passes the limit.
Inherited from elephantine v0.28.0. (#76)

**Behaviour change (delete events):** `DeleteDocument` on a document that does
not exist no longer emits a delete event to the eventlog. An idempotent
re-delete used to produce a second `delete` entry; consumers of `PollEventLog`
should not rely on one. (#75)

**Breaking (configuration):** the `PG_CONN_URI` environment variable is no
longer read. Set the database connection string with `CONN_STRING` (or the
`--db` flag), which the platform deployment templates already use. (#76)

**Build (Go 1.27.1):** the module's `go` directive is 1.27.1, which elephantine
v0.29.0 requires. A build box pinned to an older toolchain with
`GOTOOLCHAIN=local` fails on the upgrade; `GOTOOLCHAIN=auto` downloads it. The
Docker build image moves to `golang:1.27.1-alpine3.24`. (#76)

**Migrations:**

- `schema/004_sequence_counter.sql` creates the `sequence_counter` table seeded
  from the current eventlog, drops the identity from `eventlog.id`, and makes
  `message_write_lock.current_message_id` `NOT NULL DEFAULT 0`. Old and new code
  are mutually incompatible with the other's schema, so it must run in a
  service window: scale to 0, migrate, verify
  `schema_version = 4` and that `sequence_counter` matches `MAX(eventlog.id)`,
  deploy, scale up. Rollback needs a window as well. (#75)

Changes:

- Fixed `PollEventLog` permanently skipping an entry when a slower write
  committed after a faster one: eventlog ids are now assigned from a row-locked
  counter inside the writing transaction, so id order equals commit order.
  Clients need no change; ids remain monotonically increasing. (#75)
- Fixed a race where concurrent first-ever pushes to a recipient failed with an
  internal error instead of being serialised. (#75)
- Fixed a deadlock between concurrent property writes for the same owner; property
  rows are now locked in a stable order and eventlog ids are reserved as the
  transaction's last lock. (#75)
- New `--cleanup-interval` flag (`CLEANUP_INTERVAL`, default `12h`) controls how
  often expired messages and inbox messages are removed. (#76)
- New `--db-max-conns` flag (`DB_MAX_CONNS`, default `16`) sets the query pool
  size explicitly instead of letting it follow the node's CPU count; `0`
  restores that default. With a bouncer configured the direct pool is fixed at
  2. (#76)
- `/health/ready` reports a `postgres` entry alongside `schemas`. Both are
  optional: they show in the body and in `health_check_up{name}` without
  failing the probe, so a starved pool cannot pull every replica from the load
  balancer at once. (#76)
- `GET /version` reports the build version (set via `-ldflags "-X main.version"`,
  Dockerfile build arg `VERSION`) and the elephant-api/elephantine module versions.
  (#76)
- New metrics: `pgxpool_*` connection pool statistics (`pool="main"`, and
  `pool="pubsub"` when a bouncer pool is configured), `pg_job_lock_*` for the
  cleaner's job lock, `task_restarts_total{task="pubsub"}` for LISTEN
  subscriber restarts, and
  `rpc_protocol_responses_total{service,method,protocol,code,client_id}` from
  elephantine, which breaks RPC responses down by error code and calling
  application. (#76)
- The plaintext listener serves HTTP/2 alongside HTTP/1.1; HTTP/1.1 callers are
  unaffected. (#76)
- The pg LISTEN subscriber and the retention cleaner run as supervised tasks
  next to the API server. A subscriber that loses its connection for a reason
  the library does not reconnect from is restarted with a 5 s backoff; a
  cleaner failure stops the service so it is restarted rather than running
  without retention. On SIGTERM both stop immediately while the server keeps
  serving in-flight requests for up to 10 s. The cleaner sweeps once as soon as
  it acquires its lock, then every interval. (#76)
- Dependency upgrades: elephantine to v0.29.1, ttab/mage to v0.13.1,
  golangci-lint to 2.13, `golang.org/x/crypto` to v0.56.0. (#76)

## [v1.3.0] - 2026-07-20

**Breaking (schemas):** revisor schemas are no longer embedded in the binary.
They live in Postgres and are managed through the new `Configuration` Twirp
service as config generations. A freshly migrated environment has no active
generation, and validated writes (`UpdateDocument`, `PushInboxMessage`) fail
until one is registered and activated. Register the seed schemas
`se.ecms.user.settings` and `se.ecms.user.messages` (version `v1.0.0`) with
`RegisterConfigGeneration` and activate them before routing traffic. Requires
elephant-api v0.24.2 or later for the `Configuration` client. (#65, #66)

**Behaviour change (validation):** each schema declares a usage, `settings` or
`messages`, and validation is per usage. A settings document type no longer
validates as an inbox message and vice versa. (#65)

**Migrations:**

- `schema/003_config_generations.sql` adds `document_schema`,
  `config_generation`, `config_generation_schema` and `deprecation`. Run before
  the deploy; no data is touched and no maintenance window is needed. (#65)

Changes:

- New `Configuration` service: `RegisterConfigGeneration`,
  `ActivateConfigGeneration`, `GetActiveConfigGeneration` (long-poll),
  `ListConfigGenerations`, `GetSchema`, `GetDeprecations`, `UpdateDeprecation`.
  Requires the `schema_admin` scope for writes and `schema_read` for reads. (#65)
- Schema deprecations can be toggled per label: unenforced uses are logged and
  counted in `elephant_user_deprecations_total` and
  `elephant_user_docs_with_deprecations_total`; enforced ones block writes. (#65)
- Running instances hot-reload their validators when the active generation or a
  deprecation changes, with a five-minute periodic fallback. (#65)
- New `--migrate-db` flag (`MIGRATE_DB`) applies pending migrations at startup.
  Intended for disposable environments only; production migrations are run by
  the platform tooling. (#65)
- Optional `schemas` entry in `/health/ready` reports whether the active
  generation covers both usages without failing the probe. (#65)
- Dependency upgrades: Go to 1.26.4, elephant-api to v0.24.2, GitHub Actions and
  golangci-lint to 2.12.2. (#66)

## [v1.2.1] - 2026-04-30

Changes:

- New TLS flags on `run`: `--tls-addr` (`TLS_ADDR`/`TLS_LISTEN_ADDR`, default
  `:1443`), `--cert-file` (`TLS_CERT_PATH`) and `--key-file` (`TLS_KEY_PATH`).
  When a certificate is configured the API server listens on both the HTTP and
  HTTPS ports. (#50)
- Dependency upgrades: elephantine to v0.26.1. (#50)

## [v1.2.0] - 2026-04-17

Changes:

- New settings document type `ntb/nynorsk` for storing NTB translation
  preferences. (#42)
- Dependency upgrades: Go to 1.26.2. (#42)

## [v1.1.1] - 2026-03-23

Changes:

- Poll handlers return `twirp.Canceled` instead of an internal error when the
  client cancels the request.

## [v1.1.0] - 2026-03-23

**Breaking (configuration):** the `--pg-conn-uri` flag is renamed `--db`. The
`PG_CONN_URI` and `CONN_STRING` environment variables are unchanged.

Changes:

- New `--db-bouncer` flag (`BOUNCER_CONN_STRING`) for a PgBouncer connection
  string. When set, queries use the bouncer pool while LISTEN/NOTIFY keeps a
  direct connection, which transaction pooling does not support.
- Dependency upgrades: Go to 1.26.1, eltest, golangci-lint to 2.11.3, GitHub
  Actions.

## [v1.0.6] - 2026-03-02

**Breaking (inbox messages):** the inbox message document type is renamed from
`tt/inbox-message` to `core/inbox-message`. Producers must push documents with
the new type; the old type no longer validates.

Changes:

- Dependency upgrades.

## [v1.0.5] - 2026-02-24

Changes:

- The `core/wire-pane` content block in `core/wire-panes-setting` documents no
  longer requires at least one `core://view-setting-filter` meta block.
- Dependency upgrades: Go to 1.26.0, golangci-lint to 2.10.

## [v1.0.4] - 2026-02-16

**Migrations:**

- `schema/002_settings.sql` adds the `document`, `property` and `eventlog`
  tables and the `user.kind` column. Run before the deploy; no maintenance
  window is needed.

Changes:

- New `Settings` service. `GetDocument`, `ListDocuments`, `UpdateDocument` and
  `DeleteDocument` manage schema-validated newsdoc settings documents keyed by
  owner, application, type and key, for view settings such as filters and
  searches. `GetProperties`, `SetProperties` and `DeleteProperties` store flat
  key-value preferences. `PollEventLog` long-polls a change stream over both.
  Documents can be owned by the user, a unit or an organisation; writing to a
  shared owner requires the `doc_admin` scope and membership. Requires
  elephant-api v0.20.0 or later. (#27)
- Fixed the owner kind recorded when a unit or organisation owner is first seen.
- Dependency upgrades: Go to 1.25.6, Alpine 3.23, GitHub Actions.

## [v1.0.3] - 2025-11-24

Changes:

- The database connection string can also be supplied as `CONN_STRING`, the
  name used by the platform deployment templates, in addition to `PG_CONN_URI`.

## [v1.0.2] - 2025-06-18

Changes:

- Dependency upgrades.

## [v1.0.1] - 2025-05-10

Changes:

- Dependency upgrades: elephantine bug fix release.

## [v1.0.0] - 2025-05-10

Changes:

- CORS hosts are configurable with the repeatable `--cors-host` flag
  (`CORS_HOSTS`); wildcards are supported. (#26)
