# Subscriptions narrow on the document

Decided 2026-11-30.

A subscription stays anchored on one document and narrows from there, on three
dimensions: a kind prefix, one ref uuid, and document-only. The same rule
holds on both sides of the feed. A producer names the document an event is
about and puts everything more specific in its refs; a subscriber names the
document it follows and puts everything more specific in the subscription. So
nobody routes on a uuid it cannot place: every subscription has a document the
repository can answer a permission check for, and every event has a document
its subscriptions are looked up by. The kind prefix matches on label
boundaries (`se.tt.wires` covers `se.tt.wires.updated`, not
`se.tt.wiresx.updated`), which reuses the reverse domain kinds producers
already own instead of adding a filter language. A tuple with everything unset
is the broad subscription, every event on the document, which is what a
subscription meant before.

The dimensions are typed NOT NULL key columns, with `''`, the nil uuid and
`false` meaning unset. A NULL cannot sit in a primary key; a unique index over
nullable columns needs `NULLS NOT DISTINCT`, and that index cannot be the
replica identity; and every exact-tuple query, unsubscribe and refresh alike,
would silently miss a row holding a NULL. Subscribing again to an existing
tuple refreshes it: a permanent subscription stays permanent, and an expiring
one keeps the later of the two expiries. `GREATEST` alone is wrong, because
Postgres' `GREATEST` ignores NULLs and a NULL expiry is a permanent
subscription: an expiring re-subscribe would end a permanent one, and a
permanent re-subscribe would not take.

`doc_only` means the event has no refs at all, and any ref narrows an event.
A ref is a target, something inside the document the event is about; context
that is not a target goes in `meta`. A producer therefore picks one audience
per event. A planning republished because assignment A moved is wanted by a
desk following the planning at document level and by a reporter following A;
today the producer must choose between a ref to A, which loses the desk, and
no ref, which loses the reporter. If a producer ever needs both, the extension
is a per-ref context flag that `doc_only` ignores, not a looser `doc_only`.

Thread participants are thread subscriptions, the tuple (document, no kind
prefix, the thread's uuid, not document-only), which comment writes make for
the author and the newly mentioned users with a TTL counted from their latest
post or mention. Permanent rows were the alternative, and they would mean
rows the cleaner never removes, a resolve and a document deletion that have to
unsubscribe the participants, a migration to invent expiries if the choice is
ever undone, and a mute as the only way to decline.

## Considered options

- **Subscribe to any uuid**, a thread or an assignment subscribed to as if it
  were a document. Rejected: a subscription to a thread uuid cannot be placed.
  The handler cannot ask the repository whether the user may read it, and the
  writer of an event about the thread would have to know to look it up under
  the thread rather than the document.
- **Filter in the client.** Rejected: every subscriber of a document gets a
  row for every event on it, written, streamed and retained, to be thrown away
  on arrival.
- **A filter language** over kinds, refs and meta. Rejected: the kind prefix is
  the only filter anyone asked for, and the kinds already exist with owners.
- **NULL for unset.** Rejected for the key, index and query reasons above.

## Mute is a separate rule

Declining a thread for good needs a mute: the same tuple with the opposite
sign, applied after the keys are resolved. It is not built. An unsubscribe
from a thread holds only until they next post, edit a comment or are
mentioned there.
A mute needs a precedence decision first: either a mute always wins, or the
most specific rule wins, so that a mute on the document can be overridden by a
subscription to one thread in it.

## Consequences

- One user may hold a broad and several narrow subscriptions to a document;
  an event is written once under their key however many match.
- `Unsubscribe` by document removes only the broad tuple, so a client that
  unsubscribes when it closes a document leaves the thread subscriptions in
  place; selectors remove exact tuples.
- A ref uuid together with `doc_only` matches nothing and is refused.
- A mention ref carries the user's uuidv5, so a subscription whose ref uuid is
  that uuidv5 matches the user's mention events on the document. It is
  harmless and not supported; do not build on it.
- Thread subscriptions grow with comment traffic and are bounded by their TTL,
  `THREAD_SUBSCRIPTION_TTL`.
