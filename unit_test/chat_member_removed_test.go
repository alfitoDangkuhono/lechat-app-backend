package controllers_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
)

const memberRemovedConversationID = "123e4567-e89b-12d3-a456-426614174000"

type memberRemovalChatStub struct {
	interfaces.IChat
	removeErr error
	remaining []uint
}

func (s *memberRemovalChatStub) RemoveMember(ctx context.Context, _ uint, conversationID string, memberID uint) (dto.MembershipDto, error) {
	if s.removeErr != nil {
		return dto.MembershipDto{}, s.removeErr
	}
	return dto.MembershipDto{ConversationID: conversationID, UserID: memberID, Status: "left"}, nil
}

func (s *memberRemovalChatStub) ActiveMemberIDs(context.Context, string) ([]uint, error) {
	return s.remaining, nil
}

func removeMember(t *testing.T, controller *controllers.ChatController, actorID uint, memberID string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest("DELETE", "/api/v1/conversations/"+memberRemovedConversationID+"/members/"+memberID, nil)
	ctx.Params = gin.Params{
		{Key: "conversation_id", Value: memberRemovedConversationID},
		{Key: "member_id", Value: memberID},
	}
	ctx.Set(middleware.AuthenticatedClaimsKey, &models.JwtClaims{UserId: actorID})
	controller.RemoveMember(ctx)
	return recorder
}

func readEvent(t *testing.T, client *services.RealtimeClient) map[string]interface{} {
	t.Helper()
	select {
	case payload := <-client.SendQueue():
		var event map[string]interface{}
		if err := json.Unmarshal(payload, &event); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("expected a realtime event")
		return nil
	}
}

func TestRemoveMemberBroadcastsToRemainingMembersAndRemovedUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hub := services.NewRealtimeHub()
	owner := hub.Register(42)    // remaining member, performs the kick
	remaining := hub.Register(8) // remaining member
	removed := hub.Register(7)   // the kicked user, no longer an active member
	outsider := hub.Register(99) // never in the group
	controller := controllers.NewChatController(&memberRemovalChatStub{remaining: []uint{42, 8}}, hub)

	recorder := removeMember(t, controller, 42, "7")
	if recorder.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}

	for name, client := range map[string]*services.RealtimeClient{"owner": owner, "remaining": remaining, "removed": removed} {
		event := readEvent(t, client)
		if event["type"] != "conversation.member_removed" || event["conversation_id"] != memberRemovedConversationID {
			t.Fatalf("%s got unexpected event: %#v", name, event)
		}
		data, ok := event["data"].(map[string]interface{})
		if !ok {
			t.Fatalf("%s data = %T, want object", name, event["data"])
		}
		if data["conversation_id"] != memberRemovedConversationID || data["user_id"] != float64(7) ||
			data["removed_by"] != float64(42) || data["status"] != "left" {
			t.Fatalf("%s got unexpected data: %#v", name, data)
		}
	}
	select {
	case payload := <-outsider.SendQueue():
		t.Fatalf("outsider must not receive the event, got %s", payload)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestLeaveGroupBroadcastMarksSelfRemoval(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hub := services.NewRealtimeHub()
	owner := hub.Register(42)
	controller := controllers.NewChatController(&memberRemovalChatStub{remaining: []uint{42}}, hub)

	if recorder := removeMember(t, controller, 7, "7"); recorder.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	data := readEvent(t, owner)["data"].(map[string]interface{})
	// removed_by == user_id is how the owner knows it must rotate the group key.
	if data["user_id"] != float64(7) || data["removed_by"] != float64(7) {
		t.Fatalf("self-leave must report removed_by == user_id, got %#v", data)
	}
}

func TestRemoveMemberFailureDoesNotBroadcast(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hub := services.NewRealtimeHub()
	removed := hub.Register(7)
	controller := controllers.NewChatController(&memberRemovalChatStub{removeErr: constant.ErrChatForbidden}, hub)

	if recorder := removeMember(t, controller, 8, "7"); recorder.Code != 403 {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	select {
	case payload := <-removed.SendQueue():
		t.Fatalf("no event expected on failure, got %s", payload)
	case <-time.After(50 * time.Millisecond):
	}
}
