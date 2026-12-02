package internal_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-user/internal"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/elephantine/test"
)

const notificationsPath = "/elephant.user.v1.NotificationsService/"

func notificationClaims(
	subject string, scope string, org string, units ...string,
) elephantine.JWTClaims {
	return elephantine.JWTClaims{
		Scope: scope,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: subject,
		},
		Org:   org,
		Units: units,
	}
}

// expectInvalidArgument checks that err is invalid_argument naming the
// argument in its error metadata, the contract the rpc helpers keep on
// both stacks.
func expectInvalidArgument(t *testing.T, err error, argument string) {
	t.Helper()

	test.IsRPCError(t, err, connect.CodeInvalidArgument)
	test.Equalf(t, argument, rpc.Meta(err)["argument"],
		"the error names the argument")
}

func subscriptionDocuments(subs []*userv1.Subscription) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = s.DocumentUuid
	}

	return out
}

func notificationEvents(rows []*userv1.Notification) []string {
	out := make([]string, len(rows))
	for i, n := range rows {
		out[i] = n.EventUuid
	}

	return out
}

func expiresNear(t *testing.T, sub *userv1.Subscription, want time.Time) {
	t.Helper()

	got, err := time.Parse(time.RFC3339Nano, sub.Expires)
	test.Mustf(t, err, "parse expires of %s", sub.DocumentUuid)

	if d := got.Sub(want).Abs(); d > time.Minute {
		t.Fatalf("expires of %s is %s, want about %s",
			sub.DocumentUuid, sub.Expires, want.Format(time.RFC3339))
	}
}

