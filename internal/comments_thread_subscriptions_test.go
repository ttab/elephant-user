package internal_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-user/internal"
	"github.com/ttab/elephantine/test"
)

// TestCommentsThreadSubscriptions checks the thread subscriptions comment
// writes make: a post subscribes its author and the users it mentions to
// the thread, so they hear the replies without a subscription to the
// document, a later post refreshes the expiry, a post after an explicit
// unsubscribe subscribes again, a retried post subscribes and refreshes
// nobody, an edit subscribes its author again, and a delete, a resolve or a
// reopen subscribes nobody.
func TestCommentsThreadSubscriptions(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	const (
		doc    = feedDoc
		thread = "b9000000-0000-4000-8000-000000000001"

		comment1 = "c9000000-0000-4000-8000-000000000001"
		comment2 = "c9000000-0000-4000-8000-000000000002"
		comment3 = "c9000000-0000-4000-8000-000000000003"
		comment4 = "c9000000-0000-4000-8000-000000000004"
		comment5 = "c9000000-0000-4000-8000-000000000005"
		comment6 = "c9000000-0000-4000-8000-000000000006"

		alice = "core://user/alice"
		anna  = "core://user/anna"

		created = "se.ecms.user.comments.created"

		threadTuple = doc + "||" + thread + "|false"
	)

	aliceCtx := bearerContext(ctx, eu.AccessToken(t,
		commentClaims("alice", "user", "Alice")))
	annaCtx := bearerContext(ctx, eu.AccessToken(t,
		commentClaims("anna", "user", "Anna")))
	bobCtx := bearerContext(ctx, eu.AccessToken(t,
		commentClaims("bob", "user", "Bob")))
	carolCtx := bearerContext(ctx, eu.AccessToken(t,
		commentClaims("carol", "user", "Carol")))

	aliceFeed := newFeedWatcher(ctx, t, eu, "alice")
	annaFeed := newFeedWatcher(ctx, t, eu, "anna")
	bobFeed := newFeedWatcher(ctx, t, eu, "bob")

	subscriptions := func(c context.Context) []*userv1.Subscription {
		t.Helper()

		res, err := eu.Notifications.ListSubscriptions(c,
			connect.NewRequest(&userv1.ListSubscriptionsRequest{}))
		test.Mustf(t, err, "list own subscriptions")

		return res.Msg.Subscriptions
	}

	post := func(c context.Context, uuid string, mentions ...string) {
		t.Helper()

		_, err := eu.Comments.CreateComment(c, connect.NewRequest(&userv1.CreateCommentRequest{
			Uuid:         uuid,
			ThreadUuid:   thread,
			DocumentUuid: doc,
			Payload:      rpcCommentPayload("Comment", mentions...),
		}))
		test.Mustf(t, err, "post %s", uuid)
	}

	var aliceExpires time.Time

	t.Run("a post subscribes the author and the mentioned", func(t *testing.T) {
		post(aliceCtx, comment1, anna)

		annaFeed.expectOne(t, "the mention")

		for name, c := range map[string]context.Context{
			"alice": aliceCtx, "anna": annaCtx,
		} {
			subs := subscriptions(c)

			expectStrings(t, []string{threadTuple}, subscriptionTuples(subs),
				name+"'s subscriptions")
			expiresNear(t, subs[0],
				time.Now().Add(internal.DefaultThreadSubscriptionTTL))
		}

		test.Equalf(t, 0, len(subscriptions(bobCtx)),
			"bob is neither author nor mentioned")

		expires, err := time.Parse(time.RFC3339Nano, subscriptions(aliceCtx)[0].Expires)
		test.Mustf(t, err, "parse alice's expiry")

		aliceExpires = expires
	})

	t.Run("participants hear a reply without the document", func(t *testing.T) {
		post(bobCtx, comment2)

		refs := []string{"thread=" + thread, "comment=" + comment2}

		expectCommentRow(t, aliceFeed.expectOne(t, "the author"),
			alice, created, "core://user/bob", refs...)
		expectCommentRow(t, annaFeed.expectOne(t, "the mentioned"),
			anna, created, "core://user/bob", refs...)

		bobFeed.expectNone(t, "the actor's own reply")

		expectStrings(t, []string{threadTuple},
			subscriptionTuples(subscriptions(bobCtx)),
			"the replying author is subscribed")
	})

	t.Run("a later post refreshes the expiry", func(t *testing.T) {
		post(aliceCtx, comment3)

		subs := subscriptions(aliceCtx)

		expectStrings(t, []string{threadTuple}, subscriptionTuples(subs),
			"alice's subscriptions")

		expires, err := time.Parse(time.RFC3339Nano, subs[0].Expires)
		test.Mustf(t, err, "parse alice's expiry")

		if !expires.After(aliceExpires) {
			t.Fatalf("expiry %s is not after %s", expires, aliceExpires)
		}

		annaFeed.expectOne(t, "anna hears alice's post")
		bobFeed.expectOne(t, "bob hears alice's post")
	})

	t.Run("an explicit unsubscribe holds until the next post", func(t *testing.T) {
		_, err := eu.Notifications.Unsubscribe(annaCtx,
			connect.NewRequest(&userv1.UnsubscribeRequest{
				Items: []*userv1.SubscriptionSelector{
					{DocumentUuid: doc, RefUuid: thread},
				},
			}))
		test.Mustf(t, err, "unsubscribe anna from the thread")

		test.Equalf(t, 0, len(subscriptions(annaCtx)), "anna is unsubscribed")

		post(bobCtx, comment4)

		annaFeed.expectNone(t, "anna unsubscribed")
		aliceFeed.expectOne(t, "alice still subscribed")

		post(annaCtx, comment5)

		expectStrings(t, []string{threadTuple},
			subscriptionTuples(subscriptions(annaCtx)),
			"anna's post subscribes her again")

		aliceFeed.expectOne(t, "alice hears anna's post")
		bobFeed.expectOne(t, "bob hears anna's post")
		annaFeed.expectNone(t, "the actor's own post")
	})

	unsubscribe := func(c context.Context, name string) {
		t.Helper()

		_, err := eu.Notifications.Unsubscribe(c,
			connect.NewRequest(&userv1.UnsubscribeRequest{
				Items: []*userv1.SubscriptionSelector{
					{DocumentUuid: doc, RefUuid: thread},
				},
			}))
		test.Mustf(t, err, "unsubscribe %s from the thread", name)

		test.Equalf(t, 0, len(subscriptions(c)), "%s is unsubscribed", name)
	}

	t.Run("a retried post subscribes and refreshes nobody", func(t *testing.T) {
		unsubscribe(annaCtx, "anna")

		before := subscriptions(aliceCtx)

		// The first post again, same uuid and payload: the author and
		// the mentioned user it would subscribe are untouched.
		post(aliceCtx, comment1, anna)

		test.Equalf(t, 0, len(subscriptions(annaCtx)),
			"the retry does not subscribe the mentioned user again")

		after := subscriptions(aliceCtx)

		expectStrings(t, []string{threadTuple}, subscriptionTuples(after),
			"alice's subscriptions")
		test.Equalf(t, before[0].Expires, after[0].Expires,
			"the retry leaves alice's expiry as it was")

		aliceFeed.expectNone(t, "the retry writes no row")
		annaFeed.expectNone(t, "the retry writes no row")
		bobFeed.expectNone(t, "the retry writes no row")

		// Subscribe anna again for the rest of the test.
		post(annaCtx, comment6)

		aliceFeed.expectOne(t, "alice hears anna's post")
		bobFeed.expectOne(t, "bob hears anna's post")
	})

	t.Run("an edit subscribes its author again", func(t *testing.T) {
		unsubscribe(aliceCtx, "alice")

		_, err := eu.Comments.UpdateComment(aliceCtx, connect.NewRequest(&userv1.UpdateCommentRequest{
			Uuid:    comment3,
			Payload: rpcCommentPayload("Edited"),
		}))
		test.Mustf(t, err, "edit alice's comment")

		expectStrings(t, []string{threadTuple},
			subscriptionTuples(subscriptions(aliceCtx)),
			"alice's edit subscribes her again")

		annaFeed.expectOne(t, "anna hears the edit")
		bobFeed.expectOne(t, "bob hears the edit")
		aliceFeed.expectNone(t, "the actor's own edit")
	})

	t.Run("delete, resolve and reopen subscribe nobody", func(t *testing.T) {
		// Carol may delete others' comments with doc_admin, and
		// resolves and reopens like anyone with write.
		adminCtx := bearerContext(ctx, eu.AccessToken(t,
			commentClaims("carol", "user doc_admin", "Carol")))

		_, err := eu.Comments.DeleteComment(adminCtx,
			connect.NewRequest(&userv1.DeleteCommentRequest{Uuid: comment4}))
		test.Mustf(t, err, "delete bob's comment as carol")

		_, err = eu.Comments.ResolveThread(carolCtx,
			connect.NewRequest(&userv1.ResolveThreadRequest{Uuid: thread}))
		test.Mustf(t, err, "resolve the thread as carol")

		_, err = eu.Comments.ReopenThread(carolCtx,
			connect.NewRequest(&userv1.ReopenThreadRequest{Uuid: thread}))
		test.Mustf(t, err, "reopen the thread as carol")

		test.Equalf(t, 0, len(subscriptions(carolCtx)),
			"carol's writes subscribed her to nothing")

		for name, w := range map[string]*feedWatcher{
			"alice": aliceFeed, "anna": annaFeed, "bob": bobFeed,
		} {
			rows := w.next(t)
			if len(rows) != 3 {
				t.Fatalf("got %d rows for %s, want the delete, the "+
					"resolve and the reopen", len(rows), name)
			}
		}
	})
}
