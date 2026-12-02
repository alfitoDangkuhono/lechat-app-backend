package interfaces

import (
	"context"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/request"
)

type IChat interface {
	CreateConversation(ctx context.Context, userID uint, req request.CreateConversationRequest) (dto.ConversationCreationDto, error)
	ListConversations(ctx context.Context, userID uint) ([]dto.ConversationDto, error)
	ListGroupMembers(ctx context.Context, userID uint, conversationID string) ([]dto.ConversationMemberDto, error)
	ListMessages(ctx context.Context, userID uint, conversationID, beforeID string, limit int) ([]dto.MessageDto, error)
	SendMessage(ctx context.Context, userID uint, conversationID string, req request.SendMessageRequest) (dto.MessageDto, error)
	AckMessages(ctx context.Context, userID uint, conversationID string, req request.AckMessagesRequest) error
	MarkDelivered(ctx context.Context, userID uint, conversationID string, req request.MarkReadRequest) (dto.ReadReceiptDto, error)
	MarkRead(ctx context.Context, userID uint, conversationID string, req request.MarkReadRequest) (dto.ReadReceiptDto, error)
	EditMessage(ctx context.Context, userID uint, messageID string, req request.EditMessageRequest) (dto.MessageDto, error)
	DeleteMessage(ctx context.Context, userID uint, messageID string) (dto.MessageDto, error)
	RemoveMember(ctx context.Context, userID uint, conversationID string, memberID uint) (dto.MembershipDto, error)
	InviteGroupMember(ctx context.Context, userID uint, conversationID string, req request.InviteGroupMemberRequest) (dto.GroupInvitationDto, error)
	ListGroupInvitations(ctx context.Context, userID uint) ([]dto.GroupInvitationDto, error)
	RespondToGroupInvitation(ctx context.Context, userID uint, invitationID string, accept bool) (dto.MembershipDto, error)
	ActiveMemberIDs(ctx context.Context, conversationID string) ([]uint, error)
	CallParticipants(ctx context.Context, userID uint, conversationID string) (string, []dto.ConversationMemberDto, error)
	ActiveGroupConversationIDs(ctx context.Context, userID uint) ([]string, error)
	UploadGroupKeys(ctx context.Context, userID uint, conversationID string, req request.UploadGroupKeysRequest) error
	GetMyGroupKey(ctx context.Context, userID uint, conversationID string, keyVersion *int) (dto.ConversationGroupKeyDto, error)
}
