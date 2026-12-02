package services

import (
	"context"
	"encoding/base64"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/request"
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const (
	gcmNonceSize        = 12
	maxCiphertextBytes  = 48 * 1024
	maxGroupKeyBatch    = 250
	sendMessageWindow   = 10 * time.Second
	sendMessageMaxBurst = 30
	groupKeyWindow      = time.Minute
	groupKeyMaxBurst    = 10
)

type ChatService struct {
	chatRepository *repository.ChatRepository
	sendLimiter    *messageRateLimiter
	keyLimiter     *messageRateLimiter
}

func NewChatService(chatRepository *repository.ChatRepository) interfaces.IChat {
	return &ChatService{
		chatRepository: chatRepository,
		sendLimiter:    newMessageRateLimiter(sendMessageWindow, sendMessageMaxBurst),
		keyLimiter:     newMessageRateLimiter(groupKeyWindow, groupKeyMaxBurst),
	}
}

type messageRateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	limit   int
	buckets map[uint]*rateBucket
}

type rateBucket struct {
	count int
	reset time.Time
}

func newMessageRateLimiter(window time.Duration, limit int) *messageRateLimiter {
	return &messageRateLimiter{
		window:  window,
		limit:   limit,
		buckets: make(map[uint]*rateBucket),
	}
}

func (l *messageRateLimiter) allow(userID uint) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	bucket, ok := l.buckets[userID]
	if !ok || now.After(bucket.reset) {
		if len(l.buckets) >= 100_000 {
			l.buckets = make(map[uint]*rateBucket, len(l.buckets)/2+1)
		}
		bucket = &rateBucket{reset: now.Add(l.window)}
		l.buckets[userID] = bucket
	}
	if bucket.count >= l.limit {
		return false
	}
	bucket.count++
	return true
}

func (s *ChatService) CreateConversation(ctx context.Context, userID uint, req request.CreateConversationRequest) (dto.ConversationCreationDto, error) {
	if req.Type != "direct" && req.Type != "group" {
		return dto.ConversationCreationDto{}, constant.ErrChatInvalidRequest
	}

	memberSet := map[uint]struct{}{userID: {}}
	for _, memberID := range req.MemberIDs {
		if memberID == 0 || uint64(memberID) > math.MaxInt64 {
			return dto.ConversationCreationDto{}, constant.ErrChatInvalidRequest
		}
		if req.Type == "group" && memberID == userID {
			return dto.ConversationCreationDto{}, constant.ErrChatInvalidRequest
		}
		memberSet[memberID] = struct{}{}
	}

	memberIDs := make([]uint, 0, len(memberSet))
	for memberID := range memberSet {
		memberIDs = append(memberIDs, memberID)
	}
	sort.Slice(memberIDs, func(i, j int) bool { return memberIDs[i] < memberIDs[j] })

	if (req.Type == "direct" && len(memberIDs) != 2) ||
		(req.Type == "group" && len(memberIDs) < 2) {
		return dto.ConversationCreationDto{}, constant.ErrChatInvalidRequest
	}
	if req.Type == "direct" {
		req.Title = nil
	} else if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			req.Title = nil
		} else {
			req.Title = &title
		}
	}
	if req.Type == "group" && req.Title == nil {
		title := "Grup baru"
		req.Title = &title
	}

	conversationID, created, err := s.chatRepository.CreateConversation(ctx, userID, req, memberIDs)
	if err != nil {
		return dto.ConversationCreationDto{}, err
	}
	conversation, err := s.chatRepository.GetConversation(ctx, userID, conversationID)
	if err != nil {
		return dto.ConversationCreationDto{}, err
	}
	return dto.ConversationCreationDto{Conversation: conversation, Created: created}, nil
}

func (s *ChatService) ListConversations(ctx context.Context, userID uint) ([]dto.ConversationDto, error) {
	return s.chatRepository.ListConversations(ctx, userID)
}

func (s *ChatService) ListGroupMembers(ctx context.Context, userID uint, conversationID string) ([]dto.ConversationMemberDto, error) {
	return s.chatRepository.ListGroupMembers(ctx, userID, conversationID)
}

