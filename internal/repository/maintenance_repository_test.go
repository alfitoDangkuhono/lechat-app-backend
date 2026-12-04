package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"lechat-backend/internal/database/models"
)

// The cleanup statements act on the whole table, and other packages' tests
// may share the database, so this test dates its own rows in the past and
// runs with the real time instead of moving time forward.
func TestMaintenanceRepositoryCleansUpAgainstDatabase(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()

	user := models.Users{Username: "maintenance", Email: "maintenance@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.WithContext(ctx).Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	now := time.Now()
	insert := func(status string, expiresAt, createdAt time.Time, bundle bool) string {
		t.Helper()
		hash := make([]byte, 32)
		_, _ = rand.Read(hash)
		var userID *int64
		if status != models.DeviceLinkPending {
			id := int64(user.Id)
			userID = &id
		}
		var ciphertext, iv, ephemeral *string
		if bundle {
			c, i, e := "CIPHERTEXT-AT-REST", "IV-AT-REST", "EPHEMERAL-AT-REST"
			ciphertext, iv, ephemeral = &c, &i, &e
		}
		var id string
		err := db.WithContext(ctx).Raw(`
			INSERT INTO device_links (poll_token_hash, status, device_name, user_id, bundle_ciphertext, bundle_iv,
			                          phone_ephemeral_public_key, expires_at, created_at)
			VALUES (decode(?, 'hex'), ?, 'Chrome di Windows', ?, ?, ?, ?, ?, ?) RETURNING id`,
			hex.EncodeToString(hash), status, userID, ciphertext, iv, ephemeral, expiresAt, createdAt).Scan(&id).Error
		if err != nil {
			t.Fatalf("insert %s link: %v", status, err)
		}
		t.Cleanup(func() { db.Exec("DELETE FROM device_links WHERE id = ?", id) })
		return id
	}
	expired := now.Add(-time.Minute)
	approvedPastExpiry := insert(models.DeviceLinkApproved, expired, now.Add(-3*time.Minute), true)
	pendingPastExpiry := insert(models.DeviceLinkPending, expired, now.Add(-3*time.Minute), false)
	scannedPastExpiry := insert(models.DeviceLinkScanned, expired, now.Add(-3*time.Minute), false)
	stillOpen := insert(models.DeviceLinkApproved, now.Add(time.Minute), now, true)
	oldConsumed := insert(models.DeviceLinkConsumed, now.Add(-25*time.Hour), now.Add(-25*time.Hour), false)
	oldExpired := insert(models.DeviceLinkExpired, now.Add(-25*time.Hour), now.Add(-25*time.Hour), false)
	recentRejected := insert(models.DeviceLinkRejected, expired, now.Add(-time.Hour), false)
	// Expired more than a day ago yet never marked: one run marks it, the
	// next deletes it.
	oldOpen := insert(models.DeviceLinkPending, now.Add(-25*time.Hour), now.Add(-25*time.Hour), false)

	revoked := []struct {
		id      string
		expires time.Time
	}{{"maintenance-expired-jti", now.Add(-time.Second)}, {"maintenance-live-jti", now.Add(time.Hour)}}
	for _, r := range revoked {
		if err := db.Exec("INSERT INTO token_revocations (token_id, expires_at) VALUES (?, ?)", r.id, r.expires).Error; err != nil {
			t.Fatalf("insert revocation: %v", err)
		}
		id := r.id
		t.Cleanup(func() { db.Exec("DELETE FROM token_revocations WHERE token_id = ?", id) })
	}

	repo := NewMaintenanceRepository(db)
	if n, err := repo.ExpireDeviceLinks(ctx, now); err != nil || n < 4 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if n, err := repo.DeleteClosedDeviceLinks(ctx, now.Add(-24*time.Hour)); err != nil || n < 3 {
		t.Fatalf("delete links: %d %v", n, err)
	}
	if n, err := repo.DeleteExpiredTokenRevocations(ctx, now); err != nil || n < 1 {
		t.Fatalf("delete revocations: %d %v", n, err)
	}

	load := func(id string) (models.DeviceLink, bool) {
		var link models.DeviceLink
		err := db.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&link).Error
		if err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		return link, link.ID != ""
	}
	for _, id := range []string{approvedPastExpiry, pendingPastExpiry, scannedPastExpiry} {
		link, found := load(id)
		if !found || link.Status != models.DeviceLinkExpired || link.BundleCiphertext != nil || link.BundleIV != nil || link.PhoneEphemeralPublicKey != nil {
			t.Errorf("link past expiry = %#v (found %v), want expired with no bundle", link, found)
		}
	}
	if link, found := load(stillOpen); !found || link.Status != models.DeviceLinkApproved || link.BundleCiphertext == nil {
		t.Errorf("open link was touched: %#v", link)
	}
	if link, found := load(recentRejected); !found || link.Status != models.DeviceLinkRejected {
		t.Errorf("recent closed link must be kept a day: %#v", link)
	}
	for _, id := range []string{oldConsumed, oldExpired, oldOpen} {
		if _, found := load(id); found {
			t.Errorf("link %s older than a day was not deleted", id)
		}
	}

	var left []string
	db.Raw("SELECT token_id FROM token_revocations WHERE token_id LIKE 'maintenance-%' ORDER BY token_id").Scan(&left)
	if len(left) != 1 || left[0] != "maintenance-live-jti" {
		t.Errorf("revocations left = %v", left)
	}

	var atRest int64
	db.Raw("SELECT count(*) FROM device_links WHERE bundle_ciphertext IS NOT NULL AND (status <> 'approved' OR expires_at <= ?)", now).Scan(&atRest)
	if atRest != 0 {
		t.Errorf("%d bundles still at rest after cleanup", atRest)
	}
}
