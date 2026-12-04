package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
)

const (
	// MaxDeviceLinkWait is the longest a status long-poll is held.
	MaxDeviceLinkWait = 25 * time.Second
	// MaxBundleCiphertextLength bounds the base64 ciphertext of a bundle.
	MaxBundleCiphertextLength = 64 * 1024
	bundleIVSize              = 12
	pollTokenSize             = 32
)

// DeviceLinkService runs the QR link state machine. The bundle is opaque
// to it: formats are checked, contents never read or logged.
type DeviceLinkService struct {
	store    interfaces.IDeviceLinkStore
	waiters  *LinkNotifier
	sessions interfaces.ISessionNotifier
	now      func() time.Time
}

func NewDeviceLinkService(store interfaces.IDeviceLinkStore, waiters *LinkNotifier, sessions interfaces.ISessionNotifier) *DeviceLinkService {
	return &DeviceLinkService{store: store, waiters: waiters, sessions: sessions, now: time.Now}
}

func (s *DeviceLinkService) Create(ctx context.Context, req request.CreateDeviceLinkRequest, device dto.SessionDevice) (dto.DeviceLinkCreatedDto, error) {
	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	if platform != "" && platform != models.SessionPlatformWeb {
		return dto.DeviceLinkCreatedDto{}, constant.ErrInvalidDevicePlatform
	}

	tokenBytes := make([]byte, pollTokenSize)
	if _, err := rand.Read(tokenBytes); err != nil {
		return dto.DeviceLinkCreatedDto{}, fmt.Errorf("generate poll token: %w", err)
	}
	pollToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
	hash := sha256.Sum256([]byte(pollToken))

	link, err := s.store.Create(ctx, models.DeviceLink{
		PollTokenHash: hash[:],
		Status:        models.DeviceLinkPending,
		DeviceName:    SessionDeviceName(req.DeviceName, device.UserAgent),
		Platform:      models.SessionPlatformWeb,
		CreatedIP:     optionalText(device.IP, maxIPLength),
		UserAgent:     optionalText(device.UserAgent, maxUserAgentRunes),
		ExpiresAt:     s.now().Add(models.DeviceLinkTTL),
	})
	if err != nil {
		return dto.DeviceLinkCreatedDto{}, err
	}
	return dto.DeviceLinkCreatedDto{
		LinkID:     link.ID,
		PollToken:  pollToken,
		ExpiresAt:  link.ExpiresAt,
		TTLSeconds: int(models.DeviceLinkTTL / time.Second),
	}, nil
}

// pollTokenMatches compares in constant time; an unknown link and a wrong
// token are reported the same way by callers.
func pollTokenMatches(link models.DeviceLink, pollToken string) bool {
	if pollToken == "" {
		return false
	}
	hash := sha256.Sum256([]byte(pollToken))
	return subtle.ConstantTimeCompare(hash[:], link.PollTokenHash) == 1
}

func (s *DeviceLinkService) Status(ctx context.Context, linkID string, pollToken string, wait int) (dto.DeviceLinkStatusDto, error) {
	waitFor := time.Duration(wait) * time.Second
	if waitFor > MaxDeviceLinkWait {
		waitFor = MaxDeviceLinkWait
	}

	// Subscribe before the first read so a change made in between still
	// wakes this request.
	var woken <-chan struct{}
	if waitFor > 0 {
		ch, cancel := s.waiters.Subscribe(linkID)
		defer cancel()
		woken = ch
	}

	link, err := s.store.Get(ctx, linkID)
	if err != nil {
		return dto.DeviceLinkStatusDto{}, err
	}
	if !pollTokenMatches(link, pollToken) {
		return dto.DeviceLinkStatusDto{}, constant.ErrDeviceLinkNotFound
	}
	initial := link.EffectiveStatus(s.now())
	if waitFor <= 0 || !holdsLongPoll(initial) {
		return statusDto(link, initial), nil
	}

	deadline := time.NewTimer(waitFor)
	defer deadline.Stop()
	expiry := time.NewTimer(link.ExpiresAt.Sub(s.now()))
	defer expiry.Stop()
	for {
		select {
		case <-ctx.Done():
			return dto.DeviceLinkStatusDto{}, ctx.Err()
		case <-deadline.C:
			return statusDto(link, link.EffectiveStatus(s.now())), nil
		case <-expiry.C:
			return statusDto(link, models.DeviceLinkExpired), nil
		case <-woken:
			link, err = s.store.Get(ctx, linkID)
			if err != nil {
				return dto.DeviceLinkStatusDto{}, err
			}
			if current := link.EffectiveStatus(s.now()); current != initial {
				return statusDto(link, current), nil
			}
		}
	}
}

