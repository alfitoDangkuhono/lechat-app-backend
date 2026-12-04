package interfaces

import (
	"context"
	"time"
)

// IMaintenanceStore is what the periodic cleanup job runs against the
// database. Each method returns how many rows it changed.
type IMaintenanceStore interface {
	ExpireDeviceLinks(ctx context.Context, now time.Time) (int64, error)
	DeleteClosedDeviceLinks(ctx context.Context, cutoff time.Time) (int64, error)
	DeleteExpiredTokenRevocations(ctx context.Context, now time.Time) (int64, error)
}
