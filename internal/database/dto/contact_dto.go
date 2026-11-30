package dto

import "time"

type ContactDto struct {
	UserID    int64  `json:"user_id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Status    string `json:"status"`
	Direction string `json:"direction,omitempty"`
	// Phone is only filled for outgoing requests: the requester already
	// knows the number they searched for, incoming requests do not reveal it.
	Phone      *string    `json:"phone,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	// Online is only set for accepted contacts (GET /contacts).
	Online *bool `json:"online,omitempty" gorm:"-"`
}
