package scheduler

import (
	"context"
	"goflow/internal/store"
	"log/slog"
	"time"
)

type Scheduler struct {
	store  *store.Store
	logger *slog.Logger
}

func New(datastore *store.Store, logger *slog.Logger) *Scheduler {
	return &Scheduler{
		store:  datastore,
		logger: logger,
	}
}
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			if err := s.store.CreateDueRuns(
				ctx,
				time.Now().UTC(),
			); err != nil {
				s.logger.Error("scan cron schedules failed", "error", err)
			}
		}
	}
}
