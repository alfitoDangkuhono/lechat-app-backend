package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/interfaces"

	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const avatarURLExpiry = 15 * time.Minute

var (
	ErrUnsupportedAvatarContentType = errors.New("avatar content type must be image/jpeg, image/png, or image/webp")
	ErrAvatarNotFound               = errors.New("profile avatar not found")
	ErrInvalidPeerAvatarIDs         = errors.New("user_ids must contain 1 to 100 positive ids")
)

// MaxPeerAvatarIDs caps how many users one POST /users/avatars may ask for.
const MaxPeerAvatarIDs = 100

type avatarRepository interface {
	FindProfile(ctx context.Context, userID uint) (dto.ProfileDto, error)
	UpdateAvatarURL(ctx context.Context, userID uint, avatarURL string) error
	FindVisibleAvatarKeys(ctx context.Context, requesterID uint, userIDs []uint) (map[uint]string, error)
	FindAvatarAudience(ctx context.Context, userID uint) ([]uint, error)
}

type avatarStorage interface {
	PresignUpload(ctx context.Context, key, contentType string, expires time.Duration) (*v4.PresignedHTTPRequest, error)
	PresignDownload(ctx context.Context, key string, expires time.Duration) (*v4.PresignedHTTPRequest, error)
}

type AvatarService struct {
	repository avatarRepository
	storage    avatarStorage
}

func NewAvatarService(repository avatarRepository, storage avatarStorage) interfaces.IAvatarService {
	return &AvatarService{repository: repository, storage: storage}
}

func (s *AvatarService) CreateUploadURL(ctx context.Context, userID uint, contentType string) (dto.AvatarUploadURLDto, error) {
	if userID == 0 {
		return dto.AvatarUploadURLDto{}, errors.New("invalid user ID")
	}

	contentType = strings.ToLower(strings.TrimSpace(contentType))
	extension, ok := avatarExtensions[contentType]
	if !ok {
		return dto.AvatarUploadURLDto{}, ErrUnsupportedAvatarContentType
	}

	randomKey := make([]byte, 16)
	if _, err := rand.Read(randomKey); err != nil {
		return dto.AvatarUploadURLDto{}, fmt.Errorf("generate avatar object key: %w", err)
	}
	key := fmt.Sprintf("avatars/%d/%s%s", userID, hex.EncodeToString(randomKey), extension)

	presigned, err := s.storage.PresignUpload(ctx, key, contentType, avatarURLExpiry)
	if err != nil {
		return dto.AvatarUploadURLDto{}, err
	}
	if presigned == nil || presigned.URL == "" || presigned.Method == "" {
		return dto.AvatarUploadURLDto{}, errors.New("S3 returned an incomplete upload request")
	}
	if err := s.repository.UpdateAvatarURL(ctx, userID, key); err != nil {
		return dto.AvatarUploadURLDto{}, fmt.Errorf("save profile avatar path: %w", err)
	}

	return dto.AvatarUploadURLDto{
		UploadURL: presigned.URL,
		Method:    presigned.Method,
		Headers:   presignedHeaders(presigned.SignedHeader),
		AvatarURL: key,
		ExpiresIn: int(avatarURLExpiry.Seconds()),
	}, nil
}

func (s *AvatarService) CreateDownloadURL(ctx context.Context, userID uint) (dto.AvatarDownloadURLDto, error) {
	profile, err := s.repository.FindProfile(ctx, userID)
	if err != nil {
		return dto.AvatarDownloadURLDto{}, err
	}
	if profile.AvatarURL == nil || *profile.AvatarURL == "" {
		return dto.AvatarDownloadURLDto{}, ErrAvatarNotFound
	}

	presigned, err := s.storage.PresignDownload(ctx, *profile.AvatarURL, avatarURLExpiry)
	if err != nil {
		return dto.AvatarDownloadURLDto{}, err
	}
	if presigned == nil || presigned.URL == "" {
		return dto.AvatarDownloadURLDto{}, errors.New("S3 returned an incomplete download request")
	}
	return dto.AvatarDownloadURLDto{
		DownloadURL: presigned.URL,
		ExpiresIn:   int(avatarURLExpiry.Seconds()),
	}, nil
}

func (s *AvatarService) CreatePeerDownloadURLs(ctx context.Context, requesterID uint, userIDs []uint) (dto.PeerAvatarURLsDto, error) {
	if requesterID == 0 {
		return dto.PeerAvatarURLsDto{}, errors.New("invalid user ID")
	}
	if len(userIDs) == 0 || len(userIDs) > MaxPeerAvatarIDs {
		return dto.PeerAvatarURLsDto{}, ErrInvalidPeerAvatarIDs
	}

	// Deduplicate while keeping the caller's order.
	ids := make([]uint, 0, len(userIDs))
	seen := make(map[uint]struct{}, len(userIDs))
	for _, id := range userIDs {
		if id == 0 {
			return dto.PeerAvatarURLsDto{}, ErrInvalidPeerAvatarIDs
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	keys, err := s.repository.FindVisibleAvatarKeys(ctx, requesterID, ids)
	if err != nil {
		return dto.PeerAvatarURLsDto{}, fmt.Errorf("find visible avatars: %w", err)
	}

	items := make([]dto.PeerAvatarURLDto, 0, len(ids))
	for _, id := range ids {
		item := dto.PeerAvatarURLDto{UserID: id}
		if key, ok := keys[id]; ok && key != "" {
			// A failed presign degrades to null for that user only, so one
			// bad entry never fails the whole screen.
			if presigned, err := s.storage.PresignDownload(ctx, key, avatarURLExpiry); err == nil && presigned != nil && presigned.URL != "" {
				url := presigned.URL
				item.AvatarURL = &url
			}
		}
		items = append(items, item)
	}

	return dto.PeerAvatarURLsDto{
		ExpiresIn: int(avatarURLExpiry.Seconds()),
		Items:     items,
	}, nil
}

func (s *AvatarService) AvatarAudience(ctx context.Context, userID uint) ([]uint, error) {
	return s.repository.FindAvatarAudience(ctx, userID)
}

var avatarExtensions = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
}

func presignedHeaders(headers http.Header) map[string]string {
	result := make(map[string]string)
	for name, values := range headers {
		if strings.EqualFold(name, "host") || len(values) == 0 {
			continue
		}
		result[http.CanonicalHeaderKey(name)] = strings.Join(values, ", ")
	}
	return result
}
