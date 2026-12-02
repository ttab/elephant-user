package internal_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/user"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/test"
)

// inboxDocument is an inbox message payload with the given uuid and title.
func inboxDocument(uuid string, title string) *newsdoc.Document {
	return &newsdoc.Document{
		Uuid:  uuid,
		Type:  "core/inbox-message",
		Uri:   "core://inbox-message/" + uuid,
		Title: title,
	}
}

// TestInboxService pins the wire shape of the inbox listing: messages sent
// to the caller, newest first, with the caller's read state, paged by id,
// and without what the caller hid.
func TestInboxService(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"
	testData := filepath.Join("..", "testdata")

	eu := startElephantUser(t)

	authCtx := bearerContext(t.Context(), eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "user",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "tester",
		},
		Org:   "core://org/test",
		Units: []string{"core://unit/test"},
	}))

	const (
		first  = "3b482036-39fb-584d-8477-111111111111"
		second = "3b482036-39fb-584d-8477-222222222222"
		third  = "3b482036-39fb-584d-8477-333333333333"
	)

	withBody := inboxDocument(first, "Inbox Message 1")
	withBody.Content = []*newsdoc.Block{
		{
			Type: "core/text",
			Data: map[string]string{
				"text": "Inbox Message Body",
			},
		},
	}

	for _, doc := range []*newsdoc.Document{
		withBody,
		inboxDocument(second, "Inbox Message 2"),
		inboxDocument(third, "Inbox Message 3"),
	} {
		res, err := eu.Inbox.SendMessage(authCtx, connect.NewRequest(
			&userv1.SendMessageRequest{
				Recipient: "core://user/tester",
				Payload:   doc,
			}))
		test.Mustf(t, err, "send inbox message %s", doc.Uuid)
		test.Equalf(t, doc.Uuid, res.Msg.Uuid, "the send answers the message uuid")
	}

	_, err := eu.Inbox.SetReadState(authCtx, connect.NewRequest(
		&userv1.SetReadStateRequest{
			Uuid:   first,
			IsRead: true,
		}))
	test.Mustf(t, err, "mark inbox message as read")

	list := func(beforeID int64) *userv1.ListMessagesResponse {
		t.Helper()

		res, err := eu.Inbox.ListMessages(authCtx, connect.NewRequest(
			&userv1.ListMessagesRequest{BeforeId: beforeID}))
		test.Mustf(t, err, "list inbox messages before %d", beforeID)

		return res.Msg
	}

	test.MessageAgainstGolden(t, regenerate, list(0),
		filepath.Join(testData, "list_inbox_messages_1.json"), test.IgnoreTimestamps{})

	test.MessageAgainstGolden(t, regenerate, list(3),
		filepath.Join(testData, "list_inbox_messages_2.json"), test.IgnoreTimestamps{})

	_, err = eu.Inbox.HideMessage(authCtx, connect.NewRequest(
		&userv1.HideMessageRequest{Uuid: first}))
	test.Mustf(t, err, "hide inbox message")

	test.MessageAgainstGolden(t, regenerate, list(0),
		filepath.Join(testData, "list_inbox_messages_3.json"), test.IgnoreTimestamps{})
}

