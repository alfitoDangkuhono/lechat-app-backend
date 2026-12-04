package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
)

// --- in-memory store -------------------------------------------------------

type memoryLinkStore struct {
	mu       sync.Mutex
	links    map[string]models.DeviceLink
	users    map[uint]dto.LinkUser
	linked   map[uint]int64
	sessions []models.UserSession
	nextID   int
	// beforeMutate, when set, runs at the start of Mutate, between a
	// caller's unlocked read and its transaction.
	beforeMutate func()
	mutateLocks  []uint // lockUserID of every Mutate
}

func newMemoryLinkStore() *memoryLinkStore {
	return &memoryLinkStore{
		links:  map[string]models.DeviceLink{},
		users:  map[uint]dto.LinkUser{},
		linked: map[uint]int64{},
	}
}

func (s *memoryLinkStore) Create(ctx context.Context, link models.DeviceLink) (models.DeviceLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	link.ID = "link-" + string(rune('0'+s.nextID))
	s.links[link.ID] = link
	return link, nil
}

func (s *memoryLinkStore) Get(ctx context.Context, linkID string) (models.DeviceLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	link, ok := s.links[linkID]
	if !ok {
		return models.DeviceLink{}, constant.ErrDeviceLinkNotFound
	}
	return link, nil
}

