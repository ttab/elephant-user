package internal_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ttab/elephant-user/internal"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/test"
)

const (
	feedUser  = "core://user/reader"
	feedOther = "core://user/other"
	feedUnit  = "core://unit/desk"
)

// feedKind is the kind of the events feedEvent makes.
const feedKind = "se.ecms.local.test.updated"

// feedEvent is an ingest event about a new document.
func feedEvent() internal.NotificationSourceEvent {
	return internal.NotificationSourceEvent{
		Family:       internal.NotificationFamilyIngest,
		Kind:         feedKind,
		DocumentUUID: uuid.New(),
		DocumentType: "core/article",
		Actor:        "core://application/test",
		EventUUID:    uuid.New(),
	}
}

// expiresAround fails unless got is within a second of want.
func expiresAround(t *testing.T, want time.Time, got *time.Time, what string) {
	t.Helper()

	if got == nil {
		t.Fatalf("%s: no expiry, want %s", what, want.Format(time.RFC3339))
	}

	d := got.Sub(want)
	if d < -time.Second || d > time.Second {
		t.Fatalf("%s: expires %s, want %s", what,
			got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestNotificationsSubscriptions(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	var (
		defaultDoc   = uuid.New()
		ttlDoc       = uuid.New()
		untilDoc     = uuid.New()
		permanentDoc = uuid.New()
		expiredDoc   = uuid.New()
	)

	until := time.Now().Add(72 * time.Hour).Truncate(time.Microsecond)
	past := time.Now().Add(-time.Minute)

	subs, err := eu.Store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: defaultDoc},
		{DocumentUUID: ttlDoc, TTL: time.Hour},
		{DocumentUUID: untilDoc, Until: &until},
		{DocumentUUID: permanentDoc, Permanent: true},
		{DocumentUUID: expiredDoc, Until: &past},
	})
	test.Mustf(t, err, "subscribe")

	test.Equalf(t, 5, len(subs), "subscriptions answered")

	listed, err := eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list subscriptions")

	test.Equalf(t, 4, len(listed), "live subscriptions, the expired one left out")

	byDoc := make(map[uuid.UUID]internal.Subscription)
	for _, s := range listed {
		byDoc[s.DocumentUUID] = s
	}

	now := time.Now()

	expiresAround(t, now.Add(internal.DefaultSubscriptionTTL),
		byDoc[defaultDoc].Expires, "default ttl")
	expiresAround(t, now.Add(time.Hour), byDoc[ttlDoc].Expires, "explicit ttl")
	expiresAround(t, until, byDoc[untilDoc].Expires, "until")

	if byDoc[permanentDoc].Expires != nil {
		t.Fatalf("permanent subscription expires %s", byDoc[permanentDoc].Expires)
	}

	if _, ok := byDoc[expiredDoc]; ok {
		t.Fatal("expired subscription listed as live")
	}

	subscribers, err := eu.Store.ListDocumentSubscribers(ctx, expiredDoc, feedKind, nil)
	test.Mustf(t, err, "list subscribers of the expired document")

	test.Equalf(t, 0, len(subscribers), "subscribers of the expired document")

	// Subscribing again refreshes: the permanent subscription stays
	// permanent, the expired one comes back with the later expiry, and a
	// shorter ttl leaves the longer expiry in place.
	refreshed, err := eu.Store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: permanentDoc, TTL: 2 * time.Hour},
		{DocumentUUID: expiredDoc},
		{DocumentUUID: untilDoc, TTL: time.Hour},
	})
	test.Mustf(t, err, "subscribe again")

	answered := make(map[uuid.UUID]internal.Subscription)
	for _, s := range refreshed {
		answered[s.DocumentUUID] = s
	}

	if answered[permanentDoc].Expires != nil {
		t.Fatalf("refreshed permanent subscription answered as expiring %s",
			answered[permanentDoc].Expires)
	}

	expiresAround(t, until, answered[untilDoc].Expires,
		"answered expiry after a shorter refresh")

	listed, err = eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list refreshed subscriptions")

	test.Equalf(t, 5, len(listed), "live subscriptions after the refresh")

	for _, s := range listed {
		byDoc[s.DocumentUUID] = s
	}

	now = time.Now()

	if byDoc[permanentDoc].Expires != nil {
		t.Fatalf("refreshed permanent subscription expires %s",
			byDoc[permanentDoc].Expires)
	}

	expiresAround(t, until, byDoc[untilDoc].Expires,
		"until subscription refreshed with a shorter ttl")
	expiresAround(t, now.Add(internal.DefaultSubscriptionTTL),
		byDoc[expiredDoc].Expires, "refreshed expired subscription")

	_, err = eu.Store.Subscribe(ctx, feedOther, []internal.SubscriptionItem{
		{DocumentUUID: ttlDoc, Permanent: true},
	})
	test.Mustf(t, err, "subscribe another subject")

	subscribers, err = eu.Store.ListDocumentSubscribers(ctx, ttlDoc, feedKind, nil)
	test.Mustf(t, err, "list subscribers")

	test.EqualDiff(t, []string{feedOther, feedUser}, subscribers,
		"subscribers, sorted")

	err = eu.Store.Unsubscribe(ctx, feedUser,
		[]uuid.UUID{ttlDoc, uuid.New()}, nil)
	test.Mustf(t, err, "unsubscribe")

	subscribers, err = eu.Store.ListDocumentSubscribers(ctx, ttlDoc, feedKind, nil)
	test.Mustf(t, err, "list subscribers after unsubscribe")

	test.EqualDiff(t, []string{feedOther}, subscribers,
		"subscribers after unsubscribe")

	for _, item := range []internal.SubscriptionItem{
		{DocumentUUID: ttlDoc, TTL: time.Hour, Permanent: true},
		{DocumentUUID: ttlDoc, TTL: time.Hour, Until: &until},
		{DocumentUUID: ttlDoc, Until: &until, Permanent: true},
		{DocumentUUID: ttlDoc, TTL: -time.Hour},
	} {
		_, err := eu.Store.Subscribe(ctx, feedUser,
			[]internal.SubscriptionItem{item})
		if !errors.Is(err, internal.ErrInvalidSubscriptionLifetime) {
			t.Fatalf("subscribe with %+v: got %v, want an invalid lifetime",
				item, err)
		}
	}
}

