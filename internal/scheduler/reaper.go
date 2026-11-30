package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// ExpireLeases ends every active lease whose expires_at + ExpiryGrace has
// passed (by Postgres time), moving each device to RECOVERING, all in one
// transaction. It returns how many leases it expired.
func (s *Scheduler) ExpireLeases(ctx context.Context) (int, error) {
	grace := s.cfg.ExpiryGrace.Seconds()
	expired := 0
	err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		expired = 0
		// Candidates, read without locks. Sorted so concurrent reapers lock
		// devices in the same order and can't deadlock each other.
		rows, err := tx.Query(ctx, `SELECT device_id FROM leases
			WHERE released_at IS NULL AND expires_at + make_interval(secs => $1) < clock_timestamp()
			ORDER BY device_id`, grace)
		if err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}
		deviceIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}
		for _, id := range deviceIDs {
			// Lock order: device first, then re-check the lease, because it
			// may have been renewed or released since the query above.
			if _, err := store.LockDevice(ctx, tx, id); err != nil {
				return err
			}
			var stillExpired bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM leases
				WHERE device_id = $1 AND released_at IS NULL
				AND expires_at + make_interval(secs => $2) < clock_timestamp())`, id, grace).Scan(&stillExpired)
			if err != nil {
				return fmt.Errorf("recheck lease of %s: %w", id, err)
			}
			if !stillExpired {
				continue
			}
			if _, err := store.TransitionDevice(ctx, tx, id, fleet.Leased, fleet.Recovering); err != nil {
				return err
			}
			expired++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("expire leases: %w", err)
	}
	return expired, nil
}

// RunReaper calls ExpireLeases immediately and then every interval until
// ctx is cancelled. Errors are logged and retried on the next tick. It
// returns nil once ctx is cancelled.
func (s *Scheduler) RunReaper(ctx context.Context, interval time.Duration, log *slog.Logger) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		n, err := s.ExpireLeases(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			log.Error("reaper failed", "err", err)
		case n > 0:
			log.Info("reaper expired leases", "count", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
