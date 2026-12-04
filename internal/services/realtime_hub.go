package services

import (
	"encoding/json"
	"fmt"
	"sync"

	"lechat-backend/internal/database/models"
	"lechat-backend/internal/observability"
)

type RealtimeHub struct {
	mu      sync.RWMutex
	clients map[*RealtimeClient]struct{}
	rooms   map[string]map[*RealtimeClient]struct{}
}

// RealtimeCloseSessionRevoked is the WebSocket close code sent when the
// session a socket belongs to has been revoked. Clients treat it like a
// session.revoked event: sign out and wipe local data.
const RealtimeCloseSessionRevoked = 4001

type RealtimeClient struct {
	userID      uint
	sessionID   string
	sessionKind string
	send        chan []byte
	done        chan struct{}
	once        sync.Once
	rooms       map[string]struct{}
	// revoked is closed when the session is revoked; the writer then flushes
	// what is queued and closes the socket with RealtimeCloseSessionRevoked.
	revoked    chan struct{}
	revokeOnce sync.Once
}

func NewRealtimeHub() *RealtimeHub {
	return &RealtimeHub{
		clients: make(map[*RealtimeClient]struct{}),
		rooms:   make(map[string]map[*RealtimeClient]struct{}),
	}
}

// Register adds a socket authenticated with a token that has no session
// (issued before sessions existed); it counts as a primary session.
func (h *RealtimeHub) Register(userID uint) *RealtimeClient {
	return h.RegisterSession(userID, "", "")
}

// RegisterSession adds a socket of the given session. An empty kind means
// primary.
func (h *RealtimeHub) RegisterSession(userID uint, sessionID string, sessionKind string) *RealtimeClient {
	if sessionKind == "" {
		sessionKind = models.SessionKindPrimary
	}
	client := &RealtimeClient{
		userID:      userID,
		sessionID:   sessionID,
		sessionKind: sessionKind,
		send:        make(chan []byte, 64),
		done:        make(chan struct{}),
		rooms:       make(map[string]struct{}),
		revoked:     make(chan struct{}),
	}
	h.mu.Lock()
	h.clients[client] = struct{}{}
	h.mu.Unlock()
	return client
}

func (h *RealtimeHub) Unregister(client *RealtimeClient) {
	h.mu.Lock()
	delete(h.clients, client)
	for room := range client.rooms {
		delete(h.rooms[room], client)
		if len(h.rooms[room]) == 0 {
			delete(h.rooms, room)
		}
	}
	h.mu.Unlock()
	client.stop()
}

func (h *RealtimeHub) Join(client *RealtimeClient, conversationID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[client]; !ok {
		return
	}
	if _, ok := client.rooms[conversationID]; ok {
		return
	}
	room := h.rooms[conversationID]
	if room == nil {
		room = make(map[*RealtimeClient]struct{})
		h.rooms[conversationID] = room
	}
	room[client] = struct{}{}
	client.rooms[conversationID] = struct{}{}
}

func (h *RealtimeHub) Leave(client *RealtimeClient, conversationID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(client.rooms, conversationID)
	delete(h.rooms[conversationID], client)
	if len(h.rooms[conversationID]) == 0 {
		delete(h.rooms, conversationID)
	}
}

// IsOnline reports whether userID has at least one live WebSocket connection
// on this server instance.
func (h *RealtimeHub) IsOnline(userID uint) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.clients {
		if client.userID == userID {
			select {
			case <-client.done:
			default:
				return true
			}
		}
	}
	return false
}

func (h *RealtimeHub) IsJoined(client *RealtimeClient, conversationID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, joined := client.rooms[conversationID]
	return joined
}

func (h *RealtimeHub) Send(client *RealtimeClient, event interface{}) bool {
	payload, err := json.Marshal(event)
	if err != nil {
		return false
	}
	select {
	case <-client.done:
		return false
	case client.send <- payload:
		observability.RecordRealtimeDelivery("send", 1, 0)
		return true
	default:
		client.stop()
		observability.RecordRealtimeDelivery("send", 0, 1)
		return false
	}
}

