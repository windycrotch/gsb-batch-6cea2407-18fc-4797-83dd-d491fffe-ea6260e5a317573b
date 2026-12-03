package messages

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/server/pkg/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxPendingBatch = 100

type Repository struct {
	db *gorm.DB
}

func NewRepository(db *gorm.DB) *Repository {
	return &Repository{
		db: db,
	}
}

func (r *Repository) count(filter SelectFilter) (int64, error) {
	var total int64
	if err := filter.apply(r.db.Model((*messageModel)(nil))).Count(&total).Error; err != nil {
		return 0, err
	}

	return total, nil
}

func (r *Repository) find(filter SelectFilter, options SelectOptions) ([]messageModel, error) {
	query := filter.apply(r.db.Model((*messageModel)(nil)))

	// Apply pagination
	if options.Limit > 0 {
		query = query.Limit(options.Limit)
	}
	if options.Offset > 0 {
		query = query.Offset(options.Offset)
	}

	// Apply ordering
	switch {
	case options.SortField == SortFieldCreatedAtAsc:
		query = query.Order("messages.created_at ASC, messages.id ASC")
	case options.SortField == SortFieldCreatedAtDesc:
		query = query.Order("messages.created_at DESC, messages.id DESC")
	case options.OrderBy == MessagesOrderFIFO:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id ASC")
	default:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id DESC")
	}

	// Preload related data
	if options.WithRecipients {
		query = query.Preload("Recipients")
	}
	if filter.UserID == "" && options.WithDevice {
		query = query.Joins("Device")
	}
	if options.WithStates {
		query = query.Preload("States")
	}

	// Apply content filter
	if !options.WithContent {
		query = query.Omit("Content")
	}

	messages := make([]messageModel, 0, options.Limit)
	if err := query.Find(&messages).Error; err != nil {
		return nil, fmt.Errorf("failed to select messages: %w", err)
	}

	return messages, nil
}

func (r *Repository) list(filter SelectFilter, options SelectOptions) ([]messageModel, int64, error) {
	total, err := r.count(filter)
	if err != nil {
		return nil, 0, err
	}

	messages, err := r.find(filter, options)
	if err != nil {
		return nil, 0, err
	}

	return messages, total, nil
}

func (r *Repository) listPending(deviceID string, order Order) ([]messageModel, error) {
	// Only Pending messages are offered to devices as sendable work. A
	// Cancelling row has already had its cancellation accepted by the user
	// (the conditional Pending -> Cancelling update committed); returning it
	// here would let a device take a cancelled message and send it. Cancellation
	// delivery to the device happens through the cancellation event, and the
	// device converges the row to Cancelled via a state report.
	messages, err := r.find(
		*new(SelectFilter).WithDeviceID(deviceID).WithState(ProcessingStatePending),
		*new(SelectOptions).IncludeContent().IncludeRecipients().WithLimit(maxPendingBatch).WithOrderBy(order),
	)
	if err != nil {
		return nil, err
	}

	return messages, nil
}

func (r *Repository) get(filter SelectFilter, options SelectOptions) (messageModel, error) {
	messages, _, err := r.list(filter, options)
	if err != nil {
		return messageModel{}, fmt.Errorf("failed to get message: %w", err)
	}

	if len(messages) == 0 {
		return messageModel{}, ErrMessageNotFound
	}

	if len(messages) > 1 {
		return messageModel{}, ErrMultipleMessagesFound
	}

	return messages[0], nil
}

func (r *Repository) Insert(message *messageModel) error {
	if err := r.db.Omit("Device").Create(message).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) || mysql.IsDuplicateKeyViolation(err) {
			return ErrMessageAlreadyExists
		}

		return fmt.Errorf("failed to insert message: %w", err)
	}

	return r.loadCreatedAt(message)
}

// loadCreatedAt reads the creation time assigned by the database back into the message.
//
// `created_at` is read-only for GORM (`gorm:"->"`), so the column is excluded from the INSERT and
// is filled in by its `DEFAULT CURRENT_TIMESTAMP(3)`. GORM reads such DB-generated columns back
// only through RETURNING, which the MySQL driver enables for MariaDB >= 10.5 only - on MySQL the
// in-memory value stays zero. Reading the column keeps the state returned by Enqueue identical to
// the one every later read observes.
func (r *Repository) loadCreatedAt(message *messageModel) error {
	if !message.CreatedAt.IsZero() {
		return nil
	}

	if err := r.db.
		Model(message).
		Select("created_at").
		Where("id = ?", message.ID).
		Take(message).Error; err != nil {
		return fmt.Errorf("failed to read created_at of inserted message: %w", err)
	}

	return nil
}

