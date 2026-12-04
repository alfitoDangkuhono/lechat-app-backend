package interfaces

import (
	"context"

	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/request"
)

// IDeviceLinkTx is what a device-link transaction may do besides changing
// the locked link.
type IDeviceLinkTx interface {
	// LockUser reads the account row, which the transaction locked before
	// the link (see IDeviceLinkStore.Mutate); it fails for any other user.
	// The lock serialises the linked-device limit across concurrent links
	// and orders approve and consume with an identity key change.
	LockUser(userID uint) (dto.LinkUser, error)
	CountActiveLinked(userID uint) (int64, error)
	CreateSession(session models.UserSession) (models.UserSession, error)
}

// IDeviceLinkStore persists device_links.
type IDeviceLinkStore interface {
	Create(ctx context.Context, link models.DeviceLink) (models.DeviceLink, error)
	// Get returns constant.ErrDeviceLinkNotFound when there is no such link.
	Get(ctx context.Context, linkID string) (models.DeviceLink, error)
	// Mutate locks the link, lets change modify it, and saves it, all in one
	// transaction; an error from change rolls everything back. It returns
	// constant.ErrDeviceLinkNotFound when there is no such link.
	//
	// When lockUserID is not zero, that account row is locked before the
	// link and change may call tx.LockUser for it. Every transaction that
	// locks both takes them in this order (users, then device_links), as
	// PUT /keys/me does, so they cannot deadlock.
	Mutate(ctx context.Context, linkID string, lockUserID uint, change func(tx IDeviceLinkTx, link *models.DeviceLink) error) (models.DeviceLink, error)
}

// IDeviceLinkService runs the QR link state machine
// (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §4).
type IDeviceLinkService interface {
	Create(ctx context.Context, req request.CreateDeviceLinkRequest, device dto.SessionDevice) (dto.DeviceLinkCreatedDto, error)
	// Status waits up to wait for the status to change from what it is
	// when called, returning early for a status the browser acts on.
	Status(ctx context.Context, linkID string, pollToken string, wait int) (dto.DeviceLinkStatusDto, error)
	Scan(ctx context.Context, linkID string, userID uint) (dto.DeviceLinkScanDto, error)
	Approve(ctx context.Context, linkID string, userID uint, sessionID string, req request.ApproveDeviceLinkRequest) error
	Reject(ctx context.Context, linkID string, userID uint) error
	Consume(ctx context.Context, linkID string, pollToken string, device dto.SessionDevice) (dto.DeviceLinkConsumed, error)
}
