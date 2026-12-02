package controllers

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type ChatController struct {
	chat interfaces.IChat
	hub  *services.RealtimeHub
	// onMemberRemoved lets realtime features (group calls) react when a
	// member leaves or is removed from a group.
	onMemberRemoved func(conversationID string, userID uint)
}

func NewChatController(chat interfaces.IChat, hub *services.RealtimeHub) *ChatController {
	return &ChatController{chat: chat, hub: hub}
}

// SetMemberRemovedHook registers fn to run after a member left or was removed
// from a group conversation.
func (c *ChatController) SetMemberRemovedHook(fn func(conversationID string, userID uint)) {
	c.onMemberRemoved = fn
}

func (c *ChatController) CreateConversation(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}

	var req request.CreateConversationRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	conversation, err := c.chat.CreateConversation(ctx.Request.Context(), claims.UserId, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusCreated, gin.H{
		"id":           conversation.Conversation.ID,
		"conversation": conversation.Conversation,
		"created":      conversation.Created,
	})
}

func (c *ChatController) ListConversations(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversations, err := c.chat.ListConversations(ctx.Request.Context(), claims.UserId)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, conversations)
}

func (c *ChatController) ListGroupMembers(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	members, err := c.chat.ListGroupMembers(ctx.Request.Context(), claims.UserId, conversationID)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, members)
}

func (c *ChatController) ListMessages(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	limit := 50
	if value := ctx.Query("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 100 {
			writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
			return
		}
		limit = parsed
	}
	beforeID := ctx.Query("before_id")
	if beforeID != "" && !uuidPattern.MatchString(beforeID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	messages, err := c.chat.ListMessages(ctx.Request.Context(), claims.UserId, conversationID, beforeID, limit)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	nextBeforeID := ""
	if len(messages) == limit {
		nextBeforeID = messages[len(messages)-1].ID
	}
	utils.SuccessResponse(ctx, http.StatusOK, gin.H{
		"items":          messages,
		"next_before_id": nextBeforeID,
	})
}

func (c *ChatController) SendMessage(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.SendMessageRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	message, err := c.chat.SendMessage(ctx.Request.Context(), claims.UserId, conversationID, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	memberIDs, err := c.chat.ActiveMemberIDs(ctx.Request.Context(), conversationID)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	if err := c.hub.BroadcastUsers(memberIDs, realtimeEvent{
		Type:           "message.created",
		ConversationID: conversationID,
		Data:           message,
	}); err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusCreated, message)
}