func TestNotificationsSubscribe(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"
	testData := filepath.Join("..", "testdata")

	eu := startElephantUser(t)
	ctx := t.Context()
	client := eu.Notifications

	const (
		alice = "core://user/alice"
		bob   = "core://user/bob"

		docDefault   = "a1000000-0000-4000-8000-000000000001"
		docTTL       = "a1000000-0000-4000-8000-000000000002"
		docUntil     = "a1000000-0000-4000-8000-000000000003"
		docPermanent = "a1000000-0000-4000-8000-000000000004"
		docAllowed   = "a1000000-0000-4000-8000-000000000005"
		docRefused   = "a1000000-0000-4000-8000-000000000006"
	)

	aliceCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("alice", "user", "core://org/test")))
	adminCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("admin", "user doc_admin", "core://org/test")))
	producerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("producer", "user_notify", "")))

	until := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)

	t.Run("self with each lifetime", func(t *testing.T) {
		res, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			Items: []*userv1.SubscriptionItem{
				{DocumentUuid: docDefault},
				{
					DocumentUuid: docTTL,
					Lifetime:     &userv1.SubscriptionItem_TtlSeconds{TtlSeconds: 3600},
				},
				{
					DocumentUuid: docUntil,
					Lifetime: &userv1.SubscriptionItem_Until{
						Until: until.Format(time.RFC3339),
					},
				},
				{
					DocumentUuid: docPermanent,
					Lifetime:     &userv1.SubscriptionItem_Permanent{Permanent: true},
				},
			},
		}))
		test.Mustf(t, err, "subscribe with each lifetime")

		subs := res.Msg.Subscriptions

		expectStrings(t,
			[]string{docDefault, docTTL, docUntil, docPermanent},
			subscriptionDocuments(subs), "subscriptions by document")

		for _, s := range subs {
			test.Equalf(t, alice, s.User, "the caller is subscribed")
		}

		now := time.Now()

		expiresNear(t, subs[0], now.Add(internal.DefaultSubscriptionTTL))
		expiresNear(t, subs[1], now.Add(time.Hour))
		test.Equalf(t, until.Format(time.RFC3339Nano), subs[2].Expires,
			"until is stored as given")
		test.Equalf(t, "", subs[3].Expires, "a permanent subscription has no expiry")

		test.MessageAgainstGolden(t, regenerate, res.Msg,
			filepath.Join(testData, "subscribe_1.json"),
			test.IgnoreTimestamps{Fields: []string{"expires"}})

		listed, err := client.ListSubscriptions(aliceCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.Mustf(t, err, "list own subscriptions")

		expectStrings(t, subscriptionDocuments(subs),
			subscriptionDocuments(listed.Msg.Subscriptions),
			"the list answers the stored subscriptions")

		test.MessageAgainstGolden(t, regenerate, listed.Msg,
			filepath.Join(testData, "list_subscriptions_1.json"),
			test.IgnoreTimestamps{Fields: []string{"expires"}})

		// Naming oneself is the same as leaving user empty.
		named, err := client.ListSubscriptions(aliceCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{User: alice}))
		test.Mustf(t, err, "list own subscriptions by name")
		test.Equalf(t, 4, len(named.Msg.Subscriptions), "own subscriptions by name")
	})

	t.Run("invalid lifetimes and arguments", func(t *testing.T) {
		refused := func(argument string, items ...*userv1.SubscriptionItem) {
			t.Helper()

			_, err := client.Subscribe(aliceCtx,
				connect.NewRequest(&userv1.SubscribeRequest{Items: items}))
			expectInvalidArgument(t, err, argument)
		}

		refused("items.0.ttl_seconds", &userv1.SubscriptionItem{
			DocumentUuid: docDefault,
			Lifetime:     &userv1.SubscriptionItem_TtlSeconds{TtlSeconds: -1},
		})

		refused("items.1.ttl_seconds", &userv1.SubscriptionItem{DocumentUuid: docDefault},
			&userv1.SubscriptionItem{
				DocumentUuid: docTTL,
				Lifetime:     &userv1.SubscriptionItem_TtlSeconds{TtlSeconds: 0},
			})

		refused("items.0.until", &userv1.SubscriptionItem{
			DocumentUuid: docDefault,
			Lifetime: &userv1.SubscriptionItem_Until{
				Until: time.Now().Add(-time.Minute).Format(time.RFC3339),
			},
		})

		refused("items.0.until", &userv1.SubscriptionItem{
			DocumentUuid: docDefault,
			Lifetime:     &userv1.SubscriptionItem_Until{Until: "tomorrow"},
		})

		refused("items.0.document_uuid", &userv1.SubscriptionItem{})

		refused("items.0.document_uuid", &userv1.SubscriptionItem{DocumentUuid: "nope"})

		refused("items")

		_, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			User:  "core://unit/test",
			Items: []*userv1.SubscriptionItem{{DocumentUuid: docDefault}},
		}))
		expectInvalidArgument(t, err, "user")

		// Nothing of the refused requests was written.
		listed, err := client.ListSubscriptions(aliceCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.Mustf(t, err, "list own subscriptions")

		expectStrings(t,
			[]string{docDefault, docTTL, docUntil, docPermanent},
			subscriptionDocuments(listed.Msg.Subscriptions),
			"subscriptions after the refused requests")
	})

	t.Run("another user", func(t *testing.T) {
		eu.Repository.Grant(docRefused, alice, "r")

		_, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			User: bob,
			Items: []*userv1.SubscriptionItem{
				{DocumentUuid: docAllowed},
				{DocumentUuid: docRefused},
			},
		}))
		test.IsRPCError(t, err, connect.CodePermissionDenied)

		listed, err := client.ListSubscriptions(adminCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{User: bob}))
		test.Mustf(t, err, "list bob's subscriptions as admin")
		test.Equalf(t, 0, len(listed.Msg.Subscriptions),
			"one refused document writes nothing")

		res, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			User: bob,
			Items: []*userv1.SubscriptionItem{
				{
					DocumentUuid: docAllowed,
					Lifetime:     &userv1.SubscriptionItem_Permanent{Permanent: true},
				},
			},
		}))
		test.Mustf(t, err, "subscribe bob where alice may write")

		test.Equalf(t, 1, len(res.Msg.Subscriptions), "bob's subscriptions")
		test.Equalf(t, bob, res.Msg.Subscriptions[0].User, "bob is subscribed")

		_, err = client.ListSubscriptions(aliceCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{User: bob}))
		test.IsRPCError(t, err, connect.CodePermissionDenied)

		listed, err = client.ListSubscriptions(adminCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{User: bob}))
		test.Mustf(t, err, "list bob's subscriptions as admin")

		expectStrings(t, []string{docAllowed},
			subscriptionDocuments(listed.Msg.Subscriptions),
			"bob's subscriptions as admin sees them")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			User:          bob,
			DocumentUuids: []string{docAllowed, docRefused},
		}))
		test.IsRPCError(t, err, connect.CodePermissionDenied)

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			User:          bob,
			DocumentUuids: []string{docAllowed},
		}))
		test.Mustf(t, err, "unsubscribe bob where alice may write")

		listed, err = client.ListSubscriptions(adminCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{User: bob}))
		test.Mustf(t, err, "list bob's subscriptions after the unsubscribe")
		test.Equalf(t, 0, len(listed.Msg.Subscriptions), "bob is unsubscribed")
	})

	t.Run("another user in the other uri forms", func(t *testing.T) {
		// A token's subject can be a keycloak user or an application as
		// well as a core user; all three are users to subscribe.
		for _, other := range []string{
			"keycloak://user/f00dcafe-0000-4000-8000-000000000001",
			"core://application/agent",
		} {
			res, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
				User:  other,
				Items: []*userv1.SubscriptionItem{{DocumentUuid: docAllowed}},
			}))
			test.Mustf(t, err, "subscribe %s where alice may write", other)

			test.Equalf(t, 1, len(res.Msg.Subscriptions), "subscriptions of %s", other)
			test.Equalf(t, other, res.Msg.Subscriptions[0].User, "subscribed user")

			listed, err := client.ListSubscriptions(adminCtx,
				connect.NewRequest(&userv1.ListSubscriptionsRequest{User: other}))
			test.Mustf(t, err, "list the subscriptions of %s as admin", other)

			expectStrings(t, []string{docAllowed},
				subscriptionDocuments(listed.Msg.Subscriptions),
				"subscriptions of "+other)
		}

		_, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			User:  "keycloak://user/",
			Items: []*userv1.SubscriptionItem{{DocumentUuid: docAllowed}},
		}))
		expectInvalidArgument(t, err, "user")
	})

	t.Run("unsubscribe self", func(t *testing.T) {
		_, err := client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			DocumentUuids: []string{docDefault, docTTL, docRefused},
		}))
		test.Mustf(t, err, "unsubscribe self")

		listed, err := client.ListSubscriptions(aliceCtx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.Mustf(t, err, "list own subscriptions")

		expectStrings(t, []string{docUntil, docPermanent},
			subscriptionDocuments(listed.Msg.Subscriptions),
			"subscriptions left after the unsubscribe")

		_, err = client.Unsubscribe(aliceCtx,
			connect.NewRequest(&userv1.UnsubscribeRequest{}))
		expectInvalidArgument(t, err, "document_uuids")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			DocumentUuids: []string{"nope"},
		}))
		expectInvalidArgument(t, err, "document_uuids.0")
	})

	t.Run("scope", func(t *testing.T) {
		_, err := client.Subscribe(producerCtx, connect.NewRequest(&userv1.SubscribeRequest{
			Items: []*userv1.SubscriptionItem{{DocumentUuid: docDefault}},
		}))
		test.IsRPCError(t, err, connect.CodePermissionDenied)

		_, err = client.ListSubscriptions(ctx,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.IsRPCError(t, err, connect.CodeUnauthenticated)
	})
}

