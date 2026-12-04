package services

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
)

const (
	maxDeviceNameRunes = 120
	maxUserAgentRunes  = 512
	maxIPLength        = 45
	unknownDeviceName  = "Perangkat tidak dikenal"
)

type SessionService struct {
	store     interfaces.ISessionStore
	validator interfaces.ISessionValidator
	notifier  interfaces.ISessionNotifier
}

// NewSessionService wires session storage, the request-time validator whose
// cache must learn of revokes, and the notifier that closes revoked
// sessions' sockets (nil only in tests that do not care).
func NewSessionService(store interfaces.ISessionStore, validator interfaces.ISessionValidator, notifier interfaces.ISessionNotifier) interfaces.ISessionService {
	return &SessionService{store: store, validator: validator, notifier: notifier}
}

func (s *SessionService) Revoke(ctx context.Context, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error) {
	switch reason {
	case models.SessionRevokedLogout, models.SessionRevokedByPrimary, models.SessionRevokedIdentityChanged, models.SessionRevokedExpired:
	default:
		return nil, fmt.Errorf("revoke session: invalid reason %q", reason)
	}
	revoked, err := s.store.RevokeForUser(ctx, userID, sessionID, includeLinked, reason)
	if err != nil {
		return nil, err
	}
	s.AfterRevoke(userID, reason, revoked)
	return revoked, nil
}

func (s *SessionService) ListDevices(ctx context.Context, userID uint) ([]models.UserSession, error) {
	return s.store.ListActive(ctx, userID)
}

func (s *SessionService) RemoveDevice(ctx context.Context, userID uint, sessionID string) error {
	session, found, err := s.store.FindActive(ctx, userID, sessionID)
	if err != nil {
		return err
	}
	if !found {
		return constant.ErrDeviceNotFound
	}
	// A phone signs itself (or another phone) out with logout, which ends
	// its own refresh token; removing it from here would strand it.
	if session.Kind != models.SessionKindLinked {
		return constant.ErrCannotRevokePrimary
	}
	revoked, err := s.Revoke(ctx, userID, sessionID, false, models.SessionRevokedByPrimary)
	if err != nil {
		return err
	}
	if len(revoked) == 0 {
		// Revoked by someone else since it was found.
		return constant.ErrDeviceNotFound
	}
	return nil
}

func (s *SessionService) RemoveLinkedDevices(ctx context.Context, userID uint) (int, error) {
	revoked, err := s.Revoke(ctx, userID, "", true, models.SessionRevokedByPrimary)
	if err != nil {
		return 0, err
	}
	return len(revoked), nil
}

// AfterRevoke runs once sessions are revoked and committed, by Revoke or by
// another transaction (see interfaces.ISessionRevocations).
func (s *SessionService) AfterRevoke(userID uint, reason string, revoked []models.UserSession) {
	// Refuse the sessions here first, so a socket that reconnects as soon
	// as it is closed is turned away.
	for _, session := range revoked {
		s.validator.MarkSessionRevoked(session.ID)
	}
	if s.notifier != nil && len(revoked) > 0 {
		s.notifier.SessionsRevoked(userID, reason, revoked)
	}
}

// Start creates an active session of kind for userID. The device name and
// platform the client sent win when usable; otherwise they are derived from
// the User-Agent, so a client that sends neither still gets a readable entry
// in the device list.
func (s *SessionService) Start(ctx context.Context, userID uint, kind string, device dto.SessionDevice) (models.UserSession, error) {
	if userID == 0 {
		return models.UserSession{}, fmt.Errorf("start session: missing user id")
	}
	if kind != models.SessionKindPrimary && kind != models.SessionKindLinked {
		return models.UserSession{}, fmt.Errorf("start session: invalid kind %q", kind)
	}

	session := models.UserSession{
		UserID:     userID,
		Kind:       kind,
		DeviceName: SessionDeviceName(device.Name, device.UserAgent),
		Platform:   SessionPlatform(device.Platform, device.UserAgent),
		CreatedIP:  optionalText(device.IP, maxIPLength),
		UserAgent:  optionalText(device.UserAgent, maxUserAgentRunes),
	}
	return s.store.Create(ctx, session)
}

