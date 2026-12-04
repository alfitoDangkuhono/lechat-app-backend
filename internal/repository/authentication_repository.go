package repository

import (
	"context"
	"errors"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/request"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AuthenticationRepository struct {
	db *gorm.DB
}

func NewAuthenticationRepository(db *gorm.DB) *AuthenticationRepository {
	return &AuthenticationRepository{db: db}
}

func (repo *AuthenticationRepository) CreateUser(ctx context.Context, user models.Users) (models.Users, error) {
	err := repo.db.WithContext(ctx).Create(&user).Error

	if err != nil {
		return user, err
	}
	return user, err
}

func (r *AuthenticationRepository) FindEmailLogin(ctx context.Context, email string) (dto.LoginDto, error) {
	var login dto.LoginDto

	err := r.db.WithContext(ctx).Table("users").
		Select("id", "username", "email", "password").
		Where("email = ?", email).
		Take(&login).Error // Take (not Scan) so a missing email yields gorm.ErrRecordNotFound

	return login, err
}

func (r *AuthenticationRepository) FindProfile(ctx context.Context, userID uint) (dto.ProfileDto, error) {
	var profile dto.ProfileDto
	err := r.db.WithContext(ctx).Model(&models.Users{}).
		Select("id", "username", "email", "first_name", "last_name", "phone", "created_at", "updated_at", "about", "avatar_url", "public_key").
		Where("id = ?", userID).
		Take(&profile).Error
	return profile, err
}

func (r *AuthenticationRepository) UpdateAvatarURL(ctx context.Context, userID uint, avatarURL string) error {
	result := r.db.WithContext(ctx).Model(&models.Users{}).
		Where("id = ?", userID).
		Update("avatar_url", avatarURL)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (r *AuthenticationRepository) UpdateProfile(ctx context.Context, UserId uint, req request.ProfileRequest) (dto.ProfileDto, error) {
	var profile dto.ProfileDto
	err := r.db.WithContext(ctx).Model(&models.Users{}).
		Where("id = ?", UserId).
		Updates(models.Users{
			FirstName: req.FirstName,
			LastName:  req.LastName,
			Phone:     req.Phone,
			About:     req.About,
		}).Error

	if err != nil {
		return profile, err
	}

	err = r.db.WithContext(ctx).Model(&models.Users{}).
		Select("id", "username", "email", "first_name", "last_name", "phone", "created_at", "updated_at", "about", "avatar_url", "public_key").
		Where("id = ?", UserId).
		Take(&profile).Error

	return profile, err
}

// PublicKeyUpdate is the outcome of UpdatePublicKeys.
type PublicKeyUpdate struct {
	Key dto.PublicKeyDto
	// Replaced is true when an existing identity key was replaced by a
	// different one (not on a first publish, not on a re-upload).
	Replaced bool
	// RevokedSessions are the linked sessions revoked because the key was
	// replaced; the caller must finish their revocation after commit.
	RevokedSessions []models.UserSession
	// ExpiredLinks counts approved device links expired because their
	// bundle carries the old key.
	ExpiredLinks int64
}

// UpdatePublicKeys stores the account's identity public key. Re-uploading
// the current key changes nothing. Replacing an existing key, in the same
// transaction, revokes every linked session (reason identity_changed: they
// hold the old private key) and expires approved device links (their bundle
// carries the old key, and is dropped).
//
// The users row is locked first. Device-link approve and consume lock the
// same row before the link, so the two cannot deadlock, and a consume
// waiting on this transaction finds its link expired.
func (r *AuthenticationRepository) UpdatePublicKeys(ctx context.Context, userId uint, req request.UpdatePublicKeysRequest) (PublicKeyUpdate, error) {
	var update PublicKeyUpdate
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct{ PublicKey *string }
		err := tx.Model(&models.Users{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("public_key").Where("id = ?", userId).Take(&current).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return constant.ErrNotRecordUpdate
		}
		if err != nil {
			return err
		}

		// No-op when the key is unchanged: key.updated_at must only move when
		// the public key actually changes, never because of a re-upload.
		if current.PublicKey != nil && *current.PublicKey == req.PublicKey {
			update.Key, err = findPublicKey(tx, userId)
			return err
		}

		result := tx.Model(&models.Users{}).
			Where("id = ?", userId).
			Updates(map[string]interface{}{
				"public_key":            req.PublicKey,
				"public_key_updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return constant.ErrNotRecordUpdate
		}

		if current.PublicKey != nil {
			update.Replaced = true
			if update.RevokedSessions, err = revokeSessions(tx, userId, "", true, models.SessionRevokedIdentityChanged); err != nil {
				return err
			}
			expired := tx.Exec(`
				UPDATE device_links
				   SET status = 'expired',
				       bundle_ciphertext = NULL,
				       bundle_iv = NULL,
				       phone_ephemeral_public_key = NULL
				 WHERE user_id = ? AND status = 'approved'`, userId)
			if expired.Error != nil {
				return expired.Error
			}
			update.ExpiredLinks = expired.RowsAffected
		}

		update.Key, err = findPublicKey(tx, userId)
		return err
	})
	if err != nil {
		return PublicKeyUpdate{}, err
	}
	return update, nil
}

func (r *AuthenticationRepository) findPublicKey(ctx context.Context, userId uint) (dto.PublicKeyDto, error) {
	return findPublicKey(r.db.WithContext(ctx), userId)
}

// findPublicKey reads the key on db, which may be a transaction.
func findPublicKey(db *gorm.DB, userId uint) (dto.PublicKeyDto, error) {
	var publicKeyDto dto.PublicKeyDto
	err := db.Model(&models.Users{}).
		Select("public_key", "COALESCE(public_key_updated_at, updated_at) AS updated_at").
		Where("id = ? AND public_key IS NOT NULL", userId).
		Take(&publicKeyDto).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return dto.PublicKeyDto{}, gorm.ErrRecordNotFound
	}
	return publicKeyDto, err
}

