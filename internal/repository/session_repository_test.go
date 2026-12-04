package repository

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"lechat-backend/internal/database/models"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// openTestDatabase connects to the migrated PostgreSQL database named by
// LECHAT_TEST_DATABASE_URL, or skips the test when it is unset. Use a
// throwaway database: tests insert rows and clean up only their own.
func openTestDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	return db
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestSessionRepositoryCreateReturnsDatabaseDefaults(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()

	user := models.Users{Username: "session-test", Email: "session-test@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.WithContext(ctx).Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	ip := "203.0.113.7"
	session, err := NewSessionRepository(db).Create(ctx, models.UserSession{
		UserID:     uint(user.Id),
		Kind:       models.SessionKindPrimary,
		DeviceName: "Chrome di Windows",
		Platform:   models.SessionPlatformWeb,
		CreatedIP:  &ip,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if !uuidPattern.MatchString(session.ID) {
		t.Errorf("id = %q, want a database-generated UUID", session.ID)
	}
	if session.CreatedAt.IsZero() || session.LastSeenAt.IsZero() {
		t.Errorf("timestamps not returned: created=%v last_seen=%v", session.CreatedAt, session.LastSeenAt)
	}

	var stored models.UserSession
	if err := db.WithContext(ctx).Take(&stored, "id = ?", session.ID).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if stored.UserID != uint(user.Id) || stored.CreatedIP == nil || *stored.CreatedIP != ip || stored.UserAgent != nil || !stored.IsActive() {
		t.Errorf("stored session = %#v", stored)
	}
}

func TestSessionRepositoryCreateRejectsInvalidKind(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()

	user := models.Users{Username: "session-test-2", Email: "session-test-2@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.WithContext(ctx).Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	if _, err := NewSessionRepository(db).Create(ctx, models.UserSession{
		UserID: uint(user.Id), Kind: "admin", DeviceName: "x", Platform: models.SessionPlatformWeb,
	}); err == nil {
		t.Error("the database must reject an unknown session kind")
	}
}

func TestSessionRepositoryIsActiveAndTouch(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()
	repo := NewSessionRepository(db)

	user := models.Users{Username: "session-test-3", Email: "session-test-3@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.WithContext(ctx).Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	session, err := repo.Create(ctx, models.UserSession{
		UserID: uint(user.Id), Kind: models.SessionKindLinked, DeviceName: "Chrome", Platform: models.SessionPlatformWeb,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	check := func(sessionID string, userID uint, want bool) {
		t.Helper()
		got, err := repo.IsActive(ctx, sessionID, userID)
		if err != nil {
			t.Fatalf("IsActive: %v", err)
		}
		if got != want {
			t.Errorf("IsActive(%s, %d) = %v, want %v", sessionID, userID, got, want)
		}
	}
	check(session.ID, uint(user.Id), true)
	check(session.ID, uint(user.Id)+1000, false)
	check("00000000-0000-0000-0000-000000000000", uint(user.Id), false)

	later := session.LastSeenAt.Add(10 * time.Minute)
	if err := repo.Touch(ctx, session.ID, later); err != nil {
		t.Fatalf("touch: %v", err)
	}
	// An older timestamp (a late, slow touch) must not move it back.
	if err := repo.Touch(ctx, session.ID, session.LastSeenAt); err != nil {
		t.Fatalf("touch: %v", err)
	}
	var stored models.UserSession
	db.WithContext(ctx).Take(&stored, "id = ?", session.ID)
	if !stored.LastSeenAt.Equal(later) {
		t.Errorf("last_seen_at = %v, want %v", stored.LastSeenAt, later)
	}

	if err := db.Exec("UPDATE user_sessions SET revoked_at = now(), revoked_reason = 'logout' WHERE id = ?", session.ID).Error; err != nil {
		t.Fatalf("revoke: %v", err)
	}
	check(session.ID, uint(user.Id), false)
	if err := repo.Touch(ctx, session.ID, later.Add(time.Hour)); err != nil {
		t.Fatalf("touch revoked: %v", err)
	}
	db.WithContext(ctx).Take(&stored, "id = ?", session.ID)
	if !stored.LastSeenAt.Equal(later) {
		t.Errorf("revoked session must not be touched, last_seen_at = %v", stored.LastSeenAt)
	}
}

func TestSessionRepositoryRevokeForUser(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()
	repo := NewSessionRepository(db)

	newUser := func(name string) models.Users {
		t.Helper()
		user := models.Users{Username: name, Email: name + "@example.invalid", Password: "x", Phone: "0000000000"}
		if err := db.WithContext(ctx).Create(&user).Error; err != nil {
			t.Fatalf("create user: %v", err)
		}
		t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })
		return user
	}
	newSession := func(userID int, kind string) string {
		t.Helper()
		session, err := repo.Create(ctx, models.UserSession{UserID: uint(userID), Kind: kind, DeviceName: "d", Platform: models.SessionPlatformWeb})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		return session.ID
	}
	ids := func(sessions []models.UserSession) map[string]string {
		out := map[string]string{}
		for _, s := range sessions {
			out[s.ID] = s.Kind
		}
		return out
	}

	owner := newUser("revoke-owner")
	other := newUser("revoke-other")
	primary := newSession(owner.Id, models.SessionKindPrimary)
	linkedA := newSession(owner.Id, models.SessionKindLinked)
	linkedB := newSession(owner.Id, models.SessionKindLinked)
	otherLinked := newSession(other.Id, models.SessionKindLinked)

	// Nothing selected: no statement, nothing revoked.
	if got, err := repo.RevokeForUser(ctx, uint(owner.Id), "", false, models.SessionRevokedLogout); err != nil || len(got) != 0 {
		t.Fatalf("empty selection = %v, %v", got, err)
	}
	// Another user's session id is not revoked.
	if got, err := repo.RevokeForUser(ctx, uint(owner.Id), otherLinked, false, models.SessionRevokedLogout); err != nil || len(got) != 0 {
		t.Fatalf("foreign session = %v, %v", got, err)
	}
	// A malformed id matches nothing instead of failing.
	if got, err := repo.RevokeForUser(ctx, uint(owner.Id), "not-a-uuid", false, models.SessionRevokedLogout); err != nil || len(got) != 0 {
		t.Fatalf("malformed id = %v, %v", got, err)
	}

	got, err := repo.RevokeForUser(ctx, uint(owner.Id), linkedA, false, models.SessionRevokedByPrimary)
	if err != nil || len(got) != 1 || got[0].ID != linkedA || got[0].Kind != models.SessionKindLinked {
		t.Fatalf("revoke one = %#v, %v", got, err)
	}
	if got[0].RevokedReason == nil || *got[0].RevokedReason != models.SessionRevokedByPrimary {
		t.Errorf("reason = %v", got[0].RevokedReason)
	}

	// Own session plus all linked ones; the already revoked one is skipped.
	got, err = repo.RevokeForUser(ctx, uint(owner.Id), primary, true, models.SessionRevokedLogout)
	if err != nil {
		t.Fatalf("revoke all: %v", err)
	}
	if want := map[string]string{primary: "primary", linkedB: "linked"}; len(ids(got)) != 2 || ids(got)[primary] != want[primary] || ids(got)[linkedB] != want[linkedB] {
		t.Errorf("revoked = %v, want %v", ids(got), want)
	}

	for _, id := range []string{primary, linkedA, linkedB} {
		if active, _ := repo.IsActive(ctx, id, uint(owner.Id)); active {
			t.Errorf("session %s must be revoked", id)
		}
	}
	if active, _ := repo.IsActive(ctx, otherLinked, uint(other.Id)); !active {
		t.Error("another user's session must stay active")
	}
	var reason string
	db.Raw("SELECT revoked_reason FROM user_sessions WHERE id = ?", linkedA).Scan(&reason)
	if reason != models.SessionRevokedByPrimary {
		t.Errorf("first revoke reason must be kept, got %q", reason)
	}
}

func TestSessionRepositoryListAndFindActiveAgainstDatabase(t *testing.T) {
	db := openTestDatabase(t)
	ctx := context.Background()
	users := make([]models.Users, 2)
	for i, name := range []string{"devices-owner", "devices-other"} {
		users[i] = models.Users{Username: name, Email: name + "@example.invalid", Password: "x", Phone: "0000000000"}
		if err := db.Create(&users[i]).Error; err != nil {
			t.Fatalf("create user: %v", err)
		}
		id := users[i].Id
		t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", id) })
	}
	owner, other := uint(users[0].Id), uint(users[1].Id)
	repo := NewSessionRepository(db)
	start := func(userID uint, kind string, lastSeen time.Time) models.UserSession {
		t.Helper()
		session, err := repo.Create(ctx, models.UserSession{UserID: userID, Kind: kind, DeviceName: kind, Platform: models.SessionPlatformWeb, LastSeenAt: lastSeen})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		return session
	}
	now := time.Now().UTC().Truncate(time.Second)
	oldBrowser := start(owner, models.SessionKindLinked, now.Add(-time.Hour))
	phone := start(owner, models.SessionKindPrimary, now.Add(-2*time.Hour))
	newBrowser := start(owner, models.SessionKindLinked, now)
	revoked := start(owner, models.SessionKindLinked, now)
	otherUsers := start(other, models.SessionKindLinked, now)
	if _, err := repo.RevokeForUser(ctx, owner, revoked.ID, false, models.SessionRevokedLogout); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	listed, err := repo.ListActive(ctx, owner)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var order []string
	for _, s := range listed {
		order = append(order, s.ID)
	}
	if want := []string{phone.ID, newBrowser.ID, oldBrowser.ID}; strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want primary first then most recently seen: %v", order, want)
	}
	if listed[0].DeviceName != models.SessionKindPrimary || listed[0].CreatedAt.IsZero() || listed[0].LastSeenAt.IsZero() {
		t.Errorf("listed session = %#v", listed[0])
	}
	if empty, err := repo.ListActive(ctx, 999999999); err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("no sessions: %#v %v (want an empty, non-nil slice)", empty, err)
	}

	for _, tc := range []struct {
		name      string
		sessionID string
		found     bool
	}{
		{"own linked", newBrowser.ID, true},
		{"own primary", phone.ID, true},
		{"revoked", revoked.ID, false},
		{"another user's", otherUsers.ID, false},
		{"not a uuid", "linked", false},
	} {
		session, found, err := repo.FindActive(ctx, owner, tc.sessionID)
		if err != nil || found != tc.found || (found && session.ID != tc.sessionID) {
			t.Errorf("%s: found %v (%s), err %v", tc.name, found, session.ID, err)
		}
	}
}
