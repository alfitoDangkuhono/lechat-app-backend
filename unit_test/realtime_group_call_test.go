package controllers_test

import (
	"testing"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/services"

	"github.com/gorilla/websocket"
)

const groupCallID = "0d6f1c9a-6b84-4a51-9f0e-6a5a2f0e3c11"

func sendGroupCall(t *testing.T, conn *websocket.Conn, frame map[string]interface{}) {
	t.Helper()
	if _, ok := frame["call_id"]; !ok {
		frame["call_id"] = groupCallID
	}
	frame["conversation_id"] = callGroupID
	sendCall(t, conn, frame)
}

func participantIDs(t *testing.T, event map[string]interface{}) []float64 {
	t.Helper()
	list, ok := event["participants"].([]interface{})
	if !ok {
		t.Fatalf("participants missing: %#v", event)
	}
	ids := make([]float64, 0, len(list))
	for _, item := range list {
		ids = append(ids, item.(map[string]interface{})["id"].(float64))
	}
	return ids
}

func expectGroupState(t *testing.T, conn *websocket.Conn, ended bool, want ...float64) {
	t.Helper()
	event := readCallEvent(t, conn)
	if event["type"] != "call.group_state" || event["call_id"] != groupCallID || event["ended"] != ended {
		t.Fatalf("unexpected group state: %#v", event)
	}
	got := participantIDs(t, event)
	if len(got) != len(want) {
		t.Fatalf("participants = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("participants = %v, want %v", got, want)
		}
	}
}

func TestGroupCallMeshFlow(t *testing.T) {
	server, _ := newCallServer(t)
	alice := dialCall(t, server, "alice")
	bob := dialCall(t, server, "bob")
	citra := dialCall(t, server, "citra")
	mallory := dialCall(t, server, "mallory")
	everyone := []*websocket.Conn{alice, bob, citra}

	// Alice starts: members ring, everyone gets the room state.
	sendGroupCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "video"})
	for _, conn := range []*websocket.Conn{bob, citra} {
		event := readCallEvent(t, conn)
		from, _ := event["from"].(map[string]interface{})
		if event["type"] != "call.invite" || event["scope"] != "group" || from["id"] != float64(7) {
			t.Fatalf("unexpected group invite: %#v", event)
		}
	}
	for _, conn := range everyone {
		expectGroupState(t, conn, false, 7)
	}

	// A second invite in the same group points to the active room.
	sendGroupCall(t, citra, map[string]interface{}{"type": "call.invite", "media": "audio", "call_id": "11111111-2222-4333-8444-555555555555"})
	if event := readCallEvent(t, citra); event["error"] != "call_in_progress" || event["active_call_id"] != groupCallID {
		t.Fatalf("unexpected second invite: %#v", event)
	}

	// Bob joins and offers to Alice (`to` as string, like the web sends).
	sendGroupCall(t, bob, map[string]interface{}{"type": "call.join"})
	joined := readCallEvent(t, bob)
	if joined["type"] != "call.joined" || joined["media"] != "video" || joined["started_by"] != float64(7) {
		t.Fatalf("unexpected joined: %#v", joined)
	}
	if ids := participantIDs(t, joined); len(ids) != 1 || ids[0] != 7 {
		t.Fatalf("joined participants = %v, want [7]", ids)
	}
	for _, conn := range everyone {
		expectGroupState(t, conn, false, 7, 8)
	}

	sendGroupCall(t, bob, map[string]interface{}{"type": "call.offer", "to": "7", "sdp": map[string]string{"type": "offer", "sdp": "v=0"}})
	offer := readCallEvent(t, alice)
	from, _ := offer["from"].(map[string]interface{})
	if offer["type"] != "call.offer" || offer["to"] != float64(7) || from["id"] != float64(8) {
		t.Fatalf("unexpected offer: %#v", offer)
	}
	sendGroupCall(t, alice, map[string]interface{}{"type": "call.answer", "to": 8, "sdp": map[string]string{"type": "answer", "sdp": "v=0"}})
	if event := readCallEvent(t, bob); event["type"] != "call.answer" || event["to"] != float64(8) {
		t.Fatalf("unexpected answer: %#v", event)
	}

	// Routing errors.
	sendGroupCall(t, alice, map[string]interface{}{"type": "call.ice_candidate", "to": 10, "candidate": map[string]string{"candidate": "c"}})
	if event := readCallEvent(t, alice); event["error"] != "bad_request" {
		t.Fatalf("offer to non-participant: %#v", event)
	}
	sendGroupCall(t, alice, map[string]interface{}{"type": "call.ice_candidate", "to": 7, "candidate": map[string]string{"candidate": "c"}})
	if event := readCallEvent(t, alice); event["error"] != "bad_request" {
		t.Fatalf("offer to self: %#v", event)
	}
	sendGroupCall(t, mallory, map[string]interface{}{"type": "call.ice_candidate", "to": 7, "candidate": map[string]string{"candidate": "c"}})
	if event := readCallEvent(t, mallory); event["error"] != "forbidden" {
		t.Fatalf("stranger candidate: %#v", event)
	}
	sendGroupCall(t, mallory, map[string]interface{}{"type": "call.join"})
	if event := readCallEvent(t, mallory); event["error"] != "forbidden" {
		t.Fatalf("stranger join: %#v", event)
	}

	// Citra joins: she gets both existing participants, in join order.
	sendGroupCall(t, citra, map[string]interface{}{"type": "call.join"})
	joined = readCallEvent(t, citra)
	if ids := participantIDs(t, joined); joined["type"] != "call.joined" || len(ids) != 2 || ids[0] != 7 || ids[1] != 8 {
		t.Fatalf("unexpected joined for citra: %#v", joined)
	}
	for _, conn := range everyone {
		expectGroupState(t, conn, false, 7, 8, 10)
	}

	sendGroupCall(t, citra, map[string]interface{}{"type": "call.media_state", "audio": false, "video": true})
	for _, conn := range []*websocket.Conn{alice, bob} {
		if event := readCallEvent(t, conn); event["type"] != "call.media_state" || event["audio"] != false {
			t.Fatalf("unexpected media state: %#v", event)
		}
	}

	// A fresh socket gets the snapshot of active rooms, with stored media state.
	bob2, snapshot := dialCallSnapshot(t, server, "bob")
	calls, _ := snapshot["calls"].([]interface{})
	if len(calls) != 1 {
		t.Fatalf("unexpected snapshot: %#v", snapshot)
	}
	room := calls[0].(map[string]interface{})
	participants := room["participants"].([]interface{})
	if room["call_id"] != groupCallID || len(participants) != 3 ||
		participants[2].(map[string]interface{})["audio"] != false {
		t.Fatalf("unexpected snapshot room: %#v", room)
	}
	_ = bob2.Close()

	// Leaving: the room ends when the last participant leaves.
	sendGroupCall(t, bob, map[string]interface{}{"type": "call.leave", "reason": "hangup"})
	for _, conn := range everyone {
		expectGroupState(t, conn, false, 7, 10)
	}
	sendGroupCall(t, alice, map[string]interface{}{"type": "call.end"})
	for _, conn := range everyone {
		expectGroupState(t, conn, false, 10)
	}
	sendGroupCall(t, citra, map[string]interface{}{"type": "call.leave"})
	for _, conn := range everyone {
		expectGroupState(t, conn, true)
	}
	sendGroupCall(t, bob, map[string]interface{}{"type": "call.join"})
	if event := readCallEvent(t, bob); event["error"] != "call_not_found" {
		t.Fatalf("join after end: %#v", event)
	}
}

