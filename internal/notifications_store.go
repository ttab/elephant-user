package internal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/pg"
)

// InsertNotifications is the fan-out for a single event: it writes the
// event as one feed row under each of the keys, in one transaction, and
// returns the rows it wrote. A key that already has a row for the event gets
// nothing, so a repeated event is a no-op. The keys are resolved by the
// caller; see ListDocumentSubscribers for the subscribers of a document.
func (s *PGStore) InsertNotifications(
	ctx context.Context, event NotificationSourceEvent, keys []string,
) ([]Notification, error) {
	var written []Notification

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		rows, err := insertNotifications(ctx, postgres.New(tx),
			[]addressedEvent{{Event: event, Keys: keys}})
		if err != nil {
			return err
		}

		written = rows

		return nil
	})
	if err != nil {
		return nil, err
	}

	s.countNotifications(event.Family, len(written))

	return written, nil
}

// countNotifications counts written feed rows by family. A caller that
// runs insertNotifications in its own transaction calls it after commit.
func (s *PGStore) countNotifications(family NotificationFamily, n int) {
	if n == 0 {
		return
	}

	label := NotificationFamilyOther

	switch family {
	case NotificationFamilyIngest, NotificationFamilyComments,
		NotificationFamilySettings, NotificationFamilyInbox,
		NotificationFamilyMessages:
		label = string(family)
	}

	s.metrics.NotificationsWritten.WithLabelValues(label).Add(float64(n))
}

// addressedEvent is one event and the keys it is written under.
type addressedEvent struct {
	Event NotificationSourceEvent
	Keys  []string
}

// insertNotifications writes the events of one write, each under its own
// keys, inside the caller's transaction, and returns the rows it wrote. It
// is the only function that takes the feed's sequence rows, and a write
// makes one call with all of its events.
//
// Ids are per key and commit-ordered: each key's notification_sequence row
// is upserted and row-locked until commit by NextNotificationID, the
// nextMessageID pattern. The union of the events' keys is walked once in
// sorted order, and under each key the events that address it take their
// ids in the caller's order, so every sequence row is locked exactly once, in
// sorted order, and two writers with overlapping key sets cannot deadlock
// however their events divide the keys. Within a key, an earlier event in
// the slice gets the lower id. created is stamped once, after every id is
// taken, so it follows id order within a key. The sequence rows must
// be the last locks the transaction takes: a caller that locks rows of its
// own does so before calling.
//
// For each event, the keys that already have a row for it are dropped
// before any sequence row is taken, so a retry consumes no id. Two writers
// racing with the same event both pass that check; the loser's insert is a
// no-op under ON CONFLICT DO NOTHING and leaves a gap in the key's ids,
// which a reader tailing on id > position never notices.
func insertNotifications(
	ctx context.Context, q *postgres.Queries, events []addressedEvent,
) ([]Notification, error) {
	type pending struct {
		event addressedEvent
		keys  []string
		refs  []byte
		meta  []byte
	}

	var (
		todo  []pending
		union []string
	)

	for _, ev := range events {
		keys := slices.Clone(ev.Keys)
		slices.Sort(keys)
		keys = slices.Compact(keys)

		if len(keys) == 0 {
			continue
		}

		notified, err := q.ListNotifiedKeys(ctx, postgres.ListNotifiedKeysParams{
			Keys:      keys,
			EventUuid: ev.Event.EventUUID,
		})
		if err != nil {
			return nil, fmt.Errorf("list keys already notified: %w", err)
		}

		keys = slices.DeleteFunc(keys, func(key string) bool {
			return slices.Contains(notified, key)
		})

		if len(keys) == 0 {
			continue
		}

		refs, meta, err := marshalNotificationData(ev.Event.Refs, ev.Event.Meta)
		if err != nil {
			return nil, err
		}

		todo = append(todo, pending{
			event: ev,
			keys:  keys,
			refs:  refs,
			meta:  meta,
		})

		union = append(union, keys...)
	}

	slices.Sort(union)
	union = slices.Compact(union)

	// One row to write: the event at todo[event] under key with id.
	type stamp struct {
		event int
		key   string
		id    int64
	}

	var stamps []stamp

	for _, key := range union {
		for i, p := range todo {
			_, addressed := slices.BinarySearch(p.keys, key)
			if !addressed {
				continue
			}

			id, err := q.NextNotificationID(ctx, key)
			if err != nil {
				return nil, fmt.Errorf("advance notification sequence: %w", err)
			}

			stamps = append(stamps, stamp{event: i, key: key, id: id})
		}
	}

	// Taken once every sequence row is locked, so that created follows
	// id order within a key.
	created := time.Now()

	var written []Notification

	for _, st := range stamps {
		p := todo[st.event]
		event := p.event.Event

		n, err := q.InsertNotification(ctx, postgres.InsertNotificationParams{
			Key:          st.key,
			ID:           st.id,
			Kind:         event.Kind,
			DocumentUuid: event.DocumentUUID,
			DocumentType: event.DocumentType,
			Refs:         p.refs,
			Actor:        event.Actor,
			EventUuid:    event.EventUUID,
			Created:      pg.Time(created),
			Meta:         p.meta,
		})
		if err != nil {
			return nil, fmt.Errorf("insert %s notification: %w",
				event.Kind, err)
		}

		if n == 0 {
			// Lost the race to another write of the same event.
			continue
		}

		err = pgNotify(ctx, q, NotifyChannelNotificationUpdate,
			NotificationEvent{
				Key: st.key,
				ID:  st.id,
			})
		if err != nil {
			return nil, fmt.Errorf("send notification: %w", err)
		}

		written = append(written, Notification{
			Key:          st.key,
			ID:           st.id,
			Kind:         event.Kind,
			DocumentUUID: event.DocumentUUID,
			DocumentType: event.DocumentType,
			Refs:         event.Refs,
			Actor:        event.Actor,
			EventUUID:    event.EventUUID,
			Created:      created,
			Meta:         event.Meta,
		})
	}

	return written, nil
}