// TestInboxBroadcast covers the shared-row inbox: a message addressed to a
// unit or an org is one row read by every member under their own read
// state, a reader's list spans their sub, org and units in one id order, a
// retried send is answered with the existing message, messages are
// addressed by uuid, and the scope rules for group recipients mirror
// shared settings documents.
func TestInboxBroadcast(t *testing.T) {
	eu := startElephantUser(t)
	ctx := t.Context()

	const (
		desk  = "core://unit/desk"
		acme  = "core://org/acme"
		other = "core://unit/other"

		deskUUID   = "3b482036-39fb-584d-8477-000000000001"
		orgUUID    = "3b482036-39fb-584d-8477-000000000002"
		directUUID = "3b482036-39fb-584d-8477-000000000003"
		sharedUUID = "3b482036-39fb-584d-8477-000000000004"
	)

	claims := func(subject, scope, org string, units ...string) elephantine.JWTClaims {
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

	memberA := bearerContext(ctx, eu.AccessToken(t,
		claims("member-a", "user", acme, desk)))
	memberB := bearerContext(ctx, eu.AccessToken(t,
		claims("member-b", "user", acme, desk)))
	deskAdmin := bearerContext(ctx, eu.AccessToken(t,
		claims("desk-admin", "user doc_admin", acme, desk)))
	outsider := bearerContext(ctx, eu.AccessToken(t,
		claims("outsider", "user", "core://org/elsewhere", other)))
	otherAdmin := bearerContext(ctx, eu.AccessToken(t,
		claims("other-admin", "user doc_admin", "core://org/elsewhere", other)))

	send := func(
		ctx context.Context, recipient, uuid, title string,
	) (*userv1.SendMessageResponse, error) {
		res, err := eu.Inbox.SendMessage(ctx, connect.NewRequest(
			&userv1.SendMessageRequest{
				Recipient: recipient,
				Payload:   inboxDocument(uuid, title),
			}))
		if err != nil {
			return nil, err //nolint:wrapcheck
		}

		return res.Msg, nil
	}

	listPage := func(ctx context.Context, beforeID, size int64) []*userv1.InboxMessage {
		t.Helper()

		res, err := eu.Inbox.ListMessages(ctx, connect.NewRequest(
			&userv1.ListMessagesRequest{
				BeforeId: beforeID,
				Size:     size,
			}))
		test.Mustf(t, err, "list inbox messages")

		return res.Msg.Messages
	}

	list := func(ctx context.Context) []*userv1.InboxMessage {
		t.Helper()

		return listPage(ctx, 0, 0)
	}

	get := func(ctx context.Context, uuid string) (*userv1.InboxMessage, error) {
		res, err := eu.Inbox.GetMessage(ctx, connect.NewRequest(
			&userv1.GetMessageRequest{Uuid: uuid}))
		if err != nil {
			return nil, err //nolint:wrapcheck
		}

		return res.Msg.Message, nil
	}

	setRead := func(ctx context.Context, uuid string, isRead bool) error {
		_, err := eu.Inbox.SetReadState(ctx, connect.NewRequest(
			&userv1.SetReadStateRequest{Uuid: uuid, IsRead: isRead}))

		return err //nolint:wrapcheck
	}

	hide := func(ctx context.Context, uuid string) error {
		_, err := eu.Inbox.HideMessage(ctx, connect.NewRequest(
			&userv1.HideMessageRequest{Uuid: uuid}))

		return err //nolint:wrapcheck
	}

	ids := func(msgs []*userv1.InboxMessage) []int64 {
		out := make([]int64, len(msgs))
		for i, m := range msgs {
			out[i] = m.Id
		}

		return out
	}

	expectIDs := func(want []int64, got []int64, msg string) {
		t.Helper()

		if !slices.Equal(want, got) {
			t.Fatalf("%s: got %v, want %v", msg, got, want)
		}
	}

	// Group recipients follow the shared-write rule: doc_admin plus
	// membership. A plain member and an admin of another unit are both
	// refused.
	_, err := send(memberA, desk, deskUUID, "Desk notice")
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = send(otherAdmin, desk, deskUUID, "Desk notice")
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	deskMsg, err := send(deskAdmin, desk, deskUUID, "Desk notice")
	test.Mustf(t, err, "send to the unit")
	test.Equalf(t, deskUUID, deskMsg.Uuid, "the send answers the message uuid")

	orgMsg, err := send(deskAdmin, acme, orgUUID, "Org notice")
	test.Mustf(t, err, "send to the org")

	// A user recipient needs only the user scope.
	directMsg, err := send(memberA, "core://user/member-b", directUUID, "Hello B")
	test.Mustf(t, err, "send a direct message")

	expectIDs([]int64{1, 2, 3}, []int64{deskMsg.Id, orgMsg.Id, directMsg.Id},
		"ids come from one commit-ordered counter across recipients")

	// A retried send is answered with the existing message; the same uuid
	// with a different payload is a conflict.
	again, err := send(deskAdmin, desk, deskUUID, "Desk notice")
	test.Mustf(t, err, "retry the unit send")
	test.Equalf(t, deskMsg.Id, again.Id, "retry answers with the existing id")
	test.Equalf(t, deskUUID, again.Uuid, "retry answers with the uuid")

	_, err = send(deskAdmin, desk, deskUUID, "Desk notice, edited")
	test.IsRPCError(t, err, connect.CodeAlreadyExists)

	// Each reader sees what is addressed to their sub, org or units.
	expectIDs([]int64{3, 2, 1}, ids(list(memberB)), "member B sees the direct, org and unit messages, newest first")
	expectIDs([]int64{2, 1}, ids(list(memberA)), "member A sees the org and unit messages")
	expectIDs([]int64{}, ids(list(outsider)), "an outsider sees nothing")

	for _, m := range list(memberB) {
		test.Equalf(t, false, m.IsRead, "message %d starts unread", m.Id)
	}

	test.Equalf(t, desk, list(memberB)[2].Recipient,
		"a message names the recipient it was addressed to")

	// A message is read by uuid among the caller's owners; anyone else's
	// is not found, as is a uuid that was never sent.
	got, err := get(memberB, directUUID)
	test.Mustf(t, err, "get the direct message as B")
	test.Equalf(t, directMsg.Id, got.Id, "get answers the message")
	test.Equalf(t, "Hello B", got.Payload.Title, "get answers the payload")
	test.Equalf(t, "core://user/member-a", got.CreatedBy, "the sender is the caller's sub")

	_, err = get(memberA, directUUID)
	test.IsRPCError(t, err, connect.CodeNotFound)

	_, err = get(outsider, deskUUID)
	test.IsRPCError(t, err, connect.CodeNotFound)

	_, err = get(memberB, "3b482036-39fb-584d-8477-00000000ffff")
	test.IsRPCError(t, err, connect.CodeNotFound)

	// Read state is per reader: B marking the unit message read does not
	// touch A's view of the same row.
	err = setRead(memberB, deskUUID, true)
	test.Mustf(t, err, "mark the unit message read as B")

	got, err = get(memberB, deskUUID)
	test.Mustf(t, err, "get the unit message as B")
	test.Equalf(t, true, got.IsRead, "B sees the unit message as read")
	test.Equalf(t, true, list(memberB)[2].IsRead, "B's list has it read")

	got, err = get(memberA, deskUUID)
	test.Mustf(t, err, "get the unit message as A")
	test.Equalf(t, false, got.IsRead, "A still sees it unread")

	err = setRead(memberB, deskUUID, false)
	test.Mustf(t, err, "mark the unit message unread as B")

	got, err = get(memberB, deskUUID)
	test.Mustf(t, err, "get the unit message as B again")
	test.Equalf(t, false, got.IsRead, "B sees the unit message unread again")

	// Hide is for the caller only, and a hidden message cannot be got.
	err = hide(memberB, orgUUID)
	test.Mustf(t, err, "hide the org message as B")

	expectIDs([]int64{3, 1}, ids(list(memberB)), "B no longer sees the org message")
	expectIDs([]int64{2, 1}, ids(list(memberA)), "A still does")

	_, err = get(memberB, orgUUID)
	test.IsRPCError(t, err, connect.CodeNotFound)

	_, err = get(memberA, orgUUID)
	test.Mustf(t, err, "A can still get the org message")

	// A message outside the caller's owners is not found, whatever it is.
	err = setRead(outsider, deskUUID, true)
	test.IsRPCError(t, err, connect.CodeNotFound)

	err = hide(outsider, deskUUID)
	test.IsRPCError(t, err, connect.CodeNotFound)

	// The payload's uri is core://inbox-message/<uuid>, one segment.
	for _, uri := range []string{
		"message://inbox/" + deskUUID,
		"core://inbox-message/desk/" + deskUUID,
	} {
		doc := inboxDocument("3b482036-39fb-584d-8477-0000000000ee", "Bad uri")
		doc.Uri = uri

		_, err = eu.Inbox.SendMessage(memberA, connect.NewRequest(
			&userv1.SendMessageRequest{
				Recipient: "core://user/member-b",
				Payload:   doc,
			}))
		test.IsRPCError(t, err, connect.CodeInvalidArgument)
	}

	// Handles are uuids, named by field when missing or malformed.
	_, err = get(memberB, "")
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	err = setRead(memberB, "not-a-uuid", true)
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	err = hide(memberB, "not-a-uuid")
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	// One uuid sent to two of B's owners is two messages, and one state
	// change applies to both.
	toUnit, err := send(deskAdmin, desk, sharedUUID, "Shared notice")
	test.Mustf(t, err, "send the shared uuid to the unit")

	toUser, err := send(memberA, "core://user/member-b", sharedUUID, "Shared notice")
	test.Mustf(t, err, "send the shared uuid to B")

	expectIDs([]int64{toUser.Id, toUnit.Id, 3, 1}, ids(list(memberB)),
		"B sees the uuid once per recipient")

	got, err = get(memberB, sharedUUID)
	test.Mustf(t, err, "get the shared uuid as B")
	test.Equalf(t, toUser.Id, got.Id, "get answers the newest of the two")

	err = setRead(memberB, sharedUUID, true)
	test.Mustf(t, err, "mark the shared uuid read as B")

	for _, m := range list(memberB)[:2] {
		test.Equalf(t, true, m.IsRead, "message %d is read", m.Id)
	}

	got, err = get(memberA, sharedUUID)
	test.Mustf(t, err, "get the shared uuid as A")
	test.Equalf(t, false, got.IsRead, "A's state for the unit copy is untouched")

	err = hide(memberB, sharedUUID)
	test.Mustf(t, err, "hide the shared uuid as B")

	expectIDs([]int64{3, 1}, ids(list(memberB)), "both copies are hidden for B")
	expectIDs([]int64{toUnit.Id, 2, 1}, ids(list(memberA)), "A still sees the unit copy")

	// The list pages by id; the size is clamped rather than refused.
	expectIDs([]int64{toUnit.Id}, ids(listPage(memberA, 0, 1)), "size limits the list")
	expectIDs([]int64{2}, ids(listPage(memberA, toUnit.Id, 1)), "before_id pages")
	expectIDs([]int64{1}, ids(listPage(memberA, 2, 1)), "the last page")
	expectIDs([]int64{}, ids(listPage(memberA, 1, 1)), "past the end")
	expectIDs([]int64{toUnit.Id, 2, 1}, ids(listPage(memberA, 0, 500)),
		"an oversized size is clamped, not refused")

	// PollEventLog takes the same size argument.
	for _, key := range []string{"one", "two"} {
		_, err = eu.Settings.UpdateDocument(memberA, &user.UpdateDocumentRequest{
			Application:   "se.ecms.local.test.inbox",
			Type:          "core/view-setting",
			Key:           key,
			SchemaVersion: "v1.0.0",
			Payload: &newsdoc.Document{
				Type:  "core/view-setting",
				Title: key,
			},
		})
		test.Mustf(t, err, "write settings document %q", key)
	}

	events, err := eu.Settings.PollEventLog(memberA, &user.PollEventLogRequest{
		AfterId: 0,
		Size:    1,
	})
	test.Mustf(t, err, "poll the eventlog with size 1")
	test.Equalf(t, 1, len(events.Entries), "size limits the eventlog poll")
}
