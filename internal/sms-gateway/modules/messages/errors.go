package messages

import "errors"

var (
	ErrMessageAlreadyExists  = errors.New("message with the same ID already exists")
	ErrMessageNotFound       = errors.New("message not found")
	ErrMultipleMessagesFound = errors.New("multiple messages found")
	ErrNoContent             = errors.New("no text, data or multimedia content")
	ErrMessageNotPending     = errors.New("message is not pending")
	ErrStaleCacheEntry       = errors.New("stale cache entry")
	ErrCountCacheResult      = errors.New("count cache returned an unexpected result")

	// ErrStateReportRejected marks a device state report that was not applied
	// because the current state machine rejected it (for example a delivery
	// result for a message whose cancellation is in progress).
	ErrStateReportRejected = errors.New("message state report rejected")
	// ErrStateConflict is returned internally when a conditional state update
	// matches no row because the state changed between read and write.
	ErrStateConflict = errors.New("message state changed concurrently")

	ErrQueueLimitExceeded = errors.New("queue limits exceeded")
)

type ValidationError string

func (e ValidationError) Error() string {
	return string(e)
}