func TestGroupCallRejectOnlyStopsOwnDevices(t *testing.T) {
	server, _ := newCallServer(t)
	alice := dialCall(t, server, "alice")
	bobPhone := dialCall(t, server, "bob")
	bobLaptop := dialCall(t, server, "bob")

	sendGroupCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "audio"})
	expectGroupState(t, alice, false, 7)
	for _, conn := range []*websocket.Conn{bobPhone, bobLaptop} {
		readCallEvent(t, conn) // invite
		expectGroupState(t, conn, false, 7)
	}

	sendGroupCall(t, bobPhone, map[string]interface{}{"type": "call.reject"})
	if event := readCallEvent(t, bobLaptop); event["type"] != "call.reject" || event["elsewhere"] != true || event["reason"] != "declined" {
		t.Fatalf("unexpected reject copy: %#v", event)
	}
	expectNoEvent(t, alice)
}

func TestGroupCallParticipantDroppedAfterGrace(t *testing.T) {
	server, controller := newCallServer(t)
	controller.SetCallReconnectGrace(50 * time.Millisecond)
	alice := dialCall(t, server, "alice")
	bob := dialCall(t, server, "bob")

	sendGroupCall(t, alice, map[string]interface{}{"type": "call.invite", "media": "audio"})
	expectGroupState(t, alice, false, 7)
	readCallEvent(t, bob)
	expectGroupState(t, bob, false, 7)
	sendGroupCall(t, bob, map[string]interface{}{"type": "call.join"})
	readCallEvent(t, bob) // joined
	expectGroupState(t, bob, false, 7, 8)
	expectGroupState(t, alice, false, 7, 8)

	_ = bob.Close()
	expectGroupState(t, alice, false, 7)

	// Removing the last participant from the group ends the room.
	controller.GroupMemberRemoved(callGroupID, 7)
	expectGroupState(t, alice, true)
}

func TestGroupCallRegistryCapsParticipants(t *testing.T) {
	registry := services.NewGroupCallRegistry()
	noop := func(services.GroupCallSnapshot) {}
	if _, err := registry.Start(groupCallID, callGroupID, "audio", services.CallParty{ID: 1}, nil, noop); err != nil {
		t.Fatalf("start: %v", err)
	}
	for id := uint(2); id <= services.MaxGroupCallParticipants; id++ {
		if err := registry.Join(groupCallID, callGroupID, services.CallParty{ID: id}, nil, func(services.GroupCallSnapshot, bool) {}); err != nil {
			t.Fatalf("join %d: %v", id, err)
		}
	}
	err := registry.Join(groupCallID, callGroupID, services.CallParty{ID: 99}, nil, func(services.GroupCallSnapshot, bool) {})
	if err != constant.ErrCallFull {
		t.Fatalf("join over cap: err = %v, want ErrCallFull", err)
	}
	if registry.CloseIfAlone(groupCallID, noop) {
		t.Fatal("CloseIfAlone closed a room with several participants")
	}
}
