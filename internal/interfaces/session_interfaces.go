package interfaces

import (
	"context"
	"time"

	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
)

// ISessionStore persists user_sessions rows.
type ISessionStore interface {
	Create(ctx context.Context, session models.UserSession) (models.UserSession, error)
	// IsActive reports whether sessionID exists, belongs to userID and has
	// not been revoked.
	IsActive(ctx context.Context, sessionID string, userID uint) (bool, error)
	// Touch sets last_seen_at of an active session.
	Touch(ctx context.Context, sessionID string, seenAt time.Time) error
	// RevokeForUser revokes, in one statement, the active sessions of
	// userID that are sessionID (when not empty) or, when includeLinked,
	// of kind linked. It returns the sessions it revoked (id and kind).
	RevokeForUser(ctx context.Context, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error)
	// ListActive returns userID's active sessions, primary ones first, then
	// most recently seen first.
	ListActive(ctx context.Context, userID uint) ([]models.UserSession, error)
	// FindActive returns userID's active session sessionID; found is false
	// when there is none (another user's, revoked or unknown).
	FindActive(ctx context.Context, userID uint, sessionID string) (session models.UserSession, found bool, err error)
}

// ISessionService starts sessions; every issued token pair belongs to one.
type ISessionService interface {
	Start(ctx context.Context, userID uint, kind string, device dto.SessionDevice) (models.UserSession, error)
	// Revoke revokes like ISessionStore.RevokeForUser and makes this
	// process refuse the revoked sessions at once.
	Revoke(ctx context.Context, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error)
	ISessionRevocations

	// ListDevices returns userID's active sessions (GET /devices).
	ListDevices(ctx context.Context, userID uint) ([]models.UserSession, error)
	// RemoveDevice revokes userID's linked session sessionID with reason
	// removed_by_primary. constant.ErrDeviceNotFound when it is not an
	// active session of userID; constant.ErrCannotRevokePrimary for a
	// primary session, which only ends by logout.
	RemoveDevice(ctx context.Context, userID uint, sessionID string) error
	// RemoveLinkedDevices revokes all of userID's linked sessions and
	// returns how many there were.
	RemoveLinkedDevices(ctx context.Context, userID uint) (int, error)
}

// ISessionRevocations finishes revocations committed by a transaction that
// is not ISessionService.Revoke's own (PUT /keys/me revokes linked sessions
// together with the key change): this process refuses the sessions at once
// and their sockets get session.revoked and close 4001.
type ISessionRevocations interface {
	AfterRevoke(userID uint, reason string, sessions []models.UserSession)
}

// ISessionNotifier pushes session changes to connected clients.
type ISessionNotifier interface {
	// SessionsRevoked runs after sessions were revoked (and committed).
	SessionsRevoked(userID uint, reason string, sessions []models.UserSession)
	// DeviceLinked runs after a linked session was created (and committed).
	DeviceLinked(userID uint, session models.UserSession)
}

// ISessionValidator answers, for every authenticated request, whether the
// session a token was issued for is still active.
type ISessionValidator interface {
	IsSessionActive(ctx context.Context, sessionID string, userID uint) (bool, error)
	// MarkSessionSeen records activity on an active session without
	// blocking the request.
	MarkSessionSeen(sessionID string)
	// MarkSessionRevoked makes this process reject sessionID immediately
	// instead of after the cache entry expires. Call it after the revoke
	// is committed.
	MarkSessionRevoked(sessionID string)
}
