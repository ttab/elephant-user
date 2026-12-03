# The notification feed is a keyed log with a server-held cursor

Decided 2026-11-12.

The notification feed is one table of rows, each an event under one key: a
user uri, a unit uri or an org uri. Each key has its own commit-ordered ids,
handed out by a lock row per key, and a reader's keys are the `sub`, `org` and
`units` claims of its token. We chose a keyed log over a per-user log built by
fanning each event out to every recipient because the service has no
membership directory ([ADR-0001](0001-inbox-shared-row-with-per-reader-state.md)):
an event for a unit cannot be turned into one row per member, but it can be one
row under the unit's key that every member reads with the claims they bring.
Per-key ids rather than one global counter keep writers to different keys from
contending, and need no order across keys, which no client acts on.

Document events reach users through subscriptions the service stores, one row
per user and document with an expiry, resolved at write time: a producer
reports that something happened to a document, and the write turns it into
rows under the keys of that document's live subscribers. Producers never
derive recipients and know nothing about subscriptions. Units and orgs do not
subscribe; claims need no subscription, because a claim key is already one
the reader brings. The cursor is held on the server, one forward-only position
per subject and key, and never shown to the client, which lists on start and
then opens the stream. No cursor shape, global integer or opaque map, reaches
a client, so neither can lock one in. There are no acks: a push that never
arrived is a missed toast, not a lost row.

## Considered options

- **A per-user log built from an outbox.** Covers every recipient that can be
  named at build time, and none addressed to a group. Rejected for the
  membership hole: it would need a membership sync from Keycloak, or a second,
  read-side model for groups beside it.
- **One global counter across all keys.** One cursor and one query per
  reader, and the eventlog's proven shape. Rejected because every write in the
  feed would serialise on one row, and because a client-held global cursor is
  the one choice that cannot be moved from later.
- **Recipients resolved at read time**, a reader bringing its subscribed
  documents as keys. Rejected: document rows would be written under the
  document, and the subscription would live in the connection, so a user
  subscribed on someone else's behalf, an assignee who never opened the
  document, would get nothing.
- **A client-held cursor.** Rejected for the lock-in above; the server knows
  the reader's keys from the token, so the client has nothing to carry.

## What an outbox would change

Ids are assigned and keys fanned out inline, in the writer's transaction. If
contention on a hot key or enrichment that has to leave the write path ever
calls for an outbox, writers append to it and a single builder becomes the
sole writer per key; the lock row is no longer needed, since the next id is
`MAX(id) + 1` under the key. Nothing the client sees moves, because per-key
ids, the server-held cursor and the unique `(key, event_uuid)` are the
contract, and the fan-out already takes a source event and its keys so that a
builder can call it unchanged.

## Consequences

- A row is written whether or not anyone is connected: no write can know
  across pods, so connection state is never a branch on the write path.
- The sequence rows are the last locks a writing transaction takes, in sorted
  key order; the cursor is a separate row, so delivery never contends with
  writes.
- Kept open, each its own later decision: thread participants as keys of a
  comment event; narrower subscriptions than a whole document; read state on
  feed rows; the settings, inbox and system message families writing rows
  next to their polls; an outbox and builder. Thread participants and
  narrower subscriptions are decided in
  [ADR-0004](0004-subscriptions-narrow-on-the-document.md). The inbox family
  is decided: its writes produce rows, described under
  [Inbox messages](../architecture.md#inbox-messages).
