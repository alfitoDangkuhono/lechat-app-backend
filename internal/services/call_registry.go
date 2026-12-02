package services

import (
	"sync"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/observability"
)

const (
	// callRingingTTL bounds how long an unanswered invite is remembered. The
	// contract's ring timeout is 45s on both sides; this leaves headroom.
	callRingingTTL    = 2 * time.Minute
	callInviteWindow  = time.Minute
	callInviteMaxRate = 20
)

// CallParty is the public identity of one side of a call, sent as `from`.
type CallParty struct {
	ID       uint   `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

// CallSession is a snapshot of one 1:1 call tracked by the server.
type CallSession struct {
	ID             string
	ConversationID string
	Caller         CallParty
	Callee         CallParty
	Accepted       bool
	CreatedAt      time.Time
}

type callState struct {
	CallSession
	callerClient *RealtimeClient
	calleeClient *RealtimeClient
}

// CallRegistry keeps in-memory state for WebRTC calls whose signaling is
// relayed over the realtime socket. Media never touches the server; this only
// exists to enforce call direction and to notify the peer when one side's
// socket disappears mid-call.
type CallRegistry struct {
	mu            sync.Mutex
	calls         map[string]*callState
	inviteLimiter *messageRateLimiter
}

func NewCallRegistry() *CallRegistry {
	return &CallRegistry{
		calls:         make(map[string]*callState),
		inviteLimiter: newMessageRateLimiter(callInviteWindow, callInviteMaxRate),
	}
}

// Start registers a new call placed by caller from client. Re-sending the same
// invite (same id, caller and conversation) is idempotent.
func (r *CallRegistry) Start(callID, conversationID string, caller, callee CallParty, client *RealtimeClient) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.purgeLocked(now)

	if existing, ok := r.calls[callID]; ok {
		if existing.Caller.ID != caller.ID || existing.ConversationID != conversationID || existing.Callee.ID != callee.ID {
			return constant.ErrChatConflict
		}
		existing.callerClient = client
		return nil
	}
	r.calls[callID] = &callState{
		CallSession: CallSession{
			ID:             callID,
			ConversationID: conversationID,
			Caller:         caller,
			Callee:         callee,
			CreatedAt:      now,
		},
		callerClient: client,
	}
	return nil
}

// AllowInvite applies the per-user invite rate limit shared by 1:1 and group
// calls.
func (r *CallRegistry) AllowInvite(userID uint) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inviteLimiter.allow(userID)
}

// Lookup returns a snapshot of the call, if the server knows it.
func (r *CallRegistry) Lookup(callID string) (CallSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return CallSession{}, false
	}
	return call.CallSession, true
}

// Accept marks the call answered and binds it to the callee socket that
// accepted, so a later disconnect of that socket ends the call.
func (r *CallRegistry) Accept(callID string, client *RealtimeClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if call, ok := r.calls[callID]; ok && call.Callee.ID == client.UserID() {
		call.Accepted = true
		call.calleeClient = client
	}
}

// Touch rebinds a participant to the socket that just sent a frame for the
// call (e.g. after a reconnect). The callee is only bound once accepted, so
// other ringing devices do not take over the call.
func (r *CallRegistry) Touch(callID string, client *RealtimeClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return
	}
	switch client.UserID() {
	case call.Caller.ID:
		call.callerClient = client
	case call.Callee.ID:
		if call.Accepted {
			call.calleeClient = client
		}
	}
}

// End forgets the call.
func (r *CallRegistry) End(callID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if call, ok := r.calls[callID]; ok {
		observability.RecordCallEnded("direct", "ended", call.Accepted, call.CreatedAt)
		delete(r.calls, callID)
	}
}

// ActiveCount reports how many 1:1 calls are ringing or in progress.
func (r *CallRegistry) ActiveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// Detach unbinds a closed socket from every call it was carrying and returns
// the ids of those calls. The caller should wait for a grace period and then
// call ExpireDetached to decide whether the call really failed.
func (r *CallRegistry) Detach(client *RealtimeClient) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var detached []string
	for id, call := range r.calls {
		if call.callerClient == client {
			call.callerClient = nil
			detached = append(detached, id)
		}
		if call.calleeClient == client {
			call.calleeClient = nil
			detached = append(detached, id)
		}
	}
	return detached
}

// ExpireDetached ends the call if userID's side is still without a socket and
// returns the session so the peer can be told. ok is false when the call is
// already gone or the user re-attached from another socket.
func (r *CallRegistry) ExpireDetached(callID string, userID uint) (CallSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.calls[callID]
	if !ok {
		return CallSession{}, false
	}
	switch {
	case userID == call.Caller.ID && call.callerClient == nil:
	case userID == call.Callee.ID && call.Accepted && call.calleeClient == nil:
	default:
		return CallSession{}, false
	}
	delete(r.calls, callID)
	observability.RecordCallEnded("direct", "disconnected", call.Accepted, call.CreatedAt)
	return call.CallSession, true
}

func (r *CallRegistry) purgeLocked(now time.Time) {
	for id, call := range r.calls {
		if !call.Accepted && now.Sub(call.CreatedAt) > callRingingTTL {
			delete(r.calls, id)
			observability.RecordCallEnded("direct", "ring_timeout", false, call.CreatedAt)
		}
	}
}