func TestNotificationsIngest(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"
	testData := filepath.Join("..", "testdata")

	eu := startElephantUser(t)
	ctx := t.Context()
	client := eu.Notifications

	const (
		alice = "core://user/alice"
		bob   = "core://user/bob"
		desk  = "core://unit/desk"

		// Wire events are about the wire itself: readers hear of them
		// through a subscription to the wire's uuid.
		wireWatched = "a2000000-0000-4000-8000-000000000001"
		wireQuiet   = "a2000000-0000-4000-8000-000000000002"
		article     = "a2000000-0000-4000-8000-000000000003"

		eventWatched = "e2000000-0000-4000-8000-000000000001"
		eventDesk    = "e2000000-0000-4000-8000-000000000002"
		eventQuiet   = "e2000000-0000-4000-8000-000000000003"
		threadRef    = "b2000000-0000-4000-8000-000000000001"
	)

	aliceCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("alice", "user", "core://org/test", desk)))
	bobCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("bob", "user", "")))
	adminCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("admin", "user doc_admin", "core://org/test")))
	producerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("producer", "user_notify", "")))

	for _, c := range []context.Context{aliceCtx, bobCtx} {
		_, err := client.Subscribe(c, connect.NewRequest(&userv1.SubscribeRequest{
			Items: []*userv1.SubscriptionItem{{DocumentUuid: wireWatched}},
		}))
		test.Mustf(t, err, "subscribe to the watched document")
	}

	list := func(c context.Context) []*userv1.Notification {
		t.Helper()

		res, err := client.ListNotifications(c,
			connect.NewRequest(&userv1.ListNotificationsRequest{}))
		test.Mustf(t, err, "list notifications")

		return res.Msg.Notifications
	}

	watched := &userv1.IngestRequest{
		DocumentUuid: wireWatched,
		DocumentType: "tt/wire",
		Kind:         "se.tt.wires.updated",
		EventUuid:    eventWatched,
		Meta:         map[string]string{"headline": "Wires updated"},
	}

	t.Run("without a recipient", func(t *testing.T) {
		_, err := client.Ingest(producerCtx, connect.NewRequest(watched))
		test.Mustf(t, err, "ingest an event about the watched document")

		aliceRows := list(aliceCtx)
		bobRows := list(bobCtx)

		test.Equalf(t, 1, len(aliceRows), "alice's rows")
		test.Equalf(t, 1, len(bobRows), "bob's rows")
		test.Equalf(t, alice, aliceRows[0].Key, "alice's row key")
		test.Equalf(t, bob, bobRows[0].Key, "bob's row key")
		test.Equalf(t, "core://user/producer", aliceRows[0].Actor,
			"the actor defaults to the caller")

		test.MessageAgainstGolden(t, regenerate,
			&userv1.ListNotificationsResponse{Notifications: aliceRows},
			filepath.Join(testData, "list_notifications_1.json"),
			test.IgnoreTimestamps{Fields: []string{"created"}})

		// The idempotent repeat writes nothing new.
		_, err = client.Ingest(producerCtx, connect.NewRequest(watched))
		test.Mustf(t, err, "repeat the event")

		test.Equalf(t, 1, len(list(aliceCtx)), "alice's rows after the repeat")
		test.Equalf(t, 1, len(list(bobCtx)), "bob's rows after the repeat")
	})

	t.Run("with a recipient", func(t *testing.T) {
		_, err := client.Ingest(producerCtx, connect.NewRequest(&userv1.IngestRequest{
			DocumentUuid: wireWatched,
			Kind:         "se.tt.jobs.finished",
			Actor:        "core://application/jobs",
			EventUuid:    eventDesk,
			Recipient:    desk,
		}))
		test.Mustf(t, err, "ingest an event for the desk")

		aliceRows := list(aliceCtx)

		expectStrings(t, []string{eventDesk, eventWatched},
			notificationEvents(aliceRows),
			"alice reads the desk's row and her own, newest first")
		test.Equalf(t, desk, aliceRows[0].Key, "the desk row's key")
		test.Equalf(t, "core://application/jobs", aliceRows[0].Actor,
			"the actor as given")

		expectStrings(t, []string{eventWatched}, notificationEvents(list(bobCtx)),
			"the document's subscribers get nothing from a recipient event")
	})

	t.Run("with a keycloak user recipient", func(t *testing.T) {
		const (
			kcUser  = "keycloak://user/f00dcafe-0000-4000-8000-000000000002"
			eventKC = "e2000000-0000-4000-8000-000000000004"
		)

		_, err := client.Ingest(producerCtx, connect.NewRequest(&userv1.IngestRequest{
			DocumentUuid: wireWatched,
			Kind:         "se.tt.jobs.finished",
			EventUuid:    eventKC,
			Recipient:    kcUser,
		}))
		test.Mustf(t, err, "ingest an event for a keycloak user")

		// elephantine keeps a sub claim with a scheme as is, so the
		// keycloak user reads the row under its own subject.
		kcCtx := bearerContext(ctx, eu.AccessToken(t,
			notificationClaims(kcUser, "user", "")))

		rows := list(kcCtx)

		expectStrings(t, []string{eventKC}, notificationEvents(rows),
			"the keycloak user's rows")
		test.Equalf(t, kcUser, rows[0].Key, "the row's key")
	})

	t.Run("a document without subscribers", func(t *testing.T) {
		_, err := client.Ingest(producerCtx, connect.NewRequest(&userv1.IngestRequest{
			DocumentUuid: wireQuiet,
			DocumentType: "tt/wire",
			Kind:         "se.tt.wires.updated",
			EventUuid:    eventQuiet,
		}))
		test.Mustf(t, err, "ingest an event nobody subscribes to")

		var count int64

		err = eu.DB.QueryRow(ctx,
			"SELECT count(*) FROM notification WHERE event_uuid = $1",
			eventQuiet).Scan(&count)
		test.Mustf(t, err, "count the rows of the event")
		test.Equalf(t, int64(0), count, "nothing written")
	})

	t.Run("scope", func(t *testing.T) {
		for _, c := range []context.Context{aliceCtx, adminCtx} {
			_, err := client.Ingest(c, connect.NewRequest(watched))
			test.IsRPCError(t, err, connect.CodePermissionDenied)
		}
	})

	t.Run("arguments", func(t *testing.T) {
		valid := func() *userv1.IngestRequest {
			return &userv1.IngestRequest{
				DocumentUuid: wireWatched,
				DocumentType: "tt/wire",
				Kind:         "se.tt.wires.updated",
				EventUuid:    "e2000000-0000-4000-8000-000000000099",
			}
		}

		// Refs belong to the comment-shaped events: a comment on an
		// article refers to its thread and comment.
		commentShaped := func(r *userv1.IngestRequest) {
			r.DocumentUuid = article
			r.DocumentType = "core/article"
			r.Kind = "se.ecms.user.comments.created"
		}

		cases := []struct {
			argument string
			change   func(r *userv1.IngestRequest)
		}{
			{"document_uuid", func(r *userv1.IngestRequest) { r.DocumentUuid = "" }},
			{"document_uuid", func(r *userv1.IngestRequest) { r.DocumentUuid = "nope" }},
			{"kind", func(r *userv1.IngestRequest) { r.Kind = "" }},
			{"kind", func(r *userv1.IngestRequest) { r.Kind = "updated" }},
			{"event_uuid", func(r *userv1.IngestRequest) { r.EventUuid = "" }},
			{"event_uuid", func(r *userv1.IngestRequest) { r.EventUuid = "nope" }},
			{"recipient", func(r *userv1.IngestRequest) { r.Recipient = "core://group/x" }},
			{"recipient", func(r *userv1.IngestRequest) { r.Recipient = "core://user/" }},
			{"refs.0.uuid", func(r *userv1.IngestRequest) {
				commentShaped(r)
				r.Refs = []*userv1.Reference{{Rel: "thread", Uuid: "nope"}}
			}},
			{"refs.0.uuid", func(r *userv1.IngestRequest) {
				commentShaped(r)
				r.Refs = []*userv1.Reference{{
					Rel:  "thread",
					Uuid: "00000000-0000-0000-0000-000000000000",
				}}
			}},
			{"refs.0.uri", func(r *userv1.IngestRequest) {
				commentShaped(r)
				r.Refs = []*userv1.Reference{{
					Rel:  "mention",
					Uuid: threadRef,
					Uri:  "core://user/anna",
				}}
			}},
			{"refs.0.rel", func(r *userv1.IngestRequest) {
				commentShaped(r)
				r.Refs = []*userv1.Reference{{Uuid: threadRef}}
			}},
		}

		for _, c := range cases {
			req := valid()
			c.change(req)

			_, err := client.Ingest(producerCtx, connect.NewRequest(req))
			expectInvalidArgument(t, err, c.argument)
		}
	})
}

