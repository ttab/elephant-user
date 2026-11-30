package internal_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephant-api/elephant/user/v1/userv1connect"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/user"
	"github.com/ttab/elephant-api/user/userconnect"
	"github.com/ttab/elephant-user/internal"
	"github.com/ttab/elephant-user/schema"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/elephantine/test"
	"github.com/ttab/eltest"
	"github.com/twitchtv/twirp"
)

func TestService(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"

	testData := filepath.Join("..", "testdata")

	eu := startElephantUser(t)

	subjectClaim := "tester"
	recipient := "core://user/" + subjectClaim
	orgTest := "core://org/test"

	userToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "user",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: subjectClaim,
		},
		Org:   orgTest,
		Units: []string{"core://unit/test"},
	})

	ctx := t.Context()

	authCtx := bearerContext(ctx, userToken)

	wg := sync.WaitGroup{}

	// Inbox messages

	wg.Go(func() {
		polledInboxMessages1, err := eu.Messages.PollInboxMessages(authCtx, &user.PollInboxMessagesRequest{})
		test.Mustf(t, err, "poll inbox messages")

		test.MessageAgainstGolden(t, regenerate, polledInboxMessages1,
			filepath.Join(testData, "poll_inbox_messages_1.json"), test.IgnoreTimestamps{})
	})

	time.Sleep(50 * time.Millisecond) // Let the polling listeners to be registered before triggering.

	_, err := eu.Messages.PushInboxMessage(authCtx, &user.PushInboxMessageRequest{
		Recipient: recipient,
		Payload: &newsdoc.Document{
			Uuid:  "3b482036-39fb-584d-8477-111111111111",
			Type:  "core/inbox-message",
			Uri:   "message://inbox/1",
			Title: "Inbox Message 1",
			Content: []*newsdoc.Block{
				{
					Type: "core/text",
					Data: map[string]string{
						"text": "Inbox Message Body",
					},
				},
			},
		},
	})
	test.Mustf(t, err, "push inbox message")

	time.Sleep(50 * time.Millisecond) // Prevent subsequent writes from being included in the poll response.

	_, err = eu.Messages.PushInboxMessage(authCtx, &user.PushInboxMessageRequest{
		Recipient: recipient,
		Payload: &newsdoc.Document{
			Uuid:  "3b482036-39fb-584d-8477-222222222222",
			Type:  "core/inbox-message",
			Uri:   "message://inbox/2",
			Title: "Inbox Message 2",
		},
	})
	test.Mustf(t, err, "push inbox message")

	_, err = eu.Messages.PushInboxMessage(authCtx, &user.PushInboxMessageRequest{
		Recipient: recipient,
		Payload: &newsdoc.Document{
			Uuid:  "3b482036-39fb-584d-8477-333333333333",
			Type:  "core/inbox-message",
			Uri:   "message://inbox/3",
			Title: "Inbox Message 3",
		},
	})
	test.Mustf(t, err, "push inbox message")

	_, err = eu.Messages.UpdateInboxMessage(authCtx, &user.UpdateInboxMessageRequest{
		Id:     1,
		IsRead: true,
	})
	test.Mustf(t, err, "mark inbox message as read")

	listedInboxMessages1, err := eu.Messages.ListInboxMessages(authCtx, &user.ListInboxMessagesRequest{})
	test.Mustf(t, err, "list inbox messages")
	test.MessageAgainstGolden(t, regenerate, listedInboxMessages1,
		filepath.Join(testData, "list_inbox_messages_1.json"), test.IgnoreTimestamps{})

	listedInboxMessages2, err := eu.Messages.ListInboxMessages(authCtx, &user.ListInboxMessagesRequest{
		BeforeId: 3,
	})
	test.Mustf(t, err, "list inbox messages before id")
	test.MessageAgainstGolden(t, regenerate, listedInboxMessages2,
		filepath.Join(testData, "list_inbox_messages_2.json"), test.IgnoreTimestamps{})

	_, err = eu.Messages.DeleteInboxMessage(authCtx, &user.DeleteInboxMessageRequest{
		Id: 1,
	})
	test.Mustf(t, err, "delete inbox message")

	listedInboxMessages3, err := eu.Messages.ListInboxMessages(authCtx, &user.ListInboxMessagesRequest{})
	test.Mustf(t, err, "list inbox messages after deletion")
	test.MessageAgainstGolden(t, regenerate, listedInboxMessages3,
		filepath.Join(testData, "list_inbox_messages_3.json"), test.IgnoreTimestamps{})

	// Messages

	wg.Go(func() {
		polledMessages1, err := eu.Messages.PollMessages(authCtx, &user.PollMessagesRequest{})
		test.Mustf(t, err, "poll messages")

		test.MessageAgainstGolden(t, regenerate, polledMessages1,
			filepath.Join(testData, "poll_messages_1.json"), test.IgnoreTimestamps{})
	})

	time.Sleep(50 * time.Millisecond) // Let the polling listeners to be registered before triggering.

	_, err = eu.Messages.PushMessage(authCtx, &user.PushMessageRequest{
		Recipient: recipient,
		Type:      "validation_error",
		DocUuid:   "f6106dd5-db55-596a-bc26-d7f3bdf783e5",
		DocType:   "core/article",
		Payload: map[string]string{
			"message": "fix document",
		},
	})
	test.Mustf(t, err, "push message")

	// Settings

	docApp := "se.ecms.local.test.assignments"
	docType := "core/view-setting"
	docKey := "current"

	_, err = eu.Settings.UpdateDocument(authCtx, &user.UpdateDocumentRequest{
		Application:   docApp,
		Type:          docType,
		Key:           docKey,
		SchemaVersion: "v1.0.0",
		Payload: &newsdoc.Document{
			Type:  docType,
			Title: "Assignments",
			Meta: []*newsdoc.Block{
				{
					Role:  "filter",
					Type:  "assignment-type",
					Value: "picture",
				},
				{
					Role:  "sortorder",
					Value: "created",
					Data: map[string]string{
						"order": "desc",
					},
				},
			},
		},
	})
	test.Mustf(t, err, "update document")

	getDocument1, err := eu.Settings.GetDocument(authCtx, &user.GetDocumentRequest{
		Application: docApp,
		Type:        docType,
		Key:         docKey,
	})
	test.Mustf(t, err, "get document")

	test.MessageAgainstGolden(t, regenerate, getDocument1,
		filepath.Join(testData, "get_document_1.json"), test.IgnoreTimestamps{})

	listDocuments1, err := eu.Settings.ListDocuments(authCtx, &user.ListDocumentsRequest{
		Application: docApp,
	})
	test.Mustf(t, err, "list documents")

	test.MessageAgainstGolden(t, regenerate, listDocuments1,
		filepath.Join(testData, "list_documents_1.json"), test.IgnoreTimestamps{})

	// Properties

	propApp := "se.ecms.local.test.preferences"

	_, err = eu.Settings.SetProperties(authCtx, &user.SetPropertiesRequest{
		Properties: []*user.PropertyUpdate{
			{Application: propApp, Key: "prop1", Value: "val1"},
			{Application: propApp, Key: "prop2", Value: "val2"},
		},
	})
	test.Mustf(t, err, "set properties")

	getProperties1, err := eu.Settings.GetProperties(authCtx, &user.GetPropertiesRequest{
		Application: propApp,
		Keys:        []string{"prop1", "prop2"},
	})
	test.Mustf(t, err, "get properties")

	test.MessageAgainstGolden(t, regenerate, getProperties1,
		filepath.Join(testData, "get_properties_1.json"), test.IgnoreTimestamps{})

	_, err = eu.Settings.DeleteProperties(authCtx, &user.DeletePropertiesRequest{
		Properties: []*user.PropertyDelete{
			{Application: propApp, Key: "prop1"},
		},
	})
	test.Mustf(t, err, "delete properties")

	getProperties2, err := eu.Settings.GetProperties(authCtx, &user.GetPropertiesRequest{
		Application: propApp,
		Keys:        []string{"prop1", "prop2"},
	})
	test.Mustf(t, err, "get properties after deletion")

	test.MessageAgainstGolden(t, regenerate, getProperties2,
		filepath.Join(testData, "get_properties_2.json"), test.IgnoreTimestamps{})

	// Event log

	polledEventLog1, err := eu.Settings.PollEventLog(authCtx, &user.PollEventLogRequest{})
	test.Mustf(t, err, "poll event log")

	test.MessageAgainstGolden(t, regenerate, polledEventLog1,
		filepath.Join(testData, "poll_event_log_1.json"), test.IgnoreTimestamps{})

	wg.Go(func() {
		polledEventLog2, err := eu.Settings.PollEventLog(authCtx, &user.PollEventLogRequest{AfterId: -1})
		test.Mustf(t, err, "poll event log for document deletion")

		test.MessageAgainstGolden(t, regenerate, polledEventLog2,
			filepath.Join(testData, "poll_event_log_2.json"), test.IgnoreTimestamps{})
	})

	time.Sleep(50 * time.Millisecond) // Let the polling listeners to be registered before triggering.

	_, err = eu.Settings.DeleteDocument(authCtx, &user.DeleteDocumentRequest{
		Application: docApp,
		Type:        docType,
		Key:         docKey,
	})
	test.Mustf(t, err, "delete document")

	time.Sleep(50 * time.Millisecond) // Prevent subsequent writes from being included in the poll response.

	// Admin and shared access

	adminToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "user doc_admin",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "admin-tester",
		},
		Units: []string{"core://unit/test"},
		Org:   orgTest,
	})

	adminAuthCtx := bearerContext(ctx, adminToken)

	otherUserToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "user",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "other-user",
		},
		Org: "core://org/other",
	})

	otherUserAuthCtx := bearerContext(ctx, otherUserToken)

	_, err = eu.Settings.UpdateDocument(authCtx, &user.UpdateDocumentRequest{
		Owner:         orgTest,
		Application:   docApp,
		Type:          docType,
		Key:           docKey,
		SchemaVersion: "v1.0.0",
		Payload:       &newsdoc.Document{Type: docType, Title: "Org wide access"},
	})
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Settings.UpdateDocument(adminAuthCtx, &user.UpdateDocumentRequest{
		Owner:         orgTest,
		Application:   docApp,
		Type:          docType,
		Key:           docKey,
		SchemaVersion: "v1.0.0",
		Payload:       &newsdoc.Document{Type: docType, Title: "Org wide access"},
	})
	test.Mustf(t, err, "create shared document as admin")

	_, err = eu.Settings.GetDocument(authCtx, &user.GetDocumentRequest{
		Owner:       orgTest,
		Application: docApp,
		Type:        docType,
		Key:         docKey,
	})
	test.Mustf(t, err, "get shared document as non-admin")

	// List documents as non-admin should include shared doc.
	listDocuments2, err := eu.Settings.ListDocuments(authCtx, &user.ListDocumentsRequest{
		Application: docApp,
	})
	test.Mustf(t, err, "list documents as non-admin")

	test.MessageAgainstGolden(t, regenerate, listDocuments2,
		filepath.Join(testData, "list_documents_2.json"), test.IgnoreTimestamps{})

	_, err = eu.Settings.GetDocument(otherUserAuthCtx, &user.GetDocumentRequest{
		Owner:       orgTest,
		Application: docApp,
		Type:        docType,
		Key:         docKey,
	})
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Settings.UpdateDocument(adminAuthCtx, &user.UpdateDocumentRequest{
		Owner:         "core://unit/other",
		Application:   docApp,
		Type:          docType,
		Key:           docKey,
		SchemaVersion: "v1.0.0",
		Payload:       &newsdoc.Document{Type: docType, Title: "Unit wide access"},
	})
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	// Event log for shared documents

	wg.Go(func() {
		polledEventLog3, err := eu.Settings.PollEventLog(authCtx, &user.PollEventLogRequest{AfterId: -1})
		test.Mustf(t, err, "poll event log for shared document update")

		test.MessageAgainstGolden(t, regenerate, polledEventLog3,
			filepath.Join(testData, "poll_event_log_3.json"), test.IgnoreTimestamps{})
	})

	time.Sleep(50 * time.Millisecond) // Let the polling listeners to be registered before triggering.

	_, err = eu.Settings.UpdateDocument(adminAuthCtx, &user.UpdateDocumentRequest{
		Owner:         orgTest,
		Application:   docApp,
		Type:          docType,
		Key:           docKey,
		SchemaVersion: "v1.0.0",
		Payload: &newsdoc.Document{
			Type: docType, Title: "Event Log Trigger Doc",
		},
	})
	test.Mustf(t, err, "update shared document as admin")

	wg.Wait()
}

