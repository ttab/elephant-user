# elephant-user

The per-user data service of the Elephant platform: settings documents and
properties per owner, durable inbox messages addressed to users, units and
orgs, ephemeral system messages, comment threads on repository documents,
the notification feed that tells users what happened to documents they follow,
and the revisor schemas those documents are validated against. Document, NewsDoc,
version, ACL, permission, scope, eventlog and the other platform terms are
defined by
[elephant-repository's glossary](https://github.com/ttab/elephant-repository/blob/main/CONTEXT.md)
and are not redefined here; where a term below narrows one of them, it says
so.

## Language

### Identity

**Owner**:
A URI that settings state and inbox messages are addressed to: a user (a
subject URI), a unit (`core://unit/<id>`) or an org (`core://org/<id>`). A caller's owners are the `sub`, `org` and `units`
claims of their token, and nothing else.
_Avoid_: Target, principal, account

**Subject**:
The caller themselves, the `sub` claim as elephantine normalises it to a URI,
in one of three forms: `core://user/<id>` for a bare `sub`,
`keycloak://user/<id>` when the `sub` already is a URI and is kept as is, and
`core://application/<client>` for a client-credentials token. A subject is one
of the caller's owners; it is the one their read state is kept under.
_Avoid_: User id, current user

**Recipient**:
The owner an inbox or system message was addressed to. For a system message
always a subject; for an inbox message any owner. On `Ingest`, the one key a
producer names instead of the document's subscribers.
_Avoid_: Addressee, destination

**Reader**:
A caller reading the inbox: their owners decide what is addressed to them,
their subject decides whose read state applies. In code, `InboxReader`.
_Avoid_: Consumer, viewer

**Group recipient**:
A unit or an org as recipient. Sending to one requires the `doc_admin` scope
and membership; what the send creates is a broadcast.
_Avoid_: Team, department

**Membership**:
Having a unit or org among one's own claims. The service has no membership
directory and can never enumerate the members of a group; it only knows what
each caller's token says about that caller.
_Avoid_: Group lookup, directory

### Inbox

**Inbox message**:
A durable NewsDoc document of type `core/inbox-message` addressed to a
recipient, kept six months, with one row however many readers it has, served
by `InboxService`. Its id names it in the RPCs and pages `ListMessages`. The
document's uuid makes a send idempotent per recipient; its `uri` is
`core://inbox-message/<uuid>`. The same uuid sent to two recipients is two
messages with two ids, and a reader who is both sees two, each with its own
read state.
_Avoid_: Notification (that is a feed row), mail, inbox item

**Broadcast**:
An inbox message addressed to a group recipient. One row; every member reads
it under their own read state. Never fanned out.
_Avoid_: Mass message, announcement (that is a use, not the term)

**Read state**:
One reader's `is_read` and `hidden` flags for one message, in
`inbox_message_state`. Absent means unread and visible. `SetReadState` sets
`is_read` on the one message its id names; a hidden message takes none.
_Avoid_: Message status, flags

**Hide**:
What `HideMessage` does: set `hidden` on the caller's read state so the
message leaves their lists and `GetMessage` while staying for every other
reader. There is no un-hide and no deletion of the shared row by a reader.
_Avoid_: Delete (in prose about what happens to the row), dismiss

**Send**:
What `SendMessage` does: store an inbox message for a recipient, with the
caller's `sub` as `created_by`. A send whose `(recipient, uuid)` already
exists with the same payload is answered with the existing message and
stores nothing, which makes a retry safe; the same uuid with a different
payload is a conflict, `already_exists`. System messages are pushed, not
sent.
_Avoid_: Push (that is a system message), deduplication, upsert

**System message**:
An ephemeral typed key-value message to one subject, two weeks of retention,
pushed with `PushMessage` and polled with `PollMessages`, the two RPCs left
in the `Messages` service. Frozen: the elephant client BFF and chrome depend
on the shapes.
_Avoid_: Toast (that is what the client does with it), notification (that is a feed row)

### Settings

**Settings document**:
A schema-validated NewsDoc document owned by an owner and keyed by
application, type and key. Shared when its owner is a unit or org; writing a
shared one needs `doc_admin` and membership.
_Avoid_: Setting, preference document, config

**Property**:
A flat key-value preference, private to its subject, keyed by application and
key.
_Avoid_: Setting, attribute

**Eventlog**:
Narrower than the platform's: this service's change stream over settings
documents and properties only, tailed with `PollEventLog`. Inbox messages do
not enter it.
_Avoid_: Audit log, history

### Comments

How threads are stored and checked is in
[`docs/architecture.md`](docs/architecture.md#comments); why access follows
the document is
[ADR-0002](docs/adr/0002-comment-access-follows-the-repository-document.md).

**Thread**:
A flat, ordered list of comments on one repository document, identified by a
uuid the client makes. Its first comment creates it; it is resolved and
reopened as a whole and never deleted. There are no replies or sub-threads.
_Avoid_: Conversation, discussion, sub-thread

**Comment**:
One entry in a thread: a NewsDoc document of type `core/comment`, validated
under the `comments` usage, written by its author's subject and edited by
that subject only. Its uuid is the client's.
_Avoid_: Note, reply, annotation

**Anchor**:
The element in a repository document's text whose id is a thread's uuid,
placing the thread on a span. It lives in the document, not here: the service
never reads it, a thread without one is about the whole document, and an
anchor without a thread is one not saved yet.
_Avoid_: Marker, highlight

**Kind**:
A name in reverse domain notation: lowercase labels that start with a letter,
at least three joined by dots. A thread is created with one, possibly empty,
such as `se.ecms.user.comments.factcheck`, fixed for its life; every event on
the feed has one, saying what happened, such as
`se.ecms.user.comments.created`, or for the inbox
`se.ecms.user.inbox.received`, `.read`, `.unread` and `.hidden`, whose rows
carry the message's id in their meta. The service checks the shape, never the
prefix. A label for clients; not a schema usage and not a permission.
_Avoid_: Type, category

**Mention**:
A `rel: mention` link in a comment's text block, bound by id to a `<mention>`
element, whose `uri` is a subject. The service derives a comment's mentioned
subjects from these links on every write and never takes them from the
caller. A user mentioned by a write, newly on an edit, gets a feed row for
it, with the mention among its refs; `ListMentions` lists every live comment
that mentions them.
_Avoid_: Tag, notification

**Deleted comment**:
A comment its author, or a `doc_admin`, has deleted. It stays in its thread
with `deleted` and `deleted_by` set, and no read returns its payload or its
mentions. A thread counts only its live comments; one with none left can have
its anchor removed.
_Avoid_: Tombstone, soft delete, removed comment

**Document permission**:
The caller's read, write or meta write on a repository document, as the
repository's `GetPermissions` answers it for the caller's own token. The
repository owns the ACL and the permission; this service only asks, caches
the answer for 30 s, and gates every thread on it. Not a scope, and not an
ACL kept here.
_Avoid_: Thread ACL, comment scope

### Notification feed

How the feed is written and read is in
[`docs/architecture.md`](docs/architecture.md#the-notification-feed); why it
is a keyed log is
[ADR-0003](docs/adr/0003-notification-feed-is-a-keyed-log.md).

**Feed**:
The log of notifications, one per event and key, that users list and stream.
_Avoid_: Activity log, timeline, eventlog (that is the settings change stream)

**Key**:
The uri a notification is written under and read by: a user in any of a
subject's three forms, a unit or an org. A reader's keys are its owners, the
claims of its token, so a unit or org key is one every member brings.
_Avoid_: Channel, topic, routing key

**Notification**:
One row of the feed: an event under one key, with that key's own
commit-ordered id. It names the event's kind, document, refs and actor and
carries no body. "Row" or "feed row" is fine where the table is meant.
_Avoid_: Alert, toast (that is what the client does with it), message

**Event**:
Narrower than the platform's: something a producer reports about one
document, identified by its `event_uuid` and written as one notification per
key it addresses. Not an entry of the repository's or this service's
eventlog.
_Avoid_: Notification (that is one key's row of it), change

**Producer**:
What writes events to the feed: a client holding `user_notify` through
`Ingest`, or this service's own comment writes. A producer reports what
happened to a document and never decides who hears of it, unless it names a
recipient.
_Avoid_: Publisher, sender, source

**Subscription**:
A user's interest in one document, with an expiry or none: while it lives,
the document's events it matches become notifications under that user's key.
It covers every event on the document unless narrowed by a kind prefix, a
ref or document-only, and a user may hold several. Only users subscribe;
claims need none. How a subscription matches is in
[`docs/architecture.md`](docs/architecture.md#the-notification-feed); why it
narrows this way is
[ADR-0004](docs/adr/0004-subscriptions-narrow-on-the-document.md).
_Avoid_: Follow, watch, interest

**Broad subscription**:
A subscription with no kind prefix, no ref and not document-only: every event
on its document. Unsubscribing from a document removes only this one.
_Avoid_: Plain subscription, document subscription

**Kind prefix**:
What narrows a subscription to some kinds: a kind, or the leading labels of
one, matched on whole labels, so `se.tt.wires` covers `se.tt.wires.updated`
and not `se.tt.wiresx.updated`. Empty covers every kind.
_Avoid_: Topic, filter

**Ref**:
Something inside the event's document that the event is about, such as a
thread, a comment or a mentioned user, named by a uuid. Any ref makes the
event miss document-only subscriptions, so context that is not a target goes
in meta. A subscription narrowed to a ref matches the events carrying its
uuid.
_Avoid_: Link (that is a NewsDoc link), attachment

**Document-only**:
A subscription that matches only events about the document itself, the ones
without refs, so that it hears of the document and not of every thread on
it. It cannot also name a ref.
_Avoid_: Document-level subscription (every subscription is to a document)

**Thread subscription**:
A subscription narrowed to a comment thread's uuid as its ref, which the
service makes itself for each author of a comment in the thread and each
user mentioned in it, so that they hear the replies. It expires some time
after the person's latest post, edit or mention in the thread and is never
permanent.
_Avoid_: Participation, following a thread

**Replay window**:
How far back a notification stream sends rows after its cursors when it
opens, asked for in the request and capped by the service.
_Avoid_: History, backlog

**Keepalive**:
A message a notification stream sends when it has been quiet for a while, so
that the ingress does not close it as idle; it carries the server's time and
no data.
_Avoid_: Heartbeat, ping

### Ids and streams

**Commit-ordered id**:
An id handed out by a `sequence_counter` row inside the writing transaction,
so that id order equals commit order and a cursor never skips an entry. Both
the eventlog and the inbox use one, the inbox as a page key that nothing
tails; system messages use a per-recipient
counter and the feed a per-key one; comments have none, since nothing tails
them: a reader follows comment writes through the feed.
_Avoid_: Serial, sequence (the Postgres object, which is what this replaces)

**Cursor**:
A reader's position in a log, valid because the ids it moves over are
commit-ordered. On the polls the client carries it as `after_id`, one for
everything the caller can read; on the notification stream the service holds
it per subject and key, moves it forward only, and the client never sees it.
_Avoid_: Offset, bookmark. "Position" is fine for a stream's in-memory copy
of its cursor, which is what the code calls it.

**Wakeup**:
What a NOTIFY is: a signal that a waiting poll should re-read, or that a
stream should read the one row it names, never the data itself. Delivery is
best effort; every poller re-reads and a stream that missed one replays.
_Avoid_: Event delivery, push

### Schemas

**Config generation**:
A named, immutable set of revisor schema versions that is active together;
exactly one is active. Registered and activated through the Configuration
service, never seeded by the service itself.
_Avoid_: Schema set, schema version (that is one schema's version)

**Usage**:
Which kind of document a schema validates: `SETTINGS`, `INBOX` or
`COMMENTS`. `INBOX` was called `MESSAGES` before v1.12.0. A schema validates only its own usage.
_Avoid_: Kind (that is a thread's or an event's label), category
