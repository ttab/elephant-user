# Architecture

How elephant-user is built: the process model, the path a write takes to the
database and out to long-polling and streaming clients, each subsystem, the
notification feed, and the RPC surface with the scopes that guard it. Start here before changing the service.

| Document | What it settles |
|---|---|
| [`../README.md`](../README.md) | What the repository holds, how to build and run it, every configuration flag. |
| [`ops.md`](ops.md) | Dependencies, deployment shape, bootstrap order, failure modes and their signals. |
| [`observability.md`](observability.md) | Every metric the service exports and what a change in it means. |
| [`../CONTEXT.md`](../CONTEXT.md) | What the words mean: the service's own vocabulary. |
| [`adr/`](adr/0001-inbox-shared-row-with-per-reader-state.md) | Why a decision went the way it did; the records are listed under the table. |

The decision records: [0001](adr/0001-inbox-shared-row-with-per-reader-state.md) the shared-row inbox,
[0002](adr/0002-comment-access-follows-the-repository-document.md) comment access,
[0003](adr/0003-notification-feed-is-a-keyed-log.md) the keyed feed,
[0004](adr/0004-subscriptions-narrow-on-the-document.md) subscriptions narrowed on the document.

This document does not say what to do when something breaks (that is
`ops.md`) or what a metric means (`observability.md`). It links to the code
by file, not by line; the code is the mechanism, this is what follows from it.

## Process model

One binary, `cmd/user`, one `run` command. Startup in `cmd/user/main.go` is
strictly ordered, and everything after the pools is wired through
`internal.Run` in `internal/app.go`:

```
main.go
  pools       = pg.NewPools(CONN_STRING, DB_MAX_CONNS, each pool pinged, metrics
                  WithBouncer(BOUNCER_CONN_STRING), registered as "main" (and
                  WithPubSub())                     "pubsub" when separate)
    .Main     the bouncer pool if set, else the direct pool; sized DB_MAX_CONNS
    .PubSub   direct, since LISTEN needs a session: a pool of its own sized 2
              behind a bouncer (LISTEN + one spare), else the same pool as Main
  auth        = OIDC discovery + JWKS from OIDC_CONFIG
  metrics     = internal.NewMetrics(DefaultRegisterer)
  permissions = newDocumentPermissions(REPOSITORY_ENDPOINT)
                  set: Connect client to elephant-repository, 5 s timeout,
                       instrumented as client "repository", 30 s answer cache
                  empty: NoDocumentPermissions, which grants nothing
  store       = internal.NewPGStore(pools.Main)   FanOuts for the five NOTIFY channels
  validator   = internal.NewValidator(store)        loads active schemas, or fails startup
                └─ go reloadLoop                    NOTIFY-driven, 5 min recheck
  subscriber  = store.NewSubscriber(pools.PubSub) one LISTEN connection, feeds the FanOuts
  server      = elephantine.NewAPIServer(...)       readiness entries: postgres, schemas (both optional)

internal.Run: elephantine.NewErrGroup
  Required      "server"   APIServer.ListenAndServe(grace.CancelOnQuit)
  GoWithRetries "pubsub"   subscriber.Run(grace.CancelOnStop)      ~5 s backoff, unlimited
  Go            "cleaner"  joblock.Run("cleaner") → sweep, then ticker(CLEANUP_INTERVAL) → sweep
```

**A failing background task stops the service; a stopping one does not.**
An error from the cleaner cancels the group and the process exits, to be
restarted, rather than serving without retention. The subscriber is the
exception: elephantine's `Subscriber.Run` reconnects by itself on ping
timeouts but returns on other connection errors, such as a database failover
resetting the LISTEN connection, and taking every replica down at that moment
would extend the outage — so it is restarted in place about every 5 s, for as
long as it keeps failing (`subscriberRetryOptions` pins elephantine's backoff
curve flat at 5 s), counted in `task_restarts_total{task="pubsub"}`. Only the server is
`Required`: its exit ends everything.

The distinction matters at shutdown. On SIGTERM the subscriber and cleaner
stop at once (`CancelOnStop`, which releases the job lock so another replica
can take it), while the server keeps answering in-flight requests until the
10 s quit deadline (`CancelOnQuit`). A `Required` task cancels the group on
*any* return, nil included, and the server's quit context is a child of the
group context — so if the background tasks were `Required`, their clean exit
at stop would shut the server down at stop time and the drain window would be
lost. `stopScoped` in `internal/app.go` wraps both background tasks: it hands
them the stop context and turns a return caused by the stop into a clean nil,
so a normal shutdown exits 0. For the same reason the server task holds until
its quit context ends even when `ListenAndServe` returns early, as a test
server's does: its return would cancel the group and start the stream drain.

The validator's reload loop is not in the err-group; it is a goroutine owned by
the validator, stopped through `Validator.Stop`. It reads schemas from the
store and never writes, so its failure mode is staleness, logged and counted,
not a crashed process.

There is no leader election beyond the cleaner's job lock. Every replica
serves every RPC, LISTENs on its own connection and reloads its own
validator; replicas scale reads and long-polls linearly.

The permission lookup is the service's only outbound call. It is made inside
a `CommentsService` handler, on the request's context, and is not a task in the
group: an unreachable repository fails those RPCs and nothing else, and no
readiness entry reports it.

## Data flow

### Settings documents

`UpdateDocument` (`internal/settings_service.go`) is the write path with the most
rules:

1. **Scope** `user`. The target owner defaults to the caller's `sub`. Writing
   to another owner needs the `doc_admin` scope **and** membership: the owner
   must equal the caller's `org` claim or be in its `units` claim
   (`isAllowedOwner`). A `user` without `doc_admin` cannot write shared docs
   even for its own org.