type TestElephantUser struct {
	JWTKey        *ecdsa.PrivateKey
	Messages      user.Messages
	Settings      user.Settings
	Configuration user.Configuration
	Comments      user.Comments
	// Notifications is a Connect client whatever the stack: the service
	// has no Twirp mount.
	Notifications userv1connect.NotificationsServiceClient
	// Repository is the stand-in for elephant-repository that answers
	// the comments service's permission lookups.
	Repository *repositoryStub
	// Stack is the protocol stack the clients were built for. Client
	// and BaseURL are there for tests that need the other stack or a
	// raw HTTP call.
	Stack     rpcStack
	Client    *http.Client
	BaseURL   string
	Store     *internal.PGStore
	Validator *internal.Validator
	Registry  *prometheus.Registry
	Metrics   *internal.Metrics
	// DB is the test database, for tests that hold locks or inspect
	// rows behind the store's back.
	DB *pgxpool.Pool
	// Subscriber is the LISTEN subscriber, for tests that bounce it.
	Subscriber *pg.Subscriber
	// StopApplication cancels the context the application runs with,
	// the way a deploy's SIGTERM ends it: open streams are drained while
	// the test server keeps its connections. The cleanup still waits
	// for the application to stop.
	StopApplication context.CancelFunc
}

// rpcStack is the protocol stack the test clients are built for. Both
// stacks are always mounted; this only decides which client constructors
// the tests get, so the whole suite can be run against either.
type rpcStack string

