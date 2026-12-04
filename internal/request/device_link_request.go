package request

type CreateDeviceLinkRequest struct {
	// DeviceName is how the browser names itself ("Chrome di Windows");
	// derived from the User-Agent when empty.
	DeviceName string `json:"device_name" binding:"omitempty,max=120"`
	// Platform must be "web" when sent.
	Platform string `json:"platform" binding:"omitempty,max=32"`
}

// ApproveDeviceLinkRequest carries the bundle the phone encrypted for the
// browser. The server checks formats only; it cannot decrypt anything.
type ApproveDeviceLinkRequest struct {
	IdentityPublicKey       string `json:"identity_public_key" binding:"required"`
	PhoneEphemeralPublicKey string `json:"phone_ephemeral_public_key" binding:"required"`
	Ciphertext              string `json:"ciphertext" binding:"required"`
	IV                      string `json:"iv" binding:"required"`
}
