package messages

import (
	"fmt"
	"strconv"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/base"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/converters"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/capcom6/go-helpers/slices"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type mobileControllerParams struct {
	fx.In

	MessagesSvc *messages.Service

	Validator *validator.Validate
	Logger    *zap.Logger
}

type MobileController struct {
	base.Handler

	messagesSvc *messages.Service
}

func NewMobileController(params mobileControllerParams) *MobileController {
	return &MobileController{
		Handler: base.Handler{
			Logger:    params.Logger,
			Validator: params.Validator,
		},
		messagesSvc: params.MessagesSvc,
	}
}

//	@Summary		Get messages for sending
//	@Description	Returns list of pending messages
//	@Security		MobileToken
//	@Tags			Device, Messages
//	@Accept			json
//	@Produce		json
//	@Param			order	query		string									false	"Message processing order: lifo (default) or fifo"	Enums(lifo,fifo)	default(lifo)
//	@Success		200		{object}	smsgateway.MobileGetMessagesResponse	"List of pending messages"
//	@Failure		400		{object}	smsgateway.ErrorResponse				"Invalid request"
//	@Failure		500		{object}	smsgateway.ErrorResponse				"Internal server error"
//	@Router			/mobile/v1/message [get]
//
// Get messages for sending.
func (h *MobileController) list(device devices.Device, c *fiber.Ctx) error {
	// Get and validate order parameter
	params := new(mobileGetQueryParams)
	if err := h.QueryParserValidator(c, params); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	msgs, err := h.messagesSvc.SelectPending(device.ID, params.OrderOrDefault())
	if err != nil {
		return fmt.Errorf("failed to get messages: %w", err)
	}

	return c.JSON(
		smsgateway.MobileGetMessagesResponse(
			slices.Map(
				msgs,
				converters.MessageToMobileDTO,
			),
		),
	)
}

// mobilePatchItemResult is the per-entry outcome of a state-report batch.
type mobilePatchItemResult struct {
	ID       string `json:"id"`
	Accepted bool   `json:"accepted"`

	// State is the message state after the entry was processed.
	State string `json:"state,omitempty"`

	// Code is empty for accepted entries and carries a stable rejection code
	// (not_found, cancellation_locked, state_contended, internal_error).
	Code string `json:"code,omitempty"`

	// Reason is a human-readable explanation for a rejected entry.
	Reason string `json:"reason,omitempty"`
}

// mobilePatchResponse reports the result of every batch entry so the device
// caller can tell whether any entry was not accepted.
type mobilePatchResponse struct {
	Results []mobilePatchItemResult `json:"results"`

	Accepted int `json:"accepted"`
	Rejected int `json:"rejected"`

	// AllAccepted is false when at least one entry was not persisted.
	AllAccepted bool `json:"allAccepted"`
}

//	@Summary		Update message state
//	@Description	Updates message state. Each batch entry is processed independently: a failure or a cancellation-protected rejection for one message does not affect the other entries. The response contains the per-entry acceptance results so the caller can detect entries that were not accepted.
//	@Security		MobileToken
//	@Tags			Device, Messages
//	@Accept			json
//	@Produce		json
//	@Param			request	body		smsgateway.MobilePatchMessageRequest	true	"List of message state updates"
//	@Success		200		{object}	mobilePatchResponse						"Per-entry processing results"
//	@Failure		400		{object}	smsgateway.ErrorResponse				"Invalid request"
//	@Failure		500		{object}	smsgateway.ErrorResponse				"Internal server error"
//	@Router			/mobile/v1/message [patch]
//
// Update message state.
func (h *MobileController) patch(device devices.Device, c *fiber.Ctx) error {
	req := smsgateway.MobilePatchMessageRequest{}
	if err := h.BodyParserValidator(c, &req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	inputs := make([]messages.MessageStateInput, 0, len(req))
	for _, v := range req {
		inputs = append(inputs, messages.MessageStateInput{
			ID:         v.ID,
			State:      messages.ProcessingState(v.State),
			Recipients: v.Recipients,
			States:     v.States,
		})
	}

	// ApplyStateBatch isolates per-item failures: each result is independent
	// and the order matches the request.
	results := h.messagesSvc.ApplyStateBatch(&device, inputs)

	resp := mobilePatchResponse{
		Results:     make([]mobilePatchItemResult, 0, len(results)),
		AllAccepted: true,
	}
	for _, result := range results {
		item := mobilePatchItemResult{
			ID:       result.ID,
			Accepted: result.Accepted,
			State:    string(result.State),
			Code:     result.Code,
			Reason:   result.Reason,
		}
		resp.Results = append(resp.Results, item)

		if result.Accepted {
			resp.Accepted++
			continue
		}

		resp.Rejected++
		resp.AllAccepted = false

		// Log infrastructure failures; expected rejections (unknown message,
		// cancellation protection) are reported to the caller via the body.
		if result.Code == messages.BatchRejectInternal {
			h.Logger.Error("failed to update message status",
				zap.String("message_id", result.ID),
				zap.String("reason", result.Reason),
			)
		} else {
			h.Logger.Info("message state report entry not accepted",
				zap.String("message_id", result.ID),
				zap.String("code", result.Code),
				zap.String("reason", result.Reason),
			)
		}
	}

	if resp.Rejected > 0 {
		// Header-only signal for clients that do not parse the body.
		c.Set("X-Batch-Rejected-Count", strconv.Itoa(resp.Rejected))
	}

	return c.Status(fiber.StatusOK).JSON(resp)
}

func (h *MobileController) Register(router fiber.Router) {
	router.Get("", deviceauth.WithDevice(h.list))
	router.Patch("", deviceauth.WithDevice(h.patch))
}