const (
	stackTwirp   rpcStack = "twirp"
	stackConnect rpcStack = "connect"
)

// stackEnvVar selects the stack the suite runs against.
const stackEnvVar = "TEST_RPC_STACK"

// defaultStack is the stack the suite runs against unless TEST_RPC_STACK
// says otherwise. Twirp is the default because it is the stack in
// production use; the CI test job runs the suite a second time with
// TEST_RPC_STACK=connect.
func defaultStack(t *testing.T) rpcStack {
	t.Helper()

	switch v := os.Getenv(stackEnvVar); v {
	case "", string(stackTwirp):
		return stackTwirp
	case string(stackConnect):
		return stackConnect
	default:
		t.Fatalf("unknown %s value %q, expected %q or %q",
			stackEnvVar, v, stackTwirp, stackConnect)

		return ""
	}
}

// bearerContext attaches the bearer token for whichever stack the client
// uses: the Twirp clients read twirp.WithHTTPRequestHeaders, the Connect
// clients read rpc.WithOutgoingHeaders through the PropagateHeaders
// interceptor.
func bearerContext(ctx context.Context, token string) context.Context {
	h := http.Header{
		"Authorization": []string{"Bearer " + token},
	}

	ctx, _ = twirp.WithHTTPRequestHeaders(ctx, h)

	return rpc.WithOutgoingHeaders(ctx, h)
}

