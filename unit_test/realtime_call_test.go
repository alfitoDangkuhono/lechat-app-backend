package controllers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

const (
	callConversationID = "123e4567-e89b-12d3-a456-426614174000"
	callGroupID        = "123e4567-e89b-12d3-a456-426614174999"
	callID             = "9b2d6f1e-1c1a-4c55-9a39-0d3f1f6b7a01"
)

type callChatStub struct {
	interfaces.IChat
}

// Direct conversation: alice (7) + bob (8). Group: alice, bob, citra (10).
// mallory (9) belongs to neither.
func (callChatStub) CallParticipants(ctx context.Context, userID uint, conversationID string) (string, []dto.ConversationMemberDto, error) {
	alice := dto.ConversationMemberDto{UserID: 7, Username: "alice", FirstName: "Alice", LastName: "A"}
	bob := dto.ConversationMemberDto{UserID: 8, Username: "bob"}
	if conversationID == callGroupID {
		if userID != 7 && userID != 8 && userID != 10 {
			return "", nil, constant.ErrChatForbidden
		}
		return "group", []dto.ConversationMemberDto{alice, bob, {UserID: 10, Username: "citra", FirstName: "Citra"}}, nil
	}
	if userID != 7 && userID != 8 {
		return "", nil, constant.ErrChatForbidden
	}
	return "direct", []dto.ConversationMemberDto{alice, bob}, nil
}

func (callChatStub) ActiveMemberIDs(ctx context.Context, conversationID string) ([]uint, error) {
	if conversationID == callGroupID {
		return []uint{7, 8, 10}, nil
	}
	return []uint{7, 8}, nil
}

func (callChatStub) ActiveGroupConversationIDs(ctx context.Context, userID uint) ([]string, error) {
	if userID == 9 {
		return []string{}, nil
	}
	return []string{callGroupID}, nil
}

type callJWTStub struct {
	interfaces.IJwtInterface
}

func (callJWTStub) ValidateToken(ctx context.Context, token string) (*models.JwtClaims, error) {
	userID := map[string]uint{"alice": 7, "bob": 8, "mallory": 9, "citra": 10}[token]
	return &models.JwtClaims{
		UserId:    userID,
		TokenType: models.TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
	}, nil
}

func newCallServer(t *testing.T) (*httptest.Server, *controllers.RealtimeController) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	controller := controllers.NewRealtimeController(callChatStub{}, callJWTStub{}, &sessionValidatorStub{active: true}, services.NewRealtimeHub(), []string{"http://localhost"})
	router.GET("/api/v1/ws", controller.Serve)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, controller
}

func dialCall(t *testing.T, server *httptest.Server, token string) *websocket.Conn {
	t.Helper()
	conn, _ := dialCallSnapshot(t, server, token)
	return conn
}

// dialCallSnapshot connects, authenticates and returns the call.group_calls
// snapshot sent right after auth.ok.
func dialCallSnapshot(t *testing.T, server *httptest.Server, token string) (*websocket.Conn, map[string]interface{}) {
	t.Helper()
	header := http.Header{"Origin": []string{"http://localhost"}}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[len("http"):]+"/api/v1/ws", header)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]string{"type": "auth", "token": token}); err != nil {
		t.Fatalf("send auth: %v", err)
	}
	if event := readCallEvent(t, conn); event["type"] != "auth.ok" {
		t.Fatalf("auth event = %#v", event)
	}
	snapshot := readCallEvent(t, conn)
	if snapshot["type"] != "call.group_calls" {
		t.Fatalf("group calls event = %#v", snapshot)
	}
	return conn, snapshot
}

func readCallEvent(t *testing.T, conn *websocket.Conn) map[string]interface{} {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read event: %v", err)
	}
	return event
}

func expectNoEvent(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err == nil {
		t.Fatalf("unexpected event: %#v", event)
	}
}

