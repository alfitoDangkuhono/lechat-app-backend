package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type maintenanceStoreStub struct {
	mu        sync.Mutex
	calls     []string
	expireAt  time.Time
	cutoff    time.Time
	revokeAt  time.Time
	counts    [3]int64
	errs      [3]error
	runs      int
	ranSignal chan struct{}
}

func (s *maintenanceStoreStub) record(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, name)
}

func (s *maintenanceStoreStub) ExpireDeviceLinks(ctx context.Context, now time.Time) (int64, error) {
	s.record("expire")
	s.expireAt = now
	return s.counts[0], s.errs[0]
}

func (s *maintenanceStoreStub) DeleteClosedDeviceLinks(ctx context.Context, cutoff time.Time) (int64, error) {
	s.record("delete_links")
	s.cutoff = cutoff
	return s.counts[1], s.errs[1]
}

func (s *maintenanceStoreStub) DeleteExpiredTokenRevocations(ctx context.Context, now time.Time) (int64, error) {
	s.record("delete_revocations")
	s.revokeAt = now
	s.mu.Lock()
	s.runs++
	signal := s.ranSignal
	s.mu.Unlock()
	if signal != nil {
		signal <- struct{}{}
	}
	return s.counts[2], s.errs[2]
}

type cleanupLoggerStub struct {
	mu    sync.Mutex
	lines []string
}

func (l *cleanupLoggerStub) Info(label string, data interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf("INFO %s %v", label, data))
}

func (l *cleanupLoggerStub) Error(msg interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf("ERROR %v", msg))
}

func (l *cleanupLoggerStub) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func TestCleanupJobRunOnce(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	store := &maintenanceStoreStub{counts: [3]int64{2, 5, 7}}
	job := NewCleanupJob(store, nil)
	job.now = func() time.Time { return now }

	result, err := job.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (CleanupResult{ExpiredLinks: 2, DeletedLinks: 5, DeletedRevocations: 7}) {
		t.Errorf("result = %#v", result)
	}
	if strings.Join(store.calls, ",") != "expire,delete_links,delete_revocations" {
		t.Errorf("order = %v; links must expire before old ones are deleted", store.calls)
	}
	if !store.expireAt.Equal(now) || !store.revokeAt.Equal(now) || !store.cutoff.Equal(now.Add(-24*time.Hour)) {
		t.Errorf("times: expire %v cutoff %v revocations %v", store.expireAt, store.cutoff, store.revokeAt)
	}
}

func TestCleanupJobFailedStepDoesNotStopTheOthers(t *testing.T) {
	store := &maintenanceStoreStub{counts: [3]int64{0, 5, 7}, errs: [3]error{errors.New("connection reset"), nil, nil}}
	result, err := NewCleanupJob(store, nil).RunOnce(context.Background())

	if err == nil || !strings.Contains(err.Error(), "expire device links: connection reset") {
		t.Errorf("err = %v", err)
	}
	if len(store.calls) != 3 || result.DeletedLinks != 5 || result.DeletedRevocations != 7 {
		t.Errorf("calls %v result %#v", store.calls, result)
	}
}

func TestCleanupJobRunOnceSkipsWhenCanceled(t *testing.T) {
	store := &maintenanceStoreStub{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewCleanupJob(store, nil).RunOnce(ctx); !errors.Is(err, context.Canceled) || len(store.calls) != 0 {
		t.Errorf("err %v calls %v", err, store.calls)
	}
}

func TestCleanupJobRunsImmediatelyAndOnEveryTick(t *testing.T) {
	store := &maintenanceStoreStub{counts: [3]int64{1, 0, 0}, ranSignal: make(chan struct{}, 8)}
	logger := &cleanupLoggerStub{}
	job := NewCleanupJob(store, logger)
	job.interval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.Run(ctx)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-store.ranSignal:
		case <-time.After(2 * time.Second):
			t.Fatalf("run %d did not happen", i+1)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop when its context ended")
	}

	lines := logger.all()
	if len(lines) < 2 || lines[0] != "INFO cleanup job expired_links=1 deleted_links=0 deleted_revocations=0" {
		t.Errorf("log = %q", lines)
	}
}

func TestCleanupJobLogsErrorsButNotQuietRuns(t *testing.T) {
	logger := &cleanupLoggerStub{}
	job := NewCleanupJob(&maintenanceStoreStub{}, logger)
	job.runLogged(context.Background())
	if lines := logger.all(); len(lines) != 0 {
		t.Errorf("a run that changed nothing must not log: %q", lines)
	}

	job = NewCleanupJob(&maintenanceStoreStub{errs: [3]error{nil, nil, errors.New("boom")}}, logger)
	job.runLogged(context.Background())
	if lines := logger.all(); len(lines) != 1 || lines[0] != "ERROR cleanup job: delete expired token revocations: boom" {
		t.Errorf("log = %q", lines)
	}
}