type serviceClients struct {
	Messages      user.Messages
	Settings      user.Settings
	Configuration user.Configuration
	Comments      user.Comments
}

// newClients builds the four service clients for a stack. Both return the
// plain service interfaces, so the tests do not know which one they got.
func newClients(
	stack rpcStack, client *http.Client, baseURL string,
	opts ...connect.ClientOption,
) serviceClients {
	if stack == stackTwirp {
		return serviceClients{
			Messages:      user.NewMessagesProtobufClient(baseURL, client),
			Settings:      user.NewSettingsProtobufClient(baseURL, client),
			Configuration: user.NewConfigurationProtobufClient(baseURL, client),
			Comments:      user.NewCommentsProtobufClient(baseURL, client),
		}
	}

	// The Connect clients read the bearer token that bearerContext puts
	// on the context through the PropagateHeaders interceptor.
	opts = append(opts, connect.WithInterceptors(rpc.PropagateHeaders()))

	return serviceClients{
		Messages: userconnect.NewMessagesServiceClient(
			client, baseURL, opts...),
		Settings: userconnect.NewSettingsServiceClient(
			client, baseURL, opts...),
		Configuration: userconnect.NewConfigurationServiceClient(
			client, baseURL, opts...),
		Comments: userconnect.NewCommentsServiceClient(
			client, baseURL, opts...),
	}
}

func (teu *TestElephantUser) AccessToken(t *testing.T, claims elephantine.JWTClaims) string {
	t.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodES384, claims)

	ss, err := token.SignedString(teu.JWTKey)
	test.Mustf(t, err, "sign JWT token")

	return ss
}