func TestNotificationsList(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()
	client := eu.Notifications

	const (
		wire = "a3000000-0000-4000-8000-000000000001"

		alice = "core://user/alice"
		unitA = "core://unit/a"
		unitB = "core://unit/b"
		org   = "core://org/x"
	)

	aliceCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("alice", "user", org, unitA, unitB)))
	producerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("producer", "user_notify", "")))

	// One event per key the caller reads, and one under a key it does
	// not. Each ingest commits before the next, so created is ascending.
	keys := []string{alice, unitA, "core://unit/other", unitB, org, alice}

	var mine []string

	for i, key := range keys {
		event := fmt.Sprintf("e3000000-0000-4000-8000-%012d", i)

		_, err := client.Ingest(producerCtx, connect.NewRequest(&userv1.IngestRequest{
			DocumentUuid: wire,
			DocumentType: "tt/wire",
			Kind:         "se.tt.wires.updated",
			EventUuid:    event,
			Recipient:    key,
		}))
		test.Mustf(t, err, "ingest event %d", i)

		if key != "core://unit/other" {
			mine = append([]string{event}, mine...)
		}

		time.Sleep(2 * time.Millisecond)
	}

	listPage := func(before string, limit int32) []*userv1.Notification {
		t.Helper()

		res, err := client.ListNotifications(aliceCtx,
			connect.NewRequest(&userv1.ListNotificationsRequest{
				Before: before,
				Limit:  limit,
			}))
		test.Mustf(t, err, "list notifications before %q", before)

		return res.Msg.Notifications
	}

	all := listPage("", 0)

	expectStrings(t, mine, notificationEvents(all),
		"every key's rows, newest first")

	var (
		paged  []string
		before string
	)

	for range 10 {
		page := listPage(before, 2)
		if len(page) == 0 {
			break
		}

		if len(page) > 2 {
			t.Fatalf("got %d rows for a limit of 2", len(page))
		}

		paged = append(paged, notificationEvents(page)...)
		before = page[len(page)-1].Created
	}

	expectStrings(t, mine, paged, "paging on created")

	_, err := client.ListNotifications(aliceCtx,
		connect.NewRequest(&userv1.ListNotificationsRequest{Limit: -1}))
	expectInvalidArgument(t, err, "limit")

	_, err = client.ListNotifications(aliceCtx,
		connect.NewRequest(&userv1.ListNotificationsRequest{Before: "yesterday"}))
	expectInvalidArgument(t, err, "before")

	t.Run("position validation", func(t *testing.T) {
		const at = "2026-12-01T10:00:00Z"

		for _, c := range []struct {
			argument string
			req      *userv1.ListNotificationsRequest
		}{
			{"before_key", &userv1.ListNotificationsRequest{BeforeKey: alice}},
			{"before_id", &userv1.ListNotificationsRequest{Before: at, BeforeId: 3}},
			{"before_id", &userv1.ListNotificationsRequest{
				Before: at, BeforeKey: alice, BeforeId: -1,
			}},
			{"before_key", &userv1.ListNotificationsRequest{
				Before: at, BeforeKey: "core://group/x",
			}},
			{"before", &userv1.ListNotificationsRequest{
				Before: "yesterday", BeforeKey: alice, BeforeId: 3,
			}},
		} {
			_, err := client.ListNotifications(aliceCtx,
				connect.NewRequest(c.req))
			expectInvalidArgument(t, err, c.argument)
		}
	})

	t.Run("tied rows", func(t *testing.T) {
		// One event under four of alice's keys: four rows with one
		// created time, newer than every row above.
		tiedEvent := uuid.New()

		tied, err := eu.Store.InsertNotifications(ctx, internal.NotificationSourceEvent{
			Family:       internal.NotificationFamilyIngest,
			Kind:         "se.tt.wires.updated",
			DocumentUUID: uuid.MustParse(wire),
			DocumentType: "tt/wire",
			Actor:        "core://application/test",
			EventUUID:    tiedEvent,
		}, []string{alice, unitA, unitB, org})
		test.Mustf(t, err, "insert the tied rows")
		test.Equalf(t, 4, len(tied), "tied rows written")

		withTied := append(slices.Repeat([]string{tiedEvent.String()}, 4),
			mine...)

		listAfter := func(
			last *userv1.Notification, limit int32,
		) []*userv1.Notification {
			t.Helper()

			req := userv1.ListNotificationsRequest{Limit: limit}

			if last != nil {
				req.Before = last.Created
				req.BeforeKey = last.Key
				req.BeforeId = last.Id
			}

			res, err := client.ListNotifications(aliceCtx,
				connect.NewRequest(&req))
			test.Mustf(t, err, "list notifications after %v", last)

			return res.Msg.Notifications
		}

		first := listAfter(nil, 3)

		test.EqualDiff(t,
			[]string{alice, unitB, unitA},
			[]string{first[0].Key, first[1].Key, first[2].Key},
			"tied rows ordered by key, descending")

		last := first[len(first)-1]

		next := listAfter(last, 2)

		test.Equalf(t, 2, len(next), "rows on the next page")
		test.Equalf(t, org, next[0].Key,
			"the next page starts with the tied row the first page left")
		test.Equalf(t, tiedEvent.String(), next[0].EventUuid,
			"the tied row's event")
		test.Equalf(t, mine[0], next[1].EventUuid,
			"then the rows created before the tie")

		// before alone keeps its meaning: rows created strictly
		// before, so it steps over the rest of the tie.
		strictly := listPage(last.Created, 1)

		test.EqualDiff(t, mine[:1], notificationEvents(strictly),
			"before alone lists rows created strictly before it")

		var (
			paged []string
			page  *userv1.Notification
		)

		for range 20 {
			rows := listAfter(page, 2)
			if len(rows) == 0 {
				break
			}

			paged = append(paged, notificationEvents(rows)...)
			page = rows[len(rows)-1]
		}

		expectStrings(t, withTied, paged, "paging on created, key and id")
	})

	t.Run("limit clamping", func(t *testing.T) {
		const bulkKey = "core://user/bulk"

		for i := range 210 {
			_, err := eu.Store.InsertNotifications(ctx, internal.NotificationSourceEvent{
				Family:       internal.NotificationFamilyIngest,
				Kind:         "se.tt.wires.updated",
				DocumentUUID: uuid.MustParse(wire),
				DocumentType: "tt/wire",
				Actor:        "core://application/test",
				EventUUID:    uuid.New(),
			}, []string{bulkKey})
			test.Mustf(t, err, "insert bulk row %d", i)
		}

		bulkCtx := bearerContext(ctx, eu.AccessToken(t,
			notificationClaims("bulk", "user", "")))

		for _, c := range []struct {
			limit int32
			want  int
		}{
			{0, 50},
			{10, 10},
			{200, 200},
			{500, 200},
		} {
			res, err := client.ListNotifications(bulkCtx,
				connect.NewRequest(&userv1.ListNotificationsRequest{Limit: c.limit}))
			test.Mustf(t, err, "list with limit %d", c.limit)
			test.Equalf(t, c.want, len(res.Msg.Notifications),
				"rows for limit %d", c.limit)
		}
	})
}