// ApplyReport persists a device-reported state transition together with its
// state history and recipient states.
//
// The messages.state write is conditional on the state the service read
// (`message.State`), so a report that was decided against a stale snapshot
// cannot overwrite a concurrent transition - in particular a cancellation
// that committed while the report was in flight. When the conditional update
// matches no row the method returns (false, nil) and the caller must re-read
// the message and classify the outcome again.
//
// On success `message.State` is updated to next so the caller can build the
// cached domain state from the same model.
func (r *Repository) ApplyReport(message *messageModel, next ProcessingState) (bool, error) {
	err := r.db.Transaction(func(tx *gorm.DB) error {
		// Guard the state transition itself: only advance when the row is still
		// in the state the decision was based on.
		res := tx.Model((*messageModel)(nil)).
			Where("id = ? AND state = ?", message.ID, message.State).
			Update("state", next)
		if res.Error != nil {
			return fmt.Errorf("failed to update message state: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrStateConflict
		}

		message.State = next

		for _, v := range message.States {
			v.MessageID = message.ID
			if err := tx.Model(&v).Clauses(clause.OnConflict{
				DoNothing: true,
			}).Create(&v).Error; err != nil {
				return err
			}
		}

		for _, v := range message.Recipients {
			if err := tx.Model((*messageRecipientModel)(nil)).
				Where("message_id = ? AND phone_number = ?", message.ID, v.PhoneNumber).
				Select("state", "error").
				Updates(map[string]any{"state": v.State, "error": v.Error}).Error; err != nil {
				return err
			}
		}

		return nil
	})

	if errors.Is(err, ErrStateConflict) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to apply message state report: %w", err)
	}

	return true, nil
}

func (r *Repository) HashProcessed(ctx context.Context, ids []uint64) (int64, error) {
	rawSQL := "UPDATE `messages` `m`, `message_recipients` `r`\n" +
		"SET `m`.`is_hashed` = true, `m`.`content` = SHA2(COALESCE(JSON_VALUE(`content`, '$.text'), JSON_VALUE(`content`, '$.data'), JSON_VALUE(`content`, '$.subject'), JSON_EXTRACT(`content`, '$.attachments')), 256), `r`.`phone_number` = LEFT(SHA2(phone_number, 256), 16)\n" +
		"WHERE `m`.`id` = `r`.`message_id` AND `m`.`is_hashed` = false AND `m`.`is_encrypted` = false AND `m`.`state` NOT IN ('Pending', 'Cancelling')"
	params := []any{}
	if len(ids) > 0 {
		rawSQL += " AND `m`.`id` IN (?)"
		params = append(params, ids)
	}

	res := r.db.WithContext(ctx).
		Exec(rawSQL, params...)
	if res.Error != nil {
		return 0, fmt.Errorf("sql error: %w", res.Error)
	}

	return res.RowsAffected, nil
}

// CancelMessage atomically moves a Pending message to Cancelling and records
// the transition in the state history and recipient states. The conditional
// UPDATE is the linearization point: only a message still Pending is
// cancelled, so a concurrent device report that already moved the message out
// of Pending makes the cancellation fail with ErrMessageNotPending instead of
// racing with the report.
func (r *Repository) CancelMessage(userID string, id string) error {
	err := r.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model((*messageModel)(nil)).
			Where("ext_id = ? AND state = ? AND user_id = ?", id, ProcessingStatePending, userID).
			Update("state", ProcessingStateCancelling)
		if res.Error != nil {
			return fmt.Errorf("failed to cancel message: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrMessageNotPending
		}

		var message messageModel
		if err := tx.Select("id").
			Where("ext_id = ? AND user_id = ?", id, userID).
			Take(&message).Error; err != nil {
			return fmt.Errorf("failed to load cancelled message: %w", err)
		}

		// Record the Cancelling transition in the history. The unique index on
		// (message_id, state) makes this idempotent for retries.
		history := messageStateModel{
			MessageID: message.ID,
			State:     ProcessingStateCancelling,
			UpdatedAt: time.Now(),
		}
		if err := tx.Model(&history).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&history).Error; err != nil {
			return fmt.Errorf("failed to record cancellation state: %w", err)
		}

		// All recipients share the cancellation until the device confirms.
		if err := tx.Model((*messageRecipientModel)(nil)).
			Where("message_id = ? AND state = ?", message.ID, ProcessingStatePending).
			Update("state", ProcessingStateCancelling).Error; err != nil {
			return fmt.Errorf("failed to update recipient states on cancel: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

func (r *Repository) Cleanup(ctx context.Context, until time.Time) (int64, error) {
	res := r.db.
		WithContext(ctx).
		Where("state NOT IN ?", []ProcessingState{ProcessingStatePending, ProcessingStateCancelling}).
		Where("created_at < ?", until).
		Delete(new(messageModel))
	return res.RowsAffected, res.Error
}

func (r *Repository) CountPending(ctx context.Context, deviceID string) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count pending messages: %w", err)
	}
	return count, nil
}

func (r *Repository) GetOldestPendingTime(ctx context.Context, deviceID string) (*time.Time, error) {
	var msg messageModel
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("created_at").
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Order("id ASC").
		First(&msg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil //nolint:nilnil // special meaning
		}
		return nil, fmt.Errorf("failed to get oldest pending message: %w", err)
	}
	return &msg.CreatedAt, nil
}

func (r *Repository) GetStatesInTimeWindow(
	ctx context.Context,
	deviceID string,
	since time.Time,
	limit int,
) ([]ProcessingState, error) {
	var states []ProcessingState
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("state").
		Where("device_id = ? AND created_at >= ?", deviceID, since).
		Order("id DESC").
		Limit(limit).
		Pluck("state", &states).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get failed message states in time window: %w", err)
	}
	return states, nil
}
