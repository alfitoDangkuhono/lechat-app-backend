package repository

import (
	"context"
	"time"

	"lechat-backend/internal/database/models"

	"gorm.io/gorm"
)

type SessionRepository struct {
	db *gorm.DB
}

func NewSessionRepository(db *gorm.DB) *SessionRepository {
	return &SessionRepository{db: db}
}

// Create inserts session and returns it with the id, created_at and
// last_seen_at the database assigned.
func (r *SessionRepository) Create(ctx context.Context, session models.UserSession) (models.UserSession, error) {
	if err := r.db.WithContext(ctx).Create(&session).Error; err != nil {
		return models.UserSession{}, err
	}
	return session, nil
}

func (r *SessionRepository) IsActive(ctx context.Context, sessionID string, userID uint) (bool, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&models.UserSession{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL", sessionID, userID).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (r *SessionRepository) RevokeForUser(ctx context.Context, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error) {
	return revokeSessions(r.db.WithContext(ctx), userID, sessionID, includeLinked, reason)
}

// revokeSessions is RevokeForUser on db, which may be a transaction.
func revokeSessions(db *gorm.DB, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error) {
	var revoked []models.UserSession
	if sessionID == "" && !includeLinked {
		return revoked, nil
	}
	// The sessionID comparison is done as text so an id that is not a UUID
	// matches nothing instead of failing the cast.
	err := db.Raw(`
		UPDATE user_sessions
		   SET revoked_at = CURRENT_TIMESTAMP, revoked_reason = ?
		 WHERE user_id = ?
		   AND revoked_at IS NULL
		   AND (id::text = ? OR (? AND kind = ?))
		RETURNING id, user_id, kind, device_name, platform, revoked_at, revoked_reason`,
		reason, userID, sessionID, includeLinked, models.SessionKindLinked,
	).Scan(&revoked).Error
	if err != nil {
		return nil, err
	}
	return revoked, nil
}

func (r *SessionRepository) ListActive(ctx context.Context, userID uint) ([]models.UserSession, error) {
	sessions := []models.UserSession{}
	err := r.db.WithContext(ctx).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Order("kind = 'primary' DESC").
		Order("last_seen_at DESC").
		Order("created_at DESC").
		Find(&sessions).Error
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (r *SessionRepository) FindActive(ctx context.Context, userID uint, sessionID string) (models.UserSession, bool, error) {
	var sessions []models.UserSession
	// Compared as text so an id that is not a UUID matches nothing instead
	// of failing the cast.
	err := r.db.WithContext(ctx).
		Where("id::text = ? AND user_id = ? AND revoked_at IS NULL", sessionID, userID).
		Limit(1).
		Find(&sessions).Error
	if err != nil || len(sessions) == 0 {
		return models.UserSession{}, false, err
	}
	return sessions[0], true, nil
}

func (r *SessionRepository) Touch(ctx context.Context, sessionID string, seenAt time.Time) error {
	return r.db.WithContext(ctx).Model(&models.UserSession{}).
		Where("id = ? AND revoked_at IS NULL AND last_seen_at < ?", sessionID, seenAt).
		Update("last_seen_at", seenAt).Error
}