// referenceUUIDForURI returns the uuid a ref to the entity at uri carries:
// the uuidv5 of the uri in the URL namespace, the fleet's convention for
// giving a uri a uuid, so that a client can derive it from any uri it knows.
func referenceUUIDForURI(uri string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(uri))
}

// marshalNotificationData encodes refs as a JSON array and meta as a JSON
// object, empty rather than null when there is nothing to say.
func marshalNotificationData(
	refs []NotificationReference, meta map[string]string,
) ([]byte, []byte, error) {
	if refs == nil {
		refs = []NotificationReference{}
	}

	if meta == nil {
		meta = map[string]string{}
	}

	refsData, err := json.Marshal(refs)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal notification refs: %w", err)
	}

	metaData, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal notification meta: %w", err)
	}

	return refsData, metaData, nil
}

// ListNotificationsAfterID returns up to size of the key's rows with an id
// above afterID, created at or after notBefore, oldest first.
func (s *PGStore) ListNotificationsAfterID(
	ctx context.Context, key string, afterID int64,
	notBefore time.Time, size int64,
) ([]Notification, error) {
	rows, err := s.q.ListNotificationsAfterID(ctx, postgres.ListNotificationsAfterIDParams{
		Key:       key,
		AfterID:   afterID,
		NotBefore: pg.Time(notBefore),
		Limit:     size,
	})
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}

	return notificationsFromRows(rows)
}

// ListNotificationsBefore returns up to size rows across the keys, newest
// first. The order is created, then key, then id, all descending, since
// rows share a created time: one event has the same time under every key it
// was written to. Paging is on that whole position: a page holds the rows
// before (before, beforeKey, beforeID), so passing the last row's created,
// key and id never skips a row that ties with it. An empty beforeKey and a
// zero beforeID give the rows created strictly before before.
func (s *PGStore) ListNotificationsBefore(
	ctx context.Context, keys []string,
	before time.Time, beforeKey string, beforeID int64, size int64,
) ([]Notification, error) {
	rows, err := s.q.ListNotificationsBefore(ctx, postgres.ListNotificationsBeforeParams{
		Keys:      keys,
		Before:    pg.Time(before),
		BeforeKey: beforeKey,
		BeforeID:  beforeID,
		Limit:     size,
	})
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}

	return notificationsFromRows(rows)
}

func notificationsFromRows(rows []postgres.Notification) ([]Notification, error) {
	res := make([]Notification, len(rows))

	for i, r := range rows {
		n, err := notificationFromRow(r)
		if err != nil {
			return nil, err
		}

		res[i] = n
	}

	return res, nil
}

func notificationFromRow(r postgres.Notification) (Notification, error) {
	n := Notification{
		Key:          r.Key,
		ID:           r.ID,
		Kind:         r.Kind,
		DocumentUUID: r.DocumentUuid,
		DocumentType: r.DocumentType,
		Actor:        r.Actor,
		EventUUID:    r.EventUuid,
		Created:      r.Created.Time,
	}

	err := json.Unmarshal(r.Refs, &n.Refs)
	if err != nil {
		return n, fmt.Errorf("unmarshal refs of notification %s/%d: %w",
			r.Key, r.ID, err)
	}

	for i, ref := range n.Refs {
		if ref.UUID == uuid.Nil {
			return n, fmt.Errorf("ref %d of notification %s/%d has no uuid",
				i, r.Key, r.ID)
		}
	}

	err = json.Unmarshal(r.Meta, &n.Meta)
	if err != nil {
		return n, fmt.Errorf("unmarshal meta of notification %s/%d: %w",
			r.Key, r.ID, err)
	}

	return n, nil
}