func TestNotificationsDefaultSubscriptionTTL(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	metrics, err := internal.NewMetrics(prometheus.NewRegistry())
	test.Mustf(t, err, "create metrics")

	store := internal.NewPGStore(
		slog.New(test.NewLogHandler(t, slog.LevelInfo)), eu.DB, metrics,
		internal.WithSubscriptionTTL(time.Hour))

	doc := uuid.New()

	subs, err := store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: doc},
	})
	test.Mustf(t, err, "subscribe")

	expiresAround(t, time.Now().Add(time.Hour), subs[0].Expires,
		"configured default ttl")
}

func TestNotificationsCursor(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	cursors, err := eu.Store.GetNotificationCursors(ctx, feedUser)
	test.Mustf(t, err, "get cursors before any bump")

	test.Equalf(t, 0, len(cursors), "cursors before any bump")
	test.Equalf(t, int64(0), cursors[feedUser], "an absent cursor reads as zero")

	for _, position := range []int64{5, 3, 7, 6} {
		err := eu.Store.BumpNotificationCursor(ctx, feedUser, feedUser, position)
		test.Mustf(t, err, "bump to %d", position)
	}

	err = eu.Store.BumpNotificationCursor(ctx, feedUser, feedUnit, 2)
	test.Mustf(t, err, "bump the unit cursor")

	err = eu.Store.BumpNotificationCursor(ctx, feedOther, feedUser, 100)
	test.Mustf(t, err, "bump another subject's cursor")

	cursors, err = eu.Store.GetNotificationCursors(ctx, feedUser)
	test.Mustf(t, err, "get cursors")

	test.EqualDiff(t, map[string]int64{feedUser: 7, feedUnit: 2}, cursors,
		"cursors only move forward, per subject and key")

	// Pods bumping the same cursor at once leave the highest position.
	var (
		start = make(chan struct{})
		wg    sync.WaitGroup
	)

	for i := range 20 {
		wg.Go(func() {
			<-start

			err := eu.Store.BumpNotificationCursor(
				ctx, feedUser, feedUnit, int64(10+i))
			if err != nil {
				t.Errorf("bump %d: %v", i, err)
			}
		})
	}

	close(start)
	wg.Wait()

	cursors, err = eu.Store.GetNotificationCursors(ctx, feedUser)
	test.Mustf(t, err, "get cursors after racing bumps")

	test.Equalf(t, int64(29), cursors[feedUnit], "position after racing bumps")
}

