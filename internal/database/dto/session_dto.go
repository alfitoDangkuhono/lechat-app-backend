package dto

import "time"

// SessionInfoDto tells a client which session its token belongs to. ID is
// null for a token issued before sessions existed.
type SessionInfoDto struct {
	ID   *string `json:"id"`
	Kind string  `json:"kind"`
}

// DeviceDto is one active session in GET /devices. Current marks the
// session of the token that asked; created_ip is never shown.
type DeviceDto struct {
	SessionID  string    `json:"session_id"`
	Kind       string    `json:"kind"`
	DeviceName string    `json:"device_name"`
	Platform   string    `json:"platform"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	Current    bool      `json:"current"`
}

// SessionDevice describes the device a session is started on. Name and
// Platform are what the client sent (may be empty); UserAgent and IP come
// from the request.
type SessionDevice struct {
	Name      string
	Platform  string
	UserAgent string
	IP        string
}
