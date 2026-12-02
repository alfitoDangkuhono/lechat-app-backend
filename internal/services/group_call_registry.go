package services

import (
	"sort"
	"sync"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/observability"
)

// MaxGroupCallParticipants caps a mesh call; beyond this an SFU is needed.
const MaxGroupCallParticipants = 8

// GroupCallParticipant is one participant as exposed to clients.
type GroupCallParticipant struct {
	CallParty
	Audio bool `json:"audio"`
	Video bool `json:"video"`
}

// GroupCallSnapshot is an immutable copy of a group call room.
type GroupCallSnapshot struct {
	ID             string
	ConversationID string
	Media          string
	StartedBy      uint
	StartedAt      time.Time
	// Participants are ordered by join time.
	Participants []GroupCallParticipant
	Ended        bool
}

type groupParticipant struct {
	GroupCallParticipant
	seq    uint64
	client *RealtimeClient
}

type groupCall struct {
	id             string
	conversationID string
	media          string
	startedBy      uint
	startedAt      time.Time
	participants   map[uint]*groupParticipant
	// peakParticipants is the most participants seen at once (telemetry).
	peakParticipants int
}

// GroupCallRegistry holds in-memory mesh call rooms, one per group
// conversation at most.
//
// Every mutating method runs its notify callback while still holding the
// registry lock. Callbacks only enqueue onto client send queues (which never
// block), so this guarantees that state broadcasts reach every socket in the
// same order the mutations happened, e.g. old participants see the
// call.group_state that contains a joiner before any offer from that joiner.
type GroupCallRegistry struct {
	mu             sync.Mutex
	calls          map[string]*groupCall
	byConversation map[string]string
	seq            uint64
}

func NewGroupCallRegistry() *GroupCallRegistry {
	return &GroupCallRegistry{
		calls:          make(map[string]*groupCall),
		byConversation: make(map[string]string),
	}
}

// Stats reports active group calls and their total participants.
func (r *GroupCallRegistry) Stats() (calls, participants int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		participants += len(call.participants)
	}
	return len(r.calls), participants
}

// Empty reports whether no group call is active (cheap pre-check before
// hitting the database).
func (r *GroupCallRegistry) Empty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls) == 0
}

func (r *GroupCallRegistry) Lookup(callID string) (GroupCallSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return GroupCallSnapshot{}, false
	}
	return call.snapshot(), true
}

// ActiveIn returns the rooms of the given conversations.
func (r *GroupCallRegistry) ActiveIn(conversationIDs []string) []GroupCallSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshots := make([]GroupCallSnapshot, 0)
	for _, conversationID := range conversationIDs {
		if callID, ok := r.byConversation[conversationID]; ok {
			snapshots = append(snapshots, r.calls[callID].snapshot())
		}
	}
	return snapshots
}

// Start creates a room with the starter as its first participant. When the
// conversation already has a room, ErrCallInProgress is returned together with
// that room's id. Re-sending the same invite is a no-op (notify is not run).
func (r *GroupCallRegistry) Start(callID, conversationID, media string, starter CallParty, client *RealtimeClient, notify func(GroupCallSnapshot)) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.calls[callID]; ok {
		if existing.conversationID != conversationID || existing.startedBy != starter.ID {
			return "", constant.ErrChatConflict
		}
		if p, ok := existing.participants[starter.ID]; ok {
			p.client = client
		}
		return "", nil
	}
	if activeID, ok := r.byConversation[conversationID]; ok {
		return activeID, constant.ErrCallInProgress
	}
	now := time.Now()
	call := &groupCall{
		id:             callID,
		conversationID: conversationID,
		media:          media,
		startedBy:      starter.ID,
		startedAt:      now,
		participants:   make(map[uint]*groupParticipant),
	}
	call.participants[starter.ID] = r.newParticipant(starter, media, now, client)
	call.peakParticipants = max(call.peakParticipants, len(call.participants))
	r.calls[callID] = call
	r.byConversation[conversationID] = callID
	notify(call.snapshot())
	return "", nil
}

// Join adds party to the room (or re-binds its socket when it already is a
// participant, rejoined = true).
func (r *GroupCallRegistry) Join(callID, conversationID string, party CallParty, client *RealtimeClient, notify func(snapshot GroupCallSnapshot, rejoined bool)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok || call.conversationID != conversationID {
		return constant.ErrCallNotFound
	}
	if p, ok := call.participants[party.ID]; ok {
		p.client = client
		notify(call.snapshot(), true)
		return nil
	}
	if len(call.participants) >= MaxGroupCallParticipants {
		return constant.ErrCallFull
	}
	call.participants[party.ID] = r.newParticipant(party, call.media, time.Now(), client)
	call.peakParticipants = max(call.peakParticipants, len(call.participants))
	notify(call.snapshot(), false)
	return nil
}