func TestNotificationsReads(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	first := feedEvent()
	first.Refs = []internal.NotificationReference{
		{Rel: "thread", UUID: uuid.New(), Type: "core/comment-thread"},
		{Rel: "mention", UUID: uuid.New(), URI: "core://user/anna"},
	}
	first.Meta = map[string]string{"headline": "First"}

	written, err := eu.Store.InsertNotifications(ctx, first,
		[]string{feedUser, feedUnit, feedOther})
	test.Mustf(t, err, "write the first event")

	test.Equalf(t, 3, len(written), "rows written for the first event")

	for range 4 {
		_, err := eu.Store.InsertNotifications(ctx, feedEvent(),
			[]string{feedUser})
		test.Mustf(t, err, "write a user event")
	}

	all, err := eu.Store.ListNotificationsAfterID(ctx, feedUser, 0,
		time.Time{}, 100)
	test.Mustf(t, err, "list every user row")

	test.Equalf(t, 5, len(all), "user rows")
	test.EqualDiff(t, first.Refs, all[0].Refs, "refs read back")
	test.EqualDiff(t, first.Meta, all[0].Meta, "meta read back")
	test.Equalf(t, 0, len(all[1].Refs), "refs of an event without any")
	test.Equalf(t, 0, len(all[1].Meta), "meta of an event without any")

	// A replay window that starts just after the first event.
	windowed, err := eu.Store.ListNotificationsAfterID(ctx, feedUser, 0,
		written[0].Created.Add(time.Microsecond), 100)
	test.Mustf(t, err, "list the user rows in the window")

	test.Equalf(t, 4, len(windowed), "rows inside the replay window")
	test.Equalf(t, int64(2), windowed[0].ID, "first row inside the window")

	page, err := eu.Store.ListNotificationsAfterID(ctx, feedUser, 2,
		time.Time{}, 2)
	test.Mustf(t, err, "list a page after id 2")

	test.EqualDiff(t, []int64{3, 4}, []int64{page[0].ID, page[1].ID},
		"page after id 2")

	// The first event has one created time under all three keys, so a
	// page boundary falls between rows that tie on created.
	keys := []string{feedUser, feedUnit, feedOther}
	tied := written[0].Created

	newest, err := eu.Store.ListNotificationsBefore(ctx, keys,
		all[1].Created, "", 0, 2)
	test.Mustf(t, err, "list the newest page of the tied rows")

	test.Equalf(t, 2, len(newest), "rows on the first page")
	test.Equalf(t, feedUser, newest[0].Key, "ties broken on key, descending")
	test.Equalf(t, feedOther, newest[1].Key, "second tied row")

	last := newest[len(newest)-1]

	next, err := eu.Store.ListNotificationsBefore(ctx, keys,
		last.Created, last.Key, last.ID, 10)
	test.Mustf(t, err, "list the page after the tied rows")

	test.Equalf(t, 1, len(next), "rows on the next page")
	test.Equalf(t, feedUnit, next[0].Key, "the tied row the first page left")
	test.Equalf(t, first.EventUUID, next[0].EventUUID, "the tied row's event")

	strictly, err := eu.Store.ListNotificationsBefore(ctx, keys,
		tied, "", 0, 10)
	test.Mustf(t, err, "list rows strictly before the tied time")

	test.Equalf(t, 0, len(strictly), "rows strictly before the tied time")

	everything, err := eu.Store.ListNotificationsBefore(ctx, keys,
		time.Now().Add(time.Minute), "", 0, 100)
	test.Mustf(t, err, "list every row")

	test.Equalf(t, 7, len(everything), "rows across the keys")

	for i := 1; i < len(everything); i++ {
		if everything[i].Created.After(everything[i-1].Created) {
			t.Fatalf("row %d is newer than the row before it", i)
		}
	}
}