// holdsLongPoll reports whether a long-poll waits at status: only while the
// browser has nothing to do but wait for the phone.
func holdsLongPoll(status string) bool {
	return status == models.DeviceLinkPending || status == models.DeviceLinkScanned
}

func statusDto(link models.DeviceLink, status string) dto.DeviceLinkStatusDto {
	return dto.DeviceLinkStatusDto{Status: status, ExpiresAt: link.ExpiresAt}
}

func (s *DeviceLinkService) Scan(ctx context.Context, linkID string, userID uint) (dto.DeviceLinkScanDto, error) {
	link, err := s.store.Mutate(ctx, linkID, 0, func(_ interfaces.IDeviceLinkTx, link *models.DeviceLink) error {
		now := s.now()
		switch link.EffectiveStatus(now) {
		case models.DeviceLinkExpired:
			return constant.ErrDeviceLinkExpired
		case models.DeviceLinkPending:
			link.Status = models.DeviceLinkScanned
			link.UserID = &userID
			link.ScannedAt = &now
			return nil
		case models.DeviceLinkScanned:
			if link.UserID == nil || *link.UserID != userID {
				return constant.ErrDeviceLinkOtherAccount
			}
			return nil // the same phone scanning again
		default:
			return constant.ErrDeviceLinkUnavailable
		}
	})
	if err != nil {
		return dto.DeviceLinkScanDto{}, err
	}
	s.waiters.Notify(linkID)
	return dto.DeviceLinkScanDto{
		LinkID:     link.ID,
		DeviceName: link.DeviceName,
		Platform:   link.Platform,
		CreatedIP:  link.CreatedIP,
		ExpiresAt:  link.ExpiresAt,
	}, nil
}

// ValidateBundle checks the formats of an approve request; the controller
// maps the errors to 400/413.
func ValidateBundle(req request.ApproveDeviceLinkRequest) error {
	if len(req.Ciphertext) > MaxBundleCiphertextLength {
		return constant.ErrPayloadTooLarge
	}
	iv, err := base64.StdEncoding.Strict().DecodeString(req.IV)
	if err != nil || len(iv) != bundleIVSize {
		return constant.ErrInvalidIV
	}
	// Smallest AES-GCM output is the 16-byte tag.
	if ciphertext, err := base64.StdEncoding.Strict().DecodeString(req.Ciphertext); err != nil || len(ciphertext) <= 16 {
		return constant.ErrInvalidCiphertext
	}
	if !helpers.IsValidPublicKeyP256(req.PhoneEphemeralPublicKey) || !helpers.IsValidPublicKeyP256(req.IdentityPublicKey) {
		return constant.ErrInvalidPublicKey
	}
	return nil
}

