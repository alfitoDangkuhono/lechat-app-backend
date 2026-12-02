package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/services"
)

// groupCallAloneTimeout closes a room that still only holds its starter, as a
// safety net behind the frontend's own 45s `call.leave reason=no_answer`.
const groupCallAloneTimeout = 60 * time.Second

// groupCallState is the payload of call.group_state, call.joined and each
// item of call.group_calls.
type groupCallState struct {
	Type           string                          `json:"type,omitempty"`
	CallID         string                          `json:"call_id"`
	ConversationID string                          `json:"conversation_id"`
	Media          string                          `json:"media"`
	StartedBy      uint                            `json:"started_by"`
	StartedAt      time.Time                       `json:"started_at"`
	Ended          bool                            `json:"ended"`
	Participants   []services.GroupCallParticipant `json:"participants"`
}

type groupCallsEvent struct {
	Type  string           `json:"type"`
	Calls []groupCallState `json:"calls"`
}

// callInProgressError carries the id of the room the group already has.
type callInProgressError struct {
	activeCallID string
}

func (e callInProgressError) Error() string { return constant.ErrCallInProgress.Error() }
func (e callInProgressError) Unwrap() error { return constant.ErrCallInProgress }

func newGroupCallState(eventType string, snapshot services.GroupCallSnapshot) groupCallState {
	return groupCallState{
		Type:           eventType,
		CallID:         snapshot.ID,
		ConversationID: snapshot.ConversationID,
		Media:          snapshot.Media,
		StartedBy:      snapshot.StartedBy,
		StartedAt:      snapshot.StartedAt.UTC(),
		Ended:          snapshot.Ended,
		Participants:   snapshot.Participants,
	}
}

// relayGroupCallFrame handles call.* frames of a group (mesh) call. members
// is the conversation's member list when the caller already loaded it.
func (c *RealtimeController) relayGroupCallFrame(ctx context.Context, client *services.RealtimeClient, userID uint, frameType string, fields callFrameFields, members []dto.ConversationMemberDto) error {
	event, err := buildCallEvent(frameType, fields)
	if err != nil {
		return err
	}
	loadMembers := func() ([]dto.ConversationMemberDto, error) {
		if members != nil {
			return members, nil
		}
		conversationType, loaded, err := c.chat.CallParticipants(ctx, userID, fields.ConversationID)
		if err != nil {
			return nil, err
		}
		if conversationType != "group" {
			return nil, constant.ErrChatForbidden
		}
		return loaded, nil
	}

	switch frameType {
	case "call.ringing", "call.accept":
		return constant.ErrChatInvalidRequest

	case "call.invite":
		members, err := loadMembers()
		if err != nil {
			return err
		}
		self, memberIDs := groupSelfAndMemberIDs(members, userID)
		if !c.calls.AllowInvite(userID) {
			return constant.ErrRateLimited
		}
		event.From, event.Scope = self, "group"
		created := false
		activeID, err := c.groupCalls.Start(fields.CallID, fields.ConversationID, fields.Media, self, client, func(snapshot services.GroupCallSnapshot) {
			created = true
			_ = c.hub.BroadcastUsers(otherIDs(memberIDs, userID), event)
			_ = c.hub.BroadcastUsers(memberIDs, newGroupCallState("call.group_state", snapshot))
		})
		if err != nil {
			if activeID != "" {
				return callInProgressError{activeCallID: activeID}
			}
			return err
		}
		if created {
			callID := fields.CallID
			time.AfterFunc(groupCallAloneTimeout, func() { c.closeLonelyGroupCall(callID) })
		}
		return nil

	case "call.join":
		members, err := loadMembers()
		if err != nil {
			return err
		}
		self, memberIDs := groupSelfAndMemberIDs(members, userID)
		event.From, event.Elsewhere = self, true
		return c.groupCalls.Join(fields.CallID, fields.ConversationID, self, client, func(snapshot services.GroupCallSnapshot, rejoined bool) {
			joined := newGroupCallState("call.joined", snapshot)
			joined.Participants = participantsExcept(snapshot.Participants, userID)
			c.hub.Send(client, joined)
			_ = c.hub.SendUserExcept(userID, client, event)
			if !rejoined {
				_ = c.hub.BroadcastUsers(memberIDs, newGroupCallState("call.group_state", snapshot))
			}
		})

	case "call.reject":
		// Not forwarded to participants: only stops the user's other devices
		// from ringing.
		members, err := loadMembers()
		if err != nil {
			return err
		}
		event.From, _ = groupSelfAndMemberIDs(members, userID)
		event.Elsewhere = true
		return c.hub.SendUserExcept(userID, client, event)

	case "call.offer", "call.answer", "call.ice_candidate":
		to, ok := parseCallTarget(fields.To)
		if !ok {
			return constant.ErrChatInvalidRequest
		}
		target, from, err := c.groupCalls.Route(fields.CallID, userID, to, client)
		if err != nil {
			return err
		}
		event.From, event.To = from, &to
		if target != nil {
			c.hub.Send(target, event)
		}
		return nil

	case "call.media_state":
		targets, from, err := c.groupCalls.SetMediaState(fields.CallID, userID, *fields.Audio, *fields.Video, client)
		if err != nil {
			return err
		}
		event.From = from
		for _, target := range targets {
			c.hub.Send(target, event)
		}
		return nil

	case "call.leave", "call.end":
		snapshot, ok := c.groupCalls.Lookup(fields.CallID)
		if !ok || snapshot.ConversationID != fields.ConversationID {
			return constant.ErrChatForbidden
		}
		memberIDs := c.groupStateRecipients(ctx, snapshot)
		return c.groupCalls.Leave(fields.CallID, userID, c.broadcastGroupState(memberIDs))
	}
	return constant.ErrChatInvalidRequest
}

