package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/services"
)

// defaultCallReconnectGrace is how long a call survives after one side's
// socket closes before the peer receives `call.end` with reason `failed`.
// Media is P2P, so a short signaling blip should not tear the call down.
const defaultCallReconnectGrace = 15 * time.Second

// callFrameFields holds the call-specific fields of an incoming frame. They
// may arrive at the top level or nested under `data`.
type callFrameFields struct {
	CallID         string          `json:"call_id,omitempty"`
	ConversationID string          `json:"conversation_id,omitempty"`
	Media          string          `json:"media,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	SDP            json.RawMessage `json:"sdp,omitempty"`
	Candidate      json.RawMessage `json:"candidate,omitempty"`
	Audio          *bool           `json:"audio,omitempty"`
	Video          *bool           `json:"video,omitempty"`
	To             json.RawMessage `json:"to,omitempty"`
}

type callSessionDescription struct {
	Type string `json:"type"`
	SDP  string `json:"sdp"`
}

type callIceCandidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *int    `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

type callEvent struct {
	Type           string                  `json:"type"`
	CallID         string                  `json:"call_id"`
	ConversationID string                  `json:"conversation_id"`
	From           services.CallParty      `json:"from"`
	Scope          string                  `json:"scope,omitempty"`
	To             *uint                   `json:"to,omitempty"`
	Media          string                  `json:"media,omitempty"`
	Reason         string                  `json:"reason,omitempty"`
	SDP            *callSessionDescription `json:"sdp,omitempty"`
	Candidate      *callIceCandidate       `json:"candidate,omitempty"`
	Audio          *bool                   `json:"audio,omitempty"`
	Video          *bool                   `json:"video,omitempty"`
	// Elsewhere marks a copy of the callee's own accept/reject sent to the
	// callee's other devices so they stop ringing.
	Elsewhere bool `json:"elsewhere,omitempty"`
}

type callErrorEvent struct {
	Type           string `json:"type"`
	Error          string `json:"error"`
	CallID         string `json:"call_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	CallType       string `json:"call_type,omitempty"`
	ActiveCallID   string `json:"active_call_id,omitempty"`
}

// SetCallReconnectGrace overrides how long a call waits for a dropped socket
// before notifying the peer. Intended for tests.
func (c *RealtimeController) SetCallReconnectGrace(d time.Duration) {
	c.callGrace = d
}

func isCallFrame(frameType string) bool {
	switch frameType {
	case "call.invite", "call.ringing", "call.accept", "call.reject",
		"call.offer", "call.answer", "call.ice_candidate", "call.media_state", "call.end",
		"call.join", "call.leave":
		return true
	}
	return false
}

// callerOnly / calleeOnly frames enforce the direction from the contract when
// the server knows who placed the call.
func callDirection(frameType string) (callerOnly, calleeOnly bool) {
	switch frameType {
	case "call.invite", "call.offer":
		return true, false
	case "call.ringing", "call.accept", "call.reject", "call.answer":
		return false, true
	}
	return false, false
}

func (c *RealtimeController) handleCallFrame(ctx context.Context, client *services.RealtimeClient, userID uint, frame realtimeFrame) {
	fields := frame.callFields()
	if err := c.relayCallFrame(ctx, client, userID, frame.Type, fields); err != nil {
		event := callErrorEvent{
			Type:           "error",
			Error:          realtimeErrorMessage(err),
			CallID:         fields.CallID,
			ConversationID: fields.ConversationID,
			CallType:       frame.Type,
		}
		var inProgress callInProgressError
		if errors.As(err, &inProgress) {
			event.ActiveCallID = inProgress.activeCallID
		}
		c.hub.Send(client, event)
	}
}

func (c *RealtimeController) relayCallFrame(ctx context.Context, client *services.RealtimeClient, userID uint, frameType string, fields callFrameFields) error {
	if !uuidPattern.MatchString(fields.CallID) || !uuidPattern.MatchString(fields.ConversationID) {
		return constant.ErrChatInvalidRequest
	}
	if _, known := c.groupCalls.Lookup(fields.CallID); known {
		return c.relayGroupCallFrame(ctx, client, userID, frameType, fields, nil)
	}
	session, known := c.calls.Lookup(fields.CallID)
	if known && frameType != "call.invite" {
		return c.relayDirectCallFrame(ctx, client, userID, frameType, fields, &session, nil)
	}
	// Unknown call (or a new invite): authorize against the database and
	// pick 1:1 or group handling from the conversation type.
	conversationType, members, err := c.chat.CallParticipants(ctx, userID, fields.ConversationID)
	if err != nil {
		return err
	}
	if conversationType == "group" {
		return c.relayGroupCallFrame(ctx, client, userID, frameType, fields, members)
	}
	return c.relayDirectCallFrame(ctx, client, userID, frameType, fields, nil, members)
}

// relayDirectCallFrame handles a 1:1 call. Exactly one of session (a call the
// server knows) or members (the direct conversation's members) is set.
func (c *RealtimeController) relayDirectCallFrame(ctx context.Context, client *services.RealtimeClient, userID uint, frameType string, fields callFrameFields, session *services.CallSession, members []dto.ConversationMemberDto) error {
	if frameType == "call.join" || frameType == "call.leave" {
		return constant.ErrChatInvalidRequest
	}
	event, err := buildCallEvent(frameType, fields)
	if err != nil {
		return err
	}

	var peerID uint
	if session != nil {
		if session.ConversationID != fields.ConversationID {
			return constant.ErrChatForbidden
		}
		callerOnly, calleeOnly := callDirection(frameType)
		switch userID {
		case session.Caller.ID:
			if calleeOnly {
				return constant.ErrChatForbidden
			}
			event.From, peerID = session.Caller, session.Callee.ID
		case session.Callee.ID:
			if callerOnly {
				return constant.ErrChatForbidden
			}
			event.From, peerID = session.Callee, session.Caller.ID
		default:
			return constant.ErrChatForbidden
		}
	} else {
		self, peer, ok := splitCallParticipants(members, userID)
		if !ok {
			return constant.ErrChatForbidden
		}
		if frameType == "call.invite" {
			if _, known := c.calls.Lookup(fields.CallID); !known && !c.calls.AllowInvite(userID) {
				return constant.ErrRateLimited
			}
			if err := c.calls.Start(fields.CallID, fields.ConversationID, self, peer, client); err != nil {
				return err
			}
		}
		event.From, peerID = self, peer.ID
	}

	switch frameType {
	case "call.accept":
		c.calls.Accept(fields.CallID, client)
	case "call.reject", "call.end":
		c.calls.End(fields.CallID)
	default:
		c.calls.Touch(fields.CallID, client)
	}
	if err := c.hub.BroadcastUsers([]uint{peerID}, event); err != nil {
		return err
	}
	if frameType == "call.accept" || frameType == "call.reject" {
		// The callee's other devices are still ringing; tell them the call
		// was handled on another device.
		elsewhere := event
		elsewhere.Elsewhere = true
		return c.hub.SendUserExcept(userID, client, elsewhere)
	}
	return nil
}

func buildCallEvent(frameType string, fields callFrameFields) (callEvent, error) {
	event := callEvent{
		Type:           frameType,
		CallID:         fields.CallID,
		ConversationID: fields.ConversationID,
	}
	switch frameType {
	case "call.invite":
		if fields.Media != "audio" && fields.Media != "video" {
			return event, constant.ErrChatInvalidRequest
		}
		event.Media = fields.Media
	case "call.reject":
		reason := fields.Reason
		if reason == "" {
			reason = "declined"
		}
		if reason != "declined" && reason != "busy" {
			return event, constant.ErrChatInvalidRequest
		}
		event.Reason = reason
	case "call.end", "call.leave":
		reason := fields.Reason
		if reason == "" {
			reason = "hangup"
		}
		switch reason {
		case "hangup", "cancelled", "no_answer", "failed":
		default:
			return event, constant.ErrChatInvalidRequest
		}
		event.Reason = reason
	case "call.offer", "call.answer":
		var sdp callSessionDescription
		if !decodeCallObject(fields.SDP, &sdp) || sdp.SDP == "" ||
			sdp.Type != strings.TrimPrefix(frameType, "call.") {
			return event, constant.ErrChatInvalidRequest
		}
		event.SDP = &sdp
	case "call.ice_candidate":
		var candidate callIceCandidate
		if !decodeCallObject(fields.Candidate, &candidate) {
			return event, constant.ErrChatInvalidRequest
		}
		event.Candidate = &candidate
	case "call.media_state":
		if fields.Audio == nil || fields.Video == nil {
			return event, constant.ErrChatInvalidRequest
		}
		event.Audio, event.Video = fields.Audio, fields.Video
	}
	return event, nil
}

func decodeCallObject(raw json.RawMessage, target interface{}) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	return json.Unmarshal(raw, target) == nil
}

func splitCallParticipants(members []dto.ConversationMemberDto, userID uint) (self, peer services.CallParty, ok bool) {
	var haveSelf, havePeer bool
	for _, member := range members {
		party := callPartyFromMember(member)
		if party.ID == userID {
			self, haveSelf = party, true
		} else if !havePeer {
			peer, havePeer = party, true
		}
	}
	return self, peer, haveSelf && havePeer
}

func callPartyFromMember(member dto.ConversationMemberDto) services.CallParty {
	name := strings.TrimSpace(strings.TrimSpace(member.FirstName) + " " + strings.TrimSpace(member.LastName))
	if name == "" {
		name = member.Username
	}
	return services.CallParty{ID: uint(member.UserID), Username: member.Username, Name: name}
}

// callSocketClosed is invoked once a socket is gone. Calls it was carrying
// are ended with reason `failed` unless the user re-attaches in time.
func (c *RealtimeController) callSocketClosed(client *services.RealtimeClient) {
	c.groupSocketClosed(client)
	userID := client.UserID()
	for _, callID := range c.calls.Detach(client) {
		callID := callID
		time.AfterFunc(c.callGrace, func() {
			session, ok := c.calls.ExpireDetached(callID, userID)
			if !ok {
				return
			}
			from, peerID := session.Caller, session.Callee.ID
			if userID == session.Callee.ID {
				from, peerID = session.Callee, session.Caller.ID
			}
			_ = c.hub.BroadcastUsers([]uint{peerID}, callEvent{
				Type:           "call.end",
				CallID:         session.ID,
				ConversationID: session.ConversationID,
				From:           from,
				Reason:         "failed",
			})
		})
	}
}

func (f realtimeFrame) callFields() callFrameFields {
	fields := callFrameFields{
		CallID:         f.CallID,
		ConversationID: f.ConversationID,
		Media:          f.Media,
		Reason:         f.Reason,
		SDP:            f.SDP,
		Candidate:      f.Candidate,
		Audio:          f.Audio,
		Video:          f.Video,
		To:             f.To,
	}
	var nested callFrameFields
	if data := bytes.TrimSpace(f.Data); len(data) == 0 || data[0] != '{' || json.Unmarshal(data, &nested) != nil {
		return fields
	}
	if fields.CallID == "" {
		fields.CallID = nested.CallID
	}
	if fields.ConversationID == "" {
		fields.ConversationID = nested.ConversationID
	}
	if fields.Media == "" {
		fields.Media = nested.Media
	}
	if fields.Reason == "" {
		fields.Reason = nested.Reason
	}
	if len(fields.SDP) == 0 {
		fields.SDP = nested.SDP
	}
	if len(fields.Candidate) == 0 {
		fields.Candidate = nested.Candidate
	}
	if fields.Audio == nil {
		fields.Audio = nested.Audio
	}
	if fields.Video == nil {
		fields.Video = nested.Video
	}
	if len(fields.To) == 0 {
		fields.To = nested.To
	}
	return fields
}