func (s *DeviceLinkService) Approve(ctx context.Context, linkID string, userID uint, sessionID string, req request.ApproveDeviceLinkRequest) error {
	if err := ValidateBundle(req); err != nil {
		return err
	}
	// The account is locked before the link (see IDeviceLinkStore.Mutate).
	_, err := s.store.Mutate(ctx, linkID, userID, func(tx interfaces.IDeviceLinkTx, link *models.DeviceLink) error {
		// Another account's link is reported as missing, as an unknown id is.
		if link.UserID == nil || *link.UserID != userID {
			return constant.ErrDeviceLinkNotFound
		}
		now := s.now()
		switch link.EffectiveStatus(now) {
		case models.DeviceLinkScanned:
		case models.DeviceLinkExpired:
			return constant.ErrDeviceLinkExpired
		default:
			return constant.ErrDeviceLinkUnavailable
		}

		user, err := tx.LockUser(userID)
		if err != nil {
			return err
		}
		// A phone holding an outdated identity would hand the browser a key
		// that cannot read the account's messages.
		if user.PublicKey == nil || *user.PublicKey != req.IdentityPublicKey {
			return constant.ErrIdentityMismatch
		}
		if err := checkLinkedLimit(tx, userID); err != nil {
			return err
		}

		ephemeral, ciphertext, iv := req.PhoneEphemeralPublicKey, req.Ciphertext, req.IV
		link.Status = models.DeviceLinkApproved
		link.PhoneEphemeralPublicKey = &ephemeral
		link.BundleCiphertext = &ciphertext
		link.BundleIV = &iv
		link.ApprovedAt = &now
		if sessionID != "" {
			approver := sessionID
			link.ApproverSessionID = &approver
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.waiters.Notify(linkID)
	return nil
}

func checkLinkedLimit(tx interfaces.IDeviceLinkTx, userID uint) error {
	active, err := tx.CountActiveLinked(userID)
	if err != nil {
		return err
	}
	if active >= models.MaxLinkedDevices {
		return constant.ErrLinkedDeviceLimit
	}
	return nil
}

func (s *DeviceLinkService) Reject(ctx context.Context, linkID string, userID uint) error {
	_, err := s.store.Mutate(ctx, linkID, 0, func(_ interfaces.IDeviceLinkTx, link *models.DeviceLink) error {
		if link.UserID == nil || *link.UserID != userID {
			return constant.ErrDeviceLinkNotFound
		}
		switch link.Status {
		case models.DeviceLinkScanned, models.DeviceLinkApproved:
			// Rejecting is allowed even past expiry: it only clears state.
			link.Status = models.DeviceLinkRejected
			link.ClearBundle()
			return nil
		default:
			return constant.ErrDeviceLinkUnavailable
		}
	})
	if err != nil {
		return err
	}
	s.waiters.Notify(linkID)
	return nil
}

// errLinkOwnerChanged means the link was claimed between reading its owner
// and locking it, so the owner was not locked first; Consume retries.
var errLinkOwnerChanged = errors.New("device link owner changed before lock")

func (s *DeviceLinkService) Consume(ctx context.Context, linkID string, pollToken string, device dto.SessionDevice) (dto.DeviceLinkConsumed, error) {
	// The owner is read first, without a lock, so the transaction can lock
	// the account before the link. user_id never changes once set, so a
	// second read is needed only when the link was claimed in between.
	for attempt := 0; ; attempt++ {
		current, err := s.store.Get(ctx, linkID)
		if err != nil {
			return dto.DeviceLinkConsumed{}, err
		}
		var owner uint
		if current.UserID != nil {
			owner = *current.UserID
		}
		consumed, err := s.consume(ctx, linkID, owner, pollToken, device)
		if errors.Is(err, errLinkOwnerChanged) && attempt == 0 {
			continue
		}
		return consumed, err
	}
}

func (s *DeviceLinkService) consume(ctx context.Context, linkID string, owner uint, pollToken string, device dto.SessionDevice) (dto.DeviceLinkConsumed, error) {
	var consumed dto.DeviceLinkConsumed
	var session models.UserSession
	link, err := s.store.Mutate(ctx, linkID, owner, func(tx interfaces.IDeviceLinkTx, link *models.DeviceLink) error {
		if !pollTokenMatches(*link, pollToken) {
			return constant.ErrDeviceLinkNotFound
		}
		now := s.now()
		switch link.EffectiveStatus(now) {
		case models.DeviceLinkApproved:
		case models.DeviceLinkConsumed:
			return constant.ErrDeviceLinkConsumed
		case models.DeviceLinkExpired:
			return constant.ErrDeviceLinkExpired
		default:
			return constant.ErrDeviceLinkNotApproved
		}
		if link.UserID == nil || link.BundleCiphertext == nil || link.BundleIV == nil || link.PhoneEphemeralPublicKey == nil {
			return errors.New("approved device link without user or bundle")
		}
		userID := *link.UserID
		if userID != owner {
			return errLinkOwnerChanged
		}

		user, err := tx.LockUser(userID)
		if err != nil {
			return err
		}
		// Re-checked under the user lock: other links may have been
		// consumed since this one was approved.
		if err := checkLinkedLimit(tx, userID); err != nil {
			return err
		}
		session, err = tx.CreateSession(models.UserSession{
			UserID:     userID,
			Kind:       models.SessionKindLinked,
			DeviceName: link.DeviceName,
			Platform:   models.SessionPlatformWeb,
			CreatedIP:  optionalText(device.IP, maxIPLength),
			UserAgent:  optionalText(device.UserAgent, maxUserAgentRunes),
		})
		if err != nil {
			return err
		}

		consumed = dto.DeviceLinkConsumed{
			User:                    dto.DeviceLinkUserDto{ID: userID, Username: user.Username},
			Email:                   user.Email,
			PhoneEphemeralPublicKey: *link.PhoneEphemeralPublicKey,
			Ciphertext:              *link.BundleCiphertext,
			IV:                      *link.BundleIV,
		}
		link.Status = models.DeviceLinkConsumed
		link.ConsumedAt = &now
		link.LinkedSessionID = &session.ID
		link.ClearBundle()
		return nil
	})
	if err != nil {
		return dto.DeviceLinkConsumed{}, err
	}
	consumed.Session = dto.SessionRef{
		ID: session.ID, Kind: session.Kind, DeviceName: session.DeviceName,
		Platform: session.Platform, CreatedAt: session.CreatedAt,
	}
	s.waiters.Notify(linkID)
	if s.sessions != nil {
		s.sessions.DeviceLinked(*link.UserID, session)
	}
	return consumed, nil
}
