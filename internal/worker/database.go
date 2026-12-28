package worker

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" driver
	"go.uber.org/zap"
)

// How long the worker waits for Postgres at startup, and the longest wait between two tries.
var (
	dbStartupLimit = 2 * time.Minute
	dbStartupWait  = 15 * time.Second
)

// OpenDB opens the worker's one connection pool and waits for Postgres to answer. When it does not
// answer in time the caller must exit, so Kubernetes starts the pod again: a worker that carries on
// without its database looks healthy and runs none of its jobs.
func OpenDB(ctx context.Context, cfg DatabaseConfig, logger *zap.Logger) (*sql.DB, error) {
	db, err := sql.Open("pgx", cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	err = untilOK(ctx, dbStartupLimit, dbStartupWait, func(ctx context.Context) error {
		return db.PingContext(ctx)
	}, func(err error, wait time.Duration) {
		logger.Warn("postgres not ready, trying again", zap.Duration("retry_in", wait), zap.Error(err))
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres not ready: %w", err)
	}
	return db, nil
}

// untilOK calls try until it works, waiting 1 second and then twice as long each time (maxWait at
// most), and gives up with the last error once limit has passed or ctx has ended.
func untilOK(ctx context.Context, limit, maxWait time.Duration, try func(context.Context) error, failed func(error, time.Duration)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for wait := min(time.Second, maxWait); ; wait = min(wait*2, maxWait) {
		one, done := context.WithTimeout(ctx, 5*time.Second)
		err := try(one)
		done()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		next := spread(wait)
		failed(err, next)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(next):
		}
	}
}
