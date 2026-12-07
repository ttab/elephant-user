package internal_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/user"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/test"
)

const extraSettingsSpec = `{
  "version": 1,
  "name": "test-settings-extra",
  "documents": [
    {
      "name": "Hot reload setting",
      "declares": "test/hot-reload-setting",
      "attributes": {
        "title": {}
      }
    }
  ]
}`

const deprecatedSettingsSpec = `{
  "version": 1,
  "name": "test-settings-deprecated",
  "documents": [
    {
      "name": "Deprecated setting",
      "declares": "test/deprecated-setting",
      "attributes": {
        "title": {
          "deprecated": {
            "label": "test-title",
            "doc": "Stop using titles"
          }
        }
      }
    }
  ]
}`

func TestConfiguration(t *testing.T) {
	regenerate := os.Getenv("REGENERATE") == "true"

	testData := filepath.Join("..", "testdata")

	ignoreTimestamps := test.IgnoreTimestamps{
		Fields: []string{"created", "activated"},
	}

	eu := startElephantUser(t)

	ctx := t.Context()

	adminToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "schema_admin",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "schema-admin",
		},
	})

	readToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "schema_read",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "schema-reader",
		},
	})

	userToken := eu.AccessToken(t, elephantine.JWTClaims{
		Scope: "user",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "test",
			Subject: "tester",
		},
	})

	adminCtx := bearerContext(ctx, adminToken)
	readCtx := bearerContext(ctx, readToken)
	userCtx := bearerContext(ctx, userToken)

	// The seeded generation with the embedded schemas should be active.
	active1, err := eu.Configuration.GetActiveConfigGeneration(readCtx,
		connect.NewRequest(&userv1.GetActiveConfigGenerationRequest{}))
	test.Mustf(t, err, "get active config generation")

	test.MessageAgainstGolden(t, regenerate, active1.Msg,
		filepath.Join(testData, "config_get_active_1.json"), ignoreTimestamps)

	seededID := active1.Msg.Generation.Id

	// Register a second generation that references the stored embedded
	// schemas without specs and adds an extra settings schema.
	register1, err := eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Description: "extra settings schema",
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "se.ecms.user.settings",
					Version: "v1.1.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
				{
					Name:    "se.ecms.user.inbox",
					Version: "v1.0.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_INBOX,
				},
				{
					Name:    "se.ecms.user.comments",
					Version: "v1.0.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS,
				},
				{
					Name:    "test-settings-extra",
					Version: "v1.0.0",
					Spec:    extraSettingsSpec,
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.Mustf(t, err, "register second generation")

	test.MessageAgainstGolden(t, regenerate, register1.Msg,
		filepath.Join(testData, "config_register_1.json"), ignoreTimestamps)

	extraGenID := register1.Msg.Generation.Id

	if register1.Msg.Generation.Active {
		t.Fatal("second generation should not be active on registration")
	}

	// Re-registering the same schema set must return the same
	// generation.
	register2, err := eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Description: "this description is ignored",
			Schemas:     register1.Msg.Generation.Schemas,
		}))
	test.Mustf(t, err, "re-register second generation")

	if register2.Msg.Generation.Id != extraGenID {
		t.Fatalf("re-registration returned generation %d, expected %d",
			register2.Msg.Generation.Id, extraGenID)
	}

	// Registration validation and access control.

	_, err = eu.Configuration.RegisterConfigGeneration(userCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: register1.Msg.Generation.Schemas,
		}))
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Configuration.RegisterConfigGeneration(readCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: register1.Msg.Generation.Schemas,
		}))
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Configuration.GetActiveConfigGeneration(userCtx,
		connect.NewRequest(&userv1.GetActiveConfigGenerationRequest{}))
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "test-editorial",
					Version: "v1.0.0",
					Spec:    extraSettingsSpec,
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_EDITORIAL,
				},
			},
		}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "test-bad-spec",
					Version: "v1.0.0",
					Spec:    `{"version": 1, "nonsense": true}`,
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "se.ecms.user.settings",
					Version: "v1.1.0",
					Spec:    extraSettingsSpec,
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "not-stored",
					Version: "v1.0.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	_, err = eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "se.ecms.user.settings",
					Version: "v1.1.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
				{
					Name:    "se.ecms.user.settings",
					Version: "v1.1.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	// Documents of a type that only the inactive extra generation
	// declares must not validate yet.
	_, err = eu.Settings.UpdateDocument(userCtx, hotReloadDocument())
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	// Activate the extra generation and refresh the validator.
	activate1, err := eu.Configuration.ActivateConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.ActivateConfigGenerationRequest{
			Id: extraGenID,
		}))
	test.Mustf(t, err, "activate second generation")

	test.MessageAgainstGolden(t, regenerate, activate1.Msg,
		filepath.Join(testData, "config_activate_1.json"), ignoreTimestamps)

	_, err = eu.Configuration.ActivateConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.ActivateConfigGenerationRequest{
			Id: 10000,
		}))
	test.IsRPCError(t, err, connect.CodeNotFound)

	err = eu.Validator.RefreshSchemas(ctx)
	test.Mustf(t, err, "refresh schemas")

	_, err = eu.Settings.UpdateDocument(userCtx, hotReloadDocument())
	test.Mustf(t, err, "update document after schema activation")

	// A long-poll for changes to the already known active generation
	// returns unchanged.
	unchanged, err := eu.Configuration.GetActiveConfigGeneration(readCtx,
		connect.NewRequest(&userv1.GetActiveConfigGenerationRequest{
			KnownId:     extraGenID,
			WaitSeconds: 1,
			OnlyChanged: true,
		}))
	test.Mustf(t, err, "long-poll unchanged active generation")

	if !unchanged.Msg.Unchanged {
		t.Fatal("expected unchanged response for known active generation")
	}

	// Listing and paging.

	list1, err := eu.Configuration.ListConfigGenerations(readCtx,
		connect.NewRequest(&userv1.ListConfigGenerationsRequest{}))
	test.Mustf(t, err, "list config generations")

	test.MessageAgainstGolden(t, regenerate, list1.Msg,
		filepath.Join(testData, "config_list_1.json"), ignoreTimestamps)

	page1, err := eu.Configuration.ListConfigGenerations(readCtx,
		connect.NewRequest(&userv1.ListConfigGenerationsRequest{
			PageSize: 1,
		}))
	test.Mustf(t, err, "list config generations with page size")

	if len(page1.Msg.Generations) != 1 ||
		page1.Msg.Generations[0].Id != extraGenID {
		t.Fatalf("expected a single generation %d in the first page",
			extraGenID)
	}

	page2, err := eu.Configuration.ListConfigGenerations(readCtx,
		connect.NewRequest(&userv1.ListConfigGenerationsRequest{
			Before: extraGenID,
		}))
	test.Mustf(t, err, "list config generations before the latest")

	if len(page2.Msg.Generations) != 1 ||
		page2.Msg.Generations[0].Id != seededID {
		t.Fatalf("expected only the seeded generation %d before %d",
			seededID, extraGenID)
	}

	// Schema reads.

	schemaRes, err := eu.Configuration.GetSchema(readCtx,
		connect.NewRequest(&userv1.GetSchemaRequest{
			Name: "se.ecms.user.settings",
		}))
	test.Mustf(t, err, "get active settings schema")

	if schemaRes.Msg.Version != "v1.1.0" ||
		schemaRes.Msg.Usage != userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS {
		t.Fatalf("unexpected version %q or usage %q for settings schema",
			schemaRes.Msg.Version, schemaRes.Msg.Usage)
	}

	commentsSchema, err := eu.Configuration.GetSchema(readCtx,
		connect.NewRequest(&userv1.GetSchemaRequest{
			Name: "se.ecms.user.comments",
		}))
	test.Mustf(t, err, "get active comments schema")

	if commentsSchema.Msg.Version != "v1.0.0" ||
		commentsSchema.Msg.Usage != userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS {
		t.Fatalf("unexpected version %q or usage %q for comments schema",
			commentsSchema.Msg.Version, commentsSchema.Msg.Usage)
	}

	_, err = eu.Configuration.GetSchema(readCtx,
		connect.NewRequest(&userv1.GetSchemaRequest{
			Name: "no-such-schema",
		}))
	test.IsRPCError(t, err, connect.CodeNotFound)

	// Long-poll for generation changes while registering and
	// activating a third generation.

	var (
		wg     sync.WaitGroup
		polled *userv1.GetActiveConfigGenerationResponse
	)

	wg.Go(func() {
		res, err := eu.Configuration.GetActiveConfigGeneration(readCtx,
			connect.NewRequest(&userv1.GetActiveConfigGenerationRequest{
				KnownId:     extraGenID,
				WaitSeconds: 10,
				OnlyChanged: true,
			}))
		test.Mustf(t, err, "long-poll active generation")

		polled = res.Msg
	})

	// Let the polling listener be registered before triggering.
	time.Sleep(50 * time.Millisecond)

	register3, err := eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Description: "deprecated title schema",
			Activate:    true,
			Schemas: []*userv1.ConfigGenerationSchema{
				{
					Name:    "se.ecms.user.settings",
					Version: "v1.1.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
				{
					Name:    "se.ecms.user.inbox",
					Version: "v1.0.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_INBOX,
				},
				{
					Name:    "se.ecms.user.comments",
					Version: "v1.0.0",
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS,
				},
				{
					Name:    "test-settings-deprecated",
					Version: "v1.0.0",
					Spec:    deprecatedSettingsSpec,
					Usage:   userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
				},
			},
		}))
	test.Mustf(t, err, "register and activate third generation")

	deprecatedGenID := register3.Msg.Generation.Id

	if !register3.Msg.Generation.Active {
		t.Fatal("third generation should be active on registration")
	}

	wg.Wait()

	if polled.Unchanged || polled.Generation == nil ||
		polled.Generation.Id != deprecatedGenID {
		t.Fatalf("long-poll should have returned generation %d",
			deprecatedGenID)
	}

	err = eu.Validator.RefreshSchemas(ctx)
	test.Mustf(t, err, "refresh schemas after third generation")

	// The extra settings type was not carried over to the third
	// generation.
	_, err = eu.Settings.UpdateDocument(userCtx, hotReloadDocument())
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	// Usage separation: a settings document type must not validate as
	// an inbox message.
	_, err = eu.Inbox.SendMessage(userCtx, connect.NewRequest(&userv1.SendMessageRequest{
		Recipient: "core://user/tester",
		Payload: &newsdoc.Document{
			Uuid:  "3b482036-39fb-584d-8477-444444444444",
			Type:  "core/view-setting",
			Title: "Not an inbox message",
		},
	}))
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	// Deprecations: unenforced deprecations are counted but allowed.

	_, err = eu.Settings.UpdateDocument(userCtx, deprecatedDocument())
	test.Mustf(t, err, "update document with unenforced deprecation")

	count, err := testutil.GatherAndCount(eu.Registry,
		"elephant_user_deprecations_total")
	test.Mustf(t, err, "gather deprecation metrics")

	if count < 1 {
		t.Fatal("expected the deprecation counter to have been counted")
	}

	_, err = eu.Configuration.UpdateDeprecation(readCtx,
		connect.NewRequest(&userv1.UpdateDeprecationRequest{
			Deprecation: &userv1.Deprecation{
				Label:    "test-title",
				Enforced: true,
			},
		}))
	test.IsRPCError(t, err, connect.CodePermissionDenied)

	_, err = eu.Configuration.UpdateDeprecation(adminCtx,
		connect.NewRequest(&userv1.UpdateDeprecationRequest{
			Deprecation: &userv1.Deprecation{
				Label:    "test-title",
				Enforced: true,
			},
		}))
	test.Mustf(t, err, "enforce deprecation")

	err = eu.Validator.RefreshSchemas(ctx)
	test.Mustf(t, err, "refresh schemas after enforcing deprecation")

	_, err = eu.Settings.UpdateDocument(userCtx, deprecatedDocument())
	test.IsRPCError(t, err, connect.CodeInvalidArgument)

	deprecations, err := eu.Configuration.GetDeprecations(readCtx,
		connect.NewRequest(&userv1.GetDeprecationsRequest{}))
	test.Mustf(t, err, "get deprecations")

	test.MessageAgainstGolden(t, regenerate, deprecations.Msg,
		filepath.Join(testData, "config_deprecations_1.json"), ignoreTimestamps)

	// Re-registering an existing inactive generation with activate set
	// activates it.
	register4, err := eu.Configuration.RegisterConfigGeneration(adminCtx,
		connect.NewRequest(&userv1.RegisterConfigGenerationRequest{
			Activate: true,
			Schemas:  register1.Msg.Generation.Schemas,
		}))
	test.Mustf(t, err, "re-register second generation with activate")

	if register4.Msg.Generation.Id != extraGenID || !register4.Msg.Generation.Active {
		t.Fatalf(
			"expected generation %d to be activated on re-registration, got %d (active: %v)",
			extraGenID, register4.Msg.Generation.Id,
			register4.Msg.Generation.Active,
		)
	}
}

func hotReloadDocument() *user.UpdateDocumentRequest {
	return &user.UpdateDocumentRequest{
		Application:   "se.ecms.local.test.hotreload",
		Type:          "test/hot-reload-setting",
		Key:           "current",
		SchemaVersion: "v1.0.0",
		Payload: &newsdoc.Document{
			Type:  "test/hot-reload-setting",
			Title: "Hot reloaded",
		},
	}
}

func deprecatedDocument() *user.UpdateDocumentRequest {
	return &user.UpdateDocumentRequest{
		Application:   "se.ecms.local.test.deprecated",
		Type:          "test/deprecated-setting",
		Key:           "current",
		SchemaVersion: "v1.0.0",
		Payload: &newsdoc.Document{
			Type:  "test/deprecated-setting",
			Title: "Deprecated title",
		},
	}
}
