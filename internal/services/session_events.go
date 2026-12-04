package services

import (
	"time"

	"lechat-backend/internal/database/models"
)

// Realtime event types about sessions and linked devices
// (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §6.2).
const (
	RealtimeEventSessionRevoked = "session.revoked"
	RealtimeEventDeviceLinked   = "device.linked"
	RealtimeEventDeviceRemoved  = "device.removed"
)

// sessionRealtimeEvent has the same JSON shape as the controllers' realtime
// events: {"type": ..., "data": ...}.
type sessionRealtimeEvent struct {
	Type string      `json:"type"`
	Data interface{} `json:"data,omitempty"`
}

type SessionRevokedEventData struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

type DeviceLinkedEventData struct {
	SessionID  string    `json:"session_id"`
	DeviceName string    `json:"device_name"`
	Platform   string    `json:"platform"`
	CreatedAt  time.Time `json:"created_at"`
}

// RealtimeSessionNotifier tells connected sockets about session changes.
type RealtimeSessionNotifier struct {
	hub *RealtimeHub
}

func NewRealtimeSessionNotifier(hub *RealtimeHub) *RealtimeSessionNotifier {
	return &RealtimeSessionNotifier{hub: hub}
}

// SessionsRevoked closes the sockets of each revoked session after sending
// it session.revoked, and tells the user's primary sockets when a linked
// device was removed.
func (n *RealtimeSessionNotifier) SessionsRevoked(userID uint, reason string, sessions []models.UserSession) {
	for _, session := range sessions {
		data := SessionRevokedEventData{SessionID: session.ID, Reason: reason}
		_, _ = n.hub.CloseSession(session.ID, sessionRealtimeEvent{Type: RealtimeEventSessionRevoked, Data: data})
		if session.Kind == models.SessionKindLinked {
			_ = n.hub.SendUserPrimary(userID, sessionRealtimeEvent{Type: RealtimeEventDeviceRemoved, Data: data})
		}
	}
}

// DeviceLinked tells the user's primary sockets that a linked session was
// created.
func (n *RealtimeSessionNotifier) DeviceLinked(userID uint, session models.UserSession) {
	_ = n.hub.SendUserPrimary(userID, sessionRealtimeEvent{Type: RealtimeEventDeviceLinked, Data: DeviceLinkedEventData{
		SessionID:  session.ID,
		DeviceName: session.DeviceName,
		Platform:   session.Platform,
		CreatedAt:  session.CreatedAt,
	}})
}