func (h *RealtimeHub) Broadcast(conversationID string, allowedUserIDs []uint, event interface{}) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal realtime event: %w", err)
	}
	delivered, dropped := 0, 0
	allowed := make(map[uint]struct{}, len(allowedUserIDs))
	for _, userID := range allowedUserIDs {
		allowed[userID] = struct{}{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.rooms[conversationID] {
		if _, ok := allowed[client.userID]; !ok {
			continue
		}
		select {
		case <-client.done:
		case client.send <- payload:
			delivered++
		default:
			client.stop()
			dropped++
		}
	}
	observability.RecordRealtimeDelivery("broadcast", delivered, dropped)
	return nil
}

func (h *RealtimeHub) BroadcastUsers(allowedUserIDs []uint, event interface{}) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal realtime event: %w", err)
	}
	delivered, dropped := 0, 0
	allowed := make(map[uint]struct{}, len(allowedUserIDs))
	for _, userID := range allowedUserIDs {
		allowed[userID] = struct{}{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.clients {
		if _, ok := allowed[client.userID]; !ok {
			continue
		}
		select {
		case <-client.done:
		case client.send <- payload:
			delivered++
		default:
			client.stop()
			dropped++
		}
	}
	observability.RecordRealtimeDelivery("broadcast_users", delivered, dropped)
	return nil
}

// SendUserExcept delivers event to every socket of userID except the given one
// (typically the socket that originated the event).
func (h *RealtimeHub) SendUserExcept(userID uint, except *RealtimeClient, event interface{}) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal realtime event: %w", err)
	}
	delivered, dropped := 0, 0
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.clients {
		if client.userID != userID || client == except {
			continue
		}
		select {
		case <-client.done:
		case client.send <- payload:
			delivered++
		default:
			client.stop()
			dropped++
		}
	}
	observability.RecordRealtimeDelivery("send_user", delivered, dropped)
	return nil
}

// SendUserPrimary delivers event to every socket of userID that belongs to a
// primary session (the phone), for device-management events.
func (h *RealtimeHub) SendUserPrimary(userID uint, event interface{}) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal realtime event: %w", err)
	}
	delivered, dropped := 0, 0
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.clients {
		if client.userID != userID || client.sessionKind != models.SessionKindPrimary {
			continue
		}
		select {
		case <-client.done:
		case client.send <- payload:
			delivered++
		default:
			client.stop()
			dropped++
		}
	}
	observability.RecordRealtimeDelivery("send_user_primary", delivered, dropped)
	return nil
}

// CloseSession queues event on every socket of sessionID and then has each
// close with RealtimeCloseSessionRevoked once what was queued before it is
// written. It returns how many sockets it closed. A socket whose queue is
// full is closed without the event.
func (h *RealtimeHub) CloseSession(sessionID string, event interface{}) (int, error) {
	if sessionID == "" {
		return 0, nil
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return 0, fmt.Errorf("marshal realtime event: %w", err)
	}
	closed, dropped := 0, 0
	h.mu.RLock()
	defer h.mu.RUnlock()
	for client := range h.clients {
		if client.sessionID != sessionID {
			continue
		}
		select {
		case <-client.done:
			continue
		case client.send <- payload:
		default:
			dropped++
		}
		client.revoke()
		closed++
	}
	observability.RecordRealtimeDelivery("close_session", closed-dropped, dropped)
	return closed, nil
}

// Stats returns connection, distinct-user and room counts for telemetry.
func (h *RealtimeHub) Stats() (connections, onlineUsers, rooms int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	users := make(map[uint]struct{}, len(h.clients))
	for client := range h.clients {
		users[client.userID] = struct{}{}
	}
	return len(h.clients), len(users), len(h.rooms)
}

func (c *RealtimeClient) UserID() uint {
	return c.userID
}

func (c *RealtimeClient) SessionID() string {
	return c.sessionID
}

func (c *RealtimeClient) SessionKind() string {
	return c.sessionKind
}

// Revoked is closed when the client's session has been revoked.
func (c *RealtimeClient) Revoked() <-chan struct{} {
	return c.revoked
}

func (c *RealtimeClient) revoke() {
	c.revokeOnce.Do(func() {
		close(c.revoked)
	})
}

func (c *RealtimeClient) SendQueue() <-chan []byte {
	return c.send
}

func (c *RealtimeClient) Done() <-chan struct{} {
	return c.done
}

func (c *RealtimeClient) stop() {
	c.once.Do(func() {
		close(c.done)
	})
}
