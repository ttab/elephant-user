package internal_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus/testutil"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-user/internal"
	"github.com/ttab/elephantine/test"
)

// TestInboxFeed checks the feed rows inbox writes leave: a send is a
// received row under the recipient's key, on the list and the stream; a
// read-state change or a hide is a row under the reader's own key; a write
// that changes nothing, a retried send included, writes no row; and the
// rows carry the message uuid, the inbox document type, the actor, no refs
// and the message id in their meta, which GetMessage takes.
func TestInboxFeed(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	const (
		desk   = "core://unit/desk"
		acme   = "core://org/acme"
		sender = "core://user/sender"
		reader = "core://user/reader"

		directUUID = "3b482036-39fb-584d-8477-0000000000a1"
		deskUUID   = "3b482036-39fb-584d-8477-0000000000a2"
		sharedUUID = "3b482036-39fb-584d-8477-0000000000a3"
	)

	senderCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("sender", "user doc_admin", acme, desk)))
	readerCtx := bearerContext(ctx, eu.AccessToken(t,
		notificationClaims("reader", "user", acme, desk)))

	// seen tracks the rows the reader has listed, by key and event.
	seen := make(map[string]bool)

	// fresh lists the reader's feed and returns the rows not listed
	// before, oldest first.
	fresh := func(t *testing.T) []*userv1.Notification {
		t.Helper()

		res, err := eu.Notifications.ListNotifications(readerCtx,
			connect.NewRequest(&userv1.ListNotificationsRequest{Limit: 200}))
		test.Mustf(t, err, "list the reader's notifications")

		var out []*userv1.Notification

		for _, n := range slices.Backward(res.Msg.Notifications) {
			id := n.Key + "/" + n.EventUuid
			if seen[id] {
				continue
			}

			seen[id] = true

			out = append(out, n)
		}

		return out
	}

	expectOne := func(t *testing.T, msg string) *userv1.Notification {
		t.Helper()

		rows := fresh(t)
		if len(rows) != 1 {
			t.Fatalf("%s: got %d new rows, want 1", msg, len(rows))
		}

		return rows[0]
	}

	expectNone := func(t *testing.T, msg string) {
		t.Helper()

		rows := fresh(t)
		if len(rows) != 0 {
			t.Fatalf("%s: got %d new rows, the first %s",
				msg, len(rows), rows[0].Kind)
		}
	}

	expectRow := func(
		t *testing.T, n *userv1.Notification,
		key string, kind string, id int64, message string, actor string,
	) {
		t.Helper()

		test.Equalf(t, key, n.Key, "row key")
		test.Equalf(t, kind, n.Kind, "row kind")
		test.Equalf(t, message, n.DocumentUuid, "row document")
		test.Equalf(t, internal.InboxDocumentType, n.DocumentType, "row document type")
		test.Equalf(t, actor, n.Actor, "row actor")
		test.Equalf(t, 0, len(n.Refs), "no refs on inbox rows")
		test.Equalf(t, 1, len(n.Meta), "the id is the only meta")
		test.Equalf(t, strconv.FormatInt(id, 10), n.Meta[internal.InboxEventMetaID],
			"the row's meta carries the message id")
	}

	send := func(
		t *testing.T, ctx context.Context, recipient, uuid string,
	) int64 {
		t.Helper()

		res, err := eu.Inbox.SendMessage(ctx, connect.NewRequest(
			&userv1.SendMessageRequest{
				Recipient: recipient,
				Payload:   inboxDocument(uuid, "Feed message"),
			}))
		test.Mustf(t, err, "send %s to %s", uuid, recipient)

		return res.Msg.Id
	}

	setRead := func(t *testing.T, id int64, isRead bool) {
		t.Helper()

		_, err := eu.Inbox.SetReadState(readerCtx, connect.NewRequest(
			&userv1.SetReadStateRequest{Id: id, IsRead: isRead}))
		test.Mustf(t, err, "set %d read %v", id, isRead)
	}

	hide := func(t *testing.T, id int64) {
		t.Helper()

		_, err := eu.Inbox.HideMessage(readerCtx, connect.NewRequest(
			&userv1.HideMessageRequest{Id: id}))
		test.Mustf(t, err, "hide %d", id)
	}

	stream := openStream(readerCtx, t, eu, &userv1.StreamRequest{})

	var directID, deskID int64

	t.Run("send to a user", func(t *testing.T) {
		time.Sleep(50 * time.Millisecond)

		directID = send(t, senderCtx, reader, directUUID)

		live := stream.row(t)
		expectRow(t, live, reader, internal.InboxEventKindReceived,
			directID, directUUID, sender)

		listed := expectOne(t, "the direct message")
		expectRow(t, listed, reader, internal.InboxEventKindReceived,
			directID, directUUID, sender)
		test.Equalf(t, live.EventUuid, listed.EventUuid,
			"the stream and the list carry the same row")

		// The meta id is what the client gets the message by.
		id, err := strconv.ParseInt(listed.Meta[internal.InboxEventMetaID], 10, 64)
		test.Mustf(t, err, "parse the meta id")

		got, err := eu.Inbox.GetMessage(readerCtx, connect.NewRequest(
			&userv1.GetMessageRequest{Id: id}))
		test.Mustf(t, err, "get the message by the row's meta id")
		test.Equalf(t, directUUID, got.Msg.Message.Payload.Uuid,
			"the meta id names the message")

		send(t, senderCtx, reader, directUUID)
		expectNone(t, "a retried send")
		stream.quiet(t)
	})

	t.Run("send to a unit", func(t *testing.T) {
		deskID = send(t, senderCtx, desk, deskUUID)

		live := stream.row(t)
		expectRow(t, live, desk, internal.InboxEventKindReceived,
			deskID, deskUUID, sender)

		expectRow(t, expectOne(t, "the unit message"), desk,
			internal.InboxEventKindReceived, deskID, deskUUID, sender)
	})

	t.Run("read state", func(t *testing.T) {
		setRead(t, directID, true)
		expectRow(t, expectOne(t, "the first read"), reader,
			internal.InboxEventKindRead, directID, directUUID, reader)

		setRead(t, directID, true)
		expectNone(t, "read again")

		setRead(t, directID, false)
		expectRow(t, expectOne(t, "unread"), reader,
			internal.InboxEventKindUnread, directID, directUUID, reader)

		setRead(t, directID, false)
		expectNone(t, "unread again")

		// Absent state is unread already.
		setRead(t, deskID, false)
		expectNone(t, "unread on a message never touched")
	})

	t.Run("hide", func(t *testing.T) {
		hide(t, deskID)
		expectRow(t, expectOne(t, "the hide"), reader,
			internal.InboxEventKindHidden, deskID, deskUUID, reader)

		hide(t, deskID)
		expectNone(t, "hidden again")
	})

	t.Run("two messages for one document", func(t *testing.T) {
		toDesk := send(t, senderCtx, desk, sharedUUID)
		toReader := send(t, senderCtx, reader, sharedUUID)

		rows := fresh(t)
		test.Equalf(t, 2, len(rows), "one received row per recipient")

		slices.SortFunc(rows, func(a, b *userv1.Notification) int {
			return strings.Compare(a.Key, b.Key)
		})
		expectRow(t, rows[0], desk, internal.InboxEventKindReceived,
			toDesk, sharedUUID, sender)
		expectRow(t, rows[1], reader, internal.InboxEventKindReceived,
			toReader, sharedUUID, sender)

		// Each message has its own read state, so each read is a row
		// of its own.
		setRead(t, toReader, true)
		expectRow(t, expectOne(t, "read of the reader's message"), reader,
			internal.InboxEventKindRead, toReader, sharedUUID, reader)

		setRead(t, toDesk, true)
		expectRow(t, expectOne(t, "read of the unit's message"), reader,
			internal.InboxEventKindRead, toDesk, sharedUUID, reader)

		hide(t, toReader)
		expectRow(t, expectOne(t, "hide of the reader's message"), reader,
			internal.InboxEventKindHidden, toReader, sharedUUID, reader)
	})

	t.Run("the sender reads their own send", func(t *testing.T) {
		rows, err := eu.Store.ListNotificationsAfterID(
			ctx, sender, 0, time.Time{}, 10)
		test.Mustf(t, err, "list the sender's rows")
		test.Equalf(t, 0, len(rows), "nothing under the sender yet")

		send(t, senderCtx, sender, directUUID)

		rows, err = eu.Store.ListNotificationsAfterID(
			ctx, sender, 0, time.Time{}, 10)
		test.Mustf(t, err, "list the sender's rows")
		test.Equalf(t, 1, len(rows), "a send to oneself is a row")
		test.Equalf(t, sender, rows[0].Actor, "the sender is the actor")
	})

	// Received: direct, desk, the shared document twice and the self send.
	// State: read, unread, hide, the two shared reads and the shared hide.
	counted := testutil.ToFloat64(eu.Metrics.NotificationsWritten.WithLabelValues(
		string(internal.NotificationFamilyInbox)))
	test.Equalf(t, float64(11), counted, "inbox rows counted as written")
}
