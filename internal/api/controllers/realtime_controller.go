package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/observability"
	"lechat-backend/internal/request"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

const (
	realtimeWriteWait  = 10 * time.Second
	realtimePongWait   = 60 * time.Second
	realtimePingPeriod = (realtimePongWait * 9) / 10
	realtimeAuthPeriod = 15 * time.Second
	// realtimeSessionCheckWait bounds one periodic session check.
	realtimeSessionCheckWait = 5 * time.Second
	realtimeAuthWait         = 8 * time.Second
	realtimeMaxMessage       = 64 * 1024
)

type RealtimeController struct {
	chat       interfaces.IChat
	jwt        interfaces.IJwtInterface
	sessions   interfaces.ISessionValidator
	hub        *services.RealtimeHub
	calls      *services.CallRegistry
	groupCalls *services.GroupCallRegistry
	callGrace  time.Duration
	authPeriod time.Duration
	origins    map[string]struct{}
	upgrader   websocket.Upgrader
}

type realtimeFrame struct {
	Type              string  `json:"type,omitempty"`
	Token             string  `json:"token,omitempty"`
	ConversationID    string  `json:"conversation_id,omitempty"`
	BeforeID          string  `json:"before_id,omitempty"`
	Limit             int     `json:"limit,omitempty"`
	ClientMessageID   string  `json:"client_message_id,omitempty"`
	MessageType       string  `json:"message_type,omitempty"`
	Body              string  `json:"body,omitempty"`
	EncryptionVersion *int    `json:"encryption_version,omitempty"`
	KeyVersion        *int    `json:"key_version,omitempty"`
	Ciphertext        *string `json:"ciphertext,omitempty"`
	IV                *string `json:"iv,omitempty"`
	ReplyToMessageID  *string `json:"reply_to_message_id,omitempty"`
	MessageID         string  `json:"message_id,omitempty"`
	ThroughMessageID  string  `json:"through_message_id,omitempty"`

	// WebRTC call signaling (see docs/WEBRTC_CALL_CONTRACT.md).
	CallID    string          `json:"call_id,omitempty"`
	Media     string          `json:"media,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	SDP       json.RawMessage `json:"sdp,omitempty"`
	Candidate json.RawMessage `json:"candidate,omitempty"`
	Audio     *bool           `json:"audio,omitempty"`
	Video     *bool           `json:"video,omitempty"`
	To        json.RawMessage `json:"to,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

type realtimeEvent struct {
	Type           string      `json:"type"`
	ConversationID string      `json:"conversation_id,omitempty"`
	Data           interface{} `json:"data,omitempty"`
	Error          string      `json:"error,omitempty"`
}

func NewRealtimeController(chat interfaces.IChat, jwt interfaces.IJwtInterface, sessions interfaces.ISessionValidator, hub *services.RealtimeHub, allowedOrigins []string) *RealtimeController {
	origins := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		origin = strings.TrimSpace(origin)
		if origin != "" {
			origins[origin] = struct{}{}
		}
	}

	controller := &RealtimeController{
		chat:       chat,
		jwt:        jwt,
		sessions:   sessions,
		hub:        hub,
		calls:      services.NewCallRegistry(),
		groupCalls: services.NewGroupCallRegistry(),
		callGrace:  defaultCallReconnectGrace,
		authPeriod: realtimeAuthPeriod,
		origins:    origins,
	}
	// Telemetry is best-effort: a registration failure is reported through
	// the OTel error handler and must not stop the realtime server.
	_, _ = observability.RegisterRealtimeGauges(controller.realtimeStats)
	controller.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     controller.checkOrigin,
	}
	return controller
}

func (c *RealtimeController) realtimeStats() observability.RealtimeStats {
	connections, users, rooms := c.hub.Stats()
	groupCalls, groupMembers := c.groupCalls.Stats()
	return observability.RealtimeStats{
		Connections:      connections,
		OnlineUsers:      users,
		Rooms:            rooms,
		DirectCalls:      c.calls.ActiveCount(),
		GroupCalls:       groupCalls,
		GroupCallMembers: groupMembers,
	}
}