// GroupMemberRemoved drops a user who left or was removed from a group out of
// that group's call. The removed user also receives the new state so their UI
// can close the call.
func (c *RealtimeController) GroupMemberRemoved(conversationID string, userID uint) {
	if c.groupCalls.Empty() {
		return
	}
	recipients := []uint{userID}
	if memberIDs, err := c.chat.ActiveMemberIDs(context.Background(), conversationID); err == nil {
		recipients = append(recipients, memberIDs...)
	}
	c.groupCalls.RemoveMember(conversationID, userID, c.broadcastGroupState(recipients))
}

// sendGroupCalls sends the snapshot of active rooms in the user's groups right
// after auth.ok. It is always sent, even when empty, so stale banners clear.
func (c *RealtimeController) sendGroupCalls(ctx context.Context, client *services.RealtimeClient, userID uint) {
	calls := make([]groupCallState, 0)
	if !c.groupCalls.Empty() {
		conversationIDs, err := c.chat.ActiveGroupConversationIDs(ctx, userID)
		if err != nil {
			return
		}
		for _, snapshot := range c.groupCalls.ActiveIn(conversationIDs) {
			calls = append(calls, newGroupCallState("call.group_state", snapshot))
		}
	}
	c.hub.Send(client, groupCallsEvent{Type: "call.group_calls", Calls: calls})
}

func (c *RealtimeController) groupSocketClosed(client *services.RealtimeClient) {
	userID := client.UserID()
	for _, callID := range c.groupCalls.Detach(client) {
		callID := callID
		time.AfterFunc(c.callGrace, func() {
			snapshot, ok := c.groupCalls.Lookup(callID)
			if !ok {
				return
			}
			c.groupCalls.ExpireDetached(callID, userID, c.broadcastGroupState(c.groupStateRecipients(context.Background(), snapshot)))
		})
	}
}

func (c *RealtimeController) closeLonelyGroupCall(callID string) {
	snapshot, ok := c.groupCalls.Lookup(callID)
	if !ok || len(snapshot.Participants) != 1 {
		return
	}
	c.groupCalls.CloseIfAlone(callID, c.broadcastGroupState(c.groupStateRecipients(context.Background(), snapshot)))
}

// groupStateRecipients returns every active group member, plus the current
// participants as a fallback should the member lookup fail.
func (c *RealtimeController) groupStateRecipients(ctx context.Context, snapshot services.GroupCallSnapshot) []uint {
	recipients := make([]uint, 0, len(snapshot.Participants))
	for _, p := range snapshot.Participants {
		recipients = append(recipients, p.ID)
	}
	if memberIDs, err := c.chat.ActiveMemberIDs(ctx, snapshot.ConversationID); err == nil {
		recipients = append(recipients, memberIDs...)
	}
	return recipients
}

func (c *RealtimeController) broadcastGroupState(recipients []uint) func(services.GroupCallSnapshot) {
	return func(snapshot services.GroupCallSnapshot) {
		_ = c.hub.BroadcastUsers(recipients, newGroupCallState("call.group_state", snapshot))
	}
}

func groupSelfAndMemberIDs(members []dto.ConversationMemberDto, userID uint) (services.CallParty, []uint) {
	var self services.CallParty
	memberIDs := make([]uint, 0, len(members))
	for _, member := range members {
		party := callPartyFromMember(member)
		if party.ID == userID {
			self = party
		}
		memberIDs = append(memberIDs, party.ID)
	}
	return self, memberIDs
}

func otherIDs(ids []uint, exclude uint) []uint {
	others := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id != exclude {
			others = append(others, id)
		}
	}
	return others
}

func participantsExcept(participants []services.GroupCallParticipant, userID uint) []services.GroupCallParticipant {
	others := make([]services.GroupCallParticipant, 0, len(participants))
	for _, p := range participants {
		if p.ID != userID {
			others = append(others, p)
		}
	}
	return others
}

// parseCallTarget accepts `to` as a JSON number or a numeric string ("9").
func parseCallTarget(raw json.RawMessage) (uint, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return 0, false
	}
	text := string(raw)
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, false
		}
	}
	id, err := strconv.ParseUint(text, 10, 64)
	if err != nil || id == 0 || uint64(uint(id)) != id {
		return 0, false
	}
	return uint(id), true
}
