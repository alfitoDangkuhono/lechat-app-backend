package request

type AvatarUploadURLRequest struct {
	ContentType string `json:"content_type" binding:"required"`
}

// PeerAvatarURLsRequest is the body of POST /users/avatars.
type PeerAvatarURLsRequest struct {
	UserIDs []uint `json:"user_ids" binding:"required,min=1,max=100,dive,gt=0"`
}