func (r *AuthenticationRepository) FindPublicKeyByUserID(ctx context.Context, userID uint) (dto.PublicKeyDto, error) {
	return r.findPublicKey(ctx, userID)
}

// avatarVisibilitySQL is true when requester (first two ?) may see user u's
// avatar: u is the requester, the pair has an accepted or pending contact row
// (either direction), or both are active members of at least one conversation.
const avatarVisibilitySQL = `(
	u.id = ?
	OR EXISTS (SELECT 1 FROM contacts c
	           WHERE c.user_low  = LEAST(?::bigint, u.id)
	             AND c.user_high = GREATEST(?::bigint, u.id)
	             AND c.status IN ('accepted', 'pending'))
	OR EXISTS (SELECT 1 FROM conversations_members m1
	           JOIN conversations_members m2 ON m2.conversation_id = m1.conversation_id
	           WHERE m1.user_id = ? AND m1.left_at IS NULL
	             AND m2.user_id = u.id AND m2.left_at IS NULL)
)`

// FindVisibleAvatarKeys returns the stored avatar object key of every user in
// userIDs that has an avatar and that requesterID may see. Users that do not
// exist, have no avatar or are not visible are simply absent from the map.
func (r *AuthenticationRepository) FindVisibleAvatarKeys(ctx context.Context, requesterID uint, userIDs []uint) (map[uint]string, error) {
	result := make(map[uint]string, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}

	var rows []struct {
		ID        uint
		AvatarURL string
	}
	err := r.db.WithContext(ctx).Raw(`
SELECT u.id, u.avatar_url
FROM users u
WHERE u.id IN ?
  AND u.avatar_url IS NOT NULL AND u.avatar_url <> ''
  AND `+avatarVisibilitySQL,
		userIDs, requesterID, requesterID, requesterID, requesterID,
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.ID] = row.AvatarURL
	}
	return result, nil
}

// FindAvatarAudience returns the other users allowed to see userID's avatar:
// accepted or pending contacts and fellow active conversation members.
func (r *AuthenticationRepository) FindAvatarAudience(ctx context.Context, userID uint) ([]uint, error) {
	var ids []uint
	err := r.db.WithContext(ctx).Raw(`
SELECT CASE WHEN c.user_low = ? THEN c.user_high ELSE c.user_low END AS id
FROM contacts c
WHERE (c.user_low = ? OR c.user_high = ?)
  AND c.status IN ('accepted', 'pending')
UNION
SELECT m2.user_id AS id
FROM conversations_members m1
JOIN conversations_members m2 ON m2.conversation_id = m1.conversation_id
WHERE m1.user_id = ? AND m1.left_at IS NULL
  AND m2.left_at IS NULL AND m2.user_id <> ?`,
		userID, userID, userID, userID, userID,
	).Scan(&ids).Error
	return ids, err
}
