package interfaces

import (
	"context"
	"lechat-backend/internal/database/dto"
)

type IContacts interface {
	RequestContactByPhone(ctx context.Context, userID uint, phone string) (uint, string, error)
	AcceptContact(ctx context.Context, userID, targetID uint) error
	RejectContact(ctx context.Context, userID, targetID uint) error
	RemoveContact(ctx context.Context, userID, targetID uint) error
	ListContacts(ctx context.Context, userID uint) ([]dto.ContactDto, error)
	ListContactRequests(ctx context.Context, userID uint) ([]dto.ContactDto, error)
	FindContactPublicKeys(ctx context.Context, targetId uint) (*dto.PublicKeyDto, error)
}
