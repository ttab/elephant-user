# The Elephant User API

elephant-user is the per-user interaction layer of the Elephant editorial
system, written in Go. It holds three kinds of thing. What a person owns:
**settings documents** (view configurations such as filters and searches,
validated newsdoc payloads keyed by owner, application, type and key) and
**properties** (flat key-value preferences), which an org or a unit can own
too, so a desk shares them. What reaches a person: **inbox messages**
addressed to a user, a unit or an org, **system messages** such as error
toasts, and the **notification feed**, which tells a user, unit or org what
happened to the documents and threads they follow. And what people say about
documents: **comment threads** on repository documents, with access decided
by the repository. It knows a person only through the claims of their token
and keeps no membership directory.

Everything lives in Postgres. Two services, `Settings` and `Messages`, are
served over both Twirp and Connect; four more in the versioned package,
`CommentsService`, `ConfigurationService`, `NotificationsService` and
`InboxService`, are Connect only. Every RPC needs the `user` scope except that `Ingest` takes
`user_notify` and nothing else, writes to a shared document or a unit or org
inbox also need `doc_admin`, and config generations need `schema_admin` and
their reads `schema_read` or `schema_admin`.

Three things make it more than a CRUD service. Changes to settings documents
and properties are written to an eventlog that clients tail with
long-polling `PollEventLog` to keep open tabs in sync, and the notification
feed is a log per user, unit and org: users subscribe to documents, broadly
or narrowed by kind, ref or document-only, producers record events with
`Ingest`, comment writes record their own for the matching subscribers and
the mentioned users, inbox writes record theirs for the recipient or the
reader, and a client receives its rows on one long-lived
`Stream` (see [The notification feed](docs/architecture.md#the-notification-feed)).
Validation schemas are not baked in: they live in Postgres as **config
generations**, are managed through the `ConfigurationService` API, and every
replica hot-reloads its validators when the active generation changes. And
access to a comment thread is not decided here at all: the service asks
elephant-repository what the caller may do with the document the thread is
on, with the caller's own token, which makes the repository the one service
it calls out to.

## Documentation

This README is the working reference: what the repository holds, how to build
and run it, and what every configuration flag does. The design lives in
`docs/`.

| Document | What it settles |
|---|---|
| [`docs/architecture.md`](docs/architecture.md) | How the service is built: the process model, the write, long-poll and stream paths, id assignment, the notification feed, schemas and config generations, the RPC surface and scopes. Start here to understand the system. |
| [`docs/ops.md`](docs/ops.md) | The operator's-eye view: dependencies, deployment shape, data flows, the bootstrap order, migrations, and the failure modes with the signal that shows each one. |
| [`docs/observability.md`](docs/observability.md) | Every metric the service exports and what a change in it means. |
| [`CONTEXT.md`](CONTEXT.md) | What the words mean: owner, recipient, reader, broadcast, read state, thread, document permission, key, subscription, ref, thread subscription, cursor, and where a term narrows the platform's. |
| [`docs/adr/`](docs/adr/0001-inbox-shared-row-with-per-reader-state.md) | Why a decision went the way it did; the records are listed under the table. |
| [`CHANGELOG.md`](CHANGELOG.md) | What each release changed for a consumer, with the deploy procedure where one is needed. |

The decision records: [0001](docs/adr/0001-inbox-shared-row-with-per-reader-state.md) the shared-row inbox,
[0002](docs/adr/0002-comment-access-follows-the-repository-document.md) comment access,
[0003](docs/adr/0003-notification-feed-is-a-keyed-log.md) the keyed feed,
[0004](docs/adr/0004-subscriptions-narrow-on-the-document.md) subscriptions narrowed on the document.

The documents link to each other by heading, and a renamed heading otherwise
breaks a link silently, so `mage docs:links` checks that every relative link
and `#anchor` resolves. The lint workflow runs it.

## Repository layout

```
cmd/user/                  the service binary: flags, pools, wiring
internal/
  access.go                scopes, owner checks and subject, unit and org uri shapes shared by the handlers
  handlers.go              helpers shared by the handlers: uuid arguments, validation errors, payload decoding, poll wait errors
  messages.go              system messages contract: types and events
  messages_service.go      Messages handlers (PushMessage, PollMessages) and the MessagesStore interface they consume
  messages_store.go        PGStore: system messages
  inbox.go                 inbox contract: messages, readers, errors
  inbox_service.go         InboxService handlers and the InboxStore interface they consume
  inbox_store.go           PGStore: inbox messages and per-reader state
  settings.go              settings feature contract: types, events, errors
  settings_service.go      Settings handlers and the SettingsStore interface they consume
  settings_store.go        PGStore: documents, properties, eventlog
  comments.go              comments feature contract: threads, comments, mentions, events, errors
  comments_service.go      CommentsService handlers: document access checks, inline id check
  comments_store.go        PGStore: comment threads, comments, mentions
  notifications.go         notification feed contract: rows, references, subscriptions, events
  notifications_service.go NotificationsService handlers and the NotificationsStore interface they consume
  notifications_stream.go  the Stream handler: replay, live rows from its own fan-out listener, keepalive
  notifications_store.go   PGStore: feed fan-out, subscriptions, cursors
  config_service.go        ConfigurationService handlers
  config.go                config feature contract: types, events, errors
  store.go                 PGStore core: notify channels, subscriber, cleaner
  config_store.go          PGStore: config generations, schemas, deprecations
  validator.go             hot-reloaded per-usage revisor validators
  permissions.go           document permission lookups against elephant-repository, cached
  metrics.go               every Prometheus collector the service owns
  app.go                   the err-group: API server, subscriber, cleaner
  se.ecms.user.*.json      the seed constraint sets (tests and bootstrapping)
postgres/                  sqlc-generated query code; queries.sql is the source
schema/                    tern migrations, vendor.json for library migrations
testdata/                  golden files for the integration tests
magefiles/                 mage targets from github.com/ttab/mage (sql, docs)
```

## Build & development tools

Go 1.27 (the version in `go.mod`), Docker (tests start their own Postgres,
and the sqlc/tern generators run in a pinned image), and
[mage](https://magefile.org/) for the repository tasks. Never install sqlc or
tern locally: the generated code is a committed artifact and the mage targets
pin the versions that produce it.

```sh
go build -o /dev/null ./...          # compile check; go run ./cmd/user to run
golangci-lint run                    # lint
go test ./...                        # integration tests, each with its own Postgres container
REGENERATE=true go test ./...        # rewrite the golden files after an intended change
go run golang.org/x/vuln/cmd/govulncheck@latest ./...

mage sql:db                          # create the local database and role
mage sql:migrate                     # apply ./schema
mage sql:rollback 3                  # roll back to a schema version
mage sql:generate                    # postgres/queries.sql -> postgres/queries.sql.go
mage sql:dumpSchema                  # refresh postgres/schema.sql from the local database
mage sql:vendorCheck                 # library migrations declared in schema/vendor.json are covered
mage docs:links                      # relative links and anchors in the markdown resolve
```

The protobuf definitions live in `github.com/ttab/elephant-api`, so there is
no code generation for the API here; bumping that module is how a new RPC
arrives.

## Running a local dev instance

The service needs Postgres and an OIDC provider whose tokens it can validate,
and, for the `CommentsService` RPCs only, an elephant-repository to ask for document
permissions.

```sh
# Once: database and schema.
mage sql:db
mage sql:migrate

# Run. CONN_STRING defaults to the database mage sql:db created; OIDC_CONFIG is
# the discovery URL of the provider that will issue your tokens.
OIDC_CONFIG=https://<provider>/.well-known/openid-configuration go run ./cmd/user run
```

`ttrun.env` holds the environment for running against the team's providers
(`ttrun -- go run ./cmd/user run`). The service starts with no active config
generation: `GET :1081/health/ready` is green with `schemas` reported as
failing, and `UpdateDocument`, `SendMessage`, `CreateComment` and
`UpdateComment` fail until a generation is registered and activated with a
`schema_admin` token: the three seed schemas in `internal/se.ecms.user.*.json`
are the ones to register. The `CommentsService` RPCs also need `REPOSITORY_ENDPOINT`;
without it every document permission check is refused. `docs/ops.md`
[Common operations](docs/ops.md#common-operations) has the call.

Tests do not touch the local database: `eltest` starts a Postgres container
per test run and migrates a fresh database for each test, and `TestMain`
purges the containers afterwards.

### Resetting a local dev environment

```sh
mage sql:dropDB && mage sql:db && mage sql:migrate
```

Nothing else holds state.

## Configuration reference

All flags belong to the `run` command and read the environment variable in
the second column.

### Server

| Flag | Env | Default | What it does |
|---|---|---|---|
| `--addr` | `ADDR` | `:1080` | Plain HTTP listener: the Twirp (`/twirp/`) and Connect (`/elephant.user.*`) APIs, `/health/alive`, `/version`. Serves HTTP/1.1 and HTTP/2. |
| `--profile-addr` | `PROFILE_ADDR` | `:1081` | Internal listener: `/health/ready` (all checks optional: the body reports `postgres` and `schemas`, the status stays 200 while the process is up), `/metrics`, `/debug/pprof`, `/debug/bom`. Unauthenticated; never expose it. |
| `--tls-addr` | `TLS_ADDR`, `TLS_LISTEN_ADDR` | `:1443` | HTTPS listener, only opened when `--cert-file` is set. |
| `--cert-file` | `TLS_CERT_PATH` | | PEM certificate. Setting it is the switch for the TLS listener. |
| `--key-file` | `TLS_KEY_PATH` | | PEM private key for the certificate. |
| `--cors-host` | `CORS_HOSTS` | | Allowed browser origins, repeatable, wildcards supported. The elephant client's origin goes here. |
| `--log-level` | `LOG_LEVEL` | `debug` | slog level. `debug` logs every RPC; `info` is the production setting. |

### Database

| Flag | Env | Default | What it does |
|---|---|---|---|
| `--db` | `CONN_STRING` | local dev database | Direct Postgres connection. Used for LISTEN/NOTIFY and, without a bouncer, all queries. Must not point at PgBouncer in transaction-pooling mode: LISTEN is a session-level command and silently never fires through it. |
| `--db-bouncer` | `BOUNCER_CONN_STRING` | | PgBouncer connection string. When set and different from `--db`, all queries go through it and only the LISTEN connection stays direct; an empty value, or one equal to `--db`, is ignored (see below). |
| `--db-max-conns` | `DB_MAX_CONNS` | `16` | Size of the query pool; see the sizing note below. `0` or less leaves it to pgx (`max(4, NumCPU)` of the node). With a bouncer configured this sizes the bouncer pool and the direct pool is fixed at 2 (the LISTEN session plus one spare). |

The `created connection pools` startup log line says `bouncer=true` when the
bouncer split is active.

The pool is sized explicitly because pgx's default is `max(4, NumCPU)` read
from the node's cpuset, which changes on reschedule. Every RPC runs one to
three short queries and long-polls hold no connection while waiting, so 16
covers a burst of concurrent writes plus the cleaner's lock ping and sweep and
the validator's reload. Trim it once `pgxpool_empty_acquire_wait_seconds_total`
says what the service actually needs.

### Authentication

Provided by elephantine's `AuthenticationCLIFlags`.

| Flag | Env | What it does |
|---|---|---|
| `--oidc-config` | `OIDC_CONFIG` | OIDC discovery URL. Fetched at startup for the issuer and JWKS; startup fails without it. |
| `--jwt-audience` | `JWT_AUDIENCE` | Required `aud` claim, if the provider sets one. |
| `--jwt-scope-prefix` | `JWT_SCOPE_PREFIX` | Prefix stripped from scope values before matching `user`, `doc_admin`, `schema_admin`, `schema_read`, `user_notify`. |
| `--client-id`, `--client-secret` | `CLIENT_ID`, `CLIENT_SECRET` | Confidential client credentials for providers that require them to read the discovery document. |

### Repository

| Flag | Env | Default | What it does |
|---|---|---|---|
| `--repository-endpoint` | `REPOSITORY_ENDPOINT` | | Base URL of elephant-repository, asked over Connect for the caller's permissions on a document with the caller's own token; 5 s timeout, answers cached 30 s. Empty: every `CommentsService` RPC but `ListMentions` answers `permission_denied`. |

### Notification feed

| Flag | Env | Default | What it does |
|---|---|---|---|
| `--subscription-ttl` | `SUBSCRIPTION_TTL` | `24h` | How long a notification subscription lives when its item gives no TTL, until time or permanent flag. Subscribing again refreshes it. |
| `--thread-subscription-ttl` | `THREAD_SUBSCRIPTION_TTL` | `336h` (14 days) | How long a comment write's thread subscription for its author and mentioned users lives, counted from their latest post, edit or mention in the thread. Never permanent. |
| `--stream-keepalive` | `STREAM_KEEPALIVE` | `20s` | How long a notification stream stays quiet before the server sends a keepalive. Keep it under the ingress idle timeout, 60 s on the ALB. |
| `--stream-replay-default` | `STREAM_REPLAY_DEFAULT` | `24h` | The replay window of a `Stream` request whose `replay_window_seconds` is 0. |
| `--stream-replay-max` | `STREAM_REPLAY_MAX` | `168h` (7 days) | The longest replay window a `Stream` request may ask for; a longer one gets this. |

Each of these durations, and `--notification-retention` below, must be
positive; startup fails otherwise.

### Background work

| Flag | Env | Default | What it does |
|---|---|---|---|
| `--cleanup-interval` | `CLEANUP_INTERVAL` | `12h` | How often the retention cleaner deletes system messages after two weeks, inbox messages after six months, expired subscriptions and old notifications. One replica at a time, under the `cleaner` job lock; hourly is the sensible lower bound. |
| `--notification-retention` | `NOTIFICATION_RETENTION` | `4320h` (180 days) | How old a notification feed row gets before the cleaner deletes it. Expired subscriptions are deleted on every sweep regardless. A Go duration, so days are written in hours. |

## Pending work

**Retire Twirp.** `Settings` and `Messages` are served on both stacks and the
handlers speak the `rpc` error vocabulary. Step 3 of elephantine's `docs/migration-service.md`, dropping
the `/twirp/` mount, waits for the next major release and for
`rpc_protocol_responses_total{protocol="twirp"}` to reach zero.

**The notification stream.** The long-poll transports (`PollMessages`,
`PollEventLog`) are meant to be replaced by
`NotificationsService.Stream`, which is served; the `Messages` RPC shapes stay
frozen until the clients have moved to it.

**More of the feed.** Settings and system messages write no feed rows yet,
so unit and org keys only get rows from an inbox send or an `Ingest` that
names them.
Feed rows have no read state. Each is a later change;
[ADR-0003](docs/adr/0003-notification-feed-is-a-keyed-log.md) says what the
feed's shape keeps open for them.

**Mute.** A user can unsubscribe from a thread, but their next post, edit
of a comment or mention there subscribes them again, and nothing declines a document for
good. A mute needs a precedence rule first, and
[ADR-0004](docs/adr/0004-subscriptions-narrow-on-the-document.md) names the
two candidates.
