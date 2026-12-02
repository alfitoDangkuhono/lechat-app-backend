package interfaces

import (
	"context"
	"lechat-backend/internal/database/dto"
)

type IAvatarService interface {
	CreateUploadURL(ctx context.Context, userID uint, contentType string) (dto.AvatarUploadURLDto, error)
	CreateDownloadURL(ctx context.Context, userID uint) (dto.AvatarDownloadURLDto, error)
	// CreatePeerDownloadURLs presigns the avatars of userIDs that requesterID
	// may see. It returns exactly one item per distinct requested id.
	CreatePeerDownloadURLs(ctx context.Context, requesterID uint, userIDs []uint) (dto.PeerAvatarURLsDto, error)
	// AvatarAudience lists the other users allowed to see userID's avatar.
	AvatarAudience(ctx context.Context, userID uint) ([]uint, error)
}
