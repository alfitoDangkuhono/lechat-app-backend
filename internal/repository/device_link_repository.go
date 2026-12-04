package repository

import (
	"context"
	"errors"
	"fmt"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type DeviceLinkRepository struct {
	db *gorm.DB
}

func NewDeviceLinkRepository(db *gorm.DB) *DeviceLinkRepository {
	return &DeviceLinkRepository{db: db}
}

func (r *DeviceLinkRepository) Create(ctx context.Context, link models.DeviceLink) (models.DeviceLink, error) {
	if err := r.db.WithContext(ctx).Create(&link).Error; err != nil {
		return models.DeviceLink{}, err
	}
	return link, nil
}

func (r *DeviceLinkRepository) Get(ctx context.Context, linkID string) (models.DeviceLink, error) {
	var link models.DeviceLink
	err := r.db.WithContext(ctx).Take(&link, "id = ?", linkID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.DeviceLink{}, constant.ErrDeviceLinkNotFound
	}
	return link, err
}

func (r *DeviceLinkRepository) Mutate(ctx context.Context, linkID string, lockUserID uint, change func(tx interfaces.IDeviceLinkTx, link *models.DeviceLink) error) (models.DeviceLink, error) {
	var saved models.DeviceLink
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		linkTx := &deviceLinkTx{tx: tx}
		if lockUserID != 0 {
			user, err := lockLinkUser(tx, lockUserID)
			if err != nil {
				return err
			}
			linkTx.lockedID, linkTx.locked = lockUserID, user
		}

		var link models.DeviceLink
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&link, "id = ?", linkID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return constant.ErrDeviceLinkNotFound
		}
		if err != nil {
			return err
		}
		if err := change(linkTx, &link); err != nil {
			return err
		}
		// Every column the state machine may change, nil ones included, so a
		// cleared bundle is written as NULL.
		if err := tx.Model(&models.DeviceLink{}).Where("id = ?", link.ID).Updates(map[string]interface{}{
			"status":                     link.Status,
			"user_id":                    link.UserID,
			"approver_session_id":        link.ApproverSessionID,
			"phone_ephemeral_public_key": link.PhoneEphemeralPublicKey,
			"bundle_ciphertext":          link.BundleCiphertext,
			"bundle_iv":                  link.BundleIV,
			"linked_session_id":          link.LinkedSessionID,
			"scanned_at":                 link.ScannedAt,
			"approved_at":                link.ApprovedAt,
			"consumed_at":                link.ConsumedAt,
		}).Error; err != nil {
			return err
		}
		saved = link
		return nil
	})
	if err != nil {
		return models.DeviceLink{}, err
	}
	return saved, nil
}

type deviceLinkTx struct {
	tx       *gorm.DB
	lockedID uint
	locked   dto.LinkUser
}

// LockUser returns the account locked at the start of the transaction.
// Locking it now, after the link, would invert the lock order.
func (t *deviceLinkTx) LockUser(userID uint) (dto.LinkUser, error) {
	if userID == 0 || userID != t.lockedID {
		return dto.LinkUser{}, fmt.Errorf("device link: user %d was not locked before the link", userID)
	}
	return t.locked, nil
}

func lockLinkUser(tx *gorm.DB, userID uint) (dto.LinkUser, error) {
	var user dto.LinkUser
	err := tx.Raw(`SELECT username, email, public_key FROM users WHERE id = ? FOR UPDATE`, userID).Scan(&user).Error
	if err != nil {
		return dto.LinkUser{}, err
	}
	if user.Username == "" && user.Email == "" {
		return dto.LinkUser{}, gorm.ErrRecordNotFound
	}
	return user, nil
}

func (t *deviceLinkTx) CountActiveLinked(userID uint) (int64, error) {
	var count int64
	err := t.tx.Model(&models.UserSession{}).
		Where("user_id = ? AND kind = ? AND revoked_at IS NULL", userID, models.SessionKindLinked).
		Count(&count).Error
	return count, err
}

func (t *deviceLinkTx) CreateSession(session models.UserSession) (models.UserSession, error) {
	if err := t.tx.Create(&session).Error; err != nil {
		return models.UserSession{}, err
	}
	return session, nil
}