func (s *memoryLinkStore) Mutate(ctx context.Context, linkID string, lockUserID uint, change func(tx interfaces.IDeviceLinkTx, link *models.DeviceLink) error) (models.DeviceLink, error) {
	if hook := s.beforeMutate; hook != nil {
		s.beforeMutate = nil
		hook()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mutateLocks = append(s.mutateLocks, lockUserID)
	link, ok := s.links[linkID]
	if !ok {
		return models.DeviceLink{}, constant.ErrDeviceLinkNotFound
	}
	tx := &memoryLinkTx{store: s, lockedID: lockUserID}
	if err := change(tx, &link); err != nil {
		return models.DeviceLink{}, err // rolled back: nothing saved
	}
	s.links[linkID] = link
	s.sessions = append(s.sessions, tx.created...)
	for _, session := range tx.created {
		s.linked[session.UserID]++
	}
	return link, nil
}

type memoryLinkTx struct {
	store    *memoryLinkStore
	lockedID uint
	created  []models.UserSession
}

// LockUser enforces the repository's rule: only the user Mutate locked
// before the link.
func (t *memoryLinkTx) LockUser(userID uint) (dto.LinkUser, error) {
	if userID == 0 || userID != t.lockedID {
		return dto.LinkUser{}, fmt.Errorf("user %d was not locked before the link", userID)
	}
	user, ok := t.store.users[userID]
	if !ok {
		return dto.LinkUser{}, errors.New("no such user")
	}
	return user, nil
}

func (t *memoryLinkTx) CountActiveLinked(userID uint) (int64, error) {
	return t.store.linked[userID], nil
}

func (t *memoryLinkTx) CreateSession(session models.UserSession) (models.UserSession, error) {
	session.ID = "session-linked"
	session.CreatedAt = time.Date(2026, 12, 3, 9, 1, 0, 0, time.UTC)
	t.created = append(t.created, session)
	return session, nil
}

type linkSessionNotifierStub struct {
	linkedUser    uint
	linkedSession models.UserSession
	linkedCalls   int
}

func (s *linkSessionNotifierStub) SessionsRevoked(uint, string, []models.UserSession) {}
func (s *linkSessionNotifierStub) DeviceLinked(userID uint, session models.UserSession) {
	s.linkedCalls++
	s.linkedUser = userID
	s.linkedSession = session
}

// --- fixtures --------------------------------------------------------------

const linkOwner = uint(42)

func p256Key(t *testing.T) string {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}

type linkFixture struct {
	service  *DeviceLinkService
	store    *memoryLinkStore
	waiters  *LinkNotifier
	notifier *linkSessionNotifierStub
	clock    *fakeClock
	identity string
}

func newLinkFixture(t *testing.T) *linkFixture {
	identity := p256Key(t)
	store := newMemoryLinkStore()
	store.users[linkOwner] = dto.LinkUser{Username: "jane", Email: "jane@example.com", PublicKey: &identity}
	waiters := NewLinkNotifier()
	notifier := &linkSessionNotifierStub{}
	clock := &fakeClock{now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	service := NewDeviceLinkService(store, waiters, notifier)
	service.now = clock.Now
	return &linkFixture{service: service, store: store, waiters: waiters, notifier: notifier, clock: clock, identity: identity}
}

func (f *linkFixture) create(t *testing.T) (string, string) {
	t.Helper()
	created, err := f.service.Create(context.Background(), request.CreateDeviceLinkRequest{}, dto.SessionDevice{
		UserAgent: uaChromeWindows, IP: "203.0.113.7",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return created.LinkID, created.PollToken
}

func (f *linkFixture) approveRequest(t *testing.T) request.ApproveDeviceLinkRequest {
	return request.ApproveDeviceLinkRequest{
		IdentityPublicKey:       f.identity,
		PhoneEphemeralPublicKey: p256Key(t),
		Ciphertext:              base64.StdEncoding.EncodeToString(make([]byte, 200)),
		IV:                      base64.StdEncoding.EncodeToString(make([]byte, 12)),
	}
}

// approved creates a link and takes it through scan and approve.
func (f *linkFixture) approved(t *testing.T) (string, string, request.ApproveDeviceLinkRequest) {
	t.Helper()
	linkID, token := f.create(t)
	if _, err := f.service.Scan(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("scan: %v", err)
	}
	req := f.approveRequest(t)
	if err := f.service.Approve(context.Background(), linkID, linkOwner, "11111111-1111-1111-1111-111111111111", req); err != nil {
		t.Fatalf("approve: %v", err)
	}
	return linkID, token, req
}

func (f *linkFixture) link(linkID string) models.DeviceLink {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	return f.store.links[linkID]
}

func (f *linkFixture) setStatus(linkID, status string) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	link := f.store.links[linkID]
	link.Status = status
	if status != models.DeviceLinkApproved {
		link.ClearBundle()
	}
	f.store.links[linkID] = link
}

func expectErr(t *testing.T, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

// --- create & status -------------------------------------------------------

func TestDeviceLinkCreate(t *testing.T) {
	f := newLinkFixture(t)
	created, err := f.service.Create(context.Background(), request.CreateDeviceLinkRequest{Platform: "WEB"}, dto.SessionDevice{
		UserAgent: uaChromeWindows, IP: "203.0.113.7",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(created.PollToken)
	if err != nil || len(raw) != 32 {
		t.Fatalf("poll token must be 32 random bytes in base64url: %q", created.PollToken)
	}
	if created.TTLSeconds != 120 || !created.ExpiresAt.Equal(f.clock.Now().Add(120*time.Second)) {
		t.Errorf("ttl = %d, expires = %v", created.TTLSeconds, created.ExpiresAt)
	}
	link := f.link(created.LinkID)
	hash := sha256.Sum256([]byte(created.PollToken))
	if string(link.PollTokenHash) != string(hash[:]) {
		t.Error("only the token's SHA-256 may be stored")
	}
	if link.Status != models.DeviceLinkPending || link.Platform != "web" || link.DeviceName != "Chrome di Windows" ||
		link.CreatedIP == nil || *link.CreatedIP != "203.0.113.7" || link.UserID != nil {
		t.Errorf("link = %#v", link)
	}
}

func TestDeviceLinkCreateRejectsNonWebPlatform(t *testing.T) {
	f := newLinkFixture(t)
	_, err := f.service.Create(context.Background(), request.CreateDeviceLinkRequest{Platform: "android"}, dto.SessionDevice{})
	expectErr(t, err, constant.ErrInvalidDevicePlatform)
}

func TestDeviceLinkCreateUsesClientDeviceName(t *testing.T) {
	f := newLinkFixture(t)
	created, _ := f.service.Create(context.Background(), request.CreateDeviceLinkRequest{DeviceName: "Laptop kantor"}, dto.SessionDevice{UserAgent: uaChromeWindows})
	if got := f.link(created.LinkID).DeviceName; got != "Laptop kantor" {
		t.Errorf("device name = %q", got)
	}
}

func TestDeviceLinkStatusRequiresMatchingToken(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token := f.create(t)

	got, err := f.service.Status(context.Background(), linkID, token, 0)
	if err != nil || got.Status != models.DeviceLinkPending {
		t.Fatalf("status = %#v, %v", got, err)
	}
	for _, bad := range []string{"", "wrong", token + "x"} {
		_, err := f.service.Status(context.Background(), linkID, bad, 0)
		expectErr(t, err, constant.ErrDeviceLinkNotFound)
	}
	_, err = f.service.Status(context.Background(), "link-unknown", token, 0)
	expectErr(t, err, constant.ErrDeviceLinkNotFound)
}

func TestDeviceLinkStatusReportsExpiryBeforeCleanup(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token := f.create(t)
	f.clock.Advance(models.DeviceLinkTTL)

	got, err := f.service.Status(context.Background(), linkID, token, 0)
	if err != nil || got.Status != models.DeviceLinkExpired {
		t.Fatalf("status = %#v, %v", got, err)
	}
}

// --- long-poll -------------------------------------------------------------

func TestDeviceLinkLongPollWakesOnScan(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now // real time: the poll waits on real timers
	linkID, token := f.create(t)

	result := make(chan dto.DeviceLinkStatusDto, 1)
	go func() {
		got, _ := f.service.Status(context.Background(), linkID, token, 25)
		result <- got
	}()
	waitForWaiter(t, f.waiters, linkID)

	if _, err := f.service.Scan(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("scan: %v", err)
	}
	select {
	case got := <-result:
		if got.Status != models.DeviceLinkScanned {
			t.Errorf("status = %q, want scanned", got.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll was not woken by the scan")
	}
	if n := f.waiters.Waiting(linkID); n != 0 {
		t.Errorf("waiter not removed: %d", n)
	}
}

func waitForWaiter(t *testing.T, waiters *LinkNotifier, linkID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for waiters.Waiting(linkID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("long-poll never started waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDeviceLinkLongPollReturnsAtOnceForActionableStatus(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now
	linkID, token, _ := f.approved(t)

	start := time.Now()
	got, err := f.service.Status(context.Background(), linkID, token, 25)
	if err != nil || got.Status != models.DeviceLinkApproved {
		t.Fatalf("status = %#v, %v", got, err)
	}
	if time.Since(start) > time.Second {
		t.Error("an approved link must be answered without waiting")
	}
}

func TestDeviceLinkLongPollTimesOutWithUnchangedStatus(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now
	linkID, token := f.create(t)

	start := time.Now()
	got, err := f.service.Status(context.Background(), linkID, token, 1)
	if err != nil || got.Status != models.DeviceLinkPending {
		t.Fatalf("status = %#v, %v", got, err)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("waited %v, want about 1s", elapsed)
	}
}

func TestDeviceLinkLongPollAnswersExpiredAtExpiry(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now
	linkID, token := f.create(t)
	f.store.mu.Lock()
	link := f.store.links[linkID]
	link.ExpiresAt = time.Now().Add(100 * time.Millisecond)
	f.store.links[linkID] = link
	f.store.mu.Unlock()

	start := time.Now()
	got, err := f.service.Status(context.Background(), linkID, token, 25)
	if err != nil || got.Status != models.DeviceLinkExpired {
		t.Fatalf("status = %#v, %v", got, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("long-poll must end when the link expires")
	}
}

func TestDeviceLinkLongPollEndsWhenClientLeaves(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now
	linkID, token := f.create(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitForWaiter(t, f.waiters, linkID)
		cancel()
	}()

	_, err := f.service.Status(ctx, linkID, token, 25)
	expectErr(t, err, context.Canceled)
}

func TestDeviceLinkLongPollIgnoresWakeWithoutChange(t *testing.T) {
	f := newLinkFixture(t)
	f.service.now = time.Now
	linkID, token := f.create(t)
	if _, err := f.service.Scan(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("scan: %v", err)
	}

	result := make(chan dto.DeviceLinkStatusDto, 1)
	go func() {
		got, _ := f.service.Status(context.Background(), linkID, token, 25)
		result <- got
	}()
	waitForWaiter(t, f.waiters, linkID)

	// The same phone scanning again changes nothing: keep waiting.
	if _, err := f.service.Scan(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	select {
	case got := <-result:
		t.Fatalf("returned %q without a status change", got.Status)
	case <-time.After(200 * time.Millisecond):
	}

	if err := f.service.Approve(context.Background(), linkID, linkOwner, "", f.approveRequest(t)); err != nil {
		t.Fatalf("approve: %v", err)
	}
	select {
	case got := <-result:
		if got.Status != models.DeviceLinkApproved {
			t.Errorf("status = %q, want approved", got.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll was not woken by the approval")
	}
}

// --- scan ------------------------------------------------------------------

func TestDeviceLinkScan(t *testing.T) {
	f := newLinkFixture(t)
	linkID, _ := f.create(t)

	scanned, err := f.service.Scan(context.Background(), linkID, linkOwner)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if scanned.LinkID != linkID || scanned.DeviceName != "Chrome di Windows" || scanned.Platform != "web" ||
		scanned.CreatedIP == nil || *scanned.CreatedIP != "203.0.113.7" || scanned.ApproxLocation != nil {
		t.Errorf("scan = %#v", scanned)
	}
	link := f.link(linkID)
	if link.Status != models.DeviceLinkScanned || link.UserID == nil || *link.UserID != linkOwner || link.ScannedAt == nil {
		t.Errorf("link = %#v", link)
	}

	if _, err := f.service.Scan(context.Background(), linkID, linkOwner); err != nil {
		t.Errorf("same account scanning again must succeed: %v", err)
	}
	_, err = f.service.Scan(context.Background(), linkID, 7)
	expectErr(t, err, constant.ErrDeviceLinkOtherAccount)
	if *f.link(linkID).UserID != linkOwner {
		t.Error("another account must not take over the link")
	}
}

func TestDeviceLinkScanRefusesExpiredAndFinishedLinks(t *testing.T) {
	f := newLinkFixture(t)
	expired, _ := f.create(t)
	f.clock.Advance(models.DeviceLinkTTL)
	_, err := f.service.Scan(context.Background(), expired, linkOwner)
	expectErr(t, err, constant.ErrDeviceLinkExpired)

	for _, status := range []string{models.DeviceLinkConsumed, models.DeviceLinkRejected} {
		linkID, _ := f.create(t)
		f.setStatus(linkID, status)
		_, err := f.service.Scan(context.Background(), linkID, linkOwner)
		expectErr(t, err, constant.ErrDeviceLinkUnavailable)
	}
	_, err = f.service.Scan(context.Background(), "link-unknown", linkOwner)
	expectErr(t, err, constant.ErrDeviceLinkNotFound)
}

// --- approve ---------------------------------------------------------------

func TestDeviceLinkApproveStoresBundle(t *testing.T) {
	f := newLinkFixture(t)
	linkID, _, req := f.approved(t)

	link := f.link(linkID)
	if link.Status != models.DeviceLinkApproved || link.ApprovedAt == nil ||
		link.BundleCiphertext == nil || *link.BundleCiphertext != req.Ciphertext ||
		link.BundleIV == nil || *link.BundleIV != req.IV ||
		link.PhoneEphemeralPublicKey == nil || *link.PhoneEphemeralPublicKey != req.PhoneEphemeralPublicKey ||
		link.ApproverSessionID == nil || *link.ApproverSessionID != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("link = %#v", link)
	}
	if !link.ExpiresAt.Equal(f.clock.Now().Add(models.DeviceLinkTTL)) {
		t.Error("approving must not extend the link")
	}
}

func TestDeviceLinkApproveByLegacyTokenLeavesApproverEmpty(t *testing.T) {
	f := newLinkFixture(t)
	linkID, _ := f.create(t)
	f.service.Scan(context.Background(), linkID, linkOwner)
	if err := f.service.Approve(context.Background(), linkID, linkOwner, "", f.approveRequest(t)); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if f.link(linkID).ApproverSessionID != nil {
		t.Error("approver session must be NULL for a token without a session")
	}
}

func TestDeviceLinkApproveValidatesBundleFormat(t *testing.T) {
	f := newLinkFixture(t)
	linkID, _ := f.create(t)
	f.service.Scan(context.Background(), linkID, linkOwner)

	tests := []struct {
		name   string
		mutate func(*request.ApproveDeviceLinkRequest)
		want   error
	}{
		{"iv not 12 bytes", func(r *request.ApproveDeviceLinkRequest) { r.IV = base64.StdEncoding.EncodeToString(make([]byte, 16)) }, constant.ErrInvalidIV},
		{"iv not base64", func(r *request.ApproveDeviceLinkRequest) { r.IV = "not base64!" }, constant.ErrInvalidIV},
		{"iv base64url", func(r *request.ApproveDeviceLinkRequest) { r.IV = "____________AAAA" }, constant.ErrInvalidIV},
		{"ciphertext not base64", func(r *request.ApproveDeviceLinkRequest) { r.Ciphertext = "%%%" }, constant.ErrInvalidCiphertext},
		{"ciphertext shorter than a tag", func(r *request.ApproveDeviceLinkRequest) {
			r.Ciphertext = base64.StdEncoding.EncodeToString(make([]byte, 16))
		}, constant.ErrInvalidCiphertext},
		{"ciphertext too large", func(r *request.ApproveDeviceLinkRequest) {
			r.Ciphertext = strings.Repeat("A", MaxBundleCiphertextLength+4)
		}, constant.ErrPayloadTooLarge},
		{"bad ephemeral key", func(r *request.ApproveDeviceLinkRequest) {
			r.PhoneEphemeralPublicKey = base64.StdEncoding.EncodeToString(make([]byte, 65))
		}, constant.ErrInvalidPublicKey},
		{"bad identity key", func(r *request.ApproveDeviceLinkRequest) { r.IdentityPublicKey = "AAAA" }, constant.ErrInvalidPublicKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := f.approveRequest(t)
			tt.mutate(&req)
			expectErr(t, f.service.Approve(context.Background(), linkID, linkOwner, "", req), tt.want)
			if f.link(linkID).Status != models.DeviceLinkScanned {
				t.Error("an invalid request must not change the link")
			}
		})
	}
}

func TestDeviceLinkApproveChecksOwnerStateIdentityAndLimit(t *testing.T) {
	f := newLinkFixture(t)
	ctx := context.Background()

	pending, _ := f.create(t)
	expectErr(t, f.service.Approve(ctx, pending, linkOwner, "", f.approveRequest(t)), constant.ErrDeviceLinkNotFound)

	scanned, _ := f.create(t)
	f.service.Scan(ctx, scanned, linkOwner)
	expectErr(t, f.service.Approve(ctx, scanned, 7, "", f.approveRequest(t)), constant.ErrDeviceLinkNotFound)

	mismatch := f.approveRequest(t)
	mismatch.IdentityPublicKey = p256Key(t)
	expectErr(t, f.service.Approve(ctx, scanned, linkOwner, "", mismatch), constant.ErrIdentityMismatch)

	f.store.users[linkOwner] = dto.LinkUser{Username: "jane"} // no published key
	expectErr(t, f.service.Approve(ctx, scanned, linkOwner, "", f.approveRequest(t)), constant.ErrIdentityMismatch)
	identity := f.identity
	f.store.users[linkOwner] = dto.LinkUser{Username: "jane", Email: "jane@example.com", PublicKey: &identity}

	f.store.linked[linkOwner] = models.MaxLinkedDevices
	expectErr(t, f.service.Approve(ctx, scanned, linkOwner, "", f.approveRequest(t)), constant.ErrLinkedDeviceLimit)
	f.store.linked[linkOwner] = models.MaxLinkedDevices - 1
	if err := f.service.Approve(ctx, scanned, linkOwner, "", f.approveRequest(t)); err != nil {
		t.Fatalf("approve below the limit: %v", err)
	}
	expectErr(t, f.service.Approve(ctx, scanned, linkOwner, "", f.approveRequest(t)), constant.ErrDeviceLinkUnavailable)

	expiring, _ := f.create(t)
	f.service.Scan(ctx, expiring, linkOwner)
	f.clock.Advance(models.DeviceLinkTTL)
	expectErr(t, f.service.Approve(ctx, expiring, linkOwner, "", f.approveRequest(t)), constant.ErrDeviceLinkExpired)
}

// --- reject ----------------------------------------------------------------

func TestDeviceLinkRejectClearsBundle(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token, _ := f.approved(t)

	expectErr(t, f.service.Reject(context.Background(), linkID, 7), constant.ErrDeviceLinkNotFound)
	if err := f.service.Reject(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("reject: %v", err)
	}
	link := f.link(linkID)
	if link.Status != models.DeviceLinkRejected || link.BundleCiphertext != nil || link.BundleIV != nil || link.PhoneEphemeralPublicKey != nil {
		t.Errorf("link = %#v", link)
	}
	if got, _ := f.service.Status(context.Background(), linkID, token, 0); got.Status != models.DeviceLinkRejected {
		t.Errorf("status = %q", got.Status)
	}
	expectErr(t, f.service.Reject(context.Background(), linkID, linkOwner), constant.ErrDeviceLinkUnavailable)
}

func TestDeviceLinkRejectScannedLink(t *testing.T) {
	f := newLinkFixture(t)
	linkID, _ := f.create(t)
	expectErr(t, f.service.Reject(context.Background(), linkID, linkOwner), constant.ErrDeviceLinkNotFound)
	f.service.Scan(context.Background(), linkID, linkOwner)
	if err := f.service.Reject(context.Background(), linkID, linkOwner); err != nil {
		t.Fatalf("reject: %v", err)
	}
}

// --- consume ---------------------------------------------------------------

func TestDeviceLinkConsume(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token, req := f.approved(t)

	_, err := f.service.Consume(context.Background(), linkID, "wrong", dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkNotFound)

	consumed, err := f.service.Consume(context.Background(), linkID, token, dto.SessionDevice{UserAgent: uaChromeWindows, IP: "198.51.100.9"})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if consumed.User.ID != linkOwner || consumed.User.Username != "jane" || consumed.Email != "jane@example.com" ||
		consumed.Ciphertext != req.Ciphertext || consumed.IV != req.IV || consumed.PhoneEphemeralPublicKey != req.PhoneEphemeralPublicKey ||
		consumed.Session.ID != "session-linked" || consumed.Session.Kind != models.SessionKindLinked {
		t.Errorf("consumed = %#v", consumed)
	}

	if len(f.store.sessions) != 1 {
		t.Fatalf("sessions = %#v", f.store.sessions)
	}
	session := f.store.sessions[0]
	if session.UserID != linkOwner || session.Kind != models.SessionKindLinked || session.Platform != "web" ||
		session.DeviceName != "Chrome di Windows" || session.CreatedIP == nil || *session.CreatedIP != "198.51.100.9" {
		t.Errorf("session = %#v", session)
	}

	link := f.link(linkID)
	if link.Status != models.DeviceLinkConsumed || link.ConsumedAt == nil || link.LinkedSessionID == nil || *link.LinkedSessionID != "session-linked" ||
		link.BundleCiphertext != nil || link.BundleIV != nil || link.PhoneEphemeralPublicKey != nil {
		t.Errorf("link after consume = %#v", link)
	}
	if f.notifier.linkedCalls != 1 || f.notifier.linkedUser != linkOwner || f.notifier.linkedSession.ID != "session-linked" {
		t.Errorf("device.linked not sent: %#v", f.notifier)
	}

	_, err = f.service.Consume(context.Background(), linkID, token, dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkConsumed)
	if len(f.store.sessions) != 1 {
		t.Error("a second consume must not create a session")
	}
}

func TestDeviceLinkConsumeRefusesUnapprovedExpiredAndOverLimit(t *testing.T) {
	f := newLinkFixture(t)
	ctx := context.Background()

	pending, pendingToken := f.create(t)
	_, err := f.service.Consume(ctx, pending, pendingToken, dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkNotApproved)

	rejected, rejectedToken, _ := f.approved(t)
	f.service.Reject(ctx, rejected, linkOwner)
	_, err = f.service.Consume(ctx, rejected, rejectedToken, dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkNotApproved)

	overLimit, overLimitToken, _ := f.approved(t)
	f.store.linked[linkOwner] = models.MaxLinkedDevices
	_, err = f.service.Consume(ctx, overLimit, overLimitToken, dto.SessionDevice{})
	expectErr(t, err, constant.ErrLinkedDeviceLimit)
	if f.link(overLimit).BundleCiphertext == nil {
		t.Error("a refused consume must roll back, keeping the link approved")
	}
	f.store.linked[linkOwner] = 0

	expired, expiredToken, _ := f.approved(t)
	f.clock.Advance(models.DeviceLinkTTL)
	_, err = f.service.Consume(ctx, expired, expiredToken, dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkExpired)
	if len(f.store.sessions) != 0 {
		t.Errorf("no session may be created: %#v", f.store.sessions)
	}
}

// Approve and consume lock the account before the link, the order PUT
// /keys/me uses, so a key change and a link cannot deadlock.
func TestDeviceLinkLocksAccountBeforeLink(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token, _ := f.approved(t)
	if _, err := f.service.Consume(context.Background(), linkID, token, dto.SessionDevice{}); err != nil {
		t.Fatalf("consume: %v", err)
	}
	// scan (no lock), approve (owner), consume (owner)
	if got := f.store.mutateLocks; len(got) != 3 || got[0] != 0 || got[1] != linkOwner || got[2] != linkOwner {
		t.Errorf("lock user per Mutate = %v, want [0 %d %d]", got, linkOwner, linkOwner)
	}
}

// A link claimed between Consume's unlocked read and its transaction is
// retried with its owner locked first, not consumed under the wrong order.
func TestDeviceLinkConsumeRetriesWhenClaimedDuringRead(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token, _ := f.approved(t)
	approved := f.link(linkID)

	f.store.mu.Lock()
	unclaimed := approved
	unclaimed.Status, unclaimed.UserID = models.DeviceLinkPending, nil
	unclaimed.ClearBundle()
	f.store.links[linkID] = unclaimed
	f.store.mutateLocks = nil
	f.store.mu.Unlock()
	// Consume reads the link unclaimed; it is scanned and approved before
	// its transaction starts.
	f.store.beforeMutate = func() {
		f.store.mu.Lock()
		f.store.links[linkID] = approved
		f.store.mu.Unlock()
	}

	consumed, err := f.service.Consume(context.Background(), linkID, token, dto.SessionDevice{})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if consumed.User.ID != linkOwner || f.link(linkID).Status != models.DeviceLinkConsumed {
		t.Errorf("consumed = %#v, status %s", consumed.User, f.link(linkID).Status)
	}
	if got := f.store.mutateLocks; len(got) != 2 || got[0] != 0 || got[1] != linkOwner {
		t.Errorf("lock user per attempt = %v, want [0 %d]", got, linkOwner)
	}
}

// A link the key change expired is final: the browser must scan again.
func TestDeviceLinkConsumeOfLinkExpiredByKeyChange(t *testing.T) {
	f := newLinkFixture(t)
	linkID, token, _ := f.approved(t)
	f.setStatus(linkID, models.DeviceLinkExpired)
	_, err := f.service.Consume(context.Background(), linkID, token, dto.SessionDevice{})
	expectErr(t, err, constant.ErrDeviceLinkExpired)
}