// TestNotificationsWakeup checks that an ingested row sends its {key, id}
// wakeup on the notification_update channel.
func TestNotificationsWakeup(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	const recipient = "core://user/woken"

	producerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("producer", "user_notify", "")))
	recipientCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("woken", "user", "")))

	events := make(chan internal.NotificationEvent, 8)

	go eu.Store.Notifications.Listen(ctx, events,
		func(e internal.NotificationEvent) bool {
			return e.Key == recipient
		})

	// Let the listener register before the write.
	time.Sleep(50 * time.Millisecond)

	_, err := eu.Notifications.Ingest(producerCtx, connect.NewRequest(&userv1.IngestRequest{
		DocumentUuid: "a4000000-0000-4000-8000-000000000001",
		DocumentType: "tt/wire",
		Kind:         "se.tt.wires.updated",
		EventUuid:    "e4000000-0000-4000-8000-000000000001",
		Recipient:    recipient,
	}))
	test.Mustf(t, err, "ingest an event")

	var got internal.NotificationEvent

	select {
	case got = <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no wakeup for the ingested row")
	}

	res, err := eu.Notifications.ListNotifications(recipientCtx,
		connect.NewRequest(&userv1.ListNotificationsRequest{}))
	test.Mustf(t, err, "list the recipient's rows")
	test.Equalf(t, 1, len(res.Msg.Notifications), "the recipient's rows")

	row := res.Msg.Notifications[0]

	test.Equalf(t, row.Key, got.Key, "wakeup key")
	test.Equalf(t, row.Id, got.ID, "wakeup id")
}

