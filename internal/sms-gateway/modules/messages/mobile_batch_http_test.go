package messages_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	handlermessages "github.com/android-sms-gateway/server/internal/sms-gateway/handlers/messages"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/permissions"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	messages "github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	httpUserID = "user-http-cancel"
	httpDevID  = "dev-http-cancel-0001"
	httpPhoneA = "+79990001234"
	httpPhoneB = "+79990005678"
)

type httpStubNotifier struct{}

func (httpStubNotifier) Notify(string, *string, events.Event) error { return nil }

type httpPatchResult struct {
	Results []struct {
		ID       string `json:"id"`
		Accepted bool   `json:"accepted"`
		State    string `json:"state"`
		Code     string `json:"code"`
		Reason   string `json:"reason"`
	} `json:"results"`
	Accepted    int  `json:"accepted"`
	Rejected    int  `json:"rejected"`
	AllAccepted bool `json:"allAccepted"`
}

type httpMessageState struct {
	State string `json:"state"`
}

type httpMobileMessage struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

func newHTTPTestService(t *testing.T) (*messages.Service, devices.Device) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	createHTTPTables(t, db)

	storage := cacheImpl.NewMemory(time.Minute)
	cfg := messages.Config{
		CacheTTL:          time.Minute,
		ListCountCacheTTL: time.Minute,
		HashingInterval:   time.Hour,
	}

	repo := messages.NewRepository(db)
	metrics := messages.SharedTestMetrics()
	stateCache := messages.NewStateCacheForTest(cfg, storage)
	countCache := messages.NewCountCacheForTest(cfg, storage, zap.NewNop())
	worker := messages.NewHashingWorkerForTest(cfg, repo, zap.NewNop())
	limiter := messages.NewLimiter(cfg.Queue, repo, storage, metrics, zap.NewNop())

	svc := messages.NewService(
		cfg,
		limiter,
		repo,
		httpStubNotifier{},
		metrics,
		stateCache,
		countCache,
		worker,
		zap.NewNop(),
		func() string { return "generated-http-1" },
	)

	device := devices.Device{
		DeviceInput: devices.DeviceInput{ID: httpDevID, UserID: httpUserID},
	}

	return svc, device
}

func createHTTPTables(t *testing.T, db *gorm.DB) {
	t.Helper()

	ddls := []string{
		`CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at datetime DEFAULT CURRENT_TIMESTAMP,
			updated_at datetime DEFAULT CURRENT_TIMESTAMP,
			deleted_at datetime,
			user_id varchar(32) NOT NULL,
			device_id varchar(21) NOT NULL,
			ext_id varchar(36) NOT NULL,
			type varchar(10) NOT NULL DEFAULT 'Text',
			content mediumtext NOT NULL,
			state varchar(20) NOT NULL DEFAULT 'Pending',
			valid_until datetime,
			schedule_at datetime,
			sim_number integer,
			with_delivery_report integer NOT NULL DEFAULT 1,
			priority integer NOT NULL DEFAULT 0,
			is_hashed integer NOT NULL DEFAULT 0,
			is_encrypted integer NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE message_recipients (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id BIGINT NOT NULL,
			phone_number varchar(512) NOT NULL,
			state varchar(20) NOT NULL DEFAULT 'Pending',
			error varchar(256)
		)`,
		`CREATE TABLE message_states (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id BIGINT NOT NULL,
			state varchar(20) NOT NULL,
			updated_at datetime NOT NULL
		)`,
	}
	for _, ddl := range ddls {
		require.NoError(t, db.Exec(ddl).Error)
	}
}