func sendCall(t *testing.T, conn *websocket.Conn, frame map[string]interface{}) {
	t.Helper()
	if _, ok := frame["call_id"]; !ok {
		frame["call_id"] = callID
	}
	if _, ok := frame["conversation_id"]; !ok {
		frame["conversation_id"] = callConversationID
	}
	if err := conn.WriteJSON(frame); err != nil {
		t.Fatalf("send %v: %v", frame["type"], err)
	}
}

func TestCallSignalingRelaysFullFlowToPeerSockets(t *testing.T) {
	server, _ := newCallServer(t)
	alice := dialCall(t, server, "alice")
	bobPhone := dialCall(t, server, "bob")
	bobLaptop := dialCall(t, server, "bob")

	sendCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "video"})
	for _, conn := range []*websocket.Conn{bobPhone, bobLaptop} {
		event := readCallEvent(t, conn)
		from, _ := event["from"].(map[string]interface{})
		if event["type"] != "call.invite" || event["media"] != "video" || event["call_id"] != callID ||
			from["id"] != float64(7) || from["username"] != "alice" || from["name"] != "Alice A" {
			t.Fatalf("unexpected invite: %#v", event)
		}
	}

	sendCall(t, bobPhone, map[string]interface{}{"type": "call.ringing"})
	if event := readCallEvent(t, alice); event["type"] != "call.ringing" {
		t.Fatalf("unexpected ringing: %#v", event)
	}
	sendCall(t, bobPhone, map[string]interface{}{"type": "call.accept"})
	if event := readCallEvent(t, alice); event["type"] != "call.accept" || event["elsewhere"] != nil {
		t.Fatalf("unexpected accept: %#v", event)
	}
	// Bob's other device learns the call was accepted elsewhere.
	event := readCallEvent(t, bobLaptop)
	from, _ := event["from"].(map[string]interface{})
	if event["type"] != "call.accept" || event["elsewhere"] != true || from["id"] != float64(8) {
		t.Fatalf("unexpected accept on other device: %#v", event)
	}

	// Fields nested under `data` are accepted too.
	sendCall(t, alice, map[string]interface{}{
		"type": "call.offer",
		"data": map[string]interface{}{"sdp": map[string]string{"type": "offer", "sdp": "v=0"}},
	})
	event = readCallEvent(t, bobPhone)
	sdp, _ := event["sdp"].(map[string]interface{})
	if event["type"] != "call.offer" || sdp["sdp"] != "v=0" {
		t.Fatalf("unexpected offer: %#v", event)
	}
	if event := readCallEvent(t, bobLaptop); event["type"] != "call.offer" {
		t.Fatalf("unexpected offer on other device: %#v", event)
	}

	sendCall(t, bobPhone, map[string]interface{}{"type": "call.answer", "sdp": map[string]string{"type": "answer", "sdp": "v=0"}})
	if event := readCallEvent(t, alice); event["type"] != "call.answer" {
		t.Fatalf("unexpected answer: %#v", event)
	}

	sendCall(t, bobPhone, map[string]interface{}{"type": "call.ice_candidate", "candidate": map[string]interface{}{"candidate": "candidate:1", "sdpMid": "0", "sdpMLineIndex": 0}})
	event = readCallEvent(t, alice)
	candidate, _ := event["candidate"].(map[string]interface{})
	if event["type"] != "call.ice_candidate" || candidate["candidate"] != "candidate:1" || candidate["sdpMLineIndex"] != float64(0) {
		t.Fatalf("unexpected candidate: %#v", event)
	}

	sendCall(t, alice, map[string]interface{}{"type": "call.media_state", "audio": false, "video": true})
	event = readCallEvent(t, bobPhone)
	if event["type"] != "call.media_state" || event["audio"] != false || event["video"] != true {
		t.Fatalf("unexpected media state: %#v", event)
	}
	readCallEvent(t, bobLaptop)

	sendCall(t, alice, map[string]interface{}{"type": "call.end", "reason": "hangup"})
	if event := readCallEvent(t, bobPhone); event["type"] != "call.end" || event["reason"] != "hangup" {
		t.Fatalf("unexpected end: %#v", event)
	}
	// Nothing is echoed back to the sender.
	expectNoEvent(t, alice)
}

