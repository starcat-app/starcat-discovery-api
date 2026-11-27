// The sync service owns publication and upstream cooldown across manual and scheduled calls.
package xprojects

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/starcat-app/starcat-discovery-api/internal/store"
)

var (
	ErrDisabled = errors.New("X collection disabled")
	ErrBusy     = errors.New("X collection already running")
	ErrCooldown = errors.New("X collection waiting for upstream cooldown")
)

// RunTimeout bounds synchronous manual and scheduled collection.
const RunTimeout = 4 * time.Minute

// Service accepts a collector only after the operator explicitly enables X collection.
type Service struct {
	store     *store.SQLiteStore
	collector *Collector
	mu        sync.Mutex
	running   bool
	retryAt   time.Time
}

// NewService leaves read endpoints available when collection is disabled.
func NewService(database *store.SQLiteStore, collector *Collector) *Service {
	return &Service{store: database, collector: collector}
}

// Sync publishes only after the complete candidate passes all upstream checks.
func (service *Service) Sync(ctx context.Context) (revision int64, err error) {
	if service.collector == nil {
		return 0, ErrDisabled
	}
	service.mu.Lock()
	if service.running {
		service.mu.Unlock()
		return 0, ErrBusy
	}
	started := time.Now().UTC()
	if started.Before(service.retryAt) {
		service.mu.Unlock()
		return 0, ErrCooldown
	}
	service.running = true
	service.mu.Unlock()
	defer func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		var rateLimit *rateLimitError
		if errors.As(err, &rateLimit) {
			service.retryAt = rateLimit.until
		}
		service.running = false
	}()
	previousRevision, previous, err := service.store.XProjectPrevious(ctx)
	if err != nil {
		return 0, err
	}
	catalog, sources, err := service.collector.collect(ctx, previous, started)
	if err != nil {
		return 0, err
	}
	return service.store.PublishXProjects(ctx, previousRevision, catalog, sources, time.Now())
}