func (c *RealtimeController) Serve(ctx *gin.Context) {
	authHeader := ctx.GetHeader("Authorization")
	token := bearerToken(authHeader)
	if authHeader != "" && token == "" {
		ctx.JSON(http.StatusUnauthorized, gin.H{"code": http.StatusUnauthorized, "message": constant.ErrInvalidToken.Error()})
		return
	}
	var claims *models.JwtClaims
	if token != "" {
		var err error
		claims, err = c.validateAccessToken(ctx.Request.Context(), token)
		if err != nil {
			message := constant.ErrInvalidToken.Error()
			if errors.Is(err, constant.ErrSessionRevoked) {
				message = constant.ErrSessionRevoked.Error()
			}
			ctx.JSON(http.StatusUnauthorized, gin.H{"code": http.StatusUnauthorized, "message": message})
			return
		}
	}

	conn, err := c.upgrader.Upgrade(ctx.Writer, ctx.Request, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(realtimeMaxMessage)
	if claims == nil {
		_ = conn.SetReadDeadline(time.Now().Add(realtimeAuthWait))
		var frame realtimeFrame
		if err := conn.ReadJSON(&frame); err != nil || frame.Type != "auth" || frame.Token == "" {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "authentication required"), time.Now().Add(realtimeWriteWait))
			_ = conn.Close()
			return
		}
		claims, err = c.validateAccessToken(ctx.Request.Context(), frame.Token)
		if err != nil {
			closeMessage := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "invalid access token")
			if errors.Is(err, constant.ErrSessionRevoked) {
				closeMessage = sessionRevokedCloseMessage()
			}
			_ = conn.WriteControl(websocket.CloseMessage, closeMessage, time.Now().Add(realtimeWriteWait))
			_ = conn.Close()
			return
		}
		token = frame.Token
	}

	_ = conn.SetReadDeadline(time.Now().Add(realtimePongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(realtimePongWait))
	})

	observability.SetGinUser(ctx, claims.UserId)
	client := c.hub.RegisterSession(claims.UserId, claims.SessionId, claims.Kind())
	endSession := observability.StartRealtimeSession(ctx.Request.Context())
	defer endSession()
	defer func() {
		c.hub.Unregister(client)
		_ = conn.Close()
		c.callSocketClosed(client)
	}()
	if !c.hub.Send(client, realtimeEvent{Type: "auth.ok", Data: gin.H{"user_id": claims.UserId}}) {
		return
	}
	c.sendGroupCalls(ctx.Request.Context(), client, claims.UserId)

	go c.writePump(conn, client, token)
	c.readPump(ctx.Request.Context(), conn, client, claims.UserId)
}

func (c *RealtimeController) checkOrigin(req *http.Request) bool {
	origin := req.Header.Get("Origin")
	if origin == "" {
		return true
	}
	_, allowed := c.origins[origin]
	return allowed
}

// SetAuthCheckPeriod changes how often open sockets are re-checked; tests
// shorten it. It must be called before the first connection.
func (c *RealtimeController) SetAuthCheckPeriod(d time.Duration) {
	c.authPeriod = d
}

// periodicAuthCheck decides whether an open socket may stay open, returning
// the close frame to send when it may not.
//
// A socket of a session lives as long as the session: the access token
// only has to be valid at connect, since revoking the session (logout,
// removal from the phone) is what ends access and closes the socket. Before
// this, the 40-second access token was re-checked and every socket was
// dropped about a minute after connecting, forcing clients to reconnect.
//
// A socket opened with a token from before sessions existed has nothing
// else to go on and still ends when that token expires.
func (c *RealtimeController) periodicAuthCheck(client *services.RealtimeClient, token string) []byte {
	if sessionID := client.SessionID(); sessionID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), realtimeSessionCheckWait)
		defer cancel()
		active, err := c.sessions.IsSessionActive(ctx, sessionID, client.UserID())
		if err != nil {
			// A database hiccup must not drop every socket; the next tick
			// checks again.
			return nil
		}
		if !active {
			// Revoked by a path that did not close the socket itself
			// (e.g. another server process): 4001 without an event.
			return sessionRevokedCloseMessage()
		}
		c.sessions.MarkSessionSeen(sessionID)
		return nil
	}

	if _, err := c.validateAccessToken(context.Background(), token); err != nil {
		if errors.Is(err, constant.ErrSessionRevoked) {
			return sessionRevokedCloseMessage()
		}
		return websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "access token expired or revoked")
	}
	return nil
}

func sessionRevokedCloseMessage() []byte {
	return websocket.FormatCloseMessage(services.RealtimeCloseSessionRevoked, constant.ErrSessionRevoked.Error())
}

func bearerToken(header string) string {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}

