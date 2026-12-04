package repository

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// MaintenanceRepository holds the periodic cleanup statements. Each is a
// single idempotent statement, so running the job on several instances at
// once is harmless.
type MaintenanceRepository struct {
	db *gorm.DB
}

func NewMaintenanceRepository(db *gorm.DB) *MaintenanceRepository {
	return &MaintenanceRepository{db: db}
}

// ExpireDeviceLinks marks open links past their expiry as expired and drops
// their key material in the same statement (chk_device_links_bundle_state
// allows a bundle only while a link is approved).
func (r *MaintenanceRepository) ExpireDeviceLinks(ctx context.Context, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Exec(`
		UPDATE device_links
		   SET status = 'expired',
		       bundle_ciphertext = NULL,
		       bundle_iv = NULL,
		       phone_ephemeral_public_key = NULL
		 WHERE status IN ('pending', 'scanned', 'approved')
		   AND expires_at <= ?`, now)
	return result.RowsAffected, result.Error
}

// DeleteClosedDeviceLinks removes finished links created before cutoff.
func (r *MaintenanceRepository) DeleteClosedDeviceLinks(ctx context.Context, cutoff time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Exec(`
		DELETE FROM device_links
		 WHERE status IN ('consumed', 'rejected', 'expired')
		   AND created_at < ?`, cutoff)
	return result.RowsAffected, result.Error
}

// DeleteExpiredTokenRevocations removes revocations of tokens that have
// expired on their own and so no longer need a record.
func (r *MaintenanceRepository) DeleteExpiredTokenRevocations(ctx context.Context, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Exec(`DELETE FROM token_revocations WHERE expires_at < ?`, now)
	return result.RowsAffected, result.Error
}