func (s *ChatService) ListMessages(ctx context.Context, userID uint, conversationID, beforeID string, limit int) ([]dto.MessageDto, error) {
	if limit < 1 || limit > 100 {
		return nil, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.ListMessages(ctx, userID, conversationID, beforeID, limit)
}

func (s *ChatService) SendMessage(ctx context.Context, userID uint, conversationID string, req request.SendMessageRequest) (dto.MessageDto, error) {
	if req.Type != "text" {
		return dto.MessageDto{}, constant.ErrChatInvalidRequest
	}
	hasBody := strings.TrimSpace(req.Body) != ""
	hasEncryption := req.EncryptionVersion != nil || req.Ciphertext != nil || req.IV != nil || req.KeyVersion != nil
	if !hasBody && !hasEncryption {
		return dto.MessageDto{}, constant.ErrChatInvalidRequest
	}
	if req.ReplyToMessageID != nil && !uuidPattern.MatchString(*req.ReplyToMessageID) {
		return dto.MessageDto{}, constant.ErrChatInvalidReply
	}

	// Conversation type is resolved from the database, never trusted from the client payload.
	conversationType, err := s.chatRepository.ConversationType(ctx, userID, conversationID)
	if err != nil {
		return dto.MessageDto{}, err
	}

	switch conversationType {
	case "direct":
		if err := ValidateDirectEncryptedMessage(req, hasBody); err != nil {
			return dto.MessageDto{}, err
		}
	case "group":
		if hasEncryption {
			if err := ValidateGroupEncryptedMessage(req, hasBody); err != nil {
				return dto.MessageDto{}, err
			}
		} else if !hasBody {
			return dto.MessageDto{}, constant.ErrChatInvalidRequest
		}
	default:
		return dto.MessageDto{}, constant.ErrChatInvalidRequest
	}

	if !s.sendLimiter.allow(userID) {
		return dto.MessageDto{}, constant.ErrRateLimited
	}
	return s.chatRepository.SendMessage(ctx, userID, conversationID, req)
}

// canonicalBase64 rejects non-canonical input (missing padding, base64url
// alphabet, dirty trailing bits) so ciphertext/IV round-trip byte-identically.
var canonicalBase64 = base64.StdEncoding.Strict()

// ValidateDirectEncryptedMessage enforces the direct-chat E2EE payload
// contract: no plaintext body alongside encryption fields, encryption_version
// must be 1, ciphertext between 16..max bytes, IV exactly 12 bytes, all in
// canonical standard base64.
func ValidateDirectEncryptedMessage(req request.SendMessageRequest, hasBody bool) error {
	if hasBody {
		return constant.ErrChatEncryptionRequired
	}
	if req.KeyVersion != nil {
		return constant.ErrChatInvalidRequest
	}
	if req.EncryptionVersion == nil || *req.EncryptionVersion != 1 ||
		req.Ciphertext == nil || strings.TrimSpace(*req.Ciphertext) == "" ||
		req.IV == nil || strings.TrimSpace(*req.IV) == "" {
		return constant.ErrChatEncryptionRequired
	}
	ciphertext, err := canonicalBase64.DecodeString(*req.Ciphertext)
	if err != nil {
		return constant.ErrChatInvalidRequest
	}
	if len(ciphertext) < 16 || len(ciphertext) > maxCiphertextBytes {
		if len(ciphertext) > maxCiphertextBytes {
			return constant.ErrPayloadTooLarge
		}
		return constant.ErrChatInvalidRequest
	}
	iv, err := canonicalBase64.DecodeString(*req.IV)
	if err != nil || len(iv) != gcmNonceSize {
		return constant.ErrChatInvalidRequest
	}
	return nil
}

// ValidateGroupEncryptedMessage enforces the group-chat E2EE payload contract:
// the same rules as direct plus a required key_version >= 1; the combination of
// plaintext body and ciphertext is rejected.
func ValidateGroupEncryptedMessage(req request.SendMessageRequest, hasBody bool) error {
	if hasBody {
		return constant.ErrChatInvalidRequest
	}
	if req.EncryptionVersion == nil || *req.EncryptionVersion != 1 ||
		req.KeyVersion == nil || *req.KeyVersion < 1 ||
		req.Ciphertext == nil || strings.TrimSpace(*req.Ciphertext) == "" ||
		req.IV == nil || strings.TrimSpace(*req.IV) == "" {
		return constant.ErrChatInvalidRequest
	}
	ciphertext, err := canonicalBase64.DecodeString(*req.Ciphertext)
	if err != nil {
		return constant.ErrChatInvalidRequest
	}
	if len(ciphertext) < 16 || len(ciphertext) > maxCiphertextBytes {
		if len(ciphertext) > maxCiphertextBytes {
			return constant.ErrPayloadTooLarge
		}
		return constant.ErrChatInvalidRequest
	}
	iv, err := canonicalBase64.DecodeString(*req.IV)
	if err != nil || len(iv) != gcmNonceSize {
		return constant.ErrChatInvalidRequest
	}
	return nil
}

func (s *ChatService) AckMessages(ctx context.Context, userID uint, conversationID string, req request.AckMessagesRequest) error {
	if len(req.IDs) == 0 {
		return constant.ErrChatInvalidRequest
	}
	for _, id := range req.IDs {
		if !uuidPattern.MatchString(id) {
			return constant.ErrChatInvalidRequest
		}
	}
	return s.chatRepository.AckMessages(ctx, userID, conversationID, req)
}

func (s *ChatService) MarkRead(ctx context.Context, userID uint, conversationID string, req request.MarkReadRequest) (dto.ReadReceiptDto, error) {
	return s.chatRepository.MarkRead(ctx, userID, conversationID, req)
}

func (s *ChatService) MarkDelivered(ctx context.Context, userID uint, conversationID string, req request.MarkReadRequest) (dto.ReadReceiptDto, error) {
	return s.chatRepository.MarkDelivered(ctx, userID, conversationID, req)
}

func (s *ChatService) EditMessage(ctx context.Context, userID uint, messageID string, req request.EditMessageRequest) (dto.MessageDto, error) {
	if strings.TrimSpace(req.Body) == "" {
		return dto.MessageDto{}, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.EditMessage(ctx, userID, messageID, req)
}

func (s *ChatService) DeleteMessage(ctx context.Context, userID uint, messageID string) (dto.MessageDto, error) {
	return s.chatRepository.DeleteMessage(ctx, userID, messageID)
}

func (s *ChatService) InviteGroupMember(ctx context.Context, userID uint, conversationID string, req request.InviteGroupMemberRequest) (dto.GroupInvitationDto, error) {
	if req.UserID == 0 || uint64(req.UserID) > math.MaxInt64 {
		return dto.GroupInvitationDto{}, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.InviteGroupMember(ctx, userID, conversationID, req)
}

func (s *ChatService) ListGroupInvitations(ctx context.Context, userID uint) ([]dto.GroupInvitationDto, error) {
	return s.chatRepository.ListGroupInvitations(ctx, userID)
}

func (s *ChatService) RespondToGroupInvitation(ctx context.Context, userID uint, invitationID string, accept bool) (dto.MembershipDto, error) {
	if !uuidPattern.MatchString(invitationID) {
		return dto.MembershipDto{}, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.RespondToGroupInvitation(ctx, userID, invitationID, accept)
}

func (s *ChatService) RemoveMember(ctx context.Context, userID uint, conversationID string, memberID uint) (dto.MembershipDto, error) {
	if memberID == 0 || uint64(memberID) > math.MaxInt64 {
		return dto.MembershipDto{}, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.RemoveMember(ctx, userID, conversationID, memberID)
}

func (s *ChatService) CallParticipants(ctx context.Context, userID uint, conversationID string) (string, []dto.ConversationMemberDto, error) {
	if !uuidPattern.MatchString(conversationID) {
		return "", nil, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.CallParticipants(ctx, userID, conversationID)
}

func (s *ChatService) ActiveGroupConversationIDs(ctx context.Context, userID uint) ([]string, error) {
	return s.chatRepository.ActiveGroupConversationIDs(ctx, userID)
}

func (s *ChatService) ActiveMemberIDs(ctx context.Context, conversationID string) ([]uint, error) {
	return s.chatRepository.ActiveMemberIDs(ctx, conversationID)
}

func (s *ChatService) UploadGroupKeys(ctx context.Context, userID uint, conversationID string, req request.UploadGroupKeysRequest) error {
	if !uuidPattern.MatchString(conversationID) || req.KeyVersion < 1 || len(req.Keys) == 0 {
		return constant.ErrChatInvalidRequest
	}
	if len(req.Keys) > maxGroupKeyBatch {
		return constant.ErrPayloadTooLarge
	}
	if !s.keyLimiter.allow(userID) {
		return constant.ErrRateLimited
	}

	seenUsers := make(map[uint]struct{}, len(req.Keys))
	for _, item := range req.Keys {
		if item.UserID == 0 || uint64(item.UserID) > math.MaxInt64 {
			return constant.ErrChatInvalidRequest
		}
		if _, seen := seenUsers[item.UserID]; seen {
			return constant.ErrChatInvalidRequest
		}
		seenUsers[item.UserID] = struct{}{}

		encKey, err := canonicalBase64.DecodeString(item.EncryptedKey)
		if err != nil || len(encKey) != 48 {
			return constant.ErrChatInvalidRequest
		}

		iv, err := canonicalBase64.DecodeString(item.IV)
		if err != nil || len(iv) != gcmNonceSize {
			return constant.ErrChatInvalidRequest
		}
	}

	return s.chatRepository.UploadGroupKeys(ctx, userID, conversationID, req)
}

func (s *ChatService) GetMyGroupKey(ctx context.Context, userID uint, conversationID string, keyVersion *int) (dto.ConversationGroupKeyDto, error) {
	if !uuidPattern.MatchString(conversationID) {
		return dto.ConversationGroupKeyDto{}, constant.ErrChatInvalidRequest
	}
	if keyVersion != nil && *keyVersion < 1 {
		return dto.ConversationGroupKeyDto{}, constant.ErrChatInvalidRequest
	}
	return s.chatRepository.GetMyGroupKey(ctx, userID, conversationID, keyVersion)
}
