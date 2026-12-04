package services

import "sync"

// LinkNotifier wakes long-polls waiting on a device link when its status
// changes. In-memory: with more than one server process a waiter is woken
// only by changes made in its own process, and otherwise answers when its
// wait runs out.
type LinkNotifier struct {
	mu      sync.Mutex
	waiters map[string]map[chan struct{}]struct{}
}

func NewLinkNotifier() *LinkNotifier {
	return &LinkNotifier{waiters: make(map[string]map[chan struct{}]struct{})}
}

// Subscribe returns a channel that receives after the next Notify of
// linkID, and a cancel that must be called when done waiting. Subscribe
// before reading the status so a change in between is not missed.
func (n *LinkNotifier) Subscribe(linkID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	n.mu.Lock()
	if n.waiters[linkID] == nil {
		n.waiters[linkID] = make(map[chan struct{}]struct{})
	}
	n.waiters[linkID][ch] = struct{}{}
	n.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			n.mu.Lock()
			delete(n.waiters[linkID], ch)
			if len(n.waiters[linkID]) == 0 {
				delete(n.waiters, linkID)
			}
			n.mu.Unlock()
		})
	}
}

// Notify wakes every current waiter of linkID.
func (n *LinkNotifier) Notify(linkID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ch := range n.waiters[linkID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Waiting reports how many waiters linkID has (for tests and telemetry).
func (n *LinkNotifier) Waiting(linkID string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.waiters[linkID])
}
