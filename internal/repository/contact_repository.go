package repository

import (
	"context"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"

	"gorm.io/gorm"
)

type ContactRepository struct {
	db *gorm.DB
}

func NewContactRepository(db *gorm.DB) *ContactRepository {
	return &ContactRepository{db: db}
}

func (r *ContactRepository) RequestContactByPhone(ctx context.Context, userID uint, phone string) (uint, string, error) {
	var targetIDs []uint
	if err := r.db.WithContext(ctx).Model(&models.Users{}).Where("phone = ?", phone).Limit(2).Pluck("id", &targetIDs).Error; err != nil {
		return 0, "", err
	}
	if len(targetIDs) == 0 {
		return 0, "", gorm.ErrRecordNotFound
	}
	if len(targetIDs) != 1 {
		return 0, "", constant.ErrChatConflict
	}

	targetID := targetIDs[0]
	if userID == targetID || userID == 0 || targetID == 0 {
		return 0, "", constant.ErrChatInvalidRequest
	}

	low, high := orderedUsers(userID, targetID)
	var outcome models.ContactRequestOutcome
	err := r.db.WithContext(ctx).Raw(`
		INSERT INTO contacts (user_low, user_high, requested_by)
		SELECT ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM users WHERE id = ?)
		ON CONFLICT (user_low, user_high)
		DO UPDATE SET
			status = CASE
				WHEN contacts.status = 'pending'
				 AND contacts.requested_by <> EXCLUDED.requested_by
				THEN 'accepted'
				ELSE contacts.status
			END,
			accepted_at = CASE
				WHEN contacts.status = 'pending'
				 AND contacts.requested_by <> EXCLUDED.requested_by
				THEN CURRENT_TIMESTAMP
				ELSE contacts.accepted_at
			END,
			updated_at = CASE
				WHEN contacts.status = 'pending'
				 AND contacts.requested_by <> EXCLUDED.requested_by
				THEN CURRENT_TIMESTAMP
				ELSE contacts.updated_at
			END
		RETURNING status, requested_by, (xmax = 0) AS inserted
	`, low, high, userID, targetID).Scan(&outcome).Error
	if err != nil {
		return 0, "", err
	}
	if outcome.Status == "" {
		return 0, "", gorm.ErrRecordNotFound
	}
	// A freshly inserted row is also pending+requested_by=userID, so only a
	// conflict with an existing row counts as a duplicate request.
	if !outcome.Inserted && outcome.Status == "pending" && outcome.RequestedBy == userID {
		return 0, "", constant.ErrContactRequestPending
	}
	return targetID, outcome.Status, nil
}

func (r *ContactRepository) AcceptContact(ctx context.Context, userID, targetID uint) error {
	if userID == targetID || userID == 0 || targetID == 0 {
		return constant.ErrChatInvalidRequest
	}
	low, high := orderedUsers(userID, targetID)
	result := r.db.WithContext(ctx).Exec(`
		UPDATE contacts
		SET status = 'accepted',
		    accepted_at = CURRENT_TIMESTAMP,
		    updated_at = CURRENT_TIMESTAMP
		WHERE user_low = ?
		  AND user_high = ?
		  AND status = 'pending'
		  AND requested_by = ?
		  AND requested_by <> ?
	`, low, high, targetID, userID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (r *ContactRepository) RejectContact(ctx context.Context, userID, targetID uint) error {
	if userID == targetID || userID == 0 || targetID == 0 {
		return constant.ErrChatInvalidRequest
	}
	low, high := orderedUsers(userID, targetID)
	result := r.db.WithContext(ctx).Exec(`
		DELETE FROM contacts
		WHERE user_low = ?
		  AND user_high = ?
		  AND status = 'pending'
		  AND requested_by = ?
		  AND requested_by <> ?
	`, low, high, targetID, userID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (r *ContactRepository) RemoveContact(ctx context.Context, userID, targetID uint) error {
	if userID == targetID || userID == 0 || targetID == 0 {
		return constant.ErrChatInvalidRequest
	}
	low, high := orderedUsers(userID, targetID)
	result := r.db.WithContext(ctx).Exec(`
		DELETE FROM contacts
		WHERE user_low = ?
		  AND user_high = ?
		  AND status = 'accepted'
	`, low, high)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (r *ContactRepository) ListContacts(ctx context.Context, userID uint) ([]dto.ContactDto, error) {
	var contacts []dto.ContactDto
	err := r.db.WithContext(ctx).Raw(`
		SELECT
			CASE WHEN contact.user_low = ? THEN contact.user_high ELSE contact.user_low END AS user_id,
			users.username,
			COALESCE(users.first_name, '') AS first_name,
			COALESCE(users.last_name, '') AS last_name,
			contact.status,
			contact.created_at,
			contact.accepted_at
		FROM contacts AS contact
		JOIN users
		  ON users.id = CASE
			WHEN contact.user_low = ? THEN contact.user_high
			ELSE contact.user_low
		  END
		WHERE (contact.user_low = ? OR contact.user_high = ?)
		  AND contact.status = 'accepted'
		ORDER BY COALESCE(users.first_name, users.username), users.id
	`, userID, userID, userID, userID).Scan(&contacts).Error
	return contacts, err
}

func (r *ContactRepository) ListContactRequests(ctx context.Context, userID uint) ([]dto.ContactDto, error) {
	var requests []dto.ContactDto
	err := r.db.WithContext(ctx).Raw(`
		SELECT
			CASE WHEN contact.user_low = ? THEN contact.user_high ELSE contact.user_low END AS user_id,
			users.username,
			COALESCE(users.first_name, '') AS first_name,
			COALESCE(users.last_name, '') AS last_name,
			contact.status,
			CASE WHEN contact.requested_by = ? THEN 'outgoing' ELSE 'incoming' END AS direction,
			CASE WHEN contact.requested_by = ? THEN users.phone ELSE NULL END AS phone,
			contact.created_at
		FROM contacts AS contact
		JOIN users
		  ON users.id = CASE
			WHEN contact.user_low = ? THEN contact.user_high
			ELSE contact.user_low
		  END
		WHERE (contact.user_low = ? OR contact.user_high = ?)
		  AND contact.status = 'pending'
		ORDER BY contact.created_at DESC
	`, userID, userID, userID, userID, userID, userID).Scan(&requests).Error
	return requests, err
}

func orderedUsers(first, second uint) (uint, uint) {
	if first < second {
		return first, second
	}
	return second, first
}

func (r *ContactRepository) FindContactPublicKeys(ctx context.Context, targetId uint) (*dto.PublicKeyDto, error) {
	var publicKeyDto dto.PublicKeyDto

	err := r.db.WithContext(ctx).Raw(`
		SELECT users.public_key,
		       COALESCE(users.public_key_updated_at, users.updated_at) AS updated_at
		FROM contacts
		INNER JOIN users ON users.id = contacts.user_high
		WHERE users.id = ?
	`, targetId).Scan(&publicKeyDto).Error

	if err != nil {
		return nil, err
	}
	return &publicKeyDto, nil
}
