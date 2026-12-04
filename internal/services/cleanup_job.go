package services

import (
	"context"
	"fmt"
	"time"

	"lechat-backend/internal/interfaces"
)

const (
	// CleanupInterval is how often the cleanup job runs.
	CleanupInterval = time.Minute
	// ClosedDeviceLinkRetention is how long finished device links are kept
	// (for support and abuse checks) before they are deleted.
	ClosedDeviceLinkRetention = 24 * time.Hour
	// cleanupStatementTimeout bounds one run so a stuck database does not
	// pile up runs.
	cleanupStatementTimeout = 30 * time.Second
)

// CleanupLogger is the part of utils.Logger the job writes to.
type CleanupLogger interface {
	Info(label string, data interface{})
	Error(msg interface{})
}

// CleanupResult counts the rows one run changed.
type CleanupResult struct {
	ExpiredLinks       int64
	DeletedLinks       int64
	DeletedRevocations int64
}

// CleanupJob expires device links past their expiry (dropping any bundle
// still at rest), deletes finished links after ClosedDeviceLinkRetention and
// deletes token revocations of tokens that have expired anyway. Clients
// never depend on it: every read already treats a link past expires_at as
// expired. It only logs counts, never row contents.
type CleanupJob struct {
	store    interfaces.IMaintenanceStore
	logger   CleanupLogger
	interval time.Duration
	now      func() time.Time
}

func NewCleanupJob(store interfaces.IMaintenanceStore, logger CleanupLogger) *CleanupJob {
	return &CleanupJob{store: store, logger: logger, interval: CleanupInterval, now: time.Now}
}

// Run cleans up immediately and then every interval until ctx is done.
func (j *CleanupJob) Run(ctx context.Context) {
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		j.runLogged(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (j *CleanupJob) runLogged(ctx context.Context) {
	result, err := j.RunOnce(ctx)
	if err != nil && ctx.Err() == nil {
		j.logError(err)
	}
	if result != (CleanupResult{}) {
		j.logInfo(result)
	}
}

func (j *CleanupJob) logError(err error) {
	if j.logger != nil {
		j.logger.Error(fmt.Sprintf("cleanup job: %v", err))
	}
}

func (j *CleanupJob) logInfo(result CleanupResult) {
	if j.logger != nil {
		j.logger.Info("cleanup job", fmt.Sprintf("expired_links=%d deleted_links=%d deleted_revocations=%d",
			result.ExpiredLinks, result.DeletedLinks, result.DeletedRevocations))
	}
}

// RunOnce performs one cleanup. A failed step does not stop the others; the
// first error is returned with the counts of the steps that succeeded.
func (j *CleanupJob) RunOnce(ctx context.Context) (CleanupResult, error) {
	if ctx.Err() != nil {
		return CleanupResult{}, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupStatementTimeout)
	defer cancel()

	now := j.now()
	var (
		result   CleanupResult
		firstErr error
	)
	step := func(name string, run func() (int64, error), count *int64) {
		n, err := run()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", name, err)
			}
			return
		}
		*count = n
	}
	// Expire first so links that just expired are not left for a day longer
	// with their bundle.
	step("expire device links", func() (int64, error) { return j.store.ExpireDeviceLinks(ctx, now) }, &result.ExpiredLinks)
	step("delete closed device links", func() (int64, error) {
		return j.store.DeleteClosedDeviceLinks(ctx, now.Add(-ClosedDeviceLinkRetention))
	}, &result.DeletedLinks)
	step("delete expired token revocations", func() (int64, error) {
		return j.store.DeleteExpiredTokenRevocations(ctx, now)
	}, &result.DeletedRevocations)
	return result, firstErr
}
