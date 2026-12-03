package messages

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/db"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/capcom6/go-helpers/anys"
	"github.com/capcom6/go-helpers/slices"
	"github.com/nyaruka/phonenumbers"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

type EnqueueOptions struct {
	SkipPhoneValidation bool
}

// EventNotifier publishes queue/cancellation notifications to devices. The
// concrete *events.Service satisfies it; the narrow interface keeps the
// consistency logic testable without booting the whole event/push graph.
type EventNotifier interface {
	Notify(userID string, deviceID *string, event events.Event) error
}

type Service struct {
	config Config

	limiter   *Limiter
	messages  *Repository
	eventsSvc EventNotifier

	metrics       *metrics
	cache         *stateCache
	countCache    *countCache
	hashingWorker *hashingWorker

	logger *zap.Logger
	idgen  func() string
}

func NewService(
	config Config,

	limiter *Limiter,
	messages *Repository,
	eventsSvc EventNotifier,

	metrics *metrics,
	cache *stateCache,
	countCache *countCache,
	hashingTask *hashingWorker,

	logger *zap.Logger,
	idgen db.IDGen,
) *Service {
	return &Service{
		config: config,

		limiter:   limiter,
		messages:  messages,
		eventsSvc: eventsSvc,

		metrics:       metrics,
		cache:         cache,
		countCache:    countCache,
		hashingWorker: hashingTask,

		logger: logger,
		idgen:  idgen,
	}
}

func (s *Service) RunBackgroundTasks(ctx context.Context, wg *sync.WaitGroup) {
	wg.Go(func() {
		s.hashingWorker.Run(ctx)
	})
	wg.Go(func() {
		s.limiter.Run(ctx)
	})
}

func (s *Service) SelectPending(deviceID string, order Order) ([]Message, error) {
	if order == "" {
		order = MessagesOrderLIFO
	}

	messages, err := s.messages.listPending(deviceID, order)
	if err != nil {
		return nil, err
	}

	return slices.MapOrError(messages, messageToDomain) //nolint:wrapcheck // already wrapped
}

// ApplyStateBatch applies a device state-report batch item by item. Each entry
// is independent: a failure or a state-machine rejection for one message is
// recorded in its BatchItemResult and never prevents the other entries from
// being persisted. The returned slice has the same length and order as input.
func (s *Service) ApplyStateBatch(device *devices.Device, inputs []MessageStateInput) []BatchItemResult {
	results := make([]BatchItemResult, 0, len(inputs))
	for _, input := range inputs {
		results = append(results, s.applyState(device, input))
	}

	return results
}

// UpdateState applies a single device state report. It is kept as the
// single-item entry point; the batch endpoint uses ApplyStateBatch so the
// caller receives per-item acceptance details. A report rejected by the
// cancellation state machine returns an error wrapping ErrStateReportRejected.
func (s *Service) UpdateState(device *devices.Device, message MessageStateInput) error {
	result := s.applyState(device, message)
	if result.Accepted {
		return nil
	}

	if result.Code == BatchRejectNotFound {
		return ErrMessageNotFound
	}

	return fmt.Errorf("%w: %s", ErrStateReportRejected, result.Reason)
}

// applyState loads the message, runs the cancellation state machine and
// persists only accepted transitions. All failures are captured in the result
// instead of panicking or aborting the surrounding batch.
func (s *Service) applyState(device *devices.Device, message MessageStateInput) BatchItemResult {
	result := BatchItemResult{ID: message.ID}

	existing, err := s.messages.get(
		*new(SelectFilter).WithExtID(message.ID).WithDeviceID(device.ID),
		*new(SelectOptions).IncludeContent(),
	)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			result.Code = BatchRejectNotFound
			result.Reason = "message not found for this device"
			return result
		}

		s.logger.Error("failed to load message for state update",
			zap.String("message_id", message.ID),
			zap.String("device_id", device.ID),
			zap.Error(err),
		)
		result.Code = BatchRejectInternal
		result.Reason = err.Error()
		return result
	}

	// The current state is the database truth at the start of the decision.
	result.State = existing.State

	next, accepted, code, reason := resolveReportedState(existing.State, message.State)
	if !accepted {
		// Never write the rejected report. Drop the cached entry so the next
		// user query reloads the protected cancellation state from the database
		// instead of possibly serving a payload assembled from the report.
		s.invalidateStateCache(device.UserID, existing.ExtID)

		result.Accepted = false
		result.Code = code
		result.Reason = reason
		return result
	}

	existing.States = lo.MapToSlice(
		message.States,
		func(key string, value time.Time) messageStateModel {
			return messageStateModel{
				ID:        0,
				MessageID: existing.ID,
				State:     ProcessingState(key),
				UpdatedAt: value,
			}
		},
	)
	existing.Recipients = s.recipientsStateToModel(message.Recipients, existing.IsHashed)

	persisted, applyErr := s.messages.ApplyReport(&existing, next)
	if applyErr != nil {
		s.logger.Error("failed to persist message state",
			zap.String("message_id", existing.ExtID),
			zap.String("requested_state", string(message.State)),
			zap.Error(applyErr),
		)
		result.Code = BatchRejectInternal
		result.Reason = applyErr.Error()
		return result
	}

	if !persisted {
		// The row changed between read and the conditional write (for example
		// a cancellation committed concurrently). Re-read the truth and report
		// the entry as not accepted rather than forcing the stale transition.
		fresh, reloadErr := s.messages.get(
			*new(SelectFilter).WithExtID(message.ID).WithDeviceID(device.ID),
			*new(SelectOptions).IncludeContent(),
		)
		if reloadErr == nil {
			result.State = fresh.State
		}
		s.invalidateStateCache(device.UserID, existing.ExtID)

		result.Code = BatchRejectContended
		result.Reason = "message state changed concurrently; report not applied"
		return result
	}

	// Refresh the cached state from a full reload so user queries observe the
	// persisted transition (including relations and history) immediately.
	s.refreshStateCache(device.UserID, existing.ExtID)
	// The transition changes state-filtered list totals; drop cached totals so
	// a list polled before this report cannot serve a stale count.
	s.countCache.Invalidate()
	s.hashingWorker.Enqueue(existing.ID)
	s.metrics.IncTotal(string(existing.State))

	result.Accepted = true
	result.State = existing.State

	return result
}

