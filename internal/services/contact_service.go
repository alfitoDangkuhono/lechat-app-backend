package services

import (
	"context"
	"math"
	"strings"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/repository"
)

type ContactService struct {
	contactRepository *repository.ContactRepository
}

func NewContactService(contactRepository *repository.ContactRepository) interfaces.IContacts {
	return &ContactService{contactRepository: contactRepository}
}

func (s *ContactService) RequestContactByPhone(ctx context.Context, userID uint, phone string) (uint, string, error) {
	phone = strings.TrimSpace(phone)
	if userID == 0 || phone == "" || len(phone) < 10 {
		return 0, "", constant.ErrChatInvalidRequest
	}
	return s.contactRepository.RequestContactByPhone(ctx, userID, phone)
}

func (s *ContactService) AcceptContact(ctx context.Context, userID, targetID uint) error {
	if !validContactPair(userID, targetID) {
		return constant.ErrChatInvalidRequest
	}
	return s.contactRepository.AcceptContact(ctx, userID, targetID)
}

func (s *ContactService) RejectContact(ctx context.Context, userID, targetID uint) error {
	if !validContactPair(userID, targetID) {
		return constant.ErrChatInvalidRequest
	}
	return s.contactRepository.RejectContact(ctx, userID, targetID)
}

func (s *ContactService) RemoveContact(ctx context.Context, userID, targetID uint) error {
	if !validContactPair(userID, targetID) {
		return constant.ErrChatInvalidRequest
	}
	return s.contactRepository.RemoveContact(ctx, userID, targetID)
}

func (s *ContactService) ListContacts(ctx context.Context, userID uint) ([]dto.ContactDto, error) {
	return s.contactRepository.ListContacts(ctx, userID)
}

func (s *ContactService) ListContactRequests(ctx context.Context, userID uint) ([]dto.ContactDto, error) {
	return s.contactRepository.ListContactRequests(ctx, userID)
}

func validContactPair(userID, targetID uint) bool {
	return userID > 0 && targetID > 0 && userID != targetID &&
		uint64(userID) <= math.MaxInt64 && uint64(targetID) <= math.MaxInt64
}

func (s *ContactService) FindContactPublicKeys(ctx context.Context, targetId uint) (*dto.PublicKeyDto, error) {
	if targetId == 0 {
		return nil, constant.ErrChatInvalidRequest
	}
	return s.contactRepository.FindContactPublicKeys(ctx, targetId)
}
