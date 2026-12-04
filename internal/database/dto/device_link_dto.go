package dto

import "time"

type DeviceLinkCreatedDto struct {
	LinkID     string    `json:"link_id"`
	PollToken  string    `json:"poll_token"`
	ExpiresAt  time.Time `json:"expires_at"`
	TTLSeconds int       `json:"ttl_seconds"`
}

type DeviceLinkStatusDto struct {
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
}

// DeviceLinkScanDto is what the phone shows on its confirmation sheet.
type DeviceLinkScanDto struct {
	LinkID         string    `json:"link_id"`
	DeviceName     string    `json:"device_name"`
	Platform       string    `json:"platform"`
	CreatedIP      *string   `json:"created_ip"`
	ApproxLocation *string   `json:"approx_location"`
	ExpiresAt      time.Time `json:"expires_at"`
}

type DeviceLinkUserDto struct {
	ID       uint   `json:"id"`
	Username string `json:"username"`
}

// DeviceLinkConsumeDto is the browser's sign-in: tokens of the new linked
// session plus the bundle, which leaves the server with this response.
type DeviceLinkConsumeDto struct {
	Token                   string            `json:"token"`
	RefreshToken            string            `json:"refresh_token"`
	SessionID               string            `json:"session_id"`
	User                    DeviceLinkUserDto `json:"user"`
	PhoneEphemeralPublicKey string            `json:"phone_ephemeral_public_key"`
	Ciphertext              string            `json:"ciphertext"`
	IV                      string            `json:"iv"`
}

// DeviceLinkConsumed is what consuming a link yields before tokens are
// issued.
type DeviceLinkConsumed struct {
	Session                 SessionRef
	User                    DeviceLinkUserDto
	Email                   string
	PhoneEphemeralPublicKey string
	Ciphertext              string
	IV                      string
}

// SessionRef names a session without importing models into the DTO layer.
type SessionRef struct {
	ID         string
	Kind       string
	DeviceName string
	Platform   string
	CreatedAt  time.Time
}

// LinkUser is the account row a link transaction locks.
type LinkUser struct {
	Username  string
	Email     string
	PublicKey *string
}