// TestNotificationsBodies pins the raw Connect JSON a caller gets from the
// notifications service: field names in protojson's lowerCamelCase and the
// Connect error envelope.
func TestNotificationsBodies(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"
	dataDir := filepath.Join("..", "testdata", t.Name())

	eu := startElephantUser(t)

	userToken := eu.AccessToken(t, userClaims("tester", "user"))
	producerToken := eu.AccessToken(t, notificationClaims("producer", "user_notify", ""))

	scrub := func(res rpcResponse, list string, field string) rpcResponse {
		items, _ := res.Body[list].([]any)
		for _, item := range items {
			obj, ok := item.(map[string]any)
			if ok {
				delete(obj, field)
			}
		}

		return res
	}

	subscribe := scrub(eu.postJSON(t, userToken,
		notificationsPath+"Subscribe",
		`{"items":[{"document_uuid":"a5000000-0000-4000-8000-000000000001",`+
			`"ttl_seconds":"3600"},{"document_uuid":`+
			`"a5000000-0000-4000-8000-000000000002","permanent":true},`+
			`{"document_uuid":"a5000000-0000-4000-8000-000000000002",`+
			`"kind_prefix":"se.ecms.user.comments",`+
			`"ref_uuid":"b5000000-0000-4000-8000-000000000001"},`+
			`{"document_uuid":"a5000000-0000-4000-8000-000000000003",`+
			`"doc_only":true}]}`,
		nil), "subscriptions", "expires")

	test.AgainstGolden(t, regenerate, subscribe,
		filepath.Join(dataDir, "subscribe-connect.json"))

	ingest := eu.postJSON(t, producerToken,
		notificationsPath+"Ingest",
		`{"document_uuid":"a5000000-0000-4000-8000-000000000001",`+
			`"document_type":"core/article",`+
			`"kind":"se.ecms.user.comments.created",`+
			`"refs":[{"rel":"thread","uuid":"b5000000-0000-4000-8000-000000000001"},`+
			`{"rel":"comment","uuid":"c5000000-0000-4000-8000-000000000001"}],`+
			`"event_uuid":"e5000000-0000-4000-8000-000000000001",`+
			`"meta":{"excerpt":"Ask Anna."}}`,
		nil)

	test.AgainstGolden(t, regenerate, ingest,
		filepath.Join(dataDir, "ingest-connect.json"))

	list := scrub(eu.postJSON(t, userToken,
		notificationsPath+"ListNotifications", `{}`, nil),
		"notifications", "created")

	test.AgainstGolden(t, regenerate, list,
		filepath.Join(dataDir, "list-notifications-connect.json"))

	refused := eu.postJSON(t, userToken,
		notificationsPath+"Ingest",
		`{"document_uuid":"a5000000-0000-4000-8000-000000000003",`+
			`"document_type":"tt/wire","kind":"se.tt.wires.updated",`+
			`"event_uuid":"e5000000-0000-4000-8000-000000000002"}`,
		nil)

	test.AgainstGolden(t, regenerate, refused,
		filepath.Join(dataDir, "ingest-permission-denied-connect.json"))
}

// subscriptionTuples describes subscriptions as
// "document|kind prefix|ref uuid|doc only", in the order given.
func subscriptionTuples(subs []*userv1.Subscription) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = fmt.Sprintf("%s|%s|%s|%t",
			s.DocumentUuid, s.KindPrefix, s.RefUuid, s.DocOnly)
	}

	return out
}

