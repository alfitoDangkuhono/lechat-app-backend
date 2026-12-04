package request

type AddUserRequest struct {
	Username string `json:"username" binding:"required"`
	Email    string `json:"email" binding:"required,email"`
	Password string `json:"password" binding:"required,min=6"`
	Phone    string `json:"phone" binding:"required,min=10"`
	// DeviceName and Platform name the device for its session; both are
	// optional and derived from the User-Agent when empty.
	DeviceName string `json:"device_name" binding:"omitempty,max=120"`
	Platform   string `json:"platform" binding:"omitempty,max=32"`
}
