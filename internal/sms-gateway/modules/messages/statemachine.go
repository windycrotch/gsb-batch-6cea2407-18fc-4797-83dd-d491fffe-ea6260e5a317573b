package messages

// Per-item rejection codes returned by the device state-report batch endpoint.
// They are stable, machine-readable values so device callers (and tests) can
// tell why an entry was not accepted without parsing the human-readable reason.
const (
	// BatchRejectNotFound means no message with the reported ID exists for the
	// authenticated device.
	BatchRejectNotFound = "not_found"
	// BatchRejectCancellationLocked means the message is Cancelling or
	// Cancelled and the reported state is a delivery result that must not
	// overwrite the cancellation.
	BatchRejectCancellationLocked = "cancellation_locked"
	// BatchRejectContended means the row changed concurrently while the report
	// was being applied; the caller should re-query and retry if appropriate.
	BatchRejectContended = "state_contended"
	// BatchRejectInternal means persistence failed for this single entry only.
	BatchRejectInternal = "internal_error"
)

// BatchItemResult is the outcome of applying one entry of a device state
// report batch. Exactly one result is produced per request entry, in order.
type BatchItemResult struct {
	ID string `json:"id"`

	// Accepted reports whether the entry was persisted. A rejected entry never
	// changes the message state, recipients or state history.
	Accepted bool `json:"accepted"`

	// State is the message state after processing: the newly persisted state
	// for an accepted entry, or the state that remains in the database for a
	// rejected one.
	State ProcessingState `json:"state,omitempty"`

	// Code is empty for accepted entries and carries one of the
	// BatchReject* constants for rejected ones.
	Code string `json:"code,omitempty"`

	// Reason is a human-readable explanation of a rejection.
	Reason string `json:"reason,omitempty"`
}

// resolveReportedState is the single source of truth for the cancellation
// state machine used by device state reports.
//
// The rules implement the consistency contract between cancellation, device
// pull and state callback:
//
//   - A report carrying Pending is the legacy "device took the message"
//     signal and is normalized to Processed, exactly as before.
//   - A message in Cancelling has a cancellation in flight. Delivery results
//     (Processed/Sent/Delivered/Failed) are rejected so a report for a
//     message the device pulled before the cancellation committed can never
//     move the message back to a sending state.
//   - An explicit Cancelled report is the device confirmation that converges
//     Cancelling -> Cancelled. Repeating Cancelled for an already Cancelled
//     message is accepted as an idempotent confirmation.
//   - Outside cancellation states the previous last-write-wins behaviour is
//     preserved so ordinary delivery tracking is unaffected.
//
// The returned `next` state is what must be written; when accepted is false
// the caller must not persist anything and must keep the current state.
func resolveReportedState(current, reported ProcessingState) (next ProcessingState, accepted bool, code, reason string) {
	if reported == ProcessingStatePending {
		reported = ProcessingStateProcessed
	}

	switch current {
	case ProcessingStateCancelled:
		if reported == ProcessingStateCancelled {
			return ProcessingStateCancelled, true, "", ""
		}

		return current, false, BatchRejectCancellationLocked,
			"message is already cancelled; reported state " + string(reported) + " must not overwrite it"

	case ProcessingStateCancelling:
		switch reported {
		case ProcessingStateCancelled:
			// Device confirmed the cancellation: converge to the terminal state.
			return ProcessingStateCancelled, true, "", ""
		case ProcessingStateCancelling:
			// Idempotent cancellation echo: keep the intermediate state.
			return ProcessingStateCancelling, true, "", ""
		default:
			return current, false, BatchRejectCancellationLocked,
				"cancellation is in progress; reported state " + string(reported) +
					" is ignored until the device confirms cancellation"
		}

	default:
		return reported, true, "", ""
	}
}

// isCancellationState reports whether state is one of the two cancellation
// states that protect a message from delivery-result overwrites.
func isCancellationState(state ProcessingState) bool {
	return state == ProcessingStateCancelling || state == ProcessingStateCancelled
}