func TestNotificationsCleaner(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	reg := prometheus.NewRegistry()

	metrics, err := internal.NewMetrics(reg)
	test.Mustf(t, err, "create metrics")

	store := internal.NewPGStore(
		slog.New(test.NewLogHandler(t, slog.LevelInfo)), eu.DB, metrics,
		internal.WithNotificationRetention(time.Hour))

	kept := feedEvent()

	_, err = store.InsertNotifications(ctx, kept, []string{feedUser})
	test.Mustf(t, err, "write a recent row")

	// More old rows than one cleaner batch, so the cleaner has to loop.
	const oldRows = 2500

	_, err = eu.DB.Exec(ctx, `
INSERT INTO notification (key, id, kind, document_uuid, document_type,
       actor, event_uuid, created)
SELECT 'core://unit/old', n, 'se.ecms.local.test.updated', gen_random_uuid(),
       'core/article', 'core://application/test', gen_random_uuid(),
       now() - INTERVAL '2 hours'
FROM generate_series(1, $1::bigint) AS n`, oldRows)
	test.Mustf(t, err, "write old rows")

	past := time.Now().Add(-time.Minute)
	liveDoc := uuid.New()
	permanentDoc := uuid.New()

	_, err = store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: uuid.New(), Until: &past},
		{DocumentUUID: uuid.New(), Until: &past},
		{DocumentUUID: liveDoc},
		{DocumentUUID: permanentDoc, Permanent: true},
	})
	test.Mustf(t, err, "subscribe")

	cleanerCtx, cancel := context.WithCancel(ctx)

	var (
		cleanerWG  sync.WaitGroup
		cleanerErr error
	)

	cleanerWG.Go(func() {
		cleanerErr = store.RunCleaner(cleanerCtx, time.Hour, reg)
	})

	deleted := func(item string) float64 {
		return testutil.ToFloat64(metrics.CleanerDeletions.WithLabelValues(item))
	}

	deadline := time.Now().Add(20 * time.Second)

	for deleted(internal.CleanerDeletedNotification) < oldRows ||
		deleted(internal.CleanerDeletedSubscription) < 2 {
		if time.Now().After(deadline) {
			break
		}

		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	cleanerWG.Wait()

	// Cancelling the job lock surfaces as an error; the app's stop scope
	// treats it as a clean exit.
	if cleanerErr != nil && !errors.Is(cleanerErr, context.Canceled) {
		t.Fatalf("run the cleaner: %v", cleanerErr)
	}

	test.Equalf(t, float64(oldRows), deleted(internal.CleanerDeletedNotification),
		"notifications counted as deleted")
	test.Equalf(t, float64(2), deleted(internal.CleanerDeletedSubscription),
		"subscriptions counted as deleted")

	var remaining int64

	err = eu.DB.QueryRow(ctx, `SELECT count(*) FROM notification`).Scan(&remaining)
	test.Mustf(t, err, "count remaining rows")

	test.Equalf(t, int64(1), remaining, "rows left after the cleaner")

	rows, err := store.ListNotificationsAfterID(ctx, feedUser, 0, time.Time{}, 10)
	test.Mustf(t, err, "list the kept row")

	test.Equalf(t, 1, len(rows), "kept rows")
	test.Equalf(t, kept.EventUUID, rows[0].EventUUID, "the recent row is kept")

	var subscriptions int64

	err = eu.DB.QueryRow(ctx,
		`SELECT count(*) FROM notification_subscription`).Scan(&subscriptions)
	test.Mustf(t, err, "count remaining subscriptions")

	test.Equalf(t, int64(2), subscriptions,
		"the live and the permanent subscription are kept")
}