// invalidateStateCache best-effort removes a single message state entry.
// Cache failures are logged and never affect the state transition result:
// the database remains the source of truth and the cache TTL bounds staleness.
func (s *Service) invalidateStateCache(userID, id string) {
	if cacheErr := s.cache.Delete(context.Background(), userID, id); cacheErr != nil {
		s.logger.Warn("failed to invalidate message cache", zap.String("id", id), zap.Error(cacheErr))
	}
}

// refreshStateCache drops the previous cache entry and repopulates it from the
// database via GetState, which performs the full relation load and caches the
// resulting domain state.
func (s *Service) refreshStateCache(userID, id string) {
	s.invalidateStateCache(userID, id)

	if _, cacheErr := s.GetState(userID, id); cacheErr != nil {
		s.logger.Warn("failed to refresh cached message state", zap.String("id", id), zap.Error(cacheErr))
	}
}

func (s *Service) SelectStates(
	userID string,
	filter SelectFilter,
	options SelectOptions,
) ([]MessageState, int64, error) {
	filter.UserID = userID

	total, hit, err := s.countCache.Count(filter.hash(), func() (int64, error) {
		return s.messages.count(filter)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count messages: %w", err)
	}
	s.metrics.IncCountCache(hit)

	messages, err := s.messages.find(filter, options)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to select messages: %w", err)
	}

	result, err := slices.MapOrError(
		messages,
		func(m messageModel) (*MessageState, error) {
			return m.toStateDomain()
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to map messages: %w", err)
	}

	return lo.FromSlicePtr(result), total, nil
}

func (s *Service) GetState(userID string, id string) (*MessageState, error) {
	state, err := s.cache.Get(context.Background(), userID, id)
	if err == nil {
		s.metrics.IncCache(true)

		// Cache nil entries represent "not found" and prevent repeated lookups
		if state == nil {
			return nil, ErrMessageNotFound
		}
		return state, nil
	}
	s.metrics.IncCache(false)

	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeRecipients().IncludeDevice().IncludeStates().IncludeContent(),
	)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			if cacheErr := s.cache.Set(context.Background(), userID, id, nil); cacheErr != nil {
				s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
			}
		}

		return nil, err
	}

	state, err = message.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(context.Background(), userID, id, state); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
	}

	return state, nil
}