// SessionPlatform returns the client-sent platform when it is a known one,
// "unknown" when the client sent something else, and otherwise the platform
// read from the User-Agent.
func SessionPlatform(sent string, userAgent string) string {
	sent = strings.ToLower(strings.TrimSpace(sent))
	switch sent {
	case models.SessionPlatformAndroid, models.SessionPlatformIOS, models.SessionPlatformWeb:
		return sent
	case "":
	default:
		return models.SessionPlatformUnknown
	}

	ua := parseUserAgent(userAgent)
	switch {
	case ua.browser != "":
		return models.SessionPlatformWeb
	case ua.os == "Android":
		return models.SessionPlatformAndroid
	case ua.os == "iOS":
		return models.SessionPlatformIOS
	default:
		return models.SessionPlatformUnknown
	}
}

// SessionDeviceName returns the client-sent name cleaned of control
// characters and cut to 120 characters, or one read from the User-Agent,
// such as "Chrome di Windows".
func SessionDeviceName(sent string, userAgent string) string {
	if name := truncateRunes(cleanText(sent), maxDeviceNameRunes); name != "" {
		return name
	}
	ua := parseUserAgent(userAgent)
	switch {
	case ua.browser != "" && ua.os != "":
		return ua.browser + " di " + ua.os
	case ua.browser != "":
		return ua.browser
	case ua.os != "":
		return "Perangkat " + ua.os
	default:
		return unknownDeviceName
	}
}

type userAgentInfo struct {
	browser string
	os      string
}

// parseUserAgent recognises the common browsers and operating systems; it
// only feeds a display name, so anything it misses falls back to a generic
// one.
func parseUserAgent(userAgent string) userAgentInfo {
	var info userAgentInfo

	switch {
	case strings.Contains(userAgent, "iPhone"), strings.Contains(userAgent, "iPad"), strings.Contains(userAgent, "iPod"):
		info.os = "iOS"
	case strings.Contains(userAgent, "Android"):
		info.os = "Android"
	case strings.Contains(userAgent, "Windows"):
		info.os = "Windows"
	case strings.Contains(userAgent, "CrOS"):
		info.os = "ChromeOS"
	case strings.Contains(userAgent, "Macintosh"), strings.Contains(userAgent, "Mac OS X"):
		info.os = "macOS"
	case strings.Contains(userAgent, "Linux"):
		info.os = "Linux"
	}

	// Real browsers all send "Mozilla/"; native HTTP clients (Dart, okhttp)
	// do not and must not be reported as a browser.
	if !strings.HasPrefix(userAgent, "Mozilla/") {
		return info
	}
	switch {
	case strings.Contains(userAgent, "Edg/"), strings.Contains(userAgent, "EdgA/"), strings.Contains(userAgent, "EdgiOS/"):
		info.browser = "Edge"
	case strings.Contains(userAgent, "OPR/"), strings.Contains(userAgent, "Opera"):
		info.browser = "Opera"
	case strings.Contains(userAgent, "SamsungBrowser/"):
		info.browser = "Samsung Internet"
	case strings.Contains(userAgent, "Firefox/"), strings.Contains(userAgent, "FxiOS/"):
		info.browser = "Firefox"
	case strings.Contains(userAgent, "Chrome/"), strings.Contains(userAgent, "CriOS/"):
		info.browser = "Chrome"
	case strings.Contains(userAgent, "Safari/"):
		info.browser = "Safari"
	}
	return info
}

func cleanText(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	return strings.TrimSpace(value)
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return strings.TrimSpace(string(runes[:max]))
}

func optionalText(value string, max int) *string {
	value = truncateRunes(cleanText(value), max)
	if value == "" {
		return nil
	}
	return &value
}