// startElephantUser starts the service against a fresh database. The
// options configure the notifications service, such as a short stream
// keepalive.
func startElephantUser(
	t *testing.T, opts ...internal.NotificationsServiceOption,
) TestElephantUser {
	t.Helper()

	ctx := t.Context()
	logger := slog.New(test.NewLogHandler(t, slog.LevelInfo))

	pgTestInstance := eltest.NewPostgres(t, eltest.Postgres17_6)
	pgEnv := pgTestInstance.Database(t, "elephant-user", schema.Migrations, true)

	dbpool, err := pgxpool.New(ctx, pgEnv.PostgresURI)
	test.Mustf(t, err, "create connection pool")

	t.Cleanup(func() {
		// We don't want to block cleanup waiting for pool.
		go dbpool.Close()
	})

	reg := prometheus.NewRegistry()

	metrics, err := internal.NewMetrics(reg)
	test.Mustf(t, err, "create metrics")

	store := internal.NewPGStore(logger, dbpool, metrics)

	// Seed the embedded schemas before constructing the validator so
	// that its initial load picks them up.
	_, err = store.RegisterConfigGeneration(ctx,
		"embedded schemas", internal.EmbeddedConfigSchemas(), true)
	test.Mustf(t, err, "register embedded schemas")

	validator, err := internal.NewValidator(ctx, logger, store, metrics)
	test.Mustf(t, err, "create validator")

	t.Cleanup(validator.Stop)

	apiServer, client := elephantine.NewTestAPIServer(t, logger)

	jwtKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	test.Mustf(t, err, "create signing key")

	auth := elephantine.NewStaticAuthInfoParser(ctx, jwtKey.PublicKey,
		elephantine.JWTAuthInfoParserOptions{
			Issuer: "test",
		})

	messagesService := internal.NewMessagesService(store, validator)
	settingsService := internal.NewSettingsService(store, validator)
	configurationService := internal.NewConfigurationService(logger, store)

	// Permission answers are not cached for longer than a test needs to
	// change them.
	repository := newRepositoryStub(t)
	documentPermissions := internal.NewRepositoryDocumentPermissions(
		ctx, repository.Client, repository.URL, metrics,
		internal.WithPermissionsCacheTTL(time.Millisecond))

	commentsService := internal.NewCommentsService(
		store, validator, documentPermissions)
	notificationsService := internal.NewNotificationsService(
		logger, store, store.Notifications, documentPermissions, metrics,
		opts...)

	subscriber := store.NewSubscriber(dbpool,
		pg.WithOnReconnect(notificationsService.RereadStreams))

	go func() {
		err := subscriber.Run(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("pg subscriber stopped",
				elephantine.LogKeyError, err)
		}
	}()

	// Run blocks until the test ends, as it does in production: its
	// return would start the stream drain. Its context is the test's
	// unless the test stops the application first.
	appCtx, stopApplication := context.WithCancel(ctx)

	runErr := make(chan error, 1)
	started := make(chan struct{})

	go func() {
		runErr <- internal.Run(appCtx, internal.Parameters{
			Logger:               logger,
			APIServer:            apiServer,
			AuthInfoParser:       auth,
			Registerer:           reg,
			MessagesService:      messagesService,
			SettingsService:      settingsService,
			ConfigurationService: configurationService,
			CommentsService:      commentsService,
			NotificationsService: notificationsService,
			TestServerStarted: func() {
				close(started)
			},
		})
	}()

	// The one place Run is waited for, whether the test stopped the
	// application or the test's context ended.
	t.Cleanup(func() {
		stopApplication()

		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("run application: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the application did not stop")
		}
	})

	stack := defaultStack(t)
	baseURL := "http://" + apiServer.Addr()

	select {
	case <-started:
	case err := <-runErr:
		// Put it back for the cleanup, which waits for Run.
		runErr <- err

		t.Fatalf("the application stopped while starting: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the test server did not start")
	}

	clients := newClients(stack, client, baseURL)

	// The notifications service is Connect only, so its client is the
	// same on both stacks.
	notifications := userv1connect.NewNotificationsServiceClient(
		client, baseURL, connect.WithInterceptors(rpc.PropagateHeaders()))

	return TestElephantUser{
		StopApplication: stopApplication,
		JWTKey:          jwtKey,
		Messages:        clients.Messages,
		Settings:        clients.Settings,
		Configuration:   clients.Configuration,
		Comments:        clients.Comments,
		Notifications:   notifications,
		Repository:      repository,
		Stack:           stack,
		Client:          client,
		BaseURL:         baseURL,
		Store:           store,
		Validator:       validator,
		Registry:        reg,
		Metrics:         metrics,
		DB:              dbpool,
		Subscriber:      subscriber,
	}
}

func TestMain(m *testing.M) {
	exitVal := m.Run()

	err := eltest.PurgeBackingServices()
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"failed to clean up backend services: %v\n", err)
	}

	os.Exit(exitVal)
}