// TestNotificationsSubscriptionTuples verifies that a subject's broad and
// narrow subscriptions to one document coexist as separate tuples, that
// the subject is a subscriber once however many of them match, and that
// unsubscribing by document removes only the broad one while an exact
// unsubscribe removes only the tuples it names.
func TestNotificationsSubscriptionTuples(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	doc := uuid.New()
	ref := uuid.New()

	subs, err := eu.Store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: doc, DocOnly: true, Permanent: true},
		{DocumentUUID: doc, RefUUID: ref, Permanent: true},
		{DocumentUUID: doc, KindPrefix: "se.tt.wires", Permanent: true},
		{DocumentUUID: doc, Permanent: true},
		// Repeats the prefix tuple; the last item for it stands.
		{DocumentUUID: doc, KindPrefix: "se.tt.wires", TTL: time.Hour},
	})
	test.Mustf(t, err, "subscribe")

	test.EqualDiff(t, []internal.Subscription{
		{Subject: feedUser, DocumentUUID: doc},
		{Subject: feedUser, DocumentUUID: doc, DocOnly: true},
		{Subject: feedUser, DocumentUUID: doc, RefUUID: ref},
		{
			Subject: feedUser, DocumentUUID: doc,
			KindPrefix: "se.tt.wires", Expires: subs[3].Expires,
		},
	}, subs, "stored tuples, ordered")

	expiresAround(t, time.Now().Add(time.Hour), subs[3].Expires,
		"the prefix tuple from its last item")

	listed, err := eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list subscriptions")

	test.EqualDiff(t, subs, listed, "listed tuples")

	// Every tuple matches a wires event with the ref but doc only, and
	// the subject is one key all the same.
	subscribers, err := eu.Store.ListDocumentSubscribers(ctx, doc,
		"se.tt.wires.created", []internal.NotificationReference{
			{Rel: "thread", UUID: ref},
		})
	test.Mustf(t, err, "list subscribers")

	test.EqualDiff(t, []string{feedUser}, subscribers,
		"subscribers with several matching tuples")

	err = eu.Store.Unsubscribe(ctx, feedUser, []uuid.UUID{doc}, nil)
	test.Mustf(t, err, "unsubscribe by document")

	listed, err = eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list subscriptions after unsubscribe by document")

	test.EqualDiff(t, subs[1:], listed,
		"tuples left after unsubscribe by document")

	err = eu.Store.Unsubscribe(ctx, feedUser, nil, []internal.SubscriptionKey{
		{DocumentUUID: doc, RefUUID: ref},
		{DocumentUUID: doc, RefUUID: ref},
		{DocumentUUID: doc, KindPrefix: "se.tt"},
		{DocumentUUID: uuid.New()},
	})
	test.Mustf(t, err, "unsubscribe exact tuples")

	listed, err = eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list subscriptions after the exact unsubscribe")

	test.EqualDiff(t, []internal.Subscription{subs[1], subs[3]}, listed,
		"tuples left after the exact unsubscribe")
}

// TestNotificationsSubscriptionMatch verifies the match rule one dimension
// at a time and combined: a kind prefix matches on label boundaries only,
// a ref uuid matches events with that uuid among their refs, and doc only
// matches events without refs.
func TestNotificationsSubscriptionMatch(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	const (
		broad   = "core://user/broad"
		prefix  = "core://user/prefix"
		exact   = "core://user/exact"
		refd    = "core://user/ref"
		docOnly = "core://user/doc-only"
		combo   = "core://user/combo"
		expired = "core://user/expired"
	)

	doc := uuid.New()
	ref := uuid.New()
	past := time.Now().Add(-time.Minute)

	subscribe := func(subject string, item internal.SubscriptionItem) {
		item.DocumentUUID = doc

		_, err := eu.Store.Subscribe(ctx, subject,
			[]internal.SubscriptionItem{item})
		test.Mustf(t, err, "subscribe %s", subject)
	}

	subscribe(broad, internal.SubscriptionItem{})
	subscribe(prefix, internal.SubscriptionItem{KindPrefix: "se.tt.wires"})
	subscribe(exact, internal.SubscriptionItem{KindPrefix: "se.tt.wires.created"})
	subscribe(refd, internal.SubscriptionItem{RefUUID: ref})
	subscribe(docOnly, internal.SubscriptionItem{DocOnly: true})
	subscribe(combo, internal.SubscriptionItem{
		KindPrefix: "se.tt.wires", RefUUID: ref,
	})
	subscribe(expired, internal.SubscriptionItem{
		KindPrefix: "se.tt.wires", Until: &past,
	})

	withRef := []internal.NotificationReference{
		{Rel: "thread", UUID: ref},
	}
	withOther := []internal.NotificationReference{
		{Rel: "thread", UUID: uuid.New()},
	}

	cases := []struct {
		Name string
		Kind string
		Refs []internal.NotificationReference
		Want []string
	}{
		{
			Name: "the prefix itself, no refs",
			Kind: "se.tt.wires",
			Want: []string{broad, docOnly, prefix},
		},
		{
			Name: "under the prefix, no refs",
			Kind: "se.tt.wires.created",
			Want: []string{broad, docOnly, exact, prefix},
		},
		{
			Name: "the prefix without a label boundary",
			Kind: "se.tt.wiresmeta.x",
			Want: []string{broad, docOnly},
		},
		{
			Name: "a shorter kind than the prefix",
			Kind: "se.tt",
			Want: []string{broad, docOnly},
		},
		{
			Name: "under the prefix with the ref",
			Kind: "se.tt.wires.updated",
			Refs: withRef,
			Want: []string{broad, combo, prefix, refd},
		},
		{
			Name: "under the prefix with another ref",
			Kind: "se.tt.wires.updated",
			Refs: withOther,
			Want: []string{broad, prefix},
		},
		{
			Name: "another kind with the ref among others",
			Kind: "se.tt.other",
			Refs: append(slices.Clone(withOther), withRef...),
			Want: []string{broad, refd},
		},
	}

	for _, c := range cases {
		subscribers, err := eu.Store.ListDocumentSubscribers(ctx, doc,
			c.Kind, c.Refs)
		test.Mustf(t, err, "list subscribers: %s", c.Name)

		test.EqualDiff(t, c.Want, subscribers, "subscribers: %s", c.Name)
	}
}