// TestNotificationsNarrowSubscriptions checks the narrowing dimensions of a
// subscription through the RPCs: subscribing with a kind prefix, a ref and
// doc only, listing them back in order, removing them exactly, the refused
// combinations, and which ingested events reach which of them.
func TestNotificationsNarrowSubscriptions(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"
	testData := filepath.Join("..", "testdata")

	eu := startElephantUser(t)
	ctx := t.Context()
	client := eu.Notifications

	const (
		alice = "core://user/alice"
		bob   = "core://user/bob"

		docA = "a8000000-0000-4000-8000-000000000001"
		docB = "a8000000-0000-4000-8000-000000000002"

		refThread = "b8000000-0000-4000-8000-000000000001"
		refOther  = "b8000000-0000-4000-8000-000000000002"

		prefix = "se.tt.wires"
	)

	aliceCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("alice", "user", "")))
	bobCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("bob", "user", "")))
	producerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("producer", "user_notify", "")))

	listOwn := func(c context.Context) []*userv1.Subscription {
		t.Helper()

		res, err := client.ListSubscriptions(c,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.Mustf(t, err, "list own subscriptions")

		return res.Msg.Subscriptions
	}

	t.Run("subscribe with each dimension", func(t *testing.T) {
		res, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			Items: []*userv1.SubscriptionItem{
				{DocumentUuid: docB, DocOnly: true},
				{DocumentUuid: docA, RefUuid: refThread},
				{DocumentUuid: docA, KindPrefix: prefix},
				{DocumentUuid: docA},
				{DocumentUuid: docA, DocOnly: true},
				{DocumentUuid: docA, KindPrefix: prefix, RefUuid: refThread},
			},
		}))
		test.Mustf(t, err, "subscribe with each dimension")

		want := []string{
			docA + "|||false",
			docA + "|||true",
			docA + "||" + refThread + "|false",
			docA + "|" + prefix + "||false",
			docA + "|" + prefix + "|" + refThread + "|false",
			docB + "|||true",
		}

		expectStrings(t, want, subscriptionTuples(res.Msg.Subscriptions),
			"the stored subscriptions in key order")

		listed := listOwn(aliceCtx)

		expectStrings(t, want, subscriptionTuples(listed),
			"the listed subscriptions in key order")

		test.MessageAgainstGolden(t, regenerate,
			&userv1.ListSubscriptionsResponse{Subscriptions: listed},
			filepath.Join(testData, "list_subscriptions_2.json"),
			test.IgnoreTimestamps{Fields: []string{"expires"}})
	})

	t.Run("refused items", func(t *testing.T) {
		refused := func(argument string, item *userv1.SubscriptionItem) {
			t.Helper()

			_, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
				Items: []*userv1.SubscriptionItem{{DocumentUuid: docB}, item},
			}))
			expectInvalidArgument(t, err, argument)
		}

		refused("items.1.kind_prefix",
			&userv1.SubscriptionItem{DocumentUuid: docA, KindPrefix: "wires"})
		refused("items.1.kind_prefix",
			&userv1.SubscriptionItem{DocumentUuid: docA, KindPrefix: "se.tt."})
		refused("items.1.kind_prefix",
			&userv1.SubscriptionItem{DocumentUuid: docA, KindPrefix: "Se.TT"})
		refused("items.1.ref_uuid",
			&userv1.SubscriptionItem{DocumentUuid: docA, RefUuid: "nope"})
		refused("items.1.doc_only", &userv1.SubscriptionItem{
			DocumentUuid: docA, RefUuid: refThread, DocOnly: true,
		})

		test.Equalf(t, 6, len(listOwn(aliceCtx)),
			"nothing of the refused requests was written")
	})

	t.Run("unsubscribe", func(t *testing.T) {
		_, err := client.Unsubscribe(aliceCtx,
			connect.NewRequest(&userv1.UnsubscribeRequest{}))
		expectInvalidArgument(t, err, "document_uuids")

		refused := func(argument string, item *userv1.SubscriptionSelector) {
			t.Helper()

			_, err := client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
				Items: []*userv1.SubscriptionSelector{{DocumentUuid: docB}, item},
			}))
			expectInvalidArgument(t, err, argument)
		}

		refused("items.1.document_uuid", &userv1.SubscriptionSelector{})
		refused("items.1.kind_prefix",
			&userv1.SubscriptionSelector{DocumentUuid: docA, KindPrefix: "x"})
		refused("items.1.ref_uuid",
			&userv1.SubscriptionSelector{DocumentUuid: docA, RefUuid: "nope"})
		refused("items.1.doc_only", &userv1.SubscriptionSelector{
			DocumentUuid: docA, RefUuid: refThread, DocOnly: true,
		})

		test.Equalf(t, 6, len(listOwn(aliceCtx)),
			"nothing was removed by the refused requests")

		// The broad unsubscribe leaves the narrower ones on docA.
		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			DocumentUuids: []string{docA},
		}))
		test.Mustf(t, err, "unsubscribe from docA broadly")

		expectStrings(t, []string{
			docA + "|||true",
			docA + "||" + refThread + "|false",
			docA + "|" + prefix + "||false",
			docA + "|" + prefix + "|" + refThread + "|false",
			docB + "|||true",
		}, subscriptionTuples(listOwn(aliceCtx)),
			"only the broad subscription is gone")

		// Exact removal through items, together with a broad one that
		// does not exist and a selector that matches nothing.
		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			DocumentUuids: []string{docB},
			Items: []*userv1.SubscriptionSelector{
				{DocumentUuid: docA, KindPrefix: prefix, RefUuid: refThread},
				{DocumentUuid: docA, DocOnly: true},
				{DocumentUuid: docA, RefUuid: refOther},
			},
		}))
		test.Mustf(t, err, "unsubscribe exactly")

		expectStrings(t, []string{
			docA + "||" + refThread + "|false",
			docA + "|" + prefix + "||false",
			docB + "|||true",
		}, subscriptionTuples(listOwn(aliceCtx)),
			"the named subscriptions are gone")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			Items: []*userv1.SubscriptionSelector{
				{DocumentUuid: docA, RefUuid: refThread},
				{DocumentUuid: docA, KindPrefix: prefix},
				{DocumentUuid: docB, DocOnly: true},
			},
		}))
		test.Mustf(t, err, "unsubscribe the rest exactly")

		test.Equalf(t, 0, len(listOwn(aliceCtx)), "no subscriptions left")
	})

	t.Run("nil ref uuid reads as unset", func(t *testing.T) {
		const (
			docNil  = "a8000000-0000-4000-8000-000000000005"
			nilUUID = "00000000-0000-0000-0000-000000000000"
		)

		res, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			Items: []*userv1.SubscriptionItem{
				{DocumentUuid: docNil, RefUuid: nilUUID},
			},
		}))
		test.Mustf(t, err, "subscribe with the nil ref uuid")

		expectStrings(t, []string{docNil + "|||false"},
			subscriptionTuples(res.Msg.Subscriptions),
			"the nil ref uuid is stored as the broad subscription")

		expectStrings(t, []string{docNil + "|||false"},
			subscriptionTuples(listOwn(aliceCtx)),
			"the subscription is listed back without a ref uuid")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			Items: []*userv1.SubscriptionSelector{
				{DocumentUuid: docNil, RefUuid: nilUUID},
			},
		}))
		test.Mustf(t, err, "unsubscribe with the nil ref uuid")

		test.Equalf(t, 0, len(listOwn(aliceCtx)),
			"the nil ref uuid selects the broad subscription")
	})

	t.Run("unsubscribe another user", func(t *testing.T) {
		const docRefused = "a8000000-0000-4000-8000-000000000003"

		_, err := client.Subscribe(aliceCtx, connect.NewRequest(&userv1.SubscribeRequest{
			User: bob,
			Items: []*userv1.SubscriptionItem{
				{DocumentUuid: docA, RefUuid: refThread},
			},
		}))
		test.Mustf(t, err, "subscribe bob to a thread where alice may write")

		eu.Repository.Grant(docRefused, alice, "r")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			User: bob,
			Items: []*userv1.SubscriptionSelector{
				{DocumentUuid: docA, RefUuid: refThread},
				{DocumentUuid: docRefused},
			},
		}))
		test.IsRPCError(t, err, connect.CodePermissionDenied)

		expectStrings(t, []string{docA + "||" + refThread + "|false"},
			subscriptionTuples(listOwn(bobCtx)),
			"one refused document removes nothing")

		_, err = client.Unsubscribe(aliceCtx, connect.NewRequest(&userv1.UnsubscribeRequest{
			User: bob,
			Items: []*userv1.SubscriptionSelector{
				{DocumentUuid: docA, RefUuid: refThread},
			},
		}))
		test.Mustf(t, err, "unsubscribe bob where alice may write")

		test.Equalf(t, 0, len(listOwn(bobCtx)), "bob is unsubscribed")
	})

	t.Run("ingest matching", func(t *testing.T) {
		const docC = "a8000000-0000-4000-8000-000000000004"

		subscribers := map[string]*userv1.SubscriptionItem{
			"prefix":  {DocumentUuid: docC, KindPrefix: prefix},
			"ref":     {DocumentUuid: docC, RefUuid: refThread},
			"doconly": {DocumentUuid: docC, DocOnly: true},
			"broad":   {DocumentUuid: docC},
		}

		feeds := make(map[string]*feedWatcher, len(subscribers))

		for name, item := range subscribers {
			w := newFeedWatcher(ctx, t, eu, name)

			_, err := client.Subscribe(w.ctx, connect.NewRequest(&userv1.SubscribeRequest{
				Items: []*userv1.SubscriptionItem{item},
			}))
			test.Mustf(t, err, "subscribe %s", name)

			feeds[name] = w
		}

		var n int

		ingest := func(kind string, refs ...string) {
			t.Helper()

			n++

			req := &userv1.IngestRequest{
				DocumentUuid: docC,
				DocumentType: "tt/wire",
				Kind:         kind,
				EventUuid:    fmt.Sprintf("e8000000-0000-4000-8000-%012d", n),
			}

			for _, ref := range refs {
				req.Refs = append(req.Refs, &userv1.Reference{
					Rel:  "thread",
					Uuid: ref,
				})
			}

			_, err := client.Ingest(producerCtx, connect.NewRequest(req))
			test.Mustf(t, err, "ingest %s", kind)
		}

		reached := func(msg string, names ...string) {
			t.Helper()

			for name, w := range feeds {
				if slices.Contains(names, name) {
					w.expectOne(t, msg+": "+name)
				} else {
					w.expectNone(t, msg+": "+name)
				}
			}
		}

		ingest("se.tt.wires.updated")
		reached("a document-level event of the prefix",
			"prefix", "doconly", "broad")

		ingest("se.tt.jobs.finished")
		reached("a document-level event of another kind",
			"doconly", "broad")

		ingest("se.tt.wiresx.updated")
		reached("a kind that shares the prefix only as a string",
			"doconly", "broad")

		ingest("se.tt.jobs.finished", refThread)
		reached("an event with the ref", "ref", "broad")

		ingest("se.tt.jobs.finished", refOther)
		reached("an event with another ref", "broad")

		ingest("se.tt.wires.updated", refOther, refThread)
		reached("an event of the prefix with the ref among others",
			"prefix", "ref", "broad")
	})
}
