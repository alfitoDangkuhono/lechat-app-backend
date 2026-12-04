package models

import "time"

// Session kinds. A primary session holds the account's identity key (the
// phone); a linked session is a browser that received it over a QR link and
// may not change it.
const (
	SessionKindPrimary = "primary"
	SessionKindLinked  = "linked"
)

// Platforms stored on a session. Values a client sends that are not listed
// are stored as SessionPlatformUnknown rather than rejected.
const (
	SessionPlatformAndroid = "android"
	SessionPlatformIOS     = "ios"
	SessionPlatformWeb     = "web"
	SessionPlatformUnknown = "unknown"
)

// Reasons a session was revoked; also sent in the session.revoked event.
const (
	SessionRevokedLogout          = "logout"
	SessionRevokedByPrimary       = "removed_by_primary"
	SessionRevokedIdentityChanged = "identity_changed"
	SessionRevokedExpired         = "expired"
)

// UserSession is one login on one device. Its ID is the JWT "sid" claim.
type UserSession struct {
	ID            string     `gorm:"column:id;primaryKey;default:gen_random_uuid()"`
	UserID        uint       `gorm:"column:user_id"`
	Kind          string     `gorm:"column:kind"`
	DeviceName    string     `gorm:"column:device_name"`
	Platform      string     `gorm:"column:platform"`
	CreatedIP     *string    `gorm:"column:created_ip"`
	UserAgent     *string    `gorm:"column:user_agent"`
	LastSeenAt    time.Time  `gorm:"column:last_seen_at;default:CURRENT_TIMESTAMP"`
	CreatedAt     time.Time  `gorm:"column:created_at;autoCreateTime"`
	RevokedAt     *time.Time `gorm:"column:revoked_at"`
	RevokedReason *string    `gorm:"column:revoked_reason"`
}

func (UserSession) TableName() string {
	return "user_sessions"
}

// IsActive reports whether the session has not been revoked.
func (s UserSession) IsActive() bool {
	return s.RevokedAt == nil
}

// Device link states, in the order a successful link passes through them.
// Rejected, expired and consumed are final.
const (
	DeviceLinkPending  = "pending"
	DeviceLinkScanned  = "scanned"
	DeviceLinkApproved = "approved"
	DeviceLinkConsumed = "consumed"
	DeviceLinkRejected = "rejected"
	DeviceLinkExpired  = "expired"
)

// DeviceLinkTTL is how long a QR link lives from creation; approving it does
// not extend it.
const DeviceLinkTTL = 120 * time.Second

// DeviceLink is one QR login attempt from the web. The bundle fields are
// ciphertext only the browser can open; the database requires them to be
// set while the link is approved and empty in every other state.
type DeviceLink struct {
	ID                      string     `gorm:"column:id;primaryKey;default:gen_random_uuid()"`
	PollTokenHash           []byte     `gorm:"column:poll_token_hash"`
	Status                  string     `gorm:"column:status;default:pending"`
	DeviceName              string     `gorm:"column:device_name"`
	Platform                string     `gorm:"column:platform;default:web"`
	CreatedIP               *string    `gorm:"column:created_ip"`
	UserAgent               *string    `gorm:"column:user_agent"`
	UserID                  *uint      `gorm:"column:user_id"`
	ApproverSessionID       *string    `gorm:"column:approver_session_id"`
	PhoneEphemeralPublicKey *string    `gorm:"column:phone_ephemeral_public_key"`
	BundleCiphertext        *string    `gorm:"column:bundle_ciphertext"`
	BundleIV                *string    `gorm:"column:bundle_iv"`
	LinkedSessionID         *string    `gorm:"column:linked_session_id"`
	ExpiresAt               time.Time  `gorm:"column:expires_at"`
	ScannedAt               *time.Time `gorm:"column:scanned_at"`
	ApprovedAt              *time.Time `gorm:"column:approved_at"`
	ConsumedAt              *time.Time `gorm:"column:consumed_at"`
	CreatedAt               time.Time  `gorm:"column:created_at;autoCreateTime"`
}

func (DeviceLink) TableName() string {
	return "device_links"
}

// MaxLinkedDevices is how many linked (web) sessions one account may have
// active at once.
const MaxLinkedDevices = 5

// EffectiveStatus is the link's status as clients must see it at now: an
// open link past its expiry is expired even before the cleanup job marks it.
func (l DeviceLink) EffectiveStatus(now time.Time) string {
	switch l.Status {
	case DeviceLinkPending, DeviceLinkScanned, DeviceLinkApproved:
		if !now.Before(l.ExpiresAt) {
			return DeviceLinkExpired
		}
	}
	return l.Status
}

// ClearBundle drops the key material; done whenever a link leaves the
// approved state.
func (l *DeviceLink) ClearBundle() {
	l.PhoneEphemeralPublicKey = nil
	l.BundleCiphertext = nil
	l.BundleIV = nil
}

// IsOpen reports whether the link can still change state: not in a final
// state and not past its expiry at now.
func (l DeviceLink) IsOpen(now time.Time) bool {
	switch l.Status {
	case DeviceLinkPending, DeviceLinkScanned, DeviceLinkApproved:
		return now.Before(l.ExpiresAt)
	default:
		return false
	}
}