func (c *RealtimeController) validateAccessToken(ctx context.Context, token string) (*models.JwtClaims, error) {
	claims, err := c.jwt.ValidateToken(ctx, token)
	if err != nil {
		return nil, err
	}
	if claims == nil || claims.UserId == 0 ||
		(claims.TokenType != "" && claims.TokenType != models.TokenTypeAccess) {
		return nil, constant.ErrInvalidToken
	}
	return claims, nil
}

func (c *RealtimeController) readPump(sessionCtx context.Context, conn *websocket.Conn, client *services.RealtimeClient, userID uint) {
	for {
		var frame realtimeFrame
		if err := conn.ReadJSON(&frame); err != nil {
			return
		}
		frameCtx, endFrame := observability.StartRealtimeFrame(sessionCtx, frame.Type, userID)
		err := c.handleFrame(frameCtx, client, userID, frame)
		endFrame(err)
		if err != nil {
			c.hub.Send(client, realtimeEvent{Type: "error", Error: realtimeErrorMessage(err)})
		}
	}
}

func (c *RealtimeController) handleFrame(ctx context.Context, client *services.RealtimeClient, userID uint, frame realtimeFrame) error {
	if isCallFrame(frame.Type) {
		c.handleCallFrame(ctx, client, userID, frame)
		return nil
	}
	switch frame.Type {
	case "conversation.join", "conversation.history":
		if !uuidPattern.MatchString(frame.ConversationID) {
			return constant.ErrChatInvalidRequest
		}
		limit := frame.Limit
		if limit == 0 {
			limit = 50
		}
		messages, err := c.chat.ListMessages(ctx, userID, frame.ConversationID, frame.BeforeID, limit)
		if err != nil {
			return err
		}
		if frame.Type == "conversation.join" {
			c.hub.Join(client, frame.ConversationID)
		}
		nextBeforeID := ""
		if len(messages) == limit {
			nextBeforeID = messages[len(messages)-1].ID
		}
		c.hub.Send(client, realtimeEvent{
			Type:           "conversation.history",
			ConversationID: frame.ConversationID,
			Data: gin.H{
				"items":          messages,
				"next_before_id": nextBeforeID,
				"joined":         frame.Type == "conversation.join",
			},
		})
		return nil
	case "conversation.leave":
		if !uuidPattern.MatchString(frame.ConversationID) {
			return constant.ErrChatInvalidRequest
		}
		c.hub.Leave(client, frame.ConversationID)
		c.hub.Send(client, realtimeEvent{Type: "conversation.left", ConversationID: frame.ConversationID})
		return nil
	case "message.send":
		if !uuidPattern.MatchString(frame.ConversationID) || !uuidPattern.MatchString(frame.ClientMessageID) {
			return constant.ErrChatInvalidRequest
		}
		if !c.hub.IsJoined(client, frame.ConversationID) {
			return constant.ErrChatForbidden
		}
		message, err := c.chat.SendMessage(ctx, userID, frame.ConversationID, request.SendMessageRequest{
			ClientMessageID:   frame.ClientMessageID,
			Type:              frame.MessageType,
			Body:              frame.Body,
			EncryptionVersion: frame.EncryptionVersion,
			KeyVersion:        frame.KeyVersion,
			Ciphertext:        frame.Ciphertext,
			IV:                frame.IV,
			ReplyToMessageID:  frame.ReplyToMessageID,
		})
		if err != nil {
			return err
		}
		return c.broadcastConversationMembers(ctx, frame.ConversationID, realtimeEvent{
			Type:           "message.created",
			ConversationID: frame.ConversationID,
			Data:           message,
		})
	case "receipt.delivered", "receipt.read":
		if !uuidPattern.MatchString(frame.ConversationID) || !uuidPattern.MatchString(frame.ThroughMessageID) {
			return constant.ErrChatInvalidRequest
		}
		if !c.hub.IsJoined(client, frame.ConversationID) {
			return constant.ErrChatForbidden
		}
		req := request.MarkReadRequest{ThroughMessageID: frame.ThroughMessageID}
		if frame.Type == "receipt.delivered" {
			receipt, err := c.chat.MarkDelivered(ctx, userID, frame.ConversationID, req)
			if err != nil {
				return err
			}
			return c.broadcastConversation(ctx, frame.ConversationID, realtimeEvent{
				Type:           "receipt.delivered",
				ConversationID: frame.ConversationID,
				Data:           receipt,
			})
		}

		receipt, err := c.chat.MarkRead(ctx, userID, frame.ConversationID, req)
		if err != nil {
			return err
		}
		return c.hub.BroadcastUsers(receipt.SenderIDs, realtimeEvent{
			Type:           "receipt.read",
			ConversationID: frame.ConversationID,
			Data: gin.H{
				"through_message_id": receipt.ThroughMessageID,
			},
		})
	case "message.edit":
		if !uuidPattern.MatchString(frame.MessageID) {
			return constant.ErrChatInvalidRequest
		}
		message, err := c.chat.EditMessage(ctx, userID, frame.MessageID, request.EditMessageRequest{Body: frame.Body})
		if err != nil {
			return err
		}
		return c.broadcastConversation(ctx, message.ConversationID, realtimeEvent{
			Type:           "message.updated",
			ConversationID: message.ConversationID,
			Data:           message,
		})
	case "message.delete":
		if !uuidPattern.MatchString(frame.MessageID) {
			return constant.ErrChatInvalidRequest
		}
		message, err := c.chat.DeleteMessage(ctx, userID, frame.MessageID)
		if err != nil {
			return err
		}
		return c.broadcastConversation(ctx, message.ConversationID, realtimeEvent{
			Type:           "message.deleted",
			ConversationID: message.ConversationID,
			Data:           message,
		})
	default:
		return constant.ErrChatInvalidRequest
	}
}

