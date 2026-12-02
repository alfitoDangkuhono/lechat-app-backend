package dto

type AvatarUploadURLDto struct {
	UploadURL string            `json:"upload_url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	AvatarURL string            `json:"avatar_url"`
	ExpiresIn int               `json:"expires_in"`
}

type AvatarDownloadURLDto struct {
	DownloadURL string `json:"download_url"`
	ExpiresIn   int    `json:"expires_in"`
}

// PeerAvatarURLDto is one entry of POST /users/avatars. AvatarURL is null when
// the user has no avatar, does not exist, or is not visible to the requester.
type PeerAvatarURLDto struct {
	UserID    uint    `json:"user_id"`
	AvatarURL *string `json:"avatar_url"`
}

type PeerAvatarURLsDto struct {
	ExpiresIn int                `json:"expires_in"`
	Items     []PeerAvatarURLDto `json:"items"`
}
