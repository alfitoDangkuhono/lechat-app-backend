package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"

	"github.com/gin-gonic/gin"
)

type avatarServiceStub struct {
	peerIDs  []uint
	audience []uint
}

func (s *avatarServiceStub) CreateUploadURL(context.Context, uint, string) (dto.AvatarUploadURLDto, error) {
	return dto.AvatarUploadURLDto{UploadURL: "https://s3.example/put"}, nil
}

func (s *avatarServiceStub) CreateDownloadURL(context.Context, uint) (dto.AvatarDownloadURLDto, error) {
	return dto.AvatarDownloadURLDto{}, nil
}

func (s *avatarServiceStub) CreatePeerDownloadURLs(_ context.Context, _ uint, ids []uint) (dto.PeerAvatarURLsDto, error) {
	s.peerIDs = ids
	items := make([]dto.PeerAvatarURLDto, 0, len(ids))
	for _, id := range ids {
		items = append(items, dto.PeerAvatarURLDto{UserID: id})
	}
	return dto.PeerAvatarURLsDto{ExpiresIn: 900, Items: items}, nil
}

func (s *avatarServiceStub) AvatarAudience(context.Context, uint) ([]uint, error) {
	return s.audience, nil
}

type broadcasterStub struct {
	userIDs []uint
	event   interface{}
}

func (b *broadcasterStub) BroadcastUsers(userIDs []uint, event interface{}) error {
	b.userIDs, b.event = userIDs, event
	return nil
}

func newAvatarTestRouter(controller *AvatarController) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(ctx *gin.Context) {
		ctx.Set(middleware.AuthenticatedClaimsKey, &models.JwtClaims{UserId: 1})
	})
	router.POST("/users/avatars", controller.PresignPeerDownloads)
	router.POST("/profile/avatar/upload-url", controller.PresignUpload)
	return router
}

func TestPresignPeerDownloadsValidatesBody(t *testing.T) {
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = "1"
	}
	cases := map[string]string{
		"missing":  `{}`,
		"empty":    `{"user_ids":[]}`,
		"too many": `{"user_ids":[` + strings.Join(ids, ",") + `]}`,
		"string":   `{"user_ids":["7"]}`,
		"zero":     `{"user_ids":[0]}`,
		"negative": `{"user_ids":[-1]}`,
	}
	for name, body := range cases {
		service := &avatarServiceStub{}
		router := newAvatarTestRouter(NewAvatarController(service, nil))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/users/avatars", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", name, rec.Code)
		}
		if service.peerIDs != nil {
			t.Fatalf("%s: service was called", name)
		}
	}
}

func TestPresignPeerDownloadsReturnsItems(t *testing.T) {
	service := &avatarServiceStub{}
	router := newAvatarTestRouter(NewAvatarController(service, nil))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/users/avatars", strings.NewReader(`{"user_ids":[7,8]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var body struct {
		Data dto.PeerAvatarURLsDto `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.ExpiresIn != 900 || len(body.Data.Items) != 2 {
		t.Fatalf("data = %+v", body.Data)
	}
	if !strings.Contains(rec.Body.String(), `"avatar_url":null`) {
		t.Fatalf("avatar_url must serialize as null: %s", rec.Body)
	}
}

func TestPresignUploadBroadcastsAvatarUpdated(t *testing.T) {
	service := &avatarServiceStub{audience: []uint{2, 3}}
	broadcaster := &broadcasterStub{}
	router := newAvatarTestRouter(NewAvatarController(service, broadcaster))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/profile/avatar/upload-url", strings.NewReader(`{"content_type":"image/png"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if len(broadcaster.userIDs) != 3 {
		t.Fatalf("recipients = %v, want peers 2,3 plus self", broadcaster.userIDs)
	}
	payload, _ := json.Marshal(broadcaster.event)
	if string(payload) != `{"type":"user.avatar_updated","user_id":1}` {
		t.Fatalf("event = %s", payload)
	}
}