func newHTTPApp(t *testing.T, svc *messages.Service, device devices.Device) *fiber.App {
	t.Helper()

	var mobileCtrl *handlermessages.MobileController
	mobileApp := fx.New(
		fx.WithLogger(func() fxevent.Logger { return fxevent.NopLogger }),
		fx.Supply(svc),
		fx.Supply(validator.New()),
		fx.Supply(zap.NewNop()),
		fx.Provide(handlermessages.NewMobileController),
		fx.Invoke(func(c *handlermessages.MobileController) {
			mobileCtrl = c
		}),
	)
	require.NoError(t, mobileApp.Err())
	require.NotNil(t, mobileCtrl)

	var thirdCtrl *handlermessages.ThirdPartyController
	thirdApp := fx.New(
		fx.WithLogger(func() fxevent.Logger { return fxevent.NopLogger }),
		fx.Supply(svc),
		fx.Supply((*devices.Service)(nil)),
		fx.Supply((*inbox.Service)(nil)),
		fx.Supply(validator.New()),
		fx.Supply(zap.NewNop()),
		fx.Provide(handlermessages.NewThirdPartyController),
		fx.Invoke(func(c *handlermessages.ThirdPartyController) {
			thirdCtrl = c
		}),
	)
	require.NoError(t, thirdApp.Err())
	require.NotNil(t, thirdCtrl)

	app := fiber.New()
	// Test auth wiring: the real middlewares authenticate tokens and fill these
	// locals; here we fill them directly the same way the auth middlewares do.
	app.Use(func(c *fiber.Ctx) error {
		permissions.SetScopes(c, []string{permissions.ScopeAll})
		userauth.SetUserID(c, httpUserID)
		c.Locals(deviceauth.LocalsDevice, device)
		return c.Next()
	})

	thirdCtrl.Register(app.Group("/3rdparty/v1/messages"))
	mobileCtrl.Register(app.Group("/mobile/v1/message"))

	return app
}

func doRequest(t *testing.T, app *fiber.App, method, path, body string) (*http.Response, []byte) {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := app.Test(req, 10000)
	require.NoError(t, err)

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	return resp, data
}

func enqueueHTTPMessage(t *testing.T, svc *messages.Service, device devices.Device, id, phone string) {
	t.Helper()

	_, err := svc.Enqueue(context.Background(), device, messages.MessageInput{
		MessageContent: messages.MessageContent{
			TextContent: &messages.TextContent{Text: "http sample " + id},
		},
		ID:           id,
		PhoneNumbers: []string{phone},
	}, messages.EnqueueOptions{SkipPhoneValidation: true})
	require.NoError(t, err)
}

