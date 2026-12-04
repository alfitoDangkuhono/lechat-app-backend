package models

import (
	"sync"
	"testing"
	"time"

	"gorm.io/gorm/schema"
)

func TestSessionModelsMapDatabaseColumns(t *testing.T) {
	tests := []struct {
		name    string
		model   interface{}
		table   string
		columns []string
	}{
		{
			name:  "user session",
			model: UserSession{},
			table: "user_sessions",
			columns: []string{
				"id", "user_id", "kind", "device_name", "platform", "created_ip", "user_agent",
				"last_seen_at", "created_at", "revoked_at", "revoked_reason",
			},
		},
		{
			name:  "device link",
			model: DeviceLink{},
			table: "device_links",
			columns: []string{
				"id", "poll_token_hash", "status", "device_name", "platform", "created_ip", "user_agent",
				"user_id", "approver_session_id", "phone_ephemeral_public_key", "bundle_ciphertext",
				"bundle_iv", "linked_session_id", "expires_at", "scanned_at", "approved_at",
				"consumed_at", "created_at",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := schema.Parse(tt.model, &sync.Map{}, schema.NamingStrategy{})
			if err != nil {
				t.Fatalf("parse schema: %v", err)
			}
			if parsed.Table != tt.table {
				t.Fatalf("table = %q, want %q", parsed.Table, tt.table)
			}
			if len(parsed.DBNames) != len(tt.columns) {
				t.Fatalf("columns = %v, want %v", parsed.DBNames, tt.columns)
			}
			for _, column := range tt.columns {
				if parsed.LookUpField(column) == nil {
					t.Errorf("column %q is not mapped", column)
				}
			}
		})
	}
}

func TestDeviceLinkIsOpen(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	future := now.Add(time.Minute)
	past := now.Add(-time.Second)

	tests := []struct {
		status    string
		expiresAt time.Time
		want      bool
	}{
		{DeviceLinkPending, future, true},
		{DeviceLinkScanned, future, true},
		{DeviceLinkApproved, future, true},
		{DeviceLinkApproved, now, false},
		{DeviceLinkPending, past, false},
		{DeviceLinkConsumed, future, false},
		{DeviceLinkRejected, future, false},
		{DeviceLinkExpired, future, false},
	}
	for _, tt := range tests {
		link := DeviceLink{Status: tt.status, ExpiresAt: tt.expiresAt}
		if got := link.IsOpen(now); got != tt.want {
			t.Errorf("IsOpen(status=%s, expires=%s) = %v, want %v", tt.status, tt.expiresAt, got, tt.want)
		}
	}
}

func TestUserSessionIsActive(t *testing.T) {
	revokedAt := time.Now()
	if !(UserSession{}).IsActive() {
		t.Error("session without revoked_at must be active")
	}
	if (UserSession{RevokedAt: &revokedAt}).IsActive() {
		t.Error("revoked session must not be active")
	}
}
