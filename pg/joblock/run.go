package joblock

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/internal/pacer"
)

// Run runs fn under the named job lock, restarting it until the
// context is cancelled.
//
// The function is expected to block until its context is cancelled: the
// context it receives is tied to the held lock, and returning — with or
// without an error — releases the lock, after which Run re-acquires
// it and starts the function again. This is not a way to run something
// exactly once.
//
// A panic in the function is recovered and handled as an
// elephantine.ErrPanicRecovered error return, so a panicking job is restarted
// and counted like a failing one instead of taking the process down.
//
// Restarts are paced: an error return is retried with exponential backoff
// (from Options.BackoffFloor to Options.BackoffCeil, a second to a minute by
// default, reset after a healthy run), and any return is padded so that the
// function starts at most once every Options.MinRuntime, ten seconds by
// default. While waiting the lock stays released, so another instance can
// take over.
//
// Restarts are not necessarily unlimited. If Options.GiveUpAfter is set, Run
// gives up and returns an error once the function has spent that long failing
// without any run lasting Options.HealthyRuntime (five minutes by default).
// The budget covers the failing runs and the waits between them, so a job that
// fails fast reaches it in about the time it names, rather than accruing
// failures forever. A run cut short by the loss of the lock is not a failure,
// and the time it held the lock for is not spent from the budget either — a
// lock that ping-pongs between replicas cannot take the service down. Only
// the loss of the lock is exempt: the function's own errors count, including
// a context.DeadlineExceeded from a deadline it set on its own work, which is
// how a job that hangs is made to fail rather than to hold the lock forever.
//
// A GiveUpAfter that is not longer than HealthyRuntime is rejected, since
// only a run of that length clears the budget.
func Run(
	ctx context.Context,
	db *pgxpool.Pool,
	logger *slog.Logger,
	serviceName string,
	lockName string,
	options Options,
	fn func(ctx context.Context) error,
) error {
	reg := options.MetricsRegisterer
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}

	restartsVec, err := elephantine.RegisterOrReuse(reg,
		prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pg_job_lock_restarts_total",
			Help: "Restarts of a job lock guarded function after " +
				"a failing return, not counting runs ended by " +
				"the loss of the lock. A sustained rate means the " +
				"job is failing persistently and only being " +
				"kept alive by restart backoff.",
		}, []string{jobLockNameLabel}))
	if err != nil {
		return fmt.Errorf("register job lock restarts metric: %w", err)
	}

	restarts := restartsVec.WithLabelValues(lockName)

	// A run cut short by the loss of the lock must not count as a failure:
	// a lock that ping-pongs between replicas would otherwise take the
	// service down with it. RunWithContext reports it as ErrLockLost, which
	// the function's own errors never match, so a function that times out
	// on its own deadline is still counted as failing.
	restartPacer, err := pacer.New(pacer.Options{
		GiveUpAfter:    options.GiveUpAfter,
		HealthyRuntime: options.HealthyRuntime,
		BackoffFloor:   options.BackoffFloor,
		BackoffCeil:    options.BackoffCeil,
		MinRuntime:     options.MinRuntime,
		Interrupted:    lostLock,
	})
	if err != nil {
		return fmt.Errorf("invalid restart options: %w", err)
	}

	for {
		lock, err := New(db, logger, lockName, options)
		if err != nil {
			return fmt.Errorf("create job lock: %w", err)
		}

		// The runtime is measured inside the closure so that it covers
		// the function itself, not the time spent waiting to acquire
		// the lock. It stays zero if the lock was never acquired.
		var runtime time.Duration

		err = lock.RunWithContext(ctx, func(ctx context.Context) error {
			started := time.Now()

			defer func() {
				runtime = time.Since(started)
			}()

			return elephantine.CallWithRecover(ctx, fn)
		})
		switch {
		case lostLock(err):
			logger.WarnContext(ctx,
				fmt.Sprintf("lost the job lock while running %s", serviceName),
				elephantine.LogKeyError, err)
		case err != nil:
			restarts.Inc()

			logger.ErrorContext(ctx,
				fmt.Sprintf("failed to run %s in job lock", serviceName),
				elephantine.LogKeyError, err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		wait, giveUp := restartPacer.Pace(runtime, err)
		if giveUp != nil {
			return fmt.Errorf("run %s in job lock: %w",
				serviceName, giveUp)
		}

		timer := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}
}

// lostLock reports whether a run ended because the job lock was lost rather
// than because the function failed.
func lostLock(err error) bool {
	return errors.Is(err, ErrLockLost)
}