// Subscribe subscribes the subject to the items and returns the
// subscriptions as stored, ordered by document uuid, kind prefix, ref uuid
// and doc only. An item without a lifetime gets the store's default TTL.
// When a subscription is given twice, the last item for it stands.
//
// Subscribing again to an existing subscription refreshes it: a permanent
// one stays permanent, and an expiring one keeps the later of the two
// expiries. Shortening a subscription is an unsubscribe.
func (s *PGStore) Subscribe(
	ctx context.Context, subject string, items []SubscriptionItem,
) ([]Subscription, error) {
	now := time.Now()

	byKey := make(map[SubscriptionKey]Subscription, len(items))

	for _, item := range items {
		expires, err := s.subscriptionExpiry(item, now)
		if err != nil {
			return nil, err
		}

		sub := Subscription{
			Subject:      subject,
			DocumentUUID: item.DocumentUUID,
			KindPrefix:   item.KindPrefix,
			RefUUID:      item.RefUUID,
			DocOnly:      item.DocOnly,
		}

		if !item.Permanent {
			sub.Expires = &expires
		}

		byKey[sub.Key()] = sub
	}

	var stored []Subscription

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		rows, err := upsertSubscriptions(ctx, postgres.New(tx),
			slices.Collect(maps.Values(byKey)))
		if err != nil {
			return err
		}

		stored = rows

		return nil
	})
	if err != nil {
		return nil, err
	}

	return stored, nil
}

// upsertSubscriptions writes the subscriptions inside the caller's
// transaction and returns them as stored, in the order it wrote them: by
// subject, then by key. The order makes two writers with overlapping
// subscriptions lock the rows in the same order. An existing subscription
// is refreshed rather than replaced: a permanent one stays permanent, and
// an expiring one keeps the later of the two expiries.
func upsertSubscriptions(
	ctx context.Context, q *postgres.Queries, subs []Subscription,
) ([]Subscription, error) {
	sorted := slices.SortedFunc(slices.Values(subs),
		func(a, b Subscription) int {
			return cmp.Or(
				cmp.Compare(a.Subject, b.Subject),
				compareSubscriptionKeys(a.Key(), b.Key()),
			)
		})

	stored := make([]Subscription, len(sorted))

	for i, sub := range sorted {
		row, err := q.UpsertSubscription(ctx, postgres.UpsertSubscriptionParams{
			Subject:      sub.Subject,
			DocumentUuid: sub.DocumentUUID,
			KindPrefix:   sub.KindPrefix,
			RefUuid:      sub.RefUUID,
			DocOnly:      sub.DocOnly,
			ExpiresAt:    pg.PTime(sub.Expires),
		})
		if err != nil {
			return nil, fmt.Errorf("upsert subscription: %w", err)
		}

		stored[i] = Subscription{
			Subject:      row.Subject,
			DocumentUUID: row.DocumentUuid,
			KindPrefix:   row.KindPrefix,
			RefUUID:      row.RefUuid,
			DocOnly:      row.DocOnly,
			Expires:      timePointer(row.ExpiresAt),
		}
	}

	return stored, nil
}

// subscriptionExpiry normalises the lifetime of an item into an expiry. A
// permanent item has none and gets the zero time.
func (s *PGStore) subscriptionExpiry(
	item SubscriptionItem, now time.Time,
) (time.Time, error) {
	given := 0

	if item.TTL != 0 {
		given++
	}

	if item.Until != nil {
		given++
	}

	if item.Permanent {
		given++
	}

	if given > 1 || item.TTL < 0 {
		return time.Time{}, ErrInvalidSubscriptionLifetime
	}

	switch {
	case item.Permanent:
		return time.Time{}, nil
	case item.Until != nil:
		return *item.Until, nil
	case item.TTL > 0:
		return now.Add(item.TTL), nil
	default:
		return now.Add(s.subscriptionTTL), nil
	}
}

// Unsubscribe removes the subject's broad subscriptions to the documents,
// the ones that match every event on the document. Narrower subscriptions
// to the documents stay; UnsubscribeKeys removes those. Documents the
// subject is not subscribed to are ignored.
func (s *PGStore) Unsubscribe(
	ctx context.Context, subject string, documentUUIDs []uuid.UUID,
) error {
	_, err := s.q.DeleteDocumentSubscriptions(ctx,
		postgres.DeleteDocumentSubscriptionsParams{
			Subject:       subject,
			DocumentUuids: documentUUIDs,
		})
	if err != nil {
		return fmt.Errorf("delete subscriptions: %w", err)
	}

	return nil
}