func TestCallSignalingRejectsInvalidFrames(t *testing.T) {
	server, _ := newCallServer(t)
	alice := dialCall(t, server, "alice")
	bob := dialCall(t, server, "bob")
	mallory := dialCall(t, server, "mallory")

	cases := []struct {
		conn  *websocket.Conn
		frame map[string]interface{}
		want  string
	}{
		{alice, map[string]interface{}{"type": "call.invite", "media": "hologram"}, "bad_request"},
		{alice, map[string]interface{}{"type": "call.invite", "media": "audio", "call_id": "nope"}, "bad_request"},
		{alice, map[string]interface{}{"type": "call.accept", "conversation_id": callGroupID}, "bad_request"},
		{alice, map[string]interface{}{"type": "call.join"}, "bad_request"},
		{mallory, map[string]interface{}{"type": "call.invite", "media": "audio"}, "forbidden"},
		{alice, map[string]interface{}{"type": "call.offer", "sdp": map[string]string{"type": "answer", "sdp": "v=0"}}, "bad_request"},
	}
	for _, tc := range cases {
		sendCall(t, tc.conn, tc.frame)
		event := readCallEvent(t, tc.conn)
		if event["type"] != "error" || event["error"] != tc.want {
			t.Fatalf("frame %#v: got %#v, want error %s", tc.frame, event, tc.want)
		}
	}

	// Direction is enforced once the call is known: the caller cannot answer
	// its own call and a stranger cannot inject frames.
	sendCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "audio"})
	readCallEvent(t, bob)
	sendCall(t, alice, map[string]interface{}{"type": "call.accept"})
	if event := readCallEvent(t, alice); event["error"] != "forbidden" {
		t.Fatalf("caller accept: %#v", event)
	}
	sendCall(t, mallory, map[string]interface{}{"type": "call.end"})
	if event := readCallEvent(t, mallory); event["error"] != "forbidden" {
		t.Fatalf("stranger end: %#v", event)
	}
	// None of the rejected frames above reached the peer.
	expectNoEvent(t, bob)
}

func TestCallEndsWithFailedWhenSocketDropsMidCall(t *testing.T) {
	server, controller := newCallServer(t)
	controller.SetCallReconnectGrace(50 * time.Millisecond)
	alice := dialCall(t, server, "alice")
	bob := dialCall(t, server, "bob")

	sendCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "audio"})
	readCallEvent(t, bob)
	sendCall(t, bob, map[string]interface{}{"type": "call.accept"})
	readCallEvent(t, alice)

	_ = bob.Close()
	event := readCallEvent(t, alice)
	from, _ := event["from"].(map[string]interface{})
	if event["type"] != "call.end" || event["reason"] != "failed" || event["call_id"] != callID || from["id"] != float64(8) {
		t.Fatalf("unexpected disconnect event: %#v", event)
	}
}

func TestCallSurvivesSocketReconnectWithinGrace(t *testing.T) {
	server, controller := newCallServer(t)
	controller.SetCallReconnectGrace(300 * time.Millisecond)
	alice := dialCall(t, server, "alice")
	bob := dialCall(t, server, "bob")

	sendCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "audio"})
	readCallEvent(t, bob)
	sendCall(t, bob, map[string]interface{}{"type": "call.accept"})
	readCallEvent(t, alice)

	_ = alice.Close()
	aliceAgain := dialCall(t, server, "alice")
	sendCall(t, aliceAgain, map[string]interface{}{"type": "call.media_state", "audio": true, "video": false})
	if event := readCallEvent(t, bob); event["type"] != "call.media_state" {
		t.Fatalf("unexpected event: %#v", event)
	}
	time.Sleep(400 * time.Millisecond)
	expectNoEvent(t, bob)
}