// CancelMessage transitions a pending message to Cancelling state.
// Returns an error if the message is not in Pending state.
func (s *Service) CancelMessage(userID string, id string) (*MessageState, error) {
	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeDevice().IncludeStates(),
	)
	if err != nil {
		return nil, err
	}

	if cancelErr := s.messages.CancelMessage(userID, id); cancelErr != nil {
		return nil, cancelErr
	}

	// The state change moves the row between state-filtered totals; drop all
	// cached list totals so the next list query is not served a stale count.
	s.countCache.Invalidate()

	if cacheErr := s.cache.Delete(context.Background(), userID, id); cacheErr != nil {
		s.logger.Warn("failed to invalidate message cache", zap.String("id", id), zap.Error(cacheErr))
	}

	// Notify device about cancellation
	go func(userID, deviceID, messageID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageCancelledEvent(messageID)); ntfErr != nil {
			s.logger.Error(
				"failed to notify device about cancellation",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(userID, message.DeviceID, id)

	return s.GetState(userID, id)
}

func (s *Service) Enqueue(
	ctx context.Context,
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*MessageState, error) {
	// Trigger async queue stats refresh for this device
	if err := s.limiter.Refresh(ctx, device.ID); err != nil {
		s.logger.Error("failed to refresh queue stats", zap.String("device_id", device.ID), zap.Error(err))
	}

	if err := s.limiter.Check(ctx, device.ID); err != nil {
		return nil, err
	}

	msg, err := s.prepareMessage(device, message, opts)
	if err != nil {
		return nil, err
	}

	if insErr := s.messages.Insert(msg); insErr != nil {
		return nil, insErr
	}

	// A new row changes every unfiltered and state-filtered total.
	s.countCache.Invalidate()

	state, err := msg.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(
		context.Background(),
		device.UserID,
		msg.ExtID,
		state,
	); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", msg.ExtID), zap.Error(cacheErr))
	}
	s.metrics.IncTotal(string(msg.State))

	go func(userID, deviceID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageEnqueuedEvent()); ntfErr != nil {
			s.logger.Error(
				"failed to notify device",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(device.UserID, device.ID)

	return state, nil
}

func (s *Service) prepareMessage(
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*messageModel, error) {
	var phone string
	var err error
	for i, v := range message.PhoneNumbers {
		if message.IsEncrypted || opts.SkipPhoneValidation {
			phone = v
		} else {
			if phone, err = cleanPhoneNumber(v); err != nil {
				return nil, fmt.Errorf("failed to use phone in row %d: %w", i+1, err)
			}
		}

		message.PhoneNumbers[i] = phone
	}

	seen := make(map[string]struct{}, len(message.PhoneNumbers))
	for _, phone := range message.PhoneNumbers {
		if _, ok := seen[phone]; ok {
			return nil, ValidationError("phone numbers must be unique")
		}
		seen[phone] = struct{}{}
	}

	validUntil := message.ValidUntil
	if message.TTL != nil && *message.TTL > 0 {
		//nolint:gosec // not a problem
		validUntil = new(
			time.Now().Add(time.Duration(*message.TTL) * time.Second),
		)
	}

	if message.ScheduleAt != nil && validUntil != nil && message.ScheduleAt.After(*validUntil) {
		return nil, ValidationError("scheduleAt must be less than or equal to validUntil")
	}

	msg := newMessageModel(
		device.UserID,
		message.ID,
		device.ID,
		message.PhoneNumbers,
		int8(message.Priority),
		message.SimNumber,
		validUntil,
		message.ScheduleAt,
		anys.OrDefault(message.WithDeliveryReport, true),
		message.IsEncrypted,
	)

	if setErr := setMessageContent(msg, message); setErr != nil {
		return nil, setErr
	}

	if msg.ExtID == "" {
		msg.ExtID = s.idgen()
	}

	return msg, nil
}

func setMessageContent(msg *messageModel, message MessageInput) error {
	switch {
	case message.TextContent != nil:
		if setErr := msg.SetTextContent(*message.TextContent); setErr != nil {
			return fmt.Errorf("failed to set text content: %w", setErr)
		}
	case message.DataContent != nil:
		if setErr := msg.SetDataContent(*message.DataContent); setErr != nil {
			return fmt.Errorf("failed to set data content: %w", setErr)
		}
	case message.MmsContent != nil:
		if setErr := msg.SetMultimediaContent(*message.MmsContent); setErr != nil {
			return fmt.Errorf("failed to set mms content: %w", setErr)
		}
	default:
		return ErrNoContent
	}

	return nil
}

/////////////////////////////////////////////////////////////////////////////

func (s *Service) recipientsStateToModel(input []smsgateway.RecipientState, hash bool) []messageRecipientModel {
	output := make([]messageRecipientModel, len(input))

	for i, v := range input {
		phoneNumber := v.PhoneNumber
		if len(phoneNumber) > 0 && phoneNumber[0] != '+' {
			// compatibility with Android app before 1.1.1
			phoneNumber = "+" + phoneNumber
		}

		if v.State == smsgateway.ProcessingStatePending {
			v.State = smsgateway.ProcessingStateProcessed
		}

		if hash {
			phoneNumber = fmt.Sprintf("%x", sha256.Sum256([]byte(phoneNumber)))[:16]
		}

		output[i] = newMessageRecipient(
			phoneNumber,
			ProcessingState(v.State),
			v.Error,
		)
	}

	return output
}

func cleanPhoneNumber(input string) (string, error) {
	phone, err := phonenumbers.Parse(input, "RU")
	if err != nil {
		return input, ValidationError(fmt.Sprintf("failed to parse phone number: %s", err.Error()))
	}

	if !phonenumbers.IsValidNumber(phone) {
		return input, ValidationError("invalid phone number")
	}

	phoneNumberType := phonenumbers.GetNumberType(phone)
	if phoneNumberType != phonenumbers.MOBILE && phoneNumberType != phonenumbers.FIXED_LINE_OR_MOBILE {
		return input, ValidationError("not mobile phone number")
	}

	return phonenumbers.Format(phone, phonenumbers.E164), nil
}