// Route resolves the bound socket of `to` for a peer-to-peer frame from
// `from`, re-binding the sender to client. target is nil when the recipient
// is temporarily without a socket.
func (r *GroupCallRegistry) Route(callID string, from, to uint, client *RealtimeClient) (*RealtimeClient, CallParty, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return nil, CallParty{}, constant.ErrChatForbidden
	}
	sender, ok := call.participants[from]
	if !ok {
		return nil, CallParty{}, constant.ErrChatForbidden
	}
	recipient, ok := call.participants[to]
	if !ok || to == from {
		return nil, CallParty{}, constant.ErrChatInvalidRequest
	}
	sender.client = client
	return recipient.client, sender.CallParty, nil
}

// SetMediaState stores the participant's mic/camera state and returns the
// bound sockets of every other participant.
func (r *GroupCallRegistry) SetMediaState(callID string, userID uint, audio, video bool, client *RealtimeClient) ([]*RealtimeClient, CallParty, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return nil, CallParty{}, constant.ErrChatForbidden
	}
	p, ok := call.participants[userID]
	if !ok {
		return nil, CallParty{}, constant.ErrChatForbidden
	}
	p.Audio, p.Video, p.client = audio, video, client
	targets := make([]*RealtimeClient, 0, len(call.participants)-1)
	for id, other := range call.participants {
		if id != userID && other.client != nil {
			targets = append(targets, other.client)
		}
	}
	return targets, p.CallParty, nil
}

// Leave removes a participant; the room ends when it becomes empty.
func (r *GroupCallRegistry) Leave(callID string, userID uint, notify func(GroupCallSnapshot)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return constant.ErrChatForbidden
	}
	if _, ok := call.participants[userID]; !ok {
		return constant.ErrChatForbidden
	}
	r.removeLocked(call, userID, notify)
	return nil
}

// RemoveMember drops userID from the conversation's room, if any (used when
// the user leaves or is removed from the group).
func (r *GroupCallRegistry) RemoveMember(conversationID string, userID uint, notify func(GroupCallSnapshot)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	callID, ok := r.byConversation[conversationID]
	if !ok {
		return
	}
	call := r.calls[callID]
	if _, ok := call.participants[userID]; ok {
		r.removeLocked(call, userID, notify)
	}
}

// Detach unbinds a closed socket and returns the calls it was carrying.
func (r *GroupCallRegistry) Detach(client *RealtimeClient) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var detached []string
	for id, call := range r.calls {
		if p, ok := call.participants[client.UserID()]; ok && p.client == client {
			p.client = nil
			detached = append(detached, id)
		}
	}
	return detached
}

// ExpireDetached removes userID when its socket is still unbound.
func (r *GroupCallRegistry) ExpireDetached(callID string, userID uint, notify func(GroupCallSnapshot)) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return false
	}
	p, ok := call.participants[userID]
	if !ok || p.client != nil {
		return false
	}
	r.removeLocked(call, userID, notify)
	return true
}

// CloseIfAlone ends the room when the starter is still its only participant.
func (r *GroupCallRegistry) CloseIfAlone(callID string, notify func(GroupCallSnapshot)) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok || len(call.participants) != 1 {
		return false
	}
	if _, ok := call.participants[call.startedBy]; !ok {
		return false
	}
	r.removeLocked(call, call.startedBy, notify)
	return true
}

func (r *GroupCallRegistry) newParticipant(party CallParty, media string, now time.Time, client *RealtimeClient) *groupParticipant {
	r.seq++
	return &groupParticipant{
		GroupCallParticipant: GroupCallParticipant{CallParty: party, Audio: true, Video: media == "video"},
		seq:                  r.seq,
		client:               client,
	}
}

func (r *GroupCallRegistry) removeLocked(call *groupCall, userID uint, notify func(GroupCallSnapshot)) {
	delete(call.participants, userID)
	if len(call.participants) == 0 {
		delete(r.calls, call.id)
		delete(r.byConversation, call.conversationID)
		observability.RecordCallEnded("group", "ended", call.peakParticipants > 1, call.startedAt)
	}
	notify(call.snapshot())
}

func (c *groupCall) snapshot() GroupCallSnapshot {
	ordered := make([]*groupParticipant, 0, len(c.participants))
	for _, p := range c.participants {
		ordered = append(ordered, p)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].seq < ordered[j].seq })
	participants := make([]GroupCallParticipant, 0, len(ordered))
	for _, p := range ordered {
		participants = append(participants, p.GroupCallParticipant)
	}
	return GroupCallSnapshot{
		ID:             c.id,
		ConversationID: c.conversationID,
		Media:          c.media,
		StartedBy:      c.startedBy,
		StartedAt:      c.startedAt,
		Participants:   participants,
		Ended:          len(c.participants) == 0,
	}
}