func (c *RealtimeController) broadcastConversation(ctx context.Context, conversationID string, event realtimeEvent) error {
	memberIDs, err := c.chat.ActiveMemberIDs(ctx, conversationID)
	if err != nil {
		return err
	}
	return c.hub.Broadcast(conversationID, memberIDs, event)
}

func (c *RealtimeController) broadcastConversationMembers(ctx context.Context, conversationID string, event realtimeEvent) error {
	memberIDs, err := c.chat.ActiveMemberIDs(ctx, conversationID)
	if err != nil {
		return err
	}
	return c.hub.BroadcastUsers(memberIDs, event)
}

func (c *RealtimeController) writePump(conn *websocket.Conn, client *services.RealtimeClient, token string) {
	pingTicker := time.NewTicker(realtimePingPeriod)
	authTicker := time.NewTicker(c.authPeriod)
	defer pingTicker.Stop()
	defer authTicker.Stop()
	defer conn.Close()
	for {
		select {
		case payload := <-client.SendQueue():
			_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
			if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
		case <-authTicker.C:
			if closeMessage := c.periodicAuthCheck(client, token); closeMessage != nil {
				_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
				_ = conn.WriteMessage(websocket.CloseMessage, closeMessage)
				return
			}
		case <-client.Revoked():
			// Flush what was queued before the revoke (the session.revoked
			// event among it), then close with 4001.
		flush:
			for {
				select {
				case payload := <-client.SendQueue():
					_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
					if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
						return
					}
				default:
					break flush
				}
			}
			_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
			_ = conn.WriteMessage(websocket.CloseMessage, sessionRevokedCloseMessage())
			return
		case <-pingTicker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-client.Done():
			_ = conn.SetWriteDeadline(time.Now().Add(realtimeWriteWait))
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return
		}
	}
}

func realtimeErrorMessage(err error) string {
	switch {
	case errors.Is(err, constant.ErrChatInvalidRequest):
		return "bad_request"
	case errors.Is(err, constant.ErrChatInvalidReply):
		return "invalid_reply"
	case errors.Is(err, constant.ErrChatForbidden), errors.Is(err, constant.ErrChatNotContact):
		return "forbidden"
	case errors.Is(err, gorm.ErrRecordNotFound):
		return "not_found"
	case errors.Is(err, constant.ErrChatConflict):
		return "conflict"
	case errors.Is(err, constant.ErrChatEncryptionRequired):
		return "encryption_required"
	case errors.Is(err, constant.ErrChatGroupEncrypted):
		return "group_encryption_unsupported"
	case errors.Is(err, constant.ErrInvalidPublicKey):
		return "invalid_public_key"
	case errors.Is(err, constant.ErrPayloadTooLarge):
		return "payload_too_large"
	case errors.Is(err, constant.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, constant.ErrCallInProgress):
		return "call_in_progress"
	case errors.Is(err, constant.ErrCallFull):
		return "call_full"
	case errors.Is(err, constant.ErrCallNotFound):
		return "call_not_found"
	default:
		return constant.ErrInternalServer.Error()
	}
}