// UnsubscribeKeys removes the subject's subscriptions with exactly the
// given keys. Keys the subject has no subscription for are ignored.
func (s *PGStore) UnsubscribeKeys(
	ctx context.Context, subject string, keys []SubscriptionKey,
) error {
	sorted := slices.SortedFunc(slices.Values(keys), compareSubscriptionKeys)
	sorted = slices.Compact(sorted)

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		for _, key := range sorted {
			_, err := q.DeleteSubscription(ctx, postgres.DeleteSubscriptionParams{
				Subject:      subject,
				DocumentUuid: key.DocumentUUID,
				KindPrefix:   key.KindPrefix,
				RefUuid:      key.RefUUID,
				DocOnly:      key.DocOnly,
			})
			if err != nil {
				return fmt.Errorf("delete subscription: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// ListSubscriptions returns the subject's live subscriptions, ordered by
// document uuid, kind prefix, ref uuid and doc only. Live means permanent
// or expiring in the future.
func (s *PGStore) ListSubscriptions(
	ctx context.Context, subject string,
) ([]Subscription, error) {
	rows, err := s.q.ListSubscriptions(ctx, postgres.ListSubscriptionsParams{
		Subject: subject,
		Now:     pg.Time(time.Now()),
	})
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}

	res := make([]Subscription, len(rows))

	for i, r := range rows {
		res[i] = Subscription{
			Subject:      r.Subject,
			DocumentUUID: r.DocumentUuid,
			KindPrefix:   r.KindPrefix,
			RefUUID:      r.RefUuid,
			DocOnly:      r.DocOnly,
			Expires:      timePointer(r.ExpiresAt),
		}
	}

	return res, nil
}

// ListDocumentSubscribers returns the subjects with a live subscription to
// the document that matches an event of the kind with the refs, sorted and
// each once: the keys a document event is written under. See Subscription
// for the match rule.
func (s *PGStore) ListDocumentSubscribers(
	ctx context.Context, documentUUID uuid.UUID,
	kind string, refs []NotificationReference,
) ([]string, error) {
	return listDocumentSubscribers(ctx, s.q, documentUUID, kind, refs)
}

// listDocumentSubscribers is ListDocumentSubscribers on the given queries,
// which lets a writer resolve keys inside its own transaction.
func listDocumentSubscribers(
	ctx context.Context, q *postgres.Queries, documentUUID uuid.UUID,
	kind string, refs []NotificationReference,
) ([]string, error) {
	subjects, err := q.ListDocumentSubscribers(ctx, postgres.ListDocumentSubscribersParams{
		DocumentUuid: documentUUID,
		Now:          pg.Time(time.Now()),
		Kind:         kind,
		Refs:         refUUIDs(refs),
	})
	if err != nil {
		return nil, fmt.Errorf("list document subscribers: %w", err)
	}

	// Sorted here as well: the query orders by the database collation,
	// and the fan-out works in Go's byte order.
	slices.Sort(subjects)

	return subjects, nil
}

// refUUIDs returns the uuids of the refs, every one of them, which a
// subscription's ref uuid is matched against and whose count decides
// whether the event is document-level. Never nil, so that an event without
// refs is an empty array to the query rather than a NULL one.
func refUUIDs(refs []NotificationReference) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(refs))

	for _, ref := range refs {
		ids = append(ids, ref.UUID)
	}

	return ids
}

// GetNotificationLastID returns the last id the key's sequence has handed
// out, zero for a key that has never had a row. Rows deleted by the cleaner
// keep their ids, and a row still being written is above it.
func (s *PGStore) GetNotificationLastID(
	ctx context.Context, key string,
) (int64, error) {
	lastID, err := s.q.GetNotificationLastID(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("get notification sequence: %w", err)
	}

	return lastID, nil
}

// GetNotificationCursors returns the subject's delivered position per key.
// A key with no cursor is absent, which reads as position zero.
func (s *PGStore) GetNotificationCursors(
	ctx context.Context, subject string,
) (map[string]int64, error) {
	rows, err := s.q.GetNotificationCursors(ctx, subject)
	if err != nil {
		return nil, fmt.Errorf("get notification cursors: %w", err)
	}

	cursors := make(map[string]int64, len(rows))

	for _, r := range rows {
		cursors[r.Key] = r.Position
	}

	return cursors, nil
}

// BumpNotificationCursor moves the subject's cursor for the key forward to
// position. It never moves backwards, so pods bumping the same cursor
// concurrently leave the highest position.
func (s *PGStore) BumpNotificationCursor(
	ctx context.Context, subject string, key string, position int64,
) error {
	err := s.q.BumpNotificationCursor(ctx, postgres.BumpNotificationCursorParams{
		Subject:  subject,
		Key:      key,
		Position: position,
	})
	if err != nil {
		return fmt.Errorf("bump notification cursor: %w", err)
	}

	return nil
}