2. **Validation** against the `settings` validator (see
   [Schemas and config generations](#schemas-and-config-generations)). The
   payload's UUID is overwritten with the nil UUID before validation because
   settings documents have no identity of their own; the key is
   `(owner, application, type, key)`. Validation errors are returned as
   `invalid_argument` with `err_count` and numbered meta entries.
3. **One transaction** (`PGStore.UpdateDocument`, `internal/settings_store.go`):
   upsert the owner into `user` (the FK target), upsert the `document` row
   with `version = version + 1`, then `logAndNotify`: reserve an eventlog id,
   insert the `eventlog` row, `pg_notify('event_log_update')`. Commit.

**The document row and the eventlog entry that announces it are written in
the same transaction, and the NOTIFY is queued inside it**, so a listener is
woken only for a committed, visible row. Reads (`GetDocument`,
`ListDocuments`) span all of the caller's owners — `sub`, `org`, `units` —
and mark a document `read_only` when the caller is not its owner and lacks
`doc_admin`.

`UpdateDocument` is last-writer-wins: there is no expected-version in the
request and the response carries no version. Two tabs editing the same doc
converge through `PollEventLog`, not through conflict detection. That is
acceptable while documents are mostly per-user; for shared org and unit
documents edited by several admins an `if_match_version` field would turn the
race into a deterministic conflict, and is the change to make if that bites.

### Properties

`SetProperties`/`GetProperties`/`DeleteProperties` are flat key-value pairs
keyed `(owner, application, key)`, **private to the caller**: the owner is
always the token's `sub`, there is no shared model and no validation.
`SetProperties` writes all keys in one transaction: the rows are locked in
sorted `(application, key)` order, and the eventlog entries for all of them
are written **after** the last property row, with their ids reserved in one
call. Both orderings matter and are explained under
[Ids that tail correctly](#ids-that-tail-correctly).

### The eventlog and `PollEventLog`

`eventlog` is the change stream over documents and properties: one row per
update or delete, carrying owner, kind, application, type, key, version and
who did it — never the payload (the column exists and is always null).
`PollEventLog` is how the elephant client keeps its settings in sync:

```
PollEventLog(after_id)
  owners = sub + org + units
  register FanOut listener: owner ∈ owners && id > after_id        (goroutine, see below)
  after_id == -1 → after_id = MAX(id) over owners                   "start from now"
  read up to 10 entries with id > after_id
  if any: return them, last_id = max id seen
  else: wait for a notification, 30 s, or the client going away
        re-read, return whatever is there (possibly nothing), last_id
```

**The notification is only a wakeup.** Its payload (`{id, owner}`) is used to
filter which pollers to wake and is never trusted as data; the handler always
re-reads the table. That is why notifications are allowed to be lossy: the
FanOut hands each listener a buffer of one and drops on overflow, and a
dropped wakeup costs at most one 30-second wait.

The listener is registered from a goroutine (`go store.OnEventLogUpdate`),
so a commit landing between the initial read and the registration is not
signalled and the poll waits out its timeout. This is a latency-only window,
elephant-repository uses the identical shape, and the integration tests
carry 50 ms sleeps around long-poll triggers because of it.

### Ids that tail correctly

Every stream a client tails with `after_id` needs ids whose order equals
commit order; otherwise a slow transaction can commit id 10 after a fast one
committed id 11, the client's cursor has moved past 10, and 10 is never
delivered. Two mechanisms, same principle:

- **Eventlog ids** come from `sequence_counter` (`schema/004_sequence_counter.sql`):
  `UPDATE sequence_counter SET value = value + @count WHERE name = 'eventlog'
  RETURNING value`, executed inside the writing transaction. The `UPDATE`
  row-locks the counter until commit, so **no writer can obtain its id until
  the previous writer has committed or rolled back** — id 11 is provably
  committed after id 10 is visible, and a rollback hands the number back.
  `created` is stamped after the counter is taken, so timestamp order matches
  id order too.
- **Inbox message ids** come from the same counter table, row `inbox`
  (`schema/005_inbox_broadcast.sql`): one commit-ordered id space across every
  recipient. Nothing tails them; an id names its message in the
  `InboxService` RPCs and is the page key of `ListMessages`, and commit
  order is what keeps the paging honest: a
  message committed after a client has read a page always has a higher id
  than anything on it, so it shows on top of the next list from the newest
  and never inside a range already paged through. The send takes the counter
  first and the recipient's feed sequence row last, and it locks no data row,
  so the tail-of-transaction rule below does not apply to the counter; see
  [Inbox messages](#inbox-messages).
- **Comments have no sequence id.** Threads and comments are keyed by
  client-made uuids, ordered inside a thread by `(created, uuid)` and listed
  by `updated`. Timestamps are safe for that because nothing tails comments
  themselves: a reader that follows comment writes does so through the feed
  rows they produce, whose ids are the feed's (below). A comment log, when
  one is added, takes its ids from a `sequence_counter` row, last in the
  writing transaction, never from the timestamps; see
  [ADR-0002](adr/0002-comment-access-follows-the-repository-document.md).
- **System message ids** are per recipient, from `message_write_lock`: one
  atomic `INSERT ... ON CONFLICT DO UPDATE SET current_message_id = current + 1
  RETURNING`, which creates the row on first use and row-locks it for the
  rest of the transaction (`nextMessageID`, `internal/messages_store.go`). Gapless and
  commit-ordered per recipient. The retention cleaner leaves the lock rows
  alone, so ids never restart after old messages are deleted.
- **Notification ids** are per key, from `notification_sequence`, the same
  upsert as `message_write_lock` (`insertNotifications`,
  `internal/notifications_store.go`). One write's events address several
  keys, so the fan-out takes all of them in one call and walks the union of
  their keys once in sorted order, locking each sequence row once, all of
  them before it stamps `created`, and two fan-outs with overlapping keys
  cannot deadlock. They are the last locks the transaction takes: a writer
  with rows of its own locks those first. A retried event is skipped before
  its key's row is taken; only two writers racing with the same event leave
  a gap, which a tail on `id > position` never notices. The cleaner leaves
  the sequence rows alone. `TestConcurrentNotificationFanOut` deadlocks
  without the sort, `TestConcurrentCommentReopenFanOut` with a call per
  event.

**The counter must be the last lock a transaction acquires.** It is shared by
every eventlog writer, so a transaction holding it while it goes on to lock
data rows deadlocks against any writer holding one of those rows while
waiting for the counter. `SetProperties` and `DeleteProperties` therefore do
all their row work first and reserve the whole block of ids at the tail;
`logAndNotifyAll` documents the rule.

#### The identity column, and why it was replaced

Until v1.4.0 `eventlog.id` was `generated always as identity`. Identity values
come from a Postgres sequence, which hands out numbers at insert time and
never blocks: tx A took 10, tx B took 11 and committed first, `PollEventLog`
returned 11, A committed, and 10 was below every cursor forever. The same
race sat on the `after_id == -1` bootstrap. It bit only across *different*
documents in one reader's owner set (same-doc writes were serialised by the
document row lock), so it was rare and silent: a client that was simply stale.
Migration 004 replaced the identity with the counter; that migration needs a
service window because old and new code cannot share a schema (see
[`ops.md`](ops.md#migrations)). Do not reintroduce a sequence or identity for
any id a client tails.

The first version of the counter fix reserved ids inside the property loop and
deadlocked against single-key writers; the tail-of-transaction rule above is
the fix, and `TestConcurrentPropertyWrites` in `internal/concurrency_test.go`
fails on either ordering mistake.

### Inbox messages

Durable newsdoc documents addressed to a user, a unit (`core://unit/<id>`)
or an org (`core://org/<id>`), six months of retention. **A message is one
row whatever it is addressed to, and each reader's state lives beside it**:
`inbox_message` holds the message, `inbox_message_state(message_id, subject)`
holds one reader's `is_read` and `hidden` flags, absent until the reader
touches the message. There is no membership directory, so a unit broadcast
is never fanned out to its members; it is matched against each reader's
claims at read time, exactly as shared settings documents are
([ADR-0001](adr/0001-inbox-shared-row-with-per-reader-state.md)).

The inbox is served by `elephant.user.v1.InboxService`, Connect only
(`internal/inbox_service.go`, `internal/inbox_store.go`). A message's handle
is its `id`, the one a send answers and a list carries: `GetMessage`,
`SetReadState` and `HideMessage` take an `id` and act on that one message,
and an `id` of 0 is `invalid_argument` (`id is required`) and a negative
one `invalid_argument` (`id cannot be negative`), both naming `id`. The payload
document's uuid has two jobs only, the idempotency key of a send and the
document the message is about. There is no poll: a client lists on start
and follows the inbox on `NotificationsService.Stream`, through the feed
rows below, each of which carries the message's id.

`SendMessage(recipient, payload)` requires the `user` scope, a `recipient`
that is a user uri in one of its three forms, a `core://unit/` or a
`core://org/` uri (`isFeedKey`, as `Ingest` requires of its recipient;
anything else is `invalid_argument` naming `recipient`, since no reader
could ever bring it as a claim) and a payload that validates against the
`inbox` validator; a unit or org recipient additionally requires
`doc_admin` and membership of the target, the shared-write rule
`UpdateDocument` applies to a document owned by a unit or org. `created_by`
is the token's `sub`. The payload document's `uuid`
identifies the message per recipient: `(recipient, uuid)` is unique, a send
whose pair exists with the same payload answers with the existing message and
stores nothing, and one whose stored payload differs is `already_exists`.
That is what makes a retry after a lost response safe. The send first looks
the uuid up outside any transaction, which answers the common retry without
touching the counter. Then one transaction: take the next id from
`sequence_counter('inbox')`, look the uuid up again under the counter lock,
insert, and answer with the uuid and the id; if the second lookup finds the
message after all, the transaction rolls back so the reserved id is handed
back. The counter is the first lock the send takes, so sends serialise on it
and the uuid check cannot race another send of the same document; the send
locks no data row, so it cannot deadlock against the eventlog writers
either.

Reads span the caller's owner set, `sub` + `org` + `units`, the same
`getAllOwners` list `PollEventLog` uses. `ListMessages(before_id, size)`
selects `recipient = ANY(owners)`, newest first, left-joins the caller's
state row, drops what the caller has hidden and reports `is_read` from the
state row (false when absent). `before_id` 0 lists from the newest; the
`id` of the last message on a page is the `before_id` of the next. `size`
defaults to 10 and is clamped to 100. `GetMessage(id)` answers the same row
shape for one message, or `not_found` when the message is not addressed to
one of the caller's owners or the caller hid it. Each message names the recipient it was
addressed to, so a client can show "to your unit".

`SetReadState(id, is_read)` upserts the caller's state row on the message,
and `HideMessage(id)` sets `hidden` on it: a hide is for the caller and
leaves the message for every other reader. Setting the state a message
already has writes nothing, and unread is what a message without a state row
already is, so that creates none. A hidden message is gone for the caller:
`SetReadState` answers `not_found` for it as `GetMessage` does, while hiding
it again changes nothing and answers ok. All three answer `not_found` for a
message not addressed to one of the caller's owners, so an id in somebody
else's inbox is indistinguishable from a missing one. The six-month cleaner
deletes the message rows and the state rows cascade; a state write that
loses a race with that sweep answers `not_found`.

A document sent to two of a caller's owners, say their unit and themselves,
is two messages with two ids, each with the caller's own read state: a list
shows both, and marking one read leaves the other unread. Showing them as
one is the client's business, which it can do on the payload uuid.

**Every inbox write that changes something writes one feed row**, inside its
own transaction, family `inbox`, about the message uuid with document type
`core/inbox-message`, no refs, and the message's id in its meta under `id`,
as a decimal string, so a client that receives a row gets the message with
`GetMessage`. A send writes `se.ecms.user.inbox.received` under the
recipient's key, the user, unit or org it was addressed to, with the sender
as actor; the sender is not left out, so a send to their own key or to one
of their units reaches them like any reader. `SetReadState` writes
`se.ecms.user.inbox.read` or `se.ecms.user.inbox.unread` and `HideMessage`
writes `se.ecms.user.inbox.hidden`, under the caller's own subject with the
caller as actor, so the reader's other tabs follow along. Nothing is
written when nothing changed: a retried send that stored nothing, a read
state the message already has (unread being what a message with no state
row already is) or a hide of what is hidden; the state queries return the
message id only when they changed the row, and no id writes no feed row.
**The sequence row is the last lock**: a send takes the counter, inserts the
message and takes the recipient's sequence row last; a state change takes
its state row, then the subject's sequence row. No other writer takes the
inbox counter, and every feed writer takes its sequence rows last and in
sorted key order, so inbox and comment writes to the same keys cannot
deadlock (`TestConcurrentInboxAndCommentFeedWrites`).

### System messages

Ephemeral key-value payloads with a two-week retention: `PushMessage(recipient,
type, doc_uuid, doc_type, payload map)` and `PollMessages(after_id)`. No
validation — the elephant client's BFF pushes `type: "rpc_error"` toasts and
the clients poll them. The RPC shapes are frozen because those callers depend
on them; do not extend them.

### The notification feed

The feed (`schema/007_notifications.sql`, `internal/notifications_store.go`)
is a keyed log: one `notification` row per event and key, where a key is a
user uri in any of the three forms a subject can take (`core://user/`,
`core://application/`, `keycloak://user/`), a unit uri (`core://unit/`) or an
org uri (`core://org/`), the set `isFeedKey` in `internal/access.go` accepts.
Document uuids are not keys. A row carries the event's kind, document, refs,
actor, `event_uuid`, time and producer meta, never a body. Why the feed has
this shape is [ADR-0003](adr/0003-notification-feed-is-a-keyed-log.md).

| Table | Holds |
|---|---|
| `notification` | the rows, `(key, id)` primary, `(key, event_uuid)` unique |
| `notification_sequence` | one row per key, the last id handed out under it |
| `notification_cursor` | a subject's delivered position per key |
| `notification_subscription` | a subject's interest in a document, keyed on subject, document, kind prefix, ref uuid and `doc_only`; `expires_at` null for permanent |

**Keys.** A reader's keys are its token's claims: the subject, the org and
every unit, the set `getAllOwners` gives, and nothing else. A unit or org key
is just another key the reader brings, so group delivery is read-side as in
the inbox: an event for a unit is one row under the unit's key, never a row
per member, and the service needs no membership directory
([ADR-0001](adr/0001-inbox-shared-row-with-per-reader-state.md)). Each key has
its own commit-ordered ids from its `notification_sequence` row (see
[Ids that tail correctly](#ids-that-tail-correctly)); there is no order across
keys and none is needed.

**Who writes rows, under which keys.** Three producers write today:

- `Ingest`, for a producer outside the service holding the `user_notify`
  scope. Without `recipient` it writes under every subject with a live
  subscription to the document that matches the event, and nothing when
  there is none; with one it writes under that
  key alone, which may be a user, a unit or an org. The producer never learns
  who was subscribed.
- Comment writes, under the document's matching subscribers, which include
  the thread's participants through the thread subscriptions the writes
  make, and each newly mentioned user, minus the actor (see
  [Comments](#comments)).
- Inbox writes: a send under the recipient's key, which may be a unit or an
  org, and a read-state change or a hide under the caller's own subject (see
  [Inbox messages](#inbox-messages)).

`NotificationFamily` also names `settings` and `messages`, reserved for those
families; settings documents, properties and system messages write no rows,
so they reach a reader only through their own polls.

**Subscriptions are resolved at write time.** A subscription is a row keyed
on the tuple `(subject, document_uuid, kind_prefix, ref_uuid, doc_only)`
with an expiry, made through `Subscribe`, so one subject can hold a broad and
several narrow subscriptions to the same document side by side. A
subscription matches an event on its document when all three hold:

- the kind prefix is empty, equals the event's kind, or is a prefix of it
  that ends on a label boundary: `se.tt.wires` matches `se.tt.wires.created`
  but not `se.tt.wiresmeta.x`;
- the ref uuid is the nil uuid, or is among the uuids of the event's refs;
- `doc_only` is false, or the event has no refs at all (document-only).

Unset is `''`, the nil uuid and `false`, never NULL, and the tuple with all
three unset is the broad subscription, every event on the document. Why
subscriptions narrow this way and not on arbitrary uuids is
[ADR-0004](adr/0004-subscriptions-narrow-on-the-document.md). A document
event becomes rows under the subjects with a live, matching subscription,
each once however many of its subscriptions match, read inside the writing
transaction (`listDocumentSubscribers`, which matches the uuids of every
ref, mentions included). Subscribing again to an existing tuple refreshes
it: permanent wins, else the later expiry, so a re-subscribe never shortens
or ends a subscription; that is an unsubscribe. `Unsubscribe` with
`document_uuids` removes the broad subscription on each document only, so a
client that unsubscribes when it closes a document leaves its narrower ones
in place; its `items` name tuples exactly and remove those. Both go to the
store's `Unsubscribe` together, which deletes them in one transaction in
key order, the order a subscribe locks them in. Subscriptions only
enter the resolution of document events: a row for a recipient or a mention
lands under that key whatever its subscriptions, and claims need no
subscription, since the reader already brings them. Only users subscribe;
units and orgs cannot. Expiry stops new rows for that subscriber and
document; rows already written stay until retention, and the cleaner deletes
the expired subscription. How long a subscription lives, and when a client
makes one, is the client's policy: the service stores the item's TTL, until
time or permanent flag, and `SUBSCRIPTION_TTL` (24 h) when none is given. The
only subscriptions the service makes itself are the thread subscriptions of
comment writes, for `THREAD_SUBSCRIPTION_TTL` (see [Comments](#comments)).

**The write path.** `insertNotifications` is the feed's one writer, called by
`Ingest` through `InsertNotifications` in a transaction of its own and by the
comment and inbox stores inside the write's own transaction, once per write
with all of the write's events, each with its own keys. In that transaction
it drops, per event, the keys that already have a row for that event, walks the union
of the remaining keys in sorted order and takes an id from each key's
sequence row for every event that addresses the key, in the caller's order,
stamps `created` once, inserts one row per event and key with
`ON CONFLICT DO NOTHING` on `(key, event_uuid)`, and queues
`pg_notify('notification_update', {key, id})` per row. **The sequence rows
are the last locks the transaction takes, each locked once, in sorted key
order**, so two writers with overlapping keys cannot deadlock and a writer's
own data rows are locked before. **The row is always written: whether anyone is connected
is never a branch**, since a write cannot know, and across pods could not
know at all. A repeated `event_uuid` writes nothing new under a key that has
it, which is what makes a retried `Ingest` safe. Rows written are counted in
`elephant_user_notifications_written_total{family}` after commit.

**The cursor is held on the server.** One `notification_cursor` row per
subject and key, moved forward only, never sent to or taken from the client.
It is a separate table from the sequence on purpose: writes lock the
sequence, delivery bumps the cursor, and the two never share a row, so
delivery never contends with a write. How a stream uses it is under
[The notification stream](#the-notification-stream). A client lists with
`ListNotifications` on start, then opens the stream; there are no acks.
Delivery is at-least-once: a row can arrive twice, from the list and the
stream or from two streams, and a client ignores a row at or below the last
id it has seen for that key.

Rows are kept for `NOTIFICATION_RETENTION` (180 days) and the sequence rows
for ever, so a key's ids never restart (see
[Retention cleaner](#retention-cleaner)).

### Comments

Threads of comments on repository documents (`schema/006_comments.sql`,
`internal/comments_store.go`):

| Table | Holds |
|---|---|
| `comment_thread` | one row per thread: the repository document it is on, its kind, who started it, `updated` for list order, `resolved`/`resolved_by` (null while open) |
| `comment` | one row per comment: thread, author and author name, `deleted`/`deleted_by` (null while live), `mentioned`, the payload |

Both uuids are made by the client, which is what makes a retried write
idempotent; there is no foreign key to the document, which lives in the
repository, and none to `"user"`, since comments are keyed by the caller's
subject as the inbox is. There is no sequence id and no log: nothing tails
comments, display order inside a thread is `(created, uuid)`, and threads
are listed by `updated`. Why access, ids and deletes have this shape is
[ADR-0002](adr/0002-comment-access-follows-the-repository-document.md).

**A comment write locks at most one comment row, then the thread row, then
writes the thread subscriptions, then locks only the feed's sequence rows.**
`CreateComment` locks the thread with
`SELECT ... FOR UPDATE`, the only data row lock a post takes; when the
thread does not exist yet it inserts it with `ON CONFLICT DO NOTHING` and
locks it after, so two clients racing to create one thread both succeed and
the loser's comment lands in the winner's thread. The comment's `created` is
stamped after the lock is taken, so posts to one thread are stamped in commit
order and the thread's `updated` ends at its newest comment. The comment
insert also does nothing on conflict: a stored comment with the same uuid,
thread and payload (compared as JSON, ignoring key order and whitespace) is
answered as if just created, anything else is `already_exists`. A post to a
resolved thread reopens it. `UpdateComment` and `DeleteComment` lock the
comment row and then touch the thread, so every write takes at most one
comment lock and then the thread lock, and none can deadlock another. An
edit is the author's only and refused on a deleted comment; a delete is the
author's or, with a flag the handler sets from `doc_admin`, anyone's, and
deleting a deleted comment is a no-op. A delete keeps the row and its
payload, but no read returns the payload or the mentions of a deleted
comment. `ResolveThread` and `ReopenThread` lock the thread; resolving a
resolved thread and reopening an open one change nothing. A post or an edit
then upserts its thread subscriptions (below), plain row writes in subject
order that the fan-out never contends with. Every write that
changes something then writes its feed rows (below), whose sequence rows are
taken last, in sorted key order, after the thread lock, as the eventlog rule
requires; a comment log, if one is added, takes its counter there too.
`TestConcurrentCommentThreadCreate` and `TestConcurrentCommentPosts` guard
the comment and thread part of the order, `TestConcurrentNotificationFanOut`
and `TestConcurrentCommentReopenFanOut` the sorted sequence rows.

`mentioned` is derived in the store from the payload, the `uri` of every
`rel: mention` link in the content blocks, deduplicated and sorted, and
derived again on every edit; it is never taken from the caller. Its GIN index
serves `ListMentions`, which answers references to live comments without
their payload.

**Every comment write is a feed event, written in the comment's
transaction.**
After the comment and thread rows, the store resolves the keys and calls the
feed's fan-out, `insertNotifications`, inside the same transaction, so the
rows commit with the comment or not at all, and counts them in
`elephant_user_notifications_written_total{family="comments"}` after commit
(`writeCommentEvents`, `internal/comments_store.go`). The kinds:

| Write | Kind | Refs |
|---|---|---|
| `CreateComment` | `se.ecms.user.comments.created` | `thread`, `comment`, a `mention` per mentioned user |
| `UpdateComment` | `se.ecms.user.comments.updated` | `thread`, `comment`, a `mention` per newly mentioned user |
| `DeleteComment` | `se.ecms.user.comments.deleted` | `thread`, `comment` |
| `ResolveThread` | `se.ecms.user.comments.resolved` | `thread` |
| `ReopenThread` | `se.ecms.user.comments.reopened` | `thread` |

- **One event per change, with a fresh `event_uuid`.** The first comment on a
  new thread is a `created` event and nothing else; there is no
  thread-created kind. A post to a resolved thread makes two changes, the
  comment and the reopen, and writes two events in the one transaction:
  `created`, then `reopened` with its own `event_uuid`, so a client that
  follows thread state reads the reopen by its kind, as it would an explicit
  `ReopenThread`. The two events match different subscriptions, since kind
  and refs differ, so their key sets differ: both are resolved before any
  sequence row is locked, and both go to the fan-out in one call, which
  locks the union of their sequence rows in sorted order, so the sorted lock
  order holds across the two events and a subscription committed while the
  post waits is in neither; under each key the `created` row has the lower
  id. A repeated post, a repeated delete and a
  resolve or reopen that changes nothing write no event.
- **Keys** (`commentEventKeys`): the document's subscribers whose
  subscriptions match the event, plus each
  newly mentioned user, minus the actor, who never gets a row for their own
  change. A reader who is both subscribed and mentioned, or subscribed to
  both the document and the thread, gets one row, since the event is
  written once under the union of the keys. Newly mentioned is
  every mention of a new comment and, on an edit, the mentions the old
  payload did not have; deletes, resolves and reopens address subscribers
  only. Only user uris (`isUserURI`) count as mentioned users here; a
  mention of anything else stays in the comment and reaches no key. Thread
  participants need no keys of their own: they are subscribers, through the
  thread subscriptions below, and the event's `thread` ref matches them.
- **The event.** `document_uuid` is the thread's document. `document_type`
  is empty: threads do not store their document's type and `CreateComment`
  does not carry it. The actor is the caller's subject. A `mention` ref
  carries the user's uri in `uri`, so a reader finds its own uri there, and
  in `uuid` the uuidv5 of that uri in the URL namespace
  (`uuid.NewSHA1(uuid.NameSpaceURL, []byte(uri))`, `referenceUUIDForURI`),
  which a client can derive from any uri it knows; the refs name only the
  users the write mentions newly. A subscription whose ref uuid is a user's
  uuidv5 therefore matches that user's mention events on the document, which
  is harmless and not supported. No meta.

**Comment writes subscribe their participants to the thread.** A post
subscribes its author and the users it mentions, an edit refreshes the
author and subscribes the newly mentioned, each with a thread subscription:
the document, no kind prefix, the thread's uuid as the ref, not
document-only, which matches every event carrying the thread's ref
(`subscribeToThread`). A delete, a resolve, a reopen and a retried post
subscribe nobody. Only user uris are subscribed, and a mentioned user without
a document access check, as for a self-subscribe, since the rows carry
references only. A thread subscription expires `THREAD_SUBSCRIPTION_TTL`
(14 days) after the subject's latest post, edit or mention in the thread; the
refresh rule of [The notification feed](#the-notification-feed) means a
permanent or longer subscription to the same tuple is never shortened, and
the service never makes one permanent. The upserts run
in the write's transaction after the thread row and before the keys are
resolved, so the author's own subscription exists at resolution and the
actor is removed from the keys as before. The cleaner's sweep skips a
subscription row a write is refreshing and gets it next round; it never
waits on a comment write, so the two cannot deadlock (see
[Retention cleaner](#retention-cleaner)).

What follows from that:

- An explicit unsubscribe from the thread holds only until they next post,
  edit a comment or are mentioned in it. There is no mute.
- A mention always reaches its user for that one event through the key,
  subscribed or not; the subscription only decides whether they hear the
  replies.
- The thread's creator needs nothing of their own: posting the first
  comment subscribes them as its author.
- A resolve or a document deletion does not end the subscriptions; the TTL
  does. Why a TTL rather than permanent rows is
  [ADR-0004](adr/0004-subscriptions-narrow-on-the-document.md).

The handlers (`internal/comments_service.go`) check access before they
touch the store: the document a thread is on decides who may read and write
it, with the permission per RPC in [RPC APIs](#rpc-apis). For an edit, a delete, a
resolve or a reopen the document comes from the stored thread or comment, so
the row is read first and the check follows. A new thread takes its document
from the request; an existing one keeps its own, and the store is handed the
document that was checked, so a thread created on another document in the
meantime is refused rather than written to. After schema validation the
handler checks that every inline `<mention id>` and `<a id>` in a text block
is bound to a link in the same block with that id and the matching rel
(`mention`, `see-also`), which revisor cannot express. Timestamps are RFC3339
with fractional seconds, since `ListMentions` pages on `created`.

### The notification stream

`NotificationsService.Stream` (`internal/notifications_stream.go`) is the
service's one long-lived connection: a Connect server stream a client keeps
open, carrying feed rows and keepalives. A stream reads every key the token
carries, the reader's keys under [The notification feed](#the-notification-feed),
in sorted order.

**Start.** The handler checks the `user` scope and `replay_window_seconds`
before it sends anything and wraps its context with
`rpc.ContextWithTokenExpiry`. Each stream listens on the
`notification_update` fan-out (`Notifications`) with a filter on its own key
set, and nothing about a connection is stored, in memory or in the database:
the listener is the stream's whole presence on the pod, and ends with it. It
starts listening and sends the response headers, since a client's call
returns only once they arrive and a stream with nothing to replay would
otherwise keep it waiting for the first keepalive; then it replays. The
replay reads the subject's cursors and walks the
keys in sorted order, and within a key in id order:

- A key with a cursor sends the rows after it, created no earlier than now
  minus the replay window, 100 at a time (`ListNotificationsAfterID`).
- The subject's own key without a cursor starts from id 0 under the same
  window floor, so rows written for a subscription made on the subject's
  behalf before its first stream are delivered. Retention is far longer than
  the window, so the window is the bound.
- A unit or org key without a cursor joins at now: its cursor is set to the
  key's `notification_sequence.last_id`, 0 for a key that never had a row,
  and nothing is sent, so joining a unit does not replay its history. A row
  still being written is above that id and arrives with its wakeup.

The window is `replay_window_seconds`, 0 meaning `STREAM_REPLAY_DEFAULT`
(24 h) and anything above `STREAM_REPLAY_MAX` (7 days) the maximum; a negative
value is `invalid_argument`. Cursors for keys the token no longer carries are
ignored and left in the table.

**The cursor rule.** Every row is sent first and then the subject's cursor for
its key is bumped to its id, forward only (`GREATEST`), so two pods bumping
one cursor leave the highest. The stream also keeps its own position per key,
starting at the cursor and moved by every send, and that is what it compares
against: two streams of one subject share the stored cursor, and a stream
that compared against it would skip a row the other stream had already
bumped past. The shared cursor leaves one window: a second stream of the
same subject that reads the cursor after the first stream bumped it past a
row starts beyond that row and ignores its wakeup, so a device opening its
stream in the milliseconds a row is being delivered to another device sees
that row in its next list, not live. There are no acks. A send that never
arrived is a missed toast, not a lost row: the client lists on start.

**Live.** A wakeup `{key, id}` for a key in the stream's set is queued for the
stream, up to 64; one at or below the stream's position is ignored, and
otherwise the handler reads the key forward from the stream's position, the
replay's read with the same window floor, and sends what it finds. That is
usually the one row the wakeup names; a row of the same key whose wakeup
never reached the stream goes out ahead of it, so a missed wakeup delays a
row until the next wakeup on its key and never loses it. Every pod's LISTEN
receives every wakeup, so two pods holding streams for one subject both
send. The fan-out drops a wakeup that does not fit without telling anyone,
so the stream's filter queues the wakeup itself and, when the queue is full,
counts the drop in `elephant_user_stream_wakeups_dropped_total` and flags
it. Before the next wakeup is handled, the stream re-reads every key from its
position, so a dropped row on a key that sees no further wakeup is sent too.
The listener registers on its own goroutine while the replay starts, so a
row committed in the gap before it registers and after the replay read its
key is not announced; the next wakeup on the key sends it.

**Reconnect.** Notifies sent while the replica's LISTEN connection is down
are lost. The subscriber calls `RereadStreams` on every reconnect
(`pg.WithOnReconnect`), which sends a sentinel event with an empty key
in-process through the `Notifications` fan-out; every open stream on the
replica takes it as a flag, the way it flags a dropped wakeup, and re-reads
all of its keys. The hook runs once the new LISTENs are in place, so a row
committed while the streams re-read their keys is queued on the connection
and announced as soon as the hook returns; nothing falls between the re-read
and the subscription.

**Keepalive.** A timer started after the replay and restarted on every send
sends a `Keepalive` with the server time, RFC3339 with fractional seconds,
when the stream has been quiet for `STREAM_KEEPALIVE` (20 s). It is what keeps
a quiet stream under the ingress idle timeout; see
[`ops.md`](ops.md#long-lived-connections).

**End.** A stream has no clean end: the handler returns only when its context
ends, and returns the context's cause, never nil, so a client never reads an
ended stream as the end of the data. The token expiring gives
`rpc.ErrTokenExpired`, answered `unauthenticated`; a deploy drain gives
`rpc.ErrDraining`, answered `unavailable` (elephantine's drain interceptor,
installed by `NewDefaultServiceOptions` on every `RegisterConnect` mount and
closed by the API server before it shuts its listeners down); a client that
goes away is `canceled`. A failed query or send while the context is live is
`internal`. The listener goroutine is stopped and waited for before the
handler returns.

### Retention cleaner

`RunCleaner` (`internal/store.go`) runs under `joblock.Run` with lock name
`cleaner`, so one replica at a time owns it. **The first sweep runs as soon as
the lock is acquired**, then a ticker fires every `CLEANUP_INTERVAL` (default
12 h); each sweep deletes `message` rows older than two weeks,
`inbox_message` rows older than six months, expired
`notification_subscription` rows and `notification` rows older than
`NOTIFICATION_RETENTION` (180 days). The two feed steps delete 1000 rows a
statement until a statement deletes fewer, so a backlog never holds one long
transaction. The subscription delete picks its batch with `FOR UPDATE SKIP
LOCKED`, so it never waits on a row a writer is refreshing: it skips the row,
and the next sweep deletes it if it is still expired then. It repeats its
expiry test outside the subquery that picks the batch all the same, since
Postgres re-checks only the outer conditions on a row that changed under the
delete. Sweeping on acquisition is what
makes the interval a ceiling rather than a minimum: a lock that changes hands
on every deploy would otherwise restart the countdown each time and never
reach a tick. A failed sweep is logged and left for the next tick without
releasing the lock; the callback returns only when its context is cancelled
(shutdown or lock loss), and returns nil then, because the job lock counts a
returned error as a failed run. The job lock library paces restarts, recovers
panics and reports `pg_job_lock_*` metrics; the contract and the pacing are in
elephantine's `docs/joblock-restart-semantics.md`.

## Real-time plumbing

Five Postgres NOTIFY channels, one `pg.FanOut` each on `PGStore`, one LISTEN
connection per replica (`pg.Subscriber` on the direct pool):

| Channel | Published by | Woken consumers |
|---|---|---|
| `message_update` | `InsertMessage` | `PollMessages` handlers for that recipient |
| `event_log_update` | every eventlog writer | `PollEventLog` handlers whose owner set contains the row's owner |
| `schema_update` | generation activation | validator reload loop, `GetActiveConfigGeneration` long-polls |
| `deprecation_update` | `UpdateDeprecation` | validator reload loop |
| `notification_update` | the feed fan-out, from `Ingest` and every comment or inbox write, once per key written, payload `{key, id}` | `Stream` handlers whose key set contains the key |

`pg_notify` is always issued inside the writing transaction; Postgres delivers
it at commit and discards it on rollback. **LISTEN is a session-level command
and does not survive PgBouncer's transaction pooling**, which is why the
subscriber is bound to the direct pool while queries may go through the
bouncer. The subscriber pings itself every 5 minutes and reconnects after
7 minutes of silence, and calls the notification streams' re-read on every
reconnect (see [The notification stream](#the-notification-stream)); a fully
dead connection is therefore self-healing, and
consumers never depend on notifications for correctness — every poller
re-reads, and the validator rechecks every 5 minutes.

The FanOut recovery machinery elephantine offers (bouncing a LISTEN that is
alive but not delivering, after consecutive polls that found unannounced
work) is deliberately not wired: it needs a consumer with continuous writes
to accumulate a streak, and schema changes happen a few times a month.

## Schemas and config generations

Settings documents, inbox messages and comment bodies are validated against
[revisor](https://github.com/ttab/revisor) constraint sets stored in Postgres
and managed at runtime through the `ConfigurationService`. Tables
(`schema/003_config_generations.sql`):

| Table | Holds |
|---|---|
| `document_schema` | every schema version ever registered, `(name, version) → spec, usage` |
| `config_generation` | a named set of schemas that are active together; `identity_hash` makes registration idempotent; a partial unique index allows exactly one `active` row |
| `config_generation_schema` | which `(name, version)` each generation includes, one version per name |
| `deprecation` | `label → enforced` |

Each schema declares a **usage**, `settings`, `inbox` or `comments`, and
the validator builds one `revisor.Validator` per usage from the active
generation. A settings type therefore cannot validate as an inbox message or
vice versa; before v1.3.0 one shared validator accepted either. The `inbox`
usage, called `messages` before v1.12.0, holds `se.ecms.user.inbox`, the
`core/inbox-message` document whose `uri` is `core://inbox-message/<uuid>`,
the message's own uuid. The
`comments` usage holds `se.ecms.user.comments`, the body of a comment
(`core/comment`); its html policies are its own, since a policy is only
visible to the validator of the usage that declares it.

`RegisterConfigGeneration` (scope `schema_admin`) validates every spec,
dry-runs building a validator per usage so a generation that cannot be built
is never stored, hashes the `(name, version)` set and returns the existing
generation when the hash matches. Registering and activating are separate
steps unless `activate` is set, so a diff can be inspected first.
`ActivateConfigGeneration` flips the single active row and publishes
`schema_update`. `GetActiveConfigGeneration(known_id, wait_seconds,
only_changed)` is a long-poll of at most 10 s for remote consumers that want
to live-refresh.

The validator (`internal/validator.go`) loads the active schemas and the
enforced deprecations at startup — **startup fails if the active generation
cannot be loaded**, but an environment with no active generation starts and
serves: validated writes fail with an internal error until one is activated,
and the optional `schemas` readiness entry reports it without failing the
probe, so a fresh deployment can be seeded through its own API. Reloads are
triggered by either NOTIFY channel, by a 5-minute recheck, or by
`RefreshSchemas` (tests); a failed reload keeps the previous validators and
is logged with a count key.

**Deprecations** are revisor labels toggled per label: an unenforced
deprecation is logged with the document UUID and counted in
`elephant_user_deprecations_total{label}` and
`elephant_user_docs_with_deprecations_total{doc_type}`; an enforced one turns
the use into a validation error. The counters are how you learn that no
client sends a deprecated construct any more, which is when enforcing it is
safe.

The three embedded constraint sets, `internal/se.ecms.user.settings.json`,
`internal/se.ecms.user.inbox.json` and
`internal/se.ecms.user.comments.json`, are seed fixtures: tests register them
as generation 1, and a new environment registers them through the API. The
service never seeds itself.

## RPC APIs

Every RPC of the two services defined in `github.com/ttab/elephant-api/user`,
`Settings` and `Messages`, is served on two paths from the same handler:

- Twirp: `POST /twirp/elephant.user.<Service>/<Method>`, protobuf or JSON.
- Connect: `POST /elephant.user.<Service>/<Method>`, protobuf or JSON, and
  gRPC over HTTP/2 on the same path. Adapters in
  `elephant-api/user/userconnect`.

The four services defined in `github.com/ttab/elephant-api/elephant/user/v1`
are Connect only, with no Twirp mount:
`POST /elephant.user.v1.CommentsService/<Method>`
(`internal/comments_service.go`; see [Comments](#comments)),
`POST /elephant.user.v1.ConfigurationService/<Method>`
(`internal/config_service.go`),
`POST /elephant.user.v1.NotificationsService/<Method>`
(`internal/notifications_service.go`, and `internal/notifications_stream.go`
for the server stream `Stream`; see
[The notification stream](#the-notification-stream)) and
`POST /elephant.user.v1.InboxService/<Method>` (`internal/inbox_service.go`;
see [Inbox messages](#inbox-messages)).

Every request carries a bearer JWT; authentication is HTTP middleware in front of every handler, and a
missing or invalid token is `unauthenticated` (401). Each handler then checks
its scope explicitly — an identified caller without the scope gets
`permission_denied` (403) with the accepted scopes in the
`required_any_of_scopes` error meta.

| Service | RPCs | Scope |
|---|---|---|
| `Settings` | `GetDocument`, `ListDocuments`, `UpdateDocument`, `DeleteDocument`, `GetProperties`, `SetProperties`, `DeleteProperties`, `PollEventLog` | `user`; writing a document owned by an org or unit also needs `doc_admin` and membership |
| `Messages` | `PushMessage`, `PollMessages` | `user` |
| `CommentsService` | `CreateComment`, `UpdateComment`, `DeleteComment`, `GetThread`, `ListThreads`, `ResolveThread`, `ReopenThread`, `ListMentions` | `user` and a document permission (below); `doc_admin` to delete others' comments |
| `ConfigurationService` | `RegisterConfigGeneration`, `ActivateConfigGeneration`, `UpdateDeprecation` | `schema_admin` |
| `ConfigurationService` | `GetActiveConfigGeneration`, `ListConfigGenerations`, `GetSchema`, `GetDeprecations` | `schema_admin` or `schema_read` |
| `NotificationsService` | `Subscribe`, `Unsubscribe`, `ListSubscriptions`, `ListNotifications`, `Stream` | `user`; another user's subscriptions need more (below) |
| `NotificationsService` | `Ingest` | `user_notify`, and no other scope will do |
| `InboxService` | `SendMessage`, `GetMessage`, `ListMessages`, `SetReadState`, `HideMessage` | `user`; `SendMessage` to a unit or org also `doc_admin` + membership |

Identity comes from the token only: `sub` is the user, `org` a single
organisation URI, `units` a list of unit URIs, all in the `core://user/…`,
`core://org/…`, `core://unit/…` form that owners and recipients use. **The
service has no membership directory**: it never learns who is in an org or a
unit, only what each caller's own token claims. Anything that looks like
group delivery must be read-side (a shared row matched against the reader's
claims at poll time, as `PollEventLog` does), never push-time fan-out to
enumerated members.

Access to a repository document is the repository's to decide, not a scope
here. `internal/permissions.go` asks elephant-repository's
`Documents.GetPermissions` over Connect, with the caller's bearer token
forwarded, and maps the answer's `r`, `w` and `m` keys to read, write and meta
write. The repository refuses a token without one of `doc_read`,
`doc_read_all`, `doc_write`, `doc_delete` or `doc_admin` before it reads the
ACL; that refusal comes back as nothing granted, so a handler answers its own
`permission_denied`. Answers, refusals included, are cached per subject and
document for 30 s (`DefaultPermissionsCacheTTL`) and not extended by hits, so
an ACL change reaches this service within that window. A failed lookup is not
cached. With `REPOSITORY_ENDPOINT` empty the lookup is replaced by one that
grants nothing.

The `CommentsService` RPCs need the `user` scope and then the permission below on
the document the thread is on:

| RPC | Document permission | Also |
|---|---|---|
| `CreateComment` | write | |
| `UpdateComment` | write | the caller wrote the comment |
| `DeleteComment` | write | the caller wrote the comment, or holds `doc_admin` |
| `GetThread`, `ListThreads` | read | |
| `ResolveThread`, `ReopenThread` | write | |
| `ListMentions` | none | the caller's own mentions only, as references without payloads |

`doc_admin` affects nothing else here. A document the repository refuses is
`permission_denied`, one it does not know is `not_found`, and a failed lookup
is `internal`. The other error codes:

- `invalid_argument`: a missing or malformed uuid; a payload that fails
  validation or has an inline id without a matching link; a new thread
  without `document_uuid`; a `document_uuid` other than an existing thread's;
  a non-empty `kind` on `CreateComment` that is not reverse domain notation,
  on an existing thread too (rule below); a negative `size`; a malformed `before`.

A thread's `kind` must match
`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*){2,}$`, the elephant client's plugin id
rule, as in `se.ecms.user.comments.factcheck`. The handler checks it with `checkReverseDomainNotation` before it reads the
thread; the shape only, never a prefix, so a client may own kinds under its
own.
- `not_found`: an unknown thread or comment.
- `permission_denied`: an edit of another author's comment, or a delete of
  one without `doc_admin`.
- `already_exists`: a comment uuid reused with another thread or payload.
- `failed_precondition`: an edit of a deleted comment.

The `NotificationsService` RPCs and what they need beyond the scope:

| RPC | Needs | Answers |
|---|---|---|
| `Subscribe` | for another user, write on every document in the request | the subscriptions as stored, each with its kind prefix, ref uuid and `doc_only` |
| `Unsubscribe` | for another user, write on every document named by `document_uuids` or `items` | nothing |
| `ListSubscriptions` | for another user, `doc_admin` | the user's live subscriptions, ordered by document, kind prefix, ref uuid and `doc_only` |
| `ListNotifications` | nothing | rows under the caller's sub, org and units, newest first |
| `Stream` | nothing | a stream: rows after the caller's cursors, then live rows and keepalives |
| `Ingest` | nothing | nothing, so a producer never learns who was subscribed |

An empty `user` is the caller; another user is a user uri in any of the three
forms a token's `sub` can take, the ones the comments schema accepts for a
mention: `core://user/…`, `core://application/…` for a client on client
credentials, or `keycloak://user/…`, which elephantine passes through as is.
The
document permission is asked of the repository as for comments, and one
refusal fails the whole call with `permission_denied` before anything is
written; an unknown document is `not_found`. A subscription item's lifetime is
a positive `ttl_seconds`, an `until` in the future, `permanent`, or none for
`SUBSCRIPTION_TTL`; `expires` is RFC3339 with fractional seconds, empty for a
permanent subscription. An item narrows with `kind_prefix` (reverse domain
notation, at least two labels, checked by `checkReverseDomainNotation`),
`ref_uuid` and `doc_only`, matched by the rule in
[The notification feed](#the-notification-feed); an unset ref uuid is
answered as an empty `ref_uuid`. A `ref_uuid` together with `doc_only` would
match nothing and is refused: the document itself and one thread are two
items. `Unsubscribe` takes `document_uuids`, which removes each document's
broad subscription, and `items`, `SubscriptionSelector`s naming the same
four fields and validated like subscribe items, which remove exactly the
tuples they name; one of the two is required, and with both the union is
removed in one transaction. `ListNotifications` takes `limit` 0 as 50 and caps it
at 200. It orders rows by `created`, then key, then id, all descending, and
the next page is the rows that sort strictly before the `before`,
`before_key` and `before_id` a client passes from the last row it got, so a
page that ends inside a group of rows sharing one timestamp, one event under
several of the caller's keys, is followed by the rest of the group. `before`
alone is the rows created strictly before that time. Each key's rows are read
from `notification_key_created_idx` and merged. `Ingest`
without `recipient` writes a row under every subject with a live subscription
matching the event, and nothing when there is none; with one it writes under that key only. An
empty `actor` is the caller. A repeated `event_uuid` writes nothing new under a
key that already has it.

- `invalid_argument`: a missing or malformed uuid (`items.N.document_uuid`,
  `items.N.ref_uuid`, `document_uuids.N`, `document_uuid`, `event_uuid`,
  `refs.N.uuid`); an empty `items` on `Subscribe`; neither `document_uuids`
  nor `items` on `Unsubscribe` (named `document_uuids`); a `kind_prefix` that
  is not reverse domain notation with at least two labels
  (`items.N.kind_prefix`); a `ref_uuid` together with `doc_only`
  (`items.N.doc_only`); a `user` that is not a `core://user/`,
  `core://application/` or `keycloak://user/` uri with an id; a
  `ttl_seconds` that is not positive; an `until` that is malformed or not in
  the future; a negative `limit`; a malformed `before`; a `before_key`
  without `before`, or one that is not a user, unit or org uri; a
  `before_id` without `before_key`, or a negative one; a missing `kind`, or one
  that is not reverse domain notation; a `recipient` that is not a user uri in
  one of those three forms, a `core://unit/` or a `core://org/` uri; a ref
  without `rel`; a ref with the nil uuid (`refs.N.uuid`), which refers to
  nothing; a ref with a `uri` (`refs.N.uri`), which only the service
  sets; a negative `replay_window_seconds`.
- `permission_denied`: a missing scope; another user's subscriptions without
  the document permission or `doc_admin`.
- `not_found`: a document the repository does not know, for another user's
  subscriptions.

The two stacks answer the same call to `Settings` or `Messages` differently
on the wire, and the differences are pinned by the goldens in
`testdata/TestDualStackBodies/`:

- JSON field names: Twirp spells them as in the proto (`schema_version`),
  Connect in protojson's lowerCamelCase (`schemaVersion`). Both accept either
  spelling in a request.
- Error body: Twirp `{"code","msg","meta"}`, Connect
  `{"code","message","details"}` with the meta as an `ErrorMeta` detail.
- HTTP status for a few codes: `canceled` is 408 on Twirp and 499 on Connect,
  `deadline_exceeded` 408 and 504, `failed_precondition` 412 and 400.
- Deadlines: a Connect client's `Connect-Timeout-Ms` becomes the handler's
  context deadline. The long polls (`PollEventLog`, `PollMessages`,
  `GetActiveConfigGeneration`) answer
  `deadline_exceeded` when it runs out and `canceled` when the caller goes
  away (`waitEndedError`). Twirp has no timeout header. A
  `Connect-Timeout-Ms` on `Stream` ends it with `deadline_exceeded`, so a
  client should not set one.

Handlers construct every error with the `elephantine/rpc` helpers
(`rpc.Internalf`, `rpc.InvalidArgument`, `rpc.NotFound`, ...), which return a
`*connect.Error`. The Twirp mount's interceptor translates them on the way
out, so a Twirp caller sees the same code, message and `meta` map as before;
`TestDualStackErrorParity` holds both stacks to that. Every handler error
carries a code, a failed query or a marshalling failure included, because the
two stacks default an uncoded error differently (Twirp `internal`, Connect
`unknown`). Nothing in the handlers imports `twitchtv/twirp`; the Twirp mount
itself lives in the generated code in elephant-api. The remaining migration
step is retiring the Twirp mount in the next major release; the playbook is
elephantine's `docs/migration-service.md`, the wire details `docs/connect.md`.