func (c *ChatController) MarkRead(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.MarkReadRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	result, err := c.chat.MarkRead(ctx.Request.Context(), claims.UserId, conversationID, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	if err := c.hub.BroadcastUsers(result.SenderIDs, realtimeEvent{
		Type:           "receipt.read",
		ConversationID: conversationID,
		Data: gin.H{
			"through_message_id": result.ThroughMessageID,
		},
	}); err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func (c *ChatController) MarkDelivered(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.MarkReadRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	result, err := c.chat.MarkDelivered(ctx.Request.Context(), claims.UserId, conversationID, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func (c *ChatController) AckMessages(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.AckMessagesRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	if err := c.chat.AckMessages(ctx.Request.Context(), claims.UserId, conversationID, req); err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

func (c *ChatController) EditMessage(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	messageID := ctx.Param("message_id")
	if !uuidPattern.MatchString(messageID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.EditMessageRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	message, err := c.chat.EditMessage(ctx.Request.Context(), claims.UserId, messageID, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, message)
}

func (c *ChatController) DeleteMessage(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	messageID := ctx.Param("message_id")
	if !uuidPattern.MatchString(messageID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	message, err := c.chat.DeleteMessage(ctx.Request.Context(), claims.UserId, messageID)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, message)
}

func (c *ChatController) InviteGroupMember(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	var req request.InviteGroupMemberRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	result, err := c.chat.InviteGroupMember(ctx.Request.Context(), claims.UserId, conversationID, req)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusCreated, result)
}

func (c *ChatController) ListGroupInvitations(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	result, err := c.chat.ListGroupInvitations(ctx.Request.Context(), claims.UserId)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func (c *ChatController) RespondToGroupInvitation(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	invitationID := ctx.Param("invitation_id")
	if !uuidPattern.MatchString(invitationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	accept := ctx.Request.Method == http.MethodPost
	result, err := c.chat.RespondToGroupInvitation(ctx.Request.Context(), claims.UserId, invitationID, accept)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func (c *ChatController) RemoveMember(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	memberID, err := strconv.ParseUint(ctx.Param("member_id"), 10, 64)
	if !uuidPattern.MatchString(conversationID) || err != nil || memberID == 0 || uint64(uint(memberID)) != memberID {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}
	result, err := c.chat.RemoveMember(ctx.Request.Context(), claims.UserId, conversationID, uint(memberID))
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	c.broadcastMemberRemoved(ctx.Request.Context(), conversationID, result.UserID, claims.UserId, result.Status)
	if c.onMemberRemoved != nil {
		c.onMemberRemoved(conversationID, result.UserID)
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

// broadcastMemberRemoved notifies the remaining active members and the removed
// user. It goes through BroadcastUsers (not the room) so the removed user gets
// it even when not joined, and so the owner can rotate the group key when a
// member left on their own (removed_by == user_id).
func (c *ChatController) broadcastMemberRemoved(ctx context.Context, conversationID string, userID, removedBy uint, status string) {
	if c.hub == nil {
		return
	}
	recipients := []uint{userID}
	if remaining, err := c.chat.ActiveMemberIDs(ctx, conversationID); err == nil {
		recipients = append(recipients, remaining...)
	}
	_ = c.hub.BroadcastUsers(recipients, realtimeEvent{
		Type:           "conversation.member_removed",
		ConversationID: conversationID,
		Data: gin.H{
			"conversation_id": conversationID,
			"user_id":         userID,
			"removed_by":      removedBy,
			"status":          status,
		},
	})
}

func (c *ChatController) UploadGroupKeys(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var req request.UploadGroupKeysRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	if err := c.chat.UploadGroupKeys(ctx.Request.Context(), claims.UserId, conversationID, req); err != nil {
		writeChatServiceError(ctx, err)
		return
	}

	// Best-effort realtime notification so members fetch the new wrapped key
	// via GET /keys/me. Payload carries only metadata (key_version, sender) —
	// never key material (zero-knowledge).
	if memberIDs, err := c.chat.ActiveMemberIDs(ctx.Request.Context(), conversationID); err == nil {
		_ = c.hub.BroadcastUsers(memberIDs, realtimeEvent{
			Type:           "group_key.created",
			ConversationID: conversationID,
			Data: gin.H{
				"key_version": req.KeyVersion,
				"sender_id":   claims.UserId,
			},
		})
	}

	utils.SuccessResponse(ctx, http.StatusOK, nil)
}

func (c *ChatController) GetMyGroupKey(ctx *gin.Context) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		writeChatError(ctx, http.StatusUnauthorized, constant.ErrInvalidToken)
		return
	}
	conversationID := ctx.Param("conversation_id")
	if !uuidPattern.MatchString(conversationID) {
		writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
		return
	}

	var keyVersion *int
	if versionStr := ctx.Query("key_version"); versionStr != "" {
		v, err := strconv.Atoi(versionStr)
		if err != nil || v < 1 {
			writeChatError(ctx, http.StatusBadRequest, constant.ErrChatInvalidRequest)
			return
		}
		keyVersion = &v
	}

	result, err := c.chat.GetMyGroupKey(ctx.Request.Context(), claims.UserId, conversationID, keyVersion)
	if err != nil {
		writeChatServiceError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func authenticatedClaims(ctx *gin.Context) (*models.JwtClaims, bool) {
	value, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	if !exists {
		return nil, false
	}
	claims, ok := value.(*models.JwtClaims)
	return claims, ok && claims != nil
}

func writeChatServiceError(ctx *gin.Context, err error) {
	// Keep the underlying cause on the request span and access log; clients
	// only ever see the mapped message.
	_ = ctx.Error(err)
	switch {
	case errors.Is(err, constant.ErrChatInvalidRequest):
		writeChatError(ctx, http.StatusBadRequest, err)
	case errors.Is(err, constant.ErrChatInvalidReply):
		writeChatError(ctx, http.StatusUnprocessableEntity, err)
	case errors.Is(err, constant.ErrChatForbidden):
		writeChatError(ctx, http.StatusForbidden, err)
	case errors.Is(err, constant.ErrChatNotContact):
		writeChatError(ctx, http.StatusForbidden, err)
	case errors.Is(err, constant.ErrChatEncryptionRequired), errors.Is(err, constant.ErrChatGroupEncrypted):
		writeChatError(ctx, http.StatusBadRequest, err)
	case errors.Is(err, constant.ErrPayloadTooLarge):
		writeChatError(ctx, http.StatusRequestEntityTooLarge, err)
	case errors.Is(err, constant.ErrRateLimited):
		writeChatError(ctx, http.StatusTooManyRequests, err)
	case errors.Is(err, constant.ErrInvalidPublicKey):
		writeChatError(ctx, http.StatusBadRequest, err)
	case errors.Is(err, constant.ErrGroupInvitationInvalid):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrGroupInvitationPending):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrChatConflict):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrChatKeyVersionConflict):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrContactRequestPending):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrChatMessageDeleted):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, constant.ErrChatMemberExists), errors.Is(err, constant.ErrChatOwnerCannotLeave):
		writeChatError(ctx, http.StatusConflict, err)
	case errors.Is(err, gorm.ErrRecordNotFound):
		writeChatError(ctx, http.StatusNotFound, constant.ErrNotFoundData)
	default:
		writeChatError(ctx, http.StatusInternalServerError, constant.ErrInternalServer)
	}
}

func writeChatError(ctx *gin.Context, status int, err error) {
	utils.ErrorResponse(ctx, status, err, nil)
}
