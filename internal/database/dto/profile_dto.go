package dto

import "time"

type ProfileDto struct {
	Id                 uint      `json:"id"`
	Username           string    `json:"username"`
	Email              string    `json:"email"`
	FirstName          string    `json:"first_name"`
	LastName           string    `json:"last_name"`
	Phone              string    `json:"phone"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	About              string    `json:"about"`
	AvatarURL          *string   `json:"avatar_url"`
	AvatarURLExpiresIn int       `json:"avatar_url_expires_in,omitempty"`
	PublicKey          *string   `json:"public_key"`
	// Session is filled from the token, not the database.
	Session *SessionInfoDto `json:"session,omitempty" gorm:"-"`
}