// TestHTTPCancelPullBatchInterleaving drives the full sequence through the
// real Fiber routes: device pull before cancel, user cancel, immediate query,
// pull after cancel, mixed batch callback with per-item acceptance, and final
// convergence via the device confirmation.
func TestHTTPCancelPullBatchInterleaving(t *testing.T) {
	t.Parallel()

	svc, device := newHTTPTestService(t)
	app := newHTTPApp(t, svc, device)

	const cancelledID = "http-msg-cancelled-01"
	const normalID = "http-msg-normal-02"

	enqueueHTTPMessage(t, svc, device, cancelledID, httpPhoneA)
	enqueueHTTPMessage(t, svc, device, normalID, httpPhoneB)

	// 1. Device pulls the queue before cancellation: both messages are offered.
	resp, body := doRequest(t, app, http.MethodGet, "/mobile/v1/message", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var pulled []httpMobileMessage
	require.NoError(t, json.Unmarshal(body, &pulled))
	require.Len(t, pulled, 2)
	for _, m := range pulled {
		require.Equal(t, "Pending", m.State)
	}

	// 2. User cancels the first message through the third-party API.
	resp, body = doRequest(t, app, http.MethodDelete, "/3rdparty/v1/messages/"+cancelledID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var cancelState httpMessageState
	require.NoError(t, json.Unmarshal(body, &cancelState))
	require.Equal(t, "Cancelling", cancelState.State)

	// 3. Immediate user query sees the intermediate state.
	resp, body = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages/"+cancelledID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &cancelState))
	require.Equal(t, "Cancelling", cancelState.State)

	// 4. The next device pull excludes the cancelled message.
	resp, body = doRequest(t, app, http.MethodGet, "/mobile/v1/message", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &pulled))
	require.Len(t, pulled, 1)
	require.Equal(t, normalID, pulled[0].ID)
	require.Equal(t, "Pending", pulled[0].State)

	// 5. Device reports a mixed batch: cancelled message claims Sent, the
	// normal message claims Sent.
	batch := `[
		{
			"id": "` + cancelledID + `",
			"state": "Sent",
			"recipients": [{"phoneNumber": "` + httpPhoneA + `", "state": "Sent"}],
			"states": {"Processed": "2026-12-03T10:00:00Z", "Sent": "2026-12-03T10:00:01Z"}
		},
		{
			"id": "` + normalID + `",
			"state": "Sent",
			"recipients": [{"phoneNumber": "` + httpPhoneB + `", "state": "Sent"}],
			"states": {"Processed": "2026-12-03T10:00:00Z", "Sent": "2026-12-03T10:00:01Z"}
		}
	]`
	resp, body = doRequest(t, app, http.MethodPatch, "/mobile/v1/message", batch)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, "1", resp.Header.Get("X-Batch-Rejected-Count"))

	var patch httpPatchResult
	require.NoError(t, json.Unmarshal(body, &patch))
	require.False(t, patch.AllAccepted)
	require.Equal(t, 1, patch.Accepted)
	require.Equal(t, 1, patch.Rejected)
	require.Len(t, patch.Results, 2)

	require.Equal(t, cancelledID, patch.Results[0].ID)
	require.False(t, patch.Results[0].Accepted)
	require.Equal(t, "cancellation_locked", patch.Results[0].Code)
	require.Equal(t, "Cancelling", patch.Results[0].State)

	require.Equal(t, normalID, patch.Results[1].ID)
	require.True(t, patch.Results[1].Accepted)
	require.Equal(t, "Sent", patch.Results[1].State)

	// 6. User queries: cancelled stays Cancelling, normal is Sent.
	resp, body = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages/"+cancelledID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &cancelState))
	require.Equal(t, "Cancelling", cancelState.State)

	var normalState httpMessageState
	resp, body = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages/"+normalID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &normalState))
	require.Equal(t, "Sent", normalState.State)

	// 7. List totals via X-Total-Count are fresh after the state changes.
	resp, _ = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages?state=Pending", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "0", resp.Header.Get("X-Total-Count"))

	resp, _ = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages?state=Cancelling", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("X-Total-Count"))

	resp, _ = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages?state=Sent", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("X-Total-Count"))

	// 8. Device confirms the cancellation; the state converges to Cancelled.
	confirm := `[
		{
			"id": "` + cancelledID + `",
			"state": "Cancelled",
			"recipients": [{"phoneNumber": "` + httpPhoneA + `", "state": "Cancelled"}],
			"states": {"Cancelled": "2026-12-03T10:05:00Z"}
		}
	]`
	resp, body = doRequest(t, app, http.MethodPatch, "/mobile/v1/message", confirm)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Empty(t, resp.Header.Get("X-Batch-Rejected-Count"))
	require.NoError(t, json.Unmarshal(body, &patch))
	require.True(t, patch.AllAccepted)
	require.Equal(t, 1, patch.Accepted)
	require.Equal(t, 0, patch.Rejected)
	require.True(t, patch.Results[0].Accepted)
	require.Equal(t, "Cancelled", patch.Results[0].State)

	resp, body = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages/"+cancelledID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &cancelState))
	require.Equal(t, "Cancelled", cancelState.State)

	resp, _ = doRequest(t, app, http.MethodGet, "/3rdparty/v1/messages?state=Cancelled", "")
	require.Equal(t, "1", resp.Header.Get("X-Total-Count"))
}

// TestHTTPPatchBatchRejectsMalformedBody pins request validation: a batch item
// missing required fields yields 400 instead of reaching the service.
func TestHTTPPatchBatchRejectsMalformedBody(t *testing.T) {
	t.Parallel()

	svc, device := newHTTPTestService(t)
	app := newHTTPApp(t, svc, device)

	resp, body := doRequest(t, app, http.MethodPatch, "/mobile/v1/message", `[{}]`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	// The validator reports the missing required fields using Go field names.
	require.Contains(t, string(body), "State")
	require.Contains(t, string(body), "required")
}

// TestHTTPCancelUnknownMessageReturns404 checks the third-party cancel route
// maps the not-found sentinel to 404 through the controller error handler.
func TestHTTPCancelUnknownMessageReturns404(t *testing.T) {
	t.Parallel()

	svc, device := newHTTPTestService(t)
	app := newHTTPApp(t, svc, device)

	resp, _ := doRequest(t, app, http.MethodDelete, "/3rdparty/v1/messages/does-not-exist", "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}
