package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

type peerStorageStub struct {
	failKey string
	keys    []string
}

func (s *peerStorageStub) PresignUpload(context.Context, string, string, time.Duration) (*v4.PresignedHTTPRequest, error) {
	return nil, errors.New("unused")
}

func (s *peerStorageStub) PresignDownload(_ context.Context, key string, _ time.Duration) (*v4.PresignedHTTPRequest, error) {
	s.keys = append(s.keys, key)
	if key == s.failKey {
		return nil, errors.New("presign failed")
	}
	return &v4.PresignedHTTPRequest{URL: "https://s3.example/" + key + "?sig=1"}, nil
}

func TestCreatePeerDownloadURLsReturnsOneItemPerDistinctID(t *testing.T) {
	repository := &avatarRepositoryStub{visibleKeys: map[uint]string{7: "avatars/7/a.jpg"}}
	objectStorage := &peerStorageStub{}
	service := NewAvatarService(repository, objectStorage)

	result, err := service.CreatePeerDownloadURLs(context.Background(), 1, []uint{7, 8, 7, 12})
	if err != nil {
		t.Fatalf("CreatePeerDownloadURLs() error = %v", err)
	}
	if result.ExpiresIn != int(avatarURLExpiry.Seconds()) {
		t.Fatalf("expires_in = %d", result.ExpiresIn)
	}
	if repository.visibleReq != 1 || len(repository.visibleIDs) != 3 {
		t.Fatalf("repository got requester=%d ids=%v, want 1 and 3 distinct ids", repository.visibleReq, repository.visibleIDs)
	}
	if len(result.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(result.Items))
	}
	want := map[uint]bool{7: true, 8: false, 12: false}
	for _, item := range result.Items {
		hasURL, ok := want[item.UserID]
		if !ok {
			t.Fatalf("unexpected user_id %d", item.UserID)
		}
		if hasURL != (item.AvatarURL != nil) {
			t.Fatalf("user %d avatar_url = %v, want present=%v", item.UserID, item.AvatarURL, hasURL)
		}
	}
	if *result.Items[0].AvatarURL != "https://s3.example/avatars/7/a.jpg?sig=1" {
		t.Fatalf("avatar_url = %q", *result.Items[0].AvatarURL)
	}
}

func TestCreatePeerDownloadURLsDegradesFailedPresignToNull(t *testing.T) {
	repository := &avatarRepositoryStub{visibleKeys: map[uint]string{7: "avatars/7/a.jpg", 8: "avatars/8/b.jpg"}}
	service := NewAvatarService(repository, &peerStorageStub{failKey: "avatars/8/b.jpg"})

	result, err := service.CreatePeerDownloadURLs(context.Background(), 1, []uint{7, 8})
	if err != nil {
		t.Fatalf("CreatePeerDownloadURLs() error = %v", err)
	}
	if result.Items[0].AvatarURL == nil || result.Items[1].AvatarURL != nil {
		t.Fatalf("items = %+v, want 7 signed and 8 null", result.Items)
	}
}

func TestCreatePeerDownloadURLsRejectsInvalidIDs(t *testing.T) {
	tooMany := make([]uint, MaxPeerAvatarIDs+1)
	for i := range tooMany {
		tooMany[i] = uint(i + 1)
	}
	for name, ids := range map[string][]uint{"empty": {}, "zero": {1, 0}, "too many": tooMany} {
		repository := &avatarRepositoryStub{}
		service := NewAvatarService(repository, &peerStorageStub{})
		if _, err := service.CreatePeerDownloadURLs(context.Background(), 1, ids); !errors.Is(err, ErrInvalidPeerAvatarIDs) {
			t.Fatalf("%s: error = %v, want ErrInvalidPeerAvatarIDs", name, err)
		}
		if repository.visibleIDs != nil {
			t.Fatalf("%s: repository was queried", name)
		}
	}
}

func TestCreatePeerDownloadURLsPropagatesRepositoryError(t *testing.T) {
	repository := &avatarRepositoryStub{visibleErr: errors.New("db down")}
	service := NewAvatarService(repository, &peerStorageStub{})
	if _, err := service.CreatePeerDownloadURLs(context.Background(), 1, []uint{2}); err == nil {
		t.Fatal("expected error")
	}
}
