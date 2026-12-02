package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ttab/elephant-api/user"
	"github.com/ttab/elephantine/rpc"
)

// MessagesStore is the storage the Messages handlers need.
type MessagesStore interface {
	OnMessageUpdate(
		ctx context.Context, ch chan MessageEvent,
		recipient string, afterID int64,
	)
	GetLatestMessageID(
		ctx context.Context, recipient string,
	) (int64, error)
	ListMessagesAfterID(
		ctx context.Context, recipient string,
		afterID int64, size int64,
	) ([]Message, error)
	InsertMessage(
		ctx context.Context, message Message,
	) error
}

// MessagesService implements the system message RPCs of the Messages
// service, PushMessage and PollMessages. The inbox is InboxService.
type MessagesService struct {
	store MessagesStore
}

func NewMessagesService(store MessagesStore) *MessagesService {
	return &MessagesService{
		store: store,
	}
}

// Interface guard.
var _ user.Messages = &MessagesService{}

// PushMessage implements user.Messages.
func (s *MessagesService) PushMessage(
	ctx context.Context, req *user.PushMessageRequest,
) (*user.PushMessageResponse, error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	if req.Recipient == "" {
		return nil, rpc.RequiredArgument("recipient")
	}

	if req.Payload == nil {
		return nil, rpc.RequiredArgument("payload")
	}

	var docUUID *uuid.UUID

	if req.DocUuid != "" {
		parsed, err := uuid.Parse(req.DocUuid)
		if err != nil {
			return nil, rpc.InvalidArgument(
				"doc_uuid", err.Error())
		}

		docUUID = &parsed
	}

	payload, err := json.Marshal(req.Payload)
	if err != nil {
		return nil, rpc.Internalf("marshal message payload: %w", err)
	}

	err = s.store.InsertMessage(ctx, Message{
		Recipient: req.Recipient,
		Type:      req.Type,
		Created:   time.Now(),
		CreatedBy: auth.Claims.Subject,
		DocUUID:   docUUID,
		DocType:   req.DocType,
		Payload:   payload,
	})
	if err != nil {
		return nil, rpc.Internalf(
			"push message: %w", err)
	}

	return &user.PushMessageResponse{}, nil
}

// PollMessages implements user.Messages.
func (s *MessagesService) PollMessages(
	ctx context.Context, req *user.PollMessagesRequest,
) (*user.PollMessagesResponse, error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	// Start listening for new messages.
	notifications := make(chan MessageEvent, 1)

	go s.store.OnMessageUpdate(
		ctx, notifications, auth.Claims.Subject, req.AfterId,
	)

	limit := int64(10)

	if req.AfterId == -1 {
		latestID, err := s.store.GetLatestMessageID(ctx, auth.Claims.Subject)
		if err != nil {
			return nil, rpc.Internalf(
				"get latest message id: %w", err)
		}

		req.AfterId = latestID
	}

	listMessages := func() ([]*user.Message, error) {
		msgs, err := s.store.ListMessagesAfterID(
			ctx, auth.Claims.Subject, req.AfterId, limit,
		)
		if err != nil {
			return nil, fmt.Errorf("after id %d: %w", req.AfterId, err)
		}

		var res []*user.Message

		for i := range msgs {
			docUUID := ""
			if msgs[i].DocUUID != nil {
				docUUID = msgs[i].DocUUID.String()
			}

			var payload map[string]string

			err = json.Unmarshal(msgs[i].Payload, &payload)
			if err != nil {
				return nil, fmt.Errorf("unmarshal payload: %w", err)
			}

			res = append(res, &user.Message{
				Recipient: msgs[i].Recipient,
				Id:        msgs[i].ID,
				Type:      msgs[i].Type,
				Created:   msgs[i].Created.Format(time.RFC3339),
				CreatedBy: msgs[i].CreatedBy,
				DocUuid:   docUUID,
				DocType:   msgs[i].DocType,
				Payload:   payload,
			})
		}

		return res, nil
	}

	// Check if there are already any messages available.
	msgs, err := listMessages()
	if err != nil {
		return nil, rpc.Internalf(
			"list messages: %w", err)
	}

	if len(msgs) > 0 {
		return &user.PollMessagesResponse{
			LastId:   msgs[len(msgs)-1].Id,
			Messages: msgs,
		}, nil
	}

	select {
	case <-notifications:
	case <-time.After(30 * time.Second):
	case <-ctx.Done():
		return nil, waitEndedError(ctx)
	}

	msgs, err = listMessages()
	if err != nil {
		return nil, rpc.Internalf(
			"list messages: %w", err)
	}

	lastID := req.AfterId
	if len(msgs) > 0 {
		lastID = msgs[len(msgs)-1].Id
	}

	return &user.PollMessagesResponse{
		LastId:   lastID,
		Messages: msgs,
	}, nil
}