// TestNotificationsSubscriptionSweepRefresh verifies that the expiry sweep
// never waits on a subscription a writer is refreshing and leaves it. The
// refresh holds the row in an open transaction, and the sweep must skip the
// locked row and return before the refresh commits; the refreshed row then
// survives with its new expiry. An expired subscription nobody refreshes is
// deleted by the same sweep.
func TestNotificationsSubscriptionSweepRefresh(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	refreshedDoc := uuid.New()
	expiredDoc := uuid.New()
	past := time.Now().Add(-time.Minute)

	_, err := eu.Store.Subscribe(ctx, feedUser, []internal.SubscriptionItem{
		{DocumentUUID: refreshedDoc, Until: &past},
		{DocumentUUID: expiredDoc, Until: &past},
	})
	test.Mustf(t, err, "subscribe")

	tx, err := eu.DB.Begin(ctx)
	test.Mustf(t, err, "begin the refresh")

	defer func() {
		err := tx.Rollback(context.Background())
		if err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("roll back the refresh: %v", err)
		}
	}()

	future := time.Now().Add(time.Hour)

	_, err = postgres.New(tx).UpsertSubscription(ctx,
		postgres.UpsertSubscriptionParams{
			Subject:      feedUser,
			DocumentUuid: refreshedDoc,
			ExpiresAt:    pg.Time(future),
		})
	test.Mustf(t, err, "refresh inside the open transaction")

	var (
		wg      sync.WaitGroup
		deleted int64
		done    = make(chan struct{})
	)

	wg.Go(func() {
		defer close(done)

		n, err := postgres.New(eu.DB).DeleteExpiredSubscriptions(ctx,
			postgres.DeleteExpiredSubscriptionsParams{
				Now:   pg.Time(time.Now()),
				Limit: 100,
			})
		if err != nil {
			t.Errorf("sweep: %v", err)
		}

		deleted = n
	})

	// The sweep skips the locked row rather than waiting for the
	// refresh to commit.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the sweep waited on the row being refreshed")
	}

	err = tx.Commit(ctx)
	test.Mustf(t, err, "commit the refresh")

	wg.Wait()

	if t.Failed() {
		return
	}

	test.Equalf(t, int64(1), deleted, "rows the sweep deleted")

	listed, err := eu.Store.ListSubscriptions(ctx, feedUser)
	test.Mustf(t, err, "list subscriptions")

	test.Equalf(t, 1, len(listed), "subscriptions left")
	test.Equalf(t, refreshedDoc, listed[0].DocumentUUID,
		"the refreshed subscription is the one left")
	expiresAround(t, future, listed[0].Expires, "the refreshed expiry")
}
